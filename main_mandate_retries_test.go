package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedMandateRetriesServer builds a ledger with an audit log and
// no mandates; each test seeds its own. The audit log and its dir
// are returned so the read-only test can drain the async writer
// and count events around a GET.
func seedMandateRetriesServer(t *testing.T) (*ledger.Ledger, string, string, *ledger.AuditLog) {
	t.Helper()
	dir := t.TempDir()
	al, err := ledger.NewAuditLog(dir)
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(ledger.WithAuditLog(al))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL, dir, al
}

func mandateRetryRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["mandate_retries"].([]any)
	if !ok {
		t.Fatalf("mandate_retries = %v, want a JSON array", body["mandate_retries"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

// mustSeedRetryMandate installs one active mandate whose payer is
// overdraft-protected and unfunded, with the given retry backoff
// table, so every debit fails retryably and queues a retry.
func mustSeedRetryMandate(t *testing.T, l *ledger.Ledger, id, payer string, backoff []time.Duration) {
	t.Helper()
	l.EnableOverdraftProtection(ledger.AccountID(payer))
	now := time.Now()
	if _, err := l.CreateMandate(ledger.Mandate{
		ID:             id,
		Payer:          ledger.AccountID(payer),
		Payee:          "merchant",
		MaxAmountCents: 5000,
		Currency:       "USD",
		Frequency:      ledger.MandateFrequencyPerDay,
		ValidFrom:      now.Add(-time.Hour),
		ValidUntil:     now.Add(30 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateMandate %s: %v", id, err)
	}
	if err := l.SetMandateRetryPolicy(id, ledger.MandateRetryPolicy{
		MaxRetries: 3,
		Backoff:    backoff,
	}); err != nil {
		t.Fatalf("SetMandateRetryPolicy %s: %v", id, err)
	}
}

// mustFailMandateDebit drives one overdraft-failing debit under
// the mandate, which queues exactly one pending retry.
func mustFailMandateDebit(t *testing.T, l *ledger.Ledger, mandateID, debitID string) {
	t.Helper()
	_, err := l.DebitWithMandate(mandateID, ledger.MandateDebit{
		ID:             debitID,
		AmountCents:    1000,
		Currency:       "USD",
		IdempotencyKey: "key-" + debitID,
	})
	if !errors.Is(err, ledger.ErrAccountOverdraft) {
		t.Fatalf("DebitWithMandate %s/%s: err = %v, want ErrAccountOverdraft", mandateID, debitID, err)
	}
}

func TestHTTPListMandateRetriesEmpty(t *testing.T) {
	_, url, _, _ := seedMandateRetriesServer(t)
	code, body := getJSON(t, url+"/mandate-retries")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := mandateRetryRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListMandateRetriesRowShape(t *testing.T) {
	l, url, _, _ := seedMandateRetriesServer(t)
	mustSeedRetryMandate(t, l, "m-rt", "cust", []time.Duration{time.Minute, 5 * time.Minute})

	before := time.Now()
	mustFailMandateDebit(t, l, "m-rt", "dbt-1")

	code, body := getJSON(t, url+"/mandate-retries")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := mandateRetryRows(t, body)
	if len(rows) != 1 {
		t.Fatalf("rows = %v, want 1", rows)
	}
	row := rows[0]
	if row["id"] != "dbt-1" || row["mandate_id"] != "m-rt" {
		t.Errorf("row id/mandate_id = %v/%v, want dbt-1/m-rt", row["id"], row["mandate_id"])
	}
	if row["next_attempt"] != float64(1) {
		t.Errorf("next_attempt = %v, want 1", row["next_attempt"])
	}
	if s, _ := row["last_error"].(string); s == "" {
		t.Errorf("last_error = %v, want non-empty", row["last_error"])
	}
	debit, ok := row["debit"].(map[string]any)
	if !ok {
		t.Fatalf("debit = %v, want object", row["debit"])
	}
	if debit["id"] != "dbt-1" || debit["amount_cents"] != float64(1000) ||
		debit["currency"] != "USD" || debit["idempotency_key"] != "key-dbt-1" {
		t.Errorf("debit = %v, want dbt-1/1000/USD/key-dbt-1", debit)
	}
	policy, ok := row["policy"].(map[string]any)
	if !ok {
		t.Fatalf("policy = %v, want object", row["policy"])
	}
	if policy["max_retries"] != float64(3) {
		t.Errorf("policy.max_retries = %v, want 3", policy["max_retries"])
	}
	backoff, ok := policy["backoff"].([]any)
	if !ok || len(backoff) != 2 ||
		backoff[0] != float64(time.Minute) || backoff[1] != float64(5*time.Minute) {
		t.Errorf("policy.backoff = %v, want [1m 5m] in nanoseconds", policy["backoff"])
	}
	nextRetryAt, err := time.Parse(time.RFC3339Nano, row["next_retry_at"].(string))
	if err != nil {
		t.Fatalf("next_retry_at %v: %v", row["next_retry_at"], err)
	}
	if nextRetryAt.Before(before.Add(time.Minute)) || nextRetryAt.After(time.Now().Add(time.Minute)) {
		t.Errorf("next_retry_at = %v, want ~failure+1m", nextRetryAt)
	}
}

func TestHTTPListMandateRetriesOrder(t *testing.T) {
	l, url, _, _ := seedMandateRetriesServer(t)
	// Seed out of firing order: 10m, 5m, then 1m backoff.
	mustSeedRetryMandate(t, l, "m-c", "cust-c", []time.Duration{10 * time.Minute})
	mustFailMandateDebit(t, l, "m-c", "dbt-c")
	mustSeedRetryMandate(t, l, "m-a", "cust-a", []time.Duration{5 * time.Minute})
	mustFailMandateDebit(t, l, "m-a", "dbt-a")
	mustSeedRetryMandate(t, l, "m-b", "cust-b", []time.Duration{time.Minute})
	mustFailMandateDebit(t, l, "m-b", "dbt-b")

	code, body := getJSON(t, url+"/mandate-retries")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := mandateRetryRows(t, body)
	want := []string{"dbt-b", "dbt-a", "dbt-c"}
	if len(rows) != len(want) {
		t.Fatalf("rows = %v, want %d", rows, len(want))
	}
	for i, id := range want {
		if rows[i]["id"] != id {
			t.Errorf("rows[%d].id = %v, want %s (next_retry_at order)", i, rows[i]["id"], id)
		}
	}
}

func TestHTTPListMandateRetriesFilterByMandateID(t *testing.T) {
	l, url, _, _ := seedMandateRetriesServer(t)
	mustSeedRetryMandate(t, l, "m-one", "cust-one", []time.Duration{time.Minute})
	mustFailMandateDebit(t, l, "m-one", "dbt-one")
	mustSeedRetryMandate(t, l, "m-two", "cust-two", []time.Duration{time.Minute})
	mustFailMandateDebit(t, l, "m-two", "dbt-two")

	code, body := getJSON(t, url+"/mandate-retries?mandate_id=m-two")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := mandateRetryRows(t, body)
	if len(rows) != 1 || rows[0]["id"] != "dbt-two" || rows[0]["mandate_id"] != "m-two" {
		t.Errorf("rows = %v, want only dbt-two/m-two", rows)
	}
}

func TestHTTPListMandateRetriesUnknownMandateID(t *testing.T) {
	l, url, _, _ := seedMandateRetriesServer(t)
	mustSeedRetryMandate(t, l, "m-rt", "cust", []time.Duration{time.Minute})
	mustFailMandateDebit(t, l, "m-rt", "dbt-1")

	code, body := getJSON(t, url+"/mandate-retries?mandate_id=no-such-mandate")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200, never 404 (body=%v)", code, body)
	}
	if rows := mandateRetryRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListMandateRetriesWhitespaceFilterIsNoFilter(t *testing.T) {
	l, url, _, _ := seedMandateRetriesServer(t)
	mustSeedRetryMandate(t, l, "m-rt", "cust", []time.Duration{time.Minute})
	mustFailMandateDebit(t, l, "m-rt", "dbt-1")

	code, body := getJSON(t, url+"/mandate-retries?mandate_id=%20%20")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := mandateRetryRows(t, body); len(rows) != 1 {
		t.Errorf("rows = %v, want the unfiltered queue", rows)
	}
}

func TestHTTPListMandateRetriesClearsAfterSuccessfulSweep(t *testing.T) {
	l, url, _, _ := seedMandateRetriesServer(t)
	mustSeedRetryMandate(t, l, "m-rt", "cust", []time.Duration{time.Minute})
	mustFailMandateDebit(t, l, "m-rt", "dbt-1")

	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-1", DebitAccount: "cust", CreditAccount: "bank",
		AmountCents: 100000, Currency: "USD",
	}); err != nil {
		t.Fatalf("fund Post: %v", err)
	}
	if runs := l.SweepMandateRetries(time.Now().Add(2 * time.Minute)); len(runs) != 1 {
		t.Fatalf("sweep runs = %d, want 1", len(runs))
	}

	code, body := getJSON(t, url+"/mandate-retries")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := mandateRetryRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty after the retry succeeded", rows)
	}
}

func TestHTTPListMandateRetriesReadOnly(t *testing.T) {
	l, url, auditDir, al := seedMandateRetriesServer(t)
	// A 1ns backoff makes the retry due immediately: a GET that
	// fired a sweep would consume it (and book nothing, payer
	// still unfunded, but reschedule/exhaust it).
	mustSeedRetryMandate(t, l, "m-rt", "cust", []time.Duration{time.Nanosecond})
	mustFailMandateDebit(t, l, "m-rt", "dbt-1")

	countAudit := func() int {
		events, corrupt, err := ledger.ReadAuditLog(auditDir, time.Now().UTC().Format("2006-01-02"))
		if err != nil {
			t.Fatalf("ReadAuditLog: %v", err)
		}
		if corrupt != 0 {
			t.Fatalf("corrupt audit lines = %d, want 0", corrupt)
		}
		return len(events)
	}
	// The audit writer is asynchronous: seeding enqueues exactly
	// three events (audit_signing_disabled at construction,
	// mandate_created, mandate_debit_retry_scheduled), but they
	// land on disk whenever the writer goroutine runs. Counting
	// before it drains takes a baseline that is short by however
	// many seed events are still queued, and those then surface
	// during the GETs as phantom writes. Wait for the known seed
	// count to be written before taking the baseline.
	const seedEvents = 3
	deadline := time.Now().Add(10 * time.Second)
	for {
		written, dropped := al.Stats()
		if dropped != 0 {
			t.Fatalf("audit events dropped = %d, want 0", dropped)
		}
		if written >= seedEvents {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit writer wrote %d of %d seed events in 10s", written, seedEvents)
		}
		time.Sleep(time.Millisecond)
	}
	before := countAudit()
	if before != seedEvents {
		t.Fatalf("audit events = %d before GETs, want the %d seed events", before, seedEvents)
	}

	for i := 0; i < 2; i++ {
		code, body := getJSON(t, url+"/mandate-retries")
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%v)", code, body)
		}
		rows := mandateRetryRows(t, body)
		if len(rows) != 1 || rows[0]["next_attempt"] != float64(1) {
			t.Fatalf("rows = %v, want the due retry still pending at attempt 1", rows)
		}
	}
	// Close drains the async writer, so any event a GET wrongly
	// emitted is on disk before the recount — the comparison is
	// exact, not a race against the writer.
	if err := al.Close(); err != nil {
		t.Fatalf("Close audit log: %v", err)
	}
	if after := countAudit(); after != before {
		t.Errorf("audit events = %d after GETs, want %d (read-only)", after, before)
	}
	if got := l.Balance("cust"); got != 0 {
		t.Errorf("cust balance = %d, want 0 (nothing booked)", got)
	}
}

func TestHTTPListMandateRetriesMethodNotAllowed(t *testing.T) {
	_, url, _, _ := seedMandateRetriesServer(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequest(method, url+"/mandate-retries", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /mandate-retries: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}
