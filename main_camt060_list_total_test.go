package main

import (
	"net/http"
	"strings"
	"testing"
)

// listTotal extracts the "total" field of a camt.060 list
// response — the LG-524 matched count, after every filter and
// before ?limit=/?offset=.
func listTotal(t *testing.T, body map[string]any) float64 {
	t.Helper()
	total, ok := body["total"].(float64)
	if !ok {
		t.Fatalf("total = %v, want a number", body["total"])
	}
	return total
}

// TestHTTPCamt060ListRequestsTotalNoFilter is the LG-524 base
// case over HTTP: with no filter, total is the size of the whole
// registry — five requests on the report-window fixture, all five
// returned.
func TestHTTPCamt060ListRequestsTotalNoFilter(t *testing.T) {
	srv, _ := camt060ReportWindowTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests: status=%d body=%v, want 200", code, body)
	}
	if total := listTotal(t, body); total != 5 {
		t.Errorf("total = %v, want 5 (the whole registry, no filter)", total)
	}
	if reqs, _ := body["requests"].([]any); len(reqs) != 5 {
		t.Errorf("requests = %d entries, want 5", len(reqs))
	}
}

// TestHTTPCamt060ListRequestsTotalWithFilters is the LG-524
// filter case over HTTP: total counts the filtered queue, not
// the registry — ?status=pending on the status fixture is 1 of
// 3, and a December 1 report window on the report-window fixture
// is 2 of 5 (A and the wide C).
func TestHTTPCamt060ListRequestsTotalWithFilters(t *testing.T) {
	srv, _ := camt060StatusTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?status=pending")
	if code != http.StatusOK {
		t.Fatalf("GET ?status=pending: status=%d body=%v, want 200", code, body)
	}
	if total := listTotal(t, body); total != 1 {
		t.Errorf("?status=pending total = %v, want 1", total)
	}
	if reqs, _ := body["requests"].([]any); len(reqs) != 1 {
		t.Errorf("?status=pending requests = %d entries, want 1", len(reqs))
	}

	srv, _ = camt060ReportWindowTestServer(t)
	code, body, _ = getCAMT060List(t, srv.URL+"/exports/camt060/requests?report_from=2026-12-01T00:00:00Z&report_to=2026-12-02T00:00:00Z")
	if code != http.StatusOK {
		t.Fatalf("GET ?report_from=2026-12-01&report_to=2026-12-02: status=%d body=%v, want 200", code, body)
	}
	if total := listTotal(t, body); total != 2 {
		t.Errorf("report-window total = %v, want 2 (A and the wide C)", total)
	}
	if reqs, _ := body["requests"].([]any); len(reqs) != 2 {
		t.Errorf("report-window requests = %d entries, want 2", len(reqs))
	}
}

// TestHTTPCamt060ListRequestsTotalIgnoresPagination is the
// LG-524 pagination case over HTTP: total is counted before
// ?limit=/?offset=, so a capped page, a skipped page, and an
// offset past the end all still report the full filtered count
// of 5 while returning fewer rows (or none).
func TestHTTPCamt060ListRequestsTotalIgnoresPagination(t *testing.T) {
	srv, _ := camt060ReportWindowTestServer(t)
	for _, tc := range []struct {
		q    string
		rows int
	}{
		{"?limit=2", 2},
		{"?offset=4", 1},
		{"?limit=2&offset=3", 2},
		{"?offset=5", 0},
		{"?offset=99", 0},
	} {
		code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests"+tc.q)
		if code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%v, want 200", tc.q, code, body)
			continue
		}
		if total := listTotal(t, body); total != 5 {
			t.Errorf("GET %s: total = %v, want 5 (pagination must not shrink it)", tc.q, total)
		}
		if reqs, _ := body["requests"].([]any); len(reqs) != tc.rows {
			t.Errorf("GET %s: requests = %d entries, want %d", tc.q, len(reqs), tc.rows)
		}
	}
}

// TestHTTPCamt060ListRequestsTotalWithSortDesc is the LG-524
// sort case over HTTP: ?sort=desc reverses the page but total
// is the same filtered count — 5, with the newest request first.
func TestHTTPCamt060ListRequestsTotalWithSortDesc(t *testing.T) {
	srv, ids := camt060ReportWindowTestServer(t)
	code, body, _ := getCAMT060List(t, srv.URL+"/exports/camt060/requests?sort=desc")
	if code != http.StatusOK {
		t.Fatalf("GET ?sort=desc: status=%d body=%v, want 200", code, body)
	}
	if total := listTotal(t, body); total != 5 {
		t.Errorf("?sort=desc total = %v, want 5", total)
	}
	got := listMsgIDs(t, body)
	if len(got) != 5 || got[0] != ids[4] || got[4] != ids[0] {
		t.Errorf("?sort=desc order = %v, want newest first (%s … %s)", got, ids[4], ids[0])
	}
}

// TestHTTPCamt060ListRequestsTotalEmpty is the LG-524 empty case
// over HTTP: an empty registry answers total=0 with requests
// still an empty array, never null.
func TestHTTPCamt060ListRequestsTotalEmpty(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	code, body, raw := getCAMT060List(t, srv.URL+"/exports/camt060/requests")
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests: status=%d body=%v, want 200", code, body)
	}
	if total := listTotal(t, body); total != 0 {
		t.Errorf("empty total = %v, want 0", total)
	}
	if reqs, ok := body["requests"].([]any); !ok || len(reqs) != 0 {
		t.Errorf("empty requests = %v, want an empty array", body["requests"])
	}
	if !strings.Contains(raw, `"requests":[]`) {
		t.Errorf("empty raw body = %s, want an empty requests array, not null", raw)
	}
	if !strings.Contains(raw, `"total":0`) {
		t.Errorf("empty raw body = %s, want \"total\":0", raw)
	}
}
