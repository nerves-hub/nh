package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const exportCSV = "identifier,description,tags,product,org\r\nSN1,,\"prod,eu\",thermostat,acme\r\n"

// exportServer answers GET .../devices/export with handler, and the product
// lookup with productStatus.
func exportServer(t *testing.T, productStatus int, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/devices/export") {
			handler(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(productStatus)
		if productStatus == http.StatusOK {
			_, _ = w.Write([]byte(`{"data":{"name":"thermostat"}}`))
		} else {
			_, _ = w.Write([]byte(`{"errors":{"detail":"Resource Not Found or Authorization Insufficient"}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func notFound(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"errors":{"detail":"Resource Not Found or Authorization Insufficient"}}`))
}

func TestExportDevices(t *testing.T) {
	var gotPath, gotAccept, gotAuth string
	var gotQuery url.Values
	srv := exportServer(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.Query()
		gotAccept, gotAuth = r.Header.Get("Accept"), r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="thermostat-devices.csv"`)
		_, _ = w.Write([]byte(exportCSV))
	})
	c := newTestClient(t, srv)

	var out bytes.Buffer
	var read int64
	err := c.ExportDevices(context.Background(), "acme", "thermo stat", ExportDevicesOptions{
		Sort:                "identifier",
		SortDirection:       "desc",
		Query:               `tags contains "prod"`,
		Filters:             map[string]string{"connection": "connected"},
		IncludeCertificates: true,
	}, &out, func(n, _ int64) { read = n })
	if err != nil {
		t.Fatalf("ExportDevices: %v", err)
	}
	if out.String() != exportCSV || read != int64(len(exportCSV)) {
		t.Errorf("body %q, progress %d", out.String(), read)
	}
	if gotPath != "/api/orgs/acme/products/thermo stat/devices/export" || gotAccept != "text/csv, application/json;q=0.9" || gotAuth != "Bearer tok-123" {
		t.Errorf("request: path %q, accept %q, auth %q", gotPath, gotAccept, gotAuth)
	}
	want := url.Values{
		"sort":                    {"identifier"},
		"sort_direction":          {"desc"},
		"filters[advanced_query]": {`tags contains "prod"`},
		"filters[connection]":     {"connected"},
		"include_certificates":    {"true"},
	}
	if gotQuery.Encode() != want.Encode() {
		t.Errorf("query: want %s, got %s", want.Encode(), gotQuery.Encode())
	}

	// Without certificates the parameter is left out, for the server's
	// default.
	out.Reset()
	if err := c.ExportDevices(context.Background(), "acme", "p", ExportDevicesOptions{}, &out, nil); err != nil {
		t.Fatal(err)
	}
	if len(gotQuery) != 0 {
		t.Errorf("query without options: %s", gotQuery.Encode())
	}
}

func TestExportDevicesErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("422", func(t *testing.T) {
		srv := exportServer(t, http.StatusOK, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"errors":{"detail":"filters[colour] is not a device filter."}}`))
		})
		var apiErr *APIError
		err := newTestClient(t, srv).ExportDevices(ctx, "acme", "p", ExportDevicesOptions{}, &bytes.Buffer{}, nil)
		if !errors.As(err, &apiErr) || apiErr.StatusCode != 422 || !strings.Contains(err.Error(), "is not a device filter") {
			t.Errorf("want the 422 detail, got %v", err)
		}
	})

	// v2.5.4 and earlier route the path to the device named "export".
	t.Run("old server, no such device", func(t *testing.T) {
		srv := exportServer(t, http.StatusOK, notFound)
		err := newTestClient(t, srv).ExportDevices(ctx, "acme", "p", ExportDevicesOptions{}, &bytes.Buffer{}, nil)
		if !errors.Is(err, ErrDeviceExportUnsupported) {
			t.Errorf("want ErrDeviceExportUnsupported, got %v", err)
		}
	})

	t.Run("old server, a device named export", func(t *testing.T) {
		srv := exportServer(t, http.StatusOK, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"data":{"identifier":"export"}}`))
		})
		var out bytes.Buffer
		err := newTestClient(t, srv).ExportDevices(ctx, "acme", "p", ExportDevicesOptions{}, &out, nil)
		if !errors.Is(err, ErrDeviceExportUnsupported) || !strings.Contains(err.Error(), "answered with application/json rather than CSV") {
			t.Errorf("want ErrDeviceExportUnsupported naming the content type, got %v", err)
		}
		if out.Len() != 0 {
			t.Errorf("nothing should be written, got %q", out.String())
		}
	})

	// The same 404 means a missing product on any server.
	t.Run("product not found", func(t *testing.T) {
		srv := exportServer(t, http.StatusNotFound, notFound)
		var apiErr *APIError
		err := newTestClient(t, srv).ExportDevices(ctx, "acme", "nope", ExportDevicesOptions{}, &bytes.Buffer{}, nil)
		if errors.Is(err, ErrDeviceExportUnsupported) || !errors.As(err, &apiErr) || apiErr.StatusCode != 404 {
			t.Errorf("want the 404, got %v", err)
		}
	})

	t.Run("missing scope", func(t *testing.T) {
		c := newTestClient(t, exportServer(t, http.StatusOK, notFound))
		if err := c.ExportDevices(ctx, "", "p", ExportDevicesOptions{}, &bytes.Buffer{}, nil); err == nil {
			t.Error("missing org should error")
		}
		if err := c.ExportDevices(ctx, "acme", "", ExportDevicesOptions{}, &bytes.Buffer{}, nil); err == nil {
			t.Error("missing product should error")
		}
	})
}

func TestSupportsDeviceExport(t *testing.T) {
	csvOK := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/csv")
		_, _ = w.Write([]byte(exportCSV))
	}
	jsonDevice := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"identifier":"export"}}`))
	}
	refused := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("filters["+deviceExportProbeFilter+"]") != "x" {
			t.Errorf("probe query: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"errors":{"detail":"filters[nh_support_probe] is not a device filter."}}`))
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}

	cases := []struct {
		name          string
		productStatus int
		handler       http.HandlerFunc
		want          bool
		wantErr       string
	}{
		{"refuses the probe", http.StatusOK, refused, true, ""},
		{"streams anyway", http.StatusOK, csvOK, true, ""},
		{"old server, no such device", http.StatusOK, notFound, false, ""},
		{"old server, a device named export", http.StatusOK, jsonDevice, false, ""},
		{"product not found", http.StatusNotFound, notFound, false, "404"},
		{"unauthorized", http.StatusOK, status(http.StatusUnauthorized), false, "401"},
		{"proxy error", http.StatusOK, status(http.StatusBadGateway), false, "502"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := exportServer(t, tc.productStatus, tc.handler)
			got, err := newTestClient(t, srv).SupportsDeviceExport(context.Background(), "acme", "p")
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("want error containing %q, got %v", tc.wantErr, err)
			case got != tc.want:
				t.Errorf("want %v, got %v", tc.want, got)
			}
		})
	}
}
