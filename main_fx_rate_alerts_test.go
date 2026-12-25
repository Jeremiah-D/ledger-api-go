package main

import (
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// fxAlertsTestServer builds a server over a fresh ledger,
// ready to install rates through the Go API.
func fxAlertsTestServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func mustSetFXRateTTLHTTP(t *testing.T, l *ledger.Ledger, from, to string, ttl time.Duration) {
	t.Helper()
	if err := l.SetFXRateRat(from, to, big.NewRat(11, 10), ttl); err != nil {
		t.Fatalf("SetFXRateRat(%s,%s,ttl=%v): %v", from, to, ttl, err)
	}
}

// installFXAlertTable installs one never-expiring rate, one
// expiring in an hour (stale inside a 72h window) and one
// already expired (1ms TTL, then waited out).
func installFXAlertTable(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	mustSetFXRateTTLHTTP(t, l, "USD", "EUR", 0)
	mustSetFXRateTTLHTTP(t, l, "USD", "JPY", time.Hour)
	mustSetFXRateTTLHTTP(t, l, "EUR", "USD", time.Millisecond)
	time.Sleep(25 * time.Millisecond)
}

// listedFXAlerts fetches the LG-605 list for one suffix and
// returns its rows plus the echoed threshold state, asserting
// the envelope holds exactly the three documented keys.
func listedFXAlerts(t *testing.T, url, suffix string) ([]map[string]any, float64, bool) {
	t.Helper()
	code, body := getJSON(t, url+"/fx-rate-alerts"+suffix)
	if code != http.StatusOK {
		t.Fatalf("GET /fx-rate-alerts%s status = %d, want 200 (body=%v)", suffix, code, body)
	}
	if len(body) != 3 {
		t.Fatalf("envelope keys = %v, want exactly {fx_rate_alerts, warning_threshold_seconds, stale_warnings_enabled}", body)
	}
	raw, ok := body["fx_rate_alerts"].([]any)
	if !ok {
		t.Fatalf("fx_rate_alerts = %v, want a JSON array", body["fx_rate_alerts"])
	}
	seconds, ok := body["warning_threshold_seconds"].(float64)
	if !ok {
		t.Fatalf("warning_threshold_seconds = %v, want a number", body["warning_threshold_seconds"])
	}
	enabled, ok := body["stale_warnings_enabled"].(bool)
	if !ok {
		t.Fatalf("stale_warnings_enabled = %v, want a bool", body["stale_warnings_enabled"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows, seconds, enabled
}

func TestHTTPListFXRateAlertsInvalidThreshold(t *testing.T) {
	l, url := fxAlertsTestServer(t)
	installFXAlertTable(t, l)
	// A supplied-but-bad threshold is a 400, never silently
	// treated as stale warnings off.
	for _, suffix := range []string{
		"?warning_threshold=",
		"?warning_threshold=%20%20",
		"?warning_threshold=0s",
		"?warning_threshold=-1h",
		"?warning_threshold=soon",
		"?warning_threshold=72",
	} {
		code, body := getJSON(t, url+"/fx-rate-alerts"+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET /fx-rate-alerts%s status = %d, want 400 (body=%v)", suffix, code, body)
		}
	}
}

func TestHTTPListFXRateAlertsExpiredOnlyByDefault(t *testing.T) {
	l, url := fxAlertsTestServer(t)
	installFXAlertTable(t, l)

	rows, seconds, enabled := listedFXAlerts(t, url, "")
	if enabled {
		t.Errorf("stale_warnings_enabled = true, want false without warning_threshold")
	}
	if seconds != 0 {
		t.Errorf("warning_threshold_seconds = %v, want 0", seconds)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %v, want only the expired rate", rows)
	}
	row := rows[0]
	if row["from_currency"] != "EUR" || row["to_currency"] != "USD" || row["kind"] != "expired" {
		t.Errorf("row = %v, want EUR->USD expired", row)
	}
	if row["num"] != float64(11) || row["den"] != float64(10) {
		t.Errorf("row rate = %v/%v, want 11/10", row["num"], row["den"])
	}
	if row["expires_at"] == "" || row["expires_at"] == nil || row["detected_at"] == "" || row["detected_at"] == nil {
		t.Errorf("row = %v, want expires_at and detected_at set", row)
	}
}

func TestHTTPListFXRateAlertsStaleAndExpired(t *testing.T) {
	l, url := fxAlertsTestServer(t)
	installFXAlertTable(t, l)

	rows, seconds, enabled := listedFXAlerts(t, url, "?warning_threshold=72h")
	if !enabled {
		t.Errorf("stale_warnings_enabled = false, want true with warning_threshold=72h")
	}
	if seconds != 72*3600 {
		t.Errorf("warning_threshold_seconds = %v, want %v", seconds, 72*3600)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %v, want expired plus stale", rows)
	}
	// Sorted by (from, to): EUR->USD expired, USD->JPY stale.
	// The never-expiring USD->EUR rate never lists.
	if rows[0]["from_currency"] != "EUR" || rows[0]["kind"] != "expired" {
		t.Errorf("rows[0] = %v, want EUR->USD expired", rows[0])
	}
	if rows[1]["from_currency"] != "USD" || rows[1]["to_currency"] != "JPY" || rows[1]["kind"] != "stale" {
		t.Errorf("rows[1] = %v, want USD->JPY stale", rows[1])
	}

	// A window tighter than the hour left lists expired only,
	// with stale warnings still reported enabled.
	rows, seconds, enabled = listedFXAlerts(t, url, "?warning_threshold=30m")
	if !enabled || seconds != 1800 {
		t.Errorf("30m echo = (%v, %v), want (1800, true)", seconds, enabled)
	}
	if len(rows) != 1 || rows[0]["kind"] != "expired" {
		t.Errorf("rows = %v, want only the expired rate inside a 30m window", rows)
	}

	// Pure read: repeated listing never reports, so the alert
	// counters the watcher feeds stay at zero.
	if got := l.FXRateStaleAlertCount(); got != 0 {
		t.Errorf("stale alert count after listing = %d, want 0 (listing must not report)", got)
	}
	if got := l.FXRateExpiredAlertCount(); got != 0 {
		t.Errorf("expired alert count after listing = %d, want 0 (listing must not report)", got)
	}
}

func TestHTTPListFXRateAlertsEmptyTable(t *testing.T) {
	l, url := fxAlertsTestServer(t)
	mustSetFXRateTTLHTTP(t, l, "USD", "EUR", 0)

	rows, _, enabled := listedFXAlerts(t, url, "?warning_threshold=72h")
	if len(rows) != 0 || !enabled {
		t.Fatalf("rows = %v enabled = %v, want none with stale warnings on", rows, enabled)
	}
	// Empty is [], never null, on the wire.
	resp, err := http.Get(url + "/fx-rate-alerts?warning_threshold=72h")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(raw), `"fx_rate_alerts":[]`) {
		t.Errorf("body = %s, want empty array not null", raw)
	}
}

func TestHTTPListFXRateAlertsMethodNotAllowed(t *testing.T) {
	_, url := fxAlertsTestServer(t)
	resp, err := http.Post(url+"/fx-rate-alerts", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
