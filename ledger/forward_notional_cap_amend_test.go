package ledger

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

// TestAmendForwardNotionalCapWidenAdmitsBiggerNotional pins the
// core LG-509 guarantee: widening the cap immediately admits a
// bigger notional amendment — the treasurer widens the bound and
// the booked contract grows into it, without re-booking.
func TestAmendForwardNotionalCapWidenAdmitsBiggerNotional(t *testing.T) {
	l := forwardTestLedger()
	now := time.Now().UTC()
	before := mustBookForwardLocked(t, l, forwardBookingWithCap("fwd-cap-widen", now.Add(2*time.Hour), 15000), now)
	versionBefore := l.Version()
	got, err := l.AmendForwardNotionalCap("fwd-cap-widen", 30000)
	if err != nil {
		t.Fatalf("AmendForwardNotionalCap: %v", err)
	}
	if got.NotionalCapCents != 30000 {
		t.Errorf("notional_cap_cents = %d, want 30000", got.NotionalCapCents)
	}
	if got.NotionalCents != before.NotionalCents {
		t.Errorf("notional moved: %d, want %d", got.NotionalCents, before.NotionalCents)
	}
	if got.RateNum != before.RateNum || got.RateDen != before.RateDen {
		t.Errorf("locked rate moved: %d/%d, want %d/%d", got.RateNum, got.RateDen, before.RateNum, before.RateDen)
	}
	if !got.SettleAt.Equal(before.SettleAt) {
		t.Errorf("settle_at moved: %v, want %v", got.SettleAt, before.SettleAt)
	}
	if l.Version() != versionBefore {
		t.Error("version moved: amendment is off-journal")
	}
	// The widened bound admits a notional the old cap refused.
	if _, err := l.AmendForwardNotional("fwd-cap-widen", 25000); err != nil {
		t.Fatalf("AmendForwardNotional to 25000 under widened cap: %v", err)
	}
	stored, ok := l.Forward("fwd-cap-widen")
	if !ok || stored.NotionalCents != 25000 || stored.NotionalCapCents != 30000 {
		t.Errorf("stored contract = %+v, %v, want notional 25000 cap 30000", stored, ok)
	}
}

// TestAmendForwardNotionalCapTightenToNotional: tightening the cap
// to exactly the live notional passes — the floor is the notional
// itself — and the contract still settles at its booked size.
func TestAmendForwardNotionalCapTightenToNotional(t *testing.T) {
	l := forwardTestLedger()
	now := time.Now().UTC()
	mustBookForwardLocked(t, l, forwardBookingWithCap("fwd-cap-tighten", now.Add(30*time.Minute), 20000), now)
	got, err := l.AmendForwardNotionalCap("fwd-cap-tighten", 10000)
	if err != nil {
		t.Fatalf("AmendForwardNotionalCap to notional: %v", err)
	}
	if got.NotionalCapCents != 10000 || got.NotionalCents != 10000 {
		t.Errorf("tightened contract = %+v, want cap 10000 notional 10000", got)
	}
	mustFundForwardPayer(t, l, 100000, "USD")
	receipt, err := l.settleForwardLocked("fwd-cap-tighten", now.Add(31*time.Minute))
	if err != nil {
		t.Fatalf("settle at +31m: %v", err)
	}
	if receipt.FX == nil || receipt.FX.SourceCents != 10000 || receipt.FX.ConvertedCents != 11000 {
		t.Errorf("settled FX = %+v, want source 10000 converted 11000", receipt.FX)
	}
}

// TestAmendForwardNotionalCapBelowNotionalRejected: a cap below
// the live notional would make the contract unsettleable at its
// own booked size, so it fails and the live cap is untouched.
func TestAmendForwardNotionalCapBelowNotionalRejected(t *testing.T) {
	l := forwardTestLedger()
	now := time.Now().UTC()
	mustBookForwardLocked(t, l, forwardBookingWithCap("fwd-cap-below", now.Add(2*time.Hour), 15000), now)
	if _, err := l.AmendForwardNotionalCap("fwd-cap-below", 9999); !errors.Is(err, ErrForwardCapExceeded) {
		t.Errorf("below notional: err = %v, want ErrForwardCapExceeded", err)
	}
	stored, ok := l.Forward("fwd-cap-below")
	if !ok || stored.NotionalCapCents != 15000 || stored.NotionalCents != 10000 {
		t.Errorf("below-notional attempt moved live contract: %+v, %v", stored, ok)
	}
}

