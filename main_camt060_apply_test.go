package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// camt060TestServer builds a server with alice's IBAN registered,
// so inbound camt.060 requests can resolve to her account.
func camt060TestServer(t *testing.T) *httptest.Server {
	t.Helper()
	l := ledger.New()
	if err := l.SetAccountIBAN("alice", "DE89370400440532013000", "DEUTDEFF"); err != nil {
		t.Fatalf("SetAccountIBAN alice: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv
}

// postCAMT060XML posts a raw camt.060 XML document to
// /exports/camt060/apply with an x-ledger-actor header.
func postCAMT060XML(t *testing.T, url, xmlDoc, actor string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(xmlDoc))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/xml")
	if actor != "" {
		req.Header.Set("x-ledger-actor", actor)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	return resp.StatusCode, body
}

// camt060HTTPDoc renders a camt.060.001.03 Account Reporting
// Request: GrpHdr/MsgId msgID, RptgReq/Id msgID, the IBAN, and the
// reporting window when from/until are given (RFC 3339, "" omits).
func camt060HTTPDoc(msgID, iban, from, until string) string {
	var sb strings.Builder
	sb.WriteString(`<Document xmlns="urn:iso:std:iso:20022:tech:xsd:camt.060.001.03">`)
	sb.WriteString(`<AcctRptgReq><GrpHdr><MsgId>` + msgID + `</MsgId>`)
	sb.WriteString(`<CreDtTm>2026-12-05T10:00:00Z</CreDtTm></GrpHdr>`)
	sb.WriteString(`<RptgReq><Id>` + msgID + `</Id>`)
	sb.WriteString(`<Acct><Id><IBAN>` + iban + `</IBAN></Id></Acct>`)
	if from != "" || until != "" {
		sb.WriteString(`<RptgPrd><FrToDt>`)
		if from != "" {
			sb.WriteString(`<FrDtTm>` + from + `</FrDtTm>`)
		}
		if until != "" {
			sb.WriteString(`<ToDtTm>` + until + `</ToDtTm>`)
		}
		sb.WriteString(`</FrToDt></RptgPrd>`)
	}
	sb.WriteString(`</RptgReq></AcctRptgReq></Document>`)
	return sb.String()
}

// Full flow through HTTP: apply the customer's camt.060 request
// against alice's registered IBAN, replay the same MsgId, and the
// metrics counter moves.
func TestHTTPCamt060Apply(t *testing.T) {
	srv := camt060TestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"

	doc := camt060HTTPDoc("camt060-http-1", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	code, body := postCAMT060XML(t, applyURL, doc, "bank-ops")
	if code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply: status=%d body=%v", code, body)
	}
	if body["account"] != "alice" || body["msg_id"] != "camt060-http-1" {
		t.Errorf("applied = %v/%v, want alice/camt060-http-1", body["account"], body["msg_id"])
	}
	if body["iban"] != "DE89370400440532013000" {
		t.Errorf("iban = %v, want DE89370400440532013000", body["iban"])
	}
	if body["duplicate"] != false {
		t.Errorf("duplicate = %v, want false", body["duplicate"])
	}

	// Replay the same request: a no-op success with Duplicate set.
	code, body = postCAMT060XML(t, applyURL, doc, "bank-ops")
	if code != http.StatusOK {
		t.Fatalf("replay POST /exports/camt060/apply: status=%d body=%v", code, body)
	}
	if body["duplicate"] != true {
		t.Errorf("replay body = %v, want duplicate true", body)
	}

	// Metrics: both applies were counted.
	code, _, metricsBody := getBody(t, srv.URL+"/metrics")
	if code != http.StatusOK {
		t.Fatalf("GET /metrics: status=%d", code)
	}
	if !strings.Contains(metricsBody, "ledger_camt060_applies_total 2") {
		t.Errorf("metrics exposition missing ledger_camt060_applies_total 2:\n%s", metricsBody)
	}
}

// Error mapping: a malformed request is a 400, an IBAN no account
// registered is a 404, and a MsgId reused for a different request
// is a 422.
func TestHTTPCamt060ApplyErrors(t *testing.T) {
	srv := camt060TestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"

	if code, body := postCAMT060XML(t, applyURL, "<Document><broken", "ops"); code != http.StatusBadRequest {
		t.Errorf("malformed XML: status=%d body=%v, want 400", code, body)
	}
	// GB29NWBK60161331926819 is well-formed but unregistered here.
	if code, body := postCAMT060XML(t, applyURL, camt060HTTPDoc("m-1", "GB29NWBK60161331926819", "", ""), "ops"); code != http.StatusNotFound {
		t.Errorf("unknown IBAN: status=%d body=%v, want 404", code, body)
	}
	// A lone ToDtTm cannot be expressed in FrToDt.
	if code, body := postCAMT060XML(t, applyURL, camt060HTTPDoc("m-2", "DE89370400440532013000", "", "2026-12-02T00:00:00Z"), "ops"); code != http.StatusBadRequest {
		t.Errorf("lone until: status=%d body=%v, want 400", code, body)
	}
	// Apply once, then reuse the MsgId for a different window.
	if code, body := postCAMT060XML(t, applyURL, camt060HTTPDoc("m-3", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z"), "ops"); code != http.StatusOK {
		t.Fatalf("apply: status=%d body=%v", code, body)
	}
	if code, body := postCAMT060XML(t, applyURL, camt060HTTPDoc("m-3", "DE89370400440532013000", "2026-12-03T00:00:00Z", "2026-12-04T00:00:00Z"), "ops"); code != http.StatusUnprocessableEntity {
		t.Errorf("MsgId conflict: status=%d body=%v, want 422", code, body)
	}
}

// The inbound half leaves the outbound half alone: after a camt.060
// request, GET /exports/camt060 still renders the same deterministic
// request for the account — registering is not answering.
func TestHTTPCamt060ApplyLeavesExportIntact(t *testing.T) {
	srv := camt060TestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"

	doc := camt060HTTPDoc("camt060-http-2", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply: status=%d body=%v", code, body)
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
}
