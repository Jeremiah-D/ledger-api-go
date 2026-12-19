package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedClearingBatchesServer builds a ledger with an audit log and
// no batches; each test opens its own.
func seedClearingBatchesServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	al, err := ledger.NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(ledger.WithAuditLog(al))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func clearingBatchRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["clearing_batches"].([]any)
	if !ok {
		t.Fatalf("clearing_batches = %v, want a JSON array", body["clearing_batches"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func mustOpenBatchHTTP(t *testing.T, l *ledger.Ledger, id string, legs []ledger.ClearingLeg) {
	t.Helper()
	if _, err := l.OpenClearingBatch(id, legs, ""); err != nil {
		t.Fatalf("OpenClearingBatch %s: %v", id, err)
	}
}

// seedThreeClearingBatches opens, out of ID order, one open
// multi-currency batch, one settled USD batch, and one cancelled
// EUR batch.
func seedThreeClearingBatches(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	mustOpenBatchHTTP(t, l, "cb-settled", []ledger.ClearingLeg{
		{ID: "s1", From: "alice", To: "bob", AmountCents: 100, Currency: "USD"},
		{ID: "s2", From: "bob", To: "carol", AmountCents: 40, Currency: "USD", Memo: "partial"},
	})
	if _, err := l.SettleClearingBatch("cb-settled", time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("SettleClearingBatch: %v", err)
	}
	mustOpenBatchHTTP(t, l, "cb-open", []ledger.ClearingLeg{
		{ID: "o1", From: "marketplace", To: "seller-a", AmountCents: 10000, Currency: "USD"},
		{ID: "o2", From: "marketplace", To: "seller-b", AmountCents: 5000, Currency: "EUR"},
	})
	mustOpenBatchHTTP(t, l, "cb-cancelled", []ledger.ClearingLeg{
		{ID: "c1", From: "dave", To: "erin", AmountCents: 700, Currency: "EUR"},
	})
	if _, err := l.CancelClearingBatch("cb-cancelled"); err != nil {
		t.Fatalf("CancelClearingBatch: %v", err)
	}
}

func TestHTTPListClearingBatchesEmpty(t *testing.T) {
	_, url := seedClearingBatchesServer(t)
	code, body := getJSON(t, url+"/clearing-batches")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := clearingBatchRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListClearingBatchesRowShapeAndOrder(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)

	code, body := getJSON(t, url+"/clearing-batches")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := clearingBatchRows(t, body)
	if len(rows) != 3 {
		t.Fatalf("rows = %v, want 3", rows)
	}
	wantIDs := []string{"cb-cancelled", "cb-open", "cb-settled"}
	wantStatus := []string{ledger.ClearingCancelled, ledger.ClearingOpen, ledger.ClearingSettled}
	for i := range wantIDs {
		if rows[i]["id"] != wantIDs[i] || rows[i]["status"] != wantStatus[i] {
			t.Errorf("row %d = %v, want %s/%s", i, rows[i], wantIDs[i], wantStatus[i])
		}
	}
	// The open row carries its full legs.
	legs, ok := rows[1]["legs"].([]any)
	if !ok || len(legs) != 2 {
		t.Fatalf("open legs = %v, want 2 legs", rows[1]["legs"])
	}
	leg := legs[0].(map[string]any)
	if leg["id"] != "o1" || leg["from"] != "marketplace" || leg["to"] != "seller-a" ||
		leg["amount_cents"] != float64(10000) || leg["currency"] != "USD" {
		t.Errorf("leg = %v, want the full first leg", leg)
	}
	if _, present := rows[1]["entry_ids"]; present {
		t.Errorf("open row entry_ids = %v, want absent before settle", rows[1]["entry_ids"])
	}
}

func TestHTTPListClearingBatchesSettledRow(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)

	code, body := getJSON(t, url+"/clearing-batches?status=settled")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	rows := clearingBatchRows(t, body)
	if len(rows) != 1 || rows[0]["id"] != "cb-settled" {
		t.Fatalf("rows = %v, want only cb-settled", rows)
	}
	if rows[0]["settled_at"] != "2026-12-19T12:00:00Z" {
		t.Errorf("settled_at = %v, want the settle time", rows[0]["settled_at"])
	}
	entryIDs, ok := rows[0]["entry_ids"].([]any)
	if !ok || len(entryIDs) == 0 {
		t.Fatalf("entry_ids = %v, want journaled net entries", rows[0]["entry_ids"])
	}
	if entryIDs[0] != "clearing/cb-settled/1" {
		t.Errorf("entry_ids[0] = %v, want clearing/cb-settled/1", entryIDs[0])
	}
}

func TestHTTPListClearingBatchesStatusFilter(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)
	for status, id := range map[string]string{
		ledger.ClearingOpen:      "cb-open",
		ledger.ClearingSettled:   "cb-settled",
		ledger.ClearingCancelled: "cb-cancelled",
	} {
		code, body := getJSON(t, url+"/clearing-batches?status="+status)
		if code != http.StatusOK {
			t.Fatalf("status=%s: code = %d, want 200", status, code)
		}
		rows := clearingBatchRows(t, body)
		if len(rows) != 1 || rows[0]["id"] != id {
			t.Errorf("status=%s rows = %v, want only %s", status, rows, id)
		}
	}
}

func TestHTTPListClearingBatchesInvalidStatus(t *testing.T) {
	_, url := seedClearingBatchesServer(t)
	code, body := getJSON(t, url+"/clearing-batches?status=pending")
	if code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "invalid status: want open, settled, or cancelled" {
		t.Errorf("error = %v, want the legal values listed", body["error"])
	}
}

func TestHTTPListClearingBatchesCurrencyFilter(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)

	// USD: the open multi-currency batch (one USD leg) and the
	// settled batch; the multi-currency batch appears once.
	code, body := getJSON(t, url+"/clearing-batches?currency=USD")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	rows := clearingBatchRows(t, body)
	if len(rows) != 2 || rows[0]["id"] != "cb-open" || rows[1]["id"] != "cb-settled" {
		t.Errorf("USD rows = %v, want cb-open then cb-settled", rows)
	}
	// EUR: open and cancelled.
	code, body = getJSON(t, url+"/clearing-batches?currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("EUR code = %d, want 200", code)
	}
	if rows := clearingBatchRows(t, body); len(rows) != 2 {
		t.Errorf("EUR rows = %v, want 2", rows)
	}
	// Unknown currency is an empty list, not a 404.
	code, body = getJSON(t, url+"/clearing-batches?currency=JPY")
	if code != http.StatusOK {
		t.Fatalf("unknown currency code = %d, want 200", code)
	}
	if rows := clearingBatchRows(t, body); len(rows) != 0 {
		t.Errorf("unknown currency rows = %v, want empty", rows)
	}
}

