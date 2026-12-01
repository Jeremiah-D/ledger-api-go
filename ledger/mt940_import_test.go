package ledger

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// mt940Doc renders a minimal MT940 customer statement for the
// tests: :20: :25: :28C: :60F: (:61: [:86:])* :62F: :64:.
// Each entry in bodyLines is one raw line (":61:..." or ":86:...")
// in order; :28C: is fixed to 1/1.
func mt940Doc(ref, acct, opening, closing, avail string, bodyLines ...string) string {
	lines := []string{
		":20:" + ref,
		":25:" + acct,
		":28C:1/1",
		":60F:" + opening,
	}
	lines = append(lines, bodyLines...)
	lines = append(lines, ":62F:"+closing, ":64:"+avail)
	return strings.Join(lines, "\n")
}

// mt940DocWithForward renders a minimal MT940 customer statement
// with a :65: forward available balance after :64: (LG-497).
func mt940DocWithForward(ref, acct, opening, closing, avail, fwd string, bodyLines ...string) string {
	lines := []string{
		":20:" + ref,
		":25:" + acct,
		":28C:1/1",
		":60F:" + opening,
	}
	lines = append(lines, bodyLines...)
	lines = append(lines, ":62F:"+closing, ":64:"+avail, ":65:"+fwd)
	return strings.Join(lines, "\n")
}

// mt940DocWithRelated renders a minimal MT940 customer statement
// with a :21: related reference after :20: (LG-500).
func mt940DocWithRelated(ref, rel, acct, opening, closing, avail string, bodyLines ...string) string {
	lines := []string{
		":20:" + ref,
		":21:" + rel,
		":25:" + acct,
		":28C:1/1",
		":60F:" + opening,
	}
	lines = append(lines, bodyLines...)
	lines = append(lines, ":62F:"+closing, ":64:"+avail)
	return strings.Join(lines, "\n")
}
func mt940Line(valueDate, entryDate, mark, amount, ref string) string {
	return ":61:" + valueDate + entryDate + mark + amount + "NTRF//" + ref
}

