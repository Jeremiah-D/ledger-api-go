package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// newNostroMatchServer builds an empty ledger behind the router;
// accounts, entries, and expectations are set up through the Go API
// in each test (registration and recording stay off HTTP).
func newNostroMatchServer(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv, l
}

// registerNostroForTest registers one nostro account through the Go API.
func registerNostroForTest(t *testing.T, l *ledger.Ledger, account, correspondent, kind string) {
	t.Helper()
	if _, err := l.RegisterNostroAccount(ledger.AccountID(account), correspondent, kind); err != nil {
		t.Fatalf("RegisterNostroAccount %s: %v", account, err)
	}
}

// postNostroRowForTest posts one journal row touching the nostro
// account; in=true debits it (money in), in=false credits it.
func postNostroRowForTest(t *testing.T, l *ledger.Ledger, id, account string, in bool, cents int64, ref string) {
	t.Helper()
	e := ledger.JournalEntry{ID: id, AmountCents: cents, Currency: "USD", ExternalRef: ref}
	if in {
		e.DebitAccount, e.CreditAccount = ledger.AccountID(account), "operating"
	} else {
		e.DebitAccount, e.CreditAccount = "operating", ledger.AccountID(account)
	}
	if _, _, err := l.Post(e); err != nil {
		t.Fatalf("Post %s: %v", id, err)
	}
}

// recordNostroLinesForTest records expectation lines through the Go API.
func recordNostroLinesForTest(t *testing.T, l *ledger.Ledger, account string, lines []ledger.StatementLine) {
	t.Helper()
	if _, err := l.RecordNostroExpectations(ledger.AccountID(account), lines); err != nil {
		t.Fatalf("RecordNostroExpectations %s: %v", account, err)
	}
}

// nostroLineForTest builds one expected correspondent line.
func nostroLineForTest(id, account string, dir ledger.StatementDirection, cents int64, postedAt time.Time, ref string) ledger.StatementLine {
	return ledger.StatementLine{
		ID: id, Account: ledger.AccountID(account), Currency: "USD",
		Direction: dir, AmountCents: cents, PostedAt: postedAt, ExternalRef: ref,
	}
}

// nostroMatchEnvelope is the typed GET /nostro-accounts/{account}/match body.
type nostroMatchEnvelope struct {
	NostroAccount ledger.NostroAccount     `json:"nostro_account"`
	Match         ledger.NostroMatchReport `json:"match"`
}

// getNostroMatch reads the endpoint (query may be "") and returns
// status plus the typed envelope.
func getNostroMatch(t *testing.T, srv *httptest.Server, account, query string) (int, nostroMatchEnvelope) {
	t.Helper()
	url := srv.URL + "/nostro-accounts/" + account + "/match"
	if query != "" {
		url += "?" + query
	}
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var body nostroMatchEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	return resp.StatusCode, body
}

func TestGetNostroMatchZeroReport(t *testing.T) {
	srv, l := newNostroMatchServer(t)
	registerNostroForTest(t, l, "nostro-usd", "CHASE", ledger.NostroKindNostro)

	code, body := getNostroMatch(t, srv, "nostro-usd", "")
	if code != http.StatusOK {
		t.Fatalf("GET nostro match = %d, want 200", code)
	}
	if body.NostroAccount.Account != "nostro-usd" ||
		body.NostroAccount.Correspondent != "CHASE" ||
		body.NostroAccount.Kind != ledger.NostroKindNostro ||
		body.NostroAccount.RegisteredAt.IsZero() {
		t.Fatalf("nostro_account = %+v, want the registration", body.NostroAccount)
	}
	m := body.Match
	if m.Account != "nostro-usd" || m.Correspondent != "CHASE" || m.Kind != ledger.NostroKindNostro {
		t.Fatalf("match header = %+v", m)
	}
	if m.Expected != 0 || m.Actual != 0 || m.Matched != 0 || m.Ambiguous != 0 ||
		m.ExpectedUnreached != 0 || m.ActualUnreported != 0 || m.AmountMismatches != 0 {
		t.Fatalf("match counts = %+v, want all zero", m)
	}
	if m.Breaks == nil || len(m.Breaks) != 0 {
		t.Fatalf("breaks = %v, want empty non-null", m.Breaks)
	}
	// The wire form must be [] rather than null.
	_, raw := getJSON(t, srv.URL+"/nostro-accounts/nostro-usd/match")
	match, ok := raw["match"].(map[string]any)
	if !ok {
		t.Fatalf("match = %v, want object", raw["match"])
	}
	breaks, ok := match["breaks"].([]any)
	if !ok || breaks == nil || len(breaks) != 0 {
		t.Fatalf("wire breaks = %#v, want [] non-null", match["breaks"])
	}
}

