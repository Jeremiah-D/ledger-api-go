package main

import (
	"net/http"
	"strings"
	"testing"
)

// TestHTTPCamt060ListRequestsHasWindowTrue is the LG-525
// windowed case over HTTP: ?has_window=true keeps only the
// requests that asked for a reporting period — A, B, C, D on
// the report-window fixture — and drops E, the windowless
// request that asked for no period at all.
func TestHTTPCamt060ListRequestsHasWindowTrue(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?has_window=true")
	if code != http.StatusOK {
		t.Fatalf("GET ?has_window=true: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	want := []string{ids[0], ids[1], ids[2], ids[3]}
	if len(got) != len(want) {
		t.Fatalf("has_window=true = %v, want %v (no windowless E)", got, want)
	}
	for i, id := range want {
		if got[i] != id {
			t.Fatalf("has_window=true = %v, want %v (no windowless E)", got, want)
		}
	}
	if total := listTotal(t, body); total != 4 {
		t.Errorf("has_window=true total = %v, want 4", total)
	}
}

// TestHTTPCamt060ListRequestsHasWindowFalse is the LG-525
// windowless case over HTTP: ?has_window=false keeps only the
// requests that asked for no reporting period — E alone on the
// report-window fixture — the bare requests LG-523's report
// window filter silently excludes.
func TestHTTPCamt060ListRequestsHasWindowFalse(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?has_window=false")
	if code != http.StatusOK {
		t.Fatalf("GET ?has_window=false: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[4] {
		t.Fatalf("has_window=false = %v, want [%s] (only the windowless E)", got, ids[4])
	}
	if total := listTotal(t, body); total != 1 {
		t.Errorf("has_window=false total = %v, want 1", total)
	}
}

// TestHTTPCamt060ListRequestsHasWindowEmpty is the LG-525
// no-filter case over HTTP: a missing or empty ?has_window=
// keeps the full list — all five requests — the same as no
// parameter at all.
func TestHTTPCamt060ListRequestsHasWindowEmpty(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	for _, q := range []string{"", "?has_window="} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests"+q)
		if code != http.StatusOK {
			t.Fatalf("GET %q: status=%d body=%v, want 200", q, code, body)
		}
		got := listMsgIDs(t, body)
		if len(got) != 5 {
			t.Fatalf("GET %q = %v, want all 5 %v", q, got, ids)
		}
	}
}

// TestHTTPCamt060ListRequestsHasWindowInvalid is the LG-525
// error mapping over HTTP: anything but the literal "true" or
// "false" is 400 with the "invalid has_window: must be true or
// false" wording — the ?limit=/?offset= 400 convention — not a
// silent full list. The value is case-sensitive (like ?sort=),
// and "1"/"0" are not booleans here.
func TestHTTPCamt060ListRequestsHasWindowInvalid(t *testing.T) {
	srv, _ := camt060ReportWindowTestServer(t)
	for _, q := range []string{
		"?has_window=yes",
		"?has_window=1",
		"?has_window=0",
		"?has_window=TRUE",
		"?has_window=False",
	} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests"+q)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s: status=%d body=%v, want 400", q, code, body)
			continue
		}
		if errMsg, _ := body["error"].(string); errMsg != "invalid has_window: must be true or false" {
			t.Errorf("GET %s: error = %q, want %q", q, errMsg, "invalid has_window: must be true or false")
		}
	}
}

// TestHTTPCamt060ListRequestsHasWindowWithStatus is the LG-525
// composition over HTTP: ?has_window= composes with ?status=
// (a record must match both). All five fixture requests are
// pending, so true&pending is A–D and false&pending is E alone.
func TestHTTPCamt060ListRequestsHasWindowWithStatus(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?has_window=true&status=pending")
	if code != http.StatusOK {
		t.Fatalf("GET ?has_window=true&status=pending: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	want := []string{ids[0], ids[1], ids[2], ids[3]}
	if len(got) != len(want) {
		t.Fatalf("has_window=true&status=pending = %v, want %v", got, want)
	}
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?has_window=false&status=pending")
	if code != http.StatusOK {
		t.Fatalf("GET ?has_window=false&status=pending: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[4] {
		t.Fatalf("has_window=false&status=pending = %v, want [%s]", got, ids[4])
	}
}

// TestHTTPCamt060ListRequestsHasWindowFalseWithReportWindow is
// the LG-525 mutual-exclusion case over HTTP:
// ?has_window=false and ?report_from=/?report_to= can never
// agree — the report-window filter only ever matches requests
// with a window (LG-523), so the combination is the empty set,
// 200 with an empty array (never null) and total 0, stated
// plainly rather than silently widened to one side or the other.
func TestHTTPCamt060ListRequestsHasWindowFalseWithReportWindow(t *testing.T) {
	srv, _ := camt060ReportWindowTestServer(t)
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?has_window=false&report_from=2026-12-01T00:00:00Z&report_to=2026-12-31T00:00:00Z")
	if code != http.StatusOK {
		t.Fatalf("GET ?has_window=false&report window: status=%d body=%v, want 200", code, body)
	}
	if reqs, _ := body["requests"].([]any); len(reqs) != 0 {
		t.Errorf("has_window=false&report window = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("has_window=false&report window raw body = %s, want an empty requests array, not null", raw)
	}
	if total := listTotal(t, body); total != 0 {
		t.Errorf("has_window=false&report window total = %v, want 0", total)
	}
}
