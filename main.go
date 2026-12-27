// Command ledger-api-go serves a minimal double-entry ledger over HTTP.
// It is intentionally thin: all bookkeeping logic lives in the ledger
// package; this file only assembles the HTTP transport.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

type server struct {
	ledger *ledger.Ledger
	// tenants is the multi-tenant registry (see ledger.TenantStore):
	// the default ledger above is adopted as the default tenant, and
	// every request that names a tenant (via the /tenants/{id} path
	// prefix or the x-tenant header) resolves to that tenant's own
	// isolated ledger through ledgerFor. Background workers (hold,
	// review, schedule, freeze sweepers, snapshot backups, the
	// balance-history recorder) keep operating on the default tenant's
	// ledger: per-tenant background schedules are out of scope.
	tenants *ledger.TenantStore
	metrics *Metrics
	// maxBodyBytes is the live cap on a single request body (see
	// defaultMaxBodyBytes / maxRequestBodyBytes for the startup value).
	// It is revised in place by SetMaxBodyBytes (LG-334) instead of
	// restarting the server; maxBodyBytesMu guards it and every
	// handler reads it through the MaxBodyBytes getter.
	maxBodyBytes   int64
	maxBodyBytesMu sync.RWMutex
	// outboxStreamHeartbeatInterval is the live SSE heartbeat
	// interval on GET /events/stream (see outboxStreamHeartbeatInterval
	// for the startup value). It is revised in place by
	// SetOutboxStreamHeartbeatInterval (LG-345) instead of restarting
	// the server; outboxStreamHeartbeatIntervalMu guards it and
	// handleOutboxStream reads it through the
	// OutboxStreamHeartbeatInterval getter when it builds a new
	// stream's ticker, so a revision governs streams opened after it
	// and never touches a stream already open.
	outboxStreamHeartbeatInterval   time.Duration
	outboxStreamHeartbeatIntervalMu sync.RWMutex
	// balanceHistoryDir is the directory the balance-history recorder
	// writes to (LEDGER_BALANCE_HISTORY_DIR). Empty means unconfigured,
	// and GET /balance-history answers 404 fail-closed.
	balanceHistoryDir string
	// balanceHistoryRecorder is the background balance-history
	// recorder (LEDGER_BALANCE_HISTORY_DIR /
	// LEDGER_BALANCE_HISTORY_INTERVAL). Nil when disabled; operator
	// paths revise its sampling interval in place via
	// BalanceHistoryRecorder.SetInterval (LG-330) instead of
	// restarting the server. The recorder itself is owned by the
	// server context — the deferred Stop in main stays the only
	// teardown.
	balanceHistoryRecorder *ledger.BalanceHistoryRecorder
	// snapshotBackupDir is the directory the snapshot backup worker
	// writes to (LEDGER_SNAPSHOT_BACKUP_DIR). Empty means unconfigured,
	// and GET /snapshots/diff answers 404 fail-closed.
	snapshotBackupDir string
	// backupKeys is the parsed LEDGER_BACKUP_ENCRYPTION_KEY ring
	// (LG-77): GET /snapshots/diff decrypts encrypted backups with
	// it. Nil when no key is configured — plaintext files load fine,
	// encrypted ones fail closed.
	backupKeys map[string][32]byte
	// auditSink forwards outbox domain events to an external webhook
	// (LEDGER_AUDIT_SINK_URL). Nil when disabled; GET /metrics mirrors
	// its counters when present.
	auditSink *ledger.AuditSink
	// reportSweeper is the background report-schedule worker
	// (LEDGER_REPORT_SWEEP_INTERVAL). Nil when disabled; operator
	// paths revise its scan interval in place via
	// ReportSweeper.SetInterval (LG-316) instead of restarting the
	// server. The sweeper itself is owned by the server context —
	// the deferred Stop in main stays the only teardown.
	reportSweeper *ledger.ReportSweeper
	// scheduleSweeper is the background transfer-schedule worker
	// (LEDGER_SCHEDULE_SWEEP_INTERVAL). Nil when disabled; operator
	// paths revise its scan interval in place via
	// ScheduleSweeper.SetInterval (LG-317) instead of restarting
	// the server. The sweeper itself is owned by the server
	// context — the deferred Stop in main stays the only teardown.
	scheduleSweeper *ledger.ScheduleSweeper
	// holdSweeper is the background hold-expiry worker
	// (LEDGER_HOLD_SWEEP_INTERVAL). Nil when disabled; operator
	// paths revise its scan interval in place via
	// HoldSweeper.SetInterval (LG-318) instead of restarting the
	// server. The sweeper itself is owned by the server context —
	// the deferred Stop in main stays the only teardown.
	holdSweeper *ledger.HoldSweeper
	// freezeSweeper is the background freeze-expiry worker
	// (LEDGER_FREEZE_SWEEP_INTERVAL). Nil when disabled; operator
	// paths revise its scan interval in place via
	// FreezeSweeper.SetInterval (LG-319) instead of restarting the
	// server. The sweeper itself is owned by the server context —
	// the deferred Stop in main stays the only teardown.
	freezeSweeper *ledger.FreezeSweeper
	// periodAutoCloseSweeper is the background period auto-close
	// worker (LEDGER_PERIOD_AUTOCLOSE_INTERVAL). Nil when disabled;
	// operator paths revise its scan interval in place via
	// PeriodAutoCloseSweeper.SetInterval (LG-320) instead of
	// restarting the server. The sweeper itself is owned by the
	// server context — the deferred Stop in main stays the only
	// teardown.
	periodAutoCloseSweeper *ledger.PeriodAutoCloseSweeper
	// reviewSweeper is the background review-expiry worker
	// (LEDGER_REVIEW_SWEEP_INTERVAL). Nil when disabled; operator
	// paths revise its scan interval in place via
	// ReviewSweeper.SetInterval (LG-321) instead of restarting the
	// server. The sweeper itself is owned by the server context —
	// the deferred Stop in main stays the only teardown.
	reviewSweeper *ledger.ReviewSweeper
	// slaSweeper is the background settlement-SLA clock evaluator
	// (LEDGER_SLA_SWEEP_INTERVAL). Nil when disabled; operator paths
	// revise its evaluation interval in place via
	// SLASweeper.SetInterval (LG-322) instead of restarting the
	// server. The sweeper itself is owned by the server context —
	// the deferred Stop in main stays the only teardown.
	slaSweeper *ledger.SLASweeper
	// fxRateWatch is the background FX-rate expiry watcher
	// (LEDGER_FX_RATE_WATCH_INTERVAL /
	// LEDGER_FX_RATE_WARNING_THRESHOLD). Nil when disabled; operator
	// paths revise its stale-warning threshold in place via
	// FXRateWatch.SetWarningThreshold (LG-323) instead of
	// restarting the server. The watch itself is owned by the
	// server context — the deferred Stop in main stays the only
	// teardown.
	fxRateWatch *ledger.FXRateWatch
	// fxConsistencyWatch is the background FX-rate triangular-
	// consistency watcher (LEDGER_FX_CONSISTENCY_INTERVAL /
	// LEDGER_FX_CONSISTENCY_THRESHOLD_BPS). Nil when disabled;
	// operator paths revise its alert threshold in place via
	// FXConsistencyWatch.SetThresholdBps (LG-325) and its scan
	// interval via FXConsistencyWatch.SetInterval (LG-326)
	// instead of restarting the server. The watch itself is
	// owned by the server context — the deferred Stop in main
	// stays the only teardown.
	fxConsistencyWatch *ledger.FXConsistencyWatch
	// healthWatch is the background balance-health watchdog
	// (LEDGER_HEALTH_WATCH_INTERVAL). Nil when disabled; operator
	// paths revise its scan interval in place via
	// HealthWatch.SetInterval (LG-327) instead of restarting the
	// server. The watch itself is owned by the server context —
	// the deferred Stop in main stays the only teardown.
	healthWatch *ledger.HealthWatch
	// tsaAnchorer is the background TSA timestamp-anchoring worker
	// (LEDGER_TSA_INTERVAL / LEDGER_TSA_URL). Nil when disabled;
	// operator paths revise its anchoring interval in place via
	// TimestampAnchorer.SetInterval (LG-328) instead of
	// restarting the server. The worker itself is owned by the
	// server context — the deferred Stop in main stays the only
	// teardown.
	tsaAnchorer *ledger.TimestampAnchorer
	// snapshotBackup is the periodic snapshot backup worker
	// (LEDGER_SNAPSHOT_BACKUP_DIR / LEDGER_SNAPSHOT_BACKUP_INTERVAL).
	// Nil when disabled; operator paths revise its backup interval
	// in place via SnapshotBackup.SetInterval (LG-329) instead of
	// restarting the server. The worker itself is owned by the
	// server context — the deferred Stop in main stays the only
	// teardown.
	snapshotBackup *ledger.SnapshotBackup
	// webhooks is the outbound signed-webhook dispatcher
	// (LEDGER_WEBHOOKS, LG-102). Nil when disabled; GET
	// /webhooks/deliveries 404s fail-closed and GET /metrics mirrors
	// its failure counter when present.
	webhooks *ledger.WebhookDispatcher
}

type createEntryRequest struct {
	DebitAccount   ledger.AccountID  `json:"debit_account"`
	CreditAccount  ledger.AccountID  `json:"credit_account"`
	AmountCents    int64             `json:"amount_cents"`
	Currency       string            `json:"currency"`
	IdempotencyKey string            `json:"idempotency_key"`
	Memo           string            `json:"memo"`
	ExternalRef    string            `json:"external_ref"`
	Attachments    []string          `json:"attachments"`
	Metadata       map[string]string `json:"metadata"`
	// PurposeCode is the entry's ISO 20022 business purpose (see
	// ledger.JournalEntry.PurposeCode, LG-180): an admitted
	// ExternalPurpose1Code, e.g. SALA, GDDS, SUPP. Empty means "no
	// purpose stated".
	PurposeCode string `json:"purpose_code"`
	// ValueDate is the entry's 起息日 (value date, see
	// ledger.JournalEntry.ValueDate, LG-181): the economic date the
	// money moves. RFC 3339 timestamp; empty (or equal to the booking
	// date) means "the same as the booking date".
	ValueDate time.Time `json:"value_date"`
	// ValueDateConvention is the business-day convention applied when
	// ValueDate lands on a non-business day (see
	// ledger.JournalEntry.ValueDateConvention, LG-181): "following" or
	// "preceding". Empty means "none".
	ValueDateConvention ledger.ValueDateConvention `json:"value_date_convention"`
}

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("ledger-api-go: failed to generate entry ID: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// handleCreateEntry implements POST /entries.
// The server generates ID and CreatedAt when the client omits them.
// A first-time post returns 201; a duplicate idempotency key returns 200
// with the originally posted entry; invalid entries (including a malformed
// currency code) return 400; a post through a frozen account returns 403;
// a post that would overdraw an overdraft-protected account returns 422,
// as does a post that would take the payer's daily outflow above its
// configured limit.
// The currency field is optional and defaults to USD; when given it must
// be a 3-letter uppercase ISO 4217 code.
// writePostError maps a Post-family booking rejection to its HTTP
// status and rejection metric. It is shared by POST /entries and the
// mandate-debit endpoint: both book through the same postLocked gate
// sequence, so a frozen/overdraft/period rejection means the same thing
// on either. Every recognized booking error is terminal here —
// including ErrAccountClosed, whose original inline copy in
// handleCreateEntry was missing its return and fell through to a second
// (ignored) write.
func (s *server) writePostError(w http.ResponseWriter, err error) {
	if errors.Is(err, ledger.ErrAccountClosed) {
		s.metrics.ClosedRejections.Add(1)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrAccountFrozen) {
		s.metrics.FrozenRejections.Add(1)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrAccountSuspended) {
		s.metrics.SuspendedRejections.Add(1)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrAccountOverdraft) {
		s.metrics.OverdraftRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrVANNoDebit) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrCreditLimitExceeded) {
		s.metrics.CreditLimitRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrInsufficientCollateral) {
		s.metrics.CollateralRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrAccountDirectionMismatch) {
		s.metrics.ChartDirectionRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrDailyLimitExceeded) {
		s.metrics.DailyLimitRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrVelocityLimitExceeded) {
		s.metrics.VelocityLimitRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrBudgetExceeded) {
		s.metrics.BudgetRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrKycUnverified) || errors.Is(err, ledger.ErrKycExpired) {
		s.metrics.KycRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrAccountDenied) {
		s.metrics.DenylistRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrPeriodClosed) {
		s.metrics.PeriodRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrInvalidPurposeCode) {
		s.metrics.PurposeCodeRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrInvalidValueDateConvention) || errors.Is(err, ledger.ErrValueDateOutOfWindow) {
		s.metrics.ValueDateRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrInvalidCurrency) {
		s.metrics.CurrencyRejections.Add(1)
	}
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
}

// writeMandateError maps a mandate-domain error to its HTTP status: 404
// for an unknown mandate or pre-authorization, 422 for semantic
// authorization rejections (the request is well-formed, the mandate
// just does not cover it), and reports whether err was a mandate-domain
// error at all. Pre-authorization (LG-192) errors follow the same
// classes: the pre-authorization is mandate-domain state.
func writeMandateError(w http.ResponseWriter, err error) bool {
	if errors.Is(err, ledger.ErrMandateNotFound) ||
		errors.Is(err, ledger.ErrPreAuthNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return true
	}
	switch {
	case errors.Is(err, ledger.ErrMandateNotActive),
		errors.Is(err, ledger.ErrMandateExpired),
		errors.Is(err, ledger.ErrMandateAmountExceeded),
		errors.Is(err, ledger.ErrMandateCurrencyMismatch),
		errors.Is(err, ledger.ErrMandateFrequencyExceeded),
		errors.Is(err, ledger.ErrPreAuthNotActive),
		errors.Is(err, ledger.ErrPreAuthExpired):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return true
	}
	return false
}

func (s *server) handleCreateEntry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	// Every POST attempt is counted; replays are counted separately below.
	s.metrics.PostsTotal.Add(1)

	// Bound the body so a single POST cannot exhaust server memory, and
	// decode strictly: unknown fields fail fast (surfacing client typos
	// instead of silently dropping them), and trailing garbage after the
	// JSON value is rejected.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createEntryRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	entry := ledger.JournalEntry{
		ID:                  newID(),
		DebitAccount:        req.DebitAccount,
		CreditAccount:       req.CreditAccount,
		AmountCents:         req.AmountCents,
		Currency:            req.Currency,
		IdempotencyKey:      req.IdempotencyKey,
		Memo:                req.Memo,
		ExternalRef:         req.ExternalRef,
		Attachments:         req.Attachments,
		Metadata:            req.Metadata,
		PurposeCode:         req.PurposeCode,
		ValueDate:           req.ValueDate,
		ValueDateConvention: req.ValueDateConvention,
		CreatedAt:           time.Now(),
	}

	posted, duplicate, err := s.ledgerFor(r).Post(entry)
	if err != nil {
		s.writePostError(w, err)
		return
	}
	if duplicate {
		s.metrics.IdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, posted)
		return
	}
	writeJSON(w, http.StatusCreated, posted)
}

// handleDryRunEntry implements POST /entries/dry-run, the what-if twin of
// POST /entries: the request body is decoded exactly like a real posting
// and the ledger runs the full Post check sequence (field validation,
// idempotency replay, frozen, overdraft, period, and daily-limit checks)
// against a private deep copy of its state, then discards the copy. The
// response reports what the real call would do: the same status code the
// real POST would return (201-shape as 200 with would_succeed=true, or
// the rejection status), and on success the per-leg balance deltas and
// the version bracket. Nothing is recorded — no journal row, no chain
// link, no version bump, no idempotency-key registration, no audit event.
func (s *server) handleDryRunEntry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	s.metrics.DryRunRequests.Add(1)

	// Same transport contract as POST /entries: bounded body, strict
	// decoding, no trailing garbage.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createEntryRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	entry := ledger.JournalEntry{
		ID:                  newID(),
		DebitAccount:        req.DebitAccount,
		CreditAccount:       req.CreditAccount,
		AmountCents:         req.AmountCents,
		Currency:            req.Currency,
		IdempotencyKey:      req.IdempotencyKey,
		Memo:                req.Memo,
		ExternalRef:         req.ExternalRef,
		Attachments:         req.Attachments,
		Metadata:            req.Metadata,
		PurposeCode:         req.PurposeCode,
		ValueDate:           req.ValueDate,
		ValueDateConvention: req.ValueDateConvention,
		CreatedAt:           time.Now(),
	}

	result, err := s.ledgerFor(r).DryRunPost(entry)
	if err != nil {
		// The same status the real POST /entries would return, so a
		// client can swap the /dry-run suffix for the real endpoint and
		// keep its error handling unchanged.
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountDirectionMismatch) {
			s.metrics.ChartDirectionRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDailyLimitExceeded) {
			s.metrics.DailyLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrVelocityLimitExceeded) {
			s.metrics.VelocityLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBudgetExceeded) {
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountDenied) {
			s.metrics.DenylistRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidValueDateConvention) || errors.Is(err, ledger.ErrValueDateOutOfWindow) {
			s.metrics.ValueDateRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type createTransferRequest struct {
	TransferID     string            `json:"transfer_id"`
	FromAccount    ledger.AccountID  `json:"from_account"`
	ToAccount      ledger.AccountID  `json:"to_account"`
	AmountCents    int64             `json:"amount_cents"`
	Currency       string            `json:"currency"`
	ToCurrency     string            `json:"to_currency"`
	FXAccount      ledger.AccountID  `json:"fx_account"`
	FeeCents       int64             `json:"fee_cents"`
	FeeAccount     ledger.AccountID  `json:"fee_account"`
	FeeSplits      []ledger.FeeSplit `json:"fee_splits,omitempty"`
	SkipFee        bool              `json:"skip_fee"`
	IdempotencyKey string            `json:"idempotency_key"`
	Memo           string            `json:"memo"`
	ExternalRef    string            `json:"external_ref"`
	Attachments    []string          `json:"attachments"`
	Metadata       map[string]string `json:"metadata"`
	// MaxSlippageBps is the opt-in LG-86 slippage cap for
	// cross-currency transfers, in basis points (see
	// ledger.Transfer.MaxSlippageBps). It is plumbed through to both
	// POST /transfers and POST /transfers/dry-run.
	MaxSlippageBps int64 `json:"max_slippage_bps"`
	// FXSide selects the dealing price of a cross-currency transfer
	// (see ledger.Transfer.FXSide, LG-93): "sell" (the default) converts
	// at the pair's bid, "buy" at the ask. Anything else is a 400.
	FXSide string `json:"fx_side"`
	// FXIncomeAccount overrides the ledger's FX spread-income account
	// for this transfer (see ledger.Transfer.FXIncomeAccount, LG-93):
	// the credit counterparty of the "<transfer_id>/spread" leg.
	FXIncomeAccount ledger.AccountID `json:"fx_income_account"`
	// PurposeCode is the transfer's ISO 20022 business purpose (see
	// ledger.Transfer.PurposeCode, LG-180): an admitted
	// ExternalPurpose1Code, e.g. SALA, GDDS, SUPP. Empty means "no
	// purpose stated"; anything else is validated and stamped on the
	// principal journal entry.
	PurposeCode string `json:"purpose_code"`
	// Rail is the settlement rail (see ledger.RailFedNow and friends,
	// LG-185): empty means "no rail stated" and opens no SLA watch.
	Rail string `json:"rail"`
	// ExpectedPayeeName is the opt-in confirmation-of-payee name (see
	// ledger.Transfer.ExpectedPayeeName, LG-193): the name the caller
	// expects the payee account's holder to carry. Empty skips the
	// check; at most 128 characters.
	ExpectedPayeeName string `json:"expected_payee_name"`
	// PayeeNameConfirmed is the caller's secondary confirmation for a
	// no-match (see ledger.Transfer.PayeeNameConfirmed, LG-193).
	PayeeNameConfirmed bool `json:"payee_name_confirmed"`
}

// handleCreateTransfer implements POST /transfers, the payment-domain view
// of a posting: the caller names the payer (from_account) and the payee
// (to_account) and the ledger books the double-entry pair atomically —
// either every leg lands or nothing does. An optional fee leg
// (fee_cents + fee_account, or the server-wide LEDGER_TRANSFER_FEE policy
// unless skip_fee is set) charges the payer on top of the amount and books
// it to the fee account as a second entry; the receipt's fee_cents reports
// what was booked. fee_splits (instead of fee_account) divides the fee
// across several recipients in basis points — see ledger/fee_split.go —
// and the receipt discloses each recipient's share.
//
// The server generates transfer_id when the client omits it. A first-time
// transfer returns 201 with the receipt; a duplicate idempotency key
// returns 200 with the originally posted receipt; invalid transfers return
// 400; a transfer through a frozen account returns 403; a transfer that
// would overdraw an overdraft-protected payer returns 422, as does a
// transfer that would take the payer's daily outflow (amount + fee) above
// its configured limit. A transfer at or above the payer's review
// threshold (see LEDGER_REVIEW_THRESHOLD) does not settle: it returns 201
// with a receipt carrying review_status "pending_review" — its legs are
// journaled but marked pending and the payer's funds are frozen — and an
// operator settles or releases it with POST /transfers/{id}/approve or
// POST /transfers/{id}/reject. A transfer whose payer has a transfer
// beneficiary allowlist installed and names a payee not on it is
// rejected with 403 (see PUT /accounts/{id}/allowlist). A cross-currency
// transfer (to_currency set and different from currency) converts at the
// configured rate for the pair
// (see LEDGER_FX_RATES): the payee settles in to_currency, the payer pays
// in currency, and the receipt discloses the conversion in its fx field;
// a pair with no configured rate is rejected with 422. The currency field is
// optional and defaults to USD; when given it must be a 3-letter uppercase
// ISO 4217 code, and the fee leg is booked in the source currency.
func (s *server) handleCreateTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	// Every POST attempt is counted; replays are counted separately below.
	s.metrics.TransfersTotal.Add(1)

	// Same transport contract as POST /entries: bounded body, strict
	// decoding, no trailing garbage.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createTransferRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	id := req.TransferID
	if id == "" {
		id = newID()
	}
	transfer := ledger.Transfer{
		ID:                 id,
		From:               req.FromAccount,
		To:                 req.ToAccount,
		AmountCents:        req.AmountCents,
		Currency:           req.Currency,
		ToCurrency:         req.ToCurrency,
		FXAccount:          req.FXAccount,
		FeeCents:           req.FeeCents,
		FeeAccount:         req.FeeAccount,
		FeeSplits:          req.FeeSplits,
		SkipFee:            req.SkipFee,
		IdempotencyKey:     req.IdempotencyKey,
		Memo:               req.Memo,
		ExternalRef:        req.ExternalRef,
		Attachments:        req.Attachments,
		Metadata:           req.Metadata,
		MaxSlippageBps:     req.MaxSlippageBps,
		FXSide:             req.FXSide,
		FXIncomeAccount:    req.FXIncomeAccount,
		PurposeCode:        req.PurposeCode,
		Rail:               req.Rail,
		ExpectedPayeeName:  req.ExpectedPayeeName,
		PayeeNameConfirmed: req.PayeeNameConfirmed,
		CreatedAt:          time.Now(),
	}
	if req.ToCurrency != "" {
		s.metrics.FXTransfersTotal.Add(1)
	}

	receipt, err := s.ledgerFor(r).PostTransfer(transfer)
	if err != nil {
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBeneficiaryNotAllowed) {
			s.metrics.AllowlistRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPayeeNameMismatch) {
			s.metrics.PayeeMismatchRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrVANNoDebit) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDailyLimitExceeded) {
			s.metrics.DailyLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrVelocityLimitExceeded) {
			s.metrics.VelocityLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBudgetExceeded) {
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountDenied) {
			s.metrics.DenylistRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCrossCurrencyTransfer) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXRateMissing) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXRateExpired) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXSlippageExceeded) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidMaxSlippage) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXAccountNotConfigured) || errors.Is(err, ledger.ErrInvalidFXAccount) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidFXSide) || errors.Is(err, ledger.ErrFXIncomeAccountNotConfigured) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidPurposeCode) {
			s.metrics.PurposeCodeRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if receipt.Duplicate {
		s.metrics.TransferIdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	if receipt.FeeCents > 0 {
		s.metrics.TransferFeeCentsTotal.Add(uint64(receipt.FeeCents))
	}
	// First-time freezes are counted; idempotent replays of the review
	// receipt are counted as idempotency hits above, not here.
	if receipt.ReviewStatus == ledger.ReviewStatusPending {
		s.metrics.ReviewPendingTotal.Add(1)
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// reviewDecisionRequest is the body of the operator review endpoints:
// who is deciding, and (for rejections) why. The reviewer identity is
// recorded on the review and in the structured audit log's hash chain,
// so the "who approved what" trail is tamper-evident; it defaults to
// "operator" when omitted.
type reviewDecisionRequest struct {
	Reviewer string `json:"reviewer"`
	Reason   string `json:"reason"`
}

// handleApproveTransferReview implements POST /transfers/{id}/approve,
// the settlement half of the dual-control review: it flips the frozen
// legs to effective and commits them exactly like a direct POST
// /transfers — balances apply, the version bumps, chain links land — and
// returns the settlement receipt with review_status "approved".
//
// While an N-of-M quorum policy is active (see
// ledger.SetReviewQuorumPolicy), the call records one named approve
// vote instead: the receipt carries review_status "pending_review" and
// the live vote tally until N distinct approvers have voted, and the
// Nth vote settles. A vote by a non-member returns 403; voting the
// opposite way after voting returns 400.
//
// Approval is idempotent: re-approving returns 200 with the original
// receipt (duplicate == true) and settles nothing new. An unknown
// transfer returns 404; approving a rejected or expired review returns
// 409; a review whose expiry passed is auto-rejected and the approval
// refused with 422; a leg through a frozen account returns 403; an
// overdraft-protected payer that can no longer cover the outflow, or
// legs dated in a now-closed period, return 422 and leave the review
// pending.
func (s *server) handleApproveTransferReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer id required"})
		return
	}
	var req reviewDecisionRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	receipt, err := s.ledgerFor(r).ApproveTransferReviewCtx(actx, id, req.Reviewer)
	if err != nil {
		if errors.Is(err, ledger.ErrReviewNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrReviewNotPending) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrReviewExpired) {
			s.metrics.ReviewRejectedTotal.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrQuorumNotMember) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrReviewerAlreadyVoted) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// LG-124: under a quorum policy the call records a named approve
	// vote. The vote is counted on the quorum vote metric with the
	// outcome the ledger reports (recorded / settled / duplicate); the
	// idempotent replay of an already-settled review carries no tally
	// and counts nothing new.
	if t := receipt.QuorumTally; t != nil {
		s.metrics.QuorumVotesTotal.Add(t.LastVoter, "approve", t.Outcome)
	}
	if !receipt.Duplicate && receipt.ReviewStatus == ledger.ReviewStatusApproved {
		s.metrics.ReviewApprovedTotal.Add(1)
		if receipt.FeeCents > 0 {
			s.metrics.TransferFeeCentsTotal.Add(uint64(receipt.FeeCents))
		}
	}
	writeJSON(w, http.StatusOK, receipt)
}

// reviewBatchApproveRequest is the body of POST
// /transfers/reviews/approve (LG-149): which reviews to approve and
// who approves them.
type reviewBatchApproveRequest struct {
	Reviewer  string   `json:"reviewer"`
	ReviewIDs []string `json:"review_ids"`
}

// handleBatchApproveTransferReviews implements POST
// /transfers/reviews/approve, the batch half of dual-control review
// (LG-149): one operator call that runs every listed review through
// the same approve path as POST /transfers/{id}/approve, with full
// per-item failure isolation and idempotency. The response is the
// ledger.ReviewBatchReport: per-item outcomes in input order (each
// settled, duplicate, vote_recorded, or failed with the reason), plus
// outcome counts.
//
// Unlike the single-review endpoint, per-item risk-control refusals
// (frozen account, overdraft, closed period) are not HTTP errors: they
// land on the item as outcome "failed", and the batch still returns
// 200 — partial success is the normal case, not an exception.
// Malformed bodies return 400. Metrics: one batch request counted,
// every settled item counted as an approval, every recorded
// quorum/chain vote counted as a vote, mirroring the single-review
// endpoint's accounting.
func (s *server) handleBatchApproveTransferReviews(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req reviewBatchApproveRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	report := s.ledgerFor(r).ApproveReviewsCtx(actx, req.ReviewIDs, req.Reviewer)
	s.metrics.ReviewBatchRequestsTotal.Add(1)
	for i := range report.Results {
		rcpt := report.Results[i].Receipt
		if rcpt == nil {
			continue
		}
		if t := rcpt.QuorumTally; t != nil {
			s.metrics.QuorumVotesTotal.Add(t.LastVoter, "approve", t.Outcome)
		}
		if report.Results[i].Outcome == ledger.ReviewBatchOutcomeSettled {
			s.metrics.ReviewApprovedTotal.Add(1)
			if rcpt.FeeCents > 0 {
				s.metrics.TransferFeeCentsTotal.Add(uint64(rcpt.FeeCents))
			}
		}
	}
	writeJSON(w, http.StatusOK, report)
}

// handleRejectTransferReview implements POST /transfers/{id}/reject:
// drops a pending review without settling anything, releasing the frozen
// funds back to the payer's available balance. The legs stay in the
// journal as historical pending-marked rows.
//
// While an N-of-M quorum policy is active (see
// ledger.SetReviewQuorumPolicy), the call records one named reject
// vote: with a RejectDecisive policy the vote rejects at once, without
// it the vote is recorded as dissent and the review stays pending. A
// vote by a non-member returns 403; voting the opposite way after
// voting returns 400.
//
// Rejection is idempotent: rejecting an already-rejected or expired
// review returns 200 with the review as-is. An unknown transfer returns
// 404; rejecting an approved review returns 409 — a settled transfer
// cannot be un-settled through review.
func (s *server) handleRejectTransferReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer id required"})
		return
	}
	var req reviewDecisionRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	review, changed, err := s.ledgerFor(r).RejectTransferReviewCtx(actx, id, req.Reviewer, req.Reason)
	if err != nil {
		if errors.Is(err, ledger.ErrReviewNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrReviewNotPending) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrQuorumNotMember) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrReviewerAlreadyVoted) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// LG-124: under a quorum policy the call records a named reject
	// vote. A recorded vote (the review stays pending under a
	// non-decisive policy) counts on the quorum vote metric but not on
	// the rejection total — only a review that actually closed as
	// rejected feeds ledger_review_rejected_total.
	if _, ok := s.ledgerFor(r).ReviewQuorumPolicy(); ok {
		voter := req.Reviewer
		if voter == "" {
			// Mirrors the ledger's defaultReviewOperator: the vote was
			// recorded under the defaulted identity.
			voter = "operator"
		}
		if changed || review.Status == ledger.ReviewStatusPending {
			outcome := ledger.QuorumOutcomeDuplicate
			if changed {
				outcome = ledger.QuorumOutcomeRecorded
				if review.Status == ledger.ReviewStatusRejected {
					outcome = ledger.QuorumOutcomeDecisive
				}
			}
			s.metrics.QuorumVotesTotal.Add(voter, "reject", outcome)
		}
		if changed && review.Status == ledger.ReviewStatusRejected {
			s.metrics.ReviewRejectedTotal.Add(1)
		}
	} else if changed {
		s.metrics.ReviewRejectedTotal.Add(1)
	}
	writeJSON(w, http.StatusOK, review)
}

// handleListTransferReviews implements GET /transfers/reviews
// (LG-555): lists every dual-control transfer review sorted by
// transfer ID, the operator inventory of the review queue — what
// still awaits a decision and what was approved, rejected, or lapsed.
// ?status=pending_review|approved|rejected|expired narrows the list —
// exact, case-sensitive, TrimSpace'd; missing, empty, or
// whitespace-only means no filter. Any other status value is 400
// naming the enum (never an empty list). The envelope is
// {"transfer_reviews": [...]}, empty is [], never null, and each row
// is the full review record (frozen legs, threshold, decision
// provenance). A pending review past its expires_at reads expired —
// expiry is lazy, as in the pending queue — but the read never sweeps:
// the stored record keeps its pending status (and no audit event
// lands) until POST /transfers/reviews/expire or the background
// sweeper marks it. Read-only otherwise: no audit event, no metrics.
// The API-key scope gate needs read:ledger for every GET, so the bare
// list is covered exactly like the other operator reads (see
// apiKeyRequiredScope). Route note: there is no GET /transfers/{id}
// pattern to collide with — the {id} routes are POST approve/reject
// and GET {id}/fee-split — and the literal "reviews" segment would
// win over a wildcard regardless.
//
//	curl -s localhost:8080/transfers/reviews
//	curl -s 'localhost:8080/transfers/reviews?status=pending_review'
func (s *server) handleListTransferReviews(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	var reviews []ledger.TransferReview
	if status == "" {
		reviews = s.ledgerFor(r).ListTransferReviews()
	} else {
		var err error
		reviews, err = s.ledgerFor(r).TransferReviewsByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want pending_review, approved, rejected, or expired"})
			return
		}
	}
	if reviews == nil {
		reviews = []ledger.TransferReview{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"transfer_reviews": reviews})
}

// handleGetTransferReview implements GET /transfers/reviews/{id}
// (LG-567): the single-record twin of the LG-555 list — an operator
// holding one transfer ID reads that review's frozen legs, threshold,
// and decision provenance without pulling the full queue. The body is
// the full review record, the same shape as a list row (no envelope).
// Unknown transfer ID is 404, a blank (whitespace-only) id is 400,
// non-GET is 405. A pending review past its expires_at reads expired
// — expiry is lazy, exactly as in the list — but the read never
// sweeps: the stored record keeps its pending status and no audit
// event lands until POST /transfers/reviews/expire or the background
// sweeper marks it. Read-only otherwise: no audit event, no metrics.
// The API-key scope gate needs read:ledger for every GET, so the
// single read is covered exactly like the list (see
// apiKeyRequiredScope). Route note: GET /transfers/reviews/{id} and
// GET /transfers/{id}/fee-split overlap at /transfers/reviews/fee-split
// with neither pattern more specific, so net/http's mux refuses to
// register both; the two share the GET /transfers/{a}/{b} dispatcher
// (handleGetTransferSubresource), where the literal "reviews" segment
// wins — a transfer literally named "reviews" keeps its approve/reject
// routes but its fee-split read is shadowed by the review lookup.
//
//	curl -s localhost:8080/transfers/reviews/tx-large
func (s *server) handleGetTransferReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer id required"})
		return
	}
	review, ok := s.ledgerFor(r).GetTransferReview(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "transfer review not found"})
		return
	}
	// Lazy expiry, copy-only, mirroring the list rows
	// (copyTransferReview): a lapsed pending review reads expired
	// while the stored record stays pending for the sweep.
	if review.Status == ledger.ReviewStatusPending && !review.ExpiresAt.IsZero() && !time.Now().Before(review.ExpiresAt) {
		review.Status = ledger.ReviewStatusExpired
	}
	writeJSON(w, http.StatusOK, review)
}

// handleGetTransferSubresource dispatches GET /transfers/{a}/{b}, the
// shared pattern for GET /transfers/reviews/{id} (LG-567) and
// GET /transfers/{id}/fee-split, which net/http's mux cannot register
// side by side (they overlap at /transfers/reviews/fee-split with
// neither more specific). The literal "reviews" segment wins the
// overlap; any other second segment is 404.
func (s *server) handleGetTransferSubresource(w http.ResponseWriter, r *http.Request) {
	a, b := r.PathValue("a"), r.PathValue("b")
	switch {
	case a == "reviews" && (b == "approve" || b == "expire"):
		// POST-only literal subroutes: keep the mux's old 405 for a
		// GET instead of reading them as review IDs.
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	case a == "reviews":
		r.SetPathValue("id", b)
		s.handleGetTransferReview(w, r)
	case b == "fee-split":
		r.SetPathValue("id", a)
		s.handleGetTransferFeeSplit(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

// handleExpireReviews implements POST /transfers/reviews/expire: marks
// every pending review whose expiry has passed as expired, releasing its
// frozen funds, and reports how many were marked. It is the manual
// version of the background review sweeper (see
// LEDGER_REVIEW_SWEEP_INTERVAL); both paths run the same ExpireReviews
// sweep and feed ledger_review_rejected_total.
func (s *server) handleExpireReviews(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	expired := s.ledgerFor(r).ExpireReviews()
	s.metrics.ReviewRejectedTotal.Add(uint64(expired))
	writeJSON(w, http.StatusOK, map[string]any{"expired": expired})
}

// handleDryRunTransfer implements POST /transfers/dry-run, the what-if
// twin of POST /transfers: the request body is decoded exactly like a real
// transfer and the ledger runs the full PostTransfer check sequence —
// field validation, fee resolution, FX conversion, idempotency replay,
// frozen/overdraft/daily-limit/period risk checks — against a private deep
// copy of its state, then discards the copy. The response reports what the
// real call would do: the same status code the real POST would return, and
// on success the per-leg balance deltas and the version bracket. Nothing
// is recorded.
func (s *server) handleDryRunTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	s.metrics.DryRunRequests.Add(1)

	// Same transport contract as POST /transfers: bounded body, strict
	// decoding, no trailing garbage.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createTransferRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	id := req.TransferID
	if id == "" {
		id = newID()
	}
	transfer := ledger.Transfer{
		ID:                 id,
		From:               req.FromAccount,
		To:                 req.ToAccount,
		AmountCents:        req.AmountCents,
		Currency:           req.Currency,
		ToCurrency:         req.ToCurrency,
		FXAccount:          req.FXAccount,
		FeeCents:           req.FeeCents,
		FeeAccount:         req.FeeAccount,
		FeeSplits:          req.FeeSplits,
		SkipFee:            req.SkipFee,
		IdempotencyKey:     req.IdempotencyKey,
		Memo:               req.Memo,
		ExternalRef:        req.ExternalRef,
		Attachments:        req.Attachments,
		Metadata:           req.Metadata,
		MaxSlippageBps:     req.MaxSlippageBps,
		FXSide:             req.FXSide,
		FXIncomeAccount:    req.FXIncomeAccount,
		PurposeCode:        req.PurposeCode,
		Rail:               req.Rail,
		ExpectedPayeeName:  req.ExpectedPayeeName,
		PayeeNameConfirmed: req.PayeeNameConfirmed,
		CreatedAt:          time.Now(),
	}

	result, err := s.ledgerFor(r).DryRunTransfer(transfer)
	if err != nil {
		// The same status the real POST /transfers would return.
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBeneficiaryNotAllowed) {
			s.metrics.AllowlistRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPayeeNameMismatch) {
			s.metrics.PayeeMismatchRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDailyLimitExceeded) {
			s.metrics.DailyLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrVelocityLimitExceeded) {
			s.metrics.VelocityLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBudgetExceeded) {
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountDenied) {
			s.metrics.DenylistRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCrossCurrencyTransfer) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXRateMissing) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXRateExpired) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXSlippageExceeded) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidMaxSlippage) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXAccountNotConfigured) || errors.Is(err, ledger.ErrInvalidFXAccount) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidFXSide) || errors.Is(err, ledger.ErrFXIncomeAccountNotConfigured) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidPurposeCode) {
			s.metrics.PurposeCodeRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type batchEntryRequest struct {
	EntryID        string            `json:"entry_id"`
	DebitAccount   ledger.AccountID  `json:"debit_account"`
	CreditAccount  ledger.AccountID  `json:"credit_account"`
	AmountCents    int64             `json:"amount_cents"`
	Currency       string            `json:"currency"`
	IdempotencyKey string            `json:"idempotency_key"`
	Memo           string            `json:"memo"`
	ExternalRef    string            `json:"external_ref"`
	Attachments    []string          `json:"attachments"`
	Metadata       map[string]string `json:"metadata"`
	// PurposeCode is the entry's ISO 20022 business purpose (see
	// ledger.JournalEntry.PurposeCode, LG-180).
	PurposeCode string `json:"purpose_code"`
	// ValueDate is the entry's 起息日 (value date, see
	// ledger.JournalEntry.ValueDate, LG-181): the economic date the
	// money moves. RFC 3339 timestamp; empty means "the same as the
	// booking date".
	ValueDate time.Time `json:"value_date"`
	// ValueDateConvention is the business-day convention applied when
	// ValueDate lands on a non-business day (see
	// ledger.JournalEntry.ValueDateConvention, LG-181): "following" or
	// "preceding". Empty means "none".
	ValueDateConvention ledger.ValueDateConvention `json:"value_date_convention"`
}

type createBatchRequest struct {
	BatchID        string              `json:"batch_id"`
	Entries        []batchEntryRequest `json:"entries"`
	IdempotencyKey string              `json:"idempotency_key"`
}

// handleCreateBatch implements POST /entries/batch, the bulk-settlement
// view of a posting: the caller submits several double-entry legs at once
// (a payroll run, a merchant batch settlement) and the ledger commits them
// atomically — either every new entry lands or nothing does. One bad leg
// rejects the whole batch; a batch through a frozen account, or one that
// handleFeeEstimate implements POST /transfers/fee-estimate (LG-186):
// an itemized all-in cost quote for a transfer — the ledger's own fee
// leg, the FX dealing spread, and the corridor's correspondent fee —
// computed read-only, before anything is submitted. The request body is
// decoded exactly like POST /transfers (the same createTransferRequest),
// and the same status codes apply: pricing failures surface like the
// real submission's failures (400 for bad fields, 422 for a missing or
// expired FX rate or an unrepresentable total). Nothing is recorded: no
// journal, no version bump, no idempotency registration, no audit
// events. Use it to show the caller their all-in cost before they
// submit; use POST /transfers/dry-run for the full submission preview.
func (s *server) handleFeeEstimate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	s.metrics.FeeEstimateRequests.Add(1)

	// Same transport contract as POST /transfers: bounded body, strict
	// decoding, no trailing garbage.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createTransferRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	estimate, err := s.ledgerFor(r).EstimateTransferFees(ledger.FeeEstimateRequest{
		From:        req.FromAccount,
		To:          req.ToAccount,
		AmountCents: req.AmountCents,
		Currency:    req.Currency,
		ToCurrency:  req.ToCurrency,
		FXSide:      req.FXSide,
		FeeCents:    req.FeeCents,
		FeeAccount:  req.FeeAccount,
		FeeSplits:   req.FeeSplits,
		SkipFee:     req.SkipFee,
	})
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrFXRateMissing) || errors.Is(err, ledger.ErrFXRateExpired):
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrAmountOverflow):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, estimate)
}

// routePaymentRequest is the wire form of POST /routing/decide: the
// payment to route, an optional RFC3339 settlement deadline, and the
// routing strategy (cost, speed, or deadline).
type routePaymentRequest struct {
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency"`
	Deadline    string `json:"deadline,omitempty"`
	Strategy    string `json:"strategy,omitempty"`
}

// handleRoutePayment implements POST /routing/decide (LG-187): smart
// payment routing — pick the best settlement rail (fednow, rtp, sepa,
// swift, gpi, ach) for a payment of an amount in a currency with an
// optional deadline, under a cost-first, speed-first, or hard-deadline
// strategy. The decision is durable: it is written to the structured
// audit log as a routing_decision event and counted in
// ledger_routing_decisions_total{rail,reason}. A 422 means no rail is
// feasible — the response still carries the decision with the per-rail
// feasibility list, so the caller can see the blocking constraint.
func (s *server) handleRoutePayment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	s.metrics.RoutingRequests.Add(1)

	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req routePaymentRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	routeReq := ledger.RouteRequest{
		AmountCents: req.AmountCents,
		Currency:    req.Currency,
		Strategy:    req.Strategy,
	}
	if req.Deadline != "" {
		dl, err := time.Parse(time.RFC3339, req.Deadline)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid deadline: want RFC3339, e.g. 2026-10-24T12:00:00Z"})
			return
		}
		routeReq.Deadline = dl
	}

	decision, err := s.ledgerFor(r).RoutePayment(routeReq)
	s.metrics.RoutingDecisions.Inc(decision.Rail, decision.Reason)
	if err != nil {
		if errors.Is(err, ledger.ErrNoFeasibleRail) {
			// 422 with the decision: the feasibility list names the
			// blocking constraint.
			writeJSON(w, http.StatusUnprocessableEntity, decision)
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, decision)
}

// would overdraw an overdraft-protected payer or breach a daily outflow
// limit, is rejected the same way.
//
// The server generates batch_id when the client omits it, and generates
// entry IDs for entries that omit them. A first-time batch returns 201
// with the receipt; a duplicate batch idempotency key returns 200 with the
// originally posted receipt; invalid batches return 400; a batch through
// a frozen account returns 403; a batch that would overdraw a protected
// account or breach a daily limit returns 422.
func (s *server) handleCreateBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	// Every POST attempt is counted; replays are counted separately below.
	s.metrics.BatchTotal.Add(1)

	// Same transport contract as POST /entries: bounded body, strict
	// decoding, no trailing garbage.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createBatchRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	id := req.BatchID
	if id == "" {
		id = newID()
	}
	entries := make([]ledger.JournalEntry, 0, len(req.Entries))
	for _, re := range req.Entries {
		entryID := re.EntryID
		if entryID == "" {
			entryID = newID()
		}
		entries = append(entries, ledger.JournalEntry{
			ID:                  entryID,
			DebitAccount:        re.DebitAccount,
			CreditAccount:       re.CreditAccount,
			AmountCents:         re.AmountCents,
			Currency:            re.Currency,
			IdempotencyKey:      re.IdempotencyKey,
			Memo:                re.Memo,
			ExternalRef:         re.ExternalRef,
			Attachments:         re.Attachments,
			Metadata:            re.Metadata,
			PurposeCode:         re.PurposeCode,
			ValueDate:           re.ValueDate,
			ValueDateConvention: re.ValueDateConvention,
			CreatedAt:           time.Now(),
		})
	}
	batch := ledger.Batch{
		ID:             id,
		Entries:        entries,
		IdempotencyKey: req.IdempotencyKey,
		CreatedAt:      time.Now(),
	}

	receipt, err := s.ledgerFor(r).PostBatch(batch)
	if err != nil {
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountDirectionMismatch) {
			s.metrics.ChartDirectionRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDailyLimitExceeded) {
			s.metrics.DailyLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBudgetExceeded) {
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountDenied) {
			s.metrics.DenylistRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if receipt.Duplicate {
		s.metrics.BatchIdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// createBatchTransferRequest is the POST /transfers/batch body: one
// atomic multi-transfer posting (see ledger.PostBatchTransfer). Each
// transfer decodes exactly like a POST /transfers body.
type createBatchTransferRequest struct {
	BatchID        string                  `json:"batch_id"`
	Transfers      []createTransferRequest `json:"transfers"`
	IdempotencyKey string                  `json:"idempotency_key"`
}

// handleCreateBatchTransfer implements POST /transfers/batch: several
// transfers committed atomically — either every transfer lands or none
// do (see ledger.PostBatchTransfer).
//
// The server generates batch_id when the client omits it, and generates
// transfer IDs for transfers that omit them. A first-time batch returns
// 201 with the receipt (per-transfer receipts with leg detail); a
// duplicate batch idempotency key returns 200 with the originally posted
// receipt; invalid batches return 400; a batch through a frozen account
// returns 403; a batch that would overdraw a protected payer, breach a
// daily outflow limit, hit a closed period, or miss an FX rate returns
// 422. A transfer at or above its payer's review threshold does not
// settle: its receipt carries review_status "pending_review", like
// POST /transfers.
func (s *server) handleCreateBatchTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	// Every POST attempt is counted; replays are counted separately below.
	s.metrics.TransferBatchTotal.Add(1)

	// Same transport contract as POST /entries: bounded body, strict
	// decoding, no trailing garbage.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createBatchTransferRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	id := req.BatchID
	if id == "" {
		id = newID()
	}
	transfers := make([]ledger.Transfer, 0, len(req.Transfers))
	for _, rt := range req.Transfers {
		tid := rt.TransferID
		if tid == "" {
			tid = newID()
		}
		transfers = append(transfers, ledger.Transfer{
			ID:              tid,
			From:            rt.FromAccount,
			To:              rt.ToAccount,
			AmountCents:     rt.AmountCents,
			Currency:        rt.Currency,
			ToCurrency:      rt.ToCurrency,
			FXAccount:       rt.FXAccount,
			FeeCents:        rt.FeeCents,
			FeeAccount:      rt.FeeAccount,
			FeeSplits:       rt.FeeSplits,
			SkipFee:         rt.SkipFee,
			IdempotencyKey:  rt.IdempotencyKey,
			Memo:            rt.Memo,
			ExternalRef:     rt.ExternalRef,
			Attachments:     rt.Attachments,
			Metadata:        rt.Metadata,
			MaxSlippageBps:  rt.MaxSlippageBps,
			FXSide:          rt.FXSide,
			FXIncomeAccount: rt.FXIncomeAccount,
			Rail:            rt.Rail,
			CreatedAt:       time.Now(),
		})
	}
	batch := ledger.TransferBatch{
		ID:             id,
		Transfers:      transfers,
		IdempotencyKey: req.IdempotencyKey,
		CreatedAt:      time.Now(),
	}

	receipt, err := s.ledgerFor(r).PostBatchTransfer(batch)
	if err != nil {
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBeneficiaryNotAllowed) {
			s.metrics.AllowlistRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrVANNoDebit) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDailyLimitExceeded) {
			s.metrics.DailyLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrVelocityLimitExceeded) {
			s.metrics.VelocityLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBudgetExceeded) {
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountDenied) {
			s.metrics.DenylistRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCrossCurrencyTransfer) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXRateMissing) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXRateExpired) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXSlippageExceeded) {
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidMaxSlippage) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrFXAccountNotConfigured) || errors.Is(err, ledger.ErrInvalidFXAccount) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidFXSide) || errors.Is(err, ledger.ErrFXIncomeAccountNotConfigured) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidPurposeCode) {
			s.metrics.PurposeCodeRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if receipt.Duplicate {
		s.metrics.TransferBatchIdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

type createSweepRequest struct {
	SweepID        string             `json:"sweep_id"`
	FromAccounts   []ledger.AccountID `json:"from_accounts"`
	ToAccount      ledger.AccountID   `json:"to_account"`
	IdempotencyKey string             `json:"idempotency_key"`
}

// handleCreateSweep implements POST /sweeps, the treasury view of the
// payment domain: the caller names the source accounts (typically a
// merchant's sub-merchants, see GET /accounts/{id}/rollup) and the target
// account, and the ledger atomically moves every source's positive
// per-currency balance to the target — one journal entry per
// (source, currency), all under the sweep ID. Sweeps reuse transfer
// semantics but never charge a fee: they are internal treasury movements,
// so the LEDGER_TRANSFER_FEE policy does not apply.
//
// The server generates sweep_id when the client omits it. A first-time
// sweep returns 201 with the receipt; a duplicate idempotency key returns
// 200 with the originally posted receipt; invalid sweeps return 400; a
// sweep touching a frozen account returns 403. A sweep whose sources all
// have non-positive balances succeeds with an empty receipt (sources are
// skipped, never swept into debt).
func (s *server) handleCreateSweep(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	// Every POST attempt is counted; replays are counted separately below.
	s.metrics.SweepsTotal.Add(1)

	var req createSweepRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	id := req.SweepID
	if id == "" {
		id = newID()
	}
	receipt, err := s.ledgerFor(r).PostSweep(ledger.Sweep{
		ID:             id,
		From:           req.FromAccounts,
		To:             req.ToAccount,
		IdempotencyKey: req.IdempotencyKey,
		CreatedAt:      time.Now(),
	})
	if err != nil {
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBudgetExceeded) {
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if receipt.Duplicate {
		s.metrics.SweepIdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// createSweepFXRequest is the POST /sweeps/fx request body: like a
// plain sweep (see createSweepRequest), plus the settlement currency
// every leg converts into and the optional FX clearing account.
type createSweepFXRequest struct {
	SweepID        string             `json:"sweep_id"`
	FromAccounts   []ledger.AccountID `json:"from_accounts"`
	ToAccount      ledger.AccountID   `json:"to_account"`
	ToCurrency     string             `json:"to_currency"`
	FXAccount      ledger.AccountID   `json:"fx_account"`
	IdempotencyKey string             `json:"idempotency_key"`
}

// handleCreateSweepFX implements POST /sweeps/fx, the cross-currency
// twin of POST /sweeps: the caller names the source accounts, the
// target account, and the settlement currency, and the ledger
// atomically converts every source's positive per-currency balance at
// the configured FX rate table and moves it to the target — one FX
// leg-pair per (source, currency), all under the sweep ID.
//
// The server generates sweep_id when the client omits it. A first-time
// sweep returns 201 with the receipt (including the per-leg FX
// disclosure); a duplicate idempotency key returns 200 with the
// originally posted receipt; invalid sweeps return 400; a sweep
// touching a frozen/closed/suspended account returns 403; a sweep with
// no configured rate (or an expired rate) for a (source, target)
// currency pair returns 422. A sweep whose sources all have
// non-positive balances succeeds with an empty receipt (sources are
// skipped, never swept into debt).
func (s *server) handleCreateSweepFX(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	// Every POST attempt is counted; replays are counted separately below.
	s.metrics.SweepsFXTotal.Add(1)

	var req createSweepFXRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	id := req.SweepID
	if id == "" {
		id = newID()
	}
	receipt, err := s.ledgerFor(r).PostSweepFX(ledger.SweepFX{
		ID:             id,
		From:           req.FromAccounts,
		To:             req.ToAccount,
		ToCurrency:     req.ToCurrency,
		FXAccount:      req.FXAccount,
		IdempotencyKey: req.IdempotencyKey,
		CreatedAt:      time.Now(),
	})
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrAccountClosed):
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrAccountFrozen):
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrAccountSuspended):
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrBudgetExceeded):
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPeriodClosed):
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrFXRateMissing) || errors.Is(err, ledger.ErrFXRateExpired):
			s.metrics.CurrencyRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	if receipt.Duplicate {
		s.metrics.SweepFXIdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// handleDryRunSweep implements POST /sweeps/dry-run, the what-if twin of
// POST /sweeps: the request body is decoded exactly like a real sweep and
// the ledger runs the full PostSweep check sequence — field validation,
// leg planning against current balances, idempotency replay, ID
// conflicts, frozen checks, and the period gate — against a private deep
// copy of its state, then discards the copy. The response reports what the
// real call would do: the same status code the real POST would return, and
// on success the per-leg balance deltas and the version bracket. Nothing
// is recorded.
func (s *server) handleDryRunSweep(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	s.metrics.DryRunRequests.Add(1)

	var req createSweepRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	id := req.SweepID
	if id == "" {
		id = newID()
	}
	result, err := s.ledgerFor(r).DryRunSweep(ledger.Sweep{
		ID:             id,
		From:           req.FromAccounts,
		To:             req.ToAccount,
		IdempotencyKey: req.IdempotencyKey,
		CreatedAt:      time.Now(),
	})
	if err != nil {
		// The same status the real POST /sweeps would return.
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBudgetExceeded) {
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type createMergeRequest struct {
	MergeID        string           `json:"merge_id"`
	FromAccount    ledger.AccountID `json:"from_account"`
	ToAccount      ledger.AccountID `json:"to_account"`
	IdempotencyKey string           `json:"idempotency_key"`
}

// handleCreateMerge implements POST /merges, the account-lifecycle view
// of the payment domain: the caller names a source account to
// decommission (a merchant entity that changed hands, a consolidated
// sub-account) and the target account that absorbs it. The ledger
// atomically moves the source's every currency balance to the target —
// one journal entry per currency, "<merge ID>/<currency>" — and freezes
// the source in the same commit, so the decommissioned account can never
// move money again.
//
// The server generates merge_id when the client omits it. A first-time
// merge returns 201 with the receipt; a duplicate idempotency key returns
// 200 with the originally posted receipt (even though the source is now
// frozen — the replay books nothing new); invalid merges return 400; a
// merge touching a frozen account returns 403; a merge that would
// overdraw an overdraft-protected target (only possible when the source
// carries negative balances, which the target absorbs as debt) returns
// 422. A merge whose source held no balances still succeeds and still
// freezes the source — the freeze is the point — with an empty leg list.
func (s *server) handleCreateMerge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	// Every POST attempt is counted; replays are counted separately below.
	s.metrics.MergesTotal.Add(1)

	var req createMergeRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	id := req.MergeID
	if id == "" {
		id = newID()
	}
	receipt, err := s.ledgerFor(r).PostMerge(ledger.Merge{
		ID:             id,
		From:           req.FromAccount,
		To:             req.ToAccount,
		IdempotencyKey: req.IdempotencyKey,
		CreatedAt:      time.Now(),
	})
	if err != nil {
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if receipt.Duplicate {
		s.metrics.MergeIdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// createSplitRequest is the body of POST /accounts/{id}/split. The
// source account comes from the path; the body names the target account
// and the legs to carve out. Each leg carries exactly one of
// amount_cents (fixed) or ratio_bps (share of the source's balance in
// that currency, 1..10000, floored). The server generates split_id when
// the client omits it.
type createSplitRequest struct {
	SplitID        string            `json:"split_id"`
	ToAccount      ledger.AccountID  `json:"to_account"`
	Legs           []ledger.SplitLeg `json:"legs"`
	IdempotencyKey string            `json:"idempotency_key"`
}

// handleCreateSplit implements POST /accounts/{id}/split, the inverse
// of POST /merges: the caller names a source account (the path {id}) and
// a target account, and the ledger atomically moves the legs' amounts
// out of the source — one journal entry per leg, "<split ID>/<currency>"
// — while the source keeps operating on the remainder.
//
// The server generates split_id when the client omits it. A first-time
// split returns 201 with the receipt; a duplicate idempotency key
// returns 200 with the originally posted receipt (the replay books
// nothing new); invalid splits return 400; a split touching a
// closed/frozen/suspended account returns 403; a split landing in a
// closed accounting period returns 422.
func (s *server) handleCreateSplit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	// Every POST attempt is counted; replays are counted separately below.
	s.metrics.SplitsTotal.Add(1)

	var req createSplitRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	id := req.SplitID
	if id == "" {
		id = newID()
	}
	receipt, err := s.ledgerFor(r).SplitAccount(ledger.Split{
		ID:             id,
		From:           ledger.AccountID(r.PathValue("id")),
		To:             req.ToAccount,
		Legs:           req.Legs,
		IdempotencyKey: req.IdempotencyKey,
		CreatedAt:      time.Now(),
	})
	if err != nil {
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if receipt.Duplicate {
		s.metrics.SplitIdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// idempotency key is optional: the reversal ID itself
// ("<entry ID>/reversal") is deterministic, so a keyless retry returns the
// existing reversal with 200. A *new* key on an already-reversed entry
// signals a distinct reversal intent and is rejected with 409.
type createReversalRequest struct {
	IdempotencyKey string            `json:"idempotency_key"`
	Metadata       map[string]string `json:"metadata"`
}

// handleReverseEntry implements POST /entries/{id}/reverse, the
// accounting correction for a posted journal entry (冲正): it appends a
// new entry with the debit/credit legs swapped, netting the original's
// balance effects to zero. The original entry is never modified — the
// audit chain stays append-only.
//
// A first-time reversal returns 201 with the reversal entry. Repeating
// the request (no key, or the same idempotency key) returns 200 with the
// originally created reversal, even if the involved accounts were frozen
// afterwards — the replay books nothing new. A new idempotency key on an
// already-reversed entry returns 409 (the deterministic ID cannot express
// a second reversal of the same entry). An unknown entry ID returns 404;
// a pending-review entry returns 409 (approve or reject the review
// instead); a frozen account returns 403; overdraft, daily-limit, and
// closed-period rejections return 422; anything else is a 400.
func (s *server) handleReverseEntry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req createReversalRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	entryID := r.PathValue("id")
	reversal, duplicate, err := s.ledgerFor(r).ReverseEntryWithMetadata(entryID, req.IdempotencyKey, req.Metadata)
	if err != nil {
		if errors.Is(err, ledger.ErrEntryNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAlreadyReversed) || errors.Is(err, ledger.ErrReversalOfPendingReview) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDailyLimitExceeded) {
			s.metrics.DailyLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrVelocityLimitExceeded) {
			s.metrics.VelocityLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBudgetExceeded) {
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		writeJSON(w, http.StatusOK, reversal)
		return
	}
	// ledger_reversals_total{kind="full"} counts committed full reversal
	// entries, not requests: idempotent replays book nothing new and
	// are not counted twice.
	s.metrics.ReversalsFullTotal.Add(1)
	writeJSON(w, http.StatusCreated, reversal)
}

// createPartialReversalRequest is the body of
// POST /entries/{id}/reverse-partial. amount_cents is the slice of the
// original entry's amount to reverse back; the idempotency key is
// optional, like POST /entries/{id}/reverse.
type createPartialReversalRequest struct {
	AmountCents    int64  `json:"amount_cents"`
	IdempotencyKey string `json:"idempotency_key"`
}

// handleReverseEntryPartial implements POST /entries/{id}/reverse-partial,
// the partial accounting correction (部分冲正): it appends a new entry
// reversing amount_cents of the original entry's amount, with the
// debit/credit legs swapped. The original entry is never modified — the
// audit chain stays append-only.
//
// The partial reversal ID is deterministic ("<entry ID>/reversal/<n>",
// n the 1-based index of this entry's n-th partial reversal): a
// first-time partial reversal returns 201 with the reversal entry, and
// repeating the request with the same idempotency key returns 200 with
// the originally created reversal. Keyless requests always book the
// next partial index — the deterministic ID is per-index, so a keyless
// request cannot identify which partial to replay. The cumulative corrected
// amount (partial reversals plus a full reversal, which also counts)
// can never exceed the original amount: anything over the cap returns
// 409, as does a full reversal once any partial reversal exists (it
// would over-correct — reverse the partials individually instead).
//
// An unknown entry ID returns 404; a non-positive amount_cents returns
// 400; a pending-review entry returns 409 (approve or reject the review
// instead); frozen, closed, and suspended accounts return 403;
// overdraft, daily-limit, and closed-period rejections return 422.
func (s *server) handleReverseEntryPartial(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req createPartialReversalRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	entryID := r.PathValue("id")
	reversal, duplicate, err := s.ledgerFor(r).ReverseEntryPartial(entryID, req.AmountCents, req.IdempotencyKey)
	if err != nil {
		if errors.Is(err, ledger.ErrEntryNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAlreadyReversed) || errors.Is(err, ledger.ErrReversalOfPendingReview) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDailyLimitExceeded) {
			s.metrics.DailyLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrVelocityLimitExceeded) {
			s.metrics.VelocityLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		writeJSON(w, http.StatusOK, reversal)
		return
	}
	// ledger_reversals_total{kind="partial"} counts committed partial
	// reversal entries, not requests: idempotent replays book nothing
	// new and are not counted twice.
	s.metrics.ReversalsPartialTotal.Add(1)
	writeJSON(w, http.StatusCreated, reversal)
}

// handleEntryLinks implements GET /entries/{id}/links, the bidirectional
// entry-link query (see ledger.EntryLinks, LG-123): every declared link
// touching the entry — the reversal_of links the reversal paths declare
// automatically, plus any adjustment_of/fee_of/refund_of links declared
// through ledger.DeclareEntryLink — each annotated with the direction
// the entry was found in ("outgoing" when the entry is the link's From
// endpoint, "incoming" when it is the To endpoint), in declaration
// order. An entry with no declared links returns an empty list, not
// 404; an unknown entry ID returns 404.
func (s *server) handleEntryLinks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	l := s.ledgerFor(r)
	if !l.EntryExists(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrEntryNotFound.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entry_id": id,
		"links":    l.EntryLinks(id),
	})
}

// decodeRequestBody decodes a JSON request body into dst with the
// transport contract the POST handlers share: bounded body, strict
// decoding (unknown fields fail fast), no trailing garbage. It reports
// whether decoding succeeded, writing the 400/413 itself on failure.
func (s *server) decodeRequestBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return false
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return false
	}
	return true
}

// createMandateRequest is the body of POST /mandates: the standing
// direct-debit authorization for payee to pull from payer, capped per
// pull at max_amount_cents in currency, at most once per frequency
// window (per-day, per-week, per-month), between valid_from and
// valid_until (RFC3339). The id is the mandate's reference — it must be
// unused as a mandate ID and as a journal entry ID.
type createMandateRequest struct {
	ID             string    `json:"id"`
	Payer          string    `json:"payer"`
	Payee          string    `json:"payee"`
	MaxAmountCents int64     `json:"max_amount_cents"`
	Currency       string    `json:"currency"`
	Frequency      string    `json:"frequency"`
	ValidFrom      time.Time `json:"valid_from"`
	ValidUntil     time.Time `json:"valid_until"`
}

// mandateDebitRequest is the body of POST /mandates/{id}/debits: one
// pull under the mandate. The legs come from the mandate itself (debit
// the payee, credit the payer); currency empty means the mandate's
// currency. The id is the debit's journal entry ID.
type mandateDebitRequest struct {
	ID             string            `json:"id"`
	AmountCents    int64             `json:"amount_cents"`
	Currency       string            `json:"currency"`
	Memo           string            `json:"memo"`
	ExternalRef    string            `json:"external_ref"`
	Attachments    []string          `json:"attachments"`
	Metadata       map[string]string `json:"metadata"`
	IdempotencyKey string            `json:"idempotency_key"`
}

// handleCreateMandate implements POST /mandates: installs a
// direct-debit mandate (see ledger.CreateMandate, LG-125). 201 with the
// mandate; 400 on field errors or an ID already in use.
func (s *server) handleCreateMandate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req createMandateRequest
	if !s.decodeRequestBody(w, r, &req) {
		return
	}
	m, err := s.ledgerFor(r).CreateMandate(ledger.Mandate{
		ID:             req.ID,
		Payer:          ledger.AccountID(req.Payer),
		Payee:          ledger.AccountID(req.Payee),
		MaxAmountCents: req.MaxAmountCents,
		Currency:       req.Currency,
		Frequency:      req.Frequency,
		ValidFrom:      req.ValidFrom,
		ValidUntil:     req.ValidUntil,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

// handleListMandates implements GET /mandates (LG-541): lists every
// direct-debit mandate with its effective status (lazy expiry
// applied), sorted by ID. ?status=active|suspended|cancelled|expired,
// ?payer=, ?payee=, and ?currency= narrow the list — exact,
// case-sensitive, no currency normalization, TrimSpace'd; missing,
// empty, or whitespace-only means no filter. The status filter runs
// over effective statuses, so a lapsed-but-unswept mandate matches
// ?status=expired, never ?status=active; any other status value is
// 400 naming the enum (never an empty list), while an unknown payer,
// payee, or lowercase currency is an empty list, never 400. Present
// filters compose as an intersection by mandate ID, ID order kept.
// The envelope is {"mandates": [...]}, empty is [], never null.
// Read-only: no audit event, no metrics.
//
//	curl -s localhost:8080/mandates
//	curl -s 'localhost:8080/mandates?status=active&payer=cust-42'
func (s *server) handleListMandates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	var lists [][]ledger.Mandate
	if status := strings.TrimSpace(q.Get("status")); status != "" {
		byStatus, err := s.ledgerFor(r).ListMandatesByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want active, suspended, cancelled, or expired"})
			return
		}
		lists = append(lists, byStatus)
	}
	if payer := strings.TrimSpace(q.Get("payer")); payer != "" {
		lists = append(lists, s.ledgerFor(r).ListMandatesByPayer(payer))
	}
	if payee := strings.TrimSpace(q.Get("payee")); payee != "" {
		lists = append(lists, s.ledgerFor(r).ListMandatesByPayee(payee))
	}
	if currency := strings.TrimSpace(q.Get("currency")); currency != "" {
		lists = append(lists, s.ledgerFor(r).ListMandatesByCurrency(currency))
	}
	var mandates []ledger.Mandate
	if len(lists) == 0 {
		mandates = s.ledgerFor(r).ListMandates()
	} else {
		keep := make(map[string]struct{}, len(lists[0]))
		for _, m := range lists[0] {
			keep[m.ID] = struct{}{}
		}
		for _, list := range lists[1:] {
			next := make(map[string]struct{}, len(list))
			for _, m := range list {
				if _, ok := keep[m.ID]; ok {
					next[m.ID] = struct{}{}
				}
			}
			keep = next
		}
		mandates = make([]ledger.Mandate, 0, len(lists[0]))
		for _, m := range lists[0] {
			if _, ok := keep[m.ID]; ok {
				mandates = append(mandates, m)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"mandates": mandates})
}

// handleListMandateRetries implements GET /mandate-retries (LG-573):
// the pending automatic-retry queue for failed mandate debits, in
// (next_retry_at, id) order, so an operator can see queue depth, the
// next attempt and when it fires, and the last error without
// process-internal access or waiting for the exhaustion outbox
// event. The envelope is {"mandate_retries": [...]}; empty is [],
// never null. Rows carry the full MandateRetry JSON shape — the
// failed debit and the policy snapshot it was scheduled under
// (backoff entries are time.Duration nanosecond integers, as
// marshaled). ?mandate_id= narrows to one mandate exactly
// (TrimSpace'd; missing, empty, or whitespace-only means no
// filter); an unknown mandate_id is an empty list, never 404.
// Pure read: it never fires SweepMandateRetries, emits no audit
// event, and changes no state — installing a policy, sweeping, and
// cancelling stay on the Go API (SetMandateRetryPolicy,
// SweepMandateRetries, CancelMandateRetries), and only pending
// retries are listed (the registry holds no exhausted/succeeded
// history). The route is a top-level literal segment, clear of the
// GET /mandates/{id} wildcard, and the API-key scope gate needs
// read:ledger for every GET, so the bare list is covered exactly
// like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/mandate-retries
//	curl -s 'localhost:8080/mandate-retries?mandate_id=sub-acme'
func (s *server) handleListMandateRetries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	mandateID := strings.TrimSpace(r.URL.Query().Get("mandate_id"))
	retries := s.ledgerFor(r).PendingMandateRetries()
	rows := make([]ledger.MandateRetry, 0, len(retries))
	for _, rt := range retries {
		if mandateID != "" && rt.MandateID != mandateID {
			continue
		}
		rows = append(rows, rt)
	}
	writeJSON(w, http.StatusOK, map[string]any{"mandate_retries": rows})
}

// handleGetMandate implements GET /mandates/{id}: the mandate with its
// effective status (lazy expiry applied). 404 on an unknown mandate.
func (s *server) handleGetMandate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	m, ok := s.ledgerFor(r).GetMandate(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrMandateNotFound.Error()})
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// handleDebitMandate implements POST /mandates/{id}/debits: one pull
// under the mandate's authorization (see ledger.DebitWithMandate,
// LG-125). 201 with the receipt (200 with duplicate: true on an
// idempotent replay); 404 on an unknown mandate; 422 when the mandate
// does not cover the debit (suspended/cancelled/expired, over the
// per-debit cap, wrong currency, frequency window used); the booking
// itself runs the full Post gate sequence, so frozen/overdraft/period
// rejections map exactly like POST /entries.
func (s *server) handleDebitMandate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req mandateDebitRequest
	if !s.decodeRequestBody(w, r, &req) {
		return
	}
	receipt, err := s.ledgerFor(r).DebitWithMandate(r.PathValue("id"), ledger.MandateDebit{
		ID:             req.ID,
		AmountCents:    req.AmountCents,
		Currency:       req.Currency,
		Memo:           req.Memo,
		ExternalRef:    req.ExternalRef,
		Attachments:    req.Attachments,
		Metadata:       req.Metadata,
		IdempotencyKey: req.IdempotencyKey,
	})
	if err != nil {
		if writeMandateError(w, err) {
			return
		}
		s.writePostError(w, err)
		return
	}
	if receipt.Duplicate {
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// handleListMandateDebits implements GET /mandates/{id}/debits: the
// journal entries debited under the mandate, in debit order — the
// per-mandate reconciliation query. Pagination follows the entries
// listing: limit (1..1000, default 100) and cursor (the entry ID the
// page starts after). 404 on an unknown mandate.
func (s *server) handleListMandateDebits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	limit := 100
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1000 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": ledger.ErrInvalidLimit.Error()})
			return
		}
		limit = n
	}
	page, next, err := s.ledgerFor(r).MandateDebits(r.PathValue("id"), q.Get("cursor"), limit)
	if err != nil {
		if writeMandateError(w, err) {
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mandate_id":  r.PathValue("id"),
		"debits":      page,
		"next_cursor": next,
	})
}

// handleSuspendMandate implements POST /mandates/{id}/suspend: pauses
// the mandate's authorization (see ledger.SuspendMandate). 404 on an
// unknown mandate; 422 when the mandate is not active or has expired.
func (s *server) handleSuspendMandate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	m, err := s.ledgerFor(r).SuspendMandate(r.PathValue("id"))
	if err != nil {
		if writeMandateError(w, err) {
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// handleResumeMandate implements POST /mandates/{id}/resume: moves a
// suspended mandate back to active (see ledger.ResumeMandate). 404 on
// an unknown mandate; 422 when the mandate is not suspended or its
// validity window has passed.
func (s *server) handleResumeMandate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	m, err := s.ledgerFor(r).ResumeMandate(r.PathValue("id"))
	if err != nil {
		if writeMandateError(w, err) {
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// handleCancelMandate implements POST /mandates/{id}/cancel: terminally
// cancels the mandate (see ledger.CancelMandate). 404 on an unknown
// mandate; 422 when the mandate is not active/suspended or has expired.
func (s *server) handleCancelMandate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	m, err := s.ledgerFor(r).CancelMandate(r.PathValue("id"))
	if err != nil {
		if writeMandateError(w, err) {
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// handleExpireMandates implements POST /mandates/expire: marks every
// mandate past its ValidUntil as expired (see ledger.ExpireMandates).
// Expiry is lazy by predicate everywhere else; the sweep exists for
// observability. Always 200 with the marked count.
func (s *server) handleExpireMandates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"expired": s.ledgerFor(r).ExpireMandates(),
	})
}

// preauthRequest is the body of POST /mandates/{id}/preauth: one
// pre-authorization — AmountCents of the mandate's pull limit frozen
// for a future direct debit, without posting anything. ExpiresAt is
// RFC3339 and required: authorizations are always time-bound. Currency
// empty means the mandate's currency. The id is the pre-authorization's
// reference.
type preauthRequest struct {
	ID             string    `json:"id"`
	AmountCents    int64     `json:"amount_cents"`
	Currency       string    `json:"currency"`
	ExpiresAt      time.Time `json:"expires_at"`
	IdempotencyKey string    `json:"idempotency_key"`
}

// preauthCaptureRequest is the body of
// POST /mandates/{id}/preauth/{preauth_id}/capture: settles the whole
// pre-authorization as a real direct-debit posting under the capture ID
// (see ledger.CapturePreAuth, LG-192). Captures are single-shot and
// full-amount — the reservation is converted, not partially settled.
type preauthCaptureRequest struct {
	ID             string            `json:"id"`
	IdempotencyKey string            `json:"idempotency_key"`
	ExternalRef    string            `json:"external_ref"`
	Attachments    []string          `json:"attachments"`
	Metadata       map[string]string `json:"metadata"`
}

// handleAuthorizePreAuth implements POST /mandates/{id}/preauth:
// freezes AmountCents of the mandate's pull limit without posting
// (see ledger.AuthorizePreAuth, LG-192). 201 with the pre-authorization
// (200 with duplicate: true on an idempotent replay); 404 on an unknown
// mandate; 422 when the mandate does not cover the authorization
// (suspended/cancelled/expired, over the per-debit cap, wrong currency,
// frequency window already occupied by a debit or another active
// pre-authorization); 400 on field errors.
func (s *server) handleAuthorizePreAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req preauthRequest
	if !s.decodeRequestBody(w, r, &req) {
		return
	}
	p, duplicate, err := s.ledgerFor(r).AuthorizePreAuth(ledger.PreAuth{
		ID:             req.ID,
		MandateID:      r.PathValue("id"),
		AmountCents:    req.AmountCents,
		Currency:       req.Currency,
		ExpiresAt:      req.ExpiresAt,
		IdempotencyKey: req.IdempotencyKey,
	})
	if err != nil {
		if writeMandateError(w, err) {
			return
		}
		s.writePostError(w, err)
		return
	}
	if duplicate {
		writeJSON(w, http.StatusOK, map[string]any{"preauth": p, "duplicate": true})
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

// handleCapturePreAuth implements
// POST /mandates/{id}/preauth/{preauth_id}/capture: converts the
// pre-authorization into a real direct-debit posting through the full
// Post validation sequence (see ledger.CapturePreAuth, LG-192). 201
// with the receipt (200 with duplicate: true on an idempotent replay);
// 404 on an unknown mandate or pre-authorization (or a
// pre-authorization under a different mandate); 422 when the
// pre-authorization is captured/released/expired or the mandate no
// longer authorizes the pull; the booking itself runs the full Post
// gate sequence, so frozen/overdraft/period rejections map exactly like
// POST /entries.
func (s *server) handleCapturePreAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req preauthCaptureRequest
	if !s.decodeRequestBody(w, r, &req) {
		return
	}
	receipt, err := s.ledgerFor(r).CapturePreAuth(r.PathValue("id"), ledger.PreAuthCapture{
		ID:             req.ID,
		PreAuthID:      r.PathValue("preauth_id"),
		IdempotencyKey: req.IdempotencyKey,
		ExternalRef:    req.ExternalRef,
		Attachments:    req.Attachments,
		Metadata:       req.Metadata,
	})
	if err != nil {
		if writeMandateError(w, err) {
			return
		}
		s.writePostError(w, err)
		return
	}
	if receipt.Duplicate {
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// handleReleasePreAuth implements
// POST /mandates/{id}/preauth/{preauth_id}/release: drops the
// pre-authorization without settling anything (see
// ledger.ReleasePreAuth). 200 with the pre-authorization; 404 on an
// unknown mandate or pre-authorization. Releasing an already-terminal
// pre-authorization is a no-op that returns it as-is.
func (s *server) handleReleasePreAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	// The route names the mandate: the ledger rejects a pre-authorization
	// under a different mandate before anything mutates (see
	// ledger.ReleasePreAuth).
	p, err := s.ledgerFor(r).ReleasePreAuth(r.PathValue("id"), r.PathValue("preauth_id"))
	if err != nil {
		if writeMandateError(w, err) {
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handleGetPreAuth implements
// GET /mandates/{id}/preauth/{preauth_id}: the pre-authorization with
// its effective status (lazy expiry applied). 404 on an unknown mandate
// or pre-authorization.
func (s *server) handleGetPreAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if _, ok := s.ledgerFor(r).GetMandate(r.PathValue("id")); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrMandateNotFound.Error()})
		return
	}
	p, ok := s.ledgerFor(r).GetPreAuth(r.PathValue("preauth_id"))
	if !ok || p.MandateID != r.PathValue("id") {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrPreAuthNotFound.Error()})
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handleListMandatePreAuths implements GET /mandates/{id}/preauth: every
// pre-authorization under the mandate with its effective status, sorted
// by ID. 404 on an unknown mandate. The optional ?status= narrows the
// list to one effective lifecycle state (LG-545) — the active queue
// still reserving mandate limit, the expired queue awaiting cleanup,
// ... — matched on the effective status, so a lazily expired
// authorization reads as expired, never active; a missing, empty, or
// whitespace-only value lists everything, any other value is 400
// invalid status (never an empty list, and validated before the
// mandate lookup), and a valid status with no match is
// {"mandate_id": ..., "preauths": []}, never null. The envelope is
// unchanged. Read-only: no audit event, no metrics.
//
//	curl -s localhost:8080/mandates/m-sub/preauth
//	curl -s 'localhost:8080/mandates/m-sub/preauth?status=active'
func (s *server) handleListMandatePreAuths(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var preauths []ledger.PreAuth
	var err error
	if status := strings.TrimSpace(r.URL.Query().Get("status")); status != "" {
		preauths, err = s.ledgerFor(r).ListMandatePreAuthsByStatus(r.PathValue("id"), status)
	} else {
		preauths, err = s.ledgerFor(r).ListMandatePreAuths(r.PathValue("id"))
	}
	if err != nil {
		if writeMandateError(w, err) {
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mandate_id": r.PathValue("id"),
		"preauths":   preauths,
	})
}

// handleExpirePreAuths implements POST /mandates/preauth/expire: marks
// every pre-authorization past its ExpiresAt as expired (see
// ledger.ExpirePreAuths). Expiry is lazy by predicate everywhere else;
// the sweep exists for observability. Always 200 with the marked count.
func (s *server) handleExpirePreAuths(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"expired": s.ledgerFor(r).ExpirePreAuths(),
	})
}

// createRevaluationRequest is the body of POST /revaluations. AsOf is
// RFC3339 and optional (default now); it is the measurement time — it
// timestamps the revaluation entries, keys their deterministic IDs, and
// gates the period check. BaseCurrency is required: the reporting
// currency every foreign balance is remeasured into.
type createRevaluationRequest struct {
	AsOf         string `json:"asof"`
	BaseCurrency string `json:"base_currency"`
}

// handleCreateRevaluation implements POST /revaluations, the period-end FX
// revaluation (see ledger.RevalueBalances): every non-base-currency
// balance is remeasured at the current FX rate table, and the unrealized
// gain/loss since the last revaluation is booked as ordinary journal
// entries against the configured revaluation P&L account.
//
// The run is best-effort per (account, currency), not atomic: the 200
// response carries the full report with each item's outcome (revalued,
// unchanged, skipped_*, failed), so one missing rate or frozen account
// never blocks the rest. Only actually committed entries move
// ledger_revaluations_total. A malformed base currency or asof returns
// 400; a missing revaluation P&L account configuration returns 400 with
// a message telling the operator to configure it.
func (s *server) handleCreateRevaluation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req createRevaluationRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	var asOf time.Time
	if req.AsOf != "" {
		var err error
		asOf, err = time.Parse(time.RFC3339, req.AsOf)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid asof: want RFC3339"})
			return
		}
	}

	report, err := s.ledgerFor(r).RevalueBalances(asOf, req.BaseCurrency)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// ledger_revaluations_total counts committed revaluation entries, not
	// runs or requests: only booked gains/losses move it.
	s.metrics.RevaluationsTotal.Add(uint64(len(report.Entries)))
	writeJSON(w, http.StatusOK, report)
}

// decodeJSONBody decodes a JSON request body with the same transport
// contract as POST /entries: bounded body, strict decoding (unknown
// fields fail fast), no trailing garbage. It returns false after writing
// the error response when decoding fails. Callers must check the HTTP
// method before calling it; it always closes the body.
type createTransferScheduleRequest struct {
	ScheduleID  string           `json:"schedule_id"`
	FromAccount ledger.AccountID `json:"from_account"`
	ToAccount   ledger.AccountID `json:"to_account"`
	AmountCents int64            `json:"amount_cents"`
	Currency    string           `json:"currency"`
	ToCurrency  string           `json:"to_currency"`
	FXAccount   ledger.AccountID `json:"fx_account"`
	FeeCents    int64            `json:"fee_cents"`
	FeeAccount  ledger.AccountID `json:"fee_account"`
	SkipFee     bool             `json:"skip_fee"`
	Memo        string           `json:"memo"`
	// Interval is a Go duration string ("24h", "168h"): the fixed cadence
	// between runs. Cron expressions are not supported.
	Interval string `json:"interval"`
	// NextRunAt is RFC3339: the nominal due time of the first run. A past
	// time fires on the next sweep.
	NextRunAt string `json:"next_run_at"`
	// EndsAt is RFC3339, optional: the plan completes once the next run
	// would fall after it.
	EndsAt string `json:"ends_at"`
	// BusinessDayCadence opts into business-day settlement (LG-95):
	// after firing, NextRunAt advances T+N business days instead of a
	// fixed duration.
	BusinessDayCadence bool   `json:"business_day_cadence"`
	IdempotencyKey     string `json:"idempotency_key"`
}

// handleCreateTransferSchedule implements POST /transfer-schedules: it
// registers a recurring transfer plan (see ledger.TransferSchedule).
// A first-time schedule returns 201; a duplicate idempotency key returns
// 200 with the original schedule and duplicate=true; malformed requests
// return 400. Firing is done by the background schedule sweeper (see
// LEDGER_SCHEDULE_SWEEP_INTERVAL), not by this endpoint.
func (s *server) handleCreateTransferSchedule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req createTransferScheduleRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	interval, err := time.ParseDuration(req.Interval)
	if err != nil || interval <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid interval: must be a positive Go duration string (e.g. \"24h\")"})
		return
	}
	var nextRunAt time.Time
	if req.NextRunAt != "" {
		nextRunAt, err = time.Parse(time.RFC3339, req.NextRunAt)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid next_run_at: must be RFC3339"})
			return
		}
	}
	var endsAt time.Time
	if req.EndsAt != "" {
		endsAt, err = time.Parse(time.RFC3339, req.EndsAt)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid ends_at: must be RFC3339"})
			return
		}
	}

	id := req.ScheduleID
	if id == "" {
		id = newID()
	}
	sched, duplicate, err := s.ledgerFor(r).CreateTransferSchedule(ledger.TransferSchedule{
		ID:                 id,
		From:               req.FromAccount,
		To:                 req.ToAccount,
		AmountCents:        req.AmountCents,
		Currency:           req.Currency,
		ToCurrency:         req.ToCurrency,
		FXAccount:          req.FXAccount,
		FeeCents:           req.FeeCents,
		FeeAccount:         req.FeeAccount,
		SkipFee:            req.SkipFee,
		Memo:               req.Memo,
		Interval:           interval,
		NextRunAt:          nextRunAt,
		EndsAt:             endsAt,
		IdempotencyKey:     req.IdempotencyKey,
		BusinessDayCadence: req.BusinessDayCadence,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		writeJSON(w, http.StatusOK, map[string]any{"schedule": sched, "duplicate": true})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"schedule": sched, "duplicate": false})
}

// handleGetTransferFeeSplit implements GET /transfers/{id}/fee-split,
// the operator disclosure of a transfer's fee split (see
// ledger.TransferFeeSplit): the total fee and each recipient's booked
// share, in recipient order. An unknown transfer ID and a transfer that
// posted no fee split (no fee leg, or a single fee account) are both
// 404; the no-split error carries a hint explaining when fee_splits is
// present.
func (s *server) handleGetTransferFeeSplit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	detail, err := s.ledgerFor(r).TransferFeeSplit(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// handleListTransferSchedules implements GET /transfer-schedules
// (LG-554): lists every recurring transfer plan sorted by ID, the
// operator inventory of which plans are still firing and which are
// held or terminal. ?status=active|paused|cancelled|completed narrows
// the list — exact, case-sensitive, TrimSpace'd; missing, empty, or
// whitespace-only means no filter. Any other status value is 400
// naming the enum (never an empty list). The envelope is
// {"transfer_schedules": [...]}, empty is [], never null, and each row
// is the same record GET /transfer-schedules/{id} returns. Read-only:
// no audit event, no metrics, and no sweep — an active plan past its
// ends_at still reads active until a sweep completes it. The API-key
// scope gate needs read:ledger for every GET, so the bare list is
// covered exactly like GET /transfer-schedules/{id} (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/transfer-schedules
//	curl -s 'localhost:8080/transfer-schedules?status=paused'
func (s *server) handleListTransferSchedules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	var schedules []ledger.TransferSchedule
	if status == "" {
		schedules = s.ledgerFor(r).ListTransferSchedules()
	} else {
		var err error
		schedules, err = s.ledgerFor(r).ListTransferSchedulesByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want active, paused, cancelled, or completed"})
			return
		}
	}
	if schedules == nil {
		schedules = []ledger.TransferSchedule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"transfer_schedules": schedules})
}

// handleGetTransferSchedule implements GET /transfer-schedules/{id}.
func (s *server) handleGetTransferSchedule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	sched, err := s.ledgerFor(r).GetTransferSchedule(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, sched)
}

// handleListScheduleRuns implements GET /transfer-schedules/{id}/runs:
// the schedule's run history, newest first. ?limit=N caps the rows.
// The optional ?status= narrows the history to one run outcome
// (LG-546) — the failed queue an operator works when a recurring
// payment keeps rejecting, or the fired queue confirming what actually
// booked — with the predicate applied before the ?limit= cap, so a
// small limit can never hide older failures behind newer successes; a
// missing, empty, or whitespace-only value lists everything, any other
// value is 400 invalid status (never an empty list, and validated
// before the schedule lookup), and a valid status with no match is
// {"schedule_id": ..., "runs": []}, never null. The envelope is
// unchanged. Read-only: no audit event, no metrics.
//
//	curl -s localhost:8080/transfer-schedules/rent/runs
//	curl -s 'localhost:8080/transfer-schedules/rent/runs?status=failed&limit=10'
func (s *server) handleListScheduleRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid limit: must be a non-negative integer"})
			return
		}
	}
	id := r.PathValue("id")
	var runs []ledger.ScheduleRun
	var err error
	if status := strings.TrimSpace(r.URL.Query().Get("status")); status != "" {
		runs, err = s.ledgerFor(r).ListScheduleRunsByStatus(id, status, limit)
	} else {
		runs, err = s.ledgerFor(r).ListScheduleRuns(id, limit)
	}
	if err != nil {
		if errors.Is(err, ledger.ErrInvalidScheduleRunStatus) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedule_id": id, "runs": runs})
}

// handlePreviewTransferSchedule implements GET
// /transfer-schedules/{id}/preview: a read-only dry-run preview of the
// schedule's nominal firings inside ?horizon= (a Go duration string like
// "24h"; default 24h, max is the live preview-horizon cap (8760h by
// default, revisable via ledger.SetSchedulePreviewMaxHorizon, LG-399),
// the full PostTransfer chain (see ledger.PreviewSchedule). Unknown
// schedule IDs are 404; unparsable or out-of-range horizons are 400.
// Nothing fires and nothing is recorded — the schedule's state and the
// ledger are untouched.
func (s *server) handlePreviewTransferSchedule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	horizon := 24 * time.Hour
	if raw := r.URL.Query().Get("horizon"); raw != "" {
		// LG-399: the bound is the live horizon cap, not the
		// construction-time 8760h — an operator who loosened it
		// via SetSchedulePreviewMaxHorizon must see the same
		// window here as through the Go API.
		maxHorizon := s.ledgerFor(r).SchedulePreviewMaxHorizon()
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 || d > maxHorizon {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid horizon: must be a positive Go duration like \"24h\", at most %s", maxHorizon)})
			return
		}
		horizon = d
	}
	id := r.PathValue("id")
	preview, err := s.ledgerFor(r).PreviewSchedule(id, horizon)
	if err != nil {
		if errors.Is(err, ledger.ErrScheduleNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

// scheduleTransition runs one pause/resume/cancel transition for
// POST /transfer-schedules/{id}/{pause,resume,cancel}.
func (s *server) scheduleTransition(w http.ResponseWriter, r *http.Request, action string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	var sched ledger.TransferSchedule
	var err error
	switch action {
	case "pause":
		sched, err = s.ledgerFor(r).PauseTransferSchedule(id)
	case "resume":
		sched, err = s.ledgerFor(r).ResumeTransferSchedule(id)
	case "cancel":
		sched, err = s.ledgerFor(r).CancelTransferSchedule(id)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown action"})
		return
	}
	if err != nil {
		if errors.Is(err, ledger.ErrScheduleNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrScheduleBadTransition) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, sched)
}

func (s *server) decodeJSONBody(w http.ResponseWriter, r *http.Request, v any) bool {
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return false
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return false
	}
	return true
}

type createHoldRequest struct {
	HoldID         string           `json:"hold_id"`
	Account        ledger.AccountID `json:"account"`
	AmountCents    int64            `json:"amount_cents"`
	Currency       string           `json:"currency"`
	ExpiresAt      time.Time        `json:"expires_at"`
	IdempotencyKey string           `json:"idempotency_key"`
}

// handleCreateHold implements POST /holds, the authorization half of the
// auth/capture flow: it reserves amount_cents of the account's available
// funds until expires_at (RFC3339) without moving any money through the
// journal. While the hold is active, GET /accounts/{id}/balance reports
// available_cents = balance_cents - held. The server generates hold_id
// when the client omits it.
//
// A first-time hold returns 201; a duplicate idempotency key returns 200
// with the original hold; malformed requests return 400; a hold on a
// frozen account returns 403; a hold the account's available funds cannot
// cover returns 422, as does a hold whose expiry lies past the live
// maximum hold duration (LG-312, ErrHoldExceedsMaxDuration). The currency
// field is optional and defaults to USD; when given it must be a
// 3-letter uppercase ISO 4217 code. expires_at is required —
// authorizations are always time-bound.
func (s *server) handleCreateHold(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.HoldsTotal.Add(1)
	var req createHoldRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	id := req.HoldID
	if id == "" {
		id = newID()
	}
	held, duplicate, err := s.ledgerFor(r).Hold(ledger.Hold{
		ID:             id,
		Account:        req.Account,
		AmountCents:    req.AmountCents,
		Currency:       req.Currency,
		ExpiresAt:      req.ExpiresAt,
		IdempotencyKey: req.IdempotencyKey,
		CreatedAt:      time.Now(),
	})
	if err != nil {
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientAvailableFunds) {
			s.metrics.HoldRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		// A hold whose expiry lies past the live maximum hold
		// duration (LG-312) is a 422-class semantic rejection
		// like insufficient funds, so it rides the same
		// ledger_hold_rejections_total counter — no separate
		// counter is needed for this path.
		if errors.Is(err, ledger.ErrHoldExceedsMaxDuration) {
			s.metrics.HoldRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		s.metrics.HoldIdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, held)
		return
	}
	writeJSON(w, http.StatusCreated, held)
}

type captureHoldRequest struct {
	CaptureID      string            `json:"capture_id"`
	ToAccount      ledger.AccountID  `json:"to_account"`
	AmountCents    int64             `json:"amount_cents"`
	IdempotencyKey string            `json:"idempotency_key"`
	ExternalRef    string            `json:"external_ref"`
	Attachments    []string          `json:"attachments"`
	Metadata       map[string]string `json:"metadata"`
}

// handleCaptureHold implements POST /holds/{id}/capture, the settlement
// half of the auth/capture flow: it posts amount_cents (which must not
// exceed the held amount) as a double-entry journal entry from the held
// account to to_account, in the hold's currency, and consumes the hold —
// the un-captured remainder is released back to available funds
// automatically (see released_cents in the receipt). The server generates
// capture_id when the client omits it.
//
// A first-time capture returns 201 with the receipt; a duplicate
// idempotency key returns 200 with the original receipt; an unknown hold
// returns 404; a capture on a frozen account returns 403; a capture that
// exceeds the hold, targets a captured/released hold, targets an expired
// hold, or would overdraw an overdraft-protected held account returns 422.
func (s *server) handleCaptureHold(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "hold id required"})
		return
	}
	s.metrics.CapturesTotal.Add(1)
	var req captureHoldRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	captureID := req.CaptureID
	if captureID == "" {
		captureID = newID()
	}
	receipt, err := s.ledgerFor(r).Capture(ledger.Capture{
		ID:             captureID,
		HoldID:         id,
		To:             req.ToAccount,
		AmountCents:    req.AmountCents,
		IdempotencyKey: req.IdempotencyKey,
		ExternalRef:    req.ExternalRef,
		Attachments:    req.Attachments,
		Metadata:       req.Metadata,
		CreatedAt:      time.Now(),
	})
	if err != nil {
		if errors.Is(err, ledger.ErrHoldNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountDenied) {
			s.metrics.DenylistRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCaptureExceedsHold) ||
			errors.Is(err, ledger.ErrHoldNotActive) ||
			errors.Is(err, ledger.ErrHoldExpired) {
			s.metrics.HoldRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBudgetExceeded) {
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if receipt.Duplicate {
		s.metrics.CaptureIdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// partialCaptureHoldRequest is the body of POST
// /holds/{id}/capture/partial: settle one slice of an authorization
// hold as a real money movement. capture_seq is the caller-allocated
// 1-based sequence number of this partial capture: together with the
// hold ID it is the operation's idempotency identity, and the journal
// entry is booked under the deterministic "<holdID>/capture/<seq>" ID.
type partialCaptureHoldRequest struct {
	CaptureSeq  int               `json:"capture_seq"`
	ToAccount   ledger.AccountID  `json:"to_account"`
	AmountCents int64             `json:"amount_cents"`
	ExternalRef string            `json:"external_ref"`
	Attachments []string          `json:"attachments"`
	Metadata    map[string]string `json:"metadata"`
}

// handlePartialCaptureHold implements POST /holds/{id}/capture/partial,
// the e-commerce / hotel slice of the auth/capture flow: it posts
// amount_cents (which must not exceed the hold's remaining cents) as a
// double-entry journal entry from the held account to to_account, in the
// hold's currency, under the deterministic "<holdID>/capture/<seq>"
// entry ID. The hold stays active for further partial captures until the
// cumulative captures reach the original hold amount.
//
// A first-time partial capture returns 201 with the receipt; a replay of
// the same (holdID, captureSeq) returns 200 with the original receipt;
// an unknown hold returns 404; a partial capture on a frozen account
// returns 403; a partial capture that exceeds the hold's remaining
// cents, targets a captured/released hold, targets an expired hold, or
// would overdraw an overdraft-protected held account returns 422.
func (s *server) handlePartialCaptureHold(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "hold id required"})
		return
	}
	s.metrics.PartialCapturesTotal.Add(1)
	var req partialCaptureHoldRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	receipt, err := s.ledgerFor(r).CapturePartial(ledger.PartialCapture{
		HoldID:      id,
		To:          req.ToAccount,
		CaptureSeq:  req.CaptureSeq,
		AmountCents: req.AmountCents,
		ExternalRef: req.ExternalRef,
		Attachments: req.Attachments,
		Metadata:    req.Metadata,
		CreatedAt:   time.Now(),
	})
	if err != nil {
		if errors.Is(err, ledger.ErrHoldNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountOverdraft) {
			s.metrics.OverdraftRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountDenied) {
			s.metrics.DenylistRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrPeriodClosed) {
			s.metrics.PeriodRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCaptureExceedsHold) ||
			errors.Is(err, ledger.ErrHoldNotActive) ||
			errors.Is(err, ledger.ErrHoldExpired) {
			s.metrics.HoldRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBudgetExceeded) {
			s.metrics.BudgetRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if receipt.Duplicate {
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// handleReleaseHold implements POST /holds/{id}/release: drops the hold
// without settling anything, returning its reserved funds to available.
// Release is idempotent — releasing an already-released or expired hold
// is a no-op returning the hold — and works on frozen accounts (it frees
// funds rather than moving money). An unknown hold returns 404. The
// request takes no body.
func (s *server) handleReleaseHold(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "hold id required"})
		return
	}
	s.metrics.ReleasesTotal.Add(1)
	h, err := s.ledgerFor(r).Release(id)
	if err != nil {
		if errors.Is(err, ledger.ErrHoldNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, h)
}

// handleListHolds implements GET /holds (LG-556): lists every
// authorization hold sorted by ID, the operator inventory of
// pre-authorization reservations — how much is frozen, on which
// accounts, and which holds are still active.
// ?status=active|captured|released|expired narrows the list — exact,
// case-sensitive, TrimSpace'd; missing, empty, or whitespace-only
// means no filter. Any other status value is 400 naming the enum
// (never an empty list). ?account= narrows to one account's holds
// (exact, case-sensitive internal AccountID, TrimSpace'd; missing,
// empty, or whitespace-only means no filter, an unknown account is
// an empty list, never 404) and composes with ?status= as an
// intersection by hold ID, keeping ID order. The envelope is
// {"holds": [...]}, empty is [], never null. An active hold past its
// expires_at reads expired — expiry is lazy, as in the
// available-balance predicate — but the read never sweeps: the stored
// record keeps its active status (and no audit event lands) until
// POST /holds/expire or the background sweeper marks it. Read-only
// otherwise: no audit event, no metrics. The API-key scope gate needs
// read:ledger for every GET, so the bare list is covered exactly like
// the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/holds
//	curl -s 'localhost:8080/holds?status=active&account=card-42'
func (s *server) handleListHolds(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	// Each present filter contributes one ID-ordered list; the answer
	// is their intersection by hold ID, in the first list's order
	// (the term-deposit status/account composition precedent). The
	// status list already carries the lazy-expiry normalization, so
	// the intersection filters on the effective status.
	var lists [][]ledger.Hold
	if status != "" {
		byStatus, err := s.ledgerFor(r).HoldsByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want active, captured, released, or expired"})
			return
		}
		lists = append(lists, byStatus)
	}
	if account != "" {
		lists = append(lists, s.ledgerFor(r).HoldsByAccount(account))
	}
	var holds []ledger.Hold
	if len(lists) == 0 {
		holds = s.ledgerFor(r).ListHolds()
	} else {
		holds = lists[0]
		for _, other := range lists[1:] {
			keep := make(map[string]struct{}, len(other))
			for _, h := range other {
				keep[h.ID] = struct{}{}
			}
			next := make([]ledger.Hold, 0, len(holds))
			for _, h := range holds {
				if _, ok := keep[h.ID]; ok {
					next = append(next, h)
				}
			}
			holds = next
		}
	}
	if holds == nil {
		holds = []ledger.Hold{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"holds": holds})
}

// handleGetHold implements GET /holds/{id} (LG-562): the single-hold
// read-back for an operator who already holds a hold ID — status,
// frozen amount, account, and expiry of one pre-authorization
// reservation without pulling the whole GET /holds inventory and
// filtering client-side. An unknown ID is 404 {"error": "hold not
// found"} (the handleGetPayout shape); tenant isolation falls out of
// ledgerFor, so another tenant's ID is equally unknown. The status
// reported is the effective one, matching the list view: an active
// hold past its expires_at reads expired — expiry is lazy — but the
// normalization touches only the response copy, never the stored
// record, and emits no audit event; the expire sweep still owns the
// real transition. Read-only otherwise: no metrics. The API-key
// scope gate needs read:ledger for every GET, so the read is covered
// exactly like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/holds/h-42
func (s *server) handleGetHold(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "hold id required"})
		return
	}
	h, ok := s.ledgerFor(r).GetHold(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "hold not found"})
		return
	}
	if h.Status == ledger.HoldStatusActive && !time.Now().Before(h.ExpiresAt) {
		h.Status = ledger.HoldStatusExpired
	}
	writeJSON(w, http.StatusOK, h)
}

// handleListBalanceWatches implements GET /balance-watches (LG-563):
// lists every configured balance threshold watch sorted by (account,
// currency), the operator inventory of alert bands — which accounts
// are watched, in which currencies, and at what low/high levels —
// without waiting for a balance_threshold_breached event or reading
// the deployment's LEDGER_BALANCE_WATCHES value to learn what is
// actually configured. ?account= and ?currency= narrow the list,
// exact and case-sensitive, TrimSpace'd; missing, empty, or
// whitespace-only means no filter, an unknown account or currency is
// an empty list, never 404, and present filters compose as an
// intersection keeping (account, currency) order. The envelope is
// {"watches": [...]}, empty is [], never null; an unset side is
// absent (omitempty on ledger.BalanceWatch). Pure config inventory:
// no current balances, no breach state, no audit event, no metrics.
// The API-key scope gate needs read:ledger for every GET, so the bare
// list is covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/balance-watches
//	curl -s 'localhost:8080/balance-watches?account=cust-123&currency=USD'
func (s *server) handleListBalanceWatches(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	watches := make([]ledger.BalanceWatch, 0)
	for _, watch := range s.ledgerFor(r).ListBalanceWatches() {
		if account != "" && string(watch.Account) != account {
			continue
		}
		if currency != "" && watch.Currency != currency {
			continue
		}
		watches = append(watches, watch)
	}
	writeJSON(w, http.StatusOK, map[string]any{"watches": watches})
}

// handleExpireHolds implements POST /holds/expire: the operator-facing
// sweep that marks every hold whose ExpiresAt has passed as expired and
// reports how many were marked. Expiry is lazy — expired holds already
// count as inactive for available-balance purposes before the sweep — so
// this endpoint is observability and bookkeeping, not a correctness
// gate. It returns 200 {"expired": N}.
func (s *server) handleExpireHolds(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.HoldSweeps.Add(1)
	writeJSON(w, http.StatusOK, map[string]any{"expired": s.ledgerFor(r).ExpireHolds()})
}

// handleListSLAWatches implements GET /sla/watches (LG-561): lists
// every settlement-SLA watch sorted by ID, the operator inventory of
// payments still inside their rail's SLA clock and those that already
// breached — without waiting for a sla_breached audit event to learn
// a payment is late. ?kind=payout|transfer,
// ?rail=fednow|rtp|sepa|swift|gpi|ach, ?state=open|closed, and
// ?breached=true|false narrow the list, TrimSpace'd; missing, empty,
// or whitespace-only means no filter. Kind, state, and breached match
// exactly and case-sensitively; the rail name is normalized
// (lowercased) exactly as on the write path, so ?rail=FedNow matches
// fednow watches. State is derived: open means the watch has not
// closed yet, closed means it resolved settled, failed, or rejected;
// breached is the sticky flag, so a watch that settled late still
// matches ?breached=true. Any other kind, rail, state, or breached
// value is 400 naming the enum (never an empty list). Present filters
// compose as an intersection by watch ID, ID order kept. The envelope
// is {"sla_watches": [...]}, empty is [], never null. Read-only: no
// audit event, no metrics, and the read never evaluates the clocks
// (POST /sla/check owns breach firing). The API-key scope gate needs
// read:ledger for every GET, so the bare list is covered exactly like
// the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/sla/watches
//	curl -s 'localhost:8080/sla/watches?state=open&breached=true'
func (s *server) handleListSLAWatches(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	// Each present filter contributes one ID-ordered list; the answer
	// is their intersection by watch ID, in the first list's order
	// (the handleListRfPs four-filter composition precedent).
	var lists [][]ledger.SLAWatch
	if kind := strings.TrimSpace(q.Get("kind")); kind != "" {
		byKind, err := s.ledgerFor(r).ListSLAWatchesByKind(kind)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid kind: want payout or transfer"})
			return
		}
		lists = append(lists, byKind)
	}
	if rail := strings.TrimSpace(q.Get("rail")); rail != "" {
		byRail, err := s.ledgerFor(r).ListSLAWatchesByRail(rail)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid rail: want fednow, rtp, sepa, swift, gpi, or ach"})
			return
		}
		lists = append(lists, byRail)
	}
	if state := strings.TrimSpace(q.Get("state")); state != "" {
		byState, err := s.ledgerFor(r).ListSLAWatchesByState(state)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid state: want open or closed"})
			return
		}
		lists = append(lists, byState)
	}
	if breached := strings.TrimSpace(q.Get("breached")); breached != "" {
		switch breached {
		case "true":
			lists = append(lists, s.ledgerFor(r).ListSLAWatchesByBreached(true))
		case "false":
			lists = append(lists, s.ledgerFor(r).ListSLAWatchesByBreached(false))
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid breached: want true or false"})
			return
		}
	}
	var watches []ledger.SLAWatch
	if len(lists) == 0 {
		watches = s.ledgerFor(r).SLAWatches()
	} else {
		watches = lists[0]
		for _, other := range lists[1:] {
			keep := make(map[string]struct{}, len(other))
			for _, rec := range other {
				keep[rec.ID] = struct{}{}
			}
			next := make([]ledger.SLAWatch, 0, len(watches))
			for _, rec := range watches {
				if _, ok := keep[rec.ID]; ok {
					next = append(next, rec)
				}
			}
			watches = next
		}
	}
	if watches == nil {
		watches = []ledger.SLAWatch{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sla_watches": watches})
}

// handleCheckSLA implements POST /sla/check (LG-185): the
// operator-facing sweep that evaluates the tenant's open settlement-SLA
// watches against the current time and fires breaches for watches past
// their rail's settlement deadline (see ledger.CheckSLAClocks). Like
// POST /holds/expire, it is observability and bookkeeping: breaches
// are evaluated on demand here (or by the background SLA sweeper),
// each breach emits one hash-chained sla_breached audit event and
// bumps the rail's ledger_sla_breaches_total{rail} counter. It returns
// 200 {"breached": [...]} with one entry per newly fired breach.
func (s *server) handleCheckSLA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	breached := s.ledgerFor(r).CheckSLAClocks(time.Now().UTC())
	out := make([]map[string]any, 0, len(breached))
	for _, b := range breached {
		out = append(out, map[string]any{
			"id":        b.ID,
			"kind":      b.Kind,
			"rail":      b.Rail,
			"opened_at": b.OpenedAt.UTC().Format(time.RFC3339),
			"deadline":  b.Deadline.UTC().Format(time.RFC3339),
			"fired_at":  b.FiredAt.UTC().Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"breached": out})
}

// raiseDisputeRequest is the body of POST /disputes. dispute_id is the
// caller-chosen dispute identity (replays return the original dispute),
// transfer_id names the posted same-currency transfer being disputed,
// reason_code is one of unauthorized/not_received/duplicate/fraud,
// amount_cents is the disputed slice of the transfer (at most the
// transfer's amount — partial disputes are allowed), and currency is
// optional (it defaults to the transfer's currency and must match it
// when given).
type raiseDisputeRequest struct {
	DisputeID      string `json:"dispute_id"`
	TransferID     string `json:"transfer_id"`
	ReasonCode     string `json:"reason_code"`
	AmountCents    int64  `json:"amount_cents"`
	Currency       string `json:"currency,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// handleRaiseDispute implements POST /disputes, the payer-initiated
// chargeback-style claim against a posted transfer (see
// ledger.RaiseDispute): it freezes the disputed amount on the payee's
// available balance through an authorization hold without journaling
// anything, so raising a dispute never double-charges.
//
// A first-time raise returns 201 with the dispute. Repeating the
// dispute ID (or the idempotency key) returns 200 with the originally
// raised dispute — the replay books nothing new, even if the payee's
// account was frozen afterwards. An unknown transfer ID returns 404;
// a transfer pending dual-control review returns 409; malformed
// requests (empty IDs, non-positive amount, unknown reason code,
// amount above the transfer's, currency mismatch) return 400; a frozen
// or closed payee account returns 403; a payee whose available funds
// cannot cover the disputed amount returns 422.
func (s *server) handleRaiseDispute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req raiseDisputeRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	d, duplicate, err := s.ledgerFor(r).RaiseDispute(ledger.Dispute{
		ID:             req.DisputeID,
		TransferID:     req.TransferID,
		ReasonCode:     req.ReasonCode,
		AmountCents:    req.AmountCents,
		Currency:       req.Currency,
		IdempotencyKey: req.IdempotencyKey,
	})
	if err != nil {
		if errors.Is(err, ledger.ErrDisputeTransferNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDisputeTransferPendingReview) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientAvailableFunds) {
			s.metrics.HoldRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		writeJSON(w, http.StatusOK, d)
		return
	}
	// ledger_disputes_raised_total counts committed dispute raises,
	// not requests: idempotent replays book nothing new and are not
	// counted twice.
	s.metrics.DisputesRaisedTotal.Add(1)
	writeJSON(w, http.StatusCreated, d)
}

// resolveDisputeRequest is the body of POST /disputes/{id}/resolve.
// uphold == true refunds the disputed amount to the payer (the payer
// wins); uphold == false releases the freeze hold only and the payee
// keeps the funds.
type resolveDisputeRequest struct {
	Uphold bool `json:"uphold"`
}

// handleResolveDispute implements POST /disputes/{id}/resolve, the
// terminal resolution of a transfer dispute (see
// ledger.ResolveDispute): open -> resolved, irreversibly. An upheld
// dispute refunds the payer by appending a partial reversal of the
// transfer's principal entry and releases the freeze hold; a rejected
// dispute releases the hold only.
//
// A first-time resolution returns 200 with the resolved dispute. An
// unknown dispute ID returns 404; resolving an already-resolved dispute
// returns 409 (resolution is terminal). An upheld refund rejected by
// the reversal's risk gates — a frozen payee (403), an
// overdraft-protected payee whose balance cannot cover the refund, or
// the reversal cap after a sibling dispute already refunded (409) —
// leaves the dispute open: the resolution never half-commits.
func (s *server) handleResolveDispute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req resolveDisputeRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "dispute id required"})
		return
	}

	d, err := s.ledgerFor(r).ResolveDispute(id, req.Uphold)
	if err != nil {
		s.writeDisputeResolutionError(w, err)
		return
	}
	// ledger_disputes_resolved_total counts committed resolutions:
	// upheld and rejected alike — the decision rides the
	// dispute_resolved audit and outbox events.
	s.metrics.DisputesResolvedTotal.Add(1)
	writeJSON(w, http.StatusOK, d)
}

// writeDisputeResolutionError maps the terminal dispute-resolution
// errors (see ledger.ResolveDispute and the representment adjudication
// in ledger.AdjudicateRepresentment, which resolves through the same
// atomic commit): unknown dispute 404, terminal states 409, account
// stops 403, risk-gate rejections 422, everything else 400.
func (s *server) writeDisputeResolutionError(w http.ResponseWriter, err error) {
	if errors.Is(err, ledger.ErrDisputeNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrDisputeAlreadyResolved) || errors.Is(err, ledger.ErrAlreadyReversed) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrAccountClosed) {
		s.metrics.ClosedRejections.Add(1)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrAccountFrozen) {
		s.metrics.FrozenRejections.Add(1)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrAccountSuspended) {
		s.metrics.SuspendedRejections.Add(1)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrAccountOverdraft) {
		s.metrics.OverdraftRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrDailyLimitExceeded) {
		s.metrics.DailyLimitRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrBudgetExceeded) {
		s.metrics.BudgetRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, ledger.ErrPeriodClosed) {
		s.metrics.PeriodRejections.Add(1)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
}

// submitRepresentmentRequest is the body of
// POST /disputes/{id}/representment: the payee's evidence package —
// document hashes plus an optional defense statement. At least one of
// the two is required; an empty package defends nothing.
type submitRepresentmentRequest struct {
	DocumentHashes []string `json:"document_hashes"`
	Statement      string   `json:"statement"`
}

// handleSubmitRepresentment implements POST /disputes/{id}/representment,
// the payee's second-phase defense against a filed chargeback claim
// (see ledger.SubmitRepresentment): one evidence package per dispute,
// submitted inside the 7-day evidence window.
//
// A first-time submission returns 201 with the representment.
// Resubmitting the same evidence returns 200 with the original — the
// replay books nothing new. An unknown dispute ID returns 404;
// submitting against a resolved dispute, a second package, or a
// closed window returns 409; malformed evidence returns 400.
func (s *server) handleSubmitRepresentment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req submitRepresentmentRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "dispute id required"})
		return
	}

	rep, duplicate, err := s.ledgerFor(r).SubmitRepresentment(id, req.DocumentHashes, req.Statement)
	if err != nil {
		if errors.Is(err, ledger.ErrDisputeNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDisputeAlreadyResolved) ||
			errors.Is(err, ledger.ErrRepresentmentAlreadySubmitted) ||
			errors.Is(err, ledger.ErrRepresentmentWindowExpired) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		writeJSON(w, http.StatusOK, rep)
		return
	}
	// ledger_representments_submitted_total counts first-time
	// submissions: idempotent replays book nothing new and are not
	// counted twice.
	s.metrics.RepresentmentsSubmittedTotal.Add(1)
	writeJSON(w, http.StatusCreated, rep)
}

// adjudicateRepresentmentRequest is the body of
// POST /disputes/{id}/adjudicate: the operator/arbiter's decision on
// the submitted evidence — "uphold" keeps the claim standing (the
// payer is refunded), "reverse" reverses it (the payee keeps the
// funds). Every adjudication names its adjudicator.
type adjudicateRepresentmentRequest struct {
	Decision    string `json:"decision"`
	Adjudicator string `json:"adjudicator"`
}

// handleAdjudicateRepresentment implements POST /disputes/{id}/adjudicate,
// the operator/arbiter's decision on the payee's representment (see
// ledger.AdjudicateRepresentment). The dispute resolves through the
// same atomic commit as POST /disputes/{id}/resolve, so an upheld
// refund rejected by the reversal's risk gates leaves the dispute
// open: the adjudication never half-commits.
//
// A first-time adjudication returns 200 with the resolved dispute. An
// unknown dispute ID returns 404; adjudicating without evidence, twice,
// or after resolution returns 409; an unknown decision or an empty
// adjudicator returns 400.
func (s *server) handleAdjudicateRepresentment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req adjudicateRepresentmentRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "dispute id required"})
		return
	}

	d, err := s.ledgerFor(r).AdjudicateRepresentment(id, req.Decision, req.Adjudicator)
	if err != nil {
		if errors.Is(err, ledger.ErrDisputeNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDisputeAlreadyResolved) ||
			errors.Is(err, ledger.ErrRepresentmentNotSubmitted) ||
			errors.Is(err, ledger.ErrRepresentmentAlreadyAdjudicated) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidRepresentmentDecision) ||
			errors.Is(err, ledger.ErrEmptyAdjudicator) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		// The adjudication resolved through the dispute resolution's
		// atomic commit: its risk-gate rejections map like a resolve.
		s.writeDisputeResolutionError(w, err)
		return
	}
	// ledger_representments_adjudicated_total counts committed
	// adjudications: uphold and reverse alike — the decision rides the
	// representment_adjudicated audit and outbox events.
	s.metrics.RepresentmentsAdjudicatedTotal.Add(1)
	writeJSON(w, http.StatusOK, d)
}

// handleGetRepresentment implements GET /disputes/{id}/representment
// (LG-609): returns the payee's submitted evidence package in a
// {"representment": {...}} envelope so an operator or arbiter can
// read back the document hashes, statement, evidence-window expiry
// and — after adjudication — the decision, adjudicator and
// adjudicated_at before (or after) deciding, instead of relying on
// the submission response. document_hashes is [] rather than null
// for a statement-only package. An unknown dispute and a known
// dispute with no evidence submitted are both 404 with distinct
// messages. Purely read-only: no audit event, no metrics, and no
// lazy window-expiry judgement — a package whose window has passed
// but that has not been swept still reads back as stored until
// SweepExpiredRepresentments runs. The API-key scope gate needs
// read:ledger for every GET, so this read is covered exactly like
// GET /disputes/{id} (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/disputes/d1/representment
func (s *server) handleGetRepresentment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "dispute id required"})
		return
	}
	l := s.ledgerFor(r)
	if _, ok := l.GetDispute(id); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrDisputeNotFound.Error()})
		return
	}
	rep, ok := l.GetRepresentment(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "ledger: dispute has no representment submitted"})
		return
	}
	if rep.DocumentHashes == nil {
		rep.DocumentHashes = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"representment": rep})
}

// handleListDisputes implements GET /disputes (LG-551): lists every
// transfer dispute oldest-first ((created_at, id) order, the order
// an operator works the chargeback queue in). ?status=open|resolved
// narrows the list — exact, case-sensitive, TrimSpace'd; missing,
// empty, or whitespace-only means no filter. Any other status value
// is 400 naming the enum (never an empty list). The envelope is
// {"disputes": [...]}, empty is [], never null. Read-only: no audit
// event, no metrics. The API-key scope gate needs read:ledger for
// every GET, so the bare list is covered exactly like
// GET /disputes/{id} (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/disputes
//	curl -s 'localhost:8080/disputes?status=open'
func (s *server) handleListDisputes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	var disputes []ledger.Dispute
	if status == "" {
		disputes = s.ledgerFor(r).ListDisputes()
	} else {
		byStatus, err := s.ledgerFor(r).ListDisputesByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want open or resolved"})
			return
		}
		disputes = byStatus
	}
	writeJSON(w, http.StatusOK, map[string]any{"disputes": disputes})
}

// handleGetDispute implements GET /disputes/{id}: the dispute with its
// current status (open until ResolveDispute moves it to resolved).
// 404 on an unknown dispute ID.
func (s *server) handleGetDispute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "dispute id required"})
		return
	}
	d, ok := s.ledgerFor(r).GetDispute(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrDisputeNotFound.Error()})
		return
	}
	writeJSON(w, http.StatusOK, d)
}

type openTermDepositRequest struct {
	ID          string           `json:"id"`
	Account     ledger.AccountID `json:"account"`
	AmountCents int64            `json:"amount_cents"`
	Currency    string           `json:"currency"`
	TermDays    int64            `json:"term_days"`
	RateBps     int64            `json:"rate_bps"`
	// RateTiers is the opt-in tiered rate ladder (LG-145), mutually
	// exclusive with rate_bps: [{min_cents, rate_bps}], first band at 0,
	// strictly ascending minima, rates 1..10000 bps.
	RateTiers      []ledger.InterestTier `json:"rate_tiers,omitempty"`
	IdempotencyKey string                `json:"idempotency_key"`
	// BusinessDayMaturity opts into business-day settlement (LG-95): a
	// MaturesAt landing on a non-business day moves to the next
	// business day.
	BusinessDayMaturity bool `json:"business_day_maturity"`
	// Rollover is the opt-in renewal policy (LG-139): when the maturity
	// sweep matures this deposit it opens the next term automatically.
	Rollover *ledger.RolloverPolicy `json:"rollover,omitempty"`
}

// handleOpenTermDeposit implements POST /term-deposits: locks
// amount_cents of the account's available funds until term_days from now
// (see ledger.OpenTermDeposit). The principal is off-journal —
// available_cents drops by the locked amount while balance_cents is
// untouched — and interest accrues via POST
// /term-deposits/{id}/accrue. The server generates the deposit ID when
// the client omits it.
//
// A first-time open returns 201; a duplicate idempotency key returns 200
// with the original deposit; malformed requests return 400; an open on a
// frozen or closed account returns 403; an open the account's available
// funds cannot cover returns 422. The currency field is optional and
// defaults to USD; when given it must be a 3-letter uppercase ISO 4217
// code. term_days must be 1..36500 and rate_bps 1..10000 — or, for
// tiered deposits (LG-145), rate_tiers carries [{min_cents, rate_bps}]
// (mutually exclusive with rate_bps, first band at 0, strictly ascending
// minima, rates 1..10000 bps).
func (s *server) handleOpenTermDeposit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.TermDepositsTotal.Add(1)
	var req openTermDepositRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	id := req.ID
	if id == "" {
		id = newID()
	}
	td, duplicate, err := s.ledgerFor(r).OpenTermDeposit(ledger.TermDeposit{
		ID:                  id,
		Account:             req.Account,
		AmountCents:         req.AmountCents,
		Currency:            req.Currency,
		TermDays:            req.TermDays,
		RateBps:             req.RateBps,
		RateTiers:           req.RateTiers,
		IdempotencyKey:      req.IdempotencyKey,
		BusinessDayMaturity: req.BusinessDayMaturity,
		Rollover:            req.Rollover,
	})
	if err != nil {
		if errors.Is(err, ledger.ErrAccountClosed) {
			s.metrics.ClosedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountFrozen) {
			s.metrics.FrozenRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountSuspended) {
			s.metrics.SuspendedRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientAvailableFunds) {
			s.metrics.TermDepositRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		s.metrics.TermDepositIdempotencyHits.Add(1)
		writeJSON(w, http.StatusOK, td)
		return
	}
	writeJSON(w, http.StatusCreated, td)
}

// handleListTermDeposits implements GET /term-deposits (LG-553):
// lists every term deposit sorted by ID. ?status=active|matured|
// withdrawn_early narrows the list — exact, case-sensitive,
// TrimSpace'd; missing, empty, or whitespace-only means no filter.
// Any other status value is 400 naming the enum (never an empty
// list). ?account= narrows to one depositor's deposits (exact,
// case-sensitive internal AccountID, TrimSpace'd; missing, empty, or
// whitespace-only means no filter, an unknown account is an empty
// list, never 404) and composes with ?status= as an intersection by
// deposit ID, keeping ID order. The envelope is
// {"term_deposits": [...]}, empty is [], never null. Read-only: no
// audit event, no metrics, and no maturity sweep — an active deposit
// past its maturity still reads active until matured or swept. The
// API-key scope gate needs read:ledger for every GET, so the bare
// list is covered exactly like GET /term-deposits/{id} (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/term-deposits
//	curl -s 'localhost:8080/term-deposits?status=active&account=saver'
func (s *server) handleListTermDeposits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	// Each present filter contributes one ID-ordered list; the answer
	// is their intersection by deposit ID, in the first list's order
	// (the large-tx status/account composition precedent).
	var lists [][]ledger.TermDeposit
	if status != "" {
		byStatus, err := s.ledgerFor(r).ListTermDepositsByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want active, matured, or withdrawn_early"})
			return
		}
		lists = append(lists, byStatus)
	}
	if account != "" {
		lists = append(lists, s.ledgerFor(r).ListTermDepositsByAccount(account))
	}
	var deposits []ledger.TermDeposit
	if len(lists) == 0 {
		deposits = s.ledgerFor(r).TermDeposits()
	} else {
		deposits = lists[0]
		for _, other := range lists[1:] {
			keep := make(map[string]struct{}, len(other))
			for _, td := range other {
				keep[td.ID] = struct{}{}
			}
			next := make([]ledger.TermDeposit, 0, len(deposits))
			for _, td := range deposits {
				if _, ok := keep[td.ID]; ok {
					next = append(next, td)
				}
			}
			deposits = next
		}
	}
	if deposits == nil {
		deposits = []ledger.TermDeposit{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"term_deposits": deposits})
}

// handleGetTermDeposit implements GET /term-deposits/{id}: returns the
// deposit record. An unknown deposit returns 404.
func (s *server) handleGetTermDeposit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "term deposit id required"})
		return
	}
	td, ok := s.ledgerFor(r).GetTermDeposit(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "term deposit not found"})
		return
	}
	writeJSON(w, http.StatusOK, td)
}

// handleGetTermDepositInterestAccrued implements
// GET /term-deposits/{id}/interest-accrued (LG-612): returns the
// deposit's cumulative booked interest as
// {"id": ..., "currency": ..., "interest_accrued_cents": ...}, the
// journal-derived total of every term-interest/<id>/ row (see
// ledger.TermDepositInterestAccrued) — already-booked interest only,
// never a forecast of interest still to accrue. The deposit row is
// checked first: the accessor reports zero for an unknown deposit,
// indistinguishable from a known deposit with nothing booked yet, so
// an unknown ID is 404 with handleGetTermDeposit's wording. Terminal
// deposits (matured, withdrawn_early) stay readable — their booked
// interest rows are kept, never clawed back. Purely read-only: no
// accrual, no maturity sweep, no audit event, no metrics. The
// API-key scope gate needs read:ledger for every GET, so this read is
// covered exactly like GET /term-deposits/{id} (see
// apiKeyRequiredScope). A rollover child ID contains '/', so it
// cannot be addressed as a plain {id} path segment — the same
// limitation as GET /term-deposits/{id}.
//
//	curl -s localhost:8080/term-deposits/td-1/interest-accrued
func (s *server) handleGetTermDepositInterestAccrued(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "term deposit id required"})
		return
	}
	l := s.ledgerFor(r)
	td, ok := l.GetTermDeposit(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "term deposit not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":                     td.ID,
		"currency":               td.Currency,
		"interest_accrued_cents": l.TermDepositInterestAccrued(id),
	})
}

// handleAccrueTermInterest implements POST /term-deposits/{id}/accrue:
// books one day's interest on an active term deposit (see
// ledger.AccrueTermInterest). The day defaults to today (UTC); pass
// ?asof=RFC3339 to book a specific day. The booking is idempotent per
// (deposit, day): re-running a day replays the original row with 200.
//
// A first-time accrual returns 201; an unknown deposit returns 404;
// accruing a non-active deposit or past maturity returns 422; a ledger
// without a configured interest-expense account returns 500 (operator
// misconfiguration — see LEDGER_TD_INTEREST_EXPENSE).
func (s *server) handleAccrueTermInterest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "term deposit id required"})
		return
	}
	s.metrics.TermDepositAccrualsTotal.Add(1)
	var asof time.Time
	if raw := r.URL.Query().Get("asof"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid asof: " + err.Error()})
			return
		}
		asof = t
	}
	entry, duplicate, err := s.ledgerFor(r).AccrueTermInterest(id, asof)
	if err != nil {
		if errors.Is(err, ledger.ErrTermDepositNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrTermDepositNotActive) || errors.Is(err, ledger.ErrTermDepositMatured) {
			s.metrics.TermDepositRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrTermDepositInterestAccountNotConfigured) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		writeJSON(w, http.StatusOK, entry)
		return
	}
	writeJSON(w, http.StatusCreated, entry)
}

// handleMatureTermDeposit implements POST /term-deposits/{id}/mature:
// releases an active deposit's principal back to available funds once
// its maturity date has arrived (see ledger.MatureTermDeposit).
// Maturing is idempotent — an already-matured deposit returns 200 as-is.
// An unknown deposit returns 404; maturing before maturity returns 422.
func (s *server) handleMatureTermDeposit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "term deposit id required"})
		return
	}
	s.metrics.TermDepositMaturitiesTotal.Add(1)
	td, err := s.ledgerFor(r).MatureTermDeposit(id, time.Now())
	if err != nil {
		if errors.Is(err, ledger.ErrTermDepositNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrTermNotMatured) || errors.Is(err, ledger.ErrTermDepositNotActive) {
			s.metrics.TermDepositRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, td)
}

type withdrawTermDepositRequest struct {
	PenaltyBps int64 `json:"penalty_bps"`
}

// handleWithdrawTermDeposit implements POST
// /term-deposits/{id}/withdraw: releases an active deposit's principal
// before maturity, booking the early-withdrawal penalty when
// penalty_bps > 0 (see ledger.WithdrawTermDeposit). Interest already
// journaled is not clawed back. The withdrawal is idempotent —
// re-withdrawing returns the original receipt with 200.
//
// An unknown deposit returns 404; a malformed penalty rate returns 400;
// withdrawing a matured deposit returns 422; a positive penalty without
// a configured fee-revenue account returns 500 (operator
// misconfiguration).
func (s *server) handleWithdrawTermDeposit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "term deposit id required"})
		return
	}
	s.metrics.TermDepositWithdrawalsTotal.Add(1)
	var req withdrawTermDepositRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	receipt, err := s.ledgerFor(r).WithdrawTermDeposit(id, req.PenaltyBps, time.Now())
	if err != nil {
		if errors.Is(err, ledger.ErrTermDepositNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrTermDepositMatured) {
			s.metrics.TermDepositRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidTermDepositPenalty) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrTermDepositPenaltyAccountNotConfigured) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if receipt.Duplicate {
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// handleSweepTermDeposits implements POST /term-deposits/sweep: the
// operator's daily batch — accrues interest through today on every
// active term deposit and matures every deposit whose maturity has
// arrived (see ledger.SweepTermDeposits). Accrual is best-effort per
// deposit; the deterministic interest IDs make retries idempotent. It
// returns 200 {"matured": N, "accrued": M}.
func (s *server) handleSweepTermDeposits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.TermDepositSweepsTotal.Add(1)
	matured, accrued := s.ledgerFor(r).SweepTermDeposits(time.Now())
	writeJSON(w, http.StatusOK, map[string]any{"matured": matured, "accrued": accrued})
}

type createPayoutRequest struct {
	ID             string           `json:"id"`
	PayeeAccount   ledger.AccountID `json:"payee_account"`
	AmountCents    int64            `json:"amount_cents"`
	Currency       string           `json:"currency"`
	Destination    string           `json:"destination"`
	Maker          string           `json:"maker"`
	IdempotencyKey string           `json:"idempotency_key"`
	ExpiresAt      time.Time        `json:"expires_at,omitempty"`
	PurposeCode    string           `json:"purpose_code"`
	// Rail is the settlement rail (see ledger.RailFedNow and friends,
	// LG-185): empty means "no rail stated".
	Rail string `json:"rail"`
}

// handleCreatePayout implements POST /payouts: drafts a payout
// instruction (see ledger.CreatePayout). Drafting is off-journal — it
// locks nothing. 201 on first draft, 200 on idempotency replay, 409 on
// ID conflict, 400 on validation errors.
func (s *server) handleCreatePayout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.PayoutsTotal.Add(1)
	var req createPayoutRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	id := req.ID
	if id == "" {
		id = newID()
	}
	p, duplicate, err := s.ledgerFor(r).CreatePayout(ledger.PayoutInstruction{
		ID:             id,
		PayeeAccount:   req.PayeeAccount,
		AmountCents:    req.AmountCents,
		Currency:       req.Currency,
		Destination:    req.Destination,
		Maker:          req.Maker,
		IdempotencyKey: req.IdempotencyKey,
		ExpiresAt:      req.ExpiresAt,
		PurposeCode:    req.PurposeCode,
		Rail:           req.Rail,
	})
	if err != nil {
		if errors.Is(err, ledger.ErrPayoutIDConflict) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidPurposeCode) {
			s.metrics.PurposeCodeRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		writeJSON(w, http.StatusOK, p)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

// handleListPayouts implements GET /payouts (LG-552): lists every
// payout instruction sorted by ID. ?status=draft|approved|submitted|
// settled|failed|cancelled|expired|returned|reversed narrows the
// list — exact, case-sensitive, TrimSpace'd; missing, empty, or
// whitespace-only means no filter. Any other status value is 400
// naming the enum (never an empty list). The envelope is
// {"payouts": [...]}, empty is [], never null. Read-only: no audit
// event, no metrics, and no ExpirePayouts lazy expiry — a lapsed
// approval still reads approved until swept. The API-key scope gate
// needs read:ledger for every GET, so the bare list is covered
// exactly like GET /payouts/{id} (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/payouts
//	curl -s 'localhost:8080/payouts?status=draft'
func (s *server) handleListPayouts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	var payouts []ledger.PayoutInstruction
	if status == "" {
		payouts = s.ledgerFor(r).Payouts()
	} else {
		byStatus, err := s.ledgerFor(r).PayoutsByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want draft, approved, submitted, settled, failed, cancelled, expired, returned, or reversed"})
			return
		}
		payouts = byStatus
	}
	writeJSON(w, http.StatusOK, map[string]any{"payouts": payouts})
}

// handleGetPayout implements GET /payouts/{id}: returns the instruction.
// An unknown payout returns 404.
func (s *server) handleGetPayout(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout id required"})
		return
	}
	p, ok := s.ledgerFor(r).GetPayout(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "payout not found"})
		return
	}
	writeJSON(w, http.StatusOK, p)
}

type approvePayoutRequest struct {
	Approver string `json:"approver"`
}

// handleApprovePayout implements POST /payouts/{id}/approve: moves a
// draft instruction to approved (see ledger.ApprovePayout). At or above
// the payee's LG-42 review threshold the approver must differ from the
// maker (403 on violation); approving from a non-draft status is 409.
func (s *server) handleApprovePayout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req approvePayoutRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	p, err := s.ledgerFor(r).ApprovePayout(r.PathValue("id"), req.Approver)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutMakerCheckerViolation):
			s.metrics.PayoutRejections.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition):
			s.metrics.PayoutRejections.Add(1)
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handleSubmitPayout implements POST /payouts/{id}/submit: moves an
// approved instruction to submitted, booking debit payout-clearing /
// credit payee through the full Post gate order (see
// ledger.SubmitPayout). Booking rejections reuse the shared Post error
// mapping; a missing clearing account is 500 (fail-closed config);
// submitting from a non-approved status is 409.
func (s *server) handleSubmitPayout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	p, err := s.ledgerFor(r).SubmitPayout(r.PathValue("id"))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition):
			s.metrics.PayoutRejections.Add(1)
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutExpired):
			s.metrics.PayoutRejections.Add(1)
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutClearingAccountNotConfigured):
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		default:
			s.metrics.PayoutRejections.Add(1)
			s.writePostError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, p)
}

type settlePayoutRequest struct {
	// Statement is the bank statement line evidencing the money
	// movement; it must be an outflow matching this payout's clearing
	// entry (see ledger.SettlePayout).
	Statement ledger.StatementLine `json:"statement"`
	// AmountToleranceCents widens the statement match amount window;
	// MatchWindowHours widens the date window (default 24h).
	AmountToleranceCents int64   `json:"amount_tolerance_cents"`
	MatchWindowHours     float64 `json:"match_window_hours"`
}

// handleSettlePayout implements POST /payouts/{id}/settle: moves a
// submitted instruction to settled once the bank statement evidences
// the clearing leg (see ledger.SettlePayout). A non-matching statement
// is 422; settling from a non-submitted status is 409.
func (s *server) handleSettlePayout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req settlePayoutRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	opts := ledger.StatementMatchOptions{AmountToleranceCents: req.AmountToleranceCents}
	if req.MatchWindowHours > 0 {
		opts.MatchWindow = time.Duration(req.MatchWindowHours * float64(time.Hour))
	}
	p, err := s.ledgerFor(r).SettlePayout(r.PathValue("id"), req.Statement, opts)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition):
			s.metrics.PayoutRejections.Add(1)
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutStatementMismatch):
			s.metrics.PayoutRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			s.metrics.PayoutRejections.Add(1)
			s.writePostError(w, err)
		}
		return
	}
	s.metrics.PayoutSettlementsTotal.Add(1)
	writeJSON(w, http.StatusOK, p)
}

type failPayoutRequest struct {
	Reason string `json:"reason"`
}

// handleFailPayout implements POST /payouts/{id}/fail: moves a submitted
// instruction to failed, reversing the clearing suspense (see
// ledger.FailPayout). A reason is required (400 without); failing from
// a non-submitted status is 409.
func (s *server) handleFailPayout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req failPayoutRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	p, err := s.ledgerFor(r).FailPayout(r.PathValue("id"), req.Reason)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition):
			s.metrics.PayoutRejections.Add(1)
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			s.metrics.PayoutRejections.Add(1)
			s.writePostError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handleCancelPayout implements POST /payouts/{id}/cancel: cancels a
// draft or approved instruction (see ledger.CancelPayout). Nothing was
// ever booked, so cancelling touches no journal row; cancelling from
// any later status is 409.
func (s *server) handleCancelPayout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	p, err := s.ledgerFor(r).CancelPayout(r.PathValue("id"))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition):
			s.metrics.PayoutRejections.Add(1)
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// amendPayoutAmountRequest is the body of POST /payouts/{id}/amount:
// the new amount in cents.
type amendPayoutAmountRequest struct {
	AmountCents int64 `json:"amount_cents"`
}

// handleAmendPayoutAmount implements POST /payouts/{id}/amount
// (LG-273): revises a draft payout instruction's amount. Returns the
// amended instruction. Unknown payout: 404; non-draft instruction or
// non-positive amount: 422.
func (s *server) handleAmendPayoutAmount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout id required"})
		return
	}
	var req amendPayoutAmountRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendPayoutAmountCtx(actx, id, req.AmountCents)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition),
			errors.Is(err, ledger.ErrPayoutNonPositiveAmount):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendPayoutDestinationRequest is the body of POST
// /payouts/{id}/destination: the new external destination reference.
type amendPayoutDestinationRequest struct {
	Destination string `json:"destination"`
}

// handleAmendPayoutDestination implements POST /payouts/{id}/destination
// (LG-274): revises a draft payout instruction's destination. Returns
// the amended instruction. Unknown payout: 404; non-draft instruction,
// empty destination, or a destination mismatching the registered
// external mapping: 422.
func (s *server) handleAmendPayoutDestination(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout id required"})
		return
	}
	var req amendPayoutDestinationRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendPayoutDestinationCtx(actx, id, req.Destination)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition),
			errors.Is(err, ledger.ErrEmptyPayoutDestination),
			errors.Is(err, ledger.ErrPayoutUnknownDestination):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendPayoutCurrencyRequest is the body of POST /payouts/{id}/currency:
// the new currency. An absent currency decodes to "", which
// AmendPayoutCurrency rejects with ErrInvalidCurrency (400) — an
// amendment names the currency explicitly, so there is no default.
type amendPayoutCurrencyRequest struct {
	Currency string `json:"currency"`
}

// handleAmendPayoutCurrency implements POST /payouts/{id}/currency
// (LG-277): revises a draft payout instruction's currency. Returns the
// amended instruction. Unknown payout: 404; non-draft instruction:
// 422; currency that is not three ASCII uppercase letters: 400.
func (s *server) handleAmendPayoutCurrency(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout id required"})
		return
	}
	var req amendPayoutCurrencyRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendPayoutCurrencyCtx(actx, id, req.Currency)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendPayoutRailRequest is the body of POST /payouts/{id}/rail: the
// new settlement rail. An absent rail decodes to "", which clears the
// rail back to unspecified (the next submit then defaults to gpi) —
// empty is a legal rail value here, unlike the currency amendment.
type amendPayoutRailRequest struct {
	Rail string `json:"rail"`
}

// handleAmendPayoutRail implements POST /payouts/{id}/rail (LG-278):
// revises a draft payout instruction's settlement rail. Returns the
// amended instruction. Unknown payout: 404; non-draft instruction or
// a rail name outside the SLA vocabulary: 422.
func (s *server) handleAmendPayoutRail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout id required"})
		return
	}
	var req amendPayoutRailRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendPayoutRailCtx(actx, id, req.Rail)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition),
			errors.Is(err, ledger.ErrInvalidRail):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendPayoutPayeeAccountRequest is the body of POST
// /payouts/{id}/payee: the new payee account.
type amendPayoutPayeeAccountRequest struct {
	PayeeAccount string `json:"payee_account"`
}

// handleAmendPayoutPayeeAccount implements POST /payouts/{id}/payee
// (LG-279): revises a draft payout instruction's payee account.
// Returns the amended instruction. Unknown payout: 404; non-draft
// instruction, empty payee, or a live destination mismatching the new
// payee's registered external mapping: 422.
func (s *server) handleAmendPayoutPayeeAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout id required"})
		return
	}
	var req amendPayoutPayeeAccountRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendPayoutPayeeAccountCtx(actx, id, ledger.AccountID(req.PayeeAccount))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition),
			errors.Is(err, ledger.ErrEmptyPayoutAccount),
			errors.Is(err, ledger.ErrEmptyPayoutDestination),
			errors.Is(err, ledger.ErrPayoutUnknownDestination):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendPayoutPurposeCodeRequest is the body of POST
// /payouts/{id}/purpose: the new ISO 20022 purpose code. Empty
// clears the purpose ("no purpose stated").
type amendPayoutPurposeCodeRequest struct {
	PurposeCode string `json:"purpose_code"`
}

// handleAmendPayoutPurposeCode implements POST /payouts/{id}/purpose
// (LG-280): revises a draft payout instruction's ISO 20022 purpose
// code. Returns the amended instruction. Unknown payout: 404;
// non-draft instruction or a code outside the admitted ISO 20022
// subset: 422.
func (s *server) handleAmendPayoutPurposeCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout id required"})
		return
	}
	var req amendPayoutPurposeCodeRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendPayoutPurposeCodeCtx(actx, id, req.PurposeCode)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition),
			errors.Is(err, ledger.ErrInvalidPurposeCode):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendPayoutExpiresAtRequest is the body of POST
// /payouts/{id}/expires-at: the new expiry instant (RFC3339). Zero
// (or an absent field) clears the deadline back to "never expires".
type amendPayoutExpiresAtRequest struct {
	ExpiresAt time.Time `json:"expires_at"`
}

// handleAmendPayoutExpiresAt implements POST /payouts/{id}/expires-at
// (LG-281): revises a draft payout instruction's expiry. Returns the
// amended instruction. Unknown payout: 404; non-draft instruction or
// a non-zero expiry that is not in the future: 422.
func (s *server) handleAmendPayoutExpiresAt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout id required"})
		return
	}
	var req amendPayoutExpiresAtRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendPayoutExpiresAtCtx(actx, id, req.ExpiresAt)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPayoutInvalidTransition),
			errors.Is(err, ledger.ErrInvalidPayoutExpiresAt):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendCollateralHaircutRequest is the body of POST
// /collateral/{account}/{asset}/haircut: the new haircut in basis
// points (0..10000).
type amendCollateralHaircutRequest struct {
	HaircutBps int64 `json:"haircut_bps"`
}

// amendCollateralHaircutResponse is the POST
// /collateral/{account}/{asset}/haircut response: the amended pledge
// plus any margin calls the new haircut triggered.
type amendCollateralHaircutResponse struct {
	ledger.CollateralPledge
	MarginCalls []ledger.MarginCall `json:"margin_calls,omitempty"`
}

// handleAmendCollateralHaircut implements POST
// /collateral/{account}/{asset}/haircut (LG-275): revises a pledged
// position's haircut in place. Returns the amended pledge and any
// margin calls the new haircut triggered. Unknown pledge: 404;
// haircut outside 0..10000: 422.
func (s *server) handleAmendCollateralHaircut(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	account := r.PathValue("account")
	asset := r.PathValue("asset")
	if account == "" || asset == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account and asset required"})
		return
	}
	var req amendCollateralHaircutRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, calls, err := s.ledgerFor(r).AmendCollateralHaircutCtx(actx, ledger.AccountID(account), asset, req.HaircutBps)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrCollateralNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrInvalidCollateralHaircut):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amendCollateralHaircutResponse{CollateralPledge: amended, MarginCalls: calls})
}

// handleListCollateralPositions implements GET /collateral/{account}
// (LG-564): lists every pledged position of the account sorted by
// asset ID, the operator inventory to check before revising a
// haircut — what is pledged, how much, at what unit value and current
// haircut — instead of amending blind. The envelope is
// {"account": ..., "positions": [...]}, empty is [], never null; an
// account with no pledges, known or unknown, is an empty list, never
// 404 (the GET /holds ?account= precedent). Pure read: no coverage or
// effective-value rollup (that is GET /collateral/{account}/coverage),
// no audit event, no metrics. The API-key scope gate needs read:ledger
// for every GET, so the bare list is covered exactly like the other
// operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/collateral/trader
func (s *server) handleListCollateralPositions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	account := strings.TrimSpace(r.PathValue("account"))
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account required"})
		return
	}
	positions := s.ledgerFor(r).CollateralPositions(ledger.AccountID(account))
	writeJSON(w, http.StatusOK, map[string]any{"account": account, "positions": positions})
}

// handleGetCollateralCoverage implements
// GET /collateral/{account}/coverage (LG-565): the coverage readback
// behind the LG-564 position inventory — effective (post-haircut)
// collateral, drawn utilization, the coverage ratio and the minimum
// requirement, so an operator can see whether coverage holds and how
// far it sits from a margin call without pulling the position list
// and doing the arithmetic by hand. ?currency= names the requirement
// currency (empty means the default currency, echoed back resolved).
// The envelope is {"account", "currency", "effective_cents",
// "drawn_cents", "coverage_bps", "min_coverage_bps", "margin_call"};
// coverage_bps is -1 when nothing is drawn (the ratio is undefined
// and trivially satisfied). margin_call is computed purely from the
// read values (drawn > 0 && coverage_bps < min_coverage_bps):
// CheckMarginCall is deliberately not called, because its scan
// records a collateral_margin_call audit event — this read must stay
// pure, no audit event, no metrics, and it never triggers or records
// a margin call. No coverage requirement for the (account, currency)
// pair — unknown account included — is 404. The API-key scope gate
// needs read:ledger for every GET, so the readback is covered exactly
// like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/collateral/trader/coverage
//	curl -s 'localhost:8080/collateral/trader/coverage?currency=EUR'
func (s *server) handleGetCollateralCoverage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	account := strings.TrimSpace(r.PathValue("account"))
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account required"})
		return
	}
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	if currency == "" {
		currency = ledger.DefaultCurrency
	}
	l := s.ledgerFor(r)
	req, ok := l.GetCollateralRequirement(ledger.AccountID(account), currency)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "collateral coverage requirement not found"})
		return
	}
	effective, drawn, coverageBps, ok := l.CollateralCoverage(ledger.AccountID(account), currency)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "collateral coverage requirement not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":          account,
		"currency":         currency,
		"effective_cents":  effective,
		"drawn_cents":      drawn,
		"coverage_bps":     coverageBps,
		"min_coverage_bps": req.MinCoverageBps,
		"margin_call":      drawn > 0 && coverageBps < req.MinCoverageBps,
	})
}

// handleExpirePayouts implements POST /payouts/expire (LG-213): the
// operator-facing sweep that moves every approved payout instruction
// past its opt-in ExpiresAt into the expired terminal status and
// reports how many were marked, mirroring POST /holds/expire. It
// returns 200 {"expired": N} with the expired instructions' IDs in
// "payout_ids" (sorted, for auditability). Expiry books nothing and
// bumps no version; submitted instructions are in flight and never
// expire here.
func (s *server) handleExpirePayouts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	expired := s.ledgerFor(r).ExpirePayouts()
	ids := make([]string, 0, len(expired))
	for _, p := range expired {
		ids = append(ids, p.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"expired": len(expired), "payout_ids": ids})
}

// achReturnsRequest is the POST /ach/returns body: the bank's NACHA
// return file as text (94-character records joined by "\n").
type achReturnsRequest struct {
	File string `json:"file"`
}

// achReturnItemResponse is one per-item outcome in the
// POST /ach/returns response.
type achReturnItemResponse struct {
	PayoutID    string `json:"payout_id"`
	ReasonCode  string `json:"reason_code"`
	TraceNumber string `json:"trace_number"`
	ReversalID  string `json:"reversal_id,omitempty"`
	AmountCents int64  `json:"amount_cents"`
	Duplicate   bool   `json:"duplicate"`
	Error       string `json:"error,omitempty"`
}

// handleACHReturns implements POST /ach/returns (LG-161): books a bank
// NACHA return file. The file is parsed with
// ledger.ParseNACHAReturn — a malformed line or an invalid return
// reason code refuses the whole file with 400 (fail-loud: a return
// that goes unbooked would leave the books claiming money that never
// moved). The returns are then applied with
// ledger.ProcessACHReturns: each return reverses its payout's
// clearing entry through a deterministic reversal, emitting an
// ach_return audit event and bumping
// ledger_ach_returns_total{reason_code}. Processing is per-item — one
// bad return is recorded in its item's error, not applied to the
// others — so the endpoint always answers 200 with the item list. A
// return of a return is rejected per item (ledger.ErrACHReturnOfReturn)
// and replays return duplicate: true. The operator identity comes from
// the x-ledger-actor header, like the other operator actions — the
// actor lands in the hash-chained ach_return audit events.
func (s *server) handleACHReturns(w http.ResponseWriter, r *http.Request) {
	s.metrics.ACHReturnRequestsTotal.Add(1)
	var req achReturnsRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.File == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	returns, err := ledger.ParseNACHAReturn(req.File)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(returns) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "return file carries no returns"})
		return
	}
	results, err := s.ledgerFor(r).ProcessACHReturns(returns, ledger.ActorFromContext(actx))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]achReturnItemResponse, 0, len(results))
	for _, res := range results {
		item := achReturnItemResponse{
			PayoutID:    res.PayoutID,
			ReasonCode:  res.Return.ReasonCode,
			TraceNumber: res.Return.TraceNumber,
			ReversalID:  res.ReversalID,
			AmountCents: res.AmountCents,
			Duplicate:   res.Duplicate,
		}
		if res.Err != nil {
			item.Error = res.Err.Error()
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": items})
}

type grantCreditLineRequest struct {
	Account    ledger.AccountID `json:"account"`
	LimitCents int64            `json:"limit_cents"`
	Currency   string           `json:"currency"`
	RateBps    int64            `json:"rate_bps"`
}

// handleGrantCreditLine implements POST /credit-lines: grants a credit
// line of limit_cents in the currency to the account (see
// ledger.GrantCreditLine). A protected account with a line may carry a
// negative balance down to -limit; utilization beyond the floor is
// rejected with 422 ErrCreditLimitExceeded. Granting is create-only —
// re-granting an existing line returns 409; change it with POST
// /credit-lines/reduce. Malformed requests return 400. The currency
// field is optional and defaults to USD; rate_bps must be 1..10000.
func (s *server) handleGrantCreditLine(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.CreditLinesTotal.Add(1)
	var req grantCreditLineRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	cl, err := s.ledgerFor(r).GrantCreditLine(req.Account, req.LimitCents, req.Currency, req.RateBps)
	if err != nil {
		if errors.Is(err, ledger.ErrCreditLineExists) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, cl)
}

type reduceCreditLineRequest struct {
	Account    ledger.AccountID `json:"account"`
	Currency   string           `json:"currency"`
	LimitCents int64            `json:"limit_cents"`
}

// handleReduceCreditLine implements POST /credit-lines/reduce: lowers a
// credit line's limit (see ledger.ReduceCreditLine). The new limit must
// not sit below the line's current utilization (422); reducing to zero
// revokes the line. An unknown line returns 404; malformed requests
// return 400.
func (s *server) handleReduceCreditLine(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req reduceCreditLineRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	cl, err := s.ledgerFor(r).ReduceCreditLine(req.Account, req.Currency, req.LimitCents)
	if err != nil {
		if errors.Is(err, ledger.ErrCreditLineNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLineBelowUtilization) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, cl)
}

// handleGetCreditLine implements GET /credit-lines?account=&currency=:
// reports a credit line's limit, drawn utilization, and remaining
// availability. An unknown line returns 404; a missing account returns
// 400.
func (s *server) handleGetCreditLine(w http.ResponseWriter, r *http.Request) {
	account := r.URL.Query().Get("account")
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account query parameter required"})
		return
	}
	currency := r.URL.Query().Get("currency")
	cl, ok := s.ledgerFor(r).GetCreditLine(ledger.AccountID(account), currency)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no credit line for this account and currency"})
		return
	}
	used, available, limit, _ := s.ledgerFor(r).CreditLineUtilization(ledger.AccountID(account), cl.Currency)
	writeJSON(w, http.StatusOK, map[string]any{
		"account":         cl.Account,
		"currency":        cl.Currency,
		"limit_cents":     limit,
		"used_cents":      used,
		"available_cents": available,
		"rate_bps":        cl.RateBps,
		"granted_at":      cl.GrantedAt,
	})
}

// creditLineListRow is one row of GET /credit-lines/list: the same
// fields the single-line read reports, so a list row and a
// GET /credit-lines?account=&currency= read agree field for field.
type creditLineListRow struct {
	Account        ledger.AccountID `json:"account"`
	Currency       string           `json:"currency"`
	LimitCents     int64            `json:"limit_cents"`
	UsedCents      int64            `json:"used_cents"`
	AvailableCents int64            `json:"available_cents"`
	RateBps        int64            `json:"rate_bps"`
	GrantedAt      time.Time        `json:"granted_at"`
}

// handleListCreditLines implements GET /credit-lines/list (LG-566):
// the whole credit-line book in one read — every granted line sorted
// by (account, currency) with its live utilization — so an operator
// can inventory the book instead of guessing account names for the
// single-line read. The envelope is {"credit_lines": [...]}, empty
// is [], never null. Pure read: no audit event, no metrics, and no
// interest-accrual detail (that stays on the accrue path). The
// API-key scope gate needs read:ledger for every GET, so the bare
// list is covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/credit-lines/list
func (s *server) handleListCreditLines(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	l := s.ledgerFor(r)
	lines := l.CreditLines()
	rows := make([]creditLineListRow, 0, len(lines))
	for _, cl := range lines {
		used, available, limit, ok := l.CreditLineUtilization(cl.Account, cl.Currency)
		if !ok {
			// Revoked between the list snapshot and the utilization
			// read: the line is gone, so it leaves the inventory.
			continue
		}
		rows = append(rows, creditLineListRow{
			Account:        cl.Account,
			Currency:       cl.Currency,
			LimitCents:     limit,
			UsedCents:      used,
			AvailableCents: available,
			RateBps:        cl.RateBps,
			GrantedAt:      cl.GrantedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"credit_lines": rows})
}

// handleListAllocationRules implements GET /allocation-rules
// (LG-568): every registered cost allocation rule sorted by ID, so
// an operator can inventory the month-end split book — source
// account, target weights summing to 10000 — without reading code.
// The envelope is {"allocation_rules": [...], "version": n} where
// version is the rule-set mutation counter (AllocationRuleVersion);
// empty is [], never null. ?source= narrows to rules whose source
// account matches exactly; an unknown source is an empty list, not
// a 404. Rows carry the AllocationRule JSON shape including the
// full targets. Pure read: no AllocateCost trigger, no audit
// event, no version bump. The API-key scope gate needs
// read:ledger for every GET, so the bare list is covered exactly
// like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/allocation-rules
//	curl -s 'localhost:8080/allocation-rules?source=fee-clearing'
func (s *server) handleListAllocationRules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	l := s.ledgerFor(r)
	source := r.URL.Query().Get("source")
	rules := l.AllocationRules()
	rows := make([]ledger.AllocationRule, 0, len(rules))
	for _, rule := range rules {
		if source != "" && string(rule.Source) != source {
			continue
		}
		rows = append(rows, rule)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"allocation_rules": rows,
		"version":          l.AllocationRuleVersion(),
	})
}

// handleListAutoSweepRules implements GET /autosweep/rules
// (LG-569): every registered auto-sweep rule sorted by ID with its
// last firing time, so an operator can inventory the treasury
// sweep book — trigger kind, sources, target, threshold or cutoff,
// enabled state — and see when each rule last fired, without
// reading process wiring. Rules are in-memory operational config
// (they do not round-trip through snapshots), so this read is the
// only way to confirm what is live in the running process. The
// envelope is {"rules": [{"rule": {...}, "last_run_at": ...}]};
// empty is [], never null, and disabled rules are listed too
// (registered but never firing is exactly what an inventory must
// show). ?kind= narrows to one trigger kind (threshold, periodic,
// or target-balance; anything else is 400 invalid kind) and
// ?enabled=true|false narrows by enabled state (anything else is
// 400 invalid enabled); both filters intersect, and a valid
// filter with no match is an empty list, not a 404. Pure read:
// no RunAutoSweepRules trigger, no audit event, no version bump.
// The API-key scope gate needs read:ledger for every GET, so the
// bare list is covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/autosweep/rules
//	curl -s 'localhost:8080/autosweep/rules?kind=periodic&enabled=true'
func (s *server) handleListAutoSweepRules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	switch ledger.AutoSweepRuleKind(kind) {
	case "", ledger.AutoSweepThreshold, ledger.AutoSweepPeriodic, ledger.AutoSweepTargetBalance:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid kind: want threshold, periodic, or target-balance"})
		return
	}
	enabled := strings.TrimSpace(r.URL.Query().Get("enabled"))
	var wantEnabled *bool
	switch enabled {
	case "":
	case "true":
		v := true
		wantEnabled = &v
	case "false":
		v := false
		wantEnabled = &v
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid enabled: want true or false"})
		return
	}
	statuses := s.ledgerFor(r).ListAutoSweepRules()
	rows := make([]ledger.AutoSweepRuleStatus, 0, len(statuses))
	for _, st := range statuses {
		if kind != "" && string(st.Rule.Kind) != kind {
			continue
		}
		if wantEnabled != nil && st.Rule.Enabled != *wantEnabled {
			continue
		}
		rows = append(rows, st)
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": rows})
}

// handleListPositivePayExceptions implements GET
// /positive-pay/exceptions (LG-570): the check-fraud exception
// queue sorted by account then check number, so an operator can
// see which presented checks are stuck, why (reason), and in what
// adjudication state, without process-internal access. The
// envelope is {"exceptions": [...]}; empty is [], never null.
// Rows carry the PositivePayException JSON shape including the
// full presented check. ?status= narrows to one adjudication
// state (pending, paid, or returned; anything else is 400
// invalid status) and ?account= narrows to one drawn-on account
// exactly; both filters intersect, and a valid filter with no
// match is an empty list, not a 404. Pure read: no adjudication,
// no audit event, no state change — pay/return stays on the Go
// API (DecidePositivePayException). The API-key scope gate needs
// read:ledger for every GET, so the bare list is covered exactly
// like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/positive-pay/exceptions
//	curl -s 'localhost:8080/positive-pay/exceptions?status=pending&account=ops-checking'
func (s *server) handleListPositivePayExceptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "", ledger.PositivePayExceptionPending, ledger.PositivePayExceptionPaid, ledger.PositivePayExceptionReturned:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want pending, paid, or returned"})
		return
	}
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	exceptions := s.ledgerFor(r).ListPositivePayExceptions()
	rows := make([]ledger.PositivePayException, 0, len(exceptions))
	for _, exc := range exceptions {
		if status != "" && exc.Status != status {
			continue
		}
		if account != "" && string(exc.Account) != account {
			continue
		}
		rows = append(rows, exc)
	}
	writeJSON(w, http.StatusOK, map[string]any{"exceptions": rows})
}

// handleListClearingBatches implements GET /clearing-batches
// (LG-571): the net-settlement batch inventory sorted by batch ID,
// so an operator can see every batch's held legs and — once
// settled — its journaled entry IDs, without process-internal
// access. The envelope is {"clearing_batches": [...]}; empty is
// [], never null. Rows carry the ClearingBatch JSON shape
// including the full legs. ?status= narrows to one lifecycle
// state (open, settled, or cancelled; anything else is 400
// invalid status) and ?currency= keeps batches holding at least
// one leg in that currency; both filters intersect, and a valid
// filter with no match is an empty list, not a 404. Pure read:
// no settle, no cancel, no audit event, no state change — the
// lifecycle stays on the Go API (Open/Settle/CancelClearingBatch).
// The API-key scope gate needs read:ledger for every GET, so the
// bare list is covered exactly like the other operator reads
// (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/clearing-batches
//	curl -s 'localhost:8080/clearing-batches?status=open&currency=USD'
func (s *server) handleListClearingBatches(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "", ledger.ClearingOpen, ledger.ClearingSettled, ledger.ClearingCancelled:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want open, settled, or cancelled"})
		return
	}
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	batches := s.ledgerFor(r).ClearingBatches()
	rows := make([]ledger.ClearingBatch, 0, len(batches))
	for _, batch := range batches {
		if status != "" && batch.Status != status {
			continue
		}
		if currency != "" {
			matched := false
			for _, leg := range batch.Legs {
				if leg.Currency == currency {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		rows = append(rows, batch)
	}
	writeJSON(w, http.StatusOK, map[string]any{"clearing_batches": rows})
}

// handleListInstallmentPlans implements GET /installment-plans
// (LG-572): the installment-plan inventory sorted by plan ID, so
// an operator can see every plan's lifecycle state and collection
// progress (posted_periods) — in particular which plans are
// overdue — without process-internal access. The envelope is
// {"installment_plans": [...]}; empty is [], never null. Rows
// carry the InstallmentPlan JSON shape. ?status= narrows to one
// lifecycle state (active, overdue, settled_early, completed, or
// cancelled; anything else is 400 invalid status), ?rule=
// narrows to one billing rule (monthly, weekly, or daily;
// anything else is 400 invalid rule), and ?currency= narrows to
// one currency exactly; all three filters intersect, and a valid
// filter with no match is an empty list, not a 404. Pure read:
// it never sweeps due periods, emits no audit event, and changes
// no state — opening, sweeping, early settlement, and
// cancellation stay on the Go API (OpenInstallmentPlan,
// InstallmentsDue, SettleInstallmentEarly,
// CancelInstallmentPlan). The API-key scope gate needs
// read:ledger for every GET, so the bare list is covered exactly
// like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/installment-plans
//	curl -s 'localhost:8080/installment-plans?status=overdue&rule=monthly&currency=EUR'
func (s *server) handleListInstallmentPlans(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "", ledger.InstallmentActive, ledger.InstallmentOverdue, ledger.InstallmentSettledEarly, ledger.InstallmentCompleted, ledger.InstallmentCancelled:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want active, overdue, settled_early, completed, or cancelled"})
		return
	}
	rule := strings.TrimSpace(r.URL.Query().Get("rule"))
	switch rule {
	case "", ledger.InstallmentMonthly, ledger.InstallmentWeekly, ledger.InstallmentDaily:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid rule: want monthly, weekly, or daily"})
		return
	}
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	plans := s.ledgerFor(r).InstallmentPlans()
	rows := make([]ledger.InstallmentPlan, 0, len(plans))
	for _, plan := range plans {
		if status != "" && plan.Status != status {
			continue
		}
		if rule != "" && plan.Rule != rule {
			continue
		}
		if currency != "" && plan.Currency != currency {
			continue
		}
		rows = append(rows, plan)
	}
	writeJSON(w, http.StatusOK, map[string]any{"installment_plans": rows})
}

// handleListFXLimitOrders implements GET /fx-limit-orders
// (LG-574): the FX limit-order book in placement order, so an
// operator can see every resting, filled, cancelled, and expired
// order — its pair, side, limit price, and fill progress —
// without process-internal access. The envelope is
// {"limit_orders": [...]}; empty is [], never null. Rows carry
// the LimitOrder JSON shape. ?state= narrows to one lifecycle
// state (pending, filled, cancelled, or expired; anything else
// is 400 invalid state) and ?from_currency= narrows to one
// source currency exactly; both filters intersect, and a valid
// filter with no match is an empty list, not a 404. Pure read:
// it never runs the MatchLimitOrders sweep (a pending order past
// its expiry stays pending in the list until a sweep retires
// it), emits no audit event, and changes no state — placement,
// cancellation, and matching stay on the Go API
// (PlaceLimitOrder, CancelLimitOrder, MatchLimitOrders). The
// API-key scope gate needs read:ledger for every GET, so the
// bare list is covered exactly like the other operator reads
// (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/fx-limit-orders
//	curl -s 'localhost:8080/fx-limit-orders?state=pending&from_currency=USD'
func (s *server) handleListFXLimitOrders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	switch ledger.LimitOrderState(state) {
	case "", ledger.LimitOrderPending, ledger.LimitOrderFilled, ledger.LimitOrderCancelled, ledger.LimitOrderExpired:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid state: want pending, filled, cancelled, or expired"})
		return
	}
	fromCurrency := strings.TrimSpace(r.URL.Query().Get("from_currency"))
	orders := s.ledgerFor(r).LimitOrders()
	rows := make([]ledger.LimitOrder, 0, len(orders))
	for _, order := range orders {
		if state != "" && order.State != ledger.LimitOrderState(state) {
			continue
		}
		if fromCurrency != "" && order.FromCurrency != fromCurrency {
			continue
		}
		rows = append(rows, order)
	}
	writeJSON(w, http.StatusOK, map[string]any{"limit_orders": rows})
}

// handleListFXForwards implements GET /fx-forwards (LG-575):
// the FX forward book sorted by contract ID, so an operator
// can see every booked, settled, and cancelled contract — its
// pair, locked rate, notional, value date, and roll lineage —
// without process-internal access. The envelope is
// {"forwards": [...]}; empty is [], never null. Rows carry
// the FXForward JSON shape. ?status= narrows to one lifecycle
// status (booked, settled, or cancelled; anything else is
// 400 invalid status) and ?from_currency= narrows to one
// source currency exactly; both filters intersect, and a
// valid filter with no match is an empty list, not a 404.
// Pure read: it never runs the ExpireForwards sweep or the
// single-contract lazy expiry (a booked contract past its
// settlement grace period stays booked in the list until a
// sweep retires it), emits no audit event, and changes no
// state — booking, settlement, cancellation, and rollover
// stay on the Go API (BookForward, SettleForward,
// CancelForward). The API-key scope gate needs read:ledger
// for every GET, so the bare list is covered exactly like
// the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/fx-forwards
//	curl -s 'localhost:8080/fx-forwards?status=booked&from_currency=USD'
func (s *server) handleListFXForwards(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "", ledger.ForwardBooked, ledger.ForwardSettled, ledger.ForwardCancelled:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want booked, settled, or cancelled"})
		return
	}
	fromCurrency := strings.TrimSpace(r.URL.Query().Get("from_currency"))
	forwards := s.ledgerFor(r).Forwards()
	rows := make([]ledger.FXForward, 0, len(forwards))
	for _, fwd := range forwards {
		if status != "" && fwd.Status != status {
			continue
		}
		if fromCurrency != "" && fwd.FromCurrency != fromCurrency {
			continue
		}
		rows = append(rows, fwd)
	}
	writeJSON(w, http.StatusOK, map[string]any{"forwards": rows})
}

// handleListFtpCurves implements GET /ftp-curves (LG-576):
// every configured funds-transfer-pricing rate curve sorted by
// currency, so an operator can inventory the internal funding
// price book — each currency's tenor points, curve version, and
// last-set time — without process-internal access. The envelope
// is {"ftp_curves": [...]}; empty is [], never null. Rows carry
// the FtpCurve JSON shape. ?currency= narrows to one currency
// exactly; a valid filter with no match is an empty list, not a
// 404. Pure read: it never prices or books a charge (ChargeFtp
// stays on the Go API, as do SetFtpCurve and FtpPreview), emits
// no audit event, and changes no state. The API-key scope gate
// needs read:ledger for every GET, so the bare list is covered
// exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/ftp-curves
//	curl -s 'localhost:8080/ftp-curves?currency=USD'
func (s *server) handleListFtpCurves(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	curves := s.ledgerFor(r).FtpCurves()
	rows := make([]ledger.FtpCurve, 0, len(curves))
	for _, curve := range curves {
		if currency != "" && curve.Currency != currency {
			continue
		}
		rows = append(rows, curve)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ftp_curves": rows})
}

// handleListDividends implements GET /dividends (LG-577):
// every declared dividend sorted by dividend ID, so an
// operator can see each declaration's pool, total, currency,
// record date, per-holder payouts, and void marker without
// process-internal access. The envelope is
// {"dividends": [...]}; empty is [], never null. Rows carry
// the DividendReceipt JSON shape (voided_at present only on
// fully reversed declarations). ?currency= and ?pool= narrow
// to one currency / pool account exactly, and ?voided=true
// or ?voided=false narrows to voided or still-live
// declarations (anything else is 400 invalid voided); all
// filters intersect, and a valid filter with no match is an
// empty list, not a 404. Pure read: it never declares or
// voids a dividend (DeclareDividend and VoidDividend stay on
// the Go API), emits no audit event, and changes no state.
// The API-key scope gate needs read:ledger for every GET, so
// the bare list is covered exactly like the other operator
// reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/dividends
//	curl -s 'localhost:8080/dividends?currency=USD&pool=retained-earnings&voided=false'
func (s *server) handleListDividends(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	voided := strings.TrimSpace(r.URL.Query().Get("voided"))
	switch voided {
	case "", "true", "false":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid voided: want true or false"})
		return
	}
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	pool := strings.TrimSpace(r.URL.Query().Get("pool"))
	dividends := s.ledgerFor(r).Dividends()
	rows := make([]ledger.DividendReceipt, 0, len(dividends))
	for _, d := range dividends {
		if currency != "" && d.Currency != currency {
			continue
		}
		if pool != "" && string(d.Pool) != pool {
			continue
		}
		if voided == "true" && d.VoidedAt == nil {
			continue
		}
		if voided == "false" && d.VoidedAt != nil {
			continue
		}
		rows = append(rows, d)
	}
	writeJSON(w, http.StatusOK, map[string]any{"dividends": rows})
}

// handleListClientMoneyAccounts implements GET
// /client-money/accounts (LG-578): the sorted IDs of every
// account carrying the client-money mark, so an operator or
// regulator can see exactly which accounts hold segregated
// client funds without process-internal access. The envelope
// is {"accounts": [...]}; empty is [], never null, and an
// empty inventory is 200, not 404. Account IDs only: no
// balances (the segregation report stays a separate surface)
// and no own-money accounts. Pure read: it never marks or
// unmarks an account (MarkClientMoneyAccount and
// UnmarkClientMoneyAccount stay on the Go API), emits no
// audit event, and changes no state. The API-key scope gate
// needs read:ledger for every GET, so the bare list is
// covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/client-money/accounts
func (s *server) handleListClientMoneyAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	marked := s.ledgerFor(r).ClientMoneyAccounts()
	accounts := make([]string, 0, len(marked))
	for _, account := range marked {
		accounts = append(accounts, string(account))
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": accounts})
}

// handleGetSegregationReport implements GET
// /client-money/segregation-report (LG-606): the client-money
// segregation report, so an operator or regulator can answer
// "how much client money per account and currency, how much
// must be held segregated versus how much the journal rows
// recompute to, and is the gap zero" without process-internal
// access. The envelope is {"segregation_report": {...}} with
// the accessor's own shape {accounts, totals, gap_zero}:
// accounts sorted by (account, currency), totals by currency.
// An empty report is 200 with accounts and totals as [],
// never null, and gap_zero true (the accessor's empty slices
// are nil, so the handler normalizes them). Caveat: a marked
// account with no balance or postings contributes no accounts
// row — the marked-account inventory itself is GET
// /client-money/accounts (LG-578). Pure read: it never marks
// or unmarks an account (MarkClientMoneyAccount and
// UnmarkClientMoneyAccount stay on the Go API), emits no
// audit event, and changes no state. The API-key scope gate
// needs read:ledger for every GET, so the report is covered
// exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/client-money/segregation-report
func (s *server) handleGetSegregationReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	report := s.ledgerFor(r).SegregationReport()
	if report.Accounts == nil {
		report.Accounts = []ledger.ClientMoneyBalance{}
	}
	if report.Totals == nil {
		report.Totals = []ledger.SegregationCurrencyTotal{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"segregation_report": report})
}

// handleListDeferredRevenues implements GET
// /deferred-revenues (LG-579): every deferred revenue contract
// sorted by contract ID, so an operator can see each upfront
// receipt's customer, total, currency, period progress, and
// lifecycle status without process-internal access. The
// envelope is {"deferred_revenues": [...]}; empty is [], never
// null. Rows carry the DeferredRevenueContract JSON shape (no
// movement log — that stays per-contract on the Go API).
// ?customer=, ?status=, and ?currency= narrow to one customer /
// status / currency exactly; status must be active, completed,
// refunded, or recognized (anything else is 400 invalid
// status); all filters intersect, and a valid filter with no
// match is an empty list, not a 404. Pure read: it never
// recognizes a period or terminates a contract
// (RecognizeRevenue and TerminateDeferredRevenue stay on the Go
// API, so listing can never trigger lazy recognition), emits no
// audit event, and changes no state. The API-key scope gate
// needs read:ledger for every GET, so the bare list is covered
// exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/deferred-revenues
//	curl -s 'localhost:8080/deferred-revenues?customer=acme&status=active&currency=USD'
func (s *server) handleListDeferredRevenues(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "", ledger.DeferredActive, ledger.DeferredCompleted, ledger.DeferredRefunded, ledger.DeferredRecognized:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want active, completed, refunded, or recognized"})
		return
	}
	customer := strings.TrimSpace(r.URL.Query().Get("customer"))
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	contracts := s.ledgerFor(r).DeferredRevenues()
	rows := make([]ledger.DeferredRevenueContract, 0, len(contracts))
	for _, c := range contracts {
		if customer != "" && c.Customer != customer {
			continue
		}
		if status != "" && c.Status != status {
			continue
		}
		if currency != "" && c.Currency != currency {
			continue
		}
		rows = append(rows, c)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deferred_revenues": rows})
}

// handleListCashAccounts implements GET /cash-accounts
// (LG-580): every cash-class designation sorted by (account,
// currency), so an operator can audit which accounts feed the
// cash-flow statement's liquidity classification without
// process-internal access. The envelope is
// {"cash_accounts": [...]}; empty is [], never null. A row
// without a currency field is an every-currency mark; a row
// with one is scoped to that currency. ?account= narrows to
// one account exactly. ?currency= answers "which accounts are
// cash-class in this currency": it matches marks scoped to
// that currency AND every-currency marks (the IsCashAccount
// semantics), so an all-currency row appears under any
// currency filter; filters intersect, and a valid filter with
// no match is an empty list, not a 404. Pure read: it never
// marks or unmarks an account (MarkCashAccount and
// UnmarkCashAccount stay on the Go API), returns no balances,
// emits no audit event, and changes no state. The API-key
// scope gate needs read:ledger for every GET, so the bare
// list is covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/cash-accounts
//	curl -s 'localhost:8080/cash-accounts?account=cash-operating&currency=USD'
func (s *server) handleListCashAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	marks := s.ledgerFor(r).CashAccounts()
	rows := make([]ledger.CashAccountMark, 0, len(marks))
	for _, m := range marks {
		if account != "" && string(m.Account) != account {
			continue
		}
		if currency != "" && m.Currency != "" && m.Currency != currency {
			continue
		}
		rows = append(rows, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"cash_accounts": rows})
}

// handleListCorrespondentFees implements GET
// /correspondent-fees (LG-581): every configured
// correspondent-banking corridor fee sorted by (from, to), so
// an operator can audit the whole corridor cost table that
// fee estimation prices from, without process-internal
// access. The envelope is {"correspondent_fees": [...]};
// empty is [], never null. Each row carries from_currency,
// to_currency and the flat cents charged in the source
// currency. ?from_currency= and ?to_currency= narrow to one
// side of the corridor (case-insensitive; stored codes are
// uppercase ISO 4217), filters intersect, and a valid filter
// with no match is an empty list, not a 404. Pure read: it
// never sets or removes a fee (SetCorrespondentFee stays on
// the Go API), runs no estimate, books nothing, emits no
// audit event, and changes no state. The API-key scope gate
// needs read:ledger for every GET, so the bare list is
// covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/correspondent-fees
//	curl -s 'localhost:8080/correspondent-fees?from_currency=USD&to_currency=EUR'
func (s *server) handleListCorrespondentFees(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	from := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("from_currency")))
	to := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("to_currency")))
	fees := s.ledgerFor(r).CorrespondentFees()
	rows := make([]ledger.CorrespondentFee, 0, len(fees))
	for _, f := range fees {
		if from != "" && f.FromCurrency != from {
			continue
		}
		if to != "" && f.ToCurrency != to {
			continue
		}
		rows = append(rows, f)
	}
	writeJSON(w, http.StatusOK, map[string]any{"correspondent_fees": rows})
}

// handleListFXRateInconsistencies implements
// GET /fx-rate-inconsistencies?threshold_bps= (LG-603): the
// rate table current triangular inconsistencies on demand --
// every directed 3-cycle A->B->C->A whose exact product
// deviates from 1 by more than threshold_bps basis points,
// sorted by canonical path, in a
// {"fx_rate_inconsistencies": [...], "threshold_bps": N}
// envelope (each row: path, legs, exact product and
// deviation_bps as "num/den" strings, detected_at). Until now
// ScanFXRateInconsistency was reachable only from the opt-in
// background consistency watch, so an operator could not ask
// whether the live table currently leaks triangular arbitrage
// without waiting for a watcher tick (or enabling the watcher
// at all). threshold_bps is required and must be a positive
// integer: missing, blank, non-integer or <= 0 is a 400 --
// the accessor treats a non-positive threshold as "check
// disabled" and returns nil, and the HTTP layer must never
// report that disabled state as a consistent table, nor invent
// a default gate the operator did not choose. A consistent
// table is 200 [] (never null) with the threshold echoed.
// Pure read: it calls only the read-only scan, never
// ReportFXRateInconsistency, so it emits no
// fx_rate_inconsistent audit event, bumps no counter, and
// does not disturb the watcher edge-trigger dedup marks;
// revising the watch threshold/interval and blocking
// conversions stay off this route. The API-key scope gate
// needs read:ledger for every GET, so the list is covered
// exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/fx-rate-inconsistencies?threshold_bps=50'
func (s *server) handleListFXRateInconsistencies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("threshold_bps"))
	thresholdBps, err := strconv.ParseInt(raw, 10, 64)
	if raw == "" || err != nil || thresholdBps <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid threshold_bps: must be a positive integer"})
		return
	}
	rows := s.ledgerFor(r).ScanFXRateInconsistency(thresholdBps)
	if rows == nil {
		rows = []ledger.FXRateInconsistency{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"fx_rate_inconsistencies": rows,
		"threshold_bps":           thresholdBps,
	})
}

// handleListBalanceHealthViolations implements
// GET /balance-health-violations (LG-604): the balance-health
// invariants broken right now, on demand -- every violation
// one read-only scan finds, sorted by (check, account,
// currency), in a {"balance_health_violations": [...]}
// envelope (each row: check, account/currency where the check
// names one, check-specific details, detected_at). Until now
// ScanBalanceHealth was reachable only from the opt-in
// background watchdog (LEDGER_HEALTH_WATCH_INTERVAL), so
// outside the process an operator could see only the
// cumulative ledger_balance_health_violations_total counter,
// never which account/currency currently breaks which
// invariant or by how much -- and with the watchdog unset,
// nothing at all. No parameters: the scan takes none, and
// there is no gate to misreport as healthy. A healthy book
// is 200 [] (never null). Coverage caveat, pinned here and
// in the README: negative_balance and version_continuity run
// in full on every scan, but accounting_equation is a
// rotating spot check -- each scan covers ceil(n/divisor)
// of the (account, currency) keys (divisor 4 by default,
// revisable via SetHealthWatchWindowDivisor, LG-356), so
// every key is re-checked at least once every divisor scans
// and one GET does not promise full equation coverage.
// Pure read: it calls only the read-only scan, never
// RunHealthCheck, so it emits no balance_health_violation
// audit event and bumps no counter; the only state it moves
// is the scan rotation cursor (observability state, exactly
// as a watchdog tick does). Revising the watch interval or
// window divisor and repairing anything stay off this route.
// The API-key scope gate needs read:ledger for every GET, so
// the list is covered exactly like the other operator reads
// (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/balance-health-violations
func (s *server) handleListBalanceHealthViolations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	rows := s.ledgerFor(r).ScanBalanceHealth()
	if rows == nil {
		rows = []ledger.HealthViolation{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"balance_health_violations": rows})
}

// handleGetNettingPlan implements GET
// /netting/plan?session_id=&accounts= (LG-608): the
// multilateral netting settlement plan previewed read-only
// before cut-off -- current net positions (before), the
// greedy minimal transfer set (transfers, at most N-1 legs,
// sorted by (currency, from, to)), and the simulated
// residual positions (after), in a {"netting_plan": {...}}
// envelope carrying the accessor's own shape
// {session_id, accounts, before, transfers, after} (rows
// sorted by (currency, account); entry_id is the
// deterministic leg ID a later settlement would book).
// Until now PlanNetting was reachable only in-process, so
// an operator could not preview who owes what, which legs
// settle it, or what residual stays owed outside the set
// without blindly booking PostNetting. session_id is
// required (missing or blank is 400, ErrEmptyNettingSession
// passed through); accounts is a required comma-separated
// list (each item trimmed; an empty list, an empty item, or
// a duplicate is 400, the accessor's
// ErrEmptyNettingAccounts / ErrEmptyNettingAccount /
// ErrNettingDuplicateAccount passed through). Unknown
// accounts are not 404: a zero position is simply omitted,
// exactly as the accessor reports it. Empty before /
// transfers / after are [] on the wire, never null. Pure
// read: it calls only PlanNetting, never PostNetting, so
// nothing books, no session idempotency key is registered,
// no audit event fires, and the version does not move --
// the same session_id can be previewed repeatedly and
// still be settled for real under that ID afterwards.
// Booking a settlement over HTTP stays off this route.
// The API-key scope gate needs read:ledger for every GET,
// so the preview is covered exactly like the other
// operator reads (see apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/netting/plan?session_id=cutoff-1&accounts=merch-a,merch-b,merch-c'
func (s *server) handleGetNettingPlan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	var accounts []ledger.AccountID
	if raw := q.Get("accounts"); strings.TrimSpace(raw) != "" {
		for _, item := range strings.Split(raw, ",") {
			accounts = append(accounts, ledger.AccountID(strings.TrimSpace(item)))
		}
	}
	plan, err := s.ledgerFor(r).PlanNetting(strings.TrimSpace(q.Get("session_id")), accounts)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if plan.Before == nil {
		plan.Before = []ledger.NetPosition{}
	}
	if plan.Transfers == nil {
		plan.Transfers = []ledger.NetTransfer{}
	}
	if plan.After == nil {
		plan.After = []ledger.NetPosition{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"netting_plan": plan})
}

// handleListFXRateAlerts implements
// GET /fx-rate-alerts?warning_threshold= (LG-605): the rate
// table's expiry alerts on demand -- every rate already
// expired, plus (only when warning_threshold is given) every
// rate expiring within that window, sorted by (from, to), in
// a {"fx_rate_alerts": [...], "warning_threshold_seconds": N,
// "stale_warnings_enabled": bool} envelope (each row:
// from/to currency, num/den, effective_version, expires_at,
// kind stale|expired, detected_at). Until now
// ScanFXRateAlerts was reachable only from the opt-in
// background expiry watch, so outside the process an operator
// could see only the cumulative
// ledger_fx_rate_stale_total/expired_total counters, never
// which pair has expired or is about to -- and an expired
// rate rejects cross-currency transfers with
// ErrFXRateExpired, so the first signal was a failed booking.
// warning_threshold is an optional Go duration (e.g. 72h):
// absent means stale warnings are off and only expired rates
// list, exactly the accessor's opt-in semantics, with
// stale_warnings_enabled=false echoed so the disabled state
// is never misread as "nothing expiring soon"; present but
// unparsable, blank or <= 0 is a 400, never silently treated
// as off. No alerts is 200 [] (never null). Pure read: it
// calls only the read-only scan at the handler's UTC now,
// never ReportFXRateAlerts, so it emits no
// fx_rate_stale/expired audit event, bumps no counter, and
// does not disturb the watcher edge-trigger dedup marks;
// renewing or deleting a rate and revising the watch
// interval/threshold stay off this route. The API-key scope
// gate needs read:ledger for every GET, so the list is
// covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/fx-rate-alerts
//	curl -s 'localhost:8080/fx-rate-alerts?warning_threshold=72h'
func (s *server) handleListFXRateAlerts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var threshold time.Duration
	if r.URL.Query().Has("warning_threshold") {
		parsed, err := time.ParseDuration(strings.TrimSpace(r.URL.Query().Get("warning_threshold")))
		if err != nil || parsed <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid warning_threshold: must be a positive duration"})
			return
		}
		threshold = parsed
	}
	rows := s.ledgerFor(r).ScanFXRateAlerts(time.Now().UTC(), threshold)
	if rows == nil {
		rows = []ledger.FXRateAlert{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"fx_rate_alerts":            rows,
		"warning_threshold_seconds": threshold.Seconds(),
		"stale_warnings_enabled":    threshold > 0,
	})
}

// handleListDormantAccounts implements GET /dormant-accounts
// (LG-607): every account currently marked dormant, sorted by
// account, in a {"dormant_accounts": [...]} envelope (each row:
// account, marked_at, last_activity). Until now the marks were
// visible only inside the process (IsDormant per account, the
// snapshot export), so an operator could not list which accounts
// are dormant, when each was marked, or when it last moved --
// the first signal was a customer's operator Post/Transfer
// rejected with ErrAccountDormant, then blind per-account
// probing. No parameters and no ?account= single lookup. Empty
// is 200 [] (never null). Pure read: it calls only
// ListDormantAccounts, never DetectDormant, so a GET never newly
// marks a quiet account, and it never reactivates, charges a
// dormancy fee, or escheats; there is no lazy clearing either --
// a system adjusting entry posting through a dormant account
// leaves the mark in place until ReactivateAccount (Go API only)
// clears it, so a listed account's operator bookings keep being
// rejected after this GET. The API-key scope gate needs
// read:ledger for every GET, so the list is covered exactly like
// the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/dormant-accounts
func (s *server) handleListDormantAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	rows := s.ledgerFor(r).ListDormantAccounts()
	if rows == nil {
		rows = []ledger.DormancyRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"dormant_accounts": rows})
}

// handleListFXRateBreakers implements GET /fx-rate-breakers
// (LG-582): every configured FX rate-move circuit breaker
// sorted by (from, to), so an operator can audit each pair's
// deviation budget and anchored mid — and see which breakers
// are tripped — without process-internal access. The envelope
// is {"fx_rate_breakers": [...]}; empty is [], never null.
// Each row carries from_currency, to_currency,
// max_deviation_bps, the anchor (anchor_num/anchor_den and
// anchor_version) and tripped/tripped_at (zero time while
// untripped), plus tripped_rate_num/den and
// tripped_deviation_bps once a breaker has tripped. ?from_currency= and
// ?to_currency= narrow to one side of the pair
// (case-insensitive; stored codes are uppercase ISO 4217),
// filters intersect, a malformed currency code is a 400, and
// a valid filter with no match is an empty list, not a 404.
// Pure read: it never sets, resets or trips a breaker
// (SetFXRateBreaker/ResetFXRateBreaker stay on the Go API),
// evaluates no live rate, books nothing, emits no audit
// event, and changes no state. The API-key scope gate needs
// read:ledger for every GET, so the bare list is covered
// exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/fx-rate-breakers
//	curl -s 'localhost:8080/fx-rate-breakers?from_currency=USD&to_currency=EUR'
func (s *server) handleListFXRateBreakers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	from := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("from_currency")))
	to := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("to_currency")))
	for _, code := range []string{from, to} {
		if code == "" {
			continue
		}
		valid := len(code) == 3
		for i := 0; valid && i < len(code); i++ {
			valid = code[i] >= 'A' && code[i] <= 'Z'
		}
		if !valid {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid currency code: " + code})
			return
		}
	}
	breakers := s.ledgerFor(r).FXRateBreakers()
	rows := make([]ledger.FXRateBreaker, 0, len(breakers))
	for _, b := range breakers {
		if from != "" && b.FromCurrency != from {
			continue
		}
		if to != "" && b.ToCurrency != to {
			continue
		}
		rows = append(rows, b)
	}
	writeJSON(w, http.StatusOK, map[string]any{"fx_rate_breakers": rows})
}

// handleListSettlementCutoffs implements GET
// /settlement-cutoffs (LG-583): every configured per-currency
// settlement cutoff sorted by currency, so an operator can
// audit each currency's cutoff wall-clock time and timezone —
// the table behind end-of-day reconciliation and funds-arrival
// expectations — without process-internal access or querying
// one currency's next window at a time. The envelope is
// {"settlement_cutoffs": [...]}; empty is [], never null.
// Each row carries currency, cutoff ("HH:MM") and timezone
// (an IANA name; "UTC" when configured without one).
// ?currency= narrows to one currency (case-insensitive;
// stored codes are uppercase ISO 4217), a malformed currency
// code is a 400, and a valid filter with no match is an empty
// list, not a 404. Pure read: it never sets or clears a
// cutoff (SetSettlementCutoff/ClearSettlementCutoff stay on
// the Go API), derives no next window, books nothing, emits
// no audit event, and changes no state. The API-key scope
// gate needs read:ledger for every GET, so the bare list is
// covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/settlement-cutoffs
//	curl -s 'localhost:8080/settlement-cutoffs?currency=USD'
func (s *server) handleListSettlementCutoffs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	currency := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("currency")))
	if currency != "" {
		valid := len(currency) == 3
		for i := 0; valid && i < len(currency); i++ {
			valid = currency[i] >= 'A' && currency[i] <= 'Z'
		}
		if !valid {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid currency code: " + currency})
			return
		}
	}
	cutoffs := s.ledgerFor(r).SettlementCutoffs()
	rows := make([]ledger.SettlementCutoff, 0, len(cutoffs))
	for _, c := range cutoffs {
		if currency != "" && c.Currency != currency {
			continue
		}
		rows = append(rows, c)
	}
	writeJSON(w, http.StatusOK, map[string]any{"settlement_cutoffs": rows})
}

// handleListAnchorCheckpoints implements GET
// /anchor-checkpoints (LG-584): every audit-chain anchor
// checkpoint oldest first, so an external auditor can check
// the anchored seq/head-hash sequence and which signing key
// attested each head without process-internal access or
// reading checkpoints.jsonl off disk. The envelope is
// {"anchor_checkpoints": [...]}; empty is [], never null
// (including a ledger with no anchor key configured — that
// is an empty inventory, not an error). Each row carries
// seq, head_hash, anchored_at, key_id and signature exactly
// as recorded; no private key material exists in the row.
// ?key_id= narrows to one signing key (TrimSpace'd and
// lowercased — key IDs are lowercase hex, so the filter is
// case-insensitive like the currency-code filters; missing,
// empty, or whitespace-only means no filter); an unknown or
// malformed key_id is an empty list, never a 404 or 400,
// matching the mandate_id filter. Pure read: it never
// anchors, verifies signatures, books anything, emits an
// audit event, or changes state (Anchor stays on
// POST /entries/anchor and the Go API). The API-key scope
// gate needs read:ledger for every GET, so the bare list is
// covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/anchor-checkpoints
//	curl -s 'localhost:8080/anchor-checkpoints?key_id=ab12cd34ef56ab78'
func (s *server) handleListAnchorCheckpoints(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	keyID := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("key_id")))
	checkpoints := s.ledgerFor(r).AnchorCheckpoints()
	rows := make([]ledger.AnchorCheckpoint, 0, len(checkpoints))
	for _, cp := range checkpoints {
		if keyID != "" && cp.KeyID != keyID {
			continue
		}
		rows = append(rows, cp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"anchor_checkpoints": rows})
}

// handleListFXRateOverrides implements GET
// /fx-rate-overrides (LG-585): every manual FX rate override
// ever proposed sorted by (from, to) — pending, active,
// rejected and expired alike — so an operator can audit the
// maker-checker override book (proposed price vs the market
// snapshot it deviated from, proposer/approver, reason, TTL
// and active window) without process-internal access. The
// envelope is {"fx_rate_overrides": [...]}; empty is [],
// never null. ?from_currency= and ?to_currency= narrow to
// one side of the pair (case-insensitive; stored codes are
// uppercase ISO 4217) and ?status= narrows to one lifecycle
// state (pending/active/rejected/expired, case-insensitive);
// filters intersect, a malformed currency code or unknown
// status is a 400, and a valid filter with no match is an
// empty list, not a 404. Pure read: it never proposes,
// approves or rejects an override (SetRateOverride /
// ApproveRateOverride / RejectRateOverride stay on the Go
// API), runs no expiry sweep (ExpireRateOverrides stays an
// operator timer), books nothing, emits no audit event, and
// changes no state. The API-key scope gate needs read:ledger
// for every GET, so the bare list is covered exactly like
// the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/fx-rate-overrides
//	curl -s 'localhost:8080/fx-rate-overrides?from_currency=USD&status=active'
func (s *server) handleListFXRateOverrides(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	from := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("from_currency")))
	to := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("to_currency")))
	for _, code := range []string{from, to} {
		if code == "" {
			continue
		}
		valid := len(code) == 3
		for i := 0; valid && i < len(code); i++ {
			valid = code[i] >= 'A' && code[i] <= 'Z'
		}
		if !valid {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid currency code: " + code})
			return
		}
	}
	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	switch status {
	case "", ledger.RateOverrideStatusPending, ledger.RateOverrideStatusActive,
		ledger.RateOverrideStatusRejected, ledger.RateOverrideStatusExpired:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: " + status})
		return
	}
	overrides := s.ledgerFor(r).RateOverrides()
	rows := make([]ledger.RateOverride, 0, len(overrides))
	for _, o := range overrides {
		if from != "" && o.FromCurrency != from {
			continue
		}
		if to != "" && o.ToCurrency != to {
			continue
		}
		if status != "" && o.Status != status {
			continue
		}
		rows = append(rows, o)
	}
	writeJSON(w, http.StatusOK, map[string]any{"fx_rate_overrides": rows})
}

// handleListLiquidityAlertThresholds implements GET
// /liquidity-alert-thresholds (LG-586): every configured
// low-liquidity alert floor sorted by (account, currency),
// so an operator can audit the intraday-liquidity alert
// configuration (which account/currency pairs have a floor
// and at what threshold_cents) without process-internal
// access. The envelope is {"liquidity_alert_thresholds":
// [...]}; empty is [], never null. ?account= narrows to
// one account (exact match after trimming) and ?currency=
// narrows to one currency (case-insensitive; stored codes
// are uppercase ISO 4217); filters intersect, a malformed
// currency code is a 400, and a valid filter with no match
// is an empty list, not a 404. Pure read: it never sets or
// clears a threshold (SetLiquidityAlertThreshold /
// ClearLiquidityAlertThreshold stay on the Go API),
// evaluates no alert (EvaluateLiquidityAlerts stays an
// operator timer), returns no live net position or breach
// verdict, books nothing, emits no audit event, and
// changes no state. The API-key scope gate needs
// read:ledger for every GET, so the bare list is covered
// exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/liquidity-alert-thresholds
//	curl -s 'localhost:8080/liquidity-alert-thresholds?account=cust&currency=USD'
func (s *server) handleListLiquidityAlertThresholds(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	currency := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("currency")))
	if currency != "" {
		valid := len(currency) == 3
		for i := 0; valid && i < len(currency); i++ {
			valid = currency[i] >= 'A' && currency[i] <= 'Z'
		}
		if !valid {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid currency code: " + currency})
			return
		}
	}
	thresholds := s.ledgerFor(r).ListLiquidityAlertThresholds()
	rows := make([]ledger.LiquidityAlertThreshold, 0, len(thresholds))
	for _, th := range thresholds {
		if account != "" && string(th.Account) != account {
			continue
		}
		if currency != "" && th.Currency != currency {
			continue
		}
		rows = append(rows, th)
	}
	writeJSON(w, http.StatusOK, map[string]any{"liquidity_alert_thresholds": rows})
}

// handleListReviewDelegations implements GET
// /review-delegations (LG-587): every non-revoked approver
// vote delegation sorted by (scope, review, principal,
// delegatee), so an operator can audit who may cast votes in
// whose place on the review/quorum/chain paths without
// process-internal access. The envelope is
// {"review_delegations": [...]}; empty is [], never null.
// ?scope= narrows to one voting path (review, quorum or
// chain; case-insensitive, anything else is a 400),
// ?principal= and ?delegatee= narrow by exact name after
// trimming; filters intersect and a valid filter with no
// match is an empty list, not a 404. Expiry is lazy by
// predicate in the accessor: a lapsed delegation is still
// listed until revoked (it just can no longer back a vote),
// and revoked delegations never appear. Pure read: it never
// grants or revokes a delegation (DelegateVote /
// RevokeDelegation stay on the Go API), casts no vote,
// books nothing, emits no audit event, and changes no
// state. The API-key scope gate needs read:ledger for every
// GET, so the bare list is covered exactly like the other
// operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/review-delegations
//	curl -s 'localhost:8080/review-delegations?scope=quorum&principal=alice'
func (s *server) handleListReviewDelegations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	scope := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scope")))
	if scope != "" && scope != ledger.DelegationScopeReview &&
		scope != ledger.DelegationScopeQuorum && scope != ledger.DelegationScopeChain {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid delegation scope: " + scope})
		return
	}
	principal := strings.TrimSpace(r.URL.Query().Get("principal"))
	delegatee := strings.TrimSpace(r.URL.Query().Get("delegatee"))
	delegations := s.ledgerFor(r).ReviewDelegations()
	rows := make([]ledger.ReviewDelegation, 0, len(delegations))
	for _, d := range delegations {
		if scope != "" && d.Scope != scope {
			continue
		}
		if principal != "" && d.Principal != principal {
			continue
		}
		if delegatee != "" && d.Delegatee != delegatee {
			continue
		}
		rows = append(rows, d)
	}
	writeJSON(w, http.StatusOK, map[string]any{"review_delegations": rows})
}

// handleListInterestTiers implements GET /interest-tiers
// (LG-588): the installed tiered deposit-rate ladder in
// ascending min_cents order (the accessor's installation
// order, first band at zero), so an operator can audit the
// deposit pricing bands out of process instead of inferring
// them from interest_tiers_set audit events. The envelope
// is {"interest_tiers": [...]}; each row carries min_cents
// and rate_bps. When no ladder is configured the accessor
// returns nil and the list is [], never null. Pure read: it
// never sets or clears the ladder (SetInterestTiers stays
// on the Go API), triggers no AccrueInterestTiered booking,
// returns no per-account accrued-interest estimate, books
// nothing, emits no audit event, and changes no state. The
// API-key scope gate needs read:ledger for every GET, so
// the bare list is covered exactly like the other operator
// reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/interest-tiers
func (s *server) handleListInterestTiers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	tiers := s.ledgerFor(r).InterestTiers()
	rows := make([]ledger.InterestTier, 0, len(tiers))
	rows = append(rows, tiers...)
	writeJSON(w, http.StatusOK, map[string]any{"interest_tiers": rows})
}

// handleListRebateTiers implements GET /rebate-tiers
// (LG-589): the installed maker-rebate ladder in ascending
// min_volume_cents order (the accessor's installation
// order, first band at zero), so a maker or operator can
// audit the whole pricing table out of process instead of
// inferring a band from a per-account RebateQuoteFor quote.
// The envelope is {"rebate_tiers": [...]}; each row carries
// min_volume_cents and rebate_bps. When no ladder is
// configured the accessor returns nil and the list is [],
// never null. Pure read: it never sets or clears the ladder
// (SetRebateTiers stays on the Go API), triggers no
// RebateQuoteFor pricing or SettleMakerRebates settlement,
// returns no per-maker monthly volume, wash-trade counter
// or settled-month data, books nothing, emits no audit
// event, and changes no state. The API-key scope gate needs
// read:ledger for every GET, so the bare list is covered
// exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/rebate-tiers
func (s *server) handleListRebateTiers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	tiers := s.ledgerFor(r).RebateTiers()
	rows := make([]ledger.RebateTier, 0, len(tiers))
	rows = append(rows, tiers...)
	writeJSON(w, http.StatusOK, map[string]any{"rebate_tiers": rows})
}

// handleListPostingRules implements GET /posting-rules
// (LG-590): the installed automatic posting rules in
// registration order (the accessor's order, deliberately not
// re-sorted — registration order is evaluation order), so an
// operator can audit which derived legs a transfer, capture
// or sweep event may book out of process. The envelope is
// {"posting_rules": [...]}; each row carries name,
// event_kind, legs, and min_amount_cents / currency /
// account_prefix when set; empty is [], never null.
// ?event_kind= narrows to one event kind (transfer, capture
// or sweep; case-insensitive, anything else is a 400) and
// ?currency= narrows by currency (case-insensitive, a
// malformed code is a 400); filters intersect and a valid
// filter with no match is an empty list, not a 404. A rule
// with no currency set matches any currency filter, mirroring
// the match predicate: an unset currency fires on events in
// every currency, so it belongs in every currency view. Pure
// read: it never replaces the rule set (SetPostingRules
// stays on the Go API), evaluates no rule, books no derived
// entry, returns no trigger history or per-rule stats, emits
// no audit event, and changes no state. The API-key scope
// gate needs read:ledger for every GET, so the bare list is
// covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/posting-rules
//	curl -s 'localhost:8080/posting-rules?event_kind=transfer&currency=USD'
func (s *server) handleListPostingRules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	eventKind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("event_kind")))
	if eventKind != "" && eventKind != ledger.PostingEventTransfer &&
		eventKind != ledger.PostingEventCapture && eventKind != ledger.PostingEventSweep {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid posting rule event kind: " + eventKind})
		return
	}
	currency := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("currency")))
	if currency != "" {
		valid := len(currency) == 3
		for i := 0; valid && i < len(currency); i++ {
			valid = currency[i] >= 'A' && currency[i] <= 'Z'
		}
		if !valid {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid currency code: " + currency})
			return
		}
	}
	rules := s.ledgerFor(r).PostingRules()
	rows := make([]ledger.PostingRule, 0, len(rules))
	for _, rule := range rules {
		if eventKind != "" && rule.EventKind != eventKind {
			continue
		}
		// An empty rule currency matches any currency filter:
		// the rule fires on events in every currency.
		if currency != "" && rule.Currency != "" && rule.Currency != currency {
			continue
		}
		rows = append(rows, rule)
	}
	writeJSON(w, http.StatusOK, map[string]any{"posting_rules": rows})
}

// handleListTimestampAnchors implements GET
// /timestamp-anchors (LG-591): the loaded TSA timestamp
// anchors, oldest first (the accessor's order, deliberately
// not re-sorted — sequence continuity is the audit point),
// so an external auditor can check the full anchoring
// history instead of only the latest anchor embedded in
// GET /entries/verify. The envelope is
// {"timestamp_anchors": [...]}; each row carries seq,
// head_hash, anchored_at, tsa_url, gen_time and serial;
// empty is [], never null. The token field is deliberately
// omitted: the base64 DER is large and stays in
// tsa_anchors.jsonl for offline verification.
// ?tsa_url= narrows to one issuing authority (exact match)
// and ?min_seq= narrows to anchors at or after that chain
// length (a non-numeric or negative value is a 400);
// filters intersect and a valid filter with no match is an
// empty list, not a 404. Pure read: it triggers no new
// anchoring, performs no token verification, configures no
// TSA endpoint or trust certificate, emits no audit event,
// and changes no state. The API-key scope gate needs
// read:ledger for every GET, so the bare list is covered
// exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/timestamp-anchors
//	curl -s 'localhost:8080/timestamp-anchors?tsa_url=https://tsa.example/tsa&min_seq=100'
func (s *server) handleListTimestampAnchors(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var minSeq uint64
	if raw := strings.TrimSpace(r.URL.Query().Get("min_seq")); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid min_seq: " + raw})
			return
		}
		minSeq = n
	}
	tsaURL := strings.TrimSpace(r.URL.Query().Get("tsa_url"))
	type anchorRow struct {
		Seq        uint64    `json:"seq"`
		HeadHash   string    `json:"head_hash"`
		AnchoredAt time.Time `json:"anchored_at"`
		TSAURL     string    `json:"tsa_url"`
		GenTime    time.Time `json:"gen_time"`
		Serial     string    `json:"serial"`
	}
	anchors := s.ledgerFor(r).TimestampAnchors()
	rows := make([]anchorRow, 0, len(anchors))
	for _, a := range anchors {
		if tsaURL != "" && a.TSAURL != tsaURL {
			continue
		}
		if a.Seq < minSeq {
			continue
		}
		rows = append(rows, anchorRow{
			Seq: a.Seq, HeadHash: a.HeadHash, AnchoredAt: a.AnchoredAt,
			TSAURL: a.TSAURL, GenTime: a.GenTime, Serial: a.Serial,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"timestamp_anchors": rows})
}

// handleAccrueCreditInterest implements POST
// /credit-lines/accrue-interest: books one day's interest on a credit
// line's utilization (see ledger.AccrueCreditInterest). The body carries
// account and an optional currency; the day defaults to today (UTC) and
// can be pinned with ?asof=RFC3339. The booking is idempotent per
// (account, currency, day): re-running a day replays the original row
// with 200.
//
// A first-time accrual returns 201; an unknown line returns 404;
// interest that would breach the line's floor returns 422
// (ErrCreditLimitExceeded); a ledger without a configured
// interest-income account returns 500 (operator misconfiguration — see
// LEDGER_CREDIT_INTEREST_INCOME).
// decodeOptionalJSONBody is decodeJSONBody for endpoints where the
// request body is fully optional (parameters also arrive via the query
// string). A missing body leaves v at its zero value instead of
// rejecting with "invalid JSON body: EOF".
func (s *server) decodeOptionalJSONBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.ContentLength == 0 {
		return true
	}
	return s.decodeJSONBody(w, r, v)
}

func (s *server) handleAccrueCreditInterest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.CreditInterestAccrualsTotal.Add(1)
	var req struct {
		Account  ledger.AccountID `json:"account"`
		Currency string           `json:"currency"`
	}
	if !s.decodeOptionalJSONBody(w, r, &req) {
		return
	}
	var asof time.Time
	if raw := r.URL.Query().Get("asof"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid asof: " + err.Error()})
			return
		}
		asof = t
	}
	// Account and currency ride in the JSON body or the query string,
	// whichever the client sent.
	account, currency := req.Account, req.Currency
	if account == "" {
		account = ledger.AccountID(r.URL.Query().Get("account"))
	}
	if currency == "" {
		currency = r.URL.Query().Get("currency")
	}
	entry, duplicate, err := s.ledgerFor(r).AccrueCreditInterest(account, currency, asof)
	if err != nil {
		if errors.Is(err, ledger.ErrCreditLineNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditLimitExceeded) {
			s.metrics.CreditLimitRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientCollateral) {
			s.metrics.CollateralRejections.Add(1)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrCreditInterestIncomeNotConfigured) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		writeJSON(w, http.StatusOK, entry)
		return
	}
	writeJSON(w, http.StatusCreated, entry)
}

type registerECLExposureRequest struct {
	Account       ledger.AccountID `json:"account"`
	Currency      string           `json:"currency"`
	ExposureCents int64            `json:"exposure_cents"`
	DaysPastDue   int64            `json:"days_past_due"`
}

// handleRegisterECLExposure implements POST /ecl/exposures: registers
// (or re-registers) a manual credit exposure for an obligor without a
// credit line (see ledger.RegisterECLExposure). The body carries the
// account, the exposure in cents, and the days past due; the currency
// defaults to USD. Re-registering updates the amount and DPD in place.
// Malformed requests return 400.
func (s *server) handleRegisterECLExposure(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.ECLExposureRequestsTotal.Add(1)
	var req registerECLExposureRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	exp, err := s.ledgerFor(r).RegisterECLExposure(req.Account, req.Currency, req.ExposureCents, req.DaysPastDue)
	if err != nil {
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, exp)
}

type setECLDaysPastDueRequest struct {
	Account     ledger.AccountID `json:"account"`
	Currency    string           `json:"currency"`
	DaysPastDue int64            `json:"days_past_due"`
}

// handleSetECLDaysPastDue implements POST /ecl/exposures/dpd: updates
// the days-past-due tracking for an (account, currency) exposure (see
// ledger.SetECLDaysPastDue). It works on both exposure sources — a
// manually registered exposure, or a credit-line-sourced exposure,
// whose row is created on first update. With neither a manual exposure
// nor a credit line the call returns 404; malformed requests return
// 400.
func (s *server) handleSetECLDaysPastDue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req setECLDaysPastDueRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if err := s.ledgerFor(r).SetECLDaysPastDue(req.Account, req.Currency, req.DaysPastDue); err != nil {
		if errors.Is(err, ledger.ErrECLExposureNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			s.metrics.CurrencyRejections.Add(1)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleListECLExposures implements GET /ecl/exposures: lists every
// tracked ECL exposure row, sorted by (account, currency), as a bare
// JSON array (see ledger.ECLExposures). ?stage=1|2|3 (LG-530) narrows
// the list to one IFRS 9 stage — the provisioning review's first
// grouping dimension; a missing or empty value lists everything, and
// any other value (non-integer or outside 1..3) is 400 invalid stage.
// ?account= (LG-533) narrows to one obligor across every currency
// (exact, case-sensitive internal AccountID, TrimSpace'd; missing,
// empty, or whitespace-only means no filter, an unknown account is
// [], never 400). ?currency= (LG-538) narrows to one currency across
// every obligor (exact, case-sensitive, no normalization, TrimSpace'd;
// missing, empty, or whitespace-only means no filter, an unknown or
// lowercase currency is [], never 400). Present filters compose as an
// intersection by the (account, currency) key. The envelope stays a
// bare array — no total. Read-only: no audit event, no metrics, and an empty result
// is [], never null.
//
//	curl -s localhost:8080/ecl/exposures
//	curl -s 'localhost:8080/ecl/exposures?stage=3'
//	curl -s 'localhost:8080/ecl/exposures?account=borrower&stage=2'
//	curl -s 'localhost:8080/ecl/exposures?currency=USD&stage=2'
func (s *server) handleListECLExposures(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	stage := r.URL.Query().Get("stage")
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	// Collect one filtered list per present filter, then intersect
	// by the (account, currency) key, keeping the first list's
	// (account, currency) order (the large-tx/SAR lists precedent).
	var lists [][]ledger.ECLExposure
	if stage != "" {
		if stage != "1" && stage != "2" && stage != "3" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid stage: want 1, 2, or 3"})
			return
		}
		byStage, err := s.ledgerFor(r).ECLExposuresByStage(int(stage[0] - '0'))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid stage: want 1, 2, or 3"})
			return
		}
		lists = append(lists, byStage)
	}
	if account != "" {
		lists = append(lists, s.ledgerFor(r).ECLExposuresByAccount(account))
	}
	if currency != "" {
		lists = append(lists, s.ledgerFor(r).ECLExposuresByCurrency(currency))
	}
	var rows []ledger.ECLExposure
	if len(lists) == 0 {
		rows = s.ledgerFor(r).ECLExposures()
	} else {
		type exposureKey struct {
			account  ledger.AccountID
			currency string
		}
		keep := make(map[exposureKey]struct{}, len(lists[0]))
		for _, row := range lists[0] {
			keep[exposureKey{row.Account, row.Currency}] = struct{}{}
		}
		for _, list := range lists[1:] {
			next := make(map[exposureKey]struct{}, len(list))
			for _, row := range list {
				key := exposureKey{row.Account, row.Currency}
				if _, ok := keep[key]; ok {
					next[key] = struct{}{}
				}
			}
			keep = next
		}
		rows = make([]ledger.ECLExposure, 0, len(lists[0]))
		for _, row := range lists[0] {
			if _, ok := keep[exposureKey{row.Account, row.Currency}]; ok {
				rows = append(rows, row)
			}
		}
	}
	if rows == nil {
		rows = []ledger.ECLExposure{}
	}
	writeJSON(w, http.StatusOK, rows)
}

// handleBookECLProvision implements POST /ecl/provisions: books one
// day's expected credit loss provision for an obligor (see
// ledger.BookECLProvision). The body carries account and an optional
// currency; the day defaults to today (UTC) and can be pinned with
// ?asof=RFC3339. The booking is idempotent per (account, currency,
// day): re-running a day replays the original row with 200.
//
// A first-time provision returns 201; an obligor with no tracked
// exposure returns 404; a ledger without the configured expense or
// allowance account returns 500 (operator misconfiguration — see
// LEDGER_ECL_EXPENSE and LEDGER_ECL_ALLOWANCE); a dust provision
// returns 400.
func (s *server) handleBookECLProvision(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.ECLProvisionRequestsTotal.Add(1)
	var req struct {
		Account  ledger.AccountID `json:"account"`
		Currency string           `json:"currency"`
	}
	if !s.decodeOptionalJSONBody(w, r, &req) {
		return
	}
	var asof time.Time
	if raw := r.URL.Query().Get("asof"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid asof: " + err.Error()})
			return
		}
		asof = t
	}
	// Account and currency ride in the JSON body or the query string,
	// whichever the client sent.
	account, currency := req.Account, req.Currency
	if account == "" {
		account = ledger.AccountID(r.URL.Query().Get("account"))
	}
	if currency == "" {
		currency = r.URL.Query().Get("currency")
	}
	entry, duplicate, err := s.ledgerFor(r).BookECLProvision(account, currency, asof)
	if err != nil {
		s.metrics.ECLProvisionRejectionsTotal.Add(1)
		if errors.Is(err, ledger.ErrECLExposureNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrECLLossExpenseNotConfigured) ||
			errors.Is(err, ledger.ErrECLAllowanceNotConfigured) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if duplicate {
		s.metrics.ECLProvisionReplaysTotal.Add(1)
		writeJSON(w, http.StatusOK, entry)
		return
	}
	writeJSON(w, http.StatusCreated, entry)
}

// handleSetECLStageConfig implements POST /ecl/config: replaces the
// ledger's IFRS 9 staging configuration (see ledger.SetECLStageConfig).
// An invalid configuration returns 400; the change is structural
// config and never bumps the journal version.
func (s *server) handleSetECLStageConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var cfg ledger.ECLStageConfig
	if !s.decodeJSONBody(w, r, &cfg) {
		return
	}
	if err := s.ledgerFor(r).SetECLStageConfig(cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.ledgerFor(r).ECLStageConfig())
}

// resolveAccountRef resolves an account reference carried by a path or
// query parameter: a registered alias maps to the account it names, and
// anything else is used as the account ID verbatim (see
// ledger.ResolveAccount). The second return value is the account's
// current alias ("" when the account has none), echoed on the
// balance/snapshot/trial-balance responses (LG-31).
//
// Alias resolution applies to the account-scope read endpoints
// (balance, snapshot, trial-balance, balance-at, entries, statement,
// merkle-proof, rollup, ofx, balance-history, and the alias endpoints
// themselves). Write endpoints (parent, tags, close, freeze, alias
// management aside) keep taking canonical account IDs: writes are
// audited against the canonical ID, and resolving aliases on the write
// path would let a rebound alias silently retarget in-flight
// automation. Reads are where human operators paste aliases, so reads
// resolve and writes do not.
func (s *server) resolveAccountRef(r *http.Request, ref string) (ledger.AccountID, string) {
	return s.ledgerFor(r).ResolveAccount(ref)
}

// handleBalance implements GET /accounts/{id}/balance.
//
// available_cents is the account's spendable funds: net balance minus
// active authorization holds (see POST /holds) minus funds frozen by
// pending transfer reviews (see POST /transfers/{id}/approve). A hold
// or a review freeze reserves funds without moving them, so
// balance_cents keeps reporting the journaled net while
// available_cents reports what can still be authorized.
func (s *server) handleBalance(w http.ResponseWriter, r *http.Request) {
	s.metrics.BalanceQueries.Add(1)
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account, alias := s.resolveAccountRef(r, id)
	l := s.ledgerFor(r)
	resp := map[string]any{
		"account":              string(account),
		"balance_cents":        l.Balance(account),
		"available_cents":      l.Available(account),
		"frozen":               l.IsFrozen(account),
		"partial_frozen_cents": l.PartialFrozenAmount(account),
	}
	if alias != "" {
		resp["alias"] = alias
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleSnapshot implements GET /accounts/{id}/snapshot.
// Returns the account's balance together with the ledger version at read
// time, so reconciliation consumers can tell whether anything changed
// between two reads without comparing full entry logs.
func (s *server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account, alias := s.resolveAccountRef(r, id)
	l := s.ledgerFor(r)
	balance, version := l.Snapshot(account)
	resp := map[string]any{
		"account":       string(account),
		"balance_cents": balance,
		"version":       version,
		"frozen":        l.IsFrozen(account),
	}
	if alias != "" {
		resp["alias"] = alias
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleMerkleProof implements GET /accounts/{id}/merkle-proof[?currency=XXX]
// (LG-78): the inclusion proof for one account's balance in the snapshot
// balance-Merkle tree (see ledger/merkle.go). The proof is self-contained:
// it carries the leaf (the committed balance), the sibling hash path up
// to the root, and the root itself, so an offline verifier needs nothing
// else — ledger.VerifyMerkleProof recomputes the leaf hash and folds the
// siblings, reporting whether they reach the anchored root.
//
// currency is optional and defaults to USD; an unknown account (no leaf
// in the tree) reports 404 — there is no committed balance to prove.
func (s *server) handleMerkleProof(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account, _ := s.resolveAccountRef(r, id)
	currency := r.URL.Query().Get("currency")
	proof, rootHex, version, err := s.ledgerFor(r).MerkleProofFor(account, currency)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrMerkleLeafNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrInvalidCurrency):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	if currency == "" {
		currency = ledger.DefaultCurrency
	}
	leafHex := hex.EncodeToString(ledger.MerkleLeafEncoding(proof.Leaf))
	siblings := make([]string, len(proof.Siblings))
	for i, sib := range proof.Siblings {
		siblings[i] = hex.EncodeToString(sib[:])
	}
	s.metrics.MerkleProofQueries.Add(1)
	writeJSON(w, http.StatusOK, map[string]any{
		"account":       string(account),
		"currency":      currency,
		"balance_cents": proof.Leaf.BalanceCents,
		"version":       version,
		"merkle_root":   rootHex,
		"leaf_index":    proof.LeafIndex,
		// The hex canonical leaf encoding, so a verifier can recompute
		// the leaf hash without reimplementing the field layout:
		// sha256(0x00 || leaf) must equal the first proof step.
		"leaf":          leafHex,
		"leaf_encoding": "u64be(len(account)) || account || u64be(len(currency)) || currency || i64be(balance_cents), hashed as sha256(0x00 || encoding); inner nodes sha256(0x01 || left || right); odd last node pairs with itself",
		"siblings":      siblings,
	})
}

// handleBalanceAt implements GET /accounts/{id}/balance-at?version=N[&currency=XXX].
// Returns the account's net balance as of ledger version N — the balance
// after exactly N successful posts — for audit replay and point-in-time
// reconciliation. The version /snapshot reports can be fed back here to
// reproduce the balance that was current then.
//
// version is required and must be a non-negative integer; a version beyond
// the current ledger version is 422 (the future has no balance yet).
// currency is optional and defaults to USD. Like /balance and /snapshot,
// an unknown account reports zero.
func (s *server) handleBalanceAt(w http.ResponseWriter, r *http.Request) {
	s.metrics.BalanceAtQueries.Add(1)
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account, _ := s.resolveAccountRef(r, id)
	version, err := strconv.ParseUint(r.URL.Query().Get("version"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "version query parameter is required as a non-negative integer"})
		return
	}
	currency := r.URL.Query().Get("currency")
	if currency == "" {
		currency = ledger.DefaultCurrency
	}
	balance, err := s.ledgerFor(r).BalanceAt(account, currency, version)
	if err != nil {
		if errors.Is(err, ledger.ErrVersionInFuture) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":       string(account),
		"currency":      currency,
		"version":       version,
		"balance_cents": balance,
	})
}

// handleOFXExport implements GET /accounts/{id}/ofx:
// an OFX 2.x bank statement for the account, generated from the journal
// (see ledger.ExportOFX). Query parameters: currency (optional, default
// all currencies as separate statement segments), since/until (optional
// RFC 3339 bounds, half-open [since, until)), after_entry_id (optional
// resume checkpoint from a previous response's X-Ledger-OFX-Checkpoint
// header). The body is the OFX document; the checkpoint of the last
// exported entry rides the response header so clients can page long
// statements without duplicating or skipping rows.
func (s *server) handleOFXExport(w http.ResponseWriter, r *http.Request) {
	s.metrics.OFXExports.Add(1)
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account, _ := s.resolveAccountRef(r, id)
	q := r.URL.Query()
	var since, until time.Time
	if raw := q.Get("since"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "since must be RFC 3339"})
			return
		}
		since = t
	}
	if raw := q.Get("until"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "until must be RFC 3339"})
			return
		}
		until = t
	}
	doc, checkpoint, err := s.ledgerFor(r).ExportOFX(ledger.OFXExportOptions{
		Account:      account,
		Currency:     q.Get("currency"),
		Since:        since,
		Until:        until,
		AfterEntryID: q.Get("after_entry_id"),
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/x-ofx; charset=utf-8")
	if checkpoint != "" {
		w.Header().Set("X-Ledger-OFX-Checkpoint", checkpoint)
	}
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleMT101Export implements GET /exports/mt101 (LG-391): a SWIFT
// FIN MT101 customer request for transfer generated from the
// journaled transfer principals (see ledger.ExportMT101) — the FIN
// twin of the pain.001 export. Query parameters: debtor (required,
// the single debit account), creditor (optional payee filter),
// currency (optional ISO 4217 code), since / until (optional RFC
// 3339 time bounds, half-open [since, until)), execute_on
// (optional RFC 3339 timestamp or YYYY-MM-DD date, default the
// export day UTC), charge_bearer (optional OUR/BEN/SHA, default
// SHA). A malformed timestamp, an inverted window, an invalid
// currency, a missing debtor, a bad charge bearer, zero matching
// payments, or an unrenderable transfer ID is a 400, fail-fast; a
// payment whose debtor or creditor has no registered IBAN fails
// the whole export with a 400 (fail-closed, see
// ledger.ErrMissingAccountIBAN — no forged identifiers). The body
// is the FIN MT101 text. The export is read-only: it bumps no
// version and books nothing, but every export emits an
// mt101_exported audit event.
func (s *server) handleMT101Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT101Exports.Add(1)
	q := r.URL.Query()
	debtor := q.Get("debtor")
	if debtor == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "debtor is required"})
		return
	}
	var since, until, executeOn time.Time
	if raw := q.Get("since"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "since must be RFC 3339"})
			return
		}
		since = t
	}
	if raw := q.Get("until"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "until must be RFC 3339"})
			return
		}
		until = t
	}
	if raw := q.Get("execute_on"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			// A plain calendar date is the natural way to name an
			// execution day; accept it too.
			t, err = time.Parse("2006-01-02", raw)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "execute_on must be RFC 3339 or YYYY-MM-DD"})
				return
			}
		}
		executeOn = t
	}
	doc, err := s.ledgerFor(r).ExportMT101(ledger.MT101ExportOptions{
		Debtor:       ledger.AccountID(debtor),
		Creditor:     ledger.AccountID(q.Get("creditor")),
		Currency:     q.Get("currency"),
		Since:        since,
		Until:        until,
		ExecuteOn:    executeOn,
		ChargeBearer: q.Get("charge_bearer"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrInvalidMT101Export),
			errors.Is(err, ledger.ErrInvalidCurrency),
			errors.Is(err, ledger.ErrInvalidPain001Range),
			errors.Is(err, ledger.ErrMissingAccountIBAN):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleMT101Apply implements POST /exports/mt101/apply (LG-439):
// applies a customer's SWIFT FIN MT101 request for transfer to the
// ledger — the inbound half of the MT101 lifecycle, the mirror of
// the outbound export (GET /exports/mt101, LG-391). The body is the
// raw MT101 FIN text; its :50H: names the debtor account, each
// :21: names one transfer to book through PostTransfer, and its
// :30: carries the execution date. Each booked transfer emits one
// mt101_transfer_booked event; a transfer refused by any
// PostTransfer gate parks in the repair queue instead of blocking
// the other payments. A re-sent :20:+:21: with the same terms is
// an idempotent no-op; a :20:+:21: reused for different terms is
// a conflict. Error mapping: a malformed FIN document is a 400;
// an unknown debtor or creditor IBAN, a :52A:/:57a: mismatch, or
// a :20:+:21: reused for different terms is a 422. The operator
// identity comes from the x-ledger-actor header, like the other
// operator actions.
func (s *server) handleMT101Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT101Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT101(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT101(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT101UnknownAccount),
			errors.Is(err, ledger.ErrMT101MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidMT101):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt101/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT101 request for transfer failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePain001Export implements GET /exports/pain001: an ISO 20022
// pain.001.001.03 customer credit transfer initiation generated from the
// journaled transfer principals (see ledger.ExportPain001). Query
// parameters: from/to (optional RFC 3339 time bounds, half-open
// [from, to), the OFX export convention), debtor/creditor (optional
// payer/payee account filters), currency (optional ISO 4217 code). A
// malformed timestamp, an inverted window, or an invalid currency is a
// 400, fail-fast; a payment whose debtor or creditor has no registered
// IBAN fails the whole export with a 422 (fail-closed, see
// ledger.ErrMissingAccountIBAN — no forged identifiers). The body is the
// pain.001 XML document. The export is read-only: it bumps no version
// and books nothing, but every export emits a pain001_exported audit
// event.
func (s *server) handlePain001Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain001Exports.Add(1)
	q := r.URL.Query()
	var from, to time.Time
	if raw := q.Get("from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from must be RFC 3339"})
			return
		}
		from = t
	}
	if raw := q.Get("to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must be RFC 3339"})
			return
		}
		to = t
	}
	doc, err := s.ledgerFor(r).ExportPain001(ledger.Pain001ExportOptions{
		Debtor:   ledger.AccountID(q.Get("debtor")),
		Creditor: ledger.AccountID(q.Get("creditor")),
		Currency: q.Get("currency"),
		Since:    from,
		Until:    to,
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ledger.ErrMissingAccountIBAN) {
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePain007Export implements GET /exports/pain007 (LG-401): an
// ISO 20022 pain.007.001.02 customer payment cancellation request for
// one registered transfer (see ledger.ExportPain007) — the customer
// asks the bank to cancel a payment already sent. Query parameters:
// transfer_id (required), reason (optional cancellation reason code:
// DUPL/AM09/FRAD/CUST; empty omits the Rsn block). The export is
// read-only: it changes no transfer state and opens no record;
// whether the bank honours the request is confirmed by a pain.002 /
// pacs.002 receipt. Error mapping: missing transfer_id, an invalid
// reason, or a malformed request is 400; an unknown transfer is 404;
// an already-reversed transfer is 409; a pending-review transfer or
// a missing debtor/creditor IBAN is 422 (fail-closed).
func (s *server) handlePain007Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain007Exports.Add(1)
	q := r.URL.Query()
	transferID := q.Get("transfer_id")
	if transferID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer_id is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPain007(ledger.Pain007ExportOptions{
		TransferID: transferID,
		ReasonCode: q.Get("reason"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrInvalidPain007Export) ||
			errors.Is(err, ledger.ErrInvalidPain007Reason) {
			status = http.StatusBadRequest
		} else if errors.Is(err, ledger.ErrUnknownPain007Transfer) {
			status = http.StatusNotFound
		} else if errors.Is(err, ledger.ErrAlreadyReversed) {
			status = http.StatusConflict
		} else if errors.Is(err, ledger.ErrPain007PendingReview) ||
			errors.Is(err, ledger.ErrMissingAccountIBAN) {
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleCAMT052Export implements GET /exports/camt052 (LG-170): an
// ISO 20022 camt.052.001.02 BankToCustomerAccountReport — the intraday
// sibling of the camt.053 end-of-day statement (see
// ledger.ExportCAMT052). Query parameters: account (required), rpt_id
// (required), since (required, RFC 3339), until (required, RFC 3339),
// currency (optional ISO 4217 filter), msg_id (optional, defaults to
// rpt_id). The report is read-only: no version bump, no audit event.
// Error mapping: missing/invalid parameters are 400; an unknown
// account exports a valid empty report (banks do send those).
func (s *server) handleCAMT052Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT052Exports.Add(1)
	q := r.URL.Query()
	account := q.Get("account")
	rptID := q.Get("rpt_id")
	if account == "" || rptID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account and rpt_id are required"})
		return
	}
	since, err := time.Parse(time.RFC3339, q.Get("since"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since: " + err.Error()})
		return
	}
	until, err := time.Parse(time.RFC3339, q.Get("until"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid until: " + err.Error()})
		return
	}
	doc, err := s.ledgerFor(r).ExportCAMT052(ledger.CAMT052ReportOptions{
		Account:  ledger.AccountID(account),
		RptID:    rptID,
		MsgID:    q.Get("msg_id"),
		Since:    since,
		Until:    until,
		Currency: q.Get("currency"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrEmptyAccountID) ||
			errors.Is(err, ledger.ErrInvalidCAMT052Report) ||
			errors.Is(err, ledger.ErrInvalidCurrency) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleCAMT053Export implements GET /exports/camt053 (LG-381): an
// ISO 20022 camt.053.001.02 BankToCustomerStatement — the end-of-day
// sibling of the camt.052 intraday report (see
// ledger.ExportCAMT053). Query parameters: account (required),
// stmt_id (required), msg_id (optional, defaults to stmt_id),
// currency (optional ISO 4217 filter), since/until (optional RFC 3339
// bounds, half-open [Since, Until)). The export is read-only: no
// version bump, no audit event. Error mapping: missing/invalid
// parameters are 400; an unknown account exports a valid empty
// statement (banks do send those).
func (s *server) handleCAMT053Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT053Exports.Add(1)
	q := r.URL.Query()
	account := q.Get("account")
	stmtID := q.Get("stmt_id")
	if account == "" || stmtID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account and stmt_id are required"})
		return
	}
	var since, until time.Time
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since: " + err.Error()})
			return
		}
		since = t
	}
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid until: " + err.Error()})
			return
		}
		until = t
	}
	doc, err := s.ledgerFor(r).ExportCAMT053(ledger.CAMT053ExportOptions{
		Account:  ledger.AccountID(account),
		StmtID:   stmtID,
		MsgID:    q.Get("msg_id"),
		Since:    since,
		Until:    until,
		Currency: q.Get("currency"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrEmptyAccountID) ||
			errors.Is(err, ledger.ErrInvalidCAMT053Export) ||
			errors.Is(err, ledger.ErrInvalidCurrency) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleCAMT054Export implements GET /exports/camt054 (LG-384): an
// ISO 20022 camt.054.001.08 BankToCustomerDebitCreditNotification —
// the per-entry sibling of the camt.053 end-of-day statement (see
// ledger.ExportCAMT054). Query parameters: account (required),
// msg_id (optional, defaults to the notification batch identifier
// "camt054-<account>"), currency (optional ISO 4217 filter),
// since/until (optional RFC 3339 bounds, half-open [Since, Until)).
// The export is read-only: no version bump, no audit event. Error
// mapping: missing/invalid parameters are 400; an unknown account
// exports a valid empty notification (banks do send those).
func (s *server) handleCAMT054Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT054Exports.Add(1)
	q := r.URL.Query()
	account := q.Get("account")
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	var since, until time.Time
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since: " + err.Error()})
			return
		}
		since = t
	}
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid until: " + err.Error()})
			return
		}
		until = t
	}
	doc, err := s.ledgerFor(r).ExportCAMT054(ledger.CAMT054ExportOptions{
		Account:  ledger.AccountID(account),
		MsgID:    q.Get("msg_id"),
		Since:    since,
		Until:    until,
		Currency: q.Get("currency"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrEmptyAccountID) ||
			errors.Is(err, ledger.ErrInvalidCAMT054Export) ||
			errors.Is(err, ledger.ErrInvalidCurrency) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleCAMT060Export implements GET /exports/camt060 (LG-400): an
// ISO 20022 camt.060.001.03 AccountReportingRequest — the request side
// of the camt.052/053/054 family (see ledger.ExportCAMT060): it asks
// the account servicing institution to send a report for the account
// (named by its registered IBAN) over the optional since/until window.
// The export is read-only: no version bump, no audit event. Error
// mapping: missing/invalid parameters are 400 (including a lone
// until, which FrToDt cannot express); an unknown account is 404;
// a known account with no registered IBAN is 422 (fail-closed, no
// forged identifiers).
func (s *server) handleCAMT060Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT060Exports.Add(1)
	q := r.URL.Query()
	account := q.Get("account")
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	var since, until time.Time
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since: " + err.Error()})
			return
		}
		since = t
	}
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid until: " + err.Error()})
			return
		}
		until = t
	}
	doc, err := s.ledgerFor(r).ExportCAMT060(ledger.CAMT060ExportOptions{
		Account:  ledger.AccountID(account),
		FromDate: since,
		ToDate:   until,
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrEmptyAccountID) ||
			errors.Is(err, ledger.ErrInvalidCAMT060Export) {
			status = http.StatusBadRequest
		} else if errors.Is(err, ledger.ErrUnknownCAMT060Account) {
			status = http.StatusNotFound
		} else if errors.Is(err, ledger.ErrMissingAccountIBAN) {
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleCAMT060Apply implements POST /exports/camt060/apply (LG-510):
// applies a customer-sent ISO 20022 camt.060.001.03 Account Reporting
// Request to the account it names by IBAN (see
// ledger.ApplyCAMT060Request): the customer asks the ledger to send a
// report, and the ledger registers that ask — it does not answer it
// here. No report is generated and no money moves; the reply still
// goes through the existing ExportCAMT052/053/054, triggered by the
// operator. The body is the raw camt.060 XML; re-applying a request is
// idempotent under its GrpHdr MsgId, except that re-applying a
// cancelled request is refused (LG-517) — a cancelled request never
// revives, it re-registers only under a new MsgId. Error mapping: a
// malformed request is a 400; an IBAN no account registered is a 404;
// a MsgId reused for a different request is a 422; a cancelled
// request is a 409. The operator identity comes
// from the x-ledger-actor header, like the other operator actions.
func (s *server) handleCAMT060Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT060Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	req, err := ledger.ParseCAMT060(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	res, err := s.ledgerFor(r).ApplyCAMT060Request(req, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrUnknownCAMT060Account):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrCAMT060RequestCancelled):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrCAMT060MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/camt060/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying camt.060 request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// camt060FulfillRequest is the JSON body of POST
// /exports/camt060/fulfill: the GrpHdr MsgId of the registered
// request to answer.
type camt060FulfillRequest struct {
	MsgID string `json:"msg_id"`
}

// handleCAMT060Fulfill implements POST /exports/camt060/fulfill
// (LG-512): answers a registered customer camt.060 Account
// Reporting Request (see ledger.FulfillCAMT060Request): the
// operator's reply to the ask the ledger registered under POST
// /exports/camt060/apply. The answer is a camt.052 intraday report
// over the requested window (unbounded when the request named no
// window); the response is the fulfillment record — MsgId,
// RequestID, account, the report's SHA-256 digest, its length, and
// the fulfillment time — not the report text, which the ledger
// never stores. Re-fulfilling the same MsgId is idempotent: the
// stored credential comes back with `duplicate: true` and nothing
// is regenerated. Error mapping: a malformed body or a missing
// MsgId is a 400; a MsgId never applied is a 404; a cancelled
// request is a 409 (LG-515, ledger.ErrCAMT060RequestCancelled); a
// window that cannot produce a report yet is a 400. The operator identity comes
// from the x-ledger-actor header, like the other operator actions.
func (s *server) handleCAMT060Fulfill(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT060Fulfills.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req camt060FulfillRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	if strings.TrimSpace(req.MsgID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "msg_id is required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	res, err := s.ledgerFor(r).FulfillCAMT060Request(req.MsgID, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrUnknownCAMT060Request):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrCAMT060RequestCancelled):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrInvalidCAMT052Report):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/camt060/fulfill: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "fulfilling camt.060 request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleListCAMT060Requests implements GET /exports/camt060/requests
// (LG-513): lists every registered customer camt.060 Account
// Reporting Request (see ledger.ListCAMT060Requests) — the
// operator's queue view over the registry POST
// /exports/camt060/apply fills and POST /exports/camt060/fulfill
// answers, in ReceivedAt ascending order. The shape follows GET
// /compliance/sar: a {"requests": [...], "total": N} envelope,
// an empty array (never null) when nothing is registered, and
// total is the filtered count before ?limit=/?offset= (LG-524) —
// the size of the filtered queue, not the page — so the operator
// can page without re-asking the full list. A fulfilled entry carries
// its fulfillment credential — fulfilled_at, the report's SHA-256
// digest, and its length; an unfulfilled one leaves the digest and
// length absent and fulfilled_at at the zero time (omitempty does
// not drop a zero time.Time — the from_date/to_date shape on a
// windowless request). The
// report text itself is never exposed: the record stores the digest
// only. The route is a sub-resource because GET /exports/camt060 is
// already the outbound camt.060 export (LG-400) — the same path
// cannot serve both. (LG-516) `?status=pending|fulfilled|cancelled`
// narrows the list to one queue state — pending while neither
// fulfilled nor cancelled, fulfilled once the report digest is
// recorded, cancelled once withdrawn (see
// ledger.ListCAMT060RequestsByStatus); an unknown status value is
// a 400, and a missing or empty `?status=` keeps the full list.
// (LG-518) `?limit=N` caps the rows returned to the first N in
// receipt order — applied after the `?status=` filter when both
// are given, so `?status=pending&limit=1` is the first pending
// request, not the first request overall. A missing or empty
// `?limit=`, or `?limit=0`, means no cap (the
// handleListScheduleRuns convention); a non-integer or negative
// value is a 400 with the same "invalid limit" wording.
// (LG-519) `?account=<iban>` narrows the list to the requests
// against one customer's IBAN — the only account identifier the
// operator side knows (never the internal account ID, see
// ledger.ListCAMT060RequestsByAccount): the value is normalized
// the same way the registry stores it (spaces stripped,
// uppercased), so a lowercase or space-grouped IBAN still hits;
// it composes with `?status=` (a record must match both) and
// with `?limit=` (filter first, then truncate). An unknown IBAN
// answers 200 with an empty `requests` array, not 400 — a filter
// value is not an enum — and a missing or empty `?account=`
// keeps the full list.
// (LG-520) `?offset=N` skips the first N rows of the (already
// filtered) list in receipt order, so `?limit=10&offset=20` is
// the third page of ten — the follow-up LG-518 declined ("不加
// ?offset=（本项只封顶行数，翻页另案）"). Filter first, then skip,
// then truncate: `?status=pending&offset=1` is the second pending
// request, not the second request overall. A missing or empty
// `?offset=`, or `?offset=0`, means no skip; an offset at or past
// the (filtered) list answers 200 with an empty `requests` array,
// not 400. A non-integer or negative value is a 400 with the
// "invalid offset: must be a non-negative integer" wording, the
// `?limit=` convention mirrored. No cursor pagination.
// (LG-521) `?from=`/`?to=` (RFC 3339) narrow the list to the
// requests received inside the half-open window [from, to) —
// ReceivedAt, the registration receipt time, never the request's
// inner report window FromDate/ToDate (the period the customer
// asked to be reported on). A missing or empty bound means no
// bound on that side, so a lone `?from=` is "since then" and a
// lone `?to=` is "before then"; a non-RFC 3339 value is a 400
// with the handlePain001Export wording ("from must be RFC 3339" /
// "to must be RFC 3339"), and a from later than to is a 400
// ("from must not be after to") — an equal from and to is a valid
// empty window. The window composes with `?status=`/`?account=`
// (a record must match all of them) and with `?limit=`/`?offset=`
// (filter first, then skip, then truncate: the window never
// reorders or widens the list).
// (LG-525) `?has_window=true|false` narrows the list to the
// requests that did or did not ask for a reporting period — the
// record's HasWindow flag (LG-510's parse: RptgPrd/FrToDt given
// means true), not a re-derivation from from_date/to_date.
// `true` keeps only the windowed requests, `false` only the bare
// ones LG-523's report-window filter silently excludes. A
// missing or empty `?has_window=` keeps the full list; anything
// but the literal "true" or "false" is a 400 ("invalid
// has_window: must be true or false", the ?limit=/?offset=
// wording, case-sensitive like ?sort=). It composes with
// `?status=`/`?account=`/`?from=`/`?to=`/`?report_from=`/
// `?report_to=` (a record must match all of them) and with
// `?limit=`/`?offset=` (filter first, then skip, then truncate).
// With `?report_from=`/`?report_to=` it is mutually exclusive
// for `false`: the report-window filter only ever matches
// windowed requests, so `?has_window=false` plus any report
// window is the empty set — 200 with an empty array and total 0,
// stated plainly rather than silently widened to one side.
// (LG-527) `?request_id=<id>` narrows the list to the requests
// carrying one RptgReq/Id — the customer's own request identity,
// which an inbound document may set distinct from its GrpHdr
// MsgId (see ledger.ListCAMT060RequestsByRequestID). The value is
// TrimSpace'd, then compared exactly and case-sensitively — no
// prefix or substring matching. The registry is keyed by MsgId
// with no uniqueness constraint on RequestID, so one RequestID
// can return several rows; this is a list filter, not the
// MsgId single get (LG-514). An unknown RequestID answers 200
// with an empty `requests` array and total 0, not 400 — a filter
// value is not an enum — and a missing, empty, or
// whitespace-only `?request_id=` keeps the full list. It
// composes with every other filter (a record must match all of
// them) and with `?limit=`/`?offset=` (filter first, then skip,
// then truncate; total counts the filtered set, LG-524).
// Read-only: no version bump, no journal rows,
// no audit event, no body to read (a GET list handler takes no
// MaxBytesReader, the handleCAMT060Export/handleListSARs
// convention; the pin stays 81).
func (s *server) handleListCAMT060Requests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid limit: must be a non-negative integer"})
			return
		}
	}
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		var err error
		offset, err = strconv.Atoi(raw)
		if err != nil || offset < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid offset: must be a non-negative integer"})
			return
		}
	}
	// LG-522: the sort is a presentation order only — asc (and the
	// missing/empty default) keep receipt order, desc reverses it
	// after filtering and before pagination. Anything else is a
	// 400; the value is case-sensitive, never silently folded.
	sort := r.URL.Query().Get("sort")
	switch sort {
	case "", "asc", "desc":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid sort: must be asc or desc"})
		return
	}
	status := r.URL.Query().Get("status")
	account := r.URL.Query().Get("account")
	var from, to time.Time
	if raw := r.URL.Query().Get("from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from must be RFC 3339"})
			return
		}
		from = t
	}
	if raw := r.URL.Query().Get("to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must be RFC 3339"})
			return
		}
		to = t
	}
	if !from.IsZero() && !to.IsZero() && from.After(to) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from must not be after to"})
		return
	}
	// LG-523: the report window is the customer's requested
	// reporting period (FromDate/ToDate), a different time
	// dimension from the LG-521 receipt window above — same
	// RFC 3339 parsing and the same inverted-window 400, with
	// the parameter named in the message.
	var reportFrom, reportTo time.Time
	if raw := r.URL.Query().Get("report_from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "report_from must be RFC 3339"})
			return
		}
		reportFrom = t
	}
	if raw := r.URL.Query().Get("report_to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "report_to must be RFC 3339"})
			return
		}
		reportTo = t
	}
	if !reportFrom.IsZero() && !reportTo.IsZero() && reportFrom.After(reportTo) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "report_from must not be after report_to"})
		return
	}
	// LG-525: ?has_window= is a literal boolean only — "true"
	// or "false", case-sensitive like ?sort= — anything else
	// is a 400 with the ?limit=/?offset= wording. A missing or
	// empty value means no filter (hasWindowSet stays false).
	hasWindowSet := false
	hasWindow := false
	if raw := r.URL.Query().Get("has_window"); raw != "" {
		switch raw {
		case "true":
			hasWindowSet, hasWindow = true, true
		case "false":
			hasWindowSet, hasWindow = true, false
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid has_window: must be true or false"})
			return
		}
	}
	// LG-527: ?request_id= is TrimSpace'd like the parser stored
	// it; a missing, empty, or whitespace-only value means no
	// filter (requestID stays "").
	requestID := strings.TrimSpace(r.URL.Query().Get("request_id"))
	// Every filter composes before the single pagination pass
	// below: status and account narrow first (the LG-516/LG-519
	// branches), then the LG-521 received window narrows the
	// result, then the LG-523 report window narrows it by the
	// requested reporting period, then the LG-525 window-presence
	// flag narrows it to windowed or bare requests, then the
	// LG-527 customer RequestID narrows it to one RptgReq/Id, then
	// the LG-522 sort reverses the filtered list when desc is asked
	// for, then
	// pageCAMT060Requests skips and truncates once. The unfiltered branch takes the plain list here and
	// pages it below — the same order
	// ListCAMT060RequestsPaged uses, so the no-filter behaviour
	// is unchanged.
	var filtered []ledger.CAMT060ApplyResult
	switch {
	case status == "" && account == "":
		filtered = s.ledgerFor(r).ListCAMT060Requests()
	case account == "":
		var err error
		filtered, err = s.ledgerFor(r).ListCAMT060RequestsByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	case status == "":
		filtered = s.ledgerFor(r).ListCAMT060RequestsByAccount(account)
	default:
		// Both filters: a record must match both. The status
		// determination lives in the ledger
		// (camt060RequestStatus, via ListCAMT060RequestsByStatus)
		// and the IBAN normalization lives there too (via
		// ListCAMT060RequestsByAccount), so the handler
		// intersects the two filtered lists by MsgId — the
		// registry key — keeping the status list's receipt
		// order, instead of re-deriving either filter here.
		byStatus, err := s.ledgerFor(r).ListCAMT060RequestsByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		byAccount := s.ledgerFor(r).ListCAMT060RequestsByAccount(account)
		keep := make(map[string]struct{}, len(byAccount))
		for _, rec := range byAccount {
			keep[rec.MsgID] = struct{}{}
		}
		filtered = make([]ledger.CAMT060ApplyResult, 0, len(byStatus))
		for _, rec := range byStatus {
			if _, ok := keep[rec.MsgID]; ok {
				filtered = append(filtered, rec)
			}
		}
	}
	if !from.IsZero() || !to.IsZero() {
		// The window filter lives in the ledger (via
		// ListCAMT060RequestsByReceivedWindow), so the handler
		// intersects the two filtered lists by MsgId — the
		// registry key — the same way the status/account pair
		// above does, keeping the filtered list's receipt order.
		byWindow := s.ledgerFor(r).ListCAMT060RequestsByReceivedWindow(from, to)
		keep := make(map[string]struct{}, len(byWindow))
		for _, rec := range byWindow {
			keep[rec.MsgID] = struct{}{}
		}
		narrowed := make([]ledger.CAMT060ApplyResult, 0, len(filtered))
		for _, rec := range filtered {
			if _, ok := keep[rec.MsgID]; ok {
				narrowed = append(narrowed, rec)
			}
		}
		filtered = narrowed
	}
	if !reportFrom.IsZero() || !reportTo.IsZero() {
		// LG-523: the report-window filter lives in the ledger
		// (via ListCAMT060RequestsByReportWindow), so the
		// handler intersects the two filtered lists by MsgId —
		// the registry key — the same way the received-window
		// block above does, keeping the filtered list's receipt
		// order. A windowless request never appears in the
		// ledger result, so it drops out here.
		byReportWindow := s.ledgerFor(r).ListCAMT060RequestsByReportWindow(reportFrom, reportTo)
		keep := make(map[string]struct{}, len(byReportWindow))
		for _, rec := range byReportWindow {
			keep[rec.MsgID] = struct{}{}
		}
		narrowed := make([]ledger.CAMT060ApplyResult, 0, len(filtered))
		for _, rec := range filtered {
			if _, ok := keep[rec.MsgID]; ok {
				narrowed = append(narrowed, rec)
			}
		}
		filtered = narrowed
	}
	if hasWindowSet {
		// LG-525: the window-presence filter lives in the
		// ledger (via ListCAMT060RequestsByHasWindow), so the
		// handler intersects the two filtered lists by MsgId —
		// the registry key — the same way the report-window
		// block above does, keeping the filtered list's receipt
		// order. With has_window=false plus any report window
		// the intersection is empty by construction: the
		// report-window side never contains a windowless
		// request.
		byHasWindow := s.ledgerFor(r).ListCAMT060RequestsByHasWindow(hasWindow)
		keep := make(map[string]struct{}, len(byHasWindow))
		for _, rec := range byHasWindow {
			keep[rec.MsgID] = struct{}{}
		}
		narrowed := make([]ledger.CAMT060ApplyResult, 0, len(filtered))
		for _, rec := range filtered {
			if _, ok := keep[rec.MsgID]; ok {
				narrowed = append(narrowed, rec)
			}
		}
		filtered = narrowed
	}
	if requestID != "" {
		// LG-527: the RequestID filter lives in the ledger (via
		// ListCAMT060RequestsByRequestID), so the handler
		// intersects the two filtered lists by MsgId — the
		// registry key — the same way the has_window block above
		// does, keeping the filtered list's receipt order. One
		// RequestID can keep several rows: the registry puts no
		// uniqueness constraint on it.
		byRequestID := s.ledgerFor(r).ListCAMT060RequestsByRequestID(requestID)
		keep := make(map[string]struct{}, len(byRequestID))
		for _, rec := range byRequestID {
			keep[rec.MsgID] = struct{}{}
		}
		narrowed := make([]ledger.CAMT060ApplyResult, 0, len(filtered))
		for _, rec := range filtered {
			if _, ok := keep[rec.MsgID]; ok {
				narrowed = append(narrowed, rec)
			}
		}
		filtered = narrowed
	}
	if sort == "desc" {
		// LG-522: reverse the already-filtered list in place —
		// every branch above hands back its own fresh slice
		// (ListCAMT060Requests builds one; the intersections
		// build new ones), never the registry — so pagination
		// then takes the newest N. asc keeps receipt order.
		for i, j := 0, len(filtered)-1; i < j; i, j = i+1, j-1 {
			filtered[i], filtered[j] = filtered[j], filtered[i]
		}
	}
	requests := pageCAMT060Requests(filtered, limit, offset)
	if requests == nil {
		requests = []ledger.CAMT060ApplyResult{}
	}
	// LG-524: total is the filtered count — the length of the
	// already-filtered, already-sorted list, taken before the
	// pagination pass above — so ?limit=/?offset= never shrink
	// it, and an empty registry (or a filter matching nothing)
	// reports total 0 with requests still [].
	writeJSON(w, http.StatusOK, map[string]any{"requests": requests, "total": len(filtered)})
}

// pageCAMT060Requests applies the LG-520 offset then the LG-518
// limit to an already-filtered camt.060 request list (LG-520):
// skip offset rows first, then truncate to limit — the same
// order ledger.ListCAMT060RequestsPaged uses on the unfiltered
// list, so every branch of handleListCAMT060Requests pages
// exactly once. An offset <= 0 means no skip; an offset at or
// past the list returns an empty (non-nil) slice; a limit <= 0
// means no cap. The input is a fresh copy, so slicing it cannot
// touch the registry.
func pageCAMT060Requests(requests []ledger.CAMT060ApplyResult, limit, offset int) []ledger.CAMT060ApplyResult {
	if offset > 0 {
		if offset >= len(requests) {
			return []ledger.CAMT060ApplyResult{}
		}
		requests = requests[offset:]
	}
	if limit > 0 && len(requests) > limit {
		requests = requests[:limit]
	}
	return requests
}

// handleGetCAMT060Request implements GET /exports/camt060/requests/{msg_id}
// (LG-514): returns the single registered customer camt.060 Account
// Reporting Request (see ledger.GetCAMT060Request) — the operator's
// direct view of one queue entry, after spotting its MsgId in the
// list (LG-513). The shape is the bare CAMT060ApplyResult (no
// envelope): a fulfilled entry carries its fulfillment credential —
// fulfilled_at, the report's SHA-256 digest, and its length — an
// unfulfilled one leaves the digest and length absent and
// fulfilled_at at the zero time (omitempty does not drop a zero
// time.Time, the list's convention). The report text itself is never
// exposed: the record stores the digest only. Error mapping: a blank
// MsgId is a 400 (the {id} handler convention); a MsgId never applied
// is a 404 (the fulfill mapping, ledger.ErrUnknownCAMT060Request).
// Read-only: no version bump, no journal rows, no audit event, no
// metrics counter, no body to read (a GET handler takes no
// MaxBytesReader — the MaxBytesReader pin stays 81, the LG-513 list
// convention).
func (s *server) handleGetCAMT060Request(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	msgID := strings.TrimSpace(r.PathValue("msg_id"))
	if msgID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "msg_id is required"})
		return
	}
	rec, ok := s.ledgerFor(r).GetCAMT060Request(msgID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Errorf("%w: MsgId %q", ledger.ErrUnknownCAMT060Request, msgID).Error()})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// handleCAMT060CancelRequest implements DELETE
// /exports/camt060/requests/{msg_id} (LG-515): withdraws a
// registered customer camt.060 Account Reporting Request (see
// ledger.CancelCAMT060Request) — the operator's answer to a
// request that is no longer wanted. The shape is the bare
// CAMT060ApplyResult (no envelope), the LG-514 single-get shape:
// the cancelled record, stamped with cancelled_at, still carrying
// the window and account it was registered with. The record is
// retained, not deleted, so the single GET and the list keep
// showing it with its cancellation. The report text itself is
// never exposed: the record stores the digest only. Error mapping:
// a blank MsgId is a 400 (the {id} handler convention); a MsgId
// never applied is a 404 (the fulfill mapping,
// ledger.ErrUnknownCAMT060Request); a request already fulfilled
// is a 409 (ledger.ErrCAMT060RequestFulfilled). No body to read (a
// DELETE takes no MaxBytesReader — the MaxBytesReader pin stays
// 81, the LG-513 list convention); no metrics counter.
func (s *server) handleCAMT060CancelRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	msgID := strings.TrimSpace(r.PathValue("msg_id"))
	if msgID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "msg_id is required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	res, err := s.ledgerFor(r).CancelCAMT060Request(msgID, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrUnknownCAMT060Request):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrCAMT060RequestFulfilled):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: DELETE /exports/camt060/requests/{msg_id}: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cancelling camt.060 request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleSnapshotExport implements GET /exports/snapshot (LG-383): a
// JSONL disaster-recovery snapshot export (see
// ledger.ExportSnapshot, whose inverse is ledger.ImportSnapshot). The
// endpoint takes no query parameters and streams the snapshot directly
// to the ResponseWriter — it is never buffered first, because a
// snapshot can be full-ledger size and the export holds the read lock
// throughout, so buffering would widen the lock window. The export is
// read-only: no version bump, no journal entry, no audit event. Error
// mapping: there is no 400/404 — the endpoint takes no parameters and
// performs no ledger lookup; a mid-export I/O error can only be
// logged, because the status code cannot change once the first byte is
// on the wire. Repeat exports are not byte-identical: the meta row
// carries ExportedAt (time.Now), so two exports differ only in that
// row while Version and MerkleRoot are identical.
func (s *server) handleSnapshotExport(w http.ResponseWriter, r *http.Request) {
	s.metrics.SnapshotExports.Add(1)
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if err := s.ledgerFor(r).ExportSnapshot(w); err != nil {
		// The header and (part of) the body are already on the wire;
		// the only honest channel left is the log.
		log.Printf("ledger-api-go: GET /exports/snapshot: %v", err)
	}
}

// handleMT940Export implements GET /exports/mt940 (LG-379): a SWIFT
// FIN MT940 customer statement message for one account (see
// ledger.ExportMT940). Query parameters name the account and the
// statement window: account and currency are required, since/until are
// optional RFC 3339 bounds (half-open [Since, Until)),
// statement_id/sequence_id default to "1". The export is read-only:
// no version bump, nothing booked, no audit event. Error mapping: a
// missing account/currency, an invalid currency, an invalid since/until,
// or an inverted window is a 400; an unknown account is not a 404 —
// it exports a valid empty statement (zero balance, zero :61: lines).
func (s *server) handleMT940Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT940Exports.Add(1)
	q := r.URL.Query()
	account := q.Get("account")
	currency := q.Get("currency")
	if account == "" || currency == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account and currency are required"})
		return
	}
	var since, until time.Time
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since: " + err.Error()})
			return
		}
		since = t
	}
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid until: " + err.Error()})
			return
		}
		until = t
	}
	doc, err := s.ledgerFor(r).ExportMT940(ledger.MT940ExportOptions{
		Account:     ledger.AccountID(account),
		Currency:    currency,
		StatementID: q.Get("statement_id"),
		SequenceID:  q.Get("sequence_id"),
		Since:       since,
		Until:       until,
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrEmptyAccountID) ||
			errors.Is(err, ledger.ErrInvalidMT940Export) ||
			errors.Is(err, ledger.ErrInvalidCurrency) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleMT950Export implements GET /exports/mt950 (LG-385): a SWIFT
// FIN MT950 interbank statement message for one account (see
// ledger.ExportMT950). MT950 is MT940's interbank counterpart — the
// same accounting fact, addressed to a correspondent bank instead of
// the customer: no :21: related reference, and the balances carry
// both :64: and :65:. Query parameters name the account and the
// statement window: account and currency are required, since/until are
// optional RFC 3339 bounds (half-open [Since, Until)),
// statement_id/sequence_id default to "1". The export is read-only:
// no version bump, nothing booked, no audit event. Error mapping: a
// missing account/currency, an invalid currency, an invalid since/until,
// or an inverted window is a 400; an unknown account is not a 404 —
// it exports a valid empty statement (zero balance, zero :61: lines).
func (s *server) handleMT950Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT950Exports.Add(1)
	q := r.URL.Query()
	account := q.Get("account")
	currency := q.Get("currency")
	if account == "" || currency == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account and currency are required"})
		return
	}
	var since, until time.Time
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since: " + err.Error()})
			return
		}
		since = t
	}
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid until: " + err.Error()})
			return
		}
		until = t
	}
	doc, err := s.ledgerFor(r).ExportMT950(ledger.MT950ExportOptions{
		Account:     ledger.AccountID(account),
		Currency:    currency,
		StatementID: q.Get("statement_id"),
		SequenceID:  q.Get("sequence_id"),
		Since:       since,
		Until:       until,
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrEmptyAccountID) ||
			errors.Is(err, ledger.ErrInvalidMT950Export) ||
			errors.Is(err, ledger.ErrInvalidCurrency) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleMT942Export implements GET /exports/mt942 (LG-386): a SWIFT
// FIN MT942 interim transaction report message for one account (see
// ledger.ExportMT942). MT942 is MT940's intraday counterpart — the
// same accounting fact as the end-of-day statement, reported
// intraday: no balance tags (:60F:/:62F:/:64: are absent), the :61:
// lines carry the window's transactions, and the :90D:/:90C:
// trailers foot them. Query parameters name the account and the
// report window: account and currency are required, since/until are
// optional RFC 3339 bounds (half-open [Since, Until)),
// statement_id/sequence_id default to "1". The export is read-only:
// no version bump, nothing booked, no audit event. Error mapping: a
// missing account/currency, an invalid currency, an invalid since/until,
// or an inverted window is a 400; an unknown account is not a 404 —
// it exports a valid empty report (zero :61: lines, zero :90D:/:90C:
// trailers).
func (s *server) handleMT942Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT942Exports.Add(1)
	q := r.URL.Query()
	account := q.Get("account")
	currency := q.Get("currency")
	if account == "" || currency == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account and currency are required"})
		return
	}
	var since, until time.Time
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since: " + err.Error()})
			return
		}
		since = t
	}
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid until: " + err.Error()})
			return
		}
		until = t
	}
	doc, err := s.ledgerFor(r).ExportMT942(ledger.MT942ExportOptions{
		Account:     ledger.AccountID(account),
		Currency:    currency,
		StatementID: q.Get("statement_id"),
		SequenceID:  q.Get("sequence_id"),
		Since:       since,
		Until:       until,
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrEmptyAccountID) ||
			errors.Is(err, ledger.ErrInvalidMT942Export) ||
			errors.Is(err, ledger.ErrInvalidCurrency) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleMT941Export implements GET /exports/mt941 (LG-387): a SWIFT
// FIN MT941 balance report message for one account (see
// ledger.ExportMT941). MT941 is the balance-report leg of the SWIFT
// FIN intraday trio: balances and summaries, no :61: detail lines —
// the window's rows fold into the :90D:/:90C: trailers, the
// pre-window rows into :60F: (omitted when there are none), and
// :62F:/:64:/:65: carry the book balance. Query parameters name the
// account and the report window: account and currency are required,
// since/until are optional RFC 3339 bounds (half-open [Since,
// Until)), statement_id/sequence_id default to "1". The export is
// read-only: no version bump, nothing booked, no audit event. Error
// mapping: a missing account/currency, an invalid currency, an
// invalid since/until, or an inverted window is a 400; an unknown
// account is not a 404 — it exports a valid empty report (zero
// balances, zero :90D:/:90C: trailers).
func (s *server) handleMT941Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT941Exports.Add(1)
	q := r.URL.Query()
	account := q.Get("account")
	currency := q.Get("currency")
	if account == "" || currency == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account and currency are required"})
		return
	}
	var since, until time.Time
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since: " + err.Error()})
			return
		}
		since = t
	}
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid until: " + err.Error()})
			return
		}
		until = t
	}
	doc, err := s.ledgerFor(r).ExportMT941(ledger.MT941ExportOptions{
		Account:     ledger.AccountID(account),
		Currency:    currency,
		StatementID: q.Get("statement_id"),
		SequenceID:  q.Get("sequence_id"),
		Since:       since,
		Until:       until,
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrEmptyAccountID) ||
			errors.Is(err, ledger.ErrInvalidMT941Export) ||
			errors.Is(err, ledger.ErrInvalidCurrency) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleMT300Export implements GET /exports/mt300 (LG-388): a SWIFT
// FIN MT300 FX forward confirmation message for one booked or
// settled forward contract (see ledger.ExportMT300). Query
// parameter: forward_id (required). The export is read-only: no
// version bump, nothing booked, no audit event — a booked contract
// past its settlement grace period lapses first (the ledger's
// lazy-expiry check) and reports expired. Error mapping: a missing
// forward_id is a 400; an unknown forward is a 404; a cancelled or
// lapsed contract is a 422; a contract that cannot be rendered as
// a valid MT300 (:20:/:22C: format, LT form) is a 400.
func (s *server) handleMT300Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT300Exports.Add(1)
	forwardID := r.URL.Query().Get("forward_id")
	if forwardID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "forward_id is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportMT300(forwardID)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrForwardNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrForwardNotBooked),
			errors.Is(err, ledger.ErrForwardExpired):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrInvalidMT300Export):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleMT300Apply implements POST /exports/mt300/apply (LG-440):
// applies a counterparty's SWIFT FIN MT300 FX forward confirmation
// to the ledger — the inbound half of the MT300 lifecycle, the
// mirror of the outbound export (GET /exports/mt300, LG-388). The
// body is the raw MT300 FIN text; its :22C: common reference
// resolves the booked forward, and every economic term (:36: rate,
// :32B: bought amount, :33B: sold amount, :30V: value date) must
// agree exactly with the booked contract, or the whole
// confirmation is refused. A match records the confirmation (the
// mt300Applied :20: registry and the mt300Confirmed forward
// marker) plus one mt300_confirmation_matched event; it settles
// nothing, books no forward, and moves no lifecycle state. A
// re-sent :20: with the same terms is an idempotent no-op
// returning the current forward; a :20: reused for different terms
// is a conflict. Error mapping: a malformed FIN document is a 400;
// an unknown forward, a terms mismatch, a cancelled or lapsed
// contract, or a :20: reused for different terms is a 422. The
// operator identity comes from the x-ledger-actor header, like the
// other operator actions.
func (s *server) handleMT300Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT300Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT300(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT300(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrForwardNotFound),
			errors.Is(err, ledger.ErrForwardNotBooked),
			errors.Is(err, ledger.ErrForwardExpired),
			errors.Is(err, ledger.ErrMT300TermsMismatch),
			errors.Is(err, ledger.ErrMT300MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt300/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT300 confirmation failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMT304Export implements GET /exports/mt304 (LG-390): a SWIFT
// FIN MT304 third-party FX deal instruction for one booked or settled
// forward contract (see ledger.ExportMT304). Query parameters:
// forward_id (required), custodian_bic (required, the receiving
// custodian bank's BIC), scope (optional, ADVI or INST, default
// ADVI). The export is read-only: no version bump, nothing booked,
// no audit event — a booked contract past its settlement grace
// period lapses first (the ledger's lazy-expiry check) and reports
// expired. Error mapping: a missing forward_id or custodian_bic is
// a 400; an unknown forward is a 404; a cancelled or lapsed
// contract is a 422; an illegal scope, an invalid custodian BIC, or
// a contract that cannot be rendered as a valid MT304 (:20: format,
// LT form) is a 400.
func (s *server) handleMT304Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT304Exports.Add(1)
	q := r.URL.Query()
	forwardID := q.Get("forward_id")
	if forwardID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "forward_id is required"})
		return
	}
	custodianBIC := q.Get("custodian_bic")
	if custodianBIC == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "custodian_bic is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportMT304(ledger.MT304ExportOptions{
		ForwardID:    forwardID,
		CustodianBIC: custodianBIC,
		Scope:        q.Get("scope"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrForwardNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrForwardNotBooked),
			errors.Is(err, ledger.ErrForwardExpired):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrInvalidMT304Export):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleMT304Apply implements POST /exports/mt304/apply (LG-443):
// applies a fund manager's SWIFT FIN MT304 third-party FX deal
// instruction to the ledger — the inbound half of the MT304
// lifecycle, the mirror of the outbound export (GET /exports/mt304,
// LG-390). The body is the raw MT304 FIN text; its :94A: scope
// splits the handling: ADVI only records the advice (the
// mt304Applied registry entry plus one mt304_advice_recorded
// event), while INST books the instructed deal as a forward
// contract through BookForward — the :20: is the forward ID and
// the idempotency key — and emits one mt304_deal_booked event.
// Either way the parties must name known ledger accounts, the
// fund (:83a:) and manager (:82a:) must be the same From account,
// the :32B: bought amount must equal the floored conversion at
// the :36: rate, and a :20: reused for different terms is refused.
// A past :30V: refuses INST (a forward settles in the future)
// while ADVI is still recorded; settlement still runs only
// through SettleForward. A re-sent :20: with the same terms is an
// idempotent no-op returning the stored outcome. Error mapping: a
// malformed FIN document is a 400; an illegal :94A: scope, an
// unknown party, a terms mismatch, a past :30V: on INST, or a
// :20: reused for different terms is a 422. The operator identity
// comes from the x-ledger-actor header, like the other operator
// actions.
func (s *server) handleMT304Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT304Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT304(string(body))
	if err != nil {
		if errors.Is(err, ledger.ErrMT304Scope) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT304(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT304UnknownAccount),
			errors.Is(err, ledger.ErrMT304TermsMismatch),
			errors.Is(err, ledger.ErrForwardInvalid),
			errors.Is(err, ledger.ErrForwardNotFound),
			errors.Is(err, ledger.ErrForwardNotBooked),
			errors.Is(err, ledger.ErrForwardExpired),
			errors.Is(err, ledger.ErrTransferIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt304/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT304 instruction failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMT210Export implements GET /exports/mt210 (LG-393, LG-479): a SWIFT
// FIN MT210 notice to receive for the next run of one active
// transfer schedule (see ledger.ExportMT210Registered). Query parameters:
// schedule_id (required), servicing_bic (required, the BIC of the
// bank holding the account to be credited — the ledger holds no
// bank-identity registry, so the caller names the servicing bank on
// every export). The export is registered under its :20: (the schedule
// ID, LG-479): a re-sent export with the same terms returns the stored
// message, a :20: reused for different terms is refused, and a new run
// supersedes the stored notice with the next issue. Rendering is
// read-only: no version bump, nothing booked — only the mt210_exported
// audit event lands. Error mapping: a missing schedule_id or
// servicing_bic is a 400; an unknown schedule is a 404; a paused,
// cancelled, completed, or exhausted schedule, or a :20: reused for
// different terms, is a 422; an invalid servicing BIC, an FX schedule,
// or a schedule that cannot be rendered as a valid MT210 (:20:/:21:
// format, LT form) is a 400. The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handleMT210Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT210Exports.Add(1)
	q := r.URL.Query()
	scheduleID := q.Get("schedule_id")
	if scheduleID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "schedule_id is required"})
		return
	}
	servicingBIC := q.Get("servicing_bic")
	if servicingBIC == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "servicing_bic is required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	res, err := l.ExportMT210Registered(ledger.MT210ExportOptions{
		ScheduleID:   scheduleID,
		ServicingBIC: servicingBIC,
	}, actor)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrScheduleNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMT210ScheduleNotActive),
			errors.Is(err, ledger.ErrMT210ExportMsgIDConflict):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrInvalidMT210Export):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(res.Message))
}

// handleMT210Apply implements POST /exports/mt210/apply (LG-448):
// applies a counterparty's SWIFT FIN MT210 notice to receive to
// the ledger — the inbound half of the MT210 lifecycle, the mirror
// of the outbound export (GET /exports/mt210, LG-393), and the FIN
// equivalent of the camt.057 inbound half (POST
// /exports/camt057/apply, LG-420). The body is the raw MT210 FIN
// text; its :20: reference is the MsgId (the replay key), its :21:
// the NotificationID, its :25: the account to be credited (a
// registered IBAN, else the account ID — never a fabricated BIC),
// its :30: the expected value date (6!n), its :32B: the principal,
// and its :50a:/:52a: exactly one ordering party, carried verbatim
// as the debtor. The notice registers as an ExpectedReceipt in the
// same registry camt.057 writes: only the forecast registers — no
// journal rows, no version bump, no money moved — and the receipt
// counts as the fifth intraday-liquidity source on its expected
// value date. A re-sent :20: with the same notification is an
// idempotent no-op; a :20: reused for a different notification is
// a conflict. Error mapping: a malformed FIN document is a 400; an
// unknown :25: account is a 404 (this endpoint names an account to
// be credited, like camt.057's unknown Acct — unlike the MT320
// apply endpoint, which maps an unknown deposit to 422); a :20:
// reused for a different notification is a 422. Fail-closed
// refusals — parse and apply alike — park in the repair queue when
// the document names a notification, and the error body carries the
// repair record ID. The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handleMT210Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT210Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT210(string(body))
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := l.ParkMT210Unparsed(string(body), actor); parkErr != nil {
			log.Printf("ledger-api-go: POST /exports/mt210/apply: repair parking failed: %v", parkErr)
		} else if repairID != "" {
			errBody["repair_id"] = repairID
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	res, err := l.ApplyMT210(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrMT210UnknownAccount):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrMT210MsgIDConflict),
			errors.Is(err, ledger.ErrInvalidMT210):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt210/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT210 notice failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMT292Export implements GET /exports/mt292 (LG-435, LG-471): a SWIFT
// FIN MT292 cancellation of notification to receive for the next run
// of one transfer schedule whose notification premise is dead (see
// ledger.ExportMT292Registered) — the FIN twin of the camt.058 cancellation
// advice, and the withdrawal of the MT210 notice above. Query
// parameters: schedule_id (required), servicing_bic (required, the
// BIC of the bank holding the account to be credited — the receiving
// line of the original MT210), original_date (required, YYYY-MM-DD:
// the original MT210's issue date — the ledger records no MT210
// issue date, so the caller supplies it; it is never defaulted from
// NextRunAt), reason (optional, the :79: narrative, verbatim). The
// export is registered under its :20: (LG-471): a re-sent :20: with
// the same terms returns the stored message, and a :20: reused for
// different terms is refused. Rendering is read-only: no journal
// entry, no version bump — only the mt292_exported audit event
// lands — and the schedule keeps its status — the export is the
// cancellation request, not the cancellation itself. Error mapping:
// a missing schedule_id, servicing_bic, or original_date, or an
// unparseable original_date, is a 400; an unknown schedule is a 404;
// a still-active schedule with a live next run, or a :20: reused
// for different terms, is a 422; an invalid servicing BIC, a missing
// original date, or a schedule that cannot be rendered as a valid
// MT292 (:21: format, LT form, :79: shape) is a 400. The operator
// identity comes from the x-ledger-actor header, like the other
// operator actions.
func (s *server) handleMT292Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT292Exports.Add(1)
	q := r.URL.Query()
	scheduleID := q.Get("schedule_id")
	if scheduleID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "schedule_id is required"})
		return
	}
	servicingBIC := q.Get("servicing_bic")
	if servicingBIC == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "servicing_bic is required"})
		return
	}
	originalDateRaw := q.Get("original_date")
	if originalDateRaw == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "original_date is required"})
		return
	}
	originalDate, err := time.Parse("2006-01-02", originalDateRaw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid original_date: want YYYY-MM-DD"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	res, err := l.ExportMT292Registered(ledger.MT292ExportOptions{
		ScheduleID:   scheduleID,
		ServicingBIC: servicingBIC,
		OriginalDate: originalDate,
		Reason:       q.Get("reason"),
	}, actor)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrScheduleNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMT292ScheduleStillActive),
			errors.Is(err, ledger.ErrMT292ExportMsgIDConflict):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrInvalidMT292Export):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(res.Message))
}

// mt292ApplyRequest is the POST /exports/mt292/apply body: the
// raw MT292 FIN text of the counterparty's cancellation request.
type mt292ApplyRequest struct {
	MT292 string `json:"mt292"`
}

// handleMT292Apply implements POST /exports/mt292/apply (LG-452):
// applies a counterparty's SWIFT FIN MT292 cancellation of
// notification to receive to the ledger — the inbound half of
// the MT292 lifecycle, the mirror of the outbound export (GET
// /exports/mt292, LG-435), and the FIN twin of the camt.058
// inbound half (POST /exports/camt058/apply, LG-421). The body
// is a JSON object {"mt292": "<FIN text>"}; its :20: reference
// is the request's own reference (the replay key), its :21: the
// original MT210's :20:, its :11S: must read 210 plus the
// original issue date, and its :79: is carried verbatim as the
// cancellation reason. The named MT210 notification's stored
// receipt is marked cancelled: only the forecast changes — no
// journal rows, no version bump, no money moved — and the
// cancelled notification stops counting as the fifth
// intraday-liquidity source on its expected value date. A
// re-sent :20: with the same original is an idempotent no-op; a
// :20: reused for a different original is a conflict. Error
// mapping: a malformed JSON body or a malformed FIN document is
// a 400; an unknown :21: original, a :20: reused for a
// different original, or an :11S: type other than 210 is a 422.
// Fail-closed refusals — parse and apply alike — park in the
// repair queue when the document names a notification, and the
// error body carries the repair record ID. The operator identity
// comes from the x-ledger-actor header, like the other operator
// actions.
func (s *server) handleMT292Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT292Applies.Add(1)
	var req mt292ApplyRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.MT292) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt292 document is required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	cxl, err := ledger.ParseMT292(req.MT292)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := l.ParkMT292Unparsed(req.MT292, actor); parkErr != nil {
			log.Printf("ledger-api-go: POST /exports/mt292/apply: repair parking failed: %v", parkErr)
		} else if repairID != "" {
			errBody["repair_id"] = repairID
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	res, err := l.ApplyMT292(cxl, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrMT292UnknownNotification),
			errors.Is(err, ledger.ErrMT292MsgIDConflict),
			errors.Is(err, ledger.ErrMT292UnsupportedOriginal),
			errors.Is(err, ledger.ErrInvalidMT292):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt292/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT292 cancellation request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMT296Apply implements POST /exports/mt296/apply (LG-465):
// registers a correspondent bank's SWIFT FIN MT296 answer to an
// MT292 cancellation request — the inbound half of the MT292
// lifecycle's answer leg, closing the half LG-435 opened. The
// body is the raw MT296 FIN text; its :20: is the answer's own
// reference (the registration key), its :21: names the answered
// MT292's :20: (which must have the `MT292-` + 10 lowercase hex
// shape), its :76: carries the bank's answer lines verbatim, and
// its :77A: / :79: carry the narrative verbatim. Registering an
// answer moves nothing: no journal entry, no schedule status
// change, no version bump — the answer is evidence, and the
// operator matches it to the request from the :21: and the audit
// event; there is no :21:→schedule reverse lookup. A re-sent :20:
// with the same terms is an idempotent no-op returning the stored
// answer; a :20: reused for different terms is a conflict. Error
// mapping: a malformed FIN document is a 400; an unknown :21:
// (parked fail-closed in the repair queue, never dropped without
// a record) or a :20: reused for different terms is a 422. A
// parse failure is a plain 400 — no unparsed-document parking
// variant (the MT292 handler's ParkMT292Unparsed is not
// repeated here). The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handleMT296Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT296Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	m, err := ledger.ParseMT296(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT296(m, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrMT296UnknownReference),
			errors.Is(err, ledger.ErrMT296MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrMT296Framing),
			errors.Is(err, ledger.ErrMT296Field),
			errors.Is(err, ledger.ErrMT296Reference),
			errors.Is(err, ledger.ErrMT296LT),
			errors.Is(err, ledger.ErrMT296Answers),
			errors.Is(err, ledger.ErrMT296Narrative),
			errors.Is(err, ledger.ErrMT296Description):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt296/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT296 answer failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// mt296ExportRequest is the JSON body of POST /exports/mt296: the
// envelope of one MT296 answer export — sender/receiver LT
// addresses, the export's own :20: transaction reference, the
// :21: related reference naming the registered inbound MT292
// cancellation request or inbound MT295 query being answered,
// and the operator's answer. The :76: answers are in the body
// here — unlike the MT196 export, where they are rendered from
// the registered snapshot — because the answer is the operator's
// statement, organised per answered object, never a ledger fact.
// The optional :77A: narrative and :79: description ride
// verbatim; :11S: / :11R: are not in the body (strict decode
// refuses them, along the inbound rule).
type mt296ExportRequest struct {
	SenderLT             string   `json:"sender_lt"`
	ReceiverLT           string   `json:"receiver_lt"`
	TransactionReference string   `json:"transaction_reference"`
	RelatedReference     string   `json:"related_reference"`
	Answers              []string `json:"answers"`
	Narrative            []string `json:"narrative,omitempty"`
	Description          []string `json:"description,omitempty"`
}

// handleMT296Export implements POST /exports/mt296 (LG-467): a SWIFT
// FIN MT296 answer to a registered inbound MT292 cancellation
// request or inbound MT295 query (see
// ledger.ExportMT296ForAnswered). The JSON body names the sender/
// receiver LT addresses, the export's own :20: reference, the :21:
// related reference naming the answered request, the operator's
// :76: answer lines (mandatory — an answer with no answer lines
// is malformed), and the optional :77A: narrative and :79:
// description; the body is strictly decoded (unknown fields fail
// fast). The answers are rendered verbatim from the operator's
// lines: the published answer codes (/CNCL/, /RJCR/, /PDCR/) are
// text lines inside :76:, and the ledger invents no accept/reject
// code table and runs no status machine off them. Rendering is
// read-only: no journal entry, no ExpectedReceipt cancellation
// flip, no schedule status change, no version bump — only the
// mt296_answer_exported audit event lands. Error mapping: a
// malformed body or any invalid field is a 400, with the ledger
// sentinel errors passed through as-is; an unknown :21: (parked
// fail-closed in the repair queue, including one shaped like our
// own outbound MT292's :20:, which the ledger holds no state
// for) or a :20: reused for different terms is a 422. The
// operator identity comes from the x-ledger-actor header, like
// the other operator actions.
func (s *server) handleMT296Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT296Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt296ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	res, err := l.ExportMT296ForAnswered(req.RelatedReference, ledger.MT296ExportOptions{
		SenderLT:    req.SenderLT,
		ReceiverLT:  req.ReceiverLT,
		Reference:   req.TransactionReference,
		Answers:     req.Answers,
		Narrative:   req.Narrative,
		Description: req.Description,
	}, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT296AnsweredNotFound),
			errors.Is(err, ledger.ErrMT296MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrMT296Framing),
			errors.Is(err, ledger.ErrMT296Field),
			errors.Is(err, ledger.ErrMT296Reference),
			errors.Is(err, ledger.ErrMT296LT),
			errors.Is(err, ledger.ErrMT296Answers),
			errors.Is(err, ledger.ErrMT296Narrative),
			errors.Is(err, ledger.ErrMT296Description):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt296: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "exporting MT296 answer failed"})
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(res.Message))
}

// handleMT295Apply implements POST /exports/mt295/apply (LG-466):
// registers a correspondent bank's SWIFT FIN MT295 query about an
// earlier Category 2 message — the inbound half of the Category 2
// query leg, closing the half LG-465's MT296 answer registration
// left open. The body is the raw MT295 FIN text; its :20: is the
// query's own reference (the registration key), its :21: names the
// queried message's :20: (an MT210 notification, an inbound MT292
// cancellation request, an inbound MT202 transfer, an outbound
// MT292 cancellation request registered in mt292Exports, or an
// outbound MT202 transfer registered in mt202Exports — the two
// outbound tiers since LG-474, all five looked up in the ledger's
// own registries, inbound tiers first), its :75: carries the
// coded question verbatim, and its :77A: / :79: carry the narrative
// verbatim. Registering a query moves nothing: no journal entry, no
// schedule status change, no ExpectedReceipt cancellation, no
// version bump — the query is evidence, and no answer snapshot is
// built (the answer is organised per queried object by the later
// MT296 export). A re-sent :20: with the same terms is an
// idempotent no-op returning the stored query; a :20: reused for
// different terms is a conflict. Error mapping: a malformed FIN
// document is a 400; an unknown :21: (parked fail-closed in the
// repair queue, never dropped without a record) or a :20: reused
// for different terms is a 422. A parse failure is a plain 400 —
// no unparsed-document parking variant (the MT292 handler's
// ParkMT292Unparsed is not repeated here). The operator identity
// comes from the x-ledger-actor header, like the other operator
// actions.
func (s *server) handleMT295Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT295Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	m, err := ledger.ParseMT295(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT295(m, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrMT295UnknownReference),
			errors.Is(err, ledger.ErrMT295MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrMT295Framing),
			errors.Is(err, ledger.ErrMT295Field),
			errors.Is(err, ledger.ErrMT295Reference),
			errors.Is(err, ledger.ErrMT295LT),
			errors.Is(err, ledger.ErrMT295Queries),
			errors.Is(err, ledger.ErrMT295Narrative),
			errors.Is(err, ledger.ErrMT295Description):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt295/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT295 query failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// mt295ExportRequest is the JSON body of POST /exports/mt295: the
// schedule and run whose outbound MT292 cancellation request is
// queried, or the outbound MT202 transfer queried by its :20:
// (mt202_reference, LG-475), or the outbound MT296 answer
// queried by its :20: (mt296_reference, LG-477), or the outbound
// MT210 notification queried by its :20: (mt210_reference,
// LG-481) — the four anchors are mutually exclusive — the
// sender/receiver LT addresses, and the question — the :75:
// coded question (mandatory), and the optional :77A: narrative
// and :79: description, each an array of lines. The :21: is
// derived, never supplied: the queried MT292's :20: (see
// ledger.mt292MessageReference), or the queried MT202's :20:
// itself (see ledger.ExportMT295ForMT202), or the queried
// MT296's :20: itself (see ledger.ExportMT295ForMT296), or the
// queried MT210's :20: itself (see ledger.ExportMT295ForMT210,
// the schedule ID). The :20: is derived too, never supplied:
// "MT295-" plus the first 10 lowercase hex of the SHA-256 of the
// queried MT292's :20: and the question body (see
// ledger.ExportMT295ForCancelled).
// :11S: / :11R: are not in the body (strict decode refuses them,
// along the inbound rule).
type mt295ExportRequest struct {
	ScheduleID     string   `json:"schedule_id"`
	RunSeq         uint64   `json:"run_seq"`
	MT202Reference string   `json:"mt202_reference,omitempty"`
	MT296Reference string   `json:"mt296_reference,omitempty"`
	MT210Reference string   `json:"mt210_reference,omitempty"`
	SenderLT       string   `json:"sender_lt"`
	ReceiverLT     string   `json:"receiver_lt"`
	Queries        []string `json:"queries"`
	Narrative      []string `json:"narrative,omitempty"`
	Description    []string `json:"description,omitempty"`
}

// handleMT295Export implements POST /exports/mt295 (LG-468,
// LG-475, LG-476, LG-477, LG-481): a SWIFT FIN MT295 query about an
// outbound MT292 cancellation request this ledger rendered (see
// ledger.ExportMT295ForCancelled), or about an outbound MT202
// transfer this ledger rendered (see
// ledger.ExportMT295ForMT202, mt202_reference in the body), or
// about an outbound MT296 answer this ledger rendered (see
// ledger.ExportMT295ForMT296, mt296_reference in the body), or
// about an outbound MT210 notification this ledger rendered (see
// ledger.ExportMT295ForMT210, mt210_reference in the body). The
// JSON body names the schedule and run, or the MT202 reference,
// or the MT296 reference, or the MT210 reference, the
// sender/receiver LT addresses, and the question; the body is
// strictly decoded (unknown fields fail fast). The four anchors
// are mutually exclusive: a body naming any two is a 400.
// Rendering is read-only: no journal entry, no schedule status
// change, no ExpectedReceipt cancellation, no version bump — only
// the mt295_query_exported audit event lands.
// Error mapping: a malformed body or any invalid field is a 400,
// with the ledger sentinel errors passed through as-is; an
// unknown schedule, a schedule still active, or an unregistered
// MT292 reference, an unregistered MT202 reference, an
// unregistered MT296 reference, or an unregistered MT210
// reference (parked fail-closed in the repair queue, the error
// body carrying the repair record ID), or a :20: reused for
// different terms is a 422. The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handleMT295Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT295Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt295ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	// The four anchors are mutually exclusive: a body naming
	// any two of the MT292 schedule/run, the MT202 reference,
	// the MT296 reference, and the MT210 reference is a 400.
	// A run_seq of 0 is the zero value, so it names no run on
	// its own — only a non-empty schedule_id or a non-zero
	// run_seq counts as the MT292 anchor.
	if req.MT202Reference != "" && (req.ScheduleID != "" || req.RunSeq != 0) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt202_reference is mutually exclusive with schedule_id/run_seq"})
		return
	}
	if req.MT296Reference != "" && (req.ScheduleID != "" || req.RunSeq != 0) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt296_reference is mutually exclusive with schedule_id/run_seq"})
		return
	}
	if req.MT210Reference != "" && (req.ScheduleID != "" || req.RunSeq != 0) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt210_reference is mutually exclusive with schedule_id/run_seq"})
		return
	}
	if req.MT202Reference != "" && req.MT296Reference != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt202_reference is mutually exclusive with mt296_reference"})
		return
	}
	if req.MT210Reference != "" && req.MT202Reference != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt210_reference is mutually exclusive with mt202_reference"})
		return
	}
	if req.MT210Reference != "" && req.MT296Reference != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt210_reference is mutually exclusive with mt296_reference"})
		return
	}
	opts := ledger.MT295ExportOptions{
		SenderLT:    req.SenderLT,
		ReceiverLT:  req.ReceiverLT,
		Queries:     req.Queries,
		Narrative:   req.Narrative,
		Description: req.Description,
	}
	var res ledger.MT295ExportResult
	var err error
	switch {
	case req.MT296Reference != "":
		res, err = l.ExportMT295ForMT296(req.MT296Reference, opts, actor)
	case req.MT210Reference != "":
		res, err = l.ExportMT295ForMT210(req.MT210Reference, opts, actor)
	case req.MT202Reference != "":
		res, err = l.ExportMT295ForMT202(req.MT202Reference, opts, actor)
	default:
		res, err = l.ExportMT295ForCancelled(req.ScheduleID, req.RunSeq, opts, actor)
	}
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrScheduleNotFound),
			errors.Is(err, ledger.ErrMT292ScheduleStillActive),
			errors.Is(err, ledger.ErrMT295UnknownMT292),
			errors.Is(err, ledger.ErrMT295UnknownMT202),
			errors.Is(err, ledger.ErrMT295UnknownMT296),
			errors.Is(err, ledger.ErrMT295UnknownMT210),
			errors.Is(err, ledger.ErrMT295MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrMT295Framing),
			errors.Is(err, ledger.ErrMT295Field),
			errors.Is(err, ledger.ErrMT295Reference),
			errors.Is(err, ledger.ErrMT295LT),
			errors.Is(err, ledger.ErrMT295Queries),
			errors.Is(err, ledger.ErrMT295Narrative),
			errors.Is(err, ledger.ErrMT295Description):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt295: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "exporting MT295 query failed"})
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(res.Message))
}

// handleCAMT057Export implements GET /exports/camt057 (LG-403): an
// ISO 20022 camt.057.001.07 notification to receive for the next run
// of one active transfer schedule (see ledger.ExportCAMT057) — the
// MX twin of the MT210 above: same source, same direction (account
// owner to account bank), same limits (one run, fees never netted,
// FX schedules never notified). Query parameters: schedule_id
// (required), servicing_bic (required, the BIC of the bank holding
// the account to be credited — the ledger holds no bank-identity
// registry, so the caller names the servicing bank on every
// export). The export is read-only: no version bump, no audit
// event. Error mapping: a missing schedule_id or servicing_bic is
// a 400; an unknown schedule is a 404; a paused, cancelled,
// completed, or exhausted schedule is a 422; an invalid servicing
// BIC, an FX schedule, or a schedule that cannot be rendered as a
// valid camt.057 is a 400.
func (s *server) handleCAMT057Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT057Exports.Add(1)
	q := r.URL.Query()
	scheduleID := q.Get("schedule_id")
	if scheduleID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "schedule_id is required"})
		return
	}
	servicingBIC := q.Get("servicing_bic")
	if servicingBIC == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "servicing_bic is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportCAMT057(ledger.CAMT057ExportOptions{
		ScheduleID:   scheduleID,
		ServicingBIC: servicingBIC,
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrScheduleNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrCAMT057ScheduleNotActive):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrInvalidCAMT057Export):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleCAMT058Export implements GET /exports/camt058 (LG-404): an
// ISO 20022 camt.058.001.08 notification to receive cancellation
// advice for the next run of one paused, cancelled, completed, or
// exhausted transfer schedule (see ledger.ExportCAMT058) — the
// withdrawal of the camt.057 notice above: same source, same
// direction (account owner to account bank), same limit (one run,
// no amount restated, so FX schedules are revocable). Query
// parameters: schedule_id (required), servicing_bic (required, the
// BIC of the bank holding the account to be credited — the ledger
// holds no bank-identity registry, so the caller names the
// servicing bank on every export), reason (optional, the
// operator's free-form cancellation reason; empty omits CxlRsn).
// The export is read-only: no version bump, no audit event.
// Error mapping: a missing schedule_id or servicing_bic is a 400;
// an unknown schedule is a 404; a still-active schedule with a
// live next run is a 422; an invalid servicing BIC, or a schedule
// that cannot be rendered as a valid camt.058, is a 400.
func (s *server) handleCAMT058Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT058Exports.Add(1)
	q := r.URL.Query()
	scheduleID := q.Get("schedule_id")
	if scheduleID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "schedule_id is required"})
		return
	}
	servicingBIC := q.Get("servicing_bic")
	if servicingBIC == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "servicing_bic is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportCAMT058(ledger.CAMT058ExportOptions{
		ScheduleID:   scheduleID,
		ServicingBIC: servicingBIC,
		Reason:       q.Get("reason"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrScheduleNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrCAMT058ScheduleStillActive):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrInvalidCAMT058Export):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleMT320Export implements GET /exports/mt320 (LG-392): a SWIFT
// FIN MT320 fixed loan/deposit confirmation for one active or
// matured term deposit (see ledger.ExportMT320). Query parameters:
// deposit_id (required), counterparty_bic (required, the
// deposit-receiving institution's BIC — the ledger holds no
// bank-identity registry, so the caller names the counterparty on
// every export). The export is read-only: no version bump, nothing
// booked, no audit event. Error mapping: a missing deposit_id or
// counterparty_bic is a 400; an unknown deposit is a 404; an
// early-withdrawn deposit is a 422; an invalid counterparty BIC, a
// tiered-rate deposit, or a deposit that cannot be rendered as a
// valid MT320 (:20:/:22C: format, LT form) is a 400.
func (s *server) handleMT320Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT320Exports.Add(1)
	q := r.URL.Query()
	depositID := q.Get("deposit_id")
	if depositID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "deposit_id is required"})
		return
	}
	counterpartyBIC := q.Get("counterparty_bic")
	if counterpartyBIC == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "counterparty_bic is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportMT320(ledger.MT320ExportOptions{
		DepositID:       depositID,
		CounterpartyBIC: counterpartyBIC,
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrTermDepositNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrTermDepositNotActive):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrInvalidMT320Export):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleMT320Apply implements POST /exports/mt320/apply (LG-446):
// applies a counterparty's SWIFT FIN MT320 fixed loan/deposit
// confirmation to the ledger — the inbound half of the MT320
// lifecycle, the mirror of the outbound export (GET /exports/mt320,
// LG-392). The body is the raw MT320 FIN text; its :20: reference
// is the deposit ID, and every economic term (:22C: common
// reference, :30T:/:30V:/:30P: dates, :32B: principal, :34E:
// contracted interest total, :37G: rate) must agree exactly with
// the booked deposit, or the whole confirmation is refused. A
// match records the confirmation (the mt320Applied :20: registry
// and the mt320Confirmed deposit marker) plus one
// mt320_confirmation_matched event; it settles nothing, opens no
// deposit, and moves no lifecycle state. A re-sent :20: with the
// same terms is an idempotent no-op returning the current deposit;
// a :20: reused for different terms is a conflict. Error mapping:
// a malformed FIN document is a 400; an unknown deposit, a terms
// mismatch, an early-withdrawn deposit, or a :20: reused for
// different terms is a 422 (an unknown deposit is 422 here, not
// the export's 404 — a confirmation never opens a deposit); a
// tiered-rate deposit is a 400, the export's fail-loud rule. The
// operator identity comes from the x-ledger-actor header, like the
// other operator actions.
func (s *server) handleMT320Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT320Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT320(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT320(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrTermDepositNotFound),
			errors.Is(err, ledger.ErrTermDepositNotActive),
			errors.Is(err, ledger.ErrMT320TermsMismatch),
			errors.Is(err, ledger.ErrMT320MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidMT320Export):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt320/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT320 confirmation failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMT321Export implements GET /exports/mt321 (LG-396): a SWIFT
// FIN/ISO 15022 MT321 third-party loan/deposit settlement
// instruction for one active or matured term deposit (see
// ledger.ExportMT321). Query parameters: deposit_id (required),
// custodian_bic (required, the fund custodian's BIC — the
// instruction's receiver; the ledger holds no bank-identity
// registry, so the caller names the custodian on every export),
// counterparty_bic (required, the deposit-receiving institution's
// BIC — the institution the principal is paid to). The export is
// read-only: no version bump, nothing booked, no audit event.
// Error mapping: a missing deposit_id, custodian_bic, or
// counterparty_bic is a 400; an unknown deposit is a 404; an
// early-withdrawn deposit is a 422; an invalid custodian or
// counterparty BIC, a tiered-rate deposit, or a deposit that
// cannot be rendered as a valid MT321 (:20C:/:22H: format, LT
// form) is a 400.
func (s *server) handleMT321Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT321Exports.Add(1)
	q := r.URL.Query()
	depositID := q.Get("deposit_id")
	if depositID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "deposit_id is required"})
		return
	}
	custodianBIC := q.Get("custodian_bic")
	if custodianBIC == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "custodian_bic is required"})
		return
	}
	counterpartyBIC := q.Get("counterparty_bic")
	if counterpartyBIC == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "counterparty_bic is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportMT321(ledger.MT321ExportOptions{
		DepositID:       depositID,
		CustodianBIC:    custodianBIC,
		CounterpartyBIC: counterpartyBIC,
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrTermDepositNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrTermDepositNotActive):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrInvalidMT321Export):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(doc))
}

// handleMT321Apply implements POST /exports/mt321/apply (LG-447):
// applies a fund manager's SWIFT FIN/ISO 15022 MT321 third-party
// loan/deposit settlement instruction to the ledger — the inbound
// half of the MT321 lifecycle, the mirror of the outbound export
// (GET /exports/mt321, LG-396). The body is the raw MT321 FIN
// text; its :20C::SEME// reference is the deposit ID, and every
// economic term (:20C::LDCR// common reference, :98A::TRAD//
// /:98A::VALU// /:98A::MATU// dates, :19A::PRIN// principal,
// :19A::SETT// settlement amount, :92A::INTR// rate) must agree
// exactly with the booked deposit, or the whole instruction is
// refused. A match registers the instruction (the mt321Applied
// SEME registry) plus one
// mt321_settlement_instruction_registered event; it moves no cash,
// opens no deposit, and moves no lifecycle state. A re-sent SEME
// with the same terms is an idempotent no-op returning the stored
// instruction; a SEME reused for different terms is a conflict.
// Error mapping: a malformed FIN document is a 400; an unknown
// deposit is a 404 (this endpoint names the deposit directly in
// its reference, unlike the MT320 apply endpoint, which maps an
// unknown deposit to 422); a terms mismatch, an early-withdrawn
// deposit, or a SEME reused for different terms is a 422; a
// tiered-rate deposit is a 400, the export's fail-loud rule. The
// operator identity comes from the x-ledger-actor header, like the
// other operator actions.
func (s *server) handleMT321Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT321Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT321(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT321(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrTermDepositNotFound):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrTermDepositNotActive),
			errors.Is(err, ledger.ErrMT321TermsMismatch),
			errors.Is(err, ledger.ErrMT321MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidMT321Export):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt321/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT321 instruction failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// pain001ReceiptRequest is one bank receipt in the POST
// /exports/pain001/{msgid}/receipts body: the pain.002-style per-tx
// status report. Unknown JSON fields fail fast, like every other POST
// endpoint.
type pain001ReceiptRequest struct {
	TxID   string `json:"tx_id"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// pain001ReceiptsRequest is the POST
// /exports/pain001/{msgid}/receipts body: the batch of bank receipts
// for one instruction, applied atomically (see
// ledger.RecordPain001Receipts).
type pain001ReceiptsRequest struct {
	Receipts []pain001ReceiptRequest `json:"receipts"`
}

// handleListPainInstructions implements GET
// /exports/pain001/instructions (LG-560): lists every pain.001
// payment-instruction lifecycle record sorted by MsgID, the operator
// inventory of exported instructions — which still await bank
// receipts, which were accepted, rejected, or settled — without
// knowing each deterministic MsgId up front. ?state=registered|
// exported|accepted|rejected|settled and ?currency= narrow the list
// — exact, case-sensitive, no normalization, TrimSpace'd; missing,
// empty, or whitespace-only means no filter. Any other state value
// is 400 naming the five states (never an empty list; "registered"
// is a valid filter even though exports move straight to exported,
// so it normally matches nothing), while an unknown currency is an
// empty list, never 404. Present filters compose as an intersection
// by MsgID, MsgID order kept. The envelope is
// {"pain_instructions": [...]}, empty is [], never null. Read-only:
// no audit event, no metrics. The API-key scope gate needs
// read:ledger for every GET, so the bare list is covered exactly
// like the single-instruction status read (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/exports/pain001/instructions
//	curl -s 'localhost:8080/exports/pain001/instructions?state=exported&currency=USD'
func (s *server) handleListPainInstructions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	var lists [][]ledger.PainInstruction
	if state := strings.TrimSpace(q.Get("state")); state != "" {
		byState, err := s.ledgerFor(r).ListPainInstructionsByState(state)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid state: want registered, exported, accepted, rejected, or settled"})
			return
		}
		lists = append(lists, byState)
	}
	if currency := strings.TrimSpace(q.Get("currency")); currency != "" {
		lists = append(lists, s.ledgerFor(r).ListPainInstructionsByCurrency(currency))
	}
	var instructions []ledger.PainInstruction
	if len(lists) == 0 {
		instructions = s.ledgerFor(r).ListPainInstructions()
	} else {
		instructions = lists[0]
		for _, other := range lists[1:] {
			keep := make(map[string]struct{}, len(other))
			for _, rec := range other {
				keep[rec.MsgID] = struct{}{}
			}
			next := make([]ledger.PainInstruction, 0, len(instructions))
			for _, rec := range instructions {
				if _, ok := keep[rec.MsgID]; ok {
					next = append(next, rec)
				}
			}
			instructions = next
		}
	}
	if instructions == nil {
		instructions = []ledger.PainInstruction{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"pain_instructions": instructions})
}

// handlePain001Status implements GET /exports/pain001/{msgid}/status
// (LG-99): the payment instruction's lifecycle record — msg_id, state,
// exported_at, tx_count, ctrl_sum_cents, currency, and the per-tx
// states. An instruction the ledger never exported is a 404: receipts
// and transitions are keyed by the deterministic export MsgId, so an
// unknown name is a client error, not an empty report.
func (s *server) handlePain001Status(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain001StatusQueries.Add(1)
	msgID := r.PathValue("msgid")
	if msgID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "msg_id required"})
		return
	}
	rec, ok := s.ledgerFor(r).PainInstruction(msgID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown pain.001 payment instruction"})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// handlePain001Receipts implements POST
// /exports/pain001/{msgid}/receipts (LG-99): records a batch of
// pain.002-style bank receipts for the instruction's transfers. The
// batch is applied atomically — one bad receipt (unknown transfer,
// unknown status, illegal transition) refuses the whole batch, so the
// record can never half-absorb a bank file. Replaying a receipt for a
// transfer already in that state is a no-op (idempotent), so
// re-delivered bank files are safe. Error mapping: unknown msg_id is a
// 404; an empty batch is a 400; an unknown tx_id, an unknown status,
// or an illegal transition is a 422 (the request is well-formed but the
// state machine cannot apply it). The operator identity comes from the
// x-ledger-actor header, like the other operator actions — the actor
// lands in the hash-chained pain001_status audit events.
func (s *server) handlePain001Receipts(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain001Receipts.Add(1)
	msgID := r.PathValue("msgid")
	if msgID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "msg_id required"})
		return
	}
	var req pain001ReceiptsRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	receipts := make([]ledger.Pain001Receipt, 0, len(req.Receipts))
	for _, pr := range req.Receipts {
		receipts = append(receipts, ledger.Pain001Receipt{TxID: pr.TxID, Status: pr.Status, Reason: pr.Reason})
	}
	rec, err := s.ledgerFor(r).RecordPain001Receipts(msgID, receipts, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrUnknownPainInstruction):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrEmptyPain001Receipts):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrUnknownPain001Tx),
			errors.Is(err, ledger.ErrInvalidPain001ReceiptStatus),
			errors.Is(err, ledger.ErrIllegalPain001Transition):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/pain001/%s/receipts: %v", msgID, err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "recording receipts failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// handlePain001Settle implements POST /exports/pain001/{msgid}/settle
// (LG-99): the operator's reconcile confirmation for a payment
// instruction. Every transfer the bank accepted advances to settled;
// unreceipted (exported) transfers stay exported and rejected ones
// stay rejected — the operator cannot mark money settled the bank never
// confirmed. This is deliberately an explicit operator action, not a
// side effect of the automatic POST /reconcile scan: settlement
// confirmation is an attestation, and the reconcile report instead
// discloses unsettled instructions (pain001_pending) so the operator
// knows which ones still await this confirmation. The operator identity
// comes from the x-ledger-actor header.
func (s *server) handlePain001Settle(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain001Settlements.Add(1)
	msgID := r.PathValue("msgid")
	if msgID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "msg_id required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	rec, err := s.ledgerFor(r).SettlePain001Instruction(msgID, ledger.ActorFromContext(actx))
	if err != nil {
		if errors.Is(err, ledger.ErrUnknownPainInstruction) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("ledger-api-go: POST /exports/pain001/%s/settle: %v", msgID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "settle confirmation failed"})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// handlePain002Apply implements POST /exports/pain002/apply (LG-162):
// applies a bank's ISO 20022 pain.002.001.03 customer payment status
// report to the pain.001 instruction it answers. The body is the raw
// pain.002 XML; the report's OrgnlMsgId selects the instruction and
// each TxInfAndSts verdict advances its transfer (see
// ledger.ApplyPain002Report): ACSC/ACCP become accepted, RJCT becomes
// rejected with the bank's reason code in the audit event, PDNG is
// skipped. Re-applying a report is idempotent. Error mapping: a
// malformed report is a 400; an unknown OrgnlMsgId is a 404; an unknown
// transfer or an illegal transition is a 422 (the report is well-formed
// but the state machine cannot apply it). The operator identity comes
// from the x-ledger-actor header, like the other operator actions.
func (s *server) handlePain002Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain002Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	report, err := ledger.ParsePain002(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	rec, err := s.ledgerFor(r).ApplyPain002Report(report, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrUnknownPainInstruction):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrUnknownPain001Tx),
			errors.Is(err, ledger.ErrIllegalPain001Transition):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/pain002/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.002 report failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// handlePacs002Apply implements POST /exports/pacs002/apply (LG-409):
// applies a correspondent bank's ISO 20022 pacs.002.001.03 FI-to-FI
// payment status report to the gpi track it names. The body is the raw
// pacs.002 XML; the report's OrgnlUETR selects the track and its
// OrgnlMsgId must be that track's payout's `<payout>/pacs008` MsgId
// (see ledger.ApplyPacs002Report): ACSP/ACSC/ACCP advance the track,
// RJCT rejects it with the bank's reason code in the audit event.
// Re-applying a report is idempotent. Error mapping: a malformed
// report or a foreign MsgId is a 400; an unknown UETR is a 404; an
// illegal TxSts, an illegal transition, or an RJCT without a reason is
// a 422 (the report is well-formed but the state machine cannot apply
// it). The operator identity comes from the x-ledger-actor header,
// like the other operator actions.
func (s *server) handlePacs002Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs002Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	report, err := ledger.ParsePacs002(body)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ledger.ErrInvalidPacs002TxSts) {
			// A well-formed report carrying a TxSts outside the
			// gpi vocabulary: the state machine cannot apply it.
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	track, err := s.ledgerFor(r).ApplyPacs002Report(report, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrPacs002ForeignMsgID):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrGPIUnknownUETR):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrInvalidPacs002TxSts),
			errors.Is(err, ledger.ErrGPIInvalidStatus),
			errors.Is(err, ledger.ErrGPIInvalidTransition),
			errors.Is(err, ledger.ErrGPIReasonRequired):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/pacs002/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pacs.002 report failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, track)
}

// handlePacs007Apply implements POST /exports/pacs007/apply (LG-411):
// applies a correspondent bank's ISO 20022 pacs.007.001.02 FI-to-FI
// payment reversal to the settled payout it names. The body is the
// raw pacs.007 XML; the reversal's OrgnlUETR selects the gpi track
// and its OrgnlMsgId must be that track's payout's ID (see
// ledger.ApplyPacs007Reversal): a full reversal moves the payout
// settled -> reversed, books the deterministic "payout/<id>/reversal"
// row, and emits the `pacs007_reversal_applied` audit event, while
// the gpi track is left untouched. Re-applying a reversal is
// idempotent. Error mapping: a malformed reversal, a foreign MsgId,
// or a reversal answering another message family is a 400; an
// unknown UETR is a 404; an unsettled original, an already-reversed
// payout, or an amount mismatch is a 422 (the reversal is
// well-formed but the payout cannot be reversed). Parked reversals
// (unknown UETR, amount mismatch) carry their repair-queue record ID
// in the error body. The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handlePacs007Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs007Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	rvsl, err := ledger.ParsePacs007(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	res, err := s.ledgerFor(r).ApplyPacs007Reversal(rvsl, ledger.ActorFromContext(actx))
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrPacs007ForeignMsgID),
			errors.Is(err, ledger.ErrPacs007UnexpectedMsgName):
			writeJSON(w, http.StatusBadRequest, errBody)
		case errors.Is(err, ledger.ErrGPIUnknownUETR):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrPacs007OriginalNotSettled),
			errors.Is(err, ledger.ErrPacs007AlreadyReversed),
			errors.Is(err, ledger.ErrPacs007AmountMismatch):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pacs007/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pacs.007 reversal failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePacs004Apply implements POST /exports/pacs004/apply (LG-413):
// applies a correspondent bank's ISO 20022 pacs.004.001.10 FI-to-FI
// payment return to the settled payout it names. The body is the
// raw pacs.004 XML; the return's OrgnlEndToEndId selects the payout
// (see ledger.ApplyPacs004Return): a full return moves the payout
// settled -> returned, books the deterministic "payout/<id>/return"
// row, and emits the `pacs004_return_applied` audit event, while a
// partial return is a different commercial event and is parked in
// the repair queue. Re-applying a return is idempotent. Error
// mapping: a malformed return is a 400; an unknown original is a
// 404; an unsettled original, an already-returned payout, or an
// amount mismatch is a 422 (the return is well-formed but the
// payout cannot be returned). Parked returns (unknown original,
// amount mismatch) carry their repair-queue record ID in the error
// body. The operator identity comes from the x-ledger-actor header,
// like the other operator actions.
func (s *server) handlePacs004Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs004Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	ret, err := ledger.ParsePacs004(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	res, err := s.ledgerFor(r).ApplyPacs004Return(ret, ledger.ActorFromContext(actx))
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrPacs004UnknownOriginal):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrPacs004OriginalNotSettled),
			errors.Is(err, ledger.ErrPacs004AlreadyReturned),
			errors.Is(err, ledger.ErrPacs004AmountMismatch):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pacs004/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pacs.004 return failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePacs003Apply implements POST /exports/pacs003/apply (LG-415):
// applies a creditor bank's ISO 20022 pacs.003.001.08 FI-to-FI
// customer direct debit instruction to the mandate it names — the
// debtor's-bank side of the direct debit, the mirror of the
// creditor's-bank export (GET /exports/pacs003, LG-201). The body is
// the raw pacs.003 XML; the instruction's MndtId selects the mandate
// and its GrpHdr/IntrBkSttlmDt — the requested collection date, the
// pacs.003 settlement date (there is no ReqdColltnDt element on
// pacs.003; that lives on pain.008) — is the booking date when the
// document states one (see ledger.ApplyPacs003): a covered
// instruction books one mandate debit
// (debit the payee, credit the payer, memo stamped
// "mandate_of:<mandate ID>") and emits the `pacs003_debit_applied`
// audit event. Re-applying an instruction is idempotent: the
// EndToEndId is the idempotency key, so a replay returns the
// original receipt with duplicate set. Error mapping: a malformed
// instruction is a 400; an unknown mandate is a 404; a non-active
// mandate, a collection date outside the mandate window, an amount
// over the mandate cap, a currency mismatch, or an already-used
// frequency window is a 422 (the instruction is well-formed but the
// authorization does not cover it). The operator identity comes from
// the x-ledger-actor header, like the other operator actions.
func (s *server) handlePacs003Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs003Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	debit, err := ledger.ParsePacs003(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	receipt, err := s.ledgerFor(r).ApplyPacs003(debit, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrMandateNotActive),
			errors.Is(err, ledger.ErrMandateExpired),
			errors.Is(err, ledger.ErrMandateAmountExceeded),
			errors.Is(err, ledger.ErrMandateCurrencyMismatch),
			errors.Is(err, ledger.ErrMandateFrequencyExceeded):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/pacs003/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pacs.003 direct debit failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}

// pacs010ApplyItemResponse is one per-item outcome of POST
// /exports/pacs010/apply, the FedNow pacs.008 item shape
// (handleFedNowPacs008): the instruction's identity, the booked
// entry on success, duplicate on replay, and the rejection reason
// as a string when the item failed its mandate gates.
type pacs010ApplyItemResponse struct {
	EndToEndID  string `json:"end_to_end_id"`
	MandateID   string `json:"mandate_id"`
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency"`
	EntryID     string `json:"entry_id,omitempty"`
	Duplicate   bool   `json:"duplicate"`
	Error       string `json:"error,omitempty"`
}

// handlePacs010Apply implements POST /exports/pacs010/apply (LG-423):
// applies a creditor bank's ISO 20022 pacs.010.001.02
// FinancialInstitutionDirectDebit to the mandates it names — the
// debtor's-bank side of the interbank direct debit, the mirror of
// the creditor's-bank export (GET /exports/pacs010, LG-190). The
// body is the raw pacs.010 XML; each CdtInstr's MndtId selects the
// mandate and its ReqdColltnDt is the booking date when the
// document states one (see ledger.ApplyPacs010): a covered
// instruction books one mandate debit (debit the payee, credit the
// payer, memo stamped "mandate_of:<mandate ID>") and emits the
// `pacs010_debit_applied` audit event. Processing is per-item, the
// ProcessPacs008 shape: the whole document must parse before
// anything applies, then one bad instruction is recorded in its
// item's error (plus a `pacs010_debit_rejected` audit event) and
// never blocks the others, so the endpoint always answers 200 with
// the item list once the document parses. Re-applying a document is
// idempotent: the EndToEndId is the idempotency key, so a replay
// returns the original receipts with duplicate set. Error mapping: a
// malformed document — bad XML, a settlement method outside the
// INDA/INGA/COVE/CLRG vocabulary, a NbOfTxs or CtrlSum that
// disagrees with the instructions — is a 400; the mandate gates
// (unknown mandate, non-active mandate, a collection date outside
// the mandate window, an amount over the mandate cap, a currency
// mismatch, a used frequency window) are per-item errors in the 200
// body, never a top-level status. This does not go through pain.002:
// a pacs.010 MsgId is refused by pain.002 outright
// (ErrPain002ForeignMsgID, LG-406), and the apply endpoint here is
// itself the debtor bank's handling of the instruction. The operator
// identity comes from the x-ledger-actor header, like the other
// operator actions.
func (s *server) handlePacs010Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs010Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	doc, err := ledger.ParsePacs010(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	results, err := s.ledgerFor(r).ApplyPacs010(doc, ledger.ActorFromContext(actx))
	if err != nil {
		log.Printf("ledger-api-go: POST /exports/pacs010/apply: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pacs.010 direct debit failed"})
		return
	}
	items := make([]pacs010ApplyItemResponse, 0, len(results))
	for _, res := range results {
		item := pacs010ApplyItemResponse{
			EndToEndID:  res.Instruction.EndToEndID,
			MandateID:   res.Instruction.MandateID,
			AmountCents: res.Instruction.AmountCents,
			Currency:    res.Instruction.Currency,
			Duplicate:   res.Duplicate,
		}
		if res.Err != nil {
			item.Error = res.Err.Error()
		} else {
			item.EntryID = res.EntryID
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"msg_id": doc.MsgID, "results": items})
}

// handlePain014Apply implements POST /exports/pain014/apply (LG-416):
// applies a debtor bank's ISO 20022 pain.014.001.07 creditor payment
// activation request status report answering a pain.013 request for
// payment (see ledger.ApplyPain014Response): an ACCP verdict pays the
// RfP through AcceptRfP, an RJCT verdict rejects it through
// RejectRfP. The body is the raw pain.014 XML; the report's
// OrgnlEndToEndId selects the RfP and its TxSts is the verdict.
// Re-applying a response is idempotent: the GrpHdr MsgId is the
// replay key, so a replay returns the stored RfP. Error mapping: a
// malformed report, or a report that does not answer a pain.013
// message, is a 400; an unknown EndToEndId is a 404; a paid,
// rejected, or expired RfP, a stated amount or currency that differs
// from the registered request, or a MsgId reused for a different
// response is a 422 (the report is well-formed but the request cannot
// be answered this way). The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handlePain014Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain014Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	resp, err := ledger.ParsePain014(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	out, err := s.ledgerFor(r).ApplyPain014Response(resp, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrRfPNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrRfPNotIssued),
			errors.Is(err, ledger.ErrRfPExpired),
			errors.Is(err, ledger.ErrPain014AmountMismatch),
			errors.Is(err, ledger.ErrPain014CurrencyMismatch),
			errors.Is(err, ledger.ErrPain014MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/pain014/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.014 response failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handlePacs009Apply implements POST /exports/pacs009/apply (LG-418):
// applies a correspondent bank's ISO 20022 pacs.009.001.06 FI-to-FI
// credit transfer to the ledger — the inbound half of the pacs.009
// lifecycle, the mirror of the outbound export (GET /exports/pacs009,
// LG-172). The body is the raw pacs.009 XML; the transfer's
// EndToEndId (then InstrId) associates it with the original transfer
// or payout idempotency key (see ledger.ApplyPacs009): an associated
// transfer books its receipt against the original (amount and
// currency must match, the CdtrAgt must be one of the original's
// accounts), an unassociated one books a standalone receipt against
// the CdtrAgt account, and the receipt debits the CdtrAgt account
// and credits the pacs.009 settlement account. Re-applying a
// transfer is idempotent: the GrpHdr MsgId is the replay key, so a
// replay returns the original receipt with duplicate set. A document
// the ledger cannot parse — malformed XML, a NbOfTxs other than 1, a
// SttlmMtd or ChrgsBr outside the admitted vocabularies — is parked
// in the repair queue and answered 400 with the repair-queue record
// ID; an unknown CdtrAgt account is parked and answered 404 with
// the repair ID, and an amount, currency, or creditor mismatch
// against the associated original is parked and answered 422 with
// the repair ID. A cross-currency original, an unconfigured
// settlement account, or a MsgId reused for a different transfer is
// a 422 with no repair record. The actor is resolved before parsing
// so a parse refusal can be parked under the operator's identity.
// The operator identity comes from the x-ledger-actor header, like
// the other operator actions.
func (s *server) handlePacs009Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs009Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	t, err := ledger.ParsePacs009(body)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := l.ParkPacs009Unparsed(actor); parkErr == nil {
			errBody["repair_id"] = repairID
		} else {
			log.Printf("ledger-api-go: POST /exports/pacs009/apply: repair parking failed: %v", parkErr)
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	res, err := l.ApplyPacs009(t, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrPacs009UnknownCreditorAccount):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrPacs009AmountMismatch),
			errors.Is(err, ledger.ErrPacs009CurrencyMismatch),
			errors.Is(err, ledger.ErrPacs009CreditorMismatch),
			errors.Is(err, ledger.ErrPacs009MsgIDConflict),
			errors.Is(err, ledger.ErrPacs009FXTransfer),
			errors.Is(err, ledger.ErrPacs009SettlementAccountNotConfigured):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pacs009/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pacs.009 credit transfer failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// pain008InitiateItemResponse is one per-transaction outcome of POST
// /exports/pain008/initiate: the booked entry on success, or the
// rejection reason plus the repair record holding the transaction.
type pain008InitiateItemResponse struct {
	EndToEndID  string `json:"end_to_end_id"`
	MandateID   string `json:"mandate_id"`
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency"`
	EntryID     string `json:"entry_id,omitempty"`
	Duplicate   bool   `json:"duplicate"`
	Error       string `json:"error,omitempty"`
	RepairID    string `json:"repair_id,omitempty"`
}

// handlePain008Initiate implements POST /exports/pain008/initiate (LG-428):
// applies a customer's ISO 20022 pain.008.001.02 customer direct debit
// initiation to the ledger — the inbound half of the pain.008 lifecycle,
// the mirror of the outbound export (GET /exports/pain008, LG-166).
// The body is the raw pain.008 XML; each DrctDbtTxInf's MndtId selects
// the mandate and its ReqdColltnDt must be today's UTC date (see
// ledger.ApplyPain008): a covered transaction books one mandate debit
// (debit the payee, credit the payer, memo stamped
// "mandate_of:<mandate ID>") and the booked transactions register the
// instruction's lifecycle record under the wire MsgId, so the bank's
// pain.002 verdict can later answer this file (POST
// /exports/pain008/apply, LG-406). Processing is per-transaction, the
// ProcessPacs008 shape: the whole document must parse before anything
// applies, then one bad transaction is recorded in its item's error
// (plus a repair-queue record) and never blocks the others, so the
// endpoint always answers 200 with the item list once the document
// parses. Re-applying a document is idempotent: the GrpHdr MsgId is
// the replay key, so a replay returns the original receipts with
// duplicate set. Error mapping: a malformed document is a 400; a file
// naming more than one mandate, or a MsgId reused for different terms,
// is a 422. This is not the pain.002 answer endpoint: POST
// /exports/pain008/apply still consumes pain.002 status reports, and
// this endpoint still consumes pain.008 initiations — the two share
// only the /exports/pain008 prefix. The operator identity comes from
// the x-ledger-actor header, like the other operator actions.
func (s *server) handlePain008Initiate(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain008Initiates.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	doc, err := ledger.ParsePain008(body)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := l.ParkPain008Unparsed(body, actor); parkErr != nil {
			log.Printf("ledger-api-go: POST /exports/pain008/initiate: repair parking failed: %v", parkErr)
		} else if repairID != "" {
			errBody["repair_id"] = repairID
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	res, err := l.ApplyPain008(doc, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrPain008MultiMandate),
			errors.Is(err, ledger.ErrPain008MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidPain008):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pain008/initiate: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.008 initiation failed"})
		}
		return
	}
	items := make([]pain008InitiateItemResponse, 0, len(res.Items))
	for _, item := range res.Items {
		out := pain008InitiateItemResponse{
			EndToEndID:  item.Instruction.EndToEndID,
			MandateID:   item.Instruction.MandateID,
			AmountCents: item.Instruction.AmountCents,
			Currency:    item.Instruction.Currency,
			Duplicate:   item.Duplicate,
		}
		if item.Err != nil {
			out.Error = item.Err.Error()
		} else {
			out.EntryID = item.EntryID
		}
		if item.RepairID != "" {
			out.RepairID = item.RepairID
		}
		items = append(items, out)
	}
	writeJSON(w, http.StatusOK, map[string]any{"msg_id": doc.MsgID, "duplicate": res.Duplicate, "results": items})
}

// pain001ApplyItemResponse is one per-transaction outcome of POST
// /exports/pain001/apply: the booked entry on success, or the
// rejection reason plus the repair record holding the transaction.
type pain001ApplyItemResponse struct {
	EndToEndID   string `json:"end_to_end_id"`
	FromAccount  string `json:"from_account,omitempty"`
	ToAccount    string `json:"to_account,omitempty"`
	AmountCents  int64  `json:"amount_cents"`
	Currency     string `json:"currency"`
	EntryID      string `json:"entry_id,omitempty"`
	Duplicate    bool   `json:"duplicate"`
	ReviewStatus string `json:"review_status,omitempty"`
	Error        string `json:"error,omitempty"`
	RepairID     string `json:"repair_id,omitempty"`
}

// handlePain001Apply implements POST /exports/pain001/apply (LG-430):
// applies a customer's ISO 20022 pain.001.001.03 customer credit
// transfer initiation to the ledger — the inbound half of the
// pain.001 lifecycle, the mirror of the outbound export (GET
// /exports/pain001, LG-96). The body is the raw pain.001 XML; each
// CdtTrfTxInf's DbtrAcct/CdtrAcct IBANs must each name an account
// the ledger already registered an IBAN for, its ReqdExctnDt must
// be today's UTC date, and its InstdAmt is the amount and currency.
// A covered transaction books one credit transfer through
// PostTransfer (debit the debtor, credit the creditor, memo empty)
// and the booked transactions register the instruction's lifecycle
// record under the wire MsgId, so the bank's pain.002 verdict can
// later answer this file (POST /exports/pain001/{msgid}/receipts,
// LG-99). Processing is per-transaction, the ProcessPacs008 shape:
// the whole document must parse before anything applies, then one
// bad transaction is recorded in its item's error (plus a
// repair-queue record) and never blocks the others, so the endpoint
// always answers 200 with the item list once the document parses.
// Re-applying a document is idempotent: the GrpHdr MsgId is the
// replay key, so a replay returns the original receipts with
// duplicate set. Error mapping: a malformed document is a 400; a
// MsgId reused for different terms, or one that already names an
// exported instruction, is a 422. This is not the pain.002 answer
// endpoint: POST /exports/pain001/{msgid}/receipts still consumes
// bank receipts, and this endpoint still consumes pain.001
// initiations — the two share only the /exports/pain001 prefix.
// The operator identity comes from the x-ledger-actor header, like
// the other operator actions.
func (s *server) handlePain001Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain001Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	doc, err := ledger.ParsePain001(body)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := l.ParkPain001Unparsed(body, actor); parkErr != nil {
			log.Printf("ledger-api-go: POST /exports/pain001/apply: repair parking failed: %v", parkErr)
		} else if repairID != "" {
			errBody["repair_id"] = repairID
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	res, err := l.ApplyPain001(doc, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrPain001MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidPain001):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pain001/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.001 initiation failed"})
		}
		return
	}
	items := make([]pain001ApplyItemResponse, 0, len(res.Items))
	for _, item := range res.Items {
		out := pain001ApplyItemResponse{
			EndToEndID:   item.Instruction.EndToEndID,
			FromAccount:  string(item.From),
			ToAccount:    string(item.To),
			AmountCents:  item.Instruction.AmountCents,
			Currency:     item.Instruction.Currency,
			Duplicate:    item.Duplicate,
			ReviewStatus: item.ReviewStatus,
		}
		if item.Err != nil {
			out.Error = item.Err.Error()
		} else {
			out.EntryID = item.EntryID
		}
		if item.RepairID != "" {
			out.RepairID = item.RepairID
		}
		items = append(items, out)
	}
	writeJSON(w, http.StatusOK, map[string]any{"msg_id": doc.MsgID, "duplicate": res.Duplicate, "results": items})
}

// handlePain008Apply implements POST /exports/pain008/apply (LG-406):
// applies a bank's ISO 20022 pain.002.001.03 customer payment status
// report answering a pain.008.001.02 direct debit instruction. The body
// is the raw pain.002 XML; the report's OrgnlMsgId selects the
// instruction and each TxInfAndSts verdict advances its entry (see
// ledger.ApplyPain002ToPain008): ACSC/ACCP become accepted, RJCT becomes
// rejected with the bank's reason code in the audit event, PDNG is
// skipped. Re-applying a report is idempotent. Error mapping: a
// malformed report, or a report that does not answer a pain.008
// message, is a 400; an unknown OrgnlMsgId is a 404; an unknown entry
// or an illegal transition is a 422 (the report is well-formed but the
// state machine cannot apply it). The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handlePain008Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain008Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	report, err := ledger.ParsePain002(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// ParsePain002 already pairs the message name with the MsgId
	// namespace, so a pain.008 report is exactly one whose OrgnlMsgId
	// carries the pain008- prefix; anything else belongs on the
	// pain.002 apply endpoint, not here.
	if !strings.HasPrefix(report.OrgnlMsgID, "pain008-") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "pain.002 report does not answer a pain.008 message"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	rec, err := s.ledgerFor(r).ApplyPain002ToPain008(report, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrUnknownPain008Instruction):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrUnknownPain008Tx),
			errors.Is(err, ledger.ErrIllegalPain008Transition):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/pain008/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.002 report failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// handlePain012Apply implements POST /exports/pain012/apply (LG-405):
// applies a bank's ISO 20022 pain.012.001.03 mandate acceptance
// report to the mandates it answers. The body is the raw pain.012
// XML; each UndrlygAccptncDtls verdict is recorded in the
// mandateAcceptances registry (see ledger.ApplyPain012Report):
// Accptd true becomes accepted, Accptd false becomes rejected with
// the bank's reason code verbatim in the audit event. The mandate
// row never moves — a rejection does not cancel or suspend anything;
// the operator still decides through CancelMandate. Re-applying a
// report is idempotent. Error mapping: a malformed report is a 400;
// an unknown mandate is a 404; an illegal verdict (a detail with no
// Accptd) is a 422. The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handlePain012Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain012Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	report, err := ledger.ParsePain012(body)
	if err != nil {
		if errors.Is(err, ledger.ErrInvalidPain012Verdict) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	receipt, err := s.ledgerFor(r).ApplyPain012Report(report, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrInvalidPain012Verdict):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/pain012/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.012 report failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}

// handlePain002Export implements GET /exports/pain002 (LG-205): an
// ISO 20022 pain.002.001.10 customer payment status report for one
// pain.001 instruction (see ledger.ExportPain002). Query parameter:
// msgid (required, the pain.001 instruction MsgId). The export is
// read-only: no version bump, no audit event beyond the export's own
// trail entry. Error mapping: a missing msgid is a 400; an unknown
// instruction is a 404.
func (s *server) handlePain002Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain002Exports.Add(1)
	msgID := r.URL.Query().Get("msgid")
	if msgID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "msgid is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPain002(msgID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrUnknownPainInstruction) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePain010Export implements GET /exports/pain010 (LG-207): an
// ISO 20022 pain.010.001.02 mandate amendment request for one
// registered mandate (see ledger.ExportPain010). Query parameters:
// mandate (required), creditor_scheme_id (required, the SEPA
// creditor identifier), effective_date (required, YYYY-MM-DD, the
// date the amendment takes effect), new_creditor_iban,
// new_debtor_iban, new_max_amount_cents, new_frequency (optional,
// at least one amended field required). The export is read-only: it
// changes no mandate row. Error mapping: missing parameters, a bad
// date/amount, an empty amendment, an invalid IBAN/frequency/cap are
// 400; an unknown mandate is a 404; a suspended/cancelled/expired
// mandate is a 422.
func (s *server) handlePain010Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain010Exports.Add(1)
	q := r.URL.Query()
	mandateID := q.Get("mandate")
	schemeID := q.Get("creditor_scheme_id")
	effectiveRaw := q.Get("effective_date")
	if mandateID == "" || schemeID == "" || effectiveRaw == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mandate, creditor_scheme_id and effective_date are required"})
		return
	}
	effective, err := time.Parse("2006-01-02", effectiveRaw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "effective_date must be YYYY-MM-DD"})
		return
	}
	amd := ledger.MandateAmendment{
		CreditorIBAN:  q.Get("new_creditor_iban"),
		DebtorIBAN:    q.Get("new_debtor_iban"),
		Frequency:     q.Get("new_frequency"),
		EffectiveDate: effective,
	}
	if raw := q.Get("new_max_amount_cents"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "new_max_amount_cents must be an integer"})
			return
		}
		amd.MaxAmountCents = n
	}
	doc, err := s.ledgerFor(r).ExportPain010(mandateID, schemeID, amd)
	if err != nil {
		status := http.StatusUnprocessableEntity
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMissingPain010CreditorScheme),
			errors.Is(err, ledger.ErrPain010NoAmendment),
			errors.Is(err, ledger.ErrPain010EffectiveDateRequired),
			errors.Is(err, ledger.ErrInvalidIBAN),
			errors.Is(err, ledger.ErrInvalidMandateFrequency),
			errors.Is(err, ledger.ErrMandateNonPositiveMaxAmount):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePain011Export implements GET /exports/pain011 (LG-402): an
// ISO 20022 pain.011.001.03 mandate cancellation request for one
// registered mandate (see ledger.ExportPain011). Query parameters:
// mandate (required), creditor_scheme_id (required, the SEPA
// creditor identifier), reason (optional, the cancellation reason,
// rendered as CxlRsn/Rsn/Prtry when given and omitted otherwise).
// The export is read-only: it changes no mandate row — a suspended
// mandate can still be cancelled, since it still exists at the
// bank. Error mapping: a missing mandate or creditor_scheme_id is
// a 400; an unknown mandate is a 404; a cancelled or expired
// mandate is a 422.
func (s *server) handlePain011Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain011Exports.Add(1)
	q := r.URL.Query()
	mandateID := q.Get("mandate")
	schemeID := q.Get("creditor_scheme_id")
	if mandateID == "" || schemeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mandate and creditor_scheme_id are required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPain011(mandateID, schemeID, q.Get("reason"))
	if err != nil {
		status := http.StatusUnprocessableEntity
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMissingPain011CreditorScheme):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePain017Export implements GET /exports/pain017 (LG-433): an
// ISO 20022 pain.017.001.03 mandate copy request for one
// registered mandate (see ledger.ExportPain017). Query parameters:
// mandate (required), creditor_scheme_id (required, the SEPA
// creditor identifier). The export is read-only: it changes no
// mandate row — exporting is a request for the copy the bank
// holds, not a lifecycle move, so there is deliberately no state
// gate: active, suspended, cancelled, and expired mandates are
// all exportable, and a cancelled mandate's copy is precisely the
// evidence a dispute needs. Error mapping: a missing mandate or
// creditor_scheme_id is a 400; an unknown mandate is a 404.
func (s *server) handlePain017Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain017Exports.Add(1)
	q := r.URL.Query()
	mandateID := q.Get("mandate")
	schemeID := q.Get("creditor_scheme_id")
	if mandateID == "" || schemeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mandate and creditor_scheme_id are required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPain017(mandateID, schemeID)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMissingPain017CreditorScheme):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePain018Export implements GET /exports/pain018 (LG-432): an
// ISO 20022 pain.018.001.03 mandate suspension request for one
// registered mandate (see ledger.ExportPain018). Query parameters:
// mandate (required), creditor_scheme_id (required, the SEPA
// creditor identifier), reason (required, the suspension reason,
// rendered as SspnsnRsn/Rsn/Prtry — SspnsnRsn is [1..1] in the
// full V03 definition, so a missing reason is a 400, never a
// defaulted code). The export is read-only: it changes no mandate
// row — exporting is a request, not a suspension, and only an
// active mandate can be asked to pause: a suspended mandate is
// already paused, so it is a 422, unlike pain.011 where a
// suspended mandate can still be cancelled. Error mapping: a
// missing mandate, creditor_scheme_id, or reason is a 400; an
// unknown mandate is a 404; a suspended, cancelled, or expired
// mandate is a 422.
func (s *server) handlePain018Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain018Exports.Add(1)
	q := r.URL.Query()
	mandateID := q.Get("mandate")
	schemeID := q.Get("creditor_scheme_id")
	reason := q.Get("reason")
	if mandateID == "" || schemeID == "" || reason == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mandate, creditor_scheme_id and reason are required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPain018(mandateID, schemeID, reason)
	if err != nil {
		status := http.StatusUnprocessableEntity
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMissingPain018CreditorScheme),
			errors.Is(err, ledger.ErrMissingPain018Reason):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePain013Export implements GET /exports/pain013 (LG-407): an
// ISO 20022 pain.013.001.07 creditor payment activation request for
// one issued request for payment (see ledger.ExportPain013). Query
// parameter: rfp_id (required). The export is read-only: it changes
// no RfP row — exporting is a request, not an acceptance, and the
// debtor still answers through AcceptRfP/RejectRfP. Error mapping:
// a missing rfp_id is a 400; an unknown RfP is a 404; a paid,
// rejected, or expired RfP, or a party without a registered IBAN or
// agent BIC, is a 422 — the missing IBAN/BIC is a state gap in the
// account, not a malformed parameter.
func (s *server) handlePain013Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain013Exports.Add(1)
	q := r.URL.Query()
	rfpID := q.Get("rfp_id")
	if rfpID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rfp_id is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPain013(rfpID)
	if err != nil {
		status := http.StatusUnprocessableEntity
		switch {
		case errors.Is(err, ledger.ErrRfPNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrRfPNotIssued),
			errors.Is(err, ledger.ErrRfPExpired),
			errors.Is(err, ledger.ErrMissingAccountIBAN),
			errors.Is(err, ledger.ErrMissingPain013AgentBIC):
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePain014Export implements GET /exports/pain014 (LG-429): an
// ISO 20022 pain.014.001.07 creditor payment activation request
// status report for one terminal request for payment (see
// ledger.ExportPain014) — the debtor's verdict on a pain.013
// request, paid -> ACCP and rejected -> RJCT. Query parameters:
// rfp_id (required), reason_code (optional: rendered verbatim as
// the RJCT StsRsnInf/Rsn/Cd, ignored on an ACCP export, omitted
// when empty). The export is read-only: it changes no RfP row —
// exporting a verdict is not accepting or rejecting; the RfP
// status still comes from AcceptRfP/RejectRfP. Error mapping: a
// missing rfp_id is a 400; an unknown RfP is a 404; an issued or
// expired RfP is a 422.
func (s *server) handlePain014Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain014Exports.Add(1)
	q := r.URL.Query()
	rfpID := q.Get("rfp_id")
	if rfpID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rfp_id is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPain014(rfpID, ledger.Pain014ExportOptions{ReasonCode: q.Get("reason_code")})
	if err != nil {
		status := http.StatusUnprocessableEntity
		switch {
		case errors.Is(err, ledger.ErrRfPNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrRfPNotIssued),
			errors.Is(err, ledger.ErrRfPExpired):
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePain009Export implements GET /exports/pain009 (LG-376): an
// ISO 20022 pain.009.001.02 mandate initiation request for one
// registered mandate (see ledger.ExportPain009). Query parameters:
// mandate (required), creditor_scheme_id (required, the SEPA
// creditor identifier). The export is read-only: it changes no
// mandate row, and the ledger layer emits one pain009_exported
// audit event per export, so the handler adds none. Error mapping:
// a missing mandate or creditor_scheme_id is a 400; an unknown
// mandate is a 404; a suspended/cancelled/expired mandate, or a
// mandate whose payer/payee lacks a registered IBAN, is a 422 —
// the missing IBAN is a state gap in the account, not a malformed
// parameter.
func (s *server) handlePain009Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain009Exports.Add(1)
	q := r.URL.Query()
	mandateID := q.Get("mandate")
	schemeID := q.Get("creditor_scheme_id")
	if mandateID == "" || schemeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mandate and creditor_scheme_id are required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPain009(mandateID, schemeID)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMandateNotActive),
			errors.Is(err, ledger.ErrMandateExpired),
			errors.Is(err, ledger.ErrMissingAccountIBAN):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrMissingPain009CreditorScheme):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleListGPITracks implements GET /gpi/tracks (LG-559): lists
// every gpi tracking record sorted by UETR, the operator inventory
// of cross-border payments in the correspondent chain — which are
// still tracked or ACSP, which reached ACCP, which were RJCT —
// without knowing each UETR up front. ?status=tracked|ACSP|ACSC|
// ACCP|RJCT and ?payout_id= narrow the list — exact, case-sensitive
// (tracked is lowercase, the bank codes uppercase, no
// normalization), TrimSpace'd; missing, empty, or whitespace-only
// means no filter. Any other status value is 400 naming the enum
// (never an empty list), while an unknown payout_id is an empty
// list, never 404. Present filters compose as an intersection by
// UETR, UETR order kept. The envelope is {"gpi_tracks": [...]},
// empty is [], never null. Read-only: no audit event, no metrics.
// The API-key scope gate needs read:ledger for every GET, so the
// bare list is covered exactly like the single-track read (see
// apiKeyRequiredScope).
//
//	curl -s localhost:8080/gpi/tracks
//	curl -s 'localhost:8080/gpi/tracks?status=ACSP'
func (s *server) handleListGPITracks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	var lists [][]ledger.GPITrack
	if status := strings.TrimSpace(q.Get("status")); status != "" {
		byStatus, err := s.ledgerFor(r).ListGPITracksByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want tracked, ACSP, ACSC, ACCP, or RJCT"})
			return
		}
		lists = append(lists, byStatus)
	}
	if payoutID := strings.TrimSpace(q.Get("payout_id")); payoutID != "" {
		lists = append(lists, s.ledgerFor(r).ListGPITracksByPayout(payoutID))
	}
	var tracks []ledger.GPITrack
	if len(lists) == 0 {
		tracks = s.ledgerFor(r).GPITracks()
	} else {
		tracks = lists[0]
		for _, other := range lists[1:] {
			keep := make(map[string]struct{}, len(other))
			for _, rec := range other {
				keep[rec.UETR] = struct{}{}
			}
			next := make([]ledger.GPITrack, 0, len(tracks))
			for _, rec := range tracks {
				if _, ok := keep[rec.UETR]; ok {
					next = append(next, rec)
				}
			}
			tracks = next
		}
	}
	if tracks == nil {
		tracks = []ledger.GPITrack{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"gpi_tracks": tracks})
}

// handleGPITrack implements GET /gpi/track/{uetr} (LG-165): the gpi
// tracking record of one cross-border payment — its UETR, linked
// payout/transfer, current status, and full transition history. An
// unknown UETR is a 404; an empty one is a 400.
func (s *server) handleGPITrack(w http.ResponseWriter, r *http.Request) {
	s.metrics.GPITrackQueries.Add(1)
	uetr := r.PathValue("uetr")
	if uetr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uetr required"})
		return
	}
	track, ok := s.ledgerFor(r).GetGPITrack(uetr)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown gpi UETR"})
		return
	}
	writeJSON(w, http.StatusOK, track)
}

// gpiAdvanceRequest is the POST /gpi/track/{uetr}/advance body: the
// target gpi status, plus the bank's reason code when rejecting.
type gpiAdvanceRequest struct {
	Status     string `json:"status"`
	ReasonCode string `json:"reason_code,omitempty"`
}

// handleGPIAdvance implements POST /gpi/track/{uetr}/advance
// (LG-165): the operator-driven leg of the gpi state machine —
// "the bank acknowledged the instruction". The machine is
// forward-only (tracked -> ACSP -> ACSC -> ACCP, RJCT terminal from
// any non-terminal state); same-state advances are idempotent
// no-ops. RJCT requires a reason code. Error mapping: an unknown
// UETR is a 404; an unknown status, an illegal transition, or a
// missing rejection reason is a 422 (the request is well-formed but
// the state machine cannot apply it). The operator identity comes
// from the x-ledger-actor header, like the other operator actions.
func (s *server) handleGPIAdvance(w http.ResponseWriter, r *http.Request) {
	s.metrics.GPIAdvances.Add(1)
	uetr := r.PathValue("uetr")
	if uetr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uetr required"})
		return
	}
	var req gpiAdvanceRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	track, err := s.ledgerFor(r).AdvanceGPI(uetr, req.Status, req.ReasonCode, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrGPIUnknownUETR):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrGPIInvalidStatus),
			errors.Is(err, ledger.ErrGPIInvalidTransition),
			errors.Is(err, ledger.ErrGPIReasonRequired):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /gpi/track/%s/advance: %v", uetr, err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "advancing gpi track failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, track)
}

// gpiLinkRequest is the POST /gpi/link body: the UETR to link and the
// transfer (its EndToEndId) whose bank verdicts should advance the
// gpi mirror.
type gpiLinkRequest struct {
	UETR       string `json:"uetr"`
	TransferID string `json:"transfer_id"`
}

// handleGPILink implements POST /gpi/link (LG-165): associates a
// transfer with a tracked UETR, so pain.002 reports naming that
// transfer's EndToEndId advance the gpi mirror automatically. The
// link is the operator's attestation that the transfer settles the
// tracked payment. Error mapping: an unknown UETR is a 404; a
// transfer already linked to a different UETR is a 409; an empty UETR
// or transfer ID is a 400.
func (s *server) handleGPILink(w http.ResponseWriter, r *http.Request) {
	s.metrics.GPILinks.Add(1)
	var req gpiLinkRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.UETR == "" || req.TransferID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uetr and transfer_id are required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	track, err := s.ledgerFor(r).LinkGPITransfer(req.UETR, req.TransferID, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrGPIUnknownUETR):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrGPITransferConflict):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, track)
}

// handlePain008Export implements GET /exports/pain008 (LG-166): an
// ISO 20022 pain.008.001.02 customer direct debit initiation for the
// booked collections of one mandate (see ledger.ExportPain008).
// Query parameters: mandate (required), creditor_scheme_id (required,
// the SEPA creditor identifier), from / to (optional RFC 3339 window
// bounds). The mandate must be effectively active — unknown,
// suspended, cancelled, or expired mandates are refused. Error
// mapping: missing parameters or an invalid window are 400; an
// unknown mandate is a 404; an inactive mandate, a missing creditor
// scheme, or missing IBANs are 422 (the request is well-formed but
// the export cannot be produced).
func (s *server) handlePain008Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain008Exports.Add(1)
	q := r.URL.Query()
	mandateID := q.Get("mandate")
	schemeID := q.Get("creditor_scheme_id")
	if mandateID == "" || schemeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mandate and creditor_scheme_id are required"})
		return
	}
	var from, to time.Time
	if raw := q.Get("from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from must be RFC 3339"})
			return
		}
		from = t
	}
	if raw := q.Get("to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must be RFC 3339"})
			return
		}
		to = t
	}
	doc, err := s.ledgerFor(r).ExportPain008(mandateID, ledger.Pain008ExportOptions{
		CreditorSchemeID: schemeID,
		Since:            from,
		Until:            to,
	})
	if err != nil {
		status := http.StatusUnprocessableEntity
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrInvalidPain008Range):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePacs010Export implements GET /exports/pacs010 (LG-190): an
// ISO 20022 pacs.010.001.02 FinancialInstitutionDirectDebit for the
// booked mandate collections (see ledger.ExportPacs010) — the
// bank-to-bank direct debit the creditor's bank sends to the debtor's
// bank. Query parameters: mandate (required, the mandate ID), from/to
// (optional RFC 3339, the half-open window on the booking timestamp),
// sttlm_mtd (optional, one of INDA/INGA/COVE/CLRG, default INDA). The
// export is read-only: no version bump, no journal rows, no
// idempotency keys — one audit event per export. Error mapping: a
// missing mandate parameter is a 400; an unknown mandate is a 404; a
// suspended/cancelled/expired mandate or a mandate whose parties lack
// IBANs is a 422; a bad range or settlement method is a 400.
func (s *server) handlePacs010Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs010Exports.Add(1)
	q := r.URL.Query()
	mandateID := q.Get("mandate")
	if mandateID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mandate is required"})
		return
	}
	var from, to time.Time
	if raw := q.Get("from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from must be RFC 3339"})
			return
		}
		from = t
	}
	if raw := q.Get("to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must be RFC 3339"})
			return
		}
		to = t
	}
	doc, err := s.ledgerFor(r).ExportPacs010(mandateID, ledger.Pacs010ExportOptions{
		SettlementMethod: q.Get("sttlm_mtd"),
		Since:            from,
		Until:            to,
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMandateNotActive),
			errors.Is(err, ledger.ErrMandateExpired),
			errors.Is(err, ledger.ErrMissingAccountIBAN):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrInvalidPacs010Range),
			errors.Is(err, ledger.ErrPacs010InvalidSettlementMethod):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePacs010Reconcile implements GET /mandates/{id}/pacs010/reconcile
// (LG-190): joins the mandate's booked collections against the
// imported camt.054 debit/credit notifications and reports, per
// collection, whether the debtor's bank confirmed the pull (notified)
// or it is still outstanding (pending). Query parameters: from/to
// (optional RFC 3339, the half-open window on the booking timestamp).
// An unknown mandate is a 404.
func (s *server) handlePacs010Reconcile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.Pacs010Reconciles.Add(1)
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mandate id required"})
		return
	}
	q := r.URL.Query()
	var from, to time.Time
	if raw := q.Get("from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from must be RFC 3339"})
			return
		}
		from = t
	}
	if raw := q.Get("to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must be RFC 3339"})
			return
		}
		to = t
	}
	rep, err := s.ledgerFor(r).ReconcilePacs010(id, ledger.Pacs010ReconOptions{Since: from, Until: to})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrInvalidPacs010Range):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// handlePacs002Export implements GET /exports/pacs002 (LG-167): an
// ISO 20022 pacs.002.001.03 FI-to-FI payment status report for one
// gpi-tracked payment (see ledger.ExportPacs002). Query parameter:
// uetr (required). The report is the gpi mirror — TxSts from the
// track's status, OrgnlUETR naming the payment — and is read-only: no
// version bump, no audit event. Error mapping: a missing uetr is a
// 400; an unknown UETR is a 404.
func (s *server) handlePacs002Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs002Exports.Add(1)
	uetr := r.URL.Query().Get("uetr")
	if uetr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uetr is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPacs002(uetr)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrPacs002UnknownUETR) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePacs028Export implements GET /exports/pacs028 (LG-195): an
// ISO 20022 pacs.028.001.03 FI-to-FI payment status request for one
// gpi-tracked payment (see ledger.ExportPacs028). Query parameters:
// uetr (required), requester (required, the requesting party's
// identification). The request is the pacs.002 report's counterpart:
// it asks the chain about a payment rather than stating its status,
// and is read-only: no version bump, no audit event. Error mapping:
// a missing uetr or requester is a 400; an unknown UETR is a 404.
func (s *server) handlePacs028Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs028Exports.Add(1)
	uetr := r.URL.Query().Get("uetr")
	requester := r.URL.Query().Get("requester")
	if uetr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uetr is required"})
		return
	}
	if requester == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "requester is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPacs028(uetr, requester)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrPacs028UnknownUETR):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrPacs028RequesterRequired):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePacs028Answer implements POST /exports/pacs028/answer
// (LG-412): answers a correspondent bank's ISO 20022 pacs.028.001.03
// FI-to-FI payment status request with the pacs.002.001.03 report for
// the gpi track the request names (see ledger.AnswerPacs028). The body
// is the raw pacs.028 XML; the request's OrgnlUETR selects the track
// and its OrgnlMsgId must be that track's payout ID. The answer is
// read-only — the track is not advanced, nothing is booked, no audit
// event is appended — and the pacs.002 XML is written verbatim with a
// 200. Error mapping, along handlePacs002Apply: an unparseable
// request, a foreign MsgId, an empty requester, or a wrong
// OrgnlMsgNmId is a 400; an unknown UETR is a 404.
func (s *server) handlePacs028Answer(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs028Answers.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	req, err := ledger.ParsePacs028(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	doc, err := s.ledgerFor(r).AnswerPacs028(req)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrGPIUnknownUETR):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPacs028ForeignMsgID),
			errors.Is(err, ledger.ErrPacs028RequesterRequired),
			errors.Is(err, ledger.ErrPacs028UnexpectedMsgName),
			errors.Is(err, ledger.ErrInvalidPacs028):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/pacs028/answer: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "answering pacs.028 request failed"})
		}
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePacs004Export implements GET /exports/pacs004 (LG-169): an
// ISO 20022 pacs.004.001.02 PaymentReturn for one settled payout (see
// ledger.ExportPacs004). Query parameters: uetr (required), reason
// (required, the RtrRsn return reason code — one of DUPL, AM09, AC03,
// CUST). The export is the settled-side mirror of the camt.056
// cancellation: it renders the return of already-settled funds, and
// is read-only: no version bump, no audit event. Error mapping: a
// missing uetr or reason is a 400; an unknown reason code is a 400;
// an unknown UETR is a 404; a payout that is not settled is a 422.
func (s *server) handlePacs004Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs004Exports.Add(1)
	uetr := r.URL.Query().Get("uetr")
	reason := r.URL.Query().Get("reason")
	if uetr == "" || reason == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uetr and reason are required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPacs004(uetr, reason)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrPacs004UnknownUETR):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrPacs004NotSettled):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrPacs004ReasonRequired),
			errors.Is(err, ledger.ErrPacs004InvalidReason):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// mt103ExportRequest is the JSON body of POST /exports/mt103: the
// per-export options of ledger.MT103ExportOptions, with the value date
// as an ISO date string.
type mt103ExportRequest struct {
	PayoutID                  string   `json:"payout_id"`
	SenderBIC                 string   `json:"sender_bic,omitempty"`
	SenderLT                  string   `json:"sender_lt,omitempty"`
	ReceiverLT                string   `json:"receiver_lt"`
	BankOperationCode         string   `json:"bank_operation_code,omitempty"`
	OrderingCustomerName      []string `json:"ordering_customer_name,omitempty"`
	OrderingInstitutionBIC    string   `json:"ordering_institution_bic,omitempty"`
	BeneficiaryInstitutionBIC string   `json:"beneficiary_institution_bic,omitempty"`
	BeneficiaryAccount        string   `json:"beneficiary_account,omitempty"`
	BeneficiaryName           []string `json:"beneficiary_name,omitempty"`
	RemittanceInfo            string   `json:"remittance_info,omitempty"`
	DetailsOfCharges          string   `json:"details_of_charges,omitempty"`
	ValueDate                 string   `json:"value_date,omitempty"`
}

// handleMT103Export implements POST /exports/mt103 (LG-183): a SWIFT
// FIN MT103 single customer credit transfer for one approved or
// submitted payout (see ledger.ExportMT103). The JSON body names the
// payout and the export options; the body is strictly decoded
// (unknown fields fail fast). The export is read-only: no version
// bump, no audit event. Error mapping: a malformed body or an invalid
// option value is a 400; an unknown payout ID is a 404; a payout that
// is not approved or submitted is a 422.
func (s *server) handleMT103Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT103Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt103ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	opts := ledger.MT103ExportOptions{
		SenderBIC:                 req.SenderBIC,
		SenderLT:                  req.SenderLT,
		ReceiverLT:                req.ReceiverLT,
		BankOperationCode:         req.BankOperationCode,
		OrderingCustomerName:      req.OrderingCustomerName,
		OrderingInstitutionBIC:    req.OrderingInstitutionBIC,
		BeneficiaryInstitutionBIC: req.BeneficiaryInstitutionBIC,
		BeneficiaryAccount:        req.BeneficiaryAccount,
		BeneficiaryName:           req.BeneficiaryName,
		RemittanceInfo:            req.RemittanceInfo,
		DetailsOfCharges:          req.DetailsOfCharges,
	}
	if req.ValueDate != "" {
		vd, err := time.Parse("2006-01-02", req.ValueDate)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid value_date: want YYYY-MM-DD"})
			return
		}
		opts.ValueDate = vd
	}
	msg, err := s.ledgerFor(r).ExportMT103(req.PayoutID, opts)
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, ledger.ErrMT103PayoutNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMT103BadStatus):
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(msg))
}

// handleMT103Apply implements POST /exports/mt103/apply (LG-441):
// applies a correspondent's SWIFT FIN MT103 single customer credit
// transfer to the ledger — the inbound half of the MT103 lifecycle,
// the mirror of the outbound export (POST /exports/mt103, LG-183).
// The body is the raw MT103 FIN text; its :50K: and :59: IBANs must
// each name a registered account, its :32A: value date must be
// today's UTC date, and the instruction books through PostTransfer.
// A refused instruction parks in the repair queue and the response
// carries its repair_id; a :52A:/:57A: BIC is recorded in the audit
// details only, never routed. A re-sent :20: with the same terms is
// an idempotent no-op returning the original receipt; a :20: reused
// for different terms is a conflict. Error mapping: a malformed FIN
// document is a 400; a :20: reused for different terms is a 422. The
// operator identity comes from the x-ledger-actor header, like the
// other operator actions.
func (s *server) handleMT103Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT103Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT103(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT103(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT103MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt103/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT103 instruction failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// mt192ExportRequest is the JSON body of POST /exports/mt192: the
// per-export options of ledger.MT192ExportOptions, with the original
// value date as an ISO date string.
type mt192ExportRequest struct {
	PayoutID          string `json:"payout_id"`
	ReceiverLT        string `json:"receiver_lt"`
	OriginalValueDate string `json:"original_value_date,omitempty"`
	Reason            string `json:"reason,omitempty"`
}

// handleMT192Export implements POST /exports/mt192 (LG-434): a SWIFT
// FIN MT192 request for cancellation for one approved or submitted
// payout (see ledger.ExportMT192). The JSON body names the payout,
// the correspondent the original MT103 went to, and the optional
// original value date and :79: reason; the body is strictly decoded
// (unknown fields fail fast). The export is read-only: no version
// bump, no audit event, and the payout keeps its status — the export
// is the cancellation request, not the cancellation itself. Error
// mapping: a malformed body or an invalid option value is a 400; an
// unknown payout ID is a 404; a payout that is not approved or
// submitted is a 422.
func (s *server) handleMT192Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT192Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt192ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	opts := ledger.MT192ExportOptions{
		PayoutID:   req.PayoutID,
		ReceiverLT: req.ReceiverLT,
		Reason:     req.Reason,
	}
	if req.OriginalValueDate != "" {
		vd, err := time.Parse("2006-01-02", req.OriginalValueDate)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid original_value_date: want YYYY-MM-DD"})
			return
		}
		opts.OriginalValueDate = vd
	}
	msg, err := s.ledgerFor(r).ExportMT192(opts)
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, ledger.ErrMT103PayoutNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMT192BadStatus):
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(msg))
}

// handleMT192Apply implements POST /exports/mt192/apply (LG-438):
// applies a correspondent bank's SWIFT FIN MT192 request for
// cancellation to the ledger — the inbound half of the MT192
// lifecycle, the mirror of the outbound export (POST /exports/mt192,
// LG-434). The body is the raw MT192 FIN text; its :21: names the
// payout (the original MT103's :20:), its :11S: must carry the
// payout's MT103 value date, and its :79: narrative rides verbatim
// as the cancellation reason. The cancellation runs through the
// existing RequestPayoutCancellation entry — only an issued
// submitted payout can be cancelled — plus one
// mt192_request_applied event for the request itself. A re-sent
// :20: with the same terms is an idempotent no-op returning the
// current cancellation record; a :20: reused for different terms
// is a conflict. Error mapping: a malformed FIN document is a 400;
// an unknown payout, a value-date mismatch, a settled or terminal
// payout, an already-cancelled payout, an unissued payout, a
// missing reason, or a :20: reused for different terms is a 422.
// The operator identity comes from the x-ledger-actor header, like
// the other operator actions.
func (s *server) handleMT192Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT192Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT192(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT192(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT103PayoutNotFound),
			errors.Is(err, ledger.ErrMT192ValueDateMismatch),
			errors.Is(err, ledger.ErrMT192MsgIDConflict),
			errors.Is(err, ledger.ErrCancellationSettled),
			errors.Is(err, ledger.ErrCancellationTerminal),
			errors.Is(err, ledger.ErrCancellationAlreadyCancelled),
			errors.Is(err, ledger.ErrCancellationNotIssued),
			errors.Is(err, ledger.ErrCancellationReasonRequired):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt192/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT192 cancellation request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMT195Apply implements POST /exports/mt195/apply (LG-453):
// answers a correspondent bank's SWIFT FIN MT195 query from
// ledger facts — the body is the raw MT195 FIN text; its :21:
// names the payout (the original MT103's :20:), and the answer
// is the payout's status, its MT103 value date, and its current
// gpi status when a track exists. A query moves nothing: no
// journal entry, no payout status change, no gpi advance. A
// re-sent :20: with the same terms is an idempotent no-op
// returning the stored answer snapshot; a :20: reused for
// different terms is a conflict. Error mapping: a malformed FIN
// document is a 400; an unknown payout (parked fail-closed in
// the repair queue) or a :20: reused for different terms is a
// 422. The operator identity comes from the x-ledger-actor
// header, like the other operator actions.
func (s *server) handleMT195Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT195Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT195(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT195(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT103PayoutNotFound),
			errors.Is(err, ledger.ErrMT195MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt195/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT195 query failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMT190Apply implements POST /exports/mt190/apply (LG-454):
// records a correspondent bank's SWIFT FIN MT190 advice of charges
// against the payout its :21: names — the inbound half of the
// MT190 lifecycle. The body is the raw MT190 FIN text; its :21:
// names the payout (the original MT103's :20:), its :32A: carries
// the dated charge (value date, currency, amount), and its :71B:
// details ride verbatim into the recorded advice. Recording is
// evidence-only: no journal entry, no payout status change, no
// gpi advance. An unknown payout, or a :32A: currency that
// disagrees with the payout's, is parked fail-closed in the
// repair queue and reported as a 422. A re-sent :20: with the
// same terms is an idempotent no-op returning the stored advice;
// a :20: reused for different terms is a conflict. Error
// mapping: a malformed FIN document is a 400; an unknown payout,
// a currency mismatch, or a :20: reused for different terms is
// a 422. The operator identity comes from the x-ledger-actor
// header, like the other operator actions.
func (s *server) handleMT190Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT190Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT190(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT190(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT103PayoutNotFound),
			errors.Is(err, ledger.ErrMT190CurrencyMismatch),
			errors.Is(err, ledger.ErrMT190MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt190/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT190 charge advice failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMT191Apply implements POST /exports/mt191/apply (LG-455):
// records a correspondent bank's SWIFT FIN MT191 request for
// payment of charges against the payout its :21: names — the
// inbound half of the MT191 lifecycle. The body is the raw MT191
// FIN text; its :21: names the payout (the original MT103's
// :20:), its :32B: carries the requested amount (currency,
// amount — no value date: a request asks to be paid, nothing has
// been taken), and its :71B: details ride verbatim into the
// recorded request. Recording is evidence plus a pending operator
// decision: no journal entry, no payout status change, no gpi
// advance, and no payment of any kind — the request waits in the
// operator's decision queue. An unknown payout, or a :32B:
// currency that disagrees with the payout's, is parked
// fail-closed in the repair queue and reported as a 422. A
// re-sent :20: with the same terms is an idempotent no-op
// returning the stored request; a :20: reused for different
// terms is a conflict. Error mapping: a malformed FIN document
// is a 400; an unknown payout, a currency mismatch, or a :20:
// reused for different terms is a 422. The operator identity
// comes from the x-ledger-actor header, like the other operator
// actions.
func (s *server) handleMT191Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT191Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT191(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT191(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT103PayoutNotFound),
			errors.Is(err, ledger.ErrMT191CurrencyMismatch),
			errors.Is(err, ledger.ErrMT191MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt191/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT191 charge request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMT290Apply implements POST /exports/mt290/apply (LG-456):
// records a correspondent bank's SWIFT FIN MT290 advice of charges
// against the MT202 instruction its :21: names — the inbound half
// of the MT290 lifecycle, the MT202-side twin of MT190. The body
// is the raw MT290 FIN text; its :21: names the MT202 (the
// original MT202's :20:), its :32B: carries the charge amount
// (currency, amount — no value date: the value date lives on the
// MT202's :32A:), and its :71B: details ride verbatim into the
// recorded advice. Recording is evidence-only: no journal entry,
// no balance change, no MT202 status change. An unknown MT202, or
// a :32B: currency that disagrees with the MT202's, is parked
// fail-closed in the repair queue and reported as a 422. A re-sent
// :20: with the same terms is an idempotent no-op returning the
// stored advice; a :20: reused for different terms is a conflict.
// Error mapping: a malformed FIN document is a 400; an unknown
// MT202, a currency mismatch, or a :20: reused for different
// terms is a 422. The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handleMT290Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT290Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT290(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT290(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT290MT202NotFound),
			errors.Is(err, ledger.ErrMT290CurrencyMismatch),
			errors.Is(err, ledger.ErrMT290MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt290/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT290 charge advice failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// mt199ExportRequest is the JSON body of POST /exports/mt199: the
// fields of ledger.MT199 — sender/receiver LT addresses, the :20:
// transaction reference, the optional :21: related reference, and
// the :79: narrative lines.
type mt199ExportRequest struct {
	SenderLT             string   `json:"sender_lt"`
	ReceiverLT           string   `json:"receiver_lt"`
	TransactionReference string   `json:"transaction_reference"`
	RelatedReference     string   `json:"related_reference,omitempty"`
	Narrative            []string `json:"narrative"`
}

// handleMT199Export implements POST /exports/mt199 (LG-380): a SWIFT
// FIN MT199 free-format message (see ledger.ExportMT199). The JSON
// body names the sender/receiver LT addresses, the :20: reference,
// the optional :21: related reference, and the 1–50 :79: narrative
// lines; the body is strictly decoded (unknown fields fail fast).
// The export is pure rendering: no ledger lookup, no state gate, no
// version bump, no audit event. Error mapping: a malformed body or
// any invalid field is a 400, with the ledger sentinel errors passed
// through as-is; there is no 404 or 422 on this endpoint.
func (s *server) handleMT199Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT199Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt199ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	msg, err := ledger.ExportMT199(ledger.MT199{
		SenderLT:             req.SenderLT,
		ReceiverLT:           req.ReceiverLT,
		TransactionReference: req.TransactionReference,
		RelatedReference:     req.RelatedReference,
		Narrative:            req.Narrative,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(msg))
}

// mt195ExportRequest is the JSON body of POST /exports/mt195: the
// payout to ask about, the correspondent's LT address, and the
// question — the :75: coded question and/or the :79: narrative,
// each an array of lines. The :20: is derived, never supplied:
// "MT195-" plus the first 10 lowercase hex of the SHA-256 of the
// payout ID and the question body (see ledger.ExportMT195). The
// sender LT is not in the body either: it is the payee account's
// registered IBAN BIC.
type mt195ExportRequest struct {
	PayoutID   string   `json:"payout_id"`
	ReceiverLT string   `json:"receiver_lt"`
	Queries    []string `json:"queries,omitempty"`
	Narrative  []string `json:"narrative,omitempty"`
}

// handleMT195Export implements POST /exports/mt195 (LG-460): a SWIFT
// FIN MT195 query about a payout the ledger already sent (see
// ledger.ExportMT195). The JSON body names the payout, the
// correspondent's LT address, and the question; the body is
// strictly decoded (unknown fields fail fast). Rendering is
// read-only: no journal entry, no payout status change, no gpi
// advance, no version bump — only the mt195_query_exported audit
// event lands. Error mapping: a malformed body or any invalid
// field is a 400, with the ledger sentinel errors passed through
// as-is; an unknown payout (parked fail-closed in the repair
// queue) or a :20: reused for different terms is a 422. The
// operator identity comes from the x-ledger-actor header, like
// the other operator actions.
func (s *server) handleMT195Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT195Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt195ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	res, err := l.ExportMT195(req.PayoutID, ledger.MT195ExportOptions{
		ReceiverLT: req.ReceiverLT,
		Queries:    strings.Join(req.Queries, "\n"),
		Narrative:  strings.Join(req.Narrative, "\n"),
	}, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT103PayoutNotFound),
			errors.Is(err, ledger.ErrMT195MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrMT195Export),
			errors.Is(err, ledger.ErrMT195Field),
			errors.Is(err, ledger.ErrMT195Reference),
			errors.Is(err, ledger.ErrMT195LT):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt195: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "exporting MT195 query failed"})
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(res.Message))
}

// mt196ExportRequest is the JSON body of POST /exports/mt196: the
// envelope of one MT196 answer export — sender/receiver LT
// addresses, the export's own :20: transaction reference, the
// :21: related reference naming the registered MT195 query, and
// the optional :77A: narrative lines. The :76: answers are not
// in the body: they are rendered from the registered MT195 answer
// snapshot, never supplied by the caller.
type mt196ExportRequest struct {
	SenderLT             string   `json:"sender_lt"`
	ReceiverLT           string   `json:"receiver_lt"`
	TransactionReference string   `json:"transaction_reference"`
	RelatedReference     string   `json:"related_reference"`
	Narrative            []string `json:"narrative,omitempty"`
}

// handleMT196Export implements POST /exports/mt196 (LG-457): a SWIFT
// FIN MT196 answer to a registered MT195 query (see
// ledger.ExportMT196ForQuery). The JSON body names the sender/
// receiver LT addresses, the export's own :20: reference, the :21:
// related reference naming the query, and the optional :77A:
// narrative; the body is strictly decoded (unknown fields fail
// fast). The export renders from the registered answer snapshot:
// the :76: answers are the snapshot's payout status, MT103 value
// date, and gpi status when one exists. Rendering is read-only:
// no journal entry, no payout status change, no gpi advance, no
// version bump — only the mt196_answer_exported audit event lands.
// Error mapping: a malformed body or any invalid field is a 400,
// with the ledger sentinel errors passed through as-is; an unknown
// :21: (parked fail-closed in the repair queue) or a :20: reused
// for different terms is a 422. The operator identity comes from
// the x-ledger-actor header, like the other operator actions.
func (s *server) handleMT196Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT196Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt196ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	res, err := l.ExportMT196ForQuery(req.RelatedReference, ledger.MT196ExportOptions{
		SenderLT:   req.SenderLT,
		ReceiverLT: req.ReceiverLT,
		Reference:  req.TransactionReference,
		Narrative:  req.Narrative,
	}, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT196QueryNotFound),
			errors.Is(err, ledger.ErrMT196MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrMT196Framing),
			errors.Is(err, ledger.ErrMT196Field),
			errors.Is(err, ledger.ErrMT196Reference),
			errors.Is(err, ledger.ErrMT196LT),
			errors.Is(err, ledger.ErrMT196Answers),
			errors.Is(err, ledger.ErrMT196Narrative):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt196: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "exporting MT196 answer failed"})
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(res.Message))
}

// handleMT196Apply implements POST /exports/mt196/apply (LG-462):
// registers a correspondent bank's SWIFT FIN MT196 answer to our
// outbound MT195 query — the inbound half of the MT195 "问—答"
// loop, closing the half LG-460 opened. The body is the raw MT196
// FIN text; its :21: names our outbound query's :20: (registered
// by POST /exports/mt195), and its :76: answers and :77A:
// narrative are registered verbatim, never re-derived from live
// facts. Registering an answer moves nothing: no journal entry,
// no payout status change, no gpi advance. A re-sent :20: with
// the same terms is an idempotent no-op returning the stored
// answer; a :20: reused for different terms, or a second answer
// to an already-answered query, is a conflict. Error mapping: a
// malformed FIN document is a 400; an unknown :21: (parked
// fail-closed in the repair queue, never dropped without a
// record) or a :20: reused for different terms is a 422. The
// operator identity comes from the x-ledger-actor header, like
// the other operator actions.
func (s *server) handleMT196Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT196Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	ans, err := ledger.ParseMT196(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT196(ans, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT196QueryNotFound),
			errors.Is(err, ledger.ErrMT196MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt196/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT196 answer failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// mt999ExportRequest is the JSON body of POST /exports/mt999: the
// fields of ledger.MT999 — sender/receiver LT addresses, the :20:
// transaction reference, the optional :21: related reference, and
// the :79: narrative lines.
type mt999ExportRequest struct {
	SenderLT             string   `json:"sender_lt"`
	ReceiverLT           string   `json:"receiver_lt"`
	TransactionReference string   `json:"transaction_reference"`
	RelatedReference     string   `json:"related_reference,omitempty"`
	Narrative            []string `json:"narrative"`
}

// handleMT999Export implements POST /exports/mt999 (LG-458): a SWIFT
// FIN MT999 category 9 free-format message (see
// ledger.ExportMT999). The JSON body names the sender/receiver LT
// addresses, the :20: reference, the optional :21: related
// reference, and the 1–50 :79: narrative lines; the body is strictly
// decoded (unknown fields fail fast). The export records evidence
// only: a :20: registry entry and one mt999_exported audit event —
// no journal entry, no balance or status change, no version bump.
// Error mapping: a malformed body or any invalid field is a 400,
// with the ledger sentinel errors passed through as-is; a :20:
// reused for different terms is a 422. The operator identity comes
// from the x-ledger-actor header, like the other operator actions.
func (s *server) handleMT999Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT999Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt999ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	res, err := l.ExportMT999(ledger.MT999{
		SenderLT:             req.SenderLT,
		ReceiverLT:           req.ReceiverLT,
		TransactionReference: req.TransactionReference,
		RelatedReference:     req.RelatedReference,
		Narrative:            req.Narrative,
	}, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT999MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrMT999Framing),
			errors.Is(err, ledger.ErrMT999Field),
			errors.Is(err, ledger.ErrMT999Reference),
			errors.Is(err, ledger.ErrMT999LT),
			errors.Is(err, ledger.ErrMT999Narrative):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt999: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "exporting MT999 free-format message failed"})
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(res.Message))
}

// handleMT999Apply implements POST /exports/mt999/apply (LG-463):
// registers a correspondent bank's SWIFT FIN MT999 free-format
// notification — the inbound half of the MT999 lifecycle, closing
// the half LG-458 opened. The body is the raw MT999 FIN text; its
// :21: anchors the notification in three tiers — first to our
// outbound MT999's :20: (registered by POST /exports/mt999), then
// to a payout ID, then to an MT202 :20: (an inbound MT202 the
// ledger applied, or our outbound MT202) — and an empty :21:
// registers a standalone notification. Registering a notification moves nothing: no
// journal entry, no payout status change, no gpi advance, no
// version bump. A re-sent :20: with the same terms is an
// idempotent no-op returning the stored notification; a :20:
// reused for different terms is a conflict. Error mapping: a
// malformed FIN document is a 400; an unknown :21: (parked
// fail-closed in the repair queue, never dropped without a
// record) or a :20: reused for different terms is a 422. The
// operator identity comes from the x-ledger-actor header, like
// the other operator actions.
func (s *server) handleMT999Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT999Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	m, err := ledger.ParseMT999(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT999(m, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrMT999UnknownReference),
			errors.Is(err, ledger.ErrMT999MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt999/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT999 notification failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// mt920FloorLimitRequest is one :34F: floor limit indicator in the
// JSON body of POST /exports/mt920: the 3-letter currency and the
// limit amount in cents.
type mt920FloorLimitRequest struct {
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"`
}

// mt920SequenceRequest is one requested report in the JSON body of
// POST /exports/mt920: the :12: report type, the optional :25:
// account, and the optional :34F: floor limits (at most one debit
// and one credit per sequence; a 942 sequence must carry at least
// one).
type mt920SequenceRequest struct {
	RequestedType    string                  `json:"requested_type"`
	Account          string                  `json:"account,omitempty"`
	FloorLimitDebit  *mt920FloorLimitRequest `json:"floor_limit_debit,omitempty"`
	FloorLimitCredit *mt920FloorLimitRequest `json:"floor_limit_credit,omitempty"`
}

// mt920ExportRequest is the JSON body of POST /exports/mt920: the
// fields of ledger.MT920 — sender/receiver LT addresses, the :20:
// transaction reference, and the repeating :12: / :25: / :34F:
// sequence (one entry per requested report).
type mt920ExportRequest struct {
	SenderLT             string                 `json:"sender_lt"`
	ReceiverLT           string                 `json:"receiver_lt"`
	TransactionReference string                 `json:"transaction_reference"`
	Sequences            []mt920SequenceRequest `json:"sequences"`
}

// handleMT920Export implements POST /exports/mt920 (LG-459): a SWIFT
// FIN MT920 request message asking the account-servicing bank to send
// a report now (see ledger.ExportMT920). The JSON body names the
// sender/receiver LT addresses, the :20: reference, and the
// sequences; the body is strictly decoded (unknown fields fail fast).
// The export records evidence only: a :20: registry entry and one
// mt920_request_exported audit event — no journal entry, no balance
// or status change, no version bump. Error mapping: a malformed body
// or any invalid field is a 400, with the ledger sentinel passed
// through as-is; a :20: reused for different terms is a 422. The
// operator identity comes from the x-ledger-actor header, like the
// other operator actions.
func (s *server) handleMT920Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT920Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt920ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	msg := ledger.MT920{
		SenderLT:             req.SenderLT,
		ReceiverLT:           req.ReceiverLT,
		TransactionReference: req.TransactionReference,
	}
	for _, seq := range req.Sequences {
		sq := ledger.MT920Sequence{
			RequestedType: seq.RequestedType,
			Account:       seq.Account,
		}
		if seq.FloorLimitDebit != nil {
			sq.FloorLimitDebit = &ledger.MT920FloorLimit{
				Currency:    seq.FloorLimitDebit.Currency,
				AmountCents: seq.FloorLimitDebit.AmountCents,
			}
		}
		if seq.FloorLimitCredit != nil {
			sq.FloorLimitCredit = &ledger.MT920FloorLimit{
				Currency:    seq.FloorLimitCredit.Currency,
				AmountCents: seq.FloorLimitCredit.AmountCents,
			}
		}
		msg.Sequences = append(msg.Sequences, sq)
	}
	res, err := l.ExportMT920(msg, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case ledger.IsMT920MsgIDConflict(err):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidMT920Export):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt920: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "exporting MT920 request message failed"})
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(res.Message))
}

// handleMT920Apply implements POST /exports/mt920/apply (LG-464):
// registers a counterparty bank's SWIFT FIN MT920 report request
// — the inbound half of the MT920 lifecycle, closing the half
// LG-459 opened. The body is the raw MT920 FIN text; its :20: is
// the request's own reference (the registration key), its :12:
// names the report wanted, and a :25: names the account the
// report is wanted for — which must resolve to a ledger account,
// or the request parks fail-closed in the repair queue. A
// sequence with no :25: registers as-is. Registering a request
// moves nothing: no journal entry, no balance or payout change,
// no version bump, and no report is ever sent back
// automatically — the reply travels the existing GET
// /exports/mt940/941/942/950 routes. A re-sent :20: with the
// same terms is an idempotent no-op returning the stored
// request; a :20: reused for different terms is a conflict.
// Error mapping: a malformed FIN document is a 400; an unknown
// :25: (parked fail-closed in the repair queue, never dropped
// without a record) or a :20: reused for different terms is a
// 422. The operator identity comes from the x-ledger-actor
// header, like the other operator actions.
func (s *server) handleMT920Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT920Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	m, err := ledger.ParseMT920(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT920(m, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrMT920UnknownAccount),
			ledger.IsMT920MsgIDConflict(err):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidMT920Export):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt920/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT920 report request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// mt900910ExportRequest is the JSON body of POST /exports/mt900910:
// the per-export options of ledger.MT900910PayoutOptions, with the
// value date as an ISO date string.
type mt900910ExportRequest struct {
	PayoutID               string   `json:"payout_id"`
	MessageType            string   `json:"message_type,omitempty"`
	ReceiverLT             string   `json:"receiver_lt"`
	SenderLT               string   `json:"sender_lt,omitempty"`
	RelatedReference       string   `json:"related_reference,omitempty"`
	Account                string   `json:"account,omitempty"`
	OrderingInstitutionBIC string   `json:"ordering_institution_bic,omitempty"`
	SenderToReceiverInfo   []string `json:"sender_to_receiver_info,omitempty"`
	ValueDate              string   `json:"value_date,omitempty"`
}

// handleMT900910Export implements POST /exports/mt900910 (LG-377): a
// SWIFT FIN MT900/MT910 debit/credit confirmation for one settled
// payout (see ledger.ExportMT900910ForPayout). The JSON body names
// the payout and the export options; the body is strictly decoded
// (unknown fields fail fast). The export is read-only: no version
// bump, no ledger entry, no audit event, and repeat exports render
// byte-identical output. Error mapping: a malformed body, a missing
// payout_id or receiver_lt, an invalid message_type, or no sender
// BIC anywhere is a 400; an unknown payout ID is a 404; a payout
// that is not settled is a 422.
func (s *server) handleMT900910Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT900910Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt900910ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	if req.PayoutID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout_id is required"})
		return
	}
	if req.ReceiverLT == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "receiver_lt is required"})
		return
	}
	opts := ledger.MT900910PayoutOptions{
		MessageType:            req.MessageType,
		ReceiverLT:             req.ReceiverLT,
		SenderLT:               req.SenderLT,
		RelatedReference:       req.RelatedReference,
		Account:                req.Account,
		OrderingInstitutionBIC: req.OrderingInstitutionBIC,
		SenderToReceiverInfo:   req.SenderToReceiverInfo,
	}
	if req.ValueDate != "" {
		vd, err := time.Parse("2006-01-02", req.ValueDate)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid value_date: want YYYY-MM-DD"})
			return
		}
		opts.ValueDate = vd
	}
	msg, err := s.ledgerFor(r).ExportMT900910ForPayout(req.PayoutID, opts)
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, ledger.ErrMT900910PayoutNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrMT900910BadStatus):
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(msg))
}

// mt202ExportRequest is the JSON body of POST /exports/mt202: the
// full MT202 field set, with the value date as an ISO date string.
// Unlike the MT103/MT900910 exports there is no payout to look up:
// the caller supplies every field, and the endpoint renders it.
type mt202ExportRequest struct {
	SenderLT                  string `json:"sender_lt"`
	ReceiverLT                string `json:"receiver_lt"`
	TransactionReference      string `json:"transaction_reference"`
	RelatedReference          string `json:"related_reference"`
	ValueDate                 string `json:"value_date"`
	Currency                  string `json:"currency"`
	AmountCents               int64  `json:"amount_cents"`
	OrderingInstitutionBIC    string `json:"ordering_institution_bic"`
	BeneficiaryInstitutionBIC string `json:"beneficiary_institution_bic"`
}

// handleMT202Export implements POST /exports/mt202 (LG-378, LG-470):
// a SWIFT FIN MT202 general financial institution transfer (see
// ledger.ExportMT202Registered). The JSON body carries the complete
// field set; the body is strictly decoded (unknown fields fail
// fast). The export is registered under its :20: (LG-470): a re-sent
// :20: with the same terms returns the stored message, and a :20:
// reused for different terms is refused. Rendering is read-only: no
// journal entry, no version bump — only the mt202_exported audit
// event lands. Error mapping: a malformed body or any invalid field
// is a 400, with the ledger sentinel error passed through verbatim;
// a :20: reused for different terms is a 422. There is no 404
// (nothing is looked up). The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handleMT202Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT202Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mt202ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	if req.ValueDate == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid value_date: want YYYY-MM-DD"})
		return
	}
	vd, err := time.Parse("2006-01-02", req.ValueDate)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid value_date: want YYYY-MM-DD"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	res, err := l.ExportMT202Registered(ledger.MT202{
		SenderLT:                  req.SenderLT,
		ReceiverLT:                req.ReceiverLT,
		TransactionReference:      req.TransactionReference,
		RelatedReference:          req.RelatedReference,
		ValueDate:                 vd,
		Currency:                  req.Currency,
		AmountCents:               req.AmountCents,
		OrderingInstitutionBIC:    req.OrderingInstitutionBIC,
		BeneficiaryInstitutionBIC: req.BeneficiaryInstitutionBIC,
	}, actor)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrMT202ExportMsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrMT202Framing),
			errors.Is(err, ledger.ErrMT202Reference),
			errors.Is(err, ledger.ErrMT202ValueDate),
			errors.Is(err, ledger.ErrMT202Currency),
			errors.Is(err, ledger.ErrMT202Amount),
			errors.Is(err, ledger.ErrMT202BIC),
			errors.Is(err, ledger.ErrMT202LT),
			errors.Is(err, ledger.ErrMT202Field):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/mt202: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "exporting MT202 transfer failed"})
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(res.Message))
}

// handleMT202Apply implements POST /exports/mt202/apply (LG-442):
// applies a correspondent's SWIFT FIN MT202 general financial
// institution transfer to the ledger — the inbound half of the
// MT202 lifecycle, the mirror of the outbound export (POST
// /exports/mt202, LG-378). The body is the raw MT202 FIN text;
// its :52A: and :58A: BICs must each reverse-resolve to a
// registered nostro account of the right kind for its leg
// (nostro for :52A:, vostro for :58A:), its :32A: value date
// must be today's UTC date, and the instruction books through
// PostTransfer. A refused instruction parks in the repair queue
// and the response carries its repair_id; the :21: related
// reference is recorded in the audit details only, never
// routed. A re-sent :20: with the same terms is an idempotent
// no-op returning the original receipt; a :20: reused for
// different terms is a conflict. Error mapping: a malformed FIN
// document is a 400; a :20: reused for different terms is a
// 422. The operator identity comes from the x-ledger-actor
// header, like the other operator actions.
func (s *server) handleMT202Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT202Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseMT202(string(body))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyMT202(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMT202MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/mt202/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying MT202 instruction failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// accountingExportQuery parses the shared query parameters of the
// accounting export endpoints: account, since/until (RFC 3339,
// optional), currency (optional ISO 4217 filter), and repeated
// name=<account>:<display> parameters for the 科目映射表.
func accountingExportQuery(q map[string][]string) (ledger.AccountingExportOptions, error) {
	var opts ledger.AccountingExportOptions
	if v := firstQuery(q, "account"); v != "" {
		opts.Account = ledger.AccountID(v)
	}
	for _, p := range []struct {
		key string
		dst *time.Time
	}{
		{"since", &opts.Since},
		{"until", &opts.Until},
	} {
		if v := firstQuery(q, p.key); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return opts, err
			}
			*p.dst = t
		}
	}
	opts.Currency = firstQuery(q, "currency")
	for _, nv := range q["name"] {
		i := strings.Index(nv, ":")
		if i < 0 {
			return opts, errors.New("invalid name mapping: want <account>:<display>")
		}
		if opts.AccountNames == nil {
			opts.AccountNames = map[ledger.AccountID]string{}
		}
		opts.AccountNames[ledger.AccountID(nv[:i])] = nv[i+1:]
	}
	return opts, nil
}

// handleAccountingXeroExport implements GET /exports/accounting/xero
// (LG-184): the Xero bank-statement CSV for one account (see
// ledger.ExportAccounting). Query parameters: account (required),
// since/until (optional, RFC 3339), currency (optional ISO 4217
// filter), name (repeatable <account>:<display> mappings). The export
// is read-only: no version bump, no audit event. The per-currency
// summary rides the X-Accounting-Summary response header; the file
// itself stays import-clean. Error mapping: missing/invalid
// parameters are 400.
func (s *server) handleAccountingXeroExport(w http.ResponseWriter, r *http.Request) {
	s.metrics.XeroExports.Add(1)
	opts, err := accountingExportQuery(r.URL.Query())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid query: " + err.Error()})
		return
	}
	opts.Format = ledger.AccountingXero
	exp, err := s.ledgerFor(r).ExportAccounting(opts)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("X-Accounting-Summary", ledger.AccountingSummaryHeader(exp.Summary))
	w.WriteHeader(http.StatusOK)
	w.Write(exp.Content)
}

// handleAccountingQuickBooksExport implements
// GET /exports/accounting/quickbooks (LG-184): the QuickBooks
// general-journal IIF for the journal (see ledger.ExportAccounting).
// Query parameters: account (optional entry filter), since/until
// (optional, RFC 3339), currency (optional ISO 4217 filter), name
// (repeatable <account>:<display> mappings). The export is read-only:
// no version bump, no audit event. Error mapping: missing/invalid
// parameters are 400.
func (s *server) handleAccountingQuickBooksExport(w http.ResponseWriter, r *http.Request) {
	s.metrics.QuickBooksExports.Add(1)
	opts, err := accountingExportQuery(r.URL.Query())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid query: " + err.Error()})
		return
	}
	opts.Format = ledger.AccountingQuickBooks
	exp, err := s.ledgerFor(r).ExportAccounting(opts)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Accounting-Summary", ledger.AccountingSummaryHeader(exp.Summary))
	w.WriteHeader(http.StatusOK)
	w.Write(exp.Content)
}

// handlePacs009Export implements GET /exports/pacs009 (LG-172): an
// ISO 20022 pacs.009.001.06 FinancialInstitutionCreditTransfer for one
// posted transfer (see ledger.ExportPacs009). Query parameters:
// transfer (required, the transfer ID), sttlm_mtd (optional, one of
// INDA/INGA/COVE/CLRG, default INDA), chrgs_br (optional, one of
// DEBT/CRED/SHAR/SLEV, default SLEV). The export is read-only: no
// version bump, no audit event. Error mapping: a missing transfer
// parameter or an unknown settlement method / charges bearer is a
// 400; an unknown transfer ID is a 404; a cross-currency transfer is
// a 422.
func (s *server) handlePacs009Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs009Exports.Add(1)
	id := r.URL.Query().Get("transfer")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPacs009(id, ledger.Pacs009Options{
		SettlementMethod: r.URL.Query().Get("sttlm_mtd"),
		ChargesBearer:    r.URL.Query().Get("chrgs_br"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrTransferNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrPacs009FXTransfer):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrPacs009InvalidSettlementMethod),
			errors.Is(err, ledger.ErrPacs009InvalidChargesBearer):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePacs007Export implements GET /exports/pacs007 (LG-375): an
// ISO 20022 pacs.007.001.02 FIToFIPaymentReversal for one settled
// payout (see ledger.ExportPacs007). Query parameters: uetr
// (required, the gpi UETR of the settled payout), reason (required,
// one of DUPL/AM09/FRAD/CUST). The export is read-only: no version
// bump, no audit event. Error mapping: a missing uetr or reason, or
// a reason outside the admitted vocabulary, is a 400; an unknown
// UETR is a 404; a payout that is not settled is a 422.
func (s *server) handlePacs007Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs007Exports.Add(1)
	uetr := r.URL.Query().Get("uetr")
	if uetr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uetr is required"})
		return
	}
	reason := r.URL.Query().Get("reason")
	if reason == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPacs007(uetr, reason)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrPacs007UnknownUETR):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrPacs007NotSettled):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrPacs007ReasonRequired),
			errors.Is(err, ledger.ErrPacs007InvalidReason):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePacs003Export implements GET /exports/pacs003 (LG-201): an
// ISO 20022 pacs.003.001.08 FIToFICstmrDrctDbt customer direct debit
// for one posted transfer (see ledger.ExportPacs003). Query
// parameters: transfer (required, the transfer ID), dbtr_agt
// (required, the debtor agent reference), cdtr_agt (required, the
// creditor agent reference), mndt_id (required, the mandate ID),
// mndt_dt (optional, the mandate signature date, YYYY-MM-DD),
// dbtr_nm / cdtr_nm (optional customer names), cdtr_schme_id
// (optional creditor scheme identifier). The export is read-only: no
// version bump, no audit event. Error mapping: a missing transfer,
// agent, or mandate parameter, or a malformed mandate date, is a 400;
// an unknown transfer ID is a 404; a cross-currency transfer is a
// 422.
func (s *server) handlePacs003Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pacs003Exports.Add(1)
	id := r.URL.Query().Get("transfer")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPacs003(id, ledger.Pacs003Options{
		DebtorAgent:          r.URL.Query().Get("dbtr_agt"),
		CreditorAgent:        r.URL.Query().Get("cdtr_agt"),
		MandateID:            r.URL.Query().Get("mndt_id"),
		MandateSignatureDate: r.URL.Query().Get("mndt_dt"),
		DebtorName:           r.URL.Query().Get("dbtr_nm"),
		CreditorName:         r.URL.Query().Get("cdtr_nm"),
		CreditorSchemeID:     r.URL.Query().Get("cdtr_schme_id"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrTransferNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrPacs003FXTransfer):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrPacs003MissingDebtorAgent),
			errors.Is(err, ledger.ErrPacs003MissingCreditorAgent),
			errors.Is(err, ledger.ErrPacs003MissingMandate),
			errors.Is(err, ledger.ErrPacs003InvalidMandateDate):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handlePacs008Export implements GET /exports/pacs008 (LG-176): an
// ISO 20022 pacs.008.001.08 FIToFICstmrCdtTrf customer credit transfer
// for one payout (see ledger.ExportPacs008). Query parameters:
// payout (required, the payout instruction ID). The E2E Id reuses
// the payout idempotency key, the UETR rides the gpi track (LG-165),
// and the MsgId is deterministic "<payout>/pacs008". The export is
// read-only: no version bump, no journal rows, no audit event; the
// ledger_pacs008_exports_total counter is the only side effect. Error
// mapping: a missing payout parameter is a 400; an unknown payout ID
// is a 404; a payout without a gpi track, a non-USD payout, or a
// non-positive amount is a 422.
func (s *server) handlePacs008Export(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("payout")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportPacs008(id)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrPayoutNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrPacs008ExportNoGPITrack),
			errors.Is(err, ledger.ErrPacs008ExportNonUSD),
			errors.Is(err, ledger.ErrPacs008ExportNonPositiveAmount):
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleGetRepair implements GET /repairs/{id} (LG-602): returns
// one parked repair record in a {"repair": {...}} envelope so an
// operator holding a repair_id from an inbound apply error can see
// its reason_code, status, repair_count and TTL before deciding to
// POST /repairs/{id}/fix. Terminal (resubmitted/expired) records
// stay readable for reconciliation. Purely read-only: no audit
// event and no lazy expiry — a record past its TTL that has not
// been swept still reads open until SweepExpiredRepairs runs. The
// full instruction snapshot is returned, the same exposure level
// as GET /payouts/{id}. Unknown ID is 404. The API-key scope gate
// needs read:ledger for every GET, so this read is covered exactly
// like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/repairs/repair-3
func (s *server) handleGetRepair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	rec, ok := s.ledgerFor(r).GetRepair(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "repair not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repair": rec})
}

// repairFixRequest is the POST /repairs/{id}/fix body: the admitted
// field names (see ledger.RepairAndResubmit) the operator completed
// on the parked instruction snapshot.
type repairFixRequest struct {
	FixedFields map[string]string `json:"fixed_fields"`
}

// handleRepairFix implements POST /repairs/{id}/fix (LG-177): the
// operator completes fields on a parked repair record and resubmits
// the instruction through the full CreatePayout STP gate — the exact
// gate that rejected it (see ledger.RepairAndResubmit). A success
// returns 200 with the payout draft (idempotently keyed on the
// original instruction); a still-broken instruction is re-enqueued
// with the fixes retained, the reason re-derived, and the repair
// count incremented — the endpoint answers 422, never a 500, because
// "still broken" is the queue's normal operating state. Error
// mapping: an unknown repair ID is a 404; a terminal (resubmitted or
// expired) record is a 409; an unknown field name or unparseable
// amount is a 400. The operator identity comes from the
// x-ledger-actor header, like the other operator actions — it lands
// in the hash-chained repair_resubmitted audit event.
func (s *server) handleRepairFix(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req repairFixRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	payout, err := s.ledgerFor(r).RepairAndResubmit(id, req.FixedFields, ledger.ActorFromContext(actx))
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrRepairNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrRepairTerminal):
			status = http.StatusConflict
		case errors.Is(err, ledger.ErrRepairUnknownField),
			errors.Is(err, ledger.ErrRepairInvalidAmount),
			errors.Is(err, ledger.ErrRepairEmptyActor):
			status = http.StatusBadRequest
		default:
			// The resubmit still fails the STP gate: the record
			// stays open with the fixes retained and the reason
			// re-derived. That is the queue's normal operating
			// state, not a server error.
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"payout": payout})
}

// cancellationRequest is the POST /cancellations body.
type cancellationRequest struct {
	UETR       string `json:"uetr"`
	ReasonCode string `json:"reason_code"`
}

// handleRequestCancellation implements POST /cancellations (LG-168):
// opens a camt.056 cancellation for a tracked payment that was issued
// but not yet settled (see ledger.RequestPayoutCancellation). The
// camt.056.001.02 document itself is rendered by GET
// /exports/camt056. A repeat request while the cancellation is open is
// idempotent (200 with the open record); a fresh request is 201. Error
// mapping: an empty uetr or reason code is a 400; an unknown UETR is a
// 404; a settled/terminal/already-cancelled payment is a 422; an
// already-cancelled payout re-request is a 409; an unissued
// (draft/approved) payout is a 422 — CancelPayout is the pre-issue
// path. The operator identity comes from the x-ledger-actor header.
func (s *server) handleRequestCancellation(w http.ResponseWriter, r *http.Request) {
	var req cancellationRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.UETR == "" || req.ReasonCode == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uetr and reason_code are required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	_, existed := l.GetPayoutCancellation(req.UETR)
	c, err := l.RequestPayoutCancellation(req.UETR, req.ReasonCode, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrCancellationUnknownUETR):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrCancellationAlreadyCancelled):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrCancellationReasonRequired):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		}
		return
	}
	status := http.StatusCreated
	if existed {
		status = http.StatusOK
	}
	writeJSON(w, status, c)
}

// handleListCancellations implements GET /cancellations (LG-558):
// lists every payout cancellation record sorted by UETR, the
// operator inventory of camt.056 recalls — which are still
// requested awaiting the counterparty's camt.029 verdict, which were
// confirmed, which rejected. One row per UETR (the latest attempt).
// ?status=requested|confirmed|rejected narrows the list — exact,
// case-sensitive, TrimSpace'd; missing, empty, or whitespace-only
// means no filter. Any other status value is 400 naming the enum
// (never an empty list). The envelope is {"cancellations": [...]},
// empty is [], never null. Read-only: no audit event, no metrics.
// The API-key scope gate needs read:ledger for every GET, so the
// bare list is covered exactly like the other operator reads (see
// apiKeyRequiredScope). Route note: GET and POST share the literal
// /cancellations pattern under different methods, and there is no
// /cancellations/{uetr} route to collide with — single records are
// read through the camt.056 export and the payout itself.
//
//	curl -s localhost:8080/cancellations
//	curl -s 'localhost:8080/cancellations?status=requested'
func (s *server) handleListCancellations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	var cancellations []ledger.PayoutCancellation
	if status == "" {
		cancellations = s.ledgerFor(r).ListPayoutCancellations()
	} else {
		byStatus, err := s.ledgerFor(r).PayoutCancellationsByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want requested, confirmed, or rejected"})
			return
		}
		cancellations = byStatus
	}
	if cancellations == nil {
		cancellations = []ledger.PayoutCancellation{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancellations": cancellations})
}

// rfpRequest is the POST /rfp body: the creditor's request for
// payment. id is optional — when empty the server mints one
// (ledger.NewRfPID). expires_at is required (RFC 3339) and must be in
// the future; currency defaults to USD.
type rfpRequest struct {
	ID          string `json:"id"`
	Creditor    string `json:"creditor"`
	Debtor      string `json:"debtor"`
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency"`
	ExpiresAt   string `json:"expires_at"`
}

// handleCreateRfP implements POST /rfp (LG-171): the creditor issues a
// request for payment to the debtor (see ledger.CreateRfP). The call
// books nothing — the payout posts only when the debtor accepts. A
// repeat request with an existing ID is idempotent (200 with the
// original record); a fresh request is 201. Error mapping: malformed
// body or invalid fields are 400. The operator identity comes from
// the x-ledger-actor header.
func (s *server) handleCreateRfP(w http.ResponseWriter, r *http.Request) {
	var req rfpRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	id := req.ID
	if id == "" {
		id = s.ledgerFor(r).NewRfPID()
	}
	var expiresAt time.Time
	if req.ExpiresAt != "" {
		var err error
		expiresAt, err = time.Parse(time.RFC3339, req.ExpiresAt)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid expires_at: " + err.Error()})
			return
		}
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	_, existed := l.GetRfP(id)
	rec, dup, err := l.CreateRfP(actx, ledger.RfP{
		ID:          id,
		Creditor:    ledger.AccountID(req.Creditor),
		Debtor:      ledger.AccountID(req.Debtor),
		AmountCents: req.AmountCents,
		Currency:    req.Currency,
		ExpiresAt:   expiresAt,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	status := http.StatusCreated
	if existed || dup {
		status = http.StatusOK
	}
	writeJSON(w, status, rec)
}

// handleListRfPs implements GET /rfp (LG-557): lists every request
// for payment sorted by ID, the operator inventory of
// creditor-issued payment requests — which requests still await the
// debtor, which were paid, rejected, or lapsed.
// ?status=issued|paid|rejected|expired, ?creditor=, ?debtor=, and
// ?currency= narrow the list — exact, case-sensitive, no currency
// normalization, TrimSpace'd; missing, empty, or whitespace-only
// means no filter. The status filter runs over effective statuses,
// so a lapsed-but-unswept issued request matches ?status=expired,
// never ?status=issued; any other status value is 400 naming the
// enum (never an empty list), while an unknown creditor, debtor, or
// lowercase currency is an empty list, never 400. Present filters
// compose as an intersection by RfP ID, ID order kept. The envelope
// is {"rfps": [...]}, empty is [], never null. The read never
// sweeps: the stored record keeps its issued status (and no audit
// event lands) until the ExpireRfPs sweep marks it. Read-only
// otherwise: no audit event, no metrics. The API-key scope gate
// needs read:ledger for every GET, so the bare list is covered
// exactly like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/rfp
//	curl -s 'localhost:8080/rfp?status=issued&debtor=cust-42'
func (s *server) handleListRfPs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	// Each present filter contributes one ID-ordered list; the answer
	// is their intersection by RfP ID, in the first list's order (the
	// mandate four-filter composition precedent). The status list
	// already carries the lazy-expiry normalization, so the
	// intersection filters on the effective status.
	var lists [][]ledger.RfP
	if status := strings.TrimSpace(q.Get("status")); status != "" {
		byStatus, err := s.ledgerFor(r).ListRfPsByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want issued, paid, rejected, or expired"})
			return
		}
		lists = append(lists, byStatus)
	}
	if creditor := strings.TrimSpace(q.Get("creditor")); creditor != "" {
		lists = append(lists, s.ledgerFor(r).ListRfPsByCreditor(creditor))
	}
	if debtor := strings.TrimSpace(q.Get("debtor")); debtor != "" {
		lists = append(lists, s.ledgerFor(r).ListRfPsByDebtor(debtor))
	}
	if currency := strings.TrimSpace(q.Get("currency")); currency != "" {
		lists = append(lists, s.ledgerFor(r).ListRfPsByCurrency(currency))
	}
	var rfps []ledger.RfP
	if len(lists) == 0 {
		rfps = s.ledgerFor(r).ListRfPs()
	} else {
		rfps = lists[0]
		for _, other := range lists[1:] {
			keep := make(map[string]struct{}, len(other))
			for _, rec := range other {
				keep[rec.ID] = struct{}{}
			}
			next := make([]ledger.RfP, 0, len(rfps))
			for _, rec := range rfps {
				if _, ok := keep[rec.ID]; ok {
					next = append(next, rec)
				}
			}
			rfps = next
		}
	}
	if rfps == nil {
		rfps = []ledger.RfP{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rfps": rfps})
}

// handleAcceptRfP implements POST /rfp/{id}/accept (LG-171): the
// debtor accepts the request, atomically authorizing and posting the
// payout transfer debtor -> creditor (see ledger.AcceptRfP).
// Re-accepting a paid RfP replays the original receipt. Error mapping:
// an unknown ID is 404; an expired or non-issued RfP is 422; a payout
// blocked by account risk gates maps like POST /transfers (frozen ->
// 403, overdraft/limit/period -> 422).
func (s *server) handleAcceptRfP(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rfp id is required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	receipt, err := s.ledgerFor(r).AcceptRfP(actx, id, ledger.ActorFromContext(actx))
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrRfPNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrRfPExpired),
			errors.Is(err, ledger.ErrRfPNotIssued):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, ledger.ErrAccountFrozen),
			errors.Is(err, ledger.ErrAccountClosed),
			errors.Is(err, ledger.ErrAccountSuspended):
			status = http.StatusForbidden
		case errors.Is(err, ledger.ErrAccountOverdraft),
			errors.Is(err, ledger.ErrDailyLimitExceeded),
			errors.Is(err, ledger.ErrPeriodClosed),
			errors.Is(err, ledger.ErrBudgetExceeded),
			errors.Is(err, ledger.ErrAccountDenied):
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}

// handleRejectRfP implements POST /rfp/{id}/reject (LG-171): the
// debtor refuses the request (see ledger.RejectRfP). Error mapping: an
// unknown ID is 404; an expired or non-issued RfP is 422.
func (s *server) handleRejectRfP(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rfp id is required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	rec, err := s.ledgerFor(r).RejectRfP(actx, id, ledger.ActorFromContext(actx))
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrRfPNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ledger.ErrRfPExpired),
			errors.Is(err, ledger.ErrRfPNotIssued):
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// handleCAMT056Export implements GET /exports/camt056 (LG-168): the
// ISO 20022 camt.056.001.02 FI-to-FI cancellation request document for
// the open cancellation of one tracked payment (see
// ledger.ExportCancellationRequest). Query parameter: uetr
// (required). Read-only. Error mapping: a missing uetr is a 400; an
// unknown UETR or a UETR with no open (requested) cancellation is a
// 404.
func (s *server) handleCAMT056Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT056Exports.Add(1)
	uetr := r.URL.Query().Get("uetr")
	if uetr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uetr is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportCancellationRequest(uetr)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrNoOpenCancellation) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleCAMT055Export implements GET /exports/camt055 (LG-389): the
// ISO 20022 camt.055.001.01 customer payment cancellation request
// document for the open cancellation of one tracked payment (see
// ledger.ExportCAMT055) — the customer-side counterpart of the
// FI-to-FI camt.056 (see handleCAMT056Export): same open record,
// the message the originator sends to its bank. Query parameter:
// uetr (required). Read-only. Error mapping: a missing uetr is a
// 400; an unknown UETR or a UETR with no open (requested)
// cancellation is a 404.
func (s *server) handleCAMT055Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT055Exports.Add(1)
	uetr := r.URL.Query().Get("uetr")
	if uetr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uetr is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportCAMT055(uetr)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrNoOpenCancellation) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleCAMT029Apply implements POST /exports/camt029/apply (LG-168):
// applies a counterparty's ISO 20022 camt.029.001.03 FI-to-FI
// cancellation status report to the open cancellation it resolves
// (see ledger.ApplyCAMT029Report). The body is the raw camt.029 XML;
// ACCR confirms (the payout is marked cancelled), RJCR rejects with
// the bank's reason code in the audit event. Re-applying a report is
// idempotent. Error mapping: a malformed report is a 400; an unknown
// UETR or a UETR with no open cancellation is a 404; a conflicting
// resolution is a 422. The operator identity comes from the
// x-ledger-actor header.
func (s *server) handleCAMT029Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT029Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	report, err := ledger.ParseCAMT029(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	c, err := s.ledgerFor(r).ApplyCAMT029Report(report, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrCancellationUnknownUETR),
			errors.Is(err, ledger.ErrNoOpenCancellation):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrCancellationAlreadyResolved):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/camt029/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying camt.029 report failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// handleCAMT056Apply implements POST /exports/camt056/apply (LG-414):
// applies a counterparty bank's ISO 20022 camt.056.001.08 FI-to-FI
// cancellation request to the tracked payment it names (see
// ledger.ApplyCAMT056Request): the bank asks to recall an
// issued-but-unsettled payout. The body is the raw camt.056 XML;
// the request's OrgnlUETR selects the payment and its CxlRsn reason
// code is recorded. An open cancellation is returned unchanged (a
// re-sent request is an idempotent no-op); the counterparty's later
// camt.029 report resolves it through the existing
// ApplyCAMT029Report path. Error mapping: a malformed request is a
// 400; an unknown UETR is a 404; a settled or terminal track, an
// already-cancelled payout, an unissued payout, or a missing reason
// code is a 422 (the request is well-formed but the payment cannot
// be recalled). The operator identity comes from the x-ledger-actor
// header, like the other operator actions.
func (s *server) handleCAMT056Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT056Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	req, err := ledger.ParseCAMT056(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	c, err := s.ledgerFor(r).ApplyCAMT056Request(req, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrCancellationUnknownUETR):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrCancellationSettled),
			errors.Is(err, ledger.ErrCancellationTerminal),
			errors.Is(err, ledger.ErrCancellationAlreadyCancelled),
			errors.Is(err, ledger.ErrCancellationNotIssued),
			errors.Is(err, ledger.ErrCancellationReasonRequired):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/camt056/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying camt.056 request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// handleCamt026Apply implements POST /exports/camt026/apply (LG-417):
// applies a counterparty bank's ISO 20022 camt.026.001.07 Unable to
// Apply report to the tracked instruction it names (see
// ledger.ApplyCAMT026): the bank says it cannot execute or reconcile
// the instruction, and the ledger records that fact — the report's
// UETR or EndToEndId selects the payout, transfer, or RfP, and its
// reason code rides the audit event. No money moves: a report about
// an already-terminal instruction is recorded and flagged terminal,
// never revived. The body is the raw camt.026 XML; re-applying a
// report is idempotent under its Assgnmt Id. Error mapping: a
// malformed report is a 400; an unknown reference, or two
// references that disagree, is a 404; a MsgId reused for a different
// report is a 422. The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handleCamt026Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT026Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	rep, err := ledger.ParseCAMT026(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	res, err := s.ledgerFor(r).ApplyCAMT026(rep, ledger.ActorFromContext(actx))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrCAMT026UnknownReference):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrCAMT026MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			log.Printf("ledger-api-go: POST /exports/camt026/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying camt.026 report failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// camt026ExportRequest is the JSON body of POST /exports/camt026:
// the instruction reference (a UETR or an EndToEndId), the
// justification arm, and the reason — the coded reason code and
// free text, the investigation case, and the envelope names. The
// MsgId is derived, never supplied: "CAMT026-" plus the first 10
// lowercase hex of the SHA-256 of the resolved instruction and the
// reason (see ledger.ExportCAMT026).
type camt026ExportRequest struct {
	Reference     string `json:"reference"`
	Justification string `json:"justification"`
	ReasonCode    string `json:"reason_code,omitempty"`
	ReasonInfo    string `json:"reason_info,omitempty"`
	CaseID        string `json:"case_id,omitempty"`
	Assignor      string `json:"assignor,omitempty"`
	Assignee      string `json:"assignee,omitempty"`
}

// handleCamt026Export implements POST /exports/camt026 (LG-461): an
// ISO 20022 camt.026.001.07 Unable to Apply report about a tracked
// instruction the ledger cannot execute or reconcile (see
// ledger.ExportCAMT026). The JSON body names the instruction by its
// UETR or EndToEndId and the reason; the body is strictly decoded
// (unknown fields fail fast). Rendering is read-only: no journal
// entry, no payout status change, no gpi advance, no version bump
// — only the camt026_unable_to_apply_exported audit event lands.
// Error mapping: a malformed body or any invalid field is a 400,
// with the ledger sentinel errors passed through as-is; an unknown
// reference is a 404; a MsgId reused for different terms is a 422.
// The operator identity comes from the x-ledger-actor header, like
// the other operator actions.
func (s *server) handleCamt026Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT026Exports.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req camt026ExportRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	res, err := l.ExportCAMT026(req.Reference, ledger.CAMT026ExportOptions{
		Justification: ledger.CAMT026Justification(req.Justification),
		ReasonCode:    req.ReasonCode,
		ReasonInfo:    req.ReasonInfo,
		CaseID:        req.CaseID,
		Assignor:      req.Assignor,
		Assignee:      req.Assignee,
	}, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrCAMT026UnknownReference):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrCAMT026MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrCAMT026Export):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/camt026: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "exporting camt.026 report failed"})
		}
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(res.Message))
}

// handleCamt055Apply implements POST /exports/camt055/apply (LG-419):
// applies a customer's ISO 20022 camt.055.001.01 CustomerPayment
// CancellationRequest to the tracked payment it names (see
// ledger.ApplyCAMT055): the customer asks to recall an
// issued-but-unsettled payout, and the ledger opens the same
// PayoutCancellation record the outbound flow opens — only the
// cancellation opens, no payout status move, no money moved; the
// counterparty's later camt.029 report resolves it through the
// existing ApplyCAMT029Report path. The body is the raw camt.055
// XML; the request's OrgnlUETR selects the payment (OrgnlInstrId
// is the backup reference, and the two must agree), its CxlId is
// the replay key, and its CxlRsnInf reason code is recorded with
// RequestedBy naming the customer (Assgnr). Error mapping: a
// malformed request is a 400; an unknown UETR is a 404; a settled
// or terminal track, an already-cancelled payout, an unissued
// payout, a missing reason code, or a disagreeing reference is a
// 422. Fail-closed refusals — parse and apply alike — park in the
// repair queue when the document names an instruction, and the
// error body carries the repair record ID. The operator identity
// comes from the x-ledger-actor header, like the other operator
// actions.
func (s *server) handleCamt055Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Camt055Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseCAMT055(body)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := s.ledgerFor(r).ParkCAMT055Unparsed(body, actor); parkErr != nil {
			log.Printf("ledger-api-go: POST /exports/camt055/apply: repair parking failed: %v", parkErr)
		} else if repairID != "" {
			errBody["repair_id"] = repairID
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	res, err := s.ledgerFor(r).ApplyCAMT055(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrCancellationUnknownUETR):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrCancellationSettled),
			errors.Is(err, ledger.ErrCancellationTerminal),
			errors.Is(err, ledger.ErrCancellationAlreadyCancelled),
			errors.Is(err, ledger.ErrCancellationNotIssued),
			errors.Is(err, ledger.ErrCancellationReasonRequired),
			errors.Is(err, ledger.ErrInvalidCAMT055):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/camt055/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying camt.055 request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res.Cancellation)
}

// handleCamt057Apply implements POST /exports/camt057/apply (LG-420):
// applies a counterparty's ISO 20022 camt.057.001.07 notification to
// receive to the ledger — the inbound half of the camt.057 lifecycle,
// the mirror of the outbound export (GET /exports/camt057, LG-403).
// The body is the raw camt.057 XML; the notification's Acct selects
// the account to be credited (a registered IBAN, else the Othr/Id
// account ID — never a fabricated BIC), its GrpHdr MsgId is the
// replay key, and its TtlAmt/XpctdValDt/Dbtr are recorded with the
// applying operator. Only the forecast registers: no journal rows,
// no version bump, no money moved — the registered receipt counts
// as the fifth intraday-liquidity source on its expected value date
// (see ledger.ApplyCAMT057). Error mapping: a malformed document
// is a 400; an unknown Acct is a 404; a MsgId reused for a
// different notification is a 422. Fail-closed refusals — parse and
// apply alike — park in the repair queue when the document names a
// notification, and the error body carries the repair record ID.
// The operator identity comes from the x-ledger-actor header, like
// the other operator actions.
func (s *server) handleCamt057Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Camt057Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	n, err := ledger.ParseCAMT057(body)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := l.ParkCAMT057Unparsed(body, actor); parkErr != nil {
			log.Printf("ledger-api-go: POST /exports/camt057/apply: repair parking failed: %v", parkErr)
		} else if repairID != "" {
			errBody["repair_id"] = repairID
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	res, err := l.ApplyCAMT057(n, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrCAMT057UnknownAccount):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrCAMT057MsgIDConflict),
			errors.Is(err, ledger.ErrInvalidCAMT057):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/camt057/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying camt.057 notification failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleCamt058Apply implements POST /exports/camt058/apply (LG-421):
// applies a counterparty's ISO 20022 camt.058.001.08 notification
// to receive cancellation advice to the ledger — the inbound half
// of the camt.058 lifecycle, the mirror of the outbound export
// (GET /exports/camt058, LG-404). The body is the raw camt.058
// XML; its OrgnlMsgId names the camt.057 notification LG-420
// registered, its OrgnlNtfctnId must agree with that receipt's
// NotificationID, and its CxlRsn/Rsn/Prtry reason is carried
// verbatim. Only the forecast changes: the stored receipt is
// marked cancelled, no journal rows, no version bump, no money
// moved — the cancelled notification stops counting as the fifth
// intraday-liquidity source (see ledger.ApplyCAMT058). Error
// mapping: a malformed document is a 400; an unknown original
// notification is a 404; a MsgId reused for a different original,
// or an OrgnlNtfctnId disagreeing with the stored receipt, is a
// 422. Fail-closed refusals — parse and apply alike — park in
// the repair queue when the document names an advice, and the
// error body carries the repair record ID. The operator identity
// comes from the x-ledger-actor header, like the other operator
// actions.
func (s *server) handleCamt058Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Camt058Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParseCAMT058(body)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := l.ParkCAMT058Unparsed(body, actor); parkErr != nil {
			log.Printf("ledger-api-go: POST /exports/camt058/apply: repair parking failed: %v", parkErr)
		} else if repairID != "" {
			errBody["repair_id"] = repairID
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	res, err := l.ApplyCAMT058(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrCAMT058UnknownNotification):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrCAMT058MsgIDConflict),
			errors.Is(err, ledger.ErrInvalidCAMT058):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/camt058/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying camt.058 cancellation advice failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePain013Apply implements POST /exports/pain013/apply (LG-427):
// applies a counterparty creditor's ISO 20022 pain.013.001.07
// creditor payment activation request to the ledger — the inbound
// half of the pain.013 lifecycle, the mirror of the outbound export
// (GET /exports/pain013, LG-407). The body is the raw pain.013 XML;
// its EndToEndId is the RfP's ID (the wire's natural key), its
// CdtrAcct and DbtrAcct IBANs must each name an account the ledger
// already registered an IBAN for, its InstdAmt is the amount and
// currency, and its XpryDt is the expiry. Registration reuses
// CreateRfP, so the RfP row and the rfp_issued audit event are
// exactly the operator-side ones, plus a pain013_request_received
// audit event (see ledger.ApplyPain013). Only the RfP registers:
// no journal rows, no version bump, no money moved — registration
// is not acceptance, which still goes through AcceptRfP. A MsgId
// replayed with the same terms is an idempotent no-op returning
// the stored RfP; a MsgId reused for different terms is a
// conflict. Error mapping: a malformed document is a 400; an
// unknown debtor/creditor IBAN is a 404; a MsgId reused for
// different terms is a 422; a same-party request, a non-positive
// amount, or an expiry not in the future is a 400. Fail-closed
// refusals — parse and apply alike — park in the repair queue
// when the document names a request, and the error body carries
// the repair record ID. The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handlePain013Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain013Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParsePain013(body)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := l.ParkPain013Unparsed(body, actor); parkErr != nil {
			log.Printf("ledger-api-go: POST /exports/pain013/apply: repair parking failed: %v", parkErr)
		} else if repairID != "" {
			errBody["repair_id"] = repairID
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	res, err := l.ApplyPain013(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrPain013UnknownAccount):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrPain013MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrRfPSameParty),
			errors.Is(err, ledger.ErrRfPNonPositiveAmount),
			errors.Is(err, ledger.ErrRfPExpiryNotFuture),
			errors.Is(err, ledger.ErrRfPExpiryRequired),
			errors.Is(err, ledger.ErrEmptyRfPID),
			errors.Is(err, ledger.ErrRfPIDWhitespace),
			errors.Is(err, ledger.ErrEmptyRfPCreditor),
			errors.Is(err, ledger.ErrEmptyRfPDebtor),
			errors.Is(err, ledger.ErrInvalidPain013),
			errors.Is(err, ledger.ErrInvalidCurrency):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pain013/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.013 request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePain009Apply implements POST /exports/pain009/apply (LG-422):
// applies a counterparty creditor's ISO 20022 pain.009.001.02
// mandate initiation request to the ledger — the inbound half of
// the pain.009 lifecycle, the mirror of the outbound export (GET
// /exports/pain009, LG-199). The body is the raw pain.009 XML; the
// request's MndtId is the mandate's identity, its DbtrAcct and
// CdtrAcct IBANs must each name an account the ledger already
// registered an IBAN for, and its ToDt is the mandate's end — an
// authorization without an end is refused at creation. The wire
// carries no per-debit cap and no frequency, so the operator
// supplies them as local policy in the query parameters
// (max_amount_cents, required, > 0; frequency, required, one of
// per-day/per-week/per-month) — they are never invented from the
// wire, and the mandate is booked in the ledger's default
// currency, the wire carrying no currency either. Registration
// reuses CreateMandate, so the mandate row, the mandate_created
// audit event, and the MandateCreated outbox envelope are exactly
// the operator-side ones, plus a pain009_mandate_registered audit
// event (see ledger.ApplyPain009). Only the mandate registers:
// no collection, no pain.008, no journal rows, no version bump,
// no money moved. A MndtId replayed with the same terms is an
// idempotent no-op returning the stored mandate; different terms
// under the same MndtId are a conflict. Error mapping: a malformed
// document is a 400; missing or invalid policy parameters are a
// 400; an unknown debtor/creditor IBAN is a 404; a MndtId reused
// for different terms is a 422. Fail-closed refusals — parse and
// apply alike — park in the repair queue when the document names
// a request, and the error body carries the repair record ID. The
// operator identity comes from the x-ledger-actor header, like the
// other operator actions.
func (s *server) handlePain009Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain009Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParsePain009(body)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := l.ParkPain009Unparsed(body, actor); parkErr != nil {
			log.Printf("ledger-api-go: POST /exports/pain009/apply: repair parking failed: %v", parkErr)
		} else if repairID != "" {
			errBody["repair_id"] = repairID
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	q := r.URL.Query()
	maxStr, freq := q.Get("max_amount_cents"), q.Get("frequency")
	if maxStr == "" || freq == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "max_amount_cents and frequency are required"})
		return
	}
	maxAmount, err := strconv.ParseInt(maxStr, 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "max_amount_cents must be an integer: " + err.Error()})
		return
	}
	res, err := l.ApplyPain009(req, ledger.Pain009Policy{MaxAmountCents: maxAmount, Frequency: freq}, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrPain009UnknownAccount):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrMandateIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrMandateNonPositiveMaxAmount),
			errors.Is(err, ledger.ErrInvalidMandateFrequency),
			errors.Is(err, ledger.ErrMandateInvalidWindow),
			errors.Is(err, ledger.ErrMandateSameParty),
			errors.Is(err, ledger.ErrInvalidPain009):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pain009/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.009 mandate initiation request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePain007Apply implements POST /exports/pain007/apply (LG-424):
// applies a counterparty customer's ISO 20022 pain.007.001.02
// customer payment cancellation request to the ledger — the inbound
// half of the pain.007 lifecycle, the mirror of the outbound export
// (GET /exports/pain007, LG-401). The body is the raw pain.007 XML;
// its OrgnlEndToEndId names the original transfer, its OrgnlTxRef
// amount must equal that transfer's amount, and its CxlStsRsnInf
// reason must be one of DUPL/AM09/FRAD/CUST when stated. Applying
// reverses the transfer's principal journal entry through
// ReverseEntryWithMetadata, keyed on the request's GrpHdr MsgId, so
// a re-sent request is an idempotent no-op returning the stored
// reversal — and a transfer the operator already reversed is a
// no-op the same way. A full reversal is the only semantics: the
// OrgnlTxRef amount is the original amount, not a cancellation
// amount, so there is no partial cancellation. Error mapping: a
// malformed document is a 400; an unknown original transfer is a
// 404; an amount that does not match the original is a 422; a
// pending-review original or an already-reversed one (partial
// outstanding) is a 409; frozen/closed/suspended accounts are a
// 403; the reversal's other risk gates (overdraft, daily limit,
// velocity, period) are a 422. Fail-closed refusals — parse and
// apply alike — park in the repair queue when the document names
// a request, and the error body carries the repair record ID. The
// operator identity comes from the x-ledger-actor header, like the
// other operator actions.
func (s *server) handlePain007Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain007Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParsePain007(body)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if repairID, parkErr := l.ParkPain007Unparsed(body, actor); parkErr != nil {
			log.Printf("ledger-api-go: POST /exports/pain007/apply: repair parking failed: %v", parkErr)
		} else if repairID != "" {
			errBody["repair_id"] = repairID
		}
		writeJSON(w, http.StatusBadRequest, errBody)
		return
	}
	res, err := l.ApplyPain007(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		if res.RepairID != "" {
			errBody["repair_id"] = res.RepairID
		}
		switch {
		case errors.Is(err, ledger.ErrPain007UnknownOriginal):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrPain007AmountMismatch):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidPain007):
			writeJSON(w, http.StatusBadRequest, errBody)
		case errors.Is(err, ledger.ErrAlreadyReversed),
			errors.Is(err, ledger.ErrReversalOfPendingReview):
			writeJSON(w, http.StatusConflict, errBody)
		case errors.Is(err, ledger.ErrAccountClosed),
			errors.Is(err, ledger.ErrAccountFrozen),
			errors.Is(err, ledger.ErrAccountSuspended):
			writeJSON(w, http.StatusForbidden, errBody)
		case errors.Is(err, ledger.ErrAccountOverdraft),
			errors.Is(err, ledger.ErrCreditLimitExceeded),
			errors.Is(err, ledger.ErrInsufficientCollateral),
			errors.Is(err, ledger.ErrDailyLimitExceeded),
			errors.Is(err, ledger.ErrVelocityLimitExceeded),
			errors.Is(err, ledger.ErrBudgetExceeded),
			errors.Is(err, ledger.ErrPeriodClosed):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pain007/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.007 cancellation request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePain010Apply implements POST /exports/pain010/apply (LG-425):
// applies a counterparty creditor's ISO 20022 pain.010.001.02
// mandate amendment request to the ledger — the inbound half of
// the pain.010 lifecycle, the mirror of the outbound export (GET
// /exports/pain010, LG-207). The body is the raw pain.010 XML;
// its OrgnlMndt names the mandate, its AmdmntInf carries the
// changed fields (creditor/debtor IBANs, MaxAmt with its Ccy,
// Frqcy) and the effective date FrDt. Each changed field routes
// through the existing per-field amend entry — payee, payer, cap,
// currency, frequency — so each move carries that entry's gates
// and audit event, plus one pain010_amendment_applied event for
// the request itself. The effective date is the takeover point,
// not a mandate field: the wire carries no validity-window change.
// A re-sent MsgId with the same terms is an idempotent no-op
// returning the current mandate; a MsgId reused for different
// terms is a conflict. Error mapping: a malformed document, an
// empty amendment, a missing effective date, or an invalid field
// is a 400; an unknown mandate or an unknown IBAN account is a
// 404; a non-active mandate or a MsgId reused for different terms
// is a 422. The operator identity comes from the x-ledger-actor
// header, like the other operator actions.
func (s *server) handlePain010Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain010Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParsePain010(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyPain010(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound),
			errors.Is(err, ledger.ErrPain010UnknownAccount):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrMandateNotActive),
			errors.Is(err, ledger.ErrMandateExpired),
			errors.Is(err, ledger.ErrPain010MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidPain010),
			errors.Is(err, ledger.ErrPain010NoAmendment),
			errors.Is(err, ledger.ErrPain010EffectiveDateRequired),
			errors.Is(err, ledger.ErrMandateNonPositiveMaxAmount),
			errors.Is(err, ledger.ErrInvalidMandateFrequency),
			errors.Is(err, ledger.ErrMandateSameParty),
			errors.Is(err, ledger.ErrInvalidIBAN),
			errors.Is(err, ledger.ErrInvalidCurrency):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pain010/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.010 amendment request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePain011Apply implements POST /exports/pain011/apply (LG-426):
// applies a counterparty creditor's ISO 20022 pain.011.001.03
// mandate cancellation request to the ledger — the inbound half of
// the pain.011 lifecycle, the mirror of the outbound export (GET
// /exports/pain011, LG-402). The body is the raw pain.011 XML;
// its OrgnlMndt names the mandate, its optional CxlRsn carries the
// reason verbatim. The mandate is cancelled through the existing
// CancelMandate entry — active and suspended mandates can both be
// cancelled, a suspended mandate still exists at the bank — plus
// one pain011_cancellation_applied event for the request itself.
// A re-sent MsgId with the same terms is an idempotent no-op
// returning the current mandate; a MsgId reused for different
// terms is a conflict. Error mapping: a malformed document is a
// 400; an unknown mandate is a 404; a cancelled or expired
// mandate or a MsgId reused for different terms is a 422. The
// operator identity comes from the x-ledger-actor header, like
// the other operator actions.
func (s *server) handlePain011Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain011Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParsePain011(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyPain011(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrMandateNotActive),
			errors.Is(err, ledger.ErrMandateExpired),
			errors.Is(err, ledger.ErrPain011MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidPain011):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pain011/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.011 cancellation request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePain017Apply implements POST /exports/pain017/apply (LG-437):
// answers a counterparty creditor's ISO 20022 pain.017.001.03
// mandate copy request against the ledger — the inbound half of
// the pain.017 lifecycle, the mirror of the outbound export (GET
// /exports/pain017, LG-433). The body is the raw pain.017 XML;
// its OrgnlMndt names the mandate, its optional MndtSts carries
// the requester's view of the mandate's status. The copy is
// served through the existing GetMandate view — active, suspended,
// cancelled, and expired mandates are all servable, with no state
// gate — plus one pain017_copy_served event for the request
// itself. A carried MndtSts must agree with the mandate's
// effective status, or the request is refused as a stale view. A
// re-sent MsgId with the same terms is an idempotent no-op
// returning the current copy; a MsgId reused for different terms
// is a conflict. Error mapping: a malformed document is a 400;
// an unknown mandate is a 404; a stale status view or a MsgId
// reused for different terms is a 422. The operator identity
// comes from the x-ledger-actor header, like the other operator
// actions.
func (s *server) handlePain017Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain017Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParsePain017(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyPain017(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrPain017MsgIDConflict),
			errors.Is(err, ledger.ErrPain017StaleStatusView):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidPain017):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pain017/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.017 copy request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePain018Apply implements POST /exports/pain018/apply (LG-436):
// applies a counterparty creditor's ISO 20022 pain.018.001.03
// mandate suspension request to the ledger — the inbound half of
// the pain.018 lifecycle, the mirror of the outbound export (GET
// /exports/pain018, LG-432). The body is the raw pain.018 XML;
// its OrgnlMndt names the mandate, its SspnsnRsn carries the
// reason verbatim (required: SspnsnRsn is [1..1]). The mandate is
// suspended through the existing SuspendMandate entry — only an
// active mandate can be suspended — plus one
// pain018_suspension_applied event for the request itself. A
// re-sent MsgId with the same terms is an idempotent no-op
// returning the current mandate; a MsgId reused for different
// terms is a conflict. Error mapping: a malformed document or a
// missing reason is a 400; an unknown mandate is a 404; a
// suspended, cancelled, or expired mandate or a MsgId reused for
// different terms is a 422. The operator identity comes from the
// x-ledger-actor header, like the other operator actions.
func (s *server) handlePain018Apply(w http.ResponseWriter, r *http.Request) {
	s.metrics.Pain018Applies.Add(1)
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading request body: " + err.Error()})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	actor := ledger.ActorFromContext(actx)
	req, err := ledger.ParsePain018(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := l.ApplyPain018(req, actor)
	if err != nil {
		errBody := map[string]string{"error": err.Error()}
		switch {
		case errors.Is(err, ledger.ErrMandateNotFound):
			writeJSON(w, http.StatusNotFound, errBody)
		case errors.Is(err, ledger.ErrMandateNotActive),
			errors.Is(err, ledger.ErrMandateExpired),
			errors.Is(err, ledger.ErrPain018MsgIDConflict):
			writeJSON(w, http.StatusUnprocessableEntity, errBody)
		case errors.Is(err, ledger.ErrInvalidPain018):
			writeJSON(w, http.StatusBadRequest, errBody)
		default:
			log.Printf("ledger-api-go: POST /exports/pain018/apply: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "applying pain.018 suspension request failed"})
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleCAMT029Export implements GET /exports/camt029 (LG-174): the
// ISO 20022 camt.029.001.03 FI-to-FI cancellation status report for
// the resolved cancellation of one tracked payment (see
// ledger.ExportCAMT029Resolution). Query parameter: cancellation
// (required, the gpi UETR). Read-only: the document mirrors the
// resolution already recorded — nothing is written. Error mapping: a
// missing cancellation is a 400; an unknown UETR or a UETR with no
// recorded resolution is a 404.
func (s *server) handleCAMT029Export(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT029Exports.Add(1)
	uetr := r.URL.Query().Get("cancellation")
	if uetr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cancellation is required"})
		return
	}
	doc, err := s.ledgerFor(r).ExportCAMT029Resolution(uetr)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ledger.ErrNoOpenCancellation) || errors.Is(err, ledger.ErrCancellationUnresolved) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(doc)
}

// handleStatement implements GET /accounts/{id}/statement: a JSON
// account statement for the half-open window [from, to) (see
// ledger.GenerateStatement). Query parameters: from / to (optional
// RFC 3339 timestamps; omitted from defaults to the first day of the
// current UTC month at 00:00, omitted to defaults to now). A malformed
// timestamp or an inverted window (from after to) is a 400, fail-fast.
// The response carries account, period{from,to}, opening_balances[],
// closing_balances[] (per currency), entries[] (effective journal rows
// in (CreatedAt, ID) order — pending-review rows are journaled but not
// effective, so the statement excludes them like the OFX export does),
// fee_summary[] (per-currency transfer-fee rollup), event_summary
// (freeze transitions, dual-control reviews, overdraft-protection
// state), generated_at, and the ledger version read at. There is no
// special auth, like the /ofx export and the other read-only account
// endpoints. The statement is a pure query: it bumps no version and
// leaves no trace.
func (s *server) handleStatement(w http.ResponseWriter, r *http.Request) {
	s.metrics.StatementQueries.Add(1)
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account, _ := s.resolveAccountRef(r, id)
	q := r.URL.Query()
	var from, to time.Time
	if raw := q.Get("from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from must be RFC 3339"})
			return
		}
		from = t
	}
	if raw := q.Get("to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must be RFC 3339"})
			return
		}
		to = t
	}
	stmt, err := s.ledgerFor(r).GenerateStatement(account, from, to)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, stmt)
}

// ofxImportRequest is the POST /ofx/import body: the ledger account the
// statement belongs to and the raw OFX document.
type ofxImportRequest struct {
	Account ledger.AccountID `json:"account"`
	OFX     string           `json:"ofx"`
}

// handleOFXImport implements POST /ofx/import: it parses an OFX 2.x bank
// statement and returns a pre-posting (draft) import report (see
// ledger.ImportOFX). Nothing is posted, no version is bumped: the
// response tells the operator what the statement claims and what the
// ledger already has. Re-importing the same document returns the
// original report with duplicate=true. A missing account, an empty
// document, a malformed document, or a statement naming a different
// account is a 400. There is no special auth, like the /ofx export
// endpoint.
func (s *server) handleOFXImport(w http.ResponseWriter, r *http.Request) {
	s.metrics.OFXImports.Add(1)
	var req ofxImportRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	if strings.TrimSpace(req.OFX) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ofx document is required"})
		return
	}
	report, err := s.ledgerFor(r).ImportOFX(req.Account, []byte(req.OFX), ledger.OFXImportOptions{})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// camt053ImportRequest is the POST /camt053/import body: the ledger
// account the statement belongs to, and the raw camt.053 XML document.
type camt053ImportRequest struct {
	Account ledger.AccountID `json:"account"`
	CAMT053 string           `json:"camt053"`
}

// handleCAMT053Import implements POST /camt053/import: it parses an
// ISO 20022 camt.053 bank statement and returns a pre-posting (draft)
// import report (see ledger.ImportCAMT053). Nothing is posted, no
// version is bumped: the response tells the operator what the
// statement claims and what the ledger already has. Re-importing the
// same document returns the original report with duplicate=true. A
// missing account, an empty document, a malformed document, or a
// statement naming a different account is a 400. There is no special
// auth, like the /ofx/import endpoint.
func (s *server) handleCAMT053Import(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT053Imports.Add(1)
	var req camt053ImportRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	if strings.TrimSpace(req.CAMT053) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "camt053 document is required"})
		return
	}
	report, err := s.ledgerFor(r).ImportCAMT053(req.Account, []byte(req.CAMT053), ledger.CAMT053ImportOptions{})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// camt052ImportRequest is the POST /camt052/import body: the ledger
// account the report belongs to, and the raw camt.052 XML document.
type camt052ImportRequest struct {
	Account ledger.AccountID `json:"account"`
	CAMT052 string           `json:"camt052"`
}

// handleCAMT052Import implements POST /camt052/import (LG-408): it
// parses an ISO 20022 camt.052 intraday account report and returns a
// pre-posting (draft) reconciliation report (see
// ledger.ImportCAMT052). Nothing is posted, no version is bumped: the
// response tells the operator what the report claims, what the ledger
// already has, and which CLBD balances disagree with the books.
// Re-importing the same document returns the original report with
// duplicate=true. A missing account, an empty document, a malformed
// document, a report with no Ntry entries, or a report naming a
// different account is a 400. There is no special auth, like the
// /camt053/import endpoint.
func (s *server) handleCAMT052Import(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT052Imports.Add(1)
	var req camt052ImportRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	if strings.TrimSpace(req.CAMT052) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "camt052 document is required"})
		return
	}
	report, err := s.ledgerFor(r).ImportCAMT052(req.Account, []byte(req.CAMT052), ledger.CAMT053ImportOptions{})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// mt941ImportRequest is the POST /mt941/import body: the ledger
// account the report belongs to, and the raw MT941 FIN text.
type mt941ImportRequest struct {
	Account ledger.AccountID `json:"account"`
	MT941   string           `json:"mt941"`
}

// handleMT941Import implements POST /mt941/import (LG-444): it
// parses a SWIFT FIN MT941 balance report and returns a pre-posting
// (draft) reconciliation report (see ledger.ImportMT941). Nothing
// is posted, no version is bumped: the response tells the operator
// what the report claims, what the ledger already has, and whether
// the :62F: book balance disagrees with the books. Re-importing
// the same document returns the original report with
// duplicate=true. A missing account, an empty document, a malformed
// or unbalanced document, or a report naming a different account is
// a 400; a report for an unknown account is a 422. There is no
// special auth, like the /camt052/import endpoint.
func (s *server) handleMT941Import(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT941Imports.Add(1)
	var req mt941ImportRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	if strings.TrimSpace(req.MT941) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt941 document is required"})
		return
	}
	report, err := s.ledgerFor(r).ImportMT941(req.Account, []byte(req.MT941))
	if err != nil {
		if errors.Is(err, ledger.ErrMT941UnknownAccount) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// mt940ImportRequest is the POST /mt940/import body: the ledger
// account the statement belongs to, and the raw MT940 FIN text.
type mt940ImportRequest struct {
	Account ledger.AccountID `json:"account"`
	MT940   string           `json:"mt940"`
}

// handleMT940Import implements POST /mt940/import (LG-445): it
// parses a SWIFT FIN MT940 customer statement and returns a
// pre-posting (draft) reconciliation report (see
// ledger.ImportMT940). Nothing is posted, no version is bumped:
// the response tells the operator what the statement claims, which
// :61: lines match the journal and which do not, and whether the
// :62F: closing balance disagrees with the books. Re-importing
// the same document returns the original report with
// duplicate=true. A missing account, an empty document, a malformed
// or unbalanced document, or a statement naming a different account
// is a 400; a statement for an unknown account is a 422. There is
// no special auth, like the /mt941/import endpoint.
func (s *server) handleMT940Import(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT940Imports.Add(1)
	var req mt940ImportRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	if strings.TrimSpace(req.MT940) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt940 document is required"})
		return
	}
	report, err := s.ledgerFor(r).ImportMT940(req.Account, []byte(req.MT940))
	if err != nil {
		if errors.Is(err, ledger.ErrMT940UnknownAccount) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// mt942ImportRequest is the POST /mt942/import body: the ledger
// account the report belongs to, and the raw MT942 FIN text.
type mt942ImportRequest struct {
	Account ledger.AccountID `json:"account"`
	MT942   string           `json:"mt942"`
}

// handleMT942Import implements POST /mt942/import (LG-449): it
// parses a SWIFT FIN MT942 interim transaction report and returns
// a pre-posting (draft) reconciliation report (see
// ledger.ImportMT942). Nothing is posted, no version is bumped:
// the response tells the operator which :61: lines match the
// journal and which do not, whether the :90D:/:90C: trailers
// disagree with the journal fold over the report window, and
// carries the :34F: floor limit and the per-line :86: text
// verbatim. Re-importing the same document returns the original
// report with duplicate=true. A missing account, an empty
// document, a malformed or unbalanced document, or a report
// naming a different account is a 400; a report for an unknown
// account is a 422. There is no special auth, like the
// /mt941/import endpoint.
func (s *server) handleMT942Import(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT942Imports.Add(1)
	var req mt942ImportRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	if strings.TrimSpace(req.MT942) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt942 document is required"})
		return
	}
	report, err := s.ledgerFor(r).ImportMT942(req.Account, []byte(req.MT942))
	if err != nil {
		if errors.Is(err, ledger.ErrMT942UnknownAccount) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// mt950ImportRequest is the POST /mt950/import body: the ledger
// account the statement belongs to, and the raw MT950 FIN text.
type mt950ImportRequest struct {
	Account ledger.AccountID `json:"account"`
	MT950   string           `json:"mt950"`
}

// handleMT950Import implements POST /mt950/import (LG-450): it
// parses a SWIFT FIN MT950 interbank statement and returns a
// pre-posting (draft) reconciliation report (see
// ledger.ImportMT950). Nothing is posted, no version is bumped:
// the response tells the operator which :61: lines match the
// journal and which do not, whether the :60F: opening balance
// and the :62F: closing balance disagree with the journal folds
// at their instants, and carries the per-line :86: text and the
// trailing :86: owner info verbatim. Re-importing the same
// document returns the original report with duplicate=true. A
// missing account, an empty document, a malformed or unbalanced
// document, or a statement naming a different account is a 400;
// a statement for an unknown account is a 422. There is no
// special auth, like the /mt941/import endpoint.
func (s *server) handleMT950Import(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT950Imports.Add(1)
	var req mt950ImportRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	if strings.TrimSpace(req.MT950) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt950 document is required"})
		return
	}
	report, err := s.ledgerFor(r).ImportMT950(req.Account, []byte(req.MT950))
	if err != nil {
		if errors.Is(err, ledger.ErrMT950UnknownAccount) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// mt900910ImportRequest is the POST /mt900910/import body: the
// ledger account the confirmation belongs to, and the raw
// MT900/MT910 FIN text.
type mt900910ImportRequest struct {
	Account  ledger.AccountID `json:"account"`
	MT900910 string           `json:"mt900910"`
}

// handleMT900910Import implements POST /mt900910/import (LG-451):
// it parses a SWIFT FIN MT900/MT910 debit/credit confirmation and
// returns a pre-posting (draft) reconciliation report (see
// ledger.ImportMT900910). Nothing is posted, no version is
// bumped: the response tells the operator whether the single
// confirmed movement matches the journal by its :21: related
// reference (or, for a "NONREF" confirmation, by amount,
// currency, direction and value date), and carries the :52A:
// ordering institution and the :72: sender-to-receiver
// information verbatim. Re-importing the same document returns
// the original report with duplicate=true. A missing account, an
// empty document, a malformed document, or a confirmation naming
// a different account is a 400; a confirmation for an unknown
// account is a 422. There is no special auth, like the
// /mt942/import endpoint.
func (s *server) handleMT900910Import(w http.ResponseWriter, r *http.Request) {
	s.metrics.MT900910Imports.Add(1)
	var req mt900910ImportRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	if strings.TrimSpace(req.MT900910) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt900910 document is required"})
		return
	}
	report, err := s.ledgerFor(r).ImportMT900910(req.Account, []byte(req.MT900910))
	if err != nil {
		if errors.Is(err, ledger.ErrMT900910UnknownAccount) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// fedNowPacs008Request is the POST /fednow/pacs008 body: the raw
// pacs.008 (FIToFICstmrCdtTrf) XML document as text.
type fedNowPacs008Request struct {
	Pacs008 string `json:"pacs008"`
}

// fedNowPacs008ItemResponse is one per-item outcome in the
// POST /fednow/pacs008 response.
type fedNowPacs008ItemResponse struct {
	EndToEndID      string `json:"end_to_end_id"`
	TxID            string `json:"tx_id,omitempty"`
	EntryID         string `json:"entry_id,omitempty"`
	AmountCents     int64  `json:"amount_cents"`
	Currency        string `json:"currency"`
	PayeeAccount    string `json:"payee_account,omitempty"`
	MatchedOriginal string `json:"matched_original,omitempty"`
	Duplicate       bool   `json:"duplicate"`
	Error           string `json:"error,omitempty"`
}

// handleFedNowPacs008 implements POST /fednow/pacs008 (LG-163): books
// a FedNow pacs.008 inbound instant-payment notification. The document
// is parsed with ledger.ParsePacs008 — a malformed document refuses
// the whole request with 400 (fail-loud: an unbooked receipt would
// leave the books understating what the bank received). Items are then
// applied with ledger.ProcessPacs008: each CdtTrfTxInf is associated
// with its originating transfer/payout via EndToEndId, validated
// against it (fail-closed: amount/currency must match, the payee must
// be one of the original's accounts), and booked as a payee-inflow
// entry against the configured FedNow settlement account. Processing
// is per-item — one bad item is recorded in its item's error, not
// applied to the others — so the endpoint always answers 200 with the
// item list. The operator identity comes from the x-ledger-actor
// header, like the other operator actions — the actor lands in the
// hash-chained fednow_pacs008_posted / fednow_pacs008_rejected audit
// events. Receipts that clear the gate bump
// ledger_fednow_postings_total; rejections bump
// ledger_fednow_rejections_total{reason}.
func (s *server) handleFedNowPacs008(w http.ResponseWriter, r *http.Request) {
	s.metrics.FedNowPacs008Requests.Add(1)
	var req fedNowPacs008Request
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Pacs008) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "pacs008 document is required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	results, err := s.ledgerFor(r).ProcessPacs008([]byte(req.Pacs008), ledger.ActorFromContext(actx))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	items := make([]fedNowPacs008ItemResponse, 0, len(results))
	for _, res := range results {
		item := fedNowPacs008ItemResponse{
			EndToEndID:  res.Transaction.EndToEndID,
			TxID:        res.Transaction.TxID,
			AmountCents: res.Transaction.AmountCents,
			Currency:    res.Transaction.Currency,
			Duplicate:   res.Duplicate,
		}
		if res.Err != nil {
			item.Error = res.Err.Error()
		} else {
			item.EntryID = res.EntryID
			item.PayeeAccount = string(res.Transaction.CreditorAccount)
			item.MatchedOriginal = res.Association.ID
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": items})
}

// camt054ImportRequest is the POST /camt054/import body: the ledger
// account the notification belongs to, and the raw camt.054 XML
// document.
type camt054ImportRequest struct {
	Account ledger.AccountID `json:"account"`
	CAMT054 string           `json:"camt054"`
}

// handleCAMT054Import implements POST /camt054/import (LG-164): it
// parses an ISO 20022 camt.054 debit/credit notification document and
// triple-matches each notification against outstanding transfers and
// payouts (see ledger.ImportCAMT054). Matching notifications advance
// the outstanding item's reconciliation status to reconciled; nothing
// else moves money. Re-importing the same document returns the
// original report with duplicate=true. A missing account, an empty
// document, a malformed document, or a document naming a different
// account is a 400. There is no special auth, like the /ofx/import
// endpoint.
func (s *server) handleCAMT054Import(w http.ResponseWriter, r *http.Request) {
	s.metrics.CAMT054Imports.Add(1)
	var req camt054ImportRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account is required"})
		return
	}
	if strings.TrimSpace(req.CAMT054) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "camt054 document is required"})
		return
	}
	report, err := s.ledgerFor(r).ImportCAMT054(req.Account, []byte(req.CAMT054), ledger.CAMT054ImportOptions{})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// handleBalanceHistory implements GET /balance-history: the balance time
// series the background recorder samples (see ledger/balance_history.go),
// for reconciliation dashboards and fintech reporting. Query parameters:
// account (required), currency (default USD), since/until (optional
// RFC 3339 bounds). With no history directory configured the endpoint
// answers 404 fail-closed rather than inventing an empty series.
func (s *server) handleBalanceHistory(w http.ResponseWriter, r *http.Request) {
	if s.balanceHistoryDir == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "balance history not configured"})
		return
	}
	q := r.URL.Query()
	account := q.Get("account")
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account query parameter is required"})
		return
	}
	acct, _ := s.resolveAccountRef(r, account)
	currency := q.Get("currency")
	if currency == "" {
		currency = ledger.DefaultCurrency
	}
	var since, until time.Time
	if raw := q.Get("since"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "since must be RFC 3339"})
			return
		}
		since = t
	}
	if raw := q.Get("until"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "until must be RFC 3339"})
			return
		}
		until = t
	}
	points, err := ledger.QueryBalanceHistory(s.balanceHistoryDir, acct, currency, since, until)
	if err != nil {
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read balance history"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":  account,
		"currency": currency,
		"points":   points,
	})
}

// handleSnapshotDiff implements GET /snapshots/diff?from=&to= (LG-70):
// the three-dimension diff (balances / entries / frozen state) between
// two backup snapshot versions of the same ledger. Both versions must
// resolve from the backup directory — a version no backup chain can
// construct is a 404, and an unconfigured backup directory is a 404
// fail-closed. The diff is read-only: it loads fresh in-memory ledgers
// from the snapshot files and writes nothing to the live ledger, the
// audit log, or the backup directory.
func (s *server) handleSnapshotDiff(w http.ResponseWriter, r *http.Request) {
	if s.snapshotBackupDir == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "snapshot backups not configured"})
		return
	}
	q := r.URL.Query()
	from, err := parseSnapshotVersionParam(q.Get("from"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `from must be a non-negative integer ledger version`})
		return
	}
	to, err := parseSnapshotVersionParam(q.Get("to"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `to must be a non-negative integer ledger version`})
		return
	}
	diff, err := ledger.DiffSnapshotVersionsWithKeys(s.snapshotBackupDir, from, to, s.backupKeys)
	if err != nil {
		if errors.Is(err, ledger.ErrSnapshotVersionNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrBackupUnknownKeyID) || errors.Is(err, ledger.ErrBackupDecryptFailed) || errors.Is(err, ledger.ErrBackupEnvelopeInvalid) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load snapshots for diff"})
		return
	}
	s.metrics.SnapshotDiffsTotal.Add(1)
	writeJSON(w, http.StatusOK, diff)
}

// parseSnapshotVersionParam parses a ?from=/​?to= snapshot version: a
// non-empty decimal integer that fits in a uint64.
func parseSnapshotVersionParam(raw string) (uint64, error) {
	if raw == "" {
		return 0, errors.New("missing")
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, err
	}
	return v, nil
}

// handleTrialBalance implements GET /accounts/{id}/trial-balance.
// Returns the account's double-entry breakdown — total debits, total
// credits, and net balance — at the current ledger version. Net balance
// always equals total debits minus total credits; the endpoint is the
// read-side of the accounting equation for reconciliation tooling.
// Like /balance and /snapshot, an unknown account reports zeros.
func (s *server) handleTrialBalance(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account, _ := s.resolveAccountRef(r, id)
	writeJSON(w, http.StatusOK, s.ledgerFor(r).TrialBalance(account))
}

// setParentRequest is the body of POST /accounts/{id}/parent. An empty
// parent clears the assignment.
type setParentRequest struct {
	Parent ledger.AccountID `json:"parent"`
}

// denylistAddRequest is the body of POST /denylist: exactly one of
// account (exact account ID) or prefix (prefix pattern) must be set.
type denylistAddRequest struct {
	Account string `json:"account"`
	Prefix  string `json:"prefix"`
}

// denylistImportRequest is the body of POST /denylist/import: a batch of
// denylist rows for loading a sanctions feed at once.
type denylistImportRequest struct {
	Entries []denylistAddRequest `json:"entries"`
}

// handleAddDenylist implements POST /denylist: the operator-facing
// sanctions-list stop. The body carries exactly one of {"account": "<id>"}
// (exact account ID) or {"prefix": "<prefix>"} (prefix pattern matching
// every account ID it starts). Adding is idempotent. The operator
// identity comes from the x-ledger-actor header (see actorCtx) and is
// recorded on the audit event and the entry itself.
func (s *server) handleAddDenylist(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req denylistAddRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if (req.Account == "") == (req.Prefix == "") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must set exactly one of account or prefix"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	if req.Account != "" {
		entry := s.ledgerFor(r).AddDeniedAccountCtx(actx, ledger.AccountID(req.Account))
		writeJSON(w, http.StatusCreated, entry)
		return
	}
	entry, err := s.ledgerFor(r).AddDeniedPrefixCtx(actx, req.Prefix)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, entry)
}

// handleListDenylist implements GET /denylist: lists every sanctions-list
// row, exact entries first then prefix patterns, each sorted by value.
// The optional ?prefix=true|false narrows the list to one kind — prefix
// patterns (the widest-blast-radius rows) or exact account IDs — for
// kind-specific audit; absent or blank lists everything. Unlike DELETE's
// lenient ?prefix= parsing, any other value is 400: a mistyped audit
// filter must fail loudly, not silently return the wrong kind.
func (s *server) handleListDenylist(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var entries []ledger.DenylistEntry
	switch strings.TrimSpace(r.URL.Query().Get("prefix")) {
	case "":
		entries = s.ledgerFor(r).Denylist()
	case "true":
		entries = s.ledgerFor(r).DenylistByPrefix(true)
	case "false":
		entries = s.ledgerFor(r).DenylistByPrefix(false)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid prefix (want true or false)"})
		return
	}
	if entries == nil {
		entries = []ledger.DenylistEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

// handleRemoveDenylist implements DELETE /denylist/{value}: removes one
// sanctions-list row. The value names an exact account ID by default; with
// ?prefix=true it names a prefix pattern. Removing a non-listed row is
// 404. The operator identity comes from the x-ledger-actor header.
func (s *server) handleRemoveDenylist(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	value := r.PathValue("value")
	if value == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "denylist value required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	isPrefix := r.URL.Query().Get("prefix") == "true"
	var removed bool
	if isPrefix {
		removed = s.ledgerFor(r).RemoveDeniedPrefixCtx(actx, value)
	} else {
		removed = s.ledgerFor(r).RemoveDeniedAccountCtx(actx, ledger.AccountID(value))
	}
	if !removed {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "denylist entry not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"value": value, "prefix": isPrefix, "removed": true})
}

// handleImportDenylist implements POST /denylist/import: installs a batch
// of sanctions-list rows at once — the operator shape for loading a
// sanctions feed. The import is atomic: a malformed row aborts the whole
// import with 400 before anything is installed. Rows already listed are
// skipped, not duplicated. The response reports added/skipped counts.
func (s *server) handleImportDenylist(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req denylistImportRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	specs := make([]ledger.DenylistSpec, 0, len(req.Entries))
	for _, e := range req.Entries {
		specs = append(specs, ledger.DenylistSpec{Account: e.Account, Prefix: e.Prefix})
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	added, skipped, err := s.ledgerFor(r).ImportDenylistCtx(actx, specs)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"added": added, "skipped": skipped})
}

// handleSetParent implements POST /accounts/{id}/parent: links an account
// into the sub-account hierarchy (see ledger.SetParent), the structure
// GET /accounts/{id}/rollup aggregates over. The body names the parent;
// sending {"parent":""} clears the link. Like Freeze, linking is
// structural and does not bump the ledger version. A self-assignment is
// 400; an assignment that would close a cycle is 422.
func (s *server) handleSetParent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req setParentRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	if err := s.ledgerFor(r).SetParent(ledger.AccountID(id), req.Parent); err != nil {
		if errors.Is(err, ledger.ErrParentCycle) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDailyLimitExceeded) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	parent, _ := s.ledgerFor(r).Parent(ledger.AccountID(id))
	writeJSON(w, http.StatusOK, map[string]any{"account": id, "parent": string(parent)})
}

// handleRollup implements GET /accounts/{id}/rollup: the balance rollup of
// the sub-account subtree rooted at the account — the account's own
// balances plus every descendant's, per currency (see ledger.Rollup).
// Like /balance, an unknown account rolls up to just itself with zero
// balances.
func (s *server) handleRollup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account, _ := s.resolveAccountRef(r, id)
	writeJSON(w, http.StatusOK, s.ledgerFor(r).Rollup(account))
}

type setAccountTagsRequest struct {
	Tags map[string]string `json:"tags"`
}

// handleSetAccountTags implements PUT /accounts/{id}/tags: replaces the
// account's tag set (see ledger.SetAccountTags), the classification
// labels used by the tag-dimension rollup (GET /rollup?tag=k:v). The body
// is {"tags":{"k":"v",...}}; an empty or missing map clears the account's
// tags. Tagging is structural and does not bump the ledger version. An
// invalid key/value (outside [A-Za-z0-9._-] or over 64 characters) is
// 400.
func (s *server) handleSetAccountTags(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req setAccountTagsRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	l := s.ledgerFor(r)
	if err := l.SetAccountTags(ledger.AccountID(id), req.Tags); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	tags, _ := l.AccountTagsOf(ledger.AccountID(id))
	writeJSON(w, http.StatusOK, map[string]any{"account": id, "tags": tags})
}

// setAliasRequest is the body of PUT /accounts/{id}/alias: the alias to
// bind to the account. An empty or missing alias clears the account's
// alias (see ledger.ClearAlias).
type setAliasRequest struct {
	Alias string `json:"alias"`
}

// handleSetAlias implements PUT /accounts/{id}/alias: binds a
// human-readable alias to the account (see ledger.SetAlias). The alias
// must be 1-64 characters of [A-Za-z0-9._-]; an empty or missing alias
// clears the account's alias. Binding an alias that already names a
// different account is 409 (ledger.ErrAliasConflict); a malformed alias
// is 400. {id} is an account reference, so an existing alias can be
// rebound through the account it names. Alias changes are structural —
// they do not bump the ledger version — and are audited as
// alias_set/alias_changed/alias_removed.
func (s *server) handleSetAlias(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req setAliasRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	l := s.ledgerFor(r)
	account, _ := s.resolveAccountRef(r, id)
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	if err := l.SetAliasCtx(actx, account, req.Alias); err != nil {
		switch {
		case errors.Is(err, ledger.ErrAliasConflict):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	s.metrics.AliasSetsTotal.Add(1)
	alias, _ := l.AliasOf(account)
	writeJSON(w, http.StatusOK, map[string]any{"account": string(account), "alias": alias})
}

// handleGetTransferAllowlist implements GET /accounts/{id}/allowlist:
// returns the payer's transfer beneficiary allowlist (see
// ledger.TransferAllowlistOf). A payer with no list installed has the
// gate disabled: the response carries allowlist_enabled false and an
// empty beneficiaries array.
func (s *server) handleGetTransferAllowlist(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	beneficiaries, enabled := s.ledgerFor(r).TransferAllowlistOf(ledger.AccountID(id))
	if beneficiaries == nil {
		beneficiaries = []ledger.AccountID{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":           id,
		"allowlist_enabled": enabled,
		"beneficiaries":     beneficiaries,
	})
}

type setTransferAllowlistRequest struct {
	// Beneficiaries is the payer's allowed payee set: while installed,
	// POST /transfers from the payer only books transfers whose
	// to_account is in this set (see ledger.SetTransferAllowlist). An
	// empty or missing set disables the gate — it is equivalent to
	// clearing the list.
	Beneficiaries []ledger.AccountID `json:"beneficiaries"`
}

// handleSetTransferAllowlist implements PUT /accounts/{id}/allowlist:
// installs (or replaces) the payer's transfer beneficiary allowlist
// (see ledger.SetTransferAllowlist). An empty beneficiaries set
// disables the gate. The body is strict JSON — unknown fields are 400.
// Structural config: no journal version bump. An empty beneficiary
// entry is 400.
func (s *server) handleSetTransferAllowlist(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	defer r.Body.Close()

	// Same transport contract as the other /accounts/{id} config
	// endpoints: bounded body, strict decoding, no trailing garbage.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req setTransferAllowlistRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	l := s.ledgerFor(r)
	if err := l.SetTransferAllowlist(ledger.AccountID(id), req.Beneficiaries); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	beneficiaries, enabled := l.TransferAllowlistOf(ledger.AccountID(id))
	if beneficiaries == nil {
		beneficiaries = []ledger.AccountID{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":           id,
		"allowlist_enabled": enabled,
		"beneficiaries":     beneficiaries,
	})
}

// handleGetAlias implements GET /accounts/{id}/alias: returns the
// account's current alias (see ledger.AliasOf). {id} is an account
// reference, so the alias can be looked up by the account ID or by the
// alias itself. An account with no alias is 404
// (ledger.ErrAliasNotSet).
func (s *server) handleGetAlias(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account, _ := s.resolveAccountRef(r, id)
	alias, ok := s.ledgerFor(r).AliasOf(account)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrAliasNotSet.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": string(account), "alias": alias})
}

// setExternalMappingRequest is the body of POST
// /accounts/{id}/external-mappings: the external system the account is
// known to (see ledger.SetExternalMapping), the identifier it carries
// there, and an optional operator note.
type setExternalMappingRequest struct {
	System     string `json:"system"`
	ExternalID string `json:"external_id"`
	Note       string `json:"note"`
}

// handleSetExternalMapping implements POST /accounts/{id}/external-mappings:
// declares (or updates) one external account mapping for the account
// (see ledger.SetExternalMapping) — the explicit link between the
// internal account and the identifier an external system knows it by
// (a core-banking account number, a PSP merchant number). The body is
// strict JSON: {"system":"bank","external_id":"...","note":"..."}.
// Unknown fields are 400, and so are an empty/invalid system, an empty
// or overlong external ID, or an overlong note. The declaration is
// structural — it does not bump the ledger version — and is audited as
// external_mapping_set. {id} is the canonical account ID: writes never
// resolve aliases, so a rebound alias cannot silently retarget an
// audited mapping (see resolveAccountRef).
func (s *server) handleSetExternalMapping(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	var req setExternalMappingRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	account := ledger.AccountID(id)
	if err := s.ledgerFor(r).SetExternalMappingCtx(actx, account, req.System, req.ExternalID, req.Note); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":     string(account),
		"system":      req.System,
		"external_id": req.ExternalID,
		"note":        req.Note,
	})
}

// handleListExternalMappings implements GET /accounts/{id}/external-mappings:
// lists every external mapping declared for the account (see
// ledger.ListExternalMappings), sorted by (system, external_id). An
// account with no declared mappings returns an empty list, like the
// account reads that report zero rows. The mappings are the identifier
// links the file exports (OFX statements, payment instructions)
// resolve external account identifiers from.
func (s *server) handleListExternalMappings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account := ledger.AccountID(id)
	mappings := s.ledgerFor(r).ListExternalMappings(account)
	writeJSON(w, http.StatusOK, map[string]any{
		"account":  string(account),
		"mappings": mappings,
	})
}

// handleRemoveExternalMapping implements DELETE
// /accounts/{id}/external-mappings: removes one declared mapping (see
// ledger.RemoveExternalMapping). The row is named by the ?system= and
// ?external_id= query parameters. Removing an undeclared row is 404;
// a removed row is audited as external_mapping_removed. {id} is the
// canonical account ID, like the POST endpoint above.
func (s *server) handleRemoveExternalMapping(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	system := r.URL.Query().Get("system")
	externalID := r.URL.Query().Get("external_id")
	if system == "" || externalID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "query parameters system and external_id are required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	account := ledger.AccountID(id)
	if !s.ledgerFor(r).RemoveExternalMappingCtx(actx, account, system, externalID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "external mapping not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":     string(account),
		"system":      system,
		"external_id": externalID,
		"removed":     true,
	})
}

type setSweepReserveRequest struct {
	Account    ledger.AccountID `json:"account"`
	Currency   string           `json:"currency"`
	FloorCents int64            `json:"floor_cents"`
}

// handleSetSweepReserve implements PUT /sweep-reserves: configures the
// sweep reserve floor for one account in one currency (see
// ledger.SetSweepReserve). PostSweep moves only the balance in excess of
// the floor to the target; the floor stays behind as the account's
// operating float. The floor must be positive (clear via DELETE); a
// non-positive floor or a malformed currency is 400
// (ledger.ErrInvalidSweepReserve). The body is strict JSON — unknown
// fields fail fast, like every other write endpoint. Reserve changes
// are structural: they do not bump the ledger version and are audited
// as sweep_reserve_set/sweep_reserve_changed.
func (s *server) handleSetSweepReserve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req setSweepReserveRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account required"})
		return
	}

	account, _ := s.resolveAccountRef(r, string(req.Account))
	if err := s.ledgerFor(r).SetSweepReserve(account, req.Currency, req.FloorCents); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	floor, _ := s.ledgerFor(r).SweepReserve(account, req.Currency)
	writeJSON(w, http.StatusOK, map[string]any{
		"account":     string(account),
		"currency":    normalizedReserveCurrency(req.Currency),
		"floor_cents": floor,
	})
}

// handleListSweepReserves implements GET /sweep-reserves: lists the
// configured sweep reserve floors (see ledger.SetSweepReserve), sorted
// by (account, currency). Optional ?account= and ?currency= filter the
// list. An empty list means no reserves are configured.
func (s *server) handleListSweepReserves(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	wantAccount := q.Get("account")
	wantCurrency := q.Get("currency")

	out := make([]ledger.SweepReserve, 0)
	for _, row := range s.ledgerFor(r).SweepReserves() {
		if wantAccount != "" && string(row.Account) != wantAccount {
			continue
		}
		if wantCurrency != "" && row.Currency != wantCurrency {
			continue
		}
		out = append(out, row)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sweep_reserves": out})
}

// handleClearSweepReserve implements DELETE /sweep-reserves: removes the
// sweep reserve floor for one account in one currency (see
// ledger.ClearSweepReserve). ?account= is required; ?currency=
// defaults to the ledger's default currency. Clearing a reserve that
// was never set is a silent no-op, returning 200.
func (s *server) handleClearSweepReserve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	account := q.Get("account")
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account query parameter required"})
		return
	}
	if err := s.ledgerFor(r).ClearSweepReserve(ledger.AccountID(account), q.Get("currency")); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

// normalizedReserveCurrency echoes the effective currency of a sweep
// reserve: the request's currency when given, the ledger default
// otherwise. SetSweepReserve already normalized it — this is only the
// response echo, kept in one place.
func normalizedReserveCurrency(currency string) string {
	if currency == "" {
		return ledger.DefaultCurrency
	}
	return currency
}

// handleTagRollup implements GET /rollup?tag=k:v: the balance rollup of
// every account carrying the (key, value) tag pair, per currency (see
// ledger.TagRollupByTag) — the tag dimension across the whole ledger,
// without requiring a hierarchy link between the accounts. A pair that
// matches no account returns an empty account list with zero balances.
// The parameter is "k:v": a missing or malformed tag parameter, or a key
// or value outside the tag charset, is 400.
func (s *server) handleTagRollup(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("tag")
	key, value, found := strings.Cut(raw, ":")
	if !found {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tag query must be \"k:v\""})
		return
	}
	if err := ledger.CheckTagSegment(key); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tag key: " + err.Error()})
		return
	}
	if err := ledger.CheckTagSegment(value); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tag value: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.ledgerFor(r).TagRollupByTag(key, value))
}

// handleVerifyEntries implements GET /entries/verify. It recomputes the
// ledger's tamper-evident audit chain and reports whether it is intact:
// 200 {"ok":true,"links":N,"head":"<hex>","anchor":{...}} on success. The
// anchor section is the external-anchoring status (LG-44): whether a key
// is configured, how many checkpoints exist, the latest checkpoint, and
// whether the checkpoint history verifies against the live chain. A
// broken chain is an operator-level integrity incident, not a client
// error, so verification failure returns 500 {"ok":false,"error":"..."}.
func (s *server) handleVerifyEntries(w http.ResponseWriter, r *http.Request) {
	s.metrics.VerifyRequests.Add(1)
	if err := s.ledgerFor(r).VerifyChain(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	head, links := s.ledgerFor(r).ChainHead()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"links":  links,
		"head":   head,
		"anchor": s.ledgerFor(r).AnchorStatus(),
		"tsa":    s.ledgerFor(r).TimestampAnchorStatus(),
	})
}

// handleAnchorCheckpoint implements POST /entries/anchor: signs the
// current audit-chain head with the configured Ed25519 key and appends
// the checkpoint to checkpoints.jsonl (see ledger.Anchor). 200 returns
// the checkpoint. Without a configured anchor key or audit directory the
// server cannot anchor — a deployment misconfiguration, so 500, not 404:
// there is nothing for the caller to fix in the request.
func (s *server) handleAnchorCheckpoint(w http.ResponseWriter, r *http.Request) {
	cp, err := s.ledgerFor(r).Anchor()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.metrics.AnchorsTotal.Add(1)
	writeJSON(w, http.StatusOK, cp)
}

// handleTSAAnchor implements POST /entries/tsa-anchor: countersigns the
// current audit-chain head with the configured RFC 3161 timestamp
// authority and appends the token to tsa_anchors.jsonl (see
// ledger.AnchorTimestamp). 200 returns the anchor. Without a configured
// TSA URL or audit directory the server cannot anchor — a deployment
// misconfiguration, so 500, not 404. A TSA-side failure (network,
// rejection) is 502: the TSA is an upstream dependency, the periodic
// worker retries on its next tick, and posting never waits for an
// anchor.
func (s *server) handleTSAAnchor(w http.ResponseWriter, r *http.Request) {
	tsaURL := s.ledgerFor(r).TSAURL()
	if tsaURL == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "TSA anchoring not configured (LEDGER_TSA_URL)"})
		return
	}
	anchor, err := s.ledgerFor(r).AnchorTimestamp(r.Context(), &ledger.RFC3161Client{URL: tsaURL})
	if err != nil {
		if errors.Is(err, ledger.ErrTSAURLNotConfigured) || errors.Is(err, ledger.ErrTSAAuditDirRequired) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		} else {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		}
		return
	}
	s.metrics.TSAAnchorsTotal.Add(1)
	writeJSON(w, http.StatusOK, anchor)
}

// handleAuditVerify implements GET /audit/verify: the operator-facing
// integrity check for the structured audit log's hash chain (LG-32). It
// replays every audit file — the current file plus history in time
// order, including .gz archives — recomputing each entry's SHA-256 seal
// and reporting the first break with its exact position:
//
//	200 {"ok":true,"checked_entries":128,"skipped_lines":0,
//	     "files_checked":3,"head":"9f2c…","first_break":null}
//	200 {"ok":false,...,"first_break":{"file":"audit-2026-10-09.jsonl",
//	     "line":42,"entry_id":"tr-7","expected_prev":"ab…",
//	     "actual_prev":"cd…","reason":"prev_mismatch"},...}
//
// Like POST /reconcile, an unhealthy finding is still a successful
// request: the findings live in the body, so the status is always 200.
// Corrupt lines are skipped and disclosed as skipped_lines — a skip is
// not a break. Without LEDGER_AUDIT_DIR there is nothing to verify, so
// the endpoint 404s fail-closed.
func (s *server) handleAuditVerify(w http.ResponseWriter, r *http.Request) {
	dir, ok := s.ledgerFor(r).AuditDir()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "audit log disabled"})
		return
	}
	s.metrics.AuditVerifyTotal.Add(1)
	rep, err := ledger.VerifyAuditLog(dir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if !rep.Ok {
		s.metrics.AuditVerifyBreaks.Add(1)
	}
	writeJSON(w, http.StatusOK, rep)
}

// handleAuditExport implements GET /audit/export (LG-128): the
// operator-facing read-only export of the sealed audit chain. It copies
// the audit files for the ?from=&to= UTC-day range (inclusive,
// "2006-01-02"; omitted means all) into a temp dir as a read-only
// snapshot, then streams the snapshot's manifest.json back as the
// response body:
//
//	200 {"format":"audit-chain-export/1","exported_at":"…",
//	     "files":[{"name":"audit-2026-10-09.jsonl","day":"2026-10-09",
//	               "sha256":"…","size":1234}],
//	     "report":{"ok":true,"checked_entries":128,"skipped_lines":0,
//	               "files_checked":3,"head":"9f2c…"},
//	     "signed":true,"signature":{"kid":"k1","mac":"…"}}
//
// The temp dir is removed after the response: the endpoint is stateless,
// and the manifest (per-file SHA-256, seal-chain head, verification
// report) is the compliance evidence. Operators who need a persistent
// snapshot call ledger.ExportAuditChain directly (a small Go program is
// enough; see the README). The manifest is HMAC-signed with
// LEDGER_AUDIT_SIGNING_KEYS when configured, and honestly records
// signed:false when not.
//
// Like GET /audit/verify, an unhealthy finding is still a 200 — the
// manifest's report carries ok:false with the first break implied by
// VerifyAuditLog. Bad day formats are 400. Without LEDGER_AUDIT_DIR the
// endpoint 404s fail-closed.
func (s *server) handleAuditExport(w http.ResponseWriter, r *http.Request) {
	dir, ok := s.ledgerFor(r).AuditDir()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "audit log disabled"})
		return
	}
	q := r.URL.Query()
	var keys []ledger.AuditSigningKey
	if raw := os.Getenv("LEDGER_AUDIT_SIGNING_KEYS"); raw != "" {
		ks, err := ledger.ParseAuditSigningKeys(raw)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "invalid LEDGER_AUDIT_SIGNING_KEYS: " + err.Error()})
			return
		}
		keys = ks
	}
	tmp, err := os.MkdirTemp("", "ledger-audit-export-*")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "export temp dir: " + err.Error()})
		return
	}
	defer os.RemoveAll(tmp)
	l := s.ledgerFor(r)
	manifest, err := ledger.ExportAuditChain(dir, ledger.AuditChainExportOptions{
		FromDay:        q.Get("from"),
		ToDay:          q.Get("to"),
		ExportDir:      tmp,
		SigningKeys:    keys,
		ErasureVersion: l.ErasureVersion(),
		ErasureCount:   l.ErasureCount(),
	})
	if err != nil {
		if ledger.IsAuditExportInputError(err) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.metrics.AuditExportTotal.Add(1)
	if !manifest.Report.Ok {
		s.metrics.AuditExportBreaks.Add(1)
	}
	// Stream the exact manifest.json bytes the snapshot holds, so a
	// downstream verifier can re-hash and re-verify the MAC against the
	// same bytes.
	raw, err := os.ReadFile(filepath.Join(tmp, "manifest.json"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// handleOutboxEvents implements GET /events: the operator-facing query
// API over the domain-event outbox (LG-53).
//
//		GET /events?since=<rfc3339>&until=<rfc3339>&type=<t1,t2>&account=<id>&limit=100&cursor=<opaque>
//
//	  - since/until bound the event time (RFC3339, optional; until is
//	    exclusive).
//	  - type filters to one or more comma-separated event types
//	    (entry_posted, transfer_posted, hold_created, ...); omitted means
//	    all types.
//	  - account matches the event's account or either leg of an
//	    entry_posted event.
//	  - limit caps the page at 1..1000 (default 100).
//	  - cursor is the opaque page cursor (base64url of the last seen seq);
//	    the response's next_cursor resumes after it, and is empty on the
//	    last page.
//
// Without LEDGER_OUTBOX_DIR the endpoint 404s fail-closed: there is no
// stream to query, and the 404 says so explicitly.
func (s *server) handleOutboxEvents(w http.ResponseWriter, r *http.Request) {
	dir, ok := s.ledgerFor(r).OutboxDir()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "domain event outbox disabled (LEDGER_OUTBOX_DIR unset)"})
		return
	}
	q := r.URL.Query()
	since, until, limit, err := parseEntryListQuery(q)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var types []string
	if v := firstQuery(q, "type"); v != "" {
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				types = append(types, t)
			}
		}
	}
	afterSeq, err := ledger.DecodeOutboxCursor(firstQuery(q, "cursor"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	events, next, corrupt, err := ledger.ReadOutboxEvents(dir, ledger.OutboxQuery{
		Since:    since,
		Until:    until,
		Types:    types,
		Account:  ledger.AccountID(firstQuery(q, "account")),
		AfterSeq: afterSeq,
		Limit:    limit,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events":        events,
		"next_cursor":   next,
		"corrupt_lines": corrupt,
	})
}

// outboxStreamHeartbeatInterval is the SSE comment heartbeat on
// GET /events/stream: a ": ping" every interval keeps intermediaries
// from closing idle connections. A package var (not a const) so tests
// can shorten it; production stays at 15s.
var outboxStreamHeartbeatInterval = 15 * time.Second

// handleOutboxStream implements GET /events/stream: the live tail of
// the domain-event outbox (LG-133), as Server-Sent Events.
//
//		GET /events/stream?cursor=<opaque>&account=<id>&type=<t1,t2>
//
//	  - The handler first replays every event after the cursor (from the
//	    outbox directory, via ReadOutboxEvents — the same store
//	    GET /events reads), then switches to live push: every newly
//	    committed event arrives on the stream in seq order.
//	  - cursor is the opaque page cursor (base64url of the last seen
//	    seq); the standard Last-Event-ID header (the raw seq the stream
//	    sends as the SSE id) is accepted too, so EventSource clients
//	    reconnect without any client code.
//	  - account/type filter like GET /events, applied to the replay and
//	    the live push alike.
//	  - ": ping" heartbeats (default 15s) keep idle connections alive
//	    through proxies; the stream opens with a ": connected" comment.
//
// Backpressure is honest: the live subscription is a bounded queue
// (512 events by default, revisable at runtime via
// Ledger.SetOutboxStreamBufferSize, LG-346). A consumer that falls
// behind past that is dropped —
// the commit path never blocks on a slow consumer — the stream ends
// with a ": slow-consumer-disconnected" comment, and the consumer
// reconnects with its last id. Dropped subscribers are counted by the
// outbox (see Outbox.SlowDrops); open streams are the
// ledger_outbox_stream_connections gauge.
//
// Authentication rides the existing middleware: like every GET route it
// needs the read:ledger API key scope when key enforcement is on, and
// passes through untouched when it is off (zero configured keys is
// fail-open, exactly like GET /events). Without LEDGER_OUTBOX_DIR the
// endpoint 404s fail-closed: there is no stream to tail.
func (s *server) handleOutboxStream(w http.ResponseWriter, r *http.Request) {
	l := s.ledgerFor(r)
	dir, ok := l.OutboxDir()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "domain event outbox disabled (LEDGER_OUTBOX_DIR unset)"})
		return
	}
	q := r.URL.Query()
	since, until, _, err := parseEntryListQuery(q)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var types []string
	if v := firstQuery(q, "type"); v != "" {
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				types = append(types, t)
			}
		}
	}
	afterSeq, err := outboxStreamCursor(q, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	account := ledger.AccountID(firstQuery(q, "account"))

	// Subscribe before the replay: an event committed between the
	// replay scan and the live switch is caught by the dedupe on
	// lastSeq below, never lost, never duplicated.
	ch, unsubscribe, ok := l.OutboxSubscribe()
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "domain event outbox closed"})
		return
	}
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, ok := w.(http.Flusher)
	if !ok {
		// Headers are already sent; nothing useful to do but stop.
		return
	}
	s.metrics.OutboxStreamConnections.Add(1)
	defer s.metrics.OutboxStreamConnections.Add(-1)

	writeSSEComment(w, "connected")
	flusher.Flush()

	typeSet := make(map[string]bool, len(types))
	for _, t := range types {
		typeSet[t] = true
	}
	matches := func(ev ledger.OutboxEvent) bool {
		if len(typeSet) > 0 && !typeSet[ev.Type] {
			return false
		}
		if account == "" {
			return true
		}
		if ev.Account == account {
			return true
		}
		if s, ok := ev.Details["debit_account"].(string); ok && ledger.AccountID(s) == account {
			return true
		}
		if s, ok := ev.Details["credit_account"].(string); ok && ledger.AccountID(s) == account {
			return true
		}
		return false
	}
	writeEvent := func(ev ledger.OutboxEvent) {
		line, err := json.Marshal(ev)
		if err != nil {
			return
		}
		// The SSE id is the raw seq: Last-Event-ID reconnects with it.
		fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, line)
	}

	// Replay: page the outbox directory from the cursor until caught
	// up, in 1000-event pages.
	lastSeq := afterSeq
	replayQ := ledger.OutboxQuery{
		Since:    since,
		Until:    until,
		Types:    types,
		Account:  account,
		AfterSeq: afterSeq,
		Limit:    1000,
	}
	for {
		events, next, _, err := ledger.ReadOutboxEvents(dir, replayQ)
		if err != nil {
			// The stream is already open (200 sent); the failure is
			// signalled as a terminal comment, not a second status.
			writeSSEComment(w, "replay-error: "+err.Error())
			flusher.Flush()
			return
		}
		for _, ev := range events {
			writeEvent(ev)
			if ev.Seq > lastSeq {
				lastSeq = ev.Seq
			}
		}
		flusher.Flush()
		if next == "" {
			break
		}
		seq, err := ledger.DecodeOutboxCursor(next)
		if err != nil {
			writeSSEComment(w, "replay-error: "+err.Error())
			flusher.Flush()
			return
		}
		replayQ.AfterSeq = seq
	}

	// Live push.
	ticker := time.NewTicker(s.OutboxStreamHeartbeatInterval())
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			writeSSEComment(w, "ping")
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				// The outbox dropped this subscription for falling
				// behind (see Outbox.Subscribe): end the stream with
				// a terminal comment so the client reconnects with
				// its last id.
				writeSSEComment(w, "slow-consumer-disconnected")
				flusher.Flush()
				return
			}
			if ev.Seq <= lastSeq {
				// Committed during the replay scan: already sent.
				continue
			}
			lastSeq = ev.Seq
			if !matches(ev) {
				continue
			}
			writeEvent(ev)
			flusher.Flush()
		}
	}
}

// handleOutboxStreamSlowDrops implements GET /events/stream/slow-drops
// (LG-610): the read-only count of live-tail subscribers the outbox
// dropped for falling behind their bounded queue (see
// handleOutboxStream's backpressure note). Until now that counter
// (Ledger.OutboxSlowDrops) had no surface outside the process: the
// only stream series were the open-connections gauge and
// ledger_outbox_dropped_total, which counts outbox write-queue drops
// — a different failure. This endpoint and the
// ledger_outbox_stream_slow_drops_total counter make "how many SSE
// consumers were kicked and must reconnect" visible to operators.
//
// Tenant scope rides ledgerFor(r), exactly like GET /events/stream.
// Without an attached outbox it 404s fail-closed with the stream's own
// wording: a disabled outbox must never read as "zero drops". Pure
// read: it neither subscribes nor kicks a connection, and writes no
// audit event.
func (s *server) handleOutboxStreamSlowDrops(w http.ResponseWriter, r *http.Request) {
	l := s.ledgerFor(r)
	drops, ok := l.OutboxSlowDrops()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "domain event outbox disabled (LEDGER_OUTBOX_DIR unset)"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]uint64{"slow_drops": drops})
}

// outboxStreamCursor resolves the stream's resume point: the ?cursor=
// opaque page cursor first, then the standard Last-Event-ID header
// (the raw seq the stream sends as the SSE id). Empty means "from the
// beginning".
func outboxStreamCursor(q url.Values, r *http.Request) (uint64, error) {
	if v := firstQuery(q, "cursor"); v != "" {
		return ledger.DecodeOutboxCursor(v)
	}
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		seq, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0, ledger.ErrInvalidCursor
		}
		return seq, nil
	}
	return 0, nil
}

// writeSSEComment writes one SSE comment line (a ": ..." line the
// EventSource client ignores as data but keeps the connection alive).
func writeSSEComment(w http.ResponseWriter, text string) {
	fmt.Fprintf(w, ": %s\n\n", text)
}

// handleWebhookDeliveries implements GET /webhooks/deliveries (LG-102):
// the operator-facing query over recent outbound webhook delivery
// attempts, latest first.
//
//		GET /webhooks/deliveries?endpoint=<name>&status=<pending|delivered|failed>&limit=50
//
//	  - endpoint filters to one registered endpoint name.
//	  - status filters to pending, delivered, or failed (anything else
//	    is 400).
//	  - limit caps the page at 1..100 (default 50; anything else is 400).
//
// Without LEDGER_WEBHOOKS the endpoint 404s fail-closed, like
// handleOutboxEvents without LEDGER_OUTBOX_DIR: there is no delivery
// log to query, and the 404 says so explicitly.
func (s *server) handleWebhookDeliveries(w http.ResponseWriter, r *http.Request) {
	d := s.webhooks
	if d == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "outbound webhooks disabled (LEDGER_WEBHOOKS unset)"})
		return
	}
	q := r.URL.Query()
	limit := 50
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid limit: want 1..100"})
			return
		}
		limit = n
	}
	status := q.Get("status")
	switch status {
	case "", ledger.WebhookDeliveryPending, ledger.WebhookDeliveryDelivered, ledger.WebhookDeliveryFailed:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want pending, delivered, or failed"})
		return
	}
	recs := d.Deliveries(ledger.WebhookDeliveryQuery{
		Endpoint: q.Get("endpoint"),
		Status:   status,
		Limit:    limit,
	})
	writeJSON(w, http.StatusOK, map[string]any{"deliveries": recs})
}

// freezeAccountRequest is the optional body of POST
// /accounts/{id}/freeze: an RFC3339 timestamp at which the freeze lifts
// automatically (see ledger.FreezeUntil). Omitted (or an empty body)
// means a manual freeze, exactly like before timed freezes existed.
type freezeAccountRequest struct {
	Until *time.Time `json:"until,omitempty"`
}

// handleFreezeAccount implements POST /accounts/{id}/freeze: the
// operator-facing risk-control stop. A frozen account rejects every new
// POST /entries that names it as either leg with 403, while balance,
// snapshot, trial-balance, entries, chain verification, and the
// end-of-day reconcile keep working. Freezing is idempotent and does not
// bump the ledger version (balances are unchanged by a freeze).
//
// The optional {"until": "<RFC3339>"} body schedules the freeze to lift
// automatically at that time (a timed freeze); without it the freeze is
// manual. A non-future timestamp is rejected with 400.
// actorCtx builds the per-request audit-attribution context (LG-73)
// from the x-ledger-actor header: the operator identity the audit event
// records for freeze/approve/reject/close operator actions, defaulting
// to "system" when the header is absent. An overlong value or one
// containing control characters is rejected with a 400 — the actor lands
// in the hash-chained audit trail, so it must stay a sane single line.
func (s *server) actorCtx(w http.ResponseWriter, r *http.Request) (context.Context, bool) {
	actor := ledger.NormalizeAuditActor(r.Header.Get("x-ledger-actor"))
	if len(actor) > 128 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "x-ledger-actor too long (max 128)"})
		return nil, false
	}
	for i := 0; i < len(actor); i++ {
		if c := actor[i]; c < 0x20 || c == 0x7f {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "x-ledger-actor must not contain control characters"})
			return nil, false
		}
	}
	return ledger.ContextWithActor(r.Context(), actor), true
}

func (s *server) handleFreezeAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	var req freezeAccountRequest
	if r.ContentLength != 0 {
		if !s.decodeJSONBody(w, r, &req) {
			return
		}
	}
	until := time.Time{}
	if req.Until != nil {
		until = *req.Until
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	if err := s.ledgerFor(r).FreezeUntilCtx(actx, ledger.AccountID(id), until); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	resp := map[string]any{"account": id, "frozen": true}
	if deadline, ok := s.ledgerFor(r).FreezeAutoUnfreezeAt(ledger.AccountID(id)); ok {
		resp["auto_unfreeze_at"] = deadline.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleUnfreezeAccount implements POST /accounts/{id}/unfreeze: lifts a
// freeze applied with POST /accounts/{id}/freeze. Unfreezing an account
// that was never frozen is a no-op.
func (s *server) handleUnfreezeAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	s.ledgerFor(r).UnfreezeCtx(actx, ledger.AccountID(id))
	writeJSON(w, http.StatusOK, map[string]any{"account": id, "frozen": false})
}

// partialFreezeRequest is the body of POST
// /accounts/{id}/partial-freeze and /accounts/{id}/partial-unfreeze:
// the amount to freeze or release. Currency is optional and defaults
// to USD; when given it must be a 3-letter uppercase ISO 4217 code.
type partialFreezeRequest struct {
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency,omitempty"`
}

// handlePartialFreezeAccount implements POST
// /accounts/{id}/partial-freeze: freezes amount_cents of the account's
// available funds (see ledger.FreezeAmountIn) while the rest of the
// account keeps posting. Malformed requests return 400; a freeze on a
// frozen, closed, or suspended account returns 403; an amount the
// available funds cannot cover returns 422. Freezing moves no money
// and does not bump the ledger version.
func (s *server) handlePartialFreezeAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	var req partialFreezeRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	if err := l.FreezeAmountInCtx(actx, ledger.AccountID(id), req.Currency, req.AmountCents); err != nil {
		switch {
		case errors.Is(err, ledger.ErrAccountClosed) || errors.Is(err, ledger.ErrAccountFrozen) || errors.Is(err, ledger.ErrAccountSuspended):
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrPartialFreezeExceedsAvailable):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	currency := req.Currency
	if currency == "" {
		currency = ledger.DefaultCurrency
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":         id,
		"currency":        currency,
		"frozen_cents":    l.PartialFrozenAmountIn(ledger.AccountID(id), currency),
		"available_cents": l.AvailableIn(ledger.AccountID(id), currency),
	})
}

// handlePartialUnfreezeAccount implements POST
// /accounts/{id}/partial-unfreeze: releases amount_cents of the
// account's partially frozen funds (see ledger.UnfreezeAmountIn).
// Releasing more than is frozen returns 422 and releases nothing;
// malformed requests return 400. Releasing is never blocked by a
// whole-account freeze, close, or suspension stop.
func (s *server) handlePartialUnfreezeAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	var req partialFreezeRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	l := s.ledgerFor(r)
	if err := l.UnfreezeAmountInCtx(actx, ledger.AccountID(id), req.Currency, req.AmountCents); err != nil {
		if errors.Is(err, ledger.ErrPartialFreezeExceedsFrozen) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	currency := req.Currency
	if currency == "" {
		currency = ledger.DefaultCurrency
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":         id,
		"currency":        currency,
		"frozen_cents":    l.PartialFrozenAmountIn(ledger.AccountID(id), currency),
		"available_cents": l.AvailableIn(ledger.AccountID(id), currency),
	})
}

// kycSetRequest is the body of POST /accounts/{id}/kyc: the KYC/尽调
// profile to install. Only status is required; risk_tier, verified_at,
// and expires_at are optional. The expired state cannot be set directly
// — it is derived by the expiry sweep.
type kycSetRequest struct {
	Status     string     `json:"status"`
	RiskTier   string     `json:"risk_tier"`
	VerifiedAt *time.Time `json:"verified_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
}

// handleSetKyc implements POST /accounts/{id}/kyc: installs (or
// replaces) the account's KYC profile. Returns the stored profile.
// Setting a profile is idempotent and does not bump the ledger version.
func (s *server) handleSetKyc(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	var req kycSetRequest
	if r.ContentLength != 0 {
		if !s.decodeJSONBody(w, r, &req) {
			return
		}
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	prof := ledger.KycProfile{
		Status:   ledger.KycStatus(req.Status),
		RiskTier: req.RiskTier,
	}
	if req.VerifiedAt != nil {
		prof.VerifiedAt = req.VerifiedAt.UTC()
	}
	if req.ExpiresAt != nil {
		prof.ExpiresAt = req.ExpiresAt.UTC()
	}
	if err := s.ledgerFor(r).SetKycCtx(actx, ledger.AccountID(id), prof); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	stored, _ := s.ledgerFor(r).GetKyc(ledger.AccountID(id))
	writeJSON(w, http.StatusOK, stored)
}

// handleGetKyc implements GET /accounts/{id}/kyc: returns the account's
// KYC profile, or 404 when the account has no profile (it posts as
// unverified).
func (s *server) handleGetKyc(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	prof, ok := s.ledgerFor(r).GetKyc(ledger.AccountID(id))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no KYC profile for account"})
		return
	}
	writeJSON(w, http.StatusOK, prof)
}

// handleExpireKyc implements POST /kyc/expire: the explicit operator
// sweep that moves every profile whose ExpiresAt has passed to the
// expired state. Returns the number of profiles expired. The write
// paths sweep lazily on their own; this endpoint is the scheduled
// "到期复核" twin.
func (s *server) handleExpireKyc(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	expired := s.ledgerFor(r).ExpireKyc(time.Now().UTC())
	writeJSON(w, http.StatusOK, map[string]any{"expired": expired})
}

// writeInvoiceError maps an invoice-domain error to its HTTP status:
// 404 for an unknown invoice, 409 for a duplicate invoice ID, 422 for
// a semantic rejection (voiding an invoice that already has payments,
// or amending a closed one),
// and reports whether err was an invoice-domain error at all. Field
// validation (400) is left to the caller via writePostError's default.
func writeInvoiceError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, ledger.ErrInvoiceNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, ledger.ErrDuplicateInvoiceID):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case errors.Is(err, ledger.ErrInvoiceHasPayments):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
	case errors.Is(err, ledger.ErrInvoiceNotOpen):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
	default:
		return false
	}
	return true
}

// uboOwnerRequest is one ownership link in the POST /accounts/{id}/ubo
// body: name is the natural person's name (kind "person") or the
// owning entity's account ID (kind "entity"); share_bp is the owner's
// share of the account in basis points (1..10000).
type uboOwnerRequest struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	ShareBP int64  `json:"share_bp"`
}

// uboSetRequest is the body of POST /accounts/{id}/ubo: the account's
// UBO/受益所有人 ownership declaration. An empty owners list is a
// valid declaration ("no beneficial owners declared").
type uboSetRequest struct {
	Owners []uboOwnerRequest `json:"owners"`
}

// handleSetUbo implements POST /accounts/{id}/ubo (LG-189): installs
// (or replaces) the account's UBO ownership declaration. Returns the
// stored declaration. Setting a declaration is idempotent and does
// not bump the ledger version; the change lands in the audit chain.
func (s *server) handleSetUbo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.metrics.UboSets.Add(1)
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	var req uboSetRequest
	if r.ContentLength != 0 {
		if !s.decodeJSONBody(w, r, &req) {
			return
		}
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	owners := make([]ledger.UboOwner, len(req.Owners))
	for i, o := range req.Owners {
		owners[i] = ledger.UboOwner{Name: o.Name, Kind: ledger.UboOwnerKind(o.Kind), ShareBP: o.ShareBP}
	}
	if err := s.ledgerFor(r).SetUboCtx(actx, ledger.AccountID(id), owners); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	stored, _ := s.ledgerFor(r).GetUbo(ledger.AccountID(id))
	writeJSON(w, http.StatusOK, stored)
}

// handleGetUbo implements GET /accounts/{id}/ubo (LG-189): returns the
// account's UBO ownership declaration, or 404 when the account has
// none.
func (s *server) handleGetUbo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	decl, ok := s.ledgerFor(r).GetUbo(ledger.AccountID(id))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no UBO declaration for account"})
		return
	}
	writeJSON(w, http.StatusOK, decl)
}

// handleResolveUbo implements GET /accounts/{id}/ubo/resolved
// (LG-189): penetrates the account's ownership chain down to the
// ultimate natural persons and reports each one's effective share,
// flagging the ones that reach the control threshold. A 404 means no
// declaration; a 422 means the chain is cyclic or too deep to resolve.
func (s *server) handleResolveUbo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	if _, ok := s.ledgerFor(r).GetUbo(ledger.AccountID(id)); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no UBO declaration for account"})
		return
	}
	res, err := s.ledgerFor(r).ResolveUbos(ledger.AccountID(id))
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ledger.ErrUboCycle), errors.Is(err, ledger.ErrUboTooDeep):
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// uboThresholdRequest is the body of POST /ubo/threshold: the
// ledger-wide substantive-control threshold in basis points
// (1..10000).
type uboThresholdRequest struct {
	ThresholdBP int64 `json:"threshold_bp"`
}

// handleSetUboThreshold implements POST /ubo/threshold (LG-189): sets
// the ledger-wide UBO substantive-control threshold. The change lands
// in the audit chain and does not bump the ledger version.
func (s *server) handleSetUboThreshold(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req uboThresholdRequest
	if r.ContentLength != 0 {
		if !s.decodeJSONBody(w, r, &req) {
			return
		}
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	if err := s.ledgerFor(r).SetUboControlThresholdCtx(actx, req.ThresholdBP); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"threshold_bp": s.ledgerFor(r).UboControlThreshold()})
}

// issueInvoiceRequest is the body of POST /invoices: the receivable to
// open. Only id, account, amount_cents, and due_date are required;
// currency defaults to USD, issued_at defaults to now.
type issueInvoiceRequest struct {
	ID          string     `json:"id"`
	Account     string     `json:"account"`
	Currency    string     `json:"currency"`
	AmountCents int64      `json:"amount_cents"`
	IssuedAt    *time.Time `json:"issued_at"`
	DueDate     *time.Time `json:"due_date"`
	Memo        string     `json:"memo"`
}

// handleIssueInvoice implements POST /invoices: opens a new receivable
// (status issued). Returns the issued invoice.
func (s *server) handleIssueInvoice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req issueInvoiceRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	inv := ledger.Invoice{
		ID:          req.ID,
		Account:     ledger.AccountID(req.Account),
		Currency:    req.Currency,
		AmountCents: req.AmountCents,
		Memo:        req.Memo,
	}
	if req.IssuedAt != nil {
		inv.IssuedAt = req.IssuedAt.UTC()
	}
	if req.DueDate != nil {
		inv.DueDate = req.DueDate.UTC()
	}
	issued, err := s.ledgerFor(r).IssueInvoiceCtx(actx, inv)
	if err != nil {
		if !writeInvoiceError(w, err) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusCreated, issued)
}

// handleGetInvoice implements GET /invoices/{id}: returns one invoice,
// or 404 when the ID is unknown.
func (s *server) handleGetInvoice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invoice id required"})
		return
	}
	inv, ok := s.ledgerFor(r).GetInvoice(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrInvoiceNotFound.Error()})
		return
	}
	writeJSON(w, http.StatusOK, inv)
}

// handleListInvoices implements GET /invoices: lists invoices,
// optionally filtered by ?account= and ?currency=, in (issued_at, id)
// order. ?status=issued|partial|paid|overdue|voided (LG-539) narrows
// the list to one lifecycle state — the overdue collections queue,
// the paid set, ... — composing with ?account=/?currency= as an
// intersection by invoice ID; a missing, empty, or whitespace-only
// value lists everything the other filters select, any other value
// is 400 invalid status (never an empty list), and a valid status
// with no match is {"invoices": []}, never null. The envelope is
// unchanged (no total). Read-only: no audit event, no metrics.
//
//	curl -s localhost:8080/invoices
//	curl -s 'localhost:8080/invoices?status=overdue'
//	curl -s 'localhost:8080/invoices?account=acme&status=paid'
func (s *server) handleListInvoices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	invoices := s.ledgerFor(r).ListInvoices(ledger.AccountID(q.Get("account")), q.Get("currency"))
	if status := strings.TrimSpace(q.Get("status")); status != "" {
		byStatus, err := s.ledgerFor(r).ListInvoicesByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want issued, partial, paid, overdue, or voided"})
			return
		}
		keep := make(map[string]struct{}, len(byStatus))
		for _, inv := range byStatus {
			keep[inv.ID] = struct{}{}
		}
		next := make([]ledger.Invoice, 0, len(invoices))
		for _, inv := range invoices {
			if _, ok := keep[inv.ID]; ok {
				next = append(next, inv)
			}
		}
		invoices = next
	}
	writeJSON(w, http.StatusOK, map[string]any{"invoices": invoices})
}

// applyInvoicePaymentRequest is the body of POST /invoices/apply: the
// payer account, the currency, and the cents to retire FIFO.
type applyInvoicePaymentRequest struct {
	Account     string `json:"account"`
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"`
}

// handleApplyInvoicePayment implements POST /invoices/apply: retires
// the account's open invoices FIFO and returns the per-invoice
// applications plus any remainder (overpayment).
func (s *server) handleApplyInvoicePayment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req applyInvoicePaymentRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	applied, remainder, err := s.ledgerFor(r).ApplyPaymentCtx(actx,
		ledger.AccountID(req.Account), req.Currency, req.AmountCents, time.Now().UTC())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"applied":         applied,
		"remainder_cents": remainder,
	})
}

// handleVoidInvoice implements POST /invoices/{id}/void: cancels an
// invoice that never received a payment. Voiding is idempotent.
func (s *server) handleVoidInvoice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invoice id required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	if err := s.ledgerFor(r).VoidInvoiceCtx(actx, id); err != nil {
		if !writeInvoiceError(w, err) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": "voided"})
}

// amendInvoiceDueDateRequest is the body of POST /invoices/{id}/due-date:
// the new due date. A missing due_date decodes to the zero time, which
// AmendInvoiceDueDate rejects with ErrInvalidInvoice (400).
type amendInvoiceDueDateRequest struct {
	DueDate *time.Time `json:"due_date"`
}

// handleAmendInvoiceDueDate implements POST /invoices/{id}/due-date
// (LG-271): revises an open invoice's due date. Returns the amended
// invoice.
func (s *server) handleAmendInvoiceDueDate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invoice id required"})
		return
	}
	var req amendInvoiceDueDateRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	var due time.Time
	if req.DueDate != nil {
		due = req.DueDate.UTC()
	}
	amended, err := s.ledgerFor(r).AmendInvoiceDueDateCtx(actx, id, due)
	if err != nil {
		if !writeInvoiceError(w, err) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendInvoiceMemoRequest is the body of POST /invoices/{id}/memo:
// the new memo. An absent memo decodes to "", which clears the
// annotation (an empty memo is valid).
type amendInvoiceMemoRequest struct {
	Memo string `json:"memo"`
}

// handleAmendInvoiceMemo implements POST /invoices/{id}/memo
// (LG-272): revises an open invoice's memo. Returns the amended
// invoice.
func (s *server) handleAmendInvoiceMemo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invoice id required"})
		return
	}
	var req amendInvoiceMemoRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendInvoiceMemoCtx(actx, id, req.Memo)
	if err != nil {
		if !writeInvoiceError(w, err) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendInvoiceCurrencyRequest is the body of POST /invoices/{id}/currency:
// the new currency. An absent currency decodes to "", which
// AmendInvoiceCurrency rejects with ErrInvalidCurrency (400) — an
// amendment names the currency explicitly, so there is no default.
type amendInvoiceCurrencyRequest struct {
	Currency string `json:"currency"`
}

// handleAmendInvoiceCurrency implements POST /invoices/{id}/currency
// (LG-276): revises an open invoice's currency. Returns the amended
// invoice.
func (s *server) handleAmendInvoiceCurrency(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invoice id required"})
		return
	}
	var req amendInvoiceCurrencyRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendInvoiceCurrencyCtx(actx, id, req.Currency)
	if err != nil {
		if !writeInvoiceError(w, err) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendInvoiceAmountRequest is the body of POST /invoices/{id}/amount:
// the new amount in cents. A missing amount_cents decodes to 0, which
// AmendInvoiceAmount rejects with ErrNonPositiveAmount (422).
type amendInvoiceAmountRequest struct {
	AmountCents int64 `json:"amount_cents"`
}

// handleAmendInvoiceAmount implements POST /invoices/{id}/amount
// (LG-282): revises an open, unpaid invoice's amount. Returns the
// amended invoice.
func (s *server) handleAmendInvoiceAmount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invoice id required"})
		return
	}
	var req amendInvoiceAmountRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendInvoiceAmountCtx(actx, id, req.AmountCents)
	if err != nil {
		// ErrNonPositiveAmount is not an invoice-register error, so
		// it has no writeInvoiceError mapping: a non-positive amount
		// is a well-formed request the ledger cannot apply (422),
		// not a malformed field (400).
		if errors.Is(err, ledger.ErrNonPositiveAmount) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if !writeInvoiceError(w, err) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// amendInvoiceAccountRequest is the body of POST /invoices/{id}/account:
// the new payer account. An absent account decodes to "", which
// AmendInvoiceAccount rejects with ErrInvalidInvoice (422).
type amendInvoiceAccountRequest struct {
	Account string `json:"account"`
}

// handleAmendInvoiceAccount implements POST /invoices/{id}/account
// (LG-283): revises an open, unpaid invoice's payer account. Returns
// the amended invoice.
func (s *server) handleAmendInvoiceAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invoice id required"})
		return
	}
	var req amendInvoiceAccountRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	amended, err := s.ledgerFor(r).AmendInvoiceAccountCtx(actx, id, ledger.AccountID(req.Account))
	if err != nil {
		// ErrInvalidInvoice is not an invoice-register error, so
		// it has no writeInvoiceError mapping: an empty account is
		// a well-formed request the ledger cannot apply (422),
		// not a malformed field (400) — the same treatment the
		// amount endpoint gives its value-gate error.
		if errors.Is(err, ledger.ErrInvalidInvoice) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if !writeInvoiceError(w, err) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, amended)
}

// handleSweepOverdueInvoices implements POST /invoices/sweep-overdue:
// moves every issued/partial invoice past its due date to overdue and
// returns their IDs.
func (s *server) handleSweepOverdueInvoices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	overdue := s.ledgerFor(r).SweepOverdueInvoices(time.Now().UTC())
	writeJSON(w, http.StatusOK, map[string]any{"overdue": overdue})
}

// handleSuspendAccount implements POST /accounts/{id}/suspend: the
// operator-facing operational pause. A suspended account rejects every
// new journal-writing request that names it as either leg with 403,
// while balance, snapshot, trial-balance, entries, chain verification,
// and the end-of-day reconcile keep working. Suspending is idempotent
// and does not bump the ledger version (balances are unchanged by a
// suspension).
func (s *server) handleSuspendAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	suspension, alreadySuspended, err := s.ledgerFor(r).SuspendAccountCtx(actx, ledger.AccountID(id))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !alreadySuspended {
		s.metrics.AccountSuspendsTotal.Add(1)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":           id,
		"suspended":         true,
		"already_suspended": alreadySuspended,
		"suspended_at":      suspension.SuspendedAt.UTC().Format(time.RFC3339),
	})
}

// handleResumeAccount implements POST /accounts/{id}/resume: lifts a
// suspension applied with POST /accounts/{id}/suspend. Resuming an
// account that is not suspended is a no-op.
func (s *server) handleResumeAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	resumed := s.ledgerFor(r).ResumeAccountCtx(actx, ledger.AccountID(id))
	writeJSON(w, http.StatusOK, map[string]any{"account": id, "suspended": false, "resumed": resumed})
}

// registerVirtualAccountRequest is the POST /virtual-accounts body.
type registerVirtualAccountRequest struct {
	VAN    ledger.AccountID `json:"van"`
	Parent ledger.AccountID `json:"parent"`
}

// handleRegisterVirtualAccount implements POST /virtual-accounts:
// registers (or re-registers) a van -> parent mapping (see
// ledger.RegisterVirtualAccount). Strict JSON, size-limited body (see
// decodeJSONBody). A validation failure is a 400; re-registering an
// identical mapping is an idempotent no-op. The response carries the
// mapping and the mapping version counter.
func (s *server) handleRegisterVirtualAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req registerVirtualAccountRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	l := s.ledgerFor(r)
	if err := l.RegisterVirtualAccount(req.VAN, req.Parent); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	parent, _ := l.VirtualAccountParent(req.VAN)
	writeJSON(w, http.StatusOK, map[string]any{
		"van":     string(req.VAN),
		"parent":  string(parent),
		"version": l.VirtualAccountVersion(),
	})
}

// handleListVirtualAccounts implements GET /virtual-accounts: every
// van -> parent mapping, sorted by VAN, plus the mapping version
// counter. The optional ?parent= filter narrows the list to the VANs
// attributing to one parent account (exact match); an empty or
// whitespace-only value lists everything, and an unknown parent yields
// an empty list rather than a 404. The version stays the global
// mapping counter either way.
func (s *server) handleListVirtualAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	l := s.ledgerFor(r)
	var mappings []ledger.VirtualAccount
	if parent := strings.TrimSpace(r.URL.Query().Get("parent")); parent != "" {
		mappings = l.ListVirtualAccountsByParent(ledger.AccountID(parent))
	} else {
		mappings = l.ListVirtualAccounts()
	}
	rows := make([]map[string]string, 0, len(mappings))
	for _, m := range mappings {
		rows = append(rows, map[string]string{"van": string(m.VAN), "parent": string(m.Parent)})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"virtual_accounts": rows,
		"version":          l.VirtualAccountVersion(),
	})
}

// handleUnregisterVirtualAccount implements DELETE
// /virtual-accounts/{van}: removes the mapping (see
// ledger.UnregisterVirtualAccount). Unregistering an unknown VAN is an
// idempotent no-op reporting deleted=false, like unfreezing a
// never-frozen account.
func (s *server) handleUnregisterVirtualAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	van := r.PathValue("van")
	if van == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "van required"})
		return
	}
	l := s.ledgerFor(r)
	_, had := l.VirtualAccountParent(ledger.AccountID(van))
	if err := l.UnregisterVirtualAccount(ledger.AccountID(van)); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"van":     van,
		"deleted": had,
		"version": l.VirtualAccountVersion(),
	})
}

// handleCloseAccount implements POST /accounts/{id}/close: the
// terminal account lifecycle state (see ledger.CloseAccount). A closed
// account rejects every new POST /entries, POST /transfers, hold,
// sweep, merge, reversal, batch, and closing entry through it with 403,
// while balance, snapshot, trial-balance, entries, chain verification,
// and the end-of-day reconcile keep working. Closing is irreversible —
// there is no unclose — and idempotent: re-closing returns the original
// closure record (with "already_closed": true) instead of failing.
//
// The optional {"cascade": true} body closes the account's whole
// sub-account subtree (see ledger.SetParent) in the same call, the
// merchant-offboarding path.
func (s *server) handleCloseAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	var req struct {
		Cascade bool `json:"cascade"`
	}
	if r.ContentLength != 0 {
		if !s.decodeJSONBody(w, r, &req) {
			return
		}
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	closure, alreadyClosed, err := s.ledgerFor(r).CloseAccountCtx(actx, ledger.AccountID(id), req.Cascade)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !alreadyClosed {
		s.metrics.AccountClosesTotal.Add(1)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":        id,
		"closed":         true,
		"already_closed": alreadyClosed,
		"closed_at":      closure.ClosedAt.UTC().Format(time.RFC3339),
		"cascade":        req.Cascade,
	})
}

// setJournalRuleRequest is the body of PUT /rules/{id}: the rule fields.
// The rule ID comes from the path.
type setJournalRuleRequest struct {
	Enabled            bool             `json:"enabled"`
	Description        string           `json:"description,omitempty"`
	MatchDebitAccount  ledger.AccountID `json:"match_debit_account,omitempty"`
	MatchCreditAccount ledger.AccountID `json:"match_credit_account,omitempty"`
	MatchCurrency      string           `json:"match_currency,omitempty"`
	MinAmountCents     int64            `json:"min_amount_cents,omitempty"`
	MaxAmountCents     int64            `json:"max_amount_cents,omitempty"`
	Legs               []ledger.RuleLeg `json:"legs"`
}

// handleSetJournalRule implements PUT /rules/{id}: creates or replaces an
// opt-in automatic journaling rule (see ledger.SetJournalRule). An
// illegal rule fails 400 with the validation error and stores nothing;
// rule changes are recorded in the structured audit log (op "rule_set").
func (s *server) handleSetJournalRule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	s.metrics.JournalRuleSetsTotal.Add(1)

	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rule id required"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req setJournalRuleRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	rule := ledger.JournalRule{
		ID:                 id,
		Enabled:            req.Enabled,
		Description:        req.Description,
		MatchDebitAccount:  req.MatchDebitAccount,
		MatchCreditAccount: req.MatchCreditAccount,
		MatchCurrency:      req.MatchCurrency,
		MinAmountCents:     req.MinAmountCents,
		MaxAmountCents:     req.MaxAmountCents,
		Legs:               req.Legs,
	}
	if err := s.ledgerFor(r).SetJournalRule(rule); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	stored, _ := s.ledgerFor(r).GetJournalRule(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"rule":         stored,
		"rule_version": s.ledgerFor(r).JournalRuleVersion(),
	})
}

// handleDeleteJournalRule implements DELETE /rules/{id}: removes an
// automatic journaling rule. Deleting a rule that was never set is a
// no-op reporting deleted=false. The change is recorded in the structured
// audit log (op "rule_delete").
func (s *server) handleDeleteJournalRule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	s.metrics.JournalRuleDeletesTotal.Add(1)

	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rule id required"})
		return
	}
	deleted := s.ledgerFor(r).DeleteJournalRule(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":      deleted,
		"rule_version": s.ledgerFor(r).JournalRuleVersion(),
	})
}

// handleListJournalRules implements GET /rules: lists the installed
// automatic journaling rules, sorted by rule ID, with the rule-set
// mutation counter. The optional ?enabled= narrows the list to the
// rules currently in effect (true) or the disabled ones (false), so
// an operator auditing which rules are live need not pull the full
// set and filter client-side. A missing, empty, or whitespace-only
// value means no filtering; any other value is 400 invalid enabled
// (never silently the full set), and a valid filter with no match
// is {"rules": []}, never null. rule_version stays the full-set
// mutation counter and does not change with the filter. Read-only:
// no audit event, no metrics.
//
//	curl -s localhost:8080/rules
//	curl -s 'localhost:8080/rules?enabled=true'
func (s *server) handleListJournalRules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	enabled := strings.TrimSpace(r.URL.Query().Get("enabled"))
	var rules []ledger.JournalRule
	switch enabled {
	case "":
		rules = s.ledgerFor(r).JournalRules()
	case "true":
		rules = s.ledgerFor(r).JournalRulesByEnabled(true)
	case "false":
		rules = s.ledgerFor(r).JournalRulesByEnabled(false)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid enabled: want true or false"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rules":        rules,
		"rule_version": s.ledgerFor(r).JournalRuleVersion(),
	})
}

// setVelocityLimitRequest is the body of PUT /velocity-limits: one
// rolling velocity limit. window is a Go duration string ("10m",
// "24h"); a non-positive max_count / max_amount_cents disables that
// dimension; at least one must be positive.
type setVelocityLimitRequest struct {
	Account        string `json:"account"`
	Currency       string `json:"currency"`
	Window         string `json:"window"`
	MaxCount       int64  `json:"max_count"`
	MaxAmountCents int64  `json:"max_amount_cents"`
}

// handleSetVelocityLimit implements PUT /velocity-limits: creates or
// replaces the rolling velocity limit for one account and currency
// (see ledger.SetVelocityLimit). Structural: no version bump. A 400
// reports the validation failure; the request never half-applies.
func (s *server) handleSetVelocityLimit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req setVelocityLimitRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	if req.Account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account required"})
		return
	}
	window, err := time.ParseDuration(req.Window)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "window must be a Go duration (e.g. 10m, 24h)"})
		return
	}
	if err := s.ledgerFor(r).SetVelocityLimit(ledger.AccountID(req.Account), req.Currency, window, req.MaxCount, req.MaxAmountCents); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	lim, _ := s.ledgerFor(r).VelocityLimit(ledger.AccountID(req.Account), req.Currency)
	writeJSON(w, http.StatusOK, velocityLimitJSON(lim))
}

// handleClearVelocityLimit implements DELETE /velocity-limits: removes
// the rolling velocity limit for ?account=&currency=. Clearing a limit
// that was never set is a no-op 200.
func (s *server) handleClearVelocityLimit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	account := r.URL.Query().Get("account")
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account query param required"})
		return
	}
	s.ledgerFor(r).ClearVelocityLimit(ledger.AccountID(account), r.URL.Query().Get("currency"))
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

// handleListVelocityLimits implements GET /velocity-limits: lists every
// configured rolling velocity limit, sorted by (account, currency).
// ?account= and ?currency= (LG-540) narrow the list to one payer
// across every currency, or one currency across every payer (exact,
// case-sensitive, no currency normalization, TrimSpace'd; missing,
// empty, or whitespace-only means no filter, an unknown account or
// lowercase currency is an empty list, never 400). Present filters
// compose as an intersection by the (account, currency) key. The
// envelope stays {"velocity_limits": [...]}, empty is [], never
// null. Read-only: no audit event, no metrics.
func (s *server) handleListVelocityLimits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	var lists [][]ledger.VelocityLimit
	if account != "" {
		lists = append(lists, s.ledgerFor(r).VelocityLimitsByAccount(account))
	}
	if currency != "" {
		lists = append(lists, s.ledgerFor(r).VelocityLimitsByCurrency(currency))
	}
	var limits []ledger.VelocityLimit
	if len(lists) == 0 {
		limits = s.ledgerFor(r).VelocityLimits()
	} else {
		type limitKey struct {
			account  ledger.AccountID
			currency string
		}
		keep := make(map[limitKey]struct{}, len(lists[0]))
		for _, row := range lists[0] {
			keep[limitKey{row.Account, row.Currency}] = struct{}{}
		}
		for _, list := range lists[1:] {
			next := make(map[limitKey]struct{}, len(list))
			for _, row := range list {
				key := limitKey{row.Account, row.Currency}
				if _, ok := keep[key]; ok {
					next[key] = struct{}{}
				}
			}
			keep = next
		}
		limits = make([]ledger.VelocityLimit, 0, len(lists[0]))
		for _, row := range lists[0] {
			if _, ok := keep[limitKey{row.Account, row.Currency}]; ok {
				limits = append(limits, row)
			}
		}
	}
	out := make([]map[string]any, 0, len(limits))
	for _, lim := range limits {
		out = append(out, velocityLimitJSON(lim))
	}
	writeJSON(w, http.StatusOK, map[string]any{"velocity_limits": out})
}

// handleVelocityLimitUsage implements GET /velocity-limits/usage: the
// current rolling-window usage for ?account=&currency=&direction=
// (inflow|outflow, default outflow). Operator observability for the
// velocity gate — a 404 names an account with no configured limit.
func (s *server) handleVelocityLimitUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	account := r.URL.Query().Get("account")
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account query param required"})
		return
	}
	dir := ledger.VelocityOutflow
	switch d := r.URL.Query().Get("direction"); d {
	case "", "outflow":
	case "inflow":
		dir = ledger.VelocityInflow
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "direction must be inflow or outflow"})
		return
	}
	usage, ok := s.ledgerFor(r).VelocityUsageOf(ledger.AccountID(account), r.URL.Query().Get("currency"), dir)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no velocity limit configured for account"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":          string(usage.Account),
		"currency":         usage.Currency,
		"direction":        string(usage.Direction),
		"window":           usage.Window.String(),
		"window_start":     usage.WindowStart.UTC().Format(time.RFC3339),
		"window_end":       usage.WindowEnd.UTC().Format(time.RFC3339),
		"max_count":        usage.MaxCount,
		"max_amount_cents": usage.MaxAmountCents,
		"count":            usage.Count,
		"amount_cents":     usage.AmountCents,
	})
}

// handleAccountBudget implements GET /accounts/{id}/budget (LG-613):
// the monthly spend budget usage readback for one account, the budget
// gate's counterpart to GET /velocity-limits/usage. ?currency=
// defaults to the ledger default currency (case-insensitive; stored
// codes are uppercase ISO 4217, and the AccountBudget/MonthlySpend
// accessors do not normalize, so the handler trims and uppercases
// first — a malformed code is a 400). ?month= defaults to the
// current UTC month and must be strict YYYY-MM (a malformed month is
// a 400). An account with no budget configured in that currency is a
// 404, mirroring the velocity usage read. The envelope is
// {account, currency, month, budget_cents, spent_cents,
// remaining_cents}; spent includes spend reserved by pending
// dual-control reviews (see ledger.MonthlySpend), and
// remaining_cents is budget minus spent unclamped, so a month whose
// reserved spend exceeds a since-lowered budget reports a negative
// remainder rather than hiding the over-reservation. Purely
// read-only: it never sets or clears a budget (SetAccountBudget /
// ClearAccountBudget stay on the Go API and env assembly), triggers
// no BudgetPace alert (that call emits an audit event), books
// nothing, and emits no audit event. The API-key scope gate needs
// read:ledger for every GET, so this read is covered exactly like
// the other account reads (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/accounts/cust-123/budget
//	curl -s 'localhost:8080/accounts/cust-123/budget?currency=EUR&month=2026-03'
func (s *server) handleAccountBudget(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	currency := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("currency")))
	if currency == "" {
		currency = ledger.DefaultCurrency
	} else {
		valid := len(currency) == 3
		for i := 0; valid && i < len(currency); i++ {
			valid = currency[i] >= 'A' && currency[i] <= 'Z'
		}
		if !valid {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid currency code: " + currency})
			return
		}
	}
	month := strings.TrimSpace(r.URL.Query().Get("month"))
	if month == "" {
		month = time.Now().UTC().Format("2006-01")
	} else if parsed, err := time.Parse("2006-01", month); err != nil || parsed.Format("2006-01") != month {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid month: " + month})
		return
	}
	l := s.ledgerFor(r)
	budget, ok := l.AccountBudget(ledger.AccountID(id), currency)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no monthly spend budget configured for account"})
		return
	}
	spent := l.MonthlySpend(ledger.AccountID(id), currency, month)
	writeJSON(w, http.StatusOK, map[string]any{
		"account":         id,
		"currency":        currency,
		"month":           month,
		"budget_cents":    budget,
		"spent_cents":     spent,
		"remaining_cents": budget - spent,
	})
}

// velocityLimitJSON renders a ledger.VelocityLimit with the window as
// a human-readable duration string.
func velocityLimitJSON(lim ledger.VelocityLimit) map[string]any {
	return map[string]any{
		"account":          string(lim.Account),
		"currency":         lim.Currency,
		"window":           lim.Window.String(),
		"max_count":        lim.MaxCount,
		"max_amount_cents": lim.MaxAmountCents,
	}
}

// handleClosePeriod implements POST /periods/{id}/close: locks the
// accounting period id ("YYYY-MM", UTC month). Journal entries whose
// timestamp falls in a closed period are rejected with 422
// (ErrPeriodClosed) by every journal-writing operation, so a closed
// month's books cannot change — the compliance boundary for backdated
// postings. Closing is idempotent; a malformed period ID fails 400.
//
// With ?closing=true the close also books the period's closing entries
// (see ledger.ClosePeriodWithClosing): configured P&L accounts are
// zeroed into the retained-earnings account, dated at the next month's
// first instant. Without closing accounts configured the request fails
// 400; a gate failure (frozen account, overdraft, daily limit, next
// month closed) fails 422/403 and leaves the period open.
func (s *server) handleClosePeriod(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "period id required"})
		return
	}
	s.metrics.PeriodClosesTotal.Add(1)
	requirePreflightClean := r.URL.Query().Get("preflight_clean") == "true"
	if r.URL.Query().Get("closing") == "true" {
		if requirePreflightClean {
			// The closing path has no ledger-level gate variant: run
			// the scan here and refuse before booking anything. Unlike
			// the plain path (see ClosePeriodWithPreflight) the
			// refusal is not audit-logged — the 422 body carries the
			// blocker codes, and the operator can re-run the scan via
			// POST /periods/{id}/preflight.
			rep, perr := s.ledgerFor(r).ClosePeriodPreflight(time.Now().UTC(), id)
			if perr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": perr.Error()})
				return
			}
			if len(rep.Blockers) > 0 {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
					"error":    ledger.ErrPeriodPreflightBlocked.Error(),
					"blockers": rep.Blockers,
				})
				return
			}
		}
		receipt, err := s.ledgerFor(r).ClosePeriodWithClosing(id)
		if err != nil {
			switch {
			case errors.Is(err, ledger.ErrClosingNotConfigured),
				errors.Is(err, ledger.ErrInvalidPeriodID),
				errors.Is(err, ledger.ErrClosingRetainedInPLAccounts),
				errors.Is(err, ledger.ErrClosingEmptyAccount):
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrClosingIDConflict):
				writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrAccountClosed):
				s.metrics.ClosedRejections.Add(1)
				writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrAccountFrozen):
				s.metrics.FrozenRejections.Add(1)
				writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrAccountSuspended):
				s.metrics.SuspendedRejections.Add(1)
				writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrAccountOverdraft):
				s.metrics.OverdraftRejections.Add(1)
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrCreditLimitExceeded):
				s.metrics.CreditLimitRejections.Add(1)
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrInsufficientCollateral):
				s.metrics.CollateralRejections.Add(1)
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrDailyLimitExceeded):
				s.metrics.DailyLimitRejections.Add(1)
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrBudgetExceeded):
				s.metrics.BudgetRejections.Add(1)
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrPeriodClosed):
				s.metrics.PeriodRejections.Add(1)
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			default:
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			return
		}
		s.metrics.ClosingEntriesTotal.Add(uint64(len(receipt.Entries)))
		writeJSON(w, http.StatusOK, map[string]any{
			"period":         receipt.Period,
			"closed":         receipt.Closed,
			"closing":        true,
			"already_closed": receipt.AlreadyClosed,
			"entries":        receipt.Entries,
		})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	if err := s.ledgerFor(r).ClosePeriodWithPreflight(actx, id, requirePreflightClean); err != nil {
		if errors.Is(err, ledger.ErrPeriodPreflightBlocked) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"period": id, "closed": true})
}

// handlePeriodPreflight implements POST /periods/{id}/preflight: the
// read-only close-readiness check (see ledger.ClosePeriodPreflight). It
// reports the blockers and warnings that would make a period close
// unclean, without changing anything: no version bump, no journal rows,
// no audit events. A malformed period ID fails 400.
func (s *server) handlePeriodPreflight(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "period id required"})
		return
	}
	s.metrics.PeriodPreflightRunsTotal.Add(1)
	rep, err := s.ledgerFor(r).ClosePeriodPreflight(time.Now().UTC(), id)
	if err != nil {
		if errors.Is(err, ledger.ErrInvalidPeriodID) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// handleReopenPeriod implements POST /periods/{id}/reopen: unlocks a
// period previously closed with POST /periods/{id}/close, so postings
// dated in that month are accepted again. Reopening a period that was
// never closed is a no-op.
func (s *server) handleReopenPeriod(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "period id required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	if err := s.ledgerFor(r).ReopenPeriodCtx(actx, id); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"period": id, "closed": false})
}

// handleListClosedPeriods implements GET /closed-periods
// (LG-592): the currently locked accounting periods
// ("YYYY-MM"), sorted ascending (the accessor's order), in
// a {"closed_periods": [...]} envelope, so an operator can
// verify out of process exactly which months are locked
// after a close instead of probing postings one by one or
// reading the auto-close plan list. With nothing locked the
// list is empty ([], never null), not a 404. Pure read: it
// closes and reopens nothing, triggers no auto-close plan,
// returns no per-period entry statistics, emits no audit
// event, and changes no state. Closing and reopening stay
// on POST /periods/{id}/close and /reopen. The API-key
// scope gate needs read:ledger for every GET, so the bare
// list is covered exactly like the other operator reads
// (see apiKeyRequiredScope).
//
//	curl -s localhost:8080/closed-periods
func (s *server) handleListClosedPeriods(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	periods := s.ledgerFor(r).ClosedPeriods()
	if periods == nil {
		periods = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"closed_periods": periods})
}

// handleListGiftCardMovements implements
// GET /gift-card-movements?card_no= (LG-593): one card's
// movement log (issue, redeem, and breakage rows with
// kind/card_no/amount_cents/balance_cents/at) in append
// order, in a {"gift_card_movements": [...]} envelope, so
// support can verify a single card's balance history out of
// process instead of trusting the current balance alone.
// card_no is required: a missing or blank value is a 400,
// never an unfiltered dump of every card's movements. An
// unknown card number is an empty list ([], never null),
// not a 404, matching the accessor. Pure read: it issues
// and redeems nothing, triggers no breakage sweep, returns
// no cardholder identity, emits no audit event, and changes
// no state; issuing and redeeming stay on the Go API. The
// API-key scope gate needs read:ledger for every GET, so
// the list is covered exactly like the other operator reads
// (see apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/gift-card-movements?card_no=GC-1'
func (s *server) handleListGiftCardMovements(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cardNo := strings.TrimSpace(r.URL.Query().Get("card_no"))
	if cardNo == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "card_no required"})
		return
	}
	movements := s.ledgerFor(r).GiftCardMovements(cardNo)
	if movements == nil {
		movements = []ledger.GiftCardMovement{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"gift_card_movements": movements})
}

// handleGetGiftCard implements GET /gift-cards/{card_no}
// (LG-614): read back one card's current record (currency,
// face/balance/breakage cents, status, issued and
// last-activity times) in a {"gift_card": {...}} envelope, so
// support can tell an exhausted card from an expired one and
// verify the confirmed breakage and residual out of process
// instead of inferring state from the movement log alone. An
// unknown card number is a 404 with the ErrUnknownGiftCard
// wording — unlike the movements list, which answers an
// unknown card with an empty list. Terminal exhausted and
// expired cards stay readable. Pure read: it issues and
// redeems nothing, triggers no breakage sweep, returns no
// cardholder identity (the record carries none), emits no
// audit event, and changes no state; issuing, redeeming, and
// breakage stay on the Go API. The API-key scope gate needs
// read:ledger for every GET, so the readback is covered
// exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/gift-cards/GC-1'
func (s *server) handleGetGiftCard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	card, ok := s.ledgerFor(r).GiftCard(r.PathValue("card_no"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrUnknownGiftCard.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"gift_card": card})
}

// handleListDeferredRevenueMovements implements
// GET /deferred-revenue-movements?contract_id= (LG-594): one
// contract's movement log (receive, recognize, and terminate
// rows with kind/contract_id/amount_cents/status/actor/at) in
// append order, in a {"deferred_revenue_movements": [...]}
// envelope, so finance can verify how a single contract's
// recognized_cents accumulated out of process instead of
// reconstructing it from the audit log. contract_id is
// required: a missing or blank value is a 400, never an
// unfiltered dump of every contract's movements. An unknown
// contract is an empty list ([], never null), not a 404,
// matching the accessor. Pure read: it receives, recognizes,
// and terminates nothing, returns no customer identity beyond
// the movement rows' own fields, emits no audit event, and
// changes no state; receiving and recognizing stay on the Go
// API. The API-key scope gate needs read:ledger for every GET,
// so the list is covered exactly like the other operator reads
// (see apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/deferred-revenue-movements?contract_id=defrev-0001'
func (s *server) handleListDeferredRevenueMovements(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	contractID := strings.TrimSpace(r.URL.Query().Get("contract_id"))
	if contractID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "contract_id required"})
		return
	}
	movements := s.ledgerFor(r).DeferredRevenueMovements(contractID)
	if movements == nil {
		movements = []ledger.DeferredRevenueMovement{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"deferred_revenue_movements": movements})
}

// handleListExpenseMovements implements
// GET /expense-movements?expense_id= (LG-595): one claim's
// movement log (submit, approve, reject, and reimburse rows
// with kind/expense_id/amount_cents/status/actor/at) in append
// order, in a {"expense_movements": [...]} envelope, so
// finance can verify who approved a single reimbursement and
// when it was paid out of process instead of reconstructing it
// from the audit log. expense_id is required: a missing or
// blank value is a 400, never an unfiltered dump of every
// claim's movements. An unknown claim is an empty list ([],
// never null), not a 404, matching the accessor. Pure read: it
// submits, approves, rejects, and reimburses nothing, returns
// no employee identity beyond the movement rows' own actor
// field, emits no audit event, and changes no state;
// submitting and deciding stay on the Go API. The API-key
// scope gate needs read:ledger for every GET, so the list is
// covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/expense-movements?expense_id=EXP-001'
func (s *server) handleListExpenseMovements(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	expenseID := strings.TrimSpace(r.URL.Query().Get("expense_id"))
	if expenseID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expense_id required"})
		return
	}
	movements := s.ledgerFor(r).ExpenseMovements(expenseID)
	if movements == nil {
		movements = []ledger.ExpenseMovement{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"expense_movements": movements})
}

// handleListLoyaltyMovements implements
// GET /loyalty-movements?account=&program= (LG-596): one
// (account, program) pair's points movement log (issue,
// redeem, and expire rows with kind/account/program/points/
// cash_cents/cash_account/at) in append order, in a
// {"loyalty_movements": [...]} envelope, so support can
// verify how a single account's points balance changed and
// what expired into breakage out of process instead of
// reconstructing it from the audit log. Both account and
// program are required: a missing or blank value for either
// is a 400, never an unfiltered dump of every account's
// movements. An unknown (account, program) pair is an empty
// list ([], never null), not a 404, matching the accessor.
// Pure read: it registers no program, issues and redeems no
// points, triggers no expiry sweep, returns no cardholder
// identity beyond the movement rows' own fields, emits no
// audit event, and changes no state; issuing, redeeming, and
// expiring stay on the Go API. The API-key scope gate needs
// read:ledger for every GET, so the list is covered exactly
// like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/loyalty-movements?account=acct-1&program=gold'
func (s *server) handleListLoyaltyMovements(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account required"})
		return
	}
	program := strings.TrimSpace(r.URL.Query().Get("program"))
	if program == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "program required"})
		return
	}
	movements := s.ledgerFor(r).LoyaltyMovements(ledger.AccountID(account), program)
	if movements == nil {
		movements = []ledger.LoyaltyMovement{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"loyalty_movements": movements})
}

// handleListPayoutChargeRequests implements
// GET /payout-charge-requests?payout_id= (LG-597): one
// payout's recorded MT191 charge requests (msg_id/payout_id/
// currency/amount_cents/details/status/actor/applied_at) in
// apply order, in a {"payout_charge_requests": [...]}
// envelope, so the operator can see the pending decision
// queue for a payout out of process instead of only learning
// of a request when it was applied. payout_id is required: a
// missing or blank value is a 400, never an unfiltered dump
// of every payout's requests. An unknown payout (or one with
// no requests recorded) is an empty list ([], never null),
// not a 404, matching the accessor. Pure read: it decides
// nothing, debits no charge, posts no entry, emits no audit
// event, and changes no state; applying a request stays on
// POST /exports/mt191/apply and any approval or refusal is a
// separate operator action. The API-key scope gate needs
// read:ledger for every GET, so the list is covered exactly
// like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/payout-charge-requests?payout_id=po-1'
func (s *server) handleListPayoutChargeRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	payoutID := strings.TrimSpace(r.URL.Query().Get("payout_id"))
	if payoutID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout_id required"})
		return
	}
	requests, _ := s.ledgerFor(r).GetPayoutChargeRequests(payoutID)
	if requests == nil {
		requests = []ledger.PayoutChargeRequest{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"payout_charge_requests": requests})
}

// handleListPayoutCharges implements
// GET /payout-charges?payout_id= (LG-598): one payout's
// recorded MT190 charge advices (msg_id/payout_id/currency/
// amount_cents/value_date/details/actor/applied_at) in apply
// order, in a {"payout_charges": [...]} envelope, so finance
// can reconcile a correspondent bank's fee advices against a
// payout out of process instead of only learning of an advice
// when it was applied. payout_id is required: a missing or
// blank value is a 400, never an unfiltered dump of every
// payout's advices. An unknown payout (or one with no advices
// recorded) is an empty list ([], never null), not a 404,
// matching the accessor. Pure read: an advice is evidence,
// not a debit instruction -- it posts no entry, debits no
// charge, emits no audit event, and changes no state;
// applying an advice stays on POST /exports/mt190/apply. The
// API-key scope gate needs read:ledger for every GET, so the
// list is covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/payout-charges?payout_id=po-1'
func (s *server) handleListPayoutCharges(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	payoutID := strings.TrimSpace(r.URL.Query().Get("payout_id"))
	if payoutID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout_id required"})
		return
	}
	charges, _ := s.ledgerFor(r).GetPayoutCharges(payoutID)
	if charges == nil {
		charges = []ledger.PayoutChargeAdvice{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"payout_charges": charges})
}

// handleListMT202Charges implements
// GET /mt202-charges?mt202_ref= (LG-599): one MT202
// instruction's recorded MT290 charge advices
// (msg_id/mt202_ref/currency/amount_cents/details/actor/
// applied_at) in apply order, in a {"mt202_charges": [...]}
// envelope, so finance can reconcile a correspondent bank's
// fee advices against an MT202 out of process instead of only
// learning of an advice when it was applied -- the MT202-side
// counterpart of GET /payout-charges (LG-598). mt202_ref is
// required: a missing or blank value is a 400, never an
// unfiltered dump of every MT202's advices. An unknown MT202
// (or one with no advices recorded) is an empty list ([],
// never null), not a 404, matching the accessor. Pure read:
// an advice is evidence, not a debit instruction -- it posts
// no entry, debits no charge, emits no audit event, and
// changes no state; applying an advice stays on
// POST /exports/mt290/apply. The API-key scope gate needs
// read:ledger for every GET, so the list is covered exactly
// like the other operator reads (see apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/mt202-charges?mt202_ref=MT202-1'
func (s *server) handleListMT202Charges(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	mt202Ref := strings.TrimSpace(r.URL.Query().Get("mt202_ref"))
	if mt202Ref == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mt202_ref required"})
		return
	}
	charges, _ := s.ledgerFor(r).GetMT202Charges(mt202Ref)
	if charges == nil {
		charges = []ledger.MT202ChargeAdvice{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"mt202_charges": charges})
}

// handleListRebateSettlement implements
// GET /rebate-settlement?month= (LG-600): one month's stored
// maker-rebate accrual schedule (account/month/volume_cents/
// tier_index/rebate_bps/rebate_cents/wash_excluded_cents/
// wash_excluded_trades) in account order, in a
// {"rebate_settlement": [...], "settled": bool} envelope, so
// finance can reconcile what each maker accrued -- and what
// wash volume was excluded -- out of process instead of only
// seeing the schedule when the month was settled. month is
// required: a missing or blank value is a 400, never an
// unfiltered dump, and a malformed month (not YYYY-MM) is a
// 400 carrying ErrInvalidRebateMonth. The settled flag
// distinguishes an unsettled month (200 [], settled=false,
// not a 404) from a settled zero-activity month (200 [],
// settled=true). Pure read: it settles nothing, closes no
// month, prices no quote, and emits no audit event; settling
// stays on the Go API (SettleMakerRebates). The API-key scope
// gate needs read:ledger for every GET, so the list is
// covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/rebate-settlement?month=2026-11'
func (s *server) handleListRebateSettlement(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	month := strings.TrimSpace(r.URL.Query().Get("month"))
	if month == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "month required"})
		return
	}
	rows, settled, err := s.ledgerFor(r).MakerRebateSettlement(month)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if rows == nil {
		rows = []ledger.RebateQuote{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rebate_settlement": rows, "settled": settled})
}

// handleListReportRuns implements
// GET /report-runs?schedule_id=&limit= (LG-601): one report
// subscription's bounded run history (schedule_id/run_seq/
// kind/due_at/fired_at/status/error/report_bytes/
// skipped_runs), newest first, in a {"report_runs": [...]}
// envelope, so compliance can check out of process whether a
// recurring report actually ran, why a run failed, and how
// many nominal runs were skipped -- until now ListReportRuns
// was Go API only and no report-schedule route existed at
// all, unlike transfer schedules (GET
// /transfer-schedules/{id}/runs). schedule_id is required: a
// missing or blank value is a 400, never an unfiltered dump.
// limit is optional: absent or 0 lists the whole retained
// history, a non-integer or negative value is a 400 (the
// handleListScheduleRuns convention). An unknown schedule is
// a 404 (the accessor's error semantics, like the transfer
// runs list), while a known schedule with no runs yet is
// 200 [], never null. Pure read: it triggers no sweep,
// generation, or delivery, emits no audit event, and returns
// run metadata only -- never the report body or the sink
// credential; creating/pausing/cancelling subscriptions stays
// on the Go API. The API-key scope gate needs read:ledger
// for every GET, so the list is covered exactly like the
// other operator reads (see apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/report-runs?schedule_id=daily-reconcile'
//	curl -s 'localhost:8080/report-runs?schedule_id=daily-reconcile&limit=10'
func (s *server) handleListReportRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("schedule_id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "schedule_id required"})
		return
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid limit: must be a non-negative integer"})
			return
		}
	}
	runs, err := s.ledgerFor(r).ListReportRuns(id, limit)
	if err != nil {
		if errors.Is(err, ledger.ErrReportScheduleNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if runs == nil {
		runs = []ledger.ReportRun{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"report_runs": runs})
}

// handleGetReportSchedule implements
// GET /report-schedules/{id} (LG-615): read back one report
// subscription itself (kind/params/interval as a duration
// string/next_run_at/ends_at/sink/status/run_seq/created_at)
// in a {"report_schedule": {...}} envelope, so operations can
// tell out of process whether a missing report means the
// subscription is paused, cancelled, completed, or pointed at
// the wrong sink -- until now GetReportSchedule was Go API
// only and the report family exposed just the run history
// (GET /report-runs, LG-601), unlike transfer schedules which
// already have a single-record read. An unknown id is a 404
// with the ErrReportScheduleNotFound wording, matching the
// run-history list. Paused, cancelled, and completed
// subscriptions stay readable. The sink returns only its
// url or dir: the signing secret never serializes
// (json:"-"). Pure read: it triggers no sweep, generation,
// or delivery, returns no report body, emits no audit event,
// and changes no state; creating, pausing, resuming, and
// cancelling subscriptions stays on the Go API. The API-key
// scope gate needs read:ledger for every GET, so the readback
// is covered exactly like the other operator reads (see
// apiKeyRequiredScope).
//
//	curl -s 'localhost:8080/report-schedules/daily-reconcile'
func (s *server) handleGetReportSchedule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	sched, err := s.ledgerFor(r).GetReportSchedule(r.PathValue("id"))
	if err != nil {
		if errors.Is(err, ledger.ErrReportScheduleNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"report_schedule": sched})
}

// closingAccountsRequest is the body of PUT /closing-accounts: the opt-in
// P&L set and retained-earnings account for period-closing entries (see
// ledger.SetClosingAccounts). An empty retained_earnings with no
// pl_accounts clears the configuration.
type closingAccountsRequest struct {
	PLAccounts       []string `json:"pl_accounts"`
	RetainedEarnings string   `json:"retained_earnings"`
}

// handleSetClosingAccounts implements PUT /closing-accounts: declares
// which accounts are zeroed into retained earnings when a period closes
// with ?closing=true. Structural config: no version bump, survives
// snapshots, recorded in the audit chain.
func (s *server) handleSetClosingAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req closingAccountsRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	pl := make([]ledger.AccountID, 0, len(req.PLAccounts))
	for _, a := range req.PLAccounts {
		pl = append(pl, ledger.AccountID(a))
	}
	if err := s.ledgerFor(r).SetClosingAccounts(pl, ledger.AccountID(req.RetainedEarnings)); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	plOut, retained := s.ledgerFor(r).ClosingAccounts()
	names := make([]string, 0, len(plOut))
	for _, a := range plOut {
		names = append(names, string(a))
	}
	writeJSON(w, http.StatusOK, map[string]any{"pl_accounts": names, "retained_earnings": string(retained)})
}

// handleGetClosingAccounts implements GET /closing-accounts: returns the
// configured period-closing account mapping.
func (s *server) handleGetClosingAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	pl, retained := s.ledgerFor(r).ClosingAccounts()
	names := make([]string, 0, len(pl))
	for _, a := range pl {
		names = append(names, string(a))
	}
	writeJSON(w, http.StatusOK, map[string]any{"pl_accounts": names, "retained_earnings": string(retained)})
}

// autoClosePlanRequest is the POST /periods/{id}/auto-close body: the
// UTC instant (RFC 3339) the sweeper fires the close at, and whether the
// close books the LG-48 closing entries.
type autoClosePlanRequest struct {
	At      string `json:"at"`
	Closing bool   `json:"closing"`
}

// handleSchedulePeriodAutoClose implements POST /periods/{id}/auto-close:
// registers a plan for the background sweeper to close the period at the
// requested instant (LG-151). The plan does not close anything by itself —
// it fires later through the same close path as POST
// /periods/{id}/close, with the same gates. Only one pending plan per
// period is allowed.
//
//	curl -s -X POST localhost:8080/periods/2026-09/auto-close \
//	  -d '{"at":"2026-10-01T00:00:00Z","closing":true}'
func (s *server) handleSchedulePeriodAutoClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "period id required"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req autoClosePlanRequest
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(req.At))
	if err != nil || strings.TrimSpace(req.At) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "at must be an RFC 3339 timestamp"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	plan, err := s.ledgerFor(r).SchedulePeriodAutoCloseCtx(actx, id, at, req.Closing)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrAutoCloseDuplicate):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusCreated, plan)
}

// handleCancelPeriodAutoClose implements POST
// /periods/{id}/auto-close/cancel: cancels a pending auto-close plan
// before it fires.
func (s *server) handleCancelPeriodAutoClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "period id required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	plan, err := s.ledgerFor(r).CancelPeriodAutoCloseCtx(actx, id)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrAutoCloseNoPlan):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrAutoCloseNotPending):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// handleGetPeriodAutoClose implements GET /periods/{id}/auto-close:
// returns the plan registered for the period, if any.
func (s *server) handleGetPeriodAutoClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "period id required"})
		return
	}
	plan, ok := s.ledgerFor(r).PeriodAutoClosePlan(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrAutoCloseNoPlan.Error()})
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// handleListPeriodAutoCloses implements GET /periods/auto-close: lists
// every registered auto-close plan, sorted by period.
// ?status=pending|executed|cancelled|failed (LG-543) narrows the list
// to one public status — the failed month-end queue to triage, what is
// still pending, ...; a missing, empty, or whitespace-only value lists
// everything, any other value (including the internal executing state,
// which never surfaces through the query surface) is 400 invalid
// status, never an empty list, and a valid status with no match is
// {"plans": []}, never null. The envelope is unchanged. Read-only: no
// audit event, no metrics.
//
//	curl -s localhost:8080/periods/auto-close
//	curl -s 'localhost:8080/periods/auto-close?status=failed'
func (s *server) handleListPeriodAutoCloses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if status := strings.TrimSpace(r.URL.Query().Get("status")); status != "" {
		plans, err := s.ledgerFor(r).PeriodAutoClosePlansByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want pending, executed, cancelled, or failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"plans": plans})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"plans": s.ledgerFor(r).PeriodAutoClosePlans()})
}

// handleListIdempotencyKeys implements GET /idempotency-keys (LG-152):
// the read-only cross-namespace idempotency key registry query. Optional
// ?prefix= filters keys by prefix, ?namespace= restricts to one
// namespace (unknown namespaces fail 400), ?limit= bounds the result.
//
// The response carries the key, its namespace, what it maps to (an
// operation ID — never a payload or an amount), and its TTL expiry. It
// is operator tooling: the API key scope mapping requires
// ledger.ScopeAdminAudit (see apiKeyRequiredScope), and the listing
// never exposes business payloads.
//
//	curl -s 'localhost:8080/idempotency-keys?namespace=transfers&limit=50'
func (s *server) handleListIdempotencyKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	prefix := q.Get("prefix")
	namespace := q.Get("namespace")
	if namespace != "" && !ledger.IsIdempotencyNamespace(namespace) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":      "unknown idempotency key namespace",
			"namespaces": ledger.IdempotencyNamespaces(),
		})
		return
	}
	limit := 0
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be a non-negative integer"})
			return
		}
		limit = n
	}
	keys := s.ledgerFor(r).ListIdempotencyKeys(prefix, namespace, limit)
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys, "count": len(keys)})
}

// reconcileRequest is the optional POST /reconcile body. base_currency
// opts into the base-currency summary: the report's per-currency totals
// and discrepancies converted through the FX rate table, with the rate
// snapshot, the missing_rates list, and fx_applied=true. An empty body
// (or an empty base_currency) keeps the legacy report with
// fx_applied=false. The code must be a 3-letter uppercase ISO 4217 code.
type reconcileRequest struct {
	BaseCurrency string `json:"base_currency"`
}

// reconcileBodyError is a body-parsing failure with its HTTP status.
type reconcileBodyError struct {
	status int
	msg    string
}

// parseReconcileBody decodes the optional POST /reconcile[/export] body.
// Shared by both endpoints: the body is bounded, strictly decoded, and an
// empty body means "no options" — the legacy scan — so existing cron jobs
// keep working unchanged.
func parseReconcileBody(r *http.Request) (ledger.ReconcileOptions, *reconcileBodyError) {
	opts := ledger.ReconcileOptions{}
	var req reconcileRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	switch err := dec.Decode(&req); {
	case err == io.EOF:
		// No body: legacy report, fx_applied=false.
		return opts, nil
	case err != nil:
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return opts, &reconcileBodyError{http.StatusRequestEntityTooLarge, "request body too large"}
		}
		return opts, &reconcileBodyError{http.StatusBadRequest, "invalid JSON body: " + err.Error()}
	default:
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			return opts, &reconcileBodyError{http.StatusBadRequest, "invalid JSON body: unexpected trailing data"}
		}
		opts.BaseCurrency = req.BaseCurrency
		return opts, nil
	}
}

// handleReconcile implements POST /reconcile, the operator-facing end-of-day
// reconciliation job. It runs a full read-only scan of the live ledger — the
// accounting equation, per-account trial balances, idempotency-key health,
// and audit-chain integrity — and returns the report as the response body.
// A reconcile run that reports an unhealthy ledger is still a successful
// request, so the status is always 200: the findings live inside the
// report. The indented JSON body pipes straight into a dated archive:
//
//	curl -s -X POST localhost:8080/reconcile | tee reconcile-$(date +%F).json
//
// With {"base_currency":"USD"} in the request body, the report additionally
// carries a base-currency summary of every totals row and discrepancy,
// converted at the FX rates in effect at scan time:
//
//	curl -s -X POST localhost:8080/reconcile \
//	  -d '{"base_currency":"USD"}' | tee reconcile-$(date +%F).json
func (s *server) handleReconcile(w http.ResponseWriter, r *http.Request) {
	s.metrics.ReconcileRuns.Add(1)
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	// Bound the body like every other POST endpoint and decode strictly:
	// unknown fields fail fast.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	opts, berr := parseReconcileBody(r)
	if berr != nil {
		writeJSON(w, berr.status, map[string]string{"error": berr.msg})
		return
	}

	report, err := s.ledgerFor(r).ReconcileWithOptions(time.Now(), opts)
	if err != nil {
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("ledger-api-go: POST /reconcile: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "reconcile failed"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := report.WriteJSON(w); err != nil {
		log.Printf("ledger-api-go: POST /reconcile encode error: %v", err)
	}
}

// handleReconcileExport implements POST /reconcile/export (LG-46): the
// same end-of-day scan as POST /reconcile, returned as a signed package
// {report, signature, key_id} — the deterministic report plus the anchor
// key's Ed25519 signature over its canonical bytes, for offline archival
// and third-party verification. The request body is the same optional
// {"base_currency": "..."} as POST /reconcile.
//
// Without a configured anchor key (LEDGER_ANCHOR_KEY) the server cannot
// sign — a deployment misconfiguration, so 500, not 404: there is nothing
// for the caller to fix in the request.
//
//	curl -s -X POST localhost:8080/reconcile/export | tee reconcile-$(date +%F).signed.json
func (s *server) handleReconcileExport(w http.ResponseWriter, r *http.Request) {
	s.metrics.ReconcileExportRuns.Add(1)
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	opts, berr := parseReconcileBody(r)
	if berr != nil {
		writeJSON(w, berr.status, map[string]string{"error": berr.msg})
		return
	}

	exp, err := s.ledgerFor(r).ExportSignedReconcile(time.Now(), opts)
	if err != nil {
		if errors.Is(err, ledger.ErrAnchorKeyNotConfigured) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("ledger-api-go: POST /reconcile/export: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "reconcile export failed"})
		return
	}
	writeJSON(w, http.StatusOK, exp)
}

// largeTxReportRequest is the body of POST /compliance/large-tx-reports.
// Day is optional: empty means today (UTC).
type largeTxReportRequest struct {
	Day string `json:"day"`
}

// handleLargeTxReports implements POST /compliance/large-tx-reports, the
// operator-facing large-transaction (CTR) report generator. It scans the
// journal for one UTC calendar day and generates a report for every
// (account, currency) whose inflow or outflow reaches the configured
// per-currency threshold (see ledger.GenerateLargeTxReports). Generation
// is read-only — it books nothing and never blocks postings — and is
// idempotent: regenerating a day replays the stored reports instead of
// double-reporting into the audit chain.
//
//	curl -s -X POST localhost:8080/compliance/large-tx-reports \
//	  -d '{"day":"2026-10-15"}'
func (s *server) handleLargeTxReports(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	// Bound the body like every other POST endpoint and decode strictly:
	// unknown fields fail fast.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	var req largeTxReportRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	switch err := dec.Decode(&req); {
	case err == io.EOF:
		// No body: generate for today.
	case err != nil:
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	default:
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
			return
		}
	}

	reports, err := s.ledgerFor(r).GenerateLargeTxReports(req.Day)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var generated int
	for _, rep := range reports {
		if !rep.Duplicate {
			generated++
		}
	}
	// Only new reports count: replays must not inflate the compliance
	// counter.
	s.metrics.LargeTxReportsTotal.Add(uint64(generated))
	day := req.Day
	if day == "" {
		day = time.Now().UTC().Format("2006-01-02")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"day":        day,
		"generated":  generated,
		"duplicates": len(reports) - generated,
		"reports":    reports,
	})
}

// handleListLargeTxReports implements GET /compliance/large-tx-reports:
// the stored large-transaction reports as a {"reports": [...],
// "total": N} envelope, sorted by (day, account, currency, direction),
// so a compliance officer can see the pending-delivery queue without
// regenerating a day (which replays as duplicates) or probing the
// four-part key one report at a time. Read-only: no audit event, no
// metrics, and an empty queue is [] with total 0, never null.
// ?status=generated|filed (LG-528) narrows the list to one lifecycle
// state — the pending-delivery queue or the delivered set — with
// total counting the filtered rows; a missing or empty value lists
// everything, and any other value is 400 invalid status.
// ?account= (LG-532) narrows to one reported account across days,
// currencies, and both directions (exact, case-sensitive internal
// AccountID, TrimSpace'd; missing, empty, or whitespace-only means
// no filter, an unknown account is [] with total 0, never 400) and
// composes with ?status= as an intersection by the four-part
// (day, account, currency, direction) key, total counting the
// intersection.
// ?currency= (LG-535) narrows to one currency across accounts,
// days, and both directions (exact, case-sensitive, no currency
// normalization, TrimSpace'd; missing, empty, or whitespace-only
// means no filter, an unknown currency is [] with total 0, never
// 400) and composes with ?status=/?account= as the same four-part
// key intersection, total counting the intersection.
// ?direction=inflow|outflow (LG-536) narrows to one flow side
// across accounts, days, and currencies (TrimSpace'd; missing,
// empty, or whitespace-only means no filter, any other value is
// 400 invalid direction) and composes with
// ?status=/?account=/?currency= as the same four-part key
// intersection, total counting the intersection.
// ?day=YYYY-MM-DD (LG-537) narrows to one UTC report day across
// accounts, currencies, and both directions (TrimSpace'd;
// missing, empty, or whitespace-only means no filter, a valid
// day with no reports is [] with total 0, a malformed or
// impossible day is 400 invalid day) and composes with
// ?status=/?account=/?currency=/?direction= as the same
// four-part key intersection, total counting the intersection.
//
//	curl -s localhost:8080/compliance/large-tx-reports
//	curl -s 'localhost:8080/compliance/large-tx-reports?status=generated'
//	curl -s 'localhost:8080/compliance/large-tx-reports?account=A&status=filed'
//	curl -s 'localhost:8080/compliance/large-tx-reports?currency=USD'
//	curl -s 'localhost:8080/compliance/large-tx-reports?direction=inflow'
//	curl -s 'localhost:8080/compliance/large-tx-reports?day=2026-10-15'
func (s *server) handleListLargeTxReports(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := r.URL.Query().Get("status")
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	currency := strings.TrimSpace(r.URL.Query().Get("currency"))
	direction := strings.TrimSpace(r.URL.Query().Get("direction"))
	day := strings.TrimSpace(r.URL.Query().Get("day"))
	// Each present filter contributes one four-part-ordered list;
	// the answer is their intersection by the four-part (day,
	// account, currency, direction) key, in the first list's order
	// (the SAR status/account/reason composition precedent,
	// generalized to the currency filter).
	var lists [][]ledger.LargeTxReport
	if status != "" {
		byStatus, err := s.ledgerFor(r).ListLargeTxReportsByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want generated or filed"})
			return
		}
		lists = append(lists, byStatus)
	}
	if account != "" {
		lists = append(lists, s.ledgerFor(r).ListLargeTxReportsByAccount(account))
	}
	if currency != "" {
		lists = append(lists, s.ledgerFor(r).ListLargeTxReportsByCurrency(currency))
	}
	if direction != "" {
		byDirection, err := s.ledgerFor(r).ListLargeTxReportsByDirection(direction)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid direction: want inflow or outflow"})
			return
		}
		lists = append(lists, byDirection)
	}
	if day != "" {
		byDay, err := s.ledgerFor(r).ListLargeTxReportsByDay(day)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid day: want YYYY-MM-DD"})
			return
		}
		lists = append(lists, byDay)
	}
	var reports []ledger.LargeTxReport
	if len(lists) == 0 {
		reports = s.ledgerFor(r).ListLargeTxReports()
	} else {
		type reportKey struct {
			day, currency string
			account       ledger.AccountID
			direction     ledger.LargeTxDirection
		}
		reports = lists[0]
		for _, other := range lists[1:] {
			keep := make(map[reportKey]struct{}, len(other))
			for _, rep := range other {
				keep[reportKey{rep.Day, rep.Currency, rep.Account, rep.Direction}] = struct{}{}
			}
			next := make([]ledger.LargeTxReport, 0, len(reports))
			for _, rep := range reports {
				if _, ok := keep[reportKey{rep.Day, rep.Currency, rep.Account, rep.Direction}]; ok {
					next = append(next, rep)
				}
			}
			reports = next
		}
	}
	if reports == nil {
		reports = []ledger.LargeTxReport{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"reports": reports,
		"total":   len(reports),
	})
}

// largeTxFileRequest is the body of POST
// /compliance/large-tx-reports/file: the four-part key of the generated
// report to file.
type largeTxFileRequest struct {
	Account   string `json:"account"`
	Day       string `json:"day"`
	Currency  string `json:"currency"`
	Direction string `json:"direction"`
}

// handleFileLargeTxReport implements POST
// /compliance/large-tx-reports/file: it moves a generated
// large-transaction (CTR) report to filed. Filed reports are immutable
// (409 on a second filing) and the filing is sealed into the audit chain
// as a large_tx_filed event carrying the report's content hash, so a
// compliance officer can mark a report delivered to the regulator and
// anchor the delivered content.
//
//	curl -s -X POST localhost:8080/compliance/large-tx-reports/file \
//	  -d '{"account":"A","day":"2026-10-15","currency":"USD","direction":"inflow"}'
func (s *server) handleFileLargeTxReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	// Bound the body like every other POST endpoint and decode strictly:
	// unknown fields fail fast.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	var req largeTxFileRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
		return
	}

	rep, err := s.ledgerFor(r).FileLargeTxReport(ledger.AccountID(req.Account), req.Day, req.Currency, ledger.LargeTxDirection(req.Direction))
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrLargeTxReportNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrLargeTxAlreadyFiled):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	s.metrics.LargeTxFiledTotal.Add(1)
	writeJSON(w, http.StatusOK, rep)
}

// sarDraftRequest is the body of POST /compliance/sar/draft. Since/Until
// are RFC3339 timestamps bounding the drafting window (max 31 days).
type sarDraftRequest struct {
	Account string `json:"account"`
	Since   string `json:"since"`
	Until   string `json:"until"`
}

// decodeSARBody bounds the body and decodes it strictly, like every
// other POST endpoint: unknown fields fail fast.
func (s *server) decodeSARBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes())
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	switch err := dec.Decode(dst); {
	case err == io.EOF:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty request body"})
		return false
	case err != nil:
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return false
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return false
	default:
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: unexpected trailing data"})
			return false
		}
	}
	return true
}

// handleDraftSAR implements POST /compliance/sar/draft, the
// operator-facing suspicious-activity report (SAR/STR) draft generator
// (see ledger.DraftSAR, LG-188). It assembles a GoAML-compatible draft
// from the ledger's behavioral risk signals — velocity usage,
// denylist matches, large-tx threshold crossings — plus the
// structuring and rapid-movement journal detectors. Drafting is
// read-only: it books nothing and bumps no version.
//
//	curl -s -X POST localhost:8080/compliance/sar/draft \
//	  -d '{"account":"acct-1","since":"2026-10-01T00:00:00Z","until":"2026-10-08T00:00:00Z"}'
func (s *server) handleDraftSAR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()

	var req sarDraftRequest
	if !s.decodeSARBody(w, r, &req) {
		return
	}
	since, err := time.Parse(time.RFC3339, req.Since)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since: " + err.Error()})
		return
	}
	until, err := time.Parse(time.RFC3339, req.Until)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid until: " + err.Error()})
		return
	}
	rep, err := s.ledgerFor(r).DraftSAR(ledger.AccountID(req.Account), since, until)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrNoSuspiciousActivity):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	s.metrics.SARDraftsTotal.Add(1)
	writeJSON(w, http.StatusCreated, rep)
}

// handleFileSAR implements POST /compliance/sar/{id}/file: it moves a
// draft to filed. Filed reports are immutable (409 on a second filing)
// and the filing is sealed into the audit chain as a sar_filed event
// carrying the report's content hash.
func (s *server) handleFileSAR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()
	id := r.PathValue("id")
	rep, err := s.ledgerFor(r).FileSAR(id)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrSARNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ledger.ErrSARAlreadyFiled):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	s.metrics.SARFiledTotal.Add(1)
	writeJSON(w, http.StatusOK, rep)
}

// handleGetSAR implements GET /compliance/sar/{id}: fetch one report,
// draft or filed.
func (s *server) handleGetSAR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	rep, ok := s.ledgerFor(r).GetSAR(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrSARNotFound.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// handleListSARs implements GET /compliance/sar: list all reports,
// oldest first, as a {"reports": [...], "total": N} envelope so the
// count reconciles against SARStats without counting rows client-side.
// ?status=draft|filed (LG-529) narrows the list to one lifecycle
// state — the pending-delivery draft queue or the filed set — with
// total counting the filtered rows; a missing or empty value lists
// everything, and any other value is 400 invalid status.
// ?account= (LG-531) narrows to one subject account (exact,
// case-sensitive internal AccountID, TrimSpace'd; missing, empty,
// or whitespace-only means no filter, an unknown account is []
// with total 0, never 400) and composes with ?status= as an
// intersection by report ID, total counting the intersection.
// ?reason= (LG-534) narrows to reports carrying one GoAML reason
// code (exact, case-sensitive, TrimSpace'd; missing, empty, or
// whitespace-only means no filter, an unknown code is 400 invalid
// reason, a valid code no report carries is [] with total 0) and
// composes with ?status=/?account= as the same ID intersection.
// Read-only: no audit event, no metrics, and an empty result is []
// with total 0, never null.
//
//	curl -s localhost:8080/compliance/sar
//	curl -s 'localhost:8080/compliance/sar?status=draft'
//	curl -s 'localhost:8080/compliance/sar?account=acct-1&status=filed'
//	curl -s 'localhost:8080/compliance/sar?reason=STRUCTURING'
func (s *server) handleListSARs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	status := r.URL.Query().Get("status")
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	reason := strings.TrimSpace(r.URL.Query().Get("reason"))
	// Each present filter contributes one oldest-first list; the
	// answer is their intersection by report ID, in the first
	// list's order (the camt.060 status/account composition
	// precedent, generalized to the reason filter).
	var lists [][]*ledger.SARReport
	if status != "" {
		byStatus, err := s.ledgerFor(r).ListSARsByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: want draft or filed"})
			return
		}
		lists = append(lists, byStatus)
	}
	if account != "" {
		lists = append(lists, s.ledgerFor(r).ListSARsByAccount(account))
	}
	if reason != "" {
		byReason, err := s.ledgerFor(r).ListSARsByReason(reason)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid reason: want a GoAML reason code"})
			return
		}
		lists = append(lists, byReason)
	}
	var reports []*ledger.SARReport
	if len(lists) == 0 {
		reports = s.ledgerFor(r).ListSARs()
	} else {
		reports = lists[0]
		for _, other := range lists[1:] {
			keep := make(map[string]struct{}, len(other))
			for _, rep := range other {
				keep[rep.ID] = struct{}{}
			}
			next := make([]*ledger.SARReport, 0, len(reports))
			for _, rep := range reports {
				if _, ok := keep[rep.ID]; ok {
					next = append(next, rep)
				}
			}
			reports = next
		}
	}
	if reports == nil {
		reports = []*ledger.SARReport{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"reports": reports,
		"total":   len(reports),
	})
}

// parseSettlementExpected parses one ?expected= query value of
// GET /settlement: "<account>:<currency>:<cents>". The account may not be
// empty; cents is a signed integer (negative expectations are legal for
// accounts that net out negative). The currency code itself is validated
// by the ledger when the report runs.
func parseSettlementExpected(raw string) (ledger.SettlementExpectationKey, int64, error) {
	parts := strings.Split(raw, ":")
	if len(parts) != 3 || parts[0] == "" {
		return ledger.SettlementExpectationKey{}, 0,
			errors.New("invalid expected value " + strconv.Quote(raw) + `: want "account:currency:cents"`)
	}
	cents, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return ledger.SettlementExpectationKey{}, 0,
			errors.New("invalid expected value " + strconv.Quote(raw) + ": cents must be an integer")
	}
	return ledger.SettlementExpectationKey{Account: ledger.AccountID(parts[0]), Currency: parts[1]}, cents, nil
}

// parseSettlementTolerance parses one ?tolerance= query value of
// GET /settlement: "<account>:<currency>:<absCents>:<bps>". Bounds are
// checked by the ledger when the report runs (abs >= 0, 0 <= bps <=
// 10000); here only the shape and the integers are validated.
func parseSettlementTolerance(raw string) (ledger.SettlementExpectationKey, ledger.SettlementTolerance, error) {
	var zero ledger.SettlementTolerance
	parts := strings.Split(raw, ":")
	if len(parts) != 4 || parts[0] == "" {
		return ledger.SettlementExpectationKey{}, zero,
			errors.New("invalid tolerance value " + strconv.Quote(raw) + `: want "account:currency:absCents:bps"`)
	}
	abs, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return ledger.SettlementExpectationKey{}, zero,
			errors.New("invalid tolerance value " + strconv.Quote(raw) + ": absCents must be an integer")
	}
	bps, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return ledger.SettlementExpectationKey{}, zero,
			errors.New("invalid tolerance value " + strconv.Quote(raw) + ": bps must be an integer")
	}
	key := ledger.SettlementExpectationKey{Account: ledger.AccountID(parts[0]), Currency: parts[1]}
	return key, ledger.SettlementTolerance{AbsCents: abs, Bps: bps}, nil
}

// handleSettlement implements GET /settlement, the operator-facing
// end-of-day settlement view (LG-43): per-(merchant account, UTC day,
// currency) debit/credit/net aggregation with the configured channel
// dimension, optional expected-net reconciliation alerts, and export
// formats for the fintech settlement workflow.
//
// Query parameters (all optional):
//
//	day        "YYYY-MM-DD" UTC calendar day; default today (UTC).
//	expected   repeatable "<account>:<currency>:<cents>": the day-net the
//	           payment provider's settlement file says the account should
//	           have; checked against the ledger's actual net.
//	tolerance  repeatable "<account>:<currency>:<absCents>:<bps>": the
//	           opt-in alert threshold for that expectation. Expectations
//	           without a tolerance row alert on any nonzero difference.
//	format     json (default), csv (the cells view), or sql (SQL text
//	           dump for sqlite3 import — see ledger.SettlementReport.WriteSQL).
//
// Like POST /reconcile, an unhealthy finding (mismatch alerts) is still
// a successful 200: the report carries the alerts, and the HTTP layer
// does not turn reconciliation findings into errors.
func (s *server) handleSettlement(w http.ResponseWriter, r *http.Request) {
	s.metrics.SettlementRuns.Add(1)
	q := r.URL.Query()

	format := q.Get("format")
	if format == "" {
		format = "json"
	}
	switch format {
	case "json", "csv", "sql":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `format must be one of "json", "csv", "sql"`})
		return
	}

	opts := ledger.SettlementOptions{Day: q.Get("day")}
	for _, raw := range q["expected"] {
		key, want, err := parseSettlementExpected(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if opts.ExpectedNets == nil {
			opts.ExpectedNets = map[ledger.SettlementExpectationKey]int64{}
		}
		opts.ExpectedNets[key] = want
	}
	for _, raw := range q["tolerance"] {
		key, tol, err := parseSettlementTolerance(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if opts.Tolerances == nil {
			opts.Tolerances = map[ledger.SettlementExpectationKey]ledger.SettlementTolerance{}
		}
		opts.Tolerances[key] = tol
	}

	report, err := s.ledgerFor(r).Settlement(time.Now(), opts)
	if err != nil {
		if errors.Is(err, ledger.ErrInvalidSettlementDay) ||
			errors.Is(err, ledger.ErrInvalidCurrency) ||
			errors.Is(err, ledger.ErrInvalidSettlementTolerance) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("ledger-api-go: GET /settlement: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "settlement failed"})
		return
	}
	s.metrics.SettlementAlerts.Add(uint64(len(report.Mismatches)))

	switch format {
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=settlement-"+report.Day+".csv")
		w.WriteHeader(http.StatusOK)
		if err := report.WriteCSV(w); err != nil {
			log.Printf("ledger-api-go: GET /settlement csv encode error: %v", err)
		}
	case "sql":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=settlement-"+report.Day+".sql")
		w.WriteHeader(http.StatusOK)
		if err := report.WriteSQL(w); err != nil {
			log.Printf("ledger-api-go: GET /settlement sql encode error: %v", err)
		}
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := report.WriteJSON(w); err != nil {
			log.Printf("ledger-api-go: GET /settlement encode error: %v", err)
		}
	}
}

// handleCashFlow implements GET /cash-flow, the operator-facing cash-flow
// statement (LG-144): per-activity (operating/investing/financing)
// inflow/outflow/net over the cash-class accounts for an inclusive UTC
// date range, with the per-account opening/closing reconciliation check
// and JSON/CSV exports for the treasury workflow.
//
// Query parameters (from, to, and currency are required):
//
//	from     "YYYY-MM-DD" UTC calendar day, inclusive period start.
//	to       "YYYY-MM-DD" UTC calendar day, inclusive period end;
//	           must not be before from.
//	currency the 3-letter ISO 4217 code the statement is drawn in.
//	format   json (default) or csv (the per-(account, activity) breakdown).
//
// A ledger with no cash-class marks returns 200 with an empty report —
// "nothing designated cash" is a configuration state, not a failure.
// Like POST /reconcile, a reconciliation finding (discrepancies) is still
// a successful 200: the findings live in the report, not the status code.
func (s *server) handleCashFlow(w http.ResponseWriter, r *http.Request) {
	s.metrics.CashFlowRuns.Add(1)
	q := r.URL.Query()

	format := q.Get("format")
	if format == "" {
		format = "json"
	}
	switch format {
	case "json", "csv":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `format must be one of "json", "csv"`})
		return
	}

	opts := ledger.CashFlowOptions{
		From:     q.Get("from"),
		To:       q.Get("to"),
		Currency: q.Get("currency"),
	}
	report, err := s.ledgerFor(r).CashFlow(time.Now(), opts)
	if err != nil {
		if errors.Is(err, ledger.ErrInvalidCashFlowRange) ||
			errors.Is(err, ledger.ErrInvalidCurrency) ||
			errors.Is(err, ledger.ErrEmptyCashFlowCurrency) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("ledger-api-go: GET /cash-flow: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cash flow failed"})
		return
	}

	switch format {
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=cash-flow-"+report.From+"-to-"+report.To+".csv")
		w.WriteHeader(http.StatusOK)
		if err := report.WriteCSV(w); err != nil {
			log.Printf("ledger-api-go: GET /cash-flow csv encode error: %v", err)
		}
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := report.WriteJSON(w); err != nil {
			log.Printf("ledger-api-go: GET /cash-flow encode error: %v", err)
		}
	}
}

// handleTaxReport implements GET /tax-report (LG-143): the operator's
// tax/VAT filing query over derived tax legs.
//
// Query parameters:
//
//	from          required: RFC3339 period start (inclusive)
//	to            required: RFC3339 period end (exclusive)
//	currency      optional: ISO 4217 filter (default: all currencies)
//	format        optional: "json" (default) or "csv"
//	rule          repeated: "name:kind" — a posting rule designated as
//	              a tax rule, kind "output" or "input"
//	exempt_prefix repeated: account prefixes excluded from the totals
//	sign          optional: "true" signs the report with the LG-44
//	              anchor key (fails 400 when no key is configured)
//
// The report is read-only: it aggregates derived tax legs (memo
// "rule:<name>") and books nothing, bumps no version, and appends no
// audit link.
func (s *server) handleTaxReport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	format := q.Get("format")
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "csv" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `format must be "json" or "csv"`})
		return
	}
	fromRaw, toRaw := q.Get("from"), q.Get("to")
	if fromRaw == "" || toRaw == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from and to (RFC3339) are required"})
		return
	}
	from, err := time.Parse(time.RFC3339, fromRaw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from must be RFC3339"})
		return
	}
	to, err := time.Parse(time.RFC3339, toRaw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must be RFC3339"})
		return
	}
	opts := ledger.TaxReportOptions{From: from, To: to, Currency: q.Get("currency")}
	for _, raw := range q["rule"] {
		name, kind, ok := strings.Cut(raw, ":")
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": `rule must be "name:kind"`})
			return
		}
		opts.Rules = append(opts.Rules, ledger.TaxRuleSpec{Name: name, Kind: kind})
	}
	opts.ExemptAccountPrefixes = q["exempt_prefix"]
	opts.IncludeSignature = q.Get("sign") == "true"

	report, err := s.ledgerFor(r).TaxReport(r.Context(), opts)
	if err != nil {
		if errors.Is(err, ledger.ErrInvalidTaxReportOptions) ||
			errors.Is(err, ledger.ErrAnchorKeyNotConfigured) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("ledger-api-go: GET /tax-report: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "tax report failed"})
		return
	}
	switch format {
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=tax-report.csv")
		w.WriteHeader(http.StatusOK)
		if err := report.WriteCSV(w); err != nil {
			log.Printf("ledger-api-go: GET /tax-report csv encode error: %v", err)
		}
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := report.WriteJSON(w); err != nil {
			log.Printf("ledger-api-go: GET /tax-report encode error: %v", err)
		}
	}
}

// handleSettlementNextWindow implements GET /settlement/next-window
// (LG-101): the operator's "when does this currency settle next" query.
//
// Query parameters:
//
//	currency   required: the ISO 4217 code whose settlement window to
//	           query. The currency must have a configured settlement
//	           cutoff.
//
// The response is the next settlement window (RFC3339, in the cutoff's
// timezone), the cutoff it closes, and whether it is today's still-open
// window. A currency with no configured cutoff is 404: the caller asked
// about a window that does not exist.
func (s *server) handleSettlementNextWindow(w http.ResponseWriter, r *http.Request) {
	s.metrics.SettlementNextWindowQueries.Add(1)
	currency := r.URL.Query().Get("currency")
	if currency == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "currency query parameter required"})
		return
	}
	win, err := s.ledgerFor(r).NextSettlementWindow(currency, time.Now())
	if err != nil {
		if errors.Is(err, ledger.ErrInvalidCurrency) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrNoSettlementCutoff) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("ledger-api-go: GET /settlement/next-window: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "next settlement window failed"})
		return
	}
	writeJSON(w, http.StatusOK, win)
}

// handleListSettlementDeferrals implements GET /settlement/deferred
// (LG-101): lists the transfers deferred to settlement windows, sorted
// by (window, transfer ID). The ?status= query parameter filters to one
// of scheduled, pending, or settled; absent, it lists everything,
// including settled history. The ?currency= query parameter (LG-542)
// narrows to one currency's cutoff queue — exact, case-sensitive, an
// unknown currency is an empty list — and intersects with ?status=
// when both are given, keeping the (window, transfer ID) order.
func (s *server) handleListSettlementDeferrals(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var statuses []ledger.SettlementDeferralStatus
	if raw := r.URL.Query().Get("status"); raw != "" {
		status := ledger.SettlementDeferralStatus(raw)
		switch status {
		case ledger.DeferralScheduled, ledger.DeferralPending, ledger.DeferralSettled:
			statuses = append(statuses, status)
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": `status must be one of "scheduled", "pending", "settled"`})
			return
		}
	}
	l := s.ledgerFor(r)
	deferrals := l.DeferredSettlements(statuses...)
	if currency := strings.TrimSpace(r.URL.Query().Get("currency")); currency != "" {
		inCurrency := map[string]bool{}
		for _, d := range l.DeferredSettlementsByCurrency(currency) {
			inCurrency[d.TransferID] = true
		}
		kept := make([]ledger.SettlementDeferral, 0, len(deferrals))
		for _, d := range deferrals {
			if inCurrency[d.TransferID] {
				kept = append(kept, d)
			}
		}
		deferrals = kept
	}
	if deferrals == nil {
		deferrals = []ledger.SettlementDeferral{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"deferrals": deferrals})
}

// settlementAdvanceRequest is the body of POST /settlement/advance: the
// optional RFC3339 instant the window-open tick is evaluated against.
// Empty means now.
type settlementAdvanceRequest struct {
	Now string `json:"now"`
}

// handleAdvanceSettlementWindows implements POST /settlement/advance
// (LG-101): the operator's window-open tick. Every scheduled deferral
// whose window has opened moves to pending — the transfer is now in the
// current settlement run. The operation is idempotent: deferrals whose
// window is still in the future, or which already advanced, are
// untouched. The operator identity comes from the x-ledger-actor
// header, like the other operator actions.
func (s *server) handleAdvanceSettlementWindows(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req settlementAdvanceRequest
	if r.ContentLength != 0 {
		if !s.decodeJSONBody(w, r, &req) {
			return
		}
	}
	now := time.Now()
	if req.Now != "" {
		var err error
		now, err = time.Parse(time.RFC3339, req.Now)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "now must be RFC3339"})
			return
		}
	}
	advanced := s.ledgerFor(r).AdvanceSettlementWindows(now)
	if advanced == nil {
		advanced = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"advanced":       advanced,
		"advanced_count": len(advanced),
		"evaluated_at":   now.Format(time.RFC3339),
	})
}

// handleSettleDeferredTransfer implements
// POST /settlement/deferred/{id}/settle (LG-101): the operator's
// confirmation that the settlement run processed the transfer. Only a
// pending deferral settles — a scheduled one must be advanced first
// (see POST /settlement/advance). The operator identity comes from the
// x-ledger-actor header and is recorded on the audit event.
func (s *server) handleSettleDeferredTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "deferral transfer id required"})
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	if err := s.ledgerFor(r).SettleDeferredTransfer(id, ledger.ActorFromContext(actx)); err != nil {
		if errors.Is(err, ledger.ErrDeferralNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrDeferralBadTransition) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("ledger-api-go: POST /settlement/deferred settle: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "settle deferred transfer failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"transfer_id": id, "status": string(ledger.DeferralSettled)})
}

// handleAging implements GET /aging, the operator-facing AR aging view
// (LG-50): per-(account, currency) outstanding receivables decomposed by
// age bucket (0-30 / 31-60 / 61-90 / 90+ days), FIFO-attributed from each
// entry's business timestamp, with opt-in overdue alerts.
//
// Query parameters (all optional):
//
//	account            exact account filter; forces the row to appear even
//	                   when the account's balance is not positive.
//	asof               RFC3339 business date the ages are measured against;
//	                   default now.
//	alert_overdue_cents  flag every reported (account, currency) whose
//	                   61-90 + 90+ day overdue cents exceed it; each hit
//	                   emits an aging_alert audit event and bumps
//	                   ledger_aging_alerts_total. Zero or negative
//	                   disables alerting.
//
// Like GET /settlement, an alert finding is still a successful 200: the
// report carries the alerts, and the HTTP layer does not turn findings
// into errors.
func (s *server) handleAging(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	var asof time.Time
	if raw := q.Get("asof"); raw != "" {
		var err error
		asof, err = time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "asof must be RFC3339, e.g. 2026-10-10T00:00:00Z"})
			return
		}
	}

	var threshold int64
	if raw := q.Get("alert_overdue_cents"); raw != "" {
		var err error
		threshold, err = strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "alert_overdue_cents must be an integer"})
			return
		}
	}

	report := s.ledgerFor(r).Aging(time.Now(), ledger.AgingOptions{
		AsOf:                       asof,
		Account:                    ledger.AccountID(q.Get("account")),
		OverdueAlertThresholdCents: threshold,
	})
	s.metrics.AgingAlertsTotal.Add(uint64(len(report.Alerts)))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := report.WriteJSON(w); err != nil {
		log.Printf("ledger-api-go: GET /aging encode error: %v", err)
	}
}

// handleIntradayLiquidity serves the read-only intraday liquidity
// forecast (see ledger.IntradayLiquidity) for one UTC day:
// GET /liquidity/intraday?date=YYYY-MM-DD. An absent date defaults to
// today. A malformed date is a 400.
func (s *server) handleIntradayLiquidity(w http.ResponseWriter, r *http.Request) {
	dateStr := r.URL.Query().Get("date")
	date := time.Now()
	if dateStr != "" {
		d, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": `date must be "YYYY-MM-DD"`})
			return
		}
		date = d
	}
	writeJSON(w, http.StatusOK, s.ledgerFor(r).IntradayLiquidity(date))
}

func newRouter(l *ledger.Ledger) http.Handler {
	return newServer(l).handler()
}

// newServer builds the server the same way newRouter does but also hands
// the caller the *server, so main can attach background workers (the hold
// sweeper) to its metrics. Tests keep using newRouter. The ledger is
// adopted as the store's default tenant, and any extra options are
// captured so lazily-provisioned tenant ledgers are built with the same
// configuration the default ledger started with.
func newServer(l *ledger.Ledger, opts ...ledger.Option) *server {
	store := ledger.NewTenantStore(opts...)
	store.Adopt(ledger.DefaultTenantID, l)
	return &server{ledger: l, tenants: store, metrics: &Metrics{}, maxBodyBytes: maxRequestBodyBytes(), outboxStreamHeartbeatInterval: outboxStreamHeartbeatInterval}
}

// ledgerFor resolves the request to its tenant's ledger: the
// /tenants/{id} path prefix (set by the tenant middleware) wins over the
// x-tenant header; a request naming no tenant gets the default tenant's
// ledger, which keeps single-tenant deployments working exactly as
// before.
func (s *server) ledgerFor(r *http.Request) *ledger.Ledger {
	if id, ok := tenantFromContext(r.Context()); ok {
		return s.tenants.For(id)
	}
	return s.ledger
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /entries", s.handleCreateEntry)
	mux.HandleFunc("POST /entries/batch", s.handleCreateBatch)
	mux.HandleFunc("POST /entries/dry-run", s.handleDryRunEntry)
	mux.HandleFunc("POST /transfers", s.handleCreateTransfer)
	mux.HandleFunc("POST /transfers/batch", s.handleCreateBatchTransfer)
	mux.HandleFunc("POST /transfers/dry-run", s.handleDryRunTransfer)
	mux.HandleFunc("POST /transfers/fee-estimate", s.handleFeeEstimate)
	mux.HandleFunc("POST /routing/decide", s.handleRoutePayment)
	mux.HandleFunc("GET /transfers/reviews", s.handleListTransferReviews)
	mux.HandleFunc("POST /transfers/reviews/expire", s.handleExpireReviews)
	mux.HandleFunc("POST /transfers/reviews/approve", s.handleBatchApproveTransferReviews)
	mux.HandleFunc("POST /transfers/{id}/approve", s.handleApproveTransferReview)
	mux.HandleFunc("POST /transfers/{id}/reject", s.handleRejectTransferReview)
	// GET /transfers/reviews/{id} (LG-567) and GET /transfers/{id}/fee-split
	// share one dispatcher pattern; see handleGetTransferSubresource.
	mux.HandleFunc("GET /transfers/{a}/{b}", s.handleGetTransferSubresource)
	mux.HandleFunc("POST /transfer-schedules", s.handleCreateTransferSchedule)
	mux.HandleFunc("GET /transfer-schedules", s.handleListTransferSchedules)
	mux.HandleFunc("GET /transfer-schedules/{id}", s.handleGetTransferSchedule)
	mux.HandleFunc("GET /transfer-schedules/{id}/runs", s.handleListScheduleRuns)
	mux.HandleFunc("GET /transfer-schedules/{id}/preview", s.handlePreviewTransferSchedule)
	mux.HandleFunc("POST /transfer-schedules/{id}/pause", func(w http.ResponseWriter, r *http.Request) {
		s.scheduleTransition(w, r, "pause")
	})
	mux.HandleFunc("POST /transfer-schedules/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		s.scheduleTransition(w, r, "resume")
	})
	mux.HandleFunc("POST /transfer-schedules/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		s.scheduleTransition(w, r, "cancel")
	})
	mux.HandleFunc("POST /sweeps", s.handleCreateSweep)
	mux.HandleFunc("POST /sweeps/fx", s.handleCreateSweepFX)
	mux.HandleFunc("POST /sweeps/dry-run", s.handleDryRunSweep)
	mux.HandleFunc("POST /merges", s.handleCreateMerge)
	mux.HandleFunc("POST /accounts/{id}/split", s.handleCreateSplit)
	mux.HandleFunc("POST /entries/{id}/reverse", s.handleReverseEntry)
	mux.HandleFunc("POST /entries/{id}/reverse-partial", s.handleReverseEntryPartial)
	mux.HandleFunc("GET /entries/{id}/links", s.handleEntryLinks)
	// LG-125: direct-debit mandates — create, debit, per-mandate
	// reconciliation query, lifecycle, and the expiry sweep.
	mux.HandleFunc("POST /mandates", s.handleCreateMandate)
	mux.HandleFunc("GET /mandates", s.handleListMandates)
	mux.HandleFunc("GET /mandate-retries", s.handleListMandateRetries)
	mux.HandleFunc("POST /mandates/expire", s.handleExpireMandates)
	mux.HandleFunc("GET /mandates/{id}", s.handleGetMandate)
	mux.HandleFunc("POST /mandates/{id}/debits", s.handleDebitMandate)
	mux.HandleFunc("GET /mandates/{id}/debits", s.handleListMandateDebits)
	mux.HandleFunc("GET /mandates/{id}/pacs010/reconcile", s.handlePacs010Reconcile)
	mux.HandleFunc("POST /mandates/{id}/suspend", s.handleSuspendMandate)
	mux.HandleFunc("POST /mandates/{id}/resume", s.handleResumeMandate)
	mux.HandleFunc("POST /mandates/{id}/cancel", s.handleCancelMandate)
	// LG-192: mandate pre-authorizations — the auth/capture flow for
	// direct debits. /mandates/preauth/expire is the pre-authorization
	// expiry sweep (registered before the {preauth_id} routes so the
	// literal does not shadow them — Go 1.22 mux prefers exact patterns
	// over wildcards anyway).
	mux.HandleFunc("POST /mandates/{id}/preauth", s.handleAuthorizePreAuth)
	mux.HandleFunc("GET /mandates/{id}/preauth", s.handleListMandatePreAuths)
	mux.HandleFunc("POST /mandates/preauth/expire", s.handleExpirePreAuths)
	mux.HandleFunc("POST /mandates/{id}/preauth/{preauth_id}/capture", s.handleCapturePreAuth)
	mux.HandleFunc("POST /mandates/{id}/preauth/{preauth_id}/release", s.handleReleasePreAuth)
	mux.HandleFunc("GET /mandates/{id}/preauth/{preauth_id}", s.handleGetPreAuth)
	mux.HandleFunc("POST /revaluations", s.handleCreateRevaluation)
	mux.HandleFunc("POST /reconcile", s.handleReconcile)
	mux.HandleFunc("POST /reconcile/export", s.handleReconcileExport)
	mux.HandleFunc("POST /compliance/large-tx-reports", s.handleLargeTxReports)
	mux.HandleFunc("GET /compliance/large-tx-reports", s.handleListLargeTxReports)
	mux.HandleFunc("POST /compliance/large-tx-reports/file", s.handleFileLargeTxReport)
	mux.HandleFunc("POST /compliance/sar/draft", s.handleDraftSAR)
	mux.HandleFunc("POST /compliance/sar/{id}/file", s.handleFileSAR)
	mux.HandleFunc("GET /compliance/sar/{id}", s.handleGetSAR)
	mux.HandleFunc("GET /compliance/sar", s.handleListSARs)
	mux.HandleFunc("GET /settlement", s.handleSettlement)
	mux.HandleFunc("GET /cash-flow", s.handleCashFlow)
	mux.HandleFunc("GET /tax-report", s.handleTaxReport)
	mux.HandleFunc("GET /settlement/next-window", s.handleSettlementNextWindow)
	mux.HandleFunc("GET /settlement/deferred", s.handleListSettlementDeferrals)
	mux.HandleFunc("POST /settlement/advance", s.handleAdvanceSettlementWindows)
	mux.HandleFunc("POST /settlement/deferred/{id}/settle", s.handleSettleDeferredTransfer)
	mux.HandleFunc("GET /aging", s.handleAging)
	mux.HandleFunc("GET /liquidity/intraday", s.handleIntradayLiquidity)
	mux.HandleFunc("POST /holds", s.handleCreateHold)
	mux.HandleFunc("GET /holds", s.handleListHolds)
	mux.HandleFunc("GET /holds/{id}", s.handleGetHold)
	mux.HandleFunc("POST /holds/expire", s.handleExpireHolds)
	// LG-185: settlement-SLA clock evaluation — the operator-facing
	// sweep that fires breaches for watches past their rail's
	// settlement SLA (see ledger.CheckSLAClocks).
	mux.HandleFunc("POST /sla/check", s.handleCheckSLA)
	// LG-561: settlement-SLA watch inventory — every watch by ID,
	// filterable by kind, rail, derived open/closed state, and the
	// sticky breached flag (see ledger.ListSLAWatchesByKind et al.).
	mux.HandleFunc("GET /sla/watches", s.handleListSLAWatches)
	// LG-563: balance threshold watch inventory — every configured
	// alert band by (account, currency), filterable by account and
	// currency (see ledger.ListBalanceWatches).
	mux.HandleFunc("GET /balance-watches", s.handleListBalanceWatches)
	// LG-129: transfer disputes — payer-initiated chargeback-style
	// claims that freeze the disputed amount on the payee via a hold.
	mux.HandleFunc("POST /disputes", s.handleRaiseDispute)
	mux.HandleFunc("POST /disputes/{id}/resolve", s.handleResolveDispute)
	mux.HandleFunc("POST /disputes/{id}/representment", s.handleSubmitRepresentment)
	// LG-609: representment evidence-package readback for the
	// operator/arbiter (see ledger.GetRepresentment).
	mux.HandleFunc("GET /disputes/{id}/representment", s.handleGetRepresentment)
	mux.HandleFunc("POST /disputes/{id}/adjudicate", s.handleAdjudicateRepresentment)
	mux.HandleFunc("GET /disputes", s.handleListDisputes)
	mux.HandleFunc("GET /disputes/{id}", s.handleGetDispute)
	mux.HandleFunc("POST /term-deposits", s.handleOpenTermDeposit)
	mux.HandleFunc("POST /term-deposits/sweep", s.handleSweepTermDeposits)
	mux.HandleFunc("GET /term-deposits", s.handleListTermDeposits)
	mux.HandleFunc("GET /term-deposits/{id}", s.handleGetTermDeposit)
	// LG-612: cumulative booked-interest readback for one deposit
	// (see ledger.TermDepositInterestAccrued).
	mux.HandleFunc("GET /term-deposits/{id}/interest-accrued", s.handleGetTermDepositInterestAccrued)
	mux.HandleFunc("POST /term-deposits/{id}/accrue", s.handleAccrueTermInterest)
	mux.HandleFunc("POST /term-deposits/{id}/mature", s.handleMatureTermDeposit)
	mux.HandleFunc("POST /term-deposits/{id}/withdraw", s.handleWithdrawTermDeposit)
	// LG-140: payout instruction lifecycle — draft -> approved ->
	// submitted -> settled | failed, with cancel from draft/approved.
	mux.HandleFunc("POST /payouts", s.handleCreatePayout)
	mux.HandleFunc("GET /payouts", s.handleListPayouts)
	mux.HandleFunc("GET /payouts/{id}", s.handleGetPayout)
	mux.HandleFunc("POST /payouts/{id}/approve", s.handleApprovePayout)
	mux.HandleFunc("POST /payouts/{id}/submit", s.handleSubmitPayout)
	mux.HandleFunc("POST /payouts/{id}/settle", s.handleSettlePayout)
	mux.HandleFunc("POST /payouts/{id}/fail", s.handleFailPayout)
	mux.HandleFunc("POST /payouts/{id}/cancel", s.handleCancelPayout)
	mux.HandleFunc("POST /payouts/{id}/amount", s.handleAmendPayoutAmount)
	mux.HandleFunc("POST /payouts/{id}/destination", s.handleAmendPayoutDestination)
	mux.HandleFunc("POST /payouts/{id}/currency", s.handleAmendPayoutCurrency)
	mux.HandleFunc("POST /payouts/{id}/rail", s.handleAmendPayoutRail)
	mux.HandleFunc("POST /payouts/{id}/payee", s.handleAmendPayoutPayeeAccount)
	mux.HandleFunc("POST /payouts/{id}/purpose", s.handleAmendPayoutPurposeCode)
	mux.HandleFunc("POST /payouts/{id}/expires-at", s.handleAmendPayoutExpiresAt)
	mux.HandleFunc("POST /payouts/expire", s.handleExpirePayouts)
	// LG-161: ACH return (dishonored entry) file booking.
	mux.HandleFunc("POST /ach/returns", s.handleACHReturns)
	mux.HandleFunc("POST /fednow/pacs008", s.handleFedNowPacs008)
	mux.HandleFunc("POST /camt054/import", s.handleCAMT054Import)
	mux.HandleFunc("POST /credit-lines", s.handleGrantCreditLine)
	mux.HandleFunc("POST /credit-lines/reduce", s.handleReduceCreditLine)
	// LG-275: collateral haircut revision — the in-place risk-discount
	// path; pledging / revaluing / releasing stay ledger-only.
	mux.HandleFunc("POST /collateral/{account}/{asset}/haircut", s.handleAmendCollateralHaircut)
	// LG-564: collateral position inventory — the read side of the
	// registry, so a haircut revision is never made blind.
	mux.HandleFunc("GET /collateral/{account}", s.handleListCollateralPositions)
	// LG-565: collateral coverage readback — effective/drawn/ratio
	// against the requirement, margin-call distance without
	// recording one.
	mux.HandleFunc("GET /collateral/{account}/coverage", s.handleGetCollateralCoverage)
	mux.HandleFunc("GET /credit-lines", s.handleGetCreditLine)
	// LG-566: credit-line book inventory — every granted line with
	// live utilization, so the book can be audited without guessing
	// account names for the single-line read.
	mux.HandleFunc("GET /credit-lines/list", s.handleListCreditLines)
	// LG-568: allocation rule inventory — every registered
	// month-end split rule with its targets, read-only.
	mux.HandleFunc("GET /allocation-rules", s.handleListAllocationRules)
	// LG-569: auto-sweep rule inventory — every registered
	// treasury sweep rule with its last firing time, read-only.
	mux.HandleFunc("GET /autosweep/rules", s.handleListAutoSweepRules)
	// LG-570: positive-pay exception queue inventory — every
	// stuck presented check with reason and adjudication state,
	// read-only.
	mux.HandleFunc("GET /positive-pay/exceptions", s.handleListPositivePayExceptions)
	// LG-571: clearing-batch inventory — every net-settlement
	// batch with its held legs and settled entry IDs, read-only.
	mux.HandleFunc("GET /clearing-batches", s.handleListClearingBatches)
	// LG-572: installment-plan inventory — every plan with its
	// lifecycle state and posted-period progress, read-only.
	mux.HandleFunc("GET /installment-plans", s.handleListInstallmentPlans)
	// LG-574: FX limit-order book inventory — every order with
	// its pair, limit price, and fill progress, read-only.
	mux.HandleFunc("GET /fx-limit-orders", s.handleListFXLimitOrders)
	// LG-575: FX forward book inventory — every contract with
	// its pair, locked rate, and value date, read-only.
	mux.HandleFunc("GET /fx-forwards", s.handleListFXForwards)
	// LG-576: FTP curve inventory — every configured internal
	// funding rate curve with its version, read-only.
	mux.HandleFunc("GET /ftp-curves", s.handleListFtpCurves)
	// LG-577: dividend inventory — every declaration with its
	// pool, payouts, and void marker, read-only.
	mux.HandleFunc("GET /dividends", s.handleListDividends)
	// LG-578: client-money account inventory — every marked
	// (segregated) account ID, sorted, read-only.
	mux.HandleFunc("GET /client-money/accounts", s.handleListClientMoneyAccounts)
	// LG-579: deferred-revenue contract inventory — every
	// upfront receipt with its period progress and status,
	// read-only (listing never recognizes a period).
	mux.HandleFunc("GET /deferred-revenues", s.handleListDeferredRevenues)
	// LG-580: cash-class account inventory — every mark with
	// its currency scope (empty = every currency), read-only.
	mux.HandleFunc("GET /cash-accounts", s.handleListCashAccounts)
	// LG-581: correspondent-fee corridor inventory — every
	// configured flat fee by (from, to), read-only (listing
	// never estimates or books).
	mux.HandleFunc("GET /correspondent-fees", s.handleListCorrespondentFees)
	// LG-582: FX rate-breaker inventory — every configured
	// pair's deviation budget, anchor and trip state,
	// read-only (listing never evaluates a live rate).
	mux.HandleFunc("GET /fx-rate-breakers", s.handleListFXRateBreakers)
	// LG-603: on-demand FX triangular-inconsistency list --
	// current cycles past the given threshold, read-only
	// (listing never reports, counts or re-arms the watcher).
	mux.HandleFunc("GET /fx-rate-inconsistencies", s.handleListFXRateInconsistencies)
	// LG-604: on-demand balance-health violation list --
	// invariants broken right now, read-only (listing never
	// audits, counts or repairs; equation check is a rotating
	// spot check, not full coverage per GET).
	mux.HandleFunc("GET /balance-health-violations", s.handleListBalanceHealthViolations)
	// LG-608: multilateral netting plan preview -- before /
	// minimal transfers / residual after for a participant
	// set, read-only (previewing never books, registers the
	// session key, or audits; the same session_id stays
	// settleable afterwards).
	mux.HandleFunc("GET /netting/plan", s.handleGetNettingPlan)
	// LG-605: on-demand FX rate expiry-alert list -- expired
	// rates, plus stale ones inside an opt-in warning window,
	// read-only (listing never reports, counts or re-arms the
	// watcher).
	mux.HandleFunc("GET /fx-rate-alerts", s.handleListFXRateAlerts)
	// LG-606: client-money segregation report — per-account
	// balances, per-currency required vs journal-recomputed
	// segregated totals and the zero-gap assertion, read-only
	// (reading never marks or unmarks an account).
	mux.HandleFunc("GET /client-money/segregation-report", s.handleGetSegregationReport)
	// LG-607: dormant-account inventory — every marked account
	// with marked_at/last_activity, read-only (listing never
	// detects, reactivates, charges or escheats).
	mux.HandleFunc("GET /dormant-accounts", s.handleListDormantAccounts)
	// LG-583: settlement-cutoff inventory — every configured
	// currency's cutoff time and timezone, read-only (listing
	// never derives a next window).
	mux.HandleFunc("GET /settlement-cutoffs", s.handleListSettlementCutoffs)
	// LG-584: anchor-checkpoint inventory — every audit-chain
	// checkpoint oldest first with its signing key, read-only
	// (listing never anchors or verifies).
	mux.HandleFunc("GET /anchor-checkpoints", s.handleListAnchorCheckpoints)
	// LG-585: FX rate-override inventory — every proposed
	// manual override with its maker-checker state,
	// read-only (listing never approves or sweeps expiry).
	mux.HandleFunc("GET /fx-rate-overrides", s.handleListFXRateOverrides)
	// LG-586: liquidity alert-threshold inventory — every
	// configured low-liquidity floor, read-only (listing
	// never sets a threshold or evaluates an alert).
	mux.HandleFunc("GET /liquidity-alert-thresholds", s.handleListLiquidityAlertThresholds)
	// LG-587: review vote-delegation inventory — every
	// non-revoked delegation, read-only (listing never
	// grants, revokes or casts a delegated vote).
	mux.HandleFunc("GET /review-delegations", s.handleListReviewDelegations)
	// LG-588: interest-tier inventory — the installed
	// tiered deposit-rate ladder, read-only (listing never
	// sets the ladder or accrues interest).
	mux.HandleFunc("GET /interest-tiers", s.handleListInterestTiers)
	// LG-589: rebate-tier inventory — the installed
	// maker-rebate ladder, read-only (listing never sets
	// the ladder, quotes or settles rebates).
	mux.HandleFunc("GET /rebate-tiers", s.handleListRebateTiers)
	// LG-590: posting-rule inventory — the installed
	// automatic posting rules in registration order,
	// read-only (listing never replaces the rule set or
	// evaluates a rule).
	mux.HandleFunc("GET /posting-rules", s.handleListPostingRules)
	// LG-591: TSA timestamp-anchor inventory — loaded
	// anchors oldest first, read-only (listing never
	// anchors, verifies tokens or configures a TSA).
	mux.HandleFunc("GET /timestamp-anchors", s.handleListTimestampAnchors)
	mux.HandleFunc("POST /credit-lines/accrue-interest", s.handleAccrueCreditInterest)
	mux.HandleFunc("POST /ecl/exposures", s.handleRegisterECLExposure)
	mux.HandleFunc("POST /ecl/exposures/dpd", s.handleSetECLDaysPastDue)
	mux.HandleFunc("GET /ecl/exposures", s.handleListECLExposures)
	mux.HandleFunc("POST /ecl/provisions", s.handleBookECLProvision)
	mux.HandleFunc("POST /ecl/config", s.handleSetECLStageConfig)
	mux.HandleFunc("POST /holds/{id}/capture", s.handleCaptureHold)
	mux.HandleFunc("POST /holds/{id}/capture/partial", s.handlePartialCaptureHold)
	mux.HandleFunc("POST /holds/{id}/release", s.handleReleaseHold)
	mux.HandleFunc("POST /accounts/{id}/freeze", s.handleFreezeAccount)
	mux.HandleFunc("POST /accounts/{id}/unfreeze", s.handleUnfreezeAccount)
	mux.HandleFunc("POST /accounts/{id}/partial-freeze", s.handlePartialFreezeAccount)
	mux.HandleFunc("POST /accounts/{id}/partial-unfreeze", s.handlePartialUnfreezeAccount)
	mux.HandleFunc("POST /accounts/{id}/kyc", s.handleSetKyc)
	mux.HandleFunc("GET /accounts/{id}/kyc", s.handleGetKyc)
	mux.HandleFunc("POST /kyc/expire", s.handleExpireKyc)
	mux.HandleFunc("POST /accounts/{id}/ubo", s.handleSetUbo)
	mux.HandleFunc("GET /accounts/{id}/ubo", s.handleGetUbo)
	mux.HandleFunc("GET /accounts/{id}/ubo/resolved", s.handleResolveUbo)
	mux.HandleFunc("POST /ubo/threshold", s.handleSetUboThreshold)
	mux.HandleFunc("POST /invoices", s.handleIssueInvoice)
	mux.HandleFunc("GET /invoices", s.handleListInvoices)
	mux.HandleFunc("GET /invoices/{id}", s.handleGetInvoice)
	mux.HandleFunc("POST /invoices/apply", s.handleApplyInvoicePayment)
	mux.HandleFunc("POST /invoices/{id}/void", s.handleVoidInvoice)
	mux.HandleFunc("POST /invoices/{id}/due-date", s.handleAmendInvoiceDueDate)
	mux.HandleFunc("POST /invoices/{id}/memo", s.handleAmendInvoiceMemo)
	mux.HandleFunc("POST /invoices/{id}/currency", s.handleAmendInvoiceCurrency)
	mux.HandleFunc("POST /invoices/{id}/amount", s.handleAmendInvoiceAmount)
	mux.HandleFunc("POST /invoices/{id}/account", s.handleAmendInvoiceAccount)
	mux.HandleFunc("POST /invoices/sweep-overdue", s.handleSweepOverdueInvoices)
	mux.HandleFunc("POST /accounts/{id}/suspend", s.handleSuspendAccount)
	mux.HandleFunc("POST /accounts/{id}/resume", s.handleResumeAccount)
	mux.HandleFunc("POST /virtual-accounts", s.handleRegisterVirtualAccount)
	mux.HandleFunc("GET /virtual-accounts", s.handleListVirtualAccounts)
	mux.HandleFunc("DELETE /virtual-accounts/{van}", s.handleUnregisterVirtualAccount)
	mux.HandleFunc("POST /accounts/{id}/close", s.handleCloseAccount)
	mux.HandleFunc("PUT /rules/{id}", s.handleSetJournalRule)
	mux.HandleFunc("DELETE /rules/{id}", s.handleDeleteJournalRule)
	mux.HandleFunc("GET /rules", s.handleListJournalRules)
	mux.HandleFunc("PUT /velocity-limits", s.handleSetVelocityLimit)
	mux.HandleFunc("DELETE /velocity-limits", s.handleClearVelocityLimit)
	mux.HandleFunc("GET /velocity-limits", s.handleListVelocityLimits)
	mux.HandleFunc("GET /velocity-limits/usage", s.handleVelocityLimitUsage)
	mux.HandleFunc("POST /periods/{id}/close", s.handleClosePeriod)
	mux.HandleFunc("POST /periods/{id}/preflight", s.handlePeriodPreflight)
	mux.HandleFunc("POST /periods/{id}/reopen", s.handleReopenPeriod)
	mux.HandleFunc("POST /periods/{id}/auto-close", s.handleSchedulePeriodAutoClose)
	mux.HandleFunc("POST /periods/{id}/auto-close/cancel", s.handleCancelPeriodAutoClose)
	mux.HandleFunc("GET /periods/{id}/auto-close", s.handleGetPeriodAutoClose)
	mux.HandleFunc("GET /periods/auto-close", s.handleListPeriodAutoCloses)
	mux.HandleFunc("GET /closed-periods", s.handleListClosedPeriods)
	mux.HandleFunc("GET /gift-card-movements", s.handleListGiftCardMovements)
	mux.HandleFunc("GET /gift-cards/{card_no}", s.handleGetGiftCard)
	mux.HandleFunc("GET /deferred-revenue-movements", s.handleListDeferredRevenueMovements)
	mux.HandleFunc("GET /expense-movements", s.handleListExpenseMovements)
	mux.HandleFunc("GET /loyalty-movements", s.handleListLoyaltyMovements)
	mux.HandleFunc("GET /payout-charge-requests", s.handleListPayoutChargeRequests)
	mux.HandleFunc("GET /payout-charges", s.handleListPayoutCharges)
	mux.HandleFunc("GET /mt202-charges", s.handleListMT202Charges)
	mux.HandleFunc("GET /rebate-settlement", s.handleListRebateSettlement)
	mux.HandleFunc("GET /report-runs", s.handleListReportRuns)
	mux.HandleFunc("GET /report-schedules/{id}", s.handleGetReportSchedule)
	mux.HandleFunc("GET /idempotency-keys", s.handleListIdempotencyKeys)
	mux.HandleFunc("PUT /closing-accounts", s.handleSetClosingAccounts)
	mux.HandleFunc("GET /closing-accounts", s.handleGetClosingAccounts)
	mux.HandleFunc("POST /accounts/{id}/parent", s.handleSetParent)
	mux.HandleFunc("POST /denylist", s.handleAddDenylist)
	mux.HandleFunc("GET /denylist", s.handleListDenylist)
	mux.HandleFunc("DELETE /denylist/{value}", s.handleRemoveDenylist)
	mux.HandleFunc("POST /denylist/import", s.handleImportDenylist)
	mux.HandleFunc("GET /entries", s.handleListEntries)
	mux.HandleFunc("GET /entries/verify", s.handleVerifyEntries)
	mux.HandleFunc("POST /entries/anchor", s.handleAnchorCheckpoint)
	mux.HandleFunc("POST /entries/tsa-anchor", s.handleTSAAnchor)
	mux.HandleFunc("GET /audit/verify", s.handleAuditVerify)
	mux.HandleFunc("GET /audit/export", s.handleAuditExport)
	mux.HandleFunc("POST /api-keys", s.handleCreateAPIKey)
	mux.HandleFunc("GET /api-keys", s.handleListAPIKeys)
	mux.HandleFunc("GET /api-keys/{id}", s.handleGetAPIKey)
	mux.HandleFunc("POST /api-keys/{id}/rotate", s.handleRotateAPIKey)
	mux.HandleFunc("POST /api-keys/{id}/revoke", s.handleRevokeAPIKey)
	mux.HandleFunc("POST /pii/erase", s.handleRequestPIIErasure)
	mux.HandleFunc("POST /pii/erase/{id}/approve", s.handleApprovePIIErasure)
	mux.HandleFunc("POST /pii/erase/{id}/reject", s.handleRejectPIIErasure)
	mux.HandleFunc("GET /pii/erasures", s.handleListPIIErasures)
	mux.HandleFunc("GET /pii/erasures/{id}", s.handleGetPIIErasure)
	mux.HandleFunc("GET /events", s.handleOutboxEvents)
	mux.HandleFunc("GET /events/stream", s.handleOutboxStream)
	mux.HandleFunc("GET /events/stream/slow-drops", s.handleOutboxStreamSlowDrops)
	mux.HandleFunc("GET /webhooks/deliveries", s.handleWebhookDeliveries)
	mux.HandleFunc("GET /accounts/{id}/balance", s.handleBalance)
	// LG-613: monthly spend budget usage readback for one account
	// (see ledger.AccountBudget / ledger.MonthlySpend).
	mux.HandleFunc("GET /accounts/{id}/budget", s.handleAccountBudget)
	mux.HandleFunc("GET /accounts/{id}/entries", s.handleListAccountEntries)
	mux.HandleFunc("GET /accounts/{id}/snapshot", s.handleSnapshot)
	mux.HandleFunc("GET /accounts/{id}/merkle-proof", s.handleMerkleProof)
	mux.HandleFunc("GET /accounts/{id}/balance-at", s.handleBalanceAt)
	mux.HandleFunc("GET /accounts/{id}/ofx", s.handleOFXExport)
	mux.HandleFunc("GET /exports/pain001", s.handlePain001Export)
	mux.HandleFunc("GET /exports/pain007", s.handlePain007Export)
	mux.HandleFunc("GET /exports/mt101", s.handleMT101Export)
	mux.HandleFunc("POST /exports/mt101/apply", s.handleMT101Apply)
	mux.HandleFunc("GET /exports/pain001/instructions", s.handleListPainInstructions)
	mux.HandleFunc("GET /exports/pain001/{msgid}/status", s.handlePain001Status)
	mux.HandleFunc("POST /exports/pain001/{msgid}/receipts", s.handlePain001Receipts)
	mux.HandleFunc("POST /exports/pain001/{msgid}/settle", s.handlePain001Settle)
	mux.HandleFunc("POST /exports/pain001/apply", s.handlePain001Apply)
	mux.HandleFunc("POST /exports/pain002/apply", s.handlePain002Apply)
	mux.HandleFunc("POST /exports/pacs002/apply", s.handlePacs002Apply)
	mux.HandleFunc("POST /exports/pacs007/apply", s.handlePacs007Apply)
	mux.HandleFunc("POST /exports/pacs004/apply", s.handlePacs004Apply)
	mux.HandleFunc("POST /exports/pacs003/apply", s.handlePacs003Apply)
	mux.HandleFunc("POST /exports/pacs010/apply", s.handlePacs010Apply)
	mux.HandleFunc("POST /exports/pacs009/apply", s.handlePacs009Apply)
	mux.HandleFunc("POST /exports/pacs028/answer", s.handlePacs028Answer)
	mux.HandleFunc("POST /exports/pain008/apply", s.handlePain008Apply)
	mux.HandleFunc("POST /exports/pain008/initiate", s.handlePain008Initiate)
	mux.HandleFunc("POST /exports/pain014/apply", s.handlePain014Apply)
	mux.HandleFunc("POST /exports/pain012/apply", s.handlePain012Apply)
	mux.HandleFunc("GET /exports/pain002", s.handlePain002Export)
	mux.HandleFunc("GET /exports/pain010", s.handlePain010Export)
	mux.HandleFunc("GET /exports/pain011", s.handlePain011Export)
	mux.HandleFunc("GET /exports/pain017", s.handlePain017Export)
	mux.HandleFunc("GET /exports/pain018", s.handlePain018Export)
	mux.HandleFunc("GET /exports/pain013", s.handlePain013Export)
	mux.HandleFunc("GET /exports/pain014", s.handlePain014Export)
	mux.HandleFunc("GET /exports/pain009", s.handlePain009Export)
	mux.HandleFunc("GET /exports/pain008", s.handlePain008Export)
	mux.HandleFunc("GET /exports/pacs002", s.handlePacs002Export)
	mux.HandleFunc("GET /exports/pacs028", s.handlePacs028Export)
	mux.HandleFunc("GET /exports/pacs004", s.handlePacs004Export)
	mux.HandleFunc("POST /exports/mt103", s.handleMT103Export)
	mux.HandleFunc("POST /exports/mt103/apply", s.handleMT103Apply)
	mux.HandleFunc("POST /exports/mt192", s.handleMT192Export)
	mux.HandleFunc("POST /exports/mt192/apply", s.handleMT192Apply)
	mux.HandleFunc("POST /exports/mt195/apply", s.handleMT195Apply)
	mux.HandleFunc("POST /exports/mt190/apply", s.handleMT190Apply)
	mux.HandleFunc("POST /exports/mt191/apply", s.handleMT191Apply)
	mux.HandleFunc("POST /exports/mt290/apply", s.handleMT290Apply)
	mux.HandleFunc("POST /exports/mt900910", s.handleMT900910Export)
	mux.HandleFunc("POST /exports/mt202", s.handleMT202Export)
	mux.HandleFunc("POST /exports/mt202/apply", s.handleMT202Apply)
	mux.HandleFunc("POST /exports/mt199", s.handleMT199Export)
	mux.HandleFunc("POST /exports/mt195", s.handleMT195Export)
	mux.HandleFunc("POST /exports/mt196", s.handleMT196Export)
	mux.HandleFunc("POST /exports/mt196/apply", s.handleMT196Apply)
	mux.HandleFunc("POST /exports/mt999", s.handleMT999Export)
	mux.HandleFunc("POST /exports/mt999/apply", s.handleMT999Apply)
	mux.HandleFunc("POST /exports/mt920", s.handleMT920Export)
	mux.HandleFunc("POST /exports/mt920/apply", s.handleMT920Apply)
	mux.HandleFunc("GET /exports/accounting/xero", s.handleAccountingXeroExport)
	mux.HandleFunc("GET /exports/accounting/quickbooks", s.handleAccountingQuickBooksExport)
	mux.HandleFunc("GET /exports/pacs009", s.handlePacs009Export)
	mux.HandleFunc("GET /exports/pacs007", s.handlePacs007Export)
	mux.HandleFunc("GET /exports/pacs010", s.handlePacs010Export)
	mux.HandleFunc("GET /exports/pacs003", s.handlePacs003Export)
	mux.HandleFunc("GET /exports/pacs008", s.handlePacs008Export)
	mux.HandleFunc("GET /repairs/{id}", s.handleGetRepair)
	mux.HandleFunc("POST /repairs/{id}/fix", s.handleRepairFix)
	mux.HandleFunc("GET /exports/camt052", s.handleCAMT052Export)
	mux.HandleFunc("GET /exports/camt053", s.handleCAMT053Export)
	mux.HandleFunc("GET /exports/camt054", s.handleCAMT054Export)
	mux.HandleFunc("GET /exports/camt060", s.handleCAMT060Export)
	mux.HandleFunc("POST /exports/camt060/apply", s.handleCAMT060Apply)
	mux.HandleFunc("POST /exports/camt060/fulfill", s.handleCAMT060Fulfill)
	mux.HandleFunc("GET /exports/camt060/requests", s.handleListCAMT060Requests)
	mux.HandleFunc("GET /exports/camt060/requests/{msg_id}", s.handleGetCAMT060Request)
	mux.HandleFunc("DELETE /exports/camt060/requests/{msg_id}", s.handleCAMT060CancelRequest)
	mux.HandleFunc("GET /exports/snapshot", s.handleSnapshotExport)
	mux.HandleFunc("GET /exports/mt940", s.handleMT940Export)
	mux.HandleFunc("GET /exports/mt950", s.handleMT950Export)
	mux.HandleFunc("GET /exports/mt942", s.handleMT942Export)
	mux.HandleFunc("GET /exports/mt941", s.handleMT941Export)
	mux.HandleFunc("GET /exports/mt300", s.handleMT300Export)
	mux.HandleFunc("POST /exports/mt300/apply", s.handleMT300Apply)
	mux.HandleFunc("GET /exports/mt304", s.handleMT304Export)
	mux.HandleFunc("POST /exports/mt304/apply", s.handleMT304Apply)
	mux.HandleFunc("GET /exports/mt320", s.handleMT320Export)
	mux.HandleFunc("POST /exports/mt320/apply", s.handleMT320Apply)
	mux.HandleFunc("GET /exports/mt321", s.handleMT321Export)
	mux.HandleFunc("POST /exports/mt321/apply", s.handleMT321Apply)
	mux.HandleFunc("GET /exports/mt210", s.handleMT210Export)
	mux.HandleFunc("POST /exports/mt210/apply", s.handleMT210Apply)
	mux.HandleFunc("GET /exports/mt292", s.handleMT292Export)
	mux.HandleFunc("POST /exports/mt292/apply", s.handleMT292Apply)
	mux.HandleFunc("POST /exports/mt296/apply", s.handleMT296Apply)
	mux.HandleFunc("POST /exports/mt296", s.handleMT296Export)
	mux.HandleFunc("POST /exports/mt295/apply", s.handleMT295Apply)
	mux.HandleFunc("POST /exports/mt295", s.handleMT295Export)
	mux.HandleFunc("GET /exports/camt057", s.handleCAMT057Export)
	mux.HandleFunc("GET /exports/camt058", s.handleCAMT058Export)
	mux.HandleFunc("POST /cancellations", s.handleRequestCancellation)
	mux.HandleFunc("GET /cancellations", s.handleListCancellations)
	mux.HandleFunc("POST /rfp", s.handleCreateRfP)
	mux.HandleFunc("GET /rfp", s.handleListRfPs)
	mux.HandleFunc("POST /rfp/{id}/accept", s.handleAcceptRfP)
	mux.HandleFunc("POST /rfp/{id}/reject", s.handleRejectRfP)
	mux.HandleFunc("GET /exports/camt056", s.handleCAMT056Export)
	mux.HandleFunc("GET /exports/camt055", s.handleCAMT055Export)
	mux.HandleFunc("POST /exports/camt029/apply", s.handleCAMT029Apply)
	mux.HandleFunc("POST /exports/camt056/apply", s.handleCAMT056Apply)
	mux.HandleFunc("POST /exports/camt026/apply", s.handleCamt026Apply)
	mux.HandleFunc("POST /exports/camt026", s.handleCamt026Export)
	mux.HandleFunc("POST /exports/camt055/apply", s.handleCamt055Apply)
	mux.HandleFunc("POST /exports/camt057/apply", s.handleCamt057Apply)
	mux.HandleFunc("POST /exports/camt058/apply", s.handleCamt058Apply)
	mux.HandleFunc("POST /exports/pain013/apply", s.handlePain013Apply)
	mux.HandleFunc("POST /exports/pain009/apply", s.handlePain009Apply)
	mux.HandleFunc("POST /exports/pain007/apply", s.handlePain007Apply)
	mux.HandleFunc("POST /exports/pain010/apply", s.handlePain010Apply)
	mux.HandleFunc("POST /exports/pain011/apply", s.handlePain011Apply)
	mux.HandleFunc("POST /exports/pain017/apply", s.handlePain017Apply)
	mux.HandleFunc("POST /exports/pain018/apply", s.handlePain018Apply)
	mux.HandleFunc("GET /exports/camt029", s.handleCAMT029Export)
	mux.HandleFunc("GET /gpi/tracks", s.handleListGPITracks)
	mux.HandleFunc("GET /gpi/track/{uetr}", s.handleGPITrack)
	mux.HandleFunc("POST /gpi/track/{uetr}/advance", s.handleGPIAdvance)
	mux.HandleFunc("POST /gpi/link", s.handleGPILink)
	mux.HandleFunc("GET /accounts/{id}/statement", s.handleStatement)
	mux.HandleFunc("POST /ofx/import", s.handleOFXImport)
	mux.HandleFunc("POST /camt052/import", s.handleCAMT052Import)
	mux.HandleFunc("POST /mt941/import", s.handleMT941Import)
	mux.HandleFunc("POST /mt940/import", s.handleMT940Import)
	mux.HandleFunc("POST /mt942/import", s.handleMT942Import)
	mux.HandleFunc("POST /mt950/import", s.handleMT950Import)
	mux.HandleFunc("POST /mt900910/import", s.handleMT900910Import)
	mux.HandleFunc("POST /camt053/import", s.handleCAMT053Import)
	mux.HandleFunc("GET /accounts/{id}/trial-balance", s.handleTrialBalance)
	mux.HandleFunc("GET /accounts/{id}/rollup", s.handleRollup)
	mux.HandleFunc("PUT /accounts/{id}/tags", s.handleSetAccountTags)
	mux.HandleFunc("PUT /accounts/{id}/alias", s.handleSetAlias)
	mux.HandleFunc("GET /accounts/{id}/alias", s.handleGetAlias)
	mux.HandleFunc("GET /accounts/{id}/external-mappings", s.handleListExternalMappings)
	mux.HandleFunc("POST /accounts/{id}/external-mappings", s.handleSetExternalMapping)
	mux.HandleFunc("DELETE /accounts/{id}/external-mappings", s.handleRemoveExternalMapping)
	mux.HandleFunc("GET /accounts/{id}/allowlist", s.handleGetTransferAllowlist)
	mux.HandleFunc("PUT /accounts/{id}/allowlist", s.handleSetTransferAllowlist)
	mux.HandleFunc("PUT /sweep-reserves", s.handleSetSweepReserve)
	mux.HandleFunc("GET /sweep-reserves", s.handleListSweepReserves)
	mux.HandleFunc("DELETE /sweep-reserves", s.handleClearSweepReserve)
	mux.HandleFunc("GET /rollup", s.handleTagRollup)
	mux.HandleFunc("GET /balance-history", s.handleBalanceHistory)
	mux.HandleFunc("GET /snapshots/diff", s.handleSnapshotDiff)
	// GET /tenants lists every provisioned tenant ID (the default tenant
	// is "" — see ledger.DefaultTenantID). It is registered on the inner
	// mux so the tenant middleware below never treats it as a tenant
	// path: "/tenants" carries no "/tenants/" prefix.
	mux.HandleFunc("GET /tenants", s.handleListTenants)
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		// Ledger-sourced counters are aggregated across every
		// provisioned tenant: /metrics is a process-level scrape, and a
		// single-tenant deployment (whose only tenant is the default)
		// reports exactly what it always did.
		var auditWritten, auditDropped, outboxWritten, outboxDropped uint64
		var outboxStreamSlowDrops uint64
		var breaches, ruleLegs, freezeReleases, healthViolations uint64
		var limitOrderFills, limitOrderCancels uint64
		var deferredSettlements uint64
		// Per-rule posting-rule leg counts (LG-132), aggregated across
		// tenants like the other ledger-sourced counters above.
		postingRuleLegs := map[string]uint64{}
		var lowLiqAlerts uint64
		var paceAlerts uint64
		var vanAttributions uint64
		var fxStaleAlerts, fxExpiredAlerts, fxOverridden uint64
		var fxRefreshes, fxMoves, fxProviderFails uint64
		var fxInconsistent uint64
		var fxSpreadBookings uint64
		var fxSpreadCents int64
		var eclProvisions, eclMigrations uint64
		var delegationsGranted uint64
		var multisigSubmitted, multisigApproved, multisigRejected, multisigExpired uint64
		var dunningEscalations uint64
		var extMappingChanges uint64
		var entryLinkChanges uint64
		var mandateDebits uint64
		// LG-192: mandate pre-authorization lifecycle counters —
		// authorized, captured, released — aggregated across tenants
		// like the mandate debit counter above.
		var preauthAuthorized, preauthCaptured, preauthReleased uint64
		var gpiTracked, gpiSettled, gpiRejected uint64
		var retentionDeletions uint64
		// Per-reason-code ACH return counts (LG-161), aggregated
		// across tenants like the other ledger-sourced counters above.
		achReturns := map[string]uint64{}
		// FedNow pacs.008 posting/rejection counts (LG-163),
		// aggregated across tenants the same way.
		var fedNowPostings uint64
		fedNowRejections := map[string]uint64{}
		// FedNow pacs.008 outbound export count (LG-176),
		// aggregated across tenants the same way.
		var pacs008Exports uint64
		// SLA breach counts by rail (LG-185), aggregated across
		// tenants like the other ledger-sourced counters above.
		slaBreaches := map[string]uint64{}
		for _, l := range s.tenants.Ledgers() {
			if written, dropped, ok := l.AuditStats(); ok {
				auditWritten += written
				auditDropped += dropped
			}
			// The retention-deletion counter likewise lives in the
			// ledger: deletions happen inside ApplyAuditRetention,
			// not in a handler (see ledger/audit_retention.go,
			// LG-137).
			if n, ok := l.AuditRetentionDeletions(); ok {
				retentionDeletions += n
			}
			if written, dropped, ok := l.OutboxStats(); ok {
				outboxWritten += written
				outboxDropped += dropped
			}
			// The slow-consumer drop counter likewise lives in the
			// outbox: drops happen inside Emit when a live-tail
			// subscriber's bounded queue fills, not in a handler
			// (see ledger/outbox.go, LG-610).
			if drops, ok := l.OutboxSlowDrops(); ok {
				outboxStreamSlowDrops += drops
			}
			breaches += l.BalanceWatchBreachCount()
			paceAlerts += l.BudgetPaceAlertCount()
			lowLiqAlerts += l.LiquidityAlertCount()
			ruleLegs += l.RuleLegsCommitted()
			for rule, n := range l.PostingRuleLegCounts() {
				postingRuleLegs[rule] += n
			}
			vanAttributions += l.VANAttributionCount()
			freezeReleases += l.FrozenAutoReleases()
			// The FX limit-order counters likewise live in the ledger:
			// fills post inside MatchLimitOrders and cancels inside
			// CancelLimitOrder / the sweep's expiry pass, not in a
			// handler (see ledger/fx_limit_order.go, LG-191).
			limitOrderFills += l.LimitOrderFills()
			limitOrderCancels += l.LimitOrderCancels()
			// The settlement-deferral counter likewise lives in the
			// ledger: deferrals are decided inside the PostTransfer
			// commit paths, not in a handler (see
			// ledger/settlement_cutoff.go, LG-101).
			deferredSettlements += l.SettlementDeferredCount()
			healthViolations += l.HealthViolationCount()
			fxStaleAlerts += l.FXRateStaleAlertCount()
			fxExpiredAlerts += l.FXRateExpiredAlertCount()
			fxOverridden += l.FXRateOverrideConversionCount()
			fxRefreshes += l.FXRateRefreshCount()
			fxMoves += l.FXRateMovedCount()
			fxProviderFails += l.FXRateProviderFailCount()
			fxInconsistent += l.FXRateInconsistencyAlertCount()
			fxSpreadBookings += l.FXSpreadBookingCount()
			fxSpreadCents += l.FXSpreadCentsTotal()
			eclProvisions += l.ECLProvisionCount()
			eclMigrations += l.ECLStageMigrationCount()
			// The delegation-grant counter likewise lives in the
			// ledger: grants happen inside DelegateVote, not in a
			// handler (see ledger/review_delegation.go, LG-138).
			delegationsGranted += l.ReviewDelegationsGranted()
			// The multisig counters likewise live in the ledger:
			// submissions, quorum approvals, rejections, and expiries
			// happen inside the multisig paths, not in a handler (see
			// ledger/multisig.go, LG-142).
			multisigSubmitted += l.MultisigSubmitted()
			multisigApproved += l.MultisigApproved()
			multisigRejected += l.MultisigRejected()
			multisigExpired += l.MultisigExpired()
			dunningEscalations += l.DunningEscalationCount()
			extMappingChanges += l.ExternalMappingChangeCount()
			// The entry-link declaration counter likewise lives in the
			// ledger: links are declared inside DeclareEntryLink and
			// the reversal paths, not in a handler (see
			// ledger/links.go, LG-123).
			entryLinkChanges += l.EntryLinkChangeCount()
			// The mandate debit counter likewise lives in the ledger:
			// debits post inside DebitWithMandate, not in a handler
			// (see ledger/mandate.go, LG-125).
			mandateDebits += l.MandateDebitCount()
			// The pre-authorization lifecycle counters likewise live
			// in the ledger: authorizations open inside
			// AuthorizePreAuth, captures inside CapturePreAuth, and
			// releases inside ReleasePreAuth, not in a handler (see
			// ledger/mandate_preauth.go, LG-192).
			auth, cap, rel := l.PreAuthCounts()
			preauthAuthorized += auth
			preauthCaptured += cap
			preauthReleased += rel
			// The gpi lifecycle counters likewise live in the ledger:
			// tracks open inside CreatePayout and advance inside
			// AdvanceGPI / the pain.002 apply path, not in a handler
			// (see ledger/gpi.go, LG-165).
			tr, se, rj := l.GPICounts()
			gpiTracked += tr
			gpiSettled += se
			gpiRejected += rj
			// The SLA breach counter likewise lives in the ledger:
			// breaches fire inside CheckSLAClocks, not in a handler
			// (see ledger/sla.go, LG-185).
			for rail, n := range l.SLABreachCounts() {
				slaBreaches[rail] += n
			}
			// The ACH return counter likewise lives in the ledger:
			// returns book inside ProcessACHReturns, not in a handler
			// (see ledger/ach_return.go, LG-161).
			for code, n := range l.ACHReturnCounts() {
				achReturns[code] += n
			}
			// The FedNow counters likewise live in the ledger:
			// receipts book and rejections record inside
			// ProcessPacs008, not in a handler (see
			// ledger/fednow_pacs008.go, LG-163).
			postings, rejections := l.FedNowStats()
			fedNowPostings += postings
			for reason, n := range rejections {
				fedNowRejections[reason] += n
			}
			// The pacs.008 export counter likewise lives in the
			// ledger: exports render inside ExportPacs008, not in a
			// handler (see ledger/pacs008_export.go, LG-176).
			pacs008Exports += l.Pacs008ExportCount()
		}
		s.metrics.AuditEventsTotal.Store(auditWritten)
		s.metrics.AuditDroppedTotal.Store(auditDropped)
		s.metrics.OutboxEventsTotal.Store(outboxWritten)
		s.metrics.OutboxDroppedTotal.Store(outboxDropped)
		s.metrics.OutboxStreamSlowDropsTotal.Store(outboxStreamSlowDrops)
		// The retention-deletion counter is synced from the ledgers
		// like the audit-log counters above: the ledger is the source
		// of truth, so the scrape overwrites (never accumulates) the
		// exposed series.
		s.metrics.AuditRetentionDeletionsTotal.Store(retentionDeletions)
		// The balance-watch breach counter lives in the ledger too (the
		// alert fires inside Post/Transfer/..., not in a handler).
		s.metrics.BalanceWatchBreaches.Store(breaches)
		// The budget pace alert counter likewise lives in the
		// ledger: alerts fire inside BudgetPace, not in a handler.
		s.metrics.BudgetPaceAlertsTotal.Store(paceAlerts)
		// The low-liquidity alert counter likewise lives in the ledger:
		// alerts fire inside EvaluateLiquidityAlerts, not in a handler.
		s.metrics.LowLiquidityAlerts.Store(lowLiqAlerts)
		// The rules-engine leg counter likewise lives in the ledger: the
		// legs commit inside Post, not in a handler.
		s.metrics.JournalRuleLegsTotal.Store(ruleLegs)
		// The per-rule posting-rule leg counts likewise live in the
		// ledger: the legs commit inside the transfer/capture/sweep
		// write paths, not in a handler (see ledger/posting_rules.go,
		// LG-132). The ledger is the source of truth, so the scrape
		// overwrites (never accumulates) the exposed series.
		for rule, n := range postingRuleLegs {
			s.metrics.PostingRuleLegsTotal.Set(rule, n)
		}
		// The VAN attribution counter likewise lives in the ledger:
		// attributions apply inside Post/Transfer/..., not in a
		// handler.
		s.metrics.VANAttributionsTotal.Store(vanAttributions)
		// The freeze auto-release counter lives in the ledger too:
		// releases happen inside the write path and the background
		// sweeper, not in a handler.
		s.metrics.FreezeAutoReleasesTotal.Store(freezeReleases)
		// The FX limit-order fill/cancel counters likewise live in the
		// ledger: fills post inside MatchLimitOrders and cancels inside
		// CancelLimitOrder / the sweep's expiry pass, not in a handler
		// (see ledger/fx_limit_order.go, LG-191).
		s.metrics.LimitOrderFillsTotal.Store(limitOrderFills)
		s.metrics.LimitOrderCancelsTotal.Store(limitOrderCancels)
		// The settlement-deferral counter is mirrored like the other
		// ledger-sourced counters above.
		s.metrics.SettlementDeferredTotal.Store(deferredSettlements)
		// The balance-health violation counter lives in the ledger too:
		// violations are detected by the background watchdog inside the
		// ledger package, not in a handler.
		s.metrics.BalanceHealthViolations.Store(healthViolations)
		// The FX-rate watch alert counters likewise live in the ledger:
		// alerts are edge-triggered by the background watcher inside the
		// ledger package, not in a handler.
		s.metrics.FXRateStaleTotal.Store(fxStaleAlerts)
		s.metrics.FXRateExpiredTotal.Store(fxExpiredAlerts)
		// The manual-override conversion counter likewise lives in the
		// ledger: conversions price inside the FX write path, not in a
		// handler.
		s.metrics.FXRateOverriddenTotal.Store(fxOverridden)
		// The market-provider refresh counters likewise live in the
		// ledger: refreshes install inside the watcher's tick, not in a
		// handler.
		s.metrics.FXRateRefreshesTotal.Store(fxRefreshes)
		s.metrics.FXRateMovedTotal.Store(fxMoves)
		s.metrics.FXRateProviderFailedTotal.Store(fxProviderFails)
		// The FX-consistency alert counter likewise lives in the
		// ledger: inconsistencies are edge-triggered by the background
		// consistency watcher inside the ledger package.
		s.metrics.FXRateInconsistencyTotal.Store(fxInconsistent)
		// The FX-spread booking counters likewise live in the ledger:
		// spread legs journal inside the FX write paths, not in a
		// handler (see ledger/fx_spread.go, LG-93).
		s.metrics.FXSpreadBookingsTotal.Store(fxSpreadBookings)
		s.metrics.FXSpreadCentsTotal.Store(fxSpreadCents)
		// The ECL provision and stage-migration counters likewise live
		// in the ledger: provisions commit inside BookECLProvision and
		// migrations record inside the staging paths, not in a handler.
		s.metrics.ECLProvisionsTotal.Store(eclProvisions)
		s.metrics.ECLStageMigrationsTotal.Store(eclMigrations)
		// The delegation-grant counter likewise lives in the ledger:
		// grants happen inside DelegateVote, not in a handler (see
		// ledger/review_delegation.go, LG-138). The ledger is the
		// source of truth, so the scrape overwrites (never
		// accumulates) the exposed series.
		s.metrics.ReviewDelegationsTotal.Store(delegationsGranted)
		s.metrics.MultisigSubmittedTotal.Store(multisigSubmitted)
		s.metrics.MultisigApprovedTotal.Store(multisigApproved)
		s.metrics.MultisigRejectedTotal.Store(multisigRejected)
		s.metrics.MultisigExpiredTotal.Store(multisigExpired)
		// The dunning escalation counter likewise lives in the ledger:
		// escalations fire inside EscalateDunning, not in a handler.
		s.metrics.DunningEscalationsTotal.Store(dunningEscalations)
		// The external-mapping change counter likewise lives in the
		// ledger: mappings are declared inside SetExternalMapping /
		// RemoveExternalMapping, not in a handler.
		s.metrics.ExternalMappingChangesTotal.Store(extMappingChanges)
		s.metrics.EntryLinkChangesTotal.Store(entryLinkChanges)
		s.metrics.MandateDebitsTotal.Store(mandateDebits)
		// The pre-authorization counters mirror the ledger the same
		// way: the ledger is the source of truth, so the scrape
		// overwrites (never accumulates) the exposed series.
		s.metrics.PreAuthAuthorizedTotal.Store(preauthAuthorized)
		s.metrics.PreAuthCapturedTotal.Store(preauthCaptured)
		s.metrics.PreAuthReleasedTotal.Store(preauthReleased)
		// The gpi counters mirror the ledger the same way.
		s.metrics.GPITrackedTotal.Store(gpiTracked)
		s.metrics.GPISettledTotal.Store(gpiSettled)
		s.metrics.GPIRejectedTotal.Store(gpiRejected)
		// The SLA breach counter likewise lives in the ledger:
		// the ledger is the source of truth, so the scrape
		// overwrites (never accumulates) the exposed series.
		for rail, n := range slaBreaches {
			s.metrics.SLABreachTotal.Set(rail, n)
		}
		// The ACH return counter likewise lives in the ledger: the
		// ledger is the source of truth, so the scrape overwrites
		// (never accumulates) the exposed series.
		for code, n := range achReturns {
			s.metrics.ACHReturnsTotal.Set(code, n)
		}
		// The FedNow counters are mirrored the same way.
		s.metrics.FedNowPostings.Store(fedNowPostings)
		for reason, n := range fedNowRejections {
			s.metrics.FedNowRejections.Set(reason, n)
		}
		// The pacs.008 export counter is mirrored the same way: the
		// ledger is the source of truth, so the scrape overwrites
		// (never accumulates) the exposed series.
		s.metrics.Pacs008Exports.Store(pacs008Exports)
		// The tenant count is process-level, like the counters above.
		s.metrics.TenantsTotal.Store(uint64(s.tenants.Count()))
		// The audit-sink counters live in the sink itself (it is the
		// only producer); /metrics mirrors them when the sink runs.
		if s.auditSink != nil {
			sent, failed, dead := s.auditSink.Stats()
			s.metrics.AuditSinkSentTotal.Store(sent)
			s.metrics.AuditSinkFailedAttemptsTotal.Store(failed)
			s.metrics.AuditSinkDeadLettersTotal.Store(dead)
		}
		// The webhook failure counter likewise lives in the
		// dispatcher; /metrics mirrors it when webhooks run.
		if s.webhooks != nil {
			_, _, failures, _ := s.webhooks.Stats()
			s.metrics.WebhookFailuresTotal.Store(failures)
		}
		s.metrics.handleMetrics(w, r)
	})
	return s.apiVersionMiddleware(s.tenantMiddleware(s.apiKeyMiddleware(mux)))
}

// apiKeyCtxKey carries the authenticated API key through the request
// context (see apiKeyMiddleware).
type apiKeyCtxKey struct{}

// apiKeyRequiredScope maps a request to the API key scope it needs
// (LG-130). Key management is always admin:keys; reads need
// read:ledger; journal-booking paths need their write scope; review
// decisions and every other mutating operator path need admin:audit.
func apiKeyRequiredScope(method, path string) string {
	if strings.HasPrefix(path, "/api-keys") {
		return ledger.ScopeAdminKeys
	}
	if strings.HasPrefix(path, "/pii/") {
		return ledger.ScopeAdminAudit
	}
	if path == "/metrics" {
		return ledger.ScopeReadLedger
	}
	// The idempotency key registry is operator tooling: it exposes
	// replay-index internals, so it needs the operator scope even
	// though it is a GET (LG-152).
	if path == "/idempotency-keys" {
		return ledger.ScopeAdminAudit
	}
	if method == http.MethodGet || method == http.MethodHead {
		return ledger.ScopeReadLedger
	}
	if strings.HasPrefix(path, "/entries") {
		return ledger.ScopeWriteEntries
	}
	if strings.HasPrefix(path, "/transfers") {
		for _, op := range []string{"/approve", "/reject", "/expire"} {
			if strings.Contains(path, op) {
				return ledger.ScopeAdminAudit
			}
		}
		return ledger.ScopeWriteTransfer
	}
	return ledger.ScopeAdminAudit
}

// apiKeyMiddleware enforces API key authentication (LG-130). It is a
// pure pass-through until the ledger enables enforcement with
// ledger.WithAPIKeyAuth, so the anonymous-operator flow and every
// existing test keep working unchanged. Inside tenantMiddleware, so
// tenant resolution (and its path stripping) already happened and
// s.ledgerFor resolves the right per-tenant key registry.
func (s *server) apiKeyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l := s.ledgerFor(r)
		if !l.APIKeyAuthEnabled() {
			next.ServeHTTP(w, r)
			return
		}
		secret := r.Header.Get("X-API-Key")
		if secret == "" {
			// Bootstrap: with zero keys issued, POST /api-keys is open
			// so the first operator key can be minted; every other
			// route is 401.
			if r.Method == http.MethodPost && r.URL.Path == "/api-keys" && l.APIKeyCount() == 0 {
				next.ServeHTTP(w, r)
				return
			}
			s.metrics.APIKeyAuthFailuresTotal.Add(1)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing X-API-Key header"})
			return
		}
		key, err := l.AuthenticateAPIKey(secret)
		if err != nil {
			s.metrics.APIKeyAuthFailuresTotal.Add(1)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid API key"})
			return
		}
		if need := apiKeyRequiredScope(r.Method, r.URL.Path); !key.HasScope(need) {
			s.metrics.APIKeyAuthFailuresTotal.Add(1)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "API key lacks required scope: " + need})
			return
		}
		if !l.ConsumeAPIKeyQuota(key.ID) {
			s.metrics.APIKeyAuthFailuresTotal.Add(1)
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "API key rate quota exceeded"})
			return
		}
		// Attribute the audit trail to the key when the caller did not
		// name an explicit operator via x-ledger-actor.
		if r.Header.Get("x-ledger-actor") == "" {
			r = r.Clone(r.Context())
			r.Header.Set("X-Ledger-Actor", "apikey:"+key.Name)
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), apiKeyCtxKey{}, key)))
	})
}

// writeAPIKeyError maps ledger API key errors to HTTP status codes.
func writeAPIKeyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ledger.ErrAPIKeyNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, ledger.ErrAPIKeyInvalid), errors.Is(err, ledger.ErrAPIKeyExpired):
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
	case errors.Is(err, ledger.ErrAPIKeyRevoked):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
}

type createAPIKeyRequest struct {
	Name            string     `json:"name"`
	Scopes          []string   `json:"scopes"`
	ExpiresAt       *time.Time `json:"expires_at"`
	RateLimitPerMin int64      `json:"rate_limit_per_min"`
}

// handleCreateAPIKey implements POST /api-keys: mint a new API key.
// The secret is returned exactly once in this response — the ledger
// stores only its SHA-256 hash and can never reproduce it. Requires
// the admin:keys scope, except for the bootstrap call (zero keys
// issued yet), which the middleware lets through unauthenticated.
func (s *server) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	var req createAPIKeyRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	var exp time.Time
	if req.ExpiresAt != nil {
		exp = *req.ExpiresAt
	}
	k, secret, err := s.ledgerFor(r).CreateAPIKeyCtx(actx, req.Name, req.Scopes, exp, req.RateLimitPerMin)
	if err != nil {
		writeAPIKeyError(w, err)
		return
	}
	s.metrics.APIKeyCreationsTotal.Add(1)
	writeJSON(w, http.StatusCreated, map[string]any{"key": k, "secret": secret})
}

// handleListAPIKeys implements GET /api-keys: every key's public
// record (secret material never included). Requires admin:keys. The
// optional ?status= narrows the list to one effective lifecycle
// state (LG-547) — the still usable active keys, the revoked or
// expired cleanup queue — matched on the server's lazy predicate, so
// a key past its expiry reads as expired, never active, and a key
// both revoked and expired reads as revoked only. The optional
// ?scope= narrows it to the keys that effectively grant one scope
// (LG-549) — matched on HasScope, so admin:keys holders appear
// under every scope even though only admin:keys is stored on them,
// while ?scope=admin:keys matches admin holders only. The two
// filters intersect by key ID; status is validated first, so a
// request with both invalid keeps the status error. For either
// filter a missing, empty, or whitespace-only value means no
// filtering, any other unknown value is 400 (never an empty list),
// and a valid filter with no match is {"keys": []}, never null. The
// envelope is unchanged. Read-only: no audit event, no metrics.
//
//	curl -s localhost:8080/api-keys
//	curl -s 'localhost:8080/api-keys?status=active'
//	curl -s 'localhost:8080/api-keys?scope=write:transfer'
func (s *server) handleListAPIKeys(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := strings.TrimSpace(q.Get("status"))
	scope := strings.TrimSpace(q.Get("scope"))
	var keys []*ledger.APIKey
	if status != "" {
		var err error
		keys, err = s.ledgerFor(r).ListAPIKeysByStatus(status)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	if scope != "" {
		scoped, err := s.ledgerFor(r).ListAPIKeysByScope(scope)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if status == "" {
			keys = scoped
		} else {
			inScope := make(map[string]bool, len(scoped))
			for _, k := range scoped {
				inScope[k.ID] = true
			}
			both := make([]*ledger.APIKey, 0, len(keys))
			for _, k := range keys {
				if inScope[k.ID] {
					both = append(both, k)
				}
			}
			keys = both
		}
	}
	if keys == nil {
		keys = s.ledgerFor(r).ListAPIKeys()
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

// handleGetAPIKey implements GET /api-keys/{id}. Requires admin:keys.
func (s *server) handleGetAPIKey(w http.ResponseWriter, r *http.Request) {
	k, ok := s.ledgerFor(r).GetAPIKey(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ledger.ErrAPIKeyNotFound.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": k})
}

type rotateAPIKeyRequest struct {
	// GraceSeconds is how long the old secret keeps working after the
	// rotation (dual-run for rolling deployments). Zero retires it at
	// once.
	GraceSeconds int64 `json:"grace_seconds"`
}

// handleRotateAPIKey implements POST /api-keys/{id}/rotate: issue a
// fresh secret for the same logical identity. The old secret stays
// valid for grace_seconds. Requires admin:keys.
func (s *server) handleRotateAPIKey(w http.ResponseWriter, r *http.Request) {
	var req rotateAPIKeyRequest
	if r.ContentLength != 0 {
		if !s.decodeJSONBody(w, r, &req) {
			return
		}
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	k, secret, err := s.ledgerFor(r).RotateAPIKeyCtx(actx, r.PathValue("id"), time.Duration(req.GraceSeconds)*time.Second)
	if err != nil {
		writeAPIKeyError(w, err)
		return
	}
	s.metrics.APIKeyCreationsTotal.Add(1)
	writeJSON(w, http.StatusOK, map[string]any{"key": k, "secret": secret})
}

// handleRevokeAPIKey implements POST /api-keys/{id}/revoke: retire a
// key immediately. Idempotent. Requires admin:keys.
func (s *server) handleRevokeAPIKey(w http.ResponseWriter, r *http.Request) {
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	k, err := s.ledgerFor(r).RevokeAPIKeyCtx(actx, r.PathValue("id"))
	if err != nil {
		writeAPIKeyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": k})
}

// writePIIErasureError maps ledger PII erasure errors to HTTP status
// codes.
func writePIIErasureError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ledger.ErrErasureNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, ledger.ErrErasureNotPending):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case errors.Is(err, ledger.ErrErasureSelfApproval):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
}

type requestPIIErasureRequest struct {
	Account ledger.AccountID `json:"account"`
	Fields  []string         `json:"fields"`
}

// handleRequestPIIErasure implements POST /pii/erase: file a PII
// erasure request (LG-131). Nothing is erased yet — the request is
// pending until a different reviewer approves it (dual control).
// Returns 202 with the pending request. Requires admin:audit.
func (s *server) handleRequestPIIErasure(w http.ResponseWriter, r *http.Request) {
	var req requestPIIErasureRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	er, err := s.ledgerFor(r).ErasePIIWithCtx(actx, req.Account, req.Fields, ledger.ActorFromContext(actx))
	if err != nil {
		writePIIErasureError(w, err)
		return
	}
	s.metrics.PIIErasureRequestsTotal.Add(1)
	writeJSON(w, http.StatusAccepted, map[string]any{"request": er})
}

// handleApprovePIIErasure implements POST /pii/erase/{id}/approve: the
// second operator approves and the erasure executes irreversibly. The
// reviewer is the x-ledger-actor identity and must differ from the
// requester. Requires admin:audit.
func (s *server) handleApprovePIIErasure(w http.ResponseWriter, r *http.Request) {
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	er, err := s.ledgerFor(r).ApproveErasureCtx(actx, r.PathValue("id"), ledger.ActorFromContext(actx))
	if err != nil {
		writePIIErasureError(w, err)
		return
	}
	s.metrics.PIIErasuresTotal.Add(1)
	writeJSON(w, http.StatusOK, map[string]any{"request": er})
}

type rejectPIIErasureRequest struct {
	Reason string `json:"reason"`
}

// handleRejectPIIErasure implements POST /pii/erase/{id}/reject:
// terminally reject a pending request. Nothing is erased. Requires
// admin:audit.
func (s *server) handleRejectPIIErasure(w http.ResponseWriter, r *http.Request) {
	var req rejectPIIErasureRequest
	if r.ContentLength != 0 {
		if !s.decodeJSONBody(w, r, &req) {
			return
		}
	}
	actx, ok := s.actorCtx(w, r)
	if !ok {
		return
	}
	er, err := s.ledgerFor(r).RejectErasureCtx(actx, r.PathValue("id"), ledger.ActorFromContext(actx), req.Reason)
	if err != nil {
		writePIIErasureError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"request": er})
}

// handleListPIIErasures implements GET /pii/erasures?account=: the
// erasure tombstones for an account, in execution order. Requires
// admin:audit.
func (s *server) handleListPIIErasures(w http.ResponseWriter, r *http.Request) {
	account, _ := s.resolveAccountRef(r, r.URL.Query().Get("account"))
	writeJSON(w, http.StatusOK, map[string]any{"erasures": s.ledgerFor(r).ErasureRecords(account)})
}

// handleGetPIIErasure implements GET /pii/erasures/{id}: read back a
// single erasure request by ID (LG-611), so the second reviewer can
// inspect a pending request's account, fields and requester before
// deciding, and terminal (approved/rejected) requests stay readable
// for reviewer/reason verification. Purely read-only: it neither
// executes an erasure nor writes an audit event. Unknown IDs return
// 404 with the ErrErasureNotFound wording. Requires admin:audit via
// the /pii/ prefix rule.
func (s *server) handleGetPIIErasure(w http.ResponseWriter, r *http.Request) {
	er, ok := s.ledgerFor(r).GetErasureRequest(r.PathValue("id"))
	if !ok {
		writePIIErasureError(w, ledger.ErrErasureNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"request": er})
}

// tenantCtxKey carries the resolved tenant ID through the request
// context from the tenant middleware to ledgerFor.
type tenantCtxKey struct{}

// apiVersionCtxKey carries the resolved API version (see
// ledger.ParseAPIVersion) through the request context, so handlers can
// vary behavior by version when a future version needs it.
type apiVersionCtxKey struct{}

// apiVersionFromContext returns the API version resolved for the
// request by apiVersionMiddleware (ledger.APIVersionLatest when the
// request named none).
func apiVersionFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(apiVersionCtxKey{}).(string); ok && v != "" {
		return v
	}
	return ledger.APIVersionLatest
}

// apiVersionMiddleware implements LG-155 API version negotiation. It
// resolves the version from the /vN/ path prefix or the
// application/vnd.ledger.vN+json Accept header (see
// ledger.ParseAPIVersion), strips the prefix before downstream routing
// so the existing route table serves every version, and wraps JSON
// response bodies in the versioned envelope
// {"api_version": "v1", "data": ...} when the client explicitly named
// a version. Requests that name no version keep the legacy bare-JSON
// shape byte-for-byte.
//
// Every response — JSON or not, enveloped or not — carries
// X-API-Version with the resolved version. Endpoints in the central
// deprecation registry (ledger.DeprecatedEndpoints) additionally get
// Deprecation: true, a Sunset date, and a
// Link: <successor>; rel="successor-version" header.
//
// Streaming responses (SSE etc.) are detected on Flush: capture is
// abandoned and the buffered bytes are passed through untouched, so
// streams keep working exactly as before.
func (s *server) apiVersionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version, stripped, explicit, err := ledger.ParseAPIVersion(r.URL.Path, r.Header.Get("Accept"))
		if err != nil {
			writeJSON(w, http.StatusNotAcceptable, map[string]any{
				"error":              err.Error(),
				"supported_versions": ledger.SupportedAPIVersions,
				"latest":             ledger.APIVersionLatest,
			})
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = stripped
		if r2.URL.RawPath != "" {
			// Keep EscapedPath() consistent: the ASCII version prefix
			// encodes to itself, so the same byte prefix applies.
			if prefix := r.URL.Path[:len(r.URL.Path)-len(stripped)]; strings.HasPrefix(r2.URL.RawPath, prefix) {
				r2.URL.RawPath = r2.URL.RawPath[len(prefix):]
			}
		}
		ctx := context.WithValue(r2.Context(), apiVersionCtxKey{}, version)
		r2 = r2.WithContext(ctx)
		cap := &apiVersionCapture{
			header:   make(http.Header),
			status:   http.StatusOK,
			w:        w,
			version:  version,
			explicit: explicit,
			method:   r.Method,
			path:     stripped,
		}
		next.ServeHTTP(cap, r2)
		cap.finish()
	})
}

// apiVersionCapture buffers one handler response so the versioning
// middleware can envelope JSON bodies and attach version/deprecation
// headers before anything hits the wire.
type apiVersionCapture struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	flushed  bool // handler flushed: streaming passthrough from here on
	w        http.ResponseWriter
	version  string
	explicit bool
	method   string
	path     string
}

func (c *apiVersionCapture) Header() http.Header { return c.header }

func (c *apiVersionCapture) WriteHeader(status int) { c.status = status }

func (c *apiVersionCapture) Write(p []byte) (int, error) {
	if c.flushed {
		return c.w.Write(p)
	}
	return c.body.Write(p)
}

// Flush implements http.Flusher: the first Flush abandons capture and
// switches to passthrough, so streaming handlers (SSE) keep working.
// Headers accumulated so far plus the version/deprecation headers go
// out before the buffered body.
func (c *apiVersionCapture) Flush() {
	if !c.flushed {
		c.flushed = true
		c.writeHeaders()
		c.w.WriteHeader(c.status)
		_, _ = c.w.Write(c.body.Bytes())
		c.body.Reset()
	}
	if f, ok := c.w.(http.Flusher); ok {
		f.Flush()
	}
}

// writeHeaders copies the captured headers plus the versioning
// headers onto the real response writer. It must run before the
// first WriteHeader on the real writer.
func (c *apiVersionCapture) writeHeaders() {
	dst := c.w.Header()
	for k, vs := range c.header {
		dst[k] = vs
	}
	dst.Set("X-API-Version", c.version)
	if d := ledger.MatchDeprecatedEndpoint(c.method, c.path); d != nil {
		dst.Set("Deprecation", "true")
		dst.Set("Sunset", d.Sunset.UTC().Format(http.TimeFormat))
		dst.Set("Link", fmt.Sprintf("<%s>; rel=\"successor-version\"", d.SuccessorPath()))
	}
}

// finish flushes the captured response: JSON bodies on explicitly
// versioned requests are wrapped in the versioned envelope; everything
// else goes out unchanged.
func (c *apiVersionCapture) finish() {
	if c.flushed {
		return // already streaming passthrough
	}
	ct := c.header.Get("Content-Type")
	body := c.body.Bytes()
	if c.explicit && len(body) > 0 && isJSONContentType(ct) {
		if wrapped, err := json.Marshal(ledger.APIVersionEnvelope{
			APIVersion: c.version,
			Data:       json.RawMessage(body),
		}); err == nil {
			body = wrapped
		}
	}
	c.writeHeaders()
	c.w.WriteHeader(c.status)
	_, _ = c.w.Write(body)
}

func isJSONContentType(ct string) bool {
	return strings.HasPrefix(strings.ToLower(ct), "application/json")
}

// tenantFromContext returns the tenant ID the middleware resolved for
// the request, or false when the request named no tenant (default
// tenant).
func tenantFromContext(ctx context.Context) (ledger.TenantID, bool) {
	id, ok := ctx.Value(tenantCtxKey{}).(ledger.TenantID)
	return id, ok
}

// tenantMiddleware resolves multi-tenant routing before the inner mux
// sees the request. A path of the form /tenants/{id}/... selects the
// tenant and the remainder of the path is dispatched to the ordinary
// routes (so /tenants/acme/entries behaves exactly like /entries, but
// against acme's isolated ledger). Otherwise the x-tenant header selects
// the tenant. A request that names no tenant is dispatched unchanged to
// the default tenant. An invalid tenant ID is rejected with 400 before
// any ledger is touched; unknown (never-before-seen) IDs are provisioned
// lazily by the tenant store on first use.
func (s *server) tenantMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var tenantID string
		if rest, ok := strings.CutPrefix(r.URL.Path, "/tenants/"); ok {
			seg, remainder, _ := strings.Cut(rest, "/")
			if err := ledger.ValidateTenantID(seg); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			tenantID = seg
			r = r.Clone(r.Context())
			r.URL.Path = "/" + remainder
		} else if h := r.Header.Get("X-Tenant"); h != "" {
			if err := ledger.ValidateTenantID(h); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			tenantID = h
		}
		if tenantID != "" {
			ctx := context.WithValue(r.Context(), tenantCtxKey{}, ledger.TenantID(tenantID))
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// handleListTenants answers GET /tenants with every provisioned tenant
// ID, sorted. The default tenant reports as "".
func (s *server) handleListTenants(w http.ResponseWriter, r *http.Request) {
	ids := s.tenants.IDs()
	strs := make([]string, 0, len(ids))
	for _, id := range ids {
		strs = append(strs, string(id))
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenants": strs})
}

// defaultMaxBodyBytes caps a single POST /entries body. Entry payloads are
// tiny (a few hundred bytes), so 1 MiB is generous while still bounding the
// memory one request can force the server to buffer.
const defaultMaxBodyBytes = 1 << 20

// maxRequestBodyBytes reads LEDGER_MAX_BODY_BYTES (a byte count, e.g.
// "1048576"). Unset or invalid values fall back to the default with a log
// line, mirroring shutdownTimeout.
func maxRequestBodyBytes() int64 {
	raw := os.Getenv("LEDGER_MAX_BODY_BYTES")
	if raw == "" {
		return defaultMaxBodyBytes
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_MAX_BODY_BYTES %q, using %d", raw, defaultMaxBodyBytes)
		return defaultMaxBodyBytes
	}
	return n
}

// ErrInvalidMaxBodyBytes is returned by SetMaxBodyBytes for a
// non-positive limit. A runtime revision never silently normalizes:
// 0 would make every POST fail with 413, so it is rejected with the
// live limit untouched (unlike the startup path above, which falls back
// to the default for an invalid LEDGER_MAX_BODY_BYTES).
var ErrInvalidMaxBodyBytes = errors.New("ledger-api-go: max body bytes must be positive")

// MaxBodyBytes reports the live request-body cap. Every handler reads
// the cap through this getter (under maxBodyBytesMu) so a revision
// takes effect for the next request.
func (s *server) MaxBodyBytes() int64 {
	s.maxBodyBytesMu.RLock()
	defer s.maxBodyBytesMu.RUnlock()
	return s.maxBodyBytes
}

// SetMaxBodyBytes revises the live request-body cap in place and
// returns the previous cap. The revision is future-only: a request
// already in flight built its MaxBytesReader under the old cap and is
// unaffected; the new cap applies from the next request. A revision
// identical to the live cap is a no-op returning the live value. A
// non-positive cap returns ErrInvalidMaxBodyBytes with the live cap
// untouched. The revision is recorded with log.Printf (previous /
// current / actor) — it is not an audit-chain event: the audit chain
// only records ledger-domain events and package main has no exported
// seam to append arbitrary events to it, so the process log is the
// honest channel (the same channel the startup configuration logs
// use). Restarting restores the LEDGER_MAX_BODY_BYTES value.
func (s *server) SetMaxBodyBytes(n int64) (int64, error) {
	return s.SetMaxBodyBytesCtx(context.Background(), n)
}

// SetMaxBodyBytesCtx is SetMaxBodyBytes with per-call audit actor
// attribution (LG-73): the actor is taken from ctx via
// ledger.ActorFromContext and defaults to ledger.DefaultAuditActor
// ("system") when none is set.
func (s *server) SetMaxBodyBytesCtx(ctx context.Context, n int64) (int64, error) {
	if n <= 0 {
		return s.MaxBodyBytes(), ErrInvalidMaxBodyBytes
	}
	actor := ledger.ActorFromContext(ctx)
	if actor == "" {
		actor = ledger.DefaultAuditActor
	}
	s.maxBodyBytesMu.Lock()
	previous := s.maxBodyBytes
	if n == previous {
		s.maxBodyBytesMu.Unlock()
		return previous, nil
	}
	s.maxBodyBytes = n
	s.maxBodyBytesMu.Unlock()
	log.Printf("ledger-api-go: max body bytes revised: previous=%d current=%d actor=%s", previous, n, actor)
	return previous, nil
}

// ErrInvalidOutboxStreamHeartbeatInterval is returned by
// SetOutboxStreamHeartbeatInterval for a non-positive interval. A
// runtime revision never silently normalizes: 0 would make
// time.NewTicker panic, so it is rejected with the live interval
// untouched (unlike the startup path, which keeps the 15s default
// because the interval is a package var, not an env knob).
var ErrInvalidOutboxStreamHeartbeatInterval = errors.New("ledger-api-go: outbox stream heartbeat interval must be positive")

// OutboxStreamHeartbeatInterval reports the live SSE heartbeat interval
// on GET /events/stream. handleOutboxStream reads the interval through
// this getter (under outboxStreamHeartbeatIntervalMu) when it builds a
// new stream's ticker, so a revision takes effect for the next stream
// opened; a stream already open keeps the ticker it started with.
func (s *server) OutboxStreamHeartbeatInterval() time.Duration {
	s.outboxStreamHeartbeatIntervalMu.RLock()
	defer s.outboxStreamHeartbeatIntervalMu.RUnlock()
	return s.outboxStreamHeartbeatInterval
}

// SetOutboxStreamHeartbeatInterval revises the live SSE heartbeat
// interval in place and returns the previous interval. The revision is
// future-only: a stream already open built its ticker under the old
// interval and is unaffected; the new interval applies from the next
// stream opened. A revision identical to the live interval is a no-op
// returning the live value. A non-positive interval returns
// ErrInvalidOutboxStreamHeartbeatInterval with the live interval
// untouched. The revision is recorded with log.Printf (previous /
// current / actor) — it is not an audit-chain event: the audit chain
// only records ledger-domain events and package main has no exported
// seam to append arbitrary events to it, so the process log is the
// honest channel (the same channel the startup configuration logs
// use, along LG-334). Restarting restores the 15s default.
func (s *server) SetOutboxStreamHeartbeatInterval(d time.Duration) (time.Duration, error) {
	return s.SetOutboxStreamHeartbeatIntervalCtx(context.Background(), d)
}

// SetOutboxStreamHeartbeatIntervalCtx is SetOutboxStreamHeartbeatInterval
// with per-call audit actor attribution (LG-73): the actor is taken
// from ctx via ledger.ActorFromContext and defaults to
// ledger.DefaultAuditActor ("system") when none is set.
func (s *server) SetOutboxStreamHeartbeatIntervalCtx(ctx context.Context, d time.Duration) (time.Duration, error) {
	if d <= 0 {
		return s.OutboxStreamHeartbeatInterval(), ErrInvalidOutboxStreamHeartbeatInterval
	}
	actor := ledger.ActorFromContext(ctx)
	if actor == "" {
		actor = ledger.DefaultAuditActor
	}
	s.outboxStreamHeartbeatIntervalMu.Lock()
	previous := s.outboxStreamHeartbeatInterval
	if d == previous {
		s.outboxStreamHeartbeatIntervalMu.Unlock()
		return previous, nil
	}
	s.outboxStreamHeartbeatInterval = d
	s.outboxStreamHeartbeatIntervalMu.Unlock()
	log.Printf("ledger-api-go: outbox stream heartbeat interval revised: previous=%v current=%v actor=%s", previous, d, actor)
	return previous, nil
}

// parseEntryListQuery parses the ?since=&until=&limit= query shared by the
// journal-export endpoints. since/until are RFC3339 timestamps filtering
// CreatedAt in [since, until): omitted since means the beginning of time,
// omitted until means no upper bound. limit defaults to 100. Malformed
// values return an error the handlers render as 400.
func parseEntryListQuery(q url.Values) (since, until time.Time, limit int, err error) {
	since = time.Time{}
	if v := firstQuery(q, "since"); v != "" {
		t, perr := time.Parse(time.RFC3339, v)
		if perr != nil {
			return time.Time{}, time.Time{}, 0, errors.New("invalid since timestamp (want RFC3339)")
		}
		since = t
	}
	until = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	if v := firstQuery(q, "until"); v != "" {
		t, perr := time.Parse(time.RFC3339, v)
		if perr != nil {
			return time.Time{}, time.Time{}, 0, errors.New("invalid until timestamp (want RFC3339)")
		}
		until = t
	}
	limit = 100
	if v := firstQuery(q, "limit"); v != "" {
		n, perr := strconv.Atoi(v)
		if perr != nil {
			return time.Time{}, time.Time{}, 0, errors.New("invalid limit (want integer)")
		}
		limit = n
	}
	return since, until, limit, nil
}

func firstQuery(q url.Values, key string) string {
	if vs, ok := q[key]; ok && len(vs) > 0 {
		return vs[0]
	}
	return ""
}

// handleListAccountEntries implements GET /accounts/{id}/entries:
// per-account, time-windowed, cursor-paginated journal export.
//
//	GET /accounts/{id}/entries?since=<rfc3339>&until=<rfc3339>&limit=100&cursor=<opaque>
//
// The pagination contract mirrors GET /entries (same sorting, same cursor
// semantics, same 400s). Unknown accounts return an empty page, not 404 —
// the journal is append-only, so absence means "nothing yet".
func (s *server) handleListAccountEntries(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id required"})
		return
	}
	account, _ := s.resolveAccountRef(r, id)
	since, until, limit, err := parseEntryListQuery(r.URL.Query())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	page, next, err := s.ledgerFor(r).ListAccountEntries(account, since, until, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Erased memos redact to the tombstone (LG-131).
	l := s.ledgerFor(r)
	for i := range page {
		page[i] = l.RedactEntryMemo(page[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":     page,
		"next_cursor": next,
	})
}

// handleListEntries implements GET /entries: time-windowed, cursor-paginated
// export of the journal.
//
//	GET /entries?since=<rfc3339>&until=<rfc3339>&limit=100&cursor=<opaque>
//
// since/until are RFC3339 timestamps filtering CreatedAt in [since, until).
// Omitted since means the beginning of time; omitted until means no upper
// bound. limit defaults to 100 and is capped at 1000. The response is
// {"entries":[...], "next_cursor":"..."}; an empty next_cursor marks the last
// page. Malformed timestamps, cursors, or limits return 400. An optional
// ?memo= keyword filters to entries whose memo note contains it as a
// case-sensitive substring; an optional ?ref= filters to the single entry
// whose external_ref equals it exactly; optional ?meta.<key>=<value>
// parameters filter to entries carrying every given metadata pair (see
// JournalEntry.Metadata). All filters compose with the time window and
// cursor pagination (see ListEntriesMetadataFiltered).
func (s *server) handleListEntries(w http.ResponseWriter, r *http.Request) {
	since, until, limit, err := parseEntryListQuery(r.URL.Query())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	q := r.URL.Query()
	var meta map[string]string
	for name, values := range q {
		key, ok := strings.CutPrefix(name, "meta.")
		if !ok || key == "" || len(values) == 0 {
			continue
		}
		if meta == nil {
			meta = make(map[string]string)
		}
		meta[key] = values[0]
	}

	page, next, err := s.ledgerFor(r).ListEntriesMetadataFiltered(since, until, q.Get("cursor"), limit, q.Get("memo"), q.Get("ref"), meta)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Erased memos redact to the tombstone (LG-131): the sealed rows
	// are untouched, so the chain still verifies.
	l := s.ledgerFor(r)
	for i := range page {
		page[i] = l.RedactEntryMemo(page[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":     page,
		"next_cursor": next,
	})
}

func main() {
	addr := os.Getenv("PORT")
	if addr == "" {
		addr = "8080"
	}
	if !strings.HasPrefix(addr, ":") {
		addr = ":" + addr
	}

	// LEDGER_IDEMPOTENCY_TTL bounds the idempotency-key index in memory
	// (e.g. "72h"). Unset or unparsable means keys never expire.
	var opts []ledger.Option
	if raw := os.Getenv("LEDGER_IDEMPOTENCY_TTL"); raw != "" {
		if ttl, err := time.ParseDuration(raw); err != nil {
			log.Printf("ledger-api-go: ignoring invalid LEDGER_IDEMPOTENCY_TTL %q: %v", raw, err)
		} else if ttl > 0 {
			opts = append(opts, ledger.WithIdempotencyTTL(ttl))
			log.Printf("ledger-api-go: idempotency key TTL = %v", ttl)
		}
	}

	// LEDGER_NO_OVERDRAFT_ACCOUNTS is a comma-separated list of account IDs
	// guarded against overdrafts from the start (e.g. "cust-123,cust-456").
	// Postings that would take one of these accounts below zero are
	// rejected with 422. Whitespace around IDs is trimmed; empty entries
	// are ignored.
	if raw := os.Getenv("LEDGER_NO_OVERDRAFT_ACCOUNTS"); raw != "" {
		var protected []ledger.AccountID
		for _, id := range strings.Split(raw, ",") {
			if id = strings.TrimSpace(id); id != "" {
				protected = append(protected, ledger.AccountID(id))
			}
		}
		if len(protected) > 0 {
			opts = append(opts, ledger.WithOverdraftProtection(protected...))
			log.Printf("ledger-api-go: overdraft protection enabled for %d account(s)", len(protected))
		}
	}

	// LEDGER_TRANSFER_FEE configures the default transfer fee policy.
	// Flat form (legacy): "<rateBps>:<revenueAccount>" (e.g.
	// "250:fee-revenue" for a flat 2.5%). Tiered form:
	// "<min>:<bps>,<min>:<bps>,...@<revenueAccount>" (e.g.
	// "0:0,10000:250,1000000:100@fee-revenue" for fee-free dust, 2.5%
	// from $100, 1% from $10k). Unless a transfer carries an explicit
	// fee or sets skip_fee, POST /transfers books floor(amount *
	// tierRateBps / 10000) cents to the revenue account on top of the
	// transfer amount; the receipt discloses the applied tier
	// (fee_tier_index) and rate (fee_rate_bps). Unset means no default
	// fee. An invalid value fails the startup fast (log.Fatal): a
	// misconfigured fee schedule must never silently misprice transfers.
	if raw := os.Getenv("LEDGER_TRANSFER_FEE"); raw != "" {
		tiers, account, err := ledger.ParseFeeSchedule(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		opts = append(opts, ledger.WithTransferFeeSchedule(tiers, account))
		log.Printf("ledger-api-go: transfer fee schedule = %v to %q", tiers, account)
	}

	// LEDGER_MAX_TRANSFER_CHUNK sets the opt-in per-transfer chunk cap in
	// cents for split transfers (see ledger.WithMaxTransferChunkCents):
	// a transfer above the cap is split into atomic chunks of at most
	// this size (PostTransferSplit). Unset means no chunking. An invalid
	// value fails the startup fast (log.Fatal): a misconfigured cap must
	// never silently disable splitting.
	if raw := os.Getenv("LEDGER_MAX_TRANSFER_CHUNK"); raw != "" {
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || n < 0 {
			log.Fatalf("ledger-api-go: invalid LEDGER_MAX_TRANSFER_CHUNK %q: want a non-negative integer (cents)", raw)
		}
		opts = append(opts, ledger.WithMaxTransferChunkCents(n))
		log.Printf("ledger-api-go: max transfer chunk = %d cents", n)
	}

	// LEDGER_VELOCITY_LIMITS configures per-account per-currency rolling
	// velocity limits (see ledger.ParseVelocityLimits for the syntax,
	// e.g. "cust-123:USD:10m:50:100000,cust-456:EUR:24h:500:5000000").
	// Postings that would take the account's count or moved amount in
	// the sliding window above the limit are rejected with 422.
	// Orthogonal to the daily outflow limits (UTC-day buckets) and the
	// API-key rate limiter. Unset means no limits. An invalid value
	// fails the startup fast (log.Fatal): a misconfigured risk control
	// must never silently run unenforced.
	if raw := os.Getenv("LEDGER_VELOCITY_LIMITS"); raw != "" {
		limits, err := ledger.ParseVelocityLimits(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		for _, vl := range limits {
			opts = append(opts, ledger.WithVelocityLimit(vl.Account, vl.Currency, vl.Window, vl.MaxCount, vl.MaxAmountCents))
		}
		log.Printf("ledger-api-go: velocity limits = %d configured", len(limits))
	}

	// LEDGER_DAILY_OUTFLOW_LIMITS configures per-account per-currency daily
	// outflow limits (see ledger.ParseDailyLimits for the syntax, e.g.
	// "cust-123:USD:100000,cust-456:EUR:50000"). Postings that would take
	// an account's cumulative outflow for the UTC day above its limit are
	// rejected with 422. Unset means no limits. An invalid value fails the
	// startup fast (log.Fatal): a misconfigured risk control must never
	// silently run unenforced.
	if raw := os.Getenv("LEDGER_DAILY_OUTFLOW_LIMITS"); raw != "" {
		limits, err := ledger.ParseDailyLimits(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		for _, dl := range limits {
			opts = append(opts, ledger.WithDailyLimit(dl.Account, dl.Currency, dl.LimitCents))
		}
		log.Printf("ledger-api-go: daily outflow limits = %d configured", len(limits))
	}

	// LEDGER_MONTHLY_SPEND_BUDGETS configures per-account per-currency
	// monthly spend budgets (see ledger.ParseAccountBudgets for the
	// syntax, e.g. "cust-123:USD:500000,cust-456:EUR:200000"). Postings
	// that would take an account's cumulative spend for the UTC calendar
	// month above its budget are rejected with 422. Unset means no
	// budgets. An invalid value fails the startup fast (log.Fatal): a
	// misconfigured risk control must never silently run unenforced.
	if raw := os.Getenv("LEDGER_MONTHLY_SPEND_BUDGETS"); raw != "" {
		budgets, err := ledger.ParseAccountBudgets(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		for _, b := range budgets {
			opts = append(opts, ledger.WithAccountBudget(b.Account, b.Currency, b.BudgetCents))
		}
		log.Printf("ledger-api-go: monthly spend budgets = %d configured", len(budgets))
	}

	// LEDGER_LOW_BALANCE_THRESHOLDS configures per-account per-currency
	// low-balance alert levels (see ledger.ParseLowBalanceThresholds for
	// the syntax, e.g. "cust-123:USD:50000,cust-456:EUR:-10000"). The
	// first posting that takes an account's balance below its level emits
	// one balance_threshold_breached audit event (direction "low"); the
	// alert is advisory and never rejects a posting. Unset means no alert
	// levels. An invalid value fails the startup fast (log.Fatal): a
	// misconfigured alert level must never silently run unenforced.
	// (Legacy form of LEDGER_BALANCE_WATCHES below: low side only.)
	if raw := os.Getenv("LEDGER_LOW_BALANCE_THRESHOLDS"); raw != "" {
		thresholds, err := ledger.ParseLowBalanceThresholds(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		for _, lt := range thresholds {
			opts = append(opts, ledger.WithLowBalanceThreshold(lt.Account, lt.Currency, lt.ThresholdCents))
		}
		log.Printf("ledger-api-go: low-balance thresholds = %d configured", len(thresholds))
	}

	// LEDGER_BALANCE_WATCHES configures per-account per-currency balance
	// threshold watches with a low and/or a high level (see
	// ledger.ParseBalanceWatches for the syntax, e.g.
	// "cust-123:USD:50000:,ops:EUR::-10000,treasury:USD:100000:5000000":
	// an empty side leaves it unwatched). The first committed posting
	// that takes a balance outside its band emits one
	// balance_threshold_breached audit event with the direction; the
	// alert is advisory and never rejects a posting. Unset means no
	// watches. An invalid value fails the startup fast (log.Fatal), like
	// every other risk control. When both variables configure the same
	// (account, currency), this one wins (it is applied last).
	if raw := os.Getenv("LEDGER_BALANCE_WATCHES"); raw != "" {
		watches, err := ledger.ParseBalanceWatches(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		for _, w := range watches {
			opts = append(opts, ledger.WithBalanceWatch(w.Account, w.Currency, ledger.BalanceWatchConfig{
				LowCents:  w.LowCents,
				HighCents: w.HighCents,
			}))
		}
		log.Printf("ledger-api-go: balance watches = %d configured", len(watches))
	}

	// LEDGER_REVIEW_THRESHOLD configures the ledger-wide large-transfer
	// dual-control threshold in cents (e.g. "100000" for $1,000.00): a
	// transfer whose principal amount is at or above the threshold does
	// not settle — it enters pending_review, freezing the payer's funds
	// until an operator approves (POST /transfers/{id}/approve) or
	// rejects (POST /transfers/{id}/reject) it (see ledger.WithReviewThreshold).
	// Unset or "0" means disabled: no transfer is ever reviewed. An
	// invalid value fails the startup fast (log.Fatal): a misconfigured
	// risk control must never silently run unenforced.
	if raw := os.Getenv("LEDGER_REVIEW_THRESHOLD"); raw != "" {
		threshold, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || threshold < 0 {
			log.Fatalf("ledger-api-go: invalid LEDGER_REVIEW_THRESHOLD %q: want a non-negative integer (cents)", raw)
		}
		if threshold > 0 {
			opts = append(opts, ledger.WithReviewThreshold(threshold))
			log.Printf("ledger-api-go: transfer review threshold = %d cents", threshold)
		}
	}

	// LEDGER_REVIEW_THRESHOLDS configures per-account review thresholds
	// (see ledger.ParseReviewThresholds for the syntax, e.g.
	// "treasury:1000000,ops:500000"): a per-account threshold wins over
	// LEDGER_REVIEW_THRESHOLD for that account's outbound transfers.
	// Unset means no per-account thresholds. An invalid value fails the
	// startup fast (log.Fatal), like every other risk control.
	if raw := os.Getenv("LEDGER_REVIEW_THRESHOLDS"); raw != "" {
		thresholds, err := ledger.ParseReviewThresholds(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		opts = append(opts, ledger.WithReviewThresholds(thresholds))
		log.Printf("ledger-api-go: per-account review thresholds = %d configured", len(thresholds))
	}

	// LEDGER_LARGE_TX_THRESHOLDS configures per-currency large-transaction
	// (CTR) reporting thresholds (see ledger.ParseLargeTxThresholds for the
	// syntax, e.g. "USD:1000000,EUR:900000"): an account's UTC-day inflow
	// or outflow in that currency at/above the threshold generates a
	// report into the structured audit chain on POST
	// /compliance/large-tx-reports. Unset means no reporting. An invalid
	// value fails the startup fast (log.Fatal), like every other risk
	// control.
	if raw := os.Getenv("LEDGER_LARGE_TX_THRESHOLDS"); raw != "" {
		thresholds, err := ledger.ParseLargeTxThresholds(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		m := make(map[string]int64, len(thresholds))
		for _, t := range thresholds {
			m[t.Currency] = t.ThresholdCents
		}
		opts = append(opts, ledger.WithLargeTxThresholds(m))
		log.Printf("ledger-api-go: large-transaction thresholds = %d configured", len(thresholds))
	}

	// LEDGER_LARGE_TX_REPORT_CURRENCY sets the currency converted
	// large-transaction report amounts are disclosed in (default USD).
	// An invalid value fails the startup fast (log.Fatal): a
	// misconfigured compliance report must never silently run in the
	// wrong currency.
	if raw := os.Getenv("LEDGER_LARGE_TX_REPORT_CURRENCY"); raw != "" {
		opts = append(opts, ledger.WithLargeTxReportCurrency(raw))
		log.Printf("ledger-api-go: large-transaction report currency = %s", raw)
	}

	// LEDGER_SAR_REPORTING_ENTITY sets the reporting entity stamped on
	// SAR drafts (the goAML filing institution, see ledger/sar.go).
	// Unset omits the field.
	if raw := os.Getenv("LEDGER_SAR_REPORTING_ENTITY"); raw != "" {
		opts = append(opts, ledger.WithSARReportingEntity(raw))
		log.Printf("ledger-api-go: SAR reporting entity = %s", raw)
	}

	// LEDGER_BUSINESS_DAY_WEEKEND and LEDGER_BUSINESS_DAY_HOLIDAYS
	// configure the business-day calendar (see
	// ledger.ParseBusinessDayWeekend / ParseBusinessDayHolidays, e.g.
	// WEEKEND="Fri,Sat" HOLIDAYS="2026-01-01,2026-10-01"): the weekly
	// rest days plus extra non-business dates. Unset means the default
	// Saturday/Sunday calendar with no custom holidays. Invalid values
	// fail the startup fast (log.Fatal), like every other calendar
	// input — interest accrual and schedule settlement must never run
	// on a silently wrong calendar.
	if rawW := os.Getenv("LEDGER_BUSINESS_DAY_WEEKEND"); rawW != "" || os.Getenv("LEDGER_BUSINESS_DAY_HOLIDAYS") != "" {
		weekend, err := ledger.ParseBusinessDayWeekend(rawW)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		holidays, err := ledger.ParseBusinessDayHolidays(os.Getenv("LEDGER_BUSINESS_DAY_HOLIDAYS"))
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		opts = append(opts, ledger.WithBusinessDayCalendar(weekend, holidays))
		log.Printf("ledger-api-go: business-day calendar configured (weekend=%q holidays=%d)", rawW, len(holidays))
	}

	// LEDGER_ACCRUAL_BUSINESS_DAYS_ONLY makes interest and fee accruals
	// business-day-only ("1"/"true"): a non-business-day asof is
	// rejected instead of booked. Unset (or anything else) means
	// calendar-day accruals, the historical behavior.
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("LEDGER_ACCRUAL_BUSINESS_DAYS_ONLY"))); raw == "1" || raw == "true" {
		opts = append(opts, ledger.WithAccrualBusinessDaysOnly(true))
		log.Printf("ledger-api-go: accruals restricted to business days")
	}

	// LEDGER_REVIEW_EXPIRY bounds how long a pending review may wait for
	// an operator decision (a Go duration string, e.g. "24h"): lapsed
	// reviews are auto-rejected by ExpireReviews (see
	// ledger.WithReviewExpiry). Unset means reviews never lapse on their
	// own; invalid values are ignored with a log line (the sweeper stays
	// disabled), like the sweep intervals below.
	if raw := os.Getenv("LEDGER_REVIEW_EXPIRY"); raw != "" {
		if d, err := time.ParseDuration(raw); err != nil {
			log.Printf("ledger-api-go: ignoring invalid LEDGER_REVIEW_EXPIRY %q: %v", raw, err)
		} else if d > 0 {
			opts = append(opts, ledger.WithReviewExpiry(d))
			log.Printf("ledger-api-go: transfer review expiry = %v", d)
		}
	}

	// LEDGER_FX_ACCOUNT configures the ledger-wide FX clearing account,
	// the counterparty of cross-currency transfer legs (see
	// ledger.WithFXAccount). Unset means cross-currency transfers must
	// carry fx_account on each request.
	if raw := os.Getenv("LEDGER_FX_ACCOUNT"); raw != "" {
		opts = append(opts, ledger.WithFXAccount(ledger.AccountID(raw)))
		log.Printf("ledger-api-go: FX clearing account = %q", raw)
	}

	// LEDGER_FX_INCOME_ACCOUNT configures the ledger-wide FX
	// spread-income account, the credit counterparty of cross-currency
	// spread legs (see ledger.WithFXIncomeAccount, LG-93). Unset means
	// spread-earning transfers must carry fx_income_account on each
	// request (a positive spread with no usable income account is
	// rejected fail-closed).
	if raw := os.Getenv("LEDGER_FX_INCOME_ACCOUNT"); raw != "" {
		opts = append(opts, ledger.WithFXIncomeAccount(ledger.AccountID(raw)))
		log.Printf("ledger-api-go: FX spread income account = %q", raw)
	}

	// LEDGER_FX_RATES configures the FX rate table (see ledger.ParseFXRates
	// for the syntax, e.g. "USD:EUR=108/100,USD:CNY=720/100"). Rates take
	// effect at ledger version 0 (startup). Unset means no rates: any
	// cross-currency transfer is rejected with 422. An invalid value fails
	// the startup fast (log.Fatal): a misconfigured rate table must never
	// silently convert at a wrong rate.
	if raw := os.Getenv("LEDGER_FX_RATES"); raw != "" {
		rates, err := ledger.ParseFXRates(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		for _, r := range rates {
			opts = append(opts, ledger.WithFXRateOption(r.FromCurrency, r.ToCurrency, r.Num, r.Den))
		}
		log.Printf("ledger-api-go: FX rates = %d configured", len(rates))
	}

	// LEDGER_REVAL_ACCOUNT configures the P&L account that receives the
	// gain/loss legs of FX revaluations (see ledger.WithRevaluationAccount
	// and POST /revaluations). Unset means revaluation is disabled:
	// POST /revaluations is rejected with 400 until the operator
	// configures the account.
	if raw := os.Getenv("LEDGER_REVAL_ACCOUNT"); raw != "" {
		opts = append(opts, ledger.WithRevaluationAccount(ledger.AccountID(raw)))
		log.Printf("ledger-api-go: revaluation P&L account = %q", raw)
	}

	// LEDGER_TD_INTEREST_EXPENSE configures the ledger-wide
	// interest-expense account that term-deposit interest accruals
	// credit (see ledger.SetTermDepositInterestExpense and POST
	// /term-deposits/{id}/accrue). Unset means unconfigured: accruals
	// are fail-closed until the operator configures it.
	if raw := os.Getenv("LEDGER_TD_INTEREST_EXPENSE"); raw != "" {
		opts = append(opts, ledger.WithTermDepositInterestExpense(ledger.AccountID(raw)))
		log.Printf("ledger-api-go: term-deposit interest expense account = %q", raw)
	}

	// LEDGER_PAYOUT_CLEARING_ACCOUNT configures the ledger-wide
	// clearing account that payout submit legs debit (see
	// ledger.SetPayoutClearingAccount and POST /payouts/{id}/submit).
	// Unset means unconfigured: submits are fail-closed until the
	// operator configures it.
	if raw := os.Getenv("LEDGER_PAYOUT_CLEARING_ACCOUNT"); raw != "" {
		opts = append(opts, ledger.WithPayoutClearingAccount(ledger.AccountID(raw)))
		log.Printf("ledger-api-go: payout clearing account = %q", raw)
	}

	// LEDGER_CREDIT_INTEREST_INCOME configures the ledger-wide
	// interest-income account that credit-line interest accruals debit
	// (see ledger.SetCreditInterestIncome and POST
	// /credit-lines/accrue-interest). Unset means unconfigured:
	// accruals are fail-closed until the operator configures it.
	if raw := os.Getenv("LEDGER_CREDIT_INTEREST_INCOME"); raw != "" {
		opts = append(opts, ledger.WithCreditInterestIncome(ledger.AccountID(raw)))
		log.Printf("ledger-api-go: credit-line interest income account = %q", raw)
	}

	// LEDGER_ECL_EXPENSE configures the ledger-wide credit-loss expense
	// account that ECL provisions debit (see ledger.SetECLLossExpense
	// and POST /ecl/provisions). Unset means unconfigured: provisions
	// are fail-closed until the operator configures it.
	if raw := os.Getenv("LEDGER_ECL_EXPENSE"); raw != "" {
		opts = append(opts, ledger.WithECLLossExpense(ledger.AccountID(raw)))
		log.Printf("ledger-api-go: ECL loss expense account = %q", raw)
	}

	// LEDGER_ECL_ALLOWANCE configures the ledger-wide loss-allowance
	// account that ECL provisions credit (see ledger.SetECLAllowance
	// and POST /ecl/provisions). Unset means unconfigured: provisions
	// are fail-closed until the operator configures it.
	if raw := os.Getenv("LEDGER_ECL_ALLOWANCE"); raw != "" {
		opts = append(opts, ledger.WithECLAllowance(ledger.AccountID(raw)))
		log.Printf("ledger-api-go: ECL allowance account = %q", raw)
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("ledger-api-go: listen %s: %v", addr, err)
	}

	// LEDGER_AUDIT_DIR enables the structured compliance audit log (see
	// ledger/audit.go): every mutating operation and every reconcile run
	// is appended as JSONL to the directory, with daily rotation and a
	// per-file size cap. Unset means disabled. LEDGER_AUDIT_MAX_BYTES
	// caps a single audit file (default 100 MiB). The log is closed
	// (flushed) on shutdown after the background workers stop.
	//
	// LEDGER_AUDIT_SIGNING_KEYS enables per-line HMAC-SHA256 signatures
	// (see ledger/audit_sign.go): "id1:hexkey,id2:hexkey@<retiredAt
	// RFC3339>". The first non-retired key signs new lines; retired keys
	// still verify inside LEDGER_AUDIT_SIGNING_GRACE (a Go duration
	// string, default 24h). Unset means the log runs unsigned and records
	// an audit_signing_disabled alert in the trail itself. An invalid
	// value fails startup fast: a misconfigured signing key must never
	// silently run.
	//
	// LEDGER_AUDIT_RETENTION_DAYS sets the audit-log retention window in
	// whole days (see ledger/audit_retention.go): whole audit files older
	// than the window are deleted by a sweep at startup, and each
	// deletion is recorded as an audit_retention_deleted event in the
	// trail itself. Unset or 0 means unlimited retention. A negative or
	// non-integer value fails startup fast.
	var auditRetentionDeleted []string
	if dir := os.Getenv("LEDGER_AUDIT_DIR"); dir != "" {
		auditOpts := []ledger.AuditLogOption{ledger.WithAuditLogMaxBytes(auditMaxBytes())}
		if raw := os.Getenv("LEDGER_AUDIT_RETENTION_DAYS"); raw != "" {
			days, err := ledger.ParseAuditRetentionDays(raw)
			if err != nil {
				log.Fatalf("ledger-api-go: LEDGER_AUDIT_RETENTION_DAYS: %v", err)
			}
			auditOpts = append(auditOpts, ledger.WithAuditLogRetentionDays(days))
		}
		if raw := os.Getenv("LEDGER_AUDIT_SIGNING_KEYS"); raw != "" {
			keys, err := ledger.ParseAuditSigningKeys(raw)
			if err != nil {
				log.Fatalf("ledger-api-go: %v", err)
			}
			auditOpts = append(auditOpts, ledger.WithAuditLogSigning(keys, auditSigningGrace()))
			log.Printf("ledger-api-go: audit log HMAC signing enabled (%d key(s))", len(keys))
		} else {
			log.Printf("ledger-api-go: audit log HMAC signing disabled: lines are unsigned; an audit_signing_disabled alert is recorded in the trail")
		}
		al, err := ledger.NewAuditLog(dir, auditOpts...)
		if err != nil {
			log.Fatalf("ledger-api-go: audit log: %v", err)
		}
		defer al.Close()
		// Run the retention sweep once at startup: whole audit files
		// older than the retention window are deleted, and the sweep
		// itself is recorded in the trail. A sweep failure (the
		// deletion event could not be recorded) fails startup fast —
		// an unaudited deletion must not happen.
		if auditRetentionDeleted, err = al.ApplyAuditRetention(time.Now()); err != nil {
			log.Fatalf("ledger-api-go: audit retention: %v", err)
		}
		opts = append(opts, ledger.WithAuditLog(al))
		log.Printf("ledger-api-go: audit log enabled (dir %s)", dir)
	}

	// LEDGER_OUTBOX_DIR enables the domain-event outbox (see
	// ledger/outbox.go): every committed state change is appended as
	// JSONL to the directory, one file per UTC day, fsync'd per event.
	// Unset means disabled. The outbox is closed (file handle released)
	// on shutdown after the background workers stop.
	if dir := os.Getenv("LEDGER_OUTBOX_DIR"); dir != "" {
		ob, err := ledger.NewOutbox(dir)
		if err != nil {
			log.Fatalf("ledger-api-go: outbox: %v", err)
		}
		defer ob.Close()
		opts = append(opts, ledger.WithOutbox(ob))
		log.Printf("ledger-api-go: domain event outbox enabled (dir %s)", dir)
	}

	// LEDGER_WEBHOOKS enables the outbound signed-webhook dispatcher
	// (LG-102, see ledger.ParseWebhookEndpoints for the JSON syntax: a
	// JSON array of endpoint objects with name, url, events, and
	// signing key material). Each registered endpoint receives the
	// outbox domain events its filter selects as HMAC-SHA256-signed
	// JSON POSTs. Unset means disabled. An invalid value fails the
	// startup fast (log.Fatal): a misconfigured webhook must never
	// silently run unsigned or unfiltered.
	//
	// Webhooks subscribe to the outbox stream, so LEDGER_OUTBOX_DIR is
	// required alongside: without an outbox there are no events to
	// forward, and starting eventless would silently drop the
	// operator's intent. Like WithOutbox, the dispatcher attaches to
	// every tenant ledger through the tenant store's shared options.
	var webhooks *ledger.WebhookDispatcher
	if raw := os.Getenv("LEDGER_WEBHOOKS"); raw != "" {
		if os.Getenv("LEDGER_OUTBOX_DIR") == "" {
			log.Fatalf("ledger-api-go: LEDGER_WEBHOOKS is set but LEDGER_OUTBOX_DIR is not: webhooks subscribe to outbox domain events, nothing to forward without an outbox")
		}
		cfgs, err := ledger.ParseWebhookEndpoints(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: LEDGER_WEBHOOKS: %v", err)
		}
		webhooks, err = ledger.NewWebhookDispatcher(cfgs...)
		if err != nil {
			log.Fatalf("ledger-api-go: webhooks: %v", err)
		}
		opts = append(opts, ledger.WithWebhooks(webhooks))
		log.Printf("ledger-api-go: outbound webhooks enabled (%d endpoints)", len(cfgs))
	}

	// LEDGER_ANCHOR_KEY configures the Ed25519 key used to sign audit-chain
	// head checkpoints (see ledger.ParseAnchorKey: hex of a 32-byte seed
	// or a 64-byte private key). Anchoring itself is operator-driven via
	// POST /entries/anchor; checkpoints land in LEDGER_AUDIT_DIR as
	// checkpoints.jsonl. Unset means unconfigured. An invalid value fails
	// the startup fast (log.Fatal): a misconfigured signing key must never
	// silently run unanchored.
	if raw := os.Getenv("LEDGER_ANCHOR_KEY"); raw != "" {
		key, err := ledger.ParseAnchorKey(raw)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		opts = append(opts, ledger.WithAnchorKey(key))
		log.Printf("ledger-api-go: anchor key configured")
	}

	// LEDGER_TSA_URL configures the RFC 3161 timestamp authority
	// endpoint for external audit-chain anchoring (LG-84): the
	// background worker countersigns the chain head on
	// LEDGER_TSA_INTERVAL. Unset means TSA anchoring is disabled.
	// LEDGER_TSA_CERT_FILE optionally pins the TSA trust anchor (PEM
	// certificate): verification then reports trust-pinned results;
	// without it, token signatures verify against the token's own
	// embedded certificate and are honestly reported untrusted. An
	// unreadable/invalid cert file fails the startup fast.
	if raw := os.Getenv("LEDGER_TSA_URL"); raw != "" {
		opts = append(opts, ledger.WithTSAURL(raw))
		log.Printf("ledger-api-go: TSA anchoring enabled (url %s)", raw)
	}
	if path := os.Getenv("LEDGER_TSA_CERT_FILE"); path != "" {
		pemBytes, err := os.ReadFile(path)
		if err != nil {
			log.Fatalf("ledger-api-go: read LEDGER_TSA_CERT_FILE: %v", err)
		}
		cert, err := ledger.ParseTSATrustCert(pemBytes)
		if err != nil {
			log.Fatalf("ledger-api-go: %v", err)
		}
		opts = append(opts, ledger.WithTSATrustCert(cert))
		log.Printf("ledger-api-go: TSA trust anchor configured")
	}

	// SIGINT/SIGTERM cancel the context; runServer then drains in-flight
	// requests instead of dropping them.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := newServer(ledger.New(opts...), opts...)
	if n := len(auditRetentionDeleted); n > 0 {
		log.Printf("ledger-api-go: audit retention deleted %d file(s) older than the retention window", n)
	}
	if webhooks != nil {
		srv.webhooks = webhooks
		defer webhooks.Stop()
	}

	// Optional background hold-expiry sweeper: periodically marks lapsed
	// holds expired so operators don't need to poll POST /holds/expire.
	// It shares the server context, so SIGINT/SIGTERM stops it, and every
	// tick is counted by the same ledger_hold_sweeps_total counter as the
	// operator endpoint. Unset or invalid means disabled.
	if interval, ok := holdSweepInterval(); ok {
		sweeper := ledger.StartHoldSweeper(ctx, srv.ledger, interval, func(int) {
			srv.metrics.HoldSweeps.Add(1)
		})
		// Keep the handle on srv so operator paths can retune the
		// live scan interval in place (LG-318) instead of
		// restarting the server.
		srv.holdSweeper = sweeper
		log.Printf("ledger-api-go: hold sweep worker started (interval %v)", interval)
		defer sweeper.Stop()
	}

	// Optional background settlement-SLA clock evaluator (LG-185):
	// periodically fires sla_breached for watches past their rail's
	// settlement deadline, so operators don't need to poll
	// POST /sla/check. It shares the server context, so SIGINT/SIGTERM
	// stops it. Unset or invalid means disabled.
	if interval, ok := slaSweepInterval(); ok {
		slaSweeper := ledger.StartSLASweeper(ctx, srv.ledger, interval, nil)
		// Keep the handle on srv so operator paths can retune the
		// live evaluation interval in place (LG-322) instead of
		// restarting the server.
		srv.slaSweeper = slaSweeper
		log.Printf("ledger-api-go: SLA sweep worker started (interval %v)", interval)
		defer slaSweeper.Stop()
	}

	// Optional background period auto-close worker (LG-151): fires due
	// auto-close plans registered with POST /periods/{id}/auto-close.
	// It shares the server context, so SIGINT/SIGTERM stops it, and every
	// tick's decided plans (executed + failed) are counted by
	// ledger_period_autocloses_total. Failed plans keep their period
	// open; a failed close is retried by the operator, not the sweeper.
	// Unset or invalid means disabled.
	if interval, ok := periodAutoCloseInterval(); ok {
		sweeper := ledger.StartPeriodAutoCloseSweeper(ctx, srv.ledger, interval, func(decided int) {
			srv.metrics.PeriodAutoClosesTotal.Add(uint64(decided))
		})
		// Keep the handle on srv so operator paths can retune the
		// live scan interval in place (LG-320) instead of
		// restarting the server.
		srv.periodAutoCloseSweeper = sweeper
		log.Printf("ledger-api-go: period auto-close worker started (interval %v)", interval)
		defer sweeper.Stop()
	}

	// Optional background TSA anchoring worker (LG-84): periodically
	// countersigns the audit-chain head with the external RFC 3161
	// timestamp authority. It shares the server context, so
	// SIGINT/SIGTERM stops it. TSA outages never block posting — each
	// failure is recorded as a `tsa_anchor_failed` audit event (the
	// degraded alert) and counted in ledger_tsa_anchor_failures_total.
	// Unset URL or invalid interval means disabled.
	if tsaURL := os.Getenv("LEDGER_TSA_URL"); tsaURL != "" {
		if interval, ok := tsaAnchorInterval(); ok {
			authority := &tsaMetricsAuthority{
				ledger:  srv.ledger,
				metrics: srv.metrics,
			}
			anchorer := ledger.StartTimestampAnchoring(ctx, srv.ledger, interval, authority, func(anchor ledger.TimestampAnchor) {
				srv.metrics.TSAAnchorsTotal.Add(1)
			})
			// Keep the handle on srv so operator paths can retune the
			// live anchoring interval in place (LG-328) instead of
			// restarting the server.
			srv.tsaAnchorer = anchorer
			log.Printf("ledger-api-go: TSA anchoring worker started (interval %v, url %s)", interval, tsaURL)
			defer anchorer.Stop()
		}
	}

	// Optional background review-expiry sweeper: auto-rejects pending
	// transfer reviews whose expiry has passed so frozen funds can never
	// strand in dual-control limbo. It shares the server context, so
	// SIGINT/SIGTERM stops it, and every tick's expired count feeds
	// ledger_review_rejected_total, the same counter the operator
	// endpoint increments. Unset or invalid means disabled.
	if interval, ok := reviewSweepInterval(); ok {
		sweeper := ledger.StartReviewSweeper(ctx, srv.ledger, interval, func(expired int) {
			srv.metrics.ReviewRejectedTotal.Add(uint64(expired))
		})
		// Keep the handle on srv so operator paths can retune the
		// live scan interval in place (LG-321) instead of
		// restarting the server.
		srv.reviewSweeper = sweeper
		log.Printf("ledger-api-go: review sweep worker started (interval %v)", interval)
		defer sweeper.Stop()
	}

	// Optional background schedule sweeper: fires due transfer schedules
	// (see ledger.TransferSchedule) so operators don't need to poll a
	// sweep endpoint. It shares the server context, so SIGINT/SIGTERM
	// stops it, and every fired run is counted by
	// ledger_scheduled_transfers_total. Unset or invalid means disabled.
	if interval, ok := scheduleSweepInterval(); ok {
		sweeper := ledger.StartScheduleSweeper(ctx, srv.ledger, interval, func(fired, _ int) {
			srv.metrics.ScheduledTransfersTotal.Add(uint64(fired))
		})
		// Keep the handle on srv so operator paths can retune the
		// live scan interval in place (LG-317) instead of
		// restarting the server.
		srv.scheduleSweeper = sweeper
		log.Printf("ledger-api-go: schedule sweep worker started (interval %v)", interval)
		defer sweeper.Stop()
	}

	// Optional background report sweeper: generates due report
	// subscriptions (see ledger.ReportSchedule) so operators don't need
	// to poll a sweep endpoint. It shares the server context, so
	// SIGINT/SIGTERM stops it. Delivery failures are recorded on the
	// run and retried on the next sweep; the callback exists for
	// observability symmetry with the other sweepers. Unset or invalid
	// means disabled.
	if interval, ok := reportSweepInterval(); ok {
		sweeper := ledger.StartReportSweeper(ctx, srv.ledger, interval, func(generated, failed int) {
			// Log only productive ticks: a report sweeper is usually
			// quiet, and a per-tick line would be noise.
			if generated+failed > 0 {
				log.Printf("ledger-api-go: report sweep: generated=%d failed=%d", generated, failed)
			}
		})
		// Keep the handle on srv so operator paths can retune the
		// live scan interval in place (LG-316) instead of
		// restarting the server.
		srv.reportSweeper = sweeper
		log.Printf("ledger-api-go: report sweep worker started (interval %v)", interval)
		defer sweeper.Stop()
	}

	// Optional background freeze-expiry sweeper: releases timed account
	// freezes whose auto-unfreeze deadline has passed (see
	// ledger.FreezeUntil), so operators don't need write traffic to lift
	// an expired freeze. It shares the server context, so SIGINT/SIGTERM
	// stops it. The per-tick released count is already counted by the
	// ledger itself (FrozenAutoReleases, surfaced on GET /metrics), so
	// the callback only exists for observability symmetry with the other
	// sweepers. Unset or invalid means disabled.
	if interval, ok := freezeSweepInterval(); ok {
		sweeper := ledger.StartFreezeSweeper(ctx, srv.ledger, interval, func(int) {})
		// Keep the handle on srv so operator paths can retune the
		// live scan interval in place (LG-319) instead of
		// restarting the server.
		srv.freezeSweeper = sweeper
		log.Printf("ledger-api-go: freeze sweep worker started (interval %v)", interval)
		defer sweeper.Stop()
	}

	// Optional background balance-health watchdog: periodically
	// re-checks the invariants the write path promises (negative
	// balances on protected accounts, accounting-equation spot check,
	// chain/version continuity) and reports breaks as structured audit
	// events plus ledger_balance_health_violations_total. It shares the
	// server context, so SIGINT/SIGTERM stops it. Unset or invalid means
	// disabled.
	if interval, ok := healthWatchInterval(); ok {
		hw := ledger.StartHealthWatch(ctx, srv.ledger, interval, func(vs []ledger.HealthViolation) {
			log.Printf("ledger-api-go: balance health watchdog: %d violation(s)", len(vs))
		})
		// Keep the handle on srv so operator paths can revise the
		// live scan interval in place (LG-327) instead of
		// restarting the server.
		srv.healthWatch = hw
		log.Printf("ledger-api-go: balance health watchdog started (interval %v)", interval)
		defer hw.Stop()
	}

	// Optional background FX-rate expiry watch: periodically scans the
	// rate table (LG-27/LG-34) and edge-triggers fx_rate_stale /
	// fx_rate_expired audit events plus ledger_fx_rate_stale_total /
	// ledger_fx_rate_expired_total, so operators learn a rate is about
	// to (or has) expire before transfers start failing with
	// ErrFXRateExpired. It shares the server context, so SIGINT/SIGTERM
	// stops it. Unset or invalid interval means disabled; unset or
	// invalid warning threshold disables stale warnings only (expiry
	// alerts stay active).
	if interval, threshold, ok := fxRateWatchConfig(); ok {
		fw := ledger.StartFXRateWatch(ctx, srv.ledger, interval, threshold, func(as []ledger.FXRateAlert) {
			log.Printf("ledger-api-go: fx rate watch: %d alert(s)", len(as))
		})
		// Keep the handle on srv so operator paths can revise the
		// live stale-warning threshold in place (LG-323) instead of
		// restarting the server.
		srv.fxRateWatch = fw
		log.Printf("ledger-api-go: fx rate watch started (interval %v, warning threshold %v)", interval, threshold)
		defer fw.Stop()
	}

	// Optional background FX-rate triangular-consistency watch (LG-76):
	// periodically scans the rate table for directed 3-cycles whose
	// exact product deviates from 1 by more than the opt-in
	// basis-point threshold, and edge-triggers fx_rate_inconsistent
	// audit events plus ledger_fx_rate_inconsistency_total. Advisory
	// only — conversions are never blocked. It shares the server
	// context, so SIGINT/SIGTERM stops it. Unset or invalid interval
	// disables the watcher; unset or invalid threshold disables the
	// check (the threshold is opt-in: without it microscopic feed
	// wobble would page).
	if interval, thresholdBps, ok := fxConsistencyWatchConfig(); ok {
		cw := ledger.StartFXConsistencyWatch(ctx, srv.ledger, interval, thresholdBps, func(as []ledger.FXRateInconsistency) {
			log.Printf("ledger-api-go: fx consistency watch: %d alert(s)", len(as))
		})
		// Keep the handle on srv so operator paths can revise the
		// live consistency threshold (LG-325) and scan interval
		// (LG-326) in place instead of restarting the server.
		srv.fxConsistencyWatch = cw
		log.Printf("ledger-api-go: fx consistency watch started (interval %v, threshold %d bps)", interval, thresholdBps)
		defer cw.Stop()
	}

	// Optional periodic snapshot backup worker: exports full/incremental
	// disaster-recovery snapshots to a directory on a ticker, with
	// retention. It shares the server context, so SIGINT/SIGTERM stops
	// it; every tick is counted by ledger_snapshot_backups_total /
	// ledger_snapshot_backups_failed_total. Unset dir means disabled.
	if cfg, ok := snapshotBackupConfig(); ok {
		bk := ledger.StartSnapshotBackup(ctx, srv.ledger, cfg, func(_ string, ok bool) {
			if ok {
				srv.metrics.SnapshotBackupsTotal.Add(1)
			} else {
				srv.metrics.SnapshotBackupsFailed.Add(1)
			}
		})
		// Keep the handle on srv so operator paths can revise the
		// live backup interval in place (LG-329) instead of
		// restarting the server.
		srv.snapshotBackup = bk
		log.Printf("ledger-api-go: snapshot backup worker started (dir %s, interval %v)", cfg.Dir, cfg.Interval)
		defer bk.Stop()
	}
	// GET /snapshots/diff resolves snapshot versions from the backup
	// directory directly (it needs no running worker — snapshots may
	// have been placed there by any means). Unset means the diff
	// endpoint answers 404 fail-closed.
	srv.snapshotBackupDir = os.Getenv("LEDGER_SNAPSHOT_BACKUP_DIR")
	// The diff endpoint decrypts LG-77 encrypted backups with the same
	// key ring the backup worker uses.
	srv.backupKeys = backupEncryptionConfig().Keys

	// Optional background balance-history recorder: samples every
	// (account, currency) balance on the interval and appends the rows to
	// append-only per-day JSONL files in the configured directory,
	// pruned to the configured retention window. It shares the server
	// context, so SIGINT/SIGTERM stops it, and every successful tick is
	// counted by ledger_balance_history_snapshots_total; failed ticks are
	// logged and retried next tick. Unset dir or invalid interval means
	// disabled — the series is purely additive, so nothing else changes.
	if cfg, ok := balanceHistoryConfig(); ok {
		rec := ledger.StartBalanceHistoryRecorder(ctx, srv.ledger, cfg, func(points int, err error) {
			if err != nil {
				log.Printf("ledger-api-go: balance history tick failed: %v", err)
				return
			}
			srv.metrics.BalanceHistorySnapshots.Add(1)
		})
		// Keep the handle on srv so operator paths can revise the
		// live sampling interval in place (LG-330) instead of
		// restarting the server.
		srv.balanceHistoryRecorder = rec
		srv.balanceHistoryDir = cfg.Dir
		log.Printf("ledger-api-go: balance history worker started (dir %s, interval %v)", cfg.Dir, cfg.Interval)
		defer rec.Stop()
	}

	// Optional audit-sink webhook forwarder: streams outbox domain events
	// to an external endpoint as HMAC-signed JSON webhooks (see
	// ledger.StartAuditSink). LEDGER_AUDIT_SINK_URL enables it;
	// LEDGER_AUDIT_SINK_SECRET is required alongside — a URL without a
	// secret fails fast, because unsigned webhooks can be forged. An
	// unset URL means disabled. Like the other background workers it
	// stays on the default tenant's ledger: per-tenant forwarding is out
	// of scope.
	if sinkURL := os.Getenv("LEDGER_AUDIT_SINK_URL"); sinkURL != "" {
		sinkSecret := os.Getenv("LEDGER_AUDIT_SINK_SECRET")
		if sinkSecret == "" {
			log.Fatalf("ledger-api-go: LEDGER_AUDIT_SINK_URL is set but LEDGER_AUDIT_SINK_SECRET is empty: refusing to forward unsigned webhooks")
		}
		sink, err := ledger.StartAuditSink(ctx, srv.ledger, auditSinkConfig(sinkURL, sinkSecret))
		if err != nil {
			log.Fatalf("ledger-api-go: audit sink: %v", err)
		}
		srv.auditSink = sink
		log.Printf("ledger-api-go: audit sink started (url %s)", sinkURL)
		defer sink.Stop()
	}

	timeout := shutdownTimeout()
	log.Printf("ledger-api-go listening on %s (shutdown timeout %v)", ln.Addr(), timeout)
	if err := runServer(ctx, ln, srv.handler(), timeout); err != nil {
		log.Fatalf("ledger-api-go: %v", err)
	}
	log.Print("ledger-api-go shut down cleanly")
}

// auditMaxBytes reads LEDGER_AUDIT_MAX_BYTES (a byte count, e.g.
// "104857600") for the audit-log file size cap. Unset means the default;
// invalid or non-positive values fall back to the default with a log
// line.
func auditMaxBytes() int64 {
	raw := os.Getenv("LEDGER_AUDIT_MAX_BYTES")
	if raw == "" {
		return ledger.DefaultAuditMaxBytes
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_AUDIT_MAX_BYTES %q, using %d", raw, ledger.DefaultAuditMaxBytes)
		return ledger.DefaultAuditMaxBytes
	}
	return n
}

// auditSinkMaxAttempts reads LEDGER_AUDIT_SINK_MAX_ATTEMPTS (an
// integer attempt count, e.g. "3") for the audit sink's per-event
// retry budget (LG-351). Unset means the default; invalid or below-1
// values fall back to the default with a log line, never a fatal.
func auditSinkMaxAttempts() int {
	raw := os.Getenv("LEDGER_AUDIT_SINK_MAX_ATTEMPTS")
	if raw == "" {
		return ledger.DefaultSinkMaxAttempts
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_AUDIT_SINK_MAX_ATTEMPTS %q, using %d", raw, ledger.DefaultSinkMaxAttempts)
		return ledger.DefaultSinkMaxAttempts
	}
	return n
}

// auditSinkDuration reads one LEDGER_AUDIT_SINK_* duration env var (a
// Go duration string, e.g. "500ms"). Unset means the default; invalid
// or negative values fall back to the default with a log line, never
// a fatal. A zero value is passed through and filled with the default
// downstream by SinkConfig.withDefaults at StartAuditSink.
func auditSinkDuration(name string, def time.Duration) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		log.Printf("ledger-api-go: ignoring invalid %s %q, using %v", name, raw, def)
		return def
	}
	return d
}

// auditSinkConfig assembles the audit sink's startup config from its
// env vars (LG-351): the five tunables read above, with the URL and
// secret passed in by the caller. The live-revision setters
// (LG-306/314/350) still win at runtime; a restart restores these env
// values. URL, secret, and the cursor file are untouched by this
// round, and there is deliberately no LEDGER_AUDIT_SINK_POLL_LIMIT —
// the poll page limit (LG-350) is not a SinkConfig field.
func auditSinkConfig(url, secret string) ledger.SinkConfig {
	return ledger.SinkConfig{
		URL:            url,
		Secret:         []byte(secret),
		MaxAttempts:    auditSinkMaxAttempts(),
		InitialBackoff: auditSinkDuration("LEDGER_AUDIT_SINK_INITIAL_BACKOFF", ledger.DefaultSinkInitialBackoff),
		MaxBackoff:     auditSinkDuration("LEDGER_AUDIT_SINK_MAX_BACKOFF", ledger.DefaultSinkMaxBackoff),
		PollInterval:   auditSinkDuration("LEDGER_AUDIT_SINK_POLL_INTERVAL", ledger.DefaultSinkPollInterval),
		HTTPTimeout:    auditSinkDuration("LEDGER_AUDIT_SINK_HTTP_TIMEOUT", ledger.DefaultSinkHTTPTimeout),
	}
}

// auditSigningGrace reads LEDGER_AUDIT_SIGNING_GRACE (a Go duration
// string, e.g. "24h") for the audit-log signature verification grace
// window after a signing key retires (see ledger/audit_sign.go). Unset
// means the default; invalid or negative values fall back to the default
// with a log line.
func auditSigningGrace() time.Duration {
	raw := os.Getenv("LEDGER_AUDIT_SIGNING_GRACE")
	if raw == "" {
		return ledger.DefaultAuditSigningGrace
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_AUDIT_SIGNING_GRACE %q, using %v", raw, ledger.DefaultAuditSigningGrace)
		return ledger.DefaultAuditSigningGrace
	}
	return d
}

// scheduleSweepInterval reads LEDGER_SCHEDULE_SWEEP_INTERVAL (a Go
// duration string, e.g. "1m") for the background transfer-schedule
// worker. Unset or invalid values mean the worker is disabled; a
// non-positive duration is invalid and falls back to disabled with a log
// line.
func scheduleSweepInterval() (time.Duration, bool) {
	raw := os.Getenv("LEDGER_SCHEDULE_SWEEP_INTERVAL")
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_SCHEDULE_SWEEP_INTERVAL %q, schedule sweep worker disabled", raw)
		return 0, false
	}
	return d, true
}

// reportSweepInterval reads LEDGER_REPORT_SWEEP_INTERVAL (a Go
// duration string, e.g. "1h") for the background report-schedule
// worker. Unset or invalid values mean the worker is disabled; a
// non-positive duration is invalid and falls back to disabled with a log
// line.
func reportSweepInterval() (time.Duration, bool) {
	raw := os.Getenv("LEDGER_REPORT_SWEEP_INTERVAL")
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_REPORT_SWEEP_INTERVAL %q, report sweep worker disabled", raw)
		return 0, false
	}
	return d, true
}

// tsaMetricsAuthority wraps a ledger.TimestampAuthority to count TSA
// outcomes in the server metrics. Failures are additionally recorded
// as `tsa_anchor_failed` audit events by the worker itself (the
// degraded alert); the counter here feeds /metrics scraping.
//
// It holds the ledger, not a frozen client (LG-303): the TSA endpoint
// is re-sourced at runtime via Ledger.SetTSAURL, so every Timestamp
// call resolves the live Ledger.TSAURL() fresh and constructs a new
// RFC3161Client for it. A frozen client would keep stamping against
// the startup endpoint after a migration while the operator believed
// the worker had followed. An empty URL returns
// ErrTSAURLNotConfigured, which the worker treats on its existing
// degraded path (tsa_anchor_failed audit event, retry next tick).
type tsaMetricsAuthority struct {
	ledger  *ledger.Ledger
	metrics *Metrics
}

func (a *tsaMetricsAuthority) Timestamp(ctx context.Context, digest [32]byte) (ledger.TimestampToken, error) {
	tsaURL := a.ledger.TSAURL()
	if tsaURL == "" {
		a.metrics.TSAAnchorFailuresTotal.Add(1)
		return ledger.TimestampToken{}, ledger.ErrTSAURLNotConfigured
	}
	tok, err := (&ledger.RFC3161Client{URL: tsaURL}).Timestamp(ctx, digest)
	if err != nil {
		a.metrics.TSAAnchorFailuresTotal.Add(1)
	}
	return tok, err
}

// tsaAnchorInterval reads LEDGER_TSA_INTERVAL (a Go duration string,
// e.g. "1h") for the background RFC 3161 anchoring worker. Unset or
// invalid values mean the worker is disabled; a non-positive duration
// is invalid and falls back to disabled with a log line.
func tsaAnchorInterval() (time.Duration, bool) {
	raw := os.Getenv("LEDGER_TSA_INTERVAL")
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_TSA_INTERVAL %q, TSA anchoring worker disabled", raw)
		return 0, false
	}
	return d, true
}

// holdSweepInterval reads LEDGER_HOLD_SWEEP_INTERVAL (a Go duration string,
// e.g. "30s") for the background hold-expiry worker. Unset or invalid
// values mean the worker is disabled; a non-positive duration is invalid
// and falls back to disabled with a log line.
func holdSweepInterval() (time.Duration, bool) {
	raw := os.Getenv("LEDGER_HOLD_SWEEP_INTERVAL")
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_HOLD_SWEEP_INTERVAL %q, hold sweep worker disabled", raw)
		return 0, false
	}
	return d, true
}

// slaSweepInterval reads LEDGER_SLA_SWEEP_INTERVAL (a Go duration
// string, e.g. "30s") for the background settlement-SLA clock
// evaluator (LG-185): each tick fires breaches for watches past
// their rail's settlement deadline. Unset or invalid values mean the
// worker is disabled; a non-positive duration is invalid and falls
// back to disabled with a log line.
func slaSweepInterval() (time.Duration, bool) {
	raw := os.Getenv("LEDGER_SLA_SWEEP_INTERVAL")
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_SLA_SWEEP_INTERVAL %q, SLA sweep worker disabled", raw)
		return 0, false
	}
	return d, true
}

// periodAutoCloseInterval reads LEDGER_PERIOD_AUTOCLOSE_INTERVAL (a Go
// duration string, e.g. "1m") for the background period auto-close
// worker that fires due plans registered with POST
// /periods/{id}/auto-close (see ledger.StartPeriodAutoCloseSweeper).
// Unset or invalid values mean the worker is disabled; a non-positive
// duration is invalid and falls back to disabled with a log line.
func periodAutoCloseInterval() (time.Duration, bool) {
	raw := os.Getenv("LEDGER_PERIOD_AUTOCLOSE_INTERVAL")
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_PERIOD_AUTOCLOSE_INTERVAL %q, period auto-close worker disabled", raw)
		return 0, false
	}
	return d, true
}

// freezeSweepInterval reads LEDGER_FREEZE_SWEEP_INTERVAL (a Go duration
// string, e.g. "1m") for the background freeze-expiry worker that
// releases timed account freezes whose auto-unfreeze deadline has passed
// (see ledger.StartFreezeSweeper). Unset or invalid values mean the
// worker is disabled; a non-positive duration is invalid and falls back
// to disabled with a log line.
func freezeSweepInterval() (time.Duration, bool) {
	raw := os.Getenv("LEDGER_FREEZE_SWEEP_INTERVAL")
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_FREEZE_SWEEP_INTERVAL %q, freeze sweep worker disabled", raw)
		return 0, false
	}
	return d, true
}

// healthWatchInterval reads LEDGER_HEALTH_WATCH_INTERVAL (a Go duration
// string, e.g. "5m") for the background balance-health watchdog (see
// ledger.StartHealthWatch). Unset or invalid values mean the worker is
// disabled; a non-positive duration is invalid and falls back to disabled
// with a log line.
func healthWatchInterval() (time.Duration, bool) {
	raw := os.Getenv("LEDGER_HEALTH_WATCH_INTERVAL")
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_HEALTH_WATCH_INTERVAL %q, balance health watchdog disabled", raw)
		return 0, false
	}
	return d, true
}

// fxRateWatchConfig reads LEDGER_FX_RATE_WATCH_INTERVAL (a Go duration
// string, e.g. "5m") and LEDGER_FX_RATE_WARNING_THRESHOLD (a Go duration
// string, e.g. "72h") for the background FX-rate expiry watch (see
// ledger.StartFXRateWatch). Unset or invalid interval means the watcher
// is disabled. The warning threshold is opt-in: unset or invalid falls
// back to zero with a log line, which disables stale warnings while
// expiry alerts stay active.
func fxRateWatchConfig() (interval, warningThreshold time.Duration, ok bool) {
	raw := os.Getenv("LEDGER_FX_RATE_WATCH_INTERVAL")
	if raw == "" {
		return 0, 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_FX_RATE_WATCH_INTERVAL %q, fx rate watch disabled", raw)
		return 0, 0, false
	}
	thresholdRaw := os.Getenv("LEDGER_FX_RATE_WARNING_THRESHOLD")
	if thresholdRaw != "" {
		t, err := time.ParseDuration(thresholdRaw)
		if err != nil || t <= 0 {
			log.Printf("ledger-api-go: ignoring invalid LEDGER_FX_RATE_WARNING_THRESHOLD %q, stale warnings disabled", thresholdRaw)
		} else {
			warningThreshold = t
		}
	}
	return d, warningThreshold, true
}

// fxConsistencyWatchConfig reads LEDGER_FX_CONSISTENCY_INTERVAL (a Go
// duration string, e.g. "5m") for the background FX triangular-
// consistency watcher (LG-76) and LEDGER_FX_CONSISTENCY_THRESHOLD_BPS
// (an integer basis-point count) for its alert threshold. Unset or
// invalid interval means the watcher is disabled; unset or invalid
// threshold disables the check entirely — the threshold is opt-in, so
// microscopic feed wobble never pages by default.
func fxConsistencyWatchConfig() (interval time.Duration, thresholdBps int64, ok bool) {
	raw := os.Getenv("LEDGER_FX_CONSISTENCY_INTERVAL")
	if raw == "" {
		return 0, 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_FX_CONSISTENCY_INTERVAL %q, fx consistency watch disabled", raw)
		return 0, 0, false
	}
	bpsRaw := os.Getenv("LEDGER_FX_CONSISTENCY_THRESHOLD_BPS")
	bps, err := strconv.ParseInt(bpsRaw, 10, 64)
	if err != nil || bps <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_FX_CONSISTENCY_THRESHOLD_BPS %q, fx consistency check disabled", bpsRaw)
		return 0, 0, false
	}
	return d, bps, true
}

// reviewSweepInterval reads LEDGER_REVIEW_SWEEP_INTERVAL (a Go duration
// string, e.g. "5m") for the background transfer-review expiry worker.
// Unset or invalid values mean the worker is disabled; a non-positive
// duration is invalid and falls back to disabled with a log line.
func reviewSweepInterval() (time.Duration, bool) {
	raw := os.Getenv("LEDGER_REVIEW_SWEEP_INTERVAL")
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_REVIEW_SWEEP_INTERVAL %q, review sweep worker disabled", raw)
		return 0, false
	}
	return d, true
}

// snapshotBackupConfig reads the LEDGER_SNAPSHOT_BACKUP_* env vars for the
// periodic snapshot backup worker (LG-39):
//
//   - LEDGER_SNAPSHOT_BACKUP_DIR: backup directory. Unset means the
//     worker is disabled.
//   - LEDGER_SNAPSHOT_BACKUP_INTERVAL: Go duration string (e.g. "1h").
//     Unset or invalid means disabled.
//   - LEDGER_SNAPSHOT_BACKUP_KEEP_FULL: full backups to retain
//     (default 7); invalid or non-positive falls back to the default.
//   - LEDGER_SNAPSHOT_BACKUP_KEEP_INCR: incremental backups to retain
//     (default 24); invalid or non-positive falls back to the default.
//   - LEDGER_SNAPSHOT_BACKUP_FULL_EVERY: full snapshot every Nth backup
//     (default 6); invalid or non-positive falls back to the default.
//   - LEDGER_BACKUP_ENCRYPTION_KEY (LG-77): opt-in AES-256-GCM at-rest
//     encryption for backup files — 64 hex chars for a single key, or
//     "kid:hex,kid:hex,..." for a rotation ring (first entry active).
//     Invalid values are rejected with a log line and treated as
//     unconfigured: the worker then writes plaintext (fail-open, with
//     a one-time audit warning) unless
//     LEDGER_SNAPSHOT_BACKUP_ENCRYPT_FAIL_CLOSED is set.
//   - LEDGER_SNAPSHOT_BACKUP_ENCRYPT_FAIL_CLOSED: "1"/"true" makes
//     backup ticks fail instead of writing plaintext when no
//     encryption key is configured.
func snapshotBackupConfig() (ledger.SnapshotBackupConfig, bool) {
	dir := os.Getenv("LEDGER_SNAPSHOT_BACKUP_DIR")
	if dir == "" {
		return ledger.SnapshotBackupConfig{}, false
	}
	raw := os.Getenv("LEDGER_SNAPSHOT_BACKUP_INTERVAL")
	interval, err := time.ParseDuration(raw)
	if err != nil || interval <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_SNAPSHOT_BACKUP_INTERVAL %q, snapshot backup worker disabled", raw)
		return ledger.SnapshotBackupConfig{}, false
	}
	cfg := ledger.SnapshotBackupConfig{
		Dir:             dir,
		Interval:        interval,
		KeepFull:        snapshotBackupKeep("LEDGER_SNAPSHOT_BACKUP_KEEP_FULL", ledger.DefaultSnapshotBackupKeepFull),
		KeepIncremental: snapshotBackupKeep("LEDGER_SNAPSHOT_BACKUP_KEEP_INCR", ledger.DefaultSnapshotBackupKeepIncremental),
		FullEvery:       snapshotBackupKeep("LEDGER_SNAPSHOT_BACKUP_FULL_EVERY", ledger.DefaultSnapshotBackupFullEvery),
		Encryption:      backupEncryptionConfig(),
	}
	return cfg, true
}

// backupEncryptionConfig parses the LG-77 encryption env vars:
// LEDGER_BACKUP_ENCRYPTION_KEY (the key or rotation ring) and
// LEDGER_SNAPSHOT_BACKUP_ENCRYPT_FAIL_CLOSED. A malformed key is a
// log line, not a crash: it parses as unconfigured, and the fail-open
// / fail-closed policy decides what the worker does about it.
func backupEncryptionConfig() ledger.BackupEncryptionConfig {
	var cfg ledger.BackupEncryptionConfig
	raw := os.Getenv("LEDGER_BACKUP_ENCRYPTION_KEY")
	parsed, err := ledger.ParseBackupEncryptionKeys(raw)
	if err != nil {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_BACKUP_ENCRYPTION_KEY: %v", err)
	} else {
		cfg = parsed
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LEDGER_SNAPSHOT_BACKUP_ENCRYPT_FAIL_CLOSED"))) {
	case "1", "true", "yes":
		cfg.FailClosed = true
	}
	return cfg
}

// balanceHistoryConfig reads LEDGER_BALANCE_HISTORY_DIR (the directory
// the recorder appends per-day balance JSONL to) and
// LEDGER_BALANCE_HISTORY_INTERVAL (a Go duration string, e.g. "5m") for
// the background balance-history recorder. Unset dir means disabled; an
// unset or invalid interval means disabled with a log line — the journal
// itself is the source of truth, so history collection is purely
// additive and never required for correctness.
func balanceHistoryConfig() (ledger.BalanceHistoryConfig, bool) {
	dir := os.Getenv("LEDGER_BALANCE_HISTORY_DIR")
	if dir == "" {
		return ledger.BalanceHistoryConfig{}, false
	}
	raw := os.Getenv("LEDGER_BALANCE_HISTORY_INTERVAL")
	interval, err := time.ParseDuration(raw)
	if err != nil || interval <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_BALANCE_HISTORY_INTERVAL %q, balance history worker disabled", raw)
		return ledger.BalanceHistoryConfig{}, false
	}
	return ledger.BalanceHistoryConfig{
		Dir:      dir,
		Interval: interval,
		MaxAgeMs: balanceHistoryMaxAgeMs(),
	}, true
}

// balanceHistoryMaxAgeMs reads LEDGER_BALANCE_HISTORY_MAX_AGE_MS (a
// millisecond count) for the recorder's retention window. Unset means
// the default; invalid or non-positive values fall back to the default
// with a log line.
func balanceHistoryMaxAgeMs() int64 {
	raw := os.Getenv("LEDGER_BALANCE_HISTORY_MAX_AGE_MS")
	if raw == "" {
		return ledger.DefaultBalanceHistoryMaxAgeMs
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		log.Printf("ledger-api-go: ignoring invalid LEDGER_BALANCE_HISTORY_MAX_AGE_MS %q, using %d", raw, ledger.DefaultBalanceHistoryMaxAgeMs)
		return ledger.DefaultBalanceHistoryMaxAgeMs
	}
	return n
}

// snapshotBackupKeep reads an integer env var for the backup worker;
// invalid or non-positive values fall back to def with a log line.
func snapshotBackupKeep(name string, def int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		log.Printf("ledger-api-go: ignoring invalid %s %q, using %d", name, raw, def)
		return def
	}
	return n
}

// shutdownTimeout reads SHUTDOWN_TIMEOUT (a Go duration string, e.g. "15s").
// It defaults to 10s; invalid or non-positive values fall back to the default
// with a log line.
func shutdownTimeout() time.Duration {
	const def = 10 * time.Second
	raw := os.Getenv("SHUTDOWN_TIMEOUT")
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("ledger-api-go: ignoring invalid SHUTDOWN_TIMEOUT %q, using %v", raw, def)
		return def
	}
	return d
}

// runServer serves handler on ln until ctx is cancelled, then performs a
// graceful shutdown: it stops accepting new connections and waits for
// in-flight requests to finish, up to shutdownTimeout. It returns nil on a
// clean shutdown, or the underlying server error.
func runServer(ctx context.Context, ln net.Listener, handler http.Handler, shutdownTimeout time.Duration) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second, // bound slowloris-style header drips
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		// Serve reports ErrServerClosed after a graceful Shutdown; that is
		// the expected path, not an error.
		if err := <-errCh; err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	case err := <-errCh:
		return err
	}
}
