package ledger

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// camt060Fixture builds a ledger with alice's IBAN registered and an
// audit log attached, so the inbound audit marker can be asserted
// precisely (the camt026Fixture convention).
func camt060Fixture(t *testing.T) (*Ledger, *AuditLog) {
	t.Helper()
	al := mustAuditLog(t)
	l := New(WithAuditLog(al))
	mustSetIBAN(t, l, "alice", testIBANDE, testBICDE)
	return l, al
}

// camt060InboundDoc renders a camt.060.001.03 Account Reporting
// Request: GrpHdr/MsgId msgID, RptgReq/Id reqID, the IBAN, and the
// reporting window when from/until are given (RFC 3339, "" omits).
func camt060InboundDoc(msgID, reqID, iban, from, until string) string {
	var sb strings.Builder
	sb.WriteString(`<Document xmlns="urn:iso:std:iso:20022:tech:xsd:camt.060.001.03">`)
	sb.WriteString(`<AcctRptgReq><GrpHdr><MsgId>` + msgID + `</MsgId>`)
	sb.WriteString(`<CreDtTm>2026-12-05T10:00:00Z</CreDtTm></GrpHdr>`)
	sb.WriteString(`<RptgReq><Id>` + reqID + `</Id>`)
	sb.WriteString(`<Acct><Id><IBAN>` + iban + `</IBAN></Id></Acct>`)
	if from != "" || until != "" {
		sb.WriteString(`<RptgPrd><FrToDt>`)
		if from != "" {
			sb.WriteString(`<FrDtTm>` + from + `</FrDtTm>`)
		}
		if until != "" {
			sb.WriteString(`<ToDtTm>` + until + `</ToDtTm>`)
		}
		sb.WriteString(`</FrToDt></RptgPrd>`)
	}
	sb.WriteString(`</RptgReq></AcctRptgReq></Document>`)
	return sb.String()
}

func TestParseCAMT060AcceptsWindowed(t *testing.T) {
	// A spaced, lowercase IBAN normalizes to the registry form.
	doc := camt060InboundDoc("camt060-in-1", "camt060-in-1", "de89 3704 0044 0532 0130 00", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	req, err := ParseCAMT060([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if req.MsgID != "camt060-in-1" || req.RequestID != "camt060-in-1" {
		t.Errorf("ids = %q/%q, want camt060-in-1/camt060-in-1", req.MsgID, req.RequestID)
	}
	if req.IBAN != testIBANDE {
		t.Errorf("IBAN = %q, want %q (normalized)", req.IBAN, testIBANDE)
	}
	if !req.HasWindow {
		t.Error("HasWindow = false, want true")
	}
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); !req.FromDate.Equal(want) {
		t.Errorf("FromDate = %v, want %v", req.FromDate, want)
	}
	if want := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC); !req.ToDate.Equal(want) {
		t.Errorf("ToDate = %v, want %v", req.ToDate, want)
	}
	if want := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC); !req.CreatedAt.Equal(want) {
		t.Errorf("CreatedAt = %v, want %v", req.CreatedAt, want)
	}
}

