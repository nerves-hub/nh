package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const (
	testProductPath = "/api/orgs/acme/products/thermostat"
	testErrorsPath  = testProductPath + "/errors"

	errorGroupFields = `"id":12,"status":"unresolved","kind":"error","source":"logger","reason":"** (RuntimeError) boom",
		"top_frame":{"module":"MyApp.Worker","function":"run/0","file":"worker.ex","line":3},"occurrence_count":3,
		"first_seen_at":"2026-08-16T09:14:00.123456Z","last_seen_at":"2026-08-18T11:02:31.000000Z",
		"first_seen_firmware":{"uuid":"fw-1","version":"1.2.0"},"last_seen_firmware":{"uuid":"fw-gone","version":null},
		"resolved_at":null,"resolved_in_firmware":null,"regressed_at":null,"muted_at":null`
	errorOccurrenceJSON = `{"timestamp":"2026-08-18T11:02:31.000000Z","device_identifier":null,"kind":"error",
		"source":"logger","reason":"** (RuntimeError) boom","message":"CRASH REPORT",
		"frames":[{"module":"MyApp.Worker","function":"run/0","file":"worker.ex","line":3},
			{"module":null,"function":null,"file":null,"line":null}],
		"context":{"free_heap":"42000"},"firmware":null,"truncated":true}`
)

// fakeErrorServer answers the GET paths in routes and gives anything else
// NervesHub's 404. It records the URLs asked for.
func fakeErrorServer(t *testing.T, routes map[string]string) (*Client, *[]*url.URL) {
	t.Helper()
	var urls []*url.URL
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		urls = append(urls, r.URL)
		w.Header().Set("Content-Type", "application/json")
		body, ok := routes[r.URL.Path]
		if !ok || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			body = notFoundBody
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return newTestClient(t, srv), &urls
}

func TestListErrorGroups(t *testing.T) {
	c, urls := fakeErrorServer(t, map[string]string{
		testErrorsPath: `{"data":[{` + errorGroupFields + `}],
			"pagination":{"page_number":2,"page_size":10,"total_entries":11,"total_pages":2}}`,
	})

	got, err := c.ListErrorGroups(context.Background(), "acme", "thermostat", ListErrorGroupsOptions{
		Status: "unresolved", Search: " boom ", Firmware: "1.2.0", Sort: "count", Page: 2, PageSize: 10,
	})
	if err != nil {
		t.Fatalf("ListErrorGroups: %v", err)
	}

	want := url.Values{
		"status": {"unresolved"}, "search": {"boom"}, "firmware": {"1.2.0"}, "sort": {"count"},
		"pagination[page]": {"2"}, "pagination[page_size]": {"10"},
	}
	if q := (*urls)[0].Query(); q.Encode() != want.Encode() {
		t.Errorf("query = %v, want %v", q, want)
	}
	if p := got.Pagination; p == nil || p.Page != 2 || p.TotalPages != 2 || p.TotalCount != 11 {
		t.Errorf("pagination: %+v", p)
	}
	if len(got.Errors) != 1 {
		t.Fatalf("errors: %+v", got.Errors)
	}
	e := got.Errors[0]
	if e.ID != 12 || e.Status != "unresolved" || e.OccurrenceCount != 3 || *e.TopFrame.Module != "MyApp.Worker" ||
		*e.TopFrame.Line != 3 || *e.FirstSeenFirmware.Version != "1.2.0" || e.LastSeenAt.IsZero() {
		t.Errorf("error: %+v", e)
	}
	if e.LastSeenFirmware.UUID != "fw-gone" || e.LastSeenFirmware.Version != nil {
		t.Errorf("a deleted firmware keeps its UUID and has no version: %+v", e.LastSeenFirmware)
	}
	if e.ResolvedAt != nil || e.ResolvedInFirmware != nil || e.RegressedAt != nil || e.MutedAt != nil {
		t.Errorf("nulls should decode as nil: %+v", e)
	}
}

func TestListErrorGroupsOmitsUnsetOptions(t *testing.T) {
	c, urls := fakeErrorServer(t, map[string]string{testErrorsPath: `{"data":[]}`})
	if _, err := c.ListErrorGroups(context.Background(), "acme", "thermostat", ListErrorGroupsOptions{}); err != nil {
		t.Fatalf("ListErrorGroups: %v", err)
	}
	if q := (*urls)[0].RawQuery; q != "" {
		t.Errorf("no query expected, got %q", q)
	}
}

