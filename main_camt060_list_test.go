package main

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// getCAMT060List GETs /exports/camt060/requests and returns the
// status, the decoded body, and the raw body (for the empty-array
// shape check: [] must render, never null).
func getCAMT060List(t *testing.T, url string) (int, map[string]any, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode %s: %v\n%s", url, err, raw)
	}
	return resp.StatusCode, decoded, string(raw)
}

// TestHTTPCamt060ListRequestsEmpty is the LG-513 base case over
// HTTP: with nothing registered, GET /exports/camt060/requests
// answers 200 with an empty "requests" array — never null, so an
// operator console can iterate it unconditionally.
func TestHTTPCamt060ListRequestsEmpty(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests: status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 0 {
		t.Errorf("requests = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("raw body = %s, want an empty requests array, not null", raw)
	}
}

// TestHTTPCamt060ListRequestsRoundTrip is the LG-513 queue view
// over HTTP: apply two requests, fulfill the first, and the list
// shows both in receipt order — the answered one with its report
// digest, length, and fulfillment time, the waiting one with those
// fields empty — and no report text anywhere in the response.
func TestHTTPCamt060ListRequestsRoundTrip(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	fulfillURL := srv.URL + "/exports/camt060/fulfill"
	listURL := srv.URL + "/exports/camt060/requests"

	doc1 := camt060HTTPDoc("camt060-http-list-1", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc1, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply (1): status=%d body=%v", code, body)
	}
	time.Sleep(5 * time.Millisecond)
	doc2 := camt060HTTPDoc("camt060-http-list-2", "DE89370400440532013000", "", "")
	if code, body := postCAMT060XML(t, applyURL, doc2, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply (2): status=%d body=%v", code, body)
	}
	code, fulfilled := postCAMT060Fulfill(t, fulfillURL, "camt060-http-list-1", "bank-ops")
	if code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/fulfill: status=%d body=%v", code, fulfilled)
	}
	digest, _ := fulfilled["report_sha256"].(string)

	code, body, raw := getCAMT060List(t, listURL)
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests: status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 2 {
		t.Fatalf("requests = %v, want 2 entries", body["requests"])
	}
	first, _ := reqs[0].(map[string]any)
	second, _ := reqs[1].(map[string]any)
	if first["msg_id"] != "camt060-http-list-1" || second["msg_id"] != "camt060-http-list-2" {
		t.Errorf("list order = %v/%v, want camt060-http-list-1/camt060-http-list-2 (receipt order)", first["msg_id"], second["msg_id"])
	}
	if first["report_sha256"] != digest || len(digest) != 64 {
		t.Errorf("answered report_sha256 = %v, want the fulfill digest %s", first["report_sha256"], digest)
	}
	if _, err := hex.DecodeString(digest); err != nil {
		t.Errorf("digest %q is not hex: %v", digest, err)
	}
	if first["fulfilled_at"] == nil || first["fulfilled_at"] == "" {
		t.Errorf("answered fulfilled_at = %v, want a timestamp", first["fulfilled_at"])
	}
	if length, _ := first["report_length"].(float64); length <= 0 {
		t.Errorf("answered report_length = %v, want > 0", first["report_length"])
	}
	if _, ok := second["report_sha256"]; ok {
		t.Errorf("waiting entry carries report_sha256: %v", second)
	}
	if _, ok := second["report_length"]; ok {
		t.Errorf("waiting entry carries report_length: %v", second)
	}
	// fulfilled_at renders as the zero timestamp, not absent:
	// encoding/json's omitempty does not drop a zero time.Time
	// (the same shape as from_date/to_date on a windowless
	// request), so the waiting entry is recognized by the zero
	// value, not by a missing key.
	if second["fulfilled_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("waiting fulfilled_at = %v, want the zero time 0001-01-01T00:00:00Z", second["fulfilled_at"])
	}
	if strings.Contains(raw, "<Document") || strings.Contains(raw, "AcctRptgReq") {
		t.Errorf("list response leaks report text:\n%s", raw)
	}
}
