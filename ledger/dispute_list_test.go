package ledger

import (
	"errors"
	"testing"
	"time"
)

// seedDisputeList raises three disputes on t1 with explicit
// CreatedAt values out of ID order and resolves d2, so the list
// tests can pin (created_at, id) ordering and both status filters.
func seedDisputeList(t *testing.T) *Ledger {
	t.Helper()
	l := seedDisputeLedger(t)
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	for _, d := range []Dispute{
		{ID: "d2", TransferID: "t1", ReasonCode: DisputeReasonFraud, AmountCents: 1000, CreatedAt: base.Add(time.Hour)},
		{ID: "d3", TransferID: "t1", ReasonCode: DisputeReasonDuplicate, AmountCents: 1000, CreatedAt: base},
		{ID: "d1", TransferID: "t1", ReasonCode: DisputeReasonUnauthorized, AmountCents: 1000, CreatedAt: base},
	} {
		if _, _, err := l.RaiseDispute(d); err != nil {
			t.Fatalf("RaiseDispute %s: %v", d.ID, err)
		}
	}
	if _, err := l.ResolveDispute("d2", false); err != nil {
		t.Fatalf("ResolveDispute d2: %v", err)
	}
	return l
}

func TestListDisputesOrder(t *testing.T) {
	l := seedDisputeList(t)
	all := l.ListDisputes()
	if len(all) != 3 {
		t.Fatalf("ListDisputes len = %d, want 3", len(all))
	}
	// Oldest first; d1/d3 share an instant so ID breaks the tie.
	want := []string{"d1", "d3", "d2"}
	for i, id := range want {
		if all[i].ID != id {
			t.Errorf("ListDisputes[%d] = %s, want %s (full %v)", i, all[i].ID, id, all)
		}
	}
	// Mutating the result must not touch the ledger.
	all[0].Status = "tampered"
	if d, _ := l.GetDispute("d1"); d.Status != DisputeStatusOpen {
		t.Errorf("ledger d1 status = %q after mutating list copy, want open", d.Status)
	}
	// Empty ledger: non-nil empty slice.
	if got := New().ListDisputes(); got == nil || len(got) != 0 {
		t.Errorf("empty ListDisputes = %v, want non-nil empty", got)
	}
}

func TestListDisputesByStatusOpen(t *testing.T) {
	l := seedDisputeList(t)
	open, err := l.ListDisputesByStatus(DisputeStatusOpen)
	if err != nil {
		t.Fatalf("ListDisputesByStatus(open): %v", err)
	}
	if len(open) != 2 || open[0].ID != "d1" || open[1].ID != "d3" {
		t.Errorf("open = %v, want [d1 d3]", open)
	}
}

func TestListDisputesByStatusResolved(t *testing.T) {
	l := seedDisputeList(t)
	resolved, err := l.ListDisputesByStatus(DisputeStatusResolved)
	if err != nil {
		t.Fatalf("ListDisputesByStatus(resolved): %v", err)
	}
	if len(resolved) != 1 || resolved[0].ID != "d2" {
		t.Errorf("resolved = %v, want [d2]", resolved)
	}
	// No matches is a non-nil empty slice, never nil.
	none, err := New().ListDisputesByStatus(DisputeStatusOpen)
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("empty open = %v err %v, want non-nil empty, nil err", none, err)
	}
}

func TestListDisputesByStatusInvalid(t *testing.T) {
	l := seedDisputeList(t)
	for _, status := range []string{"", "bogus", "OPEN", "closed"} {
		if _, err := l.ListDisputesByStatus(status); !errors.Is(err, ErrInvalidDisputeStatus) {
			t.Errorf("ListDisputesByStatus(%q) err = %v, want ErrInvalidDisputeStatus", status, err)
		}
	}
}
