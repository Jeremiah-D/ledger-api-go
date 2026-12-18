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

// seedSLAWatchListServer builds four SLA watches through the ledger
// API: an open fednow payout watch, a sepa payout watch closed by
// FailPayout, and open sepa and ach transfer watches. None has
// breached. ID order is po-sla-list-fednow, po-sla-list-sepa,
// tx-sla-list-ach, tx-sla-list-sepa.
func seedSLAWatchListServer(t *testing.T) (string, *ledger.Ledger) {
	t.Helper()
	l := ledger.New(ledger.WithPayoutClearingAccount("payout-clearing"))
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-saver", DebitAccount: "saver", CreditAccount: "equity",
		AmountCents: 1_000_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	submit := func(id, rail string) {
		t.Helper()
		if _, dup, err := l.CreatePayout(ledger.PayoutInstruction{
			ID: id, PayeeAccount: "saver", AmountCents: 10_000,
			Destination: "FPS:6222000012345678", Maker: "alice", Rail: rail,
		}); err != nil || dup {
			t.Fatalf("CreatePayout %s: %v dup=%v", id, err, dup)
		}
		if _, err := l.ApprovePayout(id, "bob"); err != nil {
			t.Fatalf("ApprovePayout %s: %v", id, err)
		}
		if _, err := l.SubmitPayout(id); err != nil {
			t.Fatalf("SubmitPayout %s: %v", id, err)
		}
	}
	submit("po-sla-list-fednow", "fednow")
	submit("po-sla-list-sepa", "sepa")
	if _, err := l.FailPayout("po-sla-list-sepa", "beneficiary bank rejected"); err != nil {
		t.Fatalf("FailPayout: %v", err)
	}
	for _, tc := range []struct{ id, rail string }{
		{"tx-sla-list-sepa", "sepa"},
		{"tx-sla-list-ach", "ach"},
	} {
		if _, err := l.PostTransfer(ledger.Transfer{
			ID: tc.id, From: "saver", To: "payee",
			AmountCents: 10_000, Currency: "USD", Rail: tc.rail,
		}); err != nil {
			t.Fatalf("PostTransfer %s: %v", tc.id, err)
		}
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv.URL, l
}

func slaWatchListIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["sla_watches"].([]any)
	if !ok {
		t.Fatalf("sla_watches = %v, want a JSON array", body["sla_watches"])
	}
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids
}

func requireSLAWatchIDs(t *testing.T, url string, want ...string) {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %v)", url, code, body)
	}
	got := slaWatchListIDs(t, body)
	if len(got) != len(want) {
		t.Fatalf("GET %s IDs = %v, want %v", url, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("GET %s IDs = %v, want %v", url, got, want)
		}
	}
}

func TestHTTPListSLAWatchesEmpty(t *testing.T) {
	l := ledger.New(ledger.WithPayoutClearingAccount("payout-clearing"))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/sla/watches")
	if err != nil {
		t.Fatalf("GET /sla/watches: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"sla_watches":[]`) {
		t.Errorf("body = %s, want empty sla_watches array, never null", raw)
	}
}

func TestHTTPListSLAWatchesIDOrder(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	requireSLAWatchIDs(t, url+"/sla/watches",
		"po-sla-list-fednow", "po-sla-list-sepa",
		"tx-sla-list-ach", "tx-sla-list-sepa")
}

func TestHTTPListSLAWatchesKindFilters(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	requireSLAWatchIDs(t, url+"/sla/watches?kind=payout",
		"po-sla-list-fednow", "po-sla-list-sepa")
	requireSLAWatchIDs(t, url+"/sla/watches?kind=transfer",
		"tx-sla-list-ach", "tx-sla-list-sepa")
}

func TestHTTPListSLAWatchesRailFilter(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	requireSLAWatchIDs(t, url+"/sla/watches?rail=sepa",
		"po-sla-list-sepa", "tx-sla-list-sepa")
	requireSLAWatchIDs(t, url+"/sla/watches?rail=ach", "tx-sla-list-ach")
	// A rail with no watches is an empty list, never 404.
	requireSLAWatchIDs(t, url+"/sla/watches?rail=swift")
}

func TestHTTPListSLAWatchesRailCaseNormalization(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	// The rail name is normalized exactly as on the write path.
	requireSLAWatchIDs(t, url+"/sla/watches?rail=FedNow", "po-sla-list-fednow")
	requireSLAWatchIDs(t, url+"/sla/watches?rail=SEPA",
		"po-sla-list-sepa", "tx-sla-list-sepa")
}

func TestHTTPListSLAWatchesStateFilters(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	requireSLAWatchIDs(t, url+"/sla/watches?state=open",
		"po-sla-list-fednow", "tx-sla-list-ach", "tx-sla-list-sepa")
	requireSLAWatchIDs(t, url+"/sla/watches?state=closed", "po-sla-list-sepa")
}

func TestHTTPListSLAWatchesBreachedFilters(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	// Nothing has breached yet: true is empty, false is everything.
	requireSLAWatchIDs(t, url+"/sla/watches?breached=true")
	requireSLAWatchIDs(t, url+"/sla/watches?breached=false",
		"po-sla-list-fednow", "po-sla-list-sepa",
		"tx-sla-list-ach", "tx-sla-list-sepa")
}

func TestHTTPListSLAWatchesInvalidKind(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	code, body := getJSON(t, url+"/sla/watches?kind=Payout")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %v)", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "payout") ||
		!strings.Contains(msg, "transfer") {
		t.Errorf("error = %q, want it to name the kind enum", msg)
	}
}

