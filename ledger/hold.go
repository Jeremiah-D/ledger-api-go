package ledger

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// Authorization holds (auth/capture), the fintech pre-authorization flow.
//
// A Hold reserves part of an account's balance without moving any money
// through the journal: while a hold is active, the account's *available*
// balance (see Available) is reduced by the held amount, but the net
// balance and the debit/credit totals are untouched. A later Capture
// settles up to the held amount as an ordinary double-entry posting from
// the held account (the cardholder) to a payee, and the un-captured
// remainder is released back to available automatically. Release drops a
// hold without settling anything.
//
// Holds are off-journal by design: they create no journal rows, no
// audit-chain links, and no ledger-version bumps (version is the
// balance-change detector; a hold changes no balance). Only Capture, which
// journals a real posting, bumps the version and appends a chain link.
//
// Hold lifecycle: active -> captured | released | expired. A hold whose
// ExpiresAt has passed is expired; expiry is lazy (see activeHoldLocked)
// plus an explicit ExpireHolds sweep for observability. Release is
// idempotent: releasing a released or expired hold is a no-op returning
// the hold as-is. Capture is single-shot: one capture consumes the hold
// (amount <= held); a second capture fails with ErrHoldNotActive.
//
// Idempotency namespaces are per operation: holds use holdKeys and
// captures use captureKeys, independent of Post's byKey namespace and of
// PostTransfer's transferKeys. The same key string used in two different
// namespaces refers to two unrelated operations — keys are only ever
// compared within their own namespace. Like the entry-level keys, hold
// and capture keys honor the ledger's idempotency TTL (see
// WithIdempotencyTTL): after the TTL elapses, reposting a key books a
// brand-new hold or capture.
//
// Risk-control interplay:
//   - Frozen accounts cannot create holds and cannot be capture legs
//     (ErrAccountFrozen), mirroring Post. The frozen check runs after the
//     idempotency replay check, so a replay books nothing new and never
//     fails on a freeze. Release is exempt: it frees reserved funds
//     instead of moving money, so a frozen account can still release —
//     stranding reserved funds behind a freeze would turn a risk control
//     into a funds-availability incident.
//   - Holds consume *available* balance: Hold is rejected with
//     ErrInsufficientAvailableFunds when balance - active held < amount.
//     For overdraft-protected accounts this is also the overdraft guard —
//     their balance can never go below zero, so the available check
//     subsumes it. Unprotected accounts may carry negative balances (the
//     sign convention), in which case any positive hold fails the
//     available check.
//   - A live maximum hold duration (see SetMaxHoldDuration, LG-312)
//     caps how far in the future a new hold's ExpiresAt may lie:
//     ExpiresAt strictly after now + max is rejected with
//     ErrHoldExceedsMaxDuration (422). The cap runs after the
//     idempotency replay check — a replay reserves nothing new, so
//     it must not fail on a cap that landed after the original
//     hold — and before the available-funds check, so a rejected
//     hold never reserves anything. The dispute freeze hold is
//     exempt (holdLockedUncapped): its fixed 120-day TTL is a
//     risk-control freeze, and capping it would block dispute
//     raising outright.
//   - Captures are ordinary double-entry postings from the held account
//     (the payer) to the payee: they run the same frozen and overdraft
//     checks as Post. Note the reservation is advisory, not a balance
//     lock: a concurrent posting can move the held account's balance
//     between the hold and the capture, so a capture on a protected
//     account whose balance dropped below the capture amount is rejected
//     with ErrAccountOverdraft even though the hold was valid when
//     placed. Holds reserve available funds; they do not escrow them.

// Hold statuses. A hold is active only while its status is active and its
// ExpiresAt is in the future; every other combination is terminal.
const (
	HoldStatusActive   = "active"
	HoldStatusCaptured = "captured"
	HoldStatusReleased = "released"
	HoldStatusExpired  = "expired"
)

