package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/csv"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func certPEM(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// deviceCSV writes rows as RFC 4180 CSV, as NervesHub's export does.
func deviceCSV(t *testing.T, rows ...[]string) []byte {
	t.Helper()
	var b strings.Builder
	w := csv.NewWriter(&b)
	w.UseCRLF = true
	if err := w.WriteAll(rows); err != nil {
		t.Fatal(err)
	}
	return []byte(b.String())
}

// exportedJSONCert is how an export writes a certificate whose DER was never
// stored.
const exportedJSONCert = `{"aki":"0102AB","not_after":"2052-12-15T21:00:00Z","not_before":"2022-12-15T20:00:00Z","serial":"123456789101112","ski":null}`

func TestParseDeviceCSV(t *testing.T) {
	ca := newTestCA(t)
	pem1 := certPEM(ca.deviceCert(t, 10, "SN1", nil))
	pem2 := certPEM(ca.deviceCert(t, 11, "SN1", nil))
	pem3 := certPEM(ca.deviceCert(t, 12, "SN2", nil))

	data := deviceCSV(t,
		[]string{"identifier", "description", "tags", "product", "org", "certificates"},
		// Two PEMs and a JSON certificate, each followed by a blank line, as
		// the export separates them.
		[]string{"SN1", "Kitchen, \"north\" wall\nsecond line", "prod,eu", "thermostat", "acme", pem1 + "\n" + pem2 + "\n" + exportedJSONCert + "\n"},
		// Exports from before the blank line ran PEMs together.
		[]string{"SN2", "", "", "thermostat", "acme", pem3},
		[]string{" SN3 ", "", " lab , ,x ", "", "", ""},
	)
	m, err := ParseDeviceCSV(data)
	if err != nil {
		t.Fatalf("ParseDeviceCSV: %v", err)
	}
	if m.Format != DeviceImportFormatCSV || string(m.Raw) != string(data) || m.contentType() != "text/csv" {
		t.Errorf("manifest: format %q, content type %q, raw changed: %v", m.Format, m.contentType(), string(m.Raw) != string(data))
	}
	if bad := m.Invalid(); len(bad) != 0 {
		t.Fatalf("unexpected problems: %+v", bad)
	}
	if len(m.Rows) != 3 {
		t.Fatalf("rows: %+v", m.Rows)
	}

	r1 := m.Rows[0]
	if r1.Row != 1 || r1.Identifier != "SN1" || r1.Description != "Kitchen, \"north\" wall\nsecond line" ||
		strings.Join(r1.Tags, "|") != "prod|eu" || len(r1.Certificates) != 3 {
		t.Errorf("row 1: %+v", r1)
	}
	if c := r1.Certificates[0]; c.Serial != "10" || len(c.Fingerprint) != 40 || c.Subject != "CN=SN1" ||
		!c.NotAfter.Equal(time.Date(2030, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("row 1 PEM certificate: %+v", c)
	}
	if c := r1.Certificates[2]; c.Serial != "123456789101112" || c.Fingerprint != "" ||
		!c.NotAfter.Equal(time.Date(2052, 12, 15, 21, 0, 0, 0, time.UTC)) {
		t.Errorf("row 1 JSON certificate: %+v", c)
	}
	if r2 := m.Rows[1]; r2.Identifier != "SN2" || r2.Tags != nil || len(r2.Certificates) != 1 || r2.Certificates[0].Serial != "12" {
		t.Errorf("row 2: %+v", r2)
	}
	// Tags are cast as NervesHub casts them: trimmed, empty ones dropped.
	if r3 := m.Rows[2]; r3.Identifier != "SN3" || strings.Join(r3.Tags, "|") != "lab|x" || r3.Certificates != nil {
		t.Errorf("row 3: %+v", r3)
	}
}

func TestParseDeviceCSVColumns(t *testing.T) {
	// Only identifier is needed, in any position, and a header may be
	// padded with spaces and in any case.
	m, err := ParseDeviceCSV([]byte("Tags, IDENTIFIER\nprod,SN1\n"))
	if err != nil {
		t.Fatalf("ParseDeviceCSV: %v", err)
	}
	if r := m.Rows[0]; r.Identifier != "SN1" || strings.Join(r.Tags, ",") != "prod" || r.Error != "" {
		t.Errorf("row: %+v", r)
	}

	// A spreadsheet may add empty cells at the end of the header and rows,
	// even past the header's columns.
	m, err = ParseDeviceCSV([]byte("identifier,tags,,\nSN1,prod,, ,\nSN2,,,,,\n,,,,\n"))
	if err != nil {
		t.Fatalf("with empty cells at the end: %v", err)
	}
	if len(m.Rows) != 2 || len(m.Invalid()) != 0 || strings.Join(m.Rows[0].Tags, ",") != "prod" || m.Rows[1].Identifier != "SN2" {
		t.Errorf("with empty cells at the end: %+v", m.Rows)
	}

	// A spreadsheet's byte order mark is dropped from what is sent.
	m, err = ParseDeviceCSV([]byte("\xef\xbb\xbfidentifier\nSN1\n"))
	if err != nil {
		t.Fatalf("with BOM: %v", err)
	}
	if string(m.Raw) != "identifier\nSN1\n" || m.Rows[0].Identifier != "SN1" {
		t.Errorf("with BOM: raw %q, rows %+v", m.Raw, m.Rows)
	}
}

func TestParseDeviceCSVFileErrors(t *testing.T) {
	cases := []struct {
		name, data, want string
	}{
		{"empty", "", "the file is empty"},
		{"header only", "identifier,tags\r\n", "has a header row but no devices"},
		{"unknown column", "identifier,location\nSN1,x\n", `column NervesHub doesn't import, "location"`},
		{"no identifier", "description,tags\nx,y\n", "has no identifier column"},
		{"duplicate column", "identifier,tags,tags\nSN1,a,b\n", "names the tags column twice"},
		{"header of empty cells", ",,\nSN1,,\n", "has no identifier column"},
		{"blank column", "identifier,,tags\nSN1,,a\n", "column 2 of the header row has no name"},
		{"bad quoting", "identifier\n\"SN1\n", "not a valid CSV file"},
		{"bare quote", "identifier,description\nSN1,a \"b\" c\n", "not a valid CSV file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDeviceCSV([]byte(tc.data))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want error containing %q, got %v", tc.want, err)
			}
		})
	}

	big := make([]byte, MaxDeviceImportCSVBytes+1)
	if _, err := ParseDeviceCSV(big); err == nil || !strings.Contains(err.Error(), "split it into smaller files") {
		t.Errorf("too large: %v", err)
	}
}

