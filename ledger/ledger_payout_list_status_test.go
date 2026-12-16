package ledger

import (
	"errors"
	"testing"
)

// seedPayoutStatusLedger builds one draft, one approved, and one
// settled payout, in ID order po-approved < po-draft < po-settled.
func seedPayoutStatusLedger(t *testing.T) *Ledger {
	t.Helper()
	l := seedPayoutLedger(t)
	draftPayout(t, l, "po-draft", 10_000)
	draftPayout(t, l, "po-approved", 10_000)
	if _, err := l.ApprovePayout("po-approved", "bob"); err != nil {
		t.Fatalf("ApprovePayout: %v", err)
	}
	settlePayoutForReturn(t, l, "po-settled", 10_000)
	return l
}

func payoutIDs(payouts []PayoutInstruction) []string {
	ids := make([]string, 0, len(payouts))
	for _, p := range payouts {
		ids = append(ids, p.ID)
	}
	return ids
}

func TestPayoutsByStatusDraft(t *testing.T) {
	l := seedPayoutStatusLedger(t)
	got, err := l.PayoutsByStatus(PayoutDraft)
	if err != nil {
		t.Fatalf("PayoutsByStatus(draft): %v", err)
	}
	if ids := payoutIDs(got); len(ids) != 1 || ids[0] != "po-draft" {
		t.Errorf("draft ids = %v, want [po-draft]", ids)
	}
	// A status nobody is in is a non-nil empty slice, never nil.
	none, err := l.PayoutsByStatus(PayoutFailed)
	if err != nil {
		t.Fatalf("PayoutsByStatus(failed): %v", err)
	}
	if none == nil || len(none) != 0 {
		t.Errorf("failed = %v, want non-nil empty", none)
	}
}

func TestPayoutsByStatusApproved(t *testing.T) {
	l := seedPayoutStatusLedger(t)
	got, err := l.PayoutsByStatus(PayoutApproved)
	if err != nil {
		t.Fatalf("PayoutsByStatus(approved): %v", err)
	}
	if ids := payoutIDs(got); len(ids) != 1 || ids[0] != "po-approved" {
		t.Errorf("approved ids = %v, want [po-approved]", ids)
	}
}

func TestPayoutsByStatusSettled(t *testing.T) {
	l := seedPayoutStatusLedger(t)
	got, err := l.PayoutsByStatus(PayoutSettled)
	if err != nil {
		t.Fatalf("PayoutsByStatus(settled): %v", err)
	}
	if ids := payoutIDs(got); len(ids) != 1 || ids[0] != "po-settled" {
		t.Errorf("settled ids = %v, want [po-settled]", ids)
	}
	// The filtered view keeps Payouts' ID order.
	all := l.Payouts()
	if ids := payoutIDs(all); len(ids) != 3 || ids[0] != "po-approved" || ids[1] != "po-draft" || ids[2] != "po-settled" {
		t.Errorf("Payouts ids = %v, want ID order", ids)
	}
}

func TestPayoutsByStatusReturnedVsReversed(t *testing.T) {
	l := seedPayoutLedger(t)
	// Distinct amounts: identical amounts would make the second
	// settle's statement line ambiguous against the first clearing row.
	ret := settlePayoutForReturn(t, l, "po-returned", 10_000)
	rev := settlePayoutForReturn(t, l, "po-reversed", 20_000)

	parsed, err := ParsePacs004(pacs004InboundDoc(t, "rtr-list-1", ret.ID, ret.UETR, "100.00", "USD", Pacs004ReturnCustomerRequest))
	if err != nil {
		t.Fatalf("ParsePacs004: %v", err)
	}
	if _, err := l.ApplyPacs004Return(parsed, "operator-1"); err != nil {
		t.Fatalf("ApplyPacs004Return: %v", err)
	}
	doc := pacs007TestDoc(t, "rvsl-list-1", rev.ID, pacs002OrgnlMsgName, rev.UETR, "200.00", "USD", "200.00", "USD", Pacs007ReversalDuplicate)
	pacs007TestReversal(t, l, doc, "operator-1")

	returned, err := l.PayoutsByStatus(PayoutReturned)
	if err != nil {
		t.Fatalf("PayoutsByStatus(returned): %v", err)
	}
	if ids := payoutIDs(returned); len(ids) != 1 || ids[0] != "po-returned" {
		t.Errorf("returned ids = %v, want [po-returned] only", ids)
	}
	reversed, err := l.PayoutsByStatus(PayoutReversed)
	if err != nil {
		t.Fatalf("PayoutsByStatus(reversed): %v", err)
	}
	if ids := payoutIDs(reversed); len(ids) != 1 || ids[0] != "po-reversed" {
		t.Errorf("reversed ids = %v, want [po-reversed] only", ids)
	}
}

func TestPayoutsByStatusInvalid(t *testing.T) {
	l := seedPayoutStatusLedger(t)
	for _, status := range []string{"bogus", "", "DRAFT", "Draft", " draft"} {
		got, err := l.PayoutsByStatus(status)
		if !errors.Is(err, ErrInvalidPayoutStatus) {
			t.Errorf("PayoutsByStatus(%q) err = %v, want ErrInvalidPayoutStatus", status, err)
		}
		if got != nil {
			t.Errorf("PayoutsByStatus(%q) = %v, want nil on error", status, got)
		}
	}
}