func TestGetNostroMatchAllMatched(t *testing.T) {
	srv, l := newNostroMatchServer(t)
	now := time.Now().UTC()
	registerNostroForTest(t, l, "nostro-usd", "CHASE", ledger.NostroKindNostro)
	postNostroRowForTest(t, l, "e-in-1", "nostro-usd", true, 50_000, "chase-in-1")
	postNostroRowForTest(t, l, "e-out-1", "nostro-usd", false, 12_000, "chase-out-1")
	recordNostroLinesForTest(t, l, "nostro-usd", []ledger.StatementLine{
		nostroLineForTest("ln-in-1", "nostro-usd", ledger.StatementDirectionIn, 50_000, now.Add(-time.Hour), "chase-in-1"),
		nostroLineForTest("ln-out-1", "nostro-usd", ledger.StatementDirectionOut, 12_000, now.Add(-2*time.Hour), "chase-out-1"),
	})

	code, body := getNostroMatch(t, srv, "nostro-usd", "")
	if code != http.StatusOK {
		t.Fatalf("GET nostro match = %d, want 200", code)
	}
	m := body.Match
	if m.Expected != 2 || m.Actual != 2 || m.Matched != 2 || len(m.Breaks) != 0 {
		t.Fatalf("match = %+v, want expected/actual/matched 2/2/2, no breaks", m)
	}
}

func TestGetNostroMatchThreeBreakKinds(t *testing.T) {
	srv, l := newNostroMatchServer(t)
	now := time.Now().UTC()
	registerNostroForTest(t, l, "nostro-usd", "CHASE", ledger.NostroKindNostro)
	// amount_mismatch: same identity, amounts 1000 apart.
	postNostroRowForTest(t, l, "e-fx", "nostro-usd", true, 100_000, "chase-fx-1")
	// actual_unreported: booked, correspondent never shows it.
	postNostroRowForTest(t, l, "e-late", "nostro-usd", false, 9_500, "chase-late")
	recordNostroLinesForTest(t, l, "nostro-usd", []ledger.StatementLine{
		nostroLineForTest("ln-fx", "nostro-usd", ledger.StatementDirectionIn, 99_000, now.Add(-time.Hour), "chase-fx-1"),
		// expected_unreached: correspondent shows it, books never did.
		nostroLineForTest("ln-missing", "nostro-usd", ledger.StatementDirectionIn, 77_000, now.Add(-72*time.Hour), "chase-ghost"),
	})

	code, body := getNostroMatch(t, srv, "nostro-usd", "")
	if code != http.StatusOK {
		t.Fatalf("GET nostro match = %d, want 200", code)
	}
	m := body.Match
	if m.Expected != 2 || m.Actual != 2 || m.Matched != 0 ||
		m.ExpectedUnreached != 1 || m.ActualUnreported != 1 || m.AmountMismatches != 1 ||
		len(m.Breaks) != 3 {
		t.Fatalf("match = %+v, want one break of each kind", m)
	}
	byKind := map[ledger.NostroBreakKind]ledger.NostroBreak{}
	for _, b := range m.Breaks {
		byKind[b.Kind] = b
	}
	unreached := byKind[ledger.NostroExpectedUnreached]
	if unreached.ExpectedLineID != "ln-missing" || unreached.ExpectedCents != 77_000 {
		t.Fatalf("expected_unreached break = %+v", unreached)
	}
	unreported := byKind[ledger.NostroActualUnreported]
	if unreported.ActualEntryID != "e-late" || unreported.ActualCents != 9_500 {
		t.Fatalf("actual_unreported break = %+v", unreported)
	}
	mismatch := byKind[ledger.NostroAmountMismatch]
	if mismatch.ExpectedLineID != "ln-fx" || mismatch.ActualEntryID != "e-fx" ||
		mismatch.ExpectedCents != 99_000 || mismatch.ActualCents != 100_000 ||
		mismatch.DifferenceCents != 1_000 {
		t.Fatalf("amount_mismatch break = %+v, want difference_cents 1000", mismatch)
	}
}

