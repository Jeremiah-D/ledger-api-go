package ledger

import (
	"encoding/xml"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// CAMT.053 bank statement export (LG-158, fintech: 银行对账单导出).
//
// ExportCAMT053 is the inverse of ImportCAMT053 (see camt053.go,
// LG-103): it renders the account's effective journal rows as an ISO
// 20022 `camt.053.001.02` `BankToCustomerStatement` document — one Stmt
// block, one Ntry per entry — so the operator can hand the statement
// to the bank, the auditor, or any camt.053 reader.
//
// Round-trip: RenderCAMT053Statement emits exactly what ParseCAMT053
// reads back — Stmt/Id, Acct/Id/Othr/Id, Amt+Ccy, CdtDbtInd,
// BookgDt/DtTm (UTC, full RFC 3339 so the instant survives),
// Refs/EndToEndId, and the remittance text — so
// ParseCAMT053(ExportCAMT053(...)).Transactions returns the same
// transactions. A statement's Balances, when present, render as Bal
// blocks (LG-507, the export side of the LG-505 seven-type taxonomy:
// OPBD/CLBD/ITBD/ITAV/FWAV/CLAV/PRCD accepted, INFO/XPCD and any
// other unknown type rejected) and re-parse to the same balances. The
// export is read-only like GenerateStatement: no journal rows, no hash
// chain, no version bump.
//
// Direction is account-centric, mirroring the importer: the account
// as the debit leg reads CRDT (money in), as the credit leg DBIT
// (money out). Amounts are absolute — the sign lives in the
// indicator, exactly like the parsed CAMT053Transaction. The entry's
// idempotency key rides in Refs/EndToEndId (the entry ID when the row
// carries no key), and Refs/TxId always names the journal entry ID,
// so the bank's references trace back to ledger rows.

// ErrInvalidCAMT053Export is returned by ExportCAMT053 and
// RenderCAMT053Statement when the request cannot name a valid
// statement: empty account or statement ID, an invalid currency
// filter, an inverted time range, or a transaction missing its
// currency, direction, or booking date.
var ErrInvalidCAMT053Export = errors.New("ledger: invalid camt.053 export options")

// CAMT053ExportOptions tunes ExportCAMT053.
//
// Account and StmtID are required. MsgID defaults to StmtID.
// Since/Until bound the exported entries (half-open [Since, Until);
// zero means unbounded). Currency optionally filters to one ISO code.
// Entries are the account's effective journal rows in (CreatedAt, ID)
// order — pending-review rows never touched balances, so a bank
// statement must not show them (the OFX export's rule).
type CAMT053ExportOptions struct {
	Account  AccountID
	StmtID   string
	MsgID    string
	Since    time.Time
	Until    time.Time
	Currency string
}

// camt053FormatAmount renders integer cents as a decimal amount string
// ("150000" -> "1500.00") with no floats. The caller passes the
// absolute value; the direction indicator carries the sign.
func camt053FormatAmount(amountCents int64) string {
	if amountCents < 0 {
		amountCents = -amountCents
	}
	return fmt.Sprintf("%d.%02d", amountCents/100, amountCents%100)
}

// camt053IndicatorOf maps the account-centric direction to the
// CdtDbtInd code.
func camt053IndicatorOf(d CAMT053Direction) (string, error) {
	switch d {
	case CAMT053DirectionIn:
		return "CRDT", nil
	case CAMT053DirectionOut:
		return "DBIT", nil
	default:
		return "", fmt.Errorf("%w: bad direction %q", ErrInvalidCAMT053Export, d)
	}
}

// The camt053x* structs are the export-side XML model: a strict
// writer to the import structs' tolerant reader. They carry the
// camt.053.001.02 namespace on the root and omit every empty element,
// so the emitted document is what a bank expects to receive. The
// import path (camt053.go) is untouched.
type camt053xDocument struct {
	XMLName       xml.Name              `xml:"urn:iso:std:iso:20022:tech:xsd:camt.053.001.02 Document"`
	BkToCstmrStmt camt053xBkToCstmrStmt `xml:"BkToCstmrStmt"`
}

type camt053xBkToCstmrStmt struct {
	GrpHdr camt053xGrpHdr `xml:"GrpHdr"`
	Stmts  []camt053xStmt `xml:"Stmt"`
}

type camt053xGrpHdr struct {
	MsgID   string `xml:"MsgId"`
	CreDtTm string `xml:"CreDtTm"`
}

type camt053xStmt struct {
	ID      string         `xml:"Id"`
	Acct    camt053xAcct   `xml:"Acct"`
	Bals    []camt052xBal  `xml:"Bal"`
	Entries []camt053xNtry `xml:"Ntry"`
}

type camt053xAcct struct {
	ID camt053xAcctID `xml:"Id"`
}

type camt053xAcctID struct {
	// IBAN carries the statement account when the bank names it by
	// IBAN (LG-408: the camt.052 importer reads it); the camt.053
	// exporter never sets it, so it stays omitted from exports.
	IBAN string       `xml:"IBAN,omitempty"`
	Othr camt053xOthr `xml:"Othr"`
}

type camt053xOthr struct {
	ID string `xml:"Id"`
}

type camt053xNtry struct {
	Amt       camt053xAmt `xml:"Amt"`
	CdtDbtInd string      `xml:"CdtDbtInd"`
	BookgDt   camt053xDt  `xml:"BookgDt"`
	// ValDt is the value-date fallback the camt.052 importer reads
	// (LG-408); the exporter never sets it, so it stays omitted.
	ValDt    *camt053xDt  `xml:"ValDt,omitempty"`
	NtryDtls camt053xDtls `xml:"NtryDtls"`
}

type camt053xAmt struct {
	Ccy   string `xml:"Ccy,attr"`
	Value string `xml:",chardata"`
}

type camt053xDt struct {
	// Dt carries the date-only form (LG-408: banks report Bal and
	// Ntry dates as plain dates); the exporter only ever sets DtTm,
	// so Dt stays omitted from exports.
	Dt   string `xml:"Dt,omitempty"`
	DtTm string `xml:"DtTm"`
}

type camt053xDtls struct {
	TxDtls []camt053xTxDtls `xml:"TxDtls"`
}

type camt053xTxDtls struct {
	Refs   camt053xRefs    `xml:"Refs"`
	RmtInf *camt053xRmtInf `xml:"RmtInf,omitempty"`
}

type camt053xRefs struct {
	EndToEndID string `xml:"EndToEndId,omitempty"`
}

type camt053xRmtInf struct {
	Ustrd []string `xml:"Ustrd"`
}

// RenderCAMT053Statement renders balances and txns as a
// camt.053.001.02 BankToCustomerStatement document: GrpHdr (MsgId =
// msgID, CreDtTm = now), one Stmt (Id = stmtID, Acct/Id/Othr/Id =
// accountID), one Bal per balance in order, and one Ntry per
// transaction in order (Seq is implied by position, 1-based).
//
// Every transaction needs a currency, a direction, and a booking date;
// the amount is emitted absolute with the direction in CdtDbtInd.
// Every balance needs one of the seven LG-505 types (OPBD/CLBD/ITBD/
// ITAV/FWAV/CLAV/PRCD), a currency, and a date; the amount is emitted
// absolute with the sign in CdtDbtInd (see camt052IndicatorOf), the
// date as a full RFC 3339 instant, and the import side's duplicate
// rule — OPBD/CLBD/PRCD/CLAV one per currency, ITBD/ITAV/FWAV one per
// currency per instant — applied here too, so a document this renders
// always re-parses. The document round-trips through ParseCAMT053:
// parsing the output returns a statement whose Transactions equal the
// input (PostedAt normalized to UTC) and the same balances.
// Fail-loud on anything that would not survive the round trip.
func RenderCAMT053Statement(accountID, stmtID, msgID string, balances []CAMT052Balance, txns []CAMT053Transaction) ([]byte, error) {
	if strings.TrimSpace(stmtID) == "" {
		return nil, fmt.Errorf("%w: statement ID required", ErrInvalidCAMT053Export)
	}
	if strings.TrimSpace(accountID) == "" {
		return nil, fmt.Errorf("%w: account ID required", ErrInvalidCAMT053Export)
	}
	if strings.TrimSpace(msgID) == "" {
		msgID = stmtID
	}
	stmt := camt053xStmt{
		ID:   stmtID,
		Acct: camt053xAcct{ID: camt053xAcctID{Othr: camt053xOthr{ID: accountID}}},
	}
	// Balances (LG-507): same validation as the import side
	// (ParseCAMT053) — seven types accepted, INFO/XPCD and any
	// other unknown type rejected, duplicate rule per statement —
	// so a rendered document always re-parses. Amounts are emitted
	// absolute with the sign in CdtDbtInd (see camt052IndicatorOf),
	// the date as a full RFC 3339 instant, exactly like
	// RenderCAMT054Notification.
	seenBal := map[string]bool{}
	for i, b := range balances {
		if b.Type != CAMT052BalanceOPBD && b.Type != CAMT052BalanceCLBD &&
			b.Type != CAMT052BalanceITBD && b.Type != CAMT052BalanceITAV &&
			b.Type != CAMT052BalanceFWAV && b.Type != CAMT052BalanceCLAV &&
			b.Type != CAMT052BalancePRCD {
			return nil, fmt.Errorf("%w: Bal %d: bad type %q", ErrInvalidCAMT053Export, i+1, b.Type)
		}
		bcurrency, err := normalizeCurrency(b.Currency)
		if err != nil {
			return nil, fmt.Errorf("%w: Bal %d: bad currency %q", ErrInvalidCAMT053Export, i+1, b.Currency)
		}
		if b.At.IsZero() {
			return nil, fmt.Errorf("%w: Bal %d: missing date", ErrInvalidCAMT053Export, i+1)
		}
		key := b.Type + "\x00" + bcurrency
		if b.Type == CAMT052BalanceITBD || b.Type == CAMT052BalanceITAV ||
			b.Type == CAMT052BalanceFWAV {
			key += "\x00" + b.At.Format(time.RFC3339Nano)
		}
		if seenBal[key] {
			return nil, fmt.Errorf("%w: Bal %d: duplicate %s for %s", ErrInvalidCAMT053Export, i+1, b.Type, bcurrency)
		}
		seenBal[key] = true
		bamount := b.AmountCents
		if bamount < 0 {
			bamount = -bamount
		}
		stmt.Bals = append(stmt.Bals, camt052xBal{
			Tp:        camt052xBalTp{CdOrPrtry: camt052xCdOrPrtry{Cd: b.Type}},
			Amt:       camt053xAmt{Ccy: bcurrency, Value: camt053FormatAmount(bamount)},
			CdtDbtInd: camt052IndicatorOf(b.AmountCents),
			Dt:        camt053xDt{DtTm: b.At.UTC().Format(time.RFC3339)},
		})
	}
	for i, t := range txns {
		currency, err := normalizeCurrency(t.Currency)
		if err != nil {
			return nil, fmt.Errorf("%w: entry %d: bad currency %q", ErrInvalidCAMT053Export, i+1, t.Currency)
		}
		ind, err := camt053IndicatorOf(t.Direction)
		if err != nil {
			return nil, fmt.Errorf("%w: entry %d: %v", ErrInvalidCAMT053Export, i+1, err)
		}
		if t.PostedAt.IsZero() {
			return nil, fmt.Errorf("%w: entry %d: missing booking date", ErrInvalidCAMT053Export, i+1)
		}
		amount := t.AmountCents
		if amount < 0 {
			amount = -amount
		}
		txDtls := camt053xTxDtls{Refs: camt053xRefs{EndToEndID: t.EndToEndID}}
		if t.Memo != "" {
			txDtls.RmtInf = &camt053xRmtInf{Ustrd: []string{t.Memo}}
		}
		stmt.Entries = append(stmt.Entries, camt053xNtry{
			Amt:       camt053xAmt{Ccy: currency, Value: camt053FormatAmount(amount)},
			CdtDbtInd: ind,
			BookgDt:   camt053xDt{DtTm: t.PostedAt.UTC().Format(time.RFC3339)},
			NtryDtls:  camt053xDtls{TxDtls: []camt053xTxDtls{txDtls}},
		})
	}
	doc := camt053xDocument{
		BkToCstmrStmt: camt053xBkToCstmrStmt{
			GrpHdr: camt053xGrpHdr{MsgID: msgID, CreDtTm: time.Now().UTC().Format(time.RFC3339)},
			Stmts:  []camt053xStmt{stmt},
		},
	}
	body, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCAMT053Export, err)
	}
	out := append([]byte(xml.Header), body...)
	return out, nil
}

