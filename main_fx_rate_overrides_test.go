package main

import (
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func seedFXRateOverridesServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New(ledger.WithFXAccount("fx-pnl"))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func fxRateOverrideRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["fx_rate_overrides"].([]any)
	if !ok {
		t.Fatalf("fx_rate_overrides = %v, want a JSON array", body["fx_rate_overrides"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

// seedFourFXRateOverrides proposes one override per lifecycle
// state, out of sorted order: USD->EUR active, USD->GBP
// pending, EUR->USD rejected, GBP->USD expired.
func seedFourFXRateOverrides(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	propose := func(from, to string, marketNum, marketDen, num, den int64) {
		t.Helper()
		if err := l.SetFXRate(from, to, marketNum, marketDen); err != nil {
			t.Fatalf("SetFXRate %s->%s: %v", from, to, err)
		}
		if err := l.SetRateOverride(from, to, big.NewRat(num, den), 30*time.Minute, "feed quote looks stale", "alice"); err != nil {
			t.Fatalf("SetRateOverride %s->%s: %v", from, to, err)
		}
	}
	propose("USD", "GBP", 79, 100, 78, 100) // stays pending
	propose("GBP", "USD", 127, 100, 126, 100)
	if err := l.ApproveRateOverride("GBP", "USD", "bob"); err != nil {
		t.Fatalf("ApproveRateOverride GBP->USD: %v", err)
	}
	if n := l.ExpireRateOverridesAt(time.Now().Add(2 * time.Hour)); n != 1 {
		t.Fatalf("ExpireRateOverridesAt = %d, want 1", n)
	}
	propose("USD", "EUR", 108, 100, 100, 100)
	if err := l.ApproveRateOverride("USD", "EUR", "bob"); err != nil {
		t.Fatalf("ApproveRateOverride USD->EUR: %v", err)
	}
	propose("EUR", "USD", 92, 100, 90, 100)
	if _, _, err := l.RejectRateOverride("EUR", "USD", "bob", "deviation unjustified"); err != nil {
		t.Fatalf("RejectRateOverride EUR->USD: %v", err)
	}
	if got := len(l.RateOverrides()); got != 4 {
		t.Fatalf("seeded overrides = %d, want 4", got)
	}
}

func TestHTTPListFXRateOverridesEmpty(t *testing.T) {
	_, url := seedFXRateOverridesServer(t)
	code, body := getJSON(t, url+"/fx-rate-overrides")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {fx_rate_overrides}", body)
	}
	if rows := fxRateOverrideRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListFXRateOverridesSortedWithFields(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	code, body := getJSON(t, url+"/fx-rate-overrides")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := fxRateOverrideRows(t, body)
	want := []struct{ from, to, status string }{
		{"EUR", "USD", "rejected"},
		{"GBP", "USD", "expired"},
		{"USD", "EUR", "active"},
		{"USD", "GBP", "pending"},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %d, want %d (%v)", len(rows), len(want), rows)
	}
	for i, w := range want {
		if rows[i]["from_currency"] != w.from || rows[i]["to_currency"] != w.to || rows[i]["status"] != w.status {
			t.Errorf("row %d = %v, want %s->%s %s", i, rows[i], w.from, w.to, w.status)
		}
	}
	active := rows[2]
	if active["num"] != float64(1) || active["den"] != float64(1) ||
		active["market_num"] != float64(108) || active["market_den"] != float64(100) {
		t.Errorf("active rates = %v, want 1/1 vs market 108/100", active)
	}
	if active["proposer"] != "alice" || active["approver"] != "bob" ||
		active["reason"] != "feed quote looks stale" || active["ttl"] != "30m0s" {
		t.Errorf("active provenance = %v", active)
	}
	if _, ok := active["expires_at"]; !ok {
		t.Errorf("active row missing expires_at: %v", active)
	}
	if rows[3]["expires_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("pending expires_at = %v, want zero time", rows[3]["expires_at"])
	}
}

func TestHTTPListFXRateOverridesFilters(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	cases := []struct {
		query string
		want  int
	}{
		{"?from_currency=usd", 2},
		{"?to_currency=USD", 2},
		{"?from_currency=%20USD%20&to_currency=eur", 1},
		{"?status=active", 1},
		{"?status=%20PENDING%20", 1},
		{"?status=rejected", 1},
		{"?status=expired", 1},
		{"?from_currency=USD&status=active", 1},
		{"?from_currency=USD&status=rejected", 0},
		{"?from_currency=JPY", 0},
		{"?from_currency=&to_currency=&status=", 4},
	}
	for _, c := range cases {
		code, body := getJSON(t, url+"/fx-rate-overrides"+c.query)
		if code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", c.query, code)
			continue
		}
		if rows := fxRateOverrideRows(t, body); len(rows) != c.want {
			t.Errorf("%s: rows = %d, want %d", c.query, len(rows), c.want)
		}
	}
}

func TestHTTPListFXRateOverridesInvalidFilters(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	for _, q := range []string{
		"?from_currency=US", "?from_currency=USDD", "?from_currency=U1D",
		"?to_currency=eu", "?status=approved", "?status=ACTIVE1",
	} {
		if code, _ := getJSON(t, url+"/fx-rate-overrides"+q); code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", q, code)
		}
	}
}

func TestHTTPListFXRateOverridesPureRead(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	before := l.RateOverrides()
	for _, q := range []string{"", "?status=active", "?from_currency=USD"} {
		if code, _ := getJSON(t, url+"/fx-rate-overrides"+q); code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", q, code)
		}
	}
	if after := l.RateOverrides(); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed overrides:\nbefore=%+v\nafter=%+v", before, after)
	}
}
