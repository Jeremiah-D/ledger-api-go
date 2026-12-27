package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// newTermDepositInterestServer mirrors seedTermDepositServer but also
// returns the ledger, so tests can drive ledger-level transitions
// (maturity) and assert the read leaves the version untouched.
func newTermDepositInterestServer(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New(
		ledger.WithTermDepositInterestExpense("td-interest-expense"),
		ledger.WithTransferFeePolicy(0, "fee-revenue"),
	)
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-saver", DebitAccount: "saver", CreditAccount: "equity",
		AmountCents: 1_000_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv, l
}

// openInterestDeposit opens the standard fixture deposit: 400000 cents
// at 500 bps, so one day's interest is floor(400000*500/10000/365) =
// 54 cents.
func openInterestDeposit(t *testing.T, srv *httptest.Server, id string) {
	t.Helper()
	code, body := postJSON(t, srv.URL+"/term-deposits",
		`{"id":"`+id+`","account":"saver","amount_cents":400000,"term_days":30,"rate_bps":500}`)
	if code != http.StatusCreated {
		t.Fatalf("POST /term-deposits %s = %d: %v", id, code, body)
	}
}

func accrueInterestDay(t *testing.T, srv *httptest.Server, id, day string, wantCode int) {
	t.Helper()
	code, body := postJSON(t, srv.URL+"/term-deposits/"+id+"/accrue?asof="+day+"T12:00:00Z", "")
	if code != wantCode {
		t.Fatalf("POST accrue %s %s = %d, want %d: %v", id, day, code, wantCode, body)
	}
}

func getInterestAccrued(t *testing.T, srv *httptest.Server, id string) (int, map[string]any) {
	t.Helper()
	return getJSON(t, srv.URL+"/term-deposits/"+id+"/interest-accrued")
}

func TestTermDepositInterestAccruedUnaccruedZero(t *testing.T) {
	srv, _ := newTermDepositInterestServer(t)
	openInterestDeposit(t, srv, "td-1")

	code, body := getInterestAccrued(t, srv, "td-1")
	if code != http.StatusOK {
		t.Fatalf("GET interest-accrued = %d: %v", code, body)
	}
	if body["id"] != "td-1" || body["currency"] != "USD" || body["interest_accrued_cents"] != float64(0) {
		t.Fatalf("body = %v, want id td-1, currency USD, interest_accrued_cents 0", body)
	}
}

func TestTermDepositInterestAccruedTwoDaysSum(t *testing.T) {
	srv, _ := newTermDepositInterestServer(t)
	openInterestDeposit(t, srv, "td-1")
	accrueInterestDay(t, srv, "td-1", "2026-03-10", http.StatusCreated)
	accrueInterestDay(t, srv, "td-1", "2026-03-11", http.StatusCreated)

	code, body := getInterestAccrued(t, srv, "td-1")
	if code != http.StatusOK {
		t.Fatalf("GET interest-accrued = %d: %v", code, body)
	}
	// Two days at 54 cents/day.
	if body["interest_accrued_cents"] != float64(108) {
		t.Fatalf("interest_accrued_cents = %v, want 108", body["interest_accrued_cents"])
	}
}

func TestTermDepositInterestAccruedSameDayRepeatIdempotent(t *testing.T) {
	srv, _ := newTermDepositInterestServer(t)
	openInterestDeposit(t, srv, "td-1")
	accrueInterestDay(t, srv, "td-1", "2026-03-10", http.StatusCreated)
	// Same-day replay: 200, books nothing new.
	accrueInterestDay(t, srv, "td-1", "2026-03-10", http.StatusOK)

	code, body := getInterestAccrued(t, srv, "td-1")
	if code != http.StatusOK {
		t.Fatalf("GET interest-accrued = %d: %v", code, body)
	}
	if body["interest_accrued_cents"] != float64(54) {
		t.Fatalf("interest_accrued_cents = %v, want 54 (no double count)", body["interest_accrued_cents"])
	}
}

func TestTermDepositInterestAccruedUnknown404(t *testing.T) {
	srv, _ := newTermDepositInterestServer(t)

	code, body := getInterestAccrued(t, srv, "nope")
	if code != http.StatusNotFound {
		t.Fatalf("GET unknown = %d: %v, want 404", code, body)
	}
	if body["error"] != "term deposit not found" {
		t.Fatalf("error = %v, want %q", body["error"], "term deposit not found")
	}
}

