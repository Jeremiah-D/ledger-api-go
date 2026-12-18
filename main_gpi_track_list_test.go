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

// seedGPITrackListServer builds five gpi tracks, one per lifecycle
// state, through the ledger API: po-gpi-list-tracked stays tracked,
// the others advance to ACSP, ACSC, ACCP, and RJCT. It returns the
// server URL, the ledger (for follow-up advances), and each payout
// ID's UETR.
func seedGPITrackListServer(t *testing.T) (string, *ledger.Ledger, map[string]string) {
	t.Helper()
	l := ledger.New(ledger.WithPayoutClearingAccount("payout-clearing"))
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-saver", DebitAccount: "saver", CreditAccount: "equity",
		AmountCents: 1_000_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	uetrs := map[string]string{}
	open := func(id, status, reason string) {
		t.Helper()
		p, dup, err := l.CreatePayout(ledger.PayoutInstruction{
			ID: id, PayeeAccount: "saver", AmountCents: 10_000,
			Destination: "FPS:6222000012345678", Maker: "alice",
		})
		if err != nil || dup {
			t.Fatalf("CreatePayout %s: %v dup=%v", id, err, dup)
		}
		if status != "" {
			if _, err := l.AdvanceGPI(p.UETR, status, reason, "night-ops"); err != nil {
				t.Fatalf("AdvanceGPI %s -> %s: %v", id, status, err)
			}
		}
		uetrs[id] = p.UETR
	}
	open("po-gpi-list-tracked", "", "")
	open("po-gpi-list-acsp", ledger.GPIStatusACSP, "")
	open("po-gpi-list-acsc", ledger.GPIStatusACSC, "")
	open("po-gpi-list-accp", ledger.GPIStatusACCP, "")
	open("po-gpi-list-rjct", ledger.GPIStatusRJCT, "AC04")
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv.URL, l, uetrs
}

func gpiTrackListUETRs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["gpi_tracks"].([]any)
	if !ok {
		t.Fatalf("gpi_tracks = %v, want a JSON array", body["gpi_tracks"])
	}
	uetrs := make([]string, 0, len(raw))
	for _, item := range raw {
		uetrs = append(uetrs, item.(map[string]any)["uetr"].(string))
	}
	return uetrs
}

func requireGPITrackUETRs(t *testing.T, url string, want ...string) {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %v)", url, code, body)
	}
	got := gpiTrackListUETRs(t, body)
	if len(got) != len(want) {
		t.Fatalf("GET %s UETRs = %v, want %v", url, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("GET %s UETRs = %v, want %v", url, got, want)
		}
	}
}

