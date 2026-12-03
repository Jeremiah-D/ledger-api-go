package ledger

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// camt052Doc renders a realistic camt.052.001.02 intraday account
// report document for the given Rpt Id and account (IBAN: prefix
// means the IBAN shape, else Other/Id) with the given Bal blocks and
// Ntry bodies. It carries the official default namespace so the test
// proves the namespace, and includes the GrpHdr a real bank report
// carries.
func camt052Doc(rptID, acct string, bals []string, entries ...string) string {
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	sb.WriteString(`<Document xmlns="urn:iso:std:iso:20022:tech:xsd:camt.052.001.02">` + "\n")
	sb.WriteString("  <BkToCstmrAcctRpt>\n    <GrpHdr>\n      <MsgId>MSG-20261016-052</MsgId>\n      <CreDtTm>2026-10-16T08:00:00Z</CreDtTm>\n    </GrpHdr>\n    <Rpt>\n")
	sb.WriteString("      <Id>" + rptID + "</Id>\n")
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
	sb.WriteString("    </Rpt>\n  </BkToCstmrAcctRpt>\n</Document>\n")
	return sb.String()
}

// camt052Bal renders one Bal block with a date-only Dt.
func camt052Bal(typ, amt, ccy, ind, dt string) string {
	return "      <Bal>\n" +
		"        <Tp><CdOrPrtry><Cd>" + typ + "</Cd></CdOrPrtry></Tp>\n" +
		"        <Amt Ccy=\"" + ccy + "\">" + amt + "</Amt>\n" +
		"        <CdtDbtInd>" + ind + "</CdtDbtInd>\n" +
		"        <Dt><Dt>" + dt + "</Dt></Dt>\n" +
		"      </Bal>\n"
}

// camt052BalDtTm renders one Bal block with a datetime DtTm.
func camt052BalDtTm(typ, amt, ccy, ind, dtTm string) string {
	return "      <Bal>\n" +
		"        <Tp><CdOrPrtry><Cd>" + typ + "</Cd></CdOrPrtry></Tp>\n" +
		"        <Amt Ccy=\"" + ccy + "\">" + amt + "</Amt>\n" +
		"        <CdtDbtInd>" + ind + "</CdtDbtInd>\n" +
		"        <Dt><DtTm>" + dtTm + "</DtTm></Dt>\n" +
		"      </Bal>\n"
}

