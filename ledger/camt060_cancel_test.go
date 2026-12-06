package ledger

import (
	"errors"
	"testing"
	"time"
)

// TestCancelCAMT060Request is the core LG-515 test: cancelling a
// registered, still-unfulfilled request keeps the record — it is
// retained, not deleted — with a CancelledAt timestamp, and the
// cancellation is visible through both the single get and the list
// view. One hash-chained camt060_request_cancelled audit event
// carries the MsgId and RequestID. Re-cancelling is idempotent
// (the apply/fulfill replay convention): the stored record comes
// back with the original cancellation time and no second audit
// event.
func TestCancelCAMT060Request(t *testing.T) {
	l, al := camt060Fixture(t)
	before := l.version
	camt060ApplyForFulfill(t, l, "camt060-can-1", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")

	res, err := l.CancelCAMT060Request("camt060-can-1", "bank-ops")
	if err != nil {
		t.Fatal(err)
	}
	if res.MsgID != "camt060-can-1" || res.Account != "alice" {
		t.Errorf("cancelled = %+v, want camt060-can-1/alice", res)
	}
	if res.CancelledAt.IsZero() {
		t.Error("CancelledAt is zero")
	}
	if res.ReportSHA256 != "" || !res.FulfilledAt.IsZero() {
		t.Errorf("cancelled record carries fulfillment state: %+v", res)
	}
	if l.version != before {
		t.Errorf("version = %d, want %d (cancel must not bump the version)", l.version, before)
	}
	// The record is retained, not deleted: the single get still
	// finds it, carrying the cancellation.
	got, ok := l.GetCAMT060Request("camt060-can-1")
	if !ok {
		t.Fatal("cancelled request is gone from the registry (cancel must retain it)")
	}
	if !got.CancelledAt.Equal(res.CancelledAt) {
		t.Errorf("get CancelledAt = %v, want %v", got.CancelledAt, res.CancelledAt)
	}
	// The list passes the cancelled state through.
	listed := l.ListCAMT060Requests()
	if len(listed) != 1 {
		t.Fatalf("list = %d entries, want 1 (the retained cancelled request)", len(listed))
	}
	if listed[0].CancelledAt.IsZero() {
		t.Errorf("list entry carries no CancelledAt: %+v", listed[0])
	}
	// Re-cancelling is idempotent: same timestamp, no second
	// audit event.
	again, err := l.CancelCAMT060Request("camt060-can-1", "bank-ops")
	if err != nil {
		t.Fatal(err)
	}
	if !again.CancelledAt.Equal(res.CancelledAt) {
		t.Errorf("re-cancel CancelledAt = %v, want %v (idempotent)", again.CancelledAt, res.CancelledAt)
	}
	events := readAuditOps(t, al)
	if countOp(events, "camt060_request_cancelled") != 1 {
		t.Errorf("cancelled audit events = %d, want 1 (re-cancel writes no second event)", countOp(events, "camt060_request_cancelled"))
	}
	ev := findOp(events, "camt060_request_cancelled")
	if ev == nil {
		t.Fatal("no camt060_request_cancelled audit event")
	}
	if ev.Details["msg_id"] != "camt060-can-1" {
		t.Errorf("audit msg_id = %v, want camt060-can-1", ev.Details["msg_id"])
	}
	if ev.Details["request_id"] != "camt060-can-1" {
		t.Errorf("audit request_id = %v, want camt060-can-1", ev.Details["request_id"])
	}
	if ev.Actor != "bank-ops" {
		t.Errorf("audit actor = %q, want bank-ops", ev.Actor)
	}
	if ev.VersionBefore != before || ev.VersionAfter != before {
		t.Errorf("audit versions = %d/%d, want %d/%d (no bump)", ev.VersionBefore, ev.VersionAfter, before, before)
	}
}

// TestCancelCAMT060RequestUnknown is the LG-515 404-class rule: a
// MsgId never applied — blank included — is refused with
// ErrUnknownCAMT060Request, the same sentinel Fulfill uses for
// unknown (the HTTP layer maps it to 404).
func TestCancelCAMT060RequestUnknown(t *testing.T) {
	l, _ := camt060Fixture(t)
	if _, err := l.CancelCAMT060Request("no-such-msg", "bank-ops"); !errors.Is(err, ErrUnknownCAMT060Request) {
		t.Errorf("err = %v, want ErrUnknownCAMT060Request", err)
	}
	if _, err := l.CancelCAMT060Request("", "bank-ops"); !errors.Is(err, ErrUnknownCAMT060Request) {
		t.Errorf("empty MsgId: err = %v, want ErrUnknownCAMT060Request", err)
	}
	if _, err := l.CancelCAMT060Request("  ", "bank-ops"); !errors.Is(err, ErrUnknownCAMT060Request) {
		t.Errorf("blank MsgId: err = %v, want ErrUnknownCAMT060Request", err)
	}
}

// TestCancelCAMT060RequestFulfilled is the LG-515 refusal: a
// request already answered cannot be cancelled — the fulfillment
// credential (digest + length + time) is already out the door, so
// the cancellation is a 409-class conflict, not a quiet overwrite.
func TestCancelCAMT060RequestFulfilled(t *testing.T) {
	l, al := camt060Fixture(t)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	mustPostOFX(t, l, "can-ful-1", "alice", "equity", 5000, "USD", base.Add(6*time.Hour))
	camt060ApplyForFulfill(t, l, "camt060-can-2", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if _, err := l.FulfillCAMT060Request("camt060-can-2", "bank-ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.CancelCAMT060Request("camt060-can-2", "bank-ops"); !errors.Is(err, ErrCAMT060RequestFulfilled) {
		t.Errorf("err = %v, want ErrCAMT060RequestFulfilled", err)
	}
	// The refusal writes no cancellation: the record keeps its
	// fulfillment credential and no CancelledAt.
	got, ok := l.GetCAMT060Request("camt060-can-2")
	if !ok {
		t.Fatal("fulfilled request is gone from the registry")
	}
	if !got.CancelledAt.IsZero() {
		t.Errorf("refused cancel still stamped CancelledAt = %v", got.CancelledAt)
	}
	if got.ReportSHA256 == "" {
		t.Error("fulfillment credential lost after the refused cancel")
	}
	if countOp(readAuditOps(t, al), "camt060_request_cancelled") != 0 {
		t.Error("refused cancel wrote a camt060_request_cancelled event")
	}
}

// TestFulfillCAMT060RequestAfterCancel is the LG-515 mirror rule:
// a cancelled request can no longer be answered — the operator
// withdrew the ask, so fulfilling it would send a report nobody
// wants. The refusal is ErrCAMT060RequestCancelled, and the audit
// trail holds the cancellation (and no fulfillment event).
func TestFulfillCAMT060RequestAfterCancel(t *testing.T) {
	l, al := camt060Fixture(t)
	camt060ApplyForFulfill(t, l, "camt060-can-3", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if _, err := l.CancelCAMT060Request("camt060-can-3", "bank-ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.FulfillCAMT060Request("camt060-can-3", "bank-ops"); !errors.Is(err, ErrCAMT060RequestCancelled) {
		t.Errorf("err = %v, want ErrCAMT060RequestCancelled", err)
	}
	events := readAuditOps(t, al)
	if countOp(events, "camt060_request_cancelled") != 1 {
		t.Errorf("cancelled audit events = %d, want 1", countOp(events, "camt060_request_cancelled"))
	}
	if countOp(events, "camt060_request_fulfilled") != 0 {
		t.Error("refused fulfill wrote a camt060_request_fulfilled event")
	}
}