func TestHTTPListGPITracksEmpty(t *testing.T) {
	l := ledger.New(ledger.WithPayoutClearingAccount("payout-clearing"))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/gpi/tracks")
	if err != nil {
		t.Fatalf("GET /gpi/tracks: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"gpi_tracks":[]`) {
		t.Errorf("body = %s, want empty gpi_tracks array, never null", raw)
	}
}

func TestHTTPListGPITracksUETROrder(t *testing.T) {
	url, _, uetrs := seedGPITrackListServer(t)
	want := make([]string, 0, len(uetrs))
	for _, uetr := range uetrs {
		want = append(want, uetr)
	}
	sort.Strings(want)
	requireGPITrackUETRs(t, url+"/gpi/tracks", want...)
}

func TestHTTPListGPITracksStatusFilters(t *testing.T) {
	url, _, uetrs := seedGPITrackListServer(t)
	for status, id := range map[string]string{
		"tracked": "po-gpi-list-tracked",
		"ACSP":    "po-gpi-list-acsp",
		"ACSC":    "po-gpi-list-acsc",
		"ACCP":    "po-gpi-list-accp",
		"RJCT":    "po-gpi-list-rjct",
	} {
		requireGPITrackUETRs(t, url+"/gpi/tracks?status="+status, uetrs[id])
	}
}

func TestHTTPListGPITracksInvalidStatus(t *testing.T) {
	url, _, _ := seedGPITrackListServer(t)
	// Exact match only: tracked is lowercase, the bank codes are
	// uppercase — no case normalization either way.
	for _, status := range []string{"BOGUS", "TRACKED", "acsp", "pending"} {
		code, body := getJSON(t, url+"/gpi/tracks?status="+status)
		if code != http.StatusBadRequest {
			t.Errorf("status=%s: code = %d, want 400 (body %v)", status, code, body)
		}
		if msg, _ := body["error"].(string); !strings.Contains(msg, "tracked") ||
			!strings.Contains(msg, "RJCT") {
			t.Errorf("status=%s: error = %q, want it to name the five states", status, msg)
		}
	}
}

func TestHTTPListGPITracksPayoutFilter(t *testing.T) {
	url, _, uetrs := seedGPITrackListServer(t)
	requireGPITrackUETRs(t, url+"/gpi/tracks?payout_id=po-gpi-list-acsc",
		uetrs["po-gpi-list-acsc"])
}

func TestHTTPListGPITracksDualFilterIntersection(t *testing.T) {
	url, _, uetrs := seedGPITrackListServer(t)
	requireGPITrackUETRs(t,
		url+"/gpi/tracks?status=ACSP&payout_id=po-gpi-list-acsp",
		uetrs["po-gpi-list-acsp"])
	// Same payout, wrong status: the intersection is empty.
	requireGPITrackUETRs(t,
		url+"/gpi/tracks?status=RJCT&payout_id=po-gpi-list-acsp")
}

func TestHTTPListGPITracksUnknownPayout(t *testing.T) {
	url, _, _ := seedGPITrackListServer(t)
	// An unknown payout_id is an empty list, never a 404.
	requireGPITrackUETRs(t, url+"/gpi/tracks?payout_id=po-no-such-payout")
}

func TestHTTPListGPITracksWhitespaceParams(t *testing.T) {
	url, _, uetrs := seedGPITrackListServer(t)
	want := make([]string, 0, len(uetrs))
	for _, uetr := range uetrs {
		want = append(want, uetr)
	}
	sort.Strings(want)
	requireGPITrackUETRs(t, url+"/gpi/tracks?status=%20%20&payout_id=%20", want...)
}

func TestHTTPListGPITracksAdvanceFollowed(t *testing.T) {
	url, l, uetrs := seedGPITrackListServer(t)
	if _, err := l.AdvanceGPI(uetrs["po-gpi-list-tracked"],
		ledger.GPIStatusACSP, "", "night-ops"); err != nil {
		t.Fatalf("AdvanceGPI: %v", err)
	}
	requireGPITrackUETRs(t, url+"/gpi/tracks?status=tracked")
	code, body := getJSON(t, url+"/gpi/tracks?status=ACSP")
	if code != http.StatusOK {
		t.Fatalf("GET status=ACSP code = %d, want 200", code)
	}
	if got := gpiTrackListUETRs(t, body); len(got) != 2 {
		t.Errorf("ACSP tracks = %v, want the original plus the advanced one", got)
	}
}

func TestListGPITracksHistoryCopyIsolation(t *testing.T) {
	_, l, uetrs := seedGPITrackListServer(t)
	rows, err := l.ListGPITracksByStatus(ledger.GPIStatusRJCT)
	if err != nil {
		t.Fatalf("ListGPITracksByStatus: %v", err)
	}
	if len(rows) != 1 || len(rows[0].History) != 1 {
		t.Fatalf("RJCT rows = %+v, want one row with one history entry", rows)
	}
	rows[0].History[0].ReasonCode = "MUTATED"
	rows[0].Status = "MUTATED"
	again, ok := l.GetGPITrack(uetrs["po-gpi-list-rjct"])
	if !ok {
		t.Fatal("track vanished after mutating the listed copy")
	}
	if again.Status != ledger.GPIStatusRJCT ||
		again.History[0].ReasonCode != "AC04" {
		t.Errorf("stored track = %+v, want RJCT/AC04 untouched by copy mutation", again)
	}
}

func TestHTTPListGPITracksMethodNotAllowed(t *testing.T) {
	url, _, _ := seedGPITrackListServer(t)
	resp, err := http.Post(url+"/gpi/tracks", "application/json",
		strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /gpi/tracks: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /gpi/tracks status = %d, want 405", resp.StatusCode)
	}
}
