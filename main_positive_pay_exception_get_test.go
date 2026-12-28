package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// positivePayExceptionRow unwraps the {"exception": {...}} envelope.
func positivePayExceptionRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope = %v, want exactly one key", body)
	}
	row, ok := body["exception"].(map[string]any)
	if !ok {
		t.Fatalf("exception = %v, want a JSON object", body["exception"])
	}
	return row
}

func TestHTTPGetPositivePayExceptionPendingExactFields(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)

	code, body := getJSON(t, url+"/positive-pay/exceptions/payroll/2001")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := positivePayExceptionRow(t, body)
	if row["account"] != "payroll" || row["number"] != "2001" ||
		row["reason"] != ledger.PositivePayReasonUnregistered ||
		row["status"] != ledger.PositivePayExceptionPending {
		t.Errorf("row = %v, want payroll/2001 unregistered pending", row)
	}
	presented, ok := row["presented"].(map[string]any)
	if !ok {
		t.Fatalf("presented = %v, want object", row["presented"])
	}
	if presented["account"] != "payroll" || presented["number"] != "2001" ||
		presented["amount_minor"] != float64(12345) || presented["currency"] != "USD" ||
		presented["payee"] != "Ghost Vendor" {
		t.Errorf("presented = %v, want the full presented check", presented)
	}
}

func TestHTTPGetPositivePayExceptionPaidTerminalReadable(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)

	code, body := getJSON(t, url+"/positive-pay/exceptions/ops-checking/1002")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := positivePayExceptionRow(t, body)
	if row["status"] != ledger.PositivePayExceptionPaid ||
		row["reason"] != ledger.PositivePayReasonAmountMismatch {
		t.Errorf("row = %v, want paid amount_mismatch", row)
	}
}

func TestHTTPGetPositivePayExceptionReturnedTerminalReadable(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)

	code, body := getJSON(t, url+"/positive-pay/exceptions/ops-checking/1003")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := positivePayExceptionRow(t, body)
	if row["status"] != ledger.PositivePayExceptionReturned ||
		row["reason"] != ledger.PositivePayReasonPayeeMismatch {
		t.Errorf("row = %v, want returned payee_mismatch", row)
	}
}

func TestHTTPGetPositivePayExceptionUnknownAccount404(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)

	code, body := getJSON(t, url+"/positive-pay/exceptions/no-such-account/2001")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrPositivePayExceptionNotFound.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrPositivePayExceptionNotFound)
	}
}

func TestHTTPGetPositivePayExceptionUnknownNumber404(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)

	code, body := getJSON(t, url+"/positive-pay/exceptions/ops-checking/9999")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrPositivePayExceptionNotFound.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrPositivePayExceptionNotFound)
	}
}

// Check numbers are only unique within an account: the same number
// under two accounts reads back each account's own exception.
func TestHTTPGetPositivePayExceptionSameNumberAccountIsolation(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	presentCheckForExceptions(t, l, ledger.PresentedCheck{
		Account: "alpha", Number: "500", AmountMinor: 111, Currency: "USD", Payee: "Alpha Payee",
	})
	presentCheckForExceptions(t, l, ledger.PresentedCheck{
		Account: "beta", Number: "500", AmountMinor: 222, Currency: "USD", Payee: "Beta Payee",
	})

	for account, payee := range map[string]string{"alpha": "Alpha Payee", "beta": "Beta Payee"} {
		code, body := getJSON(t, url+"/positive-pay/exceptions/"+account+"/500")
		if code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200 (body=%v)", account, code, body)
		}
		row := positivePayExceptionRow(t, body)
		presented := row["presented"].(map[string]any)
		if row["account"] != account || presented["payee"] != payee {
			t.Errorf("%s row = %v, want its own exception for %s", account, row, payee)
		}
	}
}

// Leading zeros are significant: "001001" and "1001" are two
// different checks and neither lookup falls back to the other.
func TestHTTPGetPositivePayExceptionLeadingZerosDistinct(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	presentCheckForExceptions(t, l, ledger.PresentedCheck{
		Account: "ops-checking", Number: "001001", AmountMinor: 100, Currency: "USD", Payee: "Zero Padded",
	})

	code, body := getJSON(t, url+"/positive-pay/exceptions/ops-checking/001001")
	if code != http.StatusOK {
		t.Fatalf("001001 status = %d, want 200 (body=%v)", code, body)
	}
	if row := positivePayExceptionRow(t, body); row["number"] != "001001" {
		t.Errorf("row = %v, want number 001001 preserved", row)
	}
	code, body = getJSON(t, url+"/positive-pay/exceptions/ops-checking/1001")
	if code != http.StatusNotFound {
		t.Errorf("1001 status = %d, want 404 (body=%v)", code, body)
	}
}

// A check that cleared normally has no exception record: the
// readback is 404, not a resolved-looking row.
func TestHTTPGetPositivePayExceptionClearedCheck404(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	if err := l.RegisterIssuedCheck(ledger.IssuedCheck{
		Account: "ops-checking", Number: "7001", AmountMinor: 42000,
		Currency: "USD", Payee: "Clean Vendor", IssueDate: "2026-12-01",
	}); err != nil {
		t.Fatalf("RegisterIssuedCheck: %v", err)
	}
	res, err := l.PresentCheck(ledger.PresentedCheck{
		Account: "ops-checking", Number: "7001", AmountMinor: 42000,
		Currency: "USD", Payee: "Clean Vendor",
	})
	if err != nil {
		t.Fatalf("PresentCheck: %v", err)
	}
	if res.Disposition != ledger.PositivePayCleared {
		t.Fatalf("disposition = %q, want cleared", res.Disposition)
	}

	code, body := getJSON(t, url+"/positive-pay/exceptions/ops-checking/7001")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrPositivePayExceptionNotFound.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrPositivePayExceptionNotFound)
	}
}

// The single read is pure: no audit event lands and the pending
// exception is still pending (and adjudicable) afterwards.
func TestHTTPGetPositivePayExceptionReadOnly(t *testing.T) {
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

	code, _ := getJSON(t, url+"/positive-pay/exceptions/payroll/2001")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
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

func TestHTTPGetPositivePayExceptionMethodNotAllowed(t *testing.T) {
	l, url := seedPositivePayExceptionsServer(t)
	seedThreePositivePayExceptions(t, l)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/positive-pay/exceptions/payroll/2001", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s exception readback: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}
