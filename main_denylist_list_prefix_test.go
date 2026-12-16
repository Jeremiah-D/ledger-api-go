package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedDenylistPrefixServer builds a ledger with two exact rows and two
// prefix patterns, inserted out of order so list ordering is exercised.
func seedDenylistPrefixServer(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	l.AddDeniedAccount("zeta-acct")
	l.AddDeniedAccount("alpha-acct")
	if _, err := l.AddDeniedPrefix("sdn-"); err != nil {
		t.Fatalf("AddDeniedPrefix sdn-: %v", err)
	}
	if _, err := l.AddDeniedPrefix("ofac-"); err != nil {
		t.Fatalf("AddDeniedPrefix ofac-: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return srv, l
}

func denylistValues(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["entries"].([]any)
	if !ok {
		t.Fatalf("entries=%v (%T), want a JSON array", body["entries"], body["entries"])
	}
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		row, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("entry=%v, want an object", e)
		}
		out = append(out, row["value"].(string))
	}
	return out
}

func wantValues(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("values=%v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("values=%v, want %v", got, want)
		}
	}
}

func TestListDenylistNoParamMixedOrder(t *testing.T) {
	srv, _ := seedDenylistPrefixServer(t)
	code, body := getJSON(t, srv.URL+"/denylist")
	if code != http.StatusOK {
		t.Fatalf("GET /denylist: status=%d, want 200", code)
	}
	wantValues(t, denylistValues(t, body),
		[]string{"alpha-acct", "zeta-acct", "ofac-", "sdn-"})
}

func TestListDenylistPrefixTrueOnlyPatterns(t *testing.T) {
	srv, _ := seedDenylistPrefixServer(t)
	code, body := getJSON(t, srv.URL+"/denylist?prefix=true")
	if code != http.StatusOK {
		t.Fatalf("GET /denylist?prefix=true: status=%d, want 200", code)
	}
	wantValues(t, denylistValues(t, body), []string{"ofac-", "sdn-"})
	for _, e := range body["entries"].([]any) {
		if e.(map[string]any)["prefix"] != true {
			t.Fatalf("entry=%v, want prefix=true", e)
		}
	}
}

func TestListDenylistPrefixFalseOnlyExact(t *testing.T) {
	srv, _ := seedDenylistPrefixServer(t)
	code, body := getJSON(t, srv.URL+"/denylist?prefix=false")
	if code != http.StatusOK {
		t.Fatalf("GET /denylist?prefix=false: status=%d, want 200", code)
	}
	wantValues(t, denylistValues(t, body), []string{"alpha-acct", "zeta-acct"})
	for _, e := range body["entries"].([]any) {
		if e.(map[string]any)["prefix"] != false {
			t.Fatalf("entry=%v, want prefix=false", e)
		}
	}
}

func TestListDenylistBlankPrefixIsAll(t *testing.T) {
	srv, _ := seedDenylistPrefixServer(t)
	for _, q := range []string{"?prefix=", "?prefix=%20%20"} {
		code, body := getJSON(t, srv.URL+"/denylist"+q)
		if code != http.StatusOK {
			t.Fatalf("GET /denylist%s: status=%d, want 200", q, code)
		}
		wantValues(t, denylistValues(t, body),
			[]string{"alpha-acct", "zeta-acct", "ofac-", "sdn-"})
	}
}

func TestListDenylistInvalidPrefix400(t *testing.T) {
	srv, _ := seedDenylistPrefixServer(t)
	for _, q := range []string{"yes", "1", "TRUE", "pattern"} {
		code, body := getJSON(t, srv.URL+"/denylist?prefix="+q)
		if code != http.StatusBadRequest {
			t.Fatalf("GET /denylist?prefix=%s: status=%d, want 400", q, code)
		}
		if body["error"] != "invalid prefix (want true or false)" {
			t.Fatalf("error=%v, want the invalid-prefix message", body["error"])
		}
	}
}

func TestListDenylistNoPatternsEmptyArrayNotNull(t *testing.T) {
	l := ledger.New()
	l.AddDeniedAccount("only-exact")
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	code, body := getJSON(t, srv.URL+"/denylist?prefix=true")
	if code != http.StatusOK {
		t.Fatalf("status=%d, want 200", code)
	}
	if body["entries"] == nil {
		t.Fatal("entries=null, want [] for no matching kind")
	}
	wantValues(t, denylistValues(t, body), []string{})
}

func TestListDenylistPrefixFollowsRemoveAndImport(t *testing.T) {
	srv, l := seedDenylistPrefixServer(t)
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/denylist/ofac-?prefix=true", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE /denylist/ofac-: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status=%d, want 200", resp.StatusCode)
	}
	if _, _, err := l.ImportDenylist([]ledger.DenylistSpec{
		{Prefix: "eu-"}, {Account: "mid-acct"},
	}); err != nil {
		t.Fatalf("ImportDenylist: %v", err)
	}
	_, body := getJSON(t, srv.URL+"/denylist?prefix=true")
	wantValues(t, denylistValues(t, body), []string{"eu-", "sdn-"})
	_, body = getJSON(t, srv.URL+"/denylist?prefix=false")
	wantValues(t, denylistValues(t, body),
		[]string{"alpha-acct", "mid-acct", "zeta-acct"})
}

func TestDenylistByPrefixLedgerDirect(t *testing.T) {
	empty := ledger.New()
	if got := empty.DenylistByPrefix(true); got == nil || len(got) != 0 {
		t.Fatalf("empty DenylistByPrefix(true)=%v, want non-nil empty", got)
	}
	if got := empty.DenylistByPrefix(false); got == nil || len(got) != 0 {
		t.Fatalf("empty DenylistByPrefix(false)=%v, want non-nil empty", got)
	}
	_, l := seedDenylistPrefixServer(t)
	patterns := l.DenylistByPrefix(true)
	if len(patterns) != 2 || patterns[0].Value != "ofac-" || patterns[1].Value != "sdn-" {
		t.Fatalf("patterns=%v, want [ofac- sdn-] in value order", patterns)
	}
	exact := l.DenylistByPrefix(false)
	if len(exact) != 2 || exact[0].Value != "alpha-acct" || exact[1].Value != "zeta-acct" {
		t.Fatalf("exact=%v, want [alpha-acct zeta-acct] in value order", exact)
	}
}
