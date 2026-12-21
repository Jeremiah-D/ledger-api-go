package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedCorrespondentFeesServer builds a ledger with no corridor
// fees; each test seeds its own.
func seedCorrespondentFeesServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func correspondentFeeRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["correspondent_fees"].([]any)
	if !ok {
		t.Fatalf("correspondent_fees = %v, want a JSON array", body["correspondent_fees"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

// seedFourCorridorFees configures USD->EUR, USD->GBP, EUR->USD
// and GBP->USD out of sorted order.
func seedFourCorridorFees(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	for _, fee := range []struct {
		from, to string
		cents    int64
	}{
		{"USD", "GBP", 1200},
		{"GBP", "USD", 700},
		{"USD", "EUR", 1500},
		{"EUR", "USD", 900},
	} {
		if err := l.SetCorrespondentFee(fee.from, fee.to, fee.cents); err != nil {
			t.Fatalf("SetCorrespondentFee %s->%s: %v", fee.from, fee.to, err)
		}
	}
}

func TestHTTPListCorrespondentFeesEmpty(t *testing.T) {
	_, url := seedCorrespondentFeesServer(t)
	code, body := getJSON(t, url+"/correspondent-fees")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {correspondent_fees}", body)
	}
	if rows := correspondentFeeRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListCorrespondentFeesRowShapeAndOrder(t *testing.T) {
	l, url := seedCorrespondentFeesServer(t)
	seedFourCorridorFees(t, l)
	code, body := getJSON(t, url+"/correspondent-fees")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := correspondentFeeRows(t, body)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4", len(rows))
	}
	want := []struct {
		from, to string
		cents    float64
	}{
		{"EUR", "USD", 900}, {"GBP", "USD", 700},
		{"USD", "EUR", 1500}, {"USD", "GBP", 1200},
	}
	for i, w := range want {
		if rows[i]["from_currency"] != w.from || rows[i]["to_currency"] != w.to {
			t.Errorf("rows[%d] = %v->%v, want %s->%s (sorted by from, to)",
				i, rows[i]["from_currency"], rows[i]["to_currency"], w.from, w.to)
		}
		if rows[i]["cents"] != w.cents {
			t.Errorf("rows[%d].cents = %v, want %v", i, rows[i]["cents"], w.cents)
		}
		if len(rows[i]) != 3 {
			t.Errorf("rows[%d] keys = %v, want exactly from_currency/to_currency/cents", i, rows[i])
		}
	}
}

func TestHTTPListCorrespondentFeesFromFilter(t *testing.T) {
	l, url := seedCorrespondentFeesServer(t)
	seedFourCorridorFees(t, l)
	_, body := getJSON(t, url+"/correspondent-fees?from_currency=USD")
	rows := correspondentFeeRows(t, body)
	if len(rows) != 2 || rows[0]["to_currency"] != "EUR" || rows[1]["to_currency"] != "GBP" {
		t.Errorf("rows = %v, want USD->EUR then USD->GBP", rows)
	}
}

func TestHTTPListCorrespondentFeesToFilter(t *testing.T) {
	l, url := seedCorrespondentFeesServer(t)
	seedFourCorridorFees(t, l)
	_, body := getJSON(t, url+"/correspondent-fees?to_currency=USD")
	rows := correspondentFeeRows(t, body)
	if len(rows) != 2 || rows[0]["from_currency"] != "EUR" || rows[1]["from_currency"] != "GBP" {
		t.Errorf("rows = %v, want EUR->USD then GBP->USD", rows)
	}
}

func TestHTTPListCorrespondentFeesFiltersIntersectCaseInsensitive(t *testing.T) {
	l, url := seedCorrespondentFeesServer(t)
	seedFourCorridorFees(t, l)
	_, body := getJSON(t, url+"/correspondent-fees?from_currency=usd&to_currency=eur")
	rows := correspondentFeeRows(t, body)
	if len(rows) != 1 || rows[0]["cents"] != float64(1500) {
		t.Errorf("rows = %v, want only USD->EUR at 1500 (lowercase filters match)", rows)
	}
	_, body = getJSON(t, url+"/correspondent-fees?from_currency=EUR&to_currency=GBP")
	if rows := correspondentFeeRows(t, body); len(rows) != 0 {
		t.Errorf("EUR+GBP rows = %v, want empty intersection", rows)
	}
}

func TestHTTPListCorrespondentFeesNoMatchIsEmpty(t *testing.T) {
	l, url := seedCorrespondentFeesServer(t)
	seedFourCorridorFees(t, l)
	code, body := getJSON(t, url+"/correspondent-fees?from_currency=JPY")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200 for a valid filter with no match (body=%v)", code, body)
	}
	if rows := correspondentFeeRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list, not 404", rows)
	}
}

func TestHTTPListCorrespondentFeesZeroRemovalDisappears(t *testing.T) {
	l, url := seedCorrespondentFeesServer(t)
	seedFourCorridorFees(t, l)
	if err := l.SetCorrespondentFee("USD", "EUR", 0); err != nil {
		t.Fatalf("SetCorrespondentFee USD->EUR 0: %v", err)
	}
	_, body := getJSON(t, url+"/correspondent-fees?from_currency=USD")
	rows := correspondentFeeRows(t, body)
	if len(rows) != 1 || rows[0]["to_currency"] != "GBP" {
		t.Errorf("rows = %v, want only USD->GBP after zeroing USD->EUR", rows)
	}
}

func TestHTTPListCorrespondentFeesReadOnly(t *testing.T) {
	l, url := seedCorrespondentFeesServer(t)
	seedFourCorridorFees(t, l)
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if code, _ := getJSON(t, url+"/correspondent-fees"); code != http.StatusOK {
			t.Fatalf("GET %d code = %d, want 200", i, code)
		}
		if code, _ := getJSON(t, url+"/correspondent-fees?from_currency=USD&to_currency=EUR"); code != http.StatusOK {
			t.Fatalf("GET filtered %d code = %d, want 200", i, code)
		}
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d after reads, want unchanged %d", got, entriesBefore)
	}
	fees := l.CorrespondentFees()
	if len(fees) != 4 {
		t.Fatalf("CorrespondentFees = %d after reads, want 4 (listing must not set or remove)", len(fees))
	}
	for _, f := range fees {
		if f.FromCurrency == "USD" && f.ToCurrency == "EUR" && f.Cents != 1500 {
			t.Errorf("USD->EUR = %d after reads, want unchanged 1500", f.Cents)
		}
	}
}

func TestHTTPListCorrespondentFeesMethodNotAllowed(t *testing.T) {
	_, url := seedCorrespondentFeesServer(t)
	resp, err := http.Post(url+"/correspondent-fees", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
