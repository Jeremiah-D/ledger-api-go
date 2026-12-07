package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// camt060LimitTestServer builds a server with four registered
// camt.060 requests — the first two fulfilled, the last two still
// waiting — and returns the server plus the four MsgIds in receipt
// order. The two-per-state split is what the combined
// ?status=+?limit= test needs: a filter that still leaves more
// than one row to truncate.
func camt060LimitTestServer(t *testing.T) (*httptest.Server, [4]string) {
	t.Helper()
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	fulfillURL := srv.URL + "/exports/camt060/fulfill"
	ids := [4]string{"camt060-http-limit-1", "camt060-http-limit-2", "camt060-http-limit-3", "camt060-http-limit-4"}
	for _, id := range ids {
		doc := camt060HTTPDoc(id, "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
		if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
			t.Fatalf("POST /exports/camt060/apply (%s): status=%d body=%v", id, code, body)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, id := range ids[:2] {
		if code, body := postCAMT060Fulfill(t, fulfillURL, id, "bank-ops"); code != http.StatusOK {
			t.Fatalf("POST /exports/camt060/fulfill (%s): status=%d body=%v", id, code, body)
		}
	}
	return srv, ids
}

// TestHTTPCamt060ListRequestsLimit is the LG-518 row cap over
// HTTP: ?limit=2 on a three-request registry returns the first
// two in receipt order — the cap truncates, it never reorders.
func TestHTTPCamt060ListRequestsLimit(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?limit=2")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests?limit=2: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[0] || got[1] != ids[1] {
		t.Fatalf("limit=2 = %v, want [%s %s] (first two in receipt order)", got, ids[0], ids[1])
	}
}

// TestHTTPCamt060ListRequestsLimitBeyondTotal is the LG-518
// compatibility case over HTTP: a limit larger than the registry
// — and limit=0, the no-cap value — return the full list, not an
// error and not a padded one.
func TestHTTPCamt060ListRequestsLimitBeyondTotal(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	for _, q := range []string{"?limit=99", "?limit=0", "?limit="} {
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

// TestHTTPCamt060ListRequestsLimitInvalid is the LG-518 error
// mapping over HTTP: a non-integer ?limit= is 400 with the
// handleListScheduleRuns wording, not a silent full list.
func TestHTTPCamt060ListRequestsLimitInvalid(t *testing.T) {
	srv, _ := camt060StatusTestServer(t)
	for _, bad := range []string{"abc", "1.5", "2x", "1e2"} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?limit="+bad)
		if code != http.StatusBadRequest {
			t.Errorf("GET ?limit=%s: status=%d body=%v, want 400", bad, code, body)
			continue
		}
		if errMsg, _ := body["error"].(string); errMsg != "invalid limit: must be a non-negative integer" {
			t.Errorf("GET ?limit=%s: error = %q, want %q", bad, errMsg, "invalid limit: must be a non-negative integer")
		}
	}
}

// TestHTTPCamt060ListRequestsLimitNegative is the LG-518 error
// mapping over HTTP: a negative ?limit= is 400 — the cap is a
// row count, never a direction.
func TestHTTPCamt060ListRequestsLimitNegative(t *testing.T) {
	srv, _ := camt060StatusTestServer(t)
	for _, bad := range []string{"-1", "-10"} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?limit="+bad)
		if code != http.StatusBadRequest {
			t.Errorf("GET ?limit=%s: status=%d body=%v, want 400", bad, code, body)
			continue
		}
		if errMsg, _ := body["error"].(string); errMsg != "invalid limit: must be a non-negative integer" {
			t.Errorf("GET ?limit=%s: error = %q, want %q", bad, errMsg, "invalid limit: must be a non-negative integer")
		}
	}
}

// TestHTTPCamt060ListRequestsStatusAndLimit is the LG-518
// ordering rule over HTTP: with both ?status= and ?limit= the
// filter runs first and the cap truncates the filtered list —
// ?status=pending&limit=1 returns the first pending request,
// not the first request overall (which is fulfilled).
func TestHTTPCamt060ListRequestsStatusAndLimit(t *testing.T) {
	srv, ids := camt060LimitTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=pending&limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET ?status=pending&limit=1: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[2] {
		t.Fatalf("pending&limit=1 = %v, want [%s] (first pending, not first overall)", got, ids[2])
	}
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=fulfilled&limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET ?status=fulfilled&limit=1: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("fulfilled&limit=1 = %v, want [%s]", got, ids[0])
	}
	// A limit larger than the filtered set still returns the
	// whole filtered set.
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=pending&limit=99")
	if code != http.StatusOK {
		t.Fatalf("GET ?status=pending&limit=99: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[2] || got[1] != ids[3] {
		t.Fatalf("pending&limit=99 = %v, want [%s %s]", got, ids[2], ids[3])
	}
}

// TestHTTPCamt060ListRequestsLimitEmpty is the LG-518 empty
// registry case over HTTP: ?limit= on an empty registry is still
// 200 with an empty "requests" array — never null, the list's
// LG-513 shape convention.
func TestHTTPCamt060ListRequestsLimitEmpty(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?limit=5")
	if code != http.StatusOK {
		t.Fatalf("GET ?limit=5 (empty registry): status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 0 {
		t.Errorf("requests = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("raw body = %s, want an empty requests array, not null", raw)
	}
}
