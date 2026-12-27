package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// newAccountBudgetServer builds a ledger with a USD 1000-cent monthly
// budget for payer and returns both server and ledger.
func newAccountBudgetServer(t *testing.T, opts ...ledger.Option) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	opts = append([]ledger.Option{ledger.WithAccountBudget("payer", "USD", 1000)}, opts...)
	l := ledger.New(opts...)
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv, l
}

func getAccountBudget(t *testing.T, srv *httptest.Server, path string) (int, map[string]any) {
	t.Helper()
	return getJSON(t, srv.URL+"/accounts/"+path)
}

func TestAccountBudgetConfiguredZeroSpend(t *testing.T) {
	srv, _ := newAccountBudgetServer(t)

	code, body := getAccountBudget(t, srv, "payer/budget")
	if code != http.StatusOK {
		t.Fatalf("GET budget = %d: %v", code, body)
	}
	wantMonth := time.Now().UTC().Format("2006-01")
	if body["account"] != "payer" || body["currency"] != "USD" || body["month"] != wantMonth ||
		body["budget_cents"] != float64(1000) || body["spent_cents"] != float64(0) ||
		body["remaining_cents"] != float64(1000) {
		t.Fatalf("body = %v, want payer/USD/%s budget 1000 spent 0 remaining 1000", body, wantMonth)
	}
}

func TestAccountBudgetSpentAndRemainingAfterPosting(t *testing.T) {
	srv, _ := newAccountBudgetServer(t)

	code, body := postJSON(t, srv.URL+"/entries",
		`{"debit_account":"merchant","credit_account":"payer","amount_cents":600}`)
	if code != http.StatusCreated {
		t.Fatalf("post 600 = %d: %v", code, body)
	}

	code, body = getAccountBudget(t, srv, "payer/budget")
	if code != http.StatusOK {
		t.Fatalf("GET budget = %d: %v", code, body)
	}
	if body["spent_cents"] != float64(600) || body["remaining_cents"] != float64(400) {
		t.Fatalf("body = %v, want spent 600 remaining 400", body)
	}
}

func TestAccountBudgetPendingReviewReserveCounts(t *testing.T) {
	srv, _ := newAccountBudgetServer(t,
		ledger.WithReviewThreshold(100),
		ledger.WithTransferFeePolicy(0, "fee-revenue"),
	)
	// Fund payer (receiving leg books no payer spend), then route a
	// 400-cent transfer into dual-control review: the reserved spend
	// counts in the month's used figure from review creation.
	code, body := postJSON(t, srv.URL+"/entries",
		`{"debit_account":"payer","credit_account":"bank","amount_cents":5000}`)
	if code != http.StatusCreated {
		t.Fatalf("fund payer = %d: %v", code, body)
	}
	code, body = postJSON(t, srv.URL+"/transfers",
		`{"transfer_id":"t1","from_account":"payer","to_account":"payee","amount_cents":400}`)
	if code != http.StatusCreated && code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("transfer into review = %d: %v", code, body)
	}

	code, body = getAccountBudget(t, srv, "payer/budget")
	if code != http.StatusOK {
		t.Fatalf("GET budget = %d: %v", code, body)
	}
	if body["spent_cents"] != float64(400) || body["remaining_cents"] != float64(600) {
		t.Fatalf("body = %v, want reserved spent 400 remaining 600", body)
	}
}

func TestAccountBudgetUnconfigured404(t *testing.T) {
	srv, _ := newAccountBudgetServer(t)

	code, body := getAccountBudget(t, srv, "nobody/budget")
	if code != http.StatusNotFound {
		t.Fatalf("GET unconfigured = %d: %v, want 404", code, body)
	}
	if body["error"] != "no monthly spend budget configured for account" {
		t.Fatalf("error = %v, want no-budget wording", body["error"])
	}
	// Configured account, unconfigured currency: also 404.
	if code, _ := getAccountBudget(t, srv, "payer/budget?currency=EUR"); code != http.StatusNotFound {
		t.Fatalf("GET payer EUR = %d, want 404", code)
	}
}

