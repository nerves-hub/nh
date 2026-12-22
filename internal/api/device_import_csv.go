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

package api

import (
	"bytes"
	"crypto/x509"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// DeviceImportFormatCSV is the CSV that GET .../devices/export writes (see
// ExportDevices), which POST .../devices/import takes back, sent as
// text/csv. It round trips: exporting a product and importing the file into
// another recreates its devices with their descriptions, tags and, when the
// export included them, certificates.
const DeviceImportFormatCSV = "csv"

// MaxDeviceImportCSVBytes is the largest CSV import NervesHub accepts. It
// answers a bigger body with 413.
const MaxDeviceImportCSVBytes = 32_000_000

// deviceCSVColumns are the columns a CSV import may have, in the order the
// export writes them. Only identifier is required. The import ignores
// product and org, which say where an exported device came from: the devices
// go into the product the import is sent to. The server refuses any other
// column rather than drop what it holds.
var deviceCSVColumns = []string{"identifier", "description", "tags", "product", "org", "certificates"}

// UTF8BOM is what a spreadsheet may put at the start of a CSV it saves.
var UTF8BOM = []byte("\xef\xbb\xbf")

// ParseDeviceCSV reads a device CSV, the format ExportDevices writes, and
// checks every row the way NervesHub reads it. It returns an error when the
// file as a whole can't be imported: it isn't CSV, its header lacks an
// identifier column or has one the import doesn't take, or it has no rows or
// more than MaxDeviceImportEntries.
// Problems with single rows are reported on their rows, numbered from 1 for
// the first row after the header.
//
// A UTF-8 byte order mark, which spreadsheets add, is dropped from the bytes
// to send, so the first column is still read as identifier.
func ParseDeviceCSV(data []byte) (*ImportManifest, error) {
	if len(data) > MaxDeviceImportCSVBytes {
		return nil, fmt.Errorf("the file is %d bytes, and NervesHub accepts at most %d in one import: split it into smaller files, each with the header row",
			len(data), MaxDeviceImportCSVBytes)
	}
	data = bytes.TrimPrefix(data, UTF8BOM)

	r := csv.NewReader(bytes.NewReader(data))
	// Rows are checked against the header here, so a short or long one is
	// reported on its row rather than ending the read.
	r.FieldsPerRecord = -1

	header, err := r.Read()
	if errors.Is(err, io.EOF) {
		return nil, errors.New("the file is empty: it needs a header row naming its columns, such as identifier,description,tags")
	}
	if err != nil {
		return nil, fmt.Errorf("not a valid CSV file: %w", err)
	}
	header = trimBlankCells(header)
	columns, err := deviceCSVHeader(header)
	if err != nil {
		return nil, err
	}

	m := &ImportManifest{Format: DeviceImportFormatCSV, Raw: data}
	devices := 0
	for {
		record, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("not a valid CSV file: %w", err)
		}
		// NervesHub skips a row whose cells are all empty, as a spreadsheet
		// may leave at the end.
		if record = trimBlankCells(record); len(record) == 0 {
			continue
		}
		// Past the limit the rows are only counted, for the message below.
		if devices++; devices <= MaxDeviceImportEntries {
			m.Rows = append(m.Rows, parseDeviceCSVRow(devices, header, columns, record))
		}
	}
	if devices > MaxDeviceImportEntries {
		return nil, fmt.Errorf("the file has %d devices, and NervesHub accepts at most %d in one import: split it into smaller files, each with the header row",
			devices, MaxDeviceImportEntries)
	}
	if len(m.Rows) == 0 {
		return nil, errors.New("the file has a header row but no devices")
	}
	markDuplicates(m.Rows)
	return m, nil
}