// Validation and state errors returned by the hold APIs.
var (
	ErrEmptyHoldID           = errors.New("ledger: hold ID must not be empty")
	ErrEmptyHoldAccount      = errors.New("ledger: hold account must not be empty")
	ErrHoldNonPositiveAmount = errors.New("ledger: hold amount must be greater than zero")
	// ErrHoldMissingExpiry is returned when a hold carries no ExpiresAt.
	// Authorizations are always time-bound; an open-ended hold would
	// strand available funds forever.
	ErrHoldMissingExpiry = errors.New("ledger: hold must carry an expiry time")
	// ErrInsufficientAvailableFunds is returned by Hold when the account's
	// available balance (net balance minus active holds) cannot cover the
	// hold amount. It is a 422-class semantic rejection: the request is
	// well-formed, the funds just are not there.
	ErrInsufficientAvailableFunds = errors.New("ledger: insufficient available funds for hold")
	// ErrHoldNotFound is returned by Release and Capture for an unknown
	// hold ID.
	ErrHoldNotFound = errors.New("ledger: hold not found")
	// ErrHoldNotActive is returned by Capture when the hold is already
	// captured or released. Captures are single-shot: one capture
	// consumes the hold.
	ErrHoldNotActive = errors.New("ledger: hold is not active")
	// ErrHoldExpired is returned by Capture when the hold's ExpiresAt has
	// passed. Expired authorizations cannot be settled; the merchant must
	// re-authorize.
	ErrHoldExpired = errors.New("ledger: hold has expired")
	// ErrCaptureExceedsHold is returned by Capture when the capture
	// amount is larger than the held amount.
	ErrCaptureExceedsHold       = errors.New("ledger: capture amount exceeds held amount")
	ErrEmptyCaptureID           = errors.New("ledger: capture ID must not be empty")
	ErrEmptyCaptureHoldID       = errors.New("ledger: capture hold ID must not be empty")
	ErrEmptyCaptureToAccount    = errors.New("ledger: capture payee account must not be empty")
	ErrCaptureNonPositiveAmount = errors.New("ledger: capture amount must be greater than zero")
	ErrCaptureSameAccount       = errors.New("ledger: capture payee and held account must differ")
	// ErrCaptureIDConflict is returned when the capture ID is already
	// used as a journal entry ID (captures journal their settlement
	// entry under the capture ID, so the namespaces must not collide).
	ErrCaptureIDConflict = errors.New("ledger: capture ID already used as a journal entry ID")
	// ErrInvalidHoldStatus is returned by HoldsByStatus when the
	// status is not one of active, captured, released, or expired.
	// It is a 400-class error: an unknown lifecycle state is a bad
	// filter, never an empty list.
	ErrInvalidHoldStatus = errors.New("ledger: invalid hold status")
)