// The server's limit counts devices, not the header or a spreadsheet's empty
// rows.
func TestParseDeviceCSVMaxEntries(t *testing.T) {
	var b strings.Builder
	b.WriteString("identifier,tags\n")
	for i := range MaxDeviceImportEntries {
		fmt.Fprintf(&b, "SN%d,lab\n", i)
	}
	b.WriteString(",\n")
	m, err := ParseDeviceCSV([]byte(b.String()))
	if err != nil || len(m.Rows) != MaxDeviceImportEntries || len(m.Invalid()) != 0 {
		t.Fatalf("a file at the limit should be fine, got %v", err)
	}

	b.WriteString("one-more,lab\nand-another,lab\n")
	_, err = ParseDeviceCSV([]byte(b.String()))
	if err == nil || !strings.Contains(err.Error(), "has 10002 devices, and NervesHub accepts at most 10000 in one import") {
		t.Errorf("want an error with the count, got %v", err)
	}
}

func TestParseDeviceCSVRowErrors(t *testing.T) {
	ca := newTestCA(t)
	good := certPEM(ca.deviceCert(t, 7, "SN7", nil))
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(9), NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	noAKIDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	broken := strings.Replace(good, "MII", "!!!", 1)

	cases := []struct {
		name, identifier, tags, certs, want string
	}{
		{"empty identifier", "  ", "prod", "", "identifier is empty"},
		{"tag with a space", "SN7", "prod,east coast", "", `tag "east coast": tags cannot contain spaces`},
		{"not a certificate", "SN7", "", "hello", "certificate 1 is neither a PEM certificate nor a JSON object"},
		{"second not a certificate", "SN7", "", good + "\nhello", "certificate 2 is neither"},
		{"key, not certificate", "SN7", "", "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n", "certificate 1 is a PEM PRIVATE KEY, not a CERTIFICATE"},
		{"unterminated PEM", "SN7", "", "-----BEGIN CERTIFICATE-----\nAAAA\n", "certificate 1 is not a complete PEM block"},
		{"broken PEM hides behind a good one", "SN7", "", broken + good, "certificate 1 is not a complete PEM block"},
		{"not X.509", "SN7", "", "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n", "certificate 1 is not a valid X.509 certificate"},
		{"no AKI", "SN7", "", certPEM(noAKIDER), "certificate 1 has no authority key identifier"},
		{"same certificate twice", "SN7", "", good + "\n" + good, "certificate 2 has the same serial as certificate 1"},
		{"JSON not an object", "SN7", "", `{"serial":`, "certificate 1 is not a valid JSON object"},
		{"JSON without serial", "SN7", "", `{"aki":"01","not_before":"2022-12-15T20:00:00Z","not_after":"2052-12-15T21:00:00Z"}`, "certificate 1 has no serial"},
		{"JSON without aki", "SN7", "", `{"serial":"1","not_before":"2022-12-15T20:00:00Z","not_after":"2052-12-15T21:00:00Z"}`, "certificate 1 has no aki"},
		{"JSON aki not hex", "SN7", "", `{"serial":"1","aki":"zz","not_before":"2022-12-15T20:00:00Z","not_after":"2052-12-15T21:00:00Z"}`, "has an aki that isn't hex"},
		{"JSON bad time", "SN7", "", `{"serial":"1","aki":"01","not_before":"yesterday","not_after":"2052-12-15T21:00:00Z"}`, `has a not_before, "yesterday", that isn't an ISO 8601 timestamp`},
		{"JSON no not_after", "SN7", "", `{"serial":"1","aki":"01","not_before":"2022-12-15T20:00:00Z"}`, "has no not_after"},
		{"JSON serial a number", "SN7", "", `{"serial":1,"aki":"01","not_before":"2022-12-15T20:00:00Z","not_after":"2052-12-15T21:00:00Z"}`, "has a field that isn't a string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := ParseDeviceCSV(deviceCSV(t, []string{"identifier", "tags", "certificates"}, []string{tc.identifier, tc.tags, tc.certs}))
			if err != nil {
				t.Fatalf("ParseDeviceCSV: %v", err)
			}
			if got := m.Rows[0].Error; !strings.Contains(got, tc.want) {
				t.Errorf("want row error containing %q, got %q", tc.want, got)
			}
		})
	}

	// A row with more fields than the header has columns is reported on its
	// row. One with fewer reads the missing ones as empty, as NervesHub does,
	// and a row of empty cells is skipped.
	m, err := ParseDeviceCSV([]byte("identifier,tags\nSN1\nSN2,a,b\n , \nSN3,c\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Rows) != 3 {
		t.Fatalf("want 3 rows, the blank one skipped: %+v", m.Rows)
	}
	if m.Rows[0].Error != "" || len(m.Rows[0].Tags) != 0 {
		t.Errorf("short row: %+v", m.Rows[0])
	}
	if m.Rows[1].Error != "the row has 3 fields, but the header row has 2 columns" || m.Rows[2].Error != "" {
		t.Errorf("field counts: %+v", m.Rows)
	}
}

