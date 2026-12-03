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
