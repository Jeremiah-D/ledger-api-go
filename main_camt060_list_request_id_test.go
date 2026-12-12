package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// camt060HTTPDocWithRequestID renders a camt.060.001.03 document
// whose RptgReq/Id (requestID) differs from its GrpHdr/MsgId
// (msgID) — the inbound shape LG-510 records rather than assumes.
func camt060HTTPDocWithRequestID(msgID, requestID, iban string) string {
	var sb strings.Builder
	sb.WriteString(`<Document xmlns="urn:iso:std:iso:20022:tech:xsd:camt.060.001.03">`)
	sb.WriteString(`<AcctRptgReq><GrpHdr><MsgId>` + msgID + `</MsgId>`)
	sb.WriteString(`<CreDtTm>2026-12-05T10:00:00Z</CreDtTm></GrpHdr>`)
	sb.WriteString(`<RptgReq><Id>` + requestID + `</Id>`)
	sb.WriteString(`<Acct><Id><IBAN>` + iban + `</IBAN></Id></Acct>`)
	sb.WriteString(`</RptgReq></AcctRptgReq></Document>`)
	return sb.String()
}

// camt060RequestIDTestServer builds a server with alice's IBAN
// registered and four camt.060 requests whose RptgReq/Id values
// differ from their MsgIds: the first two share one RequestID
// (no uniqueness constraint on it), the other two carry their
// own. Returns the server plus the four MsgIds in receipt order.
func camt060RequestIDTestServer(t *testing.T) (*httptest.Server, [4]string) {
	t.Helper()
	l := ledger.New()
	iban := "DE89370400440532013000"
	if err := l.SetAccountIBAN("alice", iban, "DEUTDEFF"); err != nil {
		t.Fatalf("SetAccountIBAN alice: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	applyURL := srv.URL + "/exports/camt060/apply"
	ids := [4]string{
		"camt060-http-rid-1",
		"camt060-http-rid-2",
		"camt060-http-rid-3",
		"camt060-http-rid-4",
	}
	requestIDs := [4]string{
		"customer-req-A",
		"customer-req-A",
		"customer-req-B",
		"customer-req-C",
	}
	for i, id := range ids {
		doc := camt060HTTPDocWithRequestID(id, requestIDs[i], iban)
		if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
			t.Fatalf("POST /exports/camt060/apply (%s): status=%d body=%v", id, code, body)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return srv, ids
}

// TestHTTPCamt060ListRequestsRequestID is the LG-527 round trip
// over HTTP: ?request_id= names the customer's own RptgReq/Id,
// which differs from every MsgId here, and both requests sharing
// that RequestID come back in receipt order — the registry is
// keyed by MsgId and puts no uniqueness constraint on
// RequestID, so this is a list filter, not a single get.
func TestHTTPCamt060ListRequestsRequestID(t *testing.T) {
	srv, ids := camt060RequestIDTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?request_id=customer-req-A")
	if code != http.StatusOK {
		t.Fatalf("GET ?request_id=customer-req-A: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[0] || got[1] != ids[1] {
		t.Fatalf("request_id=customer-req-A = %v, want [%s %s] (both sharing it)", got, ids[0], ids[1])
	}
	if total := listTotal(t, body); total != 2 {
		t.Errorf("request_id=customer-req-A total = %v, want 2", total)
	}
}

// TestHTTPCamt060ListRequestsRequestIDUnknown is the LG-527
// unknown-value case: a RequestID no request carried answers
// 200 with an empty requests array (never null) and total 0 —
// a filter value is not an enum (the LG-519 convention).
func TestHTTPCamt060ListRequestsRequestIDUnknown(t *testing.T) {
	srv, _ := camt060RequestIDTestServer(t)
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?request_id=customer-req-Z")
	if code != http.StatusOK {
		t.Fatalf("GET ?request_id=customer-req-Z: status=%d body=%v, want 200", code, body)
	}
	if reqs, _ := body["requests"].([]any); len(reqs) != 0 {
		t.Errorf("request_id=customer-req-Z = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("request_id=customer-req-Z raw body = %s, want an empty requests array, not null", raw)
	}
	if total := listTotal(t, body); total != 0 {
		t.Errorf("request_id=customer-req-Z total = %v, want 0", total)
	}
}

// TestHTTPCamt060ListRequestsRequestIDEmpty is the LG-527
// no-filter case: a missing, empty, or whitespace-only
// ?request_id= keeps the full list — all four requests.
func TestHTTPCamt060ListRequestsRequestIDEmpty(t *testing.T) {
	srv, ids := camt060RequestIDTestServer(t)
	for _, q := range []string{"", "?request_id=", "?request_id=" + url.QueryEscape("   ")} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests"+q)
		if code != http.StatusOK {
			t.Fatalf("GET %q: status=%d body=%v, want 200", q, code, body)
		}
		got := listMsgIDs(t, body)
		if len(got) != 4 {
			t.Fatalf("GET %q = %v, want all 4 %v", q, got, ids)
		}
	}
}

// TestHTTPCamt060ListRequestsRequestIDCaseSensitive is the
// LG-527 exactness case: the comparison is case-sensitive (the
// GetCAMT060Request MsgId convention), so an uppercased
// RequestID does not hit, and no prefix of one does either.
func TestHTTPCamt060ListRequestsRequestIDCaseSensitive(t *testing.T) {
	srv, _ := camt060RequestIDTestServer(t)
	for _, q := range []string{"CUSTOMER-REQ-A", "customer-req", "customer-req-AA"} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?request_id="+url.QueryEscape(q))
		if code != http.StatusOK {
			t.Fatalf("GET ?request_id=%s: status=%d body=%v, want 200", q, code, body)
		}
		if got := listMsgIDs(t, body); len(got) != 0 {
			t.Errorf("request_id=%s = %v, want no hits (exact, case-sensitive)", q, got)
		}
	}
}

// TestHTTPCamt060ListRequestsRequestIDTrimmed is the LG-527
// trimming case: surrounding whitespace in the query value is
// trimmed before comparison, matching how the parser stored
// the RequestID (TrimSpace at parse time).
func TestHTTPCamt060ListRequestsRequestIDTrimmed(t *testing.T) {
	srv, ids := camt060RequestIDTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?request_id="+url.QueryEscape("  customer-req-B  "))
	if code != http.StatusOK {
		t.Fatalf("GET ?request_id= padded: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[2] {
		t.Fatalf("request_id='  customer-req-B  ' = %v, want [%s]", got, ids[2])
	}
}

// TestHTTPCamt060ListRequestsRequestIDComposes is the LG-527
// composition case: ?request_id= intersects with ?status= (a
// record must match both) and runs before ?limit=, with total
// counting the filtered set, not the page (LG-524).
func TestHTTPCamt060ListRequestsRequestIDComposes(t *testing.T) {
	srv, ids := camt060RequestIDTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?request_id=customer-req-A&status=pending&limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET ?request_id&status&limit: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("request_id=A&status=pending&limit=1 = %v, want [%s]", got, ids[0])
	}
	if total := listTotal(t, body); total != 2 {
		t.Errorf("request_id=A&status=pending&limit=1 total = %v, want 2 (filtered, not page)", total)
	}
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?request_id=customer-req-A&status=fulfilled")
	if code != http.StatusOK {
		t.Fatalf("GET ?request_id&status=fulfilled: status=%d body=%v, want 200", code, body)
	}
	if got := listMsgIDs(t, body); len(got) != 0 {
		t.Errorf("request_id=A&status=fulfilled = %v, want no hits (all pending)", got)
	}
	if total := listTotal(t, body); total != 0 {
		t.Errorf("request_id=A&status=fulfilled total = %v, want 0", total)
	}
}
