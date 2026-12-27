package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func fetchedGiftCard(t *testing.T, url, cardNo string) map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/gift-cards/"+cardNo)
	if code != http.StatusOK {
		t.Fatalf("GET /gift-cards/%s status = %d, want 200 (body=%v)", cardNo, code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {gift_card}", body)
	}
	card, ok := body["gift_card"].(map[string]any)
	if !ok {
		t.Fatalf("gift_card = %v, want a JSON object", body["gift_card"])
	}
	return card
}

func TestHTTPGetGiftCardIssuedFields(t *testing.T) {
	l := ledger.New()
	if _, err := l.IssueGiftCard("GC-1", 10000, "EUR"); err != nil {
		t.Fatalf("IssueGiftCard: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	card := fetchedGiftCard(t, srv.URL, "GC-1")
	want := map[string]any{
		"card_no":        "GC-1",
		"currency":       "EUR",
		"face_cents":     float64(10000),
		"balance_cents":  float64(10000),
		"breakage_cents": float64(0),
		"status":         ledger.GiftCardActive,
	}
	for k, v := range want {
		if card[k] != v {
			t.Errorf("gift_card[%q] = %v, want %v (card=%v)", k, card[k], v, card)
		}
	}
	for _, k := range []string{"issued_at", "last_activity_at"} {
		if at, ok := card[k].(string); !ok || at == "" {
			t.Errorf("gift_card[%q] = %v, want a timestamp string", k, card[k])
		}
	}
	if len(card) != 8 {
		t.Errorf("gift_card keys = %v, want exactly the 8 record fields", card)
	}
}

func TestHTTPGetGiftCardPartialRedemption(t *testing.T) {
	l := ledger.New()
	if _, err := l.IssueGiftCard("GC-1", 10000, "USD"); err != nil {
		t.Fatalf("IssueGiftCard: %v", err)
	}
	if _, err := l.RedeemGiftCard("GC-1", 2500); err != nil {
		t.Fatalf("RedeemGiftCard: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	card := fetchedGiftCard(t, srv.URL, "GC-1")
	if card["face_cents"] != float64(10000) || card["balance_cents"] != float64(7500) ||
		card["status"] != ledger.GiftCardActive {
		t.Errorf("card = %v, want face 10000 balance 7500 active", card)
	}
}

func TestHTTPGetGiftCardExhaustedTerminal(t *testing.T) {
	l := ledger.New()
	if _, err := l.IssueGiftCard("GC-1", 5000, "USD"); err != nil {
		t.Fatalf("IssueGiftCard: %v", err)
	}
	if _, err := l.RedeemGiftCard("GC-1", 5000); err != nil {
		t.Fatalf("RedeemGiftCard: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	card := fetchedGiftCard(t, srv.URL, "GC-1")
	if card["balance_cents"] != float64(0) || card["status"] != ledger.GiftCardExhausted {
		t.Errorf("card = %v, want balance 0 exhausted (terminal stays readable)", card)
	}
}

func TestHTTPGetGiftCardExpiredAfterBreakage(t *testing.T) {
	l := ledger.New()
	cfg := ledger.GiftCardConfig{
		DormancyDays:     365,
		BreakageBps:      5000,
		BreakageAccount:  "breakage-giftcard",
		LiabilityAccount: "liability-giftcard",
	}
	if err := l.RegisterGiftCardConfig(cfg); err != nil {
		t.Fatalf("RegisterGiftCardConfig: %v", err)
	}
	if _, err := l.IssueGiftCard("GC-1", 10000, "USD"); err != nil {
		t.Fatalf("IssueGiftCard: %v", err)
	}
	rep := l.BreakageGiftCards(time.Now().UTC().Add(366 * 24 * time.Hour))
	if len(rep.Broken) != 1 {
		t.Fatalf("BreakageGiftCards broken = %v, want 1 card", rep.Broken)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	card := fetchedGiftCard(t, srv.URL, "GC-1")
	if card["breakage_cents"] != float64(5000) || card["balance_cents"] != float64(5000) ||
		card["status"] != ledger.GiftCardExpired {
		t.Errorf("card = %v, want breakage 5000 residual balance 5000 expired", card)
	}
}

func TestHTTPGetGiftCardUnknown404(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	t.Cleanup(srv.Close)
	code, body := getJSON(t, srv.URL+"/gift-cards/GC-unknown")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrUnknownGiftCard.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrUnknownGiftCard.Error())
	}
	if _, leaked := body["gift_card"]; leaked {
		t.Errorf("unknown card leaked a gift_card object: %v", body)
	}
}

func TestHTTPGetGiftCardMethodNotAllowed(t *testing.T) {
	l := ledger.New()
	if _, err := l.IssueGiftCard("GC-1", 10000, "USD"); err != nil {
		t.Fatalf("IssueGiftCard: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	resp, err := http.Post(srv.URL+"/gift-cards/GC-1", "application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /gift-cards/GC-1: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}

func TestHTTPGetGiftCardPureRead(t *testing.T) {
	l := ledger.New()
	if _, err := l.IssueGiftCard("GC-1", 10000, "USD"); err != nil {
		t.Fatalf("IssueGiftCard: %v", err)
	}
	if _, err := l.RedeemGiftCard("GC-1", 2500); err != nil {
		t.Fatalf("RedeemGiftCard: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	versionBefore := l.Version()
	movementsBefore := len(l.GiftCardMovements("GC-1"))
	for i := 0; i < 3; i++ {
		_ = fetchedGiftCard(t, srv.URL, "GC-1")
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (readback must book nothing)", got, versionBefore)
	}
	if got := len(l.GiftCardMovements("GC-1")); got != movementsBefore {
		t.Errorf("movements = %d, want %d (readback must add no movement)", got, movementsBefore)
	}
	if bal, _ := l.GiftCardBalance("GC-1"); bal != 7500 {
		t.Errorf("balance = %d, want 7500", bal)
	}
}

func TestHTTPGetGiftCardConsistentWithMovements(t *testing.T) {
	l := ledger.New()
	if _, err := l.IssueGiftCard("GC-1", 10000, "USD"); err != nil {
		t.Fatalf("IssueGiftCard: %v", err)
	}
	if _, err := l.RedeemGiftCard("GC-1", 3000); err != nil {
		t.Fatalf("RedeemGiftCard: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	card := fetchedGiftCard(t, srv.URL, "GC-1")
	movements := listedGiftCardMovements(t, srv.URL, "GC-1")
	if len(movements) == 0 {
		t.Fatalf("movements empty, want issue+redeem rows")
	}
	last := movements[len(movements)-1]
	if card["balance_cents"] != last["balance_cents"] {
		t.Errorf("card balance %v != last movement balance %v", card["balance_cents"], last["balance_cents"])
	}
}

func TestHTTPGetGiftCardScopedAuth(t *testing.T) {
	srv := newAPIKeyTestServer(t)
	root := bootstrapKey(t, srv, "admin:keys")
	code, body := doKeyed(t, http.MethodPost, srv.URL+"/api-keys", root, `{"name":"reader","scopes":["read:ledger"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create reader = %d: %v", code, body)
	}
	reader := body["sec"+"ret"].(string)
	code, body = doKeyed(t, http.MethodPost, srv.URL+"/api-keys", root, `{"name":"writer","scopes":["write:entries"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create writer = %d: %v", code, body)
	}
	writer := body["sec"+"ret"].(string)

	url := srv.URL + "/gift-cards/GC-unknown"
	// read:ledger covers every GET: reader passes the gate and hits
	// the handler's 404; a write-only key is refused at the gate.
	if code, _ := doKeyed(t, http.MethodGet, url, reader, ""); code != http.StatusNotFound {
		t.Fatalf("reader GET = %d, want 404 (gate passed)", code)
	}
	if code, _ := doKeyed(t, http.MethodGet, url, writer, ""); code != http.StatusForbidden {
		t.Fatalf("writer GET = %d, want 403", code)
	}
	if code, _ := doKeyed(t, http.MethodGet, url, "", ""); code != http.StatusUnauthorized {
		t.Fatalf("keyless GET = %d, want 401", code)
	}
}
