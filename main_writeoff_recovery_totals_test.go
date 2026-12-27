package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// newWriteOffRecoveryTotalsServer builds a ledger with a bad-debt
// expense account and recovery booking accounts configured, ready
// for write-off then recovery, and returns both server and ledger.
func newWriteOffRecoveryTotalsServer(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New(
		ledger.WithBadDebtExpenseAccount("bad-debt-expense"),
		ledger.WithWriteOffRecoveryConfig(ledger.WriteOffRecoveryConfig{
			CashAccount:           "cash-operating",
			RecoveryIncomeAccount: "bad-debt-recovery-income",
		}),
	)
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv, l
}

// seedWriteOffReceivable books a receivable balance for account in
// currency through the Go API.
func seedWriteOffReceivable(t *testing.T, l *ledger.Ledger, account, currency string, cents int64) {
	t.Helper()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID:            "sale-" + account + "-" + currency,
		DebitAccount:  ledger.AccountID(account),
		CreditAccount: "revenue",
		AmountCents:   cents,
		Currency:      currency,
	}); err != nil {
		t.Fatalf("seed receivable %s %s: %v", account, currency, err)
	}
}

// writeOffForTest writes off cents of account's receivable in
// currency through the Go API.
func writeOffForTest(t *testing.T, l *ledger.Ledger, account, currency string, cents int64) {
	t.Helper()
	if _, _, err := l.WriteOff(ledger.AccountID(account), cents, currency,
		"invoice INV-9 uncollectible after 180 days"); err != nil {
		t.Fatalf("WriteOff %s %s %d: %v", account, currency, cents, err)
	}
}

func getWriteOffRecoveryTotals(t *testing.T, srv *httptest.Server, path string) (int, map[string]any) {
	t.Helper()
	return getJSON(t, srv.URL+"/accounts/"+path)
}

// assertWriteOffRecoveryTotals checks the exact envelope figures.
func assertWriteOffRecoveryTotals(t *testing.T, body map[string]any, account, currency string, writtenOff, recovered, remaining float64) {
	t.Helper()
	if body["account"] != account || body["currency"] != currency ||
		body["written_off_cents"] != writtenOff ||
		body["recovered_cents"] != recovered ||
		body["remaining_cents"] != remaining {
		t.Fatalf("body = %v, want %s/%s written_off %v recovered %v remaining %v",
			body, account, currency, writtenOff, recovered, remaining)
	}
}

func TestWriteOffRecoveryTotalsNeverWrittenOffZeros200(t *testing.T) {
	srv, _ := newWriteOffRecoveryTotalsServer(t)

	// Journal-derived totals: an account with no write-off is a
	// 200 with an empty pool, not a 404.
	code, body := getWriteOffRecoveryTotals(t, srv, "receivable-nobody/write-off-recovery")
	if code != http.StatusOK {
		t.Fatalf("GET never-written-off = %d: %v, want 200", code, body)
	}
	assertWriteOffRecoveryTotals(t, body, "receivable-nobody", "USD", 0, 0, 0)
}

func TestWriteOffRecoveryTotalsAfterWriteOff(t *testing.T) {
	srv, l := newWriteOffRecoveryTotalsServer(t)
	seedWriteOffReceivable(t, l, "receivable-acme", "USD", 100000)
	writeOffForTest(t, l, "receivable-acme", "USD", 60000)

	code, body := getWriteOffRecoveryTotals(t, srv, "receivable-acme/write-off-recovery")
	if code != http.StatusOK {
		t.Fatalf("GET totals = %d: %v", code, body)
	}
	assertWriteOffRecoveryTotals(t, body, "receivable-acme", "USD", 60000, 0, 60000)
}

func TestWriteOffRecoveryTotalsPartialRecovery(t *testing.T) {
	srv, l := newWriteOffRecoveryTotalsServer(t)
	seedWriteOffReceivable(t, l, "receivable-acme", "USD", 100000)
	writeOffForTest(t, l, "receivable-acme", "USD", 60000)
	if _, _, err := l.RecoverWriteOff("receivable-acme", 25000, "USD"); err != nil {
		t.Fatalf("RecoverWriteOff: %v", err)
	}

	code, body := getWriteOffRecoveryTotals(t, srv, "receivable-acme/write-off-recovery")
	if code != http.StatusOK {
		t.Fatalf("GET totals = %d: %v", code, body)
	}
	assertWriteOffRecoveryTotals(t, body, "receivable-acme", "USD", 60000, 25000, 35000)
}

func TestWriteOffRecoveryTotalsFullRecoveryRemainingZero(t *testing.T) {
	srv, l := newWriteOffRecoveryTotalsServer(t)
	seedWriteOffReceivable(t, l, "receivable-acme", "USD", 100000)
	writeOffForTest(t, l, "receivable-acme", "USD", 60000)
	if _, _, err := l.RecoverWriteOff("receivable-acme", 40000, "USD"); err != nil {
		t.Fatalf("first RecoverWriteOff: %v", err)
	}
	if _, _, err := l.RecoverWriteOff("receivable-acme", 20000, "USD"); err != nil {
		t.Fatalf("final RecoverWriteOff: %v", err)
	}

	code, body := getWriteOffRecoveryTotals(t, srv, "receivable-acme/write-off-recovery")
	if code != http.StatusOK {
		t.Fatalf("GET totals = %d: %v", code, body)
	}
	assertWriteOffRecoveryTotals(t, body, "receivable-acme", "USD", 60000, 60000, 0)
}

