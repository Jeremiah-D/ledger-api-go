package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// newDunningStatusServer returns a bare ledger behind the router;
// each test configures its own dunning policy through the Go API.
func newDunningStatusServer(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv, l
}

// seedDunningReceivable books an aged receivable for account in
// currency, created ageDays before asof, through the Go API.
func seedDunningReceivable(t *testing.T, l *ledger.Ledger, id, account, currency string, cents int64, asof time.Time, ageDays int) {
	t.Helper()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID:            id,
		DebitAccount:  ledger.AccountID(account),
		CreditAccount: "ar-clearing",
		AmountCents:   cents,
		Currency:      currency,
		CreatedAt:     asof.Add(-time.Duration(ageDays) * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("seed receivable %s: %v", id, err)
	}
}

func configureDunning(t *testing.T, l *ledger.Ledger, account, currency string) {
	t.Helper()
	if err := l.SetDunningConfig(ledger.DunningConfig{
		Account: ledger.AccountID(account), Currency: currency,
		Level1Days: 30, Level2Days: 60, Level3Days: 90,
	}); err != nil {
		t.Fatalf("SetDunningConfig %s %s: %v", account, currency, err)
	}
}

func getDunningStatus(t *testing.T, srv *httptest.Server, path string) (int, map[string]any) {
	t.Helper()
	return getJSON(t, srv.URL+"/accounts/"+path)
}

// assertDunningConfig checks the echoed policy thresholds exactly.
func assertDunningConfig(t *testing.T, body map[string]any, account, currency string) {
	t.Helper()
	cfg, ok := body["config"].(map[string]any)
	if !ok {
		t.Fatalf("config = %v, want object", body["config"])
	}
	if cfg["account"] != account || cfg["currency"] != currency ||
		cfg["level1_days"] != float64(30) || cfg["level2_days"] != float64(60) ||
		cfg["level3_days"] != float64(90) {
		t.Fatalf("config = %v, want %s/%s 30/60/90", cfg, account, currency)
	}
}

func TestDunningStatusNotConfigured404(t *testing.T) {
	srv, _ := newDunningStatusServer(t)

	code, body := getDunningStatus(t, srv, "cust-nobody/dunning")
	if code != http.StatusNotFound {
		t.Fatalf("GET unconfigured = %d: %v, want 404", code, body)
	}
	if body["error"] != ledger.ErrDunningNotConfigured.Error() {
		t.Fatalf("error = %v, want %q", body["error"], ledger.ErrDunningNotConfigured.Error())
	}
}

func TestDunningStatusConfiguredNotEscalated(t *testing.T) {
	srv, l := newDunningStatusServer(t)
	configureDunning(t, l, "cust-123", "USD")

	code, body := getDunningStatus(t, srv, "cust-123/dunning")
	if code != http.StatusOK {
		t.Fatalf("GET configured = %d: %v, want 200", code, body)
	}
	if body["account"] != "cust-123" || body["currency"] != "USD" ||
		body["active"] != false || body["dunning"] != nil {
		t.Fatalf("body = %v, want cust-123/USD active:false dunning:null", body)
	}
	assertDunningConfig(t, body, "cust-123", "USD")
}

func TestDunningStatusEscalatedL1(t *testing.T) {
	srv, l := newDunningStatusServer(t)
	asof := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	seedDunningReceivable(t, l, "dun-1", "cust-123", "USD", 10000, asof, 40)
	configureDunning(t, l, "cust-123", "USD")
	if esc := l.EscalateDunning(asof); len(esc) != 1 {
		t.Fatalf("EscalateDunning = %v, want one escalation", esc)
	}

	code, body := getDunningStatus(t, srv, "cust-123/dunning")
	if code != http.StatusOK {
		t.Fatalf("GET escalated = %d: %v, want 200", code, body)
	}
	if body["active"] != true {
		t.Fatalf("body = %v, want active:true", body)
	}
	assertDunningConfig(t, body, "cust-123", "USD")
	st, ok := body["dunning"].(map[string]any)
	if !ok {
		t.Fatalf("dunning = %v, want object", body["dunning"])
	}
	if st["account"] != "cust-123" || st["currency"] != "USD" ||
		st["level"] != float64(1) || st["days_past_due"] != float64(40) ||
		st["overdue_cents"] != float64(10000) || st["escalations"] != float64(1) {
		t.Fatalf("dunning = %v, want L1 40d 10000c 1 escalation", st)
	}
	if st["level_since"] != "2026-10-10T12:00:00Z" {
		t.Fatalf("level_since = %v, want scan time", st["level_since"])
	}
}

func TestDunningStatusSecondScanL2(t *testing.T) {
	srv, l := newDunningStatusServer(t)
	asof := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	seedDunningReceivable(t, l, "dun-1", "cust-123", "USD", 10000, asof, 40)
	configureDunning(t, l, "cust-123", "USD")
	l.EscalateDunning(asof)
	l.EscalateDunning(asof.Add(30 * 24 * time.Hour))

	code, body := getDunningStatus(t, srv, "cust-123/dunning")
	if code != http.StatusOK || body["active"] != true {
		t.Fatalf("GET L2 = %d: %v, want 200 active", code, body)
	}
	st := body["dunning"].(map[string]any)
	if st["level"] != float64(2) || st["escalations"] != float64(2) ||
		st["days_past_due"] != float64(70) {
		t.Fatalf("dunning = %v, want L2 70d 2 escalations", st)
	}
}

