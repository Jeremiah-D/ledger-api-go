package ledger

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestCAMT053ExportRenderRoundTrip is the core invertibility test:
// RenderCAMT053Statement must emit exactly what ParseCAMT053 reads
// back — import(export(x)) == x.
func TestCAMT053ExportRenderRoundTrip(t *testing.T) {
	base := time.Date(2026, 10, 20, 9, 30, 15, 0, time.UTC)
	txns := []CAMT053Transaction{
		{Account: "DE89370400440532013000", Currency: "EUR", StmtID: "STMT-1", Seq: 1, Direction: CAMT053DirectionIn, AmountCents: 25000, PostedAt: base, Memo: "invoice 42", EndToEndID: "e2e-1"},
		{Account: "DE89370400440532013000", Currency: "EUR", StmtID: "STMT-1", Seq: 2, Direction: CAMT053DirectionOut, AmountCents: 999, PostedAt: base.Add(2 * time.Hour), EndToEndID: "e2e-2"},
		{Account: "DE89370400440532013000", Currency: "USD", StmtID: "STMT-1", Seq: 3, Direction: CAMT053DirectionIn, AmountCents: 1, PostedAt: base.Add(26 * time.Hour), Memo: "a | b", EndToEndID: "e2e-3"},
	}
	doc, err := RenderCAMT053Statement("DE89370400440532013000", "STMT-1", "MSG-1", nil, txns)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), `xmlns="urn:iso:std:iso:20022:tech:xsd:camt.053.001.02"`) {
		t.Fatal("export does not declare the camt.053.001.02 namespace")
	}
	if !strings.HasPrefix(string(doc), "<?xml") {
		t.Fatal("export does not start with the XML declaration")
	}
	back, err := ParseCAMT053(doc)
	if err != nil {
		t.Fatalf("re-parse of own export: %v", err)
	}
	if !reflect.DeepEqual(back.Transactions, txns) {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", back.Transactions, txns)
	}
	// MsgId default: empty msgID falls back to the statement ID.
	doc2, err := RenderCAMT053Statement("acct", "STMT-9", "", nil, txns[:1])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc2), "<MsgId>STMT-9</MsgId>") {
		t.Fatalf("default MsgId not applied:\n%s", doc2)
	}
}

