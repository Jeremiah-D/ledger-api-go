package main

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func expenseRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {expense}", body)
	}
	row, ok := body["expense"].(map[string]any)
	if !ok {
		t.Fatalf("expense = %v, want a JSON object", body["expense"])
	}
	return row
}

func getExpenseRow(t *testing.T, url, id string) map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/expenses/"+id)
	if code != http.StatusOK {
		t.Fatalf("GET /expenses/%s status = %d, want 200 (body=%v)", id, code, body)
	}
	return expenseRow(t, body)
}

func TestHTTPGetExpensePendingFields(t *testing.T) {
	l, url := seedExpenseMovementsServer(t)
	if _, err := l.SubmitExpense("EXP-001", "alice", 42000, "USD", "travel"); err != nil {
		t.Fatalf("SubmitExpense: %v", err)
	}
	row := getExpenseRow(t, url, "EXP-001")
	if row["id"] != "EXP-001" || row["employee"] != "alice" ||
		row["amount_cents"] != float64(42000) || row["currency"] != "USD" ||
		row["category"] != "travel" || row["status"] != ledger.ExpensePending {
		t.Errorf("row = %v, want pending EXP-001 alice 42000 USD travel", row)
	}
	if at, ok := row["submitted_at"].(string); !ok || at == "" || strings.HasPrefix(at, "0001-") {
		t.Errorf("submitted_at = %v, want a real timestamp", row["submitted_at"])
	}
	if _, ok := row["approver"]; ok {
		t.Errorf("row = %v, want no approver before a decision", row)
	}
	if _, ok := row["entry_id"]; ok {
		t.Errorf("row = %v, want no entry_id before reimbursement", row)
	}
}

func TestHTTPGetExpenseApprovedApproverDecidedAt(t *testing.T) {
	l, url := seedExpenseMovementsServer(t)
	if _, err := l.SubmitExpense("EXP-001", "alice", 42000, "USD", "travel"); err != nil {
		t.Fatalf("SubmitExpense: %v", err)
	}
	if _, err := l.ApproveExpense("EXP-001", "bob"); err != nil {
		t.Fatalf("ApproveExpense: %v", err)
	}
	row := getExpenseRow(t, url, "EXP-001")
	if row["status"] != ledger.ExpenseApproved || row["approver"] != "bob" {
		t.Errorf("row = %v, want approved by bob", row)
	}
	if at, ok := row["decided_at"].(string); !ok || at == "" || strings.HasPrefix(at, "0001-") {
		t.Errorf("decided_at = %v, want a real timestamp", row["decided_at"])
	}
}

func TestHTTPGetExpenseClosedEntryIDReimbursedAt(t *testing.T) {
	l, url := seedExpenseMovementsServer(t)
	if _, err := l.SubmitExpense("EXP-001", "alice", 42000, "USD", "travel"); err != nil {
		t.Fatalf("SubmitExpense: %v", err)
	}
	if _, err := l.ApproveExpense("EXP-001", "bob"); err != nil {
		t.Fatalf("ApproveExpense: %v", err)
	}
	entry, err := l.ReimburseExpense("EXP-001")
	if err != nil {
		t.Fatalf("ReimburseExpense: %v", err)
	}
	row := getExpenseRow(t, url, "EXP-001")
	if row["status"] != ledger.ExpenseClosed {
		t.Errorf("row = %v, want closed after reimbursement", row)
	}
	claim, _ := l.Expense("EXP-001")
	if row["entry_id"] != claim.EntryID || claim.EntryID == "" {
		t.Errorf("entry_id = %v, want the claim's %q", row["entry_id"], claim.EntryID)
	}
	if entry.ID != "" && row["entry_id"] != entry.ID {
		t.Errorf("entry_id = %v, want reimbursement entry %q", row["entry_id"], entry.ID)
	}
	if at, ok := row["reimbursed_at"].(string); !ok || at == "" || strings.HasPrefix(at, "0001-") {
		t.Errorf("reimbursed_at = %v, want a real timestamp", row["reimbursed_at"])
	}
}

