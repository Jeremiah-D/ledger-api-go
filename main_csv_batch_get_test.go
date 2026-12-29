package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedCSVBatchServer builds a ledger with an audit log and no
// staged batches; each test imports its own payment file.
func seedCSVBatchServer(t *testing.T) (*ledger.Ledger, string) {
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

const csvBatchHeader = "payer,payee,amount,currency,purpose,execution_date,payer_iban,payee_iban,payer_bic,payee_bic\n"

func importCSVBatch(t *testing.T, l *ledger.Ledger, rows ...string) *ledger.CSVImportReport {
	t.Helper()
	rep, err := l.ImportPaymentCSV([]byte(csvBatchHeader+strings.Join(rows, "\n")+"\n"), "operator")
	if err != nil {
		t.Fatalf("ImportPaymentCSV: %v", err)
	}
	return rep
}

// csvBatchRow unwraps the {"csv_batch": {...}} envelope.
func csvBatchRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope = %v, want exactly one key", body)
	}
	row, ok := body["csv_batch"].(map[string]any)
	if !ok {
		t.Fatalf("csv_batch = %v, want a JSON object", body["csv_batch"])
	}
	return row
}

func csvBatchRows(t *testing.T, row map[string]any) []map[string]any {
	t.Helper()
	raw, ok := row["rows"].([]any)
	if !ok {
		t.Fatalf("rows = %v, want a JSON array", row["rows"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func TestHTTPGetCSVBatchPendingExactFields(t *testing.T) {
	l, url := seedCSVBatchServer(t)
	rep := importCSVBatch(t, l,
		"payroll,alice,100.50,USD,October salary,2026-10-25,DE89370400440532013000,GB29NWBK60161331926819,DEUTDEFF,",
		"payroll,bob,200,USD,October salary,2026-10-25,,,,",
	)

	code, body := getJSON(t, url+"/csv-batches/"+rep.BatchID)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := csvBatchRow(t, body)
	if row["batch_id"] != rep.BatchID || row["file_sha256"] != rep.FileSHA256 ||
		row["status"] != ledger.CSVBatchStatusPendingReview {
		t.Errorf("row = %v, want batch %s pending_review", row, rep.BatchID)
	}
	if _, ok := row["bad_rows"]; ok {
		t.Errorf("row carries bad_rows = %v, want bad rows never spliced in", row["bad_rows"])
	}
	if _, ok := row["receipt"]; ok {
		t.Errorf("pending row carries receipt = %v, want none before approval", row["receipt"])
	}
	rows := csvBatchRows(t, row)
	if len(rows) != 2 {
		t.Fatalf("rows = %v, want 2 staged rows in file order", rows)
	}
	if rows[0]["row_number"] != float64(2) || rows[0]["payer"] != "payroll" ||
		rows[0]["payee"] != "alice" || rows[0]["amount_cents"] != float64(10050) ||
		rows[0]["currency"] != "USD" || rows[0]["purpose"] != "October salary" ||
		rows[0]["payer_iban"] != "DE89370400440532013000" ||
		rows[0]["payee_iban"] != "GB29NWBK60161331926819" ||
		rows[0]["payer_bic"] != "DEUTDEFF" {
		t.Errorf("row 0 = %v, want the alice row exact", rows[0])
	}
	if rows[1]["row_number"] != float64(3) || rows[1]["payee"] != "bob" ||
		rows[1]["amount_cents"] != float64(20000) {
		t.Errorf("row 1 = %v, want the bob row second", rows[1])
	}
}

func TestHTTPGetCSVBatchApprovedReceiptReadable(t *testing.T) {
	l, url := seedCSVBatchServer(t)
	rep := importCSVBatch(t, l,
		"payroll,alice,100.50,USD,October salary,2026-10-25,,,,",
		"payroll,bob,200,USD,October salary,2026-10-25,,,,",
	)
	if _, err := l.ApproveCSVBatch(rep.BatchID, "operator"); err != nil {
		t.Fatalf("ApproveCSVBatch: %v", err)
	}

	code, body := getJSON(t, url+"/csv-batches/"+rep.BatchID)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := csvBatchRow(t, body)
	if row["status"] != ledger.CSVBatchStatusApproved {
		t.Errorf("status = %v, want approved", row["status"])
	}
	approvedAt, ok := row["approved_at"].(string)
	if !ok || approvedAt == "" {
		t.Fatalf("approved_at = %v, want a timestamp", row["approved_at"])
	}
	if _, err := time.Parse(time.RFC3339Nano, approvedAt); err != nil {
		t.Errorf("approved_at %q does not parse: %v", approvedAt, err)
	}
	receipt, ok := row["receipt"].(map[string]any)
	if !ok {
		t.Fatalf("receipt = %v, want a JSON object", row["receipt"])
	}
	if receipt["batch_id"] != rep.BatchID {
		t.Errorf("receipt batch_id = %v, want %s", receipt["batch_id"], rep.BatchID)
	}
	if receipts, ok := receipt["receipts"].([]any); !ok || len(receipts) != 2 {
		t.Errorf("receipt receipts = %v, want 2 posted rows", receipt["receipts"])
	}
}

// A file with a bad row stages only the valid rows: the readback
// returns those alone, with no bad_rows spliced in (bad rows live
// in the repair queue).
func TestHTTPGetCSVBatchBadRowFileReturnsValidRowsOnly(t *testing.T) {
	l, url := seedCSVBatchServer(t)
	rep := importCSVBatch(t, l,
		"payroll,alice,100.50,USD,Salary,2026-10-25,,,,",
		"payroll,carol,50.00,USD,Salary,2026-10-25,DE89370400440532013001,,,",
	)
	if rep.ValidRows != 1 || len(rep.BadRows) != 1 {
		t.Fatalf("report = %+v, want 1 valid / 1 bad", rep)
	}

	code, body := getJSON(t, url+"/csv-batches/"+rep.BatchID)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := csvBatchRow(t, body)
	if _, ok := row["bad_rows"]; ok {
		t.Errorf("row carries bad_rows = %v, want none", row["bad_rows"])
	}
	rows := csvBatchRows(t, row)
	if len(rows) != 1 || rows[0]["payee"] != "alice" {
		t.Errorf("rows = %v, want only the valid alice row", rows)
	}
}

// Re-importing identical bytes is a duplicate of the same batch:
// the readback stays the one staged batch, unchanged.
func TestHTTPGetCSVBatchReimportReadbackConsistent(t *testing.T) {
	l, url := seedCSVBatchServer(t)
	data := csvBatchHeader + "payroll,alice,100.00,USD,Salary,2026-10-25,,,,\n"
	first, err := l.ImportPaymentCSV([]byte(data), "operator")
	if err != nil {
		t.Fatalf("first import: %v", err)
	}
	second, err := l.ImportPaymentCSV([]byte(data), "operator")
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if !second.Duplicate || second.BatchID != first.BatchID {
		t.Fatalf("second import = %+v, want duplicate of %s", second, first.BatchID)
	}

	code, body := getJSON(t, url+"/csv-batches/"+first.BatchID)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := csvBatchRow(t, body)
	if row["batch_id"] != first.BatchID || row["status"] != ledger.CSVBatchStatusPendingReview {
		t.Errorf("row = %v, want the original pending batch", row)
	}
	if rows := csvBatchRows(t, row); len(rows) != 1 || rows[0]["amount_cents"] != float64(10000) {
		t.Errorf("rows = %v, want the single staged row, not doubled", rows)
	}
}

func TestHTTPGetCSVBatchUnknown404(t *testing.T) {
	l, url := seedCSVBatchServer(t)
	rep := importCSVBatch(t, l, "payroll,alice,100.00,USD,Salary,2026-10-25,,,,")

	for _, id := range []string{"csvimport-nonexistent", strings.ToUpper(rep.BatchID)} {
		code, body := getJSON(t, url+"/csv-batches/"+id)
		if code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404 (body=%v)", id, code, body)
		}
		if body["error"] != ledger.ErrCSVBatchNotFound.Error() {
			t.Errorf("%s error = %v, want %q", id, body["error"], ledger.ErrCSVBatchNotFound)
		}
	}
}

func TestHTTPGetCSVBatchBlankID400(t *testing.T) {
	_, url := seedCSVBatchServer(t)

	code, body := getJSON(t, url+"/csv-batches/%20")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "batch_id is required" {
		t.Errorf("error = %v, want %q", body["error"], "batch_id is required")
	}
}

// The single read is pure: no audit event lands, the ledger
// version does not move, and the batch stays pending_review.
func TestHTTPGetCSVBatchReadOnly(t *testing.T) {
	l, url := seedCSVBatchServer(t)
	rep := importCSVBatch(t, l, "payroll,alice,100.00,USD,Salary,2026-10-25,,,,")

	deadline := time.Now().Add(5 * time.Second)
	for {
		written, _, _ := l.AuditStats()
		time.Sleep(50 * time.Millisecond)
		again, _, _ := l.AuditStats()
		if written == again {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit written = %d, want seed events flushed", again)
		}
	}
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()

	for i := 0; i < 2; i++ {
		code, _ := getJSON(t, url+"/csv-batches/"+rep.BatchID)
		if code != http.StatusOK {
			t.Fatalf("read %d status = %d, want 200", i, code)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if writtenAfter, _, _ := l.AuditStats(); writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, got)
	}
	batch, ok := l.GetCSVBatch(rep.BatchID)
	if !ok || batch.Status != ledger.CSVBatchStatusPendingReview || batch.Receipt != nil {
		t.Errorf("batch after reads = %+v ok=%v, want still pending_review unapproved", batch, ok)
	}
}

func TestHTTPGetCSVBatchMethodNotAllowed(t *testing.T) {
	l, url := seedCSVBatchServer(t)
	rep := importCSVBatch(t, l, "payroll,alice,100.00,USD,Salary,2026-10-25,,,,")
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/csv-batches/"+rep.BatchID, nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s csv batch readback: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}