// mt940Seed posts one inflow to acct1 (150,00 on 2026-10-05) so the
// ledger balance at the end of any later closing day is 150,00.
// The entry carries no idempotency key, so its :61: reference is
// its ID, "mt940-e1".
func mt940Seed(t *testing.T, l *Ledger) {
	t.Helper()
	if _, _, err := l.Post(JournalEntry{
		ID: "mt940-e1", DebitAccount: "acct1", CreditAccount: "bank",
		AmountCents: 15000, Currency: "USD",
		CreatedAt: time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
}

// Round-trip: a statement our own ExportMT940 renders parses back
// to the same statement, and importing it matches every :61: line
// and reports zero mismatches — including through the mt940-system
// external mapping, which names the account by its IBAN in :25:.
func TestParseMT940_RoundTrip(t *testing.T) {
	l := New()
	iban := "DE89370400440532013000"
	if err := l.SetExternalMapping("acct1", ExternalSystemMT940, iban, "test"); err != nil {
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

	doc, err := l.ExportMT940(MT940ExportOptions{
		Account: "acct1", StatementID: "1", SequenceID: "1",
		Since:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		Until:    time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC),
		Currency: "USD",
	})
	if err != nil {
		t.Fatal(err)
	}
	// CRLF is tolerated: the bank's downloader may hand us CRLF.
	stmt, err := ParseMT940(strings.ReplaceAll(doc, "\n", "\r\n"))
	if err != nil {
		t.Fatalf("ParseMT940(round-trip): %v\ndoc:\n%s", err, doc)
	}
	if stmt.TransactionReference != "1" || stmt.AccountIdentification != iban {
		t.Errorf("header = %q/%q, want 1/%s", stmt.TransactionReference, stmt.AccountIdentification, iban)
	}
	if stmt.StatementNumber != "1" || stmt.SequenceNumber != "1" {
		t.Errorf(":28C: = %q/%q, want 1/1", stmt.StatementNumber, stmt.SequenceNumber)
	}
	if mt940Signed(stmt.OpeningBalance) != 40000 {
		t.Errorf("opening = %+v, want +40000", stmt.OpeningBalance)
	}
	if len(stmt.Lines) != 3 {
		t.Fatalf("lines = %d, want 3", len(stmt.Lines))
	}
	if stmt.Lines[0].Reference != "bal-e1" || stmt.Lines[0].AmountCents != 100000 || !stmt.Lines[0].Credit {
		t.Errorf("line 1 = %+v, want bal-e1/+100000/C", stmt.Lines[0])
	}
	if stmt.Lines[1].Reference != "bal-e2" || stmt.Lines[1].AmountCents != 20000 || stmt.Lines[1].Credit {
		t.Errorf("line 2 = %+v, want bal-e2/20000/D", stmt.Lines[1])
	}
	if stmt.Lines[2].Reference != "bal-e3" || stmt.Lines[2].AmountCents != 50000 || !stmt.Lines[2].Credit {
		t.Errorf("line 3 = %+v, want bal-e3/+50000/C", stmt.Lines[2])
	}
	if mt940Signed(stmt.ClosingBalance) != 170000 || stmt.ClosingBalance.Currency != "USD" {
		t.Errorf(":62F: = %+v, want +170000 USD", stmt.ClosingBalance)
	}
	if mt940Signed(stmt.AvailableBalance) != 170000 {
		t.Errorf(":64: = %+v, want +170000", stmt.AvailableBalance)
	}

	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940(round-trip): %v", err)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("mismatches = %+v, want none", rep.BalanceMismatches)
	}
	if rep.Matched != 3 || rep.Mismatched != 0 || rep.Unmatched != 0 {
		t.Errorf("match counts = %d/%d/%d, want 3/0/0", rep.Matched, rep.Mismatched, rep.Unmatched)
	}
	for i, m := range rep.Lines {
		if m.Status != CAMT053Matched || m.EntryID == "" {
			t.Errorf("line %d: status = %q entry = %q, want matched with an entry", i, m.Status, m.EntryID)
		}
	}
	if rep.ClosingBalanceCents != 170000 || rep.Currency != "USD" {
		t.Errorf("report closing = %d %s, want 170000 USD", rep.ClosingBalanceCents, rep.Currency)
	}
	if rep.Duplicate {
		t.Errorf("first import: duplicate = true, want false")
	}
}

// A statement whose :64: comes before :62F: is out of order — a
// 400, not a re-reading.
func TestParseMT940_RejectsBadFieldOrder(t *testing.T) {
	doc := strings.Join([]string{
		":20:ORDER-1",
		":25:acct1",
		":28C:1/1",
		":60F:C261001USD400,00",
		":61:2610011001C1500,00NTRF//L1",
		":64:C261001USD1900,00",
		":62F:C261001USD1900,00",
	}, "\n")
	if _, err := ParseMT940(doc); !errors.Is(err, ErrInvalidMT940) {
		t.Errorf("ParseMT940 bad order: err = %v, want ErrInvalidMT940", err)
	}
}

// An unbalanced statement — :62F: != :60F: + signed lines — is a
// 400.
func TestParseMT940_RejectsUnbalancedStatement(t *testing.T) {
	// Opening 400,00 + credit 1500,00 − debit 200,00 = 1700,00,
	// but :62F: claims 1600,00.
	doc := mt940Doc("UNBAL-1", "acct1", "C261001USD400,00", "C261001USD1600,00", "C261001USD1600,00",
		mt940Line("261001", "1001", "C", "1500,00", "L1"),
		mt940Line("261002", "1002", "D", "200,00", "L2"))
	if _, err := ParseMT940(doc); !errors.Is(err, ErrInvalidMT940) {
		t.Errorf("ParseMT940 unbalanced: err = %v, want ErrInvalidMT940", err)
	}
}

// A :64: that does not restate :62F: is a 400.
func TestParseMT940_RejectsAvailableMismatch(t *testing.T) {
	doc := mt940Doc("AVAIL-1", "acct1", "C261001USD400,00", "C261001USD1700,00", "C261001USD1600,00",
		mt940Line("261001", "1001", "C", "1500,00", "L1"),
		mt940Line("261002", "1002", "D", "200,00", "L2"))
	if _, err := ParseMT940(doc); !errors.Is(err, ErrInvalidMT940) {
		t.Errorf("ParseMT940 :64: mismatch: err = %v, want ErrInvalidMT940", err)
	}
}

// CRLF line endings are accepted.
func TestParseMT940_AcceptsCRLF(t *testing.T) {
	doc := mt940Doc("CRLF-1", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	stmt, err := ParseMT940(strings.ReplaceAll(doc, "\n", "\r\n"))
	if err != nil {
		t.Fatalf("ParseMT940(CRLF): %v", err)
	}
	if stmt.TransactionReference != "CRLF-1" || len(stmt.Lines) != 1 {
		t.Errorf("parsed = %+v, want ref CRLF-1 with 1 line", stmt)
	}
	if stmt.Lines[0].Reference != "mt940-e1" {
		t.Errorf("line reference = %q, want mt940-e1", stmt.Lines[0].Reference)
	}
}

// A field outside the MT940 field set is refused, like any
// other unknown field — :34F: is a floor-limit tag that belongs
// to MT942, not MT940. (:65: used to be refused here; since
// LG-497 it is a legal forward available balance.)
func TestParseMT940_RejectsUnknownField(t *testing.T) {
	doc := mt940Doc("UNK-1", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1")) + "\n:34F:USD0,00"
	if _, err := ParseMT940(doc); !errors.Is(err, ErrInvalidMT940) {
		t.Errorf("ParseMT940 :34F:: err = %v, want ErrInvalidMT940", err)
	}
}

// A :65: forward available balance that restates :62F: parses
// and echoes through the import report (LG-497).
func TestParseMT940_AcceptsForwardAvailableBalance(t *testing.T) {
	l := New()
	mt940Seed(t, l)

	doc := mt940DocWithForward("FWD-1", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	stmt, err := ParseMT940(doc)
	if err != nil {
		t.Fatalf("ParseMT940(:65:): %v", err)
	}
	if mt940Signed(stmt.ForwardAvailableBalance) != 15000 || stmt.ForwardAvailableBalance.Currency != "USD" {
		t.Errorf(":65: = %+v, want +15000 USD", stmt.ForwardAvailableBalance)
	}
	if stmt.ForwardAvailableBalance.ValueDate != time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC) {
		t.Errorf(":65: value date = %v, want 2026-10-05", stmt.ForwardAvailableBalance.ValueDate)
	}

	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940(:65:): %v", err)
	}
	if rep.ForwardAvailableBalanceCents != 15000 {
		t.Errorf("report forward_available_balance_cents = %d, want 15000", rep.ForwardAvailableBalanceCents)
	}
	if rep.Matched != 1 || len(rep.BalanceMismatches) != 0 {
		t.Errorf("matched = %d mismatches = %+v, want 1/none", rep.Matched, rep.BalanceMismatches)
	}
}

// A :65: that does not restate :62F: is a 400.
func TestParseMT940_RejectsForwardMismatch(t *testing.T) {
	doc := mt940DocWithForward("FWD-2", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00", "C261005USD140,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	if _, err := ParseMT940(doc); !errors.Is(err, ErrInvalidMT940) {
		t.Errorf("ParseMT940 :65: mismatch: err = %v, want ErrInvalidMT940", err)
	}
}

// A statement without :65: parses exactly as before (LG-497):
// the forward balance stays at its zero value and the report
// echoes 0 — no :65: is not an error.
func TestParseMT940_NoForwardBalanceIsZeroValue(t *testing.T) {
	doc := mt940Doc("FWD-3", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	stmt, err := ParseMT940(doc)
	if err != nil {
		t.Fatalf("ParseMT940(no :65:): %v", err)
	}
	if stmt.ForwardAvailableBalance != (MT940Balance{}) {
		t.Errorf(":65: absent: forward = %+v, want zero MT940Balance", stmt.ForwardAvailableBalance)
	}
	l := New()
	mt940Seed(t, l)
	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940(no :65:): %v", err)
	}
	if rep.ForwardAvailableBalanceCents != 0 {
		t.Errorf("report forward_available_balance_cents = %d, want 0", rep.ForwardAvailableBalanceCents)
	}
}

// :65: is repeatable (LG-497): the first one is kept, later ones
// are consumed and checked — a second :65: with a different value
// date does not move the stored balance, and a second :65: that
// fails to restate :62F: is still refused.
func TestParseMT940_RepeatedForwardBalanceKeepsFirst(t *testing.T) {
	doc := mt940DocWithForward("FWD-4", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1")) + "\n:65:C261006USD150,00"
	stmt, err := ParseMT940(doc)
	if err != nil {
		t.Fatalf("ParseMT940(repeated :65:): %v", err)
	}
	if stmt.ForwardAvailableBalance.ValueDate != time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC) {
		t.Errorf("repeated :65:: value date = %v, want 2026-10-05 (first kept)", stmt.ForwardAvailableBalance.ValueDate)
	}

	bad := mt940DocWithForward("FWD-5", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1")) + "\n:65:C261006USD140,00"
	if _, err := ParseMT940(bad); !errors.Is(err, ErrInvalidMT940) {
		t.Errorf("ParseMT940 second :65: mismatch: err = %v, want ErrInvalidMT940", err)
	}
}

// A :21: related reference after :20: parses and is echoed in
// the import report (LG-500): the bank's prior-statement reference
// survives the round-trip, verbatim.
func TestParseMT940_AcceptsRelatedReference(t *testing.T) {
	l := New()
	mt940Seed(t, l)

	doc := mt940DocWithRelated("MT940-REL-1", "REL-940-1", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	stmt, err := ParseMT940(doc)
	if err != nil {
		t.Fatalf("ParseMT940(:21:): %v", err)
	}
	if stmt.RelatedReference != "REL-940-1" {
		t.Errorf(":21: = %q, want REL-940-1", stmt.RelatedReference)
	}
	if stmt.TransactionReference != "MT940-REL-1" {
		t.Errorf(":20: = %q, want MT940-REL-1", stmt.TransactionReference)
	}

	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940(:21:): %v", err)
	}
	if rep.RelatedReference != "REL-940-1" {
		t.Errorf("report related_reference = %q, want REL-940-1", rep.RelatedReference)
	}
	if rep.Matched != 1 || len(rep.BalanceMismatches) != 0 {
		t.Errorf("matched = %d, mismatches = %+v, want 1 and none", rep.Matched, rep.BalanceMismatches)
	}
}

// A statement without :21: parses exactly as before (LG-500):
// RelatedReference stays empty on the statement and the report —
// no :21: is not an error.
func TestParseMT940_WithoutRelatedReference(t *testing.T) {
	l := New()
	mt940Seed(t, l)

	doc := mt940Doc("MT940-NOREL", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	stmt, err := ParseMT940(doc)
	if err != nil {
		t.Fatalf("ParseMT940(no :21:): %v", err)
	}
	if stmt.RelatedReference != "" {
		t.Errorf(":21: absent: related = %q, want empty", stmt.RelatedReference)
	}

	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940(no :21:): %v", err)
	}
	if rep.RelatedReference != "" {
		t.Errorf("report related_reference = %q, want empty", rep.RelatedReference)
	}
}

// A :21: that breaks the 16x rule is a 400 (LG-500): 17
// characters, like the :20: length rule.
func TestParseMT940_RejectsBadRelatedReference(t *testing.T) {
	doc := mt940DocWithRelated("MT940-REL-BAD", "12345678901234567", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	if _, err := ParseMT940(doc); !errors.Is(err, ErrInvalidMT940) {
		t.Errorf("ParseMT940 :21: too long: err = %v, want ErrInvalidMT940", err)
	}
}

// A :21: after :25: is out of order (LG-500): :21: belongs
// right after :20:, and anything else in that slot is refused.
func TestParseMT940_RejectsMisplacedRelatedReference(t *testing.T) {
	doc := strings.Join([]string{
		":20:MT940-REL-MIS",
		":25:acct1",
		":21:REL-940-MIS",
		":28C:1/1",
		":60F:C261005USD0,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"),
		":62F:C261005USD150,00",
		":64:C261005USD150,00",
	}, "\n")
	if _, err := ParseMT940(doc); !errors.Is(err, ErrInvalidMT940) {
		t.Errorf("ParseMT940 :21: after :25:: err = %v, want ErrInvalidMT940", err)
	}
}

// The :62F: closing balance reconciles with the ledger balance
// folded at the end of the closing day: agreement reports no
// mismatch, disagreement reports both sides of the gap — and the
// import still succeeds.
func TestImportMT940_ReconcilesBalances(t *testing.T) {
	l := New()
	mt940Seed(t, l)

	agree := mt940Doc("BAL-OK", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	rep, err := l.ImportMT940("acct1", []byte(agree))
	if err != nil {
		t.Fatalf("ImportMT940(agree): %v", err)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("mismatches = %+v, want none", rep.BalanceMismatches)
	}
	if rep.ClosingBalanceCents != 15000 {
		t.Errorf("closing = %d, want 15000", rep.ClosingBalanceCents)
	}

	// The statement foots (0 + 150,00 + 50,00 = 200,00) but the
	// ledger holds 150,00 at the end of the closing day.
	disagree := mt940Doc("BAL-GAP", "acct1", "C261005USD0,00", "C261005USD200,00", "C261005USD200,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"),
		mt940Line("261005", "1005", "C", "50,00", "bank-fee-x"))
	rep, err = l.ImportMT940("acct1", []byte(disagree))
	if err != nil {
		t.Fatalf("ImportMT940(disagree): %v", err)
	}
	if len(rep.BalanceMismatches) != 1 {
		t.Fatalf("mismatches = %+v, want 1", rep.BalanceMismatches)
	}
	m := rep.BalanceMismatches[0]
	if m.Currency != "USD" || m.ReportedCents != 20000 || m.LedgerCents != 15000 {
		t.Errorf("mismatch = %+v, want USD/20000/15000", m)
	}
	if want := time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC); !m.At.Equal(want) {
		t.Errorf("mismatch At = %v, want %v (end of the closing day)", m.At, want)
	}
}

// A line whose reference names a journaled row with a different
// amount or direction is mismatched, and a line naming no row is
// unmatched — both are reported, and neither fails the import.
func TestImportMT940_ReportsLineMismatch(t *testing.T) {
	l := New()
	mt940Seed(t, l)

	// Line 1 names the seeded entry but claims 120,00 against the
	// journaled 150,00; line 2 names no journaled row. The
	// statement foots (0 + 120,00 + 30,00 = 150,00).
	doc := mt940Doc("LINE-MM", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "120,00", "mt940-e1"),
		mt940Line("261005", "1005", "C", "30,00", "no-such-ref"))
	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if rep.Matched != 0 || rep.Mismatched != 1 || rep.Unmatched != 1 {
		t.Fatalf("match counts = %d/%d/%d, want 0/1/1", rep.Matched, rep.Mismatched, rep.Unmatched)
	}
	mm := rep.Lines[0]
	if mm.Status != CAMT053Mismatched || mm.EntryID != "mt940-e1" {
		t.Errorf("line 1 = %+v, want mismatched on mt940-e1", mm)
	}
	if mm.EntryAmountCents != 15000 || mm.Reason == "" {
		t.Errorf("line 1 entry amount/reason = %d/%q, want 15000/non-empty", mm.EntryAmountCents, mm.Reason)
	}
	if rep.Lines[1].Status != CAMT053Unmatched {
		t.Errorf("line 2 = %+v, want unmatched", rep.Lines[1])
	}

	// Direction alone can mismatch: the seeded inflow claimed as
	// a debit. The statement foots (0 − 150,00 = −150,00).
	dirDoc := mt940Doc("LINE-DIR", "acct1", "C261005USD0,00", "D261005USD150,00", "D261005USD150,00",
		mt940Line("261005", "1005", "D", "150,00", "mt940-e1"))
	rep, err = l.ImportMT940("acct1", []byte(dirDoc))
	if err != nil {
		t.Fatalf("ImportMT940(direction): %v", err)
	}
	if rep.Mismatched != 1 || rep.Lines[0].Status != CAMT053Mismatched {
		t.Errorf("direction line = %+v, want mismatched", rep.Lines[0])
	}
	if !rep.Lines[0].EntryCredit || rep.Lines[0].EntryAmountCents != 15000 {
		t.Errorf("direction line entry = %+v, want credit/15000", rep.Lines[0])
	}
}

// A statement for an account the ledger does not hold is refused
// fail-closed with the unknown-account error (the 422 class).
func TestImportMT940_RefusesUnknownAccount(t *testing.T) {
	l := New()
	doc := mt940Doc("GHOST-1", "ghost-acct", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "ghost-e1"))
	if _, err := l.ImportMT940("ghost-acct", []byte(doc)); !errors.Is(err, ErrMT940UnknownAccount) {
		t.Errorf("ImportMT940 unknown account: err = %v, want ErrMT940UnknownAccount", err)
	}
}

// Re-importing the same document returns the original report with
// Duplicate set — a re-uploaded statement never double-counts —
// and emits no second audit event: exactly one
// `mt940_import_received` event, with the specified details and
// actor, and the version unchanged by the receipt.
func TestImportMT940_ReplaySameDocumentNoop(t *testing.T) {
	al := mustAuditLog(t)
	l := New(WithAuditLog(al))
	mt940Seed(t, l)
	doc := mt940Doc("IDEM-1", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	first, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("first ImportMT940: %v", err)
	}
	if first.Duplicate {
		t.Errorf("first import: duplicate = true, want false")
	}
	second, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("second ImportMT940: %v", err)
	}
	if !second.Duplicate {
		t.Errorf("second import: duplicate = false, want true")
	}
	if second.DocumentSHA256 != first.DocumentSHA256 {
		t.Errorf("SHA-256 = %q, want %q", second.DocumentSHA256, first.DocumentSHA256)
	}
	if second.ClosingBalanceCents != first.ClosingBalanceCents {
		t.Errorf("replay closing = %d, want %d", second.ClosingBalanceCents, first.ClosingBalanceCents)
	}
	if second.Matched != first.Matched {
		t.Errorf("replay matched = %d, want %d", second.Matched, first.Matched)
	}

	events := readAuditOps(t, al)
	if countOp(events, "mt940_import_received") != 1 {
		t.Fatalf("mt940_import_received count = %d, want 1", countOp(events, "mt940_import_received"))
	}
	received := findOp(events, "mt940_import_received")
	if received == nil {
		t.Fatalf("no mt940_import_received event in %d events", len(events))
	}
	if received.Actor != "ImportMT940" {
		t.Errorf("audit actor = %q, want ImportMT940", received.Actor)
	}
	if received.Details["document_sha256"] != first.DocumentSHA256 {
		t.Errorf("audit document_sha256 = %v, want %q", received.Details["document_sha256"], first.DocumentSHA256)
	}
	if received.Details["account"] != "acct1" {
		t.Errorf("audit account = %v, want acct1", received.Details["account"])
	}
	if received.Details["statement_number"] != "1" {
		t.Errorf("audit statement_number = %v, want 1", received.Details["statement_number"])
	}
	if received.VersionBefore != received.VersionAfter {
		t.Errorf("audit version moved %d -> %d, want unchanged (receipt only)", received.VersionBefore, received.VersionAfter)
	}
}

