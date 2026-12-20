package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedClientMoneyServer builds a ledger with no marked
// accounts; each test marks its own.
func seedClientMoneyServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func clientMoneyAccounts(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["accounts"].([]any)
	if !ok {
		t.Fatalf("accounts = %v, want a JSON array", body["accounts"])
	}
	accounts := make([]string, 0, len(raw))
	for _, item := range raw {
		id, ok := item.(string)
		if !ok {
			t.Fatalf("account entry = %v (%T), want a string ID", item, item)
		}
		accounts = append(accounts, id)
	}
	return accounts
}

func mustMarkClientMoney(t *testing.T, l *ledger.Ledger, account string) {
	t.Helper()
	if err := l.MarkClientMoneyAccount(ledger.AccountID(account)); err != nil {
		t.Fatalf("MarkClientMoneyAccount %s: %v", account, err)
	}
}

func TestHTTPListClientMoneyAccountsEmpty(t *testing.T) {
	_, url := seedClientMoneyServer(t)
	code, body := getJSON(t, url+"/client-money/accounts")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for an empty inventory, not 404 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {accounts}", body)
	}
	if accounts := clientMoneyAccounts(t, body); len(accounts) != 0 {
		t.Errorf("accounts = %v, want empty list", accounts)
	}
}

func TestHTTPListClientMoneyAccountsMarkedAppearSorted(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	mustMarkClientMoney(t, l, "client-zeta")
	mustMarkClientMoney(t, l, "client-acme")
	mustMarkClientMoney(t, l, "client-mid")
	code, body := getJSON(t, url+"/client-money/accounts")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	want := []string{"client-acme", "client-mid", "client-zeta"}
	got := clientMoneyAccounts(t, body)
	if len(got) != len(want) {
		t.Fatalf("accounts = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("accounts[%d] = %s, want %s (sorted)", i, got[i], want[i])
		}
	}
}

func TestHTTPListClientMoneyAccountsUnmarkedDisappear(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	mustMarkClientMoney(t, l, "client-acme")
	mustMarkClientMoney(t, l, "client-zeta")
	if err := l.UnmarkClientMoneyAccount("client-acme"); err != nil {
		t.Fatalf("UnmarkClientMoneyAccount: %v", err)
	}
	code, body := getJSON(t, url+"/client-money/accounts")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	got := clientMoneyAccounts(t, body)
	if len(got) != 1 || got[0] != "client-zeta" {
		t.Errorf("accounts = %v, want [client-zeta] after unmarking client-acme", got)
	}
}

func TestHTTPListClientMoneyAccountsOwnMoneyAbsent(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	mustMarkClientMoney(t, l, "client-acme")
	// "operating" is never marked: own money by default.
	code, body := getJSON(t, url+"/client-money/accounts")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	for _, account := range clientMoneyAccounts(t, body) {
		if account == "operating" {
			t.Errorf("accounts contains unmarked own-money account operating: %v", body)
		}
	}
}

func TestHTTPListClientMoneyAccountsDuplicateMarkOnce(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	mustMarkClientMoney(t, l, "client-acme")
	mustMarkClientMoney(t, l, "client-acme")
	code, body := getJSON(t, url+"/client-money/accounts")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	got := clientMoneyAccounts(t, body)
	if len(got) != 1 || got[0] != "client-acme" {
		t.Errorf("accounts = %v, want [client-acme] exactly once", got)
	}
}

func TestHTTPListClientMoneyAccountsReadOnly(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	mustMarkClientMoney(t, l, "client-acme")
	mustMarkClientMoney(t, l, "client-zeta")
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		code, body := getJSON(t, url+"/client-money/accounts")
		if code != http.StatusOK {
			t.Fatalf("GET %d status = %d, want 200", i, code)
		}
		if got := clientMoneyAccounts(t, body); len(got) != 2 {
			t.Fatalf("GET %d accounts = %v, want 2 marked accounts", i, got)
		}
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d after reads, want unchanged %d (no mark/unmark side effects)", got, entriesBefore)
	}
	marked := l.ClientMoneyAccounts()
	if len(marked) != 2 || marked[0] != "client-acme" || marked[1] != "client-zeta" {
		t.Errorf("ClientMoneyAccounts = %v after reads, want [client-acme client-zeta]", marked)
	}
	if l.IsClientMoneyAccount("operating") {
		t.Error("operating became marked after reads, want still own money")
	}
}

func TestHTTPListClientMoneyAccountsMethodNotAllowed(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	mustMarkClientMoney(t, l, "client-acme")
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequest(method, url+"/client-money/accounts", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
	if marked := l.ClientMoneyAccounts(); len(marked) != 1 {
		t.Errorf("ClientMoneyAccounts = %v after write attempts, want still [client-acme]", marked)
	}
}

func TestHTTPListClientMoneyAccountsIDsOnlyNoBalances(t *testing.T) {
	l, url := seedClientMoneyServer(t)
	mustMarkClientMoney(t, l, "client-acme")
	code, body := getJSON(t, url+"/client-money/accounts")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {accounts} (no balance/report fields)", body)
	}
	got := clientMoneyAccounts(t, body)
	if len(got) != 1 || got[0] != "client-acme" {
		t.Errorf("accounts = %v, want [client-acme] as bare IDs", got)
	}
}
