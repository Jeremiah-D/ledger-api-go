package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// setupAPIKeyScopeQueue seeds keys across the scope set (LG-549).
// Effective holders per scope (admin implies everything):
//
//	read:ledger:    reader, multi, admin
//	write:entries:  writer, admin
//	write:transfer: writer, transfer-only, revoked-writer, admin
//	admin:audit:    auditor, multi, admin
//	admin:keys:     admin
func setupAPIKeyScopeQueue(t *testing.T) (*httptest.Server, *ledger.Ledger, []string) {
	t.Helper()
	l := ledger.New()
	var secrets []string
	mint := func(name string, scopes ...string) *ledger.APIKey {
		t.Helper()
		k, presented, err := l.CreateAPIKey(name, scopes, time.Time{}, 0)
		if err != nil {
			t.Fatalf("CreateAPIKey %s: %v", name, err)
		}
		secrets = append(secrets, presented)
		return k
	}
	mint("reader", ledger.ScopeReadLedger)
	mint("writer", ledger.ScopeWriteEntries, ledger.ScopeWriteTransfer)
	mint("transfer-only", ledger.ScopeWriteTransfer)
	mint("auditor", ledger.ScopeAdminAudit)
	mint("multi", ledger.ScopeReadLedger, ledger.ScopeAdminAudit)
	mint("admin", ledger.ScopeAdminKeys)
	revoked := mint("revoked-writer", ledger.ScopeWriteTransfer)
	if _, err := l.RevokeAPIKey(revoked.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	srv := httptest.NewServer(newServer(l).handler())
	t.Cleanup(srv.Close)
	return srv, l, secrets
}

func TestListAPIKeysNoScopeListsAll(t *testing.T) {
	srv, _, _ := setupAPIKeyScopeQueue(t)
	want := []string{"admin", "auditor", "multi", "reader", "revoked-writer", "transfer-only", "writer"}
	for _, suffix := range []string{"", "?scope=", "?scope=%20%20"} {
		code, names, _ := getAPIKeyList(t, srv.URL+"/api-keys"+suffix)
		if code != http.StatusOK {
			t.Fatalf("GET /api-keys%s = %d, want 200", suffix, code)
		}
		if got := sortedNames(names); !reflect.DeepEqual(got, want) {
			t.Fatalf("GET /api-keys%s names = %v, want %v", suffix, got, want)
		}
	}
}

func TestListAPIKeysByScopeHolders(t *testing.T) {
	srv, _, _ := setupAPIKeyScopeQueue(t)
	cases := map[string][]string{
		"read:ledger":    {"admin", "multi", "reader"},
		"write:entries":  {"admin", "writer"},
		"write:transfer": {"admin", "revoked-writer", "transfer-only", "writer"},
		"admin:audit":    {"admin", "auditor", "multi"},
		"admin:keys":     {"admin"},
	}
	for scope, want := range cases {
		code, names, raw := getAPIKeyList(t, srv.URL+"/api-keys?scope="+scope)
		if code != http.StatusOK {
			t.Fatalf("scope=%s = %d, want 200 (%s)", scope, code, raw)
		}
		if got := sortedNames(names); !reflect.DeepEqual(got, want) {
			t.Fatalf("scope=%s names = %v, want %v", scope, got, want)
		}
	}
}

func TestListAPIKeysByScopeAdminImpliedNotStored(t *testing.T) {
	srv, l, _ := setupAPIKeyScopeQueue(t)
	// The admin key stores only admin:keys, yet must appear under
	// write:transfer and read:ledger — effective, not stored.
	for _, k := range l.ListAPIKeys() {
		if k.Name == "admin" && !reflect.DeepEqual(k.Scopes, []string{ledger.ScopeAdminKeys}) {
			t.Fatalf("admin stored scopes = %v, want [admin:keys] only", k.Scopes)
		}
	}
	for _, scope := range []string{"write:transfer", "read:ledger"} {
		_, names, _ := getAPIKeyList(t, srv.URL+"/api-keys?scope="+scope)
		found := false
		for _, n := range names {
			if n == "admin" {
				found = true
			}
		}
		if !found {
			t.Fatalf("scope=%s names = %v, want admin included by implication", scope, names)
		}
	}
	// Conversely a read-only key must not appear under admin:keys.
	_, names, _ := getAPIKeyList(t, srv.URL+"/api-keys?scope=admin:keys")
	if !reflect.DeepEqual(names, []string{"admin"}) {
		t.Fatalf("scope=admin:keys names = %v, want [admin]", names)
	}
}

func TestListAPIKeysByScopeStatusIntersection(t *testing.T) {
	srv, _, _ := setupAPIKeyScopeQueue(t)
	code, names, _ := getAPIKeyList(t, srv.URL+"/api-keys?status=active&scope=write:transfer")
	if code != http.StatusOK {
		t.Fatalf("active+write:transfer = %d, want 200", code)
	}
	if got, want := sortedNames(names), []string{"admin", "transfer-only", "writer"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("active+write:transfer names = %v, want %v", got, want)
	}
	_, names, _ = getAPIKeyList(t, srv.URL+"/api-keys?status=revoked&scope=write:transfer")
	if !reflect.DeepEqual(names, []string{"revoked-writer"}) {
		t.Fatalf("revoked+write:transfer names = %v, want [revoked-writer]", names)
	}
	// Intersection with no match is [], never null.
	_, names, raw := getAPIKeyList(t, srv.URL+"/api-keys?status=revoked&scope=admin:keys")
	if len(names) != 0 || !strings.Contains(raw, `"keys":[]`) {
		t.Fatalf("revoked+admin:keys = %s, want empty array", raw)
	}
}

func TestListAPIKeysByScopeInvalidIs400(t *testing.T) {
	srv, _, _ := setupAPIKeyScopeQueue(t)
	for _, scope := range []string{"bogus", "WRITE:TRANSFER", "write", "admin", "read:ledger,write:transfer"} {
		code, _, raw := getAPIKeyList(t, srv.URL+"/api-keys?scope="+scope)
		if code != http.StatusBadRequest {
			t.Fatalf("scope=%s = %d, want 400 (%s)", scope, code, raw)
		}
		if !strings.Contains(raw, "invalid API key scope") {
			t.Fatalf("scope=%s error %q does not name the scope error", scope, raw)
		}
	}
}

func TestListAPIKeysStatusErrorPrecedesScopeError(t *testing.T) {
	srv, _, _ := setupAPIKeyScopeQueue(t)
	code, _, raw := getAPIKeyList(t, srv.URL+"/api-keys?status=bogus&scope=bogus")
	if code != http.StatusBadRequest {
		t.Fatalf("both invalid = %d, want 400 (%s)", code, raw)
	}
	if !strings.Contains(raw, "want active, revoked, or expired") {
		t.Fatalf("both-invalid error %q, want the status error first", raw)
	}
}

func TestListAPIKeysByScopeNoMatchEmptyNotNull(t *testing.T) {
	l := ledger.New()
	if _, _, err := l.CreateAPIKey("only-reader", []string{ledger.ScopeReadLedger}, time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newServer(l).handler())
	t.Cleanup(srv.Close)
	code, names, raw := getAPIKeyList(t, srv.URL+"/api-keys?scope=write:transfer")
	if code != http.StatusOK {
		t.Fatalf("scope=write:transfer = %d, want 200", code)
	}
	if len(names) != 0 || !strings.Contains(raw, `"keys":[]`) {
		t.Fatalf("no-match body = %s, want empty array, never null", raw)
	}
}

func TestListAPIKeysByScopePreservesOrder(t *testing.T) {
	srv, _, _ := setupAPIKeyScopeQueue(t)
	_, all, _ := getAPIKeyList(t, srv.URL+"/api-keys")
	for _, scope := range []string{"read:ledger", "write:transfer", "admin:audit"} {
		_, filtered, _ := getAPIKeyList(t, srv.URL+"/api-keys?scope="+scope)
		i := 0
		for _, name := range all {
			if i < len(filtered) && filtered[i] == name {
				i++
			}
		}
		if i != len(filtered) {
			t.Fatalf("scope=%s order %v is not a subsequence of full order %v", scope, filtered, all)
		}
	}
}

func TestListAPIKeysByScopeNoSecretMaterial(t *testing.T) {
	srv, _, secrets := setupAPIKeyScopeQueue(t)
	for _, suffix := range []string{"?scope=write:transfer", "?scope=admin:keys", "?status=active&scope=read:ledger"} {
		_, _, raw := getAPIKeyList(t, srv.URL+"/api-keys"+suffix)
		if strings.Contains(raw, "lak_") {
			t.Fatalf("GET /api-keys%s leaks a secret prefix: %s", suffix, raw)
		}
		for _, presented := range secrets {
			if strings.Contains(raw, presented) {
				t.Fatalf("GET /api-keys%s leaks a presented secret", suffix)
			}
		}
	}
}

func TestListAPIKeysByScopeLedgerSentinel(t *testing.T) {
	_, l, _ := setupAPIKeyScopeQueue(t)
	for _, scope := range []string{"", "bogus", "ADMIN:KEYS", " admin:keys"} {
		if _, err := l.ListAPIKeysByScope(scope); !errors.Is(err, ledger.ErrInvalidAPIKeyScope) {
			t.Errorf("ListAPIKeysByScope(%q) err = %v, want ErrInvalidAPIKeyScope", scope, err)
		}
	}
	keys, err := l.ListAPIKeysByScope(ledger.ScopeAdminKeys)
	if err != nil {
		t.Fatal(err)
	}
	if keys == nil || len(keys) != 1 || keys[0].Name != "admin" {
		t.Fatalf("admin:keys keys = %v, want [admin]", keys)
	}
	// Never-nil on a valid scope with no holders.
	empty := ledger.New()
	keys, err = empty.ListAPIKeysByScope(ledger.ScopeWriteTransfer)
	if err != nil {
		t.Fatal(err)
	}
	if keys == nil || len(keys) != 0 {
		t.Fatalf("empty-ledger keys = %v, want non-nil empty", keys)
	}
}
