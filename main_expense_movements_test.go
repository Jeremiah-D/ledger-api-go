package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedExpenseMovementsServer builds a ledger with expense
// booking accounts configured and no claims; each test seeds
// its own.
func seedExpenseMovementsServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New(ledger.WithExpenseConfig(ledger.ExpenseConfig{
		ExpenseAccount:         "travel-expense",
		EmployeePayableAccount: "payable-employees",
	}))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func listedExpenseMovements(t *testing.T, url, expenseID string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/expense-movements?expense_id="+expenseID)
	if code != http.StatusOK {
		t.Fatalf("GET /expense-movements status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {expense_movements}", body)
	}
	raw, ok := body["expense_movements"].([]any)
	if !ok {
		t.Fatalf("expense_movements = %v, want a JSON array", body["expense_movements"])
	}
	movements := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		movements = append(movements, item.(map[string]any))
	}
	return movements
}

func TestHTTPListExpenseMovementsUnknownClaimEmpty(t *testing.T) {
	_, url := seedExpenseMovementsServer(t)
	resp, err := http.Get(url + "/expense-movements?expense_id=EXP-9999")
	if err != nil {
		t.Fatalf("GET /expense-movements: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"expense_movements":[]`) {
		t.Errorf("body = %s, want empty array, never null", raw)
	}
	if got := listedExpenseMovements(t, url, "EXP-9999"); len(got) != 0 {
		t.Errorf("movements = %v, want empty list", got)
	}
}

func TestHTTPListExpenseMovementsExpenseIDRequired(t *testing.T) {
	l, url := seedExpenseMovementsServer(t)
	if _, err := l.SubmitExpense("EXP-001", "alice", 42000, "USD", "travel"); err != nil {
		t.Fatalf("SubmitExpense: %v", err)
	}
	for _, suffix := range []string{"/expense-movements", "/expense-movements?expense_id=", "/expense-movements?expense_id=%20%20"} {
		code, body := getJSON(t, url+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", suffix, code, body)
		}
		if _, leaked := body["expense_movements"]; leaked {
			t.Errorf("GET %s leaked movements without expense_id: %v", suffix, body)
		}
	}
}

func TestHTTPListExpenseMovementsAppendOrderFiltered(t *testing.T) {
	l, url := seedExpenseMovementsServer(t)
	if _, err := l.SubmitExpense("EXP-001", "alice", 42000, "USD", "travel"); err != nil {
		t.Fatalf("SubmitExpense EXP-001: %v", err)
	}
	if _, err := l.SubmitExpense("EXP-002", "carol", 1000, "USD", "meals"); err != nil {
		t.Fatalf("SubmitExpense EXP-002: %v", err)
	}
	if _, err := l.ApproveExpense("EXP-001", "bob"); err != nil {
		t.Fatalf("ApproveExpense EXP-001: %v", err)
	}
	if _, err := l.RejectExpense("EXP-002", "bob"); err != nil {
		t.Fatalf("RejectExpense EXP-002: %v", err)
	}
	if _, err := l.ReimburseExpense("EXP-001"); err != nil {
		t.Fatalf("ReimburseExpense EXP-001: %v", err)
	}
	got := listedExpenseMovements(t, url, "EXP-001")
	type row struct {
		kind   string
		amount float64
		status string
		actor  string
	}
	want := []row{
		{"submit", 42000, "pending", "alice"},
		{"approve", 42000, "approved", "bob"},
		{"reimburse", 42000, "closed", "ledger"},
	}
	if len(got) != len(want) {
		t.Fatalf("movements = %v, want %d rows for EXP-001 only", got, len(want))
	}
	for i, w := range want {
		if got[i]["kind"] != w.kind || got[i]["expense_id"] != "EXP-001" ||
			got[i]["amount_cents"] != w.amount || got[i]["status"] != w.status ||
			got[i]["actor"] != w.actor {
			t.Errorf("row %d = %v, want kind=%s expense_id=EXP-001 amount=%v status=%s actor=%s",
				i, got[i], w.kind, w.amount, w.status, w.actor)
		}
		if at, ok := got[i]["at"].(string); !ok || at == "" {
			t.Errorf("row %d at = %v, want a timestamp string", i, got[i]["at"])
		}
		if _, leaked := got[i]["employee"]; leaked {
			t.Errorf("row %d leaks employee identity beyond actor: %v", i, got[i])
		}
	}
	// The other claim's rejection is visible under its own ID.
	other := listedExpenseMovements(t, url, "EXP-002")
	if len(other) != 2 || other[1]["kind"] != "reject" || other[1]["status"] != "rejected" {
		t.Errorf("EXP-002 movements = %v, want submit + reject/rejected", other)
	}
}

func TestHTTPListExpenseMovementsPureRead(t *testing.T) {
	l, url := seedExpenseMovementsServer(t)
	if _, err := l.SubmitExpense("EXP-001", "alice", 42000, "USD", "travel"); err != nil {
		t.Fatalf("SubmitExpense: %v", err)
	}
	if _, err := l.ApproveExpense("EXP-001", "bob"); err != nil {
		t.Fatalf("ApproveExpense: %v", err)
	}
	before := l.ExpenseMovements("EXP-001")
	claimBefore, _ := l.Expense("EXP-001")
	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if got := listedExpenseMovements(t, url, "EXP-001"); len(got) != len(before) {
			t.Fatalf("movements = %v, want %d rows", got, len(before))
		}
	}
	if after := l.ExpenseMovements("EXP-001"); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed movements: before=%v after=%v", before, after)
	}
	if got, _ := l.Expense("EXP-001"); got != claimBefore {
		t.Errorf("claim = %v, want %v (listing must decide/pay nothing)", got, claimBefore)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (listing must book nothing)", got, versionBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("Entries = %d, want %d", got, entriesBefore)
	}
	// The list route itself never submits or decides: POST is
	// refused and the movement log is unchanged.
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	resp, err := http.Post(srv.URL+"/expense-movements?expense_id=EXP-001", "application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /expense-movements: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /expense-movements status = %d, want 405", resp.StatusCode)
	}
	if after := l.ExpenseMovements("EXP-001"); !reflect.DeepEqual(before, after) {
		t.Errorf("POST changed movements: before=%v after=%v", before, after)
	}
}
