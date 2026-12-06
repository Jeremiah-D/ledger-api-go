package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// deleteCAMT060Request issues a DELETE to
// /exports/camt060/requests/{msg_id} with an x-ledger-actor header
// and returns the status and the decoded body (the bare
// CAMT060ApplyResult on success).
func deleteCAMT060Request(t *testing.T, url, actor string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if actor != "" {
		req.Header.Set("x-ledger-actor", actor)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE %s: %v", url, err)
	}
	defer resp.Body.Close()
	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	return resp.StatusCode, decoded
}

// TestHTTPCamt060CancelRequestRoundTrip is the LG-515 round-trip
// over HTTP: apply two requests, cancel the first, and the DELETE
// returns the cancelled record (200, cancelled_at set, no report
// text); the single GET and the list then both show the
// cancellation, while the untouched second request stays waiting.
// Fulfilling the cancelled request is refused with 409.
func TestHTTPCamt060CancelRequestRoundTrip(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	fulfillURL := srv.URL + "/exports/camt060/fulfill"
	cancelURL := srv.URL + "/exports/camt060/requests/"
	listURL := srv.URL + "/exports/camt060/requests"

	doc1 := camt060HTTPDoc("camt060-http-can-1", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc1, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply (1): status=%d body=%v", code, body)
	}
	time.Sleep(5 * time.Millisecond)
	doc2 := camt060HTTPDoc("camt060-http-can-2", "DE89370400440532013000", "", "")
	if code, body := postCAMT060XML(t, applyURL, doc2, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply (2): status=%d body=%v", code, body)
	}

	code, cancelled := deleteCAMT060Request(t, cancelURL+"camt060-http-can-1", "bank-ops")
	if code != http.StatusOK {
		t.Fatalf("DELETE /exports/camt060/requests/camt060-http-can-1: status=%d body=%v, want 200", code, cancelled)
	}
	if cancelled["msg_id"] != "camt060-http-can-1" || cancelled["account"] != "alice" {
		t.Errorf("cancelled = %v/%v, want camt060-http-can-1/alice", cancelled["msg_id"], cancelled["account"])
	}
	if cancelled["cancelled_at"] == nil || cancelled["cancelled_at"] == "" || cancelled["cancelled_at"] == "0001-01-01T00:00:00Z" {
		t.Errorf("cancelled cancelled_at = %v, want a timestamp", cancelled["cancelled_at"])
	}
	if _, ok := cancelled["report_sha256"]; ok {
		t.Errorf("cancelled entry carries report_sha256: %v", cancelled)
	}

	// The single GET shows the cancellation, the list passes it
	// through, and the untouched request stays waiting.
	code, single, _ := getCAMT060Request(t, cancelURL+"camt060-http-can-1")
	if code != http.StatusOK {
		t.Fatalf("GET cancelled: status=%d body=%v, want 200", code, single)
	}
	if single["cancelled_at"] == nil || single["cancelled_at"] == "" || single["cancelled_at"] == "0001-01-01T00:00:00Z" {
		t.Errorf("single-get cancelled_at = %v, want a timestamp", single["cancelled_at"])
	}
	code, body, _ := getCAMT060List(t, listURL)
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests: status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 2 {
		t.Fatalf("requests = %v, want 2 entries (cancel retains the record)", body["requests"])
	}
	first, _ := reqs[0].(map[string]any)
	second, _ := reqs[1].(map[string]any)
	if first["msg_id"] != "camt060-http-can-1" || second["msg_id"] != "camt060-http-can-2" {
		t.Errorf("list order = %v/%v, want camt060-http-can-1/camt060-http-can-2", first["msg_id"], second["msg_id"])
	}
	if first["cancelled_at"] == nil || first["cancelled_at"] == "" || first["cancelled_at"] == "0001-01-01T00:00:00Z" {
		t.Errorf("list cancelled_at = %v, want a timestamp on the cancelled entry", first["cancelled_at"])
	}
	if second["cancelled_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("waiting cancelled_at = %v, want the zero time 0001-01-01T00:00:00Z", second["cancelled_at"])
	}

	// Fulfilling the cancelled request is refused with 409.
	code, body = postCAMT060Fulfill(t, fulfillURL, "camt060-http-can-1", "bank-ops")
	if code != http.StatusConflict {
		t.Fatalf("POST /exports/camt060/fulfill (cancelled): status=%d body=%v, want 409", code, body)
	}
	if errMsg, _ := body["error"].(string); !strings.Contains(errMsg, "already cancelled") {
		t.Errorf("error = %q, want it to name the cancelled request", errMsg)
	}
}

// TestHTTPCamt060CancelRequestErrors is the LG-515 error mapping
// over HTTP: a MsgId never applied is 404 (the fulfill mapping,
// ledger.ErrUnknownCAMT060Request); cancelling a request already
// fulfilled is 409 (ledger.ErrCAMT060RequestFulfilled); a blank
// MsgId is 400 (the {id} handler convention).
func TestHTTPCamt060CancelRequestErrors(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	fulfillURL := srv.URL + "/exports/camt060/fulfill"
	cancelURL := srv.URL + "/exports/camt060/requests/"

	code, body := deleteCAMT060Request(t, cancelURL+"camt060-never-applied", "bank-ops")
	if code != http.StatusNotFound {
		t.Fatalf("DELETE unknown MsgId: status=%d body=%v, want 404", code, body)
	}
	if errMsg, _ := body["error"].(string); !strings.Contains(errMsg, "unknown camt.060 request") {
		t.Errorf("error = %q, want it to name the unknown camt.060 request", errMsg)
	}

	doc := camt060HTTPDoc("camt060-http-can-3", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply: status=%d body=%v", code, body)
	}
	if code, body := postCAMT060Fulfill(t, fulfillURL, "camt060-http-can-3", "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/fulfill: status=%d body=%v", code, body)
	}
	code, body = deleteCAMT060Request(t, cancelURL+"camt060-http-can-3", "bank-ops")
	if code != http.StatusConflict {
		t.Fatalf("DELETE fulfilled MsgId: status=%d body=%v, want 409", code, body)
	}
	if errMsg, _ := body["error"].(string); !strings.Contains(errMsg, "already fulfilled") {
		t.Errorf("error = %q, want it to name the fulfilled request", errMsg)
	}

	code, body = deleteCAMT060Request(t, cancelURL+"%20", "bank-ops")
	if code != http.StatusBadRequest {
		t.Fatalf("DELETE blank MsgId: status=%d body=%v, want 400", code, body)
	}
	if _, ok := body["error"]; !ok {
		t.Errorf("body = %v, want an error field", body)
	}
}
