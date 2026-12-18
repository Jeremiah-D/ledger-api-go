package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedCollateralCoverageServer pledges trader 10 units of bond-2028
// @ 10000c with a 25% haircut (effective 75000c) and sets a 125%
// USD coverage requirement. No draw is booked; each test draws (or
// not) as its scenario needs.
func seedCollateralCoverageServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	al, err := ledger.NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(ledger.WithAuditLog(al))
	if _, err := l.PledgeCollateral("trader", "bond-2028", 10, 10000, 2500); err != nil {
		t.Fatalf("PledgeCollateral: %v", err)
	}
	if _, err := l.SetCollateralRequirement("trader", "USD", 12500); err != nil {
		t.Fatalf("SetCollateralRequirement: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

// drawCollateralCoverage books a covered draw against trader in
// currency: crediting trader leaves its balance negative by amount.
func drawCollateralCoverage(t *testing.T, l *ledger.Ledger, id string, amount int64, currency string) {
	t.Helper()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: id, DebitAccount: "expense", CreditAccount: "trader",
		AmountCents: amount, Currency: currency,
	}); err != nil {
		t.Fatalf("draw %s %d %s: %v", id, amount, currency, err)
	}
}

// A covered draw reads back exact values with margin_call false and
// exactly the documented key set; the empty ?currency= resolves to
// and echoes USD.
func TestHTTPGetCollateralCoverageCovered(t *testing.T) {
	l, url := seedCollateralCoverageServer(t)
	drawCollateralCoverage(t, l, "cov-draw-1", 50000, "USD")
	code, body := getJSON(t, url+"/collateral/trader/coverage")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 7 {
		t.Errorf("keys = %v, want exactly the 7 documented keys", body)
	}
	if body["account"] != "trader" || body["currency"] != "USD" ||
		body["effective_cents"] != float64(75000) ||
		body["drawn_cents"] != float64(50000) ||
		body["coverage_bps"] != float64(15000) ||
		body["min_coverage_bps"] != float64(12500) ||
		body["margin_call"] != false {
		t.Errorf("body = %v, want trader/USD/75000/50000/15000/12500/false", body)
	}
}

// Coverage below the requirement reads margin_call true.
func TestHTTPGetCollateralCoverageMarginCall(t *testing.T) {
	l, url := seedCollateralCoverageServer(t)
	drawCollateralCoverage(t, l, "cov-draw-2", 50000, "USD")
	// Haircut 25% -> 60%: effective 40000, coverage 8000 < 12500.
	code, _ := postJSON(t, url+"/collateral/trader/bond-2028/haircut", `{"haircut_bps":6000}`)
	if code != http.StatusOK {
		t.Fatalf("POST haircut status = %d, want 200", code)
	}
	code, body := getJSON(t, url+"/collateral/trader/coverage")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if body["effective_cents"] != float64(40000) ||
		body["drawn_cents"] != float64(50000) ||
		body["coverage_bps"] != float64(8000) ||
		body["margin_call"] != true {
		t.Errorf("body = %v, want effective 40000, drawn 50000, coverage 8000, margin_call true", body)
	}
}

// Nothing drawn: coverage_bps is -1 and margin_call stays false.
func TestHTTPGetCollateralCoverageNoDraw(t *testing.T) {
	_, url := seedCollateralCoverageServer(t)
	code, body := getJSON(t, url+"/collateral/trader/coverage")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if body["effective_cents"] != float64(75000) ||
		body["drawn_cents"] != float64(0) ||
		body["coverage_bps"] != float64(-1) ||
		body["margin_call"] != false {
		t.Errorf("body = %v, want effective 75000, drawn 0, coverage -1, margin_call false", body)
	}
}

// A pledged account with no coverage requirement is 404, not a
// zero-valued readback.
func TestHTTPGetCollateralCoverageNoRequirement(t *testing.T) {
	l, url := seedCollateralCoverageServer(t)
	if _, err := l.PledgeCollateral("unrequired", "bond-2028", 1, 10000, 0); err != nil {
		t.Fatalf("PledgeCollateral: %v", err)
	}
	code, body := getJSON(t, url+"/collateral/unrequired/coverage")
	if code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 (body=%v)", code, body)
	}
}

// An unknown account is 404 the same way.
func TestHTTPGetCollateralCoverageUnknownAccount(t *testing.T) {
	_, url := seedCollateralCoverageServer(t)
	code, body := getJSON(t, url+"/collateral/never-seen/coverage")
	if code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 (body=%v)", code, body)
	}
}

