package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func fxLimitOrderRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {limit_order}", body)
	}
	row, ok := body["limit_order"].(map[string]any)
	if !ok {
		t.Fatalf("limit_order = %v, want a JSON object", body["limit_order"])
	}
	return row
}

func TestHTTPGetFXLimitOrderPendingFields(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	code, body := getJSON(t, url+"/fx-limit-orders/lo-pending")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := fxLimitOrderRow(t, body)
	if row["id"] != "lo-pending" ||
		row["from_account"] != "payer" || row["to_account"] != "payee" ||
		row["from_currency"] != "USD" || row["to_currency"] != "EUR" ||
		row["side"] != ledger.LimitOrderSell ||
		row["limit_num"] != float64(120) || row["limit_den"] != float64(100) ||
		row["amount_cents"] != float64(7000) ||
		row["filled_cents"] != float64(0) || row["fill_count"] != float64(0) ||
		row["state"] != string(ledger.LimitOrderPending) {
		t.Errorf("row = %v, want lo-pending terms with zero fill progress", row)
	}
	if _, ok := row["created_at"].(string); !ok {
		t.Errorf("row created_at = %v, want RFC3339 string", row["created_at"])
	}
	// No derived remainder: the row keeps the list-row shape.
	if _, ok := row["remaining_cents"]; ok {
		t.Errorf("row = %v, want no remaining_cents derivation", row)
	}
}

func TestHTTPGetFXLimitOrderPartialFillProgress(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	// Only 300 of the 1000 order is funded: the first sweep
	// fills partially and the remainder keeps resting.
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "seed-part", DebitAccount: "payer", CreditAccount: "bank",
		AmountCents: 300, Currency: "USD",
	}); err != nil {
		t.Fatalf("fund payer: %v", err)
	}
	if err := l.SetFXRate("USD", "EUR", 108, 100); err != nil {
		t.Fatalf("SetFXRate: %v", err)
	}
	mustPlaceLimitOrderHTTP(t, l, ledger.LimitOrder{
		ID: "lo-part", FromAccount: "payer", ToAccount: "payee",
		FromCurrency: "USD", ToCurrency: "EUR",
		Side: ledger.LimitOrderSell, LimitNum: 108, LimitDen: 100,
		AmountCents: 1000,
	})
	if res := l.MatchLimitOrders(time.Now()); res.Fills != 1 {
		t.Fatalf("partial sweep = %+v, want 1 fill", res)
	}

	code, body := getJSON(t, url+"/fx-limit-orders/lo-part")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := fxLimitOrderRow(t, body)
	if row["state"] != string(ledger.LimitOrderPending) ||
		row["filled_cents"] != float64(300) || row["fill_count"] != float64(1) {
		t.Errorf("row = %v, want pending with filled_cents=300 fill_count=1", row)
	}

	// Fund the rest: the next sweep completes the order and the
	// readback follows.
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "seed-part-2", DebitAccount: "payer", CreditAccount: "bank",
		AmountCents: 700, Currency: "USD",
	}); err != nil {
		t.Fatalf("fund payer rest: %v", err)
	}
	if res := l.MatchLimitOrders(time.Now()); res.Fills != 1 {
		t.Fatalf("completing sweep = %+v, want 1 fill", res)
	}
	code, body = getJSON(t, url+"/fx-limit-orders/lo-part")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row = fxLimitOrderRow(t, body)
	if row["state"] != string(ledger.LimitOrderFilled) ||
		row["filled_cents"] != float64(1000) || row["fill_count"] != float64(2) {
		t.Errorf("row = %v, want filled with filled_cents=1000 fill_count=2", row)
	}
}

func TestHTTPGetFXLimitOrderTerminalStates(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	cases := []struct {
		id          string
		state       ledger.LimitOrderState
		filledCents float64
		fillCount   float64
	}{
		{"lo-filled", ledger.LimitOrderFilled, 10000, 1},
		{"lo-cancelled", ledger.LimitOrderCancelled, 0, 0},
		{"lo-expired", ledger.LimitOrderExpired, 0, 0},
	}
	for _, tc := range cases {
		code, body := getJSON(t, url+"/fx-limit-orders/"+tc.id)
		if code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200 (body=%v)", tc.id, code, body)
		}
		row := fxLimitOrderRow(t, body)
		if row["id"] != tc.id || row["state"] != string(tc.state) ||
			row["filled_cents"] != tc.filledCents || row["fill_count"] != tc.fillCount {
			t.Errorf("%s row = %v, want state=%s filled_cents=%v fill_count=%v",
				tc.id, row, tc.state, tc.filledCents, tc.fillCount)
		}
	}
}

func TestHTTPGetFXLimitOrderUnknown(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	code, body := getJSON(t, url+"/fx-limit-orders/lo-nope")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != "ledger: FX limit order not found" {
		t.Errorf("error = %v, want ledger: FX limit order not found", body["error"])
	}
	// Case is preserved, never normalized.
	code, _ = getJSON(t, url+"/fx-limit-orders/LO-PENDING")
	if code != http.StatusNotFound {
		t.Errorf("upper-case id status = %d, want 404", code)
	}
}

