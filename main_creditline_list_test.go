package main

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedCreditLineListServer builds a ledger with an audit log, two
// overdraft-protected accounts, and trader funded with 100_000 USD
// cents. No credit lines are granted; each test grants its own.
func seedCreditLineListServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	al, err := ledger.NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(
		ledger.WithAuditLog(al),
		ledger.WithOverdraftProtection("trader", "alice"),
	)
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-trader", DebitAccount: "trader", CreditAccount: "equity",
		AmountCents: 100_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func grantCreditLineForList(t *testing.T, l *ledger.Ledger, account ledger.AccountID, limit int64, currency string, rate int64) {
	t.Helper()
	if _, err := l.GrantCreditLine(account, limit, currency, rate); err != nil {
		t.Fatalf("GrantCreditLine %s/%s: %v", account, currency, err)
	}
}

func creditLineListRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["credit_lines"].([]any)
	if !ok {
		t.Fatalf("credit_lines = %v, want a JSON array", body["credit_lines"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

// An empty book is an empty list, never null.
func TestHTTPListCreditLinesEmptyBook(t *testing.T) {
	_, url := seedCreditLineListServer(t)
	code, body := getJSON(t, url+"/credit-lines/list")
	if code != http.StatusOK {
		t.Fatalf("GET /credit-lines/list status = %d, want 200 (body=%v)", code, body)
	}
	if rows := creditLineListRows(t, body); len(rows) != 0 {
		t.Errorf("credit_lines = %v, want []", rows)
	}
}

// Lines come back sorted by (account, currency) regardless of grant
// order, with every field intact.
func TestHTTPListCreditLinesSortedMultiAccountCurrency(t *testing.T) {
	l, url := seedCreditLineListServer(t)
	grantCreditLineForList(t, l, "trader", 50_000, "USD", 800)
	grantCreditLineForList(t, l, "alice", 20_000, "EUR", 600)
	grantCreditLineForList(t, l, "alice", 30_000, "USD", 700)
	grantCreditLineForList(t, l, "trader", 10_000, "EUR", 500)

	code, body := getJSON(t, url+"/credit-lines/list")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := creditLineListRows(t, body)
	if len(rows) != 4 {
		t.Fatalf("credit_lines = %d rows, want 4 (%v)", len(rows), rows)
	}
	want := []struct {
		account, currency string
		limit, rate       float64
	}{
		{"alice", "EUR", 20_000, 600},
		{"alice", "USD", 30_000, 700},
		{"trader", "EUR", 10_000, 500},
		{"trader", "USD", 50_000, 800},
	}
	for i, w := range want {
		row := rows[i]
		if row["account"] != w.account || row["currency"] != w.currency ||
			row["limit_cents"] != w.limit || row["rate_bps"] != w.rate {
			t.Errorf("row %d = %v, want %s/%s limit %v rate %v",
				i, row, w.account, w.currency, w.limit, w.rate)
		}
		if row["used_cents"] != float64(0) || row["available_cents"] != w.limit {
			t.Errorf("row %d used/available = %v/%v, want 0/%v",
				i, row["used_cents"], row["available_cents"], w.limit)
		}
		if _, ok := row["granted_at"].(string); !ok {
			t.Errorf("row %d granted_at = %v, want an RFC3339 string", i, row["granted_at"])
		}
	}
}

// Utilization is live: a draw into the line moves used/available, and
// a balance past the limit saturates available at zero.
func TestHTTPListCreditLinesUsedAvailableExact(t *testing.T) {
	l, url := seedCreditLineListServer(t)
	grantCreditLineForList(t, l, "trader", 50_000, "USD", 800)
	// Unprotected accounts ignore the floor for posting, so this line
	// can be drawn past its limit: available must saturate at 0.
	grantCreditLineForList(t, l, "mallory", 50_000, "USD", 900)

	// trader: 100_000 - 140_000 = -40_000 drawn of the 50_000 line.
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "draw-trader", DebitAccount: "vendor", CreditAccount: "trader",
		AmountCents: 140_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("draw Post: %v", err)
	}
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "draw-mallory", DebitAccount: "vendor", CreditAccount: "mallory",
		AmountCents: 60_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("overdraw Post: %v", err)
	}

	code, body := getJSON(t, url+"/credit-lines/list")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := creditLineListRows(t, body)
	if len(rows) != 2 {
		t.Fatalf("credit_lines = %d rows, want 2 (%v)", len(rows), rows)
	}
	// Sorted: mallory before trader.
	if rows[0]["account"] != "mallory" || rows[0]["used_cents"] != float64(60_000) ||
		rows[0]["available_cents"] != float64(0) {
		t.Errorf("mallory row = %v, want used 60000 / available 0", rows[0])
	}
	if rows[1]["account"] != "trader" || rows[1]["used_cents"] != float64(40_000) ||
		rows[1]["available_cents"] != float64(10_000) {
		t.Errorf("trader row = %v, want used 40000 / available 10000", rows[1])
	}
}

// A reduce is reflected on the next inventory read; a revoke drops
// the line from the book entirely.
func TestHTTPListCreditLinesAfterReduceAndRevoke(t *testing.T) {
	l, url := seedCreditLineListServer(t)
	grantCreditLineForList(t, l, "trader", 50_000, "USD", 800)
	grantCreditLineForList(t, l, "alice", 30_000, "USD", 700)

	code, _ := postJSON(t, url+"/credit-lines/reduce",
		`{"account":"trader","currency":"USD","limit_cents":25000}`)
	if code != http.StatusOK {
		t.Fatalf("reduce status = %d, want 200", code)
	}
	code, body := getJSON(t, url+"/credit-lines/list")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := creditLineListRows(t, body)
	if len(rows) != 2 || rows[1]["account"] != "trader" ||
		rows[1]["limit_cents"] != float64(25_000) ||
		rows[1]["available_cents"] != float64(25_000) {
		t.Errorf("rows after reduce = %v, want trader limit/available 25000", rows)
	}

	code, _ = postJSON(t, url+"/credit-lines/reduce",
		`{"account":"alice","currency":"USD","limit_cents":0}`)
	if code != http.StatusOK {
		t.Fatalf("revoke status = %d, want 200", code)
	}
	code, body = getJSON(t, url+"/credit-lines/list")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows = creditLineListRows(t, body)
	if len(rows) != 1 || rows[0]["account"] != "trader" {
		t.Errorf("rows after revoke = %v, want only trader", rows)
	}
}

// A list row and the single-line read agree field for field.
func TestHTTPListCreditLinesMatchesSingleRead(t *testing.T) {
	l, url := seedCreditLineListServer(t)
	grantCreditLineForList(t, l, "trader", 50_000, "USD", 800)
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "draw-trader", DebitAccount: "vendor", CreditAccount: "trader",
		AmountCents: 140_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("draw Post: %v", err)
	}

	code, single := getJSON(t, url+"/credit-lines?account=trader&currency=USD")
	if code != http.StatusOK {
		t.Fatalf("single read status = %d, want 200", code)
	}
	code, body := getJSON(t, url+"/credit-lines/list")
	if code != http.StatusOK {
		t.Fatalf("list status = %d, want 200 (body=%v)", code, body)
	}
	rows := creditLineListRows(t, body)
	if len(rows) != 1 {
		t.Fatalf("credit_lines = %d rows, want 1 (%v)", len(rows), rows)
	}
	for _, key := range []string{
		"account", "currency", "limit_cents", "used_cents",
		"available_cents", "rate_bps", "granted_at",
	} {
		if rows[0][key] != single[key] {
			t.Errorf("row[%q] = %v, single read = %v, want equal", key, rows[0][key], single[key])
		}
	}
}

