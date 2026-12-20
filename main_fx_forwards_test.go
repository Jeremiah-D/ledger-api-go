package main

import (
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedFXForwardsServer builds a ledger with an FX account
// and no forwards; each test seeds its own.
func seedFXForwardsServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New(ledger.WithFXAccount("fx-pnl"))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func fxForwardRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["forwards"].([]any)
	if !ok {
		t.Fatalf("forwards = %v, want a JSON array", body["forwards"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func mustBookForwardHTTP(t *testing.T, l *ledger.Ledger, id, from, to string, settleAt time.Time) {
	t.Helper()
	if _, err := l.BookForward(ledger.ForwardBooking{
		ID: id, From: "payer", To: "payee",
		FromCurrency: from, ToCurrency: to,
		Rate: big.NewRat(11, 10), NotionalCents: 10000,
		SettleAt: settleAt,
	}); err != nil {
		t.Fatalf("BookForward %s: %v", id, err)
	}
}

// seedFourFXForwards books, in scrambled ID order, contracts
// covering every lifecycle status:
//
//	fwd-a-booked-usd    USD->EUR booked
//	fwd-b-settled-usd   USD->EUR settled
//	fwd-c-cancelled-eur EUR->USD cancelled (manual)
//	fwd-d-booked-eur    EUR->USD booked
func seedFourFXForwards(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "seed-usd", DebitAccount: "payer", CreditAccount: "bank",
		AmountCents: 100000, Currency: "USD",
	}); err != nil {
		t.Fatalf("fund payer: %v", err)
	}
	future := time.Now().Add(24 * time.Hour)
	mustBookForwardHTTP(t, l, "fwd-d-booked-eur", "EUR", "USD", future)
	mustBookForwardHTTP(t, l, "fwd-a-booked-usd", "USD", "EUR", future)
	mustBookForwardHTTP(t, l, "fwd-c-cancelled-eur", "EUR", "USD", future)
	if _, err := l.CancelForward("fwd-c-cancelled-eur"); err != nil {
		t.Fatalf("CancelForward: %v", err)
	}
	mustBookForwardHTTP(t, l, "fwd-b-settled-usd", "USD", "EUR",
		time.Now().Add(30*time.Millisecond))
	time.Sleep(80 * time.Millisecond)
	if _, err := l.SettleForward("fwd-b-settled-usd"); err != nil {
		t.Fatalf("SettleForward: %v", err)
	}
}

func TestHTTPListFXForwardsEmpty(t *testing.T) {
	_, url := seedFXForwardsServer(t)
	code, body := getJSON(t, url+"/fx-forwards")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {forwards}", body)
	}
	if rows := fxForwardRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListFXForwardsRowShapeAndOrder(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	seedFourFXForwards(t, l)

	code, body := getJSON(t, url+"/fx-forwards")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := fxForwardRows(t, body)
	if len(rows) != 4 {
		t.Fatalf("rows = %v, want 4", rows)
	}
	wantIDs := []string{
		"fwd-a-booked-usd", "fwd-b-settled-usd",
		"fwd-c-cancelled-eur", "fwd-d-booked-eur",
	}
	wantStatuses := []string{
		ledger.ForwardBooked, ledger.ForwardSettled,
		ledger.ForwardCancelled, ledger.ForwardBooked,
	}
	for i := range wantIDs {
		if rows[i]["id"] != wantIDs[i] || rows[i]["status"] != wantStatuses[i] {
			t.Errorf("row %d = %v, want %s/%s (ID order)",
				i, rows[i], wantIDs[i], wantStatuses[i])
		}
	}
	booked := rows[0]
	if booked["from_account"] != "payer" || booked["to_account"] != "payee" ||
		booked["from_currency"] != "USD" || booked["to_currency"] != "EUR" ||
		booked["rate_num"] != float64(11) || booked["rate_den"] != float64(10) ||
		booked["notional_cents"] != float64(10000) {
		t.Errorf("booked row = %v, want full contract terms", booked)
	}
	if _, ok := booked["settle_at"].(string); !ok {
		t.Errorf("booked row settle_at = %v, want RFC3339 string", booked["settle_at"])
	}
	if rows[1]["settled_transfer_id"] != "fwd-b-settled-usd" {
		t.Errorf("settled row = %v, want settled_transfer_id = contract ID", rows[1])
	}
	if rows[2]["cancel_reason"] != ledger.ForwardCancelManual {
		t.Errorf("cancelled row = %v, want cancel_reason manual", rows[2])
	}
}

func TestHTTPListFXForwardsStatusFilter(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	seedFourFXForwards(t, l)

	cases := map[string][]string{
		"booked":    {"fwd-a-booked-usd", "fwd-d-booked-eur"},
		"settled":   {"fwd-b-settled-usd"},
		"cancelled": {"fwd-c-cancelled-eur"},
	}
	for status, want := range cases {
		code, body := getJSON(t, url+"/fx-forwards?status="+status)
		if code != http.StatusOK {
			t.Fatalf("status=%s status = %d, want 200", status, code)
		}
		rows := fxForwardRows(t, body)
		if len(rows) != len(want) {
			t.Fatalf("status=%s rows = %v, want %v", status, rows, want)
		}
		for i, id := range want {
			if rows[i]["id"] != id {
				t.Errorf("status=%s row %d = %v, want %s", status, i, rows[i]["id"], id)
			}
		}
	}
}

func TestHTTPListFXForwardsFromCurrencyFilter(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	seedFourFXForwards(t, l)

	code, body := getJSON(t, url+"/fx-forwards?from_currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	rows := fxForwardRows(t, body)
	want := []string{"fwd-c-cancelled-eur", "fwd-d-booked-eur"}
	if len(rows) != len(want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
	for i, id := range want {
		if rows[i]["id"] != id {
			t.Errorf("row %d = %v, want %s", i, rows[i]["id"], id)
		}
	}
}

func TestHTTPListFXForwardsDualFilterIntersects(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	seedFourFXForwards(t, l)

	code, body := getJSON(t, url+"/fx-forwards?status=booked&from_currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	rows := fxForwardRows(t, body)
	if len(rows) != 1 || rows[0]["id"] != "fwd-d-booked-eur" {
		t.Errorf("rows = %v, want only fwd-d-booked-eur", rows)
	}

	// Each filter alone matches something; the intersection is empty.
	code, body = getJSON(t, url+"/fx-forwards?status=settled&from_currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if rows := fxForwardRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty intersection", rows)
	}
}

func TestHTTPListFXForwardsUnknownStatus400(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	seedFourFXForwards(t, l)

	for _, status := range []string{"open", "BOOKED", "expired"} {
		code, body := getJSON(t, url+"/fx-forwards?status="+status)
		if code != http.StatusBadRequest {
			t.Errorf("status=%s status = %d, want 400 (body=%v)", status, code, body)
		}
		if body["error"] != "invalid status: want booked, settled, or cancelled" {
			t.Errorf("status=%s error = %v, want invalid status message", status, body["error"])
		}
	}
}

func TestHTTPListFXForwardsNoMatchIsEmpty(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	seedFourFXForwards(t, l)

	code, body := getJSON(t, url+"/fx-forwards?from_currency=JPY")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (valid filter, no match)", code)
	}
	if rows := fxForwardRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListFXForwardsReadOnly(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	seedFourFXForwards(t, l)

	version := l.Version()
	for _, q := range []string{"", "?status=booked", "?from_currency=USD", "?status=cancelled"} {
		if code, _ := getJSON(t, url+"/fx-forwards"+q); code != http.StatusOK {
			t.Fatalf("GET %q status = %d, want 200", q, code)
		}
	}
	if l.Version() != version {
		t.Errorf("version moved on read: %d -> %d", version, l.Version())
	}
	if fwd, ok := l.Forward("fwd-a-booked-usd"); !ok || fwd.Status != ledger.ForwardBooked {
		t.Errorf("fwd-a-booked-usd = %+v ok=%v, want still booked", fwd, ok)
	}
}

// A booked contract past its settlement grace period must
// stay booked in the list: the read never runs the
// ExpireForwards sweep or the lazy expiry.
func TestHTTPListFXForwardsDoesNotSweepExpiry(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	if _, err := l.SetForwardSettlementGracePeriod(10 * time.Millisecond); err != nil {
		t.Fatalf("SetForwardSettlementGracePeriod: %v", err)
	}
	mustBookForwardHTTP(t, l, "fwd-stale", "USD", "EUR",
		time.Now().Add(30*time.Millisecond))
	time.Sleep(100 * time.Millisecond)

	code, body := getJSON(t, url+"/fx-forwards?status=booked")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	rows := fxForwardRows(t, body)
	if len(rows) != 1 || rows[0]["id"] != "fwd-stale" ||
		rows[0]["status"] != ledger.ForwardBooked {
		t.Errorf("rows = %v, want fwd-stale still booked (no sweep on read)", rows)
	}
	// The stored contract is untouched: an explicit sweep
	// still finds it to lapse.
	if n := l.ExpireForwards(time.Now()); n != 1 {
		t.Errorf("ExpireForwards after read = %d, want 1", n)
	}
}

// Forwards() returns copies: mutating them cannot reach the
// stored contracts.
func TestForwardsReturnsCopies(t *testing.T) {
	l, _ := seedFXForwardsServer(t)
	mustBookForwardHTTP(t, l, "fwd-copy", "USD", "EUR",
		time.Now().Add(24*time.Hour))

	got := l.Forwards()
	if len(got) != 1 {
		t.Fatalf("Forwards = %v, want 1 contract", got)
	}
	got[0].Status = ledger.ForwardSettled
	got[0].NotionalCents = 1

	again := l.Forwards()
	if again[0].Status != ledger.ForwardBooked || again[0].NotionalCents != 10000 {
		t.Errorf("stored contract mutated through copy: %+v", again[0])
	}
}

func TestHTTPListFXForwardsMethodNotAllowed(t *testing.T) {
	_, url := seedFXForwardsServer(t)
	resp, err := http.Post(url+"/fx-forwards", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