func TestParseCAMT052SampleVector(t *testing.T) {
	doc := camt052Doc("RPT-2026-10-16", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "1000.00", "EUR", "CRDT", "2026-10-05"),
			camt052Bal("CLBD", "1207.50", "EUR", "CRDT", "2026-10-06"),
			camt052Bal("CLBD", "50.25", "USD", "DBIT", "2026-10-06"),
		},
		camt053NtryIn, camt053NtryOut)
	stmt, err := ParseCAMT052([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT052: %v", err)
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
	// A DBIT balance is a negative (debit) balance.
	usd := stmt.Balances[2]
	if usd.Type != CAMT052BalanceCLBD || usd.Currency != "USD" || usd.AmountCents != -5025 {
		t.Errorf("USD CLBD = %+v, want CLBD/USD/-5025", usd)
	}
	if len(stmt.Transactions) != 2 {
		t.Fatalf("parsed %d entries, want 2", len(stmt.Transactions))
	}
	in := stmt.Transactions[0]
	if in.Account != "DE89370400440532013000" || in.Currency != "EUR" || in.StmtID != "RPT-2026-10-16" || in.Seq != 1 {
		t.Errorf("in entry identity = %+v", in)
	}
	if in.Direction != CAMT053DirectionIn || in.AmountCents != 25000 {
		t.Errorf("in entry = dir %q amount %d, want in/25000", in.Direction, in.AmountCents)
	}
	if in.Memo != "Invoice 1042 | October services" || in.EndToEndID != "E2E-INV-1042" {
		t.Errorf("in memo/e2e = %q/%q", in.Memo, in.EndToEndID)
	}
	out := stmt.Transactions[1]
	if out.Direction != CAMT053DirectionOut || out.AmountCents != 4250 {
		t.Errorf("out entry = dir %q amount %d, want out/4250", out.Direction, out.AmountCents)
	}
	// The +02:00 datetime normalizes to UTC.
	if want := time.Date(2026, 10, 15, 12, 30, 0, 0, time.UTC); !out.PostedAt.Equal(want) {
		t.Errorf("out PostedAt = %v, want %v", out.PostedAt, want)
	}
}

func TestParseCAMT052OtherAccountID(t *testing.T) {
	doc := camt052Doc("RPT-9", "cash",
		[]string{camt052Bal("OPBD", "0.00", "USD", "CRDT", "2026-10-05")},
		camt053NtryIn)
	stmt, err := ParseCAMT052([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT052: %v", err)
	}
	if len(stmt.Transactions) != 1 || stmt.Transactions[0].Account != "cash" {
		t.Fatalf("account = %+v, want cash", stmt.Transactions)
	}
}

func TestParseCAMT052Rejects(t *testing.T) {
	good := camt052Doc("RPT-1", "IBAN:DE89370400440532013000",
		[]string{camt052Bal("OPBD", "1000.00", "EUR", "CRDT", "2026-10-05")},
		camt053NtryIn)
	cases := []struct {
		name string
		mut  func(string) string
	}{
		{"empty", func(string) string { return "  \n" }},
		{"not XML", func(string) string { return "<Document><broken" }},
		{"no Rpt", func(s string) string { return strings.Replace(s, "<Rpt>", "<Nope>", 1) }},
		{"Rpt without Id", func(s string) string { return strings.Replace(s, "<Id>RPT-1</Id>", "<Id></Id>", 1) }},
		{"bad Bal type", func(s string) string {
			// LG-499: ITBD is a valid interim type now, so the
			// rejection case uses a type no balance taxonomy knows.
			return strings.Replace(s, "<Cd>OPBD</Cd>", "<Cd>XXXX</Cd>", 1)
		}},
		{"bad Bal amount", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">1000.00</Amt>`, `<Amt Ccy="EUR">abc</Amt>`, 1)
		}},
		{"missing Bal Ccy", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">1000.00</Amt>`, `<Amt>1000.00</Amt>`, 1)
		}},
		{"bad Bal Ccy", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">1000.00</Amt>`, `<Amt Ccy="EURO">1000.00</Amt>`, 1)
		}},
		{"missing Bal date", func(s string) string {
			return strings.Replace(s, "<Dt><Dt>2026-10-05</Dt></Dt>", "", 1)
		}},
		{"missing Ntry Amt", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">250.00</Amt>`, "", 1)
		}},
		{"bad Ntry Amt", func(s string) string {
			return strings.Replace(s, `<Amt Ccy="EUR">250.00</Amt>`, `<Amt Ccy="EUR">abc</Amt>`, 1)
		}},
		{"missing booking date", func(s string) string {
			s = strings.Replace(s, "<BookgDt><Dt>2026-10-15</Dt></BookgDt>", "", 1)
			return strings.Replace(s, "<ValDt><Dt>2026-10-15</Dt></ValDt>", "", 1)
		}},
		{"zero Ntry", func(s string) string {
			return camt052Doc("RPT-1", "IBAN:DE89370400440532013000",
				[]string{camt052Bal("OPBD", "1000.00", "EUR", "CRDT", "2026-10-05")})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCAMT052([]byte(tc.mut(good))); !errors.Is(err, ErrInvalidCAMT052) {
				t.Fatalf("err = %v, want ErrInvalidCAMT052", err)
			}
		})
	}
}

func TestImportCAMT052MatchStates(t *testing.T) {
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
	// OPBD at midnight: only the far entry (4242) predates it.
	// CLBD at 14:00: all four EUR rows fold in (447.96); the USD row
	// folds to 9.99. Both agree with the ledger: no mismatches.
	doc := camt052Doc("RPT-M", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "42.42", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "447.96", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
			camt052BalDtTm("CLBD", "9.99", "USD", "CRDT", "2026-10-05T14:00:00Z"),
		},
		ntry("250.00", "EUR", "CRDT", day),
		ntry("77.77", "EUR", "CRDT", day),
		ntry("42.42", "EUR", "CRDT", day),
		ntry("9.99", "EUR", "DBIT", day),
	)
	_, linksBefore := l.ChainHead()
	versionBefore := l.Version()
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
	}
	if rep.Matched != 1 || rep.Mismatched != 1 || rep.Unmatched != 2 {
		t.Fatalf("summary = %+v, want 1/1/2 matched/mismatched/unmatched", rep)
	}
	if rep.Duplicate {
		t.Error("first import must not be a duplicate")
	}
	if len(rep.Balances) != 3 {
		t.Fatalf("balances = %d, want 3", len(rep.Balances))
	}
	if b := rep.Balances[0]; b.Type != CAMT052BalanceOPBD || b.Currency != "EUR" || b.AmountCents != 4242 {
		t.Errorf("balances[0] = %+v, want OPBD/EUR/4242", b)
	}
	if b := rep.Balances[1]; b.Type != CAMT052BalanceCLBD || b.Currency != "EUR" || b.AmountCents != 44796 {
		t.Errorf("balances[1] = %+v, want CLBD/EUR/44796", b)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (CLBD agrees with the ledger)", rep.BalanceMismatches)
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
	// The import is a draft: no journal rows, no chain links, no
	// version movement.
	if _, linksAfter := l.ChainHead(); linksAfter != linksBefore {
		t.Errorf("chain links moved %d -> %d on import", linksBefore, linksAfter)
	}
	if v := l.Version(); v != versionBefore {
		t.Errorf("version moved %d -> %d on import", versionBefore, v)
	}
}

