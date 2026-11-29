package ledger

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// mt942Doc renders a minimal MT942 interim transaction report for
// the tests: :20: :25: :28C: [:34F:] :13D: (:61: [:86:])* :90D:
// :90C:. lineBlocks are the full ":61:..." / ":86:..." lines in
// order; empty floor omits :34F:.
func mt942Doc(ref, acct, floor, dt13 string, lineBlocks []string, debit, credit string) string {
	lines := []string{":20:" + ref, ":25:" + acct, ":28C:1/1"}
	if floor != "" {
		lines = append(lines, ":34F:"+floor)
	}
	lines = append(lines, ":13D:"+dt13)
	lines = append(lines, lineBlocks...)
	lines = append(lines, ":90D:"+debit, ":90C:"+credit)
	return strings.Join(lines, "\n")
}

// mt942Seed posts one journal row for the tests.
func mt942Seed(t *testing.T, l *Ledger, id, debit, credit string, cents int64, at time.Time) {
	t.Helper()
	if _, _, err := l.Post(JournalEntry{
		ID: id, DebitAccount: AccountID(debit), CreditAccount: AccountID(credit),
		AmountCents: cents, Currency: "USD", CreatedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
}

// Round-trip: a report our own ExportMT942 renders parses back to
// the same statement, and importing it reports zero mismatches —
// including through the mt942-system external mapping, which names
// the account by its IBAN in :25:.
func TestParseMT942RoundTrip(t *testing.T) {
	l := New()
	iban := "DE89370400440532013000"
	if err := l.SetExternalMapping("acct1", ExternalSystemMT942, iban, "test"); err != nil {
		t.Fatal(err)
	}
	post := func(id, debit, credit string, cents int64, at time.Time, pending bool) {
		if _, _, err := l.Post(JournalEntry{
			ID: id, DebitAccount: AccountID(debit), CreditAccount: AccountID(credit),
			AmountCents: cents, Currency: "USD", CreatedAt: at, PendingReview: pending,
		}); err != nil {
			t.Fatal(err)
		}
	}
	post("bal-e0", "acct1", "bank", 40000, time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC), false)
	post("bal-e1", "acct1", "bank", 100000, time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC), false)
	post("bal-e2", "bank", "acct1", 20000, time.Date(2026, 10, 2, 10, 0, 0, 0, time.UTC), false)
	post("bal-e3", "acct1", "bank", 50000, time.Date(2026, 10, 3, 10, 0, 0, 0, time.UTC), false)
	post("bal-e4", "acct1", "bank", 99900, time.Date(2026, 10, 4, 10, 0, 0, 0, time.UTC), true)

	doc, err := l.ExportMT942(MT942ExportOptions{
		Account: "acct1", StatementID: "1", SequenceID: "1",
		Since:      time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		Until:      time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC),
		Currency:   "USD",
		FloorLimit: &MT942FloorLimit{Credit: true, Currency: "USD", AmountCents: 100000},
	})
	if err != nil {
		t.Fatal(err)
	}
	// CRLF is tolerated: the bank's downloader may hand us CRLF.
	stmt, err := ParseMT942(strings.ReplaceAll(doc, "\n", "\r\n"))
	if err != nil {
		t.Fatalf("ParseMT942(round-trip): %v\ndoc:\n%s", err, doc)
	}
	if stmt.TransactionReference != "1" || stmt.AccountIdentification != iban {
		t.Errorf("header = %q/%q, want 1/%s", stmt.TransactionReference, stmt.AccountIdentification, iban)
	}
	if stmt.StatementNumber != "1" || stmt.SequenceNumber != "1" {
		t.Errorf(":28C: = %q/%q, want 1/1", stmt.StatementNumber, stmt.SequenceNumber)
	}
	if want := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC); !stmt.ReportDateTime.Equal(want) {
		t.Errorf(":13D: = %v, want %v", stmt.ReportDateTime, want)
	}
	if stmt.FloorLimit == nil || *stmt.FloorLimit != (MT942FloorLimit{Credit: true, Currency: "USD", AmountCents: 100000}) {
		t.Errorf(":34F: = %+v, want {true USD 100000}", stmt.FloorLimit)
	}
	if len(stmt.Lines) != 3 {
		t.Fatalf("lines = %d, want 3", len(stmt.Lines))
	}
	if stmt.Lines[0].Reference != "bal-e1" || stmt.Lines[1].Reference != "bal-e2" || stmt.Lines[2].Reference != "bal-e3" {
		t.Errorf("line refs = %q/%q/%q, want bal-e1/bal-e2/bal-e3", stmt.Lines[0].Reference, stmt.Lines[1].Reference, stmt.Lines[2].Reference)
	}
	if stmt.DebitSummary != (MT942Summary{Count: 1, AmountCents: 20000}) {
		t.Errorf(":90D: = %+v, want {1 20000}", stmt.DebitSummary)
	}
	if stmt.CreditSummary != (MT942Summary{Count: 2, AmountCents: 150000}) {
		t.Errorf(":90C: = %+v, want {2 150000}", stmt.CreditSummary)
	}

	rep, err := l.ImportMT942("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT942(round-trip): %v", err)
	}
	if rep.Matched != 3 || rep.Mismatched != 0 || rep.Unmatched != 0 {
		t.Errorf("matches = %d/%d/%d, want 3/0/0", rep.Matched, rep.Mismatched, rep.Unmatched)
	}
	if len(rep.SummaryMismatches) != 0 {
		t.Errorf("summary mismatches = %+v, want none", rep.SummaryMismatches)
	}
	if rep.Currency != "USD" || rep.DebitTotalCents != 20000 || rep.CreditTotalCents != 150000 {
		t.Errorf("report = %s %d/%d, want USD 20000/150000", rep.Currency, rep.DebitTotalCents, rep.CreditTotalCents)
	}
	if rep.Duplicate {
		t.Errorf("first import: duplicate = true, want false")
	}
}

