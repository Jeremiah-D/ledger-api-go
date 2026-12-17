package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// openTermDepositForList opens one deposit directly on the ledger so a
// test can backdate OpenedAt (the HTTP open always stamps now).
func openTermDepositForList(t *testing.T, l *ledger.Ledger, id, account string, openedAt time.Time) {
	t.Helper()
	if _, _, err := l.OpenTermDeposit(ledger.TermDeposit{
		ID: id, Account: ledger.AccountID(account), AmountCents: 100_000,
		TermDays: 30, RateBps: 500, OpenedAt: openedAt,
	}); err != nil {
		t.Fatalf("OpenTermDeposit %s: %v", id, err)
	}
}

// seedTermDepositListServer builds four deposits across two accounts
// and all three statuses, inserted out of ID order: td-a (saver,
// active), td-b (saver, matured), td-c (other, active), td-d (other,
// withdrawn_early).
func seedTermDepositListServer(t *testing.T) string {
	t.Helper()
	l := ledger.New(
		ledger.WithTermDepositInterestExpense("td-interest-expense"),
		ledger.WithTransferFeePolicy(0, "fee-revenue"),
	)
	for _, account := range []string{"saver", "other"} {
		if _, _, err := l.Post(ledger.JournalEntry{
			ID: "fund-" + account, DebitAccount: ledger.AccountID(account),
			CreditAccount: "equity", AmountCents: 1_000_000, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("seed Post %s: %v", account, err)
		}
	}
	now := time.Now()
	openTermDepositForList(t, l, "td-c", "other", now)
	openTermDepositForList(t, l, "td-a", "saver", now)
	// td-b opened 40 days ago on a 30-day term: due, then matured.
	openTermDepositForList(t, l, "td-b", "saver", now.Add(-40*24*time.Hour))
	openTermDepositForList(t, l, "td-d", "other", now)
	if _, err := l.MatureTermDeposit("td-b", now); err != nil {
		t.Fatalf("MatureTermDeposit td-b: %v", err)
	}
	if _, err := l.WithdrawTermDeposit("td-d", 0, now); err != nil {
		t.Fatalf("WithdrawTermDeposit td-d: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv.URL
}

func termDepositListIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["term_deposits"].([]any)
	if !ok {
		t.Fatalf("term_deposits = %v, want a JSON array", body["term_deposits"])
	}
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids
}

func requireTermDepositIDs(t *testing.T, url string, want ...string) {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %v)", url, code, body)
	}
	ids := termDepositListIDs(t, body)
	if len(ids) != len(want) {
		t.Fatalf("GET %s ids = %v, want %v", url, ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("GET %s ids = %v, want %v", url, ids, want)
		}
	}
}

