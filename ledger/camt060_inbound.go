package ledger

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ISO 20022 camt.060.001.03 Account Reporting Request inbound
// processing (LG-510): the receiving half of the camt.060 family
// the ledger already speaks on the request side.
//
// ExportCAMT060 (LG-400) *asks* the account servicing institution
// to send a report: a camt.060.001.03 `AccountReportingRequest`
// naming the account by its registered IBAN and, when given, the
// reporting period. Until now the ledger had no inbound port for
// the same message — a customer's camt.060 asking *us* for a report
// had nowhere to land: the request could only be flipped through
// by hand, with no registration, no replay guard, and no audit
// trace.
//
// Structure (the export side's own wire shape, camt060.go):
//
//	Document (xmlns camt.060.001.03)
//	  AcctRptgReq
//	    GrpHdr: MsgId (the replay key), CreDtTm
//	    RptgReq: Id, Acct/Id/IBAN, RptgPrd/FrToDt
//	      (FrDtTm / ToDtTm, only when the window is given)
//
// Semantics, made explicit:
//
//   - The document names the account by IBAN only — never by the
//     internal account ID. The apply resolves it through the
//     registered-IBAN registry (the camt.057 inbound convention):
//     a well-formed IBAN no account registered is
//     ErrUnknownCAMT060Account, the export side's 404-class
//     sentinel — a report request about an account that does not
//     exist here is a client error, not an empty registration.
//   - Fail-closed on the window, along the export side: a lone
//     ToDtTm with no FrDtTm cannot be expressed in `FrToDt` and
//     is refused at parse time, as is an inverted window. A window
//     with only a start is open-ended and accepted.
//   - The apply registers the request and moves no money: no
//     journal rows, no version bump, no freeze/overdraft/limit/
//     period gate. What lands is the CAMT060ApplyResult (in-memory,
//     keyed by MsgId) plus one hash-chained
//     `camt060_request_received` audit event carrying the MsgId and
//     the window. Registering is not answering: no report is
//     generated here — the answer is FulfillCAMT060Request (LG-512),
//     which renders the requested window through ExportCAMT052 (a
//     camt.060 is answered with a 052 intraday report) and records
//     only the report's SHA-256 digest, length, and fulfillment
//     time, never the report text.
//   - Idempotency is the GrpHdr MsgId (the camt.026 replay
//     convention): re-applying the same document returns the
//     stored result with Duplicate set, no second audit event. A
//     MsgId reused for a different request (another IBAN, another
//     window, another RptgReq Id) is refused with
//     ErrCAMT060MsgIDConflict.
//
// The record is in-memory only, like camt026Reports: the
// hash-chained camt060_request_received audit events are the
// durable record.

// camt.060 inbound errors.
var (
	// ErrInvalidCAMT060 is returned by ParseCAMT060 when a
	// document is not a parseable camt.060.001.03 Account
	// Reporting Request: empty input, malformed XML, a missing
	// GrpHdr/MsgId or RptgReq/Id, a missing or malformed IBAN,
	// an unparseable CreDtTm or window bound, a lone ToDtTm with
	// no FrDtTm, or an inverted window. The HTTP layer maps it
	// to 400.
	ErrInvalidCAMT060 = errors.New("ledger: invalid camt.060 account reporting request")
	// ErrCAMT060MsgIDConflict is returned when a GrpHdr MsgId
	// already recorded names a different request (another IBAN,
	// another window, another RptgReq Id): one message ID names
	// one request. It is a 422-class error.
	ErrCAMT060MsgIDConflict = errors.New("ledger: camt.060 MsgId already applied to a different request")
	// ErrUnknownCAMT060Request is returned by
	// FulfillCAMT060Request when no request was ever applied
	// under the given GrpHdr MsgId: there is nothing to answer.
	// It is a 404-class error.
	ErrUnknownCAMT060Request = errors.New("ledger: unknown camt.060 request")
	// ErrCAMT060RequestFulfilled is returned by
	// CancelCAMT060Request when the request was already answered:
	// the fulfillment credential is already out the door, so the
	// cancellation is a conflict, not a quiet overwrite. It is a
	// 409-class error.
	ErrCAMT060RequestFulfilled = errors.New("ledger: camt.060 request already fulfilled")
	// ErrCAMT060RequestCancelled is returned by
	// FulfillCAMT060Request when the request was already
	// cancelled: the operator withdrew the ask, so there is
	// nothing left to answer. It is a 409-class error.
	ErrCAMT060RequestCancelled = errors.New("ledger: camt.060 request already cancelled")
	// ErrInvalidCAMT060RequestStatus is returned by
	// ListCAMT060RequestsByStatus when the status filter names
	// none of the three queue states: only "pending",
	// "fulfilled", and "cancelled" are accepted. The HTTP layer
	// maps it to 400.
	ErrInvalidCAMT060RequestStatus = errors.New("ledger: invalid camt.060 request status")
)

