package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedLargeTxGetServer books one reportable USD flow today (A inflow,
// B outflow, 150000 against a 100000 threshold) and generates the
// day's reports, returning the ledger, the test server, and the
// report day.
func seedLargeTxGetServer(t *testing.T) (*ledger.Ledger, *httptest.Server, string) {
	t.Helper()
	l := ledger.New(ledger.WithLargeTxThresholds(map[string]int64{"USD": 100000}))
	ts := httptest.NewServer(newServer(l).handler())
	t.Cleanup(ts.Close)
	day := time.Now().UTC().Format("2006-01-02")
	if _, _, err := l.Post(ledger.JournalEntry{ID: "e1", DebitAccount: "A", CreditAccount: "B", AmountCents: 150000, Currency: "USD", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if status, out := postLargeTxReports(t, ts, `{"day":"`+day+`"}`); status != http.StatusOK || out["generated"] != float64(2) {
		t.Fatalf("generate: status = %d, body = %v", status, out)
	}
	return l, ts, day
}

// A generated report reads back in the {"large_tx_report": {...}}
// envelope with every field exact and no filed-only fields.
func TestHTTPGetLargeTxReportGenerated(t *testing.T) {
	_, ts, day := seedLargeTxGetServer(t)
	code, body := getJSON(t, ts.URL+"/compliance/large-tx-reports/A/"+day+"/USD/inflow")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("keys = %v, want exactly the large_tx_report envelope key", body)
	}
	rep, ok := body["large_tx_report"].(map[string]any)
	if !ok {
		t.Fatalf("large_tx_report = %v, want a JSON object", body["large_tx_report"])
	}
	if rep["account"] != "A" || rep["day"] != day || rep["currency"] != "USD" ||
		rep["direction"] != "inflow" || rep["status"] != "generated" ||
		rep["amount_cents"] != float64(150000) || rep["threshold_cents"] != float64(100000) ||
		rep["report_currency"] != "USD" || rep["converted_cents"] != float64(150000) ||
		rep["conversion_ok"] != true {
		t.Errorf("report = %v, want A/%s/USD/inflow/generated/150000/100000/USD/150000/true", rep, day)
	}
	if _, ok := rep["generated_at"].(string); !ok {
		t.Errorf("generated_at = %v, want an RFC3339 string", rep["generated_at"])
	}
	for _, absent := range []string{"filed_at", "content_hash", "duplicate", "rate_version"} {
		if _, ok := rep[absent]; ok {
			t.Errorf("generated report carries %s = %v, want it omitted", absent, rep[absent])
		}
	}
	// The outflow side reads back under its own key.
	code, body = getJSON(t, ts.URL+"/compliance/large-tx-reports/B/"+day+"/USD/outflow")
	if code != http.StatusOK {
		t.Fatalf("GET outflow status = %d, want 200 (body=%v)", code, body)
	}
	if rep, ok := body["large_tx_report"].(map[string]any); !ok || rep["account"] != "B" || rep["direction"] != "outflow" {
		t.Errorf("body = %v, want the B outflow report", body)
	}
}

// After filing, the readback carries the same content_hash and
// filed_at the filing returned, with status filed.
func TestHTTPGetLargeTxReportFiled(t *testing.T) {
	_, ts, day := seedLargeTxGetServer(t)
	fileBody := `{"account":"A","day":"` + day + `","currency":"USD","direction":"inflow"}`
	code, filed := postJSON(t, ts.URL+"/compliance/large-tx-reports/file", fileBody)
	if code != http.StatusOK {
		t.Fatalf("file status = %d, want 200 (body=%v)", code, filed)
	}
	code, body := getJSON(t, ts.URL+"/compliance/large-tx-reports/A/"+day+"/USD/inflow")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body=%v)", code, body)
	}
	rep, ok := body["large_tx_report"].(map[string]any)
	if !ok {
		t.Fatalf("large_tx_report = %v, want a JSON object", body["large_tx_report"])
	}
	if rep["status"] != "filed" {
		t.Errorf("status = %v, want filed", rep["status"])
	}
	if hash, _ := rep["content_hash"].(string); hash == "" || hash != filed["content_hash"] {
		t.Errorf("content_hash = %v, want the filed hash %v", rep["content_hash"], filed["content_hash"])
	}
	if rep["filed_at"] == nil || rep["filed_at"] != filed["filed_at"] {
		t.Errorf("filed_at = %v, want the filed instant %v", rep["filed_at"], filed["filed_at"])
	}
	if rep["amount_cents"] != float64(150000) || rep["account"] != "A" || rep["day"] != day {
		t.Errorf("report = %v, want the A report for %s at 150000", rep, day)
	}
}

// A well-formed key with no stored report is a 404: an unknown
// account, the wrong flow side for a known account, and a currency
// with no report that day.
func TestHTTPGetLargeTxReportNotFound(t *testing.T) {
	_, ts, day := seedLargeTxGetServer(t)
	for _, path := range []string{
		"/compliance/large-tx-reports/Z/" + day + "/USD/inflow",
		"/compliance/large-tx-reports/B/" + day + "/USD/inflow", // B only outflowed
		"/compliance/large-tx-reports/A/" + day + "/EUR/inflow",
		"/compliance/large-tx-reports/A/2020-01-02/USD/inflow",
	} {
		code, body := getJSON(t, ts.URL+path)
		if code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404 (body=%v)", path, code, body)
		}
	}
}

