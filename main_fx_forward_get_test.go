package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func fxForwardRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {fx_forward}", body)
	}
	row, ok := body["fx_forward"].(map[string]any)
	if !ok {
		t.Fatalf("fx_forward = %v, want a JSON object", body["fx_forward"])
	}
	return row
}

func TestHTTPGetFXForwardBookedFields(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	mustBookForwardHTTP(t, l, "fwd-get-booked", "USD", "EUR",
		time.Now().Add(24*time.Hour))

	code, body := getJSON(t, url+"/fx-forwards/fwd-get-booked")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := fxForwardRow(t, body)
	if row["id"] != "fwd-get-booked" || row["status"] != ledger.ForwardBooked ||
		row["from_account"] != "payer" || row["to_account"] != "payee" ||
		row["from_currency"] != "USD" || row["to_currency"] != "EUR" {
		t.Errorf("row = %v, want booked USD->EUR payer->payee", row)
	}
	if row["rate_num"] != float64(11) || row["rate_den"] != float64(10) ||
		row["notional_cents"] != float64(10000) {
		t.Errorf("row = %v, want rate 11/10 notional 10000", row)
	}
	if row["settle_at"] == nil || row["booked_at"] == nil {
		t.Errorf("row = %v, want settle_at and booked_at present", row)
	}
	if _, ok := row["cancel_reason"]; ok {
		t.Errorf("row = %v, want no cancel_reason while booked", row)
	}
}

func TestHTTPGetFXForwardSettledAndCancelled(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	seedFourFXForwards(t, l)

	code, body := getJSON(t, url+"/fx-forwards/fwd-b-settled-usd")
	if code != http.StatusOK {
		t.Fatalf("settled status = %d, want 200 (body=%v)", code, body)
	}
	row := fxForwardRow(t, body)
	if row["status"] != ledger.ForwardSettled ||
		row["settled_transfer_id"] != "fwd-b-settled-usd" {
		t.Errorf("settled row = %v, want settled with transfer id", row)
	}

	code, body = getJSON(t, url+"/fx-forwards/fwd-c-cancelled-eur")
	if code != http.StatusOK {
		t.Fatalf("cancelled status = %d, want 200 (body=%v)", code, body)
	}
	row = fxForwardRow(t, body)
	if row["status"] != ledger.ForwardCancelled ||
		row["cancel_reason"] != ledger.ForwardCancelManual {
		t.Errorf("cancelled row = %v, want cancelled/manual", row)
	}
}

// The list is a pure read and keeps showing a lapsed
// contract as booked; the single read runs lazy expiry,
// reports cancelled/expired, and persists the lapse so
// later reads (single and list) agree.
func TestHTTPGetFXForwardLazyExpiryDivergesFromList(t *testing.T) {
	l, url := seedFXForwardsServer(t)
	if _, err := l.SetForwardSettlementGracePeriod(10 * time.Millisecond); err != nil {
		t.Fatalf("SetForwardSettlementGracePeriod: %v", err)
	}
	mustBookForwardHTTP(t, l, "fwd-lapsed", "USD", "EUR",
		time.Now().Add(30*time.Millisecond))
	time.Sleep(100 * time.Millisecond)

	code, body := getJSON(t, url+"/fx-forwards")
	if code != http.StatusOK {
		t.Fatalf("list status = %d, want 200", code)
	}
	rows := fxForwardRows(t, body)
	if len(rows) != 1 || rows[0]["status"] != ledger.ForwardBooked {
		t.Fatalf("list rows = %v, want fwd-lapsed still booked", rows)
	}

	code, body = getJSON(t, url+"/fx-forwards/fwd-lapsed")
	if code != http.StatusOK {
		t.Fatalf("single status = %d, want 200 (body=%v)", code, body)
	}
	row := fxForwardRow(t, body)
	if row["status"] != ledger.ForwardCancelled ||
		row["cancel_reason"] != ledger.ForwardCancelExpired {
		t.Errorf("single row = %v, want cancelled/expired", row)
	}

	// The lapse persisted: a repeat single read is stable
	// and the list now agrees.
	code, body = getJSON(t, url+"/fx-forwards/fwd-lapsed")
	if code != http.StatusOK {
		t.Fatalf("repeat status = %d, want 200", code)
	}
	row = fxForwardRow(t, body)
	if row["status"] != ledger.ForwardCancelled ||
		row["cancel_reason"] != ledger.ForwardCancelExpired {
		t.Errorf("repeat row = %v, want cancelled/expired", row)
	}
	code, body = getJSON(t, url+"/fx-forwards")
	if code != http.StatusOK {
		t.Fatalf("list-after status = %d, want 200", code)
	}
	rows = fxForwardRows(t, body)
	if len(rows) != 1 || rows[0]["status"] != ledger.ForwardCancelled {
		t.Errorf("list-after rows = %v, want cancelled (lapse persisted)", rows)
	}
	if n := l.ExpireForwards(time.Now()); n != 0 {
		t.Errorf("ExpireForwards after single read = %d, want 0 (already persisted)", n)
	}
}

func TestHTTPGetFXForwardUnknownAndBlank(t *testing.T) {
	_, url := seedFXForwardsServer(t)

	code, body := getJSON(t, url+"/fx-forwards/no-such-forward")
	if code != http.StatusNotFound {
		t.Fatalf("unknown status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrForwardNotFound.Error() {
		t.Errorf("unknown error = %v, want %q", body["error"],
			ledger.ErrForwardNotFound.Error())
	}

	code, body = getJSON(t, url+"/fx-forwards/%20%20")
	if code != http.StatusBadRequest {
		t.Errorf("blank status = %d, want 400 (body=%v)", code, body)
	}
}

func TestHTTPGetFXForwardMethodNotAllowed(t *testing.T) {
	_, url := seedFXForwardsServer(t)
	resp, err := http.Post(url+"/fx-forwards/fwd-x", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
