package main

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedAutoSweepRulesServer builds a ledger with an audit log and no
// auto-sweep rules; each test registers its own.
func seedAutoSweepRulesServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	al, err := ledger.NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(ledger.WithAuditLog(al))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func registerAutoSweepRuleForList(t *testing.T, l *ledger.Ledger, rule ledger.AutoSweepRule) {
	t.Helper()
	if err := l.RegisterAutoSweepRule(rule); err != nil {
		t.Fatalf("RegisterAutoSweepRule %s: %v", rule.ID, err)
	}
}

func autoSweepRuleRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["rules"].([]any)
	if !ok {
		t.Fatalf("rules = %v, want a JSON array", body["rules"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func autoSweepRowRule(t *testing.T, row map[string]any) map[string]any {
	t.Helper()
	rule, ok := row["rule"].(map[string]any)
	if !ok {
		t.Fatalf("row rule = %v, want a JSON object", row["rule"])
	}
	return rule
}

func autoSweepRowIDs(t *testing.T, rows []map[string]any) []string {
	t.Helper()
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, autoSweepRowRule(t, row)["id"].(string))
	}
	return ids
}

// seedThreeAutoSweepKinds registers one rule of each kind out of ID
// order; the periodic one is disabled.
func seedThreeAutoSweepKinds(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	registerAutoSweepRuleForList(t, l, ledger.AutoSweepRule{
		ID: "zeta-float", Kind: ledger.AutoSweepTargetBalance,
		From: []ledger.AccountID{"sub-b"}, To: "treasury",
		TargetCents: 20000, Enabled: true,
	})
	registerAutoSweepRuleForList(t, l, ledger.AutoSweepRule{
		ID: "alpha-nightly", Kind: ledger.AutoSweepThreshold,
		From: []ledger.AccountID{"sub-a", "sub-c"}, To: "treasury",
		ThresholdCents: 80000, TargetCents: 50000, Enabled: true,
	})
	registerAutoSweepRuleForList(t, l, ledger.AutoSweepRule{
		ID: "mid-eod", Kind: ledger.AutoSweepPeriodic,
		From: []ledger.AccountID{"sub-a"}, To: "treasury",
		Cutoff: "23:55", Enabled: false,
	})
}

// An empty registry is an empty list, never null.
func TestHTTPListAutoSweepRulesEmpty(t *testing.T) {
	_, url := seedAutoSweepRulesServer(t)
	code, body := getJSON(t, url+"/autosweep/rules")
	if code != http.StatusOK {
		t.Fatalf("GET /autosweep/rules status = %d, want 200 (body=%v)", code, body)
	}
	if rows := autoSweepRuleRows(t, body); len(rows) != 0 {
		t.Errorf("rules = %v, want []", rows)
	}
}

// All three kinds come back sorted by ID regardless of registration
// order, with the full rule shape and a zero last_run_at for rules
// that never fired; the disabled rule is listed too.
func TestHTTPListAutoSweepRulesThreeKindsSorted(t *testing.T) {
	l, url := seedAutoSweepRulesServer(t)
	seedThreeAutoSweepKinds(t, l)

	code, body := getJSON(t, url+"/autosweep/rules")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := autoSweepRuleRows(t, body)
	ids := autoSweepRowIDs(t, rows)
	want := []string{"alpha-nightly", "mid-eod", "zeta-float"}
	if len(ids) != len(want) {
		t.Fatalf("rule ids = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("rule ids = %v, want %v", ids, want)
		}
	}
	threshold := autoSweepRowRule(t, rows[0])
	if threshold["kind"] != "threshold" || threshold["to_account"] != "treasury" ||
		threshold["threshold_cents"] != float64(80000) || threshold["target_cents"] != float64(50000) ||
		threshold["enabled"] != true {
		t.Errorf("threshold rule = %v, want kind/to/threshold/target/enabled intact", threshold)
	}
	from, ok := threshold["from_accounts"].([]any)
	if !ok || len(from) != 2 || from[0] != "sub-a" || from[1] != "sub-c" {
		t.Errorf("from_accounts = %v, want [sub-a sub-c] in sweep order", threshold["from_accounts"])
	}
	periodic := autoSweepRowRule(t, rows[1])
	if periodic["kind"] != "periodic" || periodic["cutoff"] != "23:55" || periodic["enabled"] != false {
		t.Errorf("periodic rule = %v, want kind/cutoff/disabled intact", periodic)
	}
	target := autoSweepRowRule(t, rows[2])
	if target["kind"] != "target-balance" || target["target_cents"] != float64(20000) {
		t.Errorf("target-balance rule = %v, want kind/target intact", target)
	}
	for _, row := range rows {
		if row["last_run_at"] != "0001-01-01T00:00:00Z" {
			t.Errorf("last_run_at = %v, want zero time for a rule that never fired", row["last_run_at"])
		}
	}
}

// ?kind= narrows to one trigger kind; a valid kind with no rules
// registered is an empty list, not a 404.
func TestHTTPListAutoSweepRulesKindFilter(t *testing.T) {
	l, url := seedAutoSweepRulesServer(t)
	seedThreeAutoSweepKinds(t, l)

	code, body := getJSON(t, url+"/autosweep/rules?kind=periodic")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if ids := autoSweepRowIDs(t, autoSweepRuleRows(t, body)); len(ids) != 1 || ids[0] != "mid-eod" {
		t.Errorf("kind=periodic ids = %v, want [mid-eod]", ids)
	}

	_, emptyURL := seedAutoSweepRulesServer(t)
	code, body = getJSON(t, emptyURL+"/autosweep/rules?kind=threshold")
	if code != http.StatusOK {
		t.Fatalf("empty-registry kind filter status = %d, want 200 (body=%v)", code, body)
	}
	if rows := autoSweepRuleRows(t, body); len(rows) != 0 {
		t.Errorf("rules = %v, want []", rows)
	}
}

// ?enabled= narrows by enabled state both ways.
func TestHTTPListAutoSweepRulesEnabledFilter(t *testing.T) {
	l, url := seedAutoSweepRulesServer(t)
	seedThreeAutoSweepKinds(t, l)

	code, body := getJSON(t, url+"/autosweep/rules?enabled=true")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if ids := autoSweepRowIDs(t, autoSweepRuleRows(t, body)); len(ids) != 2 || ids[0] != "alpha-nightly" || ids[1] != "zeta-float" {
		t.Errorf("enabled=true ids = %v, want [alpha-nightly zeta-float]", ids)
	}

	code, body = getJSON(t, url+"/autosweep/rules?enabled=false")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if ids := autoSweepRowIDs(t, autoSweepRuleRows(t, body)); len(ids) != 1 || ids[0] != "mid-eod" {
		t.Errorf("enabled=false ids = %v, want [mid-eod]", ids)
	}
}

// kind and enabled intersect: a rule matching only one filter is
// excluded.
func TestHTTPListAutoSweepRulesKindEnabledIntersection(t *testing.T) {
	l, url := seedAutoSweepRulesServer(t)
	seedThreeAutoSweepKinds(t, l)

	code, body := getJSON(t, url+"/autosweep/rules?kind=periodic&enabled=true")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := autoSweepRuleRows(t, body); len(rows) != 0 {
		t.Errorf("kind=periodic&enabled=true rows = %v, want [] (the periodic rule is disabled)", rows)
	}

	code, body = getJSON(t, url+"/autosweep/rules?kind=threshold&enabled=true")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if ids := autoSweepRowIDs(t, autoSweepRuleRows(t, body)); len(ids) != 1 || ids[0] != "alpha-nightly" {
		t.Errorf("kind=threshold&enabled=true ids = %v, want [alpha-nightly]", ids)
	}
}

// An unknown kind is 400 listing the valid values, never a silent
// empty or full list.
func TestHTTPListAutoSweepRulesInvalidKind(t *testing.T) {
	l, url := seedAutoSweepRulesServer(t)
	seedThreeAutoSweepKinds(t, l)

	code, body := getJSON(t, url+"/autosweep/rules?kind=hourly")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "invalid kind: want threshold, periodic, or target-balance" {
		t.Errorf("error = %v, want the valid kinds listed", body["error"])
	}
}

// A non-boolean enabled is 400, never silently the full set.
func TestHTTPListAutoSweepRulesInvalidEnabled(t *testing.T) {
	l, url := seedAutoSweepRulesServer(t)
	seedThreeAutoSweepKinds(t, l)

	for _, raw := range []string{"yes", "1", "TRUE"} {
		code, body := getJSON(t, url+"/autosweep/rules?enabled="+raw)
		if code != http.StatusBadRequest {
			t.Fatalf("enabled=%s status = %d, want 400 (body=%v)", raw, code, body)
		}
		if body["error"] != "invalid enabled: want true or false" {
			t.Errorf("enabled=%s error = %v, want true/false guidance", raw, body["error"])
		}
	}
}

// A fired rule reports its firing time as last_run_at.
func TestHTTPListAutoSweepRulesLastRunAtAfterFiring(t *testing.T) {
	l, url := seedAutoSweepRulesServer(t)
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-sub-a", DebitAccount: "sub-a", CreditAccount: "equity",
		AmountCents: 60000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	registerAutoSweepRuleForList(t, l, ledger.AutoSweepRule{
		ID: "nightly", Kind: ledger.AutoSweepThreshold,
		From: []ledger.AccountID{"sub-a"}, To: "treasury",
		ThresholdCents: 50000, TargetCents: 40000, Enabled: true,
	})
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	results := l.RunAutoSweepRules(now)
	if len(results) != 1 || !results[0].Fired || results[0].Error != nil {
		t.Fatalf("run = %+v, want one clean firing", results)
	}

	code, body := getJSON(t, url+"/autosweep/rules")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := autoSweepRuleRows(t, body)
	if len(rows) != 1 {
		t.Fatalf("rules = %d rows, want 1 (%v)", len(rows), rows)
	}
	if rows[0]["last_run_at"] != "2026-10-09T12:00:00Z" {
		t.Errorf("last_run_at = %v, want the firing time 2026-10-09T12:00:00Z", rows[0]["last_run_at"])
	}
}

// The read is pure: it never fires an eligible rule, moves no
// balance, bumps no version, and writes no audit event. The audit
// writer is async, so the trail is read back after closing the log
// rather than compared through live counters.
func TestHTTPListAutoSweepRulesReadOnly(t *testing.T) {
	dir := t.TempDir()
	al, err := ledger.NewAuditLog(dir)
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	l := ledger.New(ledger.WithAuditLog(al))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-sub-a", DebitAccount: "sub-a", CreditAccount: "equity",
		AmountCents: 60000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	registerAutoSweepRuleForList(t, l, ledger.AutoSweepRule{
		ID: "nightly", Kind: ledger.AutoSweepThreshold,
		From: []ledger.AccountID{"sub-a"}, To: "treasury",
		ThresholdCents: 50000, TargetCents: 40000, Enabled: true,
	})
	versionBefore := l.Version()

	code, body := getJSON(t, srv.URL+"/autosweep/rules")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := autoSweepRuleRows(t, body)
	if len(rows) != 1 || rows[0]["last_run_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("rows = %v, want the eligible rule still unfired after the read", rows)
	}
	if got := l.Balance("sub-a"); got != 60000 {
		t.Errorf("sub-a balance = %d, want 60000 (the read must not sweep)", got)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("version = %d, want %d (no version bump)", got, versionBefore)
	}
	if err := al.Close(); err != nil {
		t.Fatalf("Close audit log: %v", err)
	}
	events, corrupt, err := ledger.ReadAuditLog(dir, time.Now().UTC().Format("2006-01-02"))
	if err != nil {
		t.Fatalf("ReadAuditLog: %v", err)
	}
	if corrupt != 0 {
		t.Fatalf("corrupt events = %d, want 0", corrupt)
	}
	ops := make([]string, 0, len(events))
	for _, ev := range events {
		ops = append(ops, ev.Op)
	}
	wantOps := []string{"audit_signing_disabled", "post", "autosweep_rule_registered"}
	if len(ops) != len(wantOps) {
		t.Fatalf("audit ops = %v, want %v (the read adds nothing)", ops, wantOps)
	}
	for i := range wantOps {
		if ops[i] != wantOps[i] {
			t.Fatalf("audit ops = %v, want %v (the read adds nothing)", ops, wantOps)
		}
	}
}

func TestHTTPListAutoSweepRulesMethodNotAllowed(t *testing.T) {
	_, url := seedAutoSweepRulesServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/autosweep/rules", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /autosweep/rules: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s /autosweep/rules status = %d, want 405", method, resp.StatusCode)
		}
	}
}

