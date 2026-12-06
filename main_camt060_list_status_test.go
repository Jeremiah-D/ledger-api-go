package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// camt060StatusTestServer builds a server with three registered
// camt.060 requests in distinct states — one fulfilled, one
// cancelled, one still waiting — and returns the server plus the
// three MsgIds in receipt order.
func camt060StatusTestServer(t *testing.T) (*httptest.Server, [3]string) {
	t.Helper()
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	fulfillURL := srv.URL + "/exports/camt060/fulfill"
	cancelURL := srv.URL + "/exports/camt060/requests/"
	ids := [3]string{"camt060-http-status-ful", "camt060-http-status-can", "camt060-http-status-pen"}
	for _, id := range ids {
		doc := camt060HTTPDoc(id, "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
		if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
			t.Fatalf("POST /exports/camt060/apply (%s): status=%d body=%v", id, code, body)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if code, body := postCAMT060Fulfill(t, fulfillURL, ids[0], "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/fulfill (%s): status=%d body=%v", ids[0], code, body)
	}
	if code, body := deleteCAMT060Request(t, cancelURL+ids[1], "bank-ops"); code != http.StatusOK {
		t.Fatalf("DELETE /exports/camt060/requests/%s: status=%d body=%v", ids[1], code, body)
	}
	return srv, ids
}

// listMsgIDs extracts the msg_id of each entry in a list response.
func listMsgIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	reqs, ok := body["requests"].([]any)
	if !ok {
		t.Fatalf("requests = %v, want an array", body["requests"])
	}
	ids := make([]string, 0, len(reqs))
	for _, e := range reqs {
		entry, _ := e.(map[string]any)
		id, _ := entry["msg_id"].(string)
		ids = append(ids, id)
	}
	return ids
}

// TestHTTPCamt060ListRequestsStatusPending is the LG-516 pending
// filter over HTTP: ?status=pending returns only the requests
// still waiting — no fulfillment credential, no cancellation.
func TestHTTPCamt060ListRequestsStatusPending(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=pending")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests?status=pending: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[2] {
		t.Fatalf("pending = %v, want [%s]", got, ids[2])
	}
	reqs, _ := body["requests"].([]any)
	entry, _ := reqs[0].(map[string]any)
	if entry["fulfilled_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("pending fulfilled_at = %v, want the zero time", entry["fulfilled_at"])
	}
	if entry["cancelled_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("pending cancelled_at = %v, want the zero time", entry["cancelled_at"])
	}
	if _, ok := entry["report_sha256"]; ok {
		t.Errorf("pending entry carries report_sha256: %v", entry)
	}
}

// TestHTTPCamt060ListRequestsStatusFulfilled is the LG-516
// fulfilled filter over HTTP: ?status=fulfilled returns only the
// answered request, still carrying its fulfillment credential.
func TestHTTPCamt060ListRequestsStatusFulfilled(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=fulfilled")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests?status=fulfilled: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("fulfilled = %v, want [%s]", got, ids[0])
	}
	reqs, _ := body["requests"].([]any)
	entry, _ := reqs[0].(map[string]any)
	if digest, _ := entry["report_sha256"].(string); len(digest) != 64 {
		t.Errorf("fulfilled report_sha256 = %v, want a 64-hex digest", entry["report_sha256"])
	}
	if entry["fulfilled_at"] == nil || entry["fulfilled_at"] == "" || entry["fulfilled_at"] == "0001-01-01T00:00:00Z" {
		t.Errorf("fulfilled fulfilled_at = %v, want a timestamp", entry["fulfilled_at"])
	}
	if length, _ := entry["report_length"].(float64); length <= 0 {
		t.Errorf("fulfilled report_length = %v, want > 0", entry["report_length"])
	}
}

// TestHTTPCamt060ListRequestsStatusCancelled is the LG-516
// cancelled filter over HTTP: ?status=cancelled returns only the
// withdrawn request, still carrying its cancellation timestamp.
func TestHTTPCamt060ListRequestsStatusCancelled(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=cancelled")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests?status=cancelled: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[1] {
		t.Fatalf("cancelled = %v, want [%s]", got, ids[1])
	}
	reqs, _ := body["requests"].([]any)
	entry, _ := reqs[0].(map[string]any)
	if entry["cancelled_at"] == nil || entry["cancelled_at"] == "" || entry["cancelled_at"] == "0001-01-01T00:00:00Z" {
		t.Errorf("cancelled cancelled_at = %v, want a timestamp", entry["cancelled_at"])
	}
	if _, ok := entry["report_sha256"]; ok {
		t.Errorf("cancelled entry carries report_sha256: %v", entry)
	}
}

// TestHTTPCamt060ListRequestsStatusInvalid is the LG-516 error
// mapping over HTTP: an unknown ?status= value is 400, not a
// silent full list or an empty one.
func TestHTTPCamt060ListRequestsStatusInvalid(t *testing.T) {
	srv, _ := camt060StatusTestServer(t)
	for _, bad := range []string{"bogus", "PENDING", "fulfiled", "all"} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status="+bad)
		if code != http.StatusBadRequest {
			t.Errorf("GET ?status=%s: status=%d body=%v, want 400", bad, code, body)
			continue
		}
		if errMsg, _ := body["error"].(string); !strings.Contains(errMsg, "status") {
			t.Errorf("GET ?status=%s: error = %q, want it to name the status", bad, errMsg)
		}
	}
}

// TestHTTPCamt060ListRequestsStatusMissing is the LG-516
// compatibility case over HTTP: no ?status= (or an empty one)
// keeps the existing behavior — the full list, all three states,
// in receipt order.
func TestHTTPCamt060ListRequestsStatusMissing(t *testing.T) {
	srv, ids := camt060StatusTestServer(t)
	for _, q := range []string{"", "?status="} {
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

// TestHTTPCamt060ListRequestsStatusEmpty is the LG-516 empty
// filtered result over HTTP: a filter matching nothing answers
// 200 with an empty "requests" array — never null, the list's
// LG-513 shape convention.
func TestHTTPCamt060ListRequestsStatusEmpty(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=fulfilled")
	if code != http.StatusOK {
		t.Fatalf("GET ?status=fulfilled (empty registry): status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 0 {
		t.Errorf("requests = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("raw body = %s, want an empty requests array, not null", raw)
	}
}
