package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedDeferredRevenuesServer builds a ledger with deferred
// revenue booking accounts configured and no contracts; each
// test seeds its own.
func seedDeferredRevenuesServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	if err := l.SetDeferredRevenueConfig(ledger.DeferredRevenueConfig{
		CashAccount:      "cash-operating",
		LiabilityAccount: "deferred-revenue",
		RevenueAccount:   "revenue-subscriptions",
	}); err != nil {
		t.Fatalf("SetDeferredRevenueConfig: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func deferredRevenueRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["deferred_revenues"].([]any)
	if !ok {
		t.Fatalf("deferred_revenues = %v, want a JSON array", body["deferred_revenues"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func mustReceiveDeferred(t *testing.T, l *ledger.Ledger, customer string, amount int64, currency string, periods int) ledger.DeferredRevenueContract {
	t.Helper()
	c, err := l.ReceiveDeferredRevenue(customer, amount, currency, periods)
	if err != nil {
		t.Fatalf("ReceiveDeferredRevenue %s/%s: %v", customer, currency, err)
	}
	return c
}

// seedFourDeferredRevenues opens one contract per lifecycle
// status: acme USD active (1 of 12 periods recognized), acme EUR
// completed, globex USD refunded, globex USD recognized.
func seedFourDeferredRevenues(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	active := mustReceiveDeferred(t, l, "acme", 12000, "USD", 12)
	if _, err := l.RecognizeRevenue(active.ID, time.Now()); err != nil {
		t.Fatalf("RecognizeRevenue active: %v", err)
	}
	completed := mustReceiveDeferred(t, l, "acme", 6000, "EUR", 2)
	for i := 0; i < 2; i++ {
		if _, err := l.RecognizeRevenue(completed.ID, time.Now()); err != nil {
			t.Fatalf("RecognizeRevenue completed period %d: %v", i, err)
		}
	}
	refunded := mustReceiveDeferred(t, l, "globex", 9000, "USD", 3)
	if _, err := l.TerminateDeferredRevenue(refunded.ID, "refund"); err != nil {
		t.Fatalf("TerminateDeferredRevenue refund: %v", err)
	}
	recognized := mustReceiveDeferred(t, l, "globex", 4000, "USD", 4)
	if _, err := l.TerminateDeferredRevenue(recognized.ID, "recognize"); err != nil {
		t.Fatalf("TerminateDeferredRevenue recognize: %v", err)
	}
}

func TestHTTPListDeferredRevenuesEmpty(t *testing.T) {
	_, url := seedDeferredRevenuesServer(t)
	code, body := getJSON(t, url+"/deferred-revenues")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {deferred_revenues}", body)
	}
	if rows := deferredRevenueRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListDeferredRevenuesRowShapeAndOrder(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)
	code, body := getJSON(t, url+"/deferred-revenues")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := deferredRevenueRows(t, body)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4", len(rows))
	}
	wantOrder := []string{"defrev-0001", "defrev-0002", "defrev-0003", "defrev-0004"}
	for i, want := range wantOrder {
		if rows[i]["id"] != want {
			t.Errorf("rows[%d].id = %v, want %s (sorted by contract ID)", i, rows[i]["id"], want)
		}
	}
	active := rows[0]
	if active["customer"] != "acme" || active["currency"] != "USD" || active["status"] != "active" {
		t.Errorf("active row = %v, want acme/USD/active", active)
	}
	if active["total_cents"] != float64(12000) || active["periods"] != float64(12) ||
		active["periods_recognized"] != float64(1) || active["recognized_cents"] != float64(1000) ||
		active["remaining_cents"] != float64(11000) {
		t.Errorf("active row amounts = %v, want 12000/12/1/1000/11000", active)
	}
	if _, ok := active["movements"]; ok {
		t.Errorf("active row carries movements = %v, want no movement log in the list", active["movements"])
	}
	if rows[1]["status"] != "completed" || rows[2]["status"] != "refunded" || rows[3]["status"] != "recognized" {
		t.Errorf("statuses = %v/%v/%v, want completed/refunded/recognized",
			rows[1]["status"], rows[2]["status"], rows[3]["status"])
	}
}

func TestHTTPListDeferredRevenuesCustomerFilter(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)
	_, body := getJSON(t, url+"/deferred-revenues?customer=acme")
	rows := deferredRevenueRows(t, body)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want both acme contracts", len(rows))
	}
	for _, row := range rows {
		if row["customer"] != "acme" {
			t.Errorf("row customer = %v, want acme", row["customer"])
		}
	}
}

func TestHTTPListDeferredRevenuesStatusFilter(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)
	for _, status := range []string{"active", "completed", "refunded", "recognized"} {
		_, body := getJSON(t, url+"/deferred-revenues?status="+status)
		rows := deferredRevenueRows(t, body)
		if len(rows) != 1 || rows[0]["status"] != status {
			t.Errorf("status=%s rows = %v, want exactly the %s contract", status, rows, status)
		}
	}
}