func TestHTTPListTermDepositsEmpty(t *testing.T) {
	srv := seedTermDepositServer(t)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/term-deposits")
	if err != nil {
		t.Fatalf("GET /term-deposits: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"term_deposits":[]`) {
		t.Errorf("empty GET /term-deposits = %d %s, want 200 with {\"term_deposits\":[]}", resp.StatusCode, raw)
	}
}

func TestHTTPListTermDepositsAll(t *testing.T) {
	url := seedTermDepositListServer(t)
	// Inserted out of order; the list is ID-ordered.
	requireTermDepositIDs(t, url+"/term-deposits", "td-a", "td-b", "td-c", "td-d")
	// The single-deposit route still resolves alongside the list.
	code, body := getJSON(t, url+"/term-deposits/td-a")
	if code != http.StatusOK || body["id"] != "td-a" {
		t.Errorf("GET /term-deposits/td-a = %d %v, want 200 td-a", code, body)
	}
}

func TestHTTPListTermDepositsStatusActive(t *testing.T) {
	url := seedTermDepositListServer(t)
	requireTermDepositIDs(t, url+"/term-deposits?status=active", "td-a", "td-c")
}

func TestHTTPListTermDepositsStatusMatured(t *testing.T) {
	url := seedTermDepositListServer(t)
	requireTermDepositIDs(t, url+"/term-deposits?status=matured", "td-b")
}

func TestHTTPListTermDepositsStatusWithdrawnEarly(t *testing.T) {
	url := seedTermDepositListServer(t)
	requireTermDepositIDs(t, url+"/term-deposits?status=withdrawn_early", "td-d")
}

func TestHTTPListTermDepositsInvalidStatus(t *testing.T) {
	url := seedTermDepositListServer(t)
	for _, status := range []string{"bogus", "Active", "withdrawn"} {
		code, body := getJSON(t, url+"/term-deposits?status="+status)
		if code != http.StatusBadRequest {
			t.Fatalf("GET ?status=%s status = %d, want 400 (body %v)", status, code, body)
		}
		msg, _ := body["error"].(string)
		if !strings.Contains(msg, "invalid status") ||
			!strings.Contains(msg, "active") ||
			!strings.Contains(msg, "matured") ||
			!strings.Contains(msg, "withdrawn_early") {
			t.Errorf("?status=%s error = %q, want it to name the enum", status, msg)
		}
	}
}

func TestHTTPListTermDepositsAccount(t *testing.T) {
	url := seedTermDepositListServer(t)
	requireTermDepositIDs(t, url+"/term-deposits?account=saver", "td-a", "td-b")
	requireTermDepositIDs(t, url+"/term-deposits?account=other", "td-c", "td-d")
}

func TestHTTPListTermDepositsStatusAccountIntersection(t *testing.T) {
	url := seedTermDepositListServer(t)
	requireTermDepositIDs(t, url+"/term-deposits?status=active&account=saver", "td-a")
	requireTermDepositIDs(t, url+"/term-deposits?status=active&account=other", "td-c")
	// A disjoint pair is an empty list, not an error.
	requireTermDepositIDs(t, url+"/term-deposits?status=matured&account=other")
}

func TestHTTPListTermDepositsUnknownAccount(t *testing.T) {
	url := seedTermDepositListServer(t)
	resp, err := http.Get(url + "/term-deposits?account=nope")
	if err != nil {
		t.Fatalf("GET unknown account: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"term_deposits":[]`) {
		t.Errorf("unknown account = %d %s, want 200 with {\"term_deposits\":[]}", resp.StatusCode, raw)
	}
}

func TestHTTPListTermDepositsWhitespaceParams(t *testing.T) {
	url := seedTermDepositListServer(t)
	// Whitespace-only status/account mean no filter.
	requireTermDepositIDs(t, url+"/term-deposits?status=%20&account=%20",
		"td-a", "td-b", "td-c", "td-d")
	// Surrounding whitespace is trimmed before matching.
	requireTermDepositIDs(t, url+"/term-deposits?status=%20active%20&account=%20saver%20", "td-a")
}

func TestHTTPListTermDepositsMatureWithdrawFollow(t *testing.T) {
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
	now := time.Now()
	// td-m is past its term but not yet matured: still active.
	openTermDepositForList(t, l, "td-m", "saver", now.Add(-40*24*time.Hour))
	openTermDepositForList(t, l, "td-w", "saver", now)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	requireTermDepositIDs(t, srv.URL+"/term-deposits?status=active", "td-m", "td-w")
	if code, body := postJSON(t, srv.URL+"/term-deposits/td-m/mature", ""); code != http.StatusOK {
		t.Fatalf("mature td-m status = %d (body %v)", code, body)
	}
	if code, body := postJSON(t, srv.URL+"/term-deposits/td-w/withdraw", `{"penalty_bps":0}`); code != http.StatusCreated {
		t.Fatalf("withdraw td-w status = %d (body %v)", code, body)
	}
	requireTermDepositIDs(t, srv.URL+"/term-deposits?status=active")
	requireTermDepositIDs(t, srv.URL+"/term-deposits?status=matured", "td-m")
	requireTermDepositIDs(t, srv.URL+"/term-deposits?status=withdrawn_early", "td-w")
}

func TestHTTPListTermDepositsMethodNotAllowed(t *testing.T) {
	url := seedTermDepositListServer(t)
	req, err := http.NewRequest(http.MethodPut, url+"/term-deposits", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT /term-deposits: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("PUT /term-deposits status = %d, want 405", resp.StatusCode)
	}
}
