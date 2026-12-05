package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// camt060FulfillTestServer builds a server with alice's IBAN
// registered and one journal row inside the 2026-12-01 window, so a
// fulfill can answer with a non-empty report. It returns the server
// and the ledger behind it.
func camt060FulfillTestServer(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	if err := l.SetAccountIBAN("alice", "DE89370400440532013000", "DEUTDEFF"); err != nil {
		t.Fatalf("SetAccountIBAN alice: %v", err)
	}
	if _, _, err := l.Post(ledger.JournalEntry{
		ID:            "ful-http-1",
		DebitAccount:  "alice",
		CreditAccount: "equity",
		AmountCents:   5000,
		Currency:      "USD",
		CreatedAt:     time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("Post ful-http-1: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv, l
}

// postCAMT060Fulfill posts {"msg_id": ...} to
// /exports/camt060/fulfill with an x-ledger-actor header.
func postCAMT060Fulfill(t *testing.T, url, msgID, actor string) (int, map[string]any) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"msg_id": msgID})
	if err != nil {
		t.Fatalf("marshal fulfill body: %v", err)
	}
	return postCAMT060FulfillRaw(t, url, body, actor)
}

// postCAMT060FulfillRaw posts a raw body to
// /exports/camt060/fulfill, for malformed-body cases.
func postCAMT060FulfillRaw(t *testing.T, url string, body []byte, actor string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if actor != "" {
		req.Header.Set("x-ledger-actor", actor)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	return resp.StatusCode, decoded
}

// Full flow through HTTP: apply the customer's camt.060 request
// against alice's registered IBAN, fulfill it, replay the fulfill,
// and the metrics counter moves.
func TestHTTPCamt060Fulfill(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	fulfillURL := srv.URL + "/exports/camt060/fulfill"

	doc := camt060HTTPDoc("camt060-http-ful-1", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply: status=%d body=%v", code, body)
	}
	code, body := postCAMT060Fulfill(t, fulfillURL, "camt060-http-ful-1", "bank-ops")
	if code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/fulfill: status=%d body=%v", code, body)
	}
	if body["account"] != "alice" || body["msg_id"] != "camt060-http-ful-1" {
		t.Errorf("fulfilled = %v/%v, want alice/camt060-http-ful-1", body["account"], body["msg_id"])
	}
	if body["duplicate"] != false {
		t.Errorf("duplicate = %v, want false", body["duplicate"])
	}
	digest, _ := body["report_sha256"].(string)
	if len(digest) != 64 {
		t.Errorf("report_sha256 = %q, want a 64-char hex digest", digest)
	}
	length, _ := body["report_length"].(float64)
	if length <= 0 {
		t.Errorf("report_length = %v, want > 0", body["report_length"])
	}
	if body["fulfilled_at"] == nil || body["fulfilled_at"] == "" {
		t.Errorf("fulfilled_at = %v, want a timestamp", body["fulfilled_at"])
	}
	if _, ok := body["report"]; ok {
		t.Error("fulfill response must not carry the report bytes (digest only)")
	}

	// Replay the same MsgId: the stored credential comes back,
	// Duplicate set, same digest, nothing regenerated.
	code, replay := postCAMT060Fulfill(t, fulfillURL, "camt060-http-ful-1", "bank-ops")
	if code != http.StatusOK {
		t.Fatalf("replay POST /exports/camt060/fulfill: status=%d body=%v", code, replay)
	}
	if replay["duplicate"] != true {
		t.Errorf("replay body = %v, want duplicate true", replay)
	}
	if replay["report_sha256"] != digest {
		t.Errorf("replay digest = %v, want %s", replay["report_sha256"], digest)
	}

	// Metrics: both fulfills were counted.
	code, _, metricsBody := getBody(t, srv.URL+"/metrics")
	if code != http.StatusOK {
		t.Fatalf("GET /metrics: status=%d", code)
	}
	if !strings.Contains(metricsBody, "ledger_camt060_fulfills_total 2") {
		t.Errorf("metrics exposition missing ledger_camt060_fulfills_total 2:\n%s", metricsBody)
	}
}

// Error mapping: a malformed body or a missing MsgId is a 400, and
// a MsgId never applied is a 404.
func TestHTTPCamt060FulfillErrors(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	fulfillURL := srv.URL + "/exports/camt060/fulfill"

	if code, body := postCAMT060FulfillRaw(t, fulfillURL, []byte("{not json"), "ops"); code != http.StatusBadRequest {
		t.Errorf("malformed JSON: status=%d body=%v, want 400", code, body)
	}
	if code, body := postCAMT060FulfillRaw(t, fulfillURL, []byte(`{}`), "ops"); code != http.StatusBadRequest {
		t.Errorf("missing msg_id: status=%d body=%v, want 400", code, body)
	}
	if code, body := postCAMT060FulfillRaw(t, fulfillURL, []byte(`{"msg_id":""}`), "ops"); code != http.StatusBadRequest {
		t.Errorf("empty msg_id: status=%d body=%v, want 400", code, body)
	}
	if code, body := postCAMT060FulfillRaw(t, fulfillURL, []byte(`{"msg_id":"x","zzz":1}`), "ops"); code != http.StatusBadRequest {
		t.Errorf("unknown field: status=%d body=%v, want 400", code, body)
	}
	if code, body := postCAMT060Fulfill(t, fulfillURL, "no-such-msg", "ops"); code != http.StatusNotFound {
		t.Errorf("unknown MsgId: status=%d body=%v, want 404", code, body)
	}
}

// The fulfill half leaves the export half alone: after a camt.060
// request is answered, GET /exports/camt060 still renders the same
// deterministic request and GET /exports/camt052 still renders the
// window — answering is not a second export pipe.
func TestHTTPCamt060FulfillLeavesExportIntact(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	fulfillURL := srv.URL + "/exports/camt060/fulfill"

	doc := camt060HTTPDoc("camt060-http-ful-2", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply: status=%d body=%v", code, body)
	}
	if code, body := postCAMT060Fulfill(t, fulfillURL, "camt060-http-ful-2", "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/fulfill: status=%d body=%v", code, body)
	}
	code, xmlBody := getXMLBody(t, srv.URL+"/exports/camt060?account=alice")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060: status=%d, want 200", code)
	}
	for _, want := range []string{"AcctRptgReq", "DE89370400440532013000", "camt060-alice-0-0"} {
		if !strings.Contains(xmlBody, want) {
			t.Errorf("export missing %q:\n%s", want, xmlBody)
		}
	}
	code, xmlBody = getXMLBody(t, srv.URL+"/exports/camt052?account=alice&rpt_id=R&since=2026-12-01T00:00:00Z&until=2026-12-02T00:00:00Z")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt052: status=%d, want 200", code)
	}
	if !strings.Contains(xmlBody, "<Ntry>") {
		t.Errorf("camt052 export lost its entries after fulfill:\n%s", xmlBody)
	}
}
