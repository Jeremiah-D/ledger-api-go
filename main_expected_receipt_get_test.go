package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// expectedReceiptRow unwraps the {"expected_receipt": {...}}
// envelope.
func expectedReceiptRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope = %v, want exactly one key", body)
	}
	row, ok := body["expected_receipt"].(map[string]any)
	if !ok {
		t.Fatalf("expected_receipt = %v, want a JSON object", body["expected_receipt"])
	}
	return row
}

func TestHTTPGetExpectedReceiptExactFields(t *testing.T) {
	l, _ := camt057HTTPSetup(t)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	registerCAMT057HTTP(t, srv.URL+"/exports/camt057/apply", "msg-get-1", "ntfctn-get-1")

	code, body := getJSON(t, srv.URL+"/expected-receipts/msg-get-1")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := expectedReceiptRow(t, body)
	if row["msg_id"] != "msg-get-1" || row["notification_id"] != "ntfctn-get-1" ||
		row["account"] != "bob" || row["amount_cents"] != float64(25000) ||
		row["currency"] != "USD" || row["expected_value_date"] != "2026-11-20" ||
		row["debtor"] != "ACME Corp" || row["actor"] != "ops" {
		t.Errorf("row = %v, want the registered notice exact", row)
	}
	if receivedAt, ok := row["received_at"].(string); !ok || receivedAt == "" {
		t.Errorf("received_at = %v, want a timestamp", row["received_at"])
	}
	if _, ok := row["cancelled"]; ok {
		t.Errorf("live row carries cancelled = %v, want none before withdrawal", row["cancelled"])
	}
	items, ok := row["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("items = %v, want the single registered item", row["items"])
	}
	item, ok := items[0].(map[string]any)
	if !ok || item["id"] != "item-1" || item["amount_cents"] != float64(25000) ||
		item["currency"] != "USD" || item["expected_value_date"] != "2026-11-20" {
		t.Errorf("item = %v, want item-1 25000 USD 2026-11-20", items[0])
	}
}

// The registry is shared: a notice registered through the MT210
// inbound route reads back on the same route.
func TestHTTPGetExpectedReceiptMT210Registered(t *testing.T) {
	l, sched := mt210HTTPSetup(t)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	q := url.Values{}
	q.Set("schedule_id", sched.ID)
	q.Set("servicing_bic", "CITIUS33")
	code, _, doc := getBody(t, srv.URL+"/exports/mt210?"+q.Encode())
	if code != http.StatusOK {
		t.Fatalf("export: status=%d, want 200", code)
	}
	code, body := postMT210Text(t, srv.URL+"/exports/mt210/apply", doc, "ops")
	if code != http.StatusOK {
		t.Fatalf("POST /exports/mt210/apply: status=%d body=%v", code, body)
	}

	code, body = getJSON(t, srv.URL+"/expected-receipts/sched-1")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := expectedReceiptRow(t, body)
	if row["msg_id"] != "sched-1" || row["notification_id"] != "sched-1/run/0" ||
		row["account"] != "bob" || row["amount_cents"] != float64(10000) ||
		row["expected_value_date"] != "2026-11-12" {
		t.Errorf("row = %v, want the MT210-registered notice", row)
	}
}

// A withdrawn notice stays readable with its cancellation
// fields, so the operator can confirm the withdrawal out of
// process.
func TestHTTPGetExpectedReceiptCancelledReadable(t *testing.T) {
	l, _ := camt057HTTPSetup(t)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	registerCAMT057HTTP(t, srv.URL+"/exports/camt057/apply", "msg-get-c1", "ntfctn-get-c1")

	advice := camt058HTTPDoc("001.08", "msg-get-a1", "msg-get-c1", "ntfctn-get-c1",
		"Client withdrew — duplicate notice")
	code, body := postCAMT058XML(t, srv.URL+"/exports/camt058/apply", advice, "ops")
	if code != http.StatusOK {
		t.Fatalf("POST /exports/camt058/apply: status=%d body=%v", code, body)
	}

	code, body = getJSON(t, srv.URL+"/expected-receipts/msg-get-c1")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := expectedReceiptRow(t, body)
	if row["cancelled"] != true || row["cancel_msg_id"] != "msg-get-a1" ||
		row["cancel_reason"] != "Client withdrew — duplicate notice" {
		t.Errorf("row = %v, want the cancellation fields verbatim", row)
	}
	if cancelledAt, ok := row["cancelled_at"].(string); !ok || cancelledAt == "" {
		t.Errorf("cancelled_at = %v, want a timestamp", row["cancelled_at"])
	}
	if row["amount_cents"] != float64(25000) || row["account"] != "bob" {
		t.Errorf("row = %v, want the original notice fields kept", row)
	}
}

