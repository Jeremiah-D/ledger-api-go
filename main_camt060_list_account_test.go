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

// camt060AccountTestServer builds a server with two accounts
// registered — alice's DE IBAN and bob's GB IBAN — and three
// registered camt.060 requests: the first two against alice's
// IBAN, the third against bob's. It returns the server plus the
// three MsgIds in receipt order, and the two IBANs.
func camt060AccountTestServer(t *testing.T) (*httptest.Server, [3]string, string, string) {
	t.Helper()
	l := ledger.New()
	aliceIBAN := "DE89370400440532013000"
	bobIBAN := "GB29NWBK60161331926819"
	if err := l.SetAccountIBAN("alice", aliceIBAN, "DEUTDEFF"); err != nil {
		t.Fatalf("SetAccountIBAN alice: %v", err)
	}
	if err := l.SetAccountIBAN("bob", bobIBAN, "NWBKGB2L"); err != nil {
		t.Fatalf("SetAccountIBAN bob: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	applyURL := srv.URL + "/exports/camt060/apply"
	ids := [3]string{"camt060-http-acct-1", "camt060-http-acct-2", "camt060-http-acct-3"}
	ibans := [3]string{aliceIBAN, aliceIBAN, bobIBAN}
	for i, id := range ids {
		doc := camt060HTTPDoc(id, ibans[i], "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
		if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
			t.Fatalf("POST /exports/camt060/apply (%s): status=%d body=%v", id, code, body)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return srv, ids, aliceIBAN, bobIBAN
}

// TestHTTPCamt060ListRequestsAccount is the LG-519 round trip
// over HTTP: ?account=<alice's IBAN> returns only the two
// requests against that IBAN, in receipt order — bob's request
// is not in the list.
func TestHTTPCamt060ListRequestsAccount(t *testing.T) {
	srv, ids, aliceIBAN, _ := camt060AccountTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?account="+url.QueryEscape(aliceIBAN))
	if code != http.StatusOK {
		t.Fatalf("GET ?account=%s: status=%d body=%v, want 200", aliceIBAN, code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[0] || got[1] != ids[1] {
		t.Fatalf("account=%s = %v, want [%s %s] (alice's requests only)", aliceIBAN, got, ids[0], ids[1])
	}
}

// TestHTTPCamt060ListRequestsAccountNormalized is the LG-519
// normalization case over HTTP: the ?account= value is
// normalized the same way the registry normalizes it
// (ledger.normalizeIBAN: spaces stripped, uppercased), so a
// lowercase, space-grouped IBAN still hits alice's requests.
func TestHTTPCamt060ListRequestsAccountNormalized(t *testing.T) {
	srv, ids, _, _ := camt060AccountTestServer(t)
	for _, q := range []string{"de89370400440532013000", "de89 3704 0044 0532 0130 00", "DE89 3704 0044 0532 0130 00"} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?account="+url.QueryEscape(q))
		if code != http.StatusOK {
			t.Fatalf("GET ?account=%q: status=%d body=%v, want 200", q, code, body)
		}
		got := listMsgIDs(t, body)
		if len(got) != 2 || got[0] != ids[0] || got[1] != ids[1] {
			t.Errorf("account=%q = %v, want [%s %s] (normalized hit)", q, got, ids[0], ids[1])
		}
	}
}

// TestHTTPCamt060ListRequestsAccountUnknown is the LG-519
// empty-result case over HTTP: an IBAN no account registered —
// a well-formed IBAN nobody asked about — answers 200 with an
// empty "requests" array, never null and never 400: a filter
// value is not an enum (LG-516's 400 is only for illegal enum
// values).
func TestHTTPCamt060ListRequestsAccountUnknown(t *testing.T) {
	srv, _, _, _ := camt060AccountTestServer(t)
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?account="+url.QueryEscape("FR7630006000011234567890189"))
	if code != http.StatusOK {
		t.Fatalf("GET ?account=<unknown>: status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 0 {
		t.Errorf("requests = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("raw body = %s, want an empty requests array, not null", raw)
	}
}

// TestHTTPCamt060ListRequestsAccountAndStatus is the LG-519
// composition case over HTTP: with both ?account= and ?status=
// a record must match BOTH filters to be selected — alice's
// fulfilled request only, and bob's IBAN with ?status=fulfilled
// is empty even though alice has a fulfilled one.
func TestHTTPCamt060ListRequestsAccountAndStatus(t *testing.T) {
	srv, ids, aliceIBAN, bobIBAN := camt060AccountTestServer(t)
	if code, body := postCAMT060Fulfill(t, srv.URL+"/exports/camt060/fulfill", ids[0], "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/fulfill (%s): status=%d body=%v", ids[0], code, body)
	}
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?account="+url.QueryEscape(aliceIBAN)+"&status=fulfilled")
	if code != http.StatusOK {
		t.Fatalf("GET ?account=<alice>&status=fulfilled: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("alice&fulfilled = %v, want [%s]", got, ids[0])
	}
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?account="+url.QueryEscape(aliceIBAN)+"&status=pending")
	if code != http.StatusOK {
		t.Fatalf("GET ?account=<alice>&status=pending: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[1] {
		t.Fatalf("alice&pending = %v, want [%s]", got, ids[1])
	}
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?account="+url.QueryEscape(bobIBAN)+"&status=fulfilled")
	if code != http.StatusOK {
		t.Fatalf("GET ?account=<bob>&status=fulfilled: status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 0 {
		t.Errorf("bob&fulfilled requests = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("bob&fulfilled raw body = %s, want an empty requests array, not null", raw)
	}
}

// TestHTTPCamt060ListRequestsAccountEmpty is the LG-519
// compatibility case over HTTP: an empty ?account= means no
// filtering — the full list, all three requests, in receipt
// order, the LG-516 ?status= convention.
func TestHTTPCamt060ListRequestsAccountEmpty(t *testing.T) {
	srv, ids, _, _ := camt060AccountTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?account=")
	if code != http.StatusOK {
		t.Fatalf("GET ?account=: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 3 || got[0] != ids[0] || got[1] != ids[1] || got[2] != ids[2] {
		t.Errorf("account= (empty) = %v, want %v (full list)", got, ids)
	}
}

// TestHTTPCamt060ListRequestsAccountAndLimit is the LG-519 /
// LG-518 composition case over HTTP: the ?account= filter runs
// first and ?limit= truncates the filtered list —
// ?account=<alice>&limit=1 is alice's first request, not the
// first request overall (which is also alice's, so the second
// leg matters: bob's list with limit=1 is bob's only request).
func TestHTTPCamt060ListRequestsAccountAndLimit(t *testing.T) {
	srv, ids, aliceIBAN, bobIBAN := camt060AccountTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?account="+url.QueryEscape(aliceIBAN)+"&limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET ?account=<alice>&limit=1: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("alice&limit=1 = %v, want [%s] (first of the filtered list)", got, ids[0])
	}
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?account="+url.QueryEscape(bobIBAN)+"&limit=99")
	if code != http.StatusOK {
		t.Fatalf("GET ?account=<bob>&limit=99: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[2] {
		t.Fatalf("bob&limit=99 = %v, want [%s] (limit larger than the filtered set)", got, ids[2])
	}
}
