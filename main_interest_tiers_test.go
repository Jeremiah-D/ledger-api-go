package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func seedInterestTiersServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func interestTierRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["interest_tiers"].([]any)
	if !ok {
		t.Fatalf("interest_tiers = %v, want a JSON array", body["interest_tiers"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func TestHTTPListInterestTiersEmpty(t *testing.T) {
	_, url := seedInterestTiersServer(t)
	code, body := getJSON(t, url+"/interest-tiers")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {interest_tiers}", body)
	}
	if rows := interestTierRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListInterestTiersAscendingWithFields(t *testing.T) {
	l, url := seedInterestTiersServer(t)
	if err := l.SetInterestTiers([]ledger.InterestTier{
		{MinCents: 0, RateBps: 500},
		{MinCents: 1000000, RateBps: 300},
		{MinCents: 10000000, RateBps: 150},
	}); err != nil {
		t.Fatalf("SetInterestTiers: %v", err)
	}
	code, body := getJSON(t, url+"/interest-tiers")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := interestTierRows(t, body)
	want := []struct{ min, rate float64 }{
		{0, 500}, {1000000, 300}, {10000000, 150},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %d, want %d (%v)", len(rows), len(want), rows)
	}
	for i, w := range want {
		if rows[i]["min_cents"] != w.min || rows[i]["rate_bps"] != w.rate {
			t.Errorf("row %d = %v, want min_cents %v rate_bps %v", i, rows[i], w.min, w.rate)
		}
		if len(rows[i]) != 2 {
			t.Errorf("row %d keys = %v, want exactly min_cents/rate_bps", i, rows[i])
		}
	}
}

func TestHTTPListInterestTiersClearedIsEmpty(t *testing.T) {
	l, url := seedInterestTiersServer(t)
	if err := l.SetInterestTiers([]ledger.InterestTier{{MinCents: 0, RateBps: 500}}); err != nil {
		t.Fatalf("SetInterestTiers: %v", err)
	}
	if err := l.SetInterestTiers(nil); err != nil {
		t.Fatalf("SetInterestTiers(nil): %v", err)
	}
	code, body := getJSON(t, url+"/interest-tiers")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := interestTierRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list after clear", rows)
	}
}

func TestHTTPListInterestTiersPureRead(t *testing.T) {
	l, url := seedInterestTiersServer(t)
	if err := l.SetInterestTiers([]ledger.InterestTier{
		{MinCents: 0, RateBps: 500},
		{MinCents: 1000000, RateBps: 300},
	}); err != nil {
		t.Fatalf("SetInterestTiers: %v", err)
	}
	before := l.InterestTiers()
	versionBefore := l.Version()
	for i := 0; i < 2; i++ {
		if code, _ := getJSON(t, url+"/interest-tiers"); code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
	}
	if after := l.InterestTiers(); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed tiers:\nbefore=%+v\nafter=%+v", before, after)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (listing must book nothing)", got, versionBefore)
	}
}