// A trailer that does not foot the :61: lines is never parsed —
// whether the amount is wrong or the count is wrong.
func TestParseMT942TrailerMismatch(t *testing.T) {
	lines := []string{":61:2610051005C100,00NTRF//tm-e1"}
	for name, pair := range map[string][2]string{
		"amount": {"00,00", "1101,00"},
		"count":  {"00,00", "2100,00"},
	} {
		debit, credit := pair[0], pair[1]
		doc := mt942Doc("TM-1", "acct1", "", "2610101200", lines, debit, credit)
		if _, err := ParseMT942(doc); err == nil {
			t.Errorf("%s: ParseMT942 accepted a trailer that does not foot the lines", name)
		} else if !errors.Is(err, ErrInvalidMT942) {
			t.Errorf("%s: err = %v, want ErrInvalidMT942", name, err)
		}
	}
}

// Field order is canonical: :34F: after :13D:, and :90D: before
// the :61: lines, are both framing errors.
func TestParseMT942OrderError(t *testing.T) {
	late34F := strings.Join([]string{
		":20:ORD-1", ":25:acct1", ":28C:1/1", ":13D:2610101200",
		":34F:USDC1000,00", ":90D:00,00", ":90C:00,00",
	}, "\n")
	if _, err := ParseMT942(late34F); err == nil {
		t.Errorf("ParseMT942 accepted :34F: after :13D:")
	} else if !errors.Is(err, ErrInvalidMT942) {
		t.Errorf("late :34F:: err = %v, want ErrInvalidMT942", err)
	}

	earlyTrailer := strings.Join([]string{
		":20:ORD-2", ":25:acct1", ":28C:1/1", ":13D:2610101200",
		":90D:00,00", ":90C:00,00", ":61:2610051005C100,00NTRF//ord-e1",
	}, "\n")
	if _, err := ParseMT942(earlyTrailer); err == nil {
		t.Errorf("ParseMT942 accepted :90D: before the :61: lines")
	} else if !errors.Is(err, ErrInvalidMT942) {
		t.Errorf("early trailer: err = %v, want ErrInvalidMT942", err)
	}
}

// An MT942 report carries no balance tags and no trailing :86::
// a :60F: field and a :86: after :90C: are both refused.
func TestParseMT942UnknownField(t *testing.T) {
	balanceTag := strings.Join([]string{
		":20:UF-1", ":25:acct1", ":28C:1/1", ":60F:C261005USD100,00",
		":13D:2610101200", ":90D:00,00", ":90C:00,00",
	}, "\n")
	if _, err := ParseMT942(balanceTag); err == nil {
		t.Errorf("ParseMT942 accepted a :60F: balance tag")
	} else if !errors.Is(err, ErrInvalidMT942) {
		t.Errorf(":60F:: err = %v, want ErrInvalidMT942", err)
	}

	trailing86 := mt942Doc("UF-2", "acct1", "", "2610101200", nil, "00,00", "00,00") + "\n:86:TRAILING"
	if _, err := ParseMT942(trailing86); err == nil {
		t.Errorf("ParseMT942 accepted a trailing :86: after :90C:")
	} else if !errors.Is(err, ErrInvalidMT942) {
		t.Errorf("trailing :86:: err = %v, want ErrInvalidMT942", err)
	}
}