// mt940ExportLedger is a bare ledger with acct1 known through its
// mt940-system IBAN mapping (LG-487): no journal rows, so an MT940
// statement imports and the :62F: folds to 0. The IBAN is the
// round-trip test's.
func mt940ExportLedger(t *testing.T) *Ledger {
	t.Helper()
	l := mt202ExportTestLedger(t, mustAuditLog(t))
	if err := l.SetExternalMapping("acct1", ExternalSystemMT940, "DE89370400440532013000", "test"); err != nil {
		t.Fatal(err)
	}
	return l
}

// mt940ExportDoc renders a one-line MT940 statement citing
// MT202-REF-1: opening 0, one :61: line, and a :62F:/:64: that
// foot it. mark is the C/D mark, amount the 15d comma amount,
// closing the signed closing-balance tag body.
func mt940ExportDoc(stmtRef, mark, amount, closing string) string {
	return mt940Doc(stmtRef, "DE89370400440532013000", "C261005USD0,00", closing, closing,
		mt940Line("261005", "1005", mark, amount, "MT202-REF-1"))
}

// A :61: D line citing an outbound MT202 this ledger rendered
// (second form, LG-487) matches against the export registry: no
// journal row exists, so EntryID stays empty and the :20: is
// carried as ExportReference, with the export's amount and the
// credit leg in the report.
func TestImportMT940ExportMatch(t *testing.T) {
	l := mt940ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-EX", "D", "2500,00", "D261005USD2500,00")))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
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
func TestImportMT940ExportAmountMismatch(t *testing.T) {
	l := mt940ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-EXAM", "D", "2400,00", "D261005USD2400,00")))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if rep.Mismatched != 1 || rep.Lines[0].Status != CAMT053Mismatched {
		t.Fatalf("line = %+v, want mismatched", rep.Lines[0])
	}
	m := rep.Lines[0]
	if m.ExportReference != "MT202-REF-1" || m.EntryAmountCents != 250000 {
		t.Errorf("line = %+v, want export MT202-REF-1 at 250000", m)
	}
	if m.Reason != "amount differs: statement 240000, export 250000" {
		t.Errorf("reason = %q, want the both-amounts reason", m.Reason)
	}
}

