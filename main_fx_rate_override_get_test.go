package main

import (
	"math/big"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// getFXRateOverrideRow fetches one override and returns its row,
// asserting the envelope is exactly {"fx_rate_override": {...}}.
func getFXRateOverrideRow(t *testing.T, url, path string) map[string]any {
	t.Helper()
	code, body := getJSON(t, url+path)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body=%v)", path, code, body)
	}
	if len(body) != 1 {
		t.Fatalf("GET %s envelope keys = %v, want exactly {fx_rate_override}", path, body)
	}
	row, ok := body["fx_rate_override"].(map[string]any)
	if !ok {
		t.Fatalf("GET %s fx_rate_override = %v, want a JSON object", path, body["fx_rate_override"])
	}
	return row
}

func TestHTTPGetFXRateOverridePendingFields(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	row := getFXRateOverrideRow(t, url, "/fx-rate-overrides/USD/GBP")
	if row["from_currency"] != "USD" || row["to_currency"] != "GBP" ||
		row["status"] != "pending" || row["proposer"] != "alice" ||
		row["reason"] != "feed quote looks stale" || row["ttl"] != "30m0s" {
		t.Errorf("pending row = %v", row)
	}
	// The proposed 78/100 is stored reduced as 39/50.
	if row["num"] != float64(39) || row["den"] != float64(50) ||
		row["market_num"] != float64(79) || row["market_den"] != float64(100) {
		t.Errorf("pending rates = %v, want 39/50 vs market 79/100", row)
	}
	if _, ok := row["approver"]; ok {
		t.Errorf("pending row = %v, want approver absent", row)
	}
}

func TestHTTPGetFXRateOverrideActiveFields(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	row := getFXRateOverrideRow(t, url, "/fx-rate-overrides/USD/EUR")
	if row["status"] != "active" || row["approver"] != "bob" {
		t.Errorf("active row = %v, want active approved by bob", row)
	}
	if _, ok := row["expires_at"]; !ok {
		t.Errorf("active row missing expires_at: %v", row)
	}
	if _, ok := row["approved_at"]; !ok {
		t.Errorf("active row missing approved_at: %v", row)
	}
	stored, ok := l.GetRateOverride("USD", "EUR")
	if !ok {
		t.Fatalf("GetRateOverride USD->EUR missing after seed")
	}
	if row["effective_version"] != float64(stored.EffectiveVersion) {
		t.Errorf("effective_version = %v, want %d", row["effective_version"], stored.EffectiveVersion)
	}
}

func TestHTTPGetFXRateOverrideRejectedTerminal(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	row := getFXRateOverrideRow(t, url, "/fx-rate-overrides/EUR/USD")
	if row["status"] != "rejected" || row["proposer"] != "alice" {
		t.Errorf("rejected row = %v, want rejected proposed by alice", row)
	}
	if _, ok := row["approver"]; ok {
		t.Errorf("rejected row = %v, want approver absent (rejection leaves it unset)", row)
	}
}

func TestHTTPGetFXRateOverrideLowercaseNormalizes(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	row := getFXRateOverrideRow(t, url, "/fx-rate-overrides/%20usd%20/eur")
	if row["from_currency"] != "USD" || row["to_currency"] != "EUR" ||
		row["status"] != "active" {
		t.Errorf("row = %v, want the USD->EUR active override", row)
	}
}

func TestHTTPGetFXRateOverrideReversePair404(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	// USD->EUR was proposed; EUR->USD is a different record
	// (rejected), and GBP->EUR was never proposed at all.
	code, body := getJSON(t, url+"/fx-rate-overrides/GBP/EUR")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != "ledger: FX rate override not found" {
		t.Errorf("error = %v, want %q", body["error"], "ledger: FX rate override not found")
	}
	if body["error"] != ledger.ErrRateOverrideNotFound.Error() {
		t.Errorf("error = %v, want the ErrRateOverrideNotFound wording", body["error"])
	}
	// The list filter for the same pair goes empty, not 404.
	code, body = getJSON(t, url+"/fx-rate-overrides?from_currency=GBP&to_currency=EUR")
	if code != http.StatusOK || len(fxRateOverrideRows(t, body)) != 0 {
		t.Errorf("list filter = %d %v, want 200 empty", code, body)
	}
}

