package ledger

import (
	"errors"
	"testing"
	"time"
)

// fileTestLedger generates one reportable day (A inflow / B outflow,
// 150000 USD against a 100000 threshold) and returns the ledger, its
// audit log, and the report day.
func fileTestLedger(t *testing.T) (*Ledger, *AuditLog, string) {
	t.Helper()
	al, err := NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	l := New(WithAuditLog(al))
	mustSetLargeTxThreshold(t, l, "USD", 100000)
	day := time.Now().UTC()
	mustPostCTR(t, l, "e1", "A", "B", 150000, "USD", day)
	if _, err := l.GenerateLargeTxReports(""); err != nil {
		t.Fatalf("GenerateLargeTxReports: %v", err)
	}
	return l, al, day.UTC().Format("2006-01-02")
}

func TestFileLargeTxReportLifecycle(t *testing.T) {
	l, al, day := fileTestLedger(t)
	defer al.Close()

	got, ok := l.GetLargeTxReport("A", day, "USD", LargeTxInflow)
	if !ok {
		t.Fatalf("GetLargeTxReport: generated report not found")
	}
	if got.Status != LargeTxGenerated {
		t.Errorf("generated status = %q, want %q", got.Status, LargeTxGenerated)
	}
	if got.FiledAt != nil || got.ContentHash != "" {
		t.Errorf("generated report carries filing fields: %+v", got)
	}

	filed, err := l.FileLargeTxReport("A", day, "USD", LargeTxInflow)
	if err != nil {
		t.Fatalf("FileLargeTxReport: %v", err)
	}
	if filed.Status != LargeTxFiled {
		t.Errorf("status = %q, want %q", filed.Status, LargeTxFiled)
	}
	if filed.FiledAt == nil {
		t.Errorf("filed report has no FiledAt")
	}
	if filed.ContentHash == "" {
		t.Errorf("filed report has no content hash")
	}
	if filed.AmountCents != 150000 || filed.Account != "A" || filed.Day != day {
		t.Errorf("filed report = %+v", filed)
	}

	// Get reflects the filed state.
	again, ok := l.GetLargeTxReport("A", day, "USD", LargeTxInflow)
	if !ok {
		t.Fatalf("GetLargeTxReport after filing: not found")
	}
	if again.Status != LargeTxFiled || again.ContentHash != filed.ContentHash {
		t.Errorf("stored after filing = %+v, want filed with hash %s", again, filed.ContentHash)
	}

	// Regenerating the day replays the stored row (Duplicate) without
	// losing the filed state.
	replayed, err := l.GenerateLargeTxReports(day)
	if err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	var replay *LargeTxReport
	for i := range replayed {
		if replayed[i].Account == "A" && replayed[i].Direction == LargeTxInflow {
			replay = &replayed[i]
		}
	}
	if replay == nil {
		t.Fatalf("replayed reports = %+v, want A/inflow", replayed)
	}
	if !replay.Duplicate {
		t.Errorf("replayed filed report must be marked duplicate: %+v", replay)
	}
	if replay.Status != LargeTxFiled || replay.ContentHash != filed.ContentHash {
		t.Errorf("replayed = %+v, want filed with hash %s", replay, filed.ContentHash)
	}
}

func TestFileLargeTxReportAlreadyFiled(t *testing.T) {
	l, al, day := fileTestLedger(t)
	defer al.Close()

	if _, err := l.FileLargeTxReport("B", day, "USD", LargeTxOutflow); err != nil {
		t.Fatalf("first FileLargeTxReport: %v", err)
	}
	if _, err := l.FileLargeTxReport("B", day, "USD", LargeTxOutflow); !errors.Is(err, ErrLargeTxAlreadyFiled) {
		t.Errorf("refile err = %v, want ErrLargeTxAlreadyFiled", err)
	}
	// The first filing still stands.
	got, ok := l.GetLargeTxReport("B", day, "USD", LargeTxOutflow)
	if !ok || got.Status != LargeTxFiled {
		t.Errorf("after refiling attempt: ok=%v status=%q, want filed", ok, got.Status)
	}
}

func TestFileLargeTxReportNotFound(t *testing.T) {
	l, al, day := fileTestLedger(t)
	defer al.Close()

	// Never generated: unknown account, wrong direction side, and a
	// day with no reports at all.
	for _, tc := range []struct {
		account   AccountID
		day       string
		currency  string
		direction LargeTxDirection
	}{
		{"Z", day, "USD", LargeTxInflow},
		{"A", day, "USD", LargeTxOutflow}, // A has inflow only
		{"A", "2006-01-02", "USD", LargeTxInflow},
		{"", day, "USD", LargeTxInflow},
		{"A", "not-a-day", "USD", LargeTxInflow},
	} {
		if _, err := l.FileLargeTxReport(tc.account, tc.day, tc.currency, tc.direction); !errors.Is(err, ErrLargeTxReportNotFound) {
			t.Errorf("FileLargeTxReport(%+v) err = %v, want ErrLargeTxReportNotFound", tc, err)
		}
		if _, ok := l.GetLargeTxReport(tc.account, tc.day, tc.currency, tc.direction); ok {
			t.Errorf("GetLargeTxReport(%+v) found a report, want none", tc)
		}
	}
	// An invalid currency code is a caller error, not an unknown key.
	if _, err := l.FileLargeTxReport("A", day, "XX", LargeTxInflow); err == nil || errors.Is(err, ErrLargeTxReportNotFound) {
		t.Errorf("bad currency err = %v, want a currency validation error", err)
	}
}

