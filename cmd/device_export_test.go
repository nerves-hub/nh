package cmd

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A CSV like the server's export, with a certificates cell spanning lines.
const exportedDevices = "identifier,description,tags,product,org,certificates\r\n" +
	"SN1,\"Kitchen\nnorth wall\",\"prod,eu\",thermostat,acme,\"-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n\n\"\r\n" +
	"SN2,,,thermostat,acme,\r\n"

// deviceExportServer answers the export with body as CSV, recording the
// query, and the product lookup with 200.
func deviceExportServer(t *testing.T, body string, got *url.Values) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/devices/export") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"name":"thermostat"}}`))
			return
		}
		if got != nil {
			*got = r.URL.Query()
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDeviceExportStdout(t *testing.T) {
	var got url.Values
	srv := deviceExportServer(t, exportedDevices, &got)

	out, err := execCmd(t, "",
		"device", "export",
		"--org", "acme", "--product", "thermostat",
		"--filter", "tags:prod", "--query", ` connection = "connected" `, "--sort", "identifier:desc",
		"--include-certificates",
		"--uri", srv.URL, "--token", "tok",
	)
	if err != nil {
		t.Fatalf("Execute: %v\n%s", err, out)
	}
	// The CSV is the whole output, unchanged.
	if out != exportedDevices {
		t.Errorf("output should be the CSV as sent, got:\n%q", out)
	}
	want := url.Values{
		"filters[tags]":           {"prod"},
		"filters[advanced_query]": {`connection = "connected"`},
		"sort":                    {"identifier"},
		"sort_direction":          {"desc"},
		"include_certificates":    {"true"},
	}
	if got.Encode() != want.Encode() {
		t.Errorf("query: want %s, got %s", want.Encode(), got.Encode())
	}
}

func TestDeviceExportStdoutIgnoresJSONOutput(t *testing.T) {
	var got url.Values
	srv := deviceExportServer(t, exportedDevices, &got)

	out, err := execCmd(t, "", "device", "export", "-o", "json", "--file", "-",
		"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out != exportedDevices {
		t.Errorf("standard output gets the CSV whatever -o says, got:\n%q", out)
	}
	if _, ok := got["include_certificates"]; ok {
		t.Errorf("include_certificates should be left out unless asked for: %s", got.Encode())
	}
}

func TestDeviceExportFile(t *testing.T) {
	srv := deviceExportServer(t, exportedDevices, nil)
	dest := filepath.Join(t.TempDir(), "devices.csv")

	out, err := execCmd(t, "", "device", "export", "--file", dest,
		"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok")
	if err != nil {
		t.Fatalf("Execute: %v\n%s", err, out)
	}
	data, err := os.ReadFile(dest)
	if err != nil || string(data) != exportedDevices {
		t.Fatalf("file: %v\n%q", err, data)
	}
	// Rows are counted as CSV, so a cell spanning lines is one device.
	if want := "Exported 2 devices from acme/thermostat to " + dest + "\n"; out != want {
		t.Errorf("want %q, got %q", want, out)
	}

	out, err = execCmd(t, "", "device", "export", "-f", dest, "-o", "json", "--include-certificates",
		"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok")
	if err != nil {
		t.Fatalf("Execute: %v\n%s", err, out)
	}
	var result deviceExportResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if result != (deviceExportResult{Org: "acme", Product: "thermostat", File: dest, Devices: 2, IncludeCertificates: true}) {
		t.Errorf("result: %+v", result)
	}
}

// A failed export leaves no file behind, and an existing one untouched.
func TestDeviceExportFileFailure(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "devices.csv")
	if err := os.WriteFile(dest, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The connection drops halfway through the export.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/csv")
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte("identifier\nSN1\n"))
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.(*net.TCPConn).SetLinger(0)
			conn.Close()
		}
	}))
	defer srv.Close()

	_, err := execCmd(t, "", "device", "export", "--file", dest,
		"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok")
	if err == nil {
		t.Fatal("want an error for a truncated export")
	}
	if data, _ := os.ReadFile(dest); string(data) != "old" {
		t.Errorf("the existing file should be untouched, got %q", data)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("a temporary file was left behind: %v", entries)
	}
}

func TestDeviceExportServerErrors(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{"invalid filter", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"errors":{"detail":"invalid advanced query: unknown column (at character 0)"}}`))
		}, "api: 422: invalid advanced query"},
		{"old server", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/devices/export") {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"errors":{"detail":"Resource Not Found or Authorization Insufficient"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"name":"thermostat"}}`))
		}, "doesn't support device export (it needs a release newer than v2.5.4)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			dest := filepath.Join(t.TempDir(), "devices.csv")
			_, err := execCmd(t, "", "device", "export", "--file", dest,
				"--org", "acme", "--product", "thermostat", "--uri", srv.URL, "--token", "tok")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want error containing %q, got %v", tc.want, err)
			}
			if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
				t.Errorf("no file should be written: %v", statErr)
			}
		})
	}
}

// Flags are checked before anything is sent, as for nh device list.
func TestDeviceExportFlagErrors(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"devices.csv"}, "takes no arguments, got \"devices.csv\": write to a file with --file devices.csv"},
		{[]string{"--filter", "colour:red"}, `unknown --filter key "colour"`},
		{[]string{"--sort", "name"}, `invalid --sort "name"`},
		{[]string{"--query", " "}, "leave out --query to export every device"},
		{[]string{"--query", "x", "--filter", "advanced_query:y"}, "are the same filter"},
	}
	for _, tc := range cases {
		args := append([]string{"device", "export", "--org", "acme", "--product", "thermostat", "--uri", "http://127.0.0.1:1", "--token", "tok"}, tc.args...)
		_, err := execCmd(t, "", args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: want error containing %q, got %v", tc.args, tc.want, err)
		}
	}
}
