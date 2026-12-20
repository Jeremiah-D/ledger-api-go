package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedInstallmentPlansServer builds a ledger with an audit log
// and no plans; each test seeds its own.
func seedInstallmentPlansServer(t *testing.T) (*ledger.Ledger, string) {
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

func installmentPlanRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["installment_plans"].([]any)
	if !ok {
		t.Fatalf("installment_plans = %v, want a JSON array", body["installment_plans"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func mustOpenPlanHTTP(t *testing.T, l *ledger.Ledger, in ledger.OpenInstallmentPlanInput) {
	t.Helper()
	if _, err := l.OpenInstallmentPlan(in); err != nil {
		t.Fatalf("OpenInstallmentPlan %s: %v", in.ID, err)
	}
}

// seedFiveInstallmentPlans opens, out of ID order, one plan per
// lifecycle state:
//
//	ip-active    monthly USD active
//	ip-cancelled daily   EUR cancelled
//	ip-completed weekly  USD completed (2/2 periods posted)
//	ip-overdue   monthly EUR overdue   (frozen payer, 0 posted)
//	ip-settled   daily   USD settled_early
func seedFiveInstallmentPlans(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	// The two plans that need a sweep open first with early due
	// dates; everything opened later is due in 2027 so the sweep
	// cannot touch it.
	mustOpenPlanHTTP(t, l, ledger.OpenInstallmentPlanInput{
		ID: "ip-completed", Payer: "buyer-completed", Payee: "merchant",
		PrincipalCents: 1000, NumPeriods: 2, Rule: ledger.InstallmentWeekly,
		FirstDueAt: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), Currency: "USD",
	})
	mustOpenPlanHTTP(t, l, ledger.OpenInstallmentPlanInput{
		ID: "ip-overdue", Payer: "buyer-overdue", Payee: "merchant",
		PrincipalCents: 3000, NumPeriods: 3, Rule: ledger.InstallmentMonthly,
		FirstDueAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Currency: "EUR",
	})
	l.Freeze("buyer-overdue")
	if _, err := l.InstallmentsDue(time.Date(2026, 1, 13, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("sweep with a frozen payer: want error, got nil")
	}
	l.Unfreeze("buyer-overdue")

	mustOpenPlanHTTP(t, l, ledger.OpenInstallmentPlanInput{
		ID: "ip-active", Payer: "buyer-active", Payee: "merchant",
		PrincipalCents: 12000, NumPeriods: 12, Rule: ledger.InstallmentMonthly,
		FirstDueAt: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), Currency: "USD",
	})
	mustOpenPlanHTTP(t, l, ledger.OpenInstallmentPlanInput{
		ID: "ip-cancelled", Payer: "buyer-cancelled", Payee: "merchant",
		PrincipalCents: 700, NumPeriods: 7, Rule: ledger.InstallmentDaily,
		FirstDueAt: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), Currency: "EUR",
	})
	if _, err := l.CancelInstallmentPlan("ip-cancelled", "ops"); err != nil {
		t.Fatalf("CancelInstallmentPlan: %v", err)
	}
	mustOpenPlanHTTP(t, l, ledger.OpenInstallmentPlanInput{
		ID: "ip-settled", Payer: "buyer-settled", Payee: "merchant",
		PrincipalCents: 900, NumPeriods: 3, Rule: ledger.InstallmentDaily,
		FirstDueAt: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), Currency: "USD",
	})
	if _, err := l.SettleInstallmentEarly("ip-settled", time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("SettleInstallmentEarly: %v", err)
	}
}

func TestHTTPListInstallmentPlansEmpty(t *testing.T) {
	_, url := seedInstallmentPlansServer(t)
	code, body := getJSON(t, url+"/installment-plans")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := installmentPlanRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListInstallmentPlansRowShapeAndOrder(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)

	code, body := getJSON(t, url+"/installment-plans")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := installmentPlanRows(t, body)
	if len(rows) != 5 {
		t.Fatalf("rows = %v, want 5", rows)
	}
	wantIDs := []string{"ip-active", "ip-cancelled", "ip-completed", "ip-overdue", "ip-settled"}
	wantStatus := []string{
		ledger.InstallmentActive, ledger.InstallmentCancelled,
		ledger.InstallmentCompleted, ledger.InstallmentOverdue,
		ledger.InstallmentSettledEarly,
	}
	for i := range wantIDs {
		if rows[i]["id"] != wantIDs[i] || rows[i]["status"] != wantStatus[i] {
			t.Errorf("row %d = %v, want %s/%s", i, rows[i], wantIDs[i], wantStatus[i])
		}
	}
	// The completed row carries its full terms and progress.
	done := rows[2]
	if done["payer"] != "buyer-completed" || done["payee"] != "merchant" ||
		done["principal_cents"] != float64(1000) || done["num_periods"] != float64(2) ||
		done["rule"] != ledger.InstallmentWeekly || done["currency"] != "USD" ||
		done["posted_periods"] != float64(2) ||
		done["first_due_at"] != "2026-01-05T00:00:00Z" {
		t.Errorf("completed row = %v, want full terms with posted_periods=2", done)
	}
	if _, present := done["created_at"]; !present {
		t.Errorf("completed row = %v, want created_at present", done)
	}
	// The overdue row shows zero progress.
	if rows[3]["posted_periods"] != float64(0) || rows[3]["rule"] != ledger.InstallmentMonthly {
		t.Errorf("overdue row = %v, want monthly with posted_periods=0", rows[3])
	}
}

func TestHTTPListInstallmentPlansStatusFilter(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)
	for status, id := range map[string]string{
		ledger.InstallmentActive:       "ip-active",
		ledger.InstallmentOverdue:      "ip-overdue",
		ledger.InstallmentSettledEarly: "ip-settled",
		ledger.InstallmentCompleted:    "ip-completed",
		ledger.InstallmentCancelled:    "ip-cancelled",
	} {
		code, body := getJSON(t, url+"/installment-plans?status="+status)
		if code != http.StatusOK {
			t.Fatalf("status=%s: code = %d, want 200", status, code)
		}
		rows := installmentPlanRows(t, body)
		if len(rows) != 1 || rows[0]["id"] != id {
			t.Errorf("status=%s rows = %v, want only %s", status, rows, id)
		}
	}
}

