package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedDividendsServer builds a ledger with no dividends; each
// test seeds its own.
func seedDividendsServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func dividendRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["dividends"].([]any)
	if !ok {
		t.Fatalf("dividends = %v, want a JSON array", body["dividends"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func mustDeclareDividendHTTP(t *testing.T, l *ledger.Ledger, pool string, total int64, currency string, day time.Time) ledger.DividendReceipt {
	t.Helper()
	r, err := l.DeclareDividend(ledger.AccountID(pool), total, currency, []ledger.DividendHolder{
		{Account: "holder-a", SharesBps: 6000},
		{Account: "holder-b", SharesBps: 4000},
	}, day)
	if err != nil {
		t.Fatalf("DeclareDividend %s/%s: %v", pool, currency, err)
	}
	return r
}

// seedThreeDividends declares two live dividends and one voided
// one, in scrambled ID order: pool-eur EUR live,
// retained-earnings USD live (Oct), retained-earnings USD
// voided (Nov).
func seedThreeDividends(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	oct := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	nov := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	voided := mustDeclareDividendHTTP(t, l, "retained-earnings", 20000, "USD", nov)
	mustDeclareDividendHTTP(t, l, "pool-eur", 5000, "EUR", oct)
	mustDeclareDividendHTTP(t, l, "retained-earnings", 10000, "USD", oct)
	if _, err := l.VoidDividend(voided.DividendID, "operator-1"); err != nil {
		t.Fatalf("VoidDividend: %v", err)
	}
}

func TestHTTPListDividendsEmpty(t *testing.T) {
	_, url := seedDividendsServer(t)
	code, body := getJSON(t, url+"/dividends")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {dividends}", body)
	}
	if rows := dividendRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListDividendsRowShapeAndOrder(t *testing.T) {
	l, url := seedDividendsServer(t)
	seedThreeDividends(t, l)
	code, body := getJSON(t, url+"/dividends")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := dividendRows(t, body)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	wantOrder := []string{
		"dividend/pool-eur/2026-10-15",
		"dividend/retained-earnings/2026-10-15",
		"dividend/retained-earnings/2026-11-15",
	}
	for i, want := range wantOrder {
		if rows[i]["dividend_id"] != want {
			t.Errorf("rows[%d].dividend_id = %v, want %s (sorted by dividend ID)", i, rows[i]["dividend_id"], want)
		}
	}
	live := rows[1]
	if live["pool"] != "retained-earnings" || live["currency"] != "USD" || live["total_cents"] != float64(10000) {
		t.Errorf("live row = %v, want retained-earnings/USD/10000", live)
	}
	if _, ok := live["voided_at"]; ok {
		t.Errorf("live row voided_at = %v, want absent", live["voided_at"])
	}
	payouts, ok := live["payouts"].([]any)
	if !ok || len(payouts) != 2 {
		t.Fatalf("live payouts = %v, want 2 payouts", live["payouts"])
	}
	first := payouts[0].(map[string]any)
	if first["account"] != "holder-a" || first["amount_cents"] != float64(6000) {
		t.Errorf("payouts[0] = %v, want holder-a/6000", first)
	}
	if _, ok := rows[2]["voided_at"].(string); !ok {
		t.Errorf("voided row voided_at = %v, want a timestamp string", rows[2]["voided_at"])
	}
}

func TestHTTPListDividendsCurrencyFilter(t *testing.T) {
	l, url := seedDividendsServer(t)
	seedThreeDividends(t, l)
	_, body := getJSON(t, url+"/dividends?currency=EUR")
	rows := dividendRows(t, body)
	if len(rows) != 1 || rows[0]["pool"] != "pool-eur" {
		t.Errorf("rows = %v, want only the EUR dividend", rows)
	}
}

func TestHTTPListDividendsPoolFilter(t *testing.T) {
	l, url := seedDividendsServer(t)
	seedThreeDividends(t, l)
	_, body := getJSON(t, url+"/dividends?pool=retained-earnings")
	rows := dividendRows(t, body)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want both retained-earnings dividends", len(rows))
	}
	for _, row := range rows {
		if row["pool"] != "retained-earnings" {
			t.Errorf("row pool = %v, want retained-earnings", row["pool"])
		}
	}
}

func TestHTTPListDividendsVoidedFilters(t *testing.T) {
	l, url := seedDividendsServer(t)
	seedThreeDividends(t, l)
	_, body := getJSON(t, url+"/dividends?voided=true")
	rows := dividendRows(t, body)
	if len(rows) != 1 || rows[0]["dividend_id"] != "dividend/retained-earnings/2026-11-15" {
		t.Errorf("voided=true rows = %v, want only the voided dividend", rows)
	}
	_, body = getJSON(t, url+"/dividends?voided=false")
	rows = dividendRows(t, body)
	if len(rows) != 2 {
		t.Fatalf("voided=false rows = %d, want the 2 live dividends", len(rows))
	}
	for _, row := range rows {
		if _, ok := row["voided_at"]; ok {
			t.Errorf("voided=false row %v carries voided_at", row["dividend_id"])
		}
	}
}

func TestHTTPListDividendsFiltersIntersect(t *testing.T) {
	l, url := seedDividendsServer(t)
	seedThreeDividends(t, l)
	_, body := getJSON(t, url+"/dividends?currency=USD&pool=retained-earnings&voided=false")
	rows := dividendRows(t, body)
	if len(rows) != 1 || rows[0]["dividend_id"] != "dividend/retained-earnings/2026-10-15" {
		t.Errorf("rows = %v, want only the live USD retained-earnings dividend", rows)
	}
	_, body = getJSON(t, url+"/dividends?currency=EUR&voided=true")
	if rows := dividendRows(t, body); len(rows) != 0 {
		t.Errorf("EUR+voided rows = %v, want empty intersection", rows)
	}
}

func TestHTTPListDividendsInvalidVoided(t *testing.T) {
	l, url := seedDividendsServer(t)
	seedThreeDividends(t, l)
	for _, q := range []string{"yes", "1", "voided"} {
		code, body := getJSON(t, url+"/dividends?voided="+q)
		if code != http.StatusBadRequest {
			t.Errorf("voided=%s status = %d, want 400 (body=%v)", q, code, body)
		}
	}
}

func TestHTTPListDividendsNoMatchIsEmpty(t *testing.T) {
	l, url := seedDividendsServer(t)
	seedThreeDividends(t, l)
	code, body := getJSON(t, url+"/dividends?currency=JPY")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for a valid filter with no match (body=%v)", code, body)
	}
	if rows := dividendRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list, not 404", rows)
	}
}

func TestHTTPListDividendsReadOnly(t *testing.T) {
	l, url := seedDividendsServer(t)
	seedThreeDividends(t, l)
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if code, _ := getJSON(t, url+"/dividends"); code != http.StatusOK {
			t.Fatalf("GET %d status = %d, want 200", i, code)
		}
		if code, _ := getJSON(t, url+"/dividends?voided=true"); code != http.StatusOK {
			t.Fatalf("GET voided %d status = %d, want 200", i, code)
		}
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d after reads, want unchanged %d (no declare/void side effects)", got, entriesBefore)
	}
	divs := l.Dividends()
	if len(divs) != 3 {
		t.Fatalf("Dividends = %d after reads, want 3", len(divs))
	}
	voided := 0
	for _, d := range divs {
		if d.VoidedAt != nil {
			voided++
		}
	}
	if voided != 1 {
		t.Errorf("voided count = %d after reads, want still 1", voided)
	}
}

func TestHTTPListDividendsMethodNotAllowed(t *testing.T) {
	_, url := seedDividendsServer(t)
	resp, err := http.Post(url+"/dividends", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
