package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedCashAccountsServer builds a ledger with no cash-class
// marks; each test seeds its own.
func seedCashAccountsServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func cashAccountRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["cash_accounts"].([]any)
	if !ok {
		t.Fatalf("cash_accounts = %v, want a JSON array", body["cash_accounts"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

// seedFourCashMarks marks alpha in every currency, beta in EUR
// and USD, and gamma in USD only.
func seedFourCashMarks(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	for _, mark := range []struct{ account, currency string }{
		{"gamma", "USD"},
		{"beta", "USD"},
		{"alpha", ""},
		{"beta", "EUR"},
	} {
		if err := l.MarkCashAccount(ledger.AccountID(mark.account), mark.currency); err != nil {
			t.Fatalf("MarkCashAccount %s/%s: %v", mark.account, mark.currency, err)
		}
	}
}

func TestHTTPListCashAccountsEmpty(t *testing.T) {
	_, url := seedCashAccountsServer(t)
	code, body := getJSON(t, url+"/cash-accounts")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {cash_accounts}", body)
	}
	if rows := cashAccountRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListCashAccountsRowShapeAndOrder(t *testing.T) {
	l, url := seedCashAccountsServer(t)
	seedFourCashMarks(t, l)
	code, body := getJSON(t, url+"/cash-accounts")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := cashAccountRows(t, body)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4", len(rows))
	}
	want := []struct{ account, currency string }{
		{"alpha", ""}, {"beta", "EUR"}, {"beta", "USD"}, {"gamma", "USD"},
	}
	for i, w := range want {
		if rows[i]["account"] != w.account {
			t.Errorf("rows[%d].account = %v, want %s (sorted by account, currency)", i, rows[i]["account"], w.account)
		}
		if w.currency == "" {
			if _, ok := rows[i]["currency"]; ok {
				t.Errorf("rows[%d] carries currency = %v, want omitted for an every-currency mark", i, rows[i]["currency"])
			}
		} else if rows[i]["currency"] != w.currency {
			t.Errorf("rows[%d].currency = %v, want %s", i, rows[i]["currency"], w.currency)
		}
		if _, ok := rows[i]["balance_cents"]; ok {
			t.Errorf("rows[%d] carries a balance, want marks only", i)
		}
	}
}

func TestHTTPListCashAccountsAccountFilter(t *testing.T) {
	l, url := seedCashAccountsServer(t)
	seedFourCashMarks(t, l)
	_, body := getJSON(t, url+"/cash-accounts?account=beta")
	rows := cashAccountRows(t, body)
	if len(rows) != 2 || rows[0]["currency"] != "EUR" || rows[1]["currency"] != "USD" {
		t.Errorf("rows = %v, want beta EUR then beta USD", rows)
	}
}

func TestHTTPListCashAccountsCurrencyFilterIncludesAllCurrencyMarks(t *testing.T) {
	l, url := seedCashAccountsServer(t)
	seedFourCashMarks(t, l)
	_, body := getJSON(t, url+"/cash-accounts?currency=USD")
	rows := cashAccountRows(t, body)
	if len(rows) != 3 || rows[0]["account"] != "alpha" || rows[1]["account"] != "beta" || rows[2]["account"] != "gamma" {
		t.Errorf("USD rows = %v, want alpha (every-currency), beta USD, gamma USD", rows)
	}
	_, body = getJSON(t, url+"/cash-accounts?currency=EUR")
	rows = cashAccountRows(t, body)
	if len(rows) != 2 || rows[0]["account"] != "alpha" || rows[1]["account"] != "beta" {
		t.Errorf("EUR rows = %v, want alpha (every-currency) and beta EUR", rows)
	}
	// A currency nobody is scoped to still lists every-currency
	// marks: alpha is cash-class in GBP too.
	_, body = getJSON(t, url+"/cash-accounts?currency=GBP")
	rows = cashAccountRows(t, body)
	if len(rows) != 1 || rows[0]["account"] != "alpha" {
		t.Errorf("GBP rows = %v, want only the every-currency alpha mark", rows)
	}
}

func TestHTTPListCashAccountsFiltersIntersect(t *testing.T) {
	l, url := seedCashAccountsServer(t)
	seedFourCashMarks(t, l)
	_, body := getJSON(t, url+"/cash-accounts?account=beta&currency=USD")
	rows := cashAccountRows(t, body)
	if len(rows) != 1 || rows[0]["account"] != "beta" || rows[0]["currency"] != "USD" {
		t.Errorf("rows = %v, want only beta USD (alpha excluded by the account filter)", rows)
	}
	_, body = getJSON(t, url+"/cash-accounts?account=gamma&currency=EUR")
	if rows := cashAccountRows(t, body); len(rows) != 0 {
		t.Errorf("gamma+EUR rows = %v, want empty intersection", rows)
	}
}

func TestHTTPListCashAccountsNoMatchIsEmpty(t *testing.T) {
	l, url := seedCashAccountsServer(t)
	seedFourCashMarks(t, l)
	code, body := getJSON(t, url+"/cash-accounts?account=nobody")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200 for a valid filter with no match (body=%v)", code, body)
	}
	if rows := cashAccountRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list, not 404", rows)
	}
}

