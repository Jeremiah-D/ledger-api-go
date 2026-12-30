package main

import (
	"net/http"
	"testing"
)

// A pledged position reads back in the {"collateral": {...}}
// envelope with every field intact.
func TestHTTPGetCollateralPositionHit(t *testing.T) {
	_, url := seedCollateralListServer(t)
	code, body := getJSON(t, url+"/collateral/trader/bond-2028")
	if code != http.StatusOK {
		t.Fatalf("GET /collateral/trader/bond-2028 status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("keys = %v, want exactly the collateral envelope key", body)
	}
	pledge, ok := body["collateral"].(map[string]any)
	if !ok {
		t.Fatalf("collateral = %v, want a JSON object", body["collateral"])
	}
	if pledge["account"] != "trader" || pledge["asset_id"] != "bond-2028" ||
		pledge["quantity"] != float64(10) || pledge["unit_value_cents"] != float64(10000) ||
		pledge["haircut_bps"] != float64(2500) {
		t.Errorf("pledge = %v, want trader/bond-2028/10/10000/2500", pledge)
	}
	if _, ok := pledge["pledged_at"].(string); !ok {
		t.Errorf("pledged_at = %v, want an RFC3339 string", pledge["pledged_at"])
	}
}

// An unpledged asset, an unknown account, and another account's
// asset are all 404 — the single read never leaks across accounts.
func TestHTTPGetCollateralPositionNotFound(t *testing.T) {
	_, url := seedCollateralListServer(t)
	for _, path := range []string{
		"/collateral/trader/never-pledged",
		"/collateral/never-seen/bond-2028",
		"/collateral/other/equity-7", // pledged by trader, not other
	} {
		code, body := getJSON(t, url+path)
		if code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404 (body=%v)", path, code, body)
		}
	}
}

// The literal coverage segment keeps resolving to the LG-565
// coverage readback, never to the single-position read — even when
// an asset literally named "coverage" is pledged.
func TestHTTPGetCollateralPositionCoverageRouteWins(t *testing.T) {
	l, url := seedCollateralCoverageServer(t)
	if _, err := l.PledgeCollateral("trader", "coverage", 5, 10000, 1000); err != nil {
		t.Fatalf("PledgeCollateral coverage asset: %v", err)
	}
	code, body := getJSON(t, url+"/collateral/trader/coverage")
	if code != http.StatusOK {
		t.Fatalf("GET /collateral/trader/coverage status = %d, want 200 (body=%v)", code, body)
	}
	if _, ok := body["collateral"]; ok {
		t.Errorf("body = %v, want the coverage payload, not a single pledge", body)
	}
	if body["account"] != "trader" || body["currency"] != "USD" ||
		body["min_coverage_bps"] != float64(12500) {
		t.Errorf("body = %v, want trader/USD coverage with min 12500", body)
	}
	if _, ok := body["effective_cents"]; !ok {
		t.Errorf("body = %v, want effective_cents from the coverage read", body)
	}
	// The ordinary single read still works beside it.
	code, body = getJSON(t, url+"/collateral/trader/bond-2028")
	if code != http.StatusOK {
		t.Fatalf("GET single status = %d, want 200 (body=%v)", code, body)
	}
	if pledge, ok := body["collateral"].(map[string]any); !ok || pledge["asset_id"] != "bond-2028" {
		t.Errorf("body = %v, want the bond-2028 pledge", body)
	}
}

// A whitespace-only account or asset segment is a 400.
func TestHTTPGetCollateralPositionBlankSegment(t *testing.T) {
	_, url := seedCollateralListServer(t)
	for _, path := range []string{"/collateral/%20/bond-2028", "/collateral/trader/%20"} {
		code, body := getJSON(t, url+path)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", path, code, body)
		}
	}
}

// The readback is read-only: no audit event lands and the ledger
// version does not move.
func TestHTTPGetCollateralPositionReadOnly(t *testing.T) {
	l, url := seedCollateralListServer(t)
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	code, _ := getJSON(t, url+"/collateral/trader/bond-2028")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	writtenAfter, _, _ := l.AuditStats()
	if writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if l.Version() != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, l.Version())
	}
}

func TestHTTPGetCollateralPositionMethodNotAllowed(t *testing.T) {
	_, url := seedCollateralListServer(t)
	resp, err := http.Post(url+"/collateral/trader/bond-2028", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /collateral/trader/bond-2028: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}

// A haircut revision is visible on the next single read.
func TestHTTPGetCollateralPositionAfterHaircutAmend(t *testing.T) {
	_, url := seedCollateralListServer(t)
	code, _ := postJSON(t, url+"/collateral/trader/bond-2028/haircut", `{"haircut_bps":3000}`)
	if code != http.StatusOK {
		t.Fatalf("POST haircut status = %d, want 200", code)
	}
	code, body := getJSON(t, url+"/collateral/trader/bond-2028")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body=%v)", code, body)
	}
	pledge, ok := body["collateral"].(map[string]any)
	if !ok || pledge["haircut_bps"] != float64(3000) {
		t.Errorf("body = %v, want haircut_bps 3000", body)
	}
}