// CAMT060Request is the parsed customer-sent ISO 20022
// camt.060.001.03 Account Reporting Request: the message's own
// identity, the account it asks about (by IBAN), and the reporting
// period it asks for, when one is given.
type CAMT060Request struct {
	// MsgID is GrpHdr/MsgId: the audit trace and the replay key.
	MsgID string `json:"msg_id"`
	// RequestID is RptgReq/Id: the request's own identity. The
	// export side writes it equal to the MsgId; an inbound
	// document may carry a distinct one, so it is recorded
	// rather than assumed.
	RequestID string `json:"request_id"`
	// IBAN is RptgReq/Acct/Id/IBAN, normalized (the SetAccountIBAN
	// canonical form): the only account identifier the document
	// carries.
	IBAN string `json:"iban"`
	// HasWindow reports whether RptgPrd/FrToDt was given.
	// FromDate/ToDate are its bounds (half-open [FromDate,
	// ToDate), the camt.053 export convention); a window with
	// only a start is open-ended.
	HasWindow bool      `json:"has_window"`
	FromDate  time.Time `json:"from_date,omitempty"`
	ToDate    time.Time `json:"to_date,omitempty"`
	// CreatedAt is GrpHdr/CreDtTm, when the sender stated it.
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// CAMT060ApplyResult is the recorded outcome of one applied
// camt.060 request: what it asked for, which account it resolved
// to, and when it landed.
type CAMT060ApplyResult struct {
	// MsgID is the request's GrpHdr/MsgId.
	MsgID string `json:"msg_id"`
	// RequestID is the request's RptgReq/Id.
	RequestID string `json:"request_id,omitempty"`
	// Account is the resolved internal account ID: the account
	// whose registered IBAN the document named.
	Account AccountID `json:"account"`
	// IBAN is the normalized IBAN the document named.
	IBAN string `json:"iban"`
	// HasWindow, FromDate, and ToDate are the requested reporting
	// period, as parsed.
	HasWindow bool      `json:"has_window"`
	FromDate  time.Time `json:"from_date,omitempty"`
	ToDate    time.Time `json:"to_date,omitempty"`
	// Duplicate reports an idempotent replay: the same request
	// was applied before, so the stored result is returned and
	// nothing new was recorded — no new audit event.
	Duplicate bool `json:"duplicate"`
	// ReceivedAt is the receipt time of the first application.
	ReceivedAt time.Time `json:"received_at"`
	// FulfilledAt is the time the request was first answered by
	// FulfillCAMT060Request (LG-512); zero while unfulfilled.
	FulfilledAt time.Time `json:"fulfilled_at,omitempty"`
	// ReportSHA256 is the hex SHA-256 digest of the camt.052
	// report the fulfillment generated; empty while unfulfilled.
	// The record stores the digest only, never the report text —
	// the digest is the reproducible credential that the request
	// was answered with exactly that report.
	ReportSHA256 string `json:"report_sha256,omitempty"`
	// ReportLength is the byte length of the generated report;
	// zero while unfulfilled.
	ReportLength int `json:"report_length,omitempty"`
	// CancelledAt is the time the request was withdrawn by
	// CancelCAMT060Request (LG-515); zero while the request is
	// still waiting or was answered. A cancelled request is
	// retained, never deleted — the timestamp is the record of
	// the withdrawal, and a cancelled request can no longer be
	// fulfilled.
	CancelledAt time.Time `json:"cancelled_at,omitempty"`
}

// camt060inDocument is the wire shape ParseCAMT060 accepts:
// camt.060.001.03 AcctRptgReq. The namespace rides the Document
// element, so a document in the wrong schema version fails the
// unmarshal — the version gate is the namespace, not a string
// check (the camt.056 inbound convention, LG-414). Only the
// fields the apply reads are modelled; unknown elements are
// skipped.
type camt060inDocument struct {
	XMLName xml.Name             `xml:"urn:iso:std:iso:20022:tech:xsd:camt.060.001.03 Document"`
	Req     camt060inAcctRptgReq `xml:"AcctRptgReq"`
}

type camt060inAcctRptgReq struct {
	GrpHdr  camt060inGrpHdr  `xml:"GrpHdr"`
	RptgReq camt060inRptgReq `xml:"RptgReq"`
}

type camt060inGrpHdr struct {
	MsgID   string `xml:"MsgId"`
	CreDtTm string `xml:"CreDtTm"`
}

type camt060inRptgReq struct {
	ID      string            `xml:"Id"`
	Acct    camt060inAcct     `xml:"Acct"`
	RptgPrd *camt060inRptgPrd `xml:"RptgPrd"`
}

type camt060inAcct struct {
	ID camt060inAcctID `xml:"Id"`
}

type camt060inAcctID struct {
	IBAN string `xml:"IBAN"`
}

type camt060inRptgPrd struct {
	FrToDt camt060inFrToDt `xml:"FrToDt"`
}

type camt060inFrToDt struct {
	FrDtTm string `xml:"FrDtTm"`
	ToDtTm string `xml:"ToDtTm"`
}

// ParseCAMT060 parses a customer-sent ISO 20022 camt.060.001.03
// Account Reporting Request. It validates the document shape — the
// .001.03 namespace, well-formed XML, a GrpHdr/MsgId and a
// RptgReq/Id, a well-formed IBAN, and a window FrToDt can express
// — and refuses anything else fail-loud: a half-readable bank file
// must not partially apply. A lone ToDtTm with no FrDtTm is
// refused, like the export side (LG-400): FrToDt cannot express an
// open start, and the parser will not invent one.
func ParseCAMT060(data []byte) (*CAMT060Request, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, fmt.Errorf("%w: empty document", ErrInvalidCAMT060)
	}
	var doc camt060inDocument
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCAMT060, err)
	}
	msgID := strings.TrimSpace(doc.Req.GrpHdr.MsgID)
	if msgID == "" {
		return nil, fmt.Errorf("%w: missing GrpHdr/MsgId", ErrInvalidCAMT060)
	}
	reqID := strings.TrimSpace(doc.Req.RptgReq.ID)
	if reqID == "" {
		return nil, fmt.Errorf("%w: missing RptgReq/Id", ErrInvalidCAMT060)
	}
	iban := normalizeIBAN(strings.TrimSpace(doc.Req.RptgReq.Acct.ID.IBAN))
	if iban == "" {
		return nil, fmt.Errorf("%w: missing RptgReq/Acct/Id/IBAN", ErrInvalidCAMT060)
	}
	if !validIBAN(iban) {
		return nil, fmt.Errorf("%w: IBAN %q is not well-formed", ErrInvalidCAMT060, iban)
	}
	req := &CAMT060Request{
		MsgID:     msgID,
		RequestID: reqID,
		IBAN:      iban,
	}
	if cre := strings.TrimSpace(doc.Req.GrpHdr.CreDtTm); cre != "" {
		t, err := time.Parse(time.RFC3339, cre)
		if err != nil {
			return nil, fmt.Errorf("%w: unparseable GrpHdr/CreDtTm %q", ErrInvalidCAMT060, cre)
		}
		req.CreatedAt = t.UTC()
	}
	if prd := doc.Req.RptgReq.RptgPrd; prd != nil {
		fromStr := strings.TrimSpace(prd.FrToDt.FrDtTm)
		untilStr := strings.TrimSpace(prd.FrToDt.ToDtTm)
		if fromStr == "" && untilStr != "" {
			return nil, fmt.Errorf("%w: ToDtTm without FrDtTm cannot be expressed in FrToDt", ErrInvalidCAMT060)
		}
		if fromStr != "" {
			from, err := time.Parse(time.RFC3339, fromStr)
			if err != nil {
				return nil, fmt.Errorf("%w: unparseable RptgPrd/FrToDt/FrDtTm %q", ErrInvalidCAMT060, fromStr)
			}
			req.FromDate = from.UTC()
			req.HasWindow = true
		}
		if untilStr != "" {
			until, err := time.Parse(time.RFC3339, untilStr)
			if err != nil {
				return nil, fmt.Errorf("%w: unparseable RptgPrd/FrToDt/ToDtTm %q", ErrInvalidCAMT060, untilStr)
			}
			req.ToDate = until.UTC()
			req.HasWindow = true
		}
		if !req.FromDate.IsZero() && !req.ToDate.IsZero() && req.FromDate.After(req.ToDate) {
			return nil, fmt.Errorf("%w: from is after until", ErrInvalidCAMT060)
		}
	}
	return req, nil
}

