package main

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedPositivePayExceptionsServer builds a ledger with an audit log
// and an empty exception queue; each test presents its own checks.
func seedPositivePayExceptionsServer(t *testing.T) (*ledger.Ledger, string) {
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

func presentCheckForExceptions(t *testing.T, l *ledger.Ledger, p ledger.PresentedCheck) {
	t.Helper()
	res, err := l.PresentCheck(p)
	if err != nil {
		t.Fatalf("PresentCheck %s/%s: %v", p.Account, p.Number, err)
	}
	if res.Disposition != ledger.PositivePayDispositionException {
		t.Fatalf("PresentCheck %s/%s disposition = %q, want exception", p.Account, p.Number, res.Disposition)
	}
}

func positivePayExceptionRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["exceptions"].([]any)
	if !ok {
		t.Fatalf("exceptions = %v, want a JSON array", body["exceptions"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

// seedThreePositivePayExceptions queues one pending (unregistered),
// one paid (amount mismatch, adjudicated pay), and one returned
// (payee mismatch, adjudicated return) exception across two
// accounts, presented out of sort order.
func seedThreePositivePayExceptions(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	for _, c := range []ledger.IssuedCheck{
		{Account: "ops-checking", Number: "1002", AmountMinor: 50000, Currency: "USD", Payee: "Acme Supplies", IssueDate: "2026-12-01"},
		{Account: "ops-checking", Number: "1003", AmountMinor: 75000, Currency: "USD", Payee: "Beta Parts", IssueDate: "2026-12-02"},
	} {
		if err := l.RegisterIssuedCheck(c); err != nil {
			t.Fatalf("RegisterIssuedCheck %s: %v", c.Number, err)
		}
	}
	// Pending: no register entry at all.
	presentCheckForExceptions(t, l, ledger.PresentedCheck{
		Account: "payroll", Number: "2001", AmountMinor: 12345, Currency: "USD", Payee: "Ghost Vendor",
	})
	// Paid: amount mismatch, then adjudicated pay.
	presentCheckForExceptions(t, l, ledger.PresentedCheck{
		Account: "ops-checking", Number: "1002", AmountMinor: 50001, Currency: "USD", Payee: "Acme Supplies",
	})
	if err := l.DecidePositivePayException("ops-checking", "1002", ledger.PositivePayDecisionPay); err != nil {
		t.Fatalf("Decide pay: %v", err)
	}
	// Returned: payee mismatch, then adjudicated return.
	presentCheckForExceptions(t, l, ledger.PresentedCheck{
		Account: "ops-checking", Number: "1003", AmountMinor: 75000, Currency: "USD", Payee: "Beta Partz",
	})
	if err := l.DecidePositivePayException("ops-checking", "1003", ledger.PositivePayDecisionReturn); err != nil {
		t.Fatalf("Decide return: %v", err)
	}
}

func TestHTTPListPositivePayExceptionsEmpty(t *testing.T) {
	_, url := seedPositivePayExceptionsServer(t)
	code, body := getJSON(t, url+"/positive-pay/exceptions")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := positivePayExceptionRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListPositivePayExceptionsRowShapeAndReasons(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)

	code, body := getJSON(t, url+"/positive-pay/exceptions")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := positivePayExceptionRows(t, body)
	if len(rows) != 3 {
		t.Fatalf("rows = %v, want 3", rows)
	}
	want := []struct{ account, number, reason, status string }{
		{"ops-checking", "1002", ledger.PositivePayReasonAmountMismatch, ledger.PositivePayExceptionPaid},
		{"ops-checking", "1003", ledger.PositivePayReasonPayeeMismatch, ledger.PositivePayExceptionReturned},
		{"payroll", "2001", ledger.PositivePayReasonUnregistered, ledger.PositivePayExceptionPending},
	}
	for i, w := range want {
		row := rows[i]
		if row["account"] != w.account || row["number"] != w.number || row["reason"] != w.reason || row["status"] != w.status {
			t.Errorf("row %d = %v, want %s/%s %s %s", i, row, w.account, w.number, w.reason, w.status)
		}
	}
	presented, ok := rows[0]["presented"].(map[string]any)
	if !ok {
		t.Fatalf("presented = %v, want object", rows[0]["presented"])
	}
	if presented["account"] != "ops-checking" || presented["number"] != "1002" ||
		presented["amount_minor"] != float64(50001) || presented["currency"] != "USD" ||
		presented["payee"] != "Acme Supplies" {
		t.Errorf("presented = %v, want the full presented check", presented)
	}
}

func TestHTTPListPositivePayExceptionsStatusFilter(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)
	for status, number := range map[string]string{
		ledger.PositivePayExceptionPending:  "2001",
		ledger.PositivePayExceptionPaid:     "1002",
		ledger.PositivePayExceptionReturned: "1003",
	} {
		code, body := getJSON(t, url+"/positive-pay/exceptions?status="+status)
		if code != http.StatusOK {
			t.Fatalf("status=%s: code = %d, want 200", status, code)
		}
		rows := positivePayExceptionRows(t, body)
		if len(rows) != 1 || rows[0]["number"] != number || rows[0]["status"] != status {
			t.Errorf("status=%s rows = %v, want only %s", status, rows, number)
		}
	}
}

func TestHTTPListPositivePayExceptionsAccountFilterIntersects(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)

	code, body := getJSON(t, url+"/positive-pay/exceptions?account=ops-checking")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	if rows := positivePayExceptionRows(t, body); len(rows) != 2 {
		t.Errorf("account rows = %v, want 2", rows)
	}
	// Intersection: ops-checking has no pending exception.
	code, body = getJSON(t, url+"/positive-pay/exceptions?account=ops-checking&status=pending")
	if code != http.StatusOK {
		t.Fatalf("intersect code = %d, want 200", code)
	}
	if rows := positivePayExceptionRows(t, body); len(rows) != 0 {
		t.Errorf("intersect rows = %v, want empty", rows)
	}
	// Unknown account is an empty list, not a 404.
	code, body = getJSON(t, url+"/positive-pay/exceptions?account=no-such-account")
	if code != http.StatusOK {
		t.Fatalf("unknown account code = %d, want 200", code)
	}
	if rows := positivePayExceptionRows(t, body); len(rows) != 0 {
		t.Errorf("unknown account rows = %v, want empty", rows)
	}
}

func TestHTTPListPositivePayExceptionsInvalidStatus(t *testing.T) {
	_, url := seedPositivePayExceptionsServer(t)
	code, body := getJSON(t, url+"/positive-pay/exceptions?status=cleared")
	if code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "invalid status: want pending, paid, or returned" {
		t.Errorf("error = %v, want the legal values listed", body["error"])
	}
}

func TestHTTPListPositivePayExceptionsSortedByAccountThenNumber(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	for _, p := range []ledger.PresentedCheck{
		{Account: "zeta", Number: "9", AmountMinor: 100, Currency: "USD", Payee: "A"},
		{Account: "alpha", Number: "20", AmountMinor: 100, Currency: "USD", Payee: "B"},
		{Account: "alpha", Number: "10", AmountMinor: 100, Currency: "USD", Payee: "C"},
	} {
		presentCheckForExceptions(t, l, p)
	}
	code, body := getJSON(t, url+"/positive-pay/exceptions")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	rows := positivePayExceptionRows(t, body)
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		got = append(got, row["account"].(string)+"/"+row["number"].(string))
	}
	want := []string{"alpha/10", "alpha/20", "zeta/9"}
	if len(got) != len(want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("order = %v, want %v", got, want)
			break
		}
	}
}

