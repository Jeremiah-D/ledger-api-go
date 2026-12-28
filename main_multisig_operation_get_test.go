package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// newMultisigOperationGetServer builds a funded ledger behind the
// router with a 2-of-3 transfer policy; submission and voting stay
// on the Go API, only the readback goes over HTTP.
func newMultisigOperationGetServer(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "ms-fund", DebitAccount: "ms-payer", CreditAccount: "operating",
		AmountCents: 100000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("fund: %v", err)
	}
	ids := make([]string, 3)
	for i := range ids {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("generate key: %v", err)
		}
		ids[i] = "approver-" + string(rune('0'+i))
		if err := l.RegisterMultisigApprover(ids[i], pub); err != nil {
			t.Fatalf("register approver: %v", err)
		}
	}
	for _, opType := range []string{ledger.MultisigOpTransfer, ledger.MultisigOpPayout, ledger.MultisigOpReversal} {
		if err := l.SetMultisigPolicy(opType, ledger.MultisigPolicy{
			ThresholdN: 2, ApproverIDs: ids, TTL: time.Hour,
		}); err != nil {
			t.Fatalf("policy %s: %v", opType, err)
		}
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv, l
}

func submitMultisigForTest(t *testing.T, l *ledger.Ledger, op ledger.MultisigOperation) {
	t.Helper()
	if _, dup, err := l.SubmitMultisigOperation(context.Background(), op); err != nil || dup {
		t.Fatalf("submit %s = dup=%v err=%v", op.ID, dup, err)
	}
}

func transferOpForTest(id string) ledger.MultisigOperation {
	return ledger.MultisigOperation{
		ID: id, Type: ledger.MultisigOpTransfer, From: "ms-payer",
		AmountCents: 60000,
		Transfer: &ledger.Transfer{
			ID: "xfer-" + id, From: "ms-payer", To: "ms-payee", AmountCents: 60000,
		},
	}
}

type multisigOperationEnvelope struct {
	Operation ledger.MultisigOperation `json:"multisig_operation"`
}

func getMultisigOperation(t *testing.T, srv *httptest.Server, id string) (int, multisigOperationEnvelope, string) {
	t.Helper()
	resp, err := http.Get(srv.URL + "/multisig-operations/" + id)
	if err != nil {
		t.Fatalf("GET multisig operation %s: %v", id, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var body multisigOperationEnvelope
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode: %v (%s)", err, raw)
		}
	}
	return resp.StatusCode, body, string(raw)
}

func TestGetMultisigOperationPendingTransfer(t *testing.T) {
	srv, l := newMultisigOperationGetServer(t)
	submitMultisigForTest(t, l, transferOpForTest("op-1"))

	code, body, raw := getMultisigOperation(t, srv, "op-1")
	if code != http.StatusOK {
		t.Fatalf("GET = %d (%s), want 200", code, raw)
	}
	op := body.Operation
	if op.ID != "op-1" || op.Type != ledger.MultisigOpTransfer ||
		op.From != "ms-payer" || op.AmountCents != 60000 ||
		op.Status != ledger.MultisigStatusPending ||
		op.ExpiresAt.IsZero() || op.CreatedAt.IsZero() {
		t.Fatalf("operation = %+v, want pending transfer op-1", op)
	}
	if op.Transfer == nil || op.Transfer.To != "ms-payee" || op.Transfer.AmountCents != 60000 {
		t.Fatalf("transfer payload = %+v", op.Transfer)
	}
	if op.Votes == nil || len(op.Votes) != 0 {
		t.Fatalf("votes = %v, want empty non-nil", op.Votes)
	}
	if !strings.Contains(raw, `"votes":[]`) {
		t.Fatalf("raw body %s lacks votes:[]", raw)
	}
}

func TestGetMultisigOperationRedactsTransferPII(t *testing.T) {
	srv, l := newMultisigOperationGetServer(t)
	op := transferOpForTest("op-pii")
	op.Transfer.TravelRuleOriginatorID = "passport-X1234567"
	op.Transfer.ExpectedPayeeName = "Jane Payee"
	submitMultisigForTest(t, l, op)

	code, body, raw := getMultisigOperation(t, srv, "op-pii")
	if code != http.StatusOK {
		t.Fatalf("GET = %d (%s), want 200", code, raw)
	}
	if strings.Contains(raw, "passport-X1234567") || strings.Contains(raw, "Jane Payee") {
		t.Fatalf("raw body leaks redacted fields: %s", raw)
	}
	if body.Operation.Transfer.TravelRuleOriginatorID != "" ||
		body.Operation.Transfer.ExpectedPayeeName != "" {
		t.Fatalf("redacted fields not cleared: %+v", body.Operation.Transfer)
	}
	// Deep-copy pin: the stored payload keeps its original values.
	stored, ok := l.GetMultisigOperation("op-pii")
	if !ok || stored.Transfer.TravelRuleOriginatorID != "passport-X1234567" ||
		stored.Transfer.ExpectedPayeeName != "Jane Payee" {
		t.Fatalf("stored payload mutated by read: %+v", stored.Transfer)
	}
}