// A non-default requirement currency reads back through ?currency=,
// and the default-currency read does not see it.
func TestHTTPGetCollateralCoverageNonDefaultCurrency(t *testing.T) {
	l, url := seedCollateralCoverageServer(t)
	if _, err := l.SetCollateralRequirement("eur-trader", "EUR", 10000); err != nil {
		t.Fatalf("SetCollateralRequirement EUR: %v", err)
	}
	if _, err := l.PledgeCollateral("eur-trader", "bond-2028", 10, 10000, 2500); err != nil {
		t.Fatalf("PledgeCollateral: %v", err)
	}
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "cov-draw-eur", DebitAccount: "expense", CreditAccount: "eur-trader",
		AmountCents: 50000, Currency: "EUR",
	}); err != nil {
		t.Fatalf("EUR draw: %v", err)
	}
	code, body := getJSON(t, url+"/collateral/eur-trader/coverage?currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if body["currency"] != "EUR" ||
		body["effective_cents"] != float64(75000) ||
		body["drawn_cents"] != float64(50000) ||
		body["coverage_bps"] != float64(15000) ||
		body["min_coverage_bps"] != float64(10000) ||
		body["margin_call"] != false {
		t.Errorf("body = %v, want EUR/75000/50000/15000/10000/false", body)
	}
	code, body = getJSON(t, url+"/collateral/eur-trader/coverage")
	if code != http.StatusNotFound {
		t.Errorf("default-currency status = %d, want 404 (body=%v)", code, body)
	}
}

// A haircut revision moves the effective value on the next read.
func TestHTTPGetCollateralCoverageAfterHaircutAmend(t *testing.T) {
	l, url := seedCollateralCoverageServer(t)
	drawCollateralCoverage(t, l, "cov-draw-3", 50000, "USD")
	code, _ := postJSON(t, url+"/collateral/trader/bond-2028/haircut", `{"haircut_bps":3000}`)
	if code != http.StatusOK {
		t.Fatalf("POST haircut status = %d, want 200", code)
	}
	code, body := getJSON(t, url+"/collateral/trader/coverage")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if body["effective_cents"] != float64(70000) ||
		body["coverage_bps"] != float64(14000) ||
		body["margin_call"] != false {
		t.Errorf("body = %v, want effective 70000, coverage 14000, margin_call false", body)
	}
}

// The readback is pure even while breaching: reading a margin-call
// state records no collateral_margin_call audit event and moves no
// version (the handler must not call CheckMarginCall).
func TestHTTPGetCollateralCoverageReadOnly(t *testing.T) {
	l, url := seedCollateralCoverageServer(t)
	drawCollateralCoverage(t, l, "cov-draw-4", 50000, "USD")
	code, _ := postJSON(t, url+"/collateral/trader/bond-2028/haircut", `{"haircut_bps":6000}`)
	if code != http.StatusOK {
		t.Fatalf("POST haircut status = %d, want 200", code)
	}
	// The audit writer is asynchronous: wait for the six seed events
	// (signing-disabled, pledge, requirement, draw, haircut amend,
	// margin call) to flush before taking the baseline, or the
	// margin-call event can land mid-read and look like the read
	// emitted it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		written, _, _ := l.AuditStats()
		if written >= 6 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit written = %d, want the 6 seed events flushed", written)
		}
		time.Sleep(5 * time.Millisecond)
	}
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	code, body := getJSON(t, url+"/collateral/trader/coverage")
	if code != http.StatusOK || body["margin_call"] != true {
		t.Fatalf("status = %d body=%v, want 200 margin_call true", code, body)
	}
	// Give a wrongly-emitted event a chance to flush before
	// asserting the count held.
	time.Sleep(200 * time.Millisecond)
	writtenAfter, _, _ := l.AuditStats()
	if writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if l.Version() != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, l.Version())
	}
}

func TestHTTPGetCollateralCoverageMethodNotAllowed(t *testing.T) {
	_, url := seedCollateralCoverageServer(t)
	resp, err := http.Post(url+"/collateral/trader/coverage", "application/json", nil)
	if err != nil {
		t.Fatalf("POST coverage: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}

// A whitespace-only account segment is a 400, not a 404.
func TestHTTPGetCollateralCoverageBlankAccount(t *testing.T) {
	_, url := seedCollateralCoverageServer(t)
	code, body := getJSON(t, url+"/collateral/%20/coverage")
	if code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 (body=%v)", code, body)
	}
}