func TestHTTPListSLAWatchesInvalidRail(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	code, body := getJSON(t, url+"/sla/watches?rail=zelle")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %v)", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "fednow") ||
		!strings.Contains(msg, "ach") {
		t.Errorf("error = %q, want it to name the rail enum", msg)
	}
}

func TestHTTPListSLAWatchesInvalidState(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	code, body := getJSON(t, url+"/sla/watches?state=pending")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %v)", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "open") ||
		!strings.Contains(msg, "closed") {
		t.Errorf("error = %q, want it to name the state enum", msg)
	}
}

func TestHTTPListSLAWatchesInvalidBreached(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	for _, bad := range []string{"yes", "1", "TRUE"} {
		code, body := getJSON(t, url+"/sla/watches?breached="+bad)
		if code != http.StatusBadRequest {
			t.Fatalf("breached=%s status = %d, want 400 (body %v)", bad, code, body)
		}
		if msg, _ := body["error"].(string); !strings.Contains(msg, "true") ||
			!strings.Contains(msg, "false") {
			t.Errorf("breached=%s error = %q, want it to name true/false", bad, msg)
		}
	}
}

func TestHTTPListSLAWatchesIntersection(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	requireSLAWatchIDs(t, url+"/sla/watches?kind=payout&rail=sepa",
		"po-sla-list-sepa")
	requireSLAWatchIDs(t, url+"/sla/watches?kind=transfer&state=open&rail=sepa",
		"tx-sla-list-sepa")
	requireSLAWatchIDs(t, url+"/sla/watches?state=closed&breached=false",
		"po-sla-list-sepa")
	// Contradictory filters intersect to empty, still 200.
	requireSLAWatchIDs(t, url+"/sla/watches?kind=payout&rail=ach")
}

// The breached filter follows the sticky flag: empty before the
// check fires, the watch after, and still matching once the watch
// later closes (breached and closed are orthogonal).
func TestHTTPListSLAWatchesBreachedAfterCheck(t *testing.T) {
	srv, l := slaTestSetup(t)
	if err := l.SetSLAConfig("fednow", time.Millisecond); err != nil {
		t.Fatalf("SetSLAConfig: %v", err)
	}
	submitPayoutWithRailHTTP(t, srv.URL, "po-sla-list-breach", "fednow")
	time.Sleep(50 * time.Millisecond)
	// Past the deadline but not yet evaluated: the read never fires
	// the breach itself.
	requireSLAWatchIDs(t, srv.URL+"/sla/watches?breached=true")
	requireSLAWatchIDs(t, srv.URL+"/sla/watches?breached=false",
		"po-sla-list-breach")
	code, _ := postJSON(t, srv.URL+"/sla/check", `{}`)
	if code != http.StatusOK {
		t.Fatalf("POST /sla/check: status=%d, want 200", code)
	}
	requireSLAWatchIDs(t, srv.URL+"/sla/watches?breached=true",
		"po-sla-list-breach")
	requireSLAWatchIDs(t, srv.URL+"/sla/watches?state=open&breached=true",
		"po-sla-list-breach")
	if _, err := l.FailPayout("po-sla-list-breach", "beneficiary bank rejected"); err != nil {
		t.Fatalf("FailPayout: %v", err)
	}
	requireSLAWatchIDs(t, srv.URL+"/sla/watches?state=closed&breached=true",
		"po-sla-list-breach")
	requireSLAWatchIDs(t, srv.URL+"/sla/watches?state=open")
}

func TestHTTPListSLAWatchesWhitespaceParamNoFilter(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	requireSLAWatchIDs(t, url+"/sla/watches?kind=%20%20&rail=%20&state=&breached=%20",
		"po-sla-list-fednow", "po-sla-list-sepa",
		"tx-sla-list-ach", "tx-sla-list-sepa")
}

func TestHTTPListSLAWatchesMethodNotAllowed(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	resp, err := http.Post(url+"/sla/watches", "application/json",
		strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /sla/watches: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /sla/watches status = %d, want 405", resp.StatusCode)
	}
}