// The queue read is pure: no audit event lands and no exception
// changes state (a pending row is still adjudicable afterwards).
func TestHTTPListPositivePayExceptionsReadOnly(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)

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

	code, _ := getJSON(t, url+"/positive-pay/exceptions?status=pending")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	time.Sleep(50 * time.Millisecond)
	if writtenAfter, _, _ := l.AuditStats(); writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	exc, ok := l.GetPositivePayException("payroll", "2001")
	if !ok || exc.Status != ledger.PositivePayExceptionPending {
		t.Errorf("pending exception after read = %+v ok=%v, want still pending", exc, ok)
	}
}

func TestHTTPListPositivePayExceptionsMethodNotAllowed(t *testing.T) {
	_, url := seedPositivePayExceptionsServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/positive-pay/exceptions", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /positive-pay/exceptions: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}

// The envelope, each row, and the presented check carry exactly the
// documented keys — no register or stop-list internals.
func TestHTTPListPositivePayExceptionsExactKeys(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)

	code, body := getJSON(t, url+"/positive-pay/exceptions")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	keys := func(m map[string]any) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	if got := keys(body); len(got) != 1 || got[0] != "exceptions" {
		t.Errorf("envelope keys = %v, want [exceptions]", got)
	}
	rows := positivePayExceptionRows(t, body)
	if got, want := keys(rows[0]), []string{"account", "number", "presented", "reason", "status"}; len(got) != len(want) {
		t.Errorf("row keys = %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("row keys = %v, want %v", got, want)
				break
			}
		}
	}
	presented := rows[0]["presented"].(map[string]any)
	want := []string{"account", "amount_minor", "currency", "number", "payee"}
	got := keys(presented)
	if len(got) != len(want) {
		t.Errorf("presented keys = %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("presented keys = %v, want %v", got, want)
				break
			}
		}
	}
}
