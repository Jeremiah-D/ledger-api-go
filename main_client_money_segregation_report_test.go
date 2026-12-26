package main

import (
	"net/http"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// segregationReport fetches GET /client-money/segregation-report
// and returns the inner report object, asserting the envelope
// holds exactly {segregation_report} and the report exactly
// {accounts, totals, gap_zero} with both lists as JSON arrays
// (never null).
func segregationReport(t *testing.T, url string) (accounts, totals []map[string]any, gapZero bool) {
	t.Helper()
	code, body := getJSON(t, url+"/client-money/segregation-report")
	if code != http.StatusOK {
		t.Fatalf("GET /client-money/segregation-report status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {segregation_report}", body)
	}
	report, ok := body["segregation_report"].(map[string]any)
	if !ok {
		t.Fatalf("segregation_report = %v, want a JSON object", body["segregation_report"])
	}
	if len(report) != 3 {
		t.Fatalf("report keys = %v, want exactly {accounts, totals, gap_zero}", report)
	}
	rawAccounts, ok := report["accounts"].([]any)
	if !ok {
		t.Fatalf("accounts = %v, want a JSON array (never null)", report["accounts"])
	}
	rawTotals, ok := report["totals"].([]any)
	if !ok {
		t.Fatalf("totals = %v, want a JSON array (never null)", report["totals"])
	}
	gapZero, ok = report["gap_zero"].(bool)
	if !ok {
		t.Fatalf("gap_zero = %v, want a bool", report["gap_zero"])
	}
	for _, item := range rawAccounts {
		accounts = append(accounts, item.(map[string]any))
	}
	for _, item := range rawTotals {
		totals = append(totals, item.(map[string]any))
	}
	return accounts, totals, gapZero
}

// seedSegregationBalance funds account before it is marked, so
// the segregation gate does not reject the seed itself.
func seedSegregationBalance(t *testing.T, l *ledger.Ledger, account string, cents int64, currency string) {
	t.Helper()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID:            "seed-" + account + "-" + currency,
		DebitAccount:  ledger.AccountID(account),
		CreditAccount: "funding",
		AmountCents:   cents,
		Currency:      currency,
	}); err != nil {
		t.Fatalf("seed %s %s: %v", account, currency, err)
	}
}

func TestHTTPGetSegregationReportEmpty(t *testing.T) {
	_, url := seedClientMoneyServer(t)
	accounts, totals, gapZero := segregationReport(t, url)
	if len(accounts) != 0 {
		t.Errorf("accounts = %v, want empty list", accounts)
	}
	if len(totals) != 0 {
		t.Errorf("totals = %v, want empty list", totals)
	}
	if !gapZero {
		t.Error("gap_zero = false, want true for an empty report")
	}
}

func TestHTTPGetSegregationReportMarkedWithoutBalanceAbsent(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	// Marked but never funded: no accounts row (the marked
	// inventory itself is GET /client-money/accounts).
	mustMarkClientMoney(t, l, "client-empty")
	accounts, totals, gapZero := segregationReport(t, url)
	if len(accounts) != 0 || len(totals) != 0 {
		t.Errorf("accounts=%v totals=%v, want both empty for a marked account with no postings", accounts, totals)
	}
	if !gapZero {
		t.Error("gap_zero = false, want true")
	}
}

func TestHTTPGetSegregationReportBalancesAndTotalsSorted(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	seedSegregationBalance(t, l, "client-beta", 60000, "USD")
	seedSegregationBalance(t, l, "client-acme", 100000, "USD")
	seedSegregationBalance(t, l, "client-acme", 40000, "EUR")
	seedSegregationBalance(t, l, "operating", 999999, "USD")
	mustMarkClientMoney(t, l, "client-acme")
	mustMarkClientMoney(t, l, "client-beta")

	accounts, totals, gapZero := segregationReport(t, url)
	if !gapZero {
		t.Error("gap_zero = false, want true")
	}
	wantAccounts := []struct {
		account, currency string
		balance           float64
	}{
		{"client-acme", "EUR", 40000},
		{"client-acme", "USD", 100000},
		{"client-beta", "USD", 60000},
	}
	if len(accounts) != len(wantAccounts) {
		t.Fatalf("accounts = %v, want %d rows (own-money operating absent)", accounts, len(wantAccounts))
	}
	for i, want := range wantAccounts {
		row := accounts[i]
		if len(row) != 3 {
			t.Errorf("accounts[%d] keys = %v, want exactly {account, currency, balance_cents}", i, row)
		}
		if row["account"] != want.account || row["currency"] != want.currency || row["balance_cents"] != want.balance {
			t.Errorf("accounts[%d] = %v, want %s/%s/%v (sorted by account, currency)", i, row, want.account, want.currency, want.balance)
		}
	}
	wantTotals := []struct {
		currency string
		cents    float64
	}{
		{"EUR", 40000},
		{"USD", 160000},
	}
	if len(totals) != len(wantTotals) {
		t.Fatalf("totals = %v, want %d rows", totals, len(wantTotals))
	}
	for i, want := range wantTotals {
		row := totals[i]
		if len(row) != 5 {
			t.Errorf("totals[%d] keys = %v, want exactly {currency, client_money_cents, required_cents, segregated_cents, gap_cents}", i, row)
		}
		if row["currency"] != want.currency ||
			row["client_money_cents"] != want.cents ||
			row["required_cents"] != want.cents ||
			row["segregated_cents"] != want.cents ||
			row["gap_cents"] != float64(0) {
			t.Errorf("totals[%d] = %v, want %s with client/required/segregated %v and gap 0 (sorted by currency)", i, row, want.currency, want.cents)
		}
	}
}

func TestHTTPGetSegregationReportReadOnly(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	seedSegregationBalance(t, l, "client-acme", 100000, "USD")
	mustMarkClientMoney(t, l, "client-acme")
	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	writtenBefore, _, _ := l.AuditStats()
	for i := 0; i < 3; i++ {
		accounts, _, gapZero := segregationReport(t, url)
		if len(accounts) != 1 || !gapZero {
			t.Fatalf("GET %d accounts=%v gap_zero=%v, want 1 row and true", i, accounts, gapZero)
		}
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("version = %d after reads, want unchanged %d", got, versionBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d after reads, want unchanged %d", got, entriesBefore)
	}
	if writtenAfter, _, _ := l.AuditStats(); writtenAfter != writtenBefore {
		t.Errorf("audit written = %d after reads, want unchanged %d", writtenAfter, writtenBefore)
	}
	if marked := l.ClientMoneyAccounts(); len(marked) != 1 || marked[0] != "client-acme" {
		t.Errorf("ClientMoneyAccounts = %v after reads, want [client-acme]", marked)
	}
	if l.IsClientMoneyAccount("operating") {
		t.Error("operating became marked after reads, want still own money")
	}
}

func TestHTTPGetSegregationReportMethodNotAllowed(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	seedSegregationBalance(t, l, "client-acme", 100000, "USD")
	mustMarkClientMoney(t, l, "client-acme")
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequest(method, url+"/client-money/segregation-report", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
	if marked := l.ClientMoneyAccounts(); len(marked) != 1 {
		t.Errorf("ClientMoneyAccounts = %v after write attempts, want still [client-acme]", marked)
	}
}
