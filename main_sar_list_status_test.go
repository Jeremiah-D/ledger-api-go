package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// setupSARStatusQueue drafts two SARs (suspect-a, suspect-b, both
// running the structuring pattern) and returns the server, ledger,
// and the two report IDs in creation order.
func setupSARStatusQueue(t *testing.T) (*httptest.Server, *ledger.Ledger, string, string) {
	t.Helper()
	l := ledger.New(ledger.WithLargeTxThresholds(map[string]int64{"USD": 1000000}))
	now := time.Now()
	for _, acct := range []string{"suspect-a", "suspect-b"} {
		for i := 0; i < 3; i++ {
			if _, _, err := l.Post(ledger.JournalEntry{
				ID:            fmt.Sprintf("%s-%d", acct, i),
				DebitAccount:  ledger.AccountID(acct),
				CreditAccount: "equity",
				AmountCents:   800000,
				Currency:      "USD",
				CreatedAt:     now.Add(-time.Duration(i) * time.Minute),
			}); err != nil {
				t.Fatalf("seed post: %v", err)
			}
		}
	}
	ts := httptest.NewServer(newRouter(l))
	t.Cleanup(ts.Close)
	since := now.Add(-25 * time.Hour).UTC().Format(time.RFC3339)
	until := now.Add(time.Hour).UTC().Format(time.RFC3339)
	draft := func(acct string) string {
		code, out := postJSON(t, ts.URL+"/compliance/sar/draft",
			fmt.Sprintf(`{"account":%q,"since":%q,"until":%q}`, acct, since, until))
		if code != http.StatusCreated {
			t.Fatalf("draft %s: status = %d, body = %v", acct, code, out)
		}
		id, _ := out["id"].(string)
		if id == "" {
			t.Fatalf("draft %s: no id in %v", acct, out)
		}
		return id
	}
	return ts, l, draft("suspect-a"), draft("suspect-b")
}

func listSARsQuery(t *testing.T, ts *httptest.Server, query string) (int, []any, float64) {
	t.Helper()
	code, out := getJSON(t, ts.URL+"/compliance/sar"+query)
	if code != http.StatusOK {
		return code, nil, 0
	}
	reports, ok := out["reports"].([]any)
	if !ok {
		t.Fatalf("reports = %v (%T), want JSON array", out["reports"], out["reports"])
	}
	total, ok := out["total"].(float64)
	if !ok {
		t.Fatalf("total = %v (%T), want number", out["total"], out["total"])
	}
	return code, reports, total
}

func TestHTTPListSARsStatusDraft(t *testing.T) {
	ts, _, idA, _ := setupSARStatusQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/sar/"+idA+"/file", ""); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	code, reports, total := listSARsQuery(t, ts, "?status=draft")
	if code != http.StatusOK || total != 1 || len(reports) != 1 {
		t.Fatalf("draft: code = %d, total = %v, reports = %d, want 200/1/1", code, total, len(reports))
	}
	rep, _ := reports[0].(map[string]any)
	if rep["status"] != "draft" || rep["id"] == idA {
		t.Errorf("draft row = %v, want the unfiled report", rep)
	}
}

func TestHTTPListSARsStatusFiled(t *testing.T) {
	ts, _, idA, _ := setupSARStatusQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/sar/"+idA+"/file", ""); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	code, reports, total := listSARsQuery(t, ts, "?status=filed")
	if code != http.StatusOK || total != 1 || len(reports) != 1 {
		t.Fatalf("filed: code = %d, total = %v, reports = %d, want 200/1/1", code, total, len(reports))
	}
	rep, _ := reports[0].(map[string]any)
	if rep["id"] != idA || rep["status"] != "filed" || rep["filed_at"] == nil ||
		rep["content_hash"] == nil || rep["content_hash"] == "" {
		t.Errorf("filed row = %v, want %s/filed with filed_at and content_hash", rep, idA)
	}
}

func TestHTTPListSARsStatusMovesOnFile(t *testing.T) {
	ts, _, _, idB := setupSARStatusQueue(t)
	if _, _, total := listSARsQuery(t, ts, "?status=draft"); total != 2 {
		t.Fatalf("draft before filing total = %v, want 2", total)
	}
	if _, reports, total := listSARsQuery(t, ts, "?status=filed"); total != 0 || len(reports) != 0 {
		t.Fatalf("filed before filing: total = %v, reports = %d, want 0/0 ([] never null)", total, len(reports))
	}
	if code, _ := postJSON(t, ts.URL+"/compliance/sar/"+idB+"/file", ""); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	if _, _, total := listSARsQuery(t, ts, "?status=draft"); total != 1 {
		t.Errorf("draft after filing total = %v, want 1", total)
	}
	if _, _, total := listSARsQuery(t, ts, "?status=filed"); total != 1 {
		t.Errorf("filed after filing total = %v, want 1", total)
	}
}

func TestHTTPListSARsStatusEmptyIsAll(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	for _, query := range []string{"", "?status="} {
		code, reports, total := listSARsQuery(t, ts, query)
		if code != http.StatusOK || total != 2 || len(reports) != 2 {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/2/2", query, code, total, len(reports))
		}
	}
}

func TestHTTPListSARsStatusUnknown(t *testing.T) {
	ts, _, _, _ := setupSARStatusQueue(t)
	for _, query := range []string{"?status=pending", "?status=DRAFT", "?status=Filed"} {
		code, out := getJSON(t, ts.URL+"/compliance/sar"+query)
		if code != http.StatusBadRequest {
			t.Errorf("query %q: code = %d, want 400 (body %v)", query, code, out)
		}
	}
}

func TestHTTPListSARsTotalReconciles(t *testing.T) {
	ts, l, idA, _ := setupSARStatusQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/sar/"+idA+"/file", ""); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	_, _, allTotal := listSARsQuery(t, ts, "")
	_, _, draftTotal := listSARsQuery(t, ts, "?status=draft")
	_, _, filedTotal := listSARsQuery(t, ts, "?status=filed")
	drafts, filed := l.SARStats()
	if allTotal != 2 || draftTotal != float64(drafts) || filedTotal != float64(filed) ||
		draftTotal+filedTotal != allTotal {
		t.Errorf("totals all/draft/filed = %v/%v/%v, SARStats = (%d, %d), want 2/1/1 reconciling",
			allTotal, draftTotal, filedTotal, drafts, filed)
	}
}

func TestListSARsByStatusUnknown(t *testing.T) {
	_, l, _, _ := setupSARStatusQueue(t)
	for _, status := range []string{"", "pending", "DRAFT"} {
		if _, err := l.ListSARsByStatus(status); !errors.Is(err, ledger.ErrInvalidSARStatus) {
			t.Errorf("status %q: err = %v, want ErrInvalidSARStatus", status, err)
		}
	}
	drafts, err := l.ListSARsByStatus("draft")
	if err != nil || len(drafts) != 2 {
		t.Errorf("draft = %d reports, err = %v, want 2/nil", len(drafts), err)
	}
}