func TestHTTPGetExpenseRejected(t *testing.T) {
	l, url := seedExpenseMovementsServer(t)
	if _, err := l.SubmitExpense("EXP-002", "carol", 1000, "EUR", "meals"); err != nil {
		t.Fatalf("SubmitExpense: %v", err)
	}
	if _, err := l.RejectExpense("EXP-002", "bob"); err != nil {
		t.Fatalf("RejectExpense: %v", err)
	}
	row := getExpenseRow(t, url, "EXP-002")
	if row["status"] != ledger.ExpenseRejected || row["approver"] != "bob" ||
		row["amount_cents"] != float64(1000) || row["currency"] != "EUR" ||
		row["category"] != "meals" {
		t.Errorf("row = %v, want rejected EXP-002 bob 1000 EUR meals", row)
	}
}

func TestHTTPGetExpenseUnknown404VsMovementsEmpty(t *testing.T) {
	_, url := seedExpenseMovementsServer(t)
	code, body := getJSON(t, url+"/expenses/EXP-9999")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrExpenseNotFound.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrExpenseNotFound.Error())
	}
	// The movement list keeps its empty-list contract for the
	// same unknown number; only the single read 404s.
	if got := listedExpenseMovements(t, url, "EXP-9999"); len(got) != 0 {
		t.Errorf("movements = %v, want empty list for unknown claim", got)
	}
}

func TestHTTPGetExpenseBlankID400(t *testing.T) {
	l, url := seedExpenseMovementsServer(t)
	if _, err := l.SubmitExpense("EXP-001", "alice", 42000, "USD", "travel"); err != nil {
		t.Fatalf("SubmitExpense: %v", err)
	}
	code, body := getJSON(t, url+"/expenses/%20%20")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "id is required" {
		t.Errorf("error = %v, want %q", body["error"], "id is required")
	}
	// Case is never normalized: a differently-cased number is
	// a different (unknown) claim.
	code, _ = getJSON(t, url+"/expenses/exp-001")
	if code != http.StatusNotFound {
		t.Errorf("lowercase id status = %d, want 404 (exact match)", code)
	}
}

func TestHTTPGetExpenseNonGET405(t *testing.T) {
	l, url := seedExpenseMovementsServer(t)
	if _, err := l.SubmitExpense("EXP-001", "alice", 42000, "USD", "travel"); err != nil {
		t.Fatalf("SubmitExpense: %v", err)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequest(method, url+"/expenses/EXP-001", strings.NewReader(""))
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /expenses/EXP-001: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
	if claim, _ := l.Expense("EXP-001"); claim.Status != ledger.ExpensePending {
		t.Errorf("claim = %v, want still pending after refused writes", claim)
	}
}

func TestHTTPGetExpensePureRead(t *testing.T) {
	l, url := seedExpenseMovementsServer(t)
	if _, err := l.SubmitExpense("EXP-001", "alice", 42000, "USD", "travel"); err != nil {
		t.Fatalf("SubmitExpense: %v", err)
	}
	if _, err := l.ApproveExpense("EXP-001", "bob"); err != nil {
		t.Fatalf("ApproveExpense: %v", err)
	}
	movementsBefore := l.ExpenseMovements("EXP-001")
	claimBefore, _ := l.Expense("EXP-001")
	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	var first map[string]any
	for i := 0; i < 3; i++ {
		row := getExpenseRow(t, url, "EXP-001")
		if first == nil {
			first = row
		} else if !reflect.DeepEqual(first, row) {
			t.Errorf("read %d = %v, want stable %v", i, row, first)
		}
	}
	if after := l.ExpenseMovements("EXP-001"); !reflect.DeepEqual(movementsBefore, after) {
		t.Errorf("readback changed movements: before=%v after=%v", movementsBefore, after)
	}
	if got, _ := l.Expense("EXP-001"); got != claimBefore {
		t.Errorf("claim = %v, want %v (readback must decide/pay nothing)", got, claimBefore)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (readback must book nothing)", got, versionBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("Entries = %d, want %d", got, entriesBefore)
	}
}