// A :61: C line citing an outbound MT202 is a direction mismatch:
// the export is the credit leg (money out), a C line claims money
// in.
func TestImportMT940ExportDirectionMismatch(t *testing.T) {
	l := mt940ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-EXDM", "C", "2500,00", "C261005USD2500,00")))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if rep.Mismatched != 1 || rep.Lines[0].Status != CAMT053Mismatched {
		t.Fatalf("line = %+v, want mismatched", rep.Lines[0])
	}
	m := rep.Lines[0]
	if m.ExportReference != "MT202-REF-1" || m.EntryCredit {
		t.Errorf("line = %+v, want export MT202-REF-1 with entry_credit false", m)
	}
	if m.Reason != "direction differs: statement and export disagree on the C/D mark" {
		t.Errorf("reason = %q, want the direction reason", m.Reason)
	}
}

// Journal first (LG-487): a reference that is both a journal key
// (the seeded entry's ID) and an outbound MT202 :20: matches the
// journal row — ExportReference stays empty.
func TestImportMT940JournalBeatsExport(t *testing.T) {
	l := mt940ExportLedger(t)
	if _, _, err := l.Post(JournalEntry{
		ID: "MT202-REF-1", DebitAccount: "acct1", CreditAccount: "bank",
		AmountCents: 250000, Currency: "USD",
		CreatedAt: time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-JB", "D", "2500,00", "D261005USD2500,00")))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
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
	if m.Reason != "direction differs: statement and journal disagree on the C/D mark" {
		t.Errorf("reason = %q, want the journal direction reason", m.Reason)
	}
}

// A :61: line citing a :20: this ledger never rendered is still
// unmatched, with the journal reason.
func TestImportMT940ExportUnregistered(t *testing.T) {
	l := mt940ExportLedger(t)
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-NOEX", "D", "2500,00", "D261005USD2500,00")))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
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

// The export tier is a candidate only in the statement's
// currency (LG-487): a :20: registered in EUR leaves a USD
// statement line unmatched exactly as if it were unregistered.
func TestImportMT940ExportCurrencyMismatch(t *testing.T) {
	l := mt940ExportLedger(t)
	m := mt202Sample()
	m.Currency = "EUR"
	if _, err := l.ExportMT202Registered(m, "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-CUR", "D", "2500,00", "D261005USD2500,00")))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	line := rep.Lines[0]
	if line.Status != CAMT053Unmatched {
		t.Fatalf("line = %+v, want unmatched (currency gate)", line)
	}
	if line.ExportReference != "" {
		t.Errorf("export_reference = %q, want empty", line.ExportReference)
	}
	if line.Reason != "no journal entry carries this reference" {
		t.Errorf("reason = %q, want the journal reason", line.Reason)
	}
}

// Restart recovery (LG-487): the export registry is in-memory, so
// a statement arriving before the outbound MT202 is re-exported
// is unmatched; re-exporting the same :20: with the same terms
// restores it (a warm re-export is a Duplicate), and a fresh
// statement document then matches.
func TestImportMT940ExportRestartRecovery(t *testing.T) {
	l := mt940ExportLedger(t)

	first, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-R1", "D", "2500,00", "D261005USD2500,00")))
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

	second, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-R2", "D", "2500,00", "D261005USD2500,00")))
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if second.Lines[0].Status != CAMT053Matched || second.Lines[0].ExportReference != "MT202-REF-1" {
		t.Fatalf("second line = %+v, want matched via export MT202-REF-1", second.Lines[0])
	}
}

// A fully matched statement whose only line cites an outbound
// MT202 (LG-491) reconciles its :62F: balance: the export posts
// no journal row, but the matched line's amount counts out of
// the closing fold, so no residual remains.
func TestImportMT940ExportBalanceReconciles(t *testing.T) {
	l := mt940ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-EXB", "D", "2500,00", "D261005USD2500,00")))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if rep.Matched != 1 || rep.Mismatched != 0 || rep.Unmatched != 0 {
		t.Fatalf("match counts = %d/%d/%d, want 1/0/0", rep.Matched, rep.Mismatched, rep.Unmatched)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (the matched export line counts into the :62F: fold)", rep.BalanceMismatches)
	}
}

