package main

import (
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func installmentPlanRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {installment_plan}", body)
	}
	row, ok := body["installment_plan"].(map[string]any)
	if !ok {
		t.Fatalf("installment_plan = %v, want a JSON object", body["installment_plan"])
	}
	return row
}

func TestHTTPGetInstallmentPlanActiveFields(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)

	code, body := getJSON(t, url+"/installment-plans/ip-active")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := installmentPlanRow(t, body)
	if row["id"] != "ip-active" || row["payer"] != "buyer-active" ||
		row["payee"] != "merchant" || row["principal_cents"] != float64(12000) ||
		row["num_periods"] != float64(12) || row["rule"] != ledger.InstallmentMonthly ||
		row["currency"] != "USD" || row["status"] != ledger.InstallmentActive ||
		row["posted_periods"] != float64(0) ||
		row["first_due_at"] != "2027-02-01T00:00:00Z" {
		t.Errorf("row = %v, want the full active plan terms", row)
	}
	if _, present := row["created_at"]; !present {
		t.Errorf("row = %v, want created_at present", row)
	}
}

func TestHTTPGetInstallmentPlanOverdue(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)

	code, body := getJSON(t, url+"/installment-plans/ip-overdue")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := installmentPlanRow(t, body)
	if row["status"] != ledger.InstallmentOverdue ||
		row["posted_periods"] != float64(0) || row["currency"] != "EUR" ||
		row["principal_cents"] != float64(3000) || row["num_periods"] != float64(3) {
		t.Errorf("row = %v, want overdue EUR plan with 0 posted", row)
	}
}

func TestHTTPGetInstallmentPlanTerminalStates(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)

	for id, want := range map[string]struct {
		status string
		posted float64
	}{
		"ip-completed": {ledger.InstallmentCompleted, 2},
		"ip-cancelled": {ledger.InstallmentCancelled, 0},
		"ip-settled":   {ledger.InstallmentSettledEarly, 3},
	} {
		code, body := getJSON(t, url+"/installment-plans/"+id)
		if code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200 (body=%v)", id, code, body)
		}
		row := installmentPlanRow(t, body)
		if row["id"] != id || row["status"] != want.status ||
			row["posted_periods"] != want.posted {
			t.Errorf("%s row = %v, want status %s posted %v", id, row, want.status, want.posted)
		}
	}
}

func TestHTTPGetInstallmentPlanUnknown(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)

	code, body := getJSON(t, url+"/installment-plans/ip-nope")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrInstallmentNotFound.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrInstallmentNotFound.Error())
	}
	// Case is preserved, never normalized.
	code, _ = getJSON(t, url+"/installment-plans/IP-ACTIVE")
	if code != http.StatusNotFound {
		t.Errorf("upper-case id status = %d, want 404", code)
	}
}

func TestHTTPGetInstallmentPlanBlankID(t *testing.T) {
	_, url := seedInstallmentPlansServer(t)
	code, body := getJSON(t, url+"/installment-plans/%20%20")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "id is required" {
		t.Errorf("error = %v, want id is required", body["error"])
	}
}

func TestHTTPGetInstallmentPlanMethodNotAllowed(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/installment-plans/ip-active", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /installment-plans/ip-active: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}

// The single read is pure: a due-but-unswept plan still reads
// active with posted_periods unchanged, repeated reads are
// identical, and no audit event or journal entry lands.
func TestHTTPGetInstallmentPlanReadOnlyNoSweep(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	mustOpenPlanHTTP(t, l, ledger.OpenInstallmentPlanInput{
		ID: "ip-due", Payer: "buyer-due", Payee: "merchant",
		PrincipalCents: 500, NumPeriods: 1, Rule: ledger.InstallmentDaily,
		FirstDueAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Currency: "USD",
	})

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

	code, first := getJSON(t, url+"/installment-plans/ip-due")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, first)
	}
	row := installmentPlanRow(t, first)
	if row["status"] != ledger.InstallmentActive || row["posted_periods"] != float64(0) {
		t.Errorf("due plan row = %v, want still active with 0 posted (no sweep)", row)
	}
	code, second := getJSON(t, url+"/installment-plans/ip-due")
	if code != http.StatusOK {
		t.Fatalf("second status = %d, want 200", code)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("repeated reads differ: %v vs %v", first, second)
	}
	time.Sleep(50 * time.Millisecond)
	if writtenAfter, _, _ := l.AuditStats(); writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d -> %d, want unchanged (no sweep)", entriesBefore, got)
	}
	plan, ok := l.InstallmentPlan("ip-due")
	if !ok || plan.Status != ledger.InstallmentActive || plan.PostedPeriods != 0 {
		t.Errorf("due plan after reads = %+v ok=%v, want still active with 0 posted", plan, ok)
	}
}
