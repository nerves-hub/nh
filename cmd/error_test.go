package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const (
	errorProductPath = "/api/orgs/acme/products/thermostat"
	errorsPath       = errorProductPath + "/errors"

	errorListJSON = `{"data":[
		{"id":12,"status":"unresolved","kind":"error","source":"logger","reason":"** (RuntimeError) boom\n  second line",
		 "top_frame":{"module":"MyApp.Worker","function":"run/0","file":"worker.ex","line":3},"occurrence_count":42,
		 "first_seen_at":"2026-08-16T09:14:00.123456Z","last_seen_at":"2026-08-18T11:02:31.000000Z",
		 "first_seen_firmware":{"uuid":"fw-1","version":"1.2.0"},"last_seen_firmware":{"uuid":"fw-2","version":"1.3.0"},
		 "resolved_at":"2026-08-17T00:00:00Z","resolved_in_firmware":{"uuid":"fw-2","version":"1.3.0"},
		 "regressed_at":"2026-08-18T11:02:31Z","muted_at":null},
		{"id":13,"status":"muted","kind":"reset","source":"manual","reason":"esp_rst_panic",
		 "top_frame":{"module":null,"function":null,"file":null,"line":null},"occurrence_count":1,
		 "first_seen_at":"2026-08-16T09:14:00Z","last_seen_at":"2026-08-16T09:14:00Z",
		 "first_seen_firmware":null,"last_seen_firmware":{"uuid":"fw-gone","version":null},
		 "resolved_at":null,"resolved_in_firmware":null,"regressed_at":null,"muted_at":"2026-08-17T00:00:00Z"}],
		"pagination":{"page_number":1,"page_size":25,"total_entries":2,"total_pages":1}}`

	errorOccurrenceCmdJSON = `{"timestamp":"2026-08-18T11:02:31.123000Z","device_identifier":"dev1","kind":"error",
		"source":"logger","reason":"** (RuntimeError) boom","message":"CRASH REPORT\nline two",
		"frames":[{"module":"MyApp.Worker","function":"run/0","file":"worker.ex","line":3},
			{"module":"gen_server","function":"loop/7","file":null,"line":null}],
		"context":{"uptime":"99","free_heap":"42000"},"firmware":{"uuid":"fw-2","version":"1.3.0"},"truncated":true}`

	errorShowJSON = `{"data":{"id":12,"status":"unresolved","kind":"error","source":"logger","reason":"** (RuntimeError) boom",
		"top_frame":{"module":"MyApp.Worker","function":"run/0","file":"worker.ex","line":3},"occurrence_count":42,
		"first_seen_at":"2026-08-16T09:14:00Z","last_seen_at":"2026-08-18T11:02:31Z",
		"first_seen_firmware":{"uuid":"fw-1","version":"1.2.0"},"last_seen_firmware":{"uuid":"fw-2","version":"1.3.0"},
		"resolved_at":null,"resolved_in_firmware":null,"regressed_at":null,"muted_at":null,
		"affected_device_count":7,"affected_devices":[{"identifier":"dev1","occurrence_count":5,"last_seen_at":"2026-08-18T11:02:31Z"}],
		"latest_occurrence":` + errorOccurrenceCmdJSON + `}}`
)

// errorServer answers the paths in routes, 404 otherwise, and records the
// last query it was sent.
func errorServer(t *testing.T, routes map[string]string) (*httptest.Server, *url.Values) {
	t.Helper()
	query := new(url.Values)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*query = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		body, ok := routes[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			body = `{"errors":{"detail":"Resource Not Found or Authorization Insufficient"}}`
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, query
}

func assertContains(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q, got:\n%s", want, out)
		}
	}
}

func TestErrorListTable(t *testing.T) {
	srv, query := errorServer(t, map[string]string{errorsPath: errorListJSON})

	out, err := execCmd(t, "", releaseArgs(srv, "error", "list")...)
	if err != nil {
		t.Fatalf("list: %v\n%s", err, out)
	}
	if len(*query) != 0 {
		t.Errorf("unset flags should not be sent, got %v", *query)
	}
	assertContains(t, out, "Page 1 of 1 — 2 error(s) total",
		"ID", "STATUS", "COUNT", "LAST SEEN", "FIRMWARE", "REASON", "TOP FRAME",
		"unresolved (regressed)", "42", "2026-08-18 11:02:31 UTC", "1.3.0", "** (RuntimeError) boom",
		"MyApp.Worker.run/0 (worker.ex:3)", "muted", "fw-gone", "esp_rst_panic")
	if strings.Contains(out, "second line") {
		t.Errorf("a row should show only the first line of the reason, got:\n%s", out)
	}
}

