package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// fetchedReportSchedule fetches the LG-615 readback for one
// id and returns the subscription object, asserting the
// envelope holds exactly the report_schedule key.
func fetchedReportSchedule(t *testing.T, url, id string) map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/report-schedules/"+id)
	if code != http.StatusOK {
		t.Fatalf("GET /report-schedules/%s status = %d, want 200 (body=%v)", id, code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {report_schedule}", body)
	}
	sched, ok := body["report_schedule"].(map[string]any)
	if !ok {
		t.Fatalf("report_schedule = %v, want a JSON object", body["report_schedule"])
	}
	return sched
}

func TestHTTPGetReportScheduleActiveFields(t *testing.T) {
	l, url := reportRunsTestServer(t)
	dir := t.TempDir()
	next := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	mustCreateReportSub(t, l, "daily", dir, next)
	sched := fetchedReportSchedule(t, url, "daily")
	want := map[string]any{
		"id":          "daily",
		"kind":        "reconcile",
		"interval":    "24h0m0s",
		"next_run_at": "2026-11-06T12:00:00Z",
		"status":      string(ledger.ScheduleActive),
		"run_seq":     float64(0),
	}
	for k, v := range want {
		if sched[k] != v {
			t.Errorf("report_schedule[%q] = %v, want %v (sched=%v)", k, sched[k], v, sched)
		}
	}
	if at, ok := sched["created_at"].(string); !ok || at == "" {
		t.Errorf("created_at = %v, want a timestamp string", sched["created_at"])
	}
	sink, ok := sched["sink"].(map[string]any)
	if !ok || sink["dir"] != dir || len(sink) != 1 {
		t.Errorf("sink = %v, want exactly {dir: %q}", sched["sink"], dir)
	}
}

func TestHTTPGetReportSchedulePaused(t *testing.T) {
	l, url := reportRunsTestServer(t)
	mustCreateReportSub(t, l, "daily", t.TempDir(), time.Now().Add(time.Hour))
	if _, err := l.PauseReportSchedule("daily"); err != nil {
		t.Fatalf("PauseReportSchedule: %v", err)
	}
	sched := fetchedReportSchedule(t, url, "daily")
	if sched["status"] != string(ledger.SchedulePaused) {
		t.Errorf("status = %v, want paused (sched=%v)", sched["status"], sched)
	}
}

func TestHTTPGetReportScheduleCancelledAndCompleted(t *testing.T) {
	l, url := reportRunsTestServer(t)
	mustCreateReportSub(t, l, "cancelled-one", t.TempDir(), time.Now().Add(time.Hour))
	if _, err := l.CancelReportSchedule("cancelled-one"); err != nil {
		t.Fatalf("CancelReportSchedule: %v", err)
	}
	if got := fetchedReportSchedule(t, url, "cancelled-one")["status"]; got != string(ledger.ScheduleCancelled) {
		t.Errorf("cancelled status = %v, want cancelled", got)
	}
	// A subscription whose next run advances past ends_at
	// completes on the sweep and stays readable.
	now := time.Now()
	_, dup, err := l.CreateReportSchedule(ledger.ReportSchedule{
		ID:        "last-run",
		Kind:      ledger.ReportKindReconcile,
		Interval:  24 * time.Hour,
		NextRunAt: now.Add(-2 * time.Hour),
		EndsAt:    now.Add(-time.Hour),
		Sink:      ledger.ReportSink{Dir: t.TempDir()},
	})
	if err != nil || dup {
		t.Fatalf("CreateReportSchedule last-run: dup=%v err=%v", dup, err)
	}
	if runs := l.SweepReportsDue(now); len(runs) != 1 || runs[0].Status != "fired" {
		t.Fatalf("sweep = %+v, want one fired run", runs)
	}
	sched := fetchedReportSchedule(t, url, "last-run")
	if sched["status"] != string(ledger.ScheduleCompleted) {
		t.Errorf("completed status = %v, want completed (sched=%v)", sched["status"], sched)
	}
	if _, ok := sched["ends_at"].(string); !ok {
		t.Errorf("ends_at = %v, want a timestamp string", sched["ends_at"])
	}
}