// Replaying the same MsgId is a duplicate no-op: the readback
// stays the originally registered record.
func TestHTTPGetExpectedReceiptDuplicateApplyConsistent(t *testing.T) {
	l, _ := camt057HTTPSetup(t)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	registerCAMT057HTTP(t, srv.URL+"/exports/camt057/apply", "msg-get-d1", "ntfctn-get-d1")
	registerCAMT057HTTP(t, srv.URL+"/exports/camt057/apply", "msg-get-d1", "ntfctn-get-d1")

	code, body := getJSON(t, srv.URL+"/expected-receipts/msg-get-d1")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := expectedReceiptRow(t, body)
	if row["msg_id"] != "msg-get-d1" || row["amount_cents"] != float64(25000) {
		t.Errorf("row = %v, want the original record, not doubled", row)
	}
	if items, ok := row["items"].([]any); !ok || len(items) != 1 {
		t.Errorf("items = %v, want the single original item", row["items"])
	}
}

func TestHTTPGetExpectedReceiptUnknown404(t *testing.T) {
	l, _ := camt057HTTPSetup(t)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	registerCAMT057HTTP(t, srv.URL+"/exports/camt057/apply", "msg-get-u1", "ntfctn-get-u1")

	for _, id := range []string{"msg-never-registered", strings.ToUpper("msg-get-u1")} {
		code, body := getJSON(t, srv.URL+"/expected-receipts/"+id)
		if code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404 (body=%v)", id, code, body)
		}
		if body["error"] != "expected receipt not found" {
			t.Errorf("%s error = %v, want %q", id, body["error"], "expected receipt not found")
		}
	}
}

func TestHTTPGetExpectedReceiptBlankID400(t *testing.T) {
	l, _ := camt057HTTPSetup(t)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	code, body := getJSON(t, srv.URL+"/expected-receipts/%20")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "msg_id is required" {
		t.Errorf("error = %v, want %q", body["error"], "msg_id is required")
	}
}

// The single read is pure: no audit event lands, the ledger
// version does not move, and the notified-inflow forecast is
// unchanged.
func TestHTTPGetExpectedReceiptReadOnly(t *testing.T) {
	l, _ := camt057HTTPSetup(t)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	registerCAMT057HTTP(t, srv.URL+"/exports/camt057/apply", "msg-get-r1", "ntfctn-get-r1")

	valueDate := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	notifiedInflow := func() int64 {
		var total int64
		for _, pos := range l.IntradayLiquidity(valueDate).Positions {
			total += pos.NotifiedInflowCents
		}
		return total
	}
	if got := notifiedInflow(); got != 25000 {
		t.Fatalf("notified inflow before reads = %d, want 25000", got)
	}
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()

	for i := 0; i < 2; i++ {
		code, _ := getJSON(t, srv.URL+"/expected-receipts/msg-get-r1")
		if code != http.StatusOK {
			t.Fatalf("read %d status = %d, want 200", i, code)
		}
	}
	if writtenAfter, _, _ := l.AuditStats(); writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, got)
	}
	if got := notifiedInflow(); got != 25000 {
		t.Errorf("notified inflow after reads = %d, want 25000 unchanged", got)
	}
	if receipt, ok := l.GetExpectedReceipt("msg-get-r1"); !ok || receipt.Cancelled {
		t.Errorf("receipt after reads = %+v ok=%v, want still live", receipt, ok)
	}
}

func TestHTTPGetExpectedReceiptMethodNotAllowed(t *testing.T) {
	l, _ := camt057HTTPSetup(t)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	registerCAMT057HTTP(t, srv.URL+"/exports/camt057/apply", "msg-get-m1", "ntfctn-get-m1")

	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, srv.URL+"/expected-receipts/msg-get-m1", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s expected receipt readback: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}
