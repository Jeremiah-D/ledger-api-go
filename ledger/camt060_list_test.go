package ledger

import (
	"testing"
	"time"
)

// TestListCAMT060RequestsEmpty is the LG-513 base case: a ledger
// with no registered camt.060 request lists none — an empty list,
// never nil, so the HTTP envelope renders [] rather than null.
func TestListCAMT060RequestsEmpty(t *testing.T) {
	l, _ := camt060Fixture(t)
	got := l.ListCAMT060Requests()
	if got == nil {
		t.Fatal("ListCAMT060Requests returned nil, want an empty slice")
	}
	if len(got) != 0 {
		t.Errorf("listed = %d requests, want 0", len(got))
	}
}

// TestListCAMT060RequestsReceivedAtOrder is the LG-513 ordering
// rule: entries come back in ReceivedAt ascending order — the
// operator's queue is oldest-first — regardless of the registry's
// map iteration order. The 5ms gap between applies separates the
// receipt times deterministically.
func TestListCAMT060RequestsReceivedAtOrder(t *testing.T) {
	l, _ := camt060Fixture(t)
	camt060ApplyForFulfill(t, l, "camt060-list-1", "", "")
	time.Sleep(5 * time.Millisecond)
	camt060ApplyForFulfill(t, l, "camt060-list-2", "", "")
	time.Sleep(5 * time.Millisecond)
	camt060ApplyForFulfill(t, l, "camt060-list-3", "", "")

	got := l.ListCAMT060Requests()
	if len(got) != 3 {
		t.Fatalf("listed = %d requests, want 3", len(got))
	}
	for i, want := range []string{"camt060-list-1", "camt060-list-2", "camt060-list-3"} {
		if got[i].MsgID != want {
			t.Errorf("listed[%d].MsgID = %q, want %q (ReceivedAt order)", i, got[i].MsgID, want)
		}
	}
	if !got[0].ReceivedAt.Before(got[1].ReceivedAt) || !got[1].ReceivedAt.Before(got[2].ReceivedAt) {
		t.Errorf("receipt times not ascending: %v / %v / %v", got[0].ReceivedAt, got[1].ReceivedAt, got[2].ReceivedAt)
	}

	// The list is a copy: mutating it must not touch the registry.
	got[0].MsgID = "tampered"
	again, ok := l.GetCAMT060Request("camt060-list-1")
	if !ok || again.MsgID != "camt060-list-1" {
		t.Errorf("registry moved after mutating the list: %+v", again)
	}
}

// TestListCAMT060RequestsCarriesFulfillment is the LG-513 queue
// view: a fulfilled entry carries its fulfillment credential —
// FulfilledAt, the report's SHA-256 digest, and its length — while
// an unfulfilled entry leaves them empty, so the operator can tell
// answered from waiting at a glance. The list exposes the digest
// only, never the report text: CAMT060ApplyResult carries no
// report field at all.
func TestListCAMT060RequestsCarriesFulfillment(t *testing.T) {
	l, _, _, _ := camt060FulfillFixture(t)
	camt060ApplyForFulfill(t, l, "camt060-list-f1", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	camt060ApplyForFulfill(t, l, "camt060-list-f2", "", "")

	fulfilled, err := l.FulfillCAMT060Request("camt060-list-f1", "bank-ops")
	if err != nil {
		t.Fatal(err)
	}

	got := l.ListCAMT060Requests()
	if len(got) != 2 {
		t.Fatalf("listed = %d requests, want 2", len(got))
	}
	byID := map[string]CAMT060ApplyResult{}
	for _, rec := range got {
		byID[rec.MsgID] = rec
	}
	done := byID["camt060-list-f1"]
	if done.FulfilledAt.IsZero() || !done.FulfilledAt.Equal(fulfilled.FulfilledAt) {
		t.Errorf("fulfilled entry FulfilledAt = %v, want %v", done.FulfilledAt, fulfilled.FulfilledAt)
	}
	if done.ReportSHA256 != fulfilled.ReportSHA256 || !isHexDigest(done.ReportSHA256) {
		t.Errorf("fulfilled entry digest = %q, want the stored %q", done.ReportSHA256, fulfilled.ReportSHA256)
	}
	if done.ReportLength != fulfilled.ReportLength || done.ReportLength == 0 {
		t.Errorf("fulfilled entry length = %d, want %d", done.ReportLength, fulfilled.ReportLength)
	}
	waiting := byID["camt060-list-f2"]
	if !waiting.FulfilledAt.IsZero() || waiting.ReportSHA256 != "" || waiting.ReportLength != 0 {
		t.Errorf("unfulfilled entry carries a credential: %+v", waiting)
	}
}