// ApplyCAMT060Request applies a parsed customer camt.060.001.03
// Account Reporting Request: the inbound half of the camt.060
// family, the mirror of the operator-driven ExportCAMT060. The
// customer asks the ledger to send a report for the account the
// document names by IBAN; the ledger registers that ask and moves
// no money.
//
// Fail-closed: a well-formed IBAN no account registered is
// refused with ErrUnknownCAMT060Account (the export side's
// 404-class sentinel) — the request is about an account the ledger
// cannot identify. Registering is not answering: no report is
// generated, no ExportCAMT052/053/054 is triggered; the reply is
// the operator's to send, through FulfillCAMT060Request (LG-512).
//
// Idempotency is the GrpHdr MsgId: re-applying the same document
// returns the stored result with Duplicate set, no second audit
// event — unless the request was cancelled, in which case the
// re-apply is refused with ErrCAMT060RequestCancelled (LG-517):
// a cancelled request is never revived by re-registration, it
// re-registers only under a new MsgId. A MsgId reused for a
// different request is refused with ErrCAMT060MsgIDConflict.
//
// The record is in-memory only, like camt026Reports: the
// hash-chained camt060_request_received audit events are the
// durable record.
func (l *Ledger) ApplyCAMT060Request(req *CAMT060Request, actor string) (*CAMT060ApplyResult, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: nil request", ErrInvalidCAMT060)
	}
	if strings.TrimSpace(req.MsgID) == "" {
		return nil, fmt.Errorf("%w: missing GrpHdr/MsgId", ErrInvalidCAMT060)
	}
	iban := normalizeIBAN(strings.TrimSpace(req.IBAN))
	if actor == "" {
		actor = "ApplyCAMT060Request"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if rec, ok := l.camt060Requests[req.MsgID]; ok {
		// A cancelled request is refused before any field
		// comparison (LG-517): comparing the fields of a dead
		// record is meaningless, and a 200 Duplicate would tell
		// the operator the request is still alive and awaiting
		// fulfilment when Fulfill would refuse it with the same
		// sentinel. The record stays, never deleted, never
		// revived — a cancelled request re-registers only under
		// a new MsgId.
		if !rec.CancelledAt.IsZero() {
			return nil, fmt.Errorf("%w: MsgId %q", ErrCAMT060RequestCancelled, req.MsgID)
		}
		if rec.IBAN != iban || rec.RequestID != req.RequestID || rec.HasWindow != req.HasWindow || !rec.FromDate.Equal(req.FromDate) || !rec.ToDate.Equal(req.ToDate) {
			return nil, fmt.Errorf("%w: MsgId %q", ErrCAMT060MsgIDConflict, req.MsgID)
		}
		out := rec
		out.Duplicate = true
		return &out, nil
	}
	// Resolve the account through the registered-IBAN registry
	// (the camt.057 inbound convention): the document names the
	// account by IBAN only, never by the internal account ID.
	var account AccountID
	for acct, reg := range l.accountIBANs {
		if reg.IBAN == iban {
			account = acct
			break
		}
	}
	if account == "" {
		return nil, fmt.Errorf("%w: IBAN %q", ErrUnknownCAMT060Account, iban)
	}
	now := time.Now().UTC()
	result := CAMT060ApplyResult{
		MsgID:      req.MsgID,
		RequestID:  req.RequestID,
		Account:    account,
		IBAN:       iban,
		HasWindow:  req.HasWindow,
		FromDate:   req.FromDate,
		ToDate:     req.ToDate,
		ReceivedAt: now,
	}
	l.camt060Requests[req.MsgID] = result
	details := map[string]any{
		"msg_id":     req.MsgID,
		"request_id": req.RequestID,
		"account":    string(account),
		"iban":       iban,
		"has_window": req.HasWindow,
	}
	if req.HasWindow {
		if !req.FromDate.IsZero() {
			details["from_date"] = req.FromDate.Format(time.RFC3339)
		}
		if !req.ToDate.IsZero() {
			details["to_date"] = req.ToDate.Format(time.RFC3339)
		}
	}
	l.emitAudit(AuditEvent{
		Op:            "camt060_request_received",
		Actor:         actor,
		TraceID:       req.MsgID,
		VersionBefore: l.version,
		VersionAfter:  l.version,
		Accounts:      []AccountID{account},
		Details:       details,
	})
	out := result
	return &out, nil
}