func TestHTTPGetFXLimitOrderBlankID(t *testing.T) {
	_, url := seedFXLimitOrdersServer(t)
	code, body := getJSON(t, url+"/fx-limit-orders/%20%20")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "id is required" {
		t.Errorf("error = %v, want id is required", body["error"])
	}
}

// Surrounding whitespace is trimmed before the exact match.
func TestHTTPGetFXLimitOrderTrimsID(t *testing.T) {
	l, url := seedFXLimitOrdersServer(t)
	seedFiveFXLimitOrders(t, l)

	code, body := getJSON(t, url+"/fx-limit-orders/%20lo-pending%20")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if row := fxLimitOrderRow(t, body); row["id"] != "lo-pending" {
		t.Errorf("row = %v, want lo-pending", row)
	}
}

func TestHTTPGetFXLimitOrderMethodNotAllowed(t *testing.T) {
	_, url := seedFXLimitOrdersServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/fx-limit-orders/lo-pending", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /fx-limit-orders/lo-pending: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}

// The single read is pure: an order that is both touchable at
// the current rate and past its expiry, but never swept, still
// reads pending with zero fills — matching and expiry belong
// to MatchLimitOrders, not to this read. Repeated reads are
// identical, the list is unchanged, and no audit event lands.
func TestHTTPGetFXLimitOrderReadOnlyNoSweep(t *testing.T) {
	al, err := ledger.NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(ledger.WithAuditLog(al), ledger.WithFXAccount("fx-pnl"))
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "seed-stale", DebitAccount: "payer", CreditAccount: "bank",
		AmountCents: 100000, Currency: "USD",
	}); err != nil {
		t.Fatalf("fund payer: %v", err)
	}
	if err := l.SetFXRate("USD", "EUR", 108, 100); err != nil {
		t.Fatalf("SetFXRate: %v", err)
	}
	mustPlaceLimitOrderHTTP(t, l, ledger.LimitOrder{
		ID: "lo-stale-get", FromAccount: "payer", ToAccount: "payee",
		FromCurrency: "USD", ToCurrency: "EUR",
		Side: ledger.LimitOrderSell, LimitNum: 108, LimitDen: 100,
		AmountCents: 1000, Expiry: time.Now().Add(30 * time.Millisecond),
	})
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	url := srv.URL
	time.Sleep(80 * time.Millisecond)

	// Past expiry and touchable, but no sweep has run.
	if o, ok := l.LimitOrder("lo-stale-get"); !ok ||
		o.State != ledger.LimitOrderPending || o.FilledCents != 0 {
		t.Fatalf("order = %+v ok=%v, want pending and unfilled", o, ok)
	}

	// Wait for the audit writer to drain the seeding events so
	// the no-audit assertion below is meaningful.
	deadline := time.Now().Add(5 * time.Second)
	for {
		written, _, _ := l.AuditStats()
		time.Sleep(50 * time.Millisecond)
		again, _, _ := l.AuditStats()
		if written == again && written > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("audit writer did not drain")
		}
	}
	auditBefore, _, _ := l.AuditStats()
	version := l.Version()
	fills, cancels := l.LimitOrderFills(), l.LimitOrderCancels()
	_, listBefore := getJSON(t, url+"/fx-limit-orders")

	code, first := getJSON(t, url+"/fx-limit-orders/lo-stale-get")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, first)
	}
	row := fxLimitOrderRow(t, first)
	if row["state"] != string(ledger.LimitOrderPending) ||
		row["filled_cents"] != float64(0) || row["fill_count"] != float64(0) {
		t.Errorf("row = %v, want still pending/unfilled: the read must not sweep", row)
	}
	code, second := getJSON(t, url+"/fx-limit-orders/lo-stale-get")
	if code != http.StatusOK {
		t.Fatalf("second status = %d, want 200 (body=%v)", code, second)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("repeated reads differ: %v vs %v", first, second)
	}
	if o, _ := l.LimitOrder("lo-stale-get"); o.State != ledger.LimitOrderPending {
		t.Errorf("book state = %s, want pending after reads", o.State)
	}
	_, listAfter := getJSON(t, url+"/fx-limit-orders")
	if !reflect.DeepEqual(listBefore, listAfter) {
		t.Errorf("list changed across reads: %v vs %v", listBefore, listAfter)
	}
	if l.Version() != version {
		t.Errorf("version moved on read: %d -> %d", version, l.Version())
	}
	if l.LimitOrderFills() != fills || l.LimitOrderCancels() != cancels {
		t.Errorf("fill/cancel counters moved on read: %d/%d -> %d/%d",
			fills, cancels, l.LimitOrderFills(), l.LimitOrderCancels())
	}
	time.Sleep(100 * time.Millisecond)
	if auditAfter, _, _ := l.AuditStats(); auditAfter != auditBefore {
		t.Errorf("audit written %d -> %d across reads, want no audit event",
			auditBefore, auditAfter)
	}
}