func TestImportCAMT052BalanceMismatch(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, l, "b-1", acct, "equity", 10000, "EUR", base)
	day := base.Format("2006-01-02")
	// The CLBD claims 999.99 but the ledger folds to 100.00, and the
	// OPBD claims 55.55 but the ledger folds to 0.00 at the window
	// start — both are compared (LG-496), so the import must still
	// succeed and report both gaps, the opening one first.
	doc := camt052Doc("RPT-B", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "55.55", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "999.99", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		"        <Amt Ccy=\"EUR\">100.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>"+day+"</Dt></BookgDt>\n")
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
	}
	if rep.Matched != 1 {
		t.Fatalf("matched = %d, want 1", rep.Matched)
	}
	if len(rep.BalanceMismatches) != 2 {
		t.Fatalf("balance mismatches = %+v, want exactly the OPBD gap then the CLBD gap", rep.BalanceMismatches)
	}
	opbd := rep.BalanceMismatches[0]
	if opbd.Currency != "EUR" || opbd.ReportedCents != 5555 || opbd.LedgerCents != 0 {
		t.Errorf("OPBD mismatch = %+v, want EUR reported 5555 ledger 0", opbd)
	}
	if want := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC); !opbd.At.Equal(want) {
		t.Errorf("OPBD mismatch At = %v, want %v (the window start)", opbd.At, want)
	}
	m := rep.BalanceMismatches[1]
	if m.Currency != "EUR" || m.ReportedCents != 99999 || m.LedgerCents != 10000 {
		t.Errorf("CLBD mismatch = %+v, want EUR reported 99999 ledger 10000", m)
	}
	if want := time.Date(2026, 10, 5, 14, 0, 0, 0, time.UTC); !m.At.Equal(want) {
		t.Errorf("CLBD mismatch At = %v, want %v", m.At, want)
	}
}

// TestImportCAMT052OPBDAndCLBDConsistent (LG-496): when both the
// OPBD and the CLBD agree with the ledger fold, the report carries
// no balance mismatches at all.
func TestImportCAMT052OPBDAndCLBDConsistent(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, l, "c-1", acct, "equity", 10000, "EUR", base)
	day := base.Format("2006-01-02")
	doc := camt052Doc("RPT-C", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		"        <Amt Ccy=\"EUR\">100.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>"+day+"</Dt></BookgDt>\n")
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (OPBD and CLBD both agree)", rep.BalanceMismatches)
	}
}

// TestImportCAMT052OPBDMismatchOnly (LG-496): only the OPBD is wrong
// — exactly one mismatch, stamped at the window start (Since).
func TestImportCAMT052OPBDMismatchOnly(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, l, "o-1", acct, "equity", 10000, "EUR", base)
	day := base.Format("2006-01-02")
	doc := camt052Doc("RPT-O", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "55.55", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		"        <Amt Ccy=\"EUR\">100.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>"+day+"</Dt></BookgDt>\n")
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
	}
	if len(rep.BalanceMismatches) != 1 {
		t.Fatalf("balance mismatches = %+v, want exactly the OPBD gap", rep.BalanceMismatches)
	}
	m := rep.BalanceMismatches[0]
	if m.Currency != "EUR" || m.ReportedCents != 5555 || m.LedgerCents != 0 {
		t.Errorf("mismatch = %+v, want EUR reported 5555 ledger 0", m)
	}
	if want := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC); !m.At.Equal(want) {
		t.Errorf("mismatch At = %v, want %v (the OPBD instant, Since)", m.At, want)
	}
}