// Every malformed segment is a 400, never a 404 in disguise: blank
// segments, malformed/impossible/non-canonical days, non-three-letter
// currencies, and directions other than inflow/outflow.
func TestHTTPGetLargeTxReportInvalidSegment(t *testing.T) {
	_, ts, day := seedLargeTxGetServer(t)
	for _, path := range []string{
		"/compliance/large-tx-reports/%20/" + day + "/USD/inflow",
		"/compliance/large-tx-reports/A/%20/USD/inflow",
		"/compliance/large-tx-reports/A/" + day + "/%20/inflow",
		"/compliance/large-tx-reports/A/" + day + "/USD/%20",
		"/compliance/large-tx-reports/A/not-a-day/USD/inflow",
		"/compliance/large-tx-reports/A/2026-02-30/USD/inflow",
		"/compliance/large-tx-reports/A/2026-1-05/USD/inflow",
		"/compliance/large-tx-reports/A/" + day + "/US/inflow",
		"/compliance/large-tx-reports/A/" + day + "/USDD/inflow",
		"/compliance/large-tx-reports/A/" + day + "/U1D/inflow",
		"/compliance/large-tx-reports/A/" + day + "/USD/sideways",
		"/compliance/large-tx-reports/A/" + day + "/USD/INFLOW",
	} {
		code, body := getJSON(t, ts.URL+path)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", path, code, body)
		}
	}
}

// A lowercase (or mixed-case) currency segment is upper-case
// normalized and reads the same report — pinned so the readback
// never silently diverges from the stored key.
func TestHTTPGetLargeTxReportLowercaseCurrency(t *testing.T) {
	_, ts, day := seedLargeTxGetServer(t)
	for _, cur := range []string{"usd", "UsD"} {
		code, body := getJSON(t, ts.URL+"/compliance/large-tx-reports/A/"+day+"/"+cur+"/inflow")
		if code != http.StatusOK {
			t.Fatalf("GET currency %s status = %d, want 200 (body=%v)", cur, code, body)
		}
		rep, ok := body["large_tx_report"].(map[string]any)
		if !ok || rep["currency"] != "USD" || rep["account"] != "A" {
			t.Errorf("currency %s body = %v, want the A/USD report", cur, body)
		}
	}
}

// A report the retention sweep has pruned reads back as 404, not a
// resurrected row: generate a three-day-old report (readable), then
// tighten the shared prune valve and generate again so the sweep
// drops it, and the same key is gone.
func TestHTTPGetLargeTxReportPruned(t *testing.T) {
	l := ledger.New(ledger.WithLargeTxThresholds(map[string]int64{"USD": 100000}))
	ts := httptest.NewServer(newServer(l).handler())
	defer ts.Close()
	old := time.Now().UTC().AddDate(0, 0, -3)
	oldDay := old.Format("2006-01-02")
	if _, _, err := l.Post(ledger.JournalEntry{ID: "e1", DebitAccount: "A", CreditAccount: "B", AmountCents: 150000, Currency: "USD", CreatedAt: old}); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if status, out := postLargeTxReports(t, ts, `{"day":"`+oldDay+`"}`); status != http.StatusOK || out["generated"] != float64(2) {
		t.Fatalf("generate old day: status = %d, body = %v", status, out)
	}
	path := "/compliance/large-tx-reports/A/" + oldDay + "/USD/inflow"
	if code, body := getJSON(t, ts.URL+path); code != http.StatusOK {
		t.Fatalf("GET before prune status = %d, want 200 (body=%v)", code, body)
	}
	// The next generation runs the retention sweep once the prune
	// interval has elapsed; a nanosecond valve plus a short sleep
	// makes that deterministic instead of waiting out the 1m
	// default. Generating today stores nothing new (no flow today)
	// but still sweeps rows older than yesterday.
	if _, err := l.SetKeyPruneInterval(time.Nanosecond); err != nil {
		t.Fatalf("SetKeyPruneInterval: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	today := time.Now().UTC().Format("2006-01-02")
	if status, out := postLargeTxReports(t, ts, `{"day":"`+today+`"}`); status != http.StatusOK {
		t.Fatalf("generate today: status = %d, body = %v", status, out)
	}
	if code, body := getJSON(t, ts.URL+path); code != http.StatusNotFound {
		t.Errorf("GET after prune status = %d, want 404 (body=%v)", code, body)
	}
}

// The readback is read-only: no audit event lands and the ledger
// version does not move, on a hit or a miss.
func TestHTTPGetLargeTxReportReadOnly(t *testing.T) {
	l, ts, day := seedLargeTxGetServer(t)
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	if code, _ := getJSON(t, ts.URL+"/compliance/large-tx-reports/A/"+day+"/USD/inflow"); code != http.StatusOK {
		t.Fatalf("GET hit status = %d, want 200", code)
	}
	if code, _ := getJSON(t, ts.URL+"/compliance/large-tx-reports/Z/"+day+"/USD/inflow"); code != http.StatusNotFound {
		t.Fatalf("GET miss status = %d, want 404", code)
	}
	writtenAfter, _, _ := l.AuditStats()
	if writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if l.Version() != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, l.Version())
	}
}

func TestHTTPGetLargeTxReportMethodNotAllowed(t *testing.T) {
	_, ts, day := seedLargeTxGetServer(t)
	resp, err := http.Post(ts.URL+"/compliance/large-tx-reports/A/"+day+"/USD/inflow", "application/json", nil)
	if err != nil {
		t.Fatalf("POST single report: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
