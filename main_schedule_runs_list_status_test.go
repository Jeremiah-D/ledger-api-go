package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// setupScheduleRunStatusHistory seeds schedule sched-1 with a mixed
// run history (LG-546), oldest first:
//
//	failed, fired (seq 1), fired (seq 2), failed
//
// so newest-first the full list is failed/fired/fired/failed and each
// status filter must return two rows in newest-first order. A second
// schedule, sched-empty, is not due and has no runs at all. Failures
// are frozen-account rejections; the schedule keeps its NextRunAt on
// failure, so the same nominal run retries once unfrozen.
func setupScheduleRunStatusHistory(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-alice", DebitAccount: "alice", CreditAccount: "bank",
		AmountCents: 100000, Currency: "USD",
	}); err != nil {
		t.Fatalf("fund Post: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if _, _, err := l.CreateTransferSchedule(ledger.TransferSchedule{
		ID: "sched-1", From: "alice", To: "bob",
		AmountCents: 1000, Currency: "USD",
		Interval: time.Hour, NextRunAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateTransferSchedule sched-1: %v", err)
	}
	if _, _, err := l.CreateTransferSchedule(ledger.TransferSchedule{
		ID: "sched-empty", From: "alice", To: "bob",
		AmountCents: 1000, Currency: "USD",
		Interval: time.Hour, NextRunAt: now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateTransferSchedule sched-empty: %v", err)
	}
	sweep := func(at time.Time, wantStatus string) {
		t.Helper()
		runs := l.SweepDue(at)
		if len(runs) != 1 || runs[0].Status != wantStatus {
			t.Fatalf("SweepDue(%v) = %+v, want one %s run", at, runs, wantStatus)
		}
	}
	l.Freeze("alice")
	sweep(now, "failed")
	l.Unfreeze("alice")
	sweep(now, "fired")
	sweep(now.Add(time.Hour), "fired")
	l.Freeze("alice")
	sweep(now.Add(2*time.Hour), "failed")
	l.Unfreeze("alice")
	ts := httptest.NewServer(newRouter(l))
	t.Cleanup(ts.Close)
	return ts, l
}

// listScheduleRunStatusesQuery GETs /transfer-schedules/{id}/runs+query,
// requires a 200 with the {"schedule_id", "runs"} envelope (an array,
// never null), and returns the run statuses in response order.
func listScheduleRunStatusesQuery(t *testing.T, ts *httptest.Server, scheduleID, query string) []string {
	t.Helper()
	code, out := getJSON(t, ts.URL+"/transfer-schedules/"+scheduleID+"/runs"+query)
	if code != http.StatusOK {
		t.Fatalf("GET /transfer-schedules/%s/runs%s: code = %d, body = %v, want 200",
			scheduleID, query, code, out)
	}
	if out["schedule_id"] != scheduleID {
		t.Fatalf("GET /transfer-schedules/%s/runs%s: schedule_id = %v, want %q",
			scheduleID, query, out["schedule_id"], scheduleID)
	}
	rows, ok := out["runs"].([]any)
	if !ok {
		t.Fatalf("GET /transfer-schedules/%s/runs%s: runs = %v (%T), want JSON array (never null)",
			scheduleID, query, out["runs"], out["runs"])
	}
	statuses := make([]string, 0, len(rows))
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			t.Fatalf("GET /transfer-schedules/%s/runs%s: row = %v (%T), want object",
				scheduleID, query, row, row)
		}
		status, _ := m["status"].(string)
		statuses = append(statuses, status)
	}
	return statuses
}

func TestHTTPListScheduleRunsStatusFilter(t *testing.T) {
	ts, _ := setupScheduleRunStatusHistory(t)
	if got, want := listScheduleRunStatusesQuery(t, ts, "sched-1", ""),
		[]string{"failed", "fired", "fired", "failed"}; !reflect.DeepEqual(got, want) {
		t.Errorf("no status: statuses = %v, want %v (newest first)", got, want)
	}
	if got, want := listScheduleRunStatusesQuery(t, ts, "sched-1", "?status=failed"),
		[]string{"failed", "failed"}; !reflect.DeepEqual(got, want) {
		t.Errorf("status=failed: statuses = %v, want %v", got, want)
	}
	if got, want := listScheduleRunStatusesQuery(t, ts, "sched-1", "?status=fired"),
		[]string{"fired", "fired"}; !reflect.DeepEqual(got, want) {
		t.Errorf("status=fired: statuses = %v, want %v", got, want)
	}
	// Empty and whitespace-only status list everything, like no param.
	for _, query := range []string{"?status=", "?status=%20%20"} {
		if got := listScheduleRunStatusesQuery(t, ts, "sched-1", query); len(got) != 4 {
			t.Errorf("%s: %d runs, want all 4", query, len(got))
		}
	}
}