func TestTermDepositInterestAccruedTerminalStateReadback(t *testing.T) {
	srv, l := newTermDepositInterestServer(t)

	// Withdrawn early: booked interest is kept and stays readable.
	openInterestDeposit(t, srv, "td-w")
	accrueInterestDay(t, srv, "td-w", "2026-03-10", http.StatusCreated)
	if code, body := postJSON(t, srv.URL+"/term-deposits/td-w/withdraw", `{"penalty_bps":100}`); code != http.StatusCreated {
		t.Fatalf("withdraw = %d: %v", code, body)
	}
	code, body := getInterestAccrued(t, srv, "td-w")
	if code != http.StatusOK || body["interest_accrued_cents"] != float64(54) {
		t.Fatalf("withdrawn readback = %d %v, want 200 with 54", code, body)
	}

	// Matured: same readback. Maturity is driven at the ledger level
	// with a future now, since the HTTP handler matures at wall time.
	openInterestDeposit(t, srv, "td-m")
	accrueInterestDay(t, srv, "td-m", "2026-03-10", http.StatusCreated)
	if _, err := l.MatureTermDeposit("td-m", time.Now().Add(365*24*time.Hour)); err != nil {
		t.Fatalf("MatureTermDeposit: %v", err)
	}
	code, body = getInterestAccrued(t, srv, "td-m")
	if code != http.StatusOK || body["interest_accrued_cents"] != float64(54) {
		t.Fatalf("matured readback = %d %v, want 200 with 54", code, body)
	}
}

func TestTermDepositInterestAccruedMethodNotAllowed(t *testing.T) {
	srv, _ := newTermDepositInterestServer(t)
	openInterestDeposit(t, srv, "td-1")
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, srv.URL+"/term-deposits/td-1/interest-accrued", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s interest-accrued = %d, want 405", method, resp.StatusCode)
		}
	}
}

func TestTermDepositInterestAccruedReadOnly(t *testing.T) {
	srv, l := newTermDepositInterestServer(t)
	openInterestDeposit(t, srv, "td-1")
	accrueInterestDay(t, srv, "td-1", "2026-03-10", http.StatusCreated)

	version := l.Version()
	for i := 0; i < 3; i++ {
		code, body := getInterestAccrued(t, srv, "td-1")
		if code != http.StatusOK || body["interest_accrued_cents"] != float64(54) {
			t.Fatalf("GET #%d = %d %v, want 200 with 54", i, code, body)
		}
	}
	if l.Version() != version {
		t.Fatalf("read mutated version: %d -> %d", version, l.Version())
	}
	if td, ok := l.GetTermDeposit("td-1"); !ok || td.Status != ledger.TermDepositActive {
		t.Fatalf("deposit after reads = %+v ok=%v, want still active", td, ok)
	}
}

func TestTermDepositInterestAccruedCurrencyFromDepositRow(t *testing.T) {
	srv, l := newTermDepositInterestServer(t)
	// Fund saver in EUR as well: the available-funds check is
	// per-currency, and the envelope must report the deposit row's
	// currency, not the ledger default.
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-saver-eur", DebitAccount: "saver", CreditAccount: "equity",
		AmountCents: 1_000_000, Currency: "EUR", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed EUR Post: %v", err)
	}
	code, body := postJSON(t, srv.URL+"/term-deposits",
		`{"id":"td-eur","account":"saver","amount_cents":400000,"currency":"EUR","term_days":30,"rate_bps":500}`)
	if code != http.StatusCreated {
		t.Fatalf("POST /term-deposits td-eur = %d: %v", code, body)
	}
	accrueInterestDay(t, srv, "td-eur", "2026-03-10", http.StatusCreated)

	code, body = getInterestAccrued(t, srv, "td-eur")
	if code != http.StatusOK {
		t.Fatalf("GET interest-accrued = %d: %v", code, body)
	}
	if body["currency"] != "EUR" || body["interest_accrued_cents"] != float64(54) {
		t.Fatalf("body = %v, want currency EUR with 54", body)
	}
}

func TestTermDepositInterestAccruedScopedAuth(t *testing.T) {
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

	url := srv.URL + "/term-deposits/nope/interest-accrued"
	// The scope gate needs read:ledger for every GET, so the new
	// subpath is covered with no extra scope-table entry: a reader
	// key passes the gate and reaches the handler's 404, while a
	// write-only key is refused at the gate.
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
