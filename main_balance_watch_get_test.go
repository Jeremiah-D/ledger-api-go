package main

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// getBalanceWatchRow fetches one watch and returns its row, asserting
// the envelope is exactly {"watch": {...}}.
func getBalanceWatchRow(t *testing.T, url, path string) map[string]any {
	t.Helper()
	code, body := getJSON(t, url+path)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body=%v)", path, code, body)
	}
	if len(body) != 1 {
		t.Fatalf("GET %s envelope keys = %v, want exactly {watch}", path, body)
	}
	row, ok := body["watch"].(map[string]any)
	if !ok {
		t.Fatalf("GET %s watch = %v, want a JSON object", path, body["watch"])
	}
	return row
}

func TestHTTPGetBalanceWatchTwoSidedFields(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	row := getBalanceWatchRow(t, url, "/balance-watches/treasury/USD")
	want := map[string]any{
		"account":    "treasury",
		"currency":   "USD",
		"low_cents":  float64(100_000),
		"high_cents": float64(10_000_000),
	}
	if !reflect.DeepEqual(row, want) {
		t.Errorf("row = %v, want exactly %v", row, want)
	}
}

func TestHTTPGetBalanceWatchSingleSideOmitsUnset(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	row := getBalanceWatchRow(t, url, "/balance-watches/cust-123/USD")
	if row["low_cents"] != float64(50_000) {
		t.Errorf("cust-123/USD row = %v, want low_cents 50000", row)
	}
	if _, ok := row["high_cents"]; ok {
		t.Errorf("cust-123/USD row = %v, want high_cents absent", row)
	}
	row = getBalanceWatchRow(t, url, "/balance-watches/alpha/USD")
	if row["high_cents"] != float64(5_000) {
		t.Errorf("alpha/USD row = %v, want high_cents 5000", row)
	}
	if _, ok := row["low_cents"]; ok {
		t.Errorf("alpha/USD row = %v, want low_cents absent", row)
	}
}

func TestHTTPGetBalanceWatchLowercaseCurrencyNormalizes(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	row := getBalanceWatchRow(t, url, "/balance-watches/cust-123/usd")
	if row["currency"] != "USD" || row["low_cents"] != float64(50_000) {
		t.Errorf("row = %v, want the cust-123/USD watch", row)
	}
	// Surrounding whitespace on the account segment is trimmed, but
	// account case is never normalized.
	row = getBalanceWatchRow(t, url, "/balance-watches/%20cust-123%20/EUR")
	if row["account"] != "cust-123" || row["currency"] != "EUR" {
		t.Errorf("row = %v, want the cust-123/EUR watch", row)
	}
	if code, _ := getJSON(t, url+"/balance-watches/CUST-123/USD"); code != http.StatusNotFound {
		t.Errorf("uppercase account status = %d, want 404 (exact match)", code)
	}
}

func TestHTTPGetBalanceWatchUnknownAccount404(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	code, body := getJSON(t, url+"/balance-watches/no-such-account/USD")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != "ledger: balance watch not found" {
		t.Errorf("error = %v, want %q", body["error"], "ledger: balance watch not found")
	}
	if body["error"] != ledger.ErrBalanceWatchNotFound.Error() {
		t.Errorf("error = %v, want the ErrBalanceWatchNotFound wording", body["error"])
	}
}

func TestHTTPGetBalanceWatchKnownAccountUnknownCurrency404(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	// cust-123 is watched in USD and EUR, not JPY: the single read
	// 404s where the list filter for the same pair goes empty.
	code, body := getJSON(t, url+"/balance-watches/cust-123/JPY")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrBalanceWatchNotFound.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrBalanceWatchNotFound.Error())
	}
	requireBalanceWatchKeys(t, url+"/balance-watches?account=cust-123&currency=JPY")
}

func TestHTTPGetBalanceWatchInvalidCurrency400(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	for _, code := range []string{"US", "USDX", "US1"} {
		status, body := getJSON(t, url+"/balance-watches/cust-123/"+code)
		if status != http.StatusBadRequest {
			t.Errorf("currency %s status = %d, want 400 (body=%v)", code, status, body)
		}
		if want := "invalid currency code: " + code; body["error"] != want {
			t.Errorf("currency %s error = %v, want %q", code, body["error"], want)
		}
	}
}

func TestHTTPGetBalanceWatchBlankSegment400(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	if code, body := getJSON(t, url+"/balance-watches/%20%20/USD"); code != http.StatusBadRequest {
		t.Errorf("blank account status = %d, want 400 (body=%v)", code, body)
	} else if body["error"] != "account is required" {
		t.Errorf("blank account error = %v, want %q", body["error"], "account is required")
	}
	if code, body := getJSON(t, url+"/balance-watches/cust-123/%20%20"); code != http.StatusBadRequest {
		t.Errorf("blank currency status = %d, want 400 (body=%v)", code, body)
	} else if body["error"] != "currency is required" {
		t.Errorf("blank currency error = %v, want %q", body["error"], "currency is required")
	}
}

func TestHTTPGetBalanceWatchNonGET405(t *testing.T) {
	l, url := seedBalanceWatchListServer(t)
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodPost, http.MethodDelete} {
		req, err := http.NewRequest(method, url+"/balance-watches/cust-123/USD", strings.NewReader(""))
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /balance-watches/cust-123/USD: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
	if _, ok := l.GetBalanceWatch("cust-123", "USD"); !ok {
		t.Errorf("watch gone after refused writes, want cust-123/USD still configured")
	}
}

// The single read is pure config readback: repeated reads are stable,
// the inventory is unchanged, and no audit event lands.
func TestHTTPGetBalanceWatchPureRead(t *testing.T) {
	l, url := seedBalanceWatchListServer(t)
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	listBefore := l.ListBalanceWatches()
	var first map[string]any
	for i := 0; i < 3; i++ {
		row := getBalanceWatchRow(t, url, "/balance-watches/treasury/USD")
		if first == nil {
			first = row
		} else if !reflect.DeepEqual(first, row) {
			t.Errorf("read %d = %v, want stable %v", i, row, first)
		}
	}
	requireBalanceWatchKeys(t, url+"/balance-watches",
		"alpha/USD", "cust-123/EUR", "cust-123/USD", "treasury/USD")
	if got := l.ListBalanceWatches(); len(got) != len(listBefore) {
		t.Errorf("watches = %v, want unchanged %v", got, listBefore)
	}
	writtenAfter, _, _ := l.AuditStats()
	if writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if l.Version() != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, l.Version())
	}
}
