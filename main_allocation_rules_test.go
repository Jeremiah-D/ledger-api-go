package main

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedAllocationRulesServer builds a ledger with an audit log and no
// allocation rules; each test registers its own.
func seedAllocationRulesServer(t *testing.T) (*ledger.Ledger, string) {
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

func setAllocationRuleForList(t *testing.T, l *ledger.Ledger, rule ledger.AllocationRule) {
	t.Helper()
	if err := l.SetAllocationRule(rule); err != nil {
		t.Fatalf("SetAllocationRule %s: %v", rule.ID, err)
	}
}

func allocationRuleRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["allocation_rules"].([]any)
	if !ok {
		t.Fatalf("allocation_rules = %v, want a JSON array", body["allocation_rules"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func allocationTargets(t *testing.T, row map[string]any) []map[string]any {
	t.Helper()
	raw, ok := row["targets"].([]any)
	if !ok {
		t.Fatalf("targets = %v, want a JSON array", row["targets"])
	}
	targets := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		targets = append(targets, item.(map[string]any))
	}
	return targets
}

// An empty registry is an empty list, never null, at version zero.
func TestHTTPListAllocationRulesEmpty(t *testing.T) {
	_, url := seedAllocationRulesServer(t)
	code, body := getJSON(t, url+"/allocation-rules")
	if code != http.StatusOK {
		t.Fatalf("GET /allocation-rules status = %d, want 200 (body=%v)", code, body)
	}
	if rows := allocationRuleRows(t, body); len(rows) != 0 {
		t.Errorf("allocation_rules = %v, want []", rows)
	}
	if body["version"] != float64(0) {
		t.Errorf("version = %v, want 0", body["version"])
	}
}

// Rules come back sorted by ID regardless of registration order,
// with source, description, and every target weight intact.
func TestHTTPListAllocationRulesSortedWithTargets(t *testing.T) {
	l, url := seedAllocationRulesServer(t)
	setAllocationRuleForList(t, l, ledger.AllocationRule{
		ID: "platform-fee", Source: "fee-clearing", Description: "platform split",
		Targets: []ledger.AllocationTarget{
			{Account: "merchant-a", PctBps: 5000},
			{Account: "merchant-b", PctBps: 3000},
			{Account: "merchant-c", PctBps: 2000},
		},
	})
	setAllocationRuleForList(t, l, ledger.AllocationRule{
		ID: "cloud-bill", Source: "infra-clearing",
		Targets: []ledger.AllocationTarget{
			{Account: "team-core", PctBps: 7500},
			{Account: "team-edge", PctBps: 2500},
		},
	})
	setAllocationRuleForList(t, l, ledger.AllocationRule{
		ID: "rent", Source: "fee-clearing",
		Targets: []ledger.AllocationTarget{
			{Account: "office", PctBps: 10000},
		},
	})

	code, body := getJSON(t, url+"/allocation-rules")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := allocationRuleRows(t, body)
	if len(rows) != 3 {
		t.Fatalf("allocation_rules = %d rows, want 3 (%v)", len(rows), rows)
	}
	wantIDs := []string{"cloud-bill", "platform-fee", "rent"}
	for i, id := range wantIDs {
		if rows[i]["id"] != id {
			t.Errorf("row %d id = %v, want %s", i, rows[i]["id"], id)
		}
	}
	if rows[1]["source_account"] != "fee-clearing" || rows[1]["description"] != "platform split" {
		t.Errorf("platform-fee row = %v, want source fee-clearing with description", rows[1])
	}
	targets := allocationTargets(t, rows[1])
	wantTargets := []struct {
		account string
		bps     float64
	}{
		{"merchant-a", 5000}, {"merchant-b", 3000}, {"merchant-c", 2000},
	}
	if len(targets) != len(wantTargets) {
		t.Fatalf("platform-fee targets = %v, want %d", targets, len(wantTargets))
	}
	var sum float64
	for i, w := range wantTargets {
		if targets[i]["account"] != w.account || targets[i]["pct_bps"] != w.bps {
			t.Errorf("target %d = %v, want %s/%v", i, targets[i], w.account, w.bps)
		}
		sum += targets[i]["pct_bps"].(float64)
	}
	if sum != 10000 {
		t.Errorf("target weights sum = %v, want 10000", sum)
	}
}

// ?source= keeps exactly the rules funded from that account.
func TestHTTPListAllocationRulesSourceFilter(t *testing.T) {
	l, url := seedAllocationRulesServer(t)
	setAllocationRuleForList(t, l, ledger.AllocationRule{
		ID: "platform-fee", Source: "fee-clearing",
		Targets: []ledger.AllocationTarget{{Account: "merchant-a", PctBps: 10000}},
	})
	setAllocationRuleForList(t, l, ledger.AllocationRule{
		ID: "cloud-bill", Source: "infra-clearing",
		Targets: []ledger.AllocationTarget{{Account: "team-core", PctBps: 10000}},
	})
	setAllocationRuleForList(t, l, ledger.AllocationRule{
		ID: "rent", Source: "fee-clearing",
		Targets: []ledger.AllocationTarget{{Account: "office", PctBps: 10000}},
	})

	code, body := getJSON(t, url+"/allocation-rules?source=fee-clearing")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := allocationRuleRows(t, body)
	if len(rows) != 2 || rows[0]["id"] != "platform-fee" || rows[1]["id"] != "rent" {
		t.Errorf("filtered rows = %v, want platform-fee and rent", rows)
	}
	for _, row := range rows {
		if row["source_account"] != "fee-clearing" {
			t.Errorf("row %v leaked past the source filter", row)
		}
	}
	// The version still reports the whole rule set, not the filter.
	if body["version"] != float64(3) {
		t.Errorf("version = %v, want 3", body["version"])
	}
}

// An unknown source is an empty list with 200, not a 404.
func TestHTTPListAllocationRulesUnknownSourceEmpty(t *testing.T) {
	l, url := seedAllocationRulesServer(t)
	setAllocationRuleForList(t, l, ledger.AllocationRule{
		ID: "rent", Source: "fee-clearing",
		Targets: []ledger.AllocationTarget{{Account: "office", PctBps: 10000}},
	})

	code, body := getJSON(t, url+"/allocation-rules?source=no-such-account")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := allocationRuleRows(t, body); len(rows) != 0 {
		t.Errorf("allocation_rules = %v, want []", rows)
	}
}

// The envelope version tracks every set, replace, and delete.
func TestHTTPListAllocationRulesVersionMoves(t *testing.T) {
	l, url := seedAllocationRulesServer(t)
	rule := ledger.AllocationRule{
		ID: "rent", Source: "fee-clearing",
		Targets: []ledger.AllocationTarget{{Account: "office", PctBps: 10000}},
	}
	setAllocationRuleForList(t, l, rule)
	_, body := getJSON(t, url+"/allocation-rules")
	if body["version"] != float64(1) {
		t.Errorf("version after set = %v, want 1", body["version"])
	}

	rule.Description = "revised"
	setAllocationRuleForList(t, l, rule)
	_, body = getJSON(t, url+"/allocation-rules")
	if body["version"] != float64(2) {
		t.Errorf("version after replace = %v, want 2", body["version"])
	}
	rows := allocationRuleRows(t, body)
	if len(rows) != 1 || rows[0]["description"] != "revised" {
		t.Errorf("rows after replace = %v, want the revised rule only", rows)
	}

	if !l.DeleteAllocationRule("rent") {
		t.Fatal("DeleteAllocationRule rent = false, want true")
	}
	_, body = getJSON(t, url+"/allocation-rules")
	if body["version"] != float64(3) {
		t.Errorf("version after delete = %v, want 3", body["version"])
	}
	if rows := allocationRuleRows(t, body); len(rows) != 0 {
		t.Errorf("allocation_rules after delete = %v, want []", rows)
	}
}

// Registry reads are deep copies: mutating a rule after registering
// it, or mutating a snapshot read, never leaks into the list.
func TestHTTPListAllocationRulesCopyIsolation(t *testing.T) {
	l, url := seedAllocationRulesServer(t)
	rule := ledger.AllocationRule{
		ID: "platform-fee", Source: "fee-clearing",
		Targets: []ledger.AllocationTarget{
			{Account: "merchant-a", PctBps: 6000},
			{Account: "merchant-b", PctBps: 4000},
		},
	}
	setAllocationRuleForList(t, l, rule)
	rule.Targets[0].PctBps = 1
	snapshot := l.AllocationRules()
	snapshot[0].Targets[1].Account = "mallory"
	snapshot[0].Source = "mallory"

	code, body := getJSON(t, url+"/allocation-rules")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := allocationRuleRows(t, body)
	if len(rows) != 1 || rows[0]["source_account"] != "fee-clearing" {
		t.Fatalf("rows = %v, want the untouched fee-clearing rule", rows)
	}
	targets := allocationTargets(t, rows[0])
	if targets[0]["pct_bps"] != float64(6000) || targets[1]["account"] != "merchant-b" {
		t.Errorf("targets = %v, want merchant-a/6000 and merchant-b/4000", targets)
	}
}

// The inventory is read-only: no audit event lands, neither version
// counter moves, and no allocation is committed.
func TestHTTPListAllocationRulesReadOnly(t *testing.T) {
	l, url := seedAllocationRulesServer(t)
	setAllocationRuleForList(t, l, ledger.AllocationRule{
		ID: "rent", Source: "fee-clearing",
		Targets: []ledger.AllocationTarget{{Account: "office", PctBps: 10000}},
	})

	// The audit writer is asynchronous: wait for the seed event to
	// flush (written count stable across two polls) before taking
	// the baseline.
	deadline := time.Now().Add(5 * time.Second)
	for {
		written, _, _ := l.AuditStats()
		time.Sleep(50 * time.Millisecond)
		again, _, _ := l.AuditStats()
		if written == again && written > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit written = %d, want seed event flushed", again)
		}
	}
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	ruleVersionBefore := l.AllocationRuleVersion()
	committedBefore := l.AllocationsCommitted()

	code, _ := getJSON(t, url+"/allocation-rules?source=fee-clearing")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	// Give a wrongly-emitted event a chance to flush before
	// asserting the count held.
	time.Sleep(50 * time.Millisecond)
	writtenAfter, _, _ := l.AuditStats()
	if writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if l.Version() != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, l.Version())
	}
	if l.AllocationRuleVersion() != ruleVersionBefore {
		t.Errorf("rule version = %d -> %d, want unchanged", ruleVersionBefore, l.AllocationRuleVersion())
	}
	if l.AllocationsCommitted() != committedBefore {
		t.Errorf("allocations committed = %d -> %d, want unchanged", committedBefore, l.AllocationsCommitted())
	}
}