// Hold is one funds-authorization reservation on an account.
//
// Currency follows the JournalEntry convention: empty normalizes to the
// default currency, anything else must be a 3-letter uppercase ISO 4217
// code, and the hold only ever touches that currency's available balance.
// Status is one of active/captured/released/expired; ExpiresAt is
// exclusive — the hold is expired once now >= ExpiresAt.
type Hold struct {
	ID             string    `json:"id"`
	Account        AccountID `json:"account"`
	AmountCents    int64     `json:"amount_cents"`
	Currency       string    `json:"currency"`
	ExpiresAt      time.Time `json:"expires_at"`
	CreatedAt      time.Time `json:"created_at"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	Status         string    `json:"status"`
	// CapturedCents tracks the cumulative cents settled out of the hold
	// by partial captures (see CapturePartial in hold_partial.go). A
	// hold whose CapturedCents reaches AmountCents is fully settled and
	// moves to the captured state; below that it stays active with the
	// remainder still reserving available funds. Zero for holds created
	// before partial captures existed — every legacy hold behaves
	// exactly as before.
	CapturedCents int64 `json:"captured_cents,omitempty"`
}

// Capture settles part of an authorization hold as a real money movement:
// AmountCents moves from the held account (the payer) to To (the payee),
// and the un-captured remainder of the hold is released automatically.
// The settlement is booked as a single double-entry journal entry under
// ID (DebitAccount = To, CreditAccount = the hold's account).
type Capture struct {
	ID             string    `json:"id"`
	HoldID         string    `json:"hold_id"`
	To             AccountID `json:"to_account"`
	AmountCents    int64     `json:"amount_cents"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	// ExternalRef is the caller's external business reference for the
	// capture (see JournalEntry.ExternalRef): it is stamped on the
	// settlement journal entry. At most 64 UTF-8 characters (see
	// ErrExternalRefTooLong); a reference already journaled is rejected
	// with ErrDuplicateExternalRef.
	ExternalRef string    `json:"external_ref,omitempty"`
	// Attachments are caller-supplied evidence references for the
	// capture (see JournalEntry.Attachments): they are stamped on the
	// settlement journal entry, like the external reference.
	Attachments []string  `json:"attachments,omitempty"`
	// Metadata is caller-supplied structured metadata for the capture
	// (see JournalEntry.Metadata): it is stamped on the settlement
	// journal entry, like the external reference and the attachments.
	Metadata    map[string]string `json:"metadata,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// CaptureReceipt reports what Capture committed.
//
// Entry is the journaled settlement posting. ReleasedCents is the
// un-captured remainder of the hold, released back to available funds by
// this capture. Duplicate replays return the original receipt with
// Duplicate == true and book nothing new.
type CaptureReceipt struct {
	CaptureID     string       `json:"capture_id"`
	HoldID        string       `json:"hold_id"`
	Entry         JournalEntry `json:"entry"`
	CapturedCents int64        `json:"captured_cents"`
	ReleasedCents int64        `json:"released_cents"`
	Duplicate     bool         `json:"duplicate"`
	// RuleLegs discloses the automatic posting-rule legs the capture
	// booked (see ledger/posting_rules.go). Nil when no rule fired.
	// Idempotent replays return the original receipt with the same
	// disclosure.
	RuleLegs []PostingRuleLegInfo `json:"rule_legs,omitempty"`
}

// Hold reserves AmountCents of the account's available funds until
// ExpiresAt.
//
// Validation runs first (non-empty ID and account, positive amount, valid
// currency, non-zero ExpiresAt), then the idempotency replay check on the
// hold namespace (a replay returns the original hold with duplicate ==
// true and reserves nothing new), then the frozen check, then the
// maximum-hold-duration check (LG-312: ExpiresAt strictly after now +
// the live cap is rejected with ErrHoldExceedsMaxDuration), then the
// available-funds check: the hold is rejected with
// ErrInsufficientAvailableFunds when balance - active held < amount. The
// comparison is overflow-safe (see coversCents): a required total that
// does not fit in int64 can never be covered by any balance.
//
// A hold whose ExpiresAt is already in the past is accepted but born
// expired: it reserves nothing and counts as expired everywhere. A zero
// CreatedAt is filled with the current time.
//
// The commit is atomic under the write lock: the hold row, its
// idempotency index entry, and the per-account hold index land together
// after all checks passed. Holds bump neither the ledger version nor the
// audit chain — they are off-journal reservations, not postings.
func (l *Ledger) Hold(h Hold) (held Hold, duplicate bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.holdLocked(h)
}

// holdLocked is the shared implementation of Hold: see its doc comment
// for the full contract. Callers must hold l.mu (the write lock).
// Internal callers with an operator-chosen expiry (notably
// SubmitMultisigOperation, multisig.go) go through here and are
// capped; the dispute freeze hold uses holdLockedUncapped instead.
func (l *Ledger) holdLocked(h Hold) (held Hold, duplicate bool, err error) {
	return l.holdLockedCapped(h, true)
}

// holdLockedUncapped is holdLocked with the maximum-hold-duration cap
// (LG-312) switched off. It exists for the dispute freeze hold only:
// RaiseDispute (dispute.go) places a fixed 120-day risk-control
// freeze, and capping it would make dispute raising fail the moment
// an operator set a cap shorter than 120 days. The dispute
// lifecycle (resolve/expire) bounds the freeze instead, so the cap
// buys nothing there and can only break the flow. Every other
// internal caller (notably SubmitMultisigOperation, whose expiry is
// operator-chosen) goes through holdLocked and is capped.
func (l *Ledger) holdLockedUncapped(h Hold) (held Hold, duplicate bool, err error) {
	return l.holdLockedCapped(h, false)
}

// holdLockedCapped is the shared implementation of Hold and
// holdLockedUncapped: enforceCap selects whether the LG-312
// maximum-hold-duration check runs. Callers must hold l.mu (the
// write lock).
func (l *Ledger) holdLockedCapped(h Hold, enforceCap bool) (held Hold, duplicate bool, err error) {
	if h.ID == "" {
		return Hold{}, false, ErrEmptyHoldID
	}
	if h.Account == "" {
		return Hold{}, false, ErrEmptyHoldAccount
	}
	if h.AmountCents <= 0 {
		return Hold{}, false, ErrHoldNonPositiveAmount
	}
	currency, err := normalizeCurrency(h.Currency)
	if err != nil {
		return Hold{}, false, err
	}
	h.Currency = currency
	if h.ExpiresAt.IsZero() {
		return Hold{}, false, ErrHoldMissingExpiry
	}

	if h.IdempotencyKey != "" {
		if id, ok := l.holdKeys[h.IdempotencyKey]; ok {
			return l.holds[id], true, nil
		}
	}

	// A frozen account cannot take on new reservations. The check runs
	// after the replay check for the same reason as in Post: a replay
	// reserves nothing new, so it must not fail on a freeze that landed
	// after the original hold. Expired timed freezes release lazily
	// before the frozen gate, like in Post (see FreezeUntil).
	l.releaseExpiredFreezesLocked(time.Now(), "write_path")
	if l.closedLocked(h.Account) {
		return Hold{}, false, ErrAccountClosed
	}
	if l.frozenLocked(h.Account) {
		return Hold{}, false, ErrAccountFrozen
	}
	if l.suspendedLocked(h.Account) {
		return Hold{}, false, ErrAccountSuspended
	}

	// The maximum-hold-duration cap (LG-312): a hold whose expiry
	// lies strictly after now + the live cap is rejected. The check
	// runs after the replay and frozen gates — a replay reserves
	// nothing new, so it must not fail on a cap that landed after
	// the original hold — and before the available-funds check, so
	// a rejected hold never reserves anything. The boundary is
	// inclusive: ExpiresAt exactly at now + max is admitted. The
	// same now feeds the born-expired reading below, so the cap
	// decision and the expiry decision can never disagree about
	// "now". Dispute freeze holds bypass this check entirely (see
	// holdLockedUncapped).
	now := time.Now()
	if enforceCap && l.maxHoldDuration > 0 && h.ExpiresAt.After(now.Add(l.maxHoldDuration)) {
		return Hold{}, false, ErrHoldExceedsMaxDuration
	}

	// Holds consume available funds, not raw balance: balance - active
	// held must cover the amount. For overdraft-protected accounts this
	// check also guards the zero floor (their balance can never go
	// below zero), so no separate overdraft check is needed here.
	key := accountCurrency{account: h.Account, currency: h.Currency}
	if !coversCents(l.balances[key], l.heldLocked(h.Account, h.Currency, now), h.AmountCents) {
		return Hold{}, false, ErrInsufficientAvailableFunds
	}

	if h.CreatedAt.IsZero() {
		h.CreatedAt = now
	}
	h.Status = HoldStatusActive

	l.maybePruneIdempotencyKeys(now)
	l.holds[h.ID] = h
	l.holdsByAccount[h.Account] = append(l.holdsByAccount[h.Account], h.ID)
	if h.IdempotencyKey != "" {
		l.holdKeys[h.IdempotencyKey] = h.ID
	}
	l.emitAudit(AuditEvent{
		Op:            "hold",
		Actor:         "Hold",
		TraceID:       h.ID,
		VersionBefore: l.version,
		VersionAfter:  l.version,
		Accounts:      []AccountID{h.Account},
		Details: map[string]any{
			"amount_cents": h.AmountCents,
			"currency":     h.Currency,
			"expires_at":   h.ExpiresAt.UTC().Format(time.RFC3339),
		},
	})
	// Domain outbox: the hold is a domain fact even though it books no
	// journal row (holds are off-journal by design).
	l.emitOutboxLocked(OutboxEvent{
		Type:        OutboxHoldCreated,
		Account:     h.Account,
		AmountCents: h.AmountCents,
		Currency:    h.Currency,
		Details: map[string]any{
			"hold_id":    h.ID,
			"expires_at": h.ExpiresAt.UTC().Format(time.RFC3339),
		},
	})

	return h, false, nil
}

// coversCents reports whether balance covers need on top of already
// reserved cents: balance >= reserved + need. The sum is computed with
// addCents, so a required total that overflows int64 reports false — no
// int64 balance could cover it — instead of wrapping around.
func coversCents(balance, reserved, need int64) bool {
	total, ok := addCents(reserved, need)
	if !ok {
		return false
	}
	return balance >= total
}

// activeHoldLocked reports whether the hold is currently active: its
// status is active and its ExpiresAt is still in the future. Expired
// holds count as inactive even before ExpireHolds sweeps them — expiry is
// lazy by predicate, the sweep only marks the rows for observability.
// Callers must hold l.mu.
func activeHoldLocked(h Hold, now time.Time) bool {
	return h.Status == HoldStatusActive && now.Before(h.ExpiresAt)
}

// heldRemainingLocked reports the cents a hold still reserves from
// available funds: the original hold amount minus whatever partial
// captures already settled (see hold_partial.go). Holds created before
// partial captures existed carry CapturedCents == 0, so their remaining
// is the full amount. Callers must hold l.mu.
func heldRemainingLocked(h Hold) int64 {
	return h.AmountCents - h.CapturedCents
}

// heldLocked sums the active holds on (account, currency) at now.
// Callers must hold l.mu; the read lock suffices because nothing is
// mutated.
func (l *Ledger) heldLocked(a AccountID, currency string, now time.Time) int64 {
	var total int64
	for _, id := range l.holdsByAccount[a] {
		if h := l.holds[id]; h.Currency == currency && activeHoldLocked(h, now) {
			// Only the un-settled remainder still reserves funds:
			// a partial capture already moved its cents through the
			// journal, so counting the full hold amount would
			// double-count the reservation.
			total += heldRemainingLocked(h)
		}
	}
	return total
}

// AvailableIn returns the account's available funds (in cents) in the
// given currency: net balance minus active authorization holds minus
// funds frozen by pending transfer reviews (see review.go — a pending
// review deducts its frozen outflow exactly like a hold) minus active
// term-deposit principals (see termdeposit.go — a term deposit locks
// its principal off-journal, like a hold) minus the partially frozen
// amount (see partial_freeze.go — an account-level amount freeze).
// Each reservation source deducts exactly once: a hold and a partial
// freeze are distinct reservations, so their sum deducts, but a
// partial freeze is never also recorded as a hold and therefore
// never deducted twice for itself. Expired holds and lapsed reviews
// count as inactive even before their sweeps; matured and
// early-withdrawn term deposits release their locks. An empty
// currency means the default currency. Unknown accounts report zero.
func (l *Ledger) AvailableIn(a AccountID, currency string) int64 {
	if currency == "" {
		currency = DefaultCurrency
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	now := time.Now()
	return l.balances[accountCurrency{account: a, currency: currency}] -
		l.heldLocked(a, currency, now) - l.reviewHeldLocked(a, currency, now) -
		l.termLockedLocked(a, currency, now) - l.partialFrozenLocked(a, currency)
}

// Available returns the account's available funds (in cents) in the
// default currency: net balance minus active authorization holds minus
// funds frozen by pending transfer reviews minus active term-deposit
// principals minus the partially frozen amount. See AvailableIn.
func (l *Ledger) Available(a AccountID) int64 {
	return l.AvailableIn(a, DefaultCurrency)
}

// GetHold returns the hold with the given ID, or false when no such hold
// exists. The returned hold's Status reflects its lifecycle state; use
// ExpireHolds to mark expired holds explicitly (reads treat them as
// expired regardless).
func (l *Ledger) GetHold(id string) (Hold, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	h, ok := l.holds[id]
	return h, ok
}

// ListHolds returns every authorization hold sorted by ID (LG-556):
// the operator inventory of pre-authorization reservations — how much
// is frozen, on which accounts, and which holds are still active —
// without knowing each hold ID up front. Rows are copies (Hold is a
// plain value, so a copy shares nothing with the registry). An active
// hold whose ExpiresAt has passed reads as expired in the copy —
// expiry is lazy by predicate, exactly as activeHoldLocked and
// ExpireHoldsAt treat it (expired once now >= ExpiresAt). The
// normalization is copy-only: the stored record is never mutated by a
// read, so the sweep (ExpireHolds) still owns the real transition,
// its audit event, and its outbox events. GetHold, by contrast,
// returns the stored status verbatim; the list view is the operator
// inventory, so it reports the effective status. The empty registry
// is a non-nil empty slice. Read-only: it never captures, releases,
// or expires anything and emits no audit event.
func (l *Ledger) ListHolds() []Hold {
	l.mu.RLock()
	defer l.mu.RUnlock()
	now := time.Now()
	out := make([]Hold, 0, len(l.holds))
	for _, h := range l.holds {
		if h.Status == HoldStatusActive && !now.Before(h.ExpiresAt) {
			h.Status = HoldStatusExpired
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// HoldsByStatus returns the holds in one lifecycle state (LG-556):
// the status-filtered half of the ListHolds view, for the operator
// queues — active reservations still holding funds, captured settled,
// released dropped, expired lapsed — without paging the full registry
// client-side. The ID order, copies, lazy-expiry normalization (an
// active hold past its ExpiresAt matches expired, not active), and
// non-nil empty slice are ListHolds' — this only adds the status
// predicate. An unknown status string (including the empty string,
// which is not a status — callers wanting the full list use
// ListHolds) is ErrInvalidHoldStatus, 400-class at the HTTP layer;
// the match is exact and case-sensitive.
func (l *Ledger) HoldsByStatus(status string) ([]Hold, error) {
	switch status {
	case HoldStatusActive, HoldStatusCaptured, HoldStatusReleased, HoldStatusExpired:
	default:
		return nil, fmt.Errorf("%w: %q (want active, captured, released, or expired)", ErrInvalidHoldStatus, status)
	}
	all := l.ListHolds()
	out := make([]Hold, 0, len(all))
	for _, h := range all {
		if h.Status == status {
			out = append(out, h)
		}
	}
	return out, nil
}

// HoldsByAccount returns the holds placed on exactly account
// (LG-556): the per-account half of the ListHolds view, for pulling
// one cardholder's reservations across lifecycle states without
// paging the full registry client-side. The match is an exact,
// case-sensitive comparison against the hold's Account — an internal
// AccountID, so no normalization applies. The ID order, copies,
// lazy-expiry normalization, and non-nil empty slice are ListHolds'
// — this only adds the account predicate. An unknown account is an
// empty, non-nil slice, never an error.
func (l *Ledger) HoldsByAccount(account string) []Hold {
	all := l.ListHolds()
	out := make([]Hold, 0, len(all))
	for _, h := range all {
		if string(h.Account) == account {
			out = append(out, h)
		}
	}
	return out
}

// Release drops the hold with the given ID without settling anything,
// returning its reserved funds to available. Release is idempotent: a
// hold that is already released or expired returns as-is with no error,
// and an unknown ID fails with ErrHoldNotFound. A frozen account may
// still release — releasing frees funds rather than moving money.
func (l *Ledger) Release(id string) (Hold, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.releaseLocked(id)
}

// releaseLocked is the shared implementation of Release: see its doc
// comment for the full contract. Callers must hold l.mu (the write
// lock). ResolveDispute (see dispute.go) releases the dispute's freeze
// hold through here inside the resolution's atomic commit.
func (l *Ledger) releaseLocked(id string) (Hold, error) {
	h, ok := l.holds[id]
	if !ok {
		return Hold{}, ErrHoldNotFound
	}
	if h.Status == HoldStatusReleased || h.Status == HoldStatusExpired {
		return h, nil
	}
	if h.Status == HoldStatusCaptured {
		return h, nil
	}
	h.Status = HoldStatusReleased
	l.holds[id] = h
	// Only an actual state transition is audited: replays and releases
	// of already-terminal holds book nothing and stay silent.
	l.emitAudit(AuditEvent{
		Op:            "hold_release",
		Actor:         "Release",
		TraceID:       id,
		VersionBefore: l.version,
		VersionAfter:  l.version,
		Accounts:      []AccountID{h.Account},
		Details: map[string]any{
			"amount_cents": h.AmountCents,
			"currency":     h.Currency,
		},
	})
	l.emitOutboxLocked(OutboxEvent{
		Type:        OutboxHoldReleased,
		Account:     h.Account,
		AmountCents: h.AmountCents,
		Currency:    h.Currency,
		Details:     map[string]any{"hold_id": id},
	})
	return h, nil
}

// ExpireHolds marks every hold whose ExpiresAt has passed as expired and
// returns how many were marked. Expired holds were already inactive for
// available-balance purposes (expiry is lazy by predicate); the sweep
// exists so operators and the reconcile report can observe which holds
// lapsed. It never touches active, captured, or released holds, and it
// does not bump the ledger version.
func (l *Ledger) ExpireHolds() int {
	return l.ExpireHoldsAt(time.Now())
}

// ExpireHoldsAt is ExpireHolds with a caller-supplied timestamp, so tests
// can pin expiry deterministically.
func (l *Ledger) ExpireHoldsAt(now time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	marked := 0
	var expired []Hold
	for id, h := range l.holds {
		if h.Status == HoldStatusActive && !now.Before(h.ExpiresAt) {
			h.Status = HoldStatusExpired
			l.holds[id] = h
			marked++
			expired = append(expired, h)
		}
	}
	// A sweep that expires nothing emits no event: the background
	// sweeper ticks on a timer, and zero-expire ticks would drown the
	// audit trail in noise.
	if marked > 0 {
		l.emitAudit(AuditEvent{
			Op:            "hold_expire",
			Actor:         "ExpireHolds",
			TraceID:       fmt.Sprintf("hold-expire@%d", l.version),
			VersionBefore: l.version,
			VersionAfter:  l.version,
			Details: map[string]any{
				"expired": marked,
			},
		})
		// Domain outbox: unlike the batched audit event, the outbox
		// gets one hold_expired per hold — downstream consumers track
		// holds individually.
		for _, h := range expired {
			l.emitOutboxLocked(OutboxEvent{
				Type:        OutboxHoldExpired,
				Account:     h.Account,
				AmountCents: h.AmountCents,
				Currency:    h.Currency,
				Details:     map[string]any{"hold_id": h.ID},
			})
		}
	}
	return marked
}

// Capture settles up to the held amount as a real money movement and
// consumes the hold.
//
// The risk checks mirror Post and run in the same order, except the
// sanctions/denylist screen: field validation first, then the hold lookup
// (the screen needs the hold's account — holds are never deleted, so a
// genuine replay's hold is always found), then the denylist screen on both
// settlement legs (see ErrAccountDenied: screening runs before the replay
// check, so a denied capture leaves no idempotency trace), then the
// idempotency replay check on the capture namespace (a replay returns the
// original receipt with Duplicate == true and books nothing new — the
// replay succeeds even if the hold has since been frozen), then the hold
// state checks (unknown -> ErrHoldNotFound, captured/released ->
// ErrHoldNotActive, expired -> ErrHoldExpired, amount above the held amount
// -> ErrCaptureExceedsHold), then the capture-ID conflict check, then the
// frozen check on both settlement legs, then the overdraft check on the
// held (payer) account.
//
// The commit is atomic under the write lock: the settlement journal entry
// (DebitAccount = To, CreditAccount = the hold's account, in the hold's
// currency — captures never cross currencies), the hold's transition to
// captured, and the capture idempotency index entry land together. The
// un-captured remainder (held - captured) is released implicitly: a
// captured hold no longer counts toward available funds. Unlike Hold and
// Release, Capture journals a real posting, so it bumps the ledger
// version and appends one audit-chain link, exactly like Post.
//
// Note the reservation is advisory: a posting concurrent with the hold
// can move the held account's balance before the capture lands. The
// capture is an ordinary double-entry posting subject to the same frozen
// and overdraft checks as Post — it does not re-verify that the held
// amount is still covered by available funds.
func (l *Ledger) Capture(c Capture) (CaptureReceipt, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if c.ID == "" {
		return CaptureReceipt{}, ErrEmptyCaptureID
	}
	if c.HoldID == "" {
		return CaptureReceipt{}, ErrEmptyCaptureHoldID
	}
	if c.To == "" {
		return CaptureReceipt{}, ErrEmptyCaptureToAccount
	}
	if c.AmountCents <= 0 {
		return CaptureReceipt{}, ErrCaptureNonPositiveAmount
	}
	// The external reference is field validation, like the amount: a
	// reference longer than maxExternalRefRunes UTF-8 characters is
	// rejected before anything is recorded.
	if err := checkExternalRefLength(c.ExternalRef); err != nil {
		return CaptureReceipt{}, err
	}
	// Attachments are field validation, like the external reference:
	// more than maxAttachments entries, a non-https URI, or a URI
	// longer than maxAttachmentRunes characters is rejected before
	// anything is recorded.
	if err := checkAttachments(c.Attachments); err != nil {
		return CaptureReceipt{}, err
	}
	// Metadata is field validation, like the attachments: more than
	// maxMetadataPairs pairs, a key outside the tag-segment charset, or
	// a value longer than maxMetadataValueRunes UTF-8 characters is
	// rejected before anything is recorded.
	if err := checkMetadata(c.Metadata); err != nil {
		return CaptureReceipt{}, err
	}

	// The hold is looked up before the idempotency replay check: the
	// sanctions/denylist screen below needs the hold's account (the
	// payer leg), and screening runs before replay by design — a denied
	// capture leaves no idempotency trace (see ErrAccountDenied). Holds
	// are never deleted, so a genuine replay's hold is always found and
	// the replay check below still returns its receipt.
	h, ok := l.holds[c.HoldID]
	if !ok {
		return CaptureReceipt{}, ErrHoldNotFound
	}

	// Sanctions/denylist screening (see denylist.go): the hold's account	// (payer) and the capture target (payee) are screened before the
	// idempotency replay check — a hit rejects the capture and the
	// attempt is audited as "denylist_rejected".
	if acct, entry, denied := l.denylistRejectedLocked(h.Account, c.To); denied {
		return CaptureReceipt{}, l.deniedRejectionLocked("Capture", c.HoldID, acct, entry, []AccountID{h.Account, c.To})
	}

	if c.IdempotencyKey != "" {
		if r, ok := l.captureKeys[c.IdempotencyKey]; ok {
			r.Duplicate = true
			return r, nil
		}
	}

	now := time.Now()
	if h.Status == HoldStatusCaptured || h.Status == HoldStatusReleased {
		return CaptureReceipt{}, ErrHoldNotActive
	}
	if !now.Before(h.ExpiresAt) {
		return CaptureReceipt{}, ErrHoldExpired
	}
	if c.To == h.Account {
		return CaptureReceipt{}, ErrCaptureSameAccount
	}
	// The capture amount is bounded by the hold's *remaining* cents,
	// not the original hold amount: a full capture after partial
	// captures (see hold_partial.go) may only settle what is left.
	// Holds without partial captures carry CapturedCents == 0, so this
	// is exactly the old check for them.
	if c.AmountCents > heldRemainingLocked(h) {
		return CaptureReceipt{}, ErrCaptureExceedsHold
	}
	if _, exists := l.entries[c.ID]; exists {
		return CaptureReceipt{}, ErrCaptureIDConflict
	}
	// External-reference uniqueness, like in Post: after the
	// idempotency replay check (a replay returns the original receipt
	// without consulting the reference index), before anything books.
	if c.ExternalRef != "" {
		if owner, taken := l.byRef[c.ExternalRef]; taken {
			return CaptureReceipt{}, fmt.Errorf("%w: reference %q already journaled on entry %q", ErrDuplicateExternalRef, c.ExternalRef, owner)
		}
	}

	if l.closedLocked(h.Account) || l.closedLocked(c.To) {
		return CaptureReceipt{}, ErrAccountClosed
	}
	if l.frozenLocked(h.Account) || l.frozenLocked(c.To) {
		return CaptureReceipt{}, ErrAccountFrozen
	}
	if l.suspendedLocked(h.Account) || l.suspendedLocked(c.To) {
		return CaptureReceipt{}, ErrAccountSuspended
	}

	entry := JournalEntry{
		ID:            c.ID,
		DebitAccount:  c.To,
		CreditAccount: h.Account,
		AmountCents:   c.AmountCents,
		Currency:      h.Currency,
		ExternalRef:   c.ExternalRef,
		Attachments:   c.Attachments,
		Metadata:      c.Metadata,
		CreatedAt:     c.CreatedAt,
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	}
	// Overdraft protection guards the payer's settlement posting, exactly
	// like Post: a capture that would take a protected held account below
	// zero is rejected. The comparison never subtracts, so it cannot
	// overflow (see overdraft.go).
	if err := l.overdraftRejectedLocked(entry); err != nil {
		return CaptureReceipt{}, err
	}

	// Monthly spend budgets guard the hold account's settlement spend: a
	// capture that would take the account's cumulative spend for the UTC
	// calendar month above its configured budget is rejected with
	// ErrBudgetExceeded. Runs after overdraft and before the period
	// gate — a replay books nothing new, so it returned above.
	if l.budgetRejectedLocked(h.Account, h.Currency, c.AmountCents, entry.CreatedAt) {
		return CaptureReceipt{}, ErrBudgetExceeded
	}

	// The period gate is keyed on the capture entry's final timestamp
	// (see period.go): a capture posting into a closed accounting period
	// is rejected with ErrPeriodClosed. It runs after the idempotency
	// replay check above, so replaying a capture key posted before the
	// period closed returns the original receipt.
	if err := l.periodRejectedLocked(entry.CreatedAt); err != nil {
		return CaptureReceipt{}, err
	}

	l.maybePruneIdempotencyKeys(now)
	l.maybePruneMonthlySpendLocked(now)
	versionBefore := l.version
	// Automatic posting rules (see posting_rules.go): captures that
	// match an installed rule append their derived legs to the commit.
	// Evaluated after every gate and before the first mutation, so a
	// failing rule leg rejects the whole capture with nothing
	// recorded. The rule context is the hold's account (payer) and the
	// capture target (payee), in the hold's currency.
	ruleLegs, ruleLegInfos, err := l.resolvePostingRuleLegsLocked(postingRuleContext{
		kind:        PostingEventCapture,
		payer:       h.Account,
		payee:       c.To,
		amountCents: c.AmountCents,
		currency:    h.Currency,
		triggerID:   c.ID,
	}, entry.CreatedAt)
	if err != nil {
		return CaptureReceipt{}, err
	}
	entries := append([]JournalEntry{entry}, ruleLegs...)
	// Pre-commit balance snapshot for the opt-in balance-change hook
	// (see balance_hook.go): nil when no hook is registered.
	hookTouched := touchedAccounts(entries)
	hookOld := l.balanceSnapshotLocked(hookTouched)
	for _, e := range entries {
		l.commitEntryLocked(e)
	}
	l.addMonthlySpendLocked(h.Account, h.Currency, c.AmountCents, entry.CreatedAt)
	l.countPostingRuleLegsLocked(ruleLegInfos)
	h.Status = HoldStatusCaptured
	l.holds[c.HoldID] = h

	receipt := CaptureReceipt{
		CaptureID:     c.ID,
		HoldID:        c.HoldID,
		Entry:         entry,
		CapturedCents: c.AmountCents,
		// The released remainder is what the hold still reserved
		// before this capture: with partial captures on the hold that
		// is the post-partial remainder, not the original hold amount.
		ReleasedCents: heldRemainingLocked(h) - c.AmountCents,
		RuleLegs:      ruleLegInfos,
	}
	if c.IdempotencyKey != "" {
		l.captureKeys[c.IdempotencyKey] = receipt
	}
	// Low-balance alert evaluation: strictly after the atomic commit
	// zone, read-only (see low_balance.go). Advisory only.
	l.evaluateBalanceWatchesLocked(touchedAccounts(entries), c.HoldID, "Capture")
	captureDetails := map[string]any{
		"captured_cents": entry.AmountCents,
		"released_cents": receipt.ReleasedCents,
		"currency":       h.Currency,
	}
	if len(ruleLegInfos) > 0 {
		// The automatic posting-rule legs enter the structured
		// audit (see posting_rules.go).
		captureDetails["posting_rule_legs"] = postingRuleDetails(ruleLegInfos)
	}
	captureEntryIDs := make([]string, 0, len(entries))
	for _, e := range entries {
		captureEntryIDs = append(captureEntryIDs, e.ID)
	}
	l.emitAudit(AuditEvent{
		Op:            "hold_capture",
		Actor:         "Capture",
		TraceID:       c.HoldID,
		VersionBefore: versionBefore,
		VersionAfter:  l.version,
		EntryIDs:      captureEntryIDs,
		Accounts:      []AccountID{h.Account, c.To},
		Details:       captureDetails,
	})
	// Domain outbox: the capture settles money — one entry_posted for
	// the settlement leg and its rule legs, then the hold_captured
	// envelope.
	l.emitOutboxEntriesLocked(entries)
	l.emitOutboxLocked(OutboxEvent{
		Type:        OutboxHoldCaptured,
		Account:     h.Account,
		EntryID:     entry.ID,
		AmountCents: entry.AmountCents,
		Currency:    h.Currency,
		Details: map[string]any{
			"hold_id":        c.HoldID,
			"to":             string(c.To),
			"captured_cents": entry.AmountCents,
			"released_cents": receipt.ReleasedCents,
		},
	})
	// Balance-change notification: strictly after the atomic commit
	// zone, advisory only — async dispatch, hook failures isolated.
	l.fireBalanceHooksLocked(hookTouched, hookOld, c.HoldID)

	return receipt, nil
}

// pruneHoldKeysLocked evicts hold and capture idempotency keys older than
// the TTL, mirroring the entry-level key expiry: after the TTL, reposting
// a hold or capture key books a brand-new operation. The holds and the
// capture journal entries themselves are untouched — only the
// replay-detection indexes shrink. A non-positive TTL disables pruning.
// Callers must hold l.mu (the write lock; the sweep mutates the indexes).
func (l *Ledger) pruneHoldKeysLocked(now time.Time) int {
	if l.idempotencyTTL <= 0 {
		return 0
	}
	cutoff := now.Add(-l.idempotencyTTL)
	removed := 0
	for key, id := range l.holdKeys {
		if h := l.holds[id]; h.CreatedAt.Before(cutoff) {
			delete(l.holdKeys, key)
			removed++
		}
	}
	for key, r := range l.captureKeys {
		if r.Entry.CreatedAt.Before(cutoff) {
			delete(l.captureKeys, key)
			removed++
		}
	}
	// Partial-capture idempotency keys expire like the full-capture
	// ones: after the TTL, reposting the same (holdID, captureSeq)
	// books a brand-new partial capture.
	for key, r := range l.partialCaptureKeys {
		if r.Entry.CreatedAt.Before(cutoff) {
			delete(l.partialCaptureKeys, key)
			removed++
		}
	}
	return removed
}
