package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// balanceHealthTestServer builds a server over a fresh
// ledger, ready to book through the Go API.
func balanceHealthTestServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func mustPostHTTP(t *testing.T, l *ledger.Ledger, id, debit, credit string, cents int64) {
	t.Helper()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID:            id,
		DebitAccount:  ledger.AccountID(debit),
		CreditAccount: ledger.AccountID(credit),
		AmountCents:   cents,
		Currency:      "USD",
	}); err != nil {
		t.Fatalf("Post %s: %v", id, err)
	}
}

// listedBalanceHealthViolations fetches the LG-604 list and
// returns its rows, asserting the envelope holds exactly
// the one documented key.
func listedBalanceHealthViolations(t *testing.T, url string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/balance-health-violations")
	if code != http.StatusOK {
		t.Fatalf("GET /balance-health-violations status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {balance_health_violations}", body)
	}
	raw, ok := body["balance_health_violations"].([]any)
	if !ok {
		t.Fatalf("balance_health_violations = %v, want a JSON array", body["balance_health_violations"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func TestHTTPListBalanceHealthViolationsHealthy(t *testing.T) {
	l, url := balanceHealthTestServer(t)
	mustPostHTTP(t, l, "e1", "cash", "equity", 1000)
	mustPostHTTP(t, l, "e2", "expenses", "cash", 200)
	l.EnableOverdraftProtection("cash")

	if rows := listedBalanceHealthViolations(t, url); len(rows) != 0 {
		t.Fatalf("rows = %v, want none for a healthy book", rows)
	}

	// Empty is [], never null, on the wire.
	resp, err := http.Get(url + "/balance-health-violations")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(raw), `"balance_health_violations":[]`) {
		t.Errorf("body = %s, want empty array not null", raw)
	}
}

func TestHTTPListBalanceHealthViolationsNegativeProtected(t *testing.T) {
	l, url := balanceHealthTestServer(t)
	// Credit-normal accounts sit negative legitimately; the
	// list stays empty while they are unprotected.
	mustPostHTTP(t, l, "e1", "cash", "equity", 1000)
	mustPostHTTP(t, l, "e2", "cash", "revenue", 500)
	if rows := listedBalanceHealthViolations(t, url); len(rows) != 0 {
		t.Fatalf("unprotected negatives: rows = %v, want none", rows)
	}

	// Protecting accounts that already sit negative is the
	// operator drift the scan exists to catch. The
	// negative_balance check runs in full on every scan, so
	// one GET lists both deterministically (unlike the
	// rotating accounting_equation spot check, which this
	// test deliberately does not assume full coverage from).
	l.EnableOverdraftProtection("equity")
	l.EnableOverdraftProtection("revenue")
	rows := listedBalanceHealthViolations(t, url)
	if len(rows) != 2 {
		t.Fatalf("rows = %v, want both protected negatives", rows)
	}
	// Sorted by (check, account, currency): equity first.
	want := []struct {
		account string
		balance float64
	}{
		{"equity", -1000},
		{"revenue", -500},
	}
	for i, w := range want {
		row := rows[i]
		if row["check"] != ledger.HealthCheckNegativeBalance {
			t.Errorf("row %d check = %v, want %s", i, row["check"], ledger.HealthCheckNegativeBalance)
		}
		if row["account"] != w.account || row["currency"] != "USD" {
			t.Errorf("row %d account/currency = %v/%v, want %s/USD", i, row["account"], row["currency"], w.account)
		}
		details, ok := row["details"].(map[string]any)
		if !ok || details["balance_cents"] != w.balance {
			t.Errorf("row %d details = %v, want balance_cents %v", i, row["details"], w.balance)
		}
		if row["detected_at"] == nil || row["detected_at"] == "" {
			t.Errorf("row %d detected_at missing: %v", i, row)
		}
	}

	// Pure read: repeated listing never runs the reporting
	// path, so the watchdog violation counter stays at zero
	// (no audit event, no count) however often it is polled.
	for i := 0; i < 3; i++ {
		if rows := listedBalanceHealthViolations(t, url); len(rows) != 2 {
			t.Fatalf("repeat %d: rows = %v, want both violations", i, rows)
		}
	}
	if got := l.HealthViolationCount(); got != 0 {
		t.Errorf("violation count after listing = %d, want 0 (listing must not report)", got)
	}
}

func TestHTTPListBalanceHealthViolationsMethodNotAllowed(t *testing.T) {
	_, url := balanceHealthTestServer(t)
	resp, err := http.Post(url+"/balance-health-violations", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