// A journal line and an export line in one statement each count
// once: the journal row folds, the export line adjusts, and the
// :62F: reconciles.
func TestImportMT940ExportBalanceJournalAndExportMix(t *testing.T) {
	l := mt940ExportLedger(t)
	mt940Seed(t, l)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	doc := mt940Doc("STMT-MIX", "DE89370400440532013000", "C261005USD0,00", "D261005USD2350,00", "D261005USD2350,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"),
		mt940Line("261005", "1005", "D", "2500,00", "MT202-REF-1"))
	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if rep.Matched != 2 || rep.Mismatched != 0 || rep.Unmatched != 0 {
		t.Fatalf("match counts = %d/%d/%d, want 2/0/0", rep.Matched, rep.Mismatched, rep.Unmatched)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (journal 150,00 folds, export 2500,00 adjusts)", rep.BalanceMismatches)
	}
}

// A C line citing an outbound MT202 is mismatched on direction
// and never counts into the fold: the :62F: residual is reported
// as-is.
func TestImportMT940ExportBalanceCreditLineResidual(t *testing.T) {
	l := mt940ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-EXC", "C", "2500,00", "C261005USD2500,00")))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if rep.Mismatched != 1 || rep.Lines[0].ExportReference != "MT202-REF-1" {
		t.Fatalf("line = %+v, want mismatched via export MT202-REF-1", rep.Lines[0])
	}
	if len(rep.BalanceMismatches) != 1 {
		t.Fatalf("balance mismatches = %+v, want 1 (the C line never counts)", rep.BalanceMismatches)
	}
	m := rep.BalanceMismatches[0]
	if m.ReportedCents != 250000 || m.LedgerCents != 0 {
		t.Errorf("mismatch = %+v, want reported 250000 vs ledger 0", m)
	}
}

