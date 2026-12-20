package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedFXLimitOrdersServer builds a ledger with an FX account
// and no orders; each test seeds its own.
func seedFXLimitOrdersServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New(ledger.WithFXAccount("fx-pnl"))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func fxLimitOrderRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["limit_orders"].([]any)
	if !ok {
		t.Fatalf("limit_orders = %v, want a JSON array", body["limit_orders"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func mustPlaceLimitOrderHTTP(t *testing.T, l *ledger.Ledger, o ledger.LimitOrder) {
	t.Helper()
	if err := l.PlaceLimitOrder(o); err != nil {
		t.Fatalf("PlaceLimitOrder %s: %v", o.ID, err)
	}
}

// seedFiveFXLimitOrders places, in placement order, orders
// covering every lifecycle state:
//
//	lo-filled    USD->EUR sell filled    (swept at the limit)
//	lo-expired   EUR->USD sell expired   (swept past expiry)
//	lo-pending   USD->EUR sell pending
//	lo-cancelled USD->GBP sell cancelled
//	lo-eur-pend  EUR->USD buy  pending
func seedFiveFXLimitOrders(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "seed-usd", DebitAccount: "payer", CreditAccount: "bank",
		AmountCents: 100000, Currency: "USD",
	}); err != nil {
		t.Fatalf("fund payer: %v", err)
	}
	if err := l.SetFXRate("USD", "EUR", 108, 100); err != nil {
		t.Fatalf("SetFXRate: %v", err)
	}
	mustPlaceLimitOrderHTTP(t, l, ledger.LimitOrder{
		ID: "lo-filled", FromAccount: "payer", ToAccount: "payee",
		FromCurrency: "USD", ToCurrency: "EUR",
		Side: ledger.LimitOrderSell, LimitNum: 108, LimitDen: 100,
		AmountCents: 10000,
	})
	if res := l.MatchLimitOrders(time.Now()); res.Fills != 1 {
		t.Fatalf("fill sweep = %+v, want 1 fill", res)
	}
	mustPlaceLimitOrderHTTP(t, l, ledger.LimitOrder{
		ID: "lo-expired", FromAccount: "payer", ToAccount: "payee",
		FromCurrency: "EUR", ToCurrency: "USD",
		Side: ledger.LimitOrderSell, LimitNum: 120, LimitDen: 100,
		AmountCents: 5000, Expiry: time.Now().Add(time.Hour),
	})
	if res := l.MatchLimitOrders(time.Now().Add(2 * time.Hour)); res.Expires != 1 {
		t.Fatalf("expiry sweep = %+v, want 1 expire", res)
	}
	// Everything below is placed after the sweeps, so it rests.
	mustPlaceLimitOrderHTTP(t, l, ledger.LimitOrder{
		ID: "lo-pending", FromAccount: "payer", ToAccount: "payee",
		FromCurrency: "USD", ToCurrency: "EUR",
		Side: ledger.LimitOrderSell, LimitNum: 120, LimitDen: 100,
		AmountCents: 7000,
	})
	mustPlaceLimitOrderHTTP(t, l, ledger.LimitOrder{
		ID: "lo-cancelled", FromAccount: "payer", ToAccount: "payee",
		FromCurrency: "USD", ToCurrency: "GBP",
		Side: ledger.LimitOrderSell, LimitNum: 90, LimitDen: 100,
		AmountCents: 3000,
	})
	if err := l.CancelLimitOrder("lo-cancelled"); err != nil {
		t.Fatalf("CancelLimitOrder: %v", err)
	}
	mustPlaceLimitOrderHTTP(t, l, ledger.LimitOrder{
		ID: "lo-eur-pend", FromAccount: "payer", ToAccount: "payee",
		FromCurrency: "EUR", ToCurrency: "USD",
		Side: ledger.LimitOrderBuy, LimitNum: 105, LimitDen: 100,
		AmountCents: 4000,
	})
}

func TestHTTPListFXLimitOrdersEmpty(t *testing.T) {
	_, url := seedFXLimitOrdersServer(t)
	code, body := getJSON(t, url+"/fx-limit-orders")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {limit_orders}", body)
	}
	if rows := fxLimitOrderRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListFXLimitOrdersRowShapeAndOrder(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	code, body := getJSON(t, url+"/fx-limit-orders")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := fxLimitOrderRows(t, body)
	if len(rows) != 5 {
		t.Fatalf("rows = %v, want 5", rows)
	}
	wantIDs := []string{"lo-filled", "lo-expired", "lo-pending", "lo-cancelled", "lo-eur-pend"}
	wantStates := []string{
		string(ledger.LimitOrderFilled), string(ledger.LimitOrderExpired),
		string(ledger.LimitOrderPending), string(ledger.LimitOrderCancelled),
		string(ledger.LimitOrderPending),
	}
	for i := range wantIDs {
		if rows[i]["id"] != wantIDs[i] || rows[i]["state"] != wantStates[i] {
			t.Errorf("row %d = %v, want %s/%s (placement order)", i, rows[i], wantIDs[i], wantStates[i])
		}
	}
	filled := rows[0]
	if filled["from_account"] != "payer" || filled["to_account"] != "payee" ||
		filled["from_currency"] != "USD" || filled["to_currency"] != "EUR" ||
		filled["side"] != ledger.LimitOrderSell ||
		filled["limit_num"] != float64(108) || filled["limit_den"] != float64(100) ||
		filled["amount_cents"] != float64(10000) ||
		filled["filled_cents"] != float64(10000) ||
		filled["fill_count"] != float64(1) {
		t.Errorf("filled row = %v, want full terms with filled_cents=10000", filled)
	}
	if _, ok := filled["created_at"].(string); !ok {
		t.Errorf("filled row created_at = %v, want RFC3339 string", filled["created_at"])
	}
	pending := rows[2]
	if pending["filled_cents"] != float64(0) || pending["fill_count"] != float64(0) {
		t.Errorf("pending row = %v, want zero fill progress", pending)
	}
}

func TestHTTPListFXLimitOrdersStateFilter(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	cases := map[string][]string{
		"pending":   {"lo-pending", "lo-eur-pend"},
		"filled":    {"lo-filled"},
		"cancelled": {"lo-cancelled"},
		"expired":   {"lo-expired"},
	}
	for state, want := range cases {
		code, body := getJSON(t, url+"/fx-limit-orders?state="+state)
		if code != http.StatusOK {
			t.Fatalf("state=%s status = %d, want 200", state, code)
		}
		rows := fxLimitOrderRows(t, body)
		if len(rows) != len(want) {
			t.Fatalf("state=%s rows = %v, want %v", state, rows, want)
		}
		for i, id := range want {
			if rows[i]["id"] != id {
				t.Errorf("state=%s row %d = %v, want %s", state, i, rows[i]["id"], id)
			}
		}
	}
}

func TestHTTPListFXLimitOrdersFromCurrencyFilter(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	code, body := getJSON(t, url+"/fx-limit-orders?from_currency=USD")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	rows := fxLimitOrderRows(t, body)
	want := []string{"lo-filled", "lo-pending", "lo-cancelled"}
	if len(rows) != len(want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
	for i, id := range want {
		if rows[i]["id"] != id {
			t.Errorf("row %d = %v, want %s", i, rows[i]["id"], id)
		}
	}
}

func TestHTTPListFXLimitOrdersDualFilterIntersects(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	code, body := getJSON(t, url+"/fx-limit-orders?state=pending&from_currency=USD")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	rows := fxLimitOrderRows(t, body)
	if len(rows) != 1 || rows[0]["id"] != "lo-pending" {
		t.Errorf("rows = %v, want only lo-pending", rows)
	}

	// Each filter alone matches something; the intersection is empty.
	code, body = getJSON(t, url+"/fx-limit-orders?state=filled&from_currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if rows := fxLimitOrderRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty intersection", rows)
	}
}

func TestHTTPListFXLimitOrdersUnknownState400(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	for _, state := range []string{"open", "PENDING", "partially_filled"} {
		code, body := getJSON(t, url+"/fx-limit-orders?state="+state)
		if code != http.StatusBadRequest {
			t.Errorf("state=%s status = %d, want 400 (body=%v)", state, code, body)
		}
		if body["error"] != "invalid state: want pending, filled, cancelled, or expired" {
			t.Errorf("state=%s error = %v, want invalid state message", state, body["error"])
		}
	}
}

func TestHTTPListFXLimitOrdersNoMatchIsEmpty(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	code, body := getJSON(t, url+"/fx-limit-orders?from_currency=JPY")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (valid filter, no match)", code)
	}
	if rows := fxLimitOrderRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListFXLimitOrdersReadOnly(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	version := l.Version()
	fills, cancels := l.LimitOrderFills(), l.LimitOrderCancels()
	for _, q := range []string{"", "?state=pending", "?from_currency=USD", "?state=expired"} {
		if code, _ := getJSON(t, url+"/fx-limit-orders"+q); code != http.StatusOK {
			t.Fatalf("GET %q status = %d, want 200", q, code)
		}
	}
	if l.Version() != version {
		t.Errorf("version moved on read: %d -> %d", version, l.Version())
	}
	if l.LimitOrderFills() != fills || l.LimitOrderCancels() != cancels {
		t.Errorf("fill/cancel counters moved on read: %d/%d -> %d/%d",
			fills, cancels, l.LimitOrderFills(), l.LimitOrderCancels())
	}
	// The expired order is still in the book after reads.
	if o, ok := l.LimitOrder("lo-expired"); !ok || o.State != ledger.LimitOrderExpired {
		t.Errorf("lo-expired = %+v ok=%v, want still expired in book", o, ok)
	}
	if o, _ := l.LimitOrder("lo-pending"); o.State != ledger.LimitOrderPending {
		t.Errorf("lo-pending state = %s, want pending", o.State)
	}
}

// A pending order past its expiry must stay pending in the
// list: the read never runs the MatchLimitOrders sweep.
func TestHTTPListFXLimitOrdersDoesNotSweepExpiry(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	mustPlaceLimitOrderHTTP(t, l, ledger.LimitOrder{
		ID: "lo-stale", FromAccount: "payer", ToAccount: "payee",
		FromCurrency: "USD", ToCurrency: "EUR",
		Side: ledger.LimitOrderSell, LimitNum: 120, LimitDen: 100,
		AmountCents: 1000, Expiry: time.Now().Add(30 * time.Millisecond),
	})
	time.Sleep(80 * time.Millisecond)

	code, body := getJSON(t, url+"/fx-limit-orders?state=pending")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	rows := fxLimitOrderRows(t, body)
	if len(rows) != 1 || rows[0]["id"] != "lo-stale" || rows[0]["state"] != string(ledger.LimitOrderPending) {
		t.Errorf("rows = %v, want lo-stale still pending (no sweep on read)", rows)
	}
	if o, _ := l.LimitOrder("lo-stale"); o.State != ledger.LimitOrderPending {
		t.Errorf("book state = %s, want pending after read", o.State)
	}
}

func TestHTTPListFXLimitOrdersMethodNotAllowed(t *testing.T) {
	_, url := seedFXLimitOrdersServer(t)
	resp, err := http.Post(url+"/fx-limit-orders", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