// The inventory is read-only: no audit event lands and the ledger
// version does not move.
func TestHTTPListCreditLinesReadOnly(t *testing.T) {
	l, url := seedCreditLineListServer(t)
	grantCreditLineForList(t, l, "trader", 50_000, "USD", 800)

	// The audit writer is asynchronous: wait for the seed events to
	// flush (written count stable across two polls) before taking
	// the baseline, or a seed event can land mid-read and look like
	// the read emitted it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		written, _, _ := l.AuditStats()
		time.Sleep(50 * time.Millisecond)
		again, _, _ := l.AuditStats()
		if written == again && written > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit written = %d, want seed events flushed", again)
		}
	}
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	code, _ := getJSON(t, url+"/credit-lines/list")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	// Give a wrongly-emitted event a chance to flush before
	// asserting the count held.
	time.Sleep(50 * time.Millisecond)
	writtenAfter, _, _ := l.AuditStats()
	if writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if l.Version() != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, l.Version())
	}
}

func TestHTTPListCreditLinesMethodNotAllowed(t *testing.T) {
	_, url := seedCreditLineListServer(t)
	resp, err := http.Post(url+"/credit-lines/list", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /credit-lines/list: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /credit-lines/list status = %d, want 405", resp.StatusCode)
	}
}

// The envelope and each row carry exactly the documented keys — no
// accrual detail, no internal fields.
func TestHTTPListCreditLinesExactKeys(t *testing.T) {
	l, url := seedCreditLineListServer(t)
	grantCreditLineForList(t, l, "trader", 50_000, "USD", 800)

	code, body := getJSON(t, url+"/credit-lines/list")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want only credit_lines", body)
	}
	rows := creditLineListRows(t, body)
	if len(rows) != 1 {
		t.Fatalf("credit_lines = %d rows, want 1 (%v)", len(rows), rows)
	}
	keys := make([]string, 0, len(rows[0]))
	for k := range rows[0] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{
		"account", "available_cents", "currency", "granted_at",
		"limit_cents", "rate_bps", "used_cents",
	}
	if len(keys) != len(want) {
		t.Fatalf("row keys = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("row keys = %v, want %v", keys, want)
		}
	}
}