func TestErrorListFlagsSentAsQuery(t *testing.T) {
	srv, query := errorServer(t, map[string]string{errorsPath: `{"data":[]}`})

	out, err := execCmd(t, "", releaseArgs(srv, "error", "list", "--status", "resolved", "--search", "boom",
		"--firmware", "1.2.0", "--sort", "first_seen", "--page", "2", "--page-size", "10")...)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := url.Values{
		"status": {"resolved"}, "search": {"boom"}, "firmware": {"1.2.0"}, "sort": {"first_seen"},
		"pagination[page]": {"2"}, "pagination[page_size]": {"10"},
	}
	if query.Encode() != want.Encode() {
		t.Errorf("query = %v, want %v", *query, want)
	}
	assertContains(t, out, "No errors found in acme/thermostat.")
}

func TestErrorListJSON(t *testing.T) {
	srv, _ := errorServer(t, map[string]string{errorsPath: errorListJSON})

	out, err := execCmd(t, "", releaseArgs(srv, "error", "list", "-o", "json")...)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var got struct {
		Data       []map[string]any `json:"data"`
		Pagination map[string]any   `json:"pagination"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if len(got.Data) != 2 || got.Data[0]["reason"] != "** (RuntimeError) boom\n  second line" || got.Pagination["total_count"] != 2.0 {
		t.Errorf("got %+v", got)
	}
	if v, ok := got.Data[1]["regressed_at"]; !ok || v != nil {
		t.Errorf("a null time should stay null, got %v", v)
	}
}

func TestErrorShow(t *testing.T) {
	srv, _ := errorServer(t, map[string]string{errorsPath + "/12": errorShowJSON})

	out, err := execCmd(t, "", releaseArgs(srv, "error", "show", "12")...)
	if err != nil {
		t.Fatalf("show: %v\n%s", err, out)
	}
	assertContains(t, out, "** (RuntimeError) boom", "2026-08-16 09:14:00 UTC on 1.2.0 (fw-1)",
		"Affected devices:", "7", "DEVICE", "dev1", "Latest occurrence:", "CRASH REPORT", "line two",
		"Truncated:", "Stacktrace:\n  MyApp.Worker.run/0 (worker.ex:3)\n  gen_server.loop/7\n",
		"Context:", "free_heap:", "42000")
	if strings.Index(out, "free_heap:") > strings.Index(out, "uptime:") {
		t.Errorf("context should be sorted, got:\n%s", out)
	}

	out, err = execCmd(t, "", releaseArgs(srv, "error", "show", "12", "-o", "json")...)
	if err != nil {
		t.Fatalf("show json: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if got["id"] != 12.0 || got["affected_device_count"] != 7.0 || got["latest_occurrence"] == nil {
		t.Errorf("got %+v", got)
	}
}

func TestErrorShowWithoutOccurrences(t *testing.T) {
	srv, _ := errorServer(t, map[string]string{errorsPath + "/13": `{"data":{"id":13,"status":"resolved","reason":"old",
		"top_frame":{},"resolved_at":"2026-08-17T00:00:00Z","resolved_in_firmware":{"uuid":"fw-2","version":"1.3.0"},
		"affected_device_count":0,"affected_devices":[],"latest_occurrence":null}}`})

	out, err := execCmd(t, "", releaseArgs(srv, "error", "show", "13")...)
	if err != nil {
		t.Fatalf("show: %v\n%s", err, out)
	}
	assertContains(t, out, "2026-08-17 00:00:00 UTC on 1.3.0 (fw-2)", "no longer keeps any occurrences")
	if strings.Contains(out, "DEVICE") || strings.Contains(out, "Latest occurrence:") {
		t.Errorf("empty sections should be left out, got:\n%s", out)
	}
}

func TestErrorOccurrences(t *testing.T) {
	path := errorsPath + "/12/occurrences"
	srv, query := errorServer(t, map[string]string{path: `{"data":[` + errorOccurrenceCmdJSON + `,
		{"timestamp":"2026-08-18T10:00:00Z","device_identifier":null,"reason":"boom","frames":[],"context":{},"firmware":null}]}`})

	out, err := execCmd(t, "", releaseArgs(srv, "error", "occurrences", "12",
		"--limit", "50", "--offset", "100", "--before", "2026-08-19")...)
	if err != nil {
		t.Fatalf("occurrences: %v\n%s", err, out)
	}
	want := url.Values{"limit": {"50"}, "offset": {"100"}, "before": {"2026-08-19T00:00:00Z"}}
	if query.Encode() != want.Encode() {
		t.Errorf("query = %v, want %v", *query, want)
	}
	assertContains(t, out, "TIMESTAMP", "DEVICE", "FIRMWARE", "REASON", "2026-08-18 11:02:31.123 UTC", "dev1", "1.3.0")

	out, err = execCmd(t, "", releaseArgs(srv, "error", "occurrences", "12", "-o", "json")...)
	if err != nil {
		t.Fatalf("occurrences json: %v", err)
	}
	if len(*query) != 0 {
		t.Errorf("unset flags should not be sent, got %v", *query)
	}
	assertContains(t, out, `"message": "CRASH REPORT\nline two"`, `"free_heap": "42000"`)
}

func TestErrorOccurrencesEmpty(t *testing.T) {
	srv, _ := errorServer(t, map[string]string{errorsPath + "/12/occurrences": `{"data":[]}`})
	out, err := execCmd(t, "", releaseArgs(srv, "error", "occurrences", "12")...)
	if err != nil || !strings.Contains(out, "No occurrences found for error 12.") {
		t.Errorf("table: %q, %v", out, err)
	}
	out, err = execCmd(t, "", releaseArgs(srv, "error", "occurrences", "12", "-o", "json")...)
	if err != nil || strings.TrimSpace(out) != "[]" {
		t.Errorf("json: %q, %v", out, err)
	}
}

func TestErrorInvalidInput(t *testing.T) {
	srv, _ := errorServer(t, nil)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"list", "--status", "open"}, "invalid --status"},
		{[]string{"list", "--sort", "id"}, "invalid --sort"},
		{[]string{"list", "--page", "-1"}, "must not be negative"},
		{[]string{"show"}, "error id missing"},
		{[]string{"show", "abc"}, "invalid error id"},
		{[]string{"occurrences", "0"}, "invalid error id"},
		{[]string{"occurrences", "12", "--limit", "0"}, "invalid --limit"},
		{[]string{"occurrences", "12", "--limit", "101"}, "invalid --limit"},
		{[]string{"occurrences", "12", "--offset", "-1"}, "--offset must not be negative"},
		{[]string{"occurrences", "12", "--before", "yesterday"}, "invalid --before"},
	} {
		_, err := execCmd(t, "", releaseArgs(srv, append([]string{"error"}, tc.args...)...)...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q", tc.args, err, tc.want)
		}
	}
}

func TestErrorCommandsOnOldServer(t *testing.T) {
	srv, _ := errorServer(t, map[string]string{errorProductPath: `{"data":{"name":"thermostat"}}`})
	for _, args := range [][]string{{"list"}, {"show", "12"}, {"occurrences", "12"}} {
		_, err := execCmd(t, "", releaseArgs(srv, append([]string{"error"}, args...)...)...)
		if err == nil || !strings.Contains(err.Error(), "newer than v2.6.1") {
			t.Errorf("%v: err = %v", args, err)
		}
	}
}

func TestSummaryLineShortens(t *testing.T) {
	got := summaryLine(strings.Repeat("é", 200))
	if r := []rune(got); len(r) != maxSummaryLength || r[len(r)-1] != '…' {
		t.Errorf("got %d characters: %q", len(r), got)
	}
	if got := summaryLine(" a\tb \nc"); got != "a b" {
		t.Errorf("got %q", got)
	}
}
