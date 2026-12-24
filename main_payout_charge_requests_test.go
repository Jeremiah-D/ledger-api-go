package main

import (
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// listedPayoutChargeRequests fetches the LG-597 list for one
// payout and returns its rows, asserting the envelope holds
// exactly the payout_charge_requests key.
func listedPayoutChargeRequests(t *testing.T, url, payoutID string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/payout-charge-requests?payout_id="+payoutID)
	if code != http.StatusOK {
		t.Fatalf("GET /payout-charge-requests status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {payout_charge_requests}", body)
	}
	raw, ok := body["payout_charge_requests"].([]any)
	if !ok {
		t.Fatalf("payout_charge_requests = %v, want a JSON array", body["payout_charge_requests"])
	}
	requests := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		requests = append(requests, item.(map[string]any))
	}
	return requests
}

// applyChargeRequestHTTP records one MT191 charge request
// against payoutID through the apply endpoint.
func applyChargeRequestHTTP(t *testing.T, url, ref, payoutID, amount32B, details string) {
	t.Helper()
	code, body := postMT191Text(t, url+"/exports/mt191/apply",
		mt191HTTPDoc(ref, payoutID, amount32B, details), "ops")
	if code != http.StatusOK {
		t.Fatalf("POST /exports/mt191/apply %s: status=%d body=%v", ref, code, body)
	}
}

func TestHTTPListPayoutChargeRequestsUnknownPayoutEmpty(t *testing.T) {
	srv := gpiTestServer(t)
	resp, err := http.Get(srv.URL + "/payout-charge-requests?payout_id=po-never-charged")
	if err != nil {
		t.Fatalf("GET /payout-charge-requests: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"payout_charge_requests":[]`) {
		t.Errorf("body = %s, want empty array, never null", raw)
	}
	if got := listedPayoutChargeRequests(t, srv.URL, "po-never-charged"); len(got) != 0 {
		t.Errorf("requests = %v, want empty list", got)
	}
}

func TestHTTPListPayoutChargeRequestsPayoutIDRequired(t *testing.T) {
	srv := gpiTestServer(t)
	payoutID := "po-charge-req"
	submittedPayoutHTTP(t, srv.URL, payoutID)
	applyChargeRequestHTTP(t, srv.URL, "MT191LISTREQ001", payoutID, "USD15,00", "Correspondent handling fee")
	for _, suffix := range []string{
		"/payout-charge-requests",
		"/payout-charge-requests?payout_id=",
		"/payout-charge-requests?payout_id=%20%20",
	} {
		code, body := getJSON(t, srv.URL+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", suffix, code, body)
		}
		if _, leaked := body["payout_charge_requests"]; leaked {
			t.Errorf("GET %s leaked requests without a payout filter: %v", suffix, body)
		}
	}
}

func TestHTTPListPayoutChargeRequestsApplyOrderFiltered(t *testing.T) {
	srv := gpiTestServer(t)
	submittedPayoutHTTP(t, srv.URL, "po-charge-1")
	submittedPayoutHTTP(t, srv.URL, "po-charge-2")
	applyChargeRequestHTTP(t, srv.URL, "MT191LIST000001", "po-charge-1", "USD15,00", "Correspondent handling fee")
	applyChargeRequestHTTP(t, srv.URL, "MT191LIST000002", "po-charge-2", "USD9,50", "Other payout fee")
	applyChargeRequestHTTP(t, srv.URL, "MT191LIST000003", "po-charge-1", "USD2,25", "Second handling fee")

	got := listedPayoutChargeRequests(t, srv.URL, "po-charge-1")
	type row struct {
		msgID       string
		amountCents float64
		details     string
	}
	want := []row{
		{"MT191LIST000001", 1500, "Correspondent handling fee"},
		{"MT191LIST000003", 225, "Second handling fee"},
	}
	if len(got) != len(want) {
		t.Fatalf("requests = %v, want %d rows for po-charge-1 only", got, len(want))
	}
	for i, w := range want {
		if got[i]["msg_id"] != w.msgID || got[i]["payout_id"] != "po-charge-1" ||
			got[i]["currency"] != "USD" || got[i]["amount_cents"] != w.amountCents ||
			got[i]["details"] != w.details || got[i]["status"] != "pending" ||
			got[i]["actor"] != "ops" {
			t.Errorf("row %d = %v, want msg_id=%s amount_cents=%v details=%q status pending actor ops",
				i, got[i], w.msgID, w.amountCents, w.details)
		}
		if at, ok := got[i]["applied_at"].(string); !ok || at == "" {
			t.Errorf("row %d applied_at = %v, want a timestamp string", i, got[i]["applied_at"])
		}
	}
	other := listedPayoutChargeRequests(t, srv.URL, "po-charge-2")
	if len(other) != 1 || other[0]["msg_id"] != "MT191LIST000002" {
		t.Errorf("po-charge-2 requests = %v, want its single request", other)
	}
}

func TestHTTPListPayoutChargeRequestsPureRead(t *testing.T) {
	srv := gpiTestServer(t)
	payoutID := "po-charge-pure"
	submittedPayoutHTTP(t, srv.URL, payoutID)
	applyChargeRequestHTTP(t, srv.URL, "MT191LISTPURE01", payoutID, "USD15,00", "Correspondent handling fee")

	before := listedPayoutChargeRequests(t, srv.URL, payoutID)
	for i := 0; i < 3; i++ {
		if got := listedPayoutChargeRequests(t, srv.URL, payoutID); !reflect.DeepEqual(before, got) {
			t.Fatalf("listing %d changed requests: before=%v after=%v", i, before, got)
		}
	}
	// The list route itself decides and debits nothing: POST
	// is refused and the queue is unchanged.
	resp, err := http.Post(srv.URL+"/payout-charge-requests?payout_id="+payoutID,
		"application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /payout-charge-requests: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /payout-charge-requests status = %d, want 405", resp.StatusCode)
	}
	if got := listedPayoutChargeRequests(t, srv.URL, payoutID); !reflect.DeepEqual(before, got) {
		t.Errorf("POST changed requests: before=%v after=%v", before, got)
	}
}
