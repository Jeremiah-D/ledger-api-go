package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// setupECLAccountQueue registers alpha across three currencies, one
// per IFRS 9 stage under the default 30/90-day buckets (registered
// out of currency order), plus bravo in USD at stage 2.
func setupECLAccountQueue(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New(
		ledger.WithECLLossExpense("ecl-expense"),
		ledger.WithECLAllowance("ecl-allowance"),
	)
	for _, seed := range []struct {
		account  string
		currency string
		dpd      int64
	}{
		{"alpha", "USD", 10},  // stage 1
		{"alpha", "GBP", 120}, // stage 3
		{"alpha", "EUR", 45},  // stage 2
		{"bravo", "USD", 45},  // stage 2
	} {
		if _, err := l.RegisterECLExposure(ledger.AccountID(seed.account), seed.currency, 100_000, seed.dpd); err != nil {
			t.Fatalf("register %s/%s: %v", seed.account, seed.currency, err)
		}
	}
	ts := httptest.NewServer(newRouter(l))
	t.Cleanup(ts.Close)
	return ts, l
}

func TestHTTPListECLExposuresAccountMultiCurrency(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	code, rows, _ := listECLStageQuery(t, ts, "?account=alpha")
	if code != http.StatusOK || len(rows) != 3 {
		t.Fatalf("account=alpha: code = %d, rows = %v, want 200 with three rows", code, rows)
	}
	// Currency order is kept (EUR, GBP, USD) despite registration order.
	for i, want := range []struct {
		currency string
		stage    float64
	}{{"EUR", 2}, {"GBP", 3}, {"USD", 1}} {
		if rows[i]["account"] != "alpha" || rows[i]["currency"] != want.currency || rows[i]["stage"] != want.stage {
			t.Errorf("row %d = %v, want alpha/%s/stage %v", i, rows[i], want.currency, want.stage)
		}
	}
}

func TestHTTPListECLExposuresAccountStageIntersection(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	// alpha has one stage-2 row (EUR); bravo's stage-2 USD row is out.
	code, rows, _ := listECLStageQuery(t, ts, "?account=alpha&stage=2")
	if code != http.StatusOK || len(rows) != 1 {
		t.Fatalf("account=alpha&stage=2: code = %d, rows = %v, want one row", code, rows)
	}
	if rows[0]["account"] != "alpha" || rows[0]["currency"] != "EUR" {
		t.Errorf("row = %v, want alpha/EUR", rows[0])
	}
	// bravo has no stage-3 row: the intersection is empty, not an error.
	code, rows, raw := listECLStageQuery(t, ts, "?account=bravo&stage=3")
	if code != http.StatusOK || len(rows) != 0 || (raw != "[]\n" && raw != "[]") {
		t.Errorf("account=bravo&stage=3: code = %d, body = %q, want 200 []", code, raw)
	}
}

func TestHTTPListECLExposuresAccountEmptyListsAll(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	for _, query := range []string{"?account=", "?account=%20%20", "?account=%20&stage=2"} {
		code, rows, _ := listECLStageQuery(t, ts, query)
		want := 4
		if strings.Contains(query, "stage=2") {
			want = 2 // alpha/EUR + bravo/USD
		}
		if code != http.StatusOK || len(rows) != want {
			t.Errorf("query %q: code = %d, rows = %d, want 200 with %d rows", query, code, len(rows), want)
		}
	}
}

func TestHTTPListECLExposuresAccountUnknownEmptyBareArray(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	code, rows, raw := listECLStageQuery(t, ts, "?account=nobody")
	if code != http.StatusOK || len(rows) != 0 {
		t.Fatalf("account=nobody: code = %d, rows = %v, want 200 with no rows", code, rows)
	}
	// Bare-array envelope: [] exactly, never null, no total wrapper.
	if raw != "[]\n" && raw != "[]" {
		t.Errorf("body = %q, want [] (bare array, never null, no total)", raw)
	}
	// A matched response is also a bare array, not an envelope object.
	_, _, raw = listECLStageQuery(t, ts, "?account=bravo")
	if !strings.HasPrefix(strings.TrimSpace(raw), "[") || strings.Contains(raw, "\"total\"") {
		t.Errorf("account=bravo body = %q, want bare array without total", raw)
	}
}

func TestHTTPListECLExposuresAccountInvalidStageStill400(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	for _, query := range []string{"?account=alpha&stage=0", "?account=alpha&stage=abc", "?account=nobody&stage=4"} {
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

func TestHTTPListECLExposuresAccountTrimAndCaseSensitive(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	// Surrounding whitespace is trimmed before matching.
	code, rows, _ := listECLStageQuery(t, ts, "?account=%20alpha%20")
	if code != http.StatusOK || len(rows) != 3 {
		t.Errorf("account= alpha : code = %d, rows = %d, want 200 with three rows", code, len(rows))
	}
	// The match itself is exact and case-sensitive.
	code, rows, raw := listECLStageQuery(t, ts, "?account=ALPHA")
	if code != http.StatusOK || len(rows) != 0 || (raw != "[]\n" && raw != "[]") {
		t.Errorf("account=ALPHA: code = %d, body = %q, want 200 []", code, raw)
	}
}

func TestECLExposuresByAccountLedger(t *testing.T) {
	_, l := setupECLAccountQueue(t)
	rows := l.ECLExposuresByAccount("alpha")
	if len(rows) != 3 {
		t.Fatalf("alpha rows = %v, want three", rows)
	}
	for i, want := range []string{"EUR", "GBP", "USD"} {
		if rows[i].Account != "alpha" || rows[i].Currency != want {
			t.Errorf("row %d = %s/%s, want alpha/%s", i, rows[i].Account, rows[i].Currency, want)
		}
	}
	// Unknown account: empty but never nil.
	if rows := l.ECLExposuresByAccount("nobody"); rows == nil || len(rows) != 0 {
		t.Errorf("nobody rows = %v, want non-nil empty", rows)
	}
}
