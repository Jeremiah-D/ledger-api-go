package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// newFixedAssetGetServer builds an empty ledger behind the router;
// assets are registered through the Go API in each test.
func newFixedAssetGetServer(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv, l
}

// registerFixedAssetForTest registers one asset through the Go API.
func registerFixedAssetForTest(t *testing.T, l *ledger.Ledger, asset ledger.FixedAsset) {
	t.Helper()
	if err := l.RegisterFixedAsset(asset); err != nil {
		t.Fatalf("RegisterFixedAsset %s: %v", asset.ID, err)
	}
}

// depreciateForTest books one month of depreciation through the Go API.
func depreciateForTest(t *testing.T, l *ledger.Ledger, assetID string, asof time.Time) ledger.JournalEntry {
	t.Helper()
	entry, _, err := l.Depreciate(assetID, "depr-expense", "accum-depr", asof)
	if err != nil {
		t.Fatalf("Depreciate %s %s: %v", assetID, asof.Format("2006-01"), err)
	}
	return entry
}

// getFixedAsset reads GET /fixed-assets/{id} and returns status+body.
func getFixedAsset(t *testing.T, srv *httptest.Server, id string) (int, map[string]any) {
	t.Helper()
	return getJSON(t, srv.URL+"/fixed-assets/"+id)
}

// assertFixedAssetFigures checks the accumulated/remaining pair.
func assertFixedAssetFigures(t *testing.T, body map[string]any, accumulated, remaining float64) {
	t.Helper()
	if body["accumulated_depreciation_cents"] != accumulated ||
		body["remaining_depreciable_cents"] != remaining {
		t.Fatalf("figures = accumulated %v remaining %v, want %v/%v (body %v)",
			body["accumulated_depreciation_cents"], body["remaining_depreciable_cents"],
			accumulated, remaining, body)
	}
}

func TestGetFixedAssetRegisteredNoDepreciation(t *testing.T) {
	srv, l := newFixedAssetGetServer(t)
	registerFixedAssetForTest(t, l, ledger.FixedAsset{
		ID: "srv-001", Account: "fixed-assets:servers",
		CostCents: 1_200_000, Currency: "USD", SalvageCents: 120_000,
		UsefulLifeMonths: 36, Method: ledger.DepreciationStraightLine,
	})

	code, body := getFixedAsset(t, srv, "srv-001")
	if code != http.StatusOK {
		t.Fatalf("GET fixed asset = %d: %v, want 200", code, body)
	}
	asset, ok := body["fixed_asset"].(map[string]any)
	if !ok {
		t.Fatalf("fixed_asset = %v, want object", body["fixed_asset"])
	}
	if asset["id"] != "srv-001" || asset["account"] != "fixed-assets:servers" ||
		asset["cost_cents"] != float64(1_200_000) || asset["currency"] != "USD" ||
		asset["salvage_cents"] != float64(120_000) ||
		asset["useful_life_months"] != float64(36) ||
		asset["method"] != ledger.DepreciationStraightLine {
		t.Fatalf("fixed_asset = %v, want exact master record", asset)
	}
	// Nothing booked yet: accumulated 0, remaining is the whole base.
	assertFixedAssetFigures(t, body, 0, 1_080_000)
}

func TestGetFixedAssetAfterOneMonth(t *testing.T) {
	srv, l := newFixedAssetGetServer(t)
	registerFixedAssetForTest(t, l, ledger.FixedAsset{
		ID: "srv-001", Account: "fixed-assets:servers",
		CostCents: 1_200_000, Currency: "USD", SalvageCents: 0,
		UsefulLifeMonths: 36, Method: ledger.DepreciationStraightLine,
	})
	// floor(1_200_000 / 36) = 33333 for March 2026.
	depreciateForTest(t, l, "srv-001", time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC))

	code, body := getFixedAsset(t, srv, "srv-001")
	if code != http.StatusOK {
		t.Fatalf("GET fixed asset = %d: %v, want 200", code, body)
	}
	assertFixedAssetFigures(t, body, 33333, 1_200_000-33333)
}

func TestGetFixedAssetAfterReversal(t *testing.T) {
	srv, l := newFixedAssetGetServer(t)
	registerFixedAssetForTest(t, l, ledger.FixedAsset{
		ID: "srv-001", Account: "fixed-assets:servers",
		CostCents: 1_200_000, Currency: "USD", SalvageCents: 0,
		UsefulLifeMonths: 36, Method: ledger.DepreciationStraightLine,
	})
	entry := depreciateForTest(t, l, "srv-001", time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC))
	if _, _, err := l.ReverseEntry(entry.ID, "fix-march"); err != nil {
		t.Fatalf("ReverseEntry %s: %v", entry.ID, err)
	}

	// The reversed month nets out: accumulated back to zero.
	code, body := getFixedAsset(t, srv, "srv-001")
	if code != http.StatusOK {
		t.Fatalf("GET fixed asset = %d: %v, want 200", code, body)
	}
	assertFixedAssetFigures(t, body, 0, 1_200_000)
}

