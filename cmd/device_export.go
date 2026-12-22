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
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/nerves-hub/nh/internal/api"
	"github.com/nerves-hub/nh/internal/config"
	"github.com/nerves-hub/nh/internal/interrupt"
	"github.com/schollz/progressbar/v3"
	"github.com/spf13/cobra"
)

// deviceExportCmd implements `nh device export`.
var deviceExportCmd = &cobra.Command{
	Use:   "export",
	Short: "Export a product's devices as CSV",
	Long: `Export the devices in a product as CSV: a row per device with its
identifier, description and tags, and the product and org it was exported
from. --include-certificates adds a certificates column holding each
device's certificates as PEM.

The file is what nh device import takes back. Importing it creates each
device again, with its description, tags and any certificates, in the
product you import into; the product and org columns are ignored. A
certificate holds no private key, and a device's own shared secrets are not
exported, so create new ones for devices that connect with them.

An import takes at most 10,000 devices from one file. To copy more, export
them in parts with --filter, or split the file and repeat the header row in
each part.

A device identifier is unique across a whole NervesHub instance, deleted
devices included, and a certificate belongs to one device, so an import
only creates devices the instance doesn't already have. Import into another
instance, or use nh device move to move a device to another product.

The CSV is written to standard output; redirect it, or use --file to write a
file. nh writes the file whole or not at all, then says how many devices it
holds (as JSON with -o json, which doesn't change the CSV itself).

--filter, --query and --sort pick and order the devices as they do for
nh device list: see nh device list --help for the filter keys, the columns
and the query language. Every device that matches is exported, without
pages. Deleted devices are left out unless --filter display_deleted:include
or display_deleted:only asks for them.

Needs a NervesHub release newer than v2.6.1.`,
	Example: `  # Export every device in the product
  nh device export --file devices.csv

  # Copy the devices, with their certificates, to another NervesHub instance
  nh device export --include-certificates > devices.csv
  nh config load other-instance
  nh device import devices.csv --product thermostat

  # Export the production devices that are connected
  nh device export --filter tags:prod --filter connection:connected > prod.csv`,
	Args: func(_ *cobra.Command, args []string) error {
		if len(args) > 0 {
			return fmt.Errorf("nh device export takes no arguments, got %q: write to a file with --file %s, or redirect its output", args[0], args[0])
		}
		return nil
	},
	RunE: runDeviceExport,
}

func init() {
	addDeviceQueryFlags(deviceExportCmd, "see nh device list --help")
	deviceExportCmd.Flags().Bool("include-certificates", false, "add a certificates column with each device's certificates as PEM")
	deviceExportCmd.Flags().StringP("file", "f", "", "write the CSV to this file instead of standard output (- for standard output)")
	deviceCmd.AddCommand(deviceExportCmd)
}

// deviceExportResult is what `nh device export --file` prints with -o json.
type deviceExportResult struct {
	Org                 string `json:"org"`
	Product             string `json:"product"`
	File                string `json:"file"`
	Devices             int    `json:"devices"`
	IncludeCertificates bool   `json:"include_certificates"`
}

func runDeviceExport(cmd *cobra.Command, _ []string) error {
	cfg := config.From(cmd.Context())
	org, product, err := requireOrgProduct(cfg)
	if err != nil {
		return err
	}
	q, err := readDeviceQueryFlags(cmd, "export every device")
	if err != nil {
		return err
	}
	includeCerts, _ := cmd.Flags().GetBool("include-certificates")
	dest, _ := cmd.Flags().GetString("file")
	toStdout := dest == "" || dest == "-"

	// The export isn't paginated, so a large product takes longer than the
	// default request timeout; cancellation still flows through the context.
	client, err := newAuthedClient(cfg, api.WithHTTPClient(&http.Client{}))
	if err != nil {
		return err
	}
	opts := api.ExportDevicesOptions{
		Sort:                q.sortColumn,
		SortDirection:       q.sortDirection,
		Query:               q.advancedQuery,
		Filters:             q.filters,
		IncludeCertificates: includeCerts,
	}

	// Count the bytes on stderr while the CSV goes somewhere else: to a file,
	// or to standard output redirected away from the terminal.
	var bar *progressbar.ProgressBar
	var onProgress func(read, total int64)
	if stderrIsTerminal(cmd) && (!toStdout || !stdoutIsTerminal(cmd)) {
		onProgress = func(read, _ int64) {
			if bar == nil {
				bar = newTransferBar(cmd.ErrOrStderr(), "Exporting devices", 0)
			}
			_ = bar.Set64(read)
		}
	}

	if toStdout {
		err := client.ExportDevices(cmd.Context(), org, product, opts, cmd.OutOrStdout(), onProgress)
		finishBar(bar)
		return err
	}

	// Write to a temporary file beside the destination and rename it once
	// the export is complete, so a failed export never leaves part of a file
	// or clobbers an existing one.
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".nh-export-*")
	if err != nil {
		return fmt.Errorf("creating temporary file: %w", err)
	}
	tmpName := tmp.Name()
	defer interrupt.RemoveOnExit(tmpName)()
	err = client.ExportDevices(cmd.Context(), org, product, opts, tmp, onProgress)
	finishBar(bar)
	if err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	devices, err := countCSVRows(tmpName)
	if err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("the server's export is not valid CSV: %w", err)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("saving the export: %w", err)
	}

	result := deviceExportResult{Org: org, Product: product, File: dest, Devices: devices, IncludeCertificates: includeCerts}
	if cfg.Output == config.OutputJSON {
		return printJSON(cmd.OutOrStdout(), result)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Exported %s from %s/%s to %s\n", pluralDevices(devices), org, product, dest)
	return nil
}

// countCSVRows returns how many rows follow the header row in the CSV file
// at path.
func countCSVRows(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	r.ReuseRecord = true
	rows := 0
	for {
		_, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
		rows++
	}
	return max(rows-1, 0), nil
}
