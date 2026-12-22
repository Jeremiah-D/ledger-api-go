package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func seedRebateTiersServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func rebateTierRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["rebate_tiers"].([]any)
	if !ok {
		t.Fatalf("rebate_tiers = %v, want a JSON array", body["rebate_tiers"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func TestHTTPListRebateTiersEmpty(t *testing.T) {
	_, url := seedRebateTiersServer(t)
	code, body := getJSON(t, url+"/rebate-tiers")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {rebate_tiers}", body)
	}
	if rows := rebateTierRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListRebateTiersAscendingWithFields(t *testing.T) {
	l, url := seedRebateTiersServer(t)
	if err := l.SetRebateTiers([]ledger.RebateTier{
		{MinVolumeCents: 0, RebateBps: 0},
		{MinVolumeCents: 1000000, RebateBps: 50},
		{MinVolumeCents: 10000000, RebateBps: 120},
	}); err != nil {
		t.Fatalf("SetRebateTiers: %v", err)
	}
	code, body := getJSON(t, url+"/rebate-tiers")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := rebateTierRows(t, body)
	want := []struct{ min, bps float64 }{
		{0, 0}, {1000000, 50}, {10000000, 120},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %d, want %d (%v)", len(rows), len(want), rows)
	}
	for i, w := range want {
		if rows[i]["min_volume_cents"] != w.min || rows[i]["rebate_bps"] != w.bps {
			t.Errorf("row %d = %v, want min_volume_cents %v rebate_bps %v", i, rows[i], w.min, w.bps)
		}
		if len(rows[i]) != 2 {
			t.Errorf("row %d keys = %v, want exactly min_volume_cents/rebate_bps", i, rows[i])
		}
	}
}

func TestHTTPListRebateTiersClearedIsEmpty(t *testing.T) {
	l, url := seedRebateTiersServer(t)
	if err := l.SetRebateTiers([]ledger.RebateTier{{MinVolumeCents: 0, RebateBps: 50}}); err != nil {
		t.Fatalf("SetRebateTiers: %v", err)
	}
	if err := l.SetRebateTiers(nil); err != nil {
		t.Fatalf("SetRebateTiers(nil): %v", err)
	}
	code, body := getJSON(t, url+"/rebate-tiers")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := rebateTierRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list after clear", rows)
	}
}

func TestHTTPListRebateTiersPureRead(t *testing.T) {
	l, url := seedRebateTiersServer(t)
	if err := l.SetRebateTiers([]ledger.RebateTier{
		{MinVolumeCents: 0, RebateBps: 0},
		{MinVolumeCents: 1000000, RebateBps: 50},
	}); err != nil {
		t.Fatalf("SetRebateTiers: %v", err)
	}
	before := l.RebateTiers()
	versionBefore := l.Version()
	for i := 0; i < 2; i++ {
		if code, _ := getJSON(t, url+"/rebate-tiers"); code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
	}
	if after := l.RebateTiers(); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed tiers:\nbefore=%+v\nafter=%+v", before, after)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (listing must book nothing)", got, versionBefore)
	}
}
