package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// setupLargeTxStatusQueue generates two reports (A/USD/inflow,
// B/USD/outflow) and returns the server, ledger, and report day.
func setupLargeTxStatusQueue(t *testing.T) (*httptest.Server, *ledger.Ledger, string) {
	t.Helper()
	l := ledger.New(ledger.WithLargeTxThresholds(map[string]int64{"USD": 100000}))
	ts := httptest.NewServer(newServer(l).handler())
	t.Cleanup(ts.Close)
	now := time.Now().UTC()
	day := now.Format("2006-01-02")
	if _, _, err := l.Post(ledger.JournalEntry{ID: "e1", DebitAccount: "A", CreditAccount: "B", AmountCents: 150000, Currency: "USD", CreatedAt: now}); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if status, out := postLargeTxReports(t, ts, `{"day":"`+day+`"}`); status != http.StatusOK || out["generated"] != float64(2) {
		t.Fatalf("generate: status = %d, body = %v", status, out)
	}
	return ts, l, day
}

func listLargeTxReportsQuery(t *testing.T, ts *httptest.Server, query string) (int, []any, float64) {
	t.Helper()
	code, out := getJSON(t, ts.URL+"/compliance/large-tx-reports"+query)
	if code != http.StatusOK {
		return code, nil, 0
	}
	reports, ok := out["reports"].([]any)
	if !ok {
		t.Fatalf("reports = %v (%T), want JSON array", out["reports"], out["reports"])
	}
	total, ok := out["total"].(float64)
	if !ok {
		t.Fatalf("total = %v (%T), want number", out["total"], out["total"])
	}
	return code, reports, total
}

func TestHTTPListLargeTxReportsStatusGenerated(t *testing.T) {
	ts, _, day := setupLargeTxStatusQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file",
		`{"account":"A","day":"`+day+`","currency":"USD","direction":"inflow"}`); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	code, reports, total := listLargeTxReportsQuery(t, ts, "?status=generated")
	if code != http.StatusOK || total != 1 || len(reports) != 1 {
		t.Fatalf("generated: code = %d, total = %v, reports = %d, want 200/1/1", code, total, len(reports))
	}
	rep, _ := reports[0].(map[string]any)
	if rep["account"] != "B" || rep["status"] != "generated" {
		t.Errorf("generated row = %v, want B/generated", rep)
	}
}

func TestHTTPListLargeTxReportsStatusFiled(t *testing.T) {
	ts, _, day := setupLargeTxStatusQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file",
		`{"account":"A","day":"`+day+`","currency":"USD","direction":"inflow"}`); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	code, reports, total := listLargeTxReportsQuery(t, ts, "?status=filed")
	if code != http.StatusOK || total != 1 || len(reports) != 1 {
		t.Fatalf("filed: code = %d, total = %v, reports = %d, want 200/1/1", code, total, len(reports))
	}
	rep, _ := reports[0].(map[string]any)
	if rep["account"] != "A" || rep["status"] != "filed" || rep["filed_at"] == nil ||
		rep["content_hash"] == nil || rep["content_hash"] == "" {
		t.Errorf("filed row = %v, want A/filed with filed_at and content_hash", rep)
	}
}

func TestHTTPListLargeTxReportsStatusMovesOnFile(t *testing.T) {
	ts, _, day := setupLargeTxStatusQueue(t)
	if _, _, total := listLargeTxReportsQuery(t, ts, "?status=generated"); total != 2 {
		t.Fatalf("generated before filing total = %v, want 2", total)
	}
	if _, reports, total := listLargeTxReportsQuery(t, ts, "?status=filed"); total != 0 || len(reports) != 0 {
		t.Fatalf("filed before filing: total = %v, reports = %d, want 0/0 ([] never null)", total, len(reports))
	}
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file",
		`{"account":"B","day":"`+day+`","currency":"USD","direction":"outflow"}`); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	if _, _, total := listLargeTxReportsQuery(t, ts, "?status=generated"); total != 1 {
		t.Errorf("generated after filing total = %v, want 1", total)
	}
	if _, _, total := listLargeTxReportsQuery(t, ts, "?status=filed"); total != 1 {
		t.Errorf("filed after filing total = %v, want 1", total)
	}
}

func TestHTTPListLargeTxReportsStatusEmptyIsAll(t *testing.T) {
	ts, _, _ := setupLargeTxStatusQueue(t)
	for _, query := range []string{"", "?status="} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != 2 || len(reports) != 2 {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/2/2", query, code, total, len(reports))
		}
	}
}

func TestHTTPListLargeTxReportsStatusUnknown(t *testing.T) {
	ts, _, _ := setupLargeTxStatusQueue(t)
	for _, query := range []string{"?status=pending", "?status=GENERATED", "?status=Filed"} {
		code, out := getJSON(t, ts.URL+"/compliance/large-tx-reports"+query)
		if code != http.StatusBadRequest {
			t.Errorf("query %q: code = %d, want 400 (body %v)", query, code, out)
		}
	}
}

func TestListLargeTxReportsByStatusUnknown(t *testing.T) {
	_, l, _ := setupLargeTxStatusQueue(t)
	for _, status := range []string{"", "pending", "GENERATED"} {
		if _, err := l.ListLargeTxReportsByStatus(status); !errors.Is(err, ledger.ErrInvalidLargeTxReportStatus) {
			t.Errorf("status %q: err = %v, want ErrInvalidLargeTxReportStatus", status, err)
		}
	}
	generated, err := l.ListLargeTxReportsByStatus("generated")
	if err != nil || len(generated) != 2 {
		t.Errorf("generated = %d reports, err = %v, want 2/nil", len(generated), err)
	}
}
