package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// TestHTTPGetRepair covers GET /repairs/{id} (LG-602): the
// read-back for a repair_id handed to operators by inbound apply
// errors. Unknown ID is 404; an open record returns its fields in
// a {"repair": {...}} envelope; after a successful fix the
// terminal record stays readable with its payout_id; non-GET is
// 405. The read is pure: repeated GETs change nothing.
func TestHTTPGetRepair(t *testing.T) {
	l := ledger.New(ledger.WithPayoutClearingAccount("payout-clearing"))
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	rec, err := l.EnqueueRepair(ledger.PayoutInstruction{
		ID:             "po-http-602",
		PayeeAccount:   "saver",
		AmountCents:    50000,
		Destination:    "",
		Maker:          "alice",
		IdempotencyKey: "idem-po-http-602",
	}, ledger.RepairReasonMissingField, "ops")
	if err != nil {
		t.Fatalf("EnqueueRepair: %v", err)
	}
	url := srv.URL + "/repairs/" + rec.ID

	code, body := getJSON(t, srv.URL+"/repairs/repair-999")
	if code != http.StatusNotFound {
		t.Errorf("unknown repair: status = %d, want 404 (body=%v)", code, body)
	}

	code, body = getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("open repair: status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {repair}", body)
	}
	got, ok := body["repair"].(map[string]any)
	if !ok {
		t.Fatalf("repair = %v, want object", body["repair"])
	}
	for key, want := range map[string]any{
		"id":           rec.ID,
		"reason_code":  ledger.RepairReasonMissingField,
		"status":       ledger.RepairStatusOpen,
		"repair_count": float64(0),
	} {
		if got[key] != want {
			t.Errorf("repair[%q] = %v, want %v", key, got[key], want)
		}
	}
	inst, ok := got["instruction"].(map[string]any)
	if !ok || inst["id"] != "po-http-602" {
		t.Errorf("instruction = %v, want snapshot of po-http-602", got["instruction"])
	}
	if _, present := got["payout_id"]; present {
		t.Errorf("open repair payout_id = %v, want absent", got["payout_id"])
	}

	// A second read is identical in state: no lazy expiry, no
	// counter movement.
	code, body = getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("second read: status = %d, want 200", code)
	}
	if again := body["repair"].(map[string]any); again["status"] != ledger.RepairStatusOpen || again["repair_count"] != float64(0) {
		t.Errorf("second read = %v, want still open with repair_count 0", again)
	}

	// Fix it, then the terminal record stays readable.
	code, _ = postJSONWithActor(t, url+"/fix", `{"fixed_fields":{"destination":"FPS:6222000012345678"}}`, "ops")
	if code != http.StatusOK {
		t.Fatalf("fix: status = %d, want 200", code)
	}
	code, body = getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("terminal repair: status = %d, want 200 (body=%v)", code, body)
	}
	got = body["repair"].(map[string]any)
	if got["status"] != ledger.RepairStatusResubmitted {
		t.Errorf("terminal status = %v, want %q", got["status"], ledger.RepairStatusResubmitted)
	}
	if got["payout_id"] != "po-http-602" {
		t.Errorf("terminal payout_id = %v, want po-http-602", got["payout_id"])
	}
	if got["repair_count"] != float64(1) {
		t.Errorf("terminal repair_count = %v, want 1", got["repair_count"])
	}

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequest(method, url, nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s /repairs/{id}: status = %d, want 405", method, resp.StatusCode)
		}
	}
}
