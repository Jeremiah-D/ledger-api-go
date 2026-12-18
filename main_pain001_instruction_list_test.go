package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedPain001InstructionListServer builds four pain.001 instructions,
// one per reachable lifecycle state, through the ledger API: alice's
// USD instruction stays exported, carol's EUR one is accepted, dave's
// USD one is rejected, and erin's EUR one is accepted then settled.
// Each export is isolated by its debtor filter, so every instruction
// holds exactly one transfer. It returns the server URL, the ledger
// (for follow-up advances), and each label's MsgID.
func seedPain001InstructionListServer(t *testing.T) (string, *ledger.Ledger, map[string]string) {
	t.Helper()
	l := ledger.New()
	for account, iban := range map[string]string{
		"alice": "DE89370400440532013000",
		"bob":   "GB29NWBK60161331926819",
		"carol": "FR1420041010050500013M02606",
		"dave":  "NL91ABNA0417164300",
		"erin":  "CH9300762011623852957",
	} {
		if err := l.SetAccountIBAN(ledger.AccountID(account), iban, ""); err != nil {
			t.Fatalf("SetAccountIBAN %s: %v", account, err)
		}
	}
	msgIDs := map[string]string{}
	export := func(label, txID, debtor, currency string, cents int64) {
		t.Helper()
		if _, err := l.PostTransfer(ledger.Transfer{
			ID: txID, From: ledger.AccountID(debtor), To: "bob",
			AmountCents: cents, Currency: currency,
		}); err != nil {
			t.Fatalf("PostTransfer %s: %v", txID, err)
		}
		doc, err := l.ExportPain001(ledger.Pain001ExportOptions{
			Debtor: ledger.AccountID(debtor),
		})
		if err != nil {
			t.Fatalf("ExportPain001 %s: %v", label, err)
		}
		s := string(doc)
		i, j := strings.Index(s, "<MsgId>"), strings.Index(s, "</MsgId>")
		if i < 0 || j <= i {
			t.Fatalf("export %s has no MsgId:\n%s", label, s)
		}
		msgIDs[label] = s[i+len("<MsgId>") : j]
	}
	export("exported", "pi-exp", "alice", "USD", 9000)
	export("accepted", "pi-acc", "carol", "EUR", 8000)
	export("rejected", "pi-rej", "dave", "USD", 7000)
	export("settled", "pi-set", "erin", "EUR", 6000)
	receipt := func(label, txID, status, reason string) {
		t.Helper()
		if _, err := l.RecordPain001Receipts(msgIDs[label],
			[]ledger.Pain001Receipt{{TxID: txID, Status: status, Reason: reason}},
			"night-ops"); err != nil {
			t.Fatalf("RecordPain001Receipts %s: %v", label, err)
		}
	}
	receipt("accepted", "pi-acc", "accepted", "")
	receipt("rejected", "pi-rej", "rejected", "AC03")
	receipt("settled", "pi-set", "accepted", "")
	if _, err := l.SettlePain001Instruction(msgIDs["settled"], "night-ops"); err != nil {
		t.Fatalf("SettlePain001Instruction: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv.URL, l, msgIDs
}

func pain001InstructionListMsgIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["pain_instructions"].([]any)
	if !ok {
		t.Fatalf("pain_instructions = %v, want a JSON array", body["pain_instructions"])
	}
	msgIDs := make([]string, 0, len(raw))
	for _, item := range raw {
		msgIDs = append(msgIDs, item.(map[string]any)["msg_id"].(string))
	}
	return msgIDs
}

func requirePain001InstructionMsgIDs(t *testing.T, url string, want ...string) {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %v)", url, code, body)
	}
	got := pain001InstructionListMsgIDs(t, body)
	if len(got) != len(want) {
		t.Fatalf("GET %s MsgIDs = %v, want %v", url, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("GET %s MsgIDs = %v, want %v", url, got, want)
		}
	}
}

func sortedPain001MsgIDs(msgIDs map[string]string, labels ...string) []string {
	out := make([]string, 0, len(labels))
	for _, label := range labels {
		out = append(out, msgIDs[label])
	}
	sort.Strings(out)
	return out
}

func TestHTTPListPain001InstructionsEmpty(t *testing.T) {
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/exports/pain001/instructions")
	if err != nil {
		t.Fatalf("GET /exports/pain001/instructions: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"pain_instructions":[]`) {
		t.Errorf("body = %s, want empty pain_instructions array, never null", raw)
	}
}

func TestHTTPListPain001InstructionsMsgIDOrder(t *testing.T) {
	url, _, msgIDs := seedPain001InstructionListServer(t)
	want := sortedPain001MsgIDs(msgIDs, "exported", "accepted", "rejected", "settled")
	requirePain001InstructionMsgIDs(t, url+"/exports/pain001/instructions", want...)
}

func TestHTTPListPain001InstructionsStateFilters(t *testing.T) {
	url, _, msgIDs := seedPain001InstructionListServer(t)
	for _, state := range []string{"exported", "accepted", "rejected", "settled"} {
		requirePain001InstructionMsgIDs(t,
			url+"/exports/pain001/instructions?state="+state, msgIDs[state])
	}
	// registered is a valid filter value but transient: exports move
	// straight to exported, so it matches nothing.
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?state=registered")
}

func TestHTTPListPain001InstructionsInvalidState(t *testing.T) {
	url, _, _ := seedPain001InstructionListServer(t)
	// Exact match only: the lifecycle states are lowercase, with no
	// case normalization.
	for _, state := range []string{"BOGUS", "EXPORTED", "pending"} {
		code, body := getJSON(t, url+"/exports/pain001/instructions?state="+state)
		if code != http.StatusBadRequest {
			t.Errorf("state=%s: code = %d, want 400 (body %v)", state, code, body)
		}
		msg, _ := body["error"].(string)
		for _, name := range []string{"registered", "exported", "accepted", "rejected", "settled"} {
			if !strings.Contains(msg, name) {
				t.Errorf("state=%s: error = %q, want it to name the five states", state, msg)
			}
		}
	}
}

func TestHTTPListPain001InstructionsCurrencyFilter(t *testing.T) {
	url, _, msgIDs := seedPain001InstructionListServer(t)
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?currency=USD",
		sortedPain001MsgIDs(msgIDs, "exported", "rejected")...)
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?currency=EUR",
		sortedPain001MsgIDs(msgIDs, "accepted", "settled")...)
	// An unknown currency is an empty list, never a 404; the match is
	// exact, so lowercase matches nothing either.
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?currency=GBP")
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?currency=usd")
}

