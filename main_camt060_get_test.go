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

// getCAMT060Request GETs /exports/camt060/requests/{msg_id} and
// returns the status and the decoded body (the bare
// CAMT060ApplyResult, no envelope).
func getCAMT060Request(t *testing.T, url string) (int, map[string]any, string) {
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

// TestHTTPCamt060GetRequestRoundTrip is the LG-514 single view over
// HTTP: apply two requests, fulfill the first, and a GET of each
// MsgId returns that one record — the answered one with its report
// digest, length, and fulfillment time, the waiting one with those
// fields empty — and no report text anywhere in either response.
func TestHTTPCamt060GetRequestRoundTrip(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	fulfillURL := srv.URL + "/exports/camt060/fulfill"
	getURL := srv.URL + "/exports/camt060/requests/"

	doc1 := camt060HTTPDoc("camt060-http-get-1", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc1, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply (1): status=%d body=%v", code, body)
	}
	doc2 := camt060HTTPDoc("camt060-http-get-2", "DE89370400440532013000", "", "")
	if code, body := postCAMT060XML(t, applyURL, doc2, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply (2): status=%d body=%v", code, body)
	}
	code, fulfilled := postCAMT060Fulfill(t, fulfillURL, "camt060-http-get-1", "bank-ops")
	if code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/fulfill: status=%d body=%v", code, fulfilled)
	}
	digest, _ := fulfilled["report_sha256"].(string)

	code, first, raw := getCAMT060Request(t, getURL+"camt060-http-get-1")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests/camt060-http-get-1: status=%d body=%v, want 200", code, first)
	}
	if first["msg_id"] != "camt060-http-get-1" || first["account"] != "alice" {
		t.Errorf("answered = %v/%v, want camt060-http-get-1/alice", first["msg_id"], first["account"])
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
	if strings.Contains(raw, "<Document") || strings.Contains(raw, "AcctRptgReq") {
		t.Errorf("single-get response leaks report text:\n%s", raw)
	}

	code, second, raw := getCAMT060Request(t, getURL+"camt060-http-get-2")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests/camt060-http-get-2: status=%d body=%v, want 200", code, second)
	}
	if second["msg_id"] != "camt060-http-get-2" {
		t.Errorf("waiting msg_id = %v, want camt060-http-get-2", second["msg_id"])
	}
	if _, ok := second["report_sha256"]; ok {
		t.Errorf("waiting entry carries report_sha256: %v", second)
	}
	if _, ok := second["report_length"]; ok {
		t.Errorf("waiting entry carries report_length: %v", second)
	}
	if second["fulfilled_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("waiting fulfilled_at = %v, want the zero time 0001-01-01T00:00:00Z", second["fulfilled_at"])
	}
	if strings.Contains(raw, "<Document") || strings.Contains(raw, "AcctRptgReq") {
		t.Errorf("single-get response leaks report text:\n%s", raw)
	}
}

// TestHTTPCamt060GetRequestUnknown is the LG-514 404: a MsgId never
// applied answers 404 with the unknown-request error (the fulfill
// mapping, ledger.ErrUnknownCAMT060Request).
func TestHTTPCamt060GetRequestUnknown(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	code, body, _ := getCAMT060Request(t, srv.URL+"/exports/camt060/requests/camt060-never-applied")
	if code != http.StatusNotFound {
		t.Fatalf("GET unknown MsgId: status=%d body=%v, want 404", code, body)
	}
	errMsg, _ := body["error"].(string)
	if !strings.Contains(errMsg, "unknown camt.060 request") {
		t.Errorf("error = %q, want it to name the unknown camt.060 request", errMsg)
	}
}

// TestHTTPCamt060GetRequestEmptyMsgID is the LG-514 400: a MsgId
// that is blank after trimming (here a %20 segment, which the mux
// decodes to a space) is rejected, following the {id} handler
// convention.
func TestHTTPCamt060GetRequestEmptyMsgID(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	code, body, _ := getCAMT060Request(t, srv.URL+"/exports/camt060/requests/%20")
	if code != http.StatusBadRequest {
		t.Fatalf("GET blank MsgId: status=%d body=%v, want 400", code, body)
	}
	if _, ok := body["error"]; !ok {
		t.Errorf("body = %v, want an error field", body)
	}
}

// TestHTTPCamt060GetRequestListUnchanged is the LG-514 read-only
// proof: a single GET leaves the list view untouched — same two
// entries, same receipt order — because the single view is a
// read-only lookup over the same registry, not a second write.
func TestHTTPCamt060GetRequestListUnchanged(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	getURL := srv.URL + "/exports/camt060/requests/"
	listURL := srv.URL + "/exports/camt060/requests"

	doc1 := camt060HTTPDoc("camt060-http-get-list-1", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc1, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply (1): status=%d body=%v", code, body)
	}
	time.Sleep(5 * time.Millisecond)
	doc2 := camt060HTTPDoc("camt060-http-get-list-2", "DE89370400440532013000", "", "")
	if code, body := postCAMT060XML(t, applyURL, doc2, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply (2): status=%d body=%v", code, body)
	}
	if code, body, _ := getCAMT060Request(t, getURL+"camt060-http-get-list-2"); code != http.StatusOK {
		t.Fatalf("GET single: status=%d body=%v, want 200", code, body)
	}
	code, body, _ := getCAMT060List(t, listURL)
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests: status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 2 {
		t.Fatalf("requests = %v, want 2 entries after a single GET", body["requests"])
	}
	first, _ := reqs[0].(map[string]any)
	second, _ := reqs[1].(map[string]any)
	if first["msg_id"] != "camt060-http-get-list-1" || second["msg_id"] != "camt060-http-get-list-2" {
		t.Errorf("list order = %v/%v, want camt060-http-get-list-1/camt060-http-get-list-2", first["msg_id"], second["msg_id"])
	}
}
