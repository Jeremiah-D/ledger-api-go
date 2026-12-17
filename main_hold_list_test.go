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

// placeHoldForList places one hold directly on the ledger so a test
// can backdate ExpiresAt (a born-expired hold) deterministically.
func placeHoldForList(t *testing.T, l *ledger.Ledger, id, account string, expiresAt time.Time) {
	t.Helper()
	if _, _, err := l.Hold(ledger.Hold{
		ID: id, Account: ledger.AccountID(account), AmountCents: 10_000,
		ExpiresAt: expiresAt,
	}); err != nil {
		t.Fatalf("Hold %s: %v", id, err)
	}
}

// seedHoldListServer builds four holds across two accounts and all
// four statuses, inserted out of ID order: h-a (card, active), h-b
// (card, captured), h-c (other, released), h-d (other, expired via
// the sweep).
func seedHoldListServer(t *testing.T) string {
	t.Helper()
	l := ledger.New()
	for _, account := range []string{"card", "other"} {
		if _, _, err := l.Post(ledger.JournalEntry{
			ID: "fund-" + account, DebitAccount: ledger.AccountID(account),
			CreditAccount: "equity", AmountCents: 1_000_000, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("seed Post %s: %v", account, err)
		}
	}
	now := time.Now()
	placeHoldForList(t, l, "h-c", "other", now.Add(time.Hour))
	placeHoldForList(t, l, "h-a", "card", now.Add(time.Hour))
	placeHoldForList(t, l, "h-d", "other", now.Add(-time.Hour))
	placeHoldForList(t, l, "h-b", "card", now.Add(time.Hour))
	if _, err := l.Capture(ledger.Capture{
		ID: "cap-h-b", HoldID: "h-b", To: "merchant", AmountCents: 4_000,
	}); err != nil {
		t.Fatalf("Capture h-b: %v", err)
	}
	if _, err := l.Release("h-c"); err != nil {
		t.Fatalf("Release h-c: %v", err)
	}
	if marked := l.ExpireHolds(); marked != 1 {
		t.Fatalf("ExpireHolds marked = %d, want 1 (h-d)", marked)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv.URL
}

func holdListIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["holds"].([]any)
	if !ok {
		t.Fatalf("holds = %v, want a JSON array", body["holds"])
	}
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids
}

func requireHoldIDs(t *testing.T, url string, want ...string) {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %v)", url, code, body)
	}
	ids := holdListIDs(t, body)
	if len(ids) != len(want) {
		t.Fatalf("GET %s ids = %v, want %v", url, ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("GET %s ids = %v, want %v", url, ids, want)
		}
	}
}

