package ledger

import (
	"errors"
	"sort"
	"testing"
)

// TestListPayoutCancellationsCopyIsolation pins LG-558's copy
// contract: mutating a listed row never reaches the registry, and
// the empty registry is a non-nil empty slice.
func TestListPayoutCancellationsCopyIsolation(t *testing.T) {
	l := seedPayoutLedger(t)
	if got := l.ListPayoutCancellations(); got == nil || len(got) != 0 {
		t.Fatalf("empty ListPayoutCancellations = %v, want non-nil empty slice", got)
	}
	p := submittedPayout(t, l, "po-cxl-list-1")
	if _, err := l.RequestPayoutCancellation(p.UETR, "DUPL", "night-ops"); err != nil {
		t.Fatalf("RequestPayoutCancellation: %v", err)
	}

	rows := l.ListPayoutCancellations()
	if len(rows) != 1 {
		t.Fatalf("ListPayoutCancellations rows = %v, want 1", rows)
	}
	rows[0].Status = CancellationConfirmed
	rows[0].ReasonCode = "MALLORY"
	rows[0].Seq = 99

	again := l.ListPayoutCancellations()
	if again[0].Status != CancellationRequested || again[0].ReasonCode != "DUPL" ||
		again[0].Seq != 1 {
		t.Errorf("registry mutated through listed copy: %+v", again[0])
	}
	if rec, ok := l.GetPayoutCancellation(p.UETR); !ok ||
		rec.Status != CancellationRequested || rec.ReasonCode != "DUPL" {
		t.Errorf("GetPayoutCancellation after list mutation = %+v ok=%v, want untouched requested DUPL", rec, ok)
	}
}

// TestPayoutCancellationsByStatusInvalid pins the 400-class filter
// error: an unknown or empty status is ErrInvalidCancellationStatus,
// never an empty list; a valid status with no rows is an empty,
// non-nil slice.
func TestPayoutCancellationsByStatusInvalid(t *testing.T) {
	l := New()
	for _, status := range []string{"", "active", "REQUESTED", "cancelled"} {
		if _, err := l.PayoutCancellationsByStatus(status); !errors.Is(err, ErrInvalidCancellationStatus) {
			t.Errorf("PayoutCancellationsByStatus(%q) err = %v, want ErrInvalidCancellationStatus", status, err)
		}
	}
	for _, status := range []string{CancellationRequested, CancellationConfirmed, CancellationRejected} {
		if got, err := l.PayoutCancellationsByStatus(status); err != nil || got == nil || len(got) != 0 {
			t.Errorf("PayoutCancellationsByStatus(%q) = %v, %v, want non-nil empty, nil", status, got, err)
		}
	}
}

// TestListPayoutCancellationsSortedByUETR pins the UETR order and
// the three-state filter over real request/resolve flows: UETRs are
// minted random UUIDs, so the expected order is the sorted set of
// the minted values, and each status filter keeps that order.
func TestListPayoutCancellationsSortedByUETR(t *testing.T) {
	l := seedPayoutLedger(t)
	wantStatus := map[string]string{}
	var uetrs []string
	open := func(id, resolve string) {
		t.Helper()
		p := submittedPayout(t, l, id)
		if _, err := l.RequestPayoutCancellation(p.UETR, "DUPL", "night-ops"); err != nil {
			t.Fatalf("RequestPayoutCancellation %s: %v", id, err)
		}
		status := CancellationRequested
		if resolve != "" {
			if _, err := l.ResolvePayoutCancellation(p.UETR, resolve, "bank-code", "night-ops"); err != nil {
				t.Fatalf("ResolvePayoutCancellation %s: %v", id, err)
			}
			status = resolve
		}
		wantStatus[p.UETR] = status
		uetrs = append(uetrs, p.UETR)
	}
	open("po-cxl-list-a", "")
	open("po-cxl-list-b", CancellationConfirmed)
	open("po-cxl-list-c", CancellationRejected)
	open("po-cxl-list-d", "")

	sorted := append([]string(nil), uetrs...)
	sort.Strings(sorted)
	rows := l.ListPayoutCancellations()
	if len(rows) != len(sorted) {
		t.Fatalf("ListPayoutCancellations rows = %v, want %d", rows, len(sorted))
	}
	for i, uetr := range sorted {
		if rows[i].UETR != uetr {
			t.Fatalf("ListPayoutCancellations order = %v, want UETR-sorted %v", rows, sorted)
		}
		if rows[i].Status != wantStatus[uetr] {
			t.Errorf("row %s status = %q, want %q", uetr, rows[i].Status, wantStatus[uetr])
		}
	}
	for _, status := range []string{CancellationRequested, CancellationConfirmed, CancellationRejected} {
		got, err := l.PayoutCancellationsByStatus(status)
		if err != nil {
			t.Fatalf("PayoutCancellationsByStatus(%q): %v", status, err)
		}
		var want []string
		for _, uetr := range sorted {
			if wantStatus[uetr] == status {
				want = append(want, uetr)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("PayoutCancellationsByStatus(%q) = %v, want UETRs %v", status, got, want)
		}
		for i, uetr := range want {
			if got[i].UETR != uetr || got[i].Status != status {
				t.Errorf("PayoutCancellationsByStatus(%q) row %d = %+v, want UETR %s", status, i, got[i], uetr)
			}
		}
	}
}