func TestHTTPListInstallmentPlansRuleFilter(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)
	want := map[string][]string{
		ledger.InstallmentMonthly: {"ip-active", "ip-overdue"},
		ledger.InstallmentWeekly:  {"ip-completed"},
		ledger.InstallmentDaily:   {"ip-cancelled", "ip-settled"},
	}
	for rule, ids := range want {
		code, body := getJSON(t, url+"/installment-plans?rule="+rule)
		if code != http.StatusOK {
			t.Fatalf("rule=%s: code = %d, want 200", rule, code)
		}
		rows := installmentPlanRows(t, body)
		if len(rows) != len(ids) {
			t.Fatalf("rule=%s rows = %v, want %v", rule, rows, ids)
		}
		for i, id := range ids {
			if rows[i]["id"] != id {
				t.Errorf("rule=%s row %d = %v, want %s", rule, i, rows[i], id)
			}
		}
	}
}

func TestHTTPListInstallmentPlansInvalidStatus(t *testing.T) {
	_, url := seedInstallmentPlansServer(t)
	code, body := getJSON(t, url+"/installment-plans?status=pending")
	if code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "invalid status: want active, overdue, settled_early, completed, or cancelled" {
		t.Errorf("error = %v, want the legal values listed", body["error"])
	}
}

func TestHTTPListInstallmentPlansInvalidRule(t *testing.T) {
	_, url := seedInstallmentPlansServer(t)
	code, body := getJSON(t, url+"/installment-plans?rule=yearly")
	if code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "invalid rule: want monthly, weekly, or daily" {
		t.Errorf("error = %v, want the legal values listed", body["error"])
	}
}

func TestHTTPListInstallmentPlansCurrencyFilter(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)

	code, body := getJSON(t, url+"/installment-plans?currency=USD")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	rows := installmentPlanRows(t, body)
	wantUSD := []string{"ip-active", "ip-completed", "ip-settled"}
	if len(rows) != len(wantUSD) {
		t.Fatalf("USD rows = %v, want %v", rows, wantUSD)
	}
	for i, id := range wantUSD {
		if rows[i]["id"] != id {
			t.Errorf("USD row %d = %v, want %s", i, rows[i], id)
		}
	}
	code, body = getJSON(t, url+"/installment-plans?currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("EUR code = %d, want 200", code)
	}
	if rows := installmentPlanRows(t, body); len(rows) != 2 {
		t.Errorf("EUR rows = %v, want 2", rows)
	}
}

func TestHTTPListInstallmentPlansUnknownCurrencyEmpty(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)
	code, body := getJSON(t, url+"/installment-plans?currency=JPY")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200, not 404", code)
	}
	if rows := installmentPlanRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty", rows)
	}
}

func TestHTTPListInstallmentPlansFiltersIntersect(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)

	code, body := getJSON(t, url+"/installment-plans?status=overdue&rule=monthly&currency=EUR")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	rows := installmentPlanRows(t, body)
	if len(rows) != 1 || rows[0]["id"] != "ip-overdue" {
		t.Errorf("rows = %v, want only ip-overdue", rows)
	}
	// The overdue plan is EUR, so the USD intersection is empty.
	code, body = getJSON(t, url+"/installment-plans?status=overdue&rule=monthly&currency=USD")
	if code != http.StatusOK {
		t.Fatalf("intersect code = %d, want 200", code)
	}
	if rows := installmentPlanRows(t, body); len(rows) != 0 {
		t.Errorf("intersect rows = %v, want empty", rows)
	}
}

func TestHTTPListInstallmentPlansBlankParamsDoNotFilter(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)
	code, body := getJSON(t, url+"/installment-plans?status=%20&rule=%20&currency=%20")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	if rows := installmentPlanRows(t, body); len(rows) != 5 {
		t.Errorf("rows = %v, want all 5", rows)
	}
}

// The inventory read is pure: no audit event lands, and a plan
// whose periods are already due is not swept by reading it.
func TestHTTPListInstallmentPlansReadOnlyNoSweep(t *testing.T) {
	l, url := seedInstallmentPlansServer(t)
	seedFiveInstallmentPlans(t, l)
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

	code, _ := getJSON(t, url+"/installment-plans?status=active")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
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
		t.Errorf("due plan after read = %+v ok=%v, want still active with 0 posted", plan, ok)
	}
}

func TestHTTPListInstallmentPlansMethodNotAllowed(t *testing.T) {
	_, url := seedInstallmentPlansServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/installment-plans", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /installment-plans: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}
