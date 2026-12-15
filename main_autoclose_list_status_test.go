package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// LG-543: GET /periods/auto-close?status= filters the plan list to one
// public status — the failed month-end queue above all — while the
// internal executing state stays unqueryable.

// setupAutoCloseStatusQueue seeds six plans covering all four public
// statuses and returns the server and ledger. Expected partition, in
// period order:
//
//	executed:  2026-01
//	failed:    2026-02, 2026-06 (withClosing with no closing accounts)
//	pending:   2026-03, 2026-05
//	cancelled: 2026-04
func setupAutoCloseStatusQueue(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	due := time.Now().UTC().Add(time.Hour)
	later := due.Add(72 * time.Hour)
	schedule := func(period string, at time.Time, withClosing bool) {
		t.Helper()
		if _, err := l.SchedulePeriodAutoClose(period, at, withClosing); err != nil {
			t.Fatalf("schedule %s: %v", period, err)
		}
	}
	schedule("2026-01", due, false)
	schedule("2026-02", due, true)
	schedule("2026-06", due, true)
	schedule("2026-03", later, false)
	schedule("2026-04", later, false)
	schedule("2026-05", later, false)
	if decided := l.SweepPeriodAutoCloses(due.Add(time.Minute)); decided != 3 {
		t.Fatalf("sweep decided %d, want 3", decided)
	}
	if _, err := l.CancelPeriodAutoClose("2026-04"); err != nil {
		t.Fatalf("cancel 2026-04: %v", err)
	}
	return httptest.NewServer(newRouter(l)), l
}

// autoCloseListPeriods fetches a plan list and returns its periods in
// response order, failing on any non-200 or malformed envelope.
func autoCloseListPeriods(t *testing.T, url string) []string {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s: status=%d body=%v, want 200", url, code, body)
	}
	rows, ok := body["plans"].([]any)
	if !ok {
		t.Fatalf("GET %s: plans = %v, want array", url, body["plans"])
	}
	periods := make([]string, 0, len(rows))
	for _, row := range rows {
		plan, ok := row.(map[string]any)
		if !ok {
			t.Fatalf("GET %s: plan row = %v, want object", url, row)
		}
		period, _ := plan["period"].(string)
		periods = append(periods, period)
	}
	return periods
}

func TestAutoCloseListNoStatusUnchanged(t *testing.T) {
	srv, _ := setupAutoCloseStatusQueue(t)
	defer srv.Close()

	want := []string{"2026-01", "2026-02", "2026-03", "2026-04", "2026-05", "2026-06"}
	if got := autoCloseListPeriods(t, srv.URL+"/periods/auto-close"); !reflect.DeepEqual(got, want) {
		t.Fatalf("no status: periods = %v, want %v", got, want)
	}
	// Empty and whitespace-only values list everything, like the
	// invoice status filter.
	for _, q := range []string{"?status=", "?status=%20%20"} {
		if got := autoCloseListPeriods(t, srv.URL+"/periods/auto-close"+q); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: periods = %v, want %v", q, got, want)
		}
	}
}

func TestAutoCloseListStatusFilters(t *testing.T) {
	srv, _ := setupAutoCloseStatusQueue(t)
	defer srv.Close()

	cases := map[string][]string{
		"pending":   {"2026-03", "2026-05"},
		"executed":  {"2026-01"},
		"cancelled": {"2026-04"},
		"failed":    {"2026-02", "2026-06"},
	}
	for status, want := range cases {
		got := autoCloseListPeriods(t, srv.URL+"/periods/auto-close?status="+status)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("status=%s: periods = %v, want %v", status, got, want)
		}
	}
}

func TestAutoCloseListFailedCarriesReason(t *testing.T) {
	srv, _ := setupAutoCloseStatusQueue(t)
	defer srv.Close()

	code, body := getJSON(t, srv.URL+"/periods/auto-close?status=failed")
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%v, want 200", code, body)
	}
	rows, _ := body["plans"].([]any)
	if len(rows) != 2 {
		t.Fatalf("failed plans = %v, want 2", body["plans"])
	}
	for _, row := range rows {
		plan, _ := row.(map[string]any)
		if plan["status"] != "failed" {
			t.Errorf("plan %v: status = %v, want failed", plan["period"], plan["status"])
		}
		if reason, _ := plan["failure_reason"].(string); reason == "" {
			t.Errorf("plan %v: failure_reason empty, want the close error", plan["period"])
		}
	}
}

func TestAutoCloseListInvalidStatus(t *testing.T) {
	srv, _ := setupAutoCloseStatusQueue(t)
	defer srv.Close()

	// executing is the internal transitional state: it must stay
	// unqueryable, not return an empty list. Case variants and
	// garbage are equally invalid — the match is exact.
	for _, status := range []string{"executing", "FAILED", "bogus"} {
		code, body := getJSON(t, srv.URL+"/periods/auto-close?status="+status)
		if code != http.StatusBadRequest {
			t.Errorf("status=%s: code=%d body=%v, want 400", status, code, body)
			continue
		}
		msg, _ := body["error"].(string)
		for _, want := range []string{"pending", "executed", "cancelled", "failed"} {
			if !strings.Contains(msg, want) {
				t.Errorf("status=%s: error %q does not name %q", status, msg, want)
			}
		}
	}
}

func TestAutoCloseListStatusNoMatchEmptyArray(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/periods/auto-close?status=failed")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s, want 200", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"plans":[]`) {
		t.Fatalf("body = %s, want plans as [] not null", raw)
	}
}

func TestAutoCloseSingleGetUnaffectedByStatusFilter(t *testing.T) {
	srv, _ := setupAutoCloseStatusQueue(t)
	defer srv.Close()

	code, body := getJSON(t, srv.URL+"/periods/2026-02/auto-close")
	if code != http.StatusOK || body["status"] != "failed" {
		t.Fatalf("single get: code=%d body=%v, want 200 failed plan", code, body)
	}
}

func TestPeriodAutoClosePlansByStatusSentinel(t *testing.T) {
	_, l := setupAutoCloseStatusQueue(t)

	for _, status := range []string{"executing", "", "FAILED", "bogus"} {
		if _, err := l.PeriodAutoClosePlansByStatus(status); !errors.Is(err, ledger.ErrInvalidAutoCloseStatus) {
			t.Errorf("PeriodAutoClosePlansByStatus(%q) err = %v, want ErrInvalidAutoCloseStatus", status, err)
		}
	}
	plans, err := l.PeriodAutoClosePlansByStatus(ledger.PeriodAutoCloseFailed)
	if err != nil {
		t.Fatalf("PeriodAutoClosePlansByStatus(failed): %v", err)
	}
	if len(plans) != 2 || plans[0].PeriodID != "2026-02" || plans[1].PeriodID != "2026-06" {
		t.Fatalf("failed plans = %+v, want 2026-02 then 2026-06", plans)
	}
	empty, err := ledger.New().PeriodAutoClosePlansByStatus(ledger.PeriodAutoClosePending)
	if err != nil {
		t.Fatalf("empty ledger filter: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty filter = %v, want non-nil empty slice", empty)
	}
}