// The envelope, each row, and each rule carry exactly the
// documented keys — no registry internals.
func TestHTTPListAutoSweepRulesExactKeys(t *testing.T) {
	l, url := seedAutoSweepRulesServer(t)
	registerAutoSweepRuleForList(t, l, ledger.AutoSweepRule{
		ID: "nightly", Kind: ledger.AutoSweepThreshold,
		From: []ledger.AccountID{"sub-a"}, To: "treasury",
		ThresholdCents: 80000, TargetCents: 50000, Enabled: true,
	})

	code, body := getJSON(t, url+"/autosweep/rules")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want only rules", body)
	}
	rows := autoSweepRuleRows(t, body)
	if len(rows) != 1 {
		t.Fatalf("rules = %d rows, want 1 (%v)", len(rows), rows)
	}
	rowKeys := make([]string, 0, len(rows[0]))
	for k := range rows[0] {
		rowKeys = append(rowKeys, k)
	}
	sort.Strings(rowKeys)
	if len(rowKeys) != 2 || rowKeys[0] != "last_run_at" || rowKeys[1] != "rule" {
		t.Errorf("row keys = %v, want [last_run_at rule]", rowKeys)
	}
	rule := autoSweepRowRule(t, rows[0])
	ruleKeys := make([]string, 0, len(rule))
	for k := range rule {
		ruleKeys = append(ruleKeys, k)
	}
	sort.Strings(ruleKeys)
	want := []string{"enabled", "from_accounts", "id", "kind", "target_cents", "threshold_cents", "to_account"}
	if len(ruleKeys) != len(want) {
		t.Fatalf("rule keys = %v, want %v", ruleKeys, want)
	}
	for i := range want {
		if ruleKeys[i] != want[i] {
			t.Fatalf("rule keys = %v, want %v", ruleKeys, want)
		}
	}
}