func TestHTTPGetFXRateOverrideInvalidCurrency400(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	for _, path := range []string{
		"/fx-rate-overrides/US/EUR", "/fx-rate-overrides/USD/EURX",
		"/fx-rate-overrides/U1D/EUR", "/fx-rate-overrides/USD/eu",
	} {
		if code, body := getJSON(t, url+path); code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", path, code, body)
		}
	}
	if code, body := getJSON(t, url+"/fx-rate-overrides/%20%20/EUR"); code != http.StatusBadRequest {
		t.Errorf("blank from status = %d, want 400 (body=%v)", code, body)
	} else if body["error"] != "from_currency is required" {
		t.Errorf("blank from error = %v, want %q", body["error"], "from_currency is required")
	}
	if code, body := getJSON(t, url+"/fx-rate-overrides/USD/%20%20"); code != http.StatusBadRequest {
		t.Errorf("blank to status = %d, want 400 (body=%v)", code, body)
	} else if body["error"] != "to_currency is required" {
		t.Errorf("blank to error = %v, want %q", body["error"], "to_currency is required")
	}
}

func TestHTTPGetFXRateOverrideNonGET405(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodPost, http.MethodDelete} {
		req, err := http.NewRequest(method, url+"/fx-rate-overrides/USD/EUR", strings.NewReader(""))
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /fx-rate-overrides/USD/EUR: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
	if _, ok := l.GetRateOverride("USD", "EUR"); !ok {
		t.Errorf("override gone after refused writes, want USD->EUR still present")
	}
}

// The single read never sweeps expiry: an active override past
// its ExpiresAt reads back its stored "active" status until an
// operator sweep marks it, and repeated reads are stable.
func TestHTTPGetFXRateOverrideNoExpirySweep(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	if err := l.SetFXRate("USD", "EUR", 108, 100); err != nil {
		t.Fatalf("SetFXRate: %v", err)
	}
	if err := l.SetRateOverride("USD", "EUR", big.NewRat(100, 100), time.Nanosecond, "feed quote looks stale", "alice"); err != nil {
		t.Fatalf("SetRateOverride: %v", err)
	}
	if err := l.ApproveRateOverride("USD", "EUR", "bob"); err != nil {
		t.Fatalf("ApproveRateOverride: %v", err)
	}
	time.Sleep(2 * time.Millisecond) // now past ExpiresAt, unswept
	for i := 0; i < 3; i++ {
		row := getFXRateOverrideRow(t, url, "/fx-rate-overrides/USD/EUR")
		if row["status"] != "active" {
			t.Errorf("read %d status = %v, want stored active (no sweep)", i, row["status"])
		}
	}
	if stored, _ := l.GetRateOverride("USD", "EUR"); stored.Status != ledger.RateOverrideStatusActive {
		t.Errorf("stored status = %q, want still active after reads", stored.Status)
	}
	if n := l.ExpireRateOverrides(); n != 1 {
		t.Errorf("ExpireRateOverrides = %d, want 1 (sweep still marks it)", n)
	}
	row := getFXRateOverrideRow(t, url, "/fx-rate-overrides/USD/EUR")
	if row["status"] != "expired" {
		t.Errorf("post-sweep status = %v, want expired", row["status"])
	}
}

// The single read is pure: repeated reads are stable, the book
// is unchanged, and no audit event or version bump lands.
func TestHTTPGetFXRateOverridePureRead(t *testing.T) {
	l, url := seedFXRateOverridesServer(t)
	seedFourFXRateOverrides(t, l)
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	bookBefore := l.RateOverrides()
	var first map[string]any
	for i := 0; i < 3; i++ {
		row := getFXRateOverrideRow(t, url, "/fx-rate-overrides/USD/EUR")
		if first == nil {
			first = row
		} else if !reflect.DeepEqual(first, row) {
			t.Errorf("read %d = %v, want stable %v", i, row, first)
		}
	}
	if after := l.RateOverrides(); !reflect.DeepEqual(bookBefore, after) {
		t.Errorf("single read changed the book:\nbefore=%+v\nafter=%+v", bookBefore, after)
	}
	writtenAfter, _, _ := l.AuditStats()
	if writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if l.Version() != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, l.Version())
	}
}
