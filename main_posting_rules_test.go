package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func seedPostingRulesServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

// installPostingRules seeds four rules whose registration
// order is deliberately not alphabetical (zeta, alpha, mid,
// beta), so a handler that re-sorts fails the order pins.
// mid-sweep-reserve and beta-transfer-any carry no currency:
// they fire on events in every currency.
func installPostingRules(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	err := l.SetPostingRules([]ledger.PostingRule{
		{
			Name:           "zeta-channel-fee",
			EventKind:      ledger.PostingEventTransfer,
			MinAmountCents: 1000,
			Currency:       "USD",
			AccountPrefix:  "merchant-",
			Legs: []ledger.PostingRuleLeg{
				{AccountTemplate: "channel-fee", Side: "debit", AmountExpr: "bps:25"},
			},
		},
		{
			Name:      "alpha-tax-withhold",
			EventKind: ledger.PostingEventCapture,
			Currency:  "EUR",
			Legs: []ledger.PostingRuleLeg{
				{AccountTemplate: "tax-payable", Side: "credit", AmountExpr: "fixed:50"},
			},
		},
		{
			Name:      "mid-sweep-reserve",
			EventKind: ledger.PostingEventSweep,
			Legs: []ledger.PostingRuleLeg{
				{AccountTemplate: "reserve", Side: "credit", AmountExpr: "bps:100"},
			},
		},
		{
			Name:      "beta-transfer-any",
			EventKind: ledger.PostingEventTransfer,
			Legs: []ledger.PostingRuleLeg{
				{AccountTemplate: "ops-fee", Side: "debit", AmountExpr: "fixed:10"},
			},
		},
	})
	if err != nil {
		t.Fatalf("SetPostingRules: %v", err)
	}
}

func postingRuleRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["posting_rules"].([]any)
	if !ok {
		t.Fatalf("posting_rules = %v, want a JSON array", body["posting_rules"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func listedPostingRuleNames(t *testing.T, url string) []string {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body=%v)", url, code, body)
	}
	rows := postingRuleRows(t, body)
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row["name"].(string))
	}
	return names
}

func TestHTTPListPostingRulesEmpty(t *testing.T) {
	_, url := seedPostingRulesServer(t)
	code, body := getJSON(t, url+"/posting-rules")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {posting_rules}", body)
	}
	if rows := postingRuleRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListPostingRulesRegistrationOrderWithFields(t *testing.T) {
	l, url := seedPostingRulesServer(t)
	installPostingRules(t, l)
	code, body := getJSON(t, url+"/posting-rules")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := postingRuleRows(t, body)
	// Registration order, not alphabetical: zeta before alpha.
	wantNames := []string{"zeta-channel-fee", "alpha-tax-withhold", "mid-sweep-reserve", "beta-transfer-any"}
	if len(rows) != len(wantNames) {
		t.Fatalf("rows = %d, want %d (%v)", len(rows), len(wantNames), rows)
	}
	for i, want := range wantNames {
		if rows[i]["name"] != want {
			t.Errorf("row %d name = %v, want %v (registration order)", i, rows[i]["name"], want)
		}
	}
	first := rows[0]
	if first["event_kind"] != "transfer" || first["min_amount_cents"] != float64(1000) ||
		first["currency"] != "USD" || first["account_prefix"] != "merchant-" {
		t.Errorf("row 0 = %v, want transfer/1000/USD/merchant-", first)
	}
	legs, ok := first["legs"].([]any)
	if !ok || len(legs) != 1 {
		t.Fatalf("row 0 legs = %v, want one leg", first["legs"])
	}
	leg := legs[0].(map[string]any)
	if leg["account_template"] != "channel-fee" || leg["side"] != "debit" || leg["amount_expr"] != "bps:25" {
		t.Errorf("row 0 leg = %v, want channel-fee/debit/bps:25", leg)
	}
	// Unset optional fields are omitted, not zero-valued.
	if _, ok := rows[2]["currency"]; ok {
		t.Errorf("row 2 = %v, want no currency key", rows[2])
	}
	if _, ok := rows[2]["min_amount_cents"]; ok {
		t.Errorf("row 2 = %v, want no min_amount_cents key", rows[2])
	}
}