func TestWriteOffRecoveryTotalsMultiCurrencyIsolation(t *testing.T) {
	srv, l := newWriteOffRecoveryTotalsServer(t)
	seedWriteOffReceivable(t, l, "receivable-acme", "USD", 100000)
	writeOffForTest(t, l, "receivable-acme", "USD", 60000)
	seedWriteOffReceivable(t, l, "receivable-acme", "EUR", 50000)
	writeOffForTest(t, l, "receivable-acme", "EUR", 10000)
	if _, _, err := l.RecoverWriteOff("receivable-acme", 3000, "EUR"); err != nil {
		t.Fatalf("EUR RecoverWriteOff: %v", err)
	}

	code, body := getWriteOffRecoveryTotals(t, srv, "receivable-acme/write-off-recovery")
	if code != http.StatusOK {
		t.Fatalf("GET USD totals = %d: %v", code, body)
	}
	assertWriteOffRecoveryTotals(t, body, "receivable-acme", "USD", 60000, 0, 60000)

	code, body = getWriteOffRecoveryTotals(t, srv, "receivable-acme/write-off-recovery?currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("GET EUR totals = %d: %v", code, body)
	}
	assertWriteOffRecoveryTotals(t, body, "receivable-acme", "EUR", 10000, 3000, 7000)
}

func TestWriteOffRecoveryTotalsLowercaseCurrencyNormalized(t *testing.T) {
	srv, l := newWriteOffRecoveryTotalsServer(t)
	seedWriteOffReceivable(t, l, "receivable-acme", "EUR", 50000)
	writeOffForTest(t, l, "receivable-acme", "EUR", 10000)

	code, body := getWriteOffRecoveryTotals(t, srv, "receivable-acme/write-off-recovery?currency=%20eur%20")
	if code != http.StatusOK {
		t.Fatalf("GET totals eur = %d: %v", code, body)
	}
	assertWriteOffRecoveryTotals(t, body, "receivable-acme", "EUR", 10000, 0, 10000)
}

func TestWriteOffRecoveryTotalsInvalidCurrency400(t *testing.T) {
	srv, _ := newWriteOffRecoveryTotalsServer(t)
	for _, cur := range []string{"US", "USDD", "U1D"} {
		if code, _ := getWriteOffRecoveryTotals(t, srv,
			"receivable-acme/write-off-recovery?currency="+cur); code != http.StatusBadRequest {
			t.Fatalf("currency %s = %d, want 400", cur, code)
		}
	}
}

func TestWriteOffRecoveryTotalsMethodNotAllowed(t *testing.T) {
	srv, _ := newWriteOffRecoveryTotalsServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, srv.URL+"/accounts/receivable-acme/write-off-recovery", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s write-off-recovery = %d, want 405", method, resp.StatusCode)
		}
	}
}

func TestWriteOffRecoveryTotalsReadOnly(t *testing.T) {
	srv, l := newWriteOffRecoveryTotalsServer(t)
	seedWriteOffReceivable(t, l, "receivable-acme", "USD", 100000)
	writeOffForTest(t, l, "receivable-acme", "USD", 60000)

	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		code, body := getWriteOffRecoveryTotals(t, srv, "receivable-acme/write-off-recovery")
		if code != http.StatusOK {
			t.Fatalf("GET #%d = %d: %v", i, code, body)
		}
		assertWriteOffRecoveryTotals(t, body, "receivable-acme", "USD", 60000, 0, 60000)
	}
	// No journal row and no version bump: the read books nothing
	// and emits no audit event (audit events ride journal rows).
	if got := l.Version(); got != versionBefore {
		t.Fatalf("read mutated version: %d -> %d", versionBefore, got)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Fatalf("read added journal rows: %d -> %d", entriesBefore, got)
	}
}

func TestWriteOffRecoveryTotalsScopedAuth(t *testing.T) {
	srv := newAPIKeyTestServer(t)
	root := bootstrapKey(t, srv, "admin:keys")
	code, body := doKeyed(t, http.MethodPost, srv.URL+"/api-keys", root, `{"name":"reader","scopes":["read:ledger"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create reader = %d: %v", code, body)
	}
	reader := body["secret"].(string)
	code, body = doKeyed(t, http.MethodPost, srv.URL+"/api-keys", root, `{"name":"writer","scopes":["write:entries"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create writer = %d: %v", code, body)
	}
	writer := body["secret"].(string)

	url := srv.URL + "/accounts/receivable-nobody/write-off-recovery"
	// read:ledger covers every GET: reader passes the gate and
	// reads the empty pool; a write-only key is refused at the gate.
	if code, _ := doKeyed(t, http.MethodGet, url, reader, ""); code != http.StatusOK {
		t.Fatalf("reader GET = %d, want 200 (gate passed)", code)
	}
	if code, _ := doKeyed(t, http.MethodGet, url, writer, ""); code != http.StatusForbidden {
		t.Fatalf("writer GET = %d, want 403", code)
	}
	if code, _ := doKeyed(t, http.MethodGet, url, "", ""); code != http.StatusUnauthorized {
		t.Fatalf("keyless GET = %d, want 401", code)
	}
}