func TestHTTPListAllocationRulesMethodNotAllowed(t *testing.T) {
	_, url := seedAllocationRulesServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/allocation-rules", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /allocation-rules: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s /allocation-rules status = %d, want 405", method, resp.StatusCode)
		}
	}
}

// The envelope, each row, and each target carry exactly the
// documented keys — no registry internals.
func TestHTTPListAllocationRulesExactKeys(t *testing.T) {
	l, url := seedAllocationRulesServer(t)
	setAllocationRuleForList(t, l, ledger.AllocationRule{
		ID: "rent", Source: "fee-clearing", Description: "office rent",
		Targets: []ledger.AllocationTarget{{Account: "office", PctBps: 10000}},
	})

	code, body := getJSON(t, url+"/allocation-rules")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 2 {
		t.Errorf("envelope keys = %v, want only allocation_rules and version", body)
	}
	rows := allocationRuleRows(t, body)
	if len(rows) != 1 {
		t.Fatalf("allocation_rules = %d rows, want 1 (%v)", len(rows), rows)
	}
	keys := make([]string, 0, len(rows[0]))
	for k := range rows[0] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"description", "id", "source_account", "targets"}
	if len(keys) != len(want) {
		t.Fatalf("row keys = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("row keys = %v, want %v", keys, want)
		}
	}
	targets := allocationTargets(t, rows[0])
	if len(targets) != 1 || len(targets[0]) != 2 ||
		targets[0]["account"] != "office" || targets[0]["pct_bps"] != float64(10000) {
		t.Errorf("targets = %v, want one office/10000 target with two keys", targets)
	}
}
