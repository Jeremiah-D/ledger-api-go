package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedRfPListServer builds five requests for payment across two
// creditors, three debtors, two currencies, and all four statuses,
// inserted out of ID order: r-a (merchant->customer USD, issued),
// r-b (merchant->customer USD, paid), r-c (merchant->customer2 USD,
// rejected), r-d (biller->debtor-eu EUR, expired via the sweep),
// r-e (biller->customer EUR, issued).
func seedRfPListServer(t *testing.T) string {
	t.Helper()
	l := ledger.New()
	ctx := context.Background()
	for _, fund := range []struct{ id, account, currency string }{
		{"fund-customer", "customer", "USD"},
		{"fund-customer2", "customer2", "USD"},
		{"fund-debtor-eu", "debtor-eu", "EUR"},
	} {
		if _, _, err := l.Post(ledger.JournalEntry{
			ID: fund.id, DebitAccount: ledger.AccountID(fund.account),
			CreditAccount: "equity", AmountCents: 1_000_000,
			Currency: fund.currency, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("seed Post %s: %v", fund.id, err)
		}
	}
	issue := func(id, creditor, debtor, currency string) {
		t.Helper()
		if _, dup, err := l.CreateRfP(ctx, ledger.RfP{
			ID: id, Creditor: ledger.AccountID(creditor),
			Debtor: ledger.AccountID(debtor), AmountCents: 5_000,
			Currency: currency, ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil || dup {
			t.Fatalf("CreateRfP %s: %v dup=%v", id, err, dup)
		}
	}
	// r-d first, swept expired before the others exist so the sweep
	// marks only it.
	issue("r-d", "biller", "debtor-eu", "EUR")
	if marked := l.ExpireRfPs(time.Now().Add(2 * time.Hour)); marked != 1 {
		t.Fatalf("ExpireRfPs marked = %d, want 1 (r-d)", marked)
	}
	issue("r-c", "merchant", "customer2", "USD")
	issue("r-a", "merchant", "customer", "USD")
	issue("r-e", "biller", "customer", "EUR")
	issue("r-b", "merchant", "customer", "USD")
	if _, err := l.AcceptRfP(ctx, "r-b", "customer"); err != nil {
		t.Fatalf("AcceptRfP r-b: %v", err)
	}
	if _, err := l.RejectRfP(ctx, "r-c", "customer2"); err != nil {
		t.Fatalf("RejectRfP r-c: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv.URL
}

func rfpListIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["rfps"].([]any)
	if !ok {
		t.Fatalf("rfps = %v, want a JSON array", body["rfps"])
	}
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids
}

func requireRfPIDs(t *testing.T, url string, want ...string) {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %v)", url, code, body)
	}
	ids := rfpListIDs(t, body)
	if len(ids) != len(want) {
		t.Fatalf("GET %s ids = %v, want %v", url, ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("GET %s ids = %v, want %v", url, ids, want)
		}
	}
}

func TestHTTPListRfPsEmpty(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/rfp")
	if err != nil {
		t.Fatalf("GET /rfp: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"rfps":[]`) {
		t.Errorf("empty GET /rfp = %d %s, want 200 with {\"rfps\":[]}", resp.StatusCode, raw)
	}
}

func TestHTTPListRfPsAll(t *testing.T) {
	url := seedRfPListServer(t)
	// Inserted out of order; the list is ID-ordered, each row carrying
	// its effective status.
	code, body := getJSON(t, url+"/rfp")
	if code != http.StatusOK {
		t.Fatalf("GET /rfp status = %d, want 200 (body %v)", code, body)
	}
	raw := body["rfps"].([]any)
	wantStatus := []string{"issued", "paid", "rejected", "expired", "issued"}
	if len(raw) != len(wantStatus) {
		t.Fatalf("GET /rfp rows = %v, want %d", raw, len(wantStatus))
	}
	for i, want := range wantStatus {
		if got := raw[i].(map[string]any)["status"]; got != want {
			t.Errorf("GET /rfp row %d status = %v, want %s", i, got, want)
		}
	}
	requireRfPIDs(t, url+"/rfp", "r-a", "r-b", "r-c", "r-d", "r-e")
}

func TestHTTPListRfPsStatusIssued(t *testing.T) {
	requireRfPIDs(t, seedRfPListServer(t)+"/rfp?status=issued", "r-a", "r-e")
}

func TestHTTPListRfPsStatusPaid(t *testing.T) {
	requireRfPIDs(t, seedRfPListServer(t)+"/rfp?status=paid", "r-b")
}

func TestHTTPListRfPsStatusRejected(t *testing.T) {
	requireRfPIDs(t, seedRfPListServer(t)+"/rfp?status=rejected", "r-c")
}

func TestHTTPListRfPsStatusExpired(t *testing.T) {
	requireRfPIDs(t, seedRfPListServer(t)+"/rfp?status=expired", "r-d")
}

func TestHTTPListRfPsInvalidStatus(t *testing.T) {
	url := seedRfPListServer(t)
	for _, status := range []string{"active", "Issued", "pending"} {
		code, body := getJSON(t, url+"/rfp?status="+status)
		if code != http.StatusBadRequest {
			t.Fatalf("GET /rfp?status=%s status = %d, want 400 (body %v)", status, code, body)
		}
		if msg, _ := body["error"].(string); !strings.Contains(msg, "issued, paid, rejected, or expired") {
			t.Errorf("GET /rfp?status=%s error = %q, want it to name the enum", status, msg)
		}
	}
}

func TestHTTPListRfPsCreditor(t *testing.T) {
	url := seedRfPListServer(t)
	requireRfPIDs(t, url+"/rfp?creditor=merchant", "r-a", "r-b", "r-c")
	requireRfPIDs(t, url+"/rfp?creditor=biller", "r-d", "r-e")
}

func TestHTTPListRfPsDebtor(t *testing.T) {
	url := seedRfPListServer(t)
	requireRfPIDs(t, url+"/rfp?debtor=customer", "r-a", "r-b", "r-e")
	requireRfPIDs(t, url+"/rfp?debtor=customer2", "r-c")
	requireRfPIDs(t, url+"/rfp?debtor=debtor-eu", "r-d")
}

func TestHTTPListRfPsCurrency(t *testing.T) {
	url := seedRfPListServer(t)
	requireRfPIDs(t, url+"/rfp?currency=USD", "r-a", "r-b", "r-c")
	requireRfPIDs(t, url+"/rfp?currency=EUR", "r-d", "r-e")
	// No normalization: a lowercase currency matches nothing, never 400.
	requireRfPIDs(t, url+"/rfp?currency=usd")
}

func TestHTTPListRfPsIntersection(t *testing.T) {
	url := seedRfPListServer(t)
	requireRfPIDs(t, url+"/rfp?status=issued&creditor=biller", "r-e")
	requireRfPIDs(t, url+"/rfp?status=paid&creditor=merchant&debtor=customer&currency=USD", "r-b")
	requireRfPIDs(t, url+"/rfp?creditor=biller&debtor=customer&currency=EUR&status=issued", "r-e")
	// Contradictory filters intersect to empty, never 400.
	requireRfPIDs(t, url+"/rfp?status=issued&creditor=merchant&debtor=customer2")
	requireRfPIDs(t, url+"/rfp?status=expired&currency=USD")
}

func TestHTTPListRfPsUnknownParties(t *testing.T) {
	url := seedRfPListServer(t)
	requireRfPIDs(t, url+"/rfp?creditor=nobody")
	requireRfPIDs(t, url+"/rfp?debtor=nobody")
	requireRfPIDs(t, url+"/rfp?currency=JPY")
}

func TestHTTPListRfPsWhitespaceParams(t *testing.T) {
	url := seedRfPListServer(t)
	// Whitespace-only params mean no filter.
	requireRfPIDs(t, url+"/rfp?status=%20&creditor=%20&debtor=%20&currency=%20",
		"r-a", "r-b", "r-c", "r-d", "r-e")
	// Surrounding whitespace is trimmed before matching.
	requireRfPIDs(t, url+"/rfp?status=%20issued%20&creditor=%20biller%20", "r-e")
}

// An issued RfP past its ExpiresAt that no sweep has marked yet reads
// expired in the list (lazy expiry, copy-only, as in GetRfP): it
// matches ?status=expired, not ?status=issued, while the stored
// record stays issued until the ExpireRfPs sweep marks it.
func TestHTTPListRfPsLapsedUnsweptReadsExpired(t *testing.T) {
	l := ledger.New()
	ctx := context.Background()
	issue := func(id string, expiresAt time.Time) {
		t.Helper()
		if _, dup, err := l.CreateRfP(ctx, ledger.RfP{
			ID: id, Creditor: "merchant", Debtor: "customer",
			AmountCents: 100, Currency: "USD", ExpiresAt: expiresAt,
		}); err != nil || dup {
			t.Fatalf("CreateRfP %s: %v dup=%v", id, err, dup)
		}
	}
	issue("r-live", time.Now().Add(time.Hour))
	issue("r-lapsed", time.Now().Add(50*time.Millisecond))
	time.Sleep(150 * time.Millisecond)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	code, body := getJSON(t, srv.URL+"/rfp")
	if code != http.StatusOK {
		t.Fatalf("GET /rfp status = %d, want 200 (body %v)", code, body)
	}
	rows := body["rfps"].([]any)
	if len(rows) != 2 || rows[0].(map[string]any)["status"] != "expired" ||
		rows[1].(map[string]any)["status"] != "issued" {
		t.Fatalf("GET /rfp rows = %v, want r-lapsed expired then r-live issued", rows)
	}
	requireRfPIDs(t, srv.URL+"/rfp?status=issued", "r-live")
	requireRfPIDs(t, srv.URL+"/rfp?status=expired", "r-lapsed")
	requireRfPIDs(t, srv.URL+"/rfp?status=expired&debtor=customer", "r-lapsed")

	// The read did not sweep: the sweep still owns (and reports) the
	// transition.
	if marked := l.ExpireRfPs(time.Now()); marked != 1 {
		t.Errorf("ExpireRfPs after list read marked = %d, want 1 (read must not sweep)", marked)
	}
	requireRfPIDs(t, srv.URL+"/rfp?status=expired", "r-lapsed")
}

// The status filter follows accept/reject transitions as they land.
func TestHTTPListRfPsAcceptRejectFollow(t *testing.T) {
	l := ledger.New()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-customer", DebitAccount: "customer",
		CreditAccount: "equity", AmountCents: 1_000_000,
		Currency: "USD", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	expires := time.Now().Add(time.Hour).Format(time.RFC3339)
	for _, id := range []string{"r-yes", "r-no"} {
		body := `{"id":"` + id + `","creditor":"merchant","debtor":"customer",` +
			`"amount_cents":5000,"currency":"USD","expires_at":"` + expires + `"}`
		if code, resp := postJSON(t, srv.URL+"/rfp", body); code != http.StatusCreated {
			t.Fatalf("issue %s: status=%d (%v)", id, code, resp)
		}
	}
	requireRfPIDs(t, srv.URL+"/rfp?status=issued", "r-no", "r-yes")
	if code, resp := postJSON(t, srv.URL+"/rfp/r-yes/accept", `{}`); code != http.StatusOK {
		t.Fatalf("accept r-yes: status=%d (%v)", code, resp)
	}
	if code, resp := postJSON(t, srv.URL+"/rfp/r-no/reject", `{}`); code != http.StatusOK {
		t.Fatalf("reject r-no: status=%d (%v)", code, resp)
	}
	requireRfPIDs(t, srv.URL+"/rfp?status=issued")
	requireRfPIDs(t, srv.URL+"/rfp?status=paid", "r-yes")
	requireRfPIDs(t, srv.URL+"/rfp?status=rejected", "r-no")
}

func TestHTTPListRfPsMethodNotAllowed(t *testing.T) {
	url := seedRfPListServer(t)
	req, err := http.NewRequest(http.MethodPut, url+"/rfp", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT /rfp: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("PUT /rfp status = %d, want 405", resp.StatusCode)
	}
}
