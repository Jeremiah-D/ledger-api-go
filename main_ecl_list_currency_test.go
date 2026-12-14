package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The currency queue reuses setupECLAccountQueue: alpha EUR (stage 2),
// GBP (stage 3), USD (stage 1), plus bravo USD (stage 2).

func TestHTTPListECLExposuresCurrencyMultiObligor(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	code, rows, _ := listECLStageQuery(t, ts, "?currency=USD")
	if code != http.StatusOK || len(rows) != 2 {
		t.Fatalf("currency=USD: code = %d, rows = %v, want 200 with two rows", code, rows)
	}
	// (account, currency) order is kept across obligors.
	for i, want := range []struct {
		account string
		stage   float64
	}{{"alpha", 1}, {"bravo", 2}} {
		if rows[i]["account"] != want.account || rows[i]["currency"] != "USD" || rows[i]["stage"] != want.stage {
			t.Errorf("row %d = %v, want %s/USD/stage %v", i, rows[i], want.account, want.stage)
		}
	}
}

func TestHTTPListECLExposuresCurrencyStageIntersection(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	// Stage 2 in USD is bravo only; alpha's USD row is stage 1.
	code, rows, _ := listECLStageQuery(t, ts, "?currency=USD&stage=2")
	if code != http.StatusOK || len(rows) != 1 || rows[0]["account"] != "bravo" {
		t.Fatalf("currency=USD&stage=2: code = %d, rows = %v, want one bravo row", code, rows)
	}
	code, rows, _ = listECLStageQuery(t, ts, "?currency=EUR&stage=2")
	if code != http.StatusOK || len(rows) != 1 || rows[0]["account"] != "alpha" {
		t.Errorf("currency=EUR&stage=2: code = %d, rows = %v, want one alpha row", code, rows)
	}
	// No GBP row is stage 1: the intersection is empty, not an error.
	code, rows, raw := listECLStageQuery(t, ts, "?currency=GBP&stage=1")
	if code != http.StatusOK || len(rows) != 0 || (raw != "[]\n" && raw != "[]") {
		t.Errorf("currency=GBP&stage=1: code = %d, body = %q, want 200 []", code, raw)
	}
}

func TestHTTPListECLExposuresCurrencyAccountIntersection(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	code, rows, _ := listECLStageQuery(t, ts, "?account=alpha&currency=USD")
	if code != http.StatusOK || len(rows) != 1 || rows[0]["account"] != "alpha" || rows[0]["currency"] != "USD" {
		t.Fatalf("account=alpha&currency=USD: code = %d, rows = %v, want one alpha/USD row", code, rows)
	}
	// bravo has no EUR row.
	code, rows, raw := listECLStageQuery(t, ts, "?account=bravo&currency=EUR")
	if code != http.StatusOK || len(rows) != 0 || (raw != "[]\n" && raw != "[]") {
		t.Errorf("account=bravo&currency=EUR: code = %d, body = %q, want 200 []", code, raw)
	}
}

func TestHTTPListECLExposuresCurrencyTripleIntersection(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	code, rows, _ := listECLStageQuery(t, ts, "?account=alpha&currency=USD&stage=1")
	if code != http.StatusOK || len(rows) != 1 || rows[0]["account"] != "alpha" {
		t.Fatalf("alpha/USD/stage1: code = %d, rows = %v, want one alpha row", code, rows)
	}
	code, rows, raw := listECLStageQuery(t, ts, "?account=alpha&currency=USD&stage=2")
	if code != http.StatusOK || len(rows) != 0 || (raw != "[]\n" && raw != "[]") {
		t.Errorf("alpha/USD/stage2: code = %d, body = %q, want 200 []", code, raw)
	}
}

func TestHTTPListECLExposuresCurrencyEmptyListsAll(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	for _, query := range []string{"?currency=", "?currency=%20%20", "?currency=%20&stage=2"} {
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

func TestHTTPListECLExposuresCurrencyUnknownAndLowercaseEmpty(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	// Unknown currency and lowercase (no normalization) are both [],
	// never 400 and never null.
	for _, query := range []string{"?currency=JPY", "?currency=usd"} {
		code, rows, raw := listECLStageQuery(t, ts, query)
		if code != http.StatusOK || len(rows) != 0 || (raw != "[]\n" && raw != "[]") {
			t.Errorf("%s: code = %d, body = %q, want 200 []", query, code, raw)
		}
	}
	// Surrounding whitespace is trimmed before matching.
	code, rows, _ := listECLStageQuery(t, ts, "?currency=%20USD%20")
	if code != http.StatusOK || len(rows) != 2 {
		t.Errorf("currency= USD : code = %d, rows = %d, want 200 with two rows", code, len(rows))
	}
}

func TestHTTPListECLExposuresCurrencyBareArrayNoTotal(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	_, _, raw := listECLStageQuery(t, ts, "?currency=USD")
	if !strings.HasPrefix(strings.TrimSpace(raw), "[") || strings.Contains(raw, "\"total\"") {
		t.Errorf("currency=USD body = %q, want bare array without total", raw)
	}
}

func TestHTTPListECLExposuresCurrencyInvalidStageStill400(t *testing.T) {
	ts, _ := setupECLAccountQueue(t)
	for _, query := range []string{"?currency=USD&stage=0", "?currency=JPY&stage=abc"} {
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

func TestECLExposuresByCurrencyLedger(t *testing.T) {
	_, l := setupECLAccountQueue(t)
	rows := l.ECLExposuresByCurrency("USD")
	if len(rows) != 2 {
		t.Fatalf("USD rows = %v, want two", rows)
	}
	for i, want := range []string{"alpha", "bravo"} {
		if string(rows[i].Account) != want || rows[i].Currency != "USD" {
			t.Errorf("row %d = %s/%s, want %s/USD", i, rows[i].Account, rows[i].Currency, want)
		}
	}
	// Unknown and lowercase currencies: empty but never nil.
	for _, currency := range []string{"JPY", "usd"} {
		if rows := l.ECLExposuresByCurrency(currency); rows == nil || len(rows) != 0 {
			t.Errorf("%s rows = %v, want non-nil empty", currency, rows)
		}
	}
}
