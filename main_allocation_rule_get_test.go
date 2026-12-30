package main

import (
	"net/http"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// A registered rule reads back by ID with source, description, and
// every target weight intact, and the list route still works
// alongside the single-rule route.
func TestHTTPGetAllocationRule(t *testing.T) {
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
		ID: "rent", Source: "fee-clearing",
		Targets: []ledger.AllocationTarget{{Account: "office", PctBps: 10000}},
	})
	versionBefore := l.AllocationRuleVersion()

	code, body := getJSON(t, url+"/allocation-rules/platform-fee")
	if code != http.StatusOK {
		t.Fatalf("GET /allocation-rules/platform-fee status = %d, want 200 (body=%v)", code, body)
	}
	rule, ok := body["allocation_rule"].(map[string]any)
	if !ok {
		t.Fatalf("allocation_rule = %v, want a JSON object", body["allocation_rule"])
	}
	if rule["id"] != "platform-fee" || rule["source_account"] != "fee-clearing" || rule["description"] != "platform split" {
		t.Errorf("allocation_rule = %v, want platform-fee/fee-clearing with description", rule)
	}
	targets := allocationTargets(t, rule)
	wantTargets := []struct {
		account string
		bps     float64
	}{
		{"merchant-a", 5000}, {"merchant-b", 3000}, {"merchant-c", 2000},
	}
	if len(targets) != len(wantTargets) {
		t.Fatalf("targets = %v, want %d", targets, len(wantTargets))
	}
	for i, w := range wantTargets {
		if targets[i]["account"] != w.account || targets[i]["pct_bps"] != w.bps {
			t.Errorf("target %d = %v, want %s/%v", i, targets[i], w.account, w.bps)
		}
	}
	if got := l.AllocationRuleVersion(); got != versionBefore {
		t.Errorf("AllocationRuleVersion after read = %d, want unchanged %d", got, versionBefore)
	}

	// The inventory route coexists with the single-rule route.
	code, body = getJSON(t, url+"/allocation-rules")
	if code != http.StatusOK {
		t.Fatalf("GET /allocation-rules status = %d, want 200 (body=%v)", code, body)
	}
	if rows := allocationRuleRows(t, body); len(rows) != 2 {
		t.Errorf("allocation_rules = %v, want 2 rows", rows)
	}
}

// An unknown ID is a 404, and IDs match case-sensitively.
func TestHTTPGetAllocationRuleNotFound(t *testing.T) {
	l, url := seedAllocationRulesServer(t)
	setAllocationRuleForList(t, l, ledger.AllocationRule{
		ID: "platform-fee", Source: "fee-clearing",
		Targets: []ledger.AllocationTarget{{Account: "merchant-a", PctBps: 10000}},
	})

	for _, id := range []string{"no-such-rule", "Platform-Fee"} {
		code, body := getJSON(t, url+"/allocation-rules/"+id)
		if code != http.StatusNotFound {
			t.Errorf("GET /allocation-rules/%s status = %d, want 404 (body=%v)", id, code, body)
		}
		if body["error"] != "allocation rule not found" {
			t.Errorf("GET /allocation-rules/%s error = %v, want allocation rule not found", id, body["error"])
		}
	}
}

// A whitespace-only ID trims to blank and is a 400, not a 404.
func TestHTTPGetAllocationRuleBlankID(t *testing.T) {
	_, url := seedAllocationRulesServer(t)
	code, body := getJSON(t, url+"/allocation-rules/%20%20")
	if code != http.StatusBadRequest {
		t.Fatalf("GET /allocation-rules/%%20%%20 status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "id is required" {
		t.Errorf("error = %v, want id is required", body["error"])
	}
}
