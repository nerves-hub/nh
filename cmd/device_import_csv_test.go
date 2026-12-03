package cmd

import (
	"encoding/csv"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nerves-hub/nh/internal/pki"
)

// writeDeviceCSV writes a device CSV like nh device export's, with a
// certificate for each identifier, and returns its path and bytes. ext names
// the file's extension.
func writeDeviceCSV(t *testing.T, ext string, identifiers ...string) (string, []byte) {
	t.Helper()
	caKey, caCert, err := pki.GenerateCA("acme", "Test Signer", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("identifier,description,tags,product,org,certificates\r\n")
	for _, id := range identifiers {
		_, certPEM, err := pki.SignDeviceCertificate(caCert, caKey, "acme", id, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if block, _ := pem.Decode(certPEM); block == nil {
			t.Fatal("no PEM")
		}
		b.WriteString(id + ",\"A \"\"quoted\"\" note\",\"prod,eu\",thermostat,acme,\"" + string(certPEM) + "\n\"\r\n")
	}
	path := filepath.Join(t.TempDir(), "devices"+ext)
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, []byte(b.String())
}

func TestDeviceImportCSVDryRun(t *testing.T) {
	path, _ := writeDeviceCSV(t, ".csv", "SN0001", "SN0002")

	out, err := execCmd(t, "", "device", "import", path, "--dry-run", "--data-dir", t.TempDir())
	if err != nil {
		t.Fatalf("Execute: %v\n%s", err, out)
	}
	for _, want := range []string{"ROW", "IDENTIFIER", "TAGS", "CERTIFICATES", "SN0001", "prod,eu", "No problems found in 2 devices. Dry run: nothing was sent."} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// Without a .csv extension the format is read from the content.
func TestDeviceImportCSVFormatDetection(t *testing.T) {
	_, data := writeDeviceCSV(t, ".csv", "SN0001")
	out, err := execCmd(t, string(data), "device", "import", "-", "--dry-run", "-o", "json", "--data-dir", t.TempDir())
	if err != nil {
		t.Fatalf("Execute: %v\n%s", err, out)
	}
	var got struct {
		Format string `json:"format"`
		Rows   []struct {
			Identifier   string   `json:"identifier"`
			Description  string   `json:"description"`
			Tags         []string `json:"tags"`
			Certificates []struct {
				Serial string `json:"serial"`
			} `json:"certificates"`
		} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got.Format != "csv" || len(got.Rows) != 1 || got.Rows[0].Description != `A "quoted" note` ||
		strings.Join(got.Rows[0].Tags, ",") != "prod,eu" || len(got.Rows[0].Certificates) != 1 {
		t.Errorf("result: %+v", got)
	}

	// --format overrides the extension.
	path, _ := writeDeviceCSV(t, ".csv", "SN0001")
	_, err = execCmd(t, "", "device", "import", path, "--dry-run", "--format", "microchip_trust_and_go", "--data-dir", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "not a Trust&Go manifest") {
		t.Errorf("want the Trust&Go parser's error, got %v", err)
	}
	_, err = execCmd(t, "", "device", "import", path, "--dry-run", "--format", "xlsx", "--data-dir", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), `invalid --format "xlsx": use csv or microchip_trust_and_go`) {
		t.Errorf("want an invalid --format error, got %v", err)
	}
}

func TestDeviceImportCSVProblems(t *testing.T) {
	dir := t.TempDir()
	unknown := filepath.Join(dir, "unknown.csv")
	rows := filepath.Join(dir, "rows.csv")
	if err := os.WriteFile(unknown, []byte("identifier,location\nSN1,x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rows, []byte("identifier,tags\nSN1,prod\n,lab\nSN1,\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := execCmd(t, "", "device", "import", unknown, "--dry-run", "--data-dir", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), `column NervesHub doesn't import, "location"`) {
		t.Errorf("want an unknown column error, got %v", err)
	}

	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	out, err := execCmd(t, "", "device", "import", rows,
		"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok")
	if err == nil || err.Error() != "2 of 3 rows have problems: nothing was sent" {
		t.Fatalf("want a problems error, got %v", err)
	}
	if called {
		t.Error("a file with problems must not be sent")
	}
	for _, want := range []string{"error: identifier is empty", "error: identifier SN1 is already used by row 1", "2 of 3 rows would not import"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// csvImportServer answers like a NervesHub with the export: the support
// probe gets 422, and the import gets importStatus and importBody. It
// records the import request.
func csvImportServer(t *testing.T, importStatus int, importBody string, rec *recordedImport) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/devices/export"):
			rec.probes++
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"errors":{"detail":"filters[nh_support_probe] is not a device filter."}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/devices/import"):
			rec.imports++
			rec.contentType, rec.format, rec.tags = r.Header.Get("Content-Type"), r.Header.Get("Format"), r.Header.Get("Tags")
			b, _ := io.ReadAll(r.Body)
			rec.body = string(b)
			w.WriteHeader(importStatus)
			_, _ = w.Write([]byte(importBody))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type recordedImport struct {
	probes, imports           int
	contentType, format, tags string
	body                      string
}

func TestDeviceImportCSV(t *testing.T) {
	path, data := writeDeviceCSV(t, ".csv", "SN0001", "SN0002")
	rec := &recordedImport{}
	srv := csvImportServer(t, http.StatusCreated, "", rec)

	out, err := execCmd(t, "", "device", "import", path, "--tag", "batch-7",
		"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok")
	if err != nil {
		t.Fatalf("Execute: %v\n%s", err, out)
	}
	if rec.probes != 1 || rec.imports != 1 {
		t.Errorf("want one probe and one import, got %d and %d", rec.probes, rec.imports)
	}
	if rec.contentType != "text/csv" || rec.format != "csv" || rec.tags != "batch-7" {
		t.Errorf("headers: content-type %q, format %q, tags %q", rec.contentType, rec.format, rec.tags)
	}
	if rec.body != string(data) {
		t.Errorf("the CSV should be sent unchanged, got:\n%s", rec.body)
	}
	if !strings.Contains(out, "Queued 2 devices for import into acme/thermostat, adding tags batch-7 to each.") {
		t.Errorf("output:\n%s", out)
	}
}

func TestDeviceImportCSVServerProblems(t *testing.T) {
	path, _ := writeDeviceCSV(t, ".csv", "SN0001")
	rec := &recordedImport{}
	srv := csvImportServer(t, http.StatusUnprocessableEntity,
		`{"errors":{"entries[0].certificates":["certificate 1 is not a valid certificate"]}}`, rec)

	_, err := execCmd(t, "", "device", "import", path,
		"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok")
	if err == nil || !strings.Contains(err.Error(), "entries[0].certificates: certificate 1 is not a valid certificate") {
		t.Errorf("want the server's problems, got %v", err)
	}
}

// NervesHub v2.5.4 and earlier would take the CSV with 201 and drop it, so
// nh refuses to send it there.
func TestDeviceImportCSVOldServer(t *testing.T) {
	path, _ := writeDeviceCSV(t, ".csv", "SN0001")
	imported := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/devices/export"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":{"detail":"Resource Not Found or Authorization Insufficient"}}`))
		case strings.HasSuffix(r.URL.Path, "/devices/import"):
			imported = true
			w.WriteHeader(http.StatusCreated)
		default:
			_, _ = w.Write([]byte(`{"data":{"name":"thermostat"}}`))
		}
	}))
	defer srv.Close()

	out, err := execCmd(t, "", "device", "import", path,
		"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok")
	if err == nil || !strings.Contains(err.Error(), "doesn't import the CSV nh device export writes (it needs a release newer than v2.5.4): nothing was sent") {
		t.Errorf("want an unsupported server error, got %v", err)
	}
	if imported || strings.Contains(out, "Queued") {
		t.Errorf("nothing should be sent; output:\n%s", out)
	}
}

// A server that has the export but refuses the format still gets the
// unsupported message rather than a bare 422.
func TestDeviceImportCSVFormatRefused(t *testing.T) {
	path, _ := writeDeviceCSV(t, ".csv", "SN0001")
	rec := &recordedImport{}
	srv := csvImportServer(t, http.StatusUnprocessableEntity, `{"errors":{"format":["must be one of: microchip_trust_and_go"]}}`, rec)

	_, err := execCmd(t, "", "device", "import", path,
		"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok")
	if err == nil || !strings.Contains(err.Error(), "doesn't import the CSV") {
		t.Errorf("want an unsupported server error, got %v", err)
	}
}

// What nh device export saves, nh device import reads back: the server's
// CSV, certificates and all, passes the import's checks unchanged.
func TestDeviceExportImportRoundTrip(t *testing.T) {
	caKey, caCert, err := pki.GenerateCA("acme", "Test Signer", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert := func(id string) string {
		_, p, err := pki.SignDeviceCertificate(caCert, caKey, "acme", id, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return string(p)
	}
	// As the server writes it: each certificate followed by a blank line, and
	// one whose DER was never stored as JSON.
	jsonCert := `{"aki":"0102AB","not_after":"2052-12-15T21:00:00Z","not_before":"2022-12-15T20:00:00Z","serial":"42","ski":null}`
	var b strings.Builder
	w := csv.NewWriter(&b)
	w.UseCRLF = true
	_ = w.WriteAll([][]string{
		{"identifier", "description", "tags", "product", "org", "certificates"},
		{"SN1", "Kitchen, north", "prod,eu", "thermostat", "acme", cert("SN1") + "\n" + cert("SN1") + "\n" + jsonCert + "\n"},
		{"SN2", "", "", "thermostat", "acme", ""},
	})
	srv := deviceExportServer(t, b.String(), nil)
	dest := filepath.Join(t.TempDir(), "devices.csv")

	if out, err := execCmd(t, "", "device", "export", "--include-certificates", "--file", dest,
		"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	out, err := execCmd(t, "", "device", "import", dest, "--dry-run", "-o", "json", "--data-dir", t.TempDir())
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	var got struct {
		Invalid int `json:"invalid"`
		Rows    []struct {
			Identifier   string   `json:"identifier"`
			Description  string   `json:"description"`
			Tags         []string `json:"tags"`
			Certificates []any    `json:"certificates"`
		} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got.Invalid != 0 || len(got.Rows) != 2 {
		t.Fatalf("result: %s", out)
	}
	r1, r2 := got.Rows[0], got.Rows[1]
	if r1.Identifier != "SN1" || r1.Description != "Kitchen, north" || strings.Join(r1.Tags, ",") != "prod,eu" || len(r1.Certificates) != 3 {
		t.Errorf("row 1: %+v", r1)
	}
	if r2.Identifier != "SN2" || r2.Tags != nil || r2.Certificates != nil {
		t.Errorf("row 2: %+v", r2)
	}
}
