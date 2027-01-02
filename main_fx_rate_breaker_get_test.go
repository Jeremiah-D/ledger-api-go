package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// getFXRateBreakerRow fetches one breaker and returns its row,
// asserting the envelope is exactly {"fx_rate_breaker": {...}}.
func getFXRateBreakerRow(t *testing.T, url, path string) map[string]any {
	t.Helper()
	code, body := getJSON(t, url+path)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body=%v)", path, code, body)
	}
	if len(body) != 1 {
		t.Fatalf("GET %s envelope keys = %v, want exactly {fx_rate_breaker}", path, body)
	}
	row, ok := body["fx_rate_breaker"].(map[string]any)
	if !ok {
		t.Fatalf("GET %s fx_rate_breaker = %v, want a JSON object", path, body["fx_rate_breaker"])
	}
	return row
}

func TestHTTPGetFXRateBreakerArmedFields(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	row := getFXRateBreakerRow(t, url, "/fx-rate-breakers/USD/EUR")
	if row["from_currency"] != "USD" || row["to_currency"] != "EUR" ||
		row["max_deviation_bps"] != float64(200) ||
		row["anchor_num"] != float64(92) || row["anchor_den"] != float64(100) ||
		row["tripped"] != false {
		t.Errorf("armed row = %v, want USD->EUR 200bps anchored 92/100 untripped", row)
	}
	stored, ok := l.FXRateBreaker("USD", "EUR")
	if !ok {
		t.Fatalf("FXRateBreaker USD->EUR missing after seed")
	}
	if row["anchor_version"] != float64(stored.AnchorVersion) {
		t.Errorf("anchor_version = %v, want %d", row["anchor_version"], stored.AnchorVersion)
	}
	if row["tripped_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("tripped_at = %v, want zero time while untripped", row["tripped_at"])
	}
	if len(row) != 8 {
		t.Errorf("armed row keys = %v, want exactly the 8 list-row keys (trip rate/deviation omitted until tripped)", row)
	}
}

func TestHTTPGetFXRateBreakerTrippedFields(t *testing.T) {
	l := ledger.New(ledger.WithFXAccount("fx-pnl"))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "seed", DebitAccount: "payer", CreditAccount: "bank",
		AmountCents: 100000, Currency: "USD",
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	if err := l.SetFXRate("USD", "EUR", 100, 100); err != nil {
		t.Fatalf("SetFXRate: %v", err)
	}
	if _, err := l.SetFXRateBreaker("USD", "EUR", 500); err != nil {
		t.Fatalf("SetFXRateBreaker: %v", err)
	}
	// 6% move past the 5% budget: the settlement trips it.
	if err := l.SetFXRate("USD", "EUR", 106, 100); err != nil {
		t.Fatalf("SetFXRate move: %v", err)
	}
	if _, err := l.PostTransfer(ledger.Transfer{
		ID: "fx-br-get-1", From: "payer", To: "payee",
		AmountCents: 10000, Currency: "USD", ToCurrency: "EUR",
	}); !errors.Is(err, ledger.ErrFXRateBreakerTripped) {
		t.Fatalf("over-threshold err = %v, want ErrFXRateBreakerTripped", err)
	}
	row := getFXRateBreakerRow(t, srv.URL, "/fx-rate-breakers/USD/EUR")
	if row["tripped"] != true ||
		row["tripped_rate_num"] != float64(106) || row["tripped_rate_den"] != float64(100) ||
		row["tripped_deviation_bps"] != float64(600) {
		t.Errorf("tripped row = %v, want tripped at 106/100 deviation 600", row)
	}
	if at, _ := row["tripped_at"].(string); at == "" || at == "0001-01-01T00:00:00Z" {
		t.Errorf("tripped_at = %v, want the trip time", row["tripped_at"])
	}
	if len(row) != 11 {
		t.Errorf("tripped row keys = %v, want the 8 armed keys plus tripped_rate_num/den and tripped_deviation_bps", row)
	}
}

func TestHTTPGetFXRateBreakerLowercaseNormalizes(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	row := getFXRateBreakerRow(t, url, "/fx-rate-breakers/%20usd%20/eur")
	if row["from_currency"] != "USD" || row["to_currency"] != "EUR" ||
		row["max_deviation_bps"] != float64(200) {
		t.Errorf("row = %v, want the USD->EUR breaker at 200bps", row)
	}
}

