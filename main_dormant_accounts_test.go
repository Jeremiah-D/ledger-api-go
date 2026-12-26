package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// dormantAccountsTestServer builds a server over a fresh ledger;
// each test seeds and marks its own accounts through the Go API.
func dormantAccountsTestServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

// listedDormantAccounts fetches GET /dormant-accounts and returns
// its rows, asserting the envelope holds exactly
// {dormant_accounts} as a JSON array (never null).
func listedDormantAccounts(t *testing.T, url string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/dormant-accounts")
	if code != http.StatusOK {
		t.Fatalf("GET /dormant-accounts status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {dormant_accounts}", body)
	}
	raw, ok := body["dormant_accounts"].([]any)
	if !ok {
		t.Fatalf("dormant_accounts = %v, want a JSON array (never null)", body["dormant_accounts"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func seedDormantEntry(t *testing.T, l *ledger.Ledger, id, debit, credit string, at time.Time) {
	t.Helper()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID:            id,
		DebitAccount:  ledger.AccountID(debit),
		CreditAccount: ledger.AccountID(credit),
		AmountCents:   100,
		CreatedAt:     at,
	}); err != nil {
		t.Fatalf("seed Post %s: %v", id, err)
	}
}

func TestHTTPListDormantAccountsEmpty(t *testing.T) {
	_, url := dormantAccountsTestServer(t)
	if rows := listedDormantAccounts(t, url); len(rows) != 0 {
		t.Fatalf("dormant_accounts = %v, want empty list", rows)
	}
}

func TestHTTPListDormantAccountsSortedWithFields(t *testing.T) {
	l, url := dormantAccountsTestServer(t)
	now := time.Now().UTC().Truncate(time.Second)
	alphaLast := now.AddDate(0, 0, -80)
	zetaLast := now.AddDate(0, 0, -90)
	seedDormantEntry(t, l, "old-1", "zeta", "alpha", zetaLast)
	seedDormantEntry(t, l, "old-2", "mid", "alpha", alphaLast)
	seedDormantEntry(t, l, "recent-1", "active-a", "active-b", now.AddDate(0, 0, -5))
	if _, err := l.DetectDormant(30); err != nil {
		t.Fatalf("DetectDormant: %v", err)
	}

	rows := listedDormantAccounts(t, url)
	wantAccounts := []string{"alpha", "mid", "zeta"}
	wantLast := map[string]time.Time{
		"alpha": alphaLast,
		"mid":   alphaLast,
		"zeta":  zetaLast,
	}
	if len(rows) != len(wantAccounts) {
		t.Fatalf("dormant_accounts = %v, want %d rows", rows, len(wantAccounts))
	}
	for i, row := range rows {
		if len(row) != 3 {
			t.Fatalf("row %d keys = %v, want exactly {account, marked_at, last_activity}", i, row)
		}
		account, _ := row["account"].(string)
		if account != wantAccounts[i] {
			t.Fatalf("row %d account = %q, want %q (sorted by account)", i, account, wantAccounts[i])
		}
		markedAt, err := time.Parse(time.RFC3339Nano, row["marked_at"].(string))
		if err != nil || markedAt.IsZero() {
			t.Fatalf("row %d marked_at = %v (err=%v), want a non-zero timestamp", i, row["marked_at"], err)
		}
		lastActivity, err := time.Parse(time.RFC3339Nano, row["last_activity"].(string))
		if err != nil || !lastActivity.Equal(wantLast[account]) {
			t.Fatalf("row %d last_activity = %v (err=%v), want %v", i, row["last_activity"], err, wantLast[account])
		}
	}
}

func TestHTTPListDormantAccountsNeverMarksQuietAccounts(t *testing.T) {
	l, url := dormantAccountsTestServer(t)
	now := time.Now().UTC().Truncate(time.Second)
	seedDormantEntry(t, l, "old-1", "sleeper", "counterparty", now.AddDate(0, 0, -90))
	if _, err := l.DetectDormant(30); err != nil {
		t.Fatalf("DetectDormant: %v", err)
	}
	// Quiet for 60 days but seeded after the scan, so unmarked: a
	// GET must never run DetectDormant and mark it (or its leg).
	seedDormantEntry(t, l, "quiet-1", "quiet-unmarked", "quiet-leg", now.AddDate(0, 0, -60))

	before := listedDormantAccounts(t, url)
	after := listedDormantAccounts(t, url)
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("dormant_accounts before=%v after=%v, want the 2 marked accounts both times", before, after)
	}
	for _, row := range after {
		if row["account"] == "quiet-unmarked" || row["account"] == "quiet-leg" {
			t.Fatalf("GET marked a quiet account: %v", after)
		}
	}
	if l.IsDormant("quiet-unmarked") || l.IsDormant("quiet-leg") {
		t.Fatal("quiet accounts became dormant after GET")
	}
}

func TestHTTPListDormantAccountsKeepsMarkAndStop(t *testing.T) {
	l, url := dormantAccountsTestServer(t)
	now := time.Now().UTC().Truncate(time.Second)
	seedDormantEntry(t, l, "old-1", "sleeper", "counterparty", now.AddDate(0, 0, -90))
	if _, err := l.DetectDormant(30); err != nil {
		t.Fatalf("DetectDormant: %v", err)
	}
	if rows := listedDormantAccounts(t, url); len(rows) != 2 {
		t.Fatalf("dormant_accounts = %v, want 2 rows", rows)
	}
	// The GET neither reactivates nor lifts the stop: an operator
	// transfer out of the dormant account is still rejected.
	if _, err := l.PostTransfer(ledger.Transfer{
		ID: "t-after-get", From: "sleeper", To: "fresh", AmountCents: 10, Currency: "USD",
	}); !errors.Is(err, ledger.ErrAccountDormant) {
		t.Fatalf("transfer after GET err = %v, want ErrAccountDormant", err)
	}
	// No lazy clearing: a system adjusting entry (the dormancy
	// fee) posts through the account, yet the mark stays listed
	// until ReactivateAccount clears it.
	if _, _, err := l.ChargeDormancyFee("sleeper", "fee-income", 10, now, 0); err != nil {
		t.Fatalf("ChargeDormancyFee: %v", err)
	}
	rows := listedDormantAccounts(t, url)
	found := false
	for _, row := range rows {
		if row["account"] == "sleeper" {
			found = true
		}
	}
	if !found || !l.IsDormant("sleeper") {
		t.Fatalf("sleeper mark cleared by fee entry: rows=%v IsDormant=%v", rows, l.IsDormant("sleeper"))
	}
}

func TestHTTPListDormantAccountsMethodNotAllowed(t *testing.T) {
	l, url := dormantAccountsTestServer(t)
	now := time.Now().UTC().Truncate(time.Second)
	seedDormantEntry(t, l, "old-1", "sleeper", "counterparty", now.AddDate(0, 0, -90))
	if _, err := l.DetectDormant(30); err != nil {
		t.Fatalf("DetectDormant: %v", err)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequest(method, url+"/dormant-accounts", nil)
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
	if rows := listedDormantAccounts(t, url); len(rows) != 2 {
		t.Errorf("dormant_accounts = %v after write attempts, want still 2 rows", rows)
	}
}
