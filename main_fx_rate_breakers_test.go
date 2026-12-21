package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedFXRateBreakersServer builds a ledger with no breakers;
// each test seeds its own.
func seedFXRateBreakersServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func fxRateBreakerRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["fx_rate_breakers"].([]any)
	if !ok {
		t.Fatalf("fx_rate_breakers = %v, want a JSON array", body["fx_rate_breakers"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

// seedFourFXRateBreakers quotes and arms USD->EUR, USD->GBP,
// EUR->USD and GBP->USD out of sorted order.
func seedFourFXRateBreakers(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	for _, b := range []struct {
		from, to string
		num, den int64
		maxBps   int64
	}{
		{"USD", "GBP", 79, 100, 300},
		{"GBP", "USD", 127, 100, 250},
		{"USD", "EUR", 92, 100, 200},
		{"EUR", "USD", 108, 100, 150},
	} {
		if err := l.SetFXRate(b.from, b.to, b.num, b.den); err != nil {
			t.Fatalf("SetFXRate %s->%s: %v", b.from, b.to, err)
		}
		if _, err := l.SetFXRateBreaker(b.from, b.to, b.maxBps); err != nil {
			t.Fatalf("SetFXRateBreaker %s->%s: %v", b.from, b.to, err)
		}
	}
}

func TestHTTPListFXRateBreakersEmpty(t *testing.T) {
	_, url := seedFXRateBreakersServer(t)
	code, body := getJSON(t, url+"/fx-rate-breakers")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {fx_rate_breakers}", body)
	}
	if rows := fxRateBreakerRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListFXRateBreakersRowShapeAndOrder(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	code, body := getJSON(t, url+"/fx-rate-breakers")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := fxRateBreakerRows(t, body)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4", len(rows))
	}
	want := []struct {
		from, to string
		maxBps   float64
		anchorN  float64
		anchorD  float64
	}{
		{"EUR", "USD", 150, 108, 100}, {"GBP", "USD", 250, 127, 100},
		{"USD", "EUR", 200, 92, 100}, {"USD", "GBP", 300, 79, 100},
	}
	for i, w := range want {
		if rows[i]["from_currency"] != w.from || rows[i]["to_currency"] != w.to {
			t.Errorf("rows[%d] = %v->%v, want %s->%s (sorted by from, to)",
				i, rows[i]["from_currency"], rows[i]["to_currency"], w.from, w.to)
		}
		if rows[i]["max_deviation_bps"] != w.maxBps {
			t.Errorf("rows[%d].max_deviation_bps = %v, want %v", i, rows[i]["max_deviation_bps"], w.maxBps)
		}
		if rows[i]["anchor_num"] != w.anchorN || rows[i]["anchor_den"] != w.anchorD {
			t.Errorf("rows[%d] anchor = %v/%v, want %v/%v",
				i, rows[i]["anchor_num"], rows[i]["anchor_den"], w.anchorN, w.anchorD)
		}
		if rows[i]["tripped"] != false {
			t.Errorf("rows[%d].tripped = %v, want false", i, rows[i]["tripped"])
		}
		if rows[i]["tripped_at"] != "0001-01-01T00:00:00Z" {
			t.Errorf("rows[%d].tripped_at = %v, want zero time while untripped", i, rows[i]["tripped_at"])
		}
		if len(rows[i]) != 8 {
			t.Errorf("rows[%d] keys = %v, want exactly from/to/max_deviation_bps/anchor_num/anchor_den/anchor_version/tripped/tripped_at (trip rate/deviation omitted until tripped)", i, rows[i])
		}
	}
}

func TestHTTPListFXRateBreakersFromFilter(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	_, body := getJSON(t, url+"/fx-rate-breakers?from_currency=USD")
	rows := fxRateBreakerRows(t, body)
	if len(rows) != 2 || rows[0]["to_currency"] != "EUR" || rows[1]["to_currency"] != "GBP" {
		t.Errorf("rows = %v, want USD->EUR then USD->GBP", rows)
	}
}

func TestHTTPListFXRateBreakersToFilter(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	_, body := getJSON(t, url+"/fx-rate-breakers?to_currency=USD")
	rows := fxRateBreakerRows(t, body)
	if len(rows) != 2 || rows[0]["from_currency"] != "EUR" || rows[1]["from_currency"] != "GBP" {
		t.Errorf("rows = %v, want EUR->USD then GBP->USD", rows)
	}
}

func TestHTTPListFXRateBreakersFiltersIntersectCaseInsensitive(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	_, body := getJSON(t, url+"/fx-rate-breakers?from_currency=usd&to_currency=eur")
	rows := fxRateBreakerRows(t, body)
	if len(rows) != 1 || rows[0]["max_deviation_bps"] != float64(200) {
		t.Errorf("rows = %v, want only USD->EUR at 200bps (lowercase filters match)", rows)
	}
	_, body = getJSON(t, url+"/fx-rate-breakers?from_currency=EUR&to_currency=GBP")
	if rows := fxRateBreakerRows(t, body); len(rows) != 0 {
		t.Errorf("EUR+GBP rows = %v, want empty intersection", rows)
	}
}

func TestHTTPListFXRateBreakersNoMatchIsEmpty(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	code, body := getJSON(t, url+"/fx-rate-breakers?from_currency=JPY")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200 for a valid filter with no match (body=%v)", code, body)
	}
	if rows := fxRateBreakerRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list, not 404", rows)
	}
}

func TestHTTPListFXRateBreakersInvalidCurrency(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	for _, q := range []string{
		"?from_currency=US", "?from_currency=USDD", "?from_currency=U1D",
		"?to_currency=EU", "?to_currency=E%20R",
	} {
		if code, body := getJSON(t, url+"/fx-rate-breakers"+q); code != http.StatusBadRequest {
			t.Errorf("GET %s code = %d, want 400 (body=%v)", q, code, body)
		}
	}
}

func TestHTTPListFXRateBreakersReadOnly(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	// Move the live mid far past the USD->EUR budget: listing
	// must not evaluate it, so the breaker stays untripped.
	if err := l.SetFXRate("USD", "EUR", 50, 100); err != nil {
		t.Fatalf("SetFXRate USD->EUR move: %v", err)
	}
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if code, _ := getJSON(t, url+"/fx-rate-breakers"); code != http.StatusOK {
			t.Fatalf("GET %d code = %d, want 200", i, code)
		}
		if code, _ := getJSON(t, url+"/fx-rate-breakers?from_currency=USD&to_currency=EUR"); code != http.StatusOK {
			t.Fatalf("GET filtered %d code = %d, want 200", i, code)
		}
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d after reads, want unchanged %d", got, entriesBefore)
	}
	breakers := l.FXRateBreakers()
	if len(breakers) != 4 {
		t.Fatalf("FXRateBreakers = %d after reads, want 4 (listing must not set or remove)", len(breakers))
	}
	for _, b := range breakers {
		if b.Tripped {
			t.Errorf("%s->%s tripped after reads, want listing to never evaluate the live rate", b.FromCurrency, b.ToCurrency)
		}
		if b.FromCurrency == "USD" && b.ToCurrency == "EUR" &&
			(b.MaxDeviationBps != 200 || b.AnchorNum != 92 || b.AnchorDen != 100) {
			t.Errorf("USD->EUR = %+v after reads, want unchanged 200bps anchored 92/100", b)
		}
	}
}

func TestHTTPListFXRateBreakersMethodNotAllowed(t *testing.T) {
	_, url := seedFXRateBreakersServer(t)
	resp, err := http.Post(url+"/fx-rate-breakers", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
