package main

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// The LG-517 round-trip over HTTP: a cancelled camt.060 request
// cannot be re-registered under the same GrpHdr MsgId. Registration
// and fulfilment must agree on cancellation semantics — Fulfill
// already refuses a cancelled request with 409 (LG-515), so a
// re-apply that answered 200 Duplicate would tell the operator the
// request is still alive and awaiting fulfilment when it is not.
// Re-registering a cancelled request is a 409
// (ledger.ErrCAMT060RequestCancelled), whether the payload is
// identical or changed: the cancellation check precedes the
// field-conflict comparison, because comparing the fields of a
// dead record is meaningless. The record stays — never deleted,
// never revived — and a cancelled request re-registers only under
// a new MsgId.
func TestHTTPCamt060ApplyCancelledIdenticalPayload(t *testing.T) {
	srv := camt060TestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	cancelURL := srv.URL + "/exports/camt060/requests/"

	doc := camt060HTTPDoc("camt060-http-canreg-1", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply: status=%d body=%v", code, body)
	}
	if code, body := deleteCAMT060Request(t, cancelURL+"camt060-http-canreg-1", "bank-ops"); code != http.StatusOK {
		t.Fatalf("DELETE /exports/camt060/requests/camt060-http-canreg-1: status=%d body=%v, want 200", code, body)
	}

	// Re-applying the identical document after cancellation is
	// refused with 409, not an idempotent 200 Duplicate.
	code, body := postCAMT060XML(t, applyURL, doc, "bank-ops")
	if code != http.StatusConflict {
		t.Fatalf("re-apply cancelled: status=%d body=%v, want 409", code, body)
	}
	if errMsg, _ := body["error"].(string); !strings.Contains(errMsg, "already cancelled") {
		t.Errorf("error = %q, want it to name the cancelled request", errMsg)
	}
}

// A cancelled request stays refused even when the re-registration
// changes the request: the cancellation check runs before the
// field-conflict comparison, so this is a 409, not a 422.
func TestHTTPCamt060ApplyCancelledChangedFields(t *testing.T) {
	srv := camt060TestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	cancelURL := srv.URL + "/exports/camt060/requests/"

	doc := camt060HTTPDoc("camt060-http-canreg-2", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply: status=%d body=%v", code, body)
	}
	if code, body := deleteCAMT060Request(t, cancelURL+"camt060-http-canreg-2", "bank-ops"); code != http.StatusOK {
		t.Fatalf("DELETE /exports/camt060/requests/camt060-http-canreg-2: status=%d body=%v, want 200", code, body)
	}

	// Same MsgId, different window: still 409 — the record is
	// dead, so the field conflict never gets to run.
	changed := camt060HTTPDoc("camt060-http-canreg-2", "DE89370400440532013000", "2026-12-03T00:00:00Z", "2026-12-04T00:00:00Z")
	code, body := postCAMT060XML(t, applyURL, changed, "bank-ops")
	if code != http.StatusConflict {
		t.Fatalf("re-apply cancelled with changed window: status=%d body=%v, want 409 (not 422)", code, body)
	}
	if errMsg, _ := body["error"].(string); !strings.Contains(errMsg, "already cancelled") {
		t.Errorf("error = %q, want it to name the cancelled request", errMsg)
	}
}

// The control: replaying a live (uncancelled) request still
// returns the stored result with Duplicate set — LG-517 only
// changes the cancelled case.
func TestHTTPCamt060ApplyLiveReplayStillDuplicate(t *testing.T) {
	srv := camt060TestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"

	doc := camt060HTTPDoc("camt060-http-canreg-3", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply: status=%d body=%v", code, body)
	}
	code, body := postCAMT060XML(t, applyURL, doc, "bank-ops")
	if code != http.StatusOK {
		t.Fatalf("replay live request: status=%d body=%v, want 200", code, body)
	}
	if body["duplicate"] != true {
		t.Errorf("replay body = %v, want duplicate true", body)
	}
}