func TestCAMT053ExportFromLedger(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	acct := AccountID("ops")
	// ops is the debit leg -> inflow (CRDT).
	mustPostOFX(t, l, "x1", acct, "equity", 15000, "USD", base)
	// ops is the credit leg -> outflow (DBIT), with an idempotency key.
	e2, dup, err := l.Post(JournalEntry{ID: "x2", DebitAccount: "rent", CreditAccount: acct, AmountCents: 20000, Currency: "USD", CreatedAt: base.Add(time.Hour), Memo: "rent oct", IdempotencyKey: "key-x2"})
	if err != nil || dup {
		t.Fatalf("Post(x2): %v dup=%v", err, dup)
	}
	_ = e2
	// Different currency, same account.
	mustPostOFX(t, l, "x3", acct, "equity", 5000, "EUR", base.Add(2*time.Hour))

	doc, err := l.ExportCAMT053(CAMT053ExportOptions{Account: acct, StmtID: "S-1"})
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := ParseCAMT053(doc)
	if err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	txns := stmt.Transactions
	if len(txns) != 3 {
		t.Fatalf("got %d transactions, want 3", len(txns))
	}
	want := []struct {
		dir    CAMT053Direction
		amount int64
		ccy    string
		e2e    string
		memo   string
		seq    int
	}{
		{CAMT053DirectionIn, 15000, "USD", "x1", "", 1},
		{CAMT053DirectionOut, 20000, "USD", "key-x2", "rent oct", 2},
		{CAMT053DirectionIn, 5000, "EUR", "x3", "", 3},
	}
	for i, w := range want {
		g := txns[i]
		if g.Direction != w.dir || g.AmountCents != w.amount || g.Currency != w.ccy ||
			g.EndToEndID != w.e2e || g.Memo != w.memo || g.Seq != w.seq ||
			g.StmtID != "S-1" || g.Account != acct {
			t.Fatalf("txn %d: got %+v, want %+v", i, g, w)
		}
	}
	if !txns[0].PostedAt.Equal(base) {
		t.Fatalf("booking date lost precision: %v", txns[0].PostedAt)
	}
	// Currency filter.
	docUSD, err := l.ExportCAMT053(CAMT053ExportOptions{Account: acct, StmtID: "S-2", Currency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	stmtUSD, err := ParseCAMT053(docUSD)
	if err != nil {
		t.Fatal(err)
	}
	txnsUSD := stmtUSD.Transactions
	if len(txnsUSD) != 2 {
		t.Fatalf("currency filter: got %d, want 2", len(txnsUSD))
	}
	// Window filter: only x2 falls in [base+30m, base+90m).
	docW, err := l.ExportCAMT053(CAMT053ExportOptions{Account: acct, StmtID: "S-3", Since: base.Add(30 * time.Minute), Until: base.Add(90 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	stmtW, err := ParseCAMT053(docW)
	if err != nil {
		t.Fatal(err)
	}
	txnsW := stmtW.Transactions
	if len(txnsW) != 1 || txnsW[0].EndToEndID != "key-x2" {
		t.Fatalf("window filter: %+v", txnsW)
	}
}

func TestCAMT053ExportValidation(t *testing.T) {
	l := New()
	if _, err := l.ExportCAMT053(CAMT053ExportOptions{StmtID: "S"}); err == nil {
		t.Fatal("expected error for empty account")
	}
	if _, err := l.ExportCAMT053(CAMT053ExportOptions{Account: "a"}); err == nil {
		t.Fatal("expected error for empty statement ID")
	}
	if _, err := l.ExportCAMT053(CAMT053ExportOptions{Account: "a", StmtID: "S", Currency: "US"}); err == nil {
		t.Fatal("expected error for bad currency")
	}
	base := time.Now().UTC()
	if _, err := l.ExportCAMT053(CAMT053ExportOptions{Account: "a", StmtID: "S", Since: base, Until: base.Add(-time.Hour)}); err == nil {
		t.Fatal("expected error for inverted range")
	}
	if _, err := RenderCAMT053Statement("a", "", "m", nil, nil); err == nil {
		t.Fatal("expected error for empty statement ID in render")
	}
	if _, err := RenderCAMT053Statement("", "s", "m", nil, nil); err == nil {
		t.Fatal("expected error for empty account in render")
	}
	badDir := []CAMT053Transaction{{Account: "a", Currency: "USD", StmtID: "s", Seq: 1, Direction: "sideways", AmountCents: 1, PostedAt: base}}
	if _, err := RenderCAMT053Statement("a", "s", "m", nil, badDir); err == nil {
		t.Fatal("expected error for bad direction in render")
	}
	badCcy := []CAMT053Transaction{{Account: "a", Currency: "usd", StmtID: "s", Seq: 1, Direction: CAMT053DirectionIn, AmountCents: 1, PostedAt: base}}
	if _, err := RenderCAMT053Statement("a", "s", "m", nil, badCcy); err == nil {
		t.Fatal("expected error for lowercase currency in render")
	}
	noDate := []CAMT053Transaction{{Account: "a", Currency: "USD", StmtID: "s", Seq: 1, Direction: CAMT053DirectionIn, AmountCents: 1}}
	if _, err := RenderCAMT053Statement("a", "s", "m", nil, noDate); err == nil {
		t.Fatal("expected error for missing booking date in render")
	}
}

func TestCAMT053ExportEmpty(t *testing.T) {
	l := New()
	doc, err := l.ExportCAMT053(CAMT053ExportOptions{Account: "ghost", StmtID: "S-EMPTY"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(doc)
	if !strings.Contains(s, "<Id>S-EMPTY</Id>") {
		t.Fatalf("empty export missing Stmt Id:\n%s", s)
	}
	if strings.Contains(s, "<Ntry>") {
		t.Fatalf("empty export should have no entries:\n%s", s)
	}
	// Documented asymmetry: the parser is strict about importing only
	// real statements, so it rejects the empty export.
	if _, err := ParseCAMT053(doc); err == nil {
		t.Fatal("expected ParseCAMT053 to reject the empty export")
	}
}

func TestCAMT053ExportExternalMapping(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	mustPostOFX(t, l, "m1", "ops", "equity", 1000, "USD", base)
	if err := l.SetExternalMapping("ops", ExternalSystemCAMT053, "DE89370400440532013000", "test"); err != nil {
		t.Fatal(err)
	}
	doc, err := l.ExportCAMT053(CAMT053ExportOptions{Account: "ops", StmtID: "S-M"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "DE89370400440532013000</Id>") {
		t.Fatalf("export does not name the mapped account ID:\n%s", doc)
	}
	stmt, err := ParseCAMT053(doc)
	if err != nil {
		t.Fatal(err)
	}
	txns := stmt.Transactions
	if txns[0].Account != "DE89370400440532013000" {
		t.Fatalf("parsed account: %q", txns[0].Account)
	}
}

// TestCAMT053ExportSkipsPendingReview pins the OFX/statement rule: a
// pending-review row never touched balances, so the bank statement
// must not show it.
func TestCAMT053ExportSkipsPendingReview(t *testing.T) {
	l := New()
	base := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	mustPostOFX(t, l, "v1", "ops", "equity", 1000, "USD", base)
	if _, _, err := l.Post(JournalEntry{ID: "p1", DebitAccount: "ops", CreditAccount: "equity", AmountCents: 2000, Currency: "USD", CreatedAt: base, PendingReview: true}); err != nil {
		t.Fatal(err)
	}
	doc, err := l.ExportCAMT053(CAMT053ExportOptions{Account: "ops", StmtID: "S-P"})
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := ParseCAMT053(doc)
	if err != nil {
		t.Fatal(err)
	}
	txns := stmt.Transactions
	if len(txns) != 1 || txns[0].AmountCents != 1000 {
		t.Fatalf("pending-review row leaked into export: %+v", txns)
	}
}

// TestRenderCAMT053StatementBalancesSevenTypes (LG-507): a statement
// carrying one snapshot of each of the seven types renders all seven
// Bal blocks and re-parses to the same balances, in order — including
// a negative interim balance, whose sign rides in CdtDbtInd (DBIT)
// and comes back signed.
func TestRenderCAMT053StatementBalancesSevenTypes(t *testing.T) {
	at := time.Now().UTC().Add(time.Minute)
	posted := time.Now().UTC()
	txns := []CAMT053Transaction{
		{Account: "acct-bal", Currency: "USD", StmtID: "STMT-BAL-7", Seq: 1, Direction: CAMT053DirectionIn, AmountCents: 50000, PostedAt: posted, EndToEndID: "e2e-bal-7"},
	}
	balances := []CAMT052Balance{
		{Type: CAMT052BalanceOPBD, Currency: "USD", AmountCents: 50000, At: at},
		{Type: CAMT052BalanceCLBD, Currency: "USD", AmountCents: 57525, At: at},
		{Type: CAMT052BalanceITBD, Currency: "USD", AmountCents: 51000, At: at},
		{Type: CAMT052BalanceITAV, Currency: "USD", AmountCents: -50500, At: at},
		{Type: CAMT052BalanceFWAV, Currency: "USD", AmountCents: 60000, At: at},
		{Type: CAMT052BalanceCLAV, Currency: "USD", AmountCents: 59000, At: at},
		{Type: CAMT052BalancePRCD, Currency: "USD", AmountCents: 45000, At: at},
	}
	doc, err := RenderCAMT053Statement("acct-bal", "STMT-BAL-7", "MSG-BAL-7", balances, txns)
	if err != nil {
		t.Fatalf("RenderCAMT053Statement: %v", err)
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
	stmt, err := ParseCAMT053(doc)
	if err != nil {
		t.Fatalf("ParseCAMT053(rendered): %v", err)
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
	if len(stmt.Transactions) != 1 || stmt.Transactions[0].AmountCents != 50000 {
		t.Errorf("transactions = %+v, want one 50000 entry", stmt.Transactions)
	}
}

// TestRenderCAMT053StatementBalanceRejects (LG-507): INFO, XPCD, and
// any other unknown balance type are rejected, as are a bad currency
// and a missing Bal date — the renderer is fail-loud, so a rendered
// document always re-parses.
func TestRenderCAMT053StatementBalanceRejects(t *testing.T) {
	at := time.Now().UTC().Add(time.Minute)
	base := []CAMT053Transaction{{Account: "acct-bal", Currency: "USD", StmtID: "s", Seq: 1, Direction: CAMT053DirectionIn, AmountCents: 10000, PostedAt: time.Now().UTC()}}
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
			if _, err := RenderCAMT053Statement("acct-bal", "STMT-BAL-R", "MSG-BAL-R", []CAMT052Balance{tc.bal}, base); !errors.Is(err, ErrInvalidCAMT053Export) {
				t.Fatalf("err = %v, want ErrInvalidCAMT053Export", err)
			}
		})
	}
}

// TestRenderCAMT053StatementDuplicateBalanceRejects (LG-507): the
// import side's duplicate rule holds on render too — OPBD/CLBD/PRCD/
// CLAV one per currency, ITBD/ITAV/FWAV one per currency per instant
// — while the same interim type at two instants renders fine.
func TestRenderCAMT053StatementDuplicateBalanceRejects(t *testing.T) {
	at := time.Now().UTC().Add(time.Minute)
	base := []CAMT053Transaction{{Account: "acct-bal", Currency: "USD", StmtID: "s", Seq: 1, Direction: CAMT053DirectionIn, AmountCents: 10000, PostedAt: time.Now().UTC()}}
	reject := []struct {
		name string
		bals []CAMT052Balance
	}{
		{"duplicate CLAV", []CAMT052Balance{
			{Type: CAMT052BalanceCLAV, Currency: "USD", AmountCents: 59000, At: at},
			{Type: CAMT052BalanceCLAV, Currency: "USD", AmountCents: 59100, At: at},
		}},
		{"duplicate ITAV same instant", []CAMT052Balance{
			{Type: CAMT052BalanceITAV, Currency: "USD", AmountCents: 50500, At: at},
			{Type: CAMT052BalanceITAV, Currency: "USD", AmountCents: 50600, At: at},
		}},
	}
	for _, tc := range reject {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RenderCAMT053Statement("acct-bal", "STMT-BAL-D", "MSG-BAL-D", tc.bals, base); !errors.Is(err, ErrInvalidCAMT053Export) {
				t.Fatalf("err = %v, want ErrInvalidCAMT053Export", err)
			}
		})
	}
	// Same interim type at two instants is legal and renders both.
	doc, err := RenderCAMT053Statement("acct-bal", "STMT-BAL-D", "MSG-BAL-D", []CAMT052Balance{
		{Type: CAMT052BalanceITAV, Currency: "USD", AmountCents: 50500, At: at},
		{Type: CAMT052BalanceITAV, Currency: "USD", AmountCents: 50600, At: at.Add(time.Hour)},
	}, base)
	if err != nil {
		t.Fatalf("two-instant ITAV: %v", err)
	}
	if strings.Count(string(doc), "<Cd>ITAV</Cd>") != 2 {
		t.Errorf("want 2 ITAV blocks, doc:\n%s", doc)
	}
}

// TestRenderCAMT053StatementNoBalancesBehavesAsBefore (LG-507): a
// statement without Balances renders no Bal block and re-parses with
// Balances empty — the pre-LG-507 behaviour is unchanged.
func TestRenderCAMT053StatementNoBalancesBehavesAsBefore(t *testing.T) {
	txns := []CAMT053Transaction{{Account: "acct-bal", Currency: "USD", StmtID: "STMT-BAL-0", Seq: 1, Direction: CAMT053DirectionIn, AmountCents: 10000, PostedAt: time.Now().UTC(), EndToEndID: "e2e-bal-0"}}
	doc, err := RenderCAMT053Statement("acct-bal", "STMT-BAL-0", "MSG-BAL-0", nil, txns)
	if err != nil {
		t.Fatalf("RenderCAMT053Statement: %v", err)
	}
	if strings.Contains(string(doc), "<Bal>") {
		t.Errorf("no-balance render carries a Bal block:\n%s", doc)
	}
	stmt, err := ParseCAMT053(doc)
	if err != nil {
		t.Fatalf("ParseCAMT053(rendered): %v", err)
	}
	if len(stmt.Balances) != 0 {
		t.Errorf("got %d balances, want 0", len(stmt.Balances))
	}
}

// TestExportCAMT053BalancesRoundTrip (LG-507): the journal export
// attaches one OPBD/CLBD pair per currency — the booked balance just
// before the window opens and just before it closes — and the export
// re-parses to the same balances, with the import reporting no gap
// and both entries matched.
func TestExportCAMT053BalancesRoundTrip(t *testing.T) {
	l := New()
	acct := AccountID("acct-507")
	t1 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	seed := []JournalEntry{
		{ID: "lg507-a", DebitAccount: acct, CreditAccount: "equity", AmountCents: 10000, Currency: "USD", CreatedAt: t1},
		{ID: "lg507-b", DebitAccount: "rent", CreditAccount: acct, AmountCents: 3000, Currency: "USD", CreatedAt: t2},
	}
	for _, e := range seed {
		if _, dup, err := l.Post(e); err != nil || dup {
			t.Fatalf("seed Post(%s) = dup=%v err=%v", e.ID, dup, err)
		}
	}
	doc, err := l.ExportCAMT053(CAMT053ExportOptions{
		Account: acct,
		StmtID:  "S-507",
		Since:   t1.Add(-time.Hour),
		Until:   t2.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ExportCAMT053: %v", err)
	}
	stmt, err := ParseCAMT053(doc)
	if err != nil {
		t.Fatalf("ParseCAMT053(exported): %v", err)
	}
	if len(stmt.Balances) != 2 {
		t.Fatalf("got %d balances, want 2: %+v", len(stmt.Balances), stmt.Balances)
	}
	// OPBD at Since is 0 (nothing posted before the window opens);
	// CLBD at Until is 7000 (10000 in, 3000 out).
	want := []struct {
		typ    string
		amount int64
		at     time.Time
	}{
		{CAMT052BalanceOPBD, 0, t1.Add(-time.Hour)},
		{CAMT052BalanceCLBD, 7000, t2.Add(time.Hour)},
	}
	for i, w := range want {
		b := stmt.Balances[i]
		if b.Type != w.typ || b.Currency != "USD" || b.AmountCents != w.amount || !b.At.Equal(w.at) {
			t.Errorf("balances[%d] = %+v, want %s/USD/%d at %s", i, b, w.typ, w.amount, w.at)
		}
	}
	report, err := l.ImportCAMT053(acct, doc, CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053(exported): %v", err)
	}
	if len(report.BalanceMismatches) != 0 {
		t.Errorf("got %d mismatches, want 0: %+v", len(report.BalanceMismatches), report.BalanceMismatches)
	}
	if len(report.Balances) != 2 {
		t.Errorf("report balances = %d, want 2", len(report.Balances))
	}
	if report.Matched != 2 {
		t.Errorf("matched = %d, want 2", report.Matched)
	}
}

// TestExportCAMT053NegativeCLBDRoundTrip (LG-507): an account whose
// booked balance is negative at the window close exports that CLBD
// as an absolute amount with DBIT, re-parses to the signed value,
// and re-imports with no gap. The unbounded export also pins the
// closing anchor: CLBD sits one second past the last entry, so the
// last entry counts in the fold.
func TestExportCAMT053NegativeCLBDRoundTrip(t *testing.T) {
	l := New()
	acct := AccountID("acct-507-neg")
	t1 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	seed := []JournalEntry{
		{ID: "lg507-n1", DebitAccount: "supplier", CreditAccount: acct, AmountCents: 7000, Currency: "USD", CreatedAt: t1},
		{ID: "lg507-n2", DebitAccount: acct, CreditAccount: "equity", AmountCents: 1000, Currency: "USD", CreatedAt: t2},
	}
	for _, e := range seed {
		if _, dup, err := l.Post(e); err != nil || dup {
			t.Fatalf("seed Post(%s) = dup=%v err=%v", e.ID, dup, err)
		}
	}
	doc, err := l.ExportCAMT053(CAMT053ExportOptions{Account: acct, StmtID: "S-507-NEG"})
	if err != nil {
		t.Fatalf("ExportCAMT053: %v", err)
	}
	if !strings.Contains(string(doc), "<Amt Ccy=\"USD\">60.00</Amt>") {
		t.Errorf("negative CLBD not rendered absolute 60.00:\n%s", doc)
	}
	stmt, err := ParseCAMT053(doc)
	if err != nil {
		t.Fatalf("ParseCAMT053(exported): %v", err)
	}
	if len(stmt.Balances) != 2 {
		t.Fatalf("got %d balances, want 2: %+v", len(stmt.Balances), stmt.Balances)
	}
	// OPBD at t1 is 0 (nothing before the first entry); CLBD one
	// second past t2 is -6000: the 7000 outflow posted at t1, the
	// 1000 inflow at t2, both counted.
	if b := stmt.Balances[0]; b.Type != CAMT052BalanceOPBD || b.AmountCents != 0 || !b.At.Equal(t1) {
		t.Errorf("balances[0] = %+v, want OPBD/0 at %s", b, t1)
	}
	if b := stmt.Balances[1]; b.Type != CAMT052BalanceCLBD || b.AmountCents != -6000 || !b.At.Equal(t2.Add(time.Second)) {
		t.Errorf("balances[1] = %+v, want CLBD/-6000 at %s", b, t2.Add(time.Second))
	}
	report, err := l.ImportCAMT053(acct, doc, CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053(exported): %v", err)
	}
	if len(report.BalanceMismatches) != 0 {
		t.Errorf("got %d mismatches, want 0: %+v", len(report.BalanceMismatches), report.BalanceMismatches)
	}
}

// TestImportCAMT053ExportedPRCDGapReport (LG-507): a rendered
// statement whose PRCD disagrees with the ledger fold round-trips
// through ImportCAMT053 as a reported gap — the import still
// succeeds and the entry still matches its journal row.
func TestImportCAMT053ExportedPRCDGapReport(t *testing.T) {
	l := New()
	acct := AccountID("acct-507-gap")
	t1 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	if _, dup, err := l.Post(JournalEntry{ID: "lg507-g1", DebitAccount: acct, CreditAccount: "equity", AmountCents: 50000, Currency: "USD", CreatedAt: t1}); err != nil || dup {
		t.Fatalf("seed Post(lg507-g1) = dup=%v err=%v", dup, err)
	}
	txns := []CAMT053Transaction{
		{Account: acct, Currency: "USD", StmtID: "STMT-GAP-507", Seq: 1, Direction: CAMT053DirectionIn, AmountCents: 50000, PostedAt: t1, EndToEndID: "lg507-g1"},
	}
	balances := []CAMT052Balance{
		{Type: CAMT052BalancePRCD, Currency: "USD", AmountCents: 40000, At: t1.Add(time.Hour)},
	}
	doc, err := RenderCAMT053Statement(string(acct), "STMT-GAP-507", "MSG-GAP-507", balances, txns)
	if err != nil {
		t.Fatalf("RenderCAMT053Statement: %v", err)
	}
	report, err := l.ImportCAMT053(acct, doc, CAMT053ImportOptions{})
	if err != nil {
		t.Fatalf("ImportCAMT053: %v", err)
	}
	if len(report.BalanceMismatches) != 1 {
		t.Fatalf("got %d mismatches, want 1: %+v", len(report.BalanceMismatches), report.BalanceMismatches)
	}
	m := report.BalanceMismatches[0]
	if m.ReportedCents != 40000 || m.LedgerCents != 50000 {
		t.Errorf("mismatch = %+v, want reported 40000 / ledger 50000", m)
	}
	if report.Items[0].Status != CAMT053Matched {
		t.Errorf("item status = %q, want matched", report.Items[0].Status)
	}
}