// CRLF line endings and one trailing newline are tolerated; an
// empty document is not.
func TestParseMT942CRLFAndEmpty(t *testing.T) {
	doc := mt942Doc("CRLF-1", "acct1", "", "2610101200",
		[]string{":61:2610051005C100,00NTRF//crlf-e1"}, "00,00", "1100,00")
	crlf := strings.ReplaceAll(doc, "\n", "\r\n") + "\n"
	if _, err := ParseMT942(crlf); err != nil {
		t.Errorf("ParseMT942(CRLF + trailing newline): %v", err)
	}
	for _, empty := range []string{"", "  \n  "} {
		if _, err := ParseMT942(empty); !errors.Is(err, ErrInvalidMT942) {
			t.Errorf("ParseMT942(%q): err = %v, want ErrInvalidMT942", empty, err)
		}
	}
}

// One matched line, one amount-mismatched line, one unmatched
// line: the counts, the mismatch reason, and both trailer-vs-fold
// differences land in the report.
func TestImportMT942PartialMatch(t *testing.T) {
	l := New()
	day := time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC)
	mt942Seed(t, l, "pm-e1", "acct1", "bank", 10000, day)
	mt942Seed(t, l, "pm-e2", "bank", "acct1", 5000, day.Add(time.Hour))
	doc := mt942Doc("PM-1", "acct1", "USDC1000,00", "2610101200", []string{
		":61:2610051005C100,00NTRF//pm-e1",
		":61:2610051005D60,00NTRF//pm-e2",
		":86:BANK FEE NOTE",
		":61:2610051005C25,00NTRF//pm-nope",
	}, "160,00", "2125,00")

	rep, err := l.ImportMT942("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Matched != 1 || rep.Mismatched != 1 || rep.Unmatched != 1 {
		t.Errorf("matches = %d/%d/%d, want 1/1/1", rep.Matched, rep.Mismatched, rep.Unmatched)
	}
	if len(rep.Lines) != 3 {
		t.Fatalf("lines = %d, want 3", len(rep.Lines))
	}
	if rep.Lines[0].Status != CAMT053Matched || rep.Lines[0].EntryID != "pm-e1" {
		t.Errorf("line 0 = %+v, want matched pm-e1", rep.Lines[0])
	}
	if rep.Lines[1].Status != CAMT053Mismatched || rep.Lines[1].Reason == "" {
		t.Errorf("line 1 = %+v, want mismatched with a reason", rep.Lines[1])
	}
	if rep.Lines[1].Supplementary != "BANK FEE NOTE" {
		t.Errorf("line 1 supplementary = %q, want BANK FEE NOTE", rep.Lines[1].Supplementary)
	}
	if rep.Lines[2].Status != CAMT053Unmatched {
		t.Errorf("line 2 = %+v, want unmatched", rep.Lines[2])
	}
	// The journal folds 5000 debit / 10000 credit over the window;
	// the trailers claim 6000 / 12500 — both sides differ.
	if len(rep.SummaryMismatches) != 2 {
		t.Fatalf("summary mismatches = %+v, want 2", rep.SummaryMismatches)
	}
	d, c := rep.SummaryMismatches[0], rep.SummaryMismatches[1]
	if d.Side != "D" || d.ReportedCents != 6000 || d.LedgerCents != 5000 {
		t.Errorf("debit mismatch = %+v, want D 6000 vs 5000", d)
	}
	if c.Side != "C" || c.ReportedCents != 12500 || c.LedgerCents != 10000 {
		t.Errorf("credit mismatch = %+v, want C 12500 vs 10000", c)
	}
}

