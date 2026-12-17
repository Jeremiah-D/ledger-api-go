package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedCancellationListServer builds three payout cancellations, one
// per lifecycle state, through the ledger API: po-cxl-a requested,
// po-cxl-b confirmed, po-cxl-c rejected. It returns the server URL,
// the ledger (for follow-up resolutions), and each payout ID's UETR.
func seedCancellationListServer(t *testing.T) (string, *ledger.Ledger, map[string]string) {
	t.Helper()
	l := ledger.New(ledger.WithPayoutClearingAccount("payout-clearing"))
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-saver", DebitAccount: "saver", CreditAccount: "equity",
		AmountCents: 1_000_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	uetrs := map[string]string{}
	open := func(id, resolve string) {
		t.Helper()
		p, dup, err := l.CreatePayout(ledger.PayoutInstruction{
			ID: id, PayeeAccount: "saver", AmountCents: 250_000,
			Destination: "FPS:6222000012345678", Maker: "alice",
		})
		if err != nil || dup {
			t.Fatalf("CreatePayout %s: %v dup=%v", id, err, dup)
		}
		if _, err := l.ApprovePayout(id, "bob"); err != nil {
			t.Fatalf("ApprovePayout %s: %v", id, err)
		}
		p, err = l.SubmitPayout(id)
		if err != nil {
			t.Fatalf("SubmitPayout %s: %v", id, err)
		}
		if _, err := l.RequestPayoutCancellation(p.UETR, "DUPL", "night-ops"); err != nil {
			t.Fatalf("RequestPayoutCancellation %s: %v", id, err)
		}
		if resolve != "" {
			if _, err := l.ResolvePayoutCancellation(p.UETR, resolve, "bank-code", "night-ops"); err != nil {
				t.Fatalf("ResolvePayoutCancellation %s: %v", id, err)
			}
		}
		uetrs[id] = p.UETR
	}
	open("po-cxl-a", "")
	open("po-cxl-b", ledger.CancellationConfirmed)
	open("po-cxl-c", ledger.CancellationRejected)
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv.URL, l, uetrs
}

func cancellationListUETRs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["cancellations"].([]any)
	if !ok {
		t.Fatalf("cancellations = %v, want a JSON array", body["cancellations"])
	}
	uetrs := make([]string, 0, len(raw))
	for _, item := range raw {
		uetrs = append(uetrs, item.(map[string]any)["uetr"].(string))
	}
	return uetrs
}

func requireCancellationUETRs(t *testing.T, url string, want ...string) {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %v)", url, code, body)
	}
	got := cancellationListUETRs(t, body)
	if len(got) != len(want) {
		t.Fatalf("GET %s uetrs = %v, want %v", url, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("GET %s uetrs = %v, want %v", url, got, want)
		}
	}
}

func TestHTTPListCancellationsEmpty(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/cancellations")
	if err != nil {
		t.Fatalf("GET /cancellations: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"cancellations":[]`) {
		t.Errorf("empty GET /cancellations = %d %s, want 200 with {\"cancellations\":[]}", resp.StatusCode, raw)
	}
}

func TestHTTPListCancellationsAll(t *testing.T) {
	url, _, uetrs := seedCancellationListServer(t)
	// No status filter: the full registry, UETR-ordered (UETRs are
	// minted random UUIDs, so the expected order is their sorted
	// set), each row carrying its lifecycle state.
	wantStatus := map[string]string{
		uetrs["po-cxl-a"]: "requested",
		uetrs["po-cxl-b"]: "confirmed",
		uetrs["po-cxl-c"]: "rejected",
	}
	sorted := []string{uetrs["po-cxl-a"], uetrs["po-cxl-b"], uetrs["po-cxl-c"]}
	sort.Strings(sorted)
	code, body := getJSON(t, url+"/cancellations")
	if code != http.StatusOK {
		t.Fatalf("GET /cancellations status = %d, want 200 (body %v)", code, body)
	}
	raw := body["cancellations"].([]any)
	if len(raw) != len(sorted) {
		t.Fatalf("GET /cancellations rows = %v, want %d", raw, len(sorted))
	}
	for i, uetr := range sorted {
		row := raw[i].(map[string]any)
		if row["uetr"] != uetr || row["status"] != wantStatus[uetr] {
			t.Errorf("GET /cancellations row %d = %v, want uetr %s status %s", i, row, uetr, wantStatus[uetr])
		}
	}
	requireCancellationUETRs(t, url+"/cancellations", sorted...)
}

func TestHTTPListCancellationsStatusRequested(t *testing.T) {
	url, _, uetrs := seedCancellationListServer(t)
	requireCancellationUETRs(t, url+"/cancellations?status=requested", uetrs["po-cxl-a"])
}

func TestHTTPListCancellationsStatusConfirmed(t *testing.T) {
	url, _, uetrs := seedCancellationListServer(t)
	requireCancellationUETRs(t, url+"/cancellations?status=confirmed", uetrs["po-cxl-b"])
}

func TestHTTPListCancellationsStatusRejected(t *testing.T) {
	url, _, uetrs := seedCancellationListServer(t)
	requireCancellationUETRs(t, url+"/cancellations?status=rejected", uetrs["po-cxl-c"])
}

func TestHTTPListCancellationsInvalidStatus(t *testing.T) {
	url, _, _ := seedCancellationListServer(t)
	for _, status := range []string{"active", "Requested", "cancelled"} {
		code, body := getJSON(t, url+"/cancellations?status="+status)
		if code != http.StatusBadRequest {
			t.Fatalf("GET /cancellations?status=%s status = %d, want 400 (body %v)", status, code, body)
		}
		if msg, _ := body["error"].(string); !strings.Contains(msg, "requested, confirmed, or rejected") {
			t.Errorf("GET /cancellations?status=%s error = %q, want it to name the enum", status, msg)
		}
	}
}

// The status filter follows resolutions as they land: the requested
// row leaves ?status=requested and joins ?status=rejected once the
// counterparty refuses.
func TestHTTPListCancellationsResolveFollow(t *testing.T) {
	url, l, uetrs := seedCancellationListServer(t)
	requireCancellationUETRs(t, url+"/cancellations?status=requested", uetrs["po-cxl-a"])
	if _, err := l.ResolvePayoutCancellation(uetrs["po-cxl-a"],
		ledger.CancellationRejected, "AC03", "night-ops"); err != nil {
		t.Fatalf("ResolvePayoutCancellation: %v", err)
	}
	requireCancellationUETRs(t, url+"/cancellations?status=requested")
	want := []string{uetrs["po-cxl-a"], uetrs["po-cxl-c"]}
	sort.Strings(want)
	requireCancellationUETRs(t, url+"/cancellations?status=rejected", want...)
}

func TestHTTPListCancellationsWhitespaceParams(t *testing.T) {
	url, _, uetrs := seedCancellationListServer(t)
	sorted := []string{uetrs["po-cxl-a"], uetrs["po-cxl-b"], uetrs["po-cxl-c"]}
	sort.Strings(sorted)
	// Whitespace-only status means no filter.
	requireCancellationUETRs(t, url+"/cancellations?status=%20", sorted...)
	// Surrounding whitespace is trimmed before matching.
	requireCancellationUETRs(t, url+"/cancellations?status=%20requested%20", uetrs["po-cxl-a"])
}

func TestHTTPListCancellationsMethodNotAllowed(t *testing.T) {
	url, _, _ := seedCancellationListServer(t)
	req, err := http.NewRequest(http.MethodPut, url+"/cancellations", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT /cancellations: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("PUT /cancellations status = %d, want 405", resp.StatusCode)
	}
}