// GetCAMT060Request returns the recorded camt.060 request for
// msgID, or false when no request was ever applied under it. The
// returned record is a copy — callers cannot mutate ledger state
// through it.
func (l *Ledger) GetCAMT060Request(msgID string) (CAMT060ApplyResult, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	rec, ok := l.camt060Requests[msgID]
	if !ok {
		return CAMT060ApplyResult{}, false
	}
	return rec, true
}

// camt060RequestStatus derives the queue state of one recorded
// camt.060 request (LG-516): "cancelled" when CancelledAt is
// set, "fulfilled" when the fulfillment credential — the report's
// SHA-256 digest — is present, "pending" while neither has
// happened (FulfilledAt zero and CancelledAt zero). The order is
// safe under the ledger invariants: Fulfill refuses a cancelled
// request (ErrCAMT060RequestCancelled) and Cancel refuses a
// fulfilled one (ErrCAMT060RequestFulfilled), so the two markers
// can never both be set; the digest is the fulfillment marker
// because a fulfilled record always carries one. This is the one
// place the three-state determination lives — the list filter,
// and any future state view, reads it from here.
func camt060RequestStatus(rec CAMT060ApplyResult) string {
	if !rec.CancelledAt.IsZero() {
		return "cancelled"
	}
	if rec.ReportSHA256 != "" {
		return "fulfilled"
	}
	return "pending"
}

// ListCAMT060RequestsByStatus returns the registered camt.060
// requests in one queue state (LG-516): the filtered half of the
// ListCAMT060Requests queue view, for an operator who wants only
// what is still waiting ("pending"), only what is already
// answered ("fulfilled"), or only what was withdrawn
// ("cancelled"). The state of each entry is
// camt060RequestStatus; the order is the list's — ReceivedAt
// ascending, MsgId tiebreak. An unknown status string is
// ErrInvalidCAMT060RequestStatus (400-class at the HTTP layer);
// the empty string is not a status — callers wanting the full
// list use ListCAMT060Requests.
func (l *Ledger) ListCAMT060RequestsByStatus(status string) ([]CAMT060ApplyResult, error) {
	switch status {
	case "pending", "fulfilled", "cancelled":
	default:
		return nil, fmt.Errorf("%w: %q (want pending, fulfilled, or cancelled)", ErrInvalidCAMT060RequestStatus, status)
	}
	all := l.ListCAMT060Requests()
	out := make([]CAMT060ApplyResult, 0, len(all))
	for _, rec := range all {
		if camt060RequestStatus(rec) == status {
			out = append(out, rec)
		}
	}
	return out, nil
}