// A report naming a different account than the import target is
// refused; a report for an unknown account is refused with the
// unknown-account error.
func TestImportMT942WrongAndUnknownAccount(t *testing.T) {
	l := New()
	mt942Seed(t, l, "wa-e1", "acct1", "bank", 10000, time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC))
	doc := mt942Doc("WA-1", "acct1", "", "2610101200",
		[]string{":61:2610051005C100,00NTRF//wa-e1"}, "00,00", "1100,00")

	if _, err := l.ImportMT942("acct2", []byte(doc)); !errors.Is(err, ErrInvalidMT942) {
		t.Errorf("wrong account: err = %v, want ErrInvalidMT942", err)
	}

	ghost := mt942Doc("WA-2", "ghost-acct", "", "2610101200", nil, "00,00", "00,00")
	if _, err := l.ImportMT942("ghost-acct", []byte(ghost)); !errors.Is(err, ErrMT942UnknownAccount) {
		t.Errorf("unknown account: err = %v, want ErrMT942UnknownAccount", err)
	}
}

// Re-importing the same document returns the original report with
// Duplicate set — a re-uploaded report never double-counts.
func TestImportMT942Duplicate(t *testing.T) {
	l := New()
	mt942Seed(t, l, "dup-e1", "acct1", "bank", 10000, time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC))
	doc := mt942Doc("DUP-1", "acct1", "", "2610101200",
		[]string{":61:2610051005C100,00NTRF//dup-e1"}, "00,00", "1100,00")

	first, err := l.ImportMT942("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("first import: %v", err)
	}
	if first.Duplicate {
		t.Errorf("first import: duplicate = true, want false")
	}
	second, err := l.ImportMT942("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if !second.Duplicate {
		t.Errorf("second import: duplicate = false, want true")
	}
	if second.DocumentSHA256 != first.DocumentSHA256 || second.Matched != first.Matched {
		t.Errorf("duplicate report differs from the original: %+v vs %+v", second, first)
	}
}

// The :34F: floor limit and the per-line :86: text ride along in
// the report verbatim; a line without :86: carries none.
func TestImportMT942FloorLimitAndSupplementary(t *testing.T) {
	l := New()
	day := time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC)
	mt942Seed(t, l, "fl-e1", "acct1", "bank", 10000, day)
	mt942Seed(t, l, "fl-e2", "bank", "acct1", 5000, day.Add(time.Hour))
	doc := mt942Doc("FL-1", "acct1", "USDD250,00", "2610101200", []string{
		":61:2610051005C100,00NTRF//fl-e1",
		":86:INVOICE 42 PAID",
		":61:2610051005D50,00NTRF//fl-e2",
	}, "150,00", "1100,00")

	rep, err := l.ImportMT942("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.FloorLimit == nil || *rep.FloorLimit != (MT942FloorLimit{Credit: false, Currency: "USD", AmountCents: 25000}) {
		t.Errorf("floor limit = %+v, want {false USD 25000}", rep.FloorLimit)
	}
	if len(rep.Lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(rep.Lines))
	}
	if rep.Lines[0].Supplementary != "INVOICE 42 PAID" {
		t.Errorf("line 0 supplementary = %q, want INVOICE 42 PAID", rep.Lines[0].Supplementary)
	}
	if rep.Lines[1].Supplementary != "" {
		t.Errorf("line 1 supplementary = %q, want empty", rep.Lines[1].Supplementary)
	}
	if rep.Matched != 2 {
		t.Errorf("matched = %d, want 2", rep.Matched)
	}
	if len(rep.SummaryMismatches) != 0 {
		t.Errorf("summary mismatches = %+v, want none", rep.SummaryMismatches)
	}
}

// Single currency: a report naming EUR through :34F: never
// matches a USD journal row, and the trailer fold in EUR finds
// nothing to fold.
func TestImportMT942SingleCurrency(t *testing.T) {
	l := New()
	mt942Seed(t, l, "sc-e1", "acct1", "bank", 10000, time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC))
	doc := mt942Doc("SC-1", "acct1", "EURD500,00", "2610101200",
		[]string{":61:2610051005C100,00NTRF//sc-e1"}, "00,00", "1100,00")

	rep, err := l.ImportMT942("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Currency != "EUR" {
		t.Errorf("currency = %q, want EUR", rep.Currency)
	}
	if rep.Unmatched != 1 || rep.Matched != 0 {
		t.Errorf("matches = %d/%d/%d, want 0/0/1", rep.Matched, rep.Mismatched, rep.Unmatched)
	}
	if len(rep.SummaryMismatches) != 1 {
		t.Fatalf("summary mismatches = %+v, want 1", rep.SummaryMismatches)
	}
	m := rep.SummaryMismatches[0]
	if m.Side != "C" || m.ReportedCents != 10000 || m.LedgerCents != 0 {
		t.Errorf("summary mismatch = %+v, want C 10000 vs 0", m)
	}
}

