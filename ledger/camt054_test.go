package ledger

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// camt054DocOn returns the shared CAMT054 fixture with its hardcoded booking
// date (2026-10-21) rewritten to the given date. The triple-match window is
// ±24h around each candidate's creation time, so a fixed fixture date goes
// stale and deterministically fails the suite a day later.
func camt054DocOn(date string) string {
	return strings.ReplaceAll(testCAMT054Doc, "2026-10-21", date)
}

// camt054DocDated is camt054DocOn for today: the fixture the suite's
// match-window assertions are written against.
func camt054DocDated() string {
	return camt054DocOn(time.Now().UTC().Format("2006-01-02"))
}

const testCAMT054Doc = `<?xml version="1.0" encoding="UTF-8"?>
<Document xmlns="urn:iso:std:iso:20022:tech:xsd:camt.054.001.08">
  <BkToCstmrDbtCdtNtfctn>
    <GrpHdr>
      <MsgId>MSG-CAMT054-001</MsgId>
      <CreDtTm>2026-10-21T10:00:00Z</CreDtTm>
    </GrpHdr>
    <Ntfctn>
      <Id>NTF-2026-10-21-A</Id>
      <Acct><Id><IBAN>acct-notify</IBAN></Id></Acct>
      <Ntry>
        <Amt Ccy="USD">500.00</Amt>
        <CdtDbtInd>CRDT</CdtDbtInd>
        <BookgDt><DtTm>2026-10-21T09:30:00Z</DtTm></BookgDt>
        <NtryDtls>
          <TxDtls>
            <Refs><EndToEndId>xfer-camt054-1</EndToEndId></Refs>
            <RmtInf><Ustrd>vendor payment</Ustrd></RmtInf>
          </TxDtls>
        </NtryDtls>
      </Ntry>
      <Ntry>
        <Amt Ccy="USD">75.25</Amt>
        <CdtDbtInd>DBIT</CdtDbtInd>
        <BookgDt><Dt>2026-10-21</Dt></BookgDt>
        <NtryDtls>
          <TxDtls>
            <Refs><EndToEndId>no-such-transfer</EndToEndId></Refs>
          </TxDtls>
        </NtryDtls>
      </Ntry>
    </Ntfctn>
  </BkToCstmrDbtCdtNtfctn>
</Document>`

func TestParseCAMT054(t *testing.T) {
	stmt, err := ParseCAMT054([]byte(testCAMT054Doc))
	if err != nil {
		t.Fatalf("ParseCAMT054: %v", err)
	}
	ns := stmt.Notifications
	if len(stmt.Balances) != 0 {
		t.Errorf("got %d balances, want 0 (fixture carries no Bal)", len(stmt.Balances))
	}
	if len(ns) != 2 {
		t.Fatalf("got %d notifications, want 2", len(ns))
	}
	first := ns[0]
	if first.NtfctnID != "NTF-2026-10-21-A" {
		t.Errorf("NtfctnID = %q", first.NtfctnID)
	}
	if first.Account != "acct-notify" {
		t.Errorf("Account = %q", first.Account)
	}
	if first.Direction != CAMT054DirectionIn {
		t.Errorf("Direction = %q, want in", first.Direction)
	}
	if first.AmountCents != 50000 {
		t.Errorf("AmountCents = %d, want 50000", first.AmountCents)
	}
	if first.Currency != "USD" {
		t.Errorf("Currency = %q", first.Currency)
	}
	if first.EndToEndID != "xfer-camt054-1" {
		t.Errorf("EndToEndID = %q", first.EndToEndID)
	}
	if first.Memo != "vendor payment" {
		t.Errorf("Memo = %q", first.Memo)
	}
	if ns[1].Direction != CAMT054DirectionOut {
		t.Errorf("second Direction = %q, want out", ns[1].Direction)
	}
	if ns[1].AmountCents != 7525 {
		t.Errorf("second AmountCents = %d, want 7525", ns[1].AmountCents)
	}
}