// Fulfilment still refuses the cancelled request with 409 after a
// refused re-registration attempt: the failed re-apply neither
// revives the record nor clears its cancellation.
func TestHTTPCamt060ApplyCancelledFulfillStill409(t *testing.T) {
	srv, _ := camt060FulfillTestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	fulfillURL := srv.URL + "/exports/camt060/fulfill"
	cancelURL := srv.URL + "/exports/camt060/requests/"

	doc := camt060HTTPDoc("camt060-http-canreg-4", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply: status=%d body=%v", code, body)
	}
	if code, body := deleteCAMT060Request(t, cancelURL+"camt060-http-canreg-4", "bank-ops"); code != http.StatusOK {
		t.Fatalf("DELETE /exports/camt060/requests/camt060-http-canreg-4: status=%d body=%v, want 200", code, body)
	}
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusConflict {
		t.Fatalf("re-apply cancelled: status=%d body=%v, want 409", code, body)
	}

	code, body := postCAMT060Fulfill(t, fulfillURL, "camt060-http-canreg-4", "bank-ops")
	if code != http.StatusConflict {
		t.Fatalf("POST /exports/camt060/fulfill (cancelled): status=%d body=%v, want 409", code, body)
	}
	if errMsg, _ := body["error"].(string); !strings.Contains(errMsg, "already cancelled") {
		t.Errorf("error = %q, want it to name the cancelled request", errMsg)
	}
}

// The refused re-registration leaves the record in place: the
// list still shows the cancelled request with its original
// cancellation time, and the single GET agrees.
func TestHTTPCamt060ApplyCancelledListStillShowsRecord(t *testing.T) {
	srv := camt060TestServer(t)
	applyURL := srv.URL + "/exports/camt060/apply"
	cancelURL := srv.URL + "/exports/camt060/requests/"
	listURL := srv.URL + "/exports/camt060/requests"

	doc := camt060HTTPDoc("camt060-http-canreg-5", "DE89370400440532013000", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusOK {
		t.Fatalf("POST /exports/camt060/apply: status=%d body=%v", code, body)
	}
	code, cancelled := deleteCAMT060Request(t, cancelURL+"camt060-http-canreg-5", "bank-ops")
	if code != http.StatusOK {
		t.Fatalf("DELETE /exports/camt060/requests/camt060-http-canreg-5: status=%d body=%v, want 200", code, cancelled)
	}
	cancelledAt, _ := cancelled["cancelled_at"].(string)
	if cancelledAt == "" || cancelledAt == "0001-01-01T00:00:00Z" {
		t.Fatalf("cancelled cancelled_at = %v, want a timestamp", cancelled["cancelled_at"])
	}
	time.Sleep(5 * time.Millisecond)
	if code, body := postCAMT060XML(t, applyURL, doc, "bank-ops"); code != http.StatusConflict {
		t.Fatalf("re-apply cancelled: status=%d body=%v, want 409", code, body)
	}

	code, body, _ := getCAMT060List(t, listURL)
	if code != http.StatusOK {
		t.Fatalf("GET /exports/camt060/requests: status=%d body=%v, want 200", code, body)
	}
	reqs, ok := body["requests"].([]any)
	if !ok || len(reqs) != 1 {
		t.Fatalf("requests = %v, want 1 entry (the record is retained, never deleted)", body["requests"])
	}
	entry, _ := reqs[0].(map[string]any)
	if entry["msg_id"] != "camt060-http-canreg-5" {
		t.Errorf("list msg_id = %v, want camt060-http-canreg-5", entry["msg_id"])
	}
	if entry["cancelled_at"] != cancelledAt {
		t.Errorf("list cancelled_at = %v, want the original %v (re-apply did not revive it)", entry["cancelled_at"], cancelledAt)
	}

	code, single, _ := getCAMT060Request(t, cancelURL+"camt060-http-canreg-5")
	if code != http.StatusOK {
		t.Fatalf("GET cancelled: status=%d body=%v, want 200", code, single)
	}
	if single["cancelled_at"] != cancelledAt {
		t.Errorf("single-get cancelled_at = %v, want the original %v", single["cancelled_at"], cancelledAt)
	}
}