// TestImportCAMT052OPBDValueDatedLaterRow (LG-496): a journal row
// posted after the OPBD instant does not fold into the opening
// balance — only the row predating the window start counts.
func TestImportCAMT052OPBDValueDatedLaterRow(t *testing.T) {
	l := New()
	acct := AccountID("DE89370400440532013000")
	// Row A predates the window; row B lands inside it.
	mustPostOFX(t, l, "v-a", acct, "equity", 3000, "EUR", time.Date(2026, 10, 4, 10, 0, 0, 0, time.UTC))
	mustPostOFX(t, l, "v-b", acct, "equity", 7000, "EUR", time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC))
	doc := camt052Doc("RPT-V", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "30.00", "EUR", "CRDT", "2026-10-05"),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		"        <Amt Ccy=\"EUR\">30.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>2026-10-04</Dt></BookgDt>\n",
		"        <Amt Ccy=\"EUR\">70.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>2026-10-05</Dt></BookgDt>\n")
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
	}
	if rep.Matched != 2 {
		t.Fatalf("matched = %d, want 2", rep.Matched)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (later row is not opening balance)", rep.BalanceMismatches)
	}
}

// TestImportCAMT052OPBDDuplicate (LG-496): a re-import replays the
// original report, OPBD mismatch included, marked Duplicate.
func TestImportCAMT052OPBDDuplicate(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, l, "d-1", acct, "equity", 10000, "EUR", base)
	day := base.Format("2006-01-02")
	doc := camt052Doc("RPT-OD", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "55.55", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		"        <Amt Ccy=\"EUR\">100.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>"+day+"</Dt></BookgDt>\n")
	first, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("first ImportCAMT052: %v", err)
	}
	if len(first.BalanceMismatches) != 1 {
		t.Fatalf("first balance mismatches = %+v, want exactly the OPBD gap", first.BalanceMismatches)
	}
	second, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("second ImportCAMT052: %v", err)
	}
	if !second.Duplicate {
		t.Error("re-import must be marked duplicate")
	}
	if !reflect.DeepEqual(first.BalanceMismatches, second.BalanceMismatches) {
		t.Errorf("duplicate mismatches = %+v, want the original %+v", second.BalanceMismatches, first.BalanceMismatches)
	}
}

// TestImportCAMT052OPBDMultiCurrency (LG-496): the OPBD comparison
// runs per currency — a wrong OPBD in EUR and one in USD report as
// two mismatches, in document order, while agreeing CLBDs stay quiet.
func TestImportCAMT052OPBDMultiCurrency(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, l, "mc-eur", acct, "equity", 10000, "EUR", base)
	mustPostOFX(t, l, "mc-usd", acct, "equity", 5000, "USD", base)
	day := base.Format("2006-01-02")
	doc := camt052Doc("RPT-MC", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "55.55", "EUR", "CRDT", day),
			camt052Bal("OPBD", "20.00", "USD", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
			camt052BalDtTm("CLBD", "50.00", "USD", "CRDT", "2026-10-05T14:00:00Z"),
		},
		"        <Amt Ccy=\"EUR\">100.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>"+day+"</Dt></BookgDt>\n",
		"        <Amt Ccy=\"USD\">50.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>"+day+"</Dt></BookgDt>\n")
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
	}
	if len(rep.BalanceMismatches) != 2 {
		t.Fatalf("balance mismatches = %+v, want the two OPBD gaps", rep.BalanceMismatches)
	}
	eur := rep.BalanceMismatches[0]
	if eur.Currency != "EUR" || eur.ReportedCents != 5555 || eur.LedgerCents != 0 {
		t.Errorf("mismatches[0] = %+v, want EUR reported 5555 ledger 0", eur)
	}
	usd := rep.BalanceMismatches[1]
	if usd.Currency != "USD" || usd.ReportedCents != 2000 || usd.LedgerCents != 0 {
		t.Errorf("mismatches[1] = %+v, want USD reported 2000 ledger 0", usd)
	}
	since := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	if !eur.At.Equal(since) || !usd.At.Equal(since) {
		t.Errorf("mismatch At = %v/%v, want both %v (Since)", eur.At, usd.At, since)
	}
}

func TestImportCAMT052Duplicate(t *testing.T) {
	l := New()
	acct := AccountID("DE89370400440532013000")
	doc := camt052Doc("RPT-D", "IBAN:DE89370400440532013000",
		[]string{camt052Bal("OPBD", "0.00", "EUR", "CRDT", "2026-10-05")},
		camt053NtryIn)
	first, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("first ImportCAMT052: %v", err)
	}
	if first.DocumentSHA256 == "" {
		t.Fatal("report has no document SHA-256")
	}
	second, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("second ImportCAMT052: %v", err)
	}
	if !second.Duplicate {
		t.Error("re-import must be marked duplicate")
	}
	if !reflect.DeepEqual(first.Items, second.Items) || !reflect.DeepEqual(first.Balances, second.Balances) ||
		first.Matched != second.Matched {
		t.Error("duplicate report must replay the original report")
	}
}