func TestParseDeviceCSVDuplicates(t *testing.T) {
	ca := newTestCA(t)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	shared := certPEM(ca.deviceCert(t, 1, "A", nil))
	sameKey1 := certPEM(ca.deviceCert(t, 2, "B", key))
	sameKey2 := certPEM(ca.deviceCert(t, 3, "C", key))

	m, err := ParseDeviceCSV(deviceCSV(t,
		[]string{"identifier", "certificates"},
		[]string{"SN1", shared},
		[]string{"SN1", ""},
		[]string{"SN2", shared},
		[]string{"SN3", sameKey1},
		[]string{"SN4", sameKey2},
		// JSON certificates have no fingerprint to compare.
		[]string{"SN5", exportedJSONCert},
		[]string{"SN6", exportedJSONCert},
	))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"",
		"identifier SN1 is already used by row 1",
		"the certificate is already used by row 1",
		"",
		"the certificate's public key is already used by row 4",
		"",
		"",
	}
	for i, w := range want {
		if got := m.Rows[i].Error; got != w {
			t.Errorf("row %d: want %q, got %q", i+1, w, got)
		}
	}
}

func TestImportDevicesCSV(t *testing.T) {
	data := []byte("identifier,tags\nSN1,prod\n")
	m, err := ParseDeviceCSV(data)
	if err != nil {
		t.Fatal(err)
	}

	var gotCT, gotFormat, gotTags string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT, gotFormat, gotTags = r.Header.Get("Content-Type"), r.Header.Get("Format"), r.Header.Get("Tags")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	if err := newTestClient(t, srv).ImportDevices(context.Background(), "acme", "p", m, []string{"batch-7"}); err != nil {
		t.Fatalf("ImportDevices: %v", err)
	}
	if gotCT != "text/csv" || gotFormat != "csv" || gotTags != "batch-7" {
		t.Errorf("headers: content-type %q, format %q, tags %q", gotCT, gotFormat, gotTags)
	}
	if string(gotBody) != string(data) {
		t.Errorf("the CSV should be sent as it is, got %q", gotBody)
	}
}
