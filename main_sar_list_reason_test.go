package main

import (
	"errors"
	"net/http"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// Both seeded reports carry STRUCTURING (3x800k cluster under the
// 1M threshold) and LARGE_TX_FLOW (2.4M day outflow over it), so a
// single report must appear under each of its codes and under no
// other.
func TestHTTPListSARsReasonSingleCode(t *testing.T) {
	ts, _, idA, idB := setupSARStatusQueue(t)
	code, reports, total := listSARsQuery(t, ts, "?reason=STRUCTURING")
	if code != http.StatusOK || total != 2 || len(reports) != 2 {
		t.Fatalf("reason: code = %d, total = %v, reports = %d, want 200/2/2", code, total, len(reports))
	}
	for i, wantID := range []string{idA, idB} {
		rep, _ := reports[i].(map[string]any)
		codes, _ := rep["reason_codes"].([]any)
		found := false
		for _, c := range codes {
			if c == "STRUCTURING" {
				found = true
			}
		}
		if rep["id"] != wantID || !found {
			t.Errorf("row %d = %v, want %s carrying STRUCTURING", i, rep, wantID)
		}
	}
}

func TestHTTPListSARsReasonMultiCodeCrossHit(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	// The same multi-code reports hit their second code too, and a
	// valid code neither carries is [] with total 0, never 400.
	for query, want := range map[string]float64{
		"?reason=LARGE_TX_FLOW":    2,
		"?reason=DENYLIST_MATCH":   0,
		"?reason=RAPID_MOVEMENT":   0,
		"?reason=VELOCITY_ANOMALY": 0,
	} {
		code, reports, total := listSARsQuery(t, ts, query)
		if code != http.StatusOK || total != want || float64(len(reports)) != want {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/%v/%v",
				query, code, total, len(reports), want, want)
		}
	}
}

func TestHTTPListSARsReasonStatusIntersection(t *testing.T) {
	ts, _, idA, _ := setupSARStatusQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/sar/"+idA+"/file", ""); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	for query, want := range map[string]float64{
		"?status=filed&reason=STRUCTURING":    1,
		"?status=draft&reason=STRUCTURING":    1,
		"?status=filed&reason=DENYLIST_MATCH": 0,
	} {
		code, reports, total := listSARsQuery(t, ts, query)
		if code != http.StatusOK || total != want || float64(len(reports)) != want {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/%v/%v",
				query, code, total, len(reports), want, want)
		}
	}
	_, reports, _ := listSARsQuery(t, ts, "?status=filed&reason=STRUCTURING")
	rep, _ := reports[0].(map[string]any)
	if rep["id"] != idA {
		t.Errorf("filed+reason row = %v, want %s", rep, idA)
	}
}

func TestHTTPListSARsReasonAccountIntersection(t *testing.T) {
	ts, _, idA, _ := setupSARStatusQueue(t)
	for query, want := range map[string]float64{
		"?account=suspect-a&reason=STRUCTURING":                1,
		"?account=suspect-a&reason=DENYLIST_MATCH":             0,
		"?account=nobody&reason=STRUCTURING":                   0,
		"?account=suspect-b&reason=LARGE_TX_FLOW&status=draft": 1,
	} {
		code, reports, total := listSARsQuery(t, ts, query)
		if code != http.StatusOK || total != want || float64(len(reports)) != want {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/%v/%v",
				query, code, total, len(reports), want, want)
		}
	}
	_, reports, _ := listSARsQuery(t, ts, "?account=suspect-a&reason=STRUCTURING")
	rep, _ := reports[0].(map[string]any)
	if rep["id"] != idA {
		t.Errorf("account+reason row = %v, want %s", rep, idA)
	}
}

func TestHTTPListSARsReasonEmptyIsAll(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	for _, query := range []string{"?reason=", "?reason=%20%20", "?reason=%09"} {
		code, reports, total := listSARsQuery(t, ts, query)
		if code != http.StatusOK || total != 2 || len(reports) != 2 {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/2/2", query, code, total, len(reports))
		}
	}
	// Surrounding whitespace is trimmed before the exact match.
	code, reports, total := listSARsQuery(t, ts, "?reason=%20STRUCTURING%20")
	if code != http.StatusOK || total != 2 || len(reports) != 2 {
		t.Errorf("trimmed: code = %d, total = %v, reports = %d, want 200/2/2", code, total, len(reports))
	}
}

func TestHTTPListSARsReasonUnknown(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	// Unknown codes are 400, and the vocabulary is case-exact:
	// lowercase is unknown, not normalized.
	for _, query := range []string{
		"?reason=structuring",
		"?reason=Structuring",
		"?reason=STRUCTURING_X",
		"?reason=UNKNOWN",
		"?reason=STRUCTURING&status=pending",
	} {
		code, out := getJSON(t, ts.URL+"/compliance/sar"+query)
		if code != http.StatusBadRequest {
			t.Errorf("query %q: code = %d, want 400 (body %v)", query, code, out)
		}
	}
}

func TestHTTPListSARsReasonTotalReconciles(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	_, _, allTotal := listSARsQuery(t, ts, "")
	_, reports, reasonTotal := listSARsQuery(t, ts, "?reason=STRUCTURING")
	if allTotal != 2 || reasonTotal != float64(len(reports)) || reasonTotal != 2 {
		t.Errorf("totals all/reason = %v/%v, reports = %d, want 2/2/2 (total counts filtered rows)",
			allTotal, reasonTotal, len(reports))
	}
}

func TestListSARsByReasonLedger(t *testing.T) {
	_, l, idA, idB := setupSARStatusQueue(t)
	got, err := l.ListSARsByReason("STRUCTURING")
	if err != nil || len(got) != 2 || got[0].ID != idA || got[1].ID != idB {
		t.Fatalf("ListSARsByReason(STRUCTURING) = %v, err = %v, want [%s %s]", got, err, idA, idB)
	}
	// Deep copy: mutating a returned report must not leak back.
	got[0].ReasonCodes[0] = "MUTATED"
	if again, _ := l.ListSARsByReason("STRUCTURING"); len(again) != 2 {
		t.Errorf("after mutation = %d reports, want 2 (clone)", len(again))
	}
	if none, err := l.ListSARsByReason("DENYLIST_MATCH"); err != nil || none == nil || len(none) != 0 {
		t.Errorf("valid-but-absent = %v, err = %v, want empty non-nil, nil", none, err)
	}
	for _, reason := range []string{"", "structuring", "NOPE"} {
		if _, err := l.ListSARsByReason(reason); !errors.Is(err, ledger.ErrInvalidSARReason) {
			t.Errorf("reason %q: err = %v, want ErrInvalidSARReason", reason, err)
		}
	}
}