func TestHTTPListCashAccountsUnmarkedDisappears(t *testing.T) {
	l, url := seedCashAccountsServer(t)
	seedFourCashMarks(t, l)
	if err := l.UnmarkCashAccount("beta", "EUR"); err != nil {
		t.Fatalf("UnmarkCashAccount beta/EUR: %v", err)
	}
	if err := l.UnmarkCashAccount("alpha", ""); err != nil {
		t.Fatalf("UnmarkCashAccount alpha: %v", err)
	}
	_, body := getJSON(t, url+"/cash-accounts")
	rows := cashAccountRows(t, body)
	if len(rows) != 2 || rows[0]["account"] != "beta" || rows[1]["account"] != "gamma" {
		t.Errorf("rows = %v, want only beta USD and gamma USD after unmarking", rows)
	}
}

func TestHTTPListCashAccountsReadOnly(t *testing.T) {
	l, url := seedCashAccountsServer(t)
	seedFourCashMarks(t, l)
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if code, _ := getJSON(t, url+"/cash-accounts"); code != http.StatusOK {
			t.Fatalf("GET %d code = %d, want 200", i, code)
		}
		if code, _ := getJSON(t, url+"/cash-accounts?currency=USD"); code != http.StatusOK {
			t.Fatalf("GET USD %d code = %d, want 200", i, code)
		}
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d after reads, want unchanged %d", got, entriesBefore)
	}
	if got := len(l.CashAccounts()); got != 4 {
		t.Errorf("CashAccounts = %d after reads, want 4 (listing must not mark or unmark)", got)
	}
	if !l.IsCashAccount("alpha", "GBP") || !l.IsCashAccount("beta", "EUR") || l.IsCashAccount("gamma", "EUR") {
		t.Errorf("IsCashAccount changed after reads: alpha/GBP, beta/EUR must stay true, gamma/EUR false")
	}
}

func TestCashAccountsAccessorCopyIsolation(t *testing.T) {
	l, _ := seedCashAccountsServer(t)
	seedFourCashMarks(t, l)
	marks := l.CashAccounts()
	if len(marks) != 4 {
		t.Fatalf("CashAccounts = %d, want 4", len(marks))
	}
	marks[0].Account = "mutated"
	marks[1].Currency = "XXX"
	again := l.CashAccounts()
	if again[0].Account != "alpha" || again[1].Currency != "EUR" {
		t.Errorf("ledger marks = %+v after mutating the returned copy, want alpha and beta/EUR intact", again)
	}
}

func TestHTTPListCashAccountsMethodNotAllowed(t *testing.T) {
	_, url := seedCashAccountsServer(t)
	resp, err := http.Post(url+"/cash-accounts", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