func TestHTTPListPostingRulesEventKindFilter(t *testing.T) {
	l, url := seedPostingRulesServer(t)
	installPostingRules(t, l)
	cases := []struct {
		query string
		want  []string
	}{
		{"?event_kind=transfer", []string{"zeta-channel-fee", "beta-transfer-any"}},
		{"?event_kind=CAPTURE", []string{"alpha-tax-withhold"}},
		{"?event_kind=sweep", []string{"mid-sweep-reserve"}},
	}
	for _, tc := range cases {
		if got := listedPostingRuleNames(t, url+"/posting-rules"+tc.query); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s names = %v, want %v", tc.query, got, tc.want)
		}
	}
	for _, bad := range []string{"?event_kind=post", "?event_kind=transfers"} {
		code, body := getJSON(t, url+"/posting-rules"+bad)
		if code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400 (body=%v)", bad, code, body)
		}
	}
}

func TestHTTPListPostingRulesCurrencyFilter(t *testing.T) {
	l, url := seedPostingRulesServer(t)
	installPostingRules(t, l)
	cases := []struct {
		query string
		want  []string
	}{
		// Rules with no currency (mid, beta) match any filter.
		{"?currency=usd", []string{"zeta-channel-fee", "mid-sweep-reserve", "beta-transfer-any"}},
		{"?currency=EUR", []string{"alpha-tax-withhold", "mid-sweep-reserve", "beta-transfer-any"}},
		{"?currency=GBP", []string{"mid-sweep-reserve", "beta-transfer-any"}},
	}
	for _, tc := range cases {
		if got := listedPostingRuleNames(t, url+"/posting-rules"+tc.query); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s names = %v, want %v", tc.query, got, tc.want)
		}
	}
	for _, bad := range []string{"?currency=US", "?currency=USD1", "?currency=U1D"} {
		code, body := getJSON(t, url+"/posting-rules"+bad)
		if code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400 (body=%v)", bad, code, body)
		}
	}
}

func TestHTTPListPostingRulesCombinedFilters(t *testing.T) {
	l, url := seedPostingRulesServer(t)
	installPostingRules(t, l)
	// zeta is USD-only, so EUR leaves only the any-currency
	// transfer rule.
	if got, want := listedPostingRuleNames(t, url+"/posting-rules?event_kind=transfer&currency=EUR"),
		[]string{"beta-transfer-any"}; !reflect.DeepEqual(got, want) {
		t.Errorf("transfer+EUR names = %v, want %v", got, want)
	}
	// No capture rule matches USD: valid filters, empty list.
	code, body := getJSON(t, url+"/posting-rules?event_kind=capture&currency=USD")
	if code != http.StatusOK {
		t.Fatalf("capture+USD status = %d, want 200 (body=%v)", code, body)
	}
	if rows := postingRuleRows(t, body); len(rows) != 0 {
		t.Errorf("capture+USD rows = %v, want empty list", rows)
	}
}

func TestHTTPListPostingRulesPureRead(t *testing.T) {
	l, url := seedPostingRulesServer(t)
	installPostingRules(t, l)
	before := l.PostingRules()
	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	for _, query := range []string{"", "?event_kind=transfer", "?currency=USD"} {
		if code, _ := getJSON(t, url+"/posting-rules"+query); code != http.StatusOK {
			t.Fatalf("GET /posting-rules%s status = %d, want 200", query, code)
		}
	}
	if after := l.PostingRules(); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed rules:\nbefore=%+v\nafter=%+v", before, after)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (listing must book nothing)", got, versionBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("Entries = %d, want %d (no derived entries)", got, entriesBefore)
	}
	if got := l.Balance("channel-fee"); got != 0 {
		t.Errorf("channel-fee balance = %d, want 0", got)
	}
}