// An empty interim report — zero :61: lines, zero trailers —
// parses and imports cleanly.
func TestImportMT942EmptyReport(t *testing.T) {
	l := New()
	mt942Seed(t, l, "em-e1", "acct1", "bank", 10000, time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC))
	doc := mt942Doc("EM-1", "acct1", "", "2610101200", nil, "00,00", "00,00")

	rep, err := l.ImportMT942("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Matched != 0 || rep.Mismatched != 0 || rep.Unmatched != 0 {
		t.Errorf("matches = %d/%d/%d, want 0/0/0", rep.Matched, rep.Mismatched, rep.Unmatched)
	}
	if len(rep.Lines) != 0 {
		t.Errorf("lines = %d, want 0", len(rep.Lines))
	}
	if rep.Currency != "" {
		t.Errorf("currency = %q, want empty (no :34F:)", rep.Currency)
	}
	if len(rep.SummaryMismatches) != 0 {
		t.Errorf("summary mismatches = %+v, want none (no lines to bound the window)", rep.SummaryMismatches)
	}
}

// mt942ExportLedger is a bare ledger wired to an audit log, with
// acct1 reachable under the mt942-system external mapping (the
// :25: account the correspondent bank names), so an MT942 report
// can be imported with no journal rows at all.
func mt942ExportLedger(t *testing.T) *Ledger {
	t.Helper()
	l := mt202ExportTestLedger(t, mustAuditLog(t))
	if err := l.SetExternalMapping("acct1", ExternalSystemMT942, "DE89370400440532013000", "test"); err != nil {
		t.Fatal(err)
	}
	return l
}

// mt942ExportDoc renders a one-line MT942 interim report citing
// MT202-REF-1: one :61: line, and :90D:/:90C: trailers that foot
// it. mark is the C/D mark, amount the 15d comma amount, floor
// the :34F: body ("" omits it), debit/credit the trailer bodies.
// The export-tier tests below assert Lines and the match counters;
// the fold tests after them assert the :90D:/:90C: trailer fold
// too — a matched outbound-MT202 D line counts into the debit
// fold by report membership (LG-490), so a fully matched report
// carries no summary mismatch for it.
func mt942ExportDoc(stmtRef, floor, mark, amount, debit, credit string) string {
	return mt942Doc(stmtRef, "acct1", floor, "2610101200",
		[]string{":61:2610051005" + mark + amount + "NTRF//MT202-REF-1"},
		debit, credit)
}

// A :61: D line citing an outbound MT202 this ledger rendered
// (second form, LG-489) matches against the export registry: no
// journal row exists, so EntryID stays empty and the :20: is
// carried as ExportReference, with the export's amount and the
// credit leg in the report.
func TestImportMT942ExportMatch(t *testing.T) {
	l := mt942ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-1", "USDC1000,00", "D", "2500,00", "12500,00", "00,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Matched != 1 || rep.Mismatched != 0 || rep.Unmatched != 0 {
		t.Fatalf("match counts = %d/%d/%d, want 1/0/0", rep.Matched, rep.Mismatched, rep.Unmatched)
	}
	m := rep.Lines[0]
	if m.Status != CAMT053Matched {
		t.Fatalf("line = %+v, want matched", m)
	}
	if m.EntryID != "" {
		t.Errorf("entry_id = %q, want empty (the export posts no journal row)", m.EntryID)
	}
	if m.ExportReference != "MT202-REF-1" {
		t.Errorf("export_reference = %q, want MT202-REF-1", m.ExportReference)
	}
	if m.EntryAmountCents != 250000 {
		t.Errorf("entry amount = %d, want 250000 (the export's amount)", m.EntryAmountCents)
	}
	if m.EntryCredit {
		t.Errorf("entry credit = true, want false (an outbound MT202 is the credit leg)")
	}
	if m.Reason != "" {
		t.Errorf("reason = %q, want empty on a match", m.Reason)
	}
}