// TestAmendForwardNotionalCapRemove: zero removes the cap (the
// booking convention, 0 = no cap), and the contract then accepts
// a notional of any size.
func TestAmendForwardNotionalCapRemove(t *testing.T) {
	l := forwardTestLedger()
	now := time.Now().UTC()
	mustBookForwardLocked(t, l, forwardBookingWithCap("fwd-cap-remove", now.Add(2*time.Hour), 15000), now)
	got, err := l.AmendForwardNotionalCap("fwd-cap-remove", 0)
	if err != nil {
		t.Fatalf("AmendForwardNotionalCap to 0: %v", err)
	}
	if got.NotionalCapCents != 0 {
		t.Errorf("notional_cap_cents = %d, want 0 (removed)", got.NotionalCapCents)
	}
	if _, err := l.AmendForwardNotional("fwd-cap-remove", 50000); err != nil {
		t.Fatalf("AmendForwardNotional to 50000 under removed cap: %v", err)
	}
	stored, ok := l.Forward("fwd-cap-remove")
	if !ok || stored.NotionalCents != 50000 || stored.NotionalCapCents != 0 {
		t.Errorf("stored contract = %+v, %v, want notional 50000 uncapped", stored, ok)
	}
}

func TestAmendForwardNotionalCapRejections(t *testing.T) {
	l := forwardTestLedger()
	now := time.Now().UTC()
	mustBookForwardLocked(t, l, forwardBookingWithCap("fwd-cap-rej", now.Add(2*time.Hour), 15000), now)
	if _, err := l.AmendForwardNotionalCap("fwd-cap-rej", -1); !errors.Is(err, ErrForwardNotionalCapAmendInvalid) {
		t.Errorf("negative: err = %v, want ErrForwardNotionalCapAmendInvalid", err)
	}
	stored, ok := l.Forward("fwd-cap-rej")
	if !ok || stored.NotionalCapCents != 15000 {
		t.Errorf("negative attempt moved live cap: %+v, %v", stored, ok)
	}
	if _, err := l.AmendForwardNotionalCap("fwd-no-such-cap", 20000); !errors.Is(err, ErrForwardNotFound) {
		t.Errorf("unknown id: err = %v, want ErrForwardNotFound", err)
	}
}