// An export line that mismatches on amount, or cites a :20: the
// ledger never rendered, is not counted into the fold: the :62F:
// residual is unchanged.
func TestImportMT940ExportBalanceMismatchedExportNotCounted(t *testing.T) {
	l := mt940ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-EXAM2", "D", "2400,00", "D261005USD2400,00")))
	if err != nil {
		t.Fatalf("ImportMT940 (amount mismatch): %v", err)
	}
	if rep.Lines[0].Status != CAMT053Mismatched {
		t.Fatalf("line = %+v, want mismatched on amount", rep.Lines[0])
	}
	if len(rep.BalanceMismatches) != 1 || rep.BalanceMismatches[0].LedgerCents != 0 {
		t.Errorf("balance mismatches = %+v, want 1 with ledger 0", rep.BalanceMismatches)
	}

	plain := mt940ExportLedger(t)
	rep, err = plain.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-NOEX2", "D", "2500,00", "D261005USD2500,00")))
	if err != nil {
		t.Fatalf("ImportMT940 (unregistered): %v", err)
	}
	if rep.Lines[0].Status != CAMT053Unmatched {
		t.Fatalf("line = %+v, want unmatched", rep.Lines[0])
	}
	if len(rep.BalanceMismatches) != 1 || rep.BalanceMismatches[0].ReportedCents != -250000 || rep.BalanceMismatches[0].LedgerCents != 0 {
		t.Errorf("balance mismatches = %+v, want 1 reported -250000 vs ledger 0", rep.BalanceMismatches)
	}
}