// A :61: D line citing an outbound MT202 whose amount disagrees
// is mismatched, with both sides in the report and the :20:
// named.
func TestImportMT942ExportAmountMismatch(t *testing.T) {
	l := mt942ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-AM", "USDC1000,00", "D", "2400,00", "12400,00", "00,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Mismatched != 1 || rep.Lines[0].Status != CAMT053Mismatched {
		t.Fatalf("line = %+v, want mismatched", rep.Lines[0])
	}
	m := rep.Lines[0]
	if m.ExportReference != "MT202-REF-1" || m.EntryAmountCents != 250000 {
		t.Errorf("line = %+v, want export MT202-REF-1 at 250000", m)
	}
	if m.Reason != "amount differs: report 240000, export 250000" {
		t.Errorf("reason = %q, want the both-amounts reason", m.Reason)
	}
}

// A :61: C line citing an outbound MT202 is a direction mismatch:
// the export is the credit leg (money out), a C line claims money
// in.
func TestImportMT942ExportDirectionMismatch(t *testing.T) {
	l := mt942ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-DM", "USDC1000,00", "C", "2500,00", "00,00", "12500,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Mismatched != 1 || rep.Lines[0].Status != CAMT053Mismatched {
		t.Fatalf("line = %+v, want mismatched", rep.Lines[0])
	}
	m := rep.Lines[0]
	if m.ExportReference != "MT202-REF-1" || m.EntryCredit {
		t.Errorf("line = %+v, want export MT202-REF-1 with entry_credit false", m)
	}
	if m.Reason != "direction differs: report and export disagree on the C/D mark" {
		t.Errorf("reason = %q, want the direction reason", m.Reason)
	}
}

// Journal first (LG-489): a reference that is both a journal key
// (the seeded entry's ID) and an outbound MT202 :20: matches the
// journal row — ExportReference stays empty.
func TestImportMT942JournalBeatsExport(t *testing.T) {
	l := mt942ExportLedger(t)
	mt942Seed(t, l, "MT202-REF-1", "acct1", "bank", 250000, time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC))
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-JB", "USDC1000,00", "D", "2500,00", "12500,00", "00,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	m := rep.Lines[0]
	// The journal row is the debit leg (money in) while the line
	// is a debit, so the journal path mismatches on direction —
	// and the export tier is never reached.
	if m.Status != CAMT053Mismatched || m.EntryID != "MT202-REF-1" {
		t.Fatalf("line = %+v, want mismatched on MT202-REF-1", m)
	}
	if m.ExportReference != "" {
		t.Errorf("export_reference = %q, want empty (journal wins)", m.ExportReference)
	}
	if m.Reason != "direction differs: report and journal disagree on the C/D mark" {
		t.Errorf("reason = %q, want the journal direction reason", m.Reason)
	}
}

// A :61: line citing a :20: this ledger never rendered is still
// unmatched, with the journal reason.
func TestImportMT942ExportUnregistered(t *testing.T) {
	l := mt942ExportLedger(t)
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-NO", "USDC1000,00", "D", "2500,00", "12500,00", "00,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	m := rep.Lines[0]
	if m.Status != CAMT053Unmatched {
		t.Fatalf("line = %+v, want unmatched", m)
	}
	if m.ExportReference != "" {
		t.Errorf("export_reference = %q, want empty", m.ExportReference)
	}
	if m.Reason != "no journal entry carries this reference" {
		t.Errorf("reason = %q, want the journal reason", m.Reason)
	}
}

// Currency (LG-489): a report naming EUR through :34F: never
// matches a USD export — the export is no candidate, exactly as
// if it were unregistered.
func TestImportMT942ExportCurrencyMismatch(t *testing.T) {
	l := mt942ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-CM", "EURC1000,00", "D", "2500,00", "12500,00", "00,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	m := rep.Lines[0]
	if m.Status != CAMT053Unmatched {
		t.Fatalf("line = %+v, want unmatched (EUR report, USD export)", m)
	}
	if m.ExportReference != "" {
		t.Errorf("export_reference = %q, want empty", m.ExportReference)
	}
	if m.Reason != "no journal entry carries this reference" {
		t.Errorf("reason = %q, want the journal reason", m.Reason)
	}
}

// No :34F: (LG-489, the MT942-only branch): the report names no
// currency, so the export's own currency is the only currency
// there is and the match is currency-agnostic.
func TestImportMT942ExportNoCurrency(t *testing.T) {
	l := mt942ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-NC", "", "D", "2500,00", "12500,00", "00,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Matched != 1 || rep.Lines[0].Status != CAMT053Matched {
		t.Fatalf("line = %+v, want matched", rep.Lines[0])
	}
	if rep.Lines[0].ExportReference != "MT202-REF-1" {
		t.Errorf("export_reference = %q, want MT202-REF-1", rep.Lines[0].ExportReference)
	}
	if rep.Currency != "" {
		t.Errorf("currency = %q, want empty (no :34F:)", rep.Currency)
	}
	if len(rep.SummaryMismatches) != 0 {
		t.Errorf("summary mismatches = %+v, want none (no :34F:, no fold)", rep.SummaryMismatches)
	}
}

