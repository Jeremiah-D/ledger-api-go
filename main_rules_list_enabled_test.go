package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedRulesListEnabled installs one enabled and one disabled rule
// through the HTTP surface and returns the test server.
func seedRulesListEnabled(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newRouter(ledger.New()))
	t.Cleanup(srv.Close)
	enabledBody := `{"enabled":true,"match_credit_account":"revenue",` +
		`"match_currency":"USD","legs":[{"debit_account":"revenue","credit_account":"tax-payable",` +
		`"rate_bps":800,"label":"withholding"}]}`
	disabledBody := `{"enabled":false,"match_credit_account":"revenue",` +
		`"match_currency":"USD","legs":[{"debit_account":"revenue","credit_account":"fee-payable",` +
		`"rate_bps":100,"label":"fee"}]}`
	if code, out := putRule(t, srv.URL, "tax-withholding", enabledBody); code != http.StatusOK {
		t.Fatalf("PUT enabled rule = %d (%v)", code, out)
	}
	if code, out := putRule(t, srv.URL, "platform-fee", disabledBody); code != http.StatusOK {
		t.Fatalf("PUT disabled rule = %d (%v)", code, out)
	}
	return srv
}

type rulesListResponse struct {
	Rules       []ledger.JournalRule `json:"rules"`
	RuleVersion uint64               `json:"rule_version"`
}

func getRulesList(t *testing.T, url string) (int, rulesListResponse, string) {
	t.Helper()
	code, body, _ := getText(t, url)
	var out rulesListResponse
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("decode GET %s: %v (body %q)", url, err, body)
		}
	}
	return code, out, body
}

func TestRulesListEnabledNoParamUnchanged(t *testing.T) {
	srv := seedRulesListEnabled(t)
	code, out, _ := getRulesList(t, srv.URL+"/rules")
	if code != http.StatusOK {
		t.Fatalf("GET /rules = %d, want 200", code)
	}
	if len(out.Rules) != 2 || out.RuleVersion != 2 {
		t.Fatalf("GET /rules = %+v, want 2 rules at rule_version 2", out)
	}
	// Whitespace-only enabled means no filtering, like a missing one.
	code, out, _ = getRulesList(t, srv.URL+"/rules?enabled=%20")
	if code != http.StatusOK || len(out.Rules) != 2 {
		t.Fatalf("GET /rules?enabled=%%20 = %d %+v, want 200 with 2 rules", code, out)
	}
}

func TestRulesListEnabledTrueFalse(t *testing.T) {
	srv := seedRulesListEnabled(t)
	code, out, _ := getRulesList(t, srv.URL+"/rules?enabled=true")
	if code != http.StatusOK {
		t.Fatalf("GET /rules?enabled=true = %d, want 200", code)
	}
	if len(out.Rules) != 1 || out.Rules[0].ID != "tax-withholding" || !out.Rules[0].Enabled {
		t.Fatalf("enabled=true = %+v, want only tax-withholding", out.Rules)
	}
	if out.RuleVersion != 2 {
		t.Fatalf("enabled=true rule_version = %d, want 2 (full-set counter)", out.RuleVersion)
	}
	code, out, _ = getRulesList(t, srv.URL+"/rules?enabled=false")
	if code != http.StatusOK {
		t.Fatalf("GET /rules?enabled=false = %d, want 200", code)
	}
	if len(out.Rules) != 1 || out.Rules[0].ID != "platform-fee" || out.Rules[0].Enabled {
		t.Fatalf("enabled=false = %+v, want only platform-fee", out.Rules)
	}
	if out.RuleVersion != 2 {
		t.Fatalf("enabled=false rule_version = %d, want 2 (full-set counter)", out.RuleVersion)
	}
}

func TestRulesListEnabledInvalid(t *testing.T) {
	srv := seedRulesListEnabled(t)
	for _, q := range []string{"yes", "1", "TRUE", "on"} {
		code, body, _ := getText(t, srv.URL+"/rules?enabled="+q)
		if code != http.StatusBadRequest {
			t.Fatalf("GET /rules?enabled=%s = %d, want 400 (body %q)", q, code, body)
		}
		if !strings.Contains(body, "invalid enabled") {
			t.Fatalf("GET /rules?enabled=%s body = %q, want invalid enabled error", q, body)
		}
	}
}

func TestRulesListEnabledEmptyResult(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	// Only an enabled rule: enabled=false matches nothing and must
	// render as [], never null, with rule_version unchanged.
	enabledBody := `{"enabled":true,"match_credit_account":"revenue",` +
		`"match_currency":"USD","legs":[{"debit_account":"revenue","credit_account":"tax-payable",` +
		`"rate_bps":800,"label":"withholding"}]}`
	if code, out := putRule(t, srv.URL, "tax-withholding", enabledBody); code != http.StatusOK {
		t.Fatalf("PUT enabled rule = %d (%v)", code, out)
	}
	code, out, body := getRulesList(t, srv.URL+"/rules?enabled=false")
	if code != http.StatusOK {
		t.Fatalf("GET /rules?enabled=false = %d, want 200", code)
	}
	if len(out.Rules) != 0 || out.RuleVersion != 1 {
		t.Fatalf("enabled=false = %+v, want 0 rules at rule_version 1", out)
	}
	if !strings.Contains(body, `"rules":[]`) {
		t.Fatalf("enabled=false body = %q, want \"rules\":[]", body)
	}
}