// deviceCSVHeader maps each column the import reads to its position in
// header. Names are matched as NervesHub matches them: trimmed of spaces,
// and whatever their case.
func deviceCSVHeader(header []string) (map[string]int, error) {
	columns := make(map[string]int, len(header))
	for i, name := range header {
		name = strings.ToLower(strings.TrimSpace(name))
		switch {
		case name == "":
			return nil, fmt.Errorf("column %d of the header row has no name: the columns are %s", i+1, strings.Join(deviceCSVColumns, ", "))
		case !slices.Contains(deviceCSVColumns, name):
			return nil, fmt.Errorf("the header row has a column NervesHub doesn't import, %q: the columns are %s", name, strings.Join(deviceCSVColumns, ", "))
		}
		if _, dup := columns[name]; dup {
			return nil, fmt.Errorf("the header row names the %s column twice", name)
		}
		columns[name] = i
	}
	if _, ok := columns["identifier"]; !ok {
		return nil, fmt.Errorf("the header row has no identifier column, which every device needs: the columns are %s", strings.Join(deviceCSVColumns, ", "))
	}
	return columns, nil
}

// parseDeviceCSVRow reads row n of a device CSV.
func parseDeviceCSVRow(n int, header []string, columns map[string]int, record []string) (row ImportRow) {
	row.Row = n
	field := func(name string) string {
		if i, ok := columns[name]; ok && i < len(record) {
			return record[i]
		}
		return ""
	}
	fail := func(format string, args ...any) ImportRow {
		row.Error = fmt.Sprintf(format, args...)
		return row
	}

	row.Identifier = strings.TrimSpace(field("identifier"))
	// A spreadsheet may drop a row's empty cells at the end, which NervesHub
	// reads as empty. More cells than columns usually means a comma in a
	// cell that wasn't quoted.
	if len(record) > len(header) {
		return fail("the row has %d fields, but the header row has %d columns", len(record), len(header))
	}
	if row.Identifier == "" {
		return fail("identifier is empty")
	}
	row.Description = field("description")

	tags, err := parseCSVTags(field("tags"))
	if err != nil {
		return fail("%v", err)
	}
	row.Tags = tags

	certs, err := parseCSVCertificates(field("certificates"))
	row.Certificates = certs
	if err != nil {
		return fail("%v", err)
	}
	return row
}

// trimBlankCells drops the cells at the end of a row, the header included,
// that are empty or only spaces, as NervesHub does: a spreadsheet may write
// more of them than there are columns.
func trimBlankCells(record []string) []string {
	n := len(record)
	for n > 0 && strings.TrimSpace(record[n-1]) == "" {
		n--
	}
	return record[:n]
}

// parseCSVTags reads a tags cell as NervesHub casts tags
// (NervesHub.Types.Tag): comma-separated, each trimmed, empty ones dropped,
// and no spaces inside a tag.
func parseCSVTags(cell string) ([]string, error) {
	var tags []string
	for _, t := range strings.Split(cell, ",") {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if strings.Contains(t, " ") {
			return nil, fmt.Errorf("tag %q: tags cannot contain spaces; separate tags with commas", t)
		}
		tags = append(tags, t)
	}
	return tags, nil
}

// parseCSVCertificates reads a certificates cell: PEM certificates, each
// usually followed by a blank line, and, for a certificate NervesHub never
// stored the DER of, a JSON object with its serial, aki, ski, not_before and
// not_after instead. Certificates are numbered from 1 in messages. The ones
// read before a problem are returned with it.
func parseCSVCertificates(cell string) ([]ImportCertificate, error) {
	var certs []ImportCertificate
	rest := strings.ReplaceAll(cell, "\r\n", "\n")
	for n := 1; ; n++ {
		rest = strings.TrimSpace(rest)
		if rest == "" {
			break
		}

		var cert ImportCertificate
		var err error
		switch {
		case strings.HasPrefix(rest, "{"):
			cert, rest, err = parseCSVCertificateJSON(rest)
		case strings.HasPrefix(rest, "-----BEGIN "):
			cert, rest, err = parseCSVCertificatePEM(rest)
		default:
			err = errors.New("is neither a PEM certificate nor a JSON object")
		}
		if err != nil {
			return certs, fmt.Errorf("certificate %d %w", n, err)
		}

		for i, other := range certs {
			if other.Serial == cert.Serial {
				return certs, fmt.Errorf("certificate %d has the same serial as certificate %d, and a device can't have two", n, i+1)
			}
		}
		certs = append(certs, cert)
	}
	return certs, nil
}

