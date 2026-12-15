package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// setupPreAuthStatusQueue seeds mandate m-sub with pre-authorizations
// in all four effective lifecycle states (LG-545), plus one active
// authorization under a second mandate that must never leak into
// m-sub's lists. Expected partition, in ID order:
//
//	active:   pa-active-a, pa-active-b
//	captured: pa-captured
//	released: pa-released
//	expired:  pa-expired-lazy (stored active, past ExpiresAt — the
//	          lazy predicate is the whole point of the filter)
//
// CreatedAt values are backdated to distinct past days so no two
// reservations share a frequency window (the mandate is per-day and
// only one active reservation may occupy a window).
func setupPreAuthStatusQueue(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-cust", DebitAccount: "cust", CreditAccount: "bank",
		AmountCents: 100000, Currency: "USD",
	}); err != nil {
		t.Fatalf("fund Post: %v", err)
	}
	now := time.Now()
	for _, id := range []string{"m-sub", "m-other"} {
		if _, err := l.CreateMandate(ledger.Mandate{
			ID: id, Payer: "cust", Payee: "merchant",
			MaxAmountCents: 5000, Currency: "USD",
			Frequency:  ledger.MandateFrequencyPerDay,
			ValidFrom:  now.Add(-40 * 24 * time.Hour),
			ValidUntil: now.Add(30 * 24 * time.Hour),
		}); err != nil {
			t.Fatalf("CreateMandate %s: %v", id, err)
		}
	}
	authorize := func(id, mandateID string, createdDaysAgo int, expiresAt time.Time) {
		t.Helper()
		if _, _, err := l.AuthorizePreAuth(ledger.PreAuth{
			ID: id, MandateID: mandateID, AmountCents: 1000, Currency: "USD",
			ExpiresAt: expiresAt,
			CreatedAt: now.Add(-time.Duration(createdDaysAgo) * 24 * time.Hour),
		}); err != nil {
			t.Fatalf("authorize %s: %v", id, err)
		}
	}
	authorize("pa-captured", "m-sub", 10, now.Add(time.Hour))
	if _, err := l.CapturePreAuth("m-sub", ledger.PreAuthCapture{
		ID: "cap-1", PreAuthID: "pa-captured",
		CreatedAt: now.Add(-10 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("capture pa-captured: %v", err)
	}
	authorize("pa-released", "m-sub", 9, now.Add(time.Hour))
	if _, err := l.ReleasePreAuth("m-sub", "pa-released"); err != nil {
		t.Fatalf("release pa-released: %v", err)
	}
	authorize("pa-expired-lazy", "m-sub", 8, now.Add(-time.Minute))
	authorize("pa-active-b", "m-sub", 7, now.Add(time.Hour))
	authorize("pa-active-a", "m-sub", 6, now.Add(time.Hour))
	authorize("pa-other-active", "m-other", 6, now.Add(time.Hour))
	ts := httptest.NewServer(newRouter(l))
	t.Cleanup(ts.Close)
	return ts, l
}

// listPreAuthIDsQuery GETs /mandates/{id}/preauth+query, requires a
// 200 with the {"mandate_id", "preauths"} envelope (an array, never
// null), and returns the pre-authorization IDs in response order.
func listPreAuthIDsQuery(t *testing.T, ts *httptest.Server, mandateID, query string) []string {
	t.Helper()
	code, out := getJSON(t, ts.URL+"/mandates/"+mandateID+"/preauth"+query)
	if code != http.StatusOK {
		t.Fatalf("GET /mandates/%s/preauth%s: code = %d, body = %v, want 200",
			mandateID, query, code, out)
	}
	if out["mandate_id"] != mandateID {
		t.Fatalf("GET /mandates/%s/preauth%s: mandate_id = %v, want %q",
			mandateID, query, out["mandate_id"], mandateID)
	}
	rows, ok := out["preauths"].([]any)
	if !ok {
		t.Fatalf("GET /mandates/%s/preauth%s: preauths = %v (%T), want JSON array (never null)",
			mandateID, query, out["preauths"], out["preauths"])
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			t.Fatalf("GET /mandates/%s/preauth%s: row = %v (%T), want object",
				mandateID, query, row, row)
		}
		id, _ := m["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func TestHTTPListMandatePreAuthsStatusFourStates(t *testing.T) {
	ts, _ := setupPreAuthStatusQueue(t)
	want := map[string][]string{
		"active":   {"pa-active-a", "pa-active-b"},
		"captured": {"pa-captured"},
		"released": {"pa-released"},
		"expired":  {"pa-expired-lazy"},
	}
	for status, ids := range want {
		if got := listPreAuthIDsQuery(t, ts, "m-sub", "?status="+status); !reflect.DeepEqual(got, ids) {
			t.Errorf("status=%s: ids = %v, want %v", status, got, ids)
		}
	}
}

func TestHTTPListMandatePreAuthsStatusNoParamUnchanged(t *testing.T) {
	ts, _ := setupPreAuthStatusQueue(t)
	want := []string{"pa-active-a", "pa-active-b", "pa-captured", "pa-expired-lazy", "pa-released"}
	for _, query := range []string{"", "?status=", "?status=%20%20"} {
		if got := listPreAuthIDsQuery(t, ts, "m-sub", query); !reflect.DeepEqual(got, want) {
			t.Errorf("query %q: ids = %v, want %v", query, got, want)
		}
	}
}

func TestHTTPListMandatePreAuthsStatusLazyExpiredNotActive(t *testing.T) {
	ts, _ := setupPreAuthStatusQueue(t)
	for _, id := range listPreAuthIDsQuery(t, ts, "m-sub", "?status=active") {
		if id == "pa-expired-lazy" {
			t.Errorf("status=active contains pa-expired-lazy; lazy expiry must read as expired")
		}
	}
	// The expired row itself reports the effective status.
	code, out := getJSON(t, ts.URL+"/mandates/m-sub/preauth?status=expired")
	if code != http.StatusOK {
		t.Fatalf("status=expired: code = %d, body = %v, want 200", code, out)
	}
	rows := out["preauths"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["status"] != "expired" {
		t.Errorf("status=expired rows = %v, want one row with status expired", rows)
	}
}

func TestHTTPListMandatePreAuthsStatusInvalid(t *testing.T) {
	ts, _ := setupPreAuthStatusQueue(t)
	for _, status := range []string{"bogus", "Active", "ACTIVE", "actives", "pending"} {
		code, out := getJSON(t, ts.URL+"/mandates/m-sub/preauth?status="+status)
		if code != http.StatusBadRequest {
			t.Errorf("status=%s: code = %d, body = %v, want 400", status, code, out)
			continue
		}
		msg, _ := out["error"].(string)
		for _, want := range []string{"active", "captured", "released", "expired"} {
			if !strings.Contains(msg, want) {
				t.Errorf("status=%s: error = %q, want it to name %q", status, msg, want)
			}
		}
	}
}

func TestHTTPListMandatePreAuthsStatusUnknownMandate(t *testing.T) {
	ts, _ := setupPreAuthStatusQueue(t)
	// Valid status, unknown mandate: still 404.
	if code, out := getJSON(t, ts.URL+"/mandates/nope/preauth?status=active"); code != http.StatusNotFound {
		t.Errorf("unknown mandate + valid status: code = %d, body = %v, want 404", code, out)
	}
	// Invalid status is validated first: 400 even for an unknown
	// mandate (the bad-filter order pin).
	if code, out := getJSON(t, ts.URL+"/mandates/nope/preauth?status=bogus"); code != http.StatusBadRequest {
		t.Errorf("unknown mandate + invalid status: code = %d, body = %v, want 400", code, out)
	}
}

func TestHTTPListMandatePreAuthsStatusNoMatchEmpty(t *testing.T) {
	ts, _ := setupPreAuthStatusQueue(t)
	// m-other holds only an active authorization.
	if got := listPreAuthIDsQuery(t, ts, "m-other", "?status=captured"); len(got) != 0 {
		t.Errorf("m-other status=captured: ids = %v, want empty", got)
	}
}

func TestHTTPListMandatePreAuthsStatusOtherMandateIsolated(t *testing.T) {
	ts, _ := setupPreAuthStatusQueue(t)
	if got := listPreAuthIDsQuery(t, ts, "m-other", "?status=active"); !reflect.DeepEqual(got, []string{"pa-other-active"}) {
		t.Errorf("m-other status=active: ids = %v, want [pa-other-active]", got)
	}
	for _, id := range listPreAuthIDsQuery(t, ts, "m-sub", "?status=active") {
		if id == "pa-other-active" {
			t.Errorf("m-sub status=active leaked pa-other-active from m-other")
		}
	}
}

func TestListMandatePreAuthsByStatusLedger(t *testing.T) {
	_, l := setupPreAuthStatusQueue(t)
	got, err := l.ListMandatePreAuthsByStatus("m-sub", ledger.PreAuthStatusActive)
	if err != nil {
		t.Fatalf("ListMandatePreAuthsByStatus: %v", err)
	}
	ids := make([]string, 0, len(got))
	for _, p := range got {
		ids = append(ids, p.ID)
	}
	if want := []string{"pa-active-a", "pa-active-b"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("active ids = %v, want %v (ID order preserved)", ids, want)
	}
	// No match is a non-nil empty slice, never nil.
	empty, err := l.ListMandatePreAuthsByStatus("m-other", ledger.PreAuthStatusExpired)
	if err != nil {
		t.Fatalf("ListMandatePreAuthsByStatus no-match: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Errorf("no-match = %v, want non-nil empty slice", empty)
	}
}

func TestListMandatePreAuthsByStatusInvalidSentinel(t *testing.T) {
	_, l := setupPreAuthStatusQueue(t)
	for _, status := range []string{"", "bogus", "Active"} {
		if _, err := l.ListMandatePreAuthsByStatus("m-sub", status); !errors.Is(err, ledger.ErrInvalidPreAuthStatus) {
			t.Errorf("status %q: err = %v, want ErrInvalidPreAuthStatus", status, err)
		}
	}
	// Validation order at the ledger layer too: invalid status beats
	// unknown mandate; valid status surfaces ErrMandateNotFound.
	if _, err := l.ListMandatePreAuthsByStatus("nope", "bogus"); !errors.Is(err, ledger.ErrInvalidPreAuthStatus) {
		t.Errorf("unknown mandate + bogus: err = %v, want ErrInvalidPreAuthStatus", err)
	}
	if _, err := l.ListMandatePreAuthsByStatus("nope", ledger.PreAuthStatusActive); !errors.Is(err, ledger.ErrMandateNotFound) {
		t.Errorf("unknown mandate + active: err = %v, want ErrMandateNotFound", err)
	}
}

func TestHTTPListMandatePreAuthsStatusTrimmed(t *testing.T) {
	ts, _ := setupPreAuthStatusQueue(t)
	want := []string{"pa-active-a", "pa-active-b"}
	if got := listPreAuthIDsQuery(t, ts, "m-sub", "?status=%20active%20"); !reflect.DeepEqual(got, want) {
		t.Errorf("status=' active ': ids = %v, want %v", got, want)
	}
}
