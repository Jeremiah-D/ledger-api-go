package main

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// getSettlementCutoffRow fetches one cutoff and returns its row,
// asserting the envelope is exactly {"settlement_cutoff": {...}}.
func getSettlementCutoffRow(t *testing.T, url, path string) map[string]any {
	t.Helper()
	code, body := getJSON(t, url+path)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body=%v)", path, code, body)
	}
	if len(body) != 1 {
		t.Fatalf("GET %s envelope keys = %v, want exactly {settlement_cutoff}", path, body)
	}
	row, ok := body["settlement_cutoff"].(map[string]any)
	if !ok {
		t.Fatalf("GET %s settlement_cutoff = %v, want a JSON object", path, body["settlement_cutoff"])
	}
	return row
}

func TestHTTPGetSettlementCutoffExplicitTimezone(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	row := getSettlementCutoffRow(t, url, "/settlement-cutoffs/USD")
	if row["currency"] != "USD" || row["cutoff"] != "17:00" ||
		row["timezone"] != "America/New_York" {
		t.Errorf("USD row = %v, want USD 17:00 America/New_York", row)
	}
	if len(row) != 3 {
		t.Errorf("USD row keys = %v, want exactly the 3 list-row keys", row)
	}
}

func TestHTTPGetSettlementCutoffDefaultTimezoneUTC(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	row := getSettlementCutoffRow(t, url, "/settlement-cutoffs/GBP")
	if row["currency"] != "GBP" || row["cutoff"] != "16:00" ||
		row["timezone"] != "UTC" {
		t.Errorf("GBP row = %v, want GBP 16:00 UTC (configured without a timezone)", row)
	}
}

func TestHTTPGetSettlementCutoffLowercaseSegment(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	row := getSettlementCutoffRow(t, url, "/settlement-cutoffs/eur")
	if row["currency"] != "EUR" || row["cutoff"] != "16:30" ||
		row["timezone"] != "Europe/Berlin" {
		t.Errorf("eur row = %v, want EUR 16:30 Europe/Berlin", row)
	}
}

func TestHTTPGetSettlementCutoffUnconfigured404(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	code, body := getJSON(t, url+"/settlement-cutoffs/CHF")
	if code != http.StatusNotFound {
		t.Fatalf("GET CHF status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrNoSettlementCutoff.Error() {
		t.Errorf("GET CHF error = %v, want %q", body["error"], ledger.ErrNoSettlementCutoff.Error())
	}
	// The list filter for the same currency stays an empty list.
	code, body = getJSON(t, url+"/settlement-cutoffs?currency=CHF")
	if code != http.StatusOK || len(settlementCutoffRows(t, body)) != 0 {
		t.Errorf("list filter CHF = %d %v, want 200 empty", code, body)
	}
}

func TestHTTPGetSettlementCutoffAfterClear404(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	if err := l.ClearSettlementCutoff("JPY"); err != nil {
		t.Fatalf("ClearSettlementCutoff JPY: %v", err)
	}
	code, body := getJSON(t, url+"/settlement-cutoffs/JPY")
	if code != http.StatusNotFound {
		t.Fatalf("GET cleared JPY status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrNoSettlementCutoff.Error() {
		t.Errorf("GET cleared JPY error = %v, want %q", body["error"], ledger.ErrNoSettlementCutoff.Error())
	}
}

func TestHTTPGetSettlementCutoffInvalidCurrency400(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	for _, path := range []string{
		"/settlement-cutoffs/US", "/settlement-cutoffs/USDX",
		"/settlement-cutoffs/U1D", "/settlement-cutoffs/us",
	} {
		if code, body := getJSON(t, url+path); code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", path, code, body)
		}
	}
	if code, body := getJSON(t, url+"/settlement-cutoffs/%20%20"); code != http.StatusBadRequest {
		t.Errorf("blank currency status = %d, want 400 (body=%v)", code, body)
	} else if body["error"] != "currency is required" {
		t.Errorf("blank currency error = %v, want %q", body["error"], "currency is required")
	}
}

func TestHTTPGetSettlementCutoffNonGET405(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodPost, http.MethodDelete} {
		req, err := http.NewRequest(method, url+"/settlement-cutoffs/USD", strings.NewReader(""))
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /settlement-cutoffs/USD: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
	if _, ok := l.SettlementCutoff("USD"); !ok {
		t.Errorf("cutoff gone after refused writes, want USD still present")
	}
}

// The single read is pure: repeated reads are stable, the list
// is unchanged, and no audit event or version bump lands.
func TestHTTPGetSettlementCutoffPureRead(t *testing.T) {
	l, url := seedSettlementCutoffsServer(t)
	seedFourSettlementCutoffs(t, l)
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	bookBefore := l.SettlementCutoffs()
	var first map[string]any
	for i := 0; i < 3; i++ {
		row := getSettlementCutoffRow(t, url, "/settlement-cutoffs/USD")
		if first == nil {
			first = row
		} else if !reflect.DeepEqual(first, row) {
			t.Errorf("read %d = %v, want stable %v", i, row, first)
		}
	}
	if after := l.SettlementCutoffs(); !reflect.DeepEqual(bookBefore, after) {
		t.Errorf("single read changed the cutoffs:\nbefore=%+v\nafter=%+v", bookBefore, after)
	}
	writtenAfter, _, _ := l.AuditStats()
	if writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if l.Version() != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, l.Version())
	}
}