// A reference that is both a journal key and an outbound :20:
// matches the journal row (LG-487) and counts exactly once: the
// journal fold already carries it, so the export tier adds
// nothing and the :62F: reconciles.
func TestImportMT940ExportBalanceJournalWinsCountsOnce(t *testing.T) {
	l := mt940ExportLedger(t)
	if _, _, err := l.Post(JournalEntry{
		ID: "MT202-REF-1", DebitAccount: "bank", CreditAccount: "acct1",
		AmountCents: 250000, Currency: "USD",
		CreatedAt: time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-JW", "D", "2500,00", "D261005USD2500,00")))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	m := rep.Lines[0]
	if m.Status != CAMT053Matched || m.EntryID != "MT202-REF-1" {
		t.Fatalf("line = %+v, want matched on journal MT202-REF-1", m)
	}
	if m.ExportReference != "" {
		t.Errorf("export_reference = %q, want empty (journal wins)", m.ExportReference)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (the journal row counts once)", rep.BalanceMismatches)
	}
}

// A :60F: that agrees with the ledger fold before its value date
// adds no mismatch: the opening (150,00, seeded the day before
// the opening value date) and the closing both foot (LG-493).
func TestImportMT940OpeningBalanceAgrees(t *testing.T) {
	l := New()
	post := func(id, debit, credit string, cents int64, at time.Time) {
		if _, _, err := l.Post(JournalEntry{
			ID: id, DebitAccount: AccountID(debit), CreditAccount: AccountID(credit),
			AmountCents: cents, Currency: "USD", CreatedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// 150,00 before the opening day folds into the :60F:; 50,00
	// on the opening day is a line, not opening.
	post("open-e0", "acct1", "bank", 15000, time.Date(2026, 10, 4, 10, 0, 0, 0, time.UTC))
	post("open-e1", "acct1", "bank", 5000, time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC))
	doc := mt940Doc("OPEN-OK-1", "acct1", "C261005USD150,00", "C261005USD200,00", "C261005USD200,00",
		mt940Line("261005", "1005", "C", "50,00", "open-e1"))
	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("mismatches = %+v, want none", rep.BalanceMismatches)
	}
	if rep.OpeningBalanceCents != 15000 {
		t.Errorf("opening = %d, want 15000", rep.OpeningBalanceCents)
	}
}

// Only the :60F: disagrees: the bank reports the opening 200,00
// high and a :61: D line over-recorded in the same direction
// (250,00 against a 50,00 journal row) compensates by the same
// amount, so the document still foots and the :62F: still agrees
// with the ledger — the single mismatch pins the break to the
// opening instant (LG-493).
func TestImportMT940OpeningBalanceMismatchOnly(t *testing.T) {
	l := New()
	mt940Seed(t, l)
	if _, _, err := l.Post(JournalEntry{
		ID: "fee-e1", DebitAccount: "bank", CreditAccount: "acct1",
		AmountCents: 5000, Currency: "USD",
		CreatedAt: time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	// Opening 200,00 on 2026-10-05, but the ledger folds 0 before
	// that day (both seed rows post at 10:00 on the day itself);
	// the D line claims 250,00 against the 50,00 journal row, so
	// :62F: 100,00 agrees (150,00 − 50,00).
	doc := mt940Doc("OPEN-MISM-1", "acct1", "C261005USD200,00", "C261005USD100,00", "C261005USD100,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"),
		mt940Line("261005", "1005", "D", "250,00", "fee-e1"))
	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if len(rep.BalanceMismatches) != 1 {
		t.Fatalf("mismatches = %+v, want 1", rep.BalanceMismatches)
	}
	m := rep.BalanceMismatches[0]
	if m.Currency != "USD" || m.ReportedCents != 20000 || m.LedgerCents != 0 {
		t.Errorf("mismatch = %+v, want USD/20000/0", m)
	}
	if want := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC); !m.At.Equal(want) {
		t.Errorf("mismatch At = %v, want %v", m.At, want)
	}
}

// Both balances disagree: the opening mismatch is listed first,
// and the two are told apart by At (LG-493).
func TestImportMT940OpeningAndClosingBalanceMismatch(t *testing.T) {
	l := New()
	mt940Seed(t, l)
	doc := mt940Doc("OPEN-CLOSE-1", "acct1", "C261005USD200,00", "C261005USD350,00", "C261005USD350,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if len(rep.BalanceMismatches) != 2 {
		t.Fatalf("mismatches = %+v, want 2", rep.BalanceMismatches)
	}
	opening, closing := rep.BalanceMismatches[0], rep.BalanceMismatches[1]
	if opening.ReportedCents != 20000 || opening.LedgerCents != 0 {
		t.Errorf("opening mismatch = %+v, want 20000/0", opening)
	}
	if want := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC); !opening.At.Equal(want) {
		t.Errorf("opening At = %v, want %v", opening.At, want)
	}
	if closing.ReportedCents != 35000 || closing.LedgerCents != 15000 {
		t.Errorf("closing mismatch = %+v, want 35000/15000", closing)
	}
	if want := time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC); !closing.At.Equal(want) {
		t.Errorf("closing At = %v, want %v", closing.At, want)
	}
}

// A row dated on the opening value date counts as a line, not as
// opening: the seed posts at 10:00 on 2026-10-05, the :60F: of
// 0,00 on that day agrees with the fold before it (LG-493).
func TestImportMT940OpeningBalanceSameDayRowNotOpening(t *testing.T) {
	l := New()
	mt940Seed(t, l)
	doc := mt940Doc("OPEN-DAY-1", "acct1", "C261005USD0,00", "C261005USD150,00", "C261005USD150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	rep, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("mismatches = %+v, want none", rep.BalanceMismatches)
	}
}

// A :60F: in USD against a :62F: in EUR is a 400 at the parse
// layer — the opening comparison never sees it (LG-493).
func TestParseMT940RejectsOpeningClosingCurrencyMismatch(t *testing.T) {
	doc := mt940Doc("CCY-1", "acct1", "C261005USD0,00", "C261005EUR150,00", "C261005EUR150,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"))
	if _, err := ParseMT940(doc); !errors.Is(err, ErrInvalidMT940) {
		t.Errorf("ParseMT940 currency mismatch: err = %v, want ErrInvalidMT940", err)
	}
}

