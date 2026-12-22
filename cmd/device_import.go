/*
Copyright © 2026 NervesHub

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in
all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
THE SOFTWARE.
*/

package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nerves-hub/nh/internal/api"
	"github.com/nerves-hub/nh/internal/config"
	"github.com/spf13/cobra"
)

// deviceImportCmd implements `nh device import <file>`.
var deviceImportCmd = &cobra.Command{
	Use:   "import <file>",
	Short: "Create devices in bulk from a device export (CSV) or a Microchip Trust&Go manifest",
	Long: `Create devices in bulk from a file in one of two formats:

  csv                     The CSV nh device export writes: a header row,
                          then a row per device. identifier is required;
                          description, tags (comma-separated, in one cell)
                          and certificates (PEM, in one cell) are optional;
                          product and org are ignored, since the devices go
                          into the product you import into. Columns may come
                          in any order, and no others are allowed.
  microchip_trust_and_go  The JSON manifest Microchip supplies with
                          pre-provisioned ATECC608 secure elements. Each
                          entry's header.uniqueId becomes the device
                          identifier, and the first x5c certificate in its
                          publicKeySet is registered to the device.

nh reads the format from the file: a .csv file, or one that doesn't start
with JSON, is taken as CSV. --format names it instead. Pass - to read the
file from standard input.

nh checks every entry first, the way the server reads it, and sends nothing
unless every entry is good: one malformed entry can make NervesHub v2.5.4 and
earlier drop the whole file without saying so, and newer servers refuse the
file. --dry-run does the check and stops; it needs no login, org or product.

A file can hold at most 10,000 devices, the most NervesHub takes in one
import. Split a bigger one; each part of a CSV needs the header row.

NervesHub creates the devices in the background, so it never says which
devices it created. Once the import finishes it posts a notification on the
product (Notifications in the web UI) with how many devices it created and
how many failed. Devices fail there for reasons nh can't see, such as an
identifier or certificate already in use (a device identifier is unique
across the whole instance, deleted devices included), or a certificate whose
signer CA belongs to another org.

--tag puts the same tags on every new device, alongside a CSV row's own
tags. The devices are created with the product's default for managed
updates. Importing a CSV needs a NervesHub release newer than v2.6.1: nh
checks the server before sending one.`,
	Example: `  # Check a file without sending it
  nh device import devices.csv --dry-run

  # Import an export into another instance's product
  nh device import devices.csv --product thermostat

  # Import a Trust&Go manifest, tagging every device
  nh device import manifest.json --tag batch-7 --tag eu`,
	Args: exactlyOneArg(
		"File to import missing",
		"too many arguments: provide a single file to import",
	),
	RunE: runDeviceImport,
}

func init() {
	deviceImportCmd.Flags().StringArray("tag", nil, "tag for every imported device; repeatable, or comma-separated")
	deviceImportCmd.Flags().Bool("dry-run", false, "check the file locally and send nothing")
	deviceImportCmd.Flags().String("format", "", "the file's format, csv or microchip_trust_and_go (default: read from the file)")
	deviceCmd.AddCommand(deviceImportCmd)
}

// errCSVImportUnsupported is returned when the server can't import the CSV
// that nh device export writes.
var errCSVImportUnsupported = errors.New("this NervesHub server doesn't import the CSV nh device export writes (it needs a release newer than v2.6.1): nothing was sent")

// deviceImportResult is the -o json shape of `nh device import`.
type deviceImportResult struct {
	Org     string          `json:"org,omitempty"`
	Product string          `json:"product,omitempty"`
	Format  string          `json:"format"`
	Tags    []string        `json:"tags"`
	DryRun  bool            `json:"dry_run"`
	Sent    bool            `json:"sent"`
	Devices int             `json:"devices"`
	Invalid int             `json:"invalid"`
	Rows    []api.ImportRow `json:"rows"`
}

func runDeviceImport(cmd *cobra.Command, args []string) error {
	cfg := config.From(cmd.Context())
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	rawTags, _ := cmd.Flags().GetStringArray("tag")
	tags := importTags(rawTags)
	if err := api.ValidateImportTags(tags); err != nil {
		return fmt.Errorf("invalid --tag: %w", err)
	}
	format, _ := cmd.Flags().GetString("format")
	switch format {
	case "", api.DeviceImportFormatCSV, api.DeviceImportFormatTrustAndGo:
	default:
		return fmt.Errorf("invalid --format %q: use %s or %s", format, api.DeviceImportFormatCSV, api.DeviceImportFormatTrustAndGo)
	}

	data, err := readManifest(cmd, args[0])
	if err != nil {
		return err
	}
	if format == "" {
		format = detectImportFormat(args[0], data)
	}
	var manifest *api.ImportManifest
	if format == api.DeviceImportFormatCSV {
		manifest, err = api.ParseDeviceCSV(data)
	} else {
		manifest, err = api.ParseTrustAndGoManifest(data)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", args[0], err)
	}

	result := deviceImportResult{
		Format:  manifest.Format,
		Tags:    tags,
		DryRun:  dryRun,
		Devices: len(manifest.Rows),
		Invalid: len(manifest.Invalid()),
		Rows:    manifest.Rows,
	}
	if result.Tags == nil {
		result.Tags = []string{}
	}

	// Scope and credentials are only needed to send: a dry run works
	// offline. They are checked before anything is printed, so a missing
	// --product isn't reported after a table that looks like success.
	var client *api.Client
	if !dryRun && result.Invalid == 0 {
		if result.Org, result.Product, err = requireOrgProduct(cfg); err != nil {
			return err
		}
		if client, err = newAuthedClient(cfg); err != nil {
			return err
		}
		if err := sendDeviceImport(cmd, client, result.Org, result.Product, manifest, tags); err != nil {
			return err
		}
		result.Sent = true
	}

	w := cmd.OutOrStdout()
	if cfg.Output == config.OutputJSON {
		if err := printJSON(w, result); err != nil {
			return err
		}
	} else if err := renderDeviceImport(w, result); err != nil {
		return err
	}

	if result.Invalid > 0 {
		return fmt.Errorf("%d of %d %s have problems: nothing was sent", result.Invalid, result.Devices, importEntries(result.Format))
	}
	return nil
}