func TestGetNostroMatchToleranceConvertsMismatch(t *testing.T) {
	srv, l := newNostroMatchServer(t)
	now := time.Now().UTC()
	registerNostroForTest(t, l, "nostro-usd", "CHASE", ledger.NostroKindNostro)
	postNostroRowForTest(t, l, "e-fx", "nostro-usd", true, 100_000, "chase-fx-1")
	recordNostroLinesForTest(t, l, "nostro-usd", []ledger.StatementLine{
		nostroLineForTest("ln-fx", "nostro-usd", ledger.StatementDirectionIn, 99_000, now.Add(-time.Hour), "chase-fx-1"),
	})

	// Default zero tolerance: the 1000-cent gap is a mismatch.
	_, body := getNostroMatch(t, srv, "nostro-usd", "")
	if body.Match.Matched != 0 || body.Match.AmountMismatches != 1 {
		t.Fatalf("default match = %+v, want one amount_mismatch", body.Match)
	}
	// Tolerance covering the gap converts it to matched.
	code, body := getNostroMatch(t, srv, "nostro-usd", "tolerance_cents=1000")
	if code != http.StatusOK {
		t.Fatalf("GET with tolerance = %d, want 200", code)
	}
	if body.Match.Matched != 1 || body.Match.AmountMismatches != 0 || len(body.Match.Breaks) != 0 {
		t.Fatalf("tolerated match = %+v, want matched 1, no breaks", body.Match)
	}
}

func TestGetNostroMatchWindowConvertsOutOfWindow(t *testing.T) {
	srv, l := newNostroMatchServer(t)
	now := time.Now().UTC()
	registerNostroForTest(t, l, "nostro-usd", "CHASE", ledger.NostroKindNostro)
	// No external references: the fuzzy path is gated by the window.
	postNostroRowForTest(t, l, "e-slow", "nostro-usd", true, 40_000, "")
	recordNostroLinesForTest(t, l, "nostro-usd", []ledger.StatementLine{
		nostroLineForTest("ln-slow", "nostro-usd", ledger.StatementDirectionIn, 40_000, now.Add(-72*time.Hour), ""),
	})

	// Default 24h window: the 72h-old line cannot claim today's row.
	_, body := getNostroMatch(t, srv, "nostro-usd", "")
	if body.Match.Matched != 0 || body.Match.ExpectedUnreached != 1 || body.Match.ActualUnreported != 1 {
		t.Fatalf("default match = %+v, want unreached+unreported", body.Match)
	}
	// A 96h window reaches it.
	code, body := getNostroMatch(t, srv, "nostro-usd", "window=96h")
	if code != http.StatusOK {
		t.Fatalf("GET with window = %d, want 200", code)
	}
	if body.Match.Matched != 1 || len(body.Match.Breaks) != 0 {
		t.Fatalf("windowed match = %+v, want matched 1, no breaks", body.Match)
	}
}

func TestGetNostroMatchInvalidTolerance400(t *testing.T) {
	srv, l := newNostroMatchServer(t)
	registerNostroForTest(t, l, "nostro-usd", "CHASE", ledger.NostroKindNostro)
	for _, query := range []string{"tolerance_cents=abc", "tolerance_cents=-1", "tolerance_cents=1.5", "tolerance_cents="} {
		code, body := getJSON(t, srv.URL+"/nostro-accounts/nostro-usd/match?"+query)
		if code != http.StatusBadRequest {
			t.Fatalf("GET ?%s = %d: %v, want 400", query, code, body)
		}
	}
}

func TestGetNostroMatchInvalidWindow400(t *testing.T) {
	srv, l := newNostroMatchServer(t)
	registerNostroForTest(t, l, "nostro-usd", "CHASE", ledger.NostroKindNostro)
	for _, query := range []string{"window=xyz", "window=0s", "window=0", "window=-1h", "window="} {
		code, body := getJSON(t, srv.URL+"/nostro-accounts/nostro-usd/match?"+query)
		if code != http.StatusBadRequest {
			t.Fatalf("GET ?%s = %d: %v, want 400", query, code, body)
		}
	}
}

func TestGetNostroMatchUnregistered404(t *testing.T) {
	srv, _ := newNostroMatchServer(t)
	code, body := getJSON(t, srv.URL+"/nostro-accounts/ghost-usd/match")
	if code != http.StatusNotFound {
		t.Fatalf("GET unregistered = %d: %v, want 404", code, body)
	}
	want := fmt.Sprintf("%s: %q", ledger.ErrNostroNotRegistered, "ghost-usd")
	if body["error"] != want {
		t.Fatalf("error = %v, want %q", body["error"], want)
	}
	if !strings.Contains(fmt.Sprint(body["error"]), ledger.ErrNostroNotRegistered.Error()) {
		t.Fatalf("error = %v, want ErrNostroNotRegistered wording", body["error"])
	}
}