func TestImportCAMT052AccountMismatch(t *testing.T) {
	l := New()
	doc := camt052Doc("RPT-X", "IBAN:DE89370400440532013000",
		[]string{camt052Bal("OPBD", "0.00", "EUR", "CRDT", "2026-10-05")},
		camt053NtryIn)
	if _, err := l.ImportCAMT052("cash", []byte(doc), CAMT053ImportOptions{}); !errors.Is(err, ErrInvalidCAMT052) {
		t.Fatalf("err = %v, want ErrInvalidCAMT052", err)
	}
}

func TestImportCAMT052CustomWindow(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, l, "w-1", acct, "equity", 4242, "EUR", base.Add(-72*time.Hour))
	doc := camt052Doc("RPT-W", "IBAN:DE89370400440532013000",
		[]string{camt052Bal("OPBD", "0.00", "EUR", "CRDT", "2026-10-02")},
		"        <Amt Ccy=\"EUR\">42.42</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>"+base.Format("2006-01-02")+"</Dt></BookgDt>\n")
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{MatchWindow: 96 * time.Hour})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
	}
	if rep.Matched != 1 || rep.Items[0].MatchedEntryID != "w-1" {
		t.Fatalf("custom window should match: %+v", rep.Items[0])
	}
}

func TestImportCAMT052RoundTrip(t *testing.T) {
	// ParseCAMT052 is the inverse of RenderCAMT052Report: export a
	// report from the journal, then import the exact bytes back —
	// every entry matches and the CLBD agrees with the ledger.
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("ops-rt")
	mustPostOFX(t, l, "rt-1", acct, "equity", 25000, "EUR", base)
	mustPostOFX(t, l, "rt-2", "equity", acct, 4250, "EUR", base.Add(time.Hour))
	since := base.Add(-time.Hour)
	until := base.Add(24 * time.Hour)
	doc, err := l.ExportCAMT052(CAMT052ReportOptions{
		Account: acct, RptID: "RPT-RT", Since: since, Until: until,
	})
	if err != nil {
		t.Fatalf("ExportCAMT052: %v", err)
	}
	rep, err := l.ImportCAMT052(acct, doc, CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052 of own export: %v", err)
	}
	if rep.Matched != 2 || rep.Mismatched != 0 || rep.Unmatched != 0 {
		t.Fatalf("summary = %+v, want 2/0/0 matched/mismatched/unmatched", rep)
	}
	if len(rep.Balances) != 2 {
		t.Fatalf("balances = %d, want OPBD+CLBD", len(rep.Balances))
	}
	if b := rep.Balances[0]; b.Type != CAMT052BalanceOPBD || b.AmountCents != 0 {
		t.Errorf("OPBD = %+v, want 0 (no rows before since)", b)
	}
	if b := rep.Balances[1]; b.Type != CAMT052BalanceCLBD || b.AmountCents != 20750 {
		t.Errorf("CLBD = %+v, want 20750 (25000 - 4250)", b)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none on a round-trip", rep.BalanceMismatches)
	}
}

func TestCAMT052ImportRegistrySnapshotRoundTrip(t *testing.T) {
	src := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, src, "s-1", acct, "equity", 25000, "EUR", base)
	doc := camt052Doc("RPT-S", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", "2026-10-05"),
			camt052BalDtTm("CLBD", "250.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		"        <Amt Ccy=\"EUR\">250.00</Amt>\n        <CdtDbtInd>CRDT</CdtDbtInd>\n        <BookgDt><Dt>"+base.Format("2006-01-02")+"</Dt></BookgDt>\n")
	if _, err := src.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{}); err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
	}
	var buf bytes.Buffer
	if err := src.ExportSnapshot(&buf); err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	restored, err := ImportSnapshot(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}
	if !reflect.DeepEqual(src.camt052Imports, restored.camt052Imports) {
		t.Fatal("camt052 import registry did not survive the snapshot round-trip")
	}
	// The restored registry still dedupes: re-importing the same
	// document is a duplicate on the restored ledger too.
	rep, err := restored.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("re-import on restored ledger: %v", err)
	}
	if !rep.Duplicate || rep.Matched != 1 {
		t.Fatalf("restored duplicate import = %+v, want duplicate with 1 match", rep)
	}
}