func TestDunningStatusPaidOffStillActiveUntilReset(t *testing.T) {
	srv, l := newDunningStatusServer(t)
	asof := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	seedDunningReceivable(t, l, "dun-1", "cust-123", "USD", 10000, asof, 40)
	configureDunning(t, l, "cust-123", "USD")
	l.EscalateDunning(asof)

	// Pay the receivable off in full: one-way semantics keep the
	// position active until the operator resets it.
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "dun-pay", DebitAccount: "ar-clearing", CreditAccount: "cust-123",
		AmountCents: 10000, Currency: "USD", CreatedAt: asof,
	}); err != nil {
		t.Fatalf("payoff Post: %v", err)
	}
	code, body := getDunningStatus(t, srv, "cust-123/dunning")
	if code != http.StatusOK || body["active"] != true {
		t.Fatalf("GET paid-off = %d: %v, want 200 still active", code, body)
	}

	if err := l.ResetDunning("cust-123", "USD"); err != nil {
		t.Fatalf("ResetDunning: %v", err)
	}
	code, body = getDunningStatus(t, srv, "cust-123/dunning")
	if code != http.StatusOK || body["active"] != false || body["dunning"] != nil {
		t.Fatalf("GET after reset = %d: %v, want 200 active:false", code, body)
	}
	assertDunningConfig(t, body, "cust-123", "USD")
}

func TestDunningStatusCurrencyDefaultAndLowercase(t *testing.T) {
	srv, l := newDunningStatusServer(t)
	configureDunning(t, l, "cust-123", "USD")
	configureDunning(t, l, "cust-eur", "EUR")

	// No ?currency= reads the ledger default (USD).
	code, body := getDunningStatus(t, srv, "cust-123/dunning")
	if code != http.StatusOK || body["currency"] != ledger.DefaultCurrency {
		t.Fatalf("GET default currency = %d: %v", code, body)
	}
	// Lowercase with padding normalizes like the other reads.
	code, body = getDunningStatus(t, srv, "cust-eur/dunning?currency=%20eur%20")
	if code != http.StatusOK || body["currency"] != "EUR" {
		t.Fatalf("GET eur = %d: %v, want 200 EUR", code, body)
	}
	assertDunningConfig(t, body, "cust-eur", "EUR")
}

func TestDunningStatusInvalidCurrency400(t *testing.T) {
	srv, l := newDunningStatusServer(t)
	configureDunning(t, l, "cust-123", "USD")
	for _, cur := range []string{"US", "USDD", "U1D"} {
		if code, _ := getDunningStatus(t, srv,
			"cust-123/dunning?currency="+cur); code != http.StatusBadRequest {
			t.Fatalf("currency %s = %d, want 400 (never a false 404)", cur, code)
		}
	}
}

func TestDunningStatusOtherCurrencyNotConfigured404(t *testing.T) {
	srv, l := newDunningStatusServer(t)
	configureDunning(t, l, "cust-123", "USD")

	code, body := getDunningStatus(t, srv, "cust-123/dunning?currency=EUR")
	if code != http.StatusNotFound {
		t.Fatalf("GET EUR on USD-only policy = %d: %v, want 404", code, body)
	}
	if body["error"] != ledger.ErrDunningNotConfigured.Error() {
		t.Fatalf("error = %v, want %q", body["error"], ledger.ErrDunningNotConfigured.Error())
	}
}

func TestDunningStatusGetDoesNotTriggerScan(t *testing.T) {
	srv, l := newDunningStatusServer(t)
	asof := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	// 100 days overdue but nobody has run the scan yet.
	seedDunningReceivable(t, l, "dun-1", "cust-123", "USD", 10000, asof, 100)
	configureDunning(t, l, "cust-123", "USD")

	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		code, body := getDunningStatus(t, srv, "cust-123/dunning")
		if code != http.StatusOK || body["active"] != false || body["dunning"] != nil {
			t.Fatalf("GET #%d unscanned = %d: %v, want active:false", i, code, body)
		}
	}
	if got := l.DunningEscalationCount(); got != 0 {
		t.Fatalf("escalation counter = %d, want 0 (GET must not scan)", got)
	}
	if l.Version() != versionBefore || len(l.Entries()) != entriesBefore {
		t.Fatalf("GET mutated the ledger: version %d->%d entries %d->%d",
			versionBefore, l.Version(), entriesBefore, len(l.Entries()))
	}
}

func TestDunningStatusMethodNotAllowed(t *testing.T) {
	srv, _ := newDunningStatusServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, srv.URL+"/accounts/cust-123/dunning", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s dunning = %d, want 405", method, resp.StatusCode)
		}
	}
}
