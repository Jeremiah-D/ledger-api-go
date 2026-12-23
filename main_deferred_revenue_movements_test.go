package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func listedDeferredRevenueMovements(t *testing.T, url, contractID string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/deferred-revenue-movements?contract_id="+contractID)
	if code != http.StatusOK {
		t.Fatalf("GET /deferred-revenue-movements status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {deferred_revenue_movements}", body)
	}
	raw, ok := body["deferred_revenue_movements"].([]any)
	if !ok {
		t.Fatalf("deferred_revenue_movements = %v, want a JSON array", body["deferred_revenue_movements"])
	}
	movements := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		movements = append(movements, item.(map[string]any))
	}
	return movements
}

func TestHTTPListDeferredRevenueMovementsUnknownContractEmpty(t *testing.T) {
	_, url := seedDeferredRevenuesServer(t)
	resp, err := http.Get(url + "/deferred-revenue-movements?contract_id=defrev-9999")
	if err != nil {
		t.Fatalf("GET /deferred-revenue-movements: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"deferred_revenue_movements":[]`) {
		t.Errorf("body = %s, want empty array, never null", raw)
	}
	if got := listedDeferredRevenueMovements(t, url, "defrev-9999"); len(got) != 0 {
		t.Errorf("movements = %v, want empty list", got)
	}
}

func TestHTTPListDeferredRevenueMovementsContractIDRequired(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	mustReceiveDeferred(t, l, "acme", 12000, "USD", 12)
	for _, suffix := range []string{"/deferred-revenue-movements", "/deferred-revenue-movements?contract_id=", "/deferred-revenue-movements?contract_id=%20%20"} {
		code, body := getJSON(t, url+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", suffix, code, body)
		}
		if _, leaked := body["deferred_revenue_movements"]; leaked {
			t.Errorf("GET %s leaked movements without contract_id: %v", suffix, body)
		}
	}
}

func TestHTTPListDeferredRevenueMovementsAppendOrderFiltered(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	first := mustReceiveDeferred(t, l, "acme", 12000, "USD", 12)
	second := mustReceiveDeferred(t, l, "globex", 9000, "USD", 3)
	if _, err := l.RecognizeRevenue(first.ID, time.Now()); err != nil {
		t.Fatalf("RecognizeRevenue first: %v", err)
	}
	if _, err := l.TerminateDeferredRevenue(second.ID, "refund"); err != nil {
		t.Fatalf("TerminateDeferredRevenue second: %v", err)
	}
	if _, err := l.RecognizeRevenue(first.ID, time.Now()); err != nil {
		t.Fatalf("RecognizeRevenue first again: %v", err)
	}
	got := listedDeferredRevenueMovements(t, url, first.ID)
	type row struct {
		kind   string
		amount float64
		status string
	}
	want := []row{
		{"receive", 12000, "active"},
		{"recognize", 1000, "active"},
		{"recognize", 1000, "active"},
	}
	if len(got) != len(want) {
		t.Fatalf("movements = %v, want %d rows for %s only", got, len(want), first.ID)
	}
	for i, w := range want {
		if got[i]["kind"] != w.kind || got[i]["contract_id"] != first.ID ||
			got[i]["amount_cents"] != w.amount || got[i]["status"] != w.status {
			t.Errorf("row %d = %v, want kind=%s contract_id=%s amount=%v status=%s",
				i, got[i], w.kind, first.ID, w.amount, w.status)
		}
		if actor, ok := got[i]["actor"].(string); !ok || actor == "" {
			t.Errorf("row %d actor = %v, want a non-empty string", i, got[i]["actor"])
		}
		if at, ok := got[i]["at"].(string); !ok || at == "" {
			t.Errorf("row %d at = %v, want a timestamp string", i, got[i]["at"])
		}
		if _, leaked := got[i]["customer"]; leaked {
			t.Errorf("row %d leaks customer identity: %v", i, got[i])
		}
	}
	// The other contract's termination is visible under its own ID.
	other := listedDeferredRevenueMovements(t, url, second.ID)
	if len(other) != 2 || other[1]["kind"] != "terminate-refund" || other[1]["status"] != "refunded" {
		t.Errorf("second contract movements = %v, want receive + terminate-refund/refunded", other)
	}
}

func TestHTTPListDeferredRevenueMovementsPureRead(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	contract := mustReceiveDeferred(t, l, "acme", 12000, "USD", 12)
	if _, err := l.RecognizeRevenue(contract.ID, time.Now()); err != nil {
		t.Fatalf("RecognizeRevenue: %v", err)
	}
	before := l.DeferredRevenueMovements(contract.ID)
	contractBefore, _ := l.DeferredRevenue(contract.ID)
	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if got := listedDeferredRevenueMovements(t, url, contract.ID); len(got) != len(before) {
			t.Fatalf("movements = %v, want %d rows", got, len(before))
		}
	}
	if after := l.DeferredRevenueMovements(contract.ID); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed movements: before=%v after=%v", before, after)
	}
	if got, _ := l.DeferredRevenue(contract.ID); got != contractBefore {
		t.Errorf("contract = %v, want %v (listing must recognize nothing)", got, contractBefore)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (listing must book nothing)", got, versionBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("Entries = %d, want %d", got, entriesBefore)
	}
	// The list route itself never receives or recognizes: POST is
	// refused and the movement log is unchanged.
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	resp, err := http.Post(srv.URL+"/deferred-revenue-movements?contract_id="+contract.ID, "application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /deferred-revenue-movements: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /deferred-revenue-movements status = %d, want 405", resp.StatusCode)
	}
	if after := l.DeferredRevenueMovements(contract.ID); !reflect.DeepEqual(before, after) {
		t.Errorf("POST changed movements: before=%v after=%v", before, after)
	}
}
