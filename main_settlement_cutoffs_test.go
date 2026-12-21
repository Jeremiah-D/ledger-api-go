package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedSettlementCutoffsServer builds a ledger with no cutoffs;
// each test seeds its own.
func seedSettlementCutoffsServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func settlementCutoffRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["settlement_cutoffs"].([]any)
	if !ok {
		t.Fatalf("settlement_cutoffs = %v, want a JSON array", body["settlement_cutoffs"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

// seedFourSettlementCutoffs configures USD, EUR, GBP and JPY
// cutoffs out of sorted order; GBP relies on the UTC default.
func seedFourSettlementCutoffs(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	for _, c := range []struct{ currency, cutoff, timezone string }{
		{"USD", "17:00", "America/New_York"},
		{"JPY", "15:30", "Asia/Tokyo"},
		{"GBP", "16:00", ""},
		{"EUR", "16:30", "Europe/Berlin"},
	} {
		if err := l.SetSettlementCutoff(c.currency, c.cutoff, c.timezone); err != nil {
			t.Fatalf("SetSettlementCutoff %s: %v", c.currency, err)
		}
	}
}

func TestHTTPListSettlementCutoffsEmpty(t *testing.T) {
	_, url := seedSettlementCutoffsServer(t)
	code, body := getJSON(t, url+"/settlement-cutoffs")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {settlement_cutoffs}", body)
	}
	if rows := settlementCutoffRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListSettlementCutoffsRowShapeAndOrder(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	code, body := getJSON(t, url+"/settlement-cutoffs")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := settlementCutoffRows(t, body)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4", len(rows))
	}
	want := []struct{ currency, cutoff, timezone string }{
		{"EUR", "16:30", "Europe/Berlin"},
		{"GBP", "16:00", "UTC"},
		{"JPY", "15:30", "Asia/Tokyo"},
		{"USD", "17:00", "America/New_York"},
	}
	for i, w := range want {
		if rows[i]["currency"] != w.currency {
			t.Errorf("rows[%d].currency = %v, want %s (sorted by currency)", i, rows[i]["currency"], w.currency)
		}
		if rows[i]["cutoff"] != w.cutoff {
			t.Errorf("rows[%d].cutoff = %v, want %s", i, rows[i]["cutoff"], w.cutoff)
		}
		if rows[i]["timezone"] != w.timezone {
			t.Errorf("rows[%d].timezone = %v, want %s", i, rows[i]["timezone"], w.timezone)
		}
		if len(rows[i]) != 3 {
			t.Errorf("rows[%d] keys = %v, want exactly currency/cutoff/timezone", i, rows[i])
		}
	}
}

func TestHTTPListSettlementCutoffsCurrencyFilter(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	_, body := getJSON(t, url+"/settlement-cutoffs?currency=USD")
	rows := settlementCutoffRows(t, body)
	if len(rows) != 1 || rows[0]["currency"] != "USD" || rows[0]["cutoff"] != "17:00" {
		t.Errorf("rows = %v, want only the USD 17:00 cutoff", rows)
	}
}

func TestHTTPListSettlementCutoffsFilterCaseInsensitive(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	_, body := getJSON(t, url+"/settlement-cutoffs?currency=%20eur%20")
	rows := settlementCutoffRows(t, body)
	if len(rows) != 1 || rows[0]["currency"] != "EUR" {
		t.Errorf("rows = %v, want only EUR for a lowercase padded filter", rows)
	}
}

func TestHTTPListSettlementCutoffsNoMatchIsEmpty(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	code, body := getJSON(t, url+"/settlement-cutoffs?currency=CHF")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200 for a valid filter with no match (body=%v)", code, body)
	}
	if rows := settlementCutoffRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list, not 404", rows)
	}
}

func TestHTTPListSettlementCutoffsInvalidCurrency(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	for _, q := range []string{
		"?currency=US", "?currency=USDD", "?currency=U1D", "?currency=U%20D",
	} {
		if code, body := getJSON(t, url+"/settlement-cutoffs"+q); code != http.StatusBadRequest {
			t.Errorf("GET %s code = %d, want 400 (body=%v)", q, code, body)
		}
	}
}

func TestHTTPListSettlementCutoffsReadOnly(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if code, _ := getJSON(t, url+"/settlement-cutoffs"); code != http.StatusOK {
			t.Fatalf("GET %d code = %d, want 200", i, code)
		}
		if code, _ := getJSON(t, url+"/settlement-cutoffs?currency=USD"); code != http.StatusOK {
			t.Fatalf("GET filtered %d code = %d, want 200", i, code)
		}
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d after reads, want unchanged %d", got, entriesBefore)
	}
	cutoffs := l.SettlementCutoffs()
	if len(cutoffs) != 4 {
		t.Fatalf("SettlementCutoffs = %d after reads, want 4 (listing must not set or clear)", len(cutoffs))
	}
	for _, c := range cutoffs {
		if c.Currency == "USD" && (c.Cutoff != "17:00" || c.Timezone != "America/New_York") {
			t.Errorf("USD = %+v after reads, want unchanged 17:00 America/New_York", c)
		}
	}
}

func TestHTTPListSettlementCutoffsMethodNotAllowed(t *testing.T) {
	_, url := seedSettlementCutoffsServer(t)
	resp, err := http.Post(url+"/settlement-cutoffs", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