func TestGetFixedAssetFullyDepreciated(t *testing.T) {
	srv, l := newFixedAssetGetServer(t)
	registerFixedAssetForTest(t, l, ledger.FixedAsset{
		ID: "lap-001", Account: "fixed-assets:laptops",
		CostCents: 120_000, Currency: "USD", SalvageCents: 20_000,
		UsefulLifeMonths: 2, Method: ledger.DepreciationStraightLine,
	})
	depreciateForTest(t, l, "lap-001", time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC))
	depreciateForTest(t, l, "lap-001", time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC))

	// Base exhausted: remaining exactly 0, master record still reads.
	code, body := getFixedAsset(t, srv, "lap-001")
	if code != http.StatusOK {
		t.Fatalf("GET fixed asset = %d: %v, want 200", code, body)
	}
	assertFixedAssetFigures(t, body, 100_000, 0)
}

func TestGetFixedAssetDoubleDeclining(t *testing.T) {
	srv, l := newFixedAssetGetServer(t)
	registerFixedAssetForTest(t, l, ledger.FixedAsset{
		ID: "veh-001", Account: "fixed-assets:vehicles",
		CostCents: 1_200_000, Currency: "EUR", SalvageCents: 0,
		UsefulLifeMonths: 36, Method: ledger.DepreciationDoubleDeclining,
	})
	// floor(1_200_000 * 2 / 36) = 66666 for the first month.
	depreciateForTest(t, l, "veh-001", time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC))

	code, body := getFixedAsset(t, srv, "veh-001")
	if code != http.StatusOK {
		t.Fatalf("GET fixed asset = %d: %v, want 200", code, body)
	}
	asset := body["fixed_asset"].(map[string]any)
	if asset["method"] != ledger.DepreciationDoubleDeclining || asset["currency"] != "EUR" {
		t.Fatalf("fixed_asset = %v, want double-declining EUR", asset)
	}
	assertFixedAssetFigures(t, body, 66666, 1_200_000-66666)
}

func TestGetFixedAssetUnknown404(t *testing.T) {
	srv, _ := newFixedAssetGetServer(t)

	code, body := getFixedAsset(t, srv, "ghost-001")
	if code != http.StatusNotFound {
		t.Fatalf("GET unknown asset = %d: %v, want 404", code, body)
	}
	if body["error"] != ledger.ErrFixedAssetNotFound.Error() {
		t.Fatalf("error = %v, want %q", body["error"], ledger.ErrFixedAssetNotFound.Error())
	}
}

func TestGetFixedAssetNonGET405(t *testing.T) {
	srv, l := newFixedAssetGetServer(t)
	registerFixedAssetForTest(t, l, ledger.FixedAsset{
		ID: "srv-001", Account: "fixed-assets:servers",
		CostCents: 1_200_000, Currency: "USD", SalvageCents: 0,
		UsefulLifeMonths: 36, Method: ledger.DepreciationStraightLine,
	})

	resp, err := http.Post(srv.URL+"/fixed-assets/srv-001", "application/json", nil)
	if err != nil {
		t.Fatalf("POST fixed asset: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST fixed asset = %d, want 405", resp.StatusCode)
	}
}

func TestGetFixedAssetReadOnly(t *testing.T) {
	srv, l := newFixedAssetGetServer(t)
	registerFixedAssetForTest(t, l, ledger.FixedAsset{
		ID: "srv-001", Account: "fixed-assets:servers",
		CostCents: 1_200_000, Currency: "USD", SalvageCents: 0,
		UsefulLifeMonths: 36, Method: ledger.DepreciationStraightLine,
	})
	depreciateForTest(t, l, "srv-001", time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC))

	versionBefore := l.Version()
	auditBefore, _, _ := l.AuditStats()
	for i := 0; i < 2; i++ {
		code, body := getFixedAsset(t, srv, "srv-001")
		if code != http.StatusOK {
			t.Fatalf("GET fixed asset #%d = %d: %v, want 200", i, code, body)
		}
		assertFixedAssetFigures(t, body, 33333, 1_200_000-33333)
	}
	if got := l.Version(); got != versionBefore {
		t.Fatalf("version moved on read: %d -> %d", versionBefore, got)
	}
	if auditAfter, _, _ := l.AuditStats(); auditAfter != auditBefore {
		t.Fatalf("audit written on read: %d -> %d", auditBefore, auditAfter)
	}
}

func TestGetFixedAssetAgreesWithMemoListing(t *testing.T) {
	srv, l := newFixedAssetGetServer(t)
	registerFixedAssetForTest(t, l, ledger.FixedAsset{
		ID: "srv-001", Account: "fixed-assets:servers",
		CostCents: 1_200_000, Currency: "USD", SalvageCents: 0,
		UsefulLifeMonths: 36, Method: ledger.DepreciationStraightLine,
	})
	depreciateForTest(t, l, "srv-001", time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC))
	depreciateForTest(t, l, "srv-001", time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC))

	code, body := getFixedAsset(t, srv, "srv-001")
	if code != http.StatusOK {
		t.Fatalf("GET fixed asset = %d: %v, want 200", code, body)
	}

	resp, err := http.Get(srv.URL + "/entries?memo=depreciation:straight-line")
	if err != nil {
		t.Fatalf("GET /entries?memo=: %v", err)
	}
	defer resp.Body.Close()
	var listing struct {
		Entries []ledger.JournalEntry `json:"entries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listing); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	var sum int64
	for _, e := range listing.Entries {
		sum += e.AmountCents
	}
	if len(listing.Entries) != 2 || float64(sum) != body["accumulated_depreciation_cents"] {
		t.Fatalf("memo listing = %d entries summing %d, want 2 summing %v",
			len(listing.Entries), sum, body["accumulated_depreciation_cents"])
	}
}
