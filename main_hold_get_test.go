package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedHoldGetServer builds one hold per lifecycle state plus a lapsed
// active hold (past ExpiresAt, never swept): h-active, h-captured,
// h-released, h-lapsed — all on account card.
func seedHoldGetServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-card", DebitAccount: "card", CreditAccount: "equity",
		AmountCents: 1_000_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	now := time.Now()
	placeHoldForList(t, l, "h-active", "card", now.Add(time.Hour))
	placeHoldForList(t, l, "h-captured", "card", now.Add(time.Hour))
	placeHoldForList(t, l, "h-released", "card", now.Add(time.Hour))
	placeHoldForList(t, l, "h-lapsed", "card", now.Add(-time.Hour))
	if _, err := l.Capture(ledger.Capture{
		ID: "cap-h-captured", HoldID: "h-captured", To: "merchant", AmountCents: 4_000,
	}); err != nil {
		t.Fatalf("Capture h-captured: %v", err)
	}
	if _, err := l.Release("h-released"); err != nil {
		t.Fatalf("Release h-released: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func TestHTTPGetHoldActive(t *testing.T) {
	_, url := seedHoldGetServer(t)
	code, body := getJSON(t, url+"/holds/h-active")
	if code != http.StatusOK {
		t.Fatalf("GET /holds/h-active status = %d, want 200 (body %v)", code, body)
	}
	if body["id"] != "h-active" || body["account"] != "card" ||
		body["amount_cents"] != float64(10_000) || body["status"] != "active" {
		t.Errorf("GET /holds/h-active = %v, want id/account/amount/status of the seeded hold", body)
	}
	if body["expires_at"] == nil || body["created_at"] == nil {
		t.Errorf("GET /holds/h-active = %v, want expires_at and created_at present", body)
	}
}

func TestHTTPGetHoldCapturedAndReleased(t *testing.T) {
	_, url := seedHoldGetServer(t)
	for id, want := range map[string]string{"h-captured": "captured", "h-released": "released"} {
		code, body := getJSON(t, url+"/holds/"+id)
		if code != http.StatusOK || body["status"] != want {
			t.Errorf("GET /holds/%s = %d %v, want 200 status %q", id, code, body, want)
		}
	}
}

// A lapsed active hold reads expired on the single read — the same
// lazy-expiry normalization as the list — while the stored record
// stays active and the sweep still owns the transition.
func TestHTTPGetHoldLapsedReadsExpired(t *testing.T) {
	l, url := seedHoldGetServer(t)
	code, body := getJSON(t, url+"/holds/h-lapsed")
	if code != http.StatusOK || body["status"] != "expired" {
		t.Fatalf("GET /holds/h-lapsed = %d %v, want 200 status expired", code, body)
	}
	stored, ok := l.GetHold("h-lapsed")
	if !ok {
		t.Fatalf("GetHold h-lapsed: not found")
	}
	if stored.Status != ledger.HoldStatusActive {
		t.Errorf("stored h-lapsed status = %q, want active (read must not sweep)", stored.Status)
	}
	if code, body := postJSON(t, url+"/holds/expire", ""); code != http.StatusOK ||
		body["expired"] != float64(1) {
		t.Fatalf("POST /holds/expire = %d %v, want 200 expired=1", code, body)
	}
}

func TestHTTPGetHoldUnknown(t *testing.T) {
	_, url := seedHoldGetServer(t)
	code, body := getJSON(t, url+"/holds/no-such-hold")
	if code != http.StatusNotFound || body["error"] != "hold not found" {
		t.Errorf("GET /holds/no-such-hold = %d %v, want 404 hold not found", code, body)
	}
}

// The single read and the list report the same effective status for
// the same ID, lapsed holds included.
func TestHTTPGetHoldMatchesList(t *testing.T) {
	_, url := seedHoldGetServer(t)
	_, list := getJSON(t, url+"/holds")
	rows, ok := list["holds"].([]any)
	if !ok || len(rows) != 4 {
		t.Fatalf("GET /holds rows = %v, want 4", list["holds"])
	}
	for _, item := range rows {
		row := item.(map[string]any)
		code, body := getJSON(t, url+"/holds/"+row["id"].(string))
		if code != http.StatusOK || body["status"] != row["status"] {
			t.Errorf("GET /holds/%s = %d status %v, want list status %v",
				row["id"], code, body["status"], row["status"])
		}
	}
}

// Another tenant's hold ID is unknown here: 404, never a leak.
func TestHTTPGetHoldTenantIsolation(t *testing.T) {
	_, url := seedHoldGetServer(t)
	req, err := http.NewRequest(http.MethodGet, url+"/holds/h-active", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-Tenant", "acme")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /holds/h-active (acme): %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /holds/h-active (acme) status = %d, want 404", resp.StatusCode)
	}
	if code, _ := getJSON(t, url+"/holds/h-active"); code != http.StatusOK {
		t.Errorf("GET /holds/h-active (default tenant) status = %d, want 200", code)
	}
}

func TestHTTPGetHoldMethodNotAllowed(t *testing.T) {
	_, url := seedHoldGetServer(t)
	req, err := http.NewRequest(http.MethodPut, url+"/holds/h-active", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT /holds/h-active: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("PUT /holds/h-active status = %d, want 405", resp.StatusCode)
	}
}