func TestHTTPListClearingBatchesFiltersIntersect(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)

	code, body := getJSON(t, url+"/clearing-batches?status=open&currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	rows := clearingBatchRows(t, body)
	if len(rows) != 1 || rows[0]["id"] != "cb-open" {
		t.Errorf("rows = %v, want only cb-open", rows)
	}
	// No settled batch holds EUR.
	code, body = getJSON(t, url+"/clearing-batches?status=settled&currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("intersect code = %d, want 200", code)
	}
	if rows := clearingBatchRows(t, body); len(rows) != 0 {
		t.Errorf("intersect rows = %v, want empty", rows)
	}
}

func TestHTTPListClearingBatchesBlankParamsDoNotFilter(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)
	code, body := getJSON(t, url+"/clearing-batches?status=%20&currency=%20")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	if rows := clearingBatchRows(t, body); len(rows) != 3 {
		t.Errorf("rows = %v, want all 3", rows)
	}
}

// The inventory read is pure: no audit event lands and the open
// batch stays open (still settleable afterwards).
func TestHTTPListClearingBatchesReadOnly(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)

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

	code, _ := getJSON(t, url+"/clearing-batches?status=open")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	time.Sleep(50 * time.Millisecond)
	if writtenAfter, _, _ := l.AuditStats(); writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	batch, ok := l.ClearingBatch("cb-open")
	if !ok || batch.Status != ledger.ClearingOpen {
		t.Errorf("open batch after read = %+v ok=%v, want still open", batch, ok)
	}
}

func TestHTTPListClearingBatchesMethodNotAllowed(t *testing.T) {
	_, url := seedClearingBatchesServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/clearing-batches", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /clearing-batches: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}
