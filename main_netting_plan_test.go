package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// nettingPlanTestServer builds a server over a fresh ledger,
// ready to book through the Go API.
func nettingPlanTestServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

var nettingPlanSeedSeq int

// seedNettingPlanObligation books a bilateral obligation:
// debtor ends at -cents, creditor at +cents, in currency
// (debit the creditor, credit the debtor).
func seedNettingPlanObligation(t *testing.T, l *ledger.Ledger, debtor, creditor string, cents int64, currency string) {
	t.Helper()
	nettingPlanSeedSeq++
	_, _, err := l.Post(ledger.JournalEntry{
		ID:            fmt.Sprintf("netting-plan-obligation-%d", nettingPlanSeedSeq),
		DebitAccount:  ledger.AccountID(creditor),
		CreditAccount: ledger.AccountID(debtor),
		AmountCents:   cents,
		Currency:      currency,
	})
	if err != nil {
		t.Fatalf("seed obligation %s owes %s %d %s: %v", debtor, creditor, cents, currency, err)
	}
}

// fetchedNettingPlan GETs the LG-608 preview and returns the
// decoded plan, asserting the envelope holds exactly the one
// documented key.
func fetchedNettingPlan(t *testing.T, url string) map[string]any {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body=%v)", url, code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {netting_plan}", body)
	}
	plan, ok := body["netting_plan"].(map[string]any)
	if !ok {
		t.Fatalf("netting_plan = %v, want an object", body["netting_plan"])
	}
	return plan
}

