package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedCollateralListServer pledges three positions through the ledger
// API: trader holds bond-2028 and equity-7, other holds bond-2028.
// Asset order for trader is bond-2028, equity-7.
func seedCollateralListServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	al, err := ledger.NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(ledger.WithAuditLog(al))
	for _, tc := range []struct {
		account  ledger.AccountID
		asset    string
		quantity int64
		unit     int64
		haircut  int64
	}{
		{"trader", "equity-7", 40, 2500, 5000},
		{"trader", "bond-2028", 10, 10000, 2500},
		{"other", "bond-2028", 3, 10000, 1000},
	} {
		if _, err := l.PledgeCollateral(tc.account, tc.asset, tc.quantity, tc.unit, tc.haircut); err != nil {
			t.Fatalf("PledgeCollateral %s/%s: %v", tc.account, tc.asset, err)
		}
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func collateralListRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["positions"].([]any)
	if !ok {
		t.Fatalf("positions = %v, want a JSON array", body["positions"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

// Positions come back sorted by asset ID with every field intact.
func TestHTTPListCollateralPositionsSortedFields(t *testing.T) {
	_, url := seedCollateralListServer(t)
	code, body := getJSON(t, url+"/collateral/trader")
	if code != http.StatusOK {
		t.Fatalf("GET /collateral/trader status = %d, want 200 (body=%v)", code, body)
	}
	if body["account"] != "trader" {
		t.Errorf("account = %v, want trader", body["account"])
	}
	rows := collateralListRows(t, body)
	if len(rows) != 2 {
		t.Fatalf("positions = %d rows, want 2 (%v)", len(rows), rows)
	}
	if rows[0]["asset_id"] != "bond-2028" || rows[1]["asset_id"] != "equity-7" {
		t.Errorf("asset order = %v, %v; want bond-2028, equity-7",
			rows[0]["asset_id"], rows[1]["asset_id"])
	}
	bond := rows[0]
	if bond["account"] != "trader" || bond["quantity"] != float64(10) ||
		bond["unit_value_cents"] != float64(10000) || bond["haircut_bps"] != float64(2500) {
		t.Errorf("bond row = %v, want trader/10/10000/2500", bond)
	}
	if _, ok := bond["pledged_at"].(string); !ok {
		t.Errorf("pledged_at = %v, want an RFC3339 string", bond["pledged_at"])
	}
	equity := rows[1]
	if equity["quantity"] != float64(40) || equity["unit_value_cents"] != float64(2500) ||
		equity["haircut_bps"] != float64(5000) {
		t.Errorf("equity row = %v, want 40/2500/5000", equity)
	}
}

// An account with no pledges is an empty list, never null, never 404.
func TestHTTPListCollateralPositionsEmptyAccount(t *testing.T) {
	l, url := seedCollateralListServer(t)
	if _, err := l.PledgeCollateral("empty-soon", "bond-2028", 1, 10000, 0); err != nil {
		t.Fatalf("PledgeCollateral: %v", err)
	}
	if _, err := l.ReleaseCollateral("empty-soon", "bond-2028", 1); err != nil {
		t.Fatalf("ReleaseCollateral: %v", err)
	}
	code, body := getJSON(t, url+"/collateral/empty-soon")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := collateralListRows(t, body); len(rows) != 0 {
		t.Errorf("positions = %v, want []", rows)
	}
}

// An unknown account reads the same as an empty one.
func TestHTTPListCollateralPositionsUnknownAccount(t *testing.T) {
	_, url := seedCollateralListServer(t)
	code, body := getJSON(t, url+"/collateral/never-seen")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if body["account"] != "never-seen" {
		t.Errorf("account = %v, want never-seen", body["account"])
	}
	if rows := collateralListRows(t, body); len(rows) != 0 {
		t.Errorf("positions = %v, want []", rows)
	}
}

// Another account's pledges never leak into the list.
func TestHTTPListCollateralPositionsAccountIsolation(t *testing.T) {
	_, url := seedCollateralListServer(t)
	code, body := getJSON(t, url+"/collateral/other")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := collateralListRows(t, body)
	if len(rows) != 1 || rows[0]["account"] != "other" || rows[0]["quantity"] != float64(3) {
		t.Errorf("positions = %v, want only other's bond-2028 x3", rows)
	}
}

// A haircut revision is visible on the next inventory read.
func TestHTTPListCollateralPositionsAfterHaircutAmend(t *testing.T) {
	_, url := seedCollateralListServer(t)
	code, _ := postJSON(t, url+"/collateral/trader/bond-2028/haircut", `{"haircut_bps":3000}`)
	if code != http.StatusOK {
		t.Fatalf("POST haircut status = %d, want 200", code)
	}
	code, body := getJSON(t, url+"/collateral/trader")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body=%v)", code, body)
	}
	rows := collateralListRows(t, body)
	if len(rows) != 2 || rows[0]["haircut_bps"] != float64(3000) {
		t.Errorf("positions = %v, want bond-2028 haircut_bps 3000", rows)
	}
}

// The inventory is read-only: no audit event lands and the ledger
// version does not move.
func TestHTTPListCollateralPositionsReadOnly(t *testing.T) {
	l, url := seedCollateralListServer(t)
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	code, _ := getJSON(t, url+"/collateral/trader")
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

func TestHTTPListCollateralPositionsMethodNotAllowed(t *testing.T) {
	_, url := seedCollateralListServer(t)
	resp, err := http.Post(url+"/collateral/trader", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /collateral/trader: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /collateral/trader status = %d, want 405", resp.StatusCode)
	}
}

// A whitespace-only account segment is a 400, not an empty list.
func TestHTTPListCollateralPositionsBlankAccount(t *testing.T) {
	_, url := seedCollateralListServer(t)
	code, body := getJSON(t, url+"/collateral/%20")
	if code != http.StatusBadRequest {
		t.Errorf("GET /collateral/%%20 status = %d, want 400 (body=%v)", code, body)
	}
}