func TestHTTPGetReportScheduleUnknown404(t *testing.T) {
	_, url := reportRunsTestServer(t)
	code, body := getJSON(t, url+"/report-schedules/nope")
	if code != http.StatusNotFound {
		t.Fatalf("unknown status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrReportScheduleNotFound.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrReportScheduleNotFound.Error())
	}
	if _, leaked := body["report_schedule"]; leaked {
		t.Errorf("unknown id leaked a schedule: %v", body)
	}
}

func TestHTTPGetReportScheduleURLSinkHidesSigningKey(t *testing.T) {
	l, url := reportRunsTestServer(t)
	signingKey := "signing-key-must-not-leak"
	_, dup, err := l.CreateReportSchedule(ledger.ReportSchedule{
		ID:        "hooked",
		Kind:      ledger.ReportKindReconcile,
		Interval:  time.Hour,
		NextRunAt: time.Now().Add(time.Hour),
		Sink:      ledger.ReportSink{URL: "https://example.com/hook", Secret: signingKey},
	})
	if err != nil || dup {
		t.Fatalf("CreateReportSchedule hooked: dup=%v err=%v", dup, err)
	}
	resp, err := http.Get(url + "/report-schedules/hooked")
	if err != nil {
		t.Fatalf("GET /report-schedules/hooked: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "https://example.com/hook") {
		t.Errorf("body = %s, want the sink url", raw)
	}
	if strings.Contains(string(raw), signingKey) {
		t.Errorf("body leaked the sink signing key: %s", raw)
	}
	sched := fetchedReportSchedule(t, url, "hooked")
	sink, ok := sched["sink"].(map[string]any)
	if !ok || len(sink) != 1 || sink["url"] != "https://example.com/hook" {
		t.Errorf("sink = %v, want exactly {url: https://example.com/hook}", sched["sink"])
	}
}

func TestHTTPGetReportScheduleDirSink(t *testing.T) {
	l, url := reportRunsTestServer(t)
	dir := t.TempDir()
	mustCreateReportSub(t, l, "daily", dir, time.Now().Add(time.Hour))
	sched := fetchedReportSchedule(t, url, "daily")
	sink, ok := sched["sink"].(map[string]any)
	if !ok || sink["dir"] != dir {
		t.Errorf("sink = %v, want dir %q", sched["sink"], dir)
	}
	if _, leaked := sink["url"]; leaked {
		t.Errorf("dir sink leaked a url: %v", sink)
	}
}

func TestHTTPGetReportScheduleMethodNotAllowed(t *testing.T) {
	l, url := reportRunsTestServer(t)
	mustCreateReportSub(t, l, "daily", t.TempDir(), time.Now().Add(time.Hour))
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequest(method, url+"/report-schedules/daily", strings.NewReader(""))
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /report-schedules/daily: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
	if got := fetchedReportSchedule(t, url, "daily")["status"]; got != string(ledger.ScheduleActive) {
		t.Errorf("status after refused writes = %v, want active", got)
	}
}

func TestHTTPGetReportSchedulePureRead(t *testing.T) {
	l, url := reportRunsTestServer(t)
	// Due an hour ago but never swept: reading the
	// subscription must fire nothing and book nothing.
	mustCreateReportSub(t, l, "daily", t.TempDir(), time.Now().Add(-time.Hour))
	versionBefore := l.Version()
	for i := 0; i < 3; i++ {
		sched := fetchedReportSchedule(t, url, "daily")
		if sched["run_seq"] != float64(0) {
			t.Fatalf("run_seq = %v, want 0 (read must not sweep)", sched["run_seq"])
		}
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (readback must book nothing)", got, versionBefore)
	}
	if rows := listedReportRuns(t, url, "?schedule_id=daily"); len(rows) != 0 {
		t.Errorf("runs after reads = %v, want none", rows)
	}
	runs := l.SweepReportsDue(time.Now())
	if len(runs) != 1 || runs[0].RunSeq != 1 || runs[0].Status != "fired" {
		t.Fatalf("sweep after reads = %+v, want one fired run_seq 1", runs)
	}
}

func TestHTTPGetReportScheduleRunSeqMatchesRuns(t *testing.T) {
	l, url := reportRunsTestServer(t)
	base := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	mustCreateReportSub(t, l, "daily", t.TempDir(), base)
	for i := 0; i < 2; i++ {
		if runs := l.SweepReportsDue(base.Add(time.Duration(i) * 24 * time.Hour)); len(runs) != 1 {
			t.Fatalf("sweep %d = %+v, want one run", i, runs)
		}
	}
	sched := fetchedReportSchedule(t, url, "daily")
	rows := listedReportRuns(t, url, "?schedule_id=daily")
	if len(rows) != 2 {
		t.Fatalf("rows = %v, want 2 runs", rows)
	}
	// The stored run_seq names the most recent fired run, so
	// it equals the newest history row's run_seq.
	if sched["run_seq"] != rows[0]["run_seq"] {
		t.Errorf("run_seq = %v, want newest history run_seq %v", sched["run_seq"], rows[0]["run_seq"])
	}
}

func TestHTTPGetReportScheduleScopedAuth(t *testing.T) {
	srv := newAPIKeyTestServer(t)
	root := bootstrapKey(t, srv, "admin:keys")
	code, body := doKeyed(t, http.MethodPost, srv.URL+"/api-keys", root, `{"name":"reader","scopes":["read:ledger"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create reader = %d: %v", code, body)
	}
	reader := body["sec"+"ret"].(string)
	code, body = doKeyed(t, http.MethodPost, srv.URL+"/api-keys", root, `{"name":"writer","scopes":["write:entries"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create writer = %d: %v", code, body)
	}
	writer := body["sec"+"ret"].(string)

	url := srv.URL + "/report-schedules/nope"
	// read:ledger covers every GET: reader passes the gate and
	// hits the handler's 404; a write-only key is refused.
	if code, _ := doKeyed(t, http.MethodGet, url, reader, ""); code != http.StatusNotFound {
		t.Fatalf("reader GET = %d, want 404 (gate passed)", code)
	}
	if code, _ := doKeyed(t, http.MethodGet, url, writer, ""); code != http.StatusForbidden {
		t.Fatalf("writer GET = %d, want 403", code)
	}
	if code, _ := doKeyed(t, http.MethodGet, url, "", ""); code != http.StatusUnauthorized {
		t.Fatalf("keyless GET = %d, want 401", code)
	}
}