// ExportCAMT053 renders a camt.053 statement for one account from the
// journal. The account named in Stmt/Acct is the external identifier
// mapped under the "camt053" system when one exists (see
// ExternalSystemCAMT053 — usually the IBAN the bank expects), else the
// internal account ID.
//
// Each Stmt also carries one OPBD/CLBD balance pair per currency the
// account touched (LG-507): OPBD is the booked balance just before
// the window opens, CLBD just before it closes, folded from the
// effective journal rows under the same half-open rule ImportCAMT053
// compares against — an export re-imported reports no balance gap.
//
// Read-only: the scan holds the read lock from start to finish, so the
// statement describes one consistent point in time. It bumps no
// version, books nothing, and appends no audit-chain link — the same
// contract as GenerateStatement and ExportOFX.
//
// An account with no rows in the window exports a valid empty
// statement (banks do send those). Note the asymmetry: ParseCAMT053
// rejects documents with zero entries, so an empty export does not
// re-parse — the exporter is honest about the window, the parser is
// strict about importing only real statements.
func (l *Ledger) ExportCAMT053(opts CAMT053ExportOptions) ([]byte, error) {
	if opts.Account == "" {
		return nil, ErrEmptyAccountID
	}
	if strings.TrimSpace(opts.StmtID) == "" {
		return nil, fmt.Errorf("%w: statement ID required", ErrInvalidCAMT053Export)
	}
	currency := ""
	if opts.Currency != "" {
		var cerr error
		currency, cerr = normalizeCurrency(opts.Currency)
		if cerr != nil {
			return nil, cerr
		}
	}
	if !opts.Since.IsZero() && !opts.Until.IsZero() && opts.Since.After(opts.Until) {
		return nil, fmt.Errorf("%w: since is after until", ErrInvalidCAMT053Export)
	}

	l.mu.RLock()
	defer l.mu.RUnlock()

	var rows []JournalEntry
	// Per-currency window anchors for the OPBD/CLBD pairs (LG-507):
	// the earliest and latest effective row per currency, tracked
	// over every effective row regardless of the window — the
	// balance fold itself reads the whole journal, so the anchors
	// must too (the ExportCAMT052 rule). byAccount order is not
	// time order, so both ends are min/max comparisons.
	seenCcy := map[string]bool{}
	firstAt := map[string]time.Time{}
	lastAt := map[string]time.Time{}
	for _, id := range l.byAccount[opts.Account] {
		e := l.entries[id]
		if e.PendingReview {
			// Same rule as ExportOFX and GenerateStatement: a
			// pending-review row never touched balances, so the bank
			// statement excludes it. Re-export after approval.
			continue
		}
		if currency != "" && e.Currency != currency {
			continue
		}
		seenCcy[e.Currency] = true
		if _, ok := firstAt[e.Currency]; !ok || e.CreatedAt.Before(firstAt[e.Currency]) {
			firstAt[e.Currency] = e.CreatedAt
		}
		if _, ok := lastAt[e.Currency]; !ok || e.CreatedAt.After(lastAt[e.Currency]) {
			lastAt[e.Currency] = e.CreatedAt
		}
		if !opts.Since.IsZero() && e.CreatedAt.Before(opts.Since) {
			continue
		}
		if !opts.Until.IsZero() && !e.CreatedAt.Before(opts.Until) {
			continue
		}
		rows = append(rows, l.redactEntryMemoLocked(e))
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].ID < rows[j].ID
		}
		return rows[i].CreatedAt.Before(rows[j].CreatedAt)
	})

	acctID := string(opts.Account)
	if ext, ok := l.externalAccountIDLocked(opts.Account, ExternalSystemCAMT053); ok {
		acctID = ext
	}

	txns := make([]CAMT053Transaction, 0, len(rows))
	for _, e := range rows {
		dir := CAMT053DirectionOut
		if e.DebitAccount == opts.Account {
			// Debit leg first: a self-transfer (both legs the
			// account) reads as an inflow, the same bias Draft()
			// uses on the import side.
			dir = CAMT053DirectionIn
		}
		amount := e.AmountCents
		if amount < 0 {
			amount = -amount
		}
		e2e := e.IdempotencyKey
		if e2e == "" {
			e2e = e.ID
		}
		txns = append(txns, CAMT053Transaction{
			Account:     opts.Account,
			Currency:    e.Currency,
			StmtID:      opts.StmtID,
			Seq:         len(txns) + 1,
			Direction:   dir,
			AmountCents: amount,
			PostedAt:    e.CreatedAt.UTC(),
			Memo:        e.Memo,
			EndToEndID:  e2e,
		})
	}

	// Balances (LG-507): one OPBD/CLBD pair per currency the account
	// touched, folded from the effective journal rows under the
	// ledger's own half-open rule — the same fold ImportCAMT053
	// compares against, so an export re-imported reports no gap.
	// OPBD is the balance just before the window opens (Since, or
	// the currency's first entry when no Since is given); CLBD the
	// balance just before the window closes (Until, or one second
	// past the currency's last entry when no Until is given — the
	// fold is strictly-before and Bal instants serialize at second
	// resolution, so the closing instant must sit a whole second
	// past the last row for that entry to count on re-import). A
	// currency with no effective rows carries no pair; an account
	// with no rows at all exports no Bal blocks, like before.
	currencies := make([]string, 0, len(seenCcy))
	for c := range seenCcy {
		currencies = append(currencies, c)
	}
	sort.Strings(currencies)
	var balances []CAMT052Balance
	for _, c := range currencies {
		opbdAt := opts.Since
		if opbdAt.IsZero() {
			opbdAt = firstAt[c]
		}
		clbdAt := opts.Until
		if clbdAt.IsZero() {
			clbdAt = lastAt[c].Add(time.Second)
		}
		balances = append(balances,
			CAMT052Balance{Type: CAMT052BalanceOPBD, Currency: c, AmountCents: l.balanceAtTimeLocked(opts.Account, c, opbdAt), At: opbdAt.UTC()},
			CAMT052Balance{Type: CAMT052BalanceCLBD, Currency: c, AmountCents: l.balanceAtTimeLocked(opts.Account, c, clbdAt), At: clbdAt.UTC()},
		)
	}

	msgID := opts.MsgID
	if strings.TrimSpace(msgID) == "" {
		msgID = opts.StmtID
	}
	return RenderCAMT053Statement(acctID, opts.StmtID, msgID, balances, txns)
}
