package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// setupLargeTxAccountQueue generates six reports: A across two days,
// two currencies, and both directions (yesterday EUR inflow, today
// USD inflow + outflow), plus B (today USD inflow + outflow) and C
// (yesterday EUR outflow). Returns the server, ledger, and today.
func setupLargeTxAccountQueue(t *testing.T) (*httptest.Server, *ledger.Ledger, string) {
	t.Helper()
	l := ledger.New(ledger.WithLargeTxThresholds(map[string]int64{"USD": 100000, "EUR": 100000}))
	ts := httptest.NewServer(newServer(l).handler())
	t.Cleanup(ts.Close)
	now := time.Now().UTC()
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1)
	entries := []ledger.JournalEntry{
		{ID: "e1", DebitAccount: "A", CreditAccount: "B", AmountCents: 150000, Currency: "USD", CreatedAt: now},
		{ID: "e2", DebitAccount: "B", CreditAccount: "A", AmountCents: 120000, Currency: "USD", CreatedAt: now},
		{ID: "e3", DebitAccount: "A", CreditAccount: "C", AmountCents: 150000, Currency: "EUR", CreatedAt: yesterday},
	}
	for _, e := range entries {
		if _, _, err := l.Post(e); err != nil {
			t.Fatalf("Post %s: %v", e.ID, err)
		}
	}
	if status, out := postLargeTxReports(t, ts, `{"day":"`+today+`"}`); status != http.StatusOK || out["generated"] != float64(4) {
		t.Fatalf("generate today: status = %d, body = %v", status, out)
	}
	yday := yesterday.Format("2006-01-02")
	if status, out := postLargeTxReports(t, ts, `{"day":"`+yday+`"}`); status != http.StatusOK || out["generated"] != float64(2) {
		t.Fatalf("generate yesterday: status = %d, body = %v", status, out)
	}
	return ts, l, today
}

func TestHTTPListLargeTxReportsAccountAcrossDaysCurrenciesDirections(t *testing.T) {
	ts, _, today := setupLargeTxAccountQueue(t)
	code, reports, total := listLargeTxReportsQuery(t, ts, "?account=A")
	if code != http.StatusOK || total != 3 || len(reports) != 3 {
		t.Fatalf("account=A: code = %d, total = %v, reports = %d, want 200/3/3", code, total, len(reports))
	}
	// Four-part order: yesterday first, then today's inflow before
	// outflow; every row is A's.
	want := [][3]string{
		{"EUR", "inflow", ""}, // day checked separately (yesterday)
		{"USD", "inflow", today},
		{"USD", "outflow", today},
	}
	for i, w := range want {
		rep, _ := reports[i].(map[string]any)
		if rep["account"] != "A" || rep["currency"] != w[0] || rep["direction"] != w[1] {
			t.Errorf("row %d = %v, want A/%s/%s", i, rep, w[0], w[1])
		}
		if w[2] != "" && rep["day"] != w[2] {
			t.Errorf("row %d day = %v, want %s", i, rep["day"], w[2])
		}
	}
	if first, _ := reports[0].(map[string]any); first["day"] == today {
		t.Errorf("first row day = %v, want yesterday (sorted before today)", first["day"])
	}
}

func TestHTTPListLargeTxReportsAccountStatusIntersection(t *testing.T) {
	ts, _, today := setupLargeTxAccountQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file",
		`{"account":"A","day":"`+today+`","currency":"USD","direction":"inflow"}`); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	for query, want := range map[string]float64{
		"?status=filed&account=A":     1,
		"?status=generated&account=A": 2,
		"?status=filed&account=B":     0,
		"?status=generated&account=B": 2,
	} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != want || float64(len(reports)) != want {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/%v/%v",
				query, code, total, len(reports), want, want)
		}
	}
	// The filed intersection row is A's filed report, hash-sealed.
	_, reports, _ := listLargeTxReportsQuery(t, ts, "?status=filed&account=A")
	rep, _ := reports[0].(map[string]any)
	if rep["account"] != "A" || rep["status"] != "filed" || rep["filed_at"] == nil ||
		rep["content_hash"] == nil || rep["content_hash"] == "" {
		t.Errorf("filed row = %v, want A/filed with filed_at and content_hash", rep)
	}
}

func TestHTTPListLargeTxReportsAccountEmptyIsAll(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	for _, query := range []string{"?account=", "?account=%20%20", "?account=%09"} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != 6 || len(reports) != 6 {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/6/6", query, code, total, len(reports))
		}
	}
}

func TestHTTPListLargeTxReportsAccountUnknown(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	code, reports, total := listLargeTxReportsQuery(t, ts, "?account=nobody")
	if code != http.StatusOK || total != 0 || len(reports) != 0 {
		t.Errorf("unknown: code = %d, total = %v, reports = %d, want 200/0/0 ([] never null)", code, total, len(reports))
	}
}

func TestHTTPListLargeTxReportsAccountCaseExactAndTrim(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	// Exact, case-sensitive match: "a" is a different account.
	if code, reports, total := listLargeTxReportsQuery(t, ts, "?account=a"); code != http.StatusOK || total != 0 || len(reports) != 0 {
		t.Errorf("lowercase: code = %d, total = %v, reports = %d, want 200/0/0", code, total, len(reports))
	}
	// Surrounding whitespace is trimmed before the exact match, and
	// total counts the filtered rows, not the full table.
	code, reports, total := listLargeTxReportsQuery(t, ts, "?account=%20B%20")
	if code != http.StatusOK || total != 2 || len(reports) != 2 {
		t.Errorf("trimmed: code = %d, total = %v, reports = %d, want 200/2/2", code, total, len(reports))
	}
	if _, _, allTotal := listLargeTxReportsQuery(t, ts, ""); allTotal != 6 {
		t.Errorf("all total = %v, want 6", allTotal)
	}
}

func TestHTTPListLargeTxReportsAccountBadStatusStill400(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	code, out := getJSON(t, ts.URL+"/compliance/large-tx-reports?account=A&status=pending")
	if code != http.StatusBadRequest {
		t.Errorf("code = %d, want 400 (body %v)", code, out)
	}
}

func TestListLargeTxReportsByAccountLedger(t *testing.T) {
	_, l, today := setupLargeTxAccountQueue(t)
	got := l.ListLargeTxReportsByAccount("A")
	if len(got) != 3 {
		t.Fatalf("ListLargeTxReportsByAccount(A) = %d reports, want 3", len(got))
	}
	for _, rep := range got {
		if rep.Account != "A" {
			t.Errorf("row account = %q, want A", rep.Account)
		}
	}
	if got[2].Day != today || got[2].Direction != ledger.LargeTxOutflow {
		t.Errorf("last row = %v/%v, want %s/outflow (four-part order)", got[2].Day, got[2].Direction, today)
	}
	// Value copies: mutating a returned report must not leak back.
	got[0].Status = ledger.LargeTxFiled
	if again := l.ListLargeTxReportsByAccount("A"); again[0].Status != ledger.LargeTxGenerated {
		t.Errorf("after mutation status = %q, want generated (copy)", again[0].Status)
	}
	if unknown := l.ListLargeTxReportsByAccount("nobody"); unknown == nil || len(unknown) != 0 {
		t.Errorf("unknown = %v, want empty non-nil", unknown)
	}
}