// Re-importing a document with an opening mismatch returns the
// stored report — the opening mismatch included — with Duplicate
// set (LG-493).
func TestImportMT940OpeningMismatchIdempotentReplay(t *testing.T) {
	l := New()
	mt940Seed(t, l)
	if _, _, err := l.Post(JournalEntry{
		ID: "fee-e1", DebitAccount: "bank", CreditAccount: "acct1",
		AmountCents: 5000, Currency: "USD",
		CreatedAt: time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	doc := mt940Doc("OPEN-IDEM-1", "acct1", "C261005USD200,00", "C261005USD100,00", "C261005USD100,00",
		mt940Line("261005", "1005", "C", "150,00", "mt940-e1"),
		mt940Line("261005", "1005", "D", "250,00", "fee-e1"))
	first, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("first ImportMT940: %v", err)
	}
	if first.Duplicate || len(first.BalanceMismatches) != 1 {
		t.Fatalf("first import: duplicate=%v mismatches=%+v, want false/1", first.Duplicate, first.BalanceMismatches)
	}
	second, err := l.ImportMT940("acct1", []byte(doc))
	if err != nil {
		t.Fatalf("second ImportMT940: %v", err)
	}
	if !second.Duplicate {
		t.Errorf("second import: duplicate = false, want true")
	}
	if len(second.BalanceMismatches) != 1 || second.BalanceMismatches[0] != first.BalanceMismatches[0] {
		t.Errorf("replay mismatches = %+v, want %+v", second.BalanceMismatches, first.BalanceMismatches)
	}
}

// The outbound MT202 adjustment (LG-491) counts into the :62F:
// fold only: a matched export line leaves the :60F: comparison
// untouched — the opening still folds the journal only (LG-493).
func TestImportMT940ExportBalanceOpeningUnaffected(t *testing.T) {
	l := mt940ExportLedger(t)
	if _, err := l.ExportMT202Registered(mt202Sample(), "ledger-operator"); err != nil {
		t.Fatalf("ExportMT202Registered: %v", err)
	}
	rep, err := l.ImportMT940("acct1", []byte(mt940ExportDoc("STMT-EXOPEN", "D", "2500,00", "D261005USD2500,00")))
	if err != nil {
		t.Fatalf("ImportMT940: %v", err)
	}
	if len(rep.BalanceMismatches) != 0 {
		t.Errorf("balance mismatches = %+v, want none (opening 0,00 folds 0; the matched export line counts into the :62F: fold only)", rep.BalanceMismatches)
	}
}
