package main

import (
	"net/http"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// The currency tests reuse setupLargeTxAccountQueue: six reports —
// today USD A inflow/outflow and B inflow/outflow, yesterday EUR
// A inflow and C outflow.

func TestHTTPListLargeTxReportsCurrencyAcrossAccountsDaysDirections(t *testing.T) {
	ts, _, today := setupLargeTxAccountQueue(t)
	code, reports, total := listLargeTxReportsQuery(t, ts, "?currency=USD")
	if code != http.StatusOK || total != 4 || len(reports) != 4 {
		t.Fatalf("currency=USD: code = %d, total = %v, reports = %d, want 200/4/4", code, total, len(reports))
	}
	// Four-part order within today: A before B, inflow before
	// outflow; every row is USD.
	want := [][2]string{
		{"A", "inflow"},
		{"A", "outflow"},
		{"B", "inflow"},
		{"B", "outflow"},
	}
	for i, w := range want {
		rep, _ := reports[i].(map[string]any)
		if rep["account"] != w[0] || rep["currency"] != "USD" || rep["direction"] != w[1] || rep["day"] != today {
			t.Errorf("row %d = %v, want %s/USD/%s/%s", i, rep, w[0], w[1], today)
		}
	}
	// The other currency spans yesterday's two accounts/directions.
	code, reports, total = listLargeTxReportsQuery(t, ts, "?currency=EUR")
	if code != http.StatusOK || total != 2 || len(reports) != 2 {
		t.Fatalf("currency=EUR: code = %d, total = %v, reports = %d, want 200/2/2", code, total, len(reports))
	}
	for i, w := range [][2]string{{"A", "inflow"}, {"C", "outflow"}} {
		rep, _ := reports[i].(map[string]any)
		if rep["account"] != w[0] || rep["currency"] != "EUR" || rep["direction"] != w[1] || rep["day"] == today {
			t.Errorf("EUR row %d = %v, want %s/EUR/%s yesterday", i, rep, w[0], w[1])
		}
	}
}

func TestHTTPListLargeTxReportsCurrencyStatusIntersection(t *testing.T) {
	ts, _, today := setupLargeTxAccountQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file",
		`{"account":"A","day":"`+today+`","currency":"USD","direction":"inflow"}`); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	for query, want := range map[string]float64{
		"?status=filed&currency=USD":     1,
		"?status=generated&currency=USD": 3,
		"?status=filed&currency=EUR":     0,
		"?status=generated&currency=EUR": 2,
	} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != want || float64(len(reports)) != want {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/%v/%v",
				query, code, total, len(reports), want, want)
		}
	}
	// The filed intersection row is A's filed USD report, hash-sealed.
	_, reports, _ := listLargeTxReportsQuery(t, ts, "?status=filed&currency=USD")
	rep, _ := reports[0].(map[string]any)
	if rep["account"] != "A" || rep["currency"] != "USD" || rep["status"] != "filed" ||
		rep["filed_at"] == nil || rep["content_hash"] == nil || rep["content_hash"] == "" {
		t.Errorf("filed row = %v, want A/USD/filed with filed_at and content_hash", rep)
	}
}

func TestHTTPListLargeTxReportsCurrencyAccountIntersection(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	for query, want := range map[string]float64{
		"?account=A&currency=USD":                  2,
		"?account=A&currency=EUR":                  1,
		"?account=B&currency=EUR":                  0,
		"?account=C&currency=EUR":                  1,
		"?status=generated&account=A&currency=USD": 2,
		"?status=filed&account=A&currency=USD":     0,
	} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != want || float64(len(reports)) != want {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/%v/%v",
				query, code, total, len(reports), want, want)
		}
	}
}

func TestHTTPListLargeTxReportsCurrencyEmptyIsAll(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	for _, query := range []string{"?currency=", "?currency=%20%20", "?currency=%09"} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != 6 || len(reports) != 6 {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/6/6", query, code, total, len(reports))
		}
	}
}

func TestHTTPListLargeTxReportsCurrencyUnknown(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	for _, query := range []string{"?currency=JPY", "?currency=US", "?currency=USDD"} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != 0 || len(reports) != 0 {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/0/0 ([] never null, never 400)",
				query, code, total, len(reports))
		}
	}
}

func TestHTTPListLargeTxReportsCurrencyCaseExactAndTrim(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	// Exact, case-sensitive match with no normalization: "usd" is a
	// different (unknown) currency, never folded to USD.
	if code, reports, total := listLargeTxReportsQuery(t, ts, "?currency=usd"); code != http.StatusOK || total != 0 || len(reports) != 0 {
		t.Errorf("lowercase: code = %d, total = %v, reports = %d, want 200/0/0", code, total, len(reports))
	}
	// Surrounding whitespace is trimmed before the exact match, and
	// total counts the filtered rows, not the full table.
	code, reports, total := listLargeTxReportsQuery(t, ts, "?currency=%20USD%20")
	if code != http.StatusOK || total != 4 || len(reports) != 4 {
		t.Errorf("trimmed: code = %d, total = %v, reports = %d, want 200/4/4", code, total, len(reports))
	}
	if _, _, allTotal := listLargeTxReportsQuery(t, ts, ""); allTotal != 6 {
		t.Errorf("all total = %v, want 6", allTotal)
	}
}

func TestHTTPListLargeTxReportsCurrencyBadStatusStill400(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	code, out := getJSON(t, ts.URL+"/compliance/large-tx-reports?currency=USD&status=pending")
	if code != http.StatusBadRequest {
		t.Errorf("code = %d, want 400 (body %v)", code, out)
	}
}

func TestListLargeTxReportsByCurrencyLedger(t *testing.T) {
	_, l, today := setupLargeTxAccountQueue(t)
	got := l.ListLargeTxReportsByCurrency("USD")
	if len(got) != 4 {
		t.Fatalf("ListLargeTxReportsByCurrency(USD) = %d reports, want 4", len(got))
	}
	for _, rep := range got {
		if rep.Currency != "USD" {
			t.Errorf("row currency = %q, want USD", rep.Currency)
		}
	}
	if got[0].Account != "A" || got[0].Day != today || got[0].Direction != ledger.LargeTxInflow ||
		got[3].Account != "B" || got[3].Direction != ledger.LargeTxOutflow {
		t.Errorf("order = %v..%v, want A/inflow first, B/outflow last (four-part order)", got[0], got[3])
	}
	// Value copies: mutating a returned report must not leak back.
	got[0].Status = ledger.LargeTxFiled
	if again := l.ListLargeTxReportsByCurrency("USD"); again[0].Status != ledger.LargeTxGenerated {
		t.Errorf("after mutation status = %q, want generated (copy)", again[0].Status)
	}
	if unknown := l.ListLargeTxReportsByCurrency("JPY"); unknown == nil || len(unknown) != 0 {
		t.Errorf("unknown = %v, want empty non-nil", unknown)
	}
	if lower := l.ListLargeTxReportsByCurrency("usd"); lower == nil || len(lower) != 0 {
		t.Errorf("lowercase = %v, want empty non-nil (case-sensitive, no normalization)", lower)
	}
}
