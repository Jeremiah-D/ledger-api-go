package main

import (
	"net/http"
	"testing"
)

func TestHTTPListSARsAccountSingleSubject(t *testing.T) {
	ts, _, idA, _ := setupSARStatusQueue(t)
	code, reports, total := listSARsQuery(t, ts, "?account=suspect-a")
	if code != http.StatusOK || total != 1 || len(reports) != 1 {
		t.Fatalf("account: code = %d, total = %v, reports = %d, want 200/1/1", code, total, len(reports))
	}
	rep, _ := reports[0].(map[string]any)
	subject, _ := rep["subject"].(map[string]any)
	if rep["id"] != idA || subject["account"] != "suspect-a" {
		t.Errorf("row = %v, want %s with subject suspect-a", rep, idA)
	}
}

func TestHTTPListSARsAccountStatusIntersection(t *testing.T) {
	ts, _, idA, _ := setupSARStatusQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/sar/"+idA+"/file", ""); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	for query, want := range map[string]float64{
		"?status=filed&account=suspect-a": 1,
		"?status=draft&account=suspect-a": 0,
		"?status=draft&account=suspect-b": 1,
		"?status=filed&account=suspect-b": 0,
	} {
		code, reports, total := listSARsQuery(t, ts, query)
		if code != http.StatusOK || total != want || float64(len(reports)) != want {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/%v/%v",
				query, code, total, len(reports), want, want)
		}
	}
}

func TestHTTPListSARsAccountEmptyIsAll(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	for _, query := range []string{"?account=", "?account=%20%20", "?account=%09"} {
		code, reports, total := listSARsQuery(t, ts, query)
		if code != http.StatusOK || total != 2 || len(reports) != 2 {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/2/2", query, code, total, len(reports))
		}
	}
}

func TestHTTPListSARsAccountUnknown(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	code, reports, total := listSARsQuery(t, ts, "?account=nobody")
	if code != http.StatusOK || total != 0 || len(reports) != 0 {
		t.Errorf("unknown: code = %d, total = %v, reports = %d, want 200/0/0 ([] never null)", code, total, len(reports))
	}
}

func TestHTTPListSARsAccountCaseExact(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	for _, query := range []string{"?account=SUSPECT-A", "?account=Suspect-A", "?account=suspect"} {
		code, reports, total := listSARsQuery(t, ts, query)
		if code != http.StatusOK || total != 0 || len(reports) != 0 {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/0/0 (exact match only)",
				query, code, total, len(reports))
		}
	}
}

func TestHTTPListSARsAccountTotalAndTrim(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	// Surrounding whitespace is trimmed before the exact match, and
	// total counts the filtered rows, not the full table.
	code, reports, total := listSARsQuery(t, ts, "?account=%20suspect-b%20")
	if code != http.StatusOK || total != 1 || len(reports) != 1 {
		t.Errorf("trimmed: code = %d, total = %v, reports = %d, want 200/1/1", code, total, len(reports))
	}
	if _, _, allTotal := listSARsQuery(t, ts, ""); allTotal != 2 {
		t.Errorf("all total = %v, want 2", allTotal)
	}
}

func TestHTTPListSARsAccountBadStatusStill400(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	code, out := getJSON(t, ts.URL+"/compliance/sar?account=suspect-a&status=pending")
	if code != http.StatusBadRequest {
		t.Errorf("code = %d, want 400 (body %v)", code, out)
	}
}

func TestListSARsByAccountLedger(t *testing.T) {
	_, l, idA, _ := setupSARStatusQueue(t)
	got := l.ListSARsByAccount("suspect-a")
	if len(got) != 1 || got[0].ID != idA {
		t.Fatalf("ListSARsByAccount(suspect-a) = %v, want [%s]", got, idA)
	}
	// Deep copy: mutating the returned report must not leak back.
	got[0].ID = "mutated"
	if again := l.ListSARsByAccount("suspect-a"); len(again) != 1 || again[0].ID != idA {
		t.Errorf("after mutation = %v, want [%s] (clone)", again, idA)
	}
	if unknown := l.ListSARsByAccount("nobody"); unknown == nil || len(unknown) != 0 {
		t.Errorf("unknown = %v, want empty non-nil", unknown)
	}
}
