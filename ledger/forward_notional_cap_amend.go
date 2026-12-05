package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// FX forward notional-cap amendment (LG-509).
//
// BookForward (LG-110) nails the notional cap at booking:
// NotionalCapCents is the opt-in upper bound on the conversion
// size (0 = no cap, checked at booking in forward.go:383-387
// and re-checked at settlement in forward.go:524). AmendForward-
// Notional (LG-382) revises the notional itself but deliberately
// never moves the cap — its header says so. Today the only way
// to change the bound on a booked agreement is cancel-and-re-
// book, which drops the locked rate and the rollover window. A
// treasurer who needs to widen a hedge limit — a payment grew
// past the booked ceiling — or tighten it — risk wants a lower
// hard bound on a live contract — has no in-place revision.
// This module is that revision: the absolute-set path for a
// forward's NotionalCapCents, the forward analogue of
// AmendForwardNotional (LG-382) and AmendForwardSettleAt
// (LG-374, the same pattern, the contract's other field).
//
// Semantics, deliberately fail-closed throughout:
//
//   - The lazy expiry runs first, along cancelForwardLocked
//     (forward.go:615-655): an unknown ID fails with
//     ErrForwardNotFound; a settled or cancelled contract fails
//     with ErrForwardNotBooked; a lapsed contract — one the sweep
//     just persisted as cancelled/expired, or one a previous sweep
//     already lapsed — fails with ErrForwardExpired. The operator
//     cannot amend what already lapsed, and a lapsed contract is
//     never revived by moving its cap.
//   - The new cap must not be negative, reusing the booking gate
//     (forward.go:383): a negative cap fails with the new sentinel
//     ErrForwardNotionalCapAmendInvalid and the live cap is
//     untouched. Zero removes the cap (0 = no cap, the booking
//     convention), so removing a bound is always allowed.
//   - The new cap must not sit below the live notional: when the
//     new cap is positive and below NotionalCents, the amendment
//     fails with ErrForwardCapExceeded and the live cap is
//     untouched. A cap that already excludes the live size would
//     make the contract unsettleable at its own booked size, so
//     the floor is the notional itself — tightening to exactly
//     the notional passes, tightening below it does not. The
//     cap is a ceiling on the notional, never a floor under it.
//   - Amending to the current cap is a no-op: the recorded
//     contract is returned unchanged and no audit event fires.
//     The no-op check runs before the validity gates, so the
//     no-op rule is unconditional — a same-value amendment is not
//     an amendment at all.
//   - The amendment touches the cap and nothing else: the locked
//     rate (RateNum/RateDen) is frozen for the contract's life
//     (forward.go:23-28), and SettleAt, the counterparties, the
//     currency pair, the notional, the FXSide, and
//     BookedAt/BookedVersion are unchanged. The ledger version is
//     not bumped and no outbox event fires: amending is
//     off-journal, but a real revision is audited as
//     fx_forward_notional_cap_amended (with the previous and new
//     cap, in cents).
//   - Every live reader takes the amended cap: the notional
//     revision (LG-382) and settlement (forward.go:524) both
//     check against the live NotionalCapCents, so widening the
//     cap immediately admits a bigger notional amendment and the
//     next sweep settles against the new bound; already-settled
//     fills keep the old bound. The snapshot round trip
//     (fxForwardsSnapshotLocked, forward.go:822) carries the
//     amended cap verbatim.
//
// Orthogonality: LG-110 owns booking the forward itself (and its
// cap), LG-382 owns the notional revision (this module the cap —
// the other side of the same ceiling check), LG-374 owns the
// value-date revision (SettleAt, this module the cap), and
// LG-117 owns automatic rollover (it moves the value date, this
// module the bound). AmendForwardNotional is the pattern this
// module mirrors.

// FX forward notional-cap amendment errors.
var (
	// ErrForwardNotionalCapAmendInvalid is returned by
	// AmendForwardNotionalCap when the new cap is negative: a
	// negative cap would invert the ceiling into nonsense.
	// Zero is valid and removes the cap.
	ErrForwardNotionalCapAmendInvalid = errors.New("ledger: FX forward amended notional cap must not be negative")
)

// AmendForwardNotionalCap revises a booked forward's
// NotionalCapCents to newCapCents in place and returns the
// updated contract. The locked rate, value date, counterparties,
// currency pair, notional, FX side, and booking provenance are
// unchanged, and a failed amendment leaves the original cap
// exactly as it was. Amending to the current cap is a no-op. A
// zero cap removes the bound. Amending is off-journal — it does
// not bump the ledger version — but a real revision is audited
// as fx_forward_notional_cap_amended.
func (l *Ledger) AmendForwardNotionalCap(id string, newCapCents int64) (*FXForward, error) {
	return l.AmendForwardNotionalCapCtx(context.Background(), id, newCapCents)
}

// AmendForwardNotionalCapCtx is AmendForwardNotionalCap with
// per-call audit actor attribution (LG-73).
func (l *Ledger) AmendForwardNotionalCapCtx(ctx context.Context, id string, newCapCents int64) (*FXForward, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	// Lazy expiry first, along cancelForwardLocked: a lapsed
	// contract reports expired instead of amending.
	l.expireForwardsLocked(now)
	c, ok := l.forwards[id]
	if !ok {
		return nil, ErrForwardNotFound
	}
	if c.Status != ForwardBooked {
		// A contract the lazy sweep just lapsed (or one a previous
		// sweep lapsed) reports expired, not merely "not booked".
		if c.CancelReason == ForwardCancelExpired {
			return nil, fmt.Errorf("%w: forward %q lapsed at %s", ErrForwardExpired, id, c.SettleAt.UTC().Format(time.RFC3339))
		}
		return nil, fmt.Errorf("%w: forward %q is %s", ErrForwardNotBooked, id, c.Status)
	}
	if newCapCents == c.NotionalCapCents {
		return c.copy(), nil
	}
	if newCapCents < 0 {
		return nil, fmt.Errorf("%w: got %d", ErrForwardNotionalCapAmendInvalid, newCapCents)
	}
	if newCapCents > 0 && newCapCents < c.NotionalCents {
		return nil, fmt.Errorf("%w: cap %d is below live notional %d", ErrForwardCapExceeded, newCapCents, c.NotionalCents)
	}
	previous := c.NotionalCapCents
	c.NotionalCapCents = newCapCents
	l.emitAuditCtx(ctx, AuditEvent{
		Op:            "fx_forward_notional_cap_amended",
		Actor:         "AmendForwardNotionalCap",
		TraceID:       id,
		VersionBefore: l.version,
		VersionAfter:  l.version,
		Accounts:      []AccountID{c.FromAccount, c.ToAccount},
		Details: map[string]any{
			"forward_id":         id,
			"previous_cap_cents": previous,
			"notional_cap_cents": newCapCents,
		},
	})
	return c.copy(), nil
}
