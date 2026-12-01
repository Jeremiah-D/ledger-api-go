package ledger

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// camt053Doc renders a realistic camt.053.001.08 statement document for
// the given IBAN (empty means the Other/Id shape instead) with the
// given Ntry bodies. It carries the official default namespace so the
// test proves namespace tolerance, and includes optional blocks (Bal,
// Chrgs) that a strict positional parser would choke on.
func camt053Doc(stmtID, acct string, entries ...string) string {
	return camt053DocBal(stmtID, acct, []string{
		"      <Bal>\n        <Tp><CdOrPrtry><Cd>OPBD</Cd></CdOrPrtry></Tp>\n        <Amt Ccy=\"EUR\">1000.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <Dt><Dt>2026-10-15</Dt></Dt>\n      </Bal>\n",
	}, entries...)
}

// camt053DocBal is camt053Doc with explicit Bal blocks (nil means the
// statement carries no balances at all): the LG-495 balance tests
// need control over the OPBD/CLBD snapshots.
func camt053DocBal(stmtID, acct string, bals []string, entries ...string) string {
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	sb.WriteString(`<Document xmlns="urn:iso:std:iso:20022:tech:xsd:camt.053.001.08">` + "\n")
	sb.WriteString("  <BkToCstmrStmt>\n    <GrpHdr>\n      <MsgId>MSG-20261016-001</MsgId>\n      <CreDtTm>2026-10-16T08:00:00Z</CreDtTm>\n    </GrpHdr>\n    <Stmt>\n")
	sb.WriteString("      <Id>" + stmtID + "</Id>\n")
	sb.WriteString("      <ElctrncSeqNb>7</ElctrncSeqNb>\n")
	if strings.HasPrefix(acct, "IBAN:") {
		sb.WriteString("      <Acct>\n        <Id>\n          <IBAN>" + strings.TrimPrefix(acct, "IBAN:") + "</IBAN>\n        </Id>\n        <Ccy>EUR</Ccy>\n      </Acct>\n")
	} else {
		sb.WriteString("      <Acct>\n        <Id>\n          <Othr>\n            <Id>" + acct + "</Id>\n          </Othr>\n        </Id>\n        <Ccy>USD</Ccy>\n      </Acct>\n")
	}
	for _, b := range bals {
		sb.WriteString(b)
	}
	for _, e := range entries {
		sb.WriteString("      <Ntry>\n" + e + "      </Ntry>\n")
	}
	sb.WriteString("    </Stmt>\n  </BkToCstmrStmt>\n</Document>\n")
	return sb.String()
}

const camt053NtryIn = `        <Amt Ccy="EUR">250.00</Amt>
        <CdtDbtInd>CRDT</CdtDbtInd>
        <Sts>BOOK</Sts>
        <BookgDt><Dt>2026-10-15</Dt></BookgDt>
        <ValDt><Dt>2026-10-15</Dt></ValDt>
        <NtryDtls>
          <TxDtls>
            <Refs><EndToEndId>E2E-INV-1042</EndToEndId></Refs>
            <RmtInf><Ustrd>Invoice 1042</Ustrd><Ustrd>October services</Ustrd></RmtInf>
          </TxDtls>
        </NtryDtls>
`

const camt053NtryOut = `        <Amt Ccy="EUR">42.50</Amt>
        <CdtDbtInd>DBIT</CdtDbtInd>
        <Sts>BOOK</Sts>
        <BookgDt><DtTm>2026-10-15T14:30:00+02:00</DtTm></BookgDt>
        <NtryDtls>
          <TxDtls>
            <Refs><EndToEndId>E2E-RENT-09</EndToEndId></Refs>
            <RmtInf><Ustrd>Office rent</Ustrd></RmtInf>
          </TxDtls>
        </NtryDtls>
`

func TestParseCAMT053SampleVector(t *testing.T) {
	doc := camt053Doc("STMT-2026-10", "IBAN:DE89370400440532013000", camt053NtryIn, camt053NtryOut)
	stmt, err := ParseCAMT053([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT053: %v", err)
	}
	txns := stmt.Transactions
	if len(txns) != 2 {
		t.Fatalf("parsed %d entries, want 2", len(txns))
	}
	// The helper's OPBD block rides along: one balance, EUR 1000.00
	// at the statement start.
	if len(stmt.Balances) != 1 {
		t.Fatalf("parsed %d balances, want 1", len(stmt.Balances))
	}
	if b := stmt.Balances[0]; b.Type != CAMT052BalanceOPBD || b.Currency != "EUR" || b.AmountCents != 100000 {
		t.Errorf("OPBD = %+v, want OPBD/EUR/100000", b)
	}
	if want := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC); !stmt.Balances[0].At.Equal(want) {
		t.Errorf("OPBD At = %v, want %v", stmt.Balances[0].At, want)
	}
	in := txns[0]
	if in.Account != "DE89370400440532013000" || in.Currency != "EUR" || in.StmtID != "STMT-2026-10" || in.Seq != 1 {
		t.Errorf("in entry identity = %+v", in)
	}
	if in.Direction != CAMT053DirectionIn || in.AmountCents != 25000 {
		t.Errorf("in entry = dir %q amount %d, want in/25000", in.Direction, in.AmountCents)
	}
	if want := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC); !in.PostedAt.Equal(want) {
		t.Errorf("in PostedAt = %v, want %v", in.PostedAt, want)
	}
	if in.Memo != "Invoice 1042 | October services" || in.EndToEndID != "E2E-INV-1042" {
		t.Errorf("in memo/e2e = %q/%q", in.Memo, in.EndToEndID)
	}
	out := txns[1]
	if out.Direction != CAMT053DirectionOut || out.AmountCents != 4250 {
		t.Errorf("out entry = dir %q amount %d, want out/4250", out.Direction, out.AmountCents)
	}
	// The +02:00 datetime normalizes to UTC.
	if want := time.Date(2026, 10, 15, 12, 30, 0, 0, time.UTC); !out.PostedAt.Equal(want) {
		t.Errorf("out PostedAt = %v, want %v", out.PostedAt, want)
	}
	if out.Seq != 2 {
		t.Errorf("out Seq = %d, want 2", out.Seq)
	}
	// Draft shape: "camt053/<stmtID>/<seq>", the statement account on
	// its leg, the counterparty empty (the operator books it).
	d := in.Draft()
	if d.ID != "camt053/STMT-2026-10/1" || d.DebitAccount != "DE89370400440532013000" ||
		d.CreditAccount != "" || d.AmountCents != 25000 || d.Currency != "EUR" ||
		d.ExternalRef != "E2E-INV-1042" {
		t.Errorf("in draft = %+v", d)
	}
	d2 := out.Draft()
	if d2.ID != "camt053/STMT-2026-10/2" || d2.CreditAccount != "DE89370400440532013000" ||
		d2.DebitAccount != "" || d2.AmountCents != 4250 {
		t.Errorf("out draft = %+v", d2)
	}
}