func TestGetNostroMatchNonGET405(t *testing.T) {
	srv, l := newNostroMatchServer(t)
	registerNostroForTest(t, l, "nostro-usd", "CHASE", ledger.NostroKindNostro)
	resp, err := http.Post(srv.URL+"/nostro-accounts/nostro-usd/match", "application/json", nil)
	if err != nil {
		t.Fatalf("POST nostro match: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST nostro match = %d, want 405", resp.StatusCode)
	}
}

func TestGetNostroMatchReadOnly(t *testing.T) {
	srv, l := newNostroMatchServer(t)
	now := time.Now().UTC()
	registerNostroForTest(t, l, "nostro-usd", "CHASE", ledger.NostroKindNostro)
	postNostroRowForTest(t, l, "e-in-1", "nostro-usd", true, 50_000, "chase-in-1")
	recordNostroLinesForTest(t, l, "nostro-usd", []ledger.StatementLine{
		nostroLineForTest("ln-in-1", "nostro-usd", ledger.StatementDirectionIn, 50_000, now.Add(-time.Hour), "chase-in-1"),
	})

	versionBefore := l.Version()
	auditBefore, _, _ := l.AuditStats()
	for i := 0; i < 2; i++ {
		code, body := getNostroMatch(t, srv, "nostro-usd", "tolerance_cents=10&window=72h")
		if code != http.StatusOK || body.Match.Matched != 1 {
			t.Fatalf("GET nostro match #%d = %d %+v, want 200 matched 1", i, code, body.Match)
		}
	}
	if got := l.Version(); got != versionBefore {
		t.Fatalf("version moved on read: %d -> %d", versionBefore, got)
	}
	if auditAfter, _, _ := l.AuditStats(); auditAfter != auditBefore {
		t.Fatalf("audit written on read: %d -> %d", auditBefore, auditAfter)
	}
}

func TestGetNostroMatchAgreesWithReconcile(t *testing.T) {
	srv, l := newNostroMatchServer(t)
	now := time.Now().UTC()
	registerNostroForTest(t, l, "nostro-usd", "CHASE", ledger.NostroKindNostro)
	registerNostroForTest(t, l, "nostro-eur", "DEUTSCHE", ledger.NostroKindNostro)
	// nostro-usd: one unreached line and one unreported row.
	postNostroRowForTest(t, l, "e-late", "nostro-usd", false, 9_500, "chase-late")
	recordNostroLinesForTest(t, l, "nostro-usd", []ledger.StatementLine{
		nostroLineForTest("ln-missing", "nostro-usd", ledger.StatementDirectionIn, 77_000, now.Add(-72*time.Hour), "chase-ghost"),
	})
	// nostro-eur: its own break, which must not leak into the subset.
	recordNostroLinesForTest(t, l, "nostro-eur", []ledger.StatementLine{
		nostroLineForTest("ln-eur", "nostro-eur", ledger.StatementDirectionIn, 11_000, now.Add(-time.Hour), "db-ghost"),
	})

	code, body := getNostroMatch(t, srv, "nostro-usd", "")
	if code != http.StatusOK || len(body.Match.Breaks) != 2 {
		t.Fatalf("GET nostro match = %d breaks %+v, want 200 with 2 breaks", code, body.Match.Breaks)
	}

	resp, err := http.Post(srv.URL+"/reconcile", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /reconcile: %v", err)
	}
	defer resp.Body.Close()
	var report struct {
		NostroBreaks []ledger.NostroBreak `json:"nostro_breaks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&report); err != nil {
		t.Fatalf("decode reconcile: %v", err)
	}
	if len(report.NostroBreaks) != 3 {
		t.Fatalf("reconcile nostro_breaks = %+v, want 3 across both accounts", report.NostroBreaks)
	}
	key := func(b ledger.NostroBreak) string {
		return string(b.Kind) + "|" + b.ExpectedLineID + "|" + b.ActualEntryID
	}
	subset := map[string]bool{}
	for _, b := range report.NostroBreaks {
		if b.Account == "nostro-usd" {
			subset[key(b)] = true
		}
	}
	if len(subset) != len(body.Match.Breaks) {
		t.Fatalf("reconcile subset = %v, match breaks = %+v", subset, body.Match.Breaks)
	}
	for _, b := range body.Match.Breaks {
		if !subset[key(b)] {
			t.Fatalf("break %+v missing from reconcile nostro_breaks subset %v", b, subset)
		}
	}
}