// Restart recovery (LG-489): the export registry is in-memory, so
// a report arriving before the outbound MT202 is re-exported is
// unmatched; re-exporting the same :20: with the same terms
// restores it (a warm re-export is a Duplicate), and a fresh
// report document then matches.
func TestImportMT942ExportRestartRecovery(t *testing.T) {
	l := mt942ExportLedger(t)

	first, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-R1", "USDC1000,00", "D", "2500,00", "12500,00", "00,00")))
	if err != nil {
		t.Fatalf("first import: %v", err)
	}
	if first.Lines[0].Status != CAMT053Unmatched {
		t.Fatalf("first line = %+v, want unmatched (empty registry)", first.Lines[0])
	}

	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("re-export: %v", err)
	}
	again, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator")
	if err != nil {
		t.Fatalf("re-export again: %v", err)
	}
	if !again.Duplicate {
		t.Errorf("re-export: duplicate = false, want true")
	}

	second, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-R2", "USDC1000,00", "D", "2500,00", "12500,00", "00,00")))
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if second.Lines[0].Status != CAMT053Matched || second.Lines[0].ExportReference != "MT202-REF-1" {
		t.Fatalf("second line = %+v, want matched via export MT202-REF-1", second.Lines[0])
	}
}

// A report whose single :61: D line matches an outbound MT202
// carries no summary mismatch (LG-490, regression pin): before
// this item the journal-only fold read 0 against the :90D:
// trailer's 250000 — a D-side shortfall of exactly the export
// amount on an otherwise fully matched report.
func TestImportMT942ExportFoldClearsSummaryMismatch(t *testing.T) {
	l := mt942ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-F0", "USDC1000,00", "D", "2500,00", "12500,00", "00,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Matched != 1 || rep.Mismatched != 0 || rep.Unmatched != 0 {
		t.Fatalf("match counts = %d/%d/%d, want 1/0/0", rep.Matched, rep.Mismatched, rep.Unmatched)
	}
	if len(rep.SummaryMismatches) != 0 {
		t.Errorf("summary mismatches = %+v, want none", rep.SummaryMismatches)
	}
}

// A report mixing a journal D line and an export D line folds
// both into the :90D: trailer (LG-490): the journal row through
// the window fold, the export line through report membership.
func TestImportMT942ExportFoldMixedJournalAndExport(t *testing.T) {
	l := mt942ExportLedger(t)
	mt942Seed(t, l, "j-1", "bank", "acct1", 100000, time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC))
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	doc := mt942Doc("EX-MIX", "acct1", "USDC1000,00", "2610101200", []string{
		":61:2610051005D1000,00NTRF//j-1",
		":61:2610051005D2500,00NTRF//MT202-REF-1",
	}, "23500,00", "00,00")
	rep, err := l.ImportMT942("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Matched != 2 {
		t.Fatalf("matched = %d, want 2 (lines = %+v)", rep.Matched, rep.Lines)
	}
	if len(rep.SummaryMismatches) != 0 {
		t.Errorf("summary mismatches = %+v, want none", rep.SummaryMismatches)
	}
}

// A :61: C line citing an outbound MT202 stays mismatched and
// never counts into the fold (LG-490): the credit trailer still
// disagrees with the journal-only credit fold.
func TestImportMT942ExportFoldDirectionMismatchNotCounted(t *testing.T) {
	l := mt942ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-FDM", "USDC1000,00", "C", "2500,00", "00,00", "12500,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Lines[0].Status != CAMT053Mismatched {
		t.Fatalf("line = %+v, want mismatched", rep.Lines[0])
	}
	if len(rep.SummaryMismatches) != 1 {
		t.Fatalf("summary mismatches = %+v, want exactly one C-side entry", rep.SummaryMismatches)
	}
	mm := rep.SummaryMismatches[0]
	if mm.Side != "C" || mm.ReportedCents != 250000 || mm.LedgerCents != 0 {
		t.Errorf("mismatch = %+v, want C side reported 250000 ledger 0", mm)
	}
}

