package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func listedGiftCardMovements(t *testing.T, url, cardNo string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/gift-card-movements?card_no="+cardNo)
	if code != http.StatusOK {
		t.Fatalf("GET /gift-card-movements status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {gift_card_movements}", body)
	}
	raw, ok := body["gift_card_movements"].([]any)
	if !ok {
		t.Fatalf("gift_card_movements = %v, want a JSON array", body["gift_card_movements"])
	}
	movements := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		movements = append(movements, item.(map[string]any))
	}
	return movements
}

func TestHTTPListGiftCardMovementsUnknownCardEmpty(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/gift-card-movements?card_no=GC-unknown")
	if err != nil {
		t.Fatalf("GET /gift-card-movements: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"gift_card_movements":[]`) {
		t.Errorf("body = %s, want empty array, never null", raw)
	}
	if got := listedGiftCardMovements(t, srv.URL, "GC-unknown"); len(got) != 0 {
		t.Errorf("movements = %v, want empty list", got)
	}
}

func TestHTTPListGiftCardMovementsCardNoRequired(t *testing.T) {
	l := ledger.New()
	if _, err := l.IssueGiftCard("GC-1", 10000, "USD"); err != nil {
		t.Fatalf("IssueGiftCard: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	for _, suffix := range []string{"/gift-card-movements", "/gift-card-movements?card_no=", "/gift-card-movements?card_no=%20%20"} {
		code, body := getJSON(t, srv.URL+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", suffix, code, body)
		}
		if _, leaked := body["gift_card_movements"]; leaked {
			t.Errorf("GET %s leaked movements without card_no: %v", suffix, body)
		}
	}
}

func TestHTTPListGiftCardMovementsAppendOrderFiltered(t *testing.T) {
	l := ledger.New()
	if _, err := l.IssueGiftCard("GC-1", 10000, "USD"); err != nil {
		t.Fatalf("IssueGiftCard GC-1: %v", err)
	}
	if _, err := l.IssueGiftCard("GC-2", 5000, "USD"); err != nil {
		t.Fatalf("IssueGiftCard GC-2: %v", err)
	}
	if _, err := l.RedeemGiftCard("GC-1", 2500); err != nil {
		t.Fatalf("RedeemGiftCard GC-1: %v", err)
	}
	if _, err := l.RedeemGiftCard("GC-2", 5000); err != nil {
		t.Fatalf("RedeemGiftCard GC-2: %v", err)
	}
	if _, err := l.RedeemGiftCard("GC-1", 500); err != nil {
		t.Fatalf("RedeemGiftCard GC-1 again: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	got := listedGiftCardMovements(t, srv.URL, "GC-1")
	type row struct {
		kind    string
		amount  float64
		balance float64
	}
	want := []row{
		{"issue", 10000, 10000},
		{"redeem", 2500, 7500},
		{"redeem", 500, 7000},
	}
	if len(got) != len(want) {
		t.Fatalf("movements = %v, want %d rows for GC-1 only", got, len(want))
	}
	for i, w := range want {
		if got[i]["kind"] != w.kind || got[i]["card_no"] != "GC-1" ||
			got[i]["amount_cents"] != w.amount || got[i]["balance_cents"] != w.balance {
			t.Errorf("row %d = %v, want kind=%s card_no=GC-1 amount=%v balance=%v",
				i, got[i], w.kind, w.amount, w.balance)
		}
		if at, ok := got[i]["at"].(string); !ok || at == "" {
			t.Errorf("row %d at = %v, want a timestamp string", i, got[i]["at"])
		}
	}
}

func TestHTTPListGiftCardMovementsPureRead(t *testing.T) {
	l := ledger.New()
	if _, err := l.IssueGiftCard("GC-1", 10000, "USD"); err != nil {
		t.Fatalf("IssueGiftCard: %v", err)
	}
	if _, err := l.RedeemGiftCard("GC-1", 2500); err != nil {
		t.Fatalf("RedeemGiftCard: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	before := l.GiftCardMovements("GC-1")
	balanceBefore, _ := l.GiftCardBalance("GC-1")
	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if got := listedGiftCardMovements(t, srv.URL, "GC-1"); len(got) != len(before) {
			t.Fatalf("movements = %v, want %d rows", got, len(before))
		}
	}
	if after := l.GiftCardMovements("GC-1"); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed movements: before=%v after=%v", before, after)
	}
	if got, _ := l.GiftCardBalance("GC-1"); got != balanceBefore {
		t.Errorf("balance = %d, want %d (listing must redeem nothing)", got, balanceBefore)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (listing must book nothing)", got, versionBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("Entries = %d, want %d", got, entriesBefore)
	}
	// The list route itself never issues or redeems: POST is refused
	// and the movement log is unchanged.
	resp, err := http.Post(srv.URL+"/gift-card-movements?card_no=GC-1", "application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /gift-card-movements: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /gift-card-movements status = %d, want 405", resp.StatusCode)
	}
	if after := l.GiftCardMovements("GC-1"); !reflect.DeepEqual(before, after) {
		t.Errorf("POST changed movements: before=%v after=%v", before, after)
	}
}