func TestParseCAMT053OtherAccountID(t *testing.T) {
	doc := camt053Doc("STMT-9", "cash", camt053NtryIn)
	stmt, err := ParseCAMT053([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT053: %v", err)
	}
	txns := stmt.Transactions
	if len(txns) != 1 || txns[0].Account != "cash" {
		t.Fatalf("account = %+v, want cash", txns)
	}
}

func TestParseCAMT053Rejects(t *testing.T) {
	good := camt053Doc("STMT-1", "IBAN:DE89370400440532013000", camt053NtryIn)
	cases := []struct {
		name string
		mut  func(string) string
	}{
		{"empty", func(string) string { return "  \n" }},
		{"not XML", func(string) string { return "<Document><broken" }},
		{"no Stmt", func(s string) string { return strings.Replace(s, "<Stmt>", "<Nope>", 1) }},
		{"Stmt without Id", func(s string) string { return strings.Replace(s, "<Id>STMT-1</Id>", "<Id></Id>", 1) }},
		{"missing Amt", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">250.00</Amt>`, "", 1)
		}},
		{"bad Amt", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">250.00</Amt>`, `<Amt Ccy="EUR">abc</Amt>`, 1)
		}},
		{"bad Ccy", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">250.00</Amt>`, `<Amt Ccy="EURO">250.00</Amt>`, 1)
		}},
		{"missing Ccy", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">250.00</Amt>`, `<Amt>250.00</Amt>`, 1)
		}},
		{"missing booking date", func(s string) string {
			s = strings.Replace(s, "<BookgDt><Dt>2026-10-15</Dt></BookgDt>", "", 1)
			return strings.Replace(s, "<ValDt><Dt>2026-10-15</Dt></ValDt>", "", 1)
		}},
		{"bad date", func(s string) string {
			return strings.Replace(s, "<BookgDt><Dt>2026-10-15</Dt></BookgDt>",
				"<BookgDt><Dt>15.10.2026</Dt></BookgDt>", 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCAMT053([]byte(tc.mut(good))); !errors.Is(err, ErrInvalidCAMT053) {
				t.Fatalf("err = %v, want ErrInvalidCAMT053", err)
			}
		})
	}
}

func TestImportCAMT053MatchStates(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	// One unique entry -> matched.
	mustPostOFX(t, l, "m-1", acct, "equity", 25000, "EUR", base)
	// Two entries with the same |amount| inside the window -> mismatched.
	mustPostOFX(t, l, "m-2a", acct, "equity", 7777, "EUR", base.Add(-time.Hour))
	mustPostOFX(t, l, "m-2b", acct, "equity", 7777, "EUR", base.Add(time.Hour))
	// An entry outside the default 24h window must not match.
	mustPostOFX(t, l, "m-far", acct, "equity", 4242, "EUR", base.Add(-72*time.Hour))
	// Same amount, different currency: isolated, must not match.
	mustPostOFX(t, l, "m-usd", acct, "equity", 999, "USD", base)

	ntry := func(amt, ccy, cdtDbtInd, dt string) string {
		return "        <Amt Ccy=\"" + ccy + "\">" + amt + "</Amt>\n" +
			"        <CdtDbtInd>" + cdtDbtInd + "</CdtDbtInd>\n" +
			"        <BookgDt><Dt>" + dt + "</Dt></BookgDt>\n"
	}
	day := base.Format("2006-01-02")
	doc := camt053Doc("STMT-M", "IBAN:DE89370400440532013000",
		ntry("250.00", "EUR", "CRDT", day),
		ntry("77.77", "EUR", "CRDT", day),
		ntry("42.42", "EUR", "CRDT", day),
		ntry("9.99", "EUR", "DBIT", day),
	)
	_, linksBefore := l.ChainHead()
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if rep.Matched != 1 || rep.Mismatched != 1 || rep.Unmatched != 2 {
		t.Fatalf("summary = %+v, want 1/1/2 matched/mismatched/unmatched", rep)
	}
	if rep.Duplicate {
		t.Error("first import must not be a duplicate")
	}
	bySeq := map[int]CAMT053ImportItem{}
	for _, it := range rep.Items {
		bySeq[it.Transaction.Seq] = it
	}
	if it := bySeq[1]; it.Status != CAMT053Matched || it.MatchedEntryID != "m-1" {
		t.Errorf("seq 1 = %+v, want matched to m-1", it)
	}
	if it := bySeq[2]; it.Status != CAMT053Mismatched || it.CandidateCount != 2 {
		t.Errorf("seq 2 = %+v, want mismatched with 2 candidates", it)
	}
	if it := bySeq[3]; it.Status != CAMT053Unmatched {
		t.Errorf("seq 3 = %+v, want unmatched (only candidate outside window)", it)
	}
	if it := bySeq[4]; it.Status != CAMT053Unmatched {
		t.Errorf("seq 4 = %+v, want unmatched (currency isolation)", it)
	}
	// Draft shape: "camt053/<stmtID>/<seq>", the statement account on
	// its leg, the counterparty empty.
	d := bySeq[1].Draft
	if d.ID != "camt053/STMT-M/1" || d.DebitAccount != acct || d.CreditAccount != "" ||
		d.AmountCents != 25000 || d.Currency != "EUR" {
		t.Errorf("seq 1 draft = %+v", d)
	}
	d4 := bySeq[4].Draft
	if d4.ID != "camt053/STMT-M/4" || d4.CreditAccount != acct || d4.DebitAccount != "" || d4.AmountCents != 999 {
		t.Errorf("seq 4 draft = %+v", d4)
	}
	// The import is a draft: no journal rows, no chain links, no
	// version movement.
	if _, linksAfter := l.ChainHead(); linksAfter != linksBefore {
		t.Errorf("chain links moved %d -> %d on import", linksBefore, linksAfter)
	}
}

func TestImportCAMT053CustomWindow(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, l, "w-1", acct, "equity", 4242, "EUR", base.Add(-72*time.Hour))
	doc := camt053Doc("STMT-W", "IBAN:DE89370400440532013000",
		"        <Amt Ccy=\"EUR\">42.42</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>"+base.Format("2006-01-02")+"</Dt></BookgDt>\n")
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{MatchWindow: 96 * time.Hour})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if rep.Matched != 1 || rep.Items[0].MatchedEntryID != "w-1" {
		t.Fatalf("custom window should match: %+v", rep.Items[0])
	}
}

