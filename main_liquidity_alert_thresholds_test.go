package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func seedLiquidityAlertThresholdsServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func liquidityAlertThresholdRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["liquidity_alert_thresholds"].([]any)
	if !ok {
		t.Fatalf("liquidity_alert_thresholds = %v, want a JSON array", body["liquidity_alert_thresholds"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

// seedThreeLiquidityAlertThresholds configures floors out of
// sorted order: cust/USD, cust/EUR, ops/USD.
func seedThreeLiquidityAlertThresholds(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	for _, th := range []struct {
		account, currency string
		cents             int64
	}{
		{"ops", "USD", 250000},
		{"cust", "USD", 50000},
		{"cust", "EUR", 40000},
	} {
		if err := l.SetLiquidityAlertThreshold(ledger.AccountID(th.account), th.currency, th.cents); err != nil {
			t.Fatalf("SetLiquidityAlertThreshold %s/%s: %v", th.account, th.currency, err)
		}
	}
	if got := len(l.ListLiquidityAlertThresholds()); got != 3 {
		t.Fatalf("seeded thresholds = %d, want 3", got)
	}
}

func TestHTTPListLiquidityAlertThresholdsEmpty(t *testing.T) {
	_, url := seedLiquidityAlertThresholdsServer(t)
	code, body := getJSON(t, url+"/liquidity-alert-thresholds")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {liquidity_alert_thresholds}", body)
	}
	if rows := liquidityAlertThresholdRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListLiquidityAlertThresholdsSortedWithFields(t *testing.T) {
	l, url := seedLiquidityAlertThresholdsServer(t)
	seedThreeLiquidityAlertThresholds(t, l)
	code, body := getJSON(t, url+"/liquidity-alert-thresholds")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := liquidityAlertThresholdRows(t, body)
	want := []struct {
		account, currency string
		cents             float64
	}{
		{"cust", "EUR", 40000},
		{"cust", "USD", 50000},
		{"ops", "USD", 250000},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %d, want %d (%v)", len(rows), len(want), rows)
	}
	for i, w := range want {
		if rows[i]["account"] != w.account || rows[i]["currency"] != w.currency ||
			rows[i]["threshold_cents"] != w.cents {
			t.Errorf("row %d = %v, want %s/%s %v", i, rows[i], w.account, w.currency, w.cents)
		}
		if len(rows[i]) != 3 {
			t.Errorf("row %d keys = %v, want exactly account/currency/threshold_cents", i, rows[i])
		}
	}
}

func TestHTTPListLiquidityAlertThresholdsFilters(t *testing.T) {
	l, url := seedLiquidityAlertThresholdsServer(t)
	seedThreeLiquidityAlertThresholds(t, l)
	cases := []struct {
		query string
		want  int
	}{
		{"?account=cust", 2},
		{"?account=%20cust%20", 2},
		{"?currency=usd", 2},
		{"?currency=%20EUR%20", 1},
		{"?account=cust&currency=USD", 1},
		{"?account=ops&currency=EUR", 0},
		{"?account=nobody", 0},
		{"?currency=JPY", 0},
		{"?account=&currency=", 3},
	}
	for _, c := range cases {
		code, body := getJSON(t, url+"/liquidity-alert-thresholds"+c.query)
		if code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", c.query, code)
			continue
		}
		if rows := liquidityAlertThresholdRows(t, body); len(rows) != c.want {
			t.Errorf("%s: rows = %d, want %d", c.query, len(rows), c.want)
		}
	}
}

func TestHTTPListLiquidityAlertThresholdsInvalidFilters(t *testing.T) {
	l, url := seedLiquidityAlertThresholdsServer(t)
	seedThreeLiquidityAlertThresholds(t, l)
	for _, q := range []string{
		"?currency=US", "?currency=USDD", "?currency=U1D", "?currency=eu",
	} {
		if code, _ := getJSON(t, url+"/liquidity-alert-thresholds"+q); code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", q, code)
		}
	}
}

func TestHTTPListLiquidityAlertThresholdsPureRead(t *testing.T) {
	l, url := seedLiquidityAlertThresholdsServer(t)
	seedThreeLiquidityAlertThresholds(t, l)
	before := l.ListLiquidityAlertThresholds()
	alertsBefore := l.LiquidityAlertCount()
	for _, q := range []string{"", "?account=cust", "?currency=USD"} {
		if code, _ := getJSON(t, url+"/liquidity-alert-thresholds"+q); code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", q, code)
		}
	}
	if after := l.ListLiquidityAlertThresholds(); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed thresholds:\nbefore=%+v\nafter=%+v", before, after)
	}
	if got := l.LiquidityAlertCount(); got != alertsBefore {
		t.Errorf("LiquidityAlertCount = %d, want %d (listing must not evaluate alerts)", got, alertsBefore)
	}
}
