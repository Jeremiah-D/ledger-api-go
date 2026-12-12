package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// setupECLStageQueue registers three exposures, one per IFRS 9 stage
// under the default 30/90-day buckets, and returns the server and
// ledger.
func setupECLStageQueue(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New(
		ledger.WithECLLossExpense("ecl-expense"),
		ledger.WithECLAllowance("ecl-allowance"),
	)
	for _, seed := range []struct {
		account string
		dpd     int64
	}{
		{"alpha", 10},    // stage 1
		{"bravo", 45},    // stage 2
		{"charlie", 120}, // stage 3
	} {
		if _, err := l.RegisterECLExposure(ledger.AccountID(seed.account), "USD", 100_000, seed.dpd); err != nil {
			t.Fatalf("register %s: %v", seed.account, err)
		}
	}
	ts := httptest.NewServer(newRouter(l))
	t.Cleanup(ts.Close)
	return ts, l
}

// listECLStageQuery GETs /ecl/exposures with the query and returns the
// status plus the decoded bare array (nil on non-200). It also returns
// the raw body so callers can pin [] vs null.
func listECLStageQuery(t *testing.T, ts *httptest.Server, query string) (int, []map[string]any, string) {
	t.Helper()
	resp, err := http.Get(ts.URL + "/ecl/exposures" + query)
	if err != nil {
		t.Fatalf("GET /ecl/exposures%s: %v", query, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, string(raw)
	}
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("decode bare array %s: %v", raw, err)
	}
	return resp.StatusCode, rows, string(raw)
}

func TestHTTPListECLExposuresStageFilter(t *testing.T) {
	ts, _ := setupECLStageQueue(t)
	for _, tc := range []struct {
		query   string
		account string
		stage   float64
	}{
		{"?stage=1", "alpha", 1},
		{"?stage=2", "bravo", 2},
		{"?stage=3", "charlie", 3},
	} {
		code, rows, _ := listECLStageQuery(t, ts, tc.query)
		if code != http.StatusOK || len(rows) != 1 {
			t.Fatalf("%s: code = %d, rows = %v, want 200 with one row", tc.query, code, rows)
		}
		if rows[0]["account"] != tc.account || rows[0]["stage"] != tc.stage {
			t.Errorf("%s: row = %v, want %s/stage %v", tc.query, rows[0], tc.account, tc.stage)
		}
	}
}

func TestHTTPListECLExposuresStageEmptyListsAll(t *testing.T) {
	ts, _ := setupECLStageQueue(t)
	for _, query := range []string{"", "?stage="} {
		code, rows, _ := listECLStageQuery(t, ts, query)
		if code != http.StatusOK || len(rows) != 3 {
			t.Fatalf("query %q: code = %d, rows = %d, want 200 with all three", query, code, len(rows))
		}
		// (account, currency) order is preserved.
		for i, want := range []string{"alpha", "bravo", "charlie"} {
			if rows[i]["account"] != want {
				t.Errorf("query %q row %d = %v, want %s", query, i, rows[i]["account"], want)
			}
		}
	}
}

func TestHTTPListECLExposuresStageInvalid(t *testing.T) {
	ts, _ := setupECLStageQueue(t)
	for _, query := range []string{"?stage=0", "?stage=4", "?stage=abc", "?stage=-1", "?stage=1.5"} {
		code, _, raw := listECLStageQuery(t, ts, query)
		if code != http.StatusBadRequest {
			t.Errorf("%s: code = %d, want 400 (body %s)", query, code, raw)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(raw), &body); err != nil || body["error"] != "invalid stage: want 1, 2, or 3" {
			t.Errorf("%s: body = %s, want invalid stage error", query, raw)
		}
	}
}

func TestHTTPListECLExposuresStageNoMatchEmptyArray(t *testing.T) {
	l := ledger.New()
	if _, err := l.RegisterECLExposure("solo", "USD", 100_000, 10); err != nil {
		t.Fatalf("register: %v", err)
	}
	ts := httptest.NewServer(newRouter(l))
	defer ts.Close()
	code, rows, raw := listECLStageQuery(t, ts, "?stage=3")
	if code != http.StatusOK || len(rows) != 0 {
		t.Fatalf("code = %d, rows = %v, want 200 with no rows", code, rows)
	}
	if raw != "[]\n" && raw != "[]" {
		t.Errorf("body = %q, want [] (never null)", raw)
	}
}

func TestHTTPListECLExposuresStageFollowsDPDMigration(t *testing.T) {
	ts, l := setupECLStageQueue(t)
	// Push alpha from stage 1 (10 DPD) into stage 3 (120 DPD): the row
	// must move across the stage filters.
	if err := l.SetECLDaysPastDue("alpha", "USD", 120); err != nil {
		t.Fatalf("set DPD: %v", err)
	}
	_, stage1, _ := listECLStageQuery(t, ts, "?stage=1")
	if len(stage1) != 0 {
		t.Errorf("stage=1 after migration = %v, want empty", stage1)
	}
	_, stage3, _ := listECLStageQuery(t, ts, "?stage=3")
	if len(stage3) != 2 || stage3[0]["account"] != "alpha" || stage3[1]["account"] != "charlie" {
		t.Errorf("stage=3 after migration = %v, want alpha then charlie", stage3)
	}
}

func TestECLExposuresByStageInvalid(t *testing.T) {
	_, l := setupECLStageQueue(t)
	for _, stage := range []int{-1, 0, 4} {
		if _, err := l.ECLExposuresByStage(stage); !errors.Is(err, ledger.ErrInvalidECLStage) {
			t.Errorf("stage %d: err = %v, want ErrInvalidECLStage", stage, err)
		}
	}
	rows, err := l.ECLExposuresByStage(2)
	if err != nil || len(rows) != 1 || rows[0].Account != "bravo" || rows[0].Stage != 2 {
		t.Errorf("stage 2 = %v, %v, want one bravo row", rows, err)
	}
}
