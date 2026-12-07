package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// camt060ReportWindowTestServer builds a server with five
// registered camt.060 requests whose requested report windows
// differ — the LG-523 fixture, so a report-window query can be
// told apart from a receipt-time query (LG-521) and from the
// unfiltered list. All five are applied within milliseconds of
// each other, so receipt order is the apply order below:
//
//	A: [2026-12-01, 2026-12-02) — the December 1 statement
//	B: [2026-12-03, 2026-12-04) — the December 3 statement
//	C: [2026-12-01, 2026-12-10) — a wide window overlapping both
//	D: [2026-12-05, +inf) — open-ended, only a start
//	E: no window at all — it asked for no reporting period
func camt060ReportWindowTestServer(t *testing.T) (*httptest.Server, [5]string) {
	t.Helper()
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	iban := "DE89370400440532013000"
	ids := [5]string{
		"camt060-http-report-a",
		"camt060-http-report-b",
		"camt060-http-report-c",
		"camt060-http-report-d",
		"camt060-http-report-e",
	}
	docs := [5]string{
		camt060HTTPDoc(ids[0], iban, "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z"),
		camt060HTTPDoc(ids[1], iban, "2026-12-03T00:00:00Z", "2026-12-04T00:00:00Z"),
		camt060HTTPDoc(ids[2], iban, "2026-12-01T00:00:00Z", "2026-12-10T00:00:00Z"),
		camt060HTTPDoc(ids[3], iban, "2026-12-05T00:00:00Z", ""),
		camt060HTTPDoc(ids[4], iban, "", ""),
	}
	for i, doc := range docs {
		if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
			t.Fatalf("POST /exports/camt060/apply (%s): status=%d body=%v", ids[i], code, body)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return srv, ids
}

// TestHTTPCamt060ListRequestsReportWindowOverlap is the LG-523
// overlap case over HTTP: ?report_from=/?report_to= selects the
// requests whose requested reporting period intersects the query
// window — A and the wide C for a December 1 query, not B (it
// starts December 3), not D (it starts December 5), and not E
// (it asked for no period at all).
func TestHTTPCamt060ListRequestsReportWindowOverlap(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_from=2026-12-01T00:00:00Z&report_to=2026-12-02T00:00:00Z")
	if code != http.StatusOK {
		t.Fatalf("GET ?report_from=2026-12-01&report_to=2026-12-02: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[0] || got[1] != ids[2] {
		t.Fatalf("Dec 1 window = %v, want [%s %s] (A and the wide C)", got, ids[0], ids[2])
	}
}

// TestHTTPCamt060ListRequestsReportWindowGap is the LG-523
// non-overlap case over HTTP: a query window in the gap between
// A and B — [2026-12-02, 2026-12-03) — matches only the wide C,
// whose window spans the gap; A ends where the query starts
// (half-open, exclusive) and B starts where it ends.
func TestHTTPCamt060ListRequestsReportWindowGap(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_from=2026-12-02T00:00:00Z&report_to=2026-12-03T00:00:00Z")
	if code != http.StatusOK {
		t.Fatalf("GET ?report_from=2026-12-02&report_to=2026-12-03: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[2] {
		t.Fatalf("gap window = %v, want [%s] (only the wide C)", got, ids[2])
	}
}

// TestHTTPCamt060ListRequestsReportWindowSingleEnd is the LG-523
// one-sided case over HTTP: a lone ?report_from= keeps every
// request whose window reaches past that instant — C (ends
// December 10) and the open-ended D — but not B, which ended
// December 4; a lone ?report_to= keeps every request that starts
// before it — A and C — but not B or D.
func TestHTTPCamt060ListRequestsReportWindowSingleEnd(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_from=2026-12-04T00:00:00Z")
	if code != http.StatusOK {
		t.Fatalf("GET ?report_from=2026-12-04: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[2] || got[1] != ids[3] {
		t.Fatalf("from=2026-12-04 = %v, want [%s %s] (C and open-ended D)", got, ids[2], ids[3])
	}
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_to=2026-12-02T00:00:00Z")
	if code != http.StatusOK {
		t.Fatalf("GET ?report_to=2026-12-02: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[0] || got[1] != ids[2] {
		t.Fatalf("to=2026-12-02 = %v, want [%s %s] (A and C)", got, ids[0], ids[2])
	}
}

// TestHTTPCamt060ListRequestsReportWindowNoWindow is the LG-523
// windowless case over HTTP: a request that asked for no
// reporting period never matches a report-window query, however
// wide — a December-wide query returns A, B, C, D and never E.
func TestHTTPCamt060ListRequestsReportWindowNoWindow(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_from=2026-12-01T00:00:00Z&report_to=2026-12-31T00:00:00Z")
	if code != http.StatusOK {
		t.Fatalf("GET ?report_from=2026-12-01&report_to=2026-12-31: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	want := []string{ids[0], ids[1], ids[2], ids[3]}
	if len(got) != len(want) {
		t.Fatalf("December window = %v, want %v (no E)", got, want)
	}
	for i, id := range want {
		if got[i] != id {
			t.Fatalf("December window = %v, want %v (no E)", got, want)
		}
	}
}

// TestHTTPCamt060ListRequestsReportWindowInvalid is the LG-523
// error mapping over HTTP: a non-RFC 3339 ?report_from= or
// ?report_to= is 400 with the handlePain001Export wording, not
// a silent full list.
func TestHTTPCamt060ListRequestsReportWindowInvalid(t *testing.T) {
	srv, _ := camt060ReportWindowTestServer(t)
	for _, tc := range []struct{ q, want string }{
		{"?report_from=not-a-date", "report_from must be RFC 3339"},
		{"?report_to=not-a-date", "report_to must be RFC 3339"},
		{"?report_from=2026-12-01", "report_from must be RFC 3339"},
		{"?report_to=2026-12-01", "report_to must be RFC 3339"},
	} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests"+tc.q)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s: status=%d body=%v, want 400", tc.q, code, body)
			continue
		}
		if errMsg, _ := body["error"].(string); errMsg != tc.want {
			t.Errorf("GET %s: error = %q, want %q", tc.q, errMsg, tc.want)
		}
	}
}

// TestHTTPCamt060ListRequestsReportWindowFromAfterTo is the
// LG-523 inverted-window case over HTTP: ?report_from= later than
// ?report_to= is 400. An equal report_from and report_to is a
// valid empty window — 200 with an empty array, never null —
// because the query window [x, x) is empty, so even the wide C
// spanning x does not intersect it.
func TestHTTPCamt060ListRequestsReportWindowFromAfterTo(t *testing.T) {
	srv, _ := camt060ReportWindowTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_from=2026-12-02T00:00:00Z&report_to=2026-12-01T00:00:00Z")
	if code != http.StatusBadRequest {
		t.Fatalf("GET ?report_from=2026-12-02&report_to=2026-12-01: status=%d body=%v, want 400", code, body)
	}
	if errMsg, _ := body["error"].(string); errMsg != "report_from must not be after report_to" {
		t.Errorf("inverted window: error = %q, want %q", errMsg, "report_from must not be after report_to")
	}
	// report_from == report_to: a valid empty window — 200 with
	// an empty array, even though C spans the instant.
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_from=2026-12-05T00:00:00Z&report_to=2026-12-05T00:00:00Z")
	if code != http.StatusOK {
		t.Fatalf("GET ?report_from=2026-12-05&report_to=2026-12-05: status=%d body=%v, want 200", code, body)
	}
	if reqs, _ := body["requests"].([]any); len(reqs) != 0 {
		t.Errorf("equal report_from/report_to = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("equal report_from/report_to raw body = %s, want an empty requests array, not null", raw)
	}
}

// TestHTTPCamt060ListRequestsReportWindowWithLimitAndSort is the
// LG-523 composition over HTTP: the report window composes with
// ?limit= (filter first, then truncate) and with ?sort=desc
// (filter first, then reverse) — the window never reorders or
// widens the list.
func TestHTTPCamt060ListRequestsReportWindowWithLimitAndSort(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	// The December-wide window matches A, B, C, D; ?limit=2 is
	// the first two in receipt order.
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_from=2026-12-01T00:00:00Z&report_to=2026-12-31T00:00:00Z&limit=2")
	if code != http.StatusOK {
		t.Fatalf("GET December window&limit=2: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[0] || got[1] != ids[1] {
		t.Fatalf("December window&limit=2 = %v, want [%s %s] (filter first, then truncate)", got, ids[0], ids[1])
	}
	// The same window with ?sort=desc&limit=1 is the newest
	// match — D, the open-ended December 5 request.
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_from=2026-12-01T00:00:00Z&report_to=2026-12-31T00:00:00Z&sort=desc&limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET December window&sort=desc&limit=1: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[3] {
		t.Fatalf("December window&sort=desc&limit=1 = %v, want [%s] (filter first, then reverse)", got, ids[3])
	}
}

// TestHTTPCamt060ListRequestsReportWindowWithReceivedWindow is the
// LG-523 orthogonality case over HTTP: the report window and the
// LG-521 received window are two different time dimensions of the
// same list — a record must match both. All five requests landed
// within seconds of each other, so a received window covering only
// the first receipt keeps only A even though C's report window
// also covers December 1.
func TestHTTPCamt060ListRequestsReportWindowWithReceivedWindow(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	_, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests")
	at := listReceivedAt(t, body)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_from=2026-12-01T00:00:00Z&report_to=2026-12-02T00:00:00Z&from="+at[0]+"&to="+at[1])
	if code != http.StatusOK {
		t.Fatalf("GET report window&received window: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("report window&received window = %v, want [%s] (only A matches both)", got, ids[0])
	}
}