func TestImportCAMT053Duplicate(t *testing.T) {
	l := New()
	acct := AccountID("DE89370400440532013000")
	doc := camt053Doc("STMT-D", "IBAN:DE89370400440532013000", camt053NtryIn)
	first, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("first ImportCAMT053: %v", err)
	}
	if first.DocumentSHA256 == "" {
		t.Fatal("report has no document SHA-256")
	}
	second, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("second ImportCAMT053: %v", err)
	}
	if !second.Duplicate {
		t.Error("re-import must be marked duplicate")
	}
	if !reflect.DeepEqual(first.Items, second.Items) || first.Matched != second.Matched {
		t.Error("duplicate report must replay the original report")
	}
}

func TestImportCAMT053AccountMismatch(t *testing.T) {
	l := New()
	doc := camt053Doc("STMT-X", "IBAN:DE89370400440532013000", camt053NtryIn)
	if _, err := l.ImportCAMT053("cash", []byte(doc), CAMT053ImportOptions{}); !errors.Is(err, ErrInvalidCAMT053) {
		t.Fatalf("err = %v, want ErrInvalidCAMT053", err)
	}
}

func TestImportCAMT053ExcludesPendingReview(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	if _, _, err := l.Post(JournalEntry{ID: "seed", DebitAccount: acct, CreditAccount: "equity", AmountCents: 50000, Currency: "EUR", CreatedAt: base}); err != nil {
		t.Fatalf("Post seed: %v", err)
	}
	if err := l.SetReviewThreshold(acct, 1000); err != nil {
		t.Fatalf("SetReviewThreshold: %v", err)
	}
	if _, err := l.PostTransfer(Transfer{ID: "t-pr", From: acct, To: "rent", AmountCents: 15000, Currency: "EUR"}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	doc := camt053Doc("STMT-PR", "IBAN:DE89370400440532013000",
		"        <Amt Ccy=\"EUR\">150.00</Amt>\n        <CdtDbtInd>DBIT</CdtDbtInd>\n        <BookgDt><Dt>"+time.Now().UTC().Format("2006-01-02")+"</Dt></BookgDt>\n")
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if rep.Unmatched != 1 || rep.Items[0].Status != CAMT053Unmatched {
		t.Fatalf("pending-review row must not match: %+v", rep.Items[0])
	}
}

func TestCAMT053ImportRegistrySnapshotRoundTrip(t *testing.T) {
	src := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, src, "s-1", acct, "equity", 25000, "EUR", base)
	doc := camt053Doc("STMT-S", "IBAN:DE89370400440532013000",
		"        <Amt Ccy=\"EUR\">250.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>"+base.Format("2006-01-02")+"</Dt></BookgDt>\n")
	if _, err := src.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{}); err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	var buf bytes.Buffer
	if err := src.ExportSnapshot(&buf); err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	restored, err := ImportSnapshot(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}
	if !reflect.DeepEqual(src.camt053Imports, restored.camt053Imports) {
		t.Fatal("camt053 import registry did not survive the snapshot round-trip")
	}
	// The restored registry still dedupes: re-importing the same
	// document is a duplicate on the restored ledger too.
	rep, err := restored.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("re-import on restored ledger: %v", err)
	}
	if !rep.Duplicate || rep.Matched != 1 {
		t.Fatalf("restored duplicate import = %+v, want duplicate with 1 match", rep)
	}
}

func TestParseCAMT053MultiStatement(t *testing.T) {
	// Two Stmt blocks in one document: entries sequence per statement,
	// and draft IDs stay unique across statements.
	doc := camt053Doc("STMT-A", "IBAN:DE89370400440532013000", camt053NtryIn)
	doc2 := strings.Replace(doc, "</Stmt>", "</Stmt>\n    <Stmt>\n      <Id>STMT-B</Id>\n      <Acct>\n        <Id>\n          <IBAN>DE89370400440532013000</IBAN>\n        </Id>\n      </Acct>\n      <Ntry>\n"+camt053NtryOut+"      </Ntry>\n    </Stmt>", 1)
	stmt, err := ParseCAMT053([]byte(doc2))
	if err != nil {
		t.Fatalf("ParseCAMT053: %v", err)
	}
	txns := stmt.Transactions
	if len(txns) != 2 {
		t.Fatalf("parsed %d entries, want 2", len(txns))
	}
	// Balances ride per Stmt: only STMT-A carries one (the helper's
	// OPBD); STMT-B has none.
	if len(stmt.Balances) != 1 || stmt.Balances[0].Type != CAMT052BalanceOPBD {
		t.Fatalf("balances = %+v, want the single STMT-A OPBD", stmt.Balances)
	}
	if txns[0].StmtID != "STMT-A" || txns[0].Seq != 1 || txns[1].StmtID != "STMT-B" || txns[1].Seq != 1 {
		t.Fatalf("stmt/seq = %+v", txns)
	}
	if d1, d2 := txns[0].Draft().ID, txns[1].Draft().ID; d1 == d2 {
		t.Fatalf("draft IDs collide: %q", d1)
	}
}

// --- LG-495: OPBD/CLBD balance comparison ---

// seedCAMT053BalanceLedger posts one EUR row (100.00, debit acct) at
// base: the ledger folds to 0.00 before base and 100.00 after it, so
// an OPBD at the day's start must read 0.00 and a CLBD at 14:00 must
// read 100.00.
func seedCAMT053BalanceLedger(t *testing.T) (*Ledger, AccountID, time.Time) {
	t.Helper()
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, l, "b-1", acct, "equity", 10000, "EUR", base)
	return l, acct, base
}

// camt053BalanceNtry is the single matching entry for the balance
// tests: 100.00 EUR in on the statement day, matching b-1.
func camt053BalanceNtry(day string) string {
	return "        <Amt Ccy=\"EUR\">100.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>" + day + "</Dt></BookgDt>\n"
}

