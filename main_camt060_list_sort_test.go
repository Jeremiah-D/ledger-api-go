package main

import (
	"net/http"
	"strings"
	"testing"
)

// TestHTTPCamt060ListRequestsSortDesc is the LG-522 row order over
// HTTP: ?sort=desc returns the registry newest first — the exact
// reversal of receipt order — so an operator sees the latest
// request without pulling the whole table to its tail.
func TestHTTPCamt060ListRequestsSortDesc(t *testing.T) {
	srv, ids := camt060LimitTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?sort=desc")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests?sort=desc: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	want := []string{ids[3], ids[2], ids[1], ids[0]}
	if len(got) != 4 {
		t.Fatalf("sort=desc = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sort=desc = %v, want %v (newest first)", got, want)
		}
	}
}

// TestHTTPCamt060ListRequestsSortAscDefault is the LG-522
// compatibility case over HTTP: no ?sort=, ?sort=asc, and an empty
// ?sort= all keep the existing receipt order — the default is
// unchanged, only an explicit desc reorders.
func TestHTTPCamt060ListRequestsSortAscDefault(t *testing.T) {
	srv, ids := camt060LimitTestServer(t)
	for _, q := range []string{"", "?sort=asc", "?sort="} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests"+q)
		if code != http.StatusOK {
			t.Fatalf("GET /exports/camt060/requests%s: status=%d body=%v, want 200", q, code, body)
		}
		got := listMsgIDs(t, body)
		if len(got) != 4 || got[0] != ids[0] || got[1] != ids[1] || got[2] != ids[2] || got[3] != ids[3] {
			t.Errorf("receipt order%s = %v, want %v", q, got, ids)
		}
	}
}

// TestHTTPCamt060ListRequestsSortInvalid is the LG-522 error
// mapping over HTTP: anything but asc or desc is 400 with the
// limit/offset wording shape — "ASC" is unknown too, the value is
// case-sensitive, never silently treated as asc.
func TestHTTPCamt060ListRequestsSortInvalid(t *testing.T) {
	srv, _ := camt060LimitTestServer(t)
	for _, bad := range []string{"newest", "ASC", "DESC", "descending", "1"} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?sort="+bad)
		if code != http.StatusBadRequest {
			t.Errorf("GET ?sort=%s: status=%d body=%v, want 400", bad, code, body)
			continue
		}
		if errMsg, _ := body["error"].(string); errMsg != "invalid sort: must be asc or desc" {
			t.Errorf("GET ?sort=%s: error = %q, want %q", bad, errMsg, "invalid sort: must be asc or desc")
		}
	}
}

// TestHTTPCamt060ListRequestsSortDescAndLimit is the LG-522
// ordering rule over HTTP: the sort runs before pagination, so
// ?sort=desc&limit=1 is the newest request overall — not the
// oldest one the no-sort limit would return.
func TestHTTPCamt060ListRequestsSortDescAndLimit(t *testing.T) {
	srv, ids := camt060LimitTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?sort=desc&limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET ?sort=desc&limit=1: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[3] {
		t.Fatalf("desc&limit=1 = %v, want [%s] (newest, not oldest)", got, ids[3])
	}
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?sort=desc&limit=2")
	if code != http.StatusOK {
		t.Fatalf("GET ?sort=desc&limit=2: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[3] || got[1] != ids[2] {
		t.Fatalf("desc&limit=2 = %v, want [%s %s] (newest two)", got, ids[3], ids[2])
	}
}

// TestHTTPCamt060ListRequestsSortDescAndOffset is the LG-522
// ordering rule over HTTP: the sort runs before the offset too, so
// ?sort=desc&offset=1&limit=2 skips the newest row and takes the
// next two — the second page of the newest-first view.
func TestHTTPCamt060ListRequestsSortDescAndOffset(t *testing.T) {
	srv, ids := camt060LimitTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?sort=desc&offset=1&limit=2")
	if code != http.StatusOK {
		t.Fatalf("GET ?sort=desc&offset=1&limit=2: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[2] || got[1] != ids[1] {
		t.Fatalf("desc&offset=1&limit=2 = %v, want [%s %s]", got, ids[2], ids[1])
	}
}

// TestHTTPCamt060ListRequestsSortDescAndStatus is the LG-522
// ordering rule over HTTP: with both ?status= and ?sort=desc the
// filter runs first and the reversal applies to the filtered list
// — ?status=pending&sort=desc&limit=1 is the newest pending
// request, not the newest request overall (which is pending here
// too, so the fulfilled side pins the order as well).
func TestHTTPCamt060ListRequestsSortDescAndStatus(t *testing.T) {
	srv, ids := camt060LimitTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=pending&sort=desc&limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET ?status=pending&sort=desc&limit=1: status=%d body=%v, want 200", code, body)
	}
	got := listMsgIDs(t, body)
	if len(got) != 1 || got[0] != ids[3] {
		t.Fatalf("pending&desc&limit=1 = %v, want [%s] (newest pending)", got, ids[3])
	}
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=fulfilled&sort=desc")
	if code != http.StatusOK {
		t.Fatalf("GET ?status=fulfilled&sort=desc: status=%d body=%v, want 200", code, body)
	}
	got = listMsgIDs(t, body)
	if len(got) != 2 || got[0] != ids[1] || got[1] != ids[0] {
		t.Fatalf("fulfilled&desc = %v, want [%s %s] (newest fulfilled first)", got, ids[1], ids[0])
	}
}

// TestHTTPCamt060ListRequestsSortEmpty is the LG-522 empty
// registry case over HTTP: ?sort=desc on an empty registry is
// still 200 with an empty "requests" array — never null, the
// list's LG-513 shape convention.
func TestHTTPCamt060ListRequestsSortEmpty(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests?sort=desc")
	if code != http.StatusOK {
		t.Fatalf("GET ?sort=desc (empty registry): status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 0 {
		t.Errorf("requests = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("raw body = %s, want an empty requests array, not null", raw)
	}
}
