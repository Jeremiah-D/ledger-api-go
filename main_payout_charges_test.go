package main

import (
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// listedPayoutCharges fetches the LG-598 list for one payout
// and returns its rows, asserting the envelope holds exactly
// the payout_charges key.
func listedPayoutCharges(t *testing.T, url, payoutID string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/payout-charges?payout_id="+payoutID)
	if code != http.StatusOK {
		t.Fatalf("GET /payout-charges status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {payout_charges}", body)
	}
	raw, ok := body["payout_charges"].([]any)
	if !ok {
		t.Fatalf("payout_charges = %v, want a JSON array", body["payout_charges"])
	}
	charges := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		charges = append(charges, item.(map[string]any))
	}
	return charges
}

// applyChargeAdviceHTTP records one MT190 charge advice
// against payoutID through the apply endpoint, value-dated
// today on the payout's currency.
func applyChargeAdviceHTTP(t *testing.T, url, ref, payoutID, amount, details string) {
	t.Helper()
	amount32A := time.Now().UTC().Format("060102") + amount
	code, body := postMT190Text(t, url+"/exports/mt190/apply",
		mt190HTTPDoc(ref, payoutID, amount32A, details), "ops")
	if code != http.StatusOK {
		t.Fatalf("POST /exports/mt190/apply %s: status=%d body=%v", ref, code, body)
	}
}

func TestHTTPListPayoutChargesUnknownPayoutEmpty(t *testing.T) {
	srv := gpiTestServer(t)
	resp, err := http.Get(srv.URL + "/payout-charges?payout_id=po-never-charged")
	if err != nil {
		t.Fatalf("GET /payout-charges: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"payout_charges":[]`) {
		t.Errorf("body = %s, want empty array, never null", raw)
	}
	if got := listedPayoutCharges(t, srv.URL, "po-never-charged"); len(got) != 0 {
		t.Errorf("charges = %v, want empty list", got)
	}
}

func TestHTTPListPayoutChargesPayoutIDRequired(t *testing.T) {
	srv := gpiTestServer(t)
	payoutID := "po-charge-advice"
	submittedPayoutHTTP(t, srv.URL, payoutID)
	applyChargeAdviceHTTP(t, srv.URL, "MT190LISTADV001", payoutID, "USD15,00", "Correspondent handling fee")
	for _, suffix := range []string{
		"/payout-charges",
		"/payout-charges?payout_id=",
		"/payout-charges?payout_id=%20%20",
	} {
		code, body := getJSON(t, srv.URL+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", suffix, code, body)
		}
		if _, leaked := body["payout_charges"]; leaked {
			t.Errorf("GET %s leaked charges without a payout filter: %v", suffix, body)
		}
	}
}

func TestHTTPListPayoutChargesApplyOrderFiltered(t *testing.T) {
	srv := gpiTestServer(t)
	submittedPayoutHTTP(t, srv.URL, "po-advice-1")
	submittedPayoutHTTP(t, srv.URL, "po-advice-2")
	applyChargeAdviceHTTP(t, srv.URL, "MT190LIST000001", "po-advice-1", "USD15,00", "Correspondent handling fee")
	applyChargeAdviceHTTP(t, srv.URL, "MT190LIST000002", "po-advice-2", "USD9,50", "Other payout fee")
	applyChargeAdviceHTTP(t, srv.URL, "MT190LIST000003", "po-advice-1", "USD2,25", "Second handling fee")

	got := listedPayoutCharges(t, srv.URL, "po-advice-1")
	type row struct {
		msgID       string
		amountCents float64
		details     string
	}
	want := []row{
		{"MT190LIST000001", 1500, "Correspondent handling fee"},
		{"MT190LIST000003", 225, "Second handling fee"},
	}
	if len(got) != len(want) {
		t.Fatalf("charges = %v, want %d rows for po-advice-1 only", got, len(want))
	}
	for i, w := range want {
		if got[i]["msg_id"] != w.msgID || got[i]["payout_id"] != "po-advice-1" ||
			got[i]["currency"] != "USD" || got[i]["amount_cents"] != w.amountCents ||
			got[i]["value_date"] != time.Now().UTC().Format("060102") ||
			got[i]["details"] != w.details || got[i]["actor"] != "ops" {
			t.Errorf("row %d = %v, want msg_id=%s amount_cents=%v details=%q actor ops",
				i, got[i], w.msgID, w.amountCents, w.details)
		}
		if at, ok := got[i]["applied_at"].(string); !ok || at == "" {
			t.Errorf("row %d applied_at = %v, want a timestamp string", i, got[i]["applied_at"])
		}
	}
	other := listedPayoutCharges(t, srv.URL, "po-advice-2")
	if len(other) != 1 || other[0]["msg_id"] != "MT190LIST000002" {
		t.Errorf("po-advice-2 charges = %v, want its single advice", other)
	}
}

func TestHTTPListPayoutChargesPureRead(t *testing.T) {
	srv := gpiTestServer(t)
	payoutID := "po-advice-pure"
	submittedPayoutHTTP(t, srv.URL, payoutID)
	applyChargeAdviceHTTP(t, srv.URL, "MT190LISTPURE01", payoutID, "USD15,00", "Correspondent handling fee")

	before := listedPayoutCharges(t, srv.URL, payoutID)
	for i := 0; i < 3; i++ {
		if got := listedPayoutCharges(t, srv.URL, payoutID); !reflect.DeepEqual(before, got) {
			t.Fatalf("listing %d changed charges: before=%v after=%v", i, before, got)
		}
	}
	// The list route itself debits nothing: POST is refused
	// and the recorded advices are unchanged.
	resp, err := http.Post(srv.URL+"/payout-charges?payout_id="+payoutID,
		"application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /payout-charges: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /payout-charges status = %d, want 405", resp.StatusCode)
	}
	if got := listedPayoutCharges(t, srv.URL, payoutID); !reflect.DeepEqual(before, got) {
		t.Errorf("POST changed charges: before=%v after=%v", before, got)
	}
}
