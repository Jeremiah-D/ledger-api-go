package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// mt202ChargesTestServer builds a server with two applied
// MT202 instructions (MT202-CHG-1, MT202-CHG-2) ready to take
// MT290 charge advices.
func mt202ChargesTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	l := mt202HTTPSetup(t)
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	for _, ref := range []string{"MT202-CHG-1", "MT202-CHG-2"} {
		code, body := postMT202Text(t, srv.URL+"/exports/mt202/apply", mt202HTTPDoc(ref), "ops")
		if code != http.StatusOK {
			t.Fatalf("POST /exports/mt202/apply %s: status=%d body=%v", ref, code, body)
		}
	}
	return srv
}

// applyMT290AdviceHTTP records one MT290 charge advice
// against mt202Ref through the apply endpoint.
func applyMT290AdviceHTTP(t *testing.T, url, ref, mt202Ref, amount, details string) {
	t.Helper()
	code, body := postMT290Text(t, url+"/exports/mt290/apply",
		mt290HTTPDoc(ref, mt202Ref, amount, details), "ops")
	if code != http.StatusOK {
		t.Fatalf("POST /exports/mt290/apply %s: status=%d body=%v", ref, code, body)
	}
}

// listedMT202Charges fetches the LG-599 list for one MT202
// and returns its rows, asserting the envelope holds exactly
// the mt202_charges key.
func listedMT202Charges(t *testing.T, url, mt202Ref string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/mt202-charges?mt202_ref="+mt202Ref)
	if code != http.StatusOK {
		t.Fatalf("GET /mt202-charges status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {mt202_charges}", body)
	}
	raw, ok := body["mt202_charges"].([]any)
	if !ok {
		t.Fatalf("mt202_charges = %v, want a JSON array", body["mt202_charges"])
	}
	charges := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		charges = append(charges, item.(map[string]any))
	}
	return charges
}

func TestHTTPListMT202ChargesUnknownMT202Empty(t *testing.T) {
	srv := mt202ChargesTestServer(t)
	// Both an unknown MT202 and a known one with no advices
	// recorded are 200 [], never null, never 404.
	for _, ref := range []string{"MT202-NEVER-CHARGED", "MT202-CHG-1"} {
		resp, err := http.Get(srv.URL + "/mt202-charges?mt202_ref=" + ref)
		if err != nil {
			t.Fatalf("GET /mt202-charges: %v", err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d, want 200 (body=%s)", ref, resp.StatusCode, raw)
		}
		if !strings.Contains(string(raw), `"mt202_charges":[]`) {
			t.Errorf("%s body = %s, want empty array, never null", ref, raw)
		}
		if got := listedMT202Charges(t, srv.URL, ref); len(got) != 0 {
			t.Errorf("%s charges = %v, want empty list", ref, got)
		}
	}
}

func TestHTTPListMT202ChargesRefRequired(t *testing.T) {
	srv := mt202ChargesTestServer(t)
	applyMT290AdviceHTTP(t, srv.URL, "MT290LISTADV001", "MT202-CHG-1", "USD15,00", "Correspondent handling fee")
	for _, suffix := range []string{
		"/mt202-charges",
		"/mt202-charges?mt202_ref=",
		"/mt202-charges?mt202_ref=%20%20",
	} {
		code, body := getJSON(t, srv.URL+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", suffix, code, body)
		}
		if _, leaked := body["mt202_charges"]; leaked {
			t.Errorf("GET %s leaked charges without an MT202 filter: %v", suffix, body)
		}
	}
}

func TestHTTPListMT202ChargesApplyOrderFiltered(t *testing.T) {
	srv := mt202ChargesTestServer(t)
	applyMT290AdviceHTTP(t, srv.URL, "MT290LIST000001", "MT202-CHG-1", "USD15,00", "Correspondent handling fee")
	applyMT290AdviceHTTP(t, srv.URL, "MT290LIST000002", "MT202-CHG-2", "USD9,50", "Other MT202 fee")
	applyMT290AdviceHTTP(t, srv.URL, "MT290LIST000003", "MT202-CHG-1", "USD2,25", "Second handling fee")

	got := listedMT202Charges(t, srv.URL, "MT202-CHG-1")
	type row struct {
		msgID       string
		amountCents float64
		details     string
	}
	want := []row{
		{"MT290LIST000001", 1500, "Correspondent handling fee"},
		{"MT290LIST000003", 225, "Second handling fee"},
	}
	if len(got) != len(want) {
		t.Fatalf("charges = %v, want %d rows for MT202-CHG-1 only", got, len(want))
	}
	for i, w := range want {
		if got[i]["msg_id"] != w.msgID || got[i]["mt202_ref"] != "MT202-CHG-1" ||
			got[i]["currency"] != "USD" || got[i]["amount_cents"] != w.amountCents ||
			got[i]["details"] != w.details || got[i]["actor"] != "ops" {
			t.Errorf("row %d = %v, want msg_id=%s amount_cents=%v details=%q actor ops",
				i, got[i], w.msgID, w.amountCents, w.details)
		}
		if at, ok := got[i]["applied_at"].(string); !ok || at == "" {
			t.Errorf("row %d applied_at = %v, want a timestamp string", i, got[i]["applied_at"])
		}
		if _, hasValueDate := got[i]["value_date"]; hasValueDate {
			t.Errorf("row %d carries value_date = %v, want none (:32B: has no date)", i, got[i]["value_date"])
		}
	}
	other := listedMT202Charges(t, srv.URL, "MT202-CHG-2")
	if len(other) != 1 || other[0]["msg_id"] != "MT290LIST000002" {
		t.Errorf("MT202-CHG-2 charges = %v, want its single advice", other)
	}
}

func TestHTTPListMT202ChargesPureRead(t *testing.T) {
	srv := mt202ChargesTestServer(t)
	applyMT290AdviceHTTP(t, srv.URL, "MT290LISTPURE01", "MT202-CHG-1", "USD15,00", "Correspondent handling fee")

	before := listedMT202Charges(t, srv.URL, "MT202-CHG-1")
	for i := 0; i < 3; i++ {
		if got := listedMT202Charges(t, srv.URL, "MT202-CHG-1"); !reflect.DeepEqual(before, got) {
			t.Fatalf("listing %d changed charges: before=%v after=%v", i, before, got)
		}
	}
	// The list route itself debits nothing: POST is refused
	// and the recorded advices are unchanged.
	resp, err := http.Post(srv.URL+"/mt202-charges?mt202_ref=MT202-CHG-1",
		"application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /mt202-charges: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /mt202-charges status = %d, want 405", resp.StatusCode)
	}
	if got := listedMT202Charges(t, srv.URL, "MT202-CHG-1"); !reflect.DeepEqual(before, got) {
		t.Errorf("POST changed charges: before=%v after=%v", before, got)
	}
}
