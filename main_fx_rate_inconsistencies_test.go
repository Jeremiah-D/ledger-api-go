package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// fxInconsistenciesTestServer builds a server over a fresh
// ledger, ready to install rates through the Go API.
func fxInconsistenciesTestServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func mustSetFXRateHTTP(t *testing.T, l *ledger.Ledger, from, to string, num, den int64) {
	t.Helper()
	if err := l.SetFXRate(from, to, num, den); err != nil {
		t.Fatalf("SetFXRate(%s,%s,%d/%d): %v", from, to, num, den, err)
	}
}

// listedFXInconsistencies fetches the LG-603 list for one
// suffix and returns its rows plus the echoed threshold,
// asserting the envelope holds exactly the two documented keys.
func listedFXInconsistencies(t *testing.T, url, suffix string) ([]map[string]any, float64) {
	t.Helper()
	code, body := getJSON(t, url+"/fx-rate-inconsistencies"+suffix)
	if code != http.StatusOK {
		t.Fatalf("GET /fx-rate-inconsistencies%s status = %d, want 200 (body=%v)", suffix, code, body)
	}
	if len(body) != 2 {
		t.Fatalf("envelope keys = %v, want exactly {fx_rate_inconsistencies, threshold_bps}", body)
	}
	raw, ok := body["fx_rate_inconsistencies"].([]any)
	if !ok {
		t.Fatalf("fx_rate_inconsistencies = %v, want a JSON array", body["fx_rate_inconsistencies"])
	}
	threshold, ok := body["threshold_bps"].(float64)
	if !ok {
		t.Fatalf("threshold_bps = %v, want a number", body["threshold_bps"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows, threshold
}

func TestHTTPListFXRateInconsistenciesThresholdRequired(t *testing.T) {
	l, url := fxInconsistenciesTestServer(t)
	// Even with a blatantly inconsistent table installed, a
	// missing or non-positive threshold is a 400: the accessor
	// reads <= 0 as "check disabled", and that disabled state
	// must never be reported as a consistent table.
	mustSetFXRateHTTP(t, l, "USD", "EUR", 1, 1)
	mustSetFXRateHTTP(t, l, "EUR", "JPY", 1, 1)
	mustSetFXRateHTTP(t, l, "JPY", "USD", 1, 2)
	for _, suffix := range []string{
		"",
		"?threshold_bps=",
		"?threshold_bps=%20%20",
		"?threshold_bps=0",
		"?threshold_bps=-5",
		"?threshold_bps=abc",
		"?threshold_bps=1.5",
	} {
		code, body := getJSON(t, url+"/fx-rate-inconsistencies"+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET /fx-rate-inconsistencies%s status = %d, want 400 (body=%v)", suffix, code, body)
		}
	}
}

func TestHTTPListFXRateInconsistenciesConsistentTable(t *testing.T) {
	l, url := fxInconsistenciesTestServer(t)
	// Exact-1 triangle: (1/2)*(1/3)*(6/1) = 1.
	mustSetFXRateHTTP(t, l, "USD", "EUR", 1, 2)
	mustSetFXRateHTTP(t, l, "EUR", "JPY", 1, 3)
	mustSetFXRateHTTP(t, l, "JPY", "USD", 6, 1)

	rows, threshold := listedFXInconsistencies(t, url, "?threshold_bps=1")
	if len(rows) != 0 {
		t.Fatalf("rows = %v, want none for a consistent table", rows)
	}
	if threshold != 1 {
		t.Errorf("threshold_bps echo = %v, want 1", threshold)
	}

	// Empty is [], never null, on the wire.
	resp, err := http.Get(url + "/fx-rate-inconsistencies?threshold_bps=1")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(raw), `"fx_rate_inconsistencies":[]`) {
		t.Errorf("body = %s, want empty array not null", raw)
	}
}

func TestHTTPListFXRateInconsistenciesHitAndBoundary(t *testing.T) {
	l, url := fxInconsistenciesTestServer(t)
	// Both directed cycles present, each deviating exactly
	// 100 bps: EUR->JPY->USD->EUR = 99/100 and
	// EUR->USD->JPY->EUR = 99/100.
	mustSetFXRateHTTP(t, l, "USD", "EUR", 1, 1)
	mustSetFXRateHTTP(t, l, "EUR", "USD", 1, 1)
	mustSetFXRateHTTP(t, l, "EUR", "JPY", 1, 1)
	mustSetFXRateHTTP(t, l, "JPY", "EUR", 1, 1)
	mustSetFXRateHTTP(t, l, "JPY", "USD", 99, 100)
	mustSetFXRateHTTP(t, l, "USD", "JPY", 99, 100)

	rows, threshold := listedFXInconsistencies(t, url, "?threshold_bps=50")
	if threshold != 50 {
		t.Errorf("threshold_bps echo = %v, want 50", threshold)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %v, want both directed cycles", rows)
	}
	// Sorted by canonical path.
	wantPaths := []string{"EUR,JPY,USD", "EUR,USD,JPY"}
	for i, row := range rows {
		path, ok := row["path"].([]any)
		if !ok || len(path) != 3 {
			t.Fatalf("row %d path = %v, want 3 currencies", i, row["path"])
		}
		got := path[0].(string) + "," + path[1].(string) + "," + path[2].(string)
		if got != wantPaths[i] {
			t.Errorf("row %d path = %s, want %s", i, got, wantPaths[i])
		}
		if row["product"] != "99/100" {
			t.Errorf("row %d product = %v, want 99/100", i, row["product"])
		}
		if row["deviation_bps"] != "100" {
			t.Errorf("row %d deviation_bps = %v, want 100", i, row["deviation_bps"])
		}
		legs, ok := row["legs"].([]any)
		if !ok || len(legs) != 3 {
			t.Fatalf("row %d legs = %v, want 3 legs", i, row["legs"])
		}
	}

	// Strictly-greater gate: deviation == threshold does not
	// list, one bp tighter does.
	rows, _ = listedFXInconsistencies(t, url, "?threshold_bps=100")
	if len(rows) != 0 {
		t.Errorf("threshold == deviation: rows = %v, want none", rows)
	}
	rows, _ = listedFXInconsistencies(t, url, "?threshold_bps=99")
	if len(rows) != 2 {
		t.Errorf("threshold 99: rows = %v, want both cycles", rows)
	}

	// Pure read: repeated listing never reports, so the alert
	// counter the watcher feeds stays at zero.
	if got := l.FXRateInconsistencyAlertCount(); got != 0 {
		t.Errorf("alert count after listing = %d, want 0 (listing must not report)", got)
	}
}

func TestHTTPListFXRateInconsistenciesMethodNotAllowed(t *testing.T) {
	_, url := fxInconsistenciesTestServer(t)
	resp, err := http.Post(url+"/fx-rate-inconsistencies?threshold_bps=50", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
