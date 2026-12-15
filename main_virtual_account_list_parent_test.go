package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// vanListParentServer seeds four mappings across three parents:
// van-a and van-b attribute to merchant, van-c to merchant-2, and
// van-d to other. The mapping version after seeding is 4.
func vanListParentServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newRouter(ledger.New()))
	t.Cleanup(srv.Close)
	for _, payload := range []string{
		`{"van":"van-b","parent":"merchant"}`,
		`{"van":"van-a","parent":"merchant"}`,
		`{"van":"van-c","parent":"merchant-2"}`,
		`{"van":"van-d","parent":"other"}`,
	} {
		if code, body := postJSON(t, srv.URL+"/virtual-accounts", payload); code != http.StatusOK {
			t.Fatalf("seed %s: status=%d body=%v", payload, code, body)
		}
	}
	return srv
}

type vanListResponse struct {
	VirtualAccounts []struct {
		VAN    string `json:"van"`
		Parent string `json:"parent"`
	} `json:"virtual_accounts"`
	Version uint64 `json:"version"`
}

func getVANList(t *testing.T, url string) (vanListResponse, string) {
	t.Helper()
	code, _, body := getBody(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s: status=%d body=%s", url, code, body)
	}
	var out vanListResponse
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("GET %s: decode: %v body=%s", url, err, body)
	}
	if out.VirtualAccounts == nil {
		t.Fatalf("GET %s: virtual_accounts is null, want []: %s", url, body)
	}
	return out, body
}

func vanNames(list vanListResponse) []string {
	names := make([]string, 0, len(list.VirtualAccounts))
	for _, row := range list.VirtualAccounts {
		names = append(names, row.VAN)
	}
	return names
}

func wantVANs(t *testing.T, list vanListResponse, want ...string) {
	t.Helper()
	got := vanNames(list)
	if len(got) != len(want) {
		t.Fatalf("VANs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("VANs = %v, want %v", got, want)
		}
	}
}

func TestListVirtualAccountsNoParentUnchanged(t *testing.T) {
	srv := vanListParentServer(t)
	list, _ := getVANList(t, srv.URL+"/virtual-accounts")
	wantVANs(t, list, "van-a", "van-b", "van-c", "van-d")
	if list.Version != 4 {
		t.Fatalf("version = %d, want 4", list.Version)
	}
}

func TestListVirtualAccountsByParent(t *testing.T) {
	srv := vanListParentServer(t)
	list, _ := getVANList(t, srv.URL+"/virtual-accounts?parent=merchant")
	wantVANs(t, list, "van-a", "van-b")
	for _, row := range list.VirtualAccounts {
		if row.Parent != "merchant" {
			t.Fatalf("row = %+v, want parent merchant", row)
		}
	}
}

func TestListVirtualAccountsByParentExcludesOthers(t *testing.T) {
	srv := vanListParentServer(t)
	list, _ := getVANList(t, srv.URL+"/virtual-accounts?parent=other")
	wantVANs(t, list, "van-d")
}

func TestListVirtualAccountsUnknownParentEmpty(t *testing.T) {
	srv := vanListParentServer(t)
	list, body := getVANList(t, srv.URL+"/virtual-accounts?parent=ghost")
	wantVANs(t, list)
	if !strings.Contains(body, `"virtual_accounts":[]`) {
		t.Fatalf("body = %s, want empty virtual_accounts array", body)
	}
}

func TestListVirtualAccountsBlankParentListsAll(t *testing.T) {
	srv := vanListParentServer(t)
	for _, query := range []string{"?parent=", "?parent=%20%20"} {
		list, _ := getVANList(t, srv.URL+"/virtual-accounts"+query)
		wantVANs(t, list, "van-a", "van-b", "van-c", "van-d")
	}
}

func TestListVirtualAccountsParentExactNotPrefix(t *testing.T) {
	srv := vanListParentServer(t)
	list, _ := getVANList(t, srv.URL+"/virtual-accounts?parent=merchant")
	wantVANs(t, list, "van-a", "van-b") // van-c belongs to merchant-2
	list, _ = getVANList(t, srv.URL+"/virtual-accounts?parent=merchant-2")
	wantVANs(t, list, "van-c")
	list, _ = getVANList(t, srv.URL+"/virtual-accounts?parent=merch")
	wantVANs(t, list)
}

func TestListVirtualAccountsParentFollowsRebind(t *testing.T) {
	srv := vanListParentServer(t)
	if code, body := postJSON(t, srv.URL+"/virtual-accounts",
		`{"van":"van-a","parent":"other"}`); code != http.StatusOK {
		t.Fatalf("rebind: status=%d body=%v", code, body)
	}
	list, _ := getVANList(t, srv.URL+"/virtual-accounts?parent=merchant")
	wantVANs(t, list, "van-b")
	list, _ = getVANList(t, srv.URL+"/virtual-accounts?parent=other")
	wantVANs(t, list, "van-a", "van-d")
}

func TestListVirtualAccountsParentAfterUnregister(t *testing.T) {
	srv := vanListParentServer(t)
	if code, body := deleteJSON(t, srv.URL+"/virtual-accounts/van-a"); code != http.StatusOK {
		t.Fatalf("delete van-a: status=%d body=%v", code, body)
	}
	list, _ := getVANList(t, srv.URL+"/virtual-accounts?parent=merchant")
	wantVANs(t, list, "van-b")
}

func TestListVirtualAccountsFilteredVersionIsGlobal(t *testing.T) {
	srv := vanListParentServer(t)
	list, _ := getVANList(t, srv.URL+"/virtual-accounts?parent=other")
	if list.Version != 4 {
		t.Fatalf("filtered version = %d, want global counter 4", list.Version)
	}
	list, _ = getVANList(t, srv.URL+"/virtual-accounts?parent=ghost")
	if list.Version != 4 {
		t.Fatalf("empty-filter version = %d, want global counter 4", list.Version)
	}
}

func TestListVirtualAccountsByParentLedgerDirect(t *testing.T) {
	l := ledger.New()
	for van, parent := range map[ledger.AccountID]ledger.AccountID{
		"van-b": "merchant",
		"van-a": "merchant",
		"van-c": "other",
	} {
		if err := l.RegisterVirtualAccount(van, parent); err != nil {
			t.Fatalf("RegisterVirtualAccount(%s, %s): %v", van, parent, err)
		}
	}
	got := l.ListVirtualAccountsByParent("merchant")
	if len(got) != 2 || got[0].VAN != "van-a" || got[1].VAN != "van-b" {
		t.Fatalf("ListVirtualAccountsByParent(merchant) = %+v, want [van-a van-b]", got)
	}
	empty := l.ListVirtualAccountsByParent("ghost")
	if empty == nil || len(empty) != 0 {
		t.Fatalf("ListVirtualAccountsByParent(ghost) = %+v, want non-nil empty", empty)
	}
}