func TestAmendForwardNotionalCapTerminalStates(t *testing.T) {
	l := forwardTestLedger()
	now := time.Now().UTC()
	// Settled.
	mustBookForwardLocked(t, l, forwardBooking("fwd-cap-settled", now.Add(time.Hour)), now)
	mustFundForwardPayer(t, l, 100000, "USD")
	if _, err := l.settleForwardLocked("fwd-cap-settled", now.Add(2*time.Hour)); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if _, err := l.AmendForwardNotionalCap("fwd-cap-settled", 20000); !errors.Is(err, ErrForwardNotBooked) {
		t.Errorf("settled: err = %v, want ErrForwardNotBooked", err)
	}
	// Cancelled.
	mustBookForwardLocked(t, l, forwardBooking("fwd-cap-cancelled", now.Add(time.Hour)), now)
	if _, err := l.CancelForward("fwd-cap-cancelled"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := l.AmendForwardNotionalCap("fwd-cap-cancelled", 20000); !errors.Is(err, ErrForwardNotBooked) {
		t.Errorf("cancelled: err = %v, want ErrForwardNotBooked", err)
	}
	// Lapsed: persisted as cancelled/expired by an explicit sweep,
	// and the amendment reports expired, never reviving it.
	mustBookForwardLocked(t, l, forwardBooking("fwd-cap-lapsed", now.Add(time.Hour)), now)
	if _, err := l.SetForwardSettlementGracePeriod(10 * time.Minute); err != nil {
		t.Fatalf("SetForwardSettlementGracePeriod: %v", err)
	}
	if expired := l.ExpireForwards(now.Add(2 * time.Hour)); expired != 1 {
		t.Fatalf("ExpireForwards: expired = %d, want 1", expired)
	}
	if _, err := l.AmendForwardNotionalCap("fwd-cap-lapsed", 20000); !errors.Is(err, ErrForwardExpired) {
		t.Errorf("lapsed: err = %v, want ErrForwardExpired", err)
	}
	stored, ok := l.Forward("fwd-cap-lapsed")
	if !ok || stored.Status != ForwardCancelled || stored.CancelReason != ForwardCancelExpired {
		t.Errorf("lapsed contract = %+v, %v, want cancelled/expired", stored, ok)
	}
}

// TestAmendForwardNotionalCapOnlyCapMoves: the amendment is a cap
// revision, never a re-price or a resize — every other field,
// including the booking provenance, is untouched.
func TestAmendForwardNotionalCapOnlyCapMoves(t *testing.T) {
	l := forwardTestLedger()
	now := time.Now().UTC()
	b := forwardBookingWithCap("fwd-cap-fields", now.Add(time.Hour), 20000)
	b.FXSide = "buy"
	before := mustBookForwardLocked(t, l, b, now)
	versionBefore := l.Version()
	got, err := l.AmendForwardNotionalCap("fwd-cap-fields", 12000)
	if err != nil {
		t.Fatalf("AmendForwardNotionalCap: %v", err)
	}
	if got.ID != before.ID || got.FromAccount != before.FromAccount || got.ToAccount != before.ToAccount ||
		got.FromCurrency != before.FromCurrency || got.ToCurrency != before.ToCurrency ||
		got.RateNum != before.RateNum || got.RateDen != before.RateDen ||
		got.RateSnapshotVersion != before.RateSnapshotVersion ||
		got.NotionalCents != before.NotionalCents ||
		!got.SettleAt.Equal(before.SettleAt) ||
		got.FXSide != before.FXSide || got.Status != before.Status ||
		!got.BookedAt.Equal(before.BookedAt) || got.BookedVersion != before.BookedVersion {
		t.Errorf("amended contract = %+v, want only cap moved from %+v", got, before)
	}
	if got.NotionalCapCents != 12000 {
		t.Errorf("notional_cap_cents = %d, want 12000", got.NotionalCapCents)
	}
	if l.Version() != versionBefore {
		t.Error("version moved: amendment is off-journal")
	}
}

func TestAmendForwardNotionalCapNoop(t *testing.T) {
	dir := t.TempDir()
	al, err := NewAuditLog(dir)
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	l := New(WithAuditLog(al), WithFXAccount("fx"))
	now := time.Now().UTC()
	mustBookForwardLocked(t, l, forwardBookingWithCap("fwd-cap-noop", now.Add(time.Hour), 15000), now)
	versionBefore := l.Version()
	got, err := l.AmendForwardNotionalCap("fwd-cap-noop", 15000)
	if err != nil {
		t.Fatalf("AmendForwardNotionalCap same value: %v", err)
	}
	if got.NotionalCapCents != 15000 || got.Status != ForwardBooked {
		t.Errorf("no-op contract = %+v, want original cap booked", got)
	}
	if l.Version() != versionBefore {
		t.Error("version moved: amendment is off-journal")
	}
	if err := al.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if events := auditEventsByOp(t, dir)["fx_forward_notional_cap_amended"]; len(events) != 0 {
		t.Errorf("amend events = %d, want 0 for a no-op", len(events))
	}
}

func TestAmendForwardNotionalCapAudit(t *testing.T) {
	dir := t.TempDir()
	al, err := NewAuditLog(dir)
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	l := New(WithAuditLog(al), WithFXAccount("fx"))
	now := time.Now().UTC()
	mustBookForwardLocked(t, l, forwardBookingWithCap("fwd-cap-audit", now.Add(time.Hour), 15000), now)
	versionBefore := l.Version()
	ctx := ContextWithActor(context.Background(), "ops-alice")
	got, err := l.AmendForwardNotionalCapCtx(ctx, "fwd-cap-audit", 25000)
	if err != nil {
		t.Fatalf("AmendForwardNotionalCapCtx: %v", err)
	}
	if got.NotionalCapCents != 25000 {
		t.Errorf("notional_cap_cents = %d, want 25000", got.NotionalCapCents)
	}
	if l.Version() != versionBefore {
		t.Error("version moved: amendment is off-journal")
	}
	if err := al.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	events := auditEventsByOp(t, dir)["fx_forward_notional_cap_amended"]
	if len(events) != 1 {
		t.Fatalf("amend events = %d, want 1", len(events))
	}
	if events[0].Actor != "ops-alice" {
		t.Errorf("event actor = %q, want ops-alice", events[0].Actor)
	}
	d := events[0].Details
	if d["forward_id"] != "fwd-cap-audit" ||
		d["previous_cap_cents"] != float64(15000) ||
		d["notional_cap_cents"] != float64(25000) {
		t.Errorf("event details = %+v, want fwd-cap-audit 15000->25000", d)
	}
}

// TestAmendForwardNotionalCapSnapshotRoundTrip: the amended cap
// survives the snapshot round trip verbatim, like the amended
// notional (LG-382).
func TestAmendForwardNotionalCapSnapshotRoundTrip(t *testing.T) {
	l := forwardTestLedger()
	now := time.Now().UTC()
	mustBookForwardLocked(t, l, forwardBookingWithCap("fwd-cap-snap", now.Add(time.Hour), 15000), now)
	if _, err := l.AmendForwardNotionalCap("fwd-cap-snap", 25000); err != nil {
		t.Fatalf("AmendForwardNotionalCap: %v", err)
	}
	var buf bytes.Buffer
	if err := l.ExportSnapshot(&buf); err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	restored, err := ImportSnapshot(&buf)
	if err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}
	if !snapshotLedgersEqual(l, restored) {
		t.Fatal("snapshot round-trip diverged after amendment")
	}
	c, ok := restored.Forward("fwd-cap-snap")
	if !ok || c.NotionalCapCents != 25000 || c.Status != ForwardBooked {
		t.Errorf("restored contract = %+v, %v, want booked with cap 25000", c, ok)
	}
}