func TestAccountBudgetCurrencyLowercaseNormalized(t *testing.T) {
	srv, _ := newAccountBudgetServer(t, ledger.WithAccountBudget("payer", "EUR", 2000))

	code, body := getAccountBudget(t, srv, "payer/budget?currency=%20eur%20")
	if code != http.StatusOK {
		t.Fatalf("GET budget eur = %d: %v", code, body)
	}
	if body["currency"] != "EUR" || body["budget_cents"] != float64(2000) {
		t.Fatalf("body = %v, want EUR budget 2000", body)
	}
}

func TestAccountBudgetInvalidCurrency400(t *testing.T) {
	srv, _ := newAccountBudgetServer(t)
	for _, cur := range []string{"US", "USDD", "U1D"} {
		if code, _ := getAccountBudget(t, srv, "payer/budget?currency="+cur); code != http.StatusBadRequest {
			t.Fatalf("currency %s = %d, want 400", cur, code)
		}
	}
}

func TestAccountBudgetInvalidMonth400(t *testing.T) {
	srv, _ := newAccountBudgetServer(t)
	for _, month := range []string{"2026-13", "2026-1", "202603", "mar-2026"} {
		if code, _ := getAccountBudget(t, srv, "payer/budget?month="+month); code != http.StatusBadRequest {
			t.Fatalf("month %s = %d, want 400", month, code)
		}
	}
}

func TestAccountBudgetHistoricalMonthReadback(t *testing.T) {
	srv, l := newAccountBudgetServer(t)
	// Backdated spend counts toward its own UTC month.
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "backdated", DebitAccount: "merchant", CreditAccount: "payer",
		AmountCents: 250, CreatedAt: time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("backdated Post: %v", err)
	}

	code, body := getAccountBudget(t, srv, "payer/budget?month=2026-03")
	if code != http.StatusOK {
		t.Fatalf("GET budget 2026-03 = %d: %v", code, body)
	}
	if body["month"] != "2026-03" || body["spent_cents"] != float64(250) ||
		body["remaining_cents"] != float64(750) {
		t.Fatalf("body = %v, want 2026-03 spent 250 remaining 750", body)
	}
}

func TestAccountBudgetRemainingNegativeUnclamped(t *testing.T) {
	srv, l := newAccountBudgetServer(t)
	// Spend 800 in a past month, then lower the budget to 500:
	// SetAccountBudget refuses a budget below the current month's
	// spend, so the over-budget remainder is only observable on a
	// historical month — and must surface negative, not clamp to 0.
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "past-spend", DebitAccount: "merchant", CreditAccount: "payer",
		AmountCents: 800, CreatedAt: time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("past Post: %v", err)
	}
	if err := l.SetAccountBudget("payer", "USD", 500); err != nil {
		t.Fatalf("SetAccountBudget: %v", err)
	}

	code, body := getAccountBudget(t, srv, "payer/budget?month=2026-03")
	if code != http.StatusOK {
		t.Fatalf("GET budget = %d: %v", code, body)
	}
	if body["spent_cents"] != float64(800) || body["remaining_cents"] != float64(-300) {
		t.Fatalf("body = %v, want spent 800 remaining -300", body)
	}
}

func TestAccountBudgetMethodNotAllowedAndReadOnly(t *testing.T) {
	srv, l := newAccountBudgetServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, srv.URL+"/accounts/payer/budget", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s budget = %d, want 405", method, resp.StatusCode)
		}
	}

	version := l.Version()
	for i := 0; i < 3; i++ {
		code, body := getAccountBudget(t, srv, "payer/budget")
		if code != http.StatusOK || body["spent_cents"] != float64(0) {
			t.Fatalf("GET #%d = %d %v, want 200 spent 0", i, code, body)
		}
	}
	if l.Version() != version {
		t.Fatalf("read mutated version: %d -> %d", version, l.Version())
	}
}

func TestAccountBudgetScopedAuth(t *testing.T) {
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

	url := srv.URL + "/accounts/nobody/budget"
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