func TestGetMultisigOperationPayoutRedactsIdempotencyKey(t *testing.T) {
	srv, l := newMultisigOperationGetServer(t)
	submitMultisigForTest(t, l, ledger.MultisigOperation{
		ID: "op-pay", Type: ledger.MultisigOpPayout, From: "ms-payer",
		AmountCents: 60000,
		Payout: &ledger.PayoutInstruction{
			ID: "payout-1", PayeeAccount: "ms-payer", AmountCents: 60000,
			Destination: "iban:DE89370400440532013000", IdempotencyKey: "idem-secret-1",
			Maker: "maker-1",
		},
	})

	code, body, raw := getMultisigOperation(t, srv, "op-pay")
	if code != http.StatusOK {
		t.Fatalf("GET = %d (%s), want 200", code, raw)
	}
	if strings.Contains(raw, "idem-secret-1") {
		t.Fatalf("raw body leaks idempotency key: %s", raw)
	}
	if body.Operation.Payout == nil ||
		body.Operation.Payout.Destination != "iban:DE89370400440532013000" ||
		body.Operation.Payout.IdempotencyKey != "" {
		t.Fatalf("payout payload = %+v", body.Operation.Payout)
	}
	stored, _ := l.GetMultisigOperation("op-pay")
	if stored.Payout.IdempotencyKey != "idem-secret-1" {
		t.Fatalf("stored payout mutated by read: %+v", stored.Payout)
	}
}

func TestGetMultisigOperationReversal(t *testing.T) {
	srv, l := newMultisigOperationGetServer(t)
	submitMultisigForTest(t, l, ledger.MultisigOperation{
		ID: "op-rev", Type: ledger.MultisigOpReversal, From: "ms-payer",
		AmountCents: 20000, ReversalEntryID: "entry-42",
	})

	code, body, raw := getMultisigOperation(t, srv, "op-rev")
	if code != http.StatusOK {
		t.Fatalf("GET = %d (%s), want 200", code, raw)
	}
	if body.Operation.ReversalEntryID != "entry-42" ||
		body.Operation.Status != ledger.MultisigStatusPending {
		t.Fatalf("operation = %+v", body.Operation)
	}
}

func TestGetMultisigOperationExpiredTerminal(t *testing.T) {
	srv, l := newMultisigOperationGetServer(t)
	submitMultisigForTest(t, l, transferOpForTest("op-exp"))
	if n := l.ExpireMultisigOperations(context.Background(), time.Now().Add(2*time.Hour)); n != 1 {
		t.Fatalf("expired = %d, want 1", n)
	}

	code, body, raw := getMultisigOperation(t, srv, "op-exp")
	if code != http.StatusOK {
		t.Fatalf("GET = %d (%s), want 200", code, raw)
	}
	if body.Operation.Status != ledger.MultisigStatusExpired {
		t.Fatalf("status = %q, want expired", body.Operation.Status)
	}
}

func TestGetMultisigOperationUnknown404(t *testing.T) {
	srv, _ := newMultisigOperationGetServer(t)
	code, _, raw := getMultisigOperation(t, srv, "nope")
	if code != http.StatusNotFound {
		t.Fatalf("GET unknown = %d (%s), want 404", code, raw)
	}
	if !strings.Contains(raw, ledger.ErrMultisigOpNotFound.Error()) {
		t.Fatalf("404 body %s lacks ErrMultisigOpNotFound wording", raw)
	}
}

func TestGetMultisigOperationMethodNotAllowed(t *testing.T) {
	srv, l := newMultisigOperationGetServer(t)
	submitMultisigForTest(t, l, transferOpForTest("op-m"))
	resp, err := http.Post(srv.URL+"/multisig-operations/op-m", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d, want 405", resp.StatusCode)
	}
}

func TestGetMultisigOperationReadOnly(t *testing.T) {
	srv, l := newMultisigOperationGetServer(t)
	submitMultisigForTest(t, l, transferOpForTest("op-ro"))
	versionBefore := l.Version()
	auditBefore, _, _ := l.AuditStats()
	availableBefore := l.Available("ms-payer")

	for i := 0; i < 2; i++ {
		code, body, raw := getMultisigOperation(t, srv, "op-ro")
		if code != http.StatusOK || body.Operation.Status != ledger.MultisigStatusPending {
			t.Fatalf("GET #%d = %d (%s)", i, code, raw)
		}
	}
	if got := l.Version(); got != versionBefore {
		t.Fatalf("version moved on read: %d -> %d", versionBefore, got)
	}
	if auditAfter, _, _ := l.AuditStats(); auditAfter != auditBefore {
		t.Fatalf("audit written on read: %d -> %d", auditBefore, auditAfter)
	}
	if got := l.Available("ms-payer"); got != availableBefore {
		t.Fatalf("available moved on read: %d -> %d", availableBefore, got)
	}
}

func TestGetMultisigOperationRepeatConsistent(t *testing.T) {
	srv, l := newMultisigOperationGetServer(t)
	op := transferOpForTest("op-twice")
	op.Transfer.TravelRuleOriginatorID = "passport-Y7654321"
	submitMultisigForTest(t, l, op)

	_, _, first := getMultisigOperation(t, srv, "op-twice")
	_, _, second := getMultisigOperation(t, srv, "op-twice")
	if first != second {
		t.Fatalf("repeat GET differs:\n%s\n%s", first, second)
	}
}