func TestHTTPListHoldsEmpty(t *testing.T) {
	srv := seedHoldServer(t)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/holds")
	if err != nil {
		t.Fatalf("GET /holds: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"holds":[]`) {
		t.Errorf("empty GET /holds = %d %s, want 200 with {\"holds\":[]}", resp.StatusCode, raw)
	}
}

func TestHTTPListHoldsAll(t *testing.T) {
	url := seedHoldListServer(t)
	// Inserted out of order; the list is ID-ordered, each row carrying
	// its effective status.
	code, body := getJSON(t, url+"/holds")
	if code != http.StatusOK {
		t.Fatalf("GET /holds status = %d, want 200 (body %v)", code, body)
	}
	raw := body["holds"].([]any)
	wantStatus := []string{"active", "captured", "released", "expired"}
	if len(raw) != len(wantStatus) {
		t.Fatalf("GET /holds rows = %v, want %d", raw, len(wantStatus))
	}
	for i, want := range wantStatus {
		if got := raw[i].(map[string]any)["status"]; got != want {
			t.Errorf("row %d status = %v, want %s", i, got, want)
		}
	}
	requireHoldIDs(t, url+"/holds", "h-a", "h-b", "h-c", "h-d")
}

func TestHTTPListHoldsStatusActive(t *testing.T) {
	url := seedHoldListServer(t)
	requireHoldIDs(t, url+"/holds?status=active", "h-a")
}

func TestHTTPListHoldsStatusCaptured(t *testing.T) {
	url := seedHoldListServer(t)
	requireHoldIDs(t, url+"/holds?status=captured", "h-b")
}

func TestHTTPListHoldsStatusReleased(t *testing.T) {
	url := seedHoldListServer(t)
	requireHoldIDs(t, url+"/holds?status=released", "h-c")
}

func TestHTTPListHoldsStatusExpired(t *testing.T) {
	url := seedHoldListServer(t)
	requireHoldIDs(t, url+"/holds?status=expired", "h-d")
}

func TestHTTPListHoldsInvalidStatus(t *testing.T) {
	url := seedHoldListServer(t)
	for _, status := range []string{"bogus", "Active", "pending"} {
		code, body := getJSON(t, url+"/holds?status="+status)
		if code != http.StatusBadRequest {
			t.Fatalf("GET ?status=%s status = %d, want 400 (body %v)", status, code, body)
		}
		msg, _ := body["error"].(string)
		if !strings.Contains(msg, "invalid status") ||
			!strings.Contains(msg, "active") ||
			!strings.Contains(msg, "captured") ||
			!strings.Contains(msg, "released") ||
			!strings.Contains(msg, "expired") {
			t.Errorf("?status=%s error = %q, want it to name the enum", status, msg)
		}
	}
}

func TestHTTPListHoldsAccount(t *testing.T) {
	url := seedHoldListServer(t)
	requireHoldIDs(t, url+"/holds?account=card", "h-a", "h-b")
	requireHoldIDs(t, url+"/holds?account=other", "h-c", "h-d")
}

func TestHTTPListHoldsStatusAccountIntersection(t *testing.T) {
	url := seedHoldListServer(t)
	requireHoldIDs(t, url+"/holds?status=active&account=card", "h-a")
	requireHoldIDs(t, url+"/holds?status=expired&account=other", "h-d")
	// A disjoint pair is an empty list, not an error.
	requireHoldIDs(t, url+"/holds?status=active&account=other")
}

func TestHTTPListHoldsUnknownAccount(t *testing.T) {
	url := seedHoldListServer(t)
	resp, err := http.Get(url + "/holds?account=nope")
	if err != nil {
		t.Fatalf("GET unknown account: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"holds":[]`) {
		t.Errorf("unknown account = %d %s, want 200 with {\"holds\":[]}", resp.StatusCode, raw)
	}
}

func TestHTTPListHoldsWhitespaceParams(t *testing.T) {
	url := seedHoldListServer(t)
	// Whitespace-only status/account mean no filter.
	requireHoldIDs(t, url+"/holds?status=%20&account=%20",
		"h-a", "h-b", "h-c", "h-d")
	// Surrounding whitespace is trimmed before matching.
	requireHoldIDs(t, url+"/holds?status=%20active%20&account=%20card%20", "h-a")
}

// An active hold past its ExpiresAt that no sweep has marked yet
// reads expired in the list (lazy expiry, copy-only): it matches
// ?status=expired, not ?status=active, while the stored record stays
// active until POST /holds/expire marks it.
func TestHTTPListHoldsLapsedUnsweptReadsExpired(t *testing.T) {
	l := ledger.New()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-card", DebitAccount: "card", CreditAccount: "equity",
		AmountCents: 1_000_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	now := time.Now()
	placeHoldForList(t, l, "h-live", "card", now.Add(time.Hour))
	placeHoldForList(t, l, "h-lapsed", "card", now.Add(-time.Hour))
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	code, body := getJSON(t, srv.URL+"/holds")
	if code != http.StatusOK {
		t.Fatalf("GET /holds status = %d, want 200 (body %v)", code, body)
	}
	rows := body["holds"].([]any)
	if len(rows) != 2 || rows[0].(map[string]any)["status"] != "expired" ||
		rows[1].(map[string]any)["status"] != "active" {
		t.Fatalf("GET /holds rows = %v, want h-lapsed expired then h-live active", rows)
	}
	requireHoldIDs(t, srv.URL+"/holds?status=active", "h-live")
	requireHoldIDs(t, srv.URL+"/holds?status=expired", "h-lapsed")
	requireHoldIDs(t, srv.URL+"/holds?status=expired&account=card", "h-lapsed")

	// The read did not sweep: the stored record is still active, and
	// the expire sweep still owns (and reports) the transition.
	stored, ok := l.GetHold("h-lapsed")
	if !ok {
		t.Fatalf("GetHold h-lapsed: not found")
	}
	if stored.Status != ledger.HoldStatusActive {
		t.Errorf("stored h-lapsed status = %q, want active (read must not sweep)", stored.Status)
	}
	if code, body := postJSON(t, srv.URL+"/holds/expire", ""); code != http.StatusOK ||
		body["expired"] != float64(1) {
		t.Fatalf("POST /holds/expire = %d %v, want 200 expired=1", code, body)
	}
	stored, _ = l.GetHold("h-lapsed")
	if stored.Status != ledger.HoldStatusExpired {
		t.Errorf("after sweep stored h-lapsed status = %q, want expired", stored.Status)
	}
	requireHoldIDs(t, srv.URL+"/holds?status=expired", "h-lapsed")
}

func TestHTTPListHoldsMethodNotAllowed(t *testing.T) {
	url := seedHoldListServer(t)
	req, err := http.NewRequest(http.MethodPut, url+"/holds", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT /holds: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("PUT /holds status = %d, want 405", resp.StatusCode)
	}
}
