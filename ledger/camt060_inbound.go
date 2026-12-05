package ledger

import (
	"encoding/xml"
	"errors"
	"fmt"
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
//     generated here — the reply still goes through the existing
//     ExportCAMT052/053/054, triggered by the operator.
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
// the operator's to send.
//
// Idempotency is the GrpHdr MsgId: re-applying the same document
// returns the stored result with Duplicate set, no second audit
// event. A MsgId reused for a different request is refused with
// ErrCAMT060MsgIDConflict.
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
