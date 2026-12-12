package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func listLargeTxReports(t *testing.T, ts *httptest.Server) (int, []any, float64) {
	t.Helper()
	code, out := getJSON(t, ts.URL+"/compliance/large-tx-reports")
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

func TestHTTPListLargeTxReportsEmpty(t *testing.T) {
	l := ledger.New(ledger.WithLargeTxThresholds(map[string]int64{"USD": 100000}))
	ts := httptest.NewServer(newServer(l).handler())
	defer ts.Close()

	code, reports, total := listLargeTxReports(t, ts)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(reports) != 0 || total != 0 {
		t.Errorf("empty queue: reports = %v, total = %v, want [] and 0", reports, total)
	}
}

func TestHTTPListLargeTxReports(t *testing.T) {
	l := ledger.New(ledger.WithLargeTxThresholds(map[string]int64{"USD": 100000, "EUR": 100000}))
	srv := newServer(l)
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	now := time.Now().UTC()
	day := now.Format("2006-01-02")
	for _, e := range []ledger.JournalEntry{
		{ID: "e1", DebitAccount: "A", CreditAccount: "B", AmountCents: 150000, Currency: "USD", CreatedAt: now},
		{ID: "e2", DebitAccount: "A", CreditAccount: "C", AmountCents: 120000, Currency: "EUR", CreatedAt: now},
	} {
		if _, _, err := l.Post(e); err != nil {
			t.Fatalf("Post %s: %v", e.ID, err)
		}
	}
	if status, out := postLargeTxReports(t, ts, `{"day":"`+day+`"}`); status != http.StatusOK || out["generated"] != float64(4) {
		t.Fatalf("generate: status = %d, body = %v", status, out)
	}

	// Sorted by (day, account, currency, direction): A/EUR/inflow,
	// A/USD/inflow, B/USD/outflow, C/EUR/outflow.
	code, reports, total := listLargeTxReports(t, ts)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if total != float64(len(reports)) || total != 4 {
		t.Fatalf("total = %v, reports = %d, want 4 and 4", total, len(reports))
	}
	want := [][3]string{
		{"A", "EUR", "inflow"},
		{"A", "USD", "inflow"},
		{"B", "USD", "outflow"},
		{"C", "EUR", "outflow"},
	}
	for i, w := range want {
		rep, ok := reports[i].(map[string]any)
		if !ok {
			t.Fatalf("reports[%d] = %v, want object", i, reports[i])
		}
		if rep["account"] != w[0] || rep["currency"] != w[1] || rep["direction"] != w[2] {
			t.Errorf("reports[%d] = %v/%v/%v, want %v/%v/%v",
				i, rep["account"], rep["currency"], rep["direction"], w[0], w[1], w[2])
		}
		if rep["status"] != "generated" || rep["day"] != day {
			t.Errorf("reports[%d] status/day = %v/%v, want generated/%s", i, rep["status"], rep["day"], day)
		}
		if _, dup := rep["duplicate"]; dup {
			t.Errorf("reports[%d] carries duplicate, want stored value omitted", i)
		}
	}

	// Filing one report shows up in the list with its seal.
	fileBody := `{"account":"A","day":"` + day + `","currency":"USD","direction":"inflow"}`
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file", fileBody); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	_, reports, total = listLargeTxReports(t, ts)
	if total != 4 {
		t.Fatalf("total after filing = %v, want 4", total)
	}
	filed, _ := reports[1].(map[string]any)
	if filed["status"] != "filed" || filed["filed_at"] == nil || filed["content_hash"] == nil || filed["content_hash"] == "" {
		t.Errorf("filed row = %v, want status filed with filed_at and content_hash", filed)
	}
	// The list is read-only: it moves no compliance counter.
	if got := srv.metrics.LargeTxReportsTotal.Load(); got != 4 {
		t.Errorf("ledger_large_tx_reports_total = %d, want 4", got)
	}
	if got := srv.metrics.LargeTxFiledTotal.Load(); got != 1 {
		t.Errorf("ledger_large_tx_filed_total = %d, want 1", got)
	}

	// POST generation on the same path is undisturbed: a replay.
	if status, out := postLargeTxReports(t, ts, `{"day":"`+day+`"}`); status != http.StatusOK ||
		out["generated"] != float64(0) || out["duplicates"] != float64(4) {
		t.Fatalf("replay after list: status = %d, body = %v", status, out)
	}
}

func TestListLargeTxReportsDeepCopy(t *testing.T) {
	l := ledger.New(ledger.WithLargeTxThresholds(map[string]int64{"USD": 100000}))
	now := time.Now().UTC()
	day := now.Format("2006-01-02")
	if _, _, err := l.Post(ledger.JournalEntry{ID: "e1", DebitAccount: "A", CreditAccount: "B", AmountCents: 150000, Currency: "USD", CreatedAt: now}); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if _, err := l.GenerateLargeTxReports(day); err != nil {
		t.Fatalf("GenerateLargeTxReports: %v", err)
	}
	if _, err := l.FileLargeTxReport("A", day, "USD", ledger.LargeTxInflow); err != nil {
		t.Fatalf("FileLargeTxReport: %v", err)
	}

	listed := l.ListLargeTxReports()
	if len(listed) != 2 {
		t.Fatalf("listed = %d, want 2", len(listed))
	}
	// Mutating a listed copy (including through FiledAt) must not reach
	// the stored report.
	for i := range listed {
		if listed[i].FiledAt != nil {
			*listed[i].FiledAt = time.Time{}
		}
		listed[i].Status = ledger.LargeTxGenerated
	}
	again := l.ListLargeTxReports()
	for _, rep := range again {
		if rep.Account == "A" {
			if rep.Status != ledger.LargeTxFiled || rep.FiledAt == nil || rep.FiledAt.IsZero() {
				t.Errorf("stored filed report mutated through list copy: %+v", rep)
			}
		}
	}
}