func nettingPlanRows(t *testing.T, plan map[string]any, key string) []map[string]any {
	t.Helper()
	raw, ok := plan[key].([]any)
	if !ok {
		t.Fatalf("plan[%q] = %v, want a JSON array", key, plan[key])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func TestHTTPNettingPlanMissingSession(t *testing.T) {
	_, url := nettingPlanTestServer(t)
	for _, suffix := range []string{
		"/netting/plan?accounts=a,b",
		"/netting/plan?session_id=&accounts=a,b",
		"/netting/plan?session_id=%20%20&accounts=a,b",
	} {
		code, body := getJSON(t, url+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", suffix, code, body)
		}
		if msg, _ := body["error"].(string); !strings.Contains(msg, "session ID must not be empty") {
			t.Errorf("GET %s error = %v, want ErrEmptyNettingSession passed through", suffix, body["error"])
		}
	}
}

func TestHTTPNettingPlanBadAccounts(t *testing.T) {
	_, url := nettingPlanTestServer(t)
	cases := []struct {
		suffix string
		want   string
	}{
		{"/netting/plan?session_id=s1", "at least one account"},
		{"/netting/plan?session_id=s1&accounts=", "at least one account"},
		{"/netting/plan?session_id=s1&accounts=%20", "at least one account"},
		{"/netting/plan?session_id=s1&accounts=a,,b", "account must not be empty"},
		{"/netting/plan?session_id=s1&accounts=a,", "account must not be empty"},
		{"/netting/plan?session_id=s1&accounts=a,%20,b", "account must not be empty"},
		{"/netting/plan?session_id=s1&accounts=a,b,a", "must be distinct"},
		{"/netting/plan?session_id=s1&accounts=a,%20a", "must be distinct"},
	}
	for _, tc := range cases {
		code, body := getJSON(t, url+tc.suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", tc.suffix, code, body)
		}
		if msg, _ := body["error"].(string); !strings.Contains(msg, tc.want) {
			t.Errorf("GET %s error = %v, want it to mention %q", tc.suffix, body["error"], tc.want)
		}
	}
}

func TestHTTPNettingPlanZeroPositions(t *testing.T) {
	_, url := nettingPlanTestServer(t)
	// Unknown accounts are not 404: zero positions are omitted.
	plan := fetchedNettingPlan(t, url+"/netting/plan?session_id=s1&accounts=ghost-a,ghost-b")
	if plan["session_id"] != "s1" {
		t.Errorf("session_id = %v, want s1", plan["session_id"])
	}
	accounts, ok := plan["accounts"].([]any)
	if !ok || len(accounts) != 2 || accounts[0] != "ghost-a" || accounts[1] != "ghost-b" {
		t.Errorf("accounts = %v, want [ghost-a ghost-b]", plan["accounts"])
	}
	for _, key := range []string{"before", "transfers", "after"} {
		if rows := nettingPlanRows(t, plan, key); len(rows) != 0 {
			t.Errorf("%s = %v, want empty for zero positions", key, rows)
		}
	}
	// Empty slices are [] on the wire, never null.
	resp, err := http.Get(url + "/netting/plan?session_id=s1&accounts=ghost-a")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	for _, frag := range []string{`"before":[]`, `"transfers":[]`, `"after":[]`} {
		if !strings.Contains(string(raw), frag) {
			t.Errorf("body = %s, want it to contain %s", raw, frag)
		}
	}
}

func TestHTTPNettingPlanMultiCurrencyResidual(t *testing.T) {
	l, url := nettingPlanTestServer(t)
	// USD: a -10000, b +6000, c +4000, d +3000 (d's claim is
	// on "outside", not in the set, so +3000 stays residual).
	seedNettingPlanObligation(t, l, "a", "b", 6000, "USD")
	seedNettingPlanObligation(t, l, "a", "c", 4000, "USD")
	seedNettingPlanObligation(t, l, "outside", "d", 3000, "USD")
	// EUR: a +5000, b -5000, isolated from USD.
	seedNettingPlanObligation(t, l, "b", "a", 5000, "EUR")

	plan := fetchedNettingPlan(t, url+"/netting/plan?session_id=cutoff-1&accounts=a,b,c,d")

	before := nettingPlanRows(t, plan, "before")
	wantBefore := []struct {
		account, currency string
		cents             float64
	}{
		{"a", "EUR", 5000}, {"b", "EUR", -5000},
		{"a", "USD", -10000}, {"b", "USD", 6000},
		{"c", "USD", 4000}, {"d", "USD", 3000},
	}
	if len(before) != len(wantBefore) {
		t.Fatalf("before = %v, want %d rows sorted by (currency, account)", before, len(wantBefore))
	}
	for i, want := range wantBefore {
		row := before[i]
		if row["account"] != want.account || row["currency"] != want.currency || row["net_cents"] != want.cents {
			t.Errorf("before[%d] = %v, want %s %s %v", i, row, want.account, want.currency, want.cents)
		}
	}

	transfers := nettingPlanRows(t, plan, "transfers")
	wantLegs := []struct {
		from, to, currency, entryID string
		cents                       float64
	}{
		{"b", "a", "EUR", "cutoff-1/net/EUR/0", 5000},
		{"a", "b", "USD", "cutoff-1/net/USD/1", 6000},
		{"a", "c", "USD", "cutoff-1/net/USD/2", 4000},
	}
	if len(transfers) != len(wantLegs) {
		t.Fatalf("transfers = %v, want %d legs sorted by (currency, from, to)", transfers, len(wantLegs))
	}
	for i, want := range wantLegs {
		leg := transfers[i]
		if leg["from_account"] != want.from || leg["to_account"] != want.to ||
			leg["currency"] != want.currency || leg["amount_cents"] != want.cents ||
			leg["entry_id"] != want.entryID {
			t.Errorf("transfers[%d] = %v, want %s->%s %v %s %s",
				i, leg, want.from, want.to, want.cents, want.currency, want.entryID)
		}
	}

	// Only d's externally-owed residual survives settlement.
	after := nettingPlanRows(t, plan, "after")
	if len(after) != 1 || after[0]["account"] != "d" ||
		after[0]["currency"] != "USD" || after[0]["net_cents"] != float64(3000) {
		t.Errorf("after = %v, want only d USD +3000 residual", after)
	}
}

func TestHTTPNettingPlanReadOnly(t *testing.T) {
	dir := t.TempDir()
	al, err := ledger.NewAuditLog(dir)
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	l := ledger.New(ledger.WithAuditLog(al))
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	seedNettingPlanObligation(t, l, "a", "b", 6000, "USD")
	seedNettingPlanObligation(t, l, "a", "c", 4000, "USD")
	versionBefore := l.Version()

	preview := srv.URL + "/netting/plan?session_id=cutoff-1&accounts=a,b,c"
	first := fetchedNettingPlan(t, preview)
	second := fetchedNettingPlan(t, preview)
	firstJSON, _ := json.Marshal(first)
	secondJSON, _ := json.Marshal(second)
	if string(firstJSON) != string(secondJSON) {
		t.Errorf("repeat preview differs:\n%s\n%s", firstJSON, secondJSON)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged by preview", versionBefore, got)
	}

	// No audit event beyond the two seed posts.
	if err := al.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	events, corrupt, err := ledger.ReadAuditLog(dir, time.Now().UTC().Format("2006-01-02"))
	if err != nil {
		t.Fatalf("ReadAuditLog: %v", err)
	}
	if corrupt != 0 {
		t.Fatalf("corrupt = %d, want 0", corrupt)
	}
	posts := 0
	for _, ev := range events {
		switch ev.Op {
		case "post":
			posts++
		case "audit_signing_disabled":
			// Startup notice from NewAuditLog, not preview traffic.
		default:
			t.Errorf("audit op = %q, want only seed posts (preview audits nothing)", ev.Op)
		}
	}
	if posts != 2 {
		t.Errorf("audit post events = %d, want the 2 seed posts", posts)
	}

	// The preview did not register the session idempotency
	// key: settling for real under the same ID still books.
	report, err := l.PostNetting("cutoff-1", []ledger.AccountID{"a", "b", "c"})
	if err != nil {
		t.Fatalf("PostNetting after preview: %v", err)
	}
	if report.Duplicate {
		t.Errorf("PostNetting duplicate = true, want false (preview must not occupy the session)")
	}
	if len(report.Transfers) != 2 {
		t.Errorf("PostNetting transfers = %v, want the 2 previewed legs", report.Transfers)
	}
}

func TestHTTPNettingPlanMethodNotAllowed(t *testing.T) {
	_, url := nettingPlanTestServer(t)
	resp, err := http.Post(url+"/netting/plan?session_id=s1&accounts=a,b", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