func TestLargeTxContentHashMatchesAndTamperMismatch(t *testing.T) {
	l, al, day := fileTestLedger(t)
	defer al.Close()

	filed, err := l.FileLargeTxReport("A", day, "USD", LargeTxInflow)
	if err != nil {
		t.Fatalf("FileLargeTxReport: %v", err)
	}
	// The seal verifies against the stored report: hashing the filed
	// copy (with its content_hash cleared by the hasher) reproduces it.
	if got := largeTxContentHash(filed); got != filed.ContentHash {
		t.Errorf("recomputed hash = %s, want %s", got, filed.ContentHash)
	}
	// Tampering with the content changes the seal.
	tampered := filed
	tampered.AmountCents++
	if got := largeTxContentHash(tampered); got == filed.ContentHash {
		t.Errorf("tampered amount kept hash %s", got)
	}
	tampered = filed
	later := filed.FiledAt.Add(time.Hour)
	tampered.FiledAt = &later
	if got := largeTxContentHash(tampered); got == filed.ContentHash {
		t.Errorf("tampered FiledAt kept hash %s", got)
	}
	tampered = filed
	tampered.Status = LargeTxGenerated
	if got := largeTxContentHash(tampered); got == filed.ContentHash {
		t.Errorf("tampered status kept hash %s", got)
	}
}

func TestFileLargeTxReportAuditEvent(t *testing.T) {
	l, al, day := fileTestLedger(t)
	defer al.Close()

	filed, err := l.FileLargeTxReport("A", day, "USD", LargeTxInflow)
	if err != nil {
		t.Fatalf("FileLargeTxReport: %v", err)
	}

	// The audit log writes asynchronously, so close (drain) before
	// reading the on-disk files: reading first races the background
	// writer and flakes under load.
	if err := al.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	events, _, err := ReadAuditLog(al.Dir(), day)
	if err != nil {
		t.Fatalf("ReadAuditLog: %v", err)
	}
	var found *AuditEvent
	for i := range events {
		if events[i].Op == "large_tx_filed" {
			found = &events[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("no large_tx_filed audit event")
	}
	want := map[string]any{
		"account":   "A",
		"day":       day,
		"currency":  "USD",
		"direction": "inflow",
		// Audit details round-trip through JSON, so numbers decode as
		// float64.
		"amount_cents": float64(150000),
		"content_hash": filed.ContentHash,
	}
	for k, v := range want {
		if found.Details[k] != v {
			t.Errorf("audit %s = %v, want %v", k, found.Details[k], v)
		}
	}
	if found.Accounts[0] != "A" {
		t.Errorf("audit accounts = %v, want [A]", found.Accounts)
	}
	if _, err := VerifyAuditLog(al.Dir()); err != nil {
		t.Errorf("VerifyAuditLog: %v", err)
	}
}

func TestFileLargeTxReportPruneUnchanged(t *testing.T) {
	l, al, _ := fileTestLedger(t)
	defer al.Close()

	// File a report for an old day, then force the prune past the
	// amortized interval: filing must not change the prune key, so the
	// filed row is pruned on schedule like any other row.
	old := time.Now().UTC().AddDate(0, 0, -5)
	mustPostCTR(t, l, "e-old", "A", "B", 150000, "USD", old)
	oldDay := old.Format("2006-01-02")
	if _, err := l.GenerateLargeTxReports(oldDay); err != nil {
		t.Fatalf("GenerateLargeTxReports(%s): %v", oldDay, err)
	}
	if _, err := l.FileLargeTxReport("A", oldDay, "USD", LargeTxInflow); err != nil {
		t.Fatalf("FileLargeTxReport: %v", err)
	}
	if got := l.largeTxReportsForDayLocked(oldDay); len(got) != 2 {
		t.Fatalf("stored old-day = %d, want 2", len(got))
	}
	l.pruneInterval = 0
	if _, err := l.GenerateLargeTxReports(""); err != nil {
		t.Fatalf("GenerateLargeTxReports: %v", err)
	}
	if got := l.largeTxReportsForDayLocked(oldDay); len(got) != 0 {
		t.Fatalf("after prune stored = %+v, want empty", got)
	}
	if _, ok := l.GetLargeTxReport("A", oldDay, "USD", LargeTxInflow); ok {
		t.Errorf("filed old-day report survived the prune")
	}
}
