package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// reportRunsTestServer builds a server over a fresh ledger,
// ready to register report subscriptions through the Go API.
func reportRunsTestServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

// mustCreateReportSub registers a daily reconcile subscription
// with a dir sink, first due at nextRunAt.
func mustCreateReportSub(t *testing.T, l *ledger.Ledger, id, dir string, nextRunAt time.Time) {
	t.Helper()
	_, dup, err := l.CreateReportSchedule(ledger.ReportSchedule{
		ID:        id,
		Kind:      ledger.ReportKindReconcile,
		Interval:  24 * time.Hour,
		NextRunAt: nextRunAt,
		Sink:      ledger.ReportSink{Dir: dir},
	})
	if err != nil {
		t.Fatalf("CreateReportSchedule %s: %v", id, err)
	}
	if dup {
		t.Fatalf("CreateReportSchedule %s: unexpected duplicate", id)
	}
}

// listedReportRuns fetches the LG-601 list for one suffix and
// returns its rows, asserting the envelope holds exactly the
// report_runs key.
func listedReportRuns(t *testing.T, url, suffix string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/report-runs"+suffix)
	if code != http.StatusOK {
		t.Fatalf("GET /report-runs%s status = %d, want 200 (body=%v)", suffix, code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {report_runs}", body)
	}
	raw, ok := body["report_runs"].([]any)
	if !ok {
		t.Fatalf("report_runs = %v, want a JSON array", body["report_runs"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func TestHTTPListReportRunsParamsRequiredAndWellFormed(t *testing.T) {
	_, url := reportRunsTestServer(t)
	for _, suffix := range []string{
		"",
		"?schedule_id=",
		"?schedule_id=%20%20",
		"?schedule_id=daily&limit=-1",
		"?schedule_id=daily&limit=abc",
		"?schedule_id=daily&limit=1.5",
	} {
		code, body := getJSON(t, url+"/report-runs"+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET /report-runs%s status = %d, want 400 (body=%v)", suffix, code, body)
		}
		if _, leaked := body["report_runs"]; leaked {
			t.Errorf("GET /report-runs%s leaked runs without valid params: %v", suffix, body)
		}
	}
	// An unknown schedule is 404, never an empty list.
	code, body := getJSON(t, url+"/report-runs?schedule_id=nope")
	if code != http.StatusNotFound {
		t.Errorf("unknown schedule status = %d, want 404 (body=%v)", code, body)
	}
}

func TestHTTPListReportRunsKnownScheduleNoRunsYet(t *testing.T) {
	l, url := reportRunsTestServer(t)
	// Due an hour ago but never swept: the read must not fire
	// it, and a known schedule with no runs is 200 [], never
	// null, never 404.
	mustCreateReportSub(t, l, "daily", t.TempDir(), time.Now().Add(-time.Hour))
	resp, err := http.Get(url + "/report-runs?schedule_id=daily")
	if err != nil {
		t.Fatalf("GET /report-runs: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("no-runs status = %d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"report_runs":[]`) {
		t.Errorf("no-runs body = %s, want empty array", raw)
	}
	// The read triggered no sweep: the due run still fires as
	// run_seq 1 afterwards.
	runs := l.SweepReportsDue(time.Now())
	if len(runs) != 1 || runs[0].RunSeq != 1 || runs[0].Status != "fired" {
		t.Fatalf("sweep after read = %+v, want one fired run_seq 1", runs)
	}
}

func TestHTTPListReportRunsNewestFirstWithLimit(t *testing.T) {
	l, url := reportRunsTestServer(t)
	dir := t.TempDir()
	base := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	mustCreateReportSub(t, l, "daily", dir, base)
	for i := 0; i < 3; i++ {
		runs := l.SweepReportsDue(base.Add(time.Duration(i) * 24 * time.Hour))
		if len(runs) != 1 || runs[0].Status != "fired" {
			t.Fatalf("sweep %d = %+v, want one fired run", i, runs)
		}
	}

	rows := listedReportRuns(t, url, "?schedule_id=daily")
	if len(rows) != 3 {
		t.Fatalf("rows = %v, want 3 runs", rows)
	}
	for i, wantSeq := range []float64{3, 2, 1} {
		row := rows[i]
		if row["run_seq"] != wantSeq {
			t.Errorf("row %d run_seq = %v, want %v (newest first)", i, row["run_seq"], wantSeq)
		}
		if row["schedule_id"] != "daily" || row["kind"] != "reconcile" || row["status"] != "fired" {
			t.Errorf("row %d = %v, want daily/reconcile/fired", i, row)
		}
		if bytes, ok := row["report_bytes"].(float64); !ok || bytes <= 0 {
			t.Errorf("row %d report_bytes = %v, want positive", i, row["report_bytes"])
		}
		if _, leaked := row["sink"]; leaked {
			t.Errorf("row %d leaked sink config: %v", i, row)
		}
	}
	// limit caps the newest rows; limit=0 means all.
	limited := listedReportRuns(t, url, "?schedule_id=daily&limit=2")
	if len(limited) != 2 || limited[0]["run_seq"] != float64(3) || limited[1]["run_seq"] != float64(2) {
		t.Errorf("limit=2 rows = %v, want run_seq 3,2", limited)
	}
	if all := listedReportRuns(t, url, "?schedule_id=daily&limit=0"); !reflect.DeepEqual(all, rows) {
		t.Errorf("limit=0 rows = %v, want all %v", all, rows)
	}
	// Run metadata only: no report body, no sink path.
	resp, err := http.Get(url + "/report-runs?schedule_id=daily")
	if err != nil {
		t.Fatalf("GET /report-runs: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if strings.Contains(string(raw), dir) {
		t.Errorf("body leaked sink dir %q: %s", dir, raw)
	}
}

func TestHTTPListReportRunsPureRead(t *testing.T) {
	l, url := reportRunsTestServer(t)
	base := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	mustCreateReportSub(t, l, "daily", t.TempDir(), base)
	if runs := l.SweepReportsDue(base); len(runs) != 1 {
		t.Fatalf("sweep = %+v, want one run", runs)
	}
	before := listedReportRuns(t, url, "?schedule_id=daily")
	for i := 0; i < 3; i++ {
		if got := listedReportRuns(t, url, "?schedule_id=daily"); !reflect.DeepEqual(before, got) {
			t.Fatalf("listing %d changed history: before=%v after=%v", i, before, got)
		}
	}
	// The list route itself fires nothing: POST is refused and
	// the history is unchanged.
	resp, err := http.Post(url+"/report-runs?schedule_id=daily",
		"application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /report-runs: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /report-runs status = %d, want 405", resp.StatusCode)
	}
	if got := listedReportRuns(t, url, "?schedule_id=daily"); !reflect.DeepEqual(before, got) {
		t.Errorf("POST changed history: before=%v after=%v", before, got)
	}
}