func TestParseCAMT054Invalid(t *testing.T) {
	cases := []struct {
		name string
		doc  string
	}{
		{"empty", ""},
		{"malformed xml", "<Document><BkToCstmrDbtCdtNtfctn>"},
		{"no notifications", `<Document><BkToCstmrDbtCdtNtfctn><GrpHdr><MsgId>x</MsgId></GrpHdr></BkToCstmrDbtCdtNtfctn></Document>`},
		{"missing Ntfctn Id", `<Document><BkToCstmrDbtCdtNtfctn><Ntfctn><Acct><Id><IBAN>a</IBAN></Id></Acct></Ntfctn></BkToCstmrDbtCdtNtfctn></Document>`},
		{"missing account", `<Document><BkToCstmrDbtCdtNtfctn><Ntfctn><Id>n</Id></Ntfctn></BkToCstmrDbtCdtNtfctn></Document>`},
		{"missing amount", `<Document><BkToCstmrDbtCdtNtfctn><Ntfctn><Id>n</Id><Acct><Id><IBAN>a</IBAN></Id></Acct><Ntry><CdtDbtInd>CRDT</CdtDbtInd><BookgDt><Dt>2026-10-21</Dt></BookgDt></Ntry></Ntfctn></BkToCstmrDbtCdtNtfctn></Document>`},
		{"bad amount", `<Document><BkToCstmrDbtCdtNtfctn><Ntfctn><Id>n</Id><Acct><Id><IBAN>a</IBAN></Id></Acct><Ntry><Amt Ccy="USD">zz</Amt><CdtDbtInd>CRDT</CdtDbtInd><BookgDt><Dt>2026-10-21</Dt></BookgDt></Ntry></Ntfctn></BkToCstmrDbtCdtNtfctn></Document>`},
		{"missing currency", `<Document><BkToCstmrDbtCdtNtfctn><Ntfctn><Id>n</Id><Acct><Id><IBAN>a</IBAN></Id></Acct><Ntry><Amt>1.00</Amt><CdtDbtInd>CRDT</CdtDbtInd><BookgDt><Dt>2026-10-21</Dt></BookgDt></Ntry></Ntfctn></BkToCstmrDbtCdtNtfctn></Document>`},
		{"missing date", `<Document><BkToCstmrDbtCdtNtfctn><Ntfctn><Id>n</Id><Acct><Id><IBAN>a</IBAN></Id></Acct><Ntry><Amt Ccy="USD">1.00</Amt><CdtDbtInd>CRDT</CdtDbtInd></Ntry></Ntfctn></BkToCstmrDbtCdtNtfctn></Document>`},
	}
	for _, c := range cases {
		if _, err := ParseCAMT054([]byte(c.doc)); err == nil {
			t.Errorf("%s: expected error, got nil", c.name)
		}
	}
}