func TestHTTPGetFXRateBreakerReversePair404(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	if err := l.SetFXRate("USD", "EUR", 92, 100); err != nil {
		t.Fatalf("SetFXRate: %v", err)
	}
	if _, err := l.SetFXRateBreaker("USD", "EUR", 200); err != nil {
		t.Fatalf("SetFXRateBreaker: %v", err)
	}
	// USD->EUR is configured; the reverse direction is not.
	code, body := getJSON(t, url+"/fx-rate-breakers/EUR/USD")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != "ledger: FX rate breaker not configured for currency pair" {
		t.Errorf("error = %v, want %q", body["error"],
			"ledger: FX rate breaker not configured for currency pair")
	}
	if body["error"] != ledger.ErrFXRateBreakerNotConfigured.Error() {
		t.Errorf("error = %v, want the ErrFXRateBreakerNotConfigured wording", body["error"])
	}
	// The list filter for the same pair goes empty, not 404.
	code, body = getJSON(t, url+"/fx-rate-breakers?from_currency=EUR&to_currency=USD")
	if code != http.StatusOK || len(fxRateBreakerRows(t, body)) != 0 {
		t.Errorf("list filter = %d %v, want 200 empty", code, body)
	}
}

func TestHTTPGetFXRateBreakerInvalidCurrency400(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	for _, path := range []string{
		"/fx-rate-breakers/US/EUR", "/fx-rate-breakers/USD/EURX",
		"/fx-rate-breakers/U1D/EUR", "/fx-rate-breakers/USD/eu",
	} {
		if code, body := getJSON(t, url+path); code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", path, code, body)
		}
	}
	if code, body := getJSON(t, url+"/fx-rate-breakers/%20%20/EUR"); code != http.StatusBadRequest {
		t.Errorf("blank from status = %d, want 400 (body=%v)", code, body)
	} else if body["error"] != "from_currency is required" {
		t.Errorf("blank from error = %v, want %q", body["error"], "from_currency is required")
	}
	if code, body := getJSON(t, url+"/fx-rate-breakers/USD/%20%20"); code != http.StatusBadRequest {
		t.Errorf("blank to status = %d, want 400 (body=%v)", code, body)
	} else if body["error"] != "to_currency is required" {
		t.Errorf("blank to error = %v, want %q", body["error"], "to_currency is required")
	}
}

func TestHTTPGetFXRateBreakerNonGET405(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodPost, http.MethodDelete} {
		req, err := http.NewRequest(method, url+"/fx-rate-breakers/USD/EUR", strings.NewReader(""))
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /fx-rate-breakers/USD/EUR: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
	if _, ok := l.FXRateBreaker("USD", "EUR"); !ok {
		t.Errorf("breaker gone after refused writes, want USD->EUR still present")
	}
}

// The single read is pure: even with the live mid far past the
// budget, repeated reads are stable, never trip the breaker,
// and land no audit event or version bump.
func TestHTTPGetFXRateBreakerPureRead(t *testing.T) {
	l, url := seedFXRateBreakersServer(t)
	seedFourFXRateBreakers(t, l)
	if err := l.SetFXRate("USD", "EUR", 50, 100); err != nil {
		t.Fatalf("SetFXRate USD->EUR move: %v", err)
	}
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	bookBefore := l.FXRateBreakers()
	var first map[string]any
	for i := 0; i < 3; i++ {
		row := getFXRateBreakerRow(t, url, "/fx-rate-breakers/USD/EUR")
		if first == nil {
			first = row
		} else if !reflect.DeepEqual(first, row) {
			t.Errorf("read %d = %v, want stable %v", i, row, first)
		}
		if row["tripped"] != false {
			t.Errorf("read %d tripped = %v, want reading to never evaluate the live rate", i, row["tripped"])
		}
	}
	if after := l.FXRateBreakers(); !reflect.DeepEqual(bookBefore, after) {
		t.Errorf("single read changed the breakers:\nbefore=%+v\nafter=%+v", bookBefore, after)
	}
	writtenAfter, _, _ := l.AuditStats()
	if writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if l.Version() != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, l.Version())
	}
}