// A :61: D line whose amount disagrees with the export is
// mismatched and never counts into the fold (LG-490): the debit
// trailer still disagrees with the journal-only debit fold.
func TestImportMT942ExportFoldAmountMismatchNotCounted(t *testing.T) {
	l := mt942ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-FAM", "USDC1000,00", "D", "2400,00", "12400,00", "00,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Lines[0].Status != CAMT053Mismatched {
		t.Fatalf("line = %+v, want mismatched", rep.Lines[0])
	}
	if len(rep.SummaryMismatches) != 1 {
		t.Fatalf("summary mismatches = %+v, want exactly one D-side entry", rep.SummaryMismatches)
	}
	mm := rep.SummaryMismatches[0]
	if mm.Side != "D" || mm.ReportedCents != 240000 || mm.LedgerCents != 0 {
		t.Errorf("mismatch = %+v, want D side reported 240000 ledger 0", mm)
	}
}

// The same outbound :20: cited by two reports counts into each
// report's own fold once (LG-490): attribution is by report
// membership, not by a once-ever set.
func TestImportMT942ExportFoldSameRefTwoReports(t *testing.T) {
	l := mt942ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	for _, ref := range []string{"EX-S1", "EX-S2"} {
		rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc(ref, "USDC1000,00", "D", "2500,00", "12500,00", "00,00")))
		if err != nil {
			t.Fatalf("ImportMT942(%s): %v", ref, err)
		}
		if rep.Matched != 1 {
			t.Fatalf("%s: matched = %d, want 1", ref, rep.Matched)
		}
		if len(rep.SummaryMismatches) != 0 {
			t.Errorf("%s: summary mismatches = %+v, want none", ref, rep.SummaryMismatches)
		}
	}
}

// A :61: line citing a :20: this ledger never rendered is still
// unmatched and the fold is unchanged (LG-490): the debit trailer
// still disagrees with the journal-only debit fold.
func TestImportMT942ExportFoldUnregisteredNotCounted(t *testing.T) {
	l := mt942ExportLedger(t)
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-FUN", "USDC1000,00", "D", "2500,00", "12500,00", "00,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	if rep.Lines[0].Status != CAMT053Unmatched {
		t.Fatalf("line = %+v, want unmatched", rep.Lines[0])
	}
	if len(rep.SummaryMismatches) != 1 {
		t.Fatalf("summary mismatches = %+v, want exactly one D-side entry", rep.SummaryMismatches)
	}
	mm := rep.SummaryMismatches[0]
	if mm.Side != "D" || mm.ReportedCents != 250000 || mm.LedgerCents != 0 {
		t.Errorf("mismatch = %+v, want D side reported 250000 ledger 0", mm)
	}
}

// Journal first (LG-490): a reference that is both a journal key
// and an outbound MT202 :20: matches the journal row, so the
// export amount is never added to the fold — the journal row is
// counted once, on the credit side, and both trailer sides still
// disagree with the fold.
func TestImportMT942ExportFoldJournalBeatsExport(t *testing.T) {
	l := mt942ExportLedger(t)
	mt942Seed(t, l, "MT202-REF-1", "acct1", "bank", 250000, time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC))
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT942("acct1", []byte(mt942ExportDoc("EX-FJB", "USDC1000,00", "D", "2500,00", "12500,00", "00,00")))
	if err != nil {
		t.Fatalf("ImportMT942: %v", err)
	}
	m := rep.Lines[0]
	if m.Status != CAMT053Mismatched || m.EntryID != "MT202-REF-1" || m.ExportReference != "" {
		t.Fatalf("line = %+v, want journal-mismatched with no export reference", m)
	}
	if len(rep.SummaryMismatches) != 2 {
		t.Fatalf("summary mismatches = %+v, want one D-side and one C-side entry", rep.SummaryMismatches)
	}
	// The fold appends the D side first, then the C side.
	d, c := rep.SummaryMismatches[0], rep.SummaryMismatches[1]
	if d.Side != "D" || d.ReportedCents != 250000 || d.LedgerCents != 0 {
		t.Errorf("D mismatch = %+v, want reported 250000 ledger 0", d)
	}
	if c.Side != "C" || c.ReportedCents != 0 || c.LedgerCents != 250000 {
		t.Errorf("C mismatch = %+v, want reported 0 ledger 250000", c)
	}
}