func parseCSVCertificatePEM(s string) (ImportCertificate, string, error) {
	block, rest := pem.Decode([]byte(s))
	// pem.Decode skips a block it can't read and returns the next one, which
	// would hide the broken one: only one block may have been consumed.
	consumed := s[:len(s)-len(rest)]
	if block == nil || strings.Count(consumed, "-----BEGIN ") != 1 {
		return ImportCertificate{}, "", errors.New("is not a complete PEM block")
	}
	if block.Type != "CERTIFICATE" {
		return ImportCertificate{}, "", fmt.Errorf("is a PEM %s, not a CERTIFICATE", block.Type)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ImportCertificate{}, "", fmt.Errorf("is not a valid X.509 certificate: %v", err)
	}
	// NervesHub requires a certificate's authority key identifier, to find
	// the signer CA by.
	if len(cert.AuthorityKeyId) == 0 {
		return ImportCertificate{}, "", errors.New("has no authority key identifier, which NervesHub requires")
	}
	return ImportCertificate{
		Serial:               cert.SerialNumber.String(),
		Subject:              cert.Subject.String(),
		NotAfter:             cert.NotAfter.UTC(),
		Fingerprint:          CertificateFingerprint(cert.Raw),
		PublicKeyFingerprint: CertificateFingerprint(cert.RawSubjectPublicKeyInfo),
	}, string(rest), nil
}

// exportedCertificate is the JSON an export writes for a certificate whose
// DER NervesHub never stored: a device that last connected before it kept
// them. Importing it registers the certificate's details, and NervesHub
// stores the DER when the device next connects with it.
type exportedCertificate struct {
	Serial    *string `json:"serial"`
	AKI       *string `json:"aki"`
	SKI       *string `json:"ski"`
	NotBefore *string `json:"not_before"`
	NotAfter  *string `json:"not_after"`
}

func parseCSVCertificateJSON(s string) (ImportCertificate, string, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil || firstByte(raw) != '{' {
		return ImportCertificate{}, "", errors.New("is not a valid JSON object")
	}
	rest := s[dec.InputOffset():]

	var c exportedCertificate
	if err := json.Unmarshal(raw, &c); err != nil {
		return ImportCertificate{}, "", errors.New("has a field that isn't a string")
	}
	switch {
	case c.Serial == nil || strings.TrimSpace(*c.Serial) == "":
		return ImportCertificate{}, "", errors.New("has no serial")
	case c.AKI == nil || *c.AKI == "":
		return ImportCertificate{}, "", errors.New("has no aki (authority key identifier), which NervesHub requires")
	case !isHex(*c.AKI):
		return ImportCertificate{}, "", errors.New("has an aki that isn't hex")
	case c.SKI != nil && *c.SKI != "" && !isHex(*c.SKI):
		return ImportCertificate{}, "", errors.New("has an ski that isn't hex")
	}
	if _, err := parseCertTime("not_before", c.NotBefore); err != nil {
		return ImportCertificate{}, "", err
	}
	notAfter, err := parseCertTime("not_after", c.NotAfter)
	if err != nil {
		return ImportCertificate{}, "", err
	}
	return ImportCertificate{Serial: *c.Serial, NotAfter: notAfter}, rest, nil
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

// parseCertTime reads a certificate's validity time from an exported JSON
// certificate, as NervesHub writes them: ISO 8601 in UTC.
func parseCertTime(name string, s *string) (time.Time, error) {
	if s == nil || *s == "" {
		return time.Time{}, fmt.Errorf("has no %s", name)
	}
	t, err := time.Parse(time.RFC3339, *s)
	if err != nil {
		return time.Time{}, fmt.Errorf("has a %s, %q, that isn't an ISO 8601 timestamp", name, *s)
	}
	return t.UTC(), nil
}