func TestHTTPListDeferredRevenuesCurrencyFilter(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)
	_, body := getJSON(t, url+"/deferred-revenues?currency=EUR")
	rows := deferredRevenueRows(t, body)
	if len(rows) != 1 || rows[0]["id"] != "defrev-0002" {
		t.Errorf("rows = %v, want only the EUR contract", rows)
	}
	_, body = getJSON(t, url+"/deferred-revenues?currency=USD")
	if rows := deferredRevenueRows(t, body); len(rows) != 3 {
		t.Errorf("USD rows = %d, want 3", len(rows))
	}
}

func TestHTTPListDeferredRevenuesFiltersIntersect(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)
	_, body := getJSON(t, url+"/deferred-revenues?customer=acme&status=active&currency=USD")
	rows := deferredRevenueRows(t, body)
	if len(rows) != 1 || rows[0]["id"] != "defrev-0001" {
		t.Errorf("rows = %v, want only the active acme USD contract", rows)
	}
	_, body = getJSON(t, url+"/deferred-revenues?customer=globex&status=active")
	if rows := deferredRevenueRows(t, body); len(rows) != 0 {
		t.Errorf("globex+active rows = %v, want empty intersection", rows)
	}
}

func TestHTTPListDeferredRevenuesInvalidStatus(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)
	for _, q := range []string{"pending", "ACTIVE", "settled"} {
		code, body := getJSON(t, url+"/deferred-revenues?status="+q)
		if code != http.StatusBadRequest {
			t.Errorf("status=%s code = %d, want 400 (body=%v)", q, code, body)
		}
	}
}

func TestHTTPListDeferredRevenuesNoMatchIsEmpty(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)
	code, body := getJSON(t, url+"/deferred-revenues?customer=nobody")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200 for a valid filter with no match (body=%v)", code, body)
	}
	if rows := deferredRevenueRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list, not 404", rows)
	}
}

func TestHTTPListDeferredRevenuesReadOnlyNoRecognition(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if code, _ := getJSON(t, url+"/deferred-revenues"); code != http.StatusOK {
			t.Fatalf("GET %d code = %d, want 200", i, code)
		}
		if code, _ := getJSON(t, url+"/deferred-revenues?status=active"); code != http.StatusOK {
			t.Fatalf("GET active %d code = %d, want 200", i, code)
		}
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d after reads, want unchanged %d (listing must not recognize)", got, entriesBefore)
	}
	active, ok := l.DeferredRevenue("defrev-0001")
	if !ok {
		t.Fatal("defrev-0001 missing after reads")
	}
	if active.PeriodsRecognized != 1 || active.RecognizedCents != 1000 || active.Status != ledger.DeferredActive {
		t.Errorf("active contract = %+v after reads, want still 1 period / 1000 recognized / active", active)
	}
	if got := len(l.DeferredRevenues()); got != 4 {
		t.Errorf("DeferredRevenues = %d after reads, want 4", got)
	}
}

func TestDeferredRevenuesAccessorCopyIsolation(t *testing.T) {
	l, _ := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)
	contracts := l.DeferredRevenues()
	if len(contracts) != 4 {
		t.Fatalf("DeferredRevenues = %d, want 4", len(contracts))
	}
	contracts[0].Status = ledger.DeferredCompleted
	contracts[0].RecognizedCents = 999999
	again := l.DeferredRevenues()
	if again[0].Status != ledger.DeferredActive || again[0].RecognizedCents != 1000 {
		t.Errorf("ledger contract = %+v after mutating the returned copy, want active/1000", again[0])
	}
}

func TestHTTPListDeferredRevenuesMethodNotAllowed(t *testing.T) {
	_, url := seedDeferredRevenuesServer(t)
	resp, err := http.Post(url+"/deferred-revenues", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