func TestParseCAMT053Balances(t *testing.T) {
	doc := camt053DocBal("STMT-BAL", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "1000.00", "EUR", "CRDT", "2026-10-05"),
			camt052BalDtTm("CLBD", "1207.50", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
			camt052Bal("CLBD", "50.25", "USD", "DBIT", "2026-10-06"),
		},
		camt053NtryIn)
	stmt, err := ParseCAMT053([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT053: %v", err)
	}
	if len(stmt.Balances) != 3 {
		t.Fatalf("parsed %d balances, want 3", len(stmt.Balances))
	}
	opbd := stmt.Balances[0]
	if opbd.Type != CAMT052BalanceOPBD || opbd.Currency != "EUR" || opbd.AmountCents != 100000 {
		t.Errorf("OPBD = %+v, want OPBD/EUR/100000", opbd)
	}
	if want := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC); !opbd.At.Equal(want) {
		t.Errorf("OPBD At = %v, want %v", opbd.At, want)
	}
	clbd := stmt.Balances[1]
	if clbd.Type != CAMT052BalanceCLBD || clbd.Currency != "EUR" || clbd.AmountCents != 120750 {
		t.Errorf("CLBD = %+v, want CLBD/EUR/120750", clbd)
	}
	if want := time.Date(2026, 10, 5, 14, 0, 0, 0, time.UTC); !clbd.At.Equal(want) {
		t.Errorf("CLBD At = %v, want %v", clbd.At, want)
	}
	// A DBIT balance is a negative (debit) balance.
	usd := stmt.Balances[2]
	if usd.Type != CAMT052BalanceCLBD || usd.Currency != "USD" || usd.AmountCents != -5025 {
		t.Errorf("USD CLBD = %+v, want CLBD/USD/-5025", usd)
	}
	if len(stmt.Transactions) != 1 {
		t.Fatalf("parsed %d entries, want 1", len(stmt.Transactions))
	}

	// A balance the parser cannot fully understand rejects the whole
	// document, like a bad entry does.
	good := doc
	cases := []struct {
		name string
		mut  func(string) string
	}{
		{"bad Bal type", func(s string) string {
			// LG-498: ITBD is a valid interim type now, so the
			// rejection case uses a code no taxonomy knows.
			return strings.Replace(s, "<Cd>OPBD</Cd>", "<Cd>XXXX</Cd>", 1)
		}},
		{"duplicate OPBD same currency", func(s string) string {
			return strings.Replace(s, "<Cd>CLBD</Cd>", "<Cd>OPBD</Cd>", 1)
		}},
		{"bad Bal amount", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">1000.00</Amt>`, `<Amt Ccy="EUR">abc</Amt>`, 1)
		}},
		{"missing Bal Ccy", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">1000.00</Amt>`, `<Amt>1000.00</Amt>`, 1)
		}},
		{"missing Bal date", func(s string) string {
			return strings.Replace(s, "<Dt><Dt>2026-10-05</Dt></Dt>", "", 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCAMT053([]byte(tc.mut(good))); !errors.Is(err, ErrInvalidCAMT053) {
				t.Fatalf("err = %v, want ErrInvalidCAMT053", err)
			}
		})
	}
}