// --- LG-499: ITBD/ITAV interim balance snapshots (camt.052) ---

// seedCAMT052BalanceLedger posts one EUR row (100.00, debit acct) at
// base: the ledger folds to 0.00 before base and 100.00 after it, so
// an ITBD at 09:00 must read 0.00 and an ITAV at 15:00 must read
// 100.00 — the camt.053 balance tests' seed, on the camt.052 import.
func seedCAMT052BalanceLedger(t *testing.T) (*Ledger, AccountID, time.Time) {
	t.Helper()
	l := New()
	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	acct := AccountID("DE89370400440532013000")
	mustPostOFX(t, l, "b-1", acct, "equity", 10000, "EUR", base)
	return l, acct, base
}

func TestParseCAMT052InterimBalances(t *testing.T) {
	doc := camt052Doc("RPT-IT", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", "2026-10-05"),
			camt052BalDtTm("ITBD", "40.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("ITBD", "60.00", "EUR", "CRDT", "2026-10-05T12:00:00Z"),
			camt052BalDtTm("ITAV", "55.00", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053NtryIn)
	stmt, err := ParseCAMT052([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT052: %v", err)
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
			if _, err := ParseCAMT052([]byte(tc.mut(good))); !errors.Is(err, ErrInvalidCAMT052) {
				t.Fatalf("err = %v, want ErrInvalidCAMT052", err)
			}
		})
	}
}

func TestImportCAMT052InterimBalancesAgree(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The seeded row posts at 12:00, so the ledger folds to 0.00
	// before it and 100.00 after it: an ITBD at 09:00 claiming 0.00
	// and an ITAV at 15:00 claiming 100.00 both agree.
	doc := camt052Doc("RPT-IT-AGREE", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("ITBD", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("ITAV", "100.00", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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

func TestImportCAMT052ITAVMismatchOnly(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The ITBD agrees (0.00 at 09:00, before the seeded row); the
	// ITAV claims 55.55 at 15:00 while the ledger folds to 100.00 —
	// exactly one mismatch, stamped at the ITAV instant.
	doc := camt052Doc("RPT-ITAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("ITBD", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("ITAV", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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

func TestImportCAMT052InterimMultiCurrency(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	mustPostOFX(t, l, "b-usd", acct, "equity", 5000, "USD", base)
	day := base.Format("2006-01-02")
	// One interim snapshot per currency, both wrong at 09:00 (before
	// the seeded rows): two mismatches in document order, each
	// against its own currency's fold.
	doc := camt052Doc("RPT-IT-MC", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("ITBD", "10.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("ITAV", "7.00", "USD", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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

func TestImportCAMT052NoInterimBalances(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	// An OPBD/CLBD-only report behaves exactly as before: the two
	// snapshots compare as in LG-496 and no interim rows appear.
	doc := camt052Doc("RPT-NOIT", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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

func TestImportCAMT052DuplicateKeepsInterimMismatches(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	doc := camt052Doc("RPT-IT-DUP", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("ITBD", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("ITAV", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	first, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("first ImportCAMT052: %v", err)
	}
	if len(first.BalanceMismatches) != 1 {
		t.Fatalf("first mismatches = %+v, want exactly the ITAV gap", first.BalanceMismatches)
	}
	second, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("second ImportCAMT052: %v", err)
	}
	if !second.Duplicate {
		t.Error("re-import must be marked duplicate")
	}
	if !reflect.DeepEqual(first.Balances, second.Balances) ||
		!reflect.DeepEqual(first.BalanceMismatches, second.BalanceMismatches) {
		t.Error("duplicate report must replay the original balances and interim mismatches")
	}
}

// --- LG-502: FWAV/CLAV available-balance parsing and comparison (camt.052) ---

func TestParseCAMT052AvailableBalances(t *testing.T) {
	doc := camt052Doc("RPT-AV", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", "2026-10-05"),
			camt052BalDtTm("FWAV", "40.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("FWAV", "60.00", "EUR", "CRDT", "2026-10-05T12:00:00Z"),
			camt052BalDtTm("CLAV", "55.00", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053NtryIn)
	stmt, err := ParseCAMT052([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT052: %v", err)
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
			if _, err := ParseCAMT052([]byte(tc.mut(good))); !errors.Is(err, ErrInvalidCAMT052) {
				t.Fatalf("err = %v, want ErrInvalidCAMT052", err)
			}
		})
	}
}

func TestParseCAMT052AvailableBalanceDuplicates(t *testing.T) {
	// CLAV is one per currency, like OPBD/CLBD: two CLAV rows for
	// EUR reject the document.
	dupCLAV := camt052Doc("RPT-AV-DUPCLAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("CLAV", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
			camt052BalDtTm("CLAV", "100.00", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053NtryIn)
	if _, err := ParseCAMT052([]byte(dupCLAV)); !errors.Is(err, ErrInvalidCAMT052) {
		t.Fatalf("duplicate CLAV: err = %v, want ErrInvalidCAMT052", err)
	}

	// FWAV is several per currency, one per instant, like ITBD/ITAV:
	// the same instant twice rejects, different instants parse.
	dupFWAV := camt052Doc("RPT-AV-DUPFWAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("FWAV", "40.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("FWAV", "60.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053NtryIn)
	if _, err := ParseCAMT052([]byte(dupFWAV)); !errors.Is(err, ErrInvalidCAMT052) {
		t.Fatalf("duplicate FWAV same instant: err = %v, want ErrInvalidCAMT052", err)
	}
	goodFWAV := camt052Doc("RPT-AV-FWAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("FWAV", "40.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("FWAV", "60.00", "EUR", "CRDT", "2026-10-05T12:00:00Z"),
		},
		camt053NtryIn)
	if _, err := ParseCAMT052([]byte(goodFWAV)); err != nil {
		t.Fatalf("FWAV at different instants: ParseCAMT052: %v", err)
	}
}

func TestImportCAMT052AvailableBalancesAgree(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The seeded row posts at 12:00, so the ledger folds to 0.00
	// before it and 100.00 after it: a FWAV at 09:00 claiming 0.00
	// and a CLAV at 15:00 claiming 100.00 both agree.
	doc := camt052Doc("RPT-AV-AGREE", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("FWAV", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("CLAV", "100.00", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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

func TestImportCAMT052FWAVMismatchOnly(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The CLAV agrees (100.00 at 14:00, after the seeded row); the
	// FWAV claims 55.55 at 15:00 while the ledger folds to 100.00 —
	// exactly one mismatch, stamped at the FWAV instant.
	doc := camt052Doc("RPT-FWAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("CLAV", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
			camt052BalDtTm("FWAV", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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

func TestImportCAMT052AvailableMultiCurrency(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	mustPostOFX(t, l, "b-usd", acct, "equity", 5000, "USD", base)
	day := base.Format("2006-01-02")
	// One closing available snapshot per currency, both wrong at
	// 09:00 (before the seeded rows): two mismatches in document
	// order, each against its own currency's fold.
	doc := camt052Doc("RPT-AV-MC", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("CLAV", "10.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("CLAV", "7.00", "USD", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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

func TestImportCAMT052NoAvailableBalances(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	// An OPBD/CLBD-only report behaves exactly as before: the two
	// snapshots compare as in LG-496 and no available rows appear.
	doc := camt052Doc("RPT-NOAV", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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

func TestImportCAMT052DuplicateKeepsAvailableMismatches(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	doc := camt052Doc("RPT-AV-DUP", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("FWAV", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("CLAV", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	first, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("first ImportCAMT052: %v", err)
	}
	if len(first.BalanceMismatches) != 1 {
		t.Fatalf("first mismatches = %+v, want exactly the CLAV gap", first.BalanceMismatches)
	}
	second, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("second ImportCAMT052: %v", err)
	}
	if !second.Duplicate {
		t.Error("re-import must be marked duplicate")
	}
	if !reflect.DeepEqual(first.Balances, second.Balances) ||
		!reflect.DeepEqual(first.BalanceMismatches, second.BalanceMismatches) {
		t.Error("duplicate report must replay the original balances and available mismatches")
	}
}

// --- LG-504: PRCD previously closed balance parsing and comparison (camt.052) ---

func TestParseCAMT052PreviouslyClosedBalance(t *testing.T) {
	doc := camt052Doc("RPT-PRCD", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", "2026-10-05"),
			camt052BalDtTm("PRCD", "90.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry("2026-10-05"))
	stmt, err := ParseCAMT052([]byte(doc))
	if err != nil {
		t.Fatalf("ParseCAMT052: %v", err)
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
			if _, err := ParseCAMT052([]byte(tc.mut(good))); !errors.Is(err, ErrInvalidCAMT052) {
				t.Fatalf("err = %v, want ErrInvalidCAMT052", err)
			}
		})
	}
}

func TestParseCAMT052PreviouslyClosedBalanceDuplicate(t *testing.T) {
	// PRCD is one per currency, like OPBD/CLBD: two PRCD rows for
	// EUR reject the document, even at different instants.
	dup := camt052Doc("RPT-PRCD-DUP", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("PRCD", "90.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("PRCD", "95.00", "EUR", "CRDT", "2026-10-05T11:00:00Z"),
		},
		camt053BalanceNtry("2026-10-05"))
	if _, err := ParseCAMT052([]byte(dup)); !errors.Is(err, ErrInvalidCAMT052) {
		t.Fatalf("duplicate PRCD: err = %v, want ErrInvalidCAMT052", err)
	}
}

func TestImportCAMT052PreviouslyClosedBalanceAgrees(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The seeded row posts at 12:00, so the ledger folds to 0.00
	// before it: an OPBD at the day's start and a PRCD at 09:00,
	// both claiming 0.00, agree.
	doc := camt052Doc("RPT-PRCD-AGREE", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("PRCD", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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

func TestImportCAMT052PRCDMismatchOnly(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	// The OPBD agrees (0.00 at the report start); the PRCD claims
	// 55.55 at 15:00 while the ledger folds to 100.00 — exactly one
	// mismatch, stamped at the PRCD instant, and the import does
	// not fail.
	doc := camt052Doc("RPT-PRCD", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("PRCD", "55.55", "EUR", "CRDT", "2026-10-05T15:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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

func TestImportCAMT052DualOpeningAnchors(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	// Both anchors agree: OPBD 0.00 at the start, PRCD 0.00 at
	// 09:00 (before the seeded row) — no mismatch.
	agree := camt052Doc("RPT-DUAL-AGREE", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("PRCD", "0.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(agree), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052 (agree): %v", err)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (both anchors agree)", rep.BalanceMismatches)
	}

	// Both anchors disagree at the same instant: OPBD claims 10.00
	// at the day's start and PRCD claims 55.55 at midnight too —
	// the ledger folds to 0.00 at that instant, so both gaps are
	// reported, OPBD first.
	disagree := camt052Doc("RPT-DUAL-GAP", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "10.00", "EUR", "CRDT", day),
			camt052BalDtTm("PRCD", "55.55", "EUR", "CRDT", "2026-10-05T00:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err = l.ImportCAMT052(acct, []byte(disagree), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052 (disagree): %v", err)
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
		{5555, 0, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)},
	}
	for i, w := range want {
		m := rep.BalanceMismatches[i]
		if m.Currency != "EUR" || m.ReportedCents != w.reported || m.LedgerCents != w.ledger || !m.At.Equal(w.at) {
			t.Errorf("mismatches[%d] = %+v, want EUR reported %d ledger %d at %v", i, m, w.reported, w.ledger, w.at)
		}
	}
}

func TestImportCAMT052PRCDMultiCurrency(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	mustPostOFX(t, l, "b-usd", acct, "equity", 5000, "USD", base)
	day := base.Format("2006-01-02")
	// One previously closed snapshot per currency, both wrong at
	// 09:00 (before the seeded rows): two mismatches in document
	// order, each against its own currency's fold.
	doc := camt052Doc("RPT-PRCD-MC", "IBAN:DE89370400440532013000",
		[]string{
			camt052BalDtTm("PRCD", "10.00", "EUR", "CRDT", "2026-10-05T09:00:00Z"),
			camt052BalDtTm("PRCD", "7.00", "USD", "CRDT", "2026-10-05T09:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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
			t.Errorf("mismatches[%d] At = %v, want the 09:00 PRCD instant", i, m.At)
		}
	}
}

func TestImportCAMT052NoPreviouslyClosedBalance(t *testing.T) {
	l, acct, base := seedCAMT052BalanceLedger(t)
	day := base.Format("2006-01-02")
	// An OPBD/CLBD-only report behaves exactly as before: the two
	// snapshots compare as in LG-496 and no PRCD row appears.
	doc := camt052Doc("RPT-NOPRCD", "IBAN:DE89370400440532013000",
		[]string{
			camt052Bal("OPBD", "0.00", "EUR", "CRDT", day),
			camt052BalDtTm("CLBD", "100.00", "EUR", "CRDT", "2026-10-05T14:00:00Z"),
		},
		camt053BalanceNtry(day))
	rep, err := l.ImportCAMT052(acct, []byte(doc), CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT052: %v", err)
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
