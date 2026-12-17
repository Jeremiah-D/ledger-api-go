package ledger

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestListRfPsCopyIsolation pins LG-557's copy contract: mutating a
// listed row (including a paid row, whose in-memory receipt pointer
// is cleared in the copy) never reaches the registry, and the empty
// registry is a non-nil empty slice.
func TestListRfPsCopyIsolation(t *testing.T) {
	ctx := context.Background()
	l := New()
	if got := l.ListRfPs(); got == nil || len(got) != 0 {
		t.Fatalf("empty ListRfPs = %v, want non-nil empty slice", got)
	}
	mustPostOFX(t, l, "fund", "customer", "equity", 10000, "USD", time.Now().Add(-time.Hour))
	testRfP(ctx, t, l, "rfp-list-1")
	if _, err := l.AcceptRfP(ctx, "rfp-list-1", "customer"); err != nil {
		t.Fatalf("AcceptRfP: %v", err)
	}

	rows := l.ListRfPs()
	if len(rows) != 1 {
		t.Fatalf("ListRfPs rows = %v, want 1", rows)
	}
	if rows[0].paidReceipt != nil {
		t.Errorf("listed paid row carries paidReceipt, want cleared in the copy")
	}
	rows[0].Status = RfPStatusRejected
	rows[0].AmountCents = 1
	rows[0].Creditor = "mallory"

	again := l.ListRfPs()
	if again[0].Status != RfPStatusPaid || again[0].AmountCents != 5000 ||
		again[0].Creditor != "merchant" {
		t.Errorf("registry mutated through listed copy: %+v", again[0])
	}
	// The stored receipt still replays on re-accept.
	receipt, err := l.AcceptRfP(ctx, "rfp-list-1", "customer")
	if err != nil || !receipt.Duplicate {
		t.Errorf("re-accept after list read: receipt=%+v err=%v, want duplicate replay", receipt, err)
	}
}

// TestListRfPsByStatusInvalid pins the 400-class filter error: an
// unknown or empty status is ErrInvalidRfPStatus, never an empty
// list; the party/currency filters answer unknown values with an
// empty, non-nil slice.
func TestListRfPsByStatusInvalid(t *testing.T) {
	l := New()
	for _, status := range []string{"", "active", "ISSUED"} {
		if _, err := l.ListRfPsByStatus(status); !errors.Is(err, ErrInvalidRfPStatus) {
			t.Errorf("ListRfPsByStatus(%q) err = %v, want ErrInvalidRfPStatus", status, err)
		}
	}
	if got := l.ListRfPsByCreditor("nobody"); got == nil || len(got) != 0 {
		t.Errorf("ListRfPsByCreditor unknown = %v, want non-nil empty", got)
	}
	if got := l.ListRfPsByDebtor("nobody"); got == nil || len(got) != 0 {
		t.Errorf("ListRfPsByDebtor unknown = %v, want non-nil empty", got)
	}
	if got := l.ListRfPsByCurrency("usd"); got == nil || len(got) != 0 {
		t.Errorf("ListRfPsByCurrency lowercase = %v, want non-nil empty", got)
	}
}
