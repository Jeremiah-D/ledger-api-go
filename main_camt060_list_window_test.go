package main

import (
	"net/http"
	"strings"
	"testing"
)

// listReceivedAt extracts the received_at of each entry in a list
// response, in list order — the receipt timestamps the ?from=/?to=
// window tests anchor their bounds on.
func listReceivedAt(t *testing.T, body map[string]any) []string {
	t.Helper()
	reqs, ok := body["requests"].([]any)
	if !ok {
		t.Fatalf("requests = %v, want an array", body["requests"])
	}
	got := make([]string, 0, len(reqs))
	for _, e := range reqs {
		entry, _ := e.(map[string]any)
		at, _ := entry["received_at"].(string)
		got = append(got, at)
	}
	return got
}

// TestHTTPCamt060ListRequestsWindowFromInclusive is the LG-521
// lower bound over HTTP: ?from= set to the second request's own
// received_at includes that request — the window is half-open
// [from, to), so the from end is inclusive.
func TestHTTPCamt060ListRequestsWindowFromInclusive(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	_, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests")
	at := listReceivedAt(t, body)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?from="+at[1])
	if code != http.StatusOK {
		t.Fatalf("GET ?from=%s: status=%d body=%v, want 200", at[1], code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[1] || got[1] != ids[2] {
		t.Fatalf("from=%s = %v, want [%s %s] (second request included)", at[1], got, ids[1], ids[2])
	}
}

// TestHTTPCamt060ListRequestsWindowToExclusive is the LG-521 upper
// bound over HTTP: ?to= set to the second request's own
// received_at excludes that request — the window is half-open
// [from, to), so the to end is exclusive.
func TestHTTPCamt060ListRequestsWindowToExclusive(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	_, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests")
	at := listReceivedAt(t, body)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?to="+at[1])
	if code != http.StatusOK {
		t.Fatalf("GET ?to=%s: status=%d body=%v, want 200", at[1], code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("to=%s = %v, want [%s] (second request excluded)", at[1], got, ids[0])
	}
}

// TestHTTPCamt060ListRequestsWindowBothEnds is the LG-521 two-sided
// window over HTTP: ?from= at the second request's receipt and
// ?to= at the third's returns exactly the second — inclusive
// below, exclusive above.
func TestHTTPCamt060ListRequestsWindowBothEnds(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	_, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests")
	at := listReceivedAt(t, body)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?from="+at[1]+"&to="+at[2])
	if code != http.StatusOK {
		t.Fatalf("GET ?from=%s&to=%s: status=%d body=%v, want 200", at[1], at[2], code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[1] {
		t.Fatalf("from=%s to=%s = %v, want [%s]", at[1], at[2], got, ids[1])
	}
}

// TestHTTPCamt060ListRequestsWindowInvalid is the LG-521 error
// mapping over HTTP: a non-RFC 3339 ?from= or ?to= is 400 with
// the handlePain001Export wording, not a silent full list.
func TestHTTPCamt060ListRequestsWindowInvalid(t *testing.T) {
	srv, _ := camt060StatusTestServer(t)
	for _, tc := range []struct{ q, want string }{
		{"?from=not-a-date", "from must be RFC 3339"},
		{"?to=not-a-date", "to must be RFC 3339"},
		{"?from=2026-12-01", "from must be RFC 3339"},
		{"?to=2026-12-01", "to must be RFC 3339"},
	} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests"+tc.q)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s: status=%d body=%v, want 400", tc.q, code, body)
			continue
		}
		if errMsg, _ := body["error"].(string); errMsg != tc.want {
			t.Errorf("GET %s: error = %q, want %q", tc.q, errMsg, tc.want)
		}
	}
}

// TestHTTPCamt060ListRequestsWindowFromAfterTo is the LG-521
// inverted-window case over HTTP: ?from= later than ?to= is 400
// — an empty half-open window is not a query, it is a mistake.
// An equal from and to is a valid (empty) window, not an error.
func TestHTTPCamt060ListRequestsWindowFromAfterTo(t *testing.T) {
	srv, _ := camt060StatusTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?from=2026-12-02T00:00:00Z&to=2026-12-01T00:00:00Z")
	if code != http.StatusBadRequest {
		t.Fatalf("GET ?from=2026-12-02&to=2026-12-01: status=%d body=%v, want 400", code, body)
	}
	if errMsg, _ := body["error"].(string); errMsg != "from must not be after to" {
		t.Errorf("inverted window: error = %q, want %q", errMsg, "from must not be after to")
	}
	// from == to: a valid empty window — 200 with an empty array,
	// never null.
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?from=2026-12-01T00:00:00Z&to=2026-12-01T00:00:00Z")
	if code != http.StatusOK {
		t.Fatalf("GET ?from=2026-12-01&to=2026-12-01: status=%d body=%v, want 200", code, body)
	}
	if reqs, _ := body["requests"].([]any); len(reqs) != 0 {
		t.Errorf("equal from/to = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("equal from/to raw body = %s, want an empty requests array, not null", raw)
	}
}

// TestHTTPCamt060ListRequestsWindowWithStatusAndLimit is the
// LG-521 composition over HTTP: the window composes with ?status=
// (a record must match both) and with ?limit= (filter first, then
// truncate) — the window never reorders or widens the list.
func TestHTTPCamt060ListRequestsWindowWithStatusAndLimit(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	_, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests")
	at := listReceivedAt(t, body)
	// ?status=pending narrows to the third entry; the window from
	// the first receipt keeps it — both filters must match.
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=pending&from="+at[0])
	if code != http.StatusOK {
		t.Fatalf("GET ?status=pending&from=%s: status=%d body=%v, want 200", at[0], code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[2] {
		t.Fatalf("status=pending&from=%s = %v, want [%s]", at[0], got, ids[2])
	}
	// The same window with ?to= at the third receipt excludes the
	// pending entry — the window, not the status, drops it.
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=pending&to="+at[2])
	if code != http.StatusOK {
		t.Fatalf("GET ?status=pending&to=%s: status=%d body=%v, want 200", at[2], code, body)
	}
	if reqs, _ := body["requests"].([]any); len(reqs) != 0 {
		t.Errorf("status=pending&to=%s = %v, want an empty array", at[2], body["requests"])
	}
	// ?from= with ?limit=1 is the first entry inside the window,
	// not the first entry overall.
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?from="+at[1]+"&limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET ?from=%s&limit=1: status=%d body=%v, want 200", at[1], code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[1] {
		t.Fatalf("from=%s&limit=1 = %v, want [%s] (filter first, then truncate)", at[1], got, ids[1])
	}
}