// ListCAMT060RequestsByAccount returns the registered camt.060
// requests against one account IBAN (LG-519): the customer-view
// half of the ListCAMT060Requests queue view, for an operator
// who wants one customer's requests without pulling the whole
// table and filtering client-side. The query value is normalized
// with normalizeIBAN (spaces stripped, uppercased) before it is
// compared with the record IBANs — the registry stores the
// normalized form, so a lowercase or space-grouped query still
// hits. The filter is by IBAN only, never by the internal
// AccountID: the operator side knows the IBAN, not the ledger's
// internal account. An IBAN no request named answers an empty
// slice, not an error — a filter value is not an enum
// (LG-516's 400 is only for illegal enum values). The order is
// the list's — ReceivedAt ascending, MsgId tiebreak.
func (l *Ledger) ListCAMT060RequestsByAccount(iban string) []CAMT060ApplyResult {
	norm := normalizeIBAN(iban)
	all := l.ListCAMT060Requests()
	out := make([]CAMT060ApplyResult, 0, len(all))
	for _, rec := range all {
		if rec.IBAN == norm {
			out = append(out, rec)
		}
	}
	return out
}

// ListCAMT060RequestsByReceivedWindow returns the registered
// camt.060 requests received inside the half-open window [from,
// to) (LG-521): the time-view half of the ListCAMT060Requests
// queue view, for an operator who wants only the requests that
// landed in one reconciliation window — a day's intake, say —
// without pulling the whole table and filtering client-side. The
// window is over ReceivedAt, the registration receipt time, never
// over the request's inner report window FromDate/ToDate (the
// period the customer asked to be reported on, a different
// question). A zero endpoint means no bound on that side, so a
// lone from is "since then" and a lone to is "before then"; both
// zero is the full list. The order is the list's — ReceivedAt
// ascending, MsgId tiebreak.
func (l *Ledger) ListCAMT060RequestsByReceivedWindow(from, to time.Time) []CAMT060ApplyResult {
	all := l.ListCAMT060Requests()
	out := make([]CAMT060ApplyResult, 0, len(all))
	for _, rec := range all {
		if !from.IsZero() && rec.ReceivedAt.Before(from) {
			continue
		}
		if !to.IsZero() && !rec.ReceivedAt.Before(to) {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// ListCAMT060RequestsByReportWindow returns the registered
// camt.060 requests whose requested reporting period intersects
// the query window [from, to) (LG-523): the period-view half of
// the ListCAMT060Requests queue view, for an operator who wants
// only the requests asking for a given statement period —
// "everyone who asked for December" — without pulling the whole
// table and filtering client-side. The window is over the
// request's inner report window FromDate/ToDate (the period the
// customer asked to be reported on), never over ReceivedAt (the
// registration receipt time, LG-521's dimension) — the two are
// orthogonal filters on the same list. Overlap is the half-open
// interval intersection: the later of the two starts must be
// strictly before the earlier of the two ends, so a request
// ending where the query starts, or starting where it ends,
// does not match. A zero query endpoint means no bound on that
// side; a ToDate of zero is an open-ended request (+inf), so a
// lone from matches every request still open past it. A request
// with no window (HasWindow=false) never matches — it asked for
// no reporting period. An empty query window (from == to) matches
// nothing: the intersection with an empty interval is empty,
// even for a request spanning the instant. The order is the
// list's — ReceivedAt ascending, MsgId tiebreak.
func (l *Ledger) ListCAMT060RequestsByReportWindow(from, to time.Time) []CAMT060ApplyResult {
	all := l.ListCAMT060Requests()
	out := make([]CAMT060ApplyResult, 0, len(all))
	for _, rec := range all {
		if !rec.HasWindow {
			continue
		}
		// The intersection starts at the later of the two
		// starts and ends at the earlier of the two ends; a
		// zero ToDate is +inf (open-ended request) and a zero
		// query end is +inf (unbounded query).
		lower := rec.FromDate
		if !from.IsZero() && from.After(lower) {
			lower = from
		}
		hasUpper := false
		var upper time.Time
		if !rec.ToDate.IsZero() {
			upper, hasUpper = rec.ToDate, true
		}
		if !to.IsZero() && (!hasUpper || to.Before(upper)) {
			upper, hasUpper = to, true
		}
		if hasUpper && !lower.Before(upper) {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// ListCAMT060RequestsByHasWindow returns the registered
// camt.060 requests that did (has=true) or did not (has=false)
// ask for a reporting period (LG-525): the window-presence half
// of the ListCAMT060Requests queue view, for an operator who
// wants only the bare requests — the ones LG-523's report-window
// filter silently excludes — or only the requests carrying a
// period, without pulling the whole table and filtering
// client-side on has_window. The test is the record's HasWindow
// flag (LG-510's parse: RptgPrd/FrToDt given means true), never
// a re-derivation from FromDate/ToDate here. The order is the
// list's — ReceivedAt ascending, MsgId tiebreak.
func (l *Ledger) ListCAMT060RequestsByHasWindow(has bool) []CAMT060ApplyResult {
	all := l.ListCAMT060Requests()
	out := make([]CAMT060ApplyResult, 0, len(all))
	for _, rec := range all {
		if rec.HasWindow == has {
			out = append(out, rec)
		}
	}
	return out
}

// ListCAMT060RequestsByRequestID returns the registered camt.060
// requests carrying one RptgReq/Id (LG-527): the customer-identity
// half of the ListCAMT060Requests queue view, for an operator
// whose customer quotes only their own request identifier — which
// an inbound document may set distinct from its GrpHdr MsgId
// (LG-510 records it rather than assuming equality) — without
// pulling the whole table and filtering client-side. The registry
// is keyed by MsgId and puts no uniqueness constraint on
// RequestID, so one RequestID can name several registered
// requests and this is a list filter, never a single get (the
// MsgId single get is GetCAMT060Request, LG-514). The comparison
// is exact and case-sensitive — no prefix or substring matching,
// the GetCAMT060Request convention — against the stored value,
// which the parser already TrimSpace'd; callers trim the query
// the same way. A RequestID no request carried answers an empty
// slice, not an error — a filter value is not an enum (LG-516's
// 400 is only for illegal enum values). The order is the list's —
// ReceivedAt ascending, MsgId tiebreak.
func (l *Ledger) ListCAMT060RequestsByRequestID(requestID string) []CAMT060ApplyResult {
	all := l.ListCAMT060Requests()
	out := make([]CAMT060ApplyResult, 0, len(all))
	for _, rec := range all {
		if rec.RequestID == requestID {
			out = append(out, rec)
		}
	}
	return out
}

// ListCAMT060Requests returns every registered camt.060 request
// (LG-513): the operator's queue view over the registry
// ApplyCAMT060Request fills and FulfillCAMT060Request answers —
// the single-MsgId GetCAMT060Request cannot show what is still
// waiting. Entries are value copies, in ReceivedAt ascending order
// (the MsgId breaks a tie, so the order is deterministic even when
// two requests land in the same instant). A fulfilled entry carries
// its fulfillment credential — FulfilledAt, the report's SHA-256
// digest, and its length — an unfulfilled one leaves them empty;
// the record stores the digest only, never the report text, so the
// list exposes no report content. A cancelled entry (LG-515)
// carries its CancelledAt timestamp, so the operator can tell a
// withdrawn request from one still waiting. The list is a read-only view:
// no pagination in this view — callers wanting a row cap use
// ListCAMT060RequestsLimited (LG-518), callers wanting a page
// use ListCAMT060RequestsPaged (LG-520) — and no new write entry point.
func (l *Ledger) ListCAMT060Requests() []CAMT060ApplyResult {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]CAMT060ApplyResult, 0, len(l.camt060Requests))
	for _, rec := range l.camt060Requests {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ReceivedAt.Equal(out[j].ReceivedAt) {
			return out[i].MsgID < out[j].MsgID
		}
		return out[i].ReceivedAt.Before(out[j].ReceivedAt)
	})
	return out
}

// ListCAMT060RequestsLimited returns the ListCAMT060Requests queue
// view capped at limit rows (LG-518): the first limit entries in
// the list's order — ReceivedAt ascending, MsgId tiebreak — so an
// operator paging a large backlog sees the oldest waiting requests
// first. A limit <= 0 means no cap (the ListScheduleRuns
// convention), returning the full list; a limit larger than the
// registry returns the whole list, never a padded one. The
// returned slice is the list's own fresh copy, so truncating it
// cannot touch the registry.
func (l *Ledger) ListCAMT060RequestsLimited(limit int) []CAMT060ApplyResult {
	all := l.ListCAMT060Requests()
	if limit <= 0 || limit >= len(all) {
		return all
	}
	return all[:limit]
}

// ListCAMT060RequestsPaged returns a page of the
// ListCAMT060Requests queue view (LG-520): the offset is skipped
// first, then the result is capped at limit rows — so
// (limit=10, offset=20) is the third page of ten, in the list's
// order (ReceivedAt ascending, MsgId tiebreak). An offset <= 0
// means no skip; an offset at or past the registry returns an
// empty slice, not an error — a page past the end is empty, not
// illegal. A limit <= 0 means no cap (the
// ListCAMT060RequestsLimited convention). The returned slice is
// the list's own fresh copy, so skipping and truncating it cannot
// touch the registry.
func (l *Ledger) ListCAMT060RequestsPaged(limit, offset int) []CAMT060ApplyResult {
	all := l.ListCAMT060Requests()
	if offset > 0 {
		if offset >= len(all) {
			return []CAMT060ApplyResult{}
		}
		all = all[offset:]
	}
	if limit <= 0 || limit >= len(all) {
		return all
	}
	return all[:limit]
}

// CancelCAMT060Request withdraws a registered customer camt.060
// Account Reporting Request (LG-515): the operator's answer to a
// request that is no longer wanted — the customer withdrew the
// ask, or the operator spotted a wrong window before answering.
// The request is looked up by its GrpHdr MsgId — an unknown MsgId
// is ErrUnknownCAMT060Request (404-class), the same sentinel
// Fulfill uses. A request already answered cannot be cancelled:
// its fulfillment credential is already out the door, so the
// refusal is ErrCAMT060RequestFulfilled (409-class).
//
// The record is retained, NOT deleted: CancelledAt is stamped on
// the stored record, so the single get and the list keep showing
// the request with its cancellation, and the hash-chained
// camt060_request_cancelled audit event (MsgId, RequestID) is the
// durable record of the withdrawal. A cancelled request can no
// longer be fulfilled (FulfillCAMT060Request refuses it with
// ErrCAMT060RequestCancelled). Re-cancelling is idempotent — the
// stored record comes back with the original cancellation time
// and no second audit event — the apply/fulfill replay
// convention. Cancelling moves no money and bumps no version.
func (l *Ledger) CancelCAMT060Request(msgID, actor string) (*CAMT060ApplyResult, error) {
	if strings.TrimSpace(msgID) == "" {
		return nil, fmt.Errorf("%w: missing GrpHdr/MsgId", ErrUnknownCAMT060Request)
	}
	if actor == "" {
		actor = "CancelCAMT060Request"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.camt060Requests[msgID]
	if !ok {
		return nil, fmt.Errorf("%w: MsgId %q", ErrUnknownCAMT060Request, msgID)
	}
	if rec.ReportSHA256 != "" {
		return nil, fmt.Errorf("%w: MsgId %q", ErrCAMT060RequestFulfilled, msgID)
	}
	if !rec.CancelledAt.IsZero() {
		out := rec
		return &out, nil
	}
	now := time.Now().UTC()
	rec.CancelledAt = now
	l.camt060Requests[msgID] = rec
	l.emitAudit(AuditEvent{
		Op:            "camt060_request_cancelled",
		Actor:         actor,
		TraceID:       msgID,
		VersionBefore: l.version,
		VersionAfter:  l.version,
		Accounts:      []AccountID{rec.Account},
		Details: map[string]any{
			"msg_id":       msgID,
			"request_id":   rec.RequestID,
			"account":      string(rec.Account),
			"cancelled_at": now.Format(time.RFC3339),
		},
	})
	out := rec
	return &out, nil
}

// CAMT060FulfillResult is the recorded outcome of answering one
// registered camt.060 request: the request it answers, the report
// credential (SHA-256 digest + length + fulfillment time), and
// whether this call generated the report or replayed the stored
// credential. Report carries the freshly generated camt.052 bytes
// on the first fulfillment only — it is nil on replay, because the
// report text is never persisted: the journal moves, so a
// regenerated report would describe a different journal state than
// the one that was answered with, and the stored digest is the only
// reproducible credential that the request was answered with
// exactly that report.
type CAMT060FulfillResult struct {
	// MsgID is the request's GrpHdr/MsgId.
	MsgID string `json:"msg_id"`
	// RequestID is the request's RptgReq/Id.
	RequestID string `json:"request_id,omitempty"`
	// Account is the resolved internal account ID.
	Account AccountID `json:"account"`
	// IBAN is the normalized IBAN the document named.
	IBAN string `json:"iban"`
	// HasWindow, FromDate, and ToDate are the requested reporting
	// period, as parsed.
	HasWindow bool      `json:"has_window"`
	FromDate  time.Time `json:"from_date,omitempty"`
	ToDate    time.Time `json:"to_date,omitempty"`
	// Duplicate reports an idempotent replay: the request was
	// already fulfilled, so the stored credential is returned and
	// nothing is regenerated — no second report, no second audit
	// event.
	Duplicate bool `json:"duplicate"`
	// FulfilledAt is the time the report was first generated.
	FulfilledAt time.Time `json:"fulfilled_at"`
	// ReportSHA256 is the hex SHA-256 digest of the generated
	// camt.052 report.
	ReportSHA256 string `json:"report_sha256"`
	// ReportLength is the byte length of the generated report.
	ReportLength int `json:"report_length"`
	// Report is the generated camt.052 document, present only on
	// the first fulfillment. It is excluded from JSON: the HTTP
	// layer answers with the credential record, and the report
	// text itself is never stored.
	Report []byte `json:"-"`
}

// FulfillCAMT060Request answers a registered customer camt.060
// Account Reporting Request (LG-512): the answering half of the
// camt.060 family, the mirror of ApplyCAMT060Request's registration.
// The request is looked up by its GrpHdr MsgId — an unknown MsgId
// is ErrUnknownCAMT060Request (404-class): there is nothing to
// answer. The answer is always a camt.052 intraday report
// (ExportCAMT052): a camt.060 names no report type, and the 052 is
// the standing answer for a reporting request; 053/054 are never
// substituted.
//
// Window semantics, decided here (the backlog item leaves the
// unbounded default to this round): the requested window is used
// as-is when given — Since is FrDtTm, Until is ToDtTm. A window
// with only a start is open-ended, so Until is now. A request with
// no window is unbounded: Since is the Unix epoch (the whole
// history the ledger holds) and Until is now. A window whose start
// is not before now cannot produce a report yet and fails with the
// export's validation error.
//
// The first fulfillment generates the report, records its SHA-256
// digest + length + fulfillment time in the stored record, and
// writes one hash-chained `camt060_request_fulfilled` audit event
// carrying the MsgId, RequestID, and digest. It moves no money: no
// journal rows, no version bump. Replaying the same MsgId returns
// the stored credential with Duplicate set — the report is not
// regenerated, because the journal has moved since and a fresh
// report would not be the report that was answered with. The record
// stores the digest only, never the report text. A concurrent
// second fulfiller loses the same way: only one generation and one
// audit event per MsgId. A cancelled request is refused with
// ErrCAMT060RequestCancelled (LG-515): the operator withdrew the
// ask, so there is nothing left to answer.
func (l *Ledger) FulfillCAMT060Request(msgID, actor string) (*CAMT060FulfillResult, error) {
	if strings.TrimSpace(msgID) == "" {
		return nil, fmt.Errorf("%w: missing GrpHdr/MsgId", ErrUnknownCAMT060Request)
	}
	if actor == "" {
		actor = "FulfillCAMT060Request"
	}
	l.mu.RLock()
	rec, ok := l.camt060Requests[msgID]
	l.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: MsgId %q", ErrUnknownCAMT060Request, msgID)
	}
	if rec.ReportSHA256 != "" {
		return fulfillResultFromRecord(rec, true), nil
	}
	if !rec.CancelledAt.IsZero() {
		return nil, fmt.Errorf("%w: MsgId %q", ErrCAMT060RequestCancelled, msgID)
	}
	// The window, with the unbounded defaults: a request with no
	// window asks for the whole history the ledger holds, and an
	// open-ended window runs to now.
	since := time.Unix(0, 0).UTC()
	if rec.HasWindow && !rec.FromDate.IsZero() {
		since = rec.FromDate
	}
	until := time.Now().UTC()
	if rec.HasWindow && !rec.ToDate.IsZero() {
		until = rec.ToDate
	}
	// ExportCAMT052 takes the read lock itself, so the generation
	// runs outside the write lock held for the store below.
	doc, err := l.ExportCAMT052(CAMT052ReportOptions{
		Account: rec.Account,
		RptID:   "camt052-fulfill-" + msgID,
		Since:   since,
		Until:   until,
	})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(doc)
	digest := hex.EncodeToString(sum[:])
	now := time.Now().UTC()
	l.mu.Lock()
	defer l.mu.Unlock()
	// A concurrent fulfiller may have won the race while this
	// report was being generated: the stored credential wins,
	// and this generation is discarded — one generation and one
	// audit event per MsgId.
	if cur, ok := l.camt060Requests[msgID]; ok && cur.ReportSHA256 != "" {
		return fulfillResultFromRecord(cur, true), nil
	}
	// A concurrent canceller may have won the same race: the
	// withdrawal wins too, and this generation is discarded —
	// fulfilling must not clobber CancelledAt with the stale
	// pre-cancel copy.
	if cur, ok := l.camt060Requests[msgID]; ok && !cur.CancelledAt.IsZero() {
		return nil, fmt.Errorf("%w: MsgId %q", ErrCAMT060RequestCancelled, msgID)
	}
	rec.FulfilledAt = now
	rec.ReportSHA256 = digest
	rec.ReportLength = len(doc)
	l.camt060Requests[msgID] = rec
	l.emitAudit(AuditEvent{
		Op:            "camt060_request_fulfilled",
		Actor:         actor,
		TraceID:       msgID,
		VersionBefore: l.version,
		VersionAfter:  l.version,
		Accounts:      []AccountID{rec.Account},
		Details: map[string]any{
			"msg_id":        msgID,
			"request_id":    rec.RequestID,
			"account":       string(rec.Account),
			"report_sha256": digest,
			"report_length": len(doc),
			"fulfilled_at":  now.Format(time.RFC3339),
		},
	})
	out := fulfillResultFromRecord(rec, false)
	out.Report = doc
	return out, nil
}

// fulfillResultFromRecord renders the stored fulfillment record as
// the fulfill result: the report bytes ride along only when the
// caller generated them (duplicate is false).
func fulfillResultFromRecord(rec CAMT060ApplyResult, duplicate bool) *CAMT060FulfillResult {
	return &CAMT060FulfillResult{
		MsgID:        rec.MsgID,
		RequestID:    rec.RequestID,
		Account:      rec.Account,
		IBAN:         rec.IBAN,
		HasWindow:    rec.HasWindow,
		FromDate:     rec.FromDate,
		ToDate:       rec.ToDate,
		Duplicate:    duplicate,
		FulfilledAt:  rec.FulfilledAt,
		ReportSHA256: rec.ReportSHA256,
		ReportLength: rec.ReportLength,
	}
}