func TestHTTPListScheduleRunsStatusFilterBeforeLimit(t *testing.T) {
	ts, _ := setupScheduleRunStatusHistory(t)
	// The newest run overall is failed; if the limit truncated before
	// the status filter, status=fired&limit=1 would come back empty.
	if got, want := listScheduleRunStatusesQuery(t, ts, "sched-1", "?status=fired&limit=1"),
		[]string{"fired"}; !reflect.DeepEqual(got, want) {
		t.Errorf("status=fired&limit=1: statuses = %v, want %v (filter before limit)", got, want)
	}
	if got, want := listScheduleRunStatusesQuery(t, ts, "sched-1", "?status=failed&limit=1"),
		[]string{"failed"}; !reflect.DeepEqual(got, want) {
		t.Errorf("status=failed&limit=1: statuses = %v, want %v", got, want)
	}
	// The single fired row under limit=1 is the newest fired run (seq 2).
	code, out := getJSON(t, ts.URL+"/transfer-schedules/sched-1/runs?status=fired&limit=1")
	if code != http.StatusOK {
		t.Fatalf("status=fired&limit=1: code = %d, body = %v, want 200", code, out)
	}
	rows := out["runs"].([]any)
	if seq := rows[0].(map[string]any)["run_seq"]; seq != float64(2) {
		t.Errorf("status=fired&limit=1: run_seq = %v, want 2 (newest fired)", seq)
	}
}

func TestHTTPListScheduleRunsStatusNewestFirstOrder(t *testing.T) {
	ts, _ := setupScheduleRunStatusHistory(t)
	code, out := getJSON(t, ts.URL+"/transfer-schedules/sched-1/runs?status=fired")
	if code != http.StatusOK {
		t.Fatalf("status=fired: code = %d, body = %v, want 200", code, out)
	}
	rows := out["runs"].([]any)
	seqs := []float64{
		rows[0].(map[string]any)["run_seq"].(float64),
		rows[1].(map[string]any)["run_seq"].(float64),
	}
	if want := []float64{2, 1}; !reflect.DeepEqual(seqs, want) {
		t.Errorf("status=fired: run_seqs = %v, want %v (newest first)", seqs, want)
	}
}

func TestHTTPListScheduleRunsStatusInvalid(t *testing.T) {
	ts, _ := setupScheduleRunStatusHistory(t)
	for _, status := range []string{"bogus", "FIRED", "Failed", "active"} {
		code, out := getJSON(t, ts.URL+"/transfer-schedules/sched-1/runs?status="+status)
		if code != http.StatusBadRequest {
			t.Errorf("status=%s: code = %d, body = %v, want 400", status, code, out)
			continue
		}
		msg, _ := out["error"].(string)
		if !strings.Contains(msg, "fired") || !strings.Contains(msg, "failed") {
			t.Errorf("status=%s: error = %q, want it to name the fired/failed enum", status, msg)
		}
	}
}

func TestHTTPListScheduleRunsStatusUnknownSchedule(t *testing.T) {
	ts, _ := setupScheduleRunStatusHistory(t)
	// Valid status, unknown schedule: 404.
	code, out := getJSON(t, ts.URL+"/transfer-schedules/nope/runs?status=failed")
	if code != http.StatusNotFound {
		t.Errorf("unknown schedule + status=failed: code = %d, body = %v, want 404", code, out)
	}
	// Invalid status is validated before the schedule lookup: 400 even
	// for an unknown schedule.
	code, out = getJSON(t, ts.URL+"/transfer-schedules/nope/runs?status=bogus")
	if code != http.StatusBadRequest {
		t.Errorf("unknown schedule + status=bogus: code = %d, body = %v, want 400", code, out)
	}
}

func TestHTTPListScheduleRunsStatusNoMatch(t *testing.T) {
	ts, _ := setupScheduleRunStatusHistory(t)
	if got := listScheduleRunStatusesQuery(t, ts, "sched-empty", "?status=failed"); len(got) != 0 {
		t.Errorf("sched-empty status=failed: statuses = %v, want empty array", got)
	}
	if got := listScheduleRunStatusesQuery(t, ts, "sched-empty", "?status=fired"); len(got) != 0 {
		t.Errorf("sched-empty status=fired: statuses = %v, want empty array", got)
	}
}

func TestListScheduleRunsByStatusLedgerSentinel(t *testing.T) {
	_, l := setupScheduleRunStatusHistory(t)
	for _, status := range []string{"", "bogus", "FIRED"} {
		if _, err := l.ListScheduleRunsByStatus("sched-1", status, 0); !errors.Is(err, ledger.ErrInvalidScheduleRunStatus) {
			t.Errorf("ListScheduleRunsByStatus(sched-1, %q): err = %v, want ErrInvalidScheduleRunStatus", status, err)
		}
	}
	// Validation order: a bad status beats an unknown schedule.
	if _, err := l.ListScheduleRunsByStatus("nope", "bogus", 0); !errors.Is(err, ledger.ErrInvalidScheduleRunStatus) {
		t.Errorf("ListScheduleRunsByStatus(nope, bogus): err = %v, want ErrInvalidScheduleRunStatus", err)
	}
	if _, err := l.ListScheduleRunsByStatus("nope", "failed", 0); !errors.Is(err, ledger.ErrScheduleNotFound) {
		t.Errorf("ListScheduleRunsByStatus(nope, failed): err = %v, want ErrScheduleNotFound", err)
	}
	// No match is a non-nil empty slice, never nil.
	runs, err := l.ListScheduleRunsByStatus("sched-empty", "failed", 0)
	if err != nil || runs == nil || len(runs) != 0 {
		t.Errorf("ListScheduleRunsByStatus(sched-empty, failed) = %v, %v; want non-nil empty, nil", runs, err)
	}
}
