package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func deferredRevenueRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {deferred_revenue}", body)
	}
	row, ok := body["deferred_revenue"].(map[string]any)
	if !ok {
		t.Fatalf("deferred_revenue = %v, want a JSON object", body["deferred_revenue"])
	}
	return row
}

func TestHTTPGetDeferredRevenueActiveFields(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)

	code, body := getJSON(t, url+"/deferred-revenues/defrev-0001")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := deferredRevenueRow(t, body)
	if row["id"] != "defrev-0001" || row["customer"] != "acme" ||
		row["total_cents"] != float64(12000) || row["currency"] != "USD" ||
		row["periods"] != float64(12) || row["periods_recognized"] != float64(1) ||
		row["recognized_cents"] != float64(1000) ||
		row["remaining_cents"] != float64(11000) ||
		row["status"] != ledger.DeferredActive {
		t.Errorf("row = %v, want the full active contract terms", row)
	}
	if _, present := row["entry_id"]; !present {
		t.Errorf("row = %v, want entry_id present", row)
	}
	if _, present := row["created_at"]; !present {
		t.Errorf("row = %v, want created_at present", row)
	}
	if _, present := row["movements"]; present {
		t.Errorf("row carries movements = %v, want no movement log in the readback", row["movements"])
	}
}

func TestHTTPGetDeferredRevenuePartialRecognitionFollows(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	c := mustReceiveDeferred(t, l, "acme", 10001, "USD", 3)

	code, body := getJSON(t, url+"/deferred-revenues/"+c.ID)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := deferredRevenueRow(t, body)
	if row["periods_recognized"] != float64(0) ||
		row["recognized_cents"] != float64(0) ||
		row["remaining_cents"] != float64(10001) {
		t.Errorf("row = %v, want 0 periods / 0 recognized / 10001 remaining before recognition", row)
	}

	if _, err := l.RecognizeRevenue(c.ID, time.Now()); err != nil {
		t.Fatalf("RecognizeRevenue: %v", err)
	}
	code, body = getJSON(t, url+"/deferred-revenues/"+c.ID)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row = deferredRevenueRow(t, body)
	if row["status"] != ledger.DeferredActive ||
		row["periods_recognized"] != float64(1) ||
		row["recognized_cents"] != float64(3333) ||
		row["remaining_cents"] != float64(6668) {
		t.Errorf("row = %v, want active with 1 period / 3333 recognized / 6668 remaining after one recognition", row)
	}
}

func TestHTTPGetDeferredRevenueTerminalStates(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)

	for id, want := range map[string]struct {
		status     string
		periods    float64
		recognized float64
	}{
		"defrev-0002": {ledger.DeferredCompleted, 2, 6000},
		"defrev-0003": {ledger.DeferredRefunded, 0, 0},
		"defrev-0004": {ledger.DeferredRecognized, 0, 4000},
	} {
		code, body := getJSON(t, url+"/deferred-revenues/"+id)
		if code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200 (body=%v)", id, code, body)
		}
		row := deferredRevenueRow(t, body)
		if row["id"] != id || row["status"] != want.status ||
			row["periods_recognized"] != want.periods ||
			row["recognized_cents"] != want.recognized ||
			row["remaining_cents"] != float64(0) {
			t.Errorf("%s row = %v, want status %s periods %v recognized %v remaining 0",
				id, row, want.status, want.periods, want.recognized)
		}
		settled, present := row["settled_at"]
		if !present || settled == "" || settled == "0001-01-01T00:00:00Z" {
			t.Errorf("%s row = %v, want a non-zero settled_at", id, row)
		}
	}
}

func TestHTTPGetDeferredRevenueUnknown(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)

	code, body := getJSON(t, url+"/deferred-revenues/defrev-9999")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrDeferredRevenueNotFound.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrDeferredRevenueNotFound.Error())
	}
	// Case is preserved, never normalized.
	code, _ = getJSON(t, url+"/deferred-revenues/DEFREV-0001")
	if code != http.StatusNotFound {
		t.Errorf("upper-case id status = %d, want 404", code)
	}
}

func TestHTTPGetDeferredRevenueBlankID(t *testing.T) {
	_, url := seedDeferredRevenuesServer(t)
	code, body := getJSON(t, url+"/deferred-revenues/%20%20")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "id is required" {
		t.Errorf("error = %v, want id is required", body["error"])
	}
}

func TestHTTPGetDeferredRevenueMethodNotAllowed(t *testing.T) {
	l, url := seedDeferredRevenuesServer(t)
	seedFourDeferredRevenues(t, l)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/deferred-revenues/defrev-0001", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /deferred-revenues/defrev-0001: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}

// The single read is pure: it never recognizes a period, so
// periods_recognized and remaining_cents are unchanged across
// repeated reads, the list is unchanged, and no audit event or
// journal entry lands.
func TestHTTPGetDeferredRevenueReadOnlyNoRecognition(t *testing.T) {
	// Own fixture with an audit log (the shared seed helper has
	// none) so the no-audit assertion is meaningful.
	al, err := ledger.NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(ledger.WithAuditLog(al))
	if err := l.SetDeferredRevenueConfig(ledger.DeferredRevenueConfig{
		CashAccount:      "cash-operating",
		LiabilityAccount: "deferred-revenue",
		RevenueAccount:   "revenue-subscriptions",
	}); err != nil {
		t.Fatalf("SetDeferredRevenueConfig: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	url := srv.URL
	c := mustReceiveDeferred(t, l, "acme", 12000, "USD", 12)
	if _, err := l.RecognizeRevenue(c.ID, time.Now()); err != nil {
		t.Fatalf("RecognizeRevenue: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		written, _, _ := l.AuditStats()
		time.Sleep(50 * time.Millisecond)
		again, _, _ := l.AuditStats()
		if written == again && written > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit written = %d, want seed events flushed", again)
		}
	}
	writtenBefore, _, _ := l.AuditStats()
	entriesBefore := len(l.Entries())
	movementsBefore := len(l.DeferredRevenueMovements(c.ID))
	_, listBefore := getJSON(t, url+"/deferred-revenues")

	code, first := getJSON(t, url+"/deferred-revenues/"+c.ID)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, first)
	}
	row := deferredRevenueRow(t, first)
	if row["status"] != ledger.DeferredActive ||
		row["periods_recognized"] != float64(1) ||
		row["remaining_cents"] != float64(11000) {
		t.Errorf("row = %v, want still active with 1 period / 11000 remaining (no recognition)", row)
	}
	code, second := getJSON(t, url+"/deferred-revenues/"+c.ID)
	if code != http.StatusOK {
		t.Fatalf("second status = %d, want 200", code)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("repeated reads differ: %v vs %v", first, second)
	}
	_, listAfter := getJSON(t, url+"/deferred-revenues")
	if !reflect.DeepEqual(listBefore, listAfter) {
		t.Errorf("list changed across single reads: %v vs %v", listBefore, listAfter)
	}
	time.Sleep(50 * time.Millisecond)
	if writtenAfter, _, _ := l.AuditStats(); writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d -> %d, want unchanged (no recognition)", entriesBefore, got)
	}
	if got := len(l.DeferredRevenueMovements(c.ID)); got != movementsBefore {
		t.Errorf("movements = %d -> %d, want unchanged", movementsBefore, got)
	}
	contract, ok := l.DeferredRevenue(c.ID)
	if !ok || contract.Status != ledger.DeferredActive ||
		contract.PeriodsRecognized != 1 || contract.RemainingCents != 11000 {
		t.Errorf("contract after reads = %+v ok=%v, want still active with 1 period / 11000 remaining", contract, ok)
	}
}
