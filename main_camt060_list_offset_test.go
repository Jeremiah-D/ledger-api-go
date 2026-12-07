package main

import (
	"net/http"
	"strings"
	"testing"
)

// TestHTTPCamt060ListRequestsOffset is the LG-520 offset over
// HTTP: ?offset=1 on a three-request registry skips the first
// entry in receipt order and returns the remaining two.
func TestHTTPCamt060ListRequestsOffset(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?offset=1")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests?offset=1: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[1] || got[1] != ids[2] {
		t.Fatalf("offset=1 = %v, want [%s %s] (first entry skipped)", got, ids[1], ids[2])
	}
}

// TestHTTPCamt060ListRequestsOffsetAndLimit is the LG-520 page
// over HTTP: ?offset=1&limit=1 returns exactly the second entry
// — the offset skips first, then the limit truncates the page.
func TestHTTPCamt060ListRequestsOffsetAndLimit(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?offset=1&limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET ?offset=1&limit=1: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[1] {
		t.Fatalf("offset=1&limit=1 = %v, want [%s] (second entry only)", got, ids[1])
	}
	// The last page: offset=2&limit=1 is the third entry, and
	// offset=1&limit=99 is the tail from the second entry on.
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?offset=2&limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET ?offset=2&limit=1: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[2] {
		t.Fatalf("offset=2&limit=1 = %v, want [%s]", got, ids[2])
	}
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?offset=1&limit=99")
	if code != http.StatusOK {
		t.Fatalf("GET ?offset=1&limit=99: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[1] || got[1] != ids[2] {
		t.Fatalf("offset=1&limit=99 = %v, want [%s %s]", got, ids[1], ids[2])
	}
}

// TestHTTPCamt060ListRequestsOffsetBeyondTotal is the LG-520
// boundary over HTTP: an offset at or past the registry size is
// 200 with an empty "requests" array — never null, the list's
// LG-513 shape convention — not an error.
func TestHTTPCamt060ListRequestsOffsetBeyondTotal(t *testing.T) {
	srv, _ := camt060StatusTestServer(t)
	for _, q := range []string{"?offset=3", "?offset=99"} {
		code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests"+q)
		if code != http.StatusOK {
			t.Fatalf("GET /exports/camt060/requests%s: status=%d body=%v, want 200", q, code, body)
		}
		reqs, ok := body["requests"].([]any)
		if !ok || len(reqs) != 0 {
			t.Errorf("requests%s = %v, want an empty array", q, body["requests"])
		}
		if !strings.Contains(raw, `"requests":[]`) {
			t.Errorf("raw body%s = %s, want an empty requests array, not null", q, raw)
		}
	}
}

// TestHTTPCamt060ListRequestsOffsetZero is the LG-520 no-op case
// over HTTP: offset=0 and a missing or empty ?offset= all return
// the full list in receipt order.
func TestHTTPCamt060ListRequestsOffsetZero(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	for _, q := range []string{"?offset=0", "?offset=", ""} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests"+q)
		if code != http.StatusOK {
			t.Fatalf("GET /exports/camt060/requests%s: status=%d body=%v, want 200", q, code, body)
		}
		got := listMsgIDs(t, body)
		if len(got) != 3 || got[0] != ids[0] || got[1] != ids[1] || got[2] != ids[2] {
			t.Errorf("full list%s = %v, want %v (receipt order)", q, got, ids)
		}
	}
}

// TestHTTPCamt060ListRequestsOffsetInvalid is the LG-520 error
// mapping over HTTP: a non-integer ?offset= is 400 with the
// ?limit= wording mirrored for the offset, not a silent full list.
func TestHTTPCamt060ListRequestsOffsetInvalid(t *testing.T) {
	srv, _ := camt060StatusTestServer(t)
	for _, bad := range []string{"abc", "1.5", "2x", "1e2"} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?offset="+bad)
		if code != http.StatusBadRequest {
			t.Errorf("GET ?offset=%s: status=%d body=%v, want 400", bad, code, body)
			continue
		}
		if errMsg, _ := body["error"].(string); errMsg != "invalid offset: must be a non-negative integer" {
			t.Errorf("GET ?offset=%s: error = %q, want %q", bad, errMsg, "invalid offset: must be a non-negative integer")
		}
	}
}

// TestHTTPCamt060ListRequestsOffsetNegative is the LG-520 error
// mapping over HTTP: a negative ?offset= is 400 — the offset is
// a row count to skip, never a direction.
func TestHTTPCamt060ListRequestsOffsetNegative(t *testing.T) {
	srv, _ := camt060StatusTestServer(t)
	for _, bad := range []string{"-1", "-10"} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?offset="+bad)
		if code != http.StatusBadRequest {
			t.Errorf("GET ?offset=%s: status=%d body=%v, want 400", bad, code, body)
			continue
		}
		if errMsg, _ := body["error"].(string); errMsg != "invalid offset: must be a non-negative integer" {
			t.Errorf("GET ?offset=%s: error = %q, want %q", bad, errMsg, "invalid offset: must be a non-negative integer")
		}
	}
}

// TestHTTPCamt060ListRequestsStatusAndOffset is the LG-520
// ordering rule over HTTP: with both ?status= and ?offset= the
// filter runs first and the offset skips within the filtered list
// — ?status=pending&offset=1 on a registry whose first two
// entries are fulfilled returns the second pending request, not
// the second request overall.
func TestHTTPCamt060ListRequestsStatusAndOffset(t *testing.T) {
	srv, ids := camt060LimitTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=pending&offset=1")
	if code != http.StatusOK {
		t.Fatalf("GET ?status=pending&offset=1: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[3] {
		t.Fatalf("pending&offset=1 = %v, want [%s] (second pending, not second overall)", got, ids[3])
	}
	// Offset past the filtered set is an empty array, not the
	// unfiltered tail.
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=pending&offset=2")
	if code != http.StatusOK {
		t.Fatalf("GET ?status=pending&offset=2: status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 0 {
		t.Errorf("pending&offset=2 = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("raw body = %s, want an empty requests array, not null", raw)
	}
}

// TestHTTPCamt060ListRequestsOffsetEmpty is the LG-520 empty
// registry case over HTTP: ?offset= on an empty registry is still
// 200 with an empty "requests" array — never null.
func TestHTTPCamt060ListRequestsOffsetEmpty(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?offset=5")
	if code != http.StatusOK {
		t.Fatalf("GET ?offset=5 (empty registry): status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 0 {
		t.Errorf("requests = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("raw body = %s, want an empty requests array, not null", raw)
	}
}
