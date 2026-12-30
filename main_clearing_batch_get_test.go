package main

import (
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func clearingBatchRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {clearing_batch}", body)
	}
	row, ok := body["clearing_batch"].(map[string]any)
	if !ok {
		t.Fatalf("clearing_batch = %v, want a JSON object", body["clearing_batch"])
	}
	return row
}

func TestHTTPGetClearingBatchOpenFieldsAndLegs(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)

	code, body := getJSON(t, url+"/clearing-batches/cb-open")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := clearingBatchRow(t, body)
	if row["id"] != "cb-open" || row["status"] != ledger.ClearingOpen {
		t.Errorf("row = %v, want cb-open/open", row)
	}
	if row["created_at"] == nil {
		t.Errorf("row = %v, want created_at present", row)
	}
	if _, present := row["entry_ids"]; present {
		t.Errorf("open row entry_ids = %v, want absent before settle", row["entry_ids"])
	}
	// settled_at is a time.Time, so omitempty does not drop the
	// zero value: open rows carry the zero timestamp, exactly
	// like the LG-571 list rows.
	if row["settled_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("open row settled_at = %v, want zero time before settle", row["settled_at"])
	}
	legs, ok := row["legs"].([]any)
	if !ok || len(legs) != 2 {
		t.Fatalf("legs = %v, want 2 legs", row["legs"])
	}
	leg0 := legs[0].(map[string]any)
	if leg0["id"] != "o1" || leg0["from"] != "marketplace" || leg0["to"] != "seller-a" ||
		leg0["amount_cents"] != float64(10000) || leg0["currency"] != "USD" {
		t.Errorf("leg0 = %v, want the full first leg", leg0)
	}
	leg1 := legs[1].(map[string]any)
	if leg1["id"] != "o2" || leg1["from"] != "marketplace" || leg1["to"] != "seller-b" ||
		leg1["amount_cents"] != float64(5000) || leg1["currency"] != "EUR" {
		t.Errorf("leg1 = %v, want the full second leg", leg1)
	}
}

func TestHTTPGetClearingBatchSettledEntryIDs(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)

	code, body := getJSON(t, url+"/clearing-batches/cb-settled")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := clearingBatchRow(t, body)
	if row["id"] != "cb-settled" || row["status"] != ledger.ClearingSettled {
		t.Errorf("row = %v, want cb-settled/settled", row)
	}
	if row["settled_at"] != "2026-12-19T12:00:00Z" {
		t.Errorf("settled_at = %v, want the settle time", row["settled_at"])
	}
	entryIDs, ok := row["entry_ids"].([]any)
	if !ok || len(entryIDs) == 0 {
		t.Fatalf("entry_ids = %v, want journaled net entries", row["entry_ids"])
	}
	if entryIDs[0] != "clearing/cb-settled/1" {
		t.Errorf("entry_ids[0] = %v, want clearing/cb-settled/1", entryIDs[0])
	}
}

func TestHTTPGetClearingBatchCancelled(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)

	code, body := getJSON(t, url+"/clearing-batches/cb-cancelled")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := clearingBatchRow(t, body)
	if row["id"] != "cb-cancelled" || row["status"] != ledger.ClearingCancelled {
		t.Errorf("row = %v, want cb-cancelled/cancelled", row)
	}
	if _, present := row["entry_ids"]; present {
		t.Errorf("cancelled row entry_ids = %v, want absent (nothing journaled)", row["entry_ids"])
	}
	legs, ok := row["legs"].([]any)
	if !ok || len(legs) != 1 {
		t.Fatalf("legs = %v, want the 1 held leg", row["legs"])
	}
}

func TestHTTPGetClearingBatchUnknown(t *testing.T) {
	l, url := seedClearingBatchesServer(t)
	seedThreeClearingBatches(t, l)

	// Case is preserved, never normalized: CB-OPEN is unknown.
	for _, id := range []string{"no-such-batch", "CB-OPEN"} {
		code, body := getJSON(t, url+"/clearing-batches/"+id)
		if code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404 (body=%v)", id, code, body)
		}
		if body["error"] != ledger.ErrClearingBatchNotFound.Error() {
			t.Errorf("%s error = %v, want %q", id, body["error"],
				ledger.ErrClearingBatchNotFound.Error())
		}
	}
}

func TestHTTPGetClearingBatchBlankID(t *testing.T) {
	_, url := seedClearingBatchesServer(t)
	code, body := getJSON(t, url+"/clearing-batches/%20%20")
	if code != http.StatusBadRequest {
		t.Fatalf("blank status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "id is required" {
		t.Errorf("blank error = %v, want id is required", body["error"])
	}
}

func TestHTTPGetClearingBatchMethodNotAllowed(t *testing.T) {
	_, url := seedClearingBatchesServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/clearing-batches/cb-open", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /clearing-batches/cb-open: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}

// The single read is pure: repeat GETs are stable, the list is
// unchanged, no audit event lands, and the open batch stays open.
func TestHTTPGetClearingBatchPureRead(t *testing.T) {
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

	code, first := getJSON(t, url+"/clearing-batches/cb-open")
	if code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", code)
	}
	code, second := getJSON(t, url+"/clearing-batches/cb-open")
	if code != http.StatusOK {
		t.Fatalf("second status = %d, want 200", code)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("repeat GET differs: %v vs %v", first, second)
	}

	code, listBody := getJSON(t, url+"/clearing-batches")
	if code != http.StatusOK {
		t.Fatalf("list status = %d, want 200", code)
	}
	if rows := clearingBatchRows(t, listBody); len(rows) != 3 {
		t.Errorf("list rows = %v, want unchanged 3", rows)
	}

	time.Sleep(50 * time.Millisecond)
	if writtenAfter, _, _ := l.AuditStats(); writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	batch, ok := l.ClearingBatch("cb-open")
	if !ok || batch.Status != ledger.ClearingOpen {
		t.Errorf("open batch after reads = %+v ok=%v, want still open", batch, ok)
	}
}