func TestHTTPListPain001InstructionsDualFilterIntersection(t *testing.T) {
	url, _, msgIDs := seedPain001InstructionListServer(t)
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?state=exported&currency=USD",
		msgIDs["exported"])
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?state=settled&currency=EUR",
		msgIDs["settled"])
	// Right currency family, wrong state: the intersection is empty.
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?state=accepted&currency=USD")
}

func TestHTTPListPain001InstructionsWhitespaceParams(t *testing.T) {
	url, _, msgIDs := seedPain001InstructionListServer(t)
	want := sortedPain001MsgIDs(msgIDs, "exported", "accepted", "rejected", "settled")
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?state=%20%20&currency=%20", want...)
}

func TestHTTPListPain001InstructionsAdvanceFollowed(t *testing.T) {
	url, l, msgIDs := seedPain001InstructionListServer(t)
	if _, err := l.RecordPain001Receipts(msgIDs["exported"],
		[]ledger.Pain001Receipt{{TxID: "pi-exp", Status: "accepted"}},
		"night-ops"); err != nil {
		t.Fatalf("RecordPain001Receipts: %v", err)
	}
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?state=exported")
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?state=accepted",
		sortedPain001MsgIDs(msgIDs, "exported", "accepted")...)
	if _, err := l.SettlePain001Instruction(msgIDs["exported"], "night-ops"); err != nil {
		t.Fatalf("SettlePain001Instruction: %v", err)
	}
	requirePain001InstructionMsgIDs(t,
		url+"/exports/pain001/instructions?state=settled",
		sortedPain001MsgIDs(msgIDs, "exported", "settled")...)
}

func TestListPain001InstructionsTxsCopyIsolation(t *testing.T) {
	_, l, msgIDs := seedPain001InstructionListServer(t)
	rows, err := l.ListPainInstructionsByState(ledger.Pain001StateRejected)
	if err != nil {
		t.Fatalf("ListPainInstructionsByState: %v", err)
	}
	if len(rows) != 1 || len(rows[0].Txs) != 1 {
		t.Fatalf("rejected rows = %+v, want one row with one tx", rows)
	}
	rows[0].State = "MUTATED"
	rows[0].Txs[0].State = "MUTATED"
	rows[0].Txs[0].Reason = "MUTATED"
	again, ok := l.PainInstruction(msgIDs["rejected"])
	if !ok {
		t.Fatal("instruction vanished after mutating the listed copy")
	}
	if again.State != ledger.Pain001StateRejected ||
		again.Txs[0].State != ledger.Pain001StateRejected ||
		again.Txs[0].Reason != "AC03" {
		t.Errorf("stored instruction = %+v, want rejected/AC03 untouched by copy mutation", again)
	}
}

func TestHTTPListPain001InstructionsRowMatchesSingleLookup(t *testing.T) {
	url, _, msgIDs := seedPain001InstructionListServer(t)
	code, body := getJSON(t, url+"/exports/pain001/instructions?state=accepted")
	if code != http.StatusOK {
		t.Fatalf("GET list status = %d, want 200 (body %v)", code, body)
	}
	raw, ok := body["pain_instructions"].([]any)
	if !ok || len(raw) != 1 {
		t.Fatalf("pain_instructions = %v, want one row", body["pain_instructions"])
	}
	row := raw[0].(map[string]any)
	code, single := pain001StatusOf(t, url, msgIDs["accepted"])
	if code != http.StatusOK {
		t.Fatalf("GET status status = %d, want 200 (body %v)", code, single)
	}
	for _, field := range []string{"msg_id", "state", "currency", "tx_count", "ctrl_sum_cents", "exported_at"} {
		if row[field] != single[field] {
			t.Errorf("row %s = %v, want single-lookup %v", field, row[field], single[field])
		}
	}
	rowTxs, _ := row["txs"].([]any)
	singleTxs, _ := single["txs"].([]any)
	if len(rowTxs) != 1 || len(singleTxs) != 1 {
		t.Fatalf("row txs = %v, single txs = %v, want one each", row["txs"], single["txs"])
	}
	if got, want := rowTxs[0].(map[string]any), singleTxs[0].(map[string]any); got["tx_id"] != want["tx_id"] ||
		got["state"] != want["state"] || got["amount_cents"] != want["amount_cents"] {
		t.Errorf("row tx = %v, want single-lookup tx %v", got, want)
	}
}

func TestHTTPListPain001InstructionsMethodNotAllowed(t *testing.T) {
	url, _, _ := seedPain001InstructionListServer(t)
	resp, err := http.Post(url+"/exports/pain001/instructions", "application/json",
		strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /exports/pain001/instructions: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /exports/pain001/instructions status = %d, want 405", resp.StatusCode)
	}
}