func TestParseCAMT060AcceptsWindowless(t *testing.T) {
	doc := camt060InboundDoc("camt060-in-2", "camt060-in-2", testIBANDE, "", "")
	req, err := ParseCAMT060([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if req.HasWindow || !req.FromDate.IsZero() || !req.ToDate.IsZero() {
		t.Errorf("windowless request carries a window: %+v", req)
	}
}

func TestParseCAMT060AcceptsOpenEndedWindow(t *testing.T) {
	doc := camt060InboundDoc("camt060-in-3", "camt060-in-3", testIBANDE, "2026-12-01T00:00:00Z", "")
	req, err := ParseCAMT060([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if !req.HasWindow || req.FromDate.IsZero() || !req.ToDate.IsZero() {
		t.Errorf("open-ended window = %+v, want from-only", req)
	}
}

func TestParseCAMT060Validation(t *testing.T) {
	cases := map[string]string{
		"empty document":       "",
		"malformed XML":        `<Document><broken`,
		"wrong namespace":      strings.Replace(camt060InboundDoc("m", "m", testIBANDE, "", ""), "camt.060.001.03", "camt.060.001.04", 1),
		"missing MsgId":        camt060InboundDoc("", "m", testIBANDE, "", ""),
		"missing RptgReq Id":   camt060InboundDoc("m", "", testIBANDE, "", ""),
		"missing IBAN":         camt060InboundDoc("m", "m", "", "", ""),
		"bad IBAN check digit": camt060InboundDoc("m", "m", "DE89370400440532013001", "", ""),
		"short IBAN":           camt060InboundDoc("m", "m", "NOTANIBAN", "", ""),
		"lone ToDtTm":          camt060InboundDoc("m", "m", testIBANDE, "", "2026-12-02T00:00:00Z"),
		"inverted window":      camt060InboundDoc("m", "m", testIBANDE, "2026-12-02T00:00:00Z", "2026-12-01T00:00:00Z"),
		"unparseable FrDtTm":   camt060InboundDoc("m", "m", testIBANDE, "not-a-date", ""),
	}
	for name, doc := range cases {
		if _, err := ParseCAMT060([]byte(doc)); !errors.Is(err, ErrInvalidCAMT060) {
			t.Errorf("%s: err = %v, want ErrInvalidCAMT060", name, err)
		}
	}
	// An unparseable CreDtTm is refused the same way.
	doc := strings.Replace(camt060InboundDoc("m", "m", testIBANDE, "", ""), "2026-12-05T10:00:00Z", "not-a-date", 1)
	if _, err := ParseCAMT060([]byte(doc)); !errors.Is(err, ErrInvalidCAMT060) {
		t.Errorf("unparseable CreDtTm: err = %v, want ErrInvalidCAMT060", err)
	}
}

func TestApplyCAMT060Request(t *testing.T) {
	l, al := camt060Fixture(t)
	before := l.version
	doc := camt060InboundDoc("camt060-in-10", "camt060-in-10", testIBANDE, "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	req, err := ParseCAMT060([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	res, err := l.ApplyCAMT060Request(req, "bank-ops")
	if err != nil {
		t.Fatal(err)
	}
	if res.Account != "alice" || res.IBAN != testIBANDE {
		t.Errorf("resolved = %v/%q, want alice/%s", res.Account, res.IBAN, testIBANDE)
	}
	if res.Duplicate {
		t.Error("first apply must not be a duplicate")
	}
	if res.ReceivedAt.IsZero() {
		t.Error("ReceivedAt is zero")
	}
	// The apply registers state and moves no money: no version
	// bump, no journal rows.
	if l.version != before {
		t.Errorf("version = %d, want %d (apply must not bump the version)", l.version, before)
	}
	if len(l.Entries()) != 0 {
		t.Errorf("entries = %d, want 0 (apply must book nothing)", len(l.Entries()))
	}
	// The request is queryable under its MsgId.
	got, ok := l.GetCAMT060Request("camt060-in-10")
	if !ok {
		t.Fatal("GetCAMT060Request missed the applied request")
	}
	if got.Account != "alice" || !got.FromDate.Equal(req.FromDate) {
		t.Errorf("stored = %+v, want alice with the parsed window", got)
	}
	if _, ok := l.GetCAMT060Request("no-such-msg"); ok {
		t.Error("GetCAMT060Request must miss an unknown MsgId")
	}
	// The audit marker is precise: the MsgId and the window ride
	// the event details.
	ev := findOp(readAuditOps(t, al), "camt060_request_received")
	if ev == nil {
		t.Fatal("no camt060_request_received audit event")
	}
	if ev.Details["msg_id"] != "camt060-in-10" {
		t.Errorf("audit msg_id = %v, want camt060-in-10", ev.Details["msg_id"])
	}
	if ev.Details["from_date"] != "2026-12-01T00:00:00Z" || ev.Details["to_date"] != "2026-12-02T00:00:00Z" {
		t.Errorf("audit window = %v/%v, want 2026-12-01T00:00:00Z/2026-12-02T00:00:00Z", ev.Details["from_date"], ev.Details["to_date"])
	}
	if ev.Actor != "bank-ops" {
		t.Errorf("audit actor = %q, want bank-ops", ev.Actor)
	}
}

func TestApplyCAMT060RequestDuplicate(t *testing.T) {
	l, al := camt060Fixture(t)
	doc := camt060InboundDoc("camt060-in-11", "camt060-in-11", testIBANDE, "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	req, err := ParseCAMT060([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ApplyCAMT060Request(req, "bank-ops"); err != nil {
		t.Fatal(err)
	}
	second, err := l.ApplyCAMT060Request(req, "bank-ops")
	if err != nil {
		t.Fatal(err)
	}
	if !second.Duplicate {
		t.Error("replay must return Duplicate")
	}
	if second.ReceivedAt != firstReceived(t, l, "camt060-in-11") {
		t.Error("replay must return the stored receipt time")
	}
	if countOp(readAuditOps(t, al), "camt060_request_received") != 1 {
		t.Errorf("audit events = %d, want 1 (replay writes no second event)", countOp(readAuditOps(t, al), "camt060_request_received"))
	}
}

// firstReceived reads the stored receipt time back through the
// query path, so the duplicate test asserts against the record
// rather than a local variable.
func firstReceived(t *testing.T, l *Ledger, msgID string) time.Time {
	t.Helper()
	rec, ok := l.GetCAMT060Request(msgID)
	if !ok {
		t.Fatalf("GetCAMT060Request(%q) missed", msgID)
	}
	return rec.ReceivedAt
}

func TestApplyCAMT060RequestUnknownAccount(t *testing.T) {
	l, _ := camt060Fixture(t)
	// GB29NWBK60161331926819 is well-formed but no account
	// registered it here: the request is about an account the
	// ledger cannot identify.
	doc := camt060InboundDoc("camt060-in-12", "camt060-in-12", testIBANGB, "", "")
	req, err := ParseCAMT060([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ApplyCAMT060Request(req, "bank-ops"); !errors.Is(err, ErrUnknownCAMT060Account) {
		t.Errorf("err = %v, want ErrUnknownCAMT060Account", err)
	}
	if _, ok := l.GetCAMT060Request("camt060-in-12"); ok {
		t.Error("a refused request must leave no record")
	}
}

func TestApplyCAMT060RequestMsgIDConflict(t *testing.T) {
	l, _ := camt060Fixture(t)
	first := camt060InboundDoc("camt060-in-13", "camt060-in-13", testIBANDE, "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	req, err := ParseCAMT060([]byte(first))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ApplyCAMT060Request(req, "bank-ops"); err != nil {
		t.Fatal(err)
	}
	// The same MsgId for a different window is a conflict, not a
	// second registration.
	other := camt060InboundDoc("camt060-in-13", "camt060-in-13", testIBANDE, "2026-12-03T00:00:00Z", "2026-12-04T00:00:00Z")
	req2, err := ParseCAMT060([]byte(other))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ApplyCAMT060Request(req2, "bank-ops"); !errors.Is(err, ErrCAMT060MsgIDConflict) {
		t.Errorf("err = %v, want ErrCAMT060MsgIDConflict", err)
	}
	// The stored record is still the first request.
	got, _ := l.GetCAMT060Request("camt060-in-13")
	if !got.FromDate.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("stored window moved to %+v after the conflict", got)
	}
}

func TestApplyCAMT060RequestLeavesExportIntact(t *testing.T) {
	l, _ := camt060Fixture(t)
	doc := camt060InboundDoc("camt060-in-14", "camt060-in-14", testIBANDE, "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	req, err := ParseCAMT060([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ApplyCAMT060Request(req, "bank-ops"); err != nil {
		t.Fatal(err)
	}
	// The inbound half leaves the outbound half alone: the export
	// still renders the same deterministic request, and the
	// registration is not an answer — no report is generated.
	out, err := l.ExportCAMT060(CAMT060ExportOptions{Account: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "<IBAN>"+testIBANDE+"</IBAN>") {
		t.Errorf("export lost the IBAN after apply, body:\n%s", out)
	}
}