func TestGetErrorGroup(t *testing.T) {
	c, _ := fakeErrorServer(t, map[string]string{
		testErrorsPath + "/12": `{"data":{` + errorGroupFields + `,"affected_device_count":2,
			"affected_devices":[{"identifier":"dev1","occurrence_count":3,"last_seen_at":"2026-08-18T11:02:31Z"}],
			"latest_occurrence":` + errorOccurrenceJSON + `}}`,
		testErrorsPath + "/13": `{"data":{"id":13,"affected_device_count":0,"affected_devices":[],"latest_occurrence":null}}`,
	})

	e, err := c.GetErrorGroup(context.Background(), "acme", "thermostat", 12)
	if err != nil {
		t.Fatalf("GetErrorGroup: %v", err)
	}
	if e.ID != 12 || e.AffectedDeviceCount != 2 || len(e.AffectedDevices) != 1 || e.AffectedDevices[0].Identifier != "dev1" {
		t.Errorf("error: %+v", e)
	}
	o := e.LatestOccurrence
	if o == nil || o.DeviceIdentifier != nil || o.Firmware != nil || !o.Truncated || o.Context["free_heap"] != "42000" {
		t.Fatalf("latest occurrence: %+v", o)
	}
	if len(o.Frames) != 2 || *o.Frames[0].Function != "run/0" || o.Frames[1] != (ErrorFrame{}) {
		t.Errorf("frames: %+v", o.Frames)
	}

	e, err = c.GetErrorGroup(context.Background(), "acme", "thermostat", 13)
	if err != nil || e.LatestOccurrence != nil {
		t.Errorf("null latest_occurrence: %+v, %v", e, err)
	}
}

func TestListErrorOccurrences(t *testing.T) {
	c, urls := fakeErrorServer(t, map[string]string{
		testErrorsPath + "/12/occurrences": `{"data":[` + errorOccurrenceJSON + `]}`,
	})

	got, err := c.ListErrorOccurrences(context.Background(), "acme", "thermostat", 12, ListErrorOccurrencesOptions{
		Limit: 50, Offset: 100, Before: "2026-08-19T00:00:00Z",
	})
	if err != nil || len(got) != 1 || got[0].Message != "CRASH REPORT" {
		t.Fatalf("ListErrorOccurrences: %+v, %v", got, err)
	}
	want := url.Values{"limit": {"50"}, "offset": {"100"}, "before": {"2026-08-19T00:00:00Z"}}
	if q := (*urls)[0].Query(); q.Encode() != want.Encode() {
		t.Errorf("query = %v, want %v", q, want)
	}
}

// Every method explains a 404 the same way: the server's answer is one body
// for a missing route, product or error.
func TestErrorNotFoundExplained(t *testing.T) {
	calls := map[string]func(*Client) error{
		"list": func(c *Client) error {
			_, err := c.ListErrorGroups(context.Background(), "acme", "thermostat", ListErrorGroupsOptions{})
			return err
		},
		"show": func(c *Client) error {
			_, err := c.GetErrorGroup(context.Background(), "acme", "thermostat", 99)
			return err
		},
		"occurrences": func(c *Client) error {
			_, err := c.ListErrorOccurrences(context.Background(), "acme", "thermostat", 99, ListErrorOccurrencesOptions{})
			return err
		},
	}
	product := `{"data":{"name":"thermostat"}}`

	for name, call := range calls {
		t.Run(name+" on an old server", func(t *testing.T) {
			c, _ := fakeErrorServer(t, map[string]string{testProductPath: product})
			err := call(c)
			if !errors.Is(err, ErrErrorsUnsupported) || !strings.Contains(err.Error(), "newer than v2.6.1") {
				t.Errorf("err = %v", err)
			}
		})
		t.Run(name+" with no such product", func(t *testing.T) {
			c, _ := fakeErrorServer(t, nil)
			err := call(c)
			if !isNotFound(err) || !strings.Contains(err.Error(), "product acme/thermostat not found") {
				t.Errorf("err = %v", err)
			}
		})
		if name == "list" {
			continue
		}
		t.Run(name+" with no such error", func(t *testing.T) {
			c, _ := fakeErrorServer(t, map[string]string{testProductPath: product, testErrorsPath: `{"data":[]}`})
			err := call(c)
			if !isNotFound(err) || !strings.Contains(err.Error(), "error 99 not found in acme/thermostat") {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// Only a 404 is explained: other refusals are passed on without more requests.
func TestErrorOtherStatusesPassThrough(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusUnprocessableEntity, http.StatusNotImplemented} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"errors":{"detail":"the server's reason"}}`))
		}))
		_, err := newTestClient(t, srv).GetErrorGroup(context.Background(), "acme", "thermostat", 12)
		srv.Close()

		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != status || !strings.Contains(err.Error(), "the server's reason") {
			t.Errorf("%d: err = %v", status, err)
		}
		if calls != 1 {
			t.Errorf("%d: %d requests, want 1", status, calls)
		}
	}
}

func TestErrorMethodsValidate(t *testing.T) {
	c, urls := fakeErrorServer(t, nil)
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"org":     func() error { _, err := c.ListErrorGroups(ctx, "", "p", ListErrorGroupsOptions{}); return err },
		"product": func() error { _, err := c.GetErrorGroup(ctx, "o", "", 1); return err },
		"id":      func() error { _, err := c.GetErrorGroup(ctx, "o", "p", 0); return err },
		"status": func() error {
			_, err := c.ListErrorGroups(ctx, "o", "p", ListErrorGroupsOptions{Status: "open"})
			return err
		},
		"sort": func() error {
			_, err := c.ListErrorGroups(ctx, "o", "p", ListErrorGroupsOptions{Sort: "id"})
			return err
		},
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(*urls) != 0 {
		t.Errorf("nothing should be sent, got %v", *urls)
	}
}