func TestImportCAMT054TripleMatch(t *testing.T) {
	l := New()
	// Originate a transfer the notification's EndToEndId will name.
	if _, err := l.PostTransfer(Transfer{
		ID:             "xfer-camt054-1",
		From:           "acct-payer",
		To:             "acct-notify",
		AmountCents:    50000,
		Currency:       "USD",
		IdempotencyKey: "key-camt054-1",
	}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	report, err := l.ImportCAMT054("acct-notify", []byte(camt054DocDated()), CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054: %v", err)
	}
	if report.Matched != 1 || report.Unmatched != 1 || report.Mismatched != 0 {
		t.Errorf("matched=%d unmatched=%d mismatched=%d, want 1/1/0",
			report.Matched, report.Unmatched, report.Mismatched)
	}
	first := report.Items[0]
	if first.Status != CAMT054Matched {
		t.Fatalf("first item status = %q, want matched", first.Status)
	}
	if first.MatchedKind != "transfer" || first.MatchedID != "xfer-camt054-1" {
		t.Errorf("matched = %s/%s, want transfer/xfer-camt054-1", first.MatchedKind, first.MatchedID)
	}
	second := report.Items[1]
	if second.Status != CAMT054Unmatched {
		t.Errorf("second item status = %q, want unmatched", second.Status)
	}
	// The reconciliation advance is recorded in the match registry.
	rec, ok := l.camt054Matches["camt054/NTF-"+time.Now().UTC().Format("2006-01-02")+"-A/1"]
	if !ok || rec.status != CAMT054Matched {
		t.Errorf("match registry: %+v, want matched record", rec)
	}
	// Re-importing the same document replays the original report.
	dup, err := l.ImportCAMT054("acct-notify", []byte(camt054DocDated()), CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if !dup.Duplicate {
		t.Errorf("re-import: Duplicate = false")
	}
}

func TestImportCAMT054AmountMismatch(t *testing.T) {
	l := New()
	if _, err := l.PostTransfer(Transfer{
		ID:             "xfer-camt054-2",
		From:           "acct-payer",
		To:             "acct-notify",
		AmountCents:    10000,
		Currency:       "USD",
		IdempotencyKey: "key-camt054-2",
	}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	// The notification claims 500.00 for a 100.00 transfer.
	doc := strings.Replace(camt054DocDated(), "xfer-camt054-1", "xfer-camt054-2", 1)
	start := strings.Index(doc, "<Ntry>")
	mid := strings.Index(doc, "</Ntry>") + len("</Ntry>")
	end := strings.LastIndex(doc, "</Ntfctn>")
	single := doc[:start] + doc[start:mid] + doc[end:]
	report, err := l.ImportCAMT054("acct-notify", []byte(single), CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054: %v", err)
	}
	if len(report.Items) != 1 {
		t.Fatalf("got %d items, want 1", len(report.Items))
	}
	item := report.Items[0]
	if item.Status != CAMT054Mismatched {
		t.Fatalf("status = %q, want mismatched", item.Status)
	}
	if item.MismatchReason != "amount_mismatch" {
		t.Errorf("MismatchReason = %q, want amount_mismatch", item.MismatchReason)
	}
}

func TestImportCAMT054DateOutOfWindow(t *testing.T) {
	l := New()
	if _, err := l.PostTransfer(Transfer{
		ID:             "xfer-camt054-3",
		From:           "acct-payer",
		To:             "acct-notify",
		AmountCents:    50000,
		Currency:       "USD",
		IdempotencyKey: "key-camt054-3",
	}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	// The transfer was created now; the notification is booked a year
	// later — outside the default ±24h window.
	yod := time.Now().UTC().AddDate(1, 0, 0).Format("2006-01-02")
	doc := strings.Replace(camt054DocOn(yod), "xfer-camt054-1", "xfer-camt054-3", 1)
	start := strings.Index(doc, "<Ntry>")
	mid := strings.Index(doc, "</Ntry>") + len("</Ntry>")
	end := strings.LastIndex(doc, "</Ntfctn>")
	single := doc[:start] + doc[start:mid] + doc[end:]
	report, err := l.ImportCAMT054("acct-notify", []byte(single), CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054: %v", err)
	}
	if report.Items[0].Status != CAMT054Mismatched || report.Items[0].MismatchReason != "date_out_of_window" {
		t.Errorf("item = %+v, want mismatched/date_out_of_window", report.Items[0])
	}
	// A wide window resolves it (a fresh document: document-level
	// idempotency would replay the narrow-window report).
	wideDoc := strings.Replace(single, "NTF-"+yod+"-A", "NTF-"+yod+"-B", 1)
	wide, err := l.ImportCAMT054("acct-notify", []byte(wideDoc), CAMT054ImportOptions{MatchWindow: 400 * 24 * time.Hour})
	if err != nil {
		t.Fatalf("wide-window ImportCAMT054: %v", err)
	}
	if wide.Items[0].Status != CAMT054Matched {
		t.Errorf("wide-window status = %q, want matched", wide.Items[0].Status)
	}
}

func TestImportCAMT054PayoutAssociation(t *testing.T) {
	l := New()
	if _, _, err := l.CreatePayout(PayoutInstruction{
		ID:             "po-camt054-1",
		PayeeAccount:   "acct-payee",
		AmountCents:    50000,
		Currency:       "USD",
		Destination:    "bank",
		Maker:          "ops",
		IdempotencyKey: "key-po-1",
	}); err != nil {
		t.Fatalf("CreatePayout: %v", err)
	}
	doc := strings.Replace(camt054DocDated(), "xfer-camt054-1", "po-camt054-1", 1)
	start := strings.Index(doc, "<Ntry>")
	mid := strings.Index(doc, "</Ntry>") + len("</Ntry>")
	end := strings.LastIndex(doc, "</Ntfctn>")
	single := doc[:start] + doc[start:mid] + doc[end:]
	report, err := l.ImportCAMT054("acct-notify", []byte(single), CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054: %v", err)
	}
	if report.Items[0].Status != CAMT054Matched {
		t.Fatalf("status = %q, want matched", report.Items[0].Status)
	}
	if report.Items[0].MatchedKind != "payout" || report.Items[0].MatchedID != "po-camt054-1" {
		t.Errorf("matched = %s/%s", report.Items[0].MatchedKind, report.Items[0].MatchedID)
	}
}

// camt054BalXML renders one Ntfctn Bal block: <Bal><Tp><CdOrPrtry>
// <Cd>TYPE</Cd></CdOrPrtry></Tp><Amt Ccy="USD">AMOUNT</Amt>
// <CdtDbtInd>IND</CdtDbtInd><Dt><DtTm>AT</DtTm></Dt></Bal>.
func camt054BalXML(typ, amount, ind, at string) string {
	return `<Bal><Tp><CdOrPrtry><Cd>` + typ + `</Cd></CdOrPrtry></Tp>` +
		`<Amt Ccy="USD">` + amount + `</Amt><CdtDbtInd>` + ind + `</CdtDbtInd>` +
		`<Dt><DtTm>` + at + `</DtTm></Dt></Bal>`
}

// camt054DocWithBals inserts the given Bal blocks into the shared
// fixture's Ntfctn (after Acct, before the first Ntry) and rewrites
// the booking date to today, so the triple-match window stays fresh.
func camt054DocWithBals(bals ...string) string {
	doc := camt054DocDated()
	anchor := "</Acct>"
	i := strings.Index(doc, anchor)
	if i < 0 {
		panic("fixture has no </Acct>")
	}
	insertAt := i + len(anchor)
	return doc[:insertAt] + strings.Join(bals, "") + doc[insertAt:]
}

// camt054BalAt returns an RFC 3339 instant just after now, so the
// ledger fold at that instant already includes transfers posted
// earlier in the test.
func camt054BalAt() string {
	return time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
}

func TestParseCAMT054BalancesSevenTypes(t *testing.T) {
	at := camt054BalAt()
	doc := camt054DocWithBals(
		camt054BalXML("OPBD", "500.00", "CRDT", at),
		camt054BalXML("CLBD", "575.25", "CRDT", at),
		camt054BalXML("ITBD", "510.00", "CRDT", at),
		camt054BalXML("ITAV", "505.00", "CRDT", at),
		camt054BalXML("FWAV", "600.00", "CRDT", at),
		camt054BalXML("CLAV", "590.00", "CRDT", at),
		camt054BalXML("PRCD", "450.00", "CRDT", at),
	)
	stmt, err := ParseCAMT054([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT054: %v", err)
	}
	if len(stmt.Notifications) != 2 {
		t.Fatalf("got %d notifications, want 2", len(stmt.Notifications))
	}
	want := []struct {
		typ    string
		amount int64
	}{
		{"OPBD", 50000}, {"CLBD", 57525}, {"ITBD", 51000}, {"ITAV", 50500},
		{"FWAV", 60000}, {"CLAV", 59000}, {"PRCD", 45000},
	}
	if len(stmt.Balances) != len(want) {
		t.Fatalf("got %d balances, want %d: %+v", len(stmt.Balances), len(want), stmt.Balances)
	}
	wantAt, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatalf("parse Bal instant: %v", err)
	}
	for i, w := range want {
		b := stmt.Balances[i]
		if b.Type != w.typ || b.Currency != "USD" || b.AmountCents != w.amount || !b.At.Equal(wantAt) {
			t.Errorf("balances[%d] = %+v, want %s/USD/%d at %s", i, b, w.typ, w.amount, at)
		}
	}
}

func TestParseCAMT054BalanceRejects(t *testing.T) {
	at := camt054BalAt()
	good := camt054DocWithBals(camt054BalXML("FWAV", "600.00", "CRDT", at))
	cases := []struct {
		name string
		mut  func(string) string
	}{
		{"bad Bal type INFO", func(s string) string {
			return strings.Replace(s, "<Cd>FWAV</Cd>", "<Cd>INFO</Cd>", 1)
		}},
		{"bad Bal type XPCD", func(s string) string {
			return strings.Replace(s, "<Cd>FWAV</Cd>", "<Cd>XPCD</Cd>", 1)
		}},
		{"duplicate CLAV", func(s string) string {
			return camt054DocWithBals(
				camt054BalXML("CLAV", "590.00", "CRDT", at),
				camt054BalXML("CLAV", "591.00", "CRDT", at),
			)
		}},
		{"duplicate ITAV same instant", func(s string) string {
			return camt054DocWithBals(
				camt054BalXML("ITAV", "505.00", "CRDT", at),
				camt054BalXML("ITAV", "506.00", "CRDT", at),
			)
		}},
		{"Bal without date", func(s string) string {
			return strings.Replace(s, "<Dt><DtTm>"+at+"</DtTm></Dt>", "<Dt></Dt>", 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCAMT054([]byte(tc.mut(good))); !errors.Is(err, ErrInvalidCAMT054) {
				t.Fatalf("err = %v, want ErrInvalidCAMT054", err)
			}
		})
	}
}

func TestImportCAMT054BalanceMismatch(t *testing.T) {
	l := New()
	if _, err := l.PostTransfer(Transfer{
		ID:             "xfer-camt054-bal-1",
		From:           "acct-payer",
		To:             "acct-notify",
		AmountCents:    50000,
		Currency:       "USD",
		IdempotencyKey: "key-camt054-bal-1",
	}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	at := camt054BalAt()
	// OPBD 400.00 vs ledger 500.00, PRCD 450.00 vs ledger 500.00:
	// both gaps are reported, in OPBD-then-PRCD order, and the
	// import itself succeeds — the report is evidence, not a
	// booking. The notification still triple-matches its transfer.
	doc := strings.Replace(camt054DocWithBals(
		camt054BalXML("OPBD", "400.00", "CRDT", at),
		camt054BalXML("PRCD", "450.00", "CRDT", at),
	), "xfer-camt054-1", "xfer-camt054-bal-1", 1)
	report, err := l.ImportCAMT054("acct-notify", []byte(doc), CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054: %v", err)
	}
	if len(report.Balances) != 2 {
		t.Fatalf("got %d balances, want 2", len(report.Balances))
	}
	if len(report.BalanceMismatches) != 2 {
		t.Fatalf("got %d mismatches, want 2: %+v", len(report.BalanceMismatches), report.BalanceMismatches)
	}
	first := report.BalanceMismatches[0]
	if first.ReportedCents != 40000 || first.LedgerCents != 50000 {
		t.Errorf("first mismatch = %+v, want reported 40000 / ledger 50000", first)
	}
	second := report.BalanceMismatches[1]
	if second.ReportedCents != 45000 || second.LedgerCents != 50000 {
		t.Errorf("second mismatch = %+v, want reported 45000 / ledger 50000", second)
	}
	if report.Items[0].Status != CAMT054Matched {
		t.Errorf("first item status = %q, want matched", report.Items[0].Status)
	}
	// Re-importing the same document replays the balance report too.
	dup, err := l.ImportCAMT054("acct-notify", []byte(doc), CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if !dup.Duplicate {
		t.Errorf("re-import: Duplicate = false")
	}
	if len(dup.Balances) != 2 || len(dup.BalanceMismatches) != 2 {
		t.Errorf("re-import balances=%d mismatches=%d, want 2/2", len(dup.Balances), len(dup.BalanceMismatches))
	}
}

func TestImportCAMT054AvailableBalanceGapIsEvidence(t *testing.T) {
	l := New()
	if _, err := l.PostTransfer(Transfer{
		ID:             "xfer-camt054-bal-2",
		From:           "acct-payer",
		To:             "acct-notify",
		AmountCents:    50000,
		Currency:       "USD",
		IdempotencyKey: "key-camt054-bal-2",
	}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	at := camt054BalAt()
	// FWAV 600.00 is an available balance: the ledger fold is a
	// booked 500.00, and the gap is evidence, not a verdict — the
	// import succeeds and the gap is reported, nothing fails.
	doc := strings.Replace(camt054DocWithBals(
		camt054BalXML("FWAV", "600.00", "CRDT", at),
		camt054BalXML("CLAV", "590.00", "CRDT", at),
	), "xfer-camt054-1", "xfer-camt054-bal-2", 1)
	report, err := l.ImportCAMT054("acct-notify", []byte(doc), CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054: %v", err)
	}
	if len(report.BalanceMismatches) != 2 {
		t.Fatalf("got %d mismatches, want 2: %+v", len(report.BalanceMismatches), report.BalanceMismatches)
	}
}

func TestImportCAMT054BalanceAgrees(t *testing.T) {
	l := New()
	if _, err := l.PostTransfer(Transfer{
		ID:             "xfer-camt054-bal-3",
		From:           "acct-payer",
		To:             "acct-notify",
		AmountCents:    50000,
		Currency:       "USD",
		IdempotencyKey: "key-camt054-bal-3",
	}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	at := camt054BalAt()
	doc := strings.Replace(camt054DocWithBals(
		camt054BalXML("OPBD", "500.00", "CRDT", at),
		camt054BalXML("CLBD", "500.00", "CRDT", at),
	), "xfer-camt054-1", "xfer-camt054-bal-3", 1)
	report, err := l.ImportCAMT054("acct-notify", []byte(doc), CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054: %v", err)
	}
	if len(report.BalanceMismatches) != 0 {
		t.Errorf("got %d mismatches, want 0: %+v", len(report.BalanceMismatches), report.BalanceMismatches)
	}
	if len(report.Balances) != 2 {
		t.Errorf("got %d balances, want 2", len(report.Balances))
	}
}

func TestImportCAMT054NoBalancesBehavesAsBefore(t *testing.T) {
	l := New()
	if _, err := l.PostTransfer(Transfer{
		ID:             "xfer-camt054-bal-4",
		From:           "acct-payer",
		To:             "acct-notify",
		AmountCents:    50000,
		Currency:       "USD",
		IdempotencyKey: "key-camt054-bal-4",
	}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	doc := strings.Replace(camt054DocDated(), "xfer-camt054-1", "xfer-camt054-bal-4", 1)
	report, err := l.ImportCAMT054("acct-notify", []byte(doc), CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054: %v", err)
	}
	if len(report.Balances) != 0 || len(report.BalanceMismatches) != 0 {
		t.Errorf("balances=%d mismatches=%d, want 0/0", len(report.Balances), len(report.BalanceMismatches))
	}
	if report.Matched != 1 {
		t.Errorf("matched=%d, want 1", report.Matched)
	}
}

func TestImportCAMT054WrongAccount(t *testing.T) {
	l := New()
	if _, err := l.ImportCAMT054("acct-other", []byte(camt054DocDated()), CAMT054ImportOptions{}); err == nil {
		t.Errorf("expected account-mismatch error, got nil")
	}
}

func TestImportCAMT054EmptyAccount(t *testing.T) {
	l := New()
	if _, err := l.ImportCAMT054("", []byte(camt054DocDated()), CAMT054ImportOptions{}); err == nil {
		t.Errorf("expected empty-account error, got nil")
	}
}

// TestRenderCAMT054NotificationBalancesSevenTypes (LG-506): a
// notification carrying one snapshot of each of the seven types
// renders all seven Bal blocks and re-parses to the same balances,
// in order — including a negative interim balance, whose sign rides
// in CdtDbtInd (DBIT) and comes back signed.
func TestRenderCAMT054NotificationBalancesSevenTypes(t *testing.T) {
	at := time.Now().UTC().Add(time.Minute)
	posted := time.Now().UTC()
	n := CAMT054Notification{
		NtfctnID:    "NTF-BAL-7",
		Account:     "acct-bal",
		Currency:    "USD",
		Seq:         1,
		Direction:   CAMT054DirectionIn,
		AmountCents: 50000,
		PostedAt:    posted,
		EndToEndID:  "e2e-bal-7",
		Balances: []CAMT052Balance{
			{Type: CAMT052BalanceOPBD, Currency: "USD", AmountCents: 50000, At: at},
			{Type: CAMT052BalanceCLBD, Currency: "USD", AmountCents: 57525, At: at},
			{Type: CAMT052BalanceITBD, Currency: "USD", AmountCents: 51000, At: at},
			{Type: CAMT052BalanceITAV, Currency: "USD", AmountCents: -50500, At: at},
			{Type: CAMT052BalanceFWAV, Currency: "USD", AmountCents: 60000, At: at},
			{Type: CAMT052BalanceCLAV, Currency: "USD", AmountCents: 59000, At: at},
			{Type: CAMT052BalancePRCD, Currency: "USD", AmountCents: 45000, At: at},
		},
	}
	doc, err := RenderCAMT054Notification("acct-bal", "MSG-BAL-7", []CAMT054Notification{n})
	if err != nil {
		t.Fatalf("RenderCAMT054Notification: %v", err)
	}
	for _, typ := range []string{"OPBD", "CLBD", "ITBD", "ITAV", "FWAV", "CLAV", "PRCD"} {
		if !strings.Contains(string(doc), "<Cd>"+typ+"</Cd>") {
			t.Errorf("rendered document missing Bal type %s:\n%s", typ, doc)
		}
	}
	if !strings.Contains(string(doc), "<Amt Ccy=\"USD\">505.00</Amt>") ||
		!strings.Contains(string(doc), "<CdtDbtInd>DBIT</CdtDbtInd>") {
		t.Errorf("negative ITAV not rendered absolute with DBIT:\n%s", doc)
	}
	stmt, err := ParseCAMT054(doc)
	if err != nil {
		t.Fatalf("ParseCAMT054(rendered): %v", err)
	}
	want := []struct {
		typ    string
		amount int64
	}{
		{"OPBD", 50000}, {"CLBD", 57525}, {"ITBD", 51000}, {"ITAV", -50500},
		{"FWAV", 60000}, {"CLAV", 59000}, {"PRCD", 45000},
	}
	if len(stmt.Balances) != len(want) {
		t.Fatalf("got %d balances, want %d: %+v", len(stmt.Balances), len(want), stmt.Balances)
	}
	wantAt := at.Truncate(time.Second)
	for i, w := range want {
		b := stmt.Balances[i]
		if b.Type != w.typ || b.Currency != "USD" || b.AmountCents != w.amount || !b.At.Equal(wantAt) {
			t.Errorf("balances[%d] = %+v, want %s/USD/%d at %s", i, b, w.typ, w.amount, wantAt)
		}
	}
	if len(stmt.Notifications) != 1 || stmt.Notifications[0].AmountCents != 50000 {
		t.Errorf("notifications = %+v, want one 50000 entry", stmt.Notifications)
	}
}

// TestRenderCAMT054NotificationBalanceRejects (LG-506): INFO, XPCD,
// and any other unknown balance type are rejected, as are a bad
// currency and a missing Bal date — the renderer is fail-loud, so a
// rendered document always re-parses.
func TestRenderCAMT054NotificationBalanceRejects(t *testing.T) {
	at := time.Now().UTC().Add(time.Minute)
	base := CAMT054Notification{
		NtfctnID:    "NTF-BAL-R",
		Account:     "acct-bal",
		Currency:    "USD",
		Seq:         1,
		Direction:   CAMT054DirectionIn,
		AmountCents: 10000,
		PostedAt:    time.Now().UTC(),
		EndToEndID:  "e2e-bal-r",
	}
	cases := []struct {
		name string
		bal  CAMT052Balance
	}{
		{"INFO type", CAMT052Balance{Type: "INFO", Currency: "USD", AmountCents: 1, At: at}},
		{"XPCD type", CAMT052Balance{Type: "XPCD", Currency: "USD", AmountCents: 1, At: at}},
		{"unknown type", CAMT052Balance{Type: "FOO", Currency: "USD", AmountCents: 1, At: at}},
		{"bad currency", CAMT052Balance{Type: "OPBD", Currency: "US", AmountCents: 1, At: at}},
		{"missing date", CAMT052Balance{Type: "OPBD", Currency: "USD", AmountCents: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := base
			n.Balances = []CAMT052Balance{tc.bal}
			if _, err := RenderCAMT054Notification("acct-bal", "MSG-BAL-R", []CAMT054Notification{n}); !errors.Is(err, ErrInvalidCAMT054Export) {
				t.Fatalf("err = %v, want ErrInvalidCAMT054Export", err)
			}
		})
	}
}

// TestRenderCAMT054NotificationDuplicateBalanceRejects (LG-506): the
// import side's duplicate rule holds on render too — OPBD/CLBD/PRCD/
// CLAV one per currency, ITBD/ITAV/FWAV one per currency per instant
// — while the same interim type at two instants renders fine.
func TestRenderCAMT054NotificationDuplicateBalanceRejects(t *testing.T) {
	at := time.Now().UTC().Add(time.Minute)
	base := CAMT054Notification{
		NtfctnID:    "NTF-BAL-D",
		Account:     "acct-bal",
		Currency:    "USD",
		Seq:         1,
		Direction:   CAMT054DirectionIn,
		AmountCents: 10000,
		PostedAt:    time.Now().UTC(),
		EndToEndID:  "e2e-bal-d",
	}
	dup := func(bals ...CAMT052Balance) CAMT054Notification {
		n := base
		n.Balances = bals
		return n
	}
	reject := []struct {
		name string
		n    CAMT054Notification
	}{
		{"duplicate CLAV", dup(
			CAMT052Balance{Type: CAMT052BalanceCLAV, Currency: "USD", AmountCents: 59000, At: at},
			CAMT052Balance{Type: CAMT052BalanceCLAV, Currency: "USD", AmountCents: 59100, At: at},
		)},
		{"duplicate ITAV same instant", dup(
			CAMT052Balance{Type: CAMT052BalanceITAV, Currency: "USD", AmountCents: 50500, At: at},
			CAMT052Balance{Type: CAMT052BalanceITAV, Currency: "USD", AmountCents: 50600, At: at},
		)},
	}
	for _, tc := range reject {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RenderCAMT054Notification("acct-bal", "MSG-BAL-D", []CAMT054Notification{tc.n}); !errors.Is(err, ErrInvalidCAMT054Export) {
				t.Fatalf("err = %v, want ErrInvalidCAMT054Export", err)
			}
		})
	}
	// Same interim type at two instants is legal and renders both.
	n := dup(
		CAMT052Balance{Type: CAMT052BalanceITAV, Currency: "USD", AmountCents: 50500, At: at},
		CAMT052Balance{Type: CAMT052BalanceITAV, Currency: "USD", AmountCents: 50600, At: at.Add(time.Hour)},
	)
	doc, err := RenderCAMT054Notification("acct-bal", "MSG-BAL-D", []CAMT054Notification{n})
	if err != nil {
		t.Fatalf("two-instant ITAV: %v", err)
	}
	if strings.Count(string(doc), "<Cd>ITAV</Cd>") != 2 {
		t.Errorf("want 2 ITAV blocks, doc:\n%s", doc)
	}
}

// TestRenderCAMT054NotificationNoBalancesBehavesAsBefore (LG-506):
// a notification without Balances renders no Bal block and
// re-parses with Balances empty — the pre-LG-506 behaviour is
// unchanged.
func TestRenderCAMT054NotificationNoBalancesBehavesAsBefore(t *testing.T) {
	n := CAMT054Notification{
		NtfctnID:    "NTF-BAL-0",
		Account:     "acct-bal",
		Currency:    "USD",
		Seq:         1,
		Direction:   CAMT054DirectionIn,
		AmountCents: 10000,
		PostedAt:    time.Now().UTC(),
		EndToEndID:  "e2e-bal-0",
	}
	doc, err := RenderCAMT054Notification("acct-bal", "MSG-BAL-0", []CAMT054Notification{n})
	if err != nil {
		t.Fatalf("RenderCAMT054Notification: %v", err)
	}
	if strings.Contains(string(doc), "<Bal>") {
		t.Errorf("no-balance render carries a Bal block:\n%s", doc)
	}
	stmt, err := ParseCAMT054(doc)
	if err != nil {
		t.Fatalf("ParseCAMT054(rendered): %v", err)
	}
	if len(stmt.Balances) != 0 {
		t.Errorf("got %d balances, want 0", len(stmt.Balances))
	}
}

// TestExportCAMT054BalancesRoundTrip (LG-506): the journal export
// attaches one OPBD snapshot per notification — the booked balance
// just before that entry posts — and the export re-parses to the
// same balances, with the import reporting no gap.
func TestExportCAMT054BalancesRoundTrip(t *testing.T) {
	l := New()
	acct := AccountID("acct-506")
	t1 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	seed := []JournalEntry{
		{ID: "lg506-a", DebitAccount: acct, CreditAccount: "equity", AmountCents: 10000, Currency: "USD", CreatedAt: t1},
		{ID: "lg506-b", DebitAccount: "rent", CreditAccount: acct, AmountCents: 3000, Currency: "USD", CreatedAt: t2},
	}
	for _, e := range seed {
		if _, dup, err := l.Post(e); err != nil || dup {
			t.Fatalf("seed Post(%s) = dup=%v err=%v", e.ID, dup, err)
		}
	}
	doc, err := l.ExportCAMT054(CAMT054ExportOptions{
		Account: acct,
		Since:   t1.Add(-time.Hour),
		Until:   t2.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ExportCAMT054: %v", err)
	}
	stmt, err := ParseCAMT054(doc)
	if err != nil {
		t.Fatalf("ParseCAMT054(exported): %v", err)
	}
	if len(stmt.Balances) != 2 {
		t.Fatalf("got %d balances, want 2: %+v", len(stmt.Balances), stmt.Balances)
	}
	// OPBD at t1 is 0 (nothing posted before the first entry);
	// OPBD at t2 is 10000 (the first entry, the second not yet).
	want := []struct {
		amount int64
		at     time.Time
	}{{0, t1}, {10000, t2}}
	for i, w := range want {
		b := stmt.Balances[i]
		if b.Type != CAMT052BalanceOPBD || b.Currency != "USD" || b.AmountCents != w.amount || !b.At.Equal(w.at) {
			t.Errorf("balances[%d] = %+v, want OPBD/USD/%d at %s", i, b, w.amount, w.at)
		}
	}
	report, err := l.ImportCAMT054(acct, doc, CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054(exported): %v", err)
	}
	if len(report.BalanceMismatches) != 0 {
		t.Errorf("got %d mismatches, want 0: %+v", len(report.BalanceMismatches), report.BalanceMismatches)
	}
	if len(report.Balances) != 2 {
		t.Errorf("report balances = %d, want 2", len(report.Balances))
	}
}

// TestExportCAMT054NegativeOPBDRoundTrip (LG-506): an account whose
// booked balance is negative before an entry exports that OPBD as
// an absolute amount with DBIT, re-parses to the signed value, and
// re-imports with no gap.
func TestExportCAMT054NegativeOPBDRoundTrip(t *testing.T) {
	l := New()
	acct := AccountID("acct-506-neg")
	t1 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	seed := []JournalEntry{
		{ID: "lg506-n1", DebitAccount: "supplier", CreditAccount: acct, AmountCents: 7000, Currency: "USD", CreatedAt: t1},
		{ID: "lg506-n2", DebitAccount: acct, CreditAccount: "equity", AmountCents: 1000, Currency: "USD", CreatedAt: t2},
	}
	for _, e := range seed {
		if _, dup, err := l.Post(e); err != nil || dup {
			t.Fatalf("seed Post(%s) = dup=%v err=%v", e.ID, dup, err)
		}
	}
	doc, err := l.ExportCAMT054(CAMT054ExportOptions{
		Account: acct,
		Since:   t1.Add(-time.Hour),
		Until:   t2.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ExportCAMT054: %v", err)
	}
	if !strings.Contains(string(doc), "<Amt Ccy=\"USD\">70.00</Amt>") {
		t.Errorf("negative OPBD not rendered absolute 70.00:\n%s", doc)
	}
	stmt, err := ParseCAMT054(doc)
	if err != nil {
		t.Fatalf("ParseCAMT054(exported): %v", err)
	}
	if len(stmt.Balances) != 2 {
		t.Fatalf("got %d balances, want 2: %+v", len(stmt.Balances), stmt.Balances)
	}
	// OPBD at t2 is -7000: the 7000 outflow posted at t1, the 1000
	// inflow at t2 not yet.
	b := stmt.Balances[1]
	if b.Type != CAMT052BalanceOPBD || b.AmountCents != -7000 || !b.At.Equal(t2) {
		t.Errorf("balances[1] = %+v, want OPBD/-7000 at %s", b, t2)
	}
	report, err := l.ImportCAMT054(acct, doc, CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054(exported): %v", err)
	}
	if len(report.BalanceMismatches) != 0 {
		t.Errorf("got %d mismatches, want 0: %+v", len(report.BalanceMismatches), report.BalanceMismatches)
	}
}

// TestImportCAMT054ExportedOPBDGapReport (LG-506): a rendered
// notification whose OPBD disagrees with the ledger fold round-trips
// through ImportCAMT054 as a reported gap — the import still
// succeeds and the notification still triple-matches its transfer.
func TestImportCAMT054ExportedOPBDGapReport(t *testing.T) {
	l := New()
	if _, err := l.PostTransfer(Transfer{
		ID:             "xfer-camt054-lg506",
		From:           "acct-payer",
		To:             "acct-notify",
		AmountCents:    50000,
		Currency:       "USD",
		IdempotencyKey: "key-camt054-lg506",
	}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	at, err := time.Parse(time.RFC3339, camt054BalAt())
	if err != nil {
		t.Fatalf("parse Bal instant: %v", err)
	}
	n := CAMT054Notification{
		NtfctnID:    "NTF-GAP-506",
		Account:     "acct-notify",
		Currency:    "USD",
		Seq:         1,
		Direction:   CAMT054DirectionIn,
		AmountCents: 50000,
		PostedAt:    time.Now().UTC(),
		EndToEndID:  "xfer-camt054-lg506",
		Balances: []CAMT052Balance{
			{Type: CAMT052BalanceOPBD, Currency: "USD", AmountCents: 40000, At: at},
		},
	}
	doc, err := RenderCAMT054Notification("acct-notify", "MSG-GAP-506", []CAMT054Notification{n})
	if err != nil {
		t.Fatalf("RenderCAMT054Notification: %v", err)
	}
	report, err := l.ImportCAMT054("acct-notify", doc, CAMT054ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT054: %v", err)
	}
	if len(report.BalanceMismatches) != 1 {
		t.Fatalf("got %d mismatches, want 1: %+v", len(report.BalanceMismatches), report.BalanceMismatches)
	}
	m := report.BalanceMismatches[0]
	if m.ReportedCents != 40000 || m.LedgerCents != 50000 {
		t.Errorf("mismatch = %+v, want reported 40000 / ledger 50000", m)
	}
	if report.Items[0].Status != CAMT054Matched {
		t.Errorf("item status = %q, want matched", report.Items[0].Status)
	}
}