func TestImportCAMT053BalancesAgree(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	doc := camt053DocBal("STMT-AGREE", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if rep.Matched != 1 {
		t.Fatalf("matched = %d, want 1", rep.Matched)
	}
	if len(rep.Balances) != 2 {
		t.Fatalf("balances = %d, want OPBD+CLBD", len(rep.Balances))
	}
	if b := rep.Balances[0]; b.Type != CAMT052BalanceOPBD || b.Currency != "EUR" || b.AmountCents != 0 {
		t.Errorf("balances[0] = %+v, want OPBD/EUR/0", b)
	}
	if b := rep.Balances[1]; b.Type != CAMT052BalanceCLBD || b.Currency != "EUR" || b.AmountCents != 10000 {
		t.Errorf("balances[1] = %+v, want CLBD/EUR/10000", b)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (both agree with the ledger)", rep.BalanceMismatches)
	}
}

func TestImportCAMT053OPBDMismatchOnly(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The OPBD claims 55.55 but the ledger folds to 0.00 at the
	// statement start — exactly one mismatch, stamped at the OPBD
	// instant. The agreeing CLBD stays silent.
	doc := camt053DocBal("STMT-OPBD", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "55.55", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if rep.Matched != 1 {
		t.Fatalf("matched = %d, want 1", rep.Matched)
	}
	if len(rep.BalanceMismatches) != 1 {
		t.Fatalf("balance mismatches = %+v, want exactly the OPBD gap", rep.BalanceMismatches)
	}
	m := rep.BalanceMismatches[0]
	if m.Currency != "EUR" || m.ReportedCents != 5555 || m.LedgerCents != 0 {
		t.Errorf("mismatch = %+v, want EUR reported 5555 ledger 0", m)
	}
	if want := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC); !m.At.Equal(want) {
		t.Errorf("mismatch At = %v, want %v (the OPBD start)", m.At, want)
	}
}

func TestImportCAMT053CLBDMismatchOnly(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The CLBD claims 999.99 but the ledger folds to 100.00 at the
	// statement end — exactly one mismatch, stamped at the CLBD
	// instant. The agreeing OPBD stays silent.
	doc := camt053DocBal("STMT-CLBD", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "999.99", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if rep.Matched != 1 {
		t.Fatalf("matched = %d, want 1", rep.Matched)
	}
	if len(rep.BalanceMismatches) != 1 {
		t.Fatalf("balance mismatches = %+v, want exactly the CLBD gap", rep.BalanceMismatches)
	}
	m := rep.BalanceMismatches[0]
	if m.Currency != "EUR" || m.ReportedCents != 99999 || m.LedgerCents != 10000 {
		t.Errorf("mismatch = %+v, want EUR reported 99999 ledger 10000", m)
	}
	if want := time.Date(2026, 10, 5, 14, 0, 0, 0, time.UTC); !m.At.Equal(want) {
		t.Errorf("mismatch At = %v, want %v (the CLBD end)", m.At, want)
	}
}

func TestImportCAMT053BothBalancesMismatch(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// Both snapshots wrong: the OPBD gap (window-before error) and
	// the CLBD gap (in-window error) must both be reported, OPBD
	// first, each stamped at its own instant.
	doc := camt053DocBal("STMT-BOTH", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "55.55", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "999.99", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(rep.BalanceMismatches) != 2 {
		t.Fatalf("balance mismatches = %+v, want the OPBD and CLBD gaps", rep.BalanceMismatches)
	}
	opbd, clbd := rep.BalanceMismatches[0], rep.BalanceMismatches[1]
	if opbd.ReportedCents != 5555 || opbd.LedgerCents != 0 {
		t.Errorf("mismatches[0] = %+v, want the OPBD gap (reported 5555 ledger 0)", opbd)
	}
	if want := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC); !opbd.At.Equal(want) {
		t.Errorf("mismatches[0] At = %v, want %v (the OPBD start)", opbd.At, want)
	}
	if clbd.ReportedCents != 99999 || clbd.LedgerCents != 10000 {
		t.Errorf("mismatches[1] = %+v, want the CLBD gap (reported 99999 ledger 10000)", clbd)
	}
	if want := time.Date(2026, 10, 5, 14, 0, 0, 0, time.UTC); !clbd.At.Equal(want) {
		t.Errorf("mismatches[1] At = %v, want %v (the CLBD end)", clbd.At, want)
	}
}

func TestImportCAMT053MultiCurrencyBalances(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	mustPostOFX(t, l, "b-usd", acct, "equity", 5000, "USD", base)
	day := base.Format("2006-01-02")
	// Every snapshot wrong in both currencies: four mismatches in
	// document order, each against its own currency's fold.
	doc := camt053DocBal("STMT-MC", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "10.00", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "200.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
			camt052Bal("OPBD", "7.00", "USD", "CRDT", day),
			camt052BalDtTm("CLBD", "60.00", "USD", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(rep.BalanceMismatches) != 4 {
		t.Fatalf("balance mismatches = %+v, want 4", rep.BalanceMismatches)
	}
	want := []struct {
		ccy      string
		reported int64
		ledger   int64
	}{
		{"EUR", 1000, 0},
		{"EUR", 20000, 10000},
		{"USD", 700, 0},
		{"USD", 6000, 5000},
	}
	for i, w := range want {
		m := rep.BalanceMismatches[i]
		if m.Currency != w.ccy || m.ReportedCents != w.reported || m.LedgerCents != w.ledger {
			t.Errorf("mismatches[%d] = %+v, want %s reported %d ledger %d", i, m, w.ccy, w.reported, w.ledger)
		}
	}
	if at := rep.BalanceMismatches[0].At; !at.Equal(time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("mismatches[0] At = %v, want the OPBD start", at)
	}
	if at := rep.BalanceMismatches[1].At; !at.Equal(time.Date(2026, 10, 5, 14, 0, 0, 0, time.UTC)) {
		t.Errorf("mismatches[1] At = %v, want the CLBD end", at)
	}
}

func TestImportCAMT053NoBalances(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// A statement without Bal blocks imports exactly as before: no
	// balances carried, no mismatches, matching untouched.
	doc := camt053DocBal("STMT-NOBAL", "IBAN:DE89370400440532013000", nil, camt053BalanceNtry(day))
	if stmt, err := ParseCAMT053([]byte(doc)); err != nil {
		t.Fatalf("ParseCAMT053: %v", err)
	} else if len(stmt.Balances) != 0 {
		t.Fatalf("balances = %+v, want none", stmt.Balances)
	}
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if rep.Matched != 1 {
		t.Fatalf("matched = %d, want 1", rep.Matched)
	}
	if len(rep.Balances) != 0 || len(rep.BalanceMismatches) != 0 {
		t.Errorf("balances = %+v mismatches = %+v, want both empty without Bal blocks", rep.Balances, rep.BalanceMismatches)
	}
}

func TestImportCAMT053DuplicateKeepsMismatches(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	doc := camt053DocBal("STMT-DUP", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "55.55", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	first, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("first ImportCAMT053: %v", err)
	}
	if len(first.BalanceMismatches) != 1 {
		t.Fatalf("first mismatches = %+v, want exactly the OPBD gap", first.BalanceMismatches)
	}
	second, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("second ImportCAMT053: %v", err)
	}
	if !second.Duplicate {
		t.Error("re-import must be marked duplicate")
	}
	if !reflect.DeepEqual(first.Balances, second.Balances) ||
		!reflect.DeepEqual(first.BalanceMismatches, second.BalanceMismatches) {
		t.Error("duplicate report must replay the original balances and mismatches")
	}
}

// --- LG-498: ITBD/ITAV interim balance snapshots ---

func TestParseCAMT053InterimBalances(t *testing.T) {
	doc := camt053DocBal("STMT-IT", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", "2026-10-05"),
			camt052BalDtTm("ITBD", "40.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("ITBD", "60.00", "EUR", "CRDT", "2026-10-05T12:00:00Z"),
			camt052BalDtTm("ITAV", "55.00", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry("2026-10-05"))
	stmt, err := ParseCAMT053([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT053: %v", err)
	}
	if len(stmt.Balances) != 4 {
		t.Fatalf("parsed %d balances, want OPBD + 2xITBD + ITAV", len(stmt.Balances))
	}
	want := []struct {
		typ    string
		amount int64
		at     time.Time
	}{
		{CAMT052BalanceOPBD, 0, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)},
		{CAMT052BalanceITBD, 4000, time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)},
		{CAMT052BalanceITBD, 6000, time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)},
		{CAMT052BalanceITAV, 5500, time.Date(2026, 10, 5, 15, 0, 0, 0, time.UTC)},
	}
	for i, w := range want {
		b := stmt.Balances[i]
		if b.Type != w.typ || b.Currency != "EUR" || b.AmountCents != w.amount || !b.At.Equal(w.at) {
			t.Errorf("balances[%d] = %+v, want %s/EUR/%d at %v", i, b, w.typ, w.amount, w.at)
		}
	}

	// Interim snapshots keep the strict reader: an unknown type still
	// rejects the document, and two ITBD snapshots for the same
	// currency at the same instant are a duplicate — while the same
	// type at different instants (above) parses fine.
	good := doc
	cases := []struct {
		name string
		mut  func(string) string
	}{
		{"bad Bal type", func(s string) string {
			return strings.Replace(s, "<Cd>ITBD</Cd>", "<Cd>XXXX</Cd>", 1)
		}},
		{"duplicate ITBD same instant", func(s string) string {
			return strings.Replace(s, "2026-10-05T12:00:00Z", "2026-10-05T09:00:00Z", 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCAMT053([]byte(tc.mut(good))); !errors.Is(err, ErrInvalidCAMT053) {
				t.Fatalf("err = %v, want ErrInvalidCAMT053", err)
			}
		})
	}
}

func TestImportCAMT053InterimBalancesAgree(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The seeded row posts at 12:00, so the ledger folds to 0.00
	// before it and 100.00 after it: an ITBD at 09:00 claiming 0.00
	// and an ITAV at 15:00 claiming 100.00 both agree.
	doc := camt053DocBal("STMT-IT-AGREE", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("ITBD", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("ITAV", "100.00", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(rep.Balances) != 2 {
		t.Fatalf("balances = %d, want ITBD+ITAV", len(rep.Balances))
	}
	if b := rep.Balances[0]; b.Type != CAMT052BalanceITBD || b.AmountCents != 0 {
		t.Errorf("balances[0] = %+v, want ITBD/EUR/0", b)
	}
	if b := rep.Balances[1]; b.Type != CAMT052BalanceITAV || b.AmountCents != 10000 {
		t.Errorf("balances[1] = %+v, want ITAV/EUR/10000", b)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (both interim snapshots agree)", rep.BalanceMismatches)
	}
}

func TestImportCAMT053ITAVMismatchOnly(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The ITBD agrees (0.00 at 09:00, before the seeded row); the
	// ITAV claims 55.55 at 15:00 while the ledger folds to 100.00 —
	// exactly one mismatch, stamped at the ITAV instant.
	doc := camt053DocBal("STMT-ITAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("ITBD", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("ITAV", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if rep.Matched != 1 {
		t.Fatalf("matched = %d, want 1", rep.Matched)
	}
	if len(rep.BalanceMismatches) != 1 {
		t.Fatalf("balance mismatches = %+v, want exactly the ITAV gap", rep.BalanceMismatches)
	}
	m := rep.BalanceMismatches[0]
	if m.Currency != "EUR" || m.ReportedCents != 5555 || m.LedgerCents != 10000 {
		t.Errorf("mismatch = %+v, want EUR reported 5555 ledger 10000", m)
	}
	if want := time.Date(2026, 10, 5, 15, 0, 0, 0, time.UTC); !m.At.Equal(want) {
		t.Errorf("mismatch At = %v, want %v (the ITAV instant)", m.At, want)
	}
}

func TestImportCAMT053InterimMultiCurrency(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	mustPostOFX(t, l, "b-usd", acct, "equity", 5000, "USD", base)
	day := base.Format("2006-01-02")
	// One interim snapshot per currency, both wrong at 09:00 (before
	// the seeded rows): two mismatches in document order, each
	// against its own currency's fold.
	doc := camt053DocBal("STMT-IT-MC", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("ITBD", "10.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("ITAV", "7.00", "USD", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(rep.BalanceMismatches) != 2 {
		t.Fatalf("balance mismatches = %+v, want 2", rep.BalanceMismatches)
	}
	want := []struct {
		ccy      string
		reported int64
		ledger   int64
	}{
		{"EUR", 1000, 0},
		{"USD", 700, 0},
	}
	for i, w := range want {
		m := rep.BalanceMismatches[i]
		if m.Currency != w.ccy || m.ReportedCents != w.reported || m.LedgerCents != w.ledger {
			t.Errorf("mismatches[%d] = %+v, want %s reported %d ledger %d", i, m, w.ccy, w.reported, w.ledger)
		}
		if wantAt := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC); !m.At.Equal(wantAt) {
			t.Errorf("mismatches[%d] At = %v, want the 09:00 interim instant", i, m.At)
		}
	}
}

func TestImportCAMT053NoInterimBalances(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// An OPBD/CLBD-only statement behaves exactly as before: the two
	// snapshots compare as in LG-495 and no interim rows appear.
	doc := camt053DocBal("STMT-NOIT", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(rep.Balances) != 2 {
		t.Fatalf("balances = %d, want OPBD+CLBD", len(rep.Balances))
	}
	for _, b := range rep.Balances {
		if b.Type == CAMT052BalanceITBD || b.Type == CAMT052BalanceITAV {
			t.Errorf("balances = %+v, want no interim snapshots", rep.Balances)
		}
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none", rep.BalanceMismatches)
	}
}

func TestImportCAMT053DuplicateKeepsInterimMismatches(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	doc := camt053DocBal("STMT-IT-DUP", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("ITBD", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("ITAV", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	first, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("first ImportCAMT053: %v", err)
	}
	if len(first.BalanceMismatches) != 1 {
		t.Fatalf("first mismatches = %+v, want exactly the ITAV gap", first.BalanceMismatches)
	}
	second, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("second ImportCAMT053: %v", err)
	}
	if !second.Duplicate {
		t.Error("re-import must be marked duplicate")
	}
	if !reflect.DeepEqual(first.Balances, second.Balances) ||
		!reflect.DeepEqual(first.BalanceMismatches, second.BalanceMismatches) {
		t.Error("duplicate report must replay the original balances and interim mismatches")
	}
}

// --- LG-501: FWAV/CLAV available-balance parsing and comparison ---

func TestParseCAMT053AvailableBalances(t *testing.T) {
	doc := camt053DocBal("STMT-AV", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", "2026-10-05"),
			camt052BalDtTm("FWAV", "40.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("FWAV", "60.00", "EUR", "CRDT", "2026-10-05T12:00:00Z"),
			camt052BalDtTm("CLAV", "55.00", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry("2026-10-05"))
	stmt, err := ParseCAMT053([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT053: %v", err)
	}
	if len(stmt.Balances) != 4 {
		t.Fatalf("parsed %d balances, want OPBD + 2xFWAV + CLAV", len(stmt.Balances))
	}
	want := []struct {
		typ    string
		amount int64
		at     time.Time
	}{
		{CAMT052BalanceOPBD, 0, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)},
		{CAMT052BalanceFWAV, 4000, time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)},
		{CAMT052BalanceFWAV, 6000, time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)},
		{CAMT052BalanceCLAV, 5500, time.Date(2026, 10, 5, 15, 0, 0, 0, time.UTC)},
	}
	for i, w := range want {
		b := stmt.Balances[i]
		if b.Type != w.typ || b.Currency != "EUR" || b.AmountCents != w.amount || !b.At.Equal(w.at) {
			t.Errorf("balances[%d] = %+v, want %s/EUR/%d at %v", i, b, w.typ, w.amount, w.at)
		}
	}

	// Available snapshots keep the strict reader: an unknown type
	// still rejects the document — INFO and XPCD are not balance
	// types this import understands.
	good := doc
	cases := []struct {
		name string
		mut  func(string) string
	}{
		{"bad Bal type INFO", func(s string) string {
			return strings.Replace(s, "<Cd>FWAV</Cd>", "<Cd>INFO</Cd>", 1)
		}},
		{"bad Bal type XPCD", func(s string) string {
			return strings.Replace(s, "<Cd>CLAV</Cd>", "<Cd>XPCD</Cd>", 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCAMT053([]byte(tc.mut(good))); !errors.Is(err, ErrInvalidCAMT053) {
				t.Fatalf("err = %v, want ErrInvalidCAMT053", err)
			}
		})
	}
}

func TestParseCAMT053AvailableBalanceDuplicates(t *testing.T) {
	// CLAV is one per currency, like OPBD/CLBD: two CLAV rows for
	// EUR reject the document.
	dupCLAV := camt053DocBal("STMT-AV-DUPCLAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("CLAV", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
			camt052BalDtTm("CLAV", "100.00", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry("2026-10-05"))
	if _, err := ParseCAMT053([]byte(dupCLAV)); !errors.Is(err, ErrInvalidCAMT053) {
		t.Fatalf("duplicate CLAV: err = %v, want ErrInvalidCAMT053", err)
	}

	// FWAV is several per currency, one per instant, like ITBD/ITAV:
	// the same instant twice rejects, different instants parse.
	dupFWAV := camt053DocBal("STMT-AV-DUPFWAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("FWAV", "40.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("FWAV", "60.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry("2026-10-05"))
	if _, err := ParseCAMT053([]byte(dupFWAV)); !errors.Is(err, ErrInvalidCAMT053) {
		t.Fatalf("duplicate FWAV same instant: err = %v, want ErrInvalidCAMT053", err)
	}
	goodFWAV := camt053DocBal("STMT-AV-FWAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("FWAV", "40.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("FWAV", "60.00", "EUR", "CRDT", "2026-10-05T12:00:00Z"),
		},
		camt053BalanceNtry("2026-10-05"))
	if _, err := ParseCAMT053([]byte(goodFWAV)); err != nil {
		t.Fatalf("FWAV at different instants: ParseCAMT053: %v", err)
	}
}

func TestImportCAMT053AvailableBalancesAgree(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The seeded row posts at 12:00, so the ledger folds to 0.00
	// before it and 100.00 after it: a FWAV at 09:00 claiming 0.00
	// and a CLAV at 15:00 claiming 100.00 both agree.
	doc := camt053DocBal("STMT-AV-AGREE", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("FWAV", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("CLAV", "100.00", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(rep.Balances) != 2 {
		t.Fatalf("balances = %d, want FWAV+CLAV", len(rep.Balances))
	}
	if b := rep.Balances[0]; b.Type != CAMT052BalanceFWAV || b.AmountCents != 0 {
		t.Errorf("balances[0] = %+v, want FWAV/EUR/0", b)
	}
	if b := rep.Balances[1]; b.Type != CAMT052BalanceCLAV || b.AmountCents != 10000 {
		t.Errorf("balances[1] = %+v, want CLAV/EUR/10000", b)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (both available snapshots agree)", rep.BalanceMismatches)
	}
}

func TestImportCAMT053FWAVMismatchOnly(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The CLAV agrees (100.00 at 14:00, after the seeded row); the
	// FWAV claims 55.55 at 15:00 while the ledger folds to 100.00 —
	// exactly one mismatch, stamped at the FWAV instant.
	doc := camt053DocBal("STMT-FWAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("CLAV", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
			camt052BalDtTm("FWAV", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if rep.Matched != 1 {
		t.Fatalf("matched = %d, want 1", rep.Matched)
	}
	if len(rep.BalanceMismatches) != 1 {
		t.Fatalf("balance mismatches = %+v, want exactly the FWAV gap", rep.BalanceMismatches)
	}
	m := rep.BalanceMismatches[0]
	if m.Currency != "EUR" || m.ReportedCents != 5555 || m.LedgerCents != 10000 {
		t.Errorf("mismatch = %+v, want EUR reported 5555 ledger 10000", m)
	}
	if want := time.Date(2026, 10, 5, 15, 0, 0, 0, time.UTC); !m.At.Equal(want) {
		t.Errorf("mismatch At = %v, want %v (the FWAV instant)", m.At, want)
	}
}

func TestImportCAMT053AvailableMultiCurrency(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	mustPostOFX(t, l, "b-usd", acct, "equity", 5000, "USD", base)
	day := base.Format("2006-01-02")
	// One closing available snapshot per currency, both wrong at
	// 09:00 (before the seeded rows): two mismatches in document
	// order, each against its own currency's fold.
	doc := camt053DocBal("STMT-AV-MC", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("CLAV", "10.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("CLAV", "7.00", "USD", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(rep.BalanceMismatches) != 2 {
		t.Fatalf("balance mismatches = %+v, want 2", rep.BalanceMismatches)
	}
	want := []struct {
		ccy      string
		reported int64
		ledger   int64
	}{
		{"EUR", 1000, 0},
		{"USD", 700, 0},
	}
	for i, w := range want {
		m := rep.BalanceMismatches[i]
		if m.Currency != w.ccy || m.ReportedCents != w.reported || m.LedgerCents != w.ledger {
			t.Errorf("mismatches[%d] = %+v, want %s reported %d ledger %d", i, m, w.ccy, w.reported, w.ledger)
		}
		if wantAt := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC); !m.At.Equal(wantAt) {
			t.Errorf("mismatches[%d] At = %v, want the 09:00 available instant", i, m.At)
		}
	}
}

func TestImportCAMT053NoAvailableBalances(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// An OPBD/CLBD-only statement behaves exactly as before: the two
	// snapshots compare as in LG-495 and no available rows appear.
	doc := camt053DocBal("STMT-NOAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(rep.Balances) != 2 {
		t.Fatalf("balances = %d, want OPBD+CLBD", len(rep.Balances))
	}
	for _, b := range rep.Balances {
		if b.Type == CAMT052BalanceFWAV || b.Type == CAMT052BalanceCLAV {
			t.Errorf("balances = %+v, want no available snapshots", rep.Balances)
		}
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none", rep.BalanceMismatches)
	}
}

func TestImportCAMT053DuplicateKeepsAvailableMismatches(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	doc := camt053DocBal("STMT-AV-DUP", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("FWAV", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("CLAV", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	first, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("first ImportCAMT053: %v", err)
	}
	if len(first.BalanceMismatches) != 1 {
		t.Fatalf("first mismatches = %+v, want exactly the CLAV gap", first.BalanceMismatches)
	}
	second, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("second ImportCAMT053: %v", err)
	}
	if !second.Duplicate {
		t.Error("re-import must be marked duplicate")
	}
	if !reflect.DeepEqual(first.Balances, second.Balances) ||
		!reflect.DeepEqual(first.BalanceMismatches, second.BalanceMismatches) {
		t.Error("duplicate report must replay the original balances and available mismatches")
	}
}

// --- LG-503: PRCD previously closed balance parsing and comparison ---

func TestParseCAMT053PreviouslyClosedBalance(t *testing.T) {
	doc := camt053DocBal("STMT-PRCD", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", "2026-10-05"),
			camt052BalDtTm("PRCD", "90.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry("2026-10-05"))
	stmt, err := ParseCAMT053([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT053: %v", err)
	}
	if len(stmt.Balances) != 2 {
		t.Fatalf("parsed %d balances, want OPBD + PRCD", len(stmt.Balances))
	}
	want := []struct {
		typ    string
		amount int64
		at     time.Time
	}{
		{CAMT052BalanceOPBD, 0, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)},
		{CAMT052BalancePRCD, 9000, time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)},
	}
	for i, w := range want {
		b := stmt.Balances[i]
		if b.Type != w.typ || b.Currency != "EUR" || b.AmountCents != w.amount || !b.At.Equal(w.at) {
			t.Errorf("balances[%d] = %+v, want %s/EUR/%d at %v", i, b, w.typ, w.amount, w.at)
		}
	}

	// PRCD joins the accepted types, but the strict reader stays
	// strict: an unknown type still rejects the document — INFO and
	// XPCD are not balance types this import understands.
	good := doc
	cases := []struct {
		name string
		mut  func(string) string
	}{
		{"bad Bal type INFO", func(s string) string {
			return strings.Replace(s, "<Cd>PRCD</Cd>", "<Cd>INFO</Cd>", 1)
		}},
		{"bad Bal type XPCD", func(s string) string {
			return strings.Replace(s, "<Cd>PRCD</Cd>", "<Cd>XPCD</Cd>", 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCAMT053([]byte(tc.mut(good))); !errors.Is(err, ErrInvalidCAMT053) {
				t.Fatalf("err = %v, want ErrInvalidCAMT053", err)
			}
		})
	}
}

func TestParseCAMT053PreviouslyClosedBalanceDuplicate(t *testing.T) {
	// PRCD is one per currency, like OPBD/CLBD: two PRCD rows for
	// EUR reject the document, even at different instants.
	dup := camt053DocBal("STMT-PRCD-DUP", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("PRCD", "90.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("PRCD", "95.00", "EUR", "CRDT", "2026-10-05T11:00:00Z"),
		},
		camt053BalanceNtry("2026-10-05"))
	if _, err := ParseCAMT053([]byte(dup)); !errors.Is(err, ErrInvalidCAMT053) {
		t.Fatalf("duplicate PRCD: err = %v, want ErrInvalidCAMT053", err)
	}
}

func TestImportCAMT053PreviouslyClosedBalanceAgrees(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The seeded row posts at 12:00, so the ledger folds to 0.00
	// before it: an OPBD at the day's start and a PRCD at 09:00,
	// both claiming 0.00, agree.
	doc := camt053DocBal("STMT-PRCD-AGREE", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("PRCD", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(rep.Balances) != 2 {
		t.Fatalf("balances = %d, want OPBD+PRCD", len(rep.Balances))
	}
	if b := rep.Balances[1]; b.Type != CAMT052BalancePRCD || b.AmountCents != 0 {
		t.Errorf("balances[1] = %+v, want PRCD/EUR/0", b)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (both opening anchors agree)", rep.BalanceMismatches)
	}
}

func TestImportCAMT053PRCDMismatchOnly(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The OPBD agrees (0.00 at the statement start); the PRCD claims
	// 55.55 at 15:00 while the ledger folds to 100.00 — exactly one
	// mismatch, stamped at the PRCD instant.
	doc := camt053DocBal("STMT-PRCD", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("PRCD", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if rep.Matched != 1 {
		t.Fatalf("matched = %d, want 1", rep.Matched)
	}
	if len(rep.BalanceMismatches) != 1 {
		t.Fatalf("balance mismatches = %+v, want exactly the PRCD gap", rep.BalanceMismatches)
	}
	m := rep.BalanceMismatches[0]
	if m.Currency != "EUR" || m.ReportedCents != 5555 || m.LedgerCents != 10000 {
		t.Errorf("mismatch = %+v, want EUR reported 5555 ledger 10000", m)
	}
	if want := time.Date(2026, 10, 5, 15, 0, 0, 0, time.UTC); !m.At.Equal(want) {
		t.Errorf("mismatch At = %v, want %v (the PRCD instant)", m.At, want)
	}
}

func TestImportCAMT053DualOpeningAnchors(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// Both anchors agree: OPBD 0.00 at the start, PRCD 0.00 at
	// 09:00 (before the seeded row) — no mismatch.
	agree := camt053DocBal("STMT-DUAL-AGREE", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("PRCD", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(agree), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053 (agree): %v", err)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (both anchors agree)", rep.BalanceMismatches)
	}

	// Both anchors disagree: OPBD claims 10.00 at the start (the
	// ledger folds to 0.00) and PRCD claims 55.55 at 15:00 (the
	// ledger folds to 100.00) — two mismatches, OPBD first.
	disagree := camt053DocBal("STMT-DUAL-GAP", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "10.00", "EUR", "CRDT", day),
			camt052BalDtTm("PRCD", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err = l.ImportCAMT053(acct, []byte(disagree), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053 (disagree): %v", err)
	}
	if len(rep.BalanceMismatches) != 2 {
		t.Fatalf("balance mismatches = %+v, want the OPBD gap and the PRCD gap", rep.BalanceMismatches)
	}
	want := []struct {
		reported int64
		ledger   int64
		at       time.Time
	}{
		{1000, 0, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)},
		{5555, 10000, time.Date(2026, 10, 5, 15, 0, 0, 0, time.UTC)},
	}
	for i, w := range want {
		m := rep.BalanceMismatches[i]
		if m.Currency != "EUR" || m.ReportedCents != w.reported || m.LedgerCents != w.ledger || !m.At.Equal(w.at) {
			t.Errorf("mismatches[%d] = %+v, want EUR reported %d ledger %d at %v", i, m, w.reported, w.ledger, w.at)
		}
	}
}

func TestImportCAMT053NoPreviouslyClosedBalance(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	// An OPBD/CLBD-only statement behaves exactly as before: the two
	// snapshots compare as in LG-495 and no PRCD row appears.
	doc := camt053DocBal("STMT-NOPRCD", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(rep.Balances) != 2 {
		t.Fatalf("balances = %d, want OPBD+CLBD", len(rep.Balances))
	}
	for _, b := range rep.Balances {
		if b.Type == CAMT052BalancePRCD {
			t.Errorf("balances = %+v, want no PRCD snapshot", rep.Balances)
		}
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none", rep.BalanceMismatches)
	}
}

func TestImportCAMT053DuplicateKeepsPRCDMismatch(t *testing.T) {
	l, acct, base := seedCAMT053BalanceLedger(t)
	day := base.Format("2006-01-02")
	doc := camt053DocBal("STMT-PRCD-DUP", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("PRCD", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	first, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("first ImportCAMT053: %v", err)
	}
	if len(first.BalanceMismatches) != 1 {
		t.Fatalf("first mismatches = %+v, want exactly the PRCD gap", first.BalanceMismatches)
	}
	second, err := l.ImportCAMT053(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("second ImportCAMT053: %v", err)
	}
	if !second.Duplicate {
		t.Error("re-import must be marked duplicate")
	}
	if !reflect.DeepEqual(first.Balances, second.Balances) ||
		!reflect.DeepEqual(first.BalanceMismatches, second.BalanceMismatches) {
		t.Error("duplicate report must replay the original balances and PRCD mismatch")
	}
}