// sendDeviceImport sends the manifest. NervesHub v2.5.4 and earlier answer a
// CSV with 201 and then drop it, and v2.6.0 and v2.6.1 refuse it, so nh asks
// the server first whether it has the export the CSV comes from, which shipped
// with the CSV import.
func sendDeviceImport(cmd *cobra.Command, client *api.Client, org, product string, m *api.ImportManifest, tags []string) error {
	if m.Format == api.DeviceImportFormatCSV {
		supported, err := client.SupportsDeviceExport(cmd.Context(), org, product)
		if err != nil {
			return err
		}
		if !supported {
			return errCSVImportUnsupported
		}
	}

	err := client.ImportDevices(cmd.Context(), org, product, m, tags)
	var apiErr *api.APIError
	if m.Format == api.DeviceImportFormatCSV && errors.As(err, &apiErr) &&
		apiErr.StatusCode == http.StatusUnprocessableEntity && len(apiErr.FieldErrors["format"]) > 0 {
		return errCSVImportUnsupported
	}
	return err
}

// detectImportFormat picks the format of a file given without --format: a
// .csv file is CSV, and so is anything that doesn't start like JSON. A file
// that does is read as a Trust&Go manifest, whose parser says what's wrong
// with JSON that isn't one.
func detectImportFormat(path string, data []byte) string {
	if strings.EqualFold(filepath.Ext(path), ".csv") {
		return api.DeviceImportFormatCSV
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, api.UTF8BOM))
	if len(trimmed) == 0 || trimmed[0] == '[' || trimmed[0] == '{' {
		return api.DeviceImportFormatTrustAndGo
	}
	return api.DeviceImportFormatCSV
}

// importEntries names a file's entries for messages: rows of a CSV.
func importEntries(format string) string {
	if format == api.DeviceImportFormatCSV {
		return "rows"
	}
	return "manifest entries"
}

// readManifest reads the file to import from path, or from standard input for "-".
func readManifest(cmd *cobra.Command, path string) ([]byte, error) {
	if path == "-" {
		data, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return nil, fmt.Errorf("reading the file to import from standard input: %w", err)
		}
		return data, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the file to import: %w", err)
	}
	return data, nil
}

// importTags splits repeated and comma-separated --tag values into tags,
// trimming each and dropping empty ones, as the server does with the header.
func importTags(values []string) []string {
	var tags []string
	for _, v := range values {
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				tags = append(tags, t)
			}
		}
	}
	return tags
}

// renderDeviceImport writes one line per manifest entry and a summary.
func renderDeviceImport(w io.Writer, r deviceImportResult) error {
	tw := newTableWriter(w)
	isCSV := r.Format == api.DeviceImportFormatCSV
	if isCSV {
		fmt.Fprintln(tw, "ROW\tIDENTIFIER\tTAGS\tCERTIFICATES\tSTATUS")
	} else {
		fmt.Fprintln(tw, "ROW\tIDENTIFIER\tCERTIFICATE SERIAL\tEXPIRES\tSTATUS")
	}
	for _, row := range r.Rows {
		status := "ok"
		if row.Error != "" {
			status = "error: " + row.Error
		}
		if isCSV {
			certs := "-"
			if n := len(row.Certificates); n > 0 {
				certs = strconv.Itoa(n)
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", row.Row, orDash(row.Identifier), orDash(strings.Join(row.Tags, ",")), certs, status)
			continue
		}
		serial, expires := "-", "-"
		if c := row.Certificate; c != nil {
			serial = formatSerial(c.Serial)
			expires = c.NotAfter.Format("2006-01-02")
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", row.Row, orDash(row.Identifier), serial, expires, status)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(w)

	devices := pluralDevices(r.Devices)
	switch {
	case r.Invalid > 0:
		fmt.Fprintf(w, "%d of %d %s would not import. Fix them and run the import again; nothing was sent.\n",
			r.Invalid, r.Devices, importEntries(r.Format))
	case r.DryRun:
		fmt.Fprintf(w, "No problems found in %s. Dry run: nothing was sent.\n", devices)
	default:
		fmt.Fprintf(w, "Queued %s for import into %s/%s", devices, r.Org, r.Product)
		if len(r.Tags) > 0 && isCSV {
			fmt.Fprintf(w, ", adding tags %s to each", strings.Join(r.Tags, ", "))
		} else if len(r.Tags) > 0 {
			fmt.Fprintf(w, " with tags %s", strings.Join(r.Tags, ", "))
		}
		fmt.Fprintln(w, ".")
		fmt.Fprintln(w, "NervesHub creates them in the background and posts a notification on the product")
		fmt.Fprintln(w, "with how many it created and how many failed.")
	}
	return nil
}

func pluralDevices(n int) string {
	if n == 1 {
		return "1 device"
	}
	return strconv.Itoa(n) + " devices"
}
