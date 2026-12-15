package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// setupAPIKeyStatusQueue seeds keys in all three effective lifecycle
// states (LG-547). Expected partition:
//
//	active:  active-a (no expiry), active-b (future expiry)
//	expired: expired-only (past expiry, never revoked)
//	revoked: revoked-only, revoked-expired (revoked AND past expiry —
//	         revocation wins, so it must not also read as expired)
func setupAPIKeyStatusQueue(t *testing.T) (*httptest.Server, *ledger.Ledger, []string) {
	t.Helper()
	l := ledger.New()
	var secrets []string
	mint := func(name string, expiresAt time.Time) *ledger.APIKey {
		t.Helper()
		k, presented, err := l.CreateAPIKey(name, []string{ledger.ScopeReadLedger}, expiresAt, 0)
		if err != nil {
			t.Fatalf("CreateAPIKey %s: %v", name, err)
		}
		secrets = append(secrets, presented)
		return k
	}
	now := time.Now()
	mint("active-a", time.Time{})
	mint("active-b", now.Add(time.Hour))
	mint("expired-only", now.Add(60*time.Millisecond))
	revokedOnly := mint("revoked-only", time.Time{})
	revokedExpired := mint("revoked-expired", now.Add(60*time.Millisecond))
	for _, k := range []*ledger.APIKey{revokedOnly, revokedExpired} {
		if _, err := l.RevokeAPIKey(k.ID); err != nil {
			t.Fatalf("RevokeAPIKey %s: %v", k.Name, err)
		}
	}
	// Let the short expiries lapse so the lazy predicate flips them.
	time.Sleep(150 * time.Millisecond)
	srv := httptest.NewServer(newServer(l).handler())
	t.Cleanup(srv.Close)
	return srv, l, secrets
}

func getAPIKeyList(t *testing.T, url string) (int, []string, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	var body struct {
		Keys []struct {
			Name string `json:"name"`
		} `json:"keys"`
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode %s: %v (%s)", url, err, raw)
		}
	}
	names := make([]string, 0, len(body.Keys))
	for _, k := range body.Keys {
		names = append(names, k.Name)
	}
	return resp.StatusCode, names, string(raw)
}

func sortedNames(names []string) []string {
	out := append([]string(nil), names...)
	sort.Strings(out)
	return out
}

func TestListAPIKeysNoStatusListsAll(t *testing.T) {
	srv, _, _ := setupAPIKeyStatusQueue(t)
	want := []string{"active-a", "active-b", "expired-only", "revoked-expired", "revoked-only"}
	for _, suffix := range []string{"", "?status=", "?status=%20%20"} {
		code, names, _ := getAPIKeyList(t, srv.URL+"/api-keys"+suffix)
		if code != http.StatusOK {
			t.Fatalf("GET /api-keys%s = %d, want 200", suffix, code)
		}
		if got := sortedNames(names); !reflect.DeepEqual(got, want) {
			t.Fatalf("GET /api-keys%s names = %v, want %v", suffix, got, want)
		}
	}
}

func TestListAPIKeysByStatusActive(t *testing.T) {
	srv, _, _ := setupAPIKeyStatusQueue(t)
	code, names, _ := getAPIKeyList(t, srv.URL+"/api-keys?status=active")
	if code != http.StatusOK {
		t.Fatalf("status=active = %d, want 200", code)
	}
	if got, want := sortedNames(names), []string{"active-a", "active-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("active names = %v, want %v", got, want)
	}
}

func TestListAPIKeysByStatusExpiredExcludesRevoked(t *testing.T) {
	srv, _, _ := setupAPIKeyStatusQueue(t)
	code, names, _ := getAPIKeyList(t, srv.URL+"/api-keys?status=expired")
	if code != http.StatusOK {
		t.Fatalf("status=expired = %d, want 200", code)
	}
	// revoked-expired is past expiry too, but revocation wins: it
	// must not appear here.
	if want := []string{"expired-only"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("expired names = %v, want %v", names, want)
	}
}

func TestListAPIKeysByStatusRevoked(t *testing.T) {
	srv, _, _ := setupAPIKeyStatusQueue(t)
	code, names, _ := getAPIKeyList(t, srv.URL+"/api-keys?status=revoked")
	if code != http.StatusOK {
		t.Fatalf("status=revoked = %d, want 200", code)
	}
	if got, want := sortedNames(names), []string{"revoked-expired", "revoked-only"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("revoked names = %v, want %v", got, want)
	}
}

func TestListAPIKeysByStatusInvalidIs400(t *testing.T) {
	srv, _, _ := setupAPIKeyStatusQueue(t)
	for _, status := range []string{"bogus", "Active", "ACTIVE", "disabled"} {
		code, _, raw := getAPIKeyList(t, srv.URL+"/api-keys?status="+status)
		if code != http.StatusBadRequest {
			t.Fatalf("status=%s = %d, want 400 (%s)", status, code, raw)
		}
		if !strings.Contains(raw, "want active, revoked, or expired") {
			t.Fatalf("status=%s error %q does not name the enum", status, raw)
		}
	}
}

func TestListAPIKeysByStatusNoMatchEmptyNotNull(t *testing.T) {
	l := ledger.New()
	if _, _, err := l.CreateAPIKey("only-active", []string{ledger.ScopeReadLedger}, time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newServer(l).handler())
	t.Cleanup(srv.Close)
	code, names, raw := getAPIKeyList(t, srv.URL+"/api-keys?status=revoked")
	if code != http.StatusOK {
		t.Fatalf("status=revoked = %d, want 200", code)
	}
	if len(names) != 0 {
		t.Fatalf("revoked names = %v, want none", names)
	}
	if !strings.Contains(raw, `"keys":[]`) {
		t.Fatalf("no-match body = %s, want empty array, never null", raw)
	}
}

func TestListAPIKeysByStatusPreservesOrder(t *testing.T) {
	srv, _, _ := setupAPIKeyStatusQueue(t)
	_, all, _ := getAPIKeyList(t, srv.URL+"/api-keys")
	for _, status := range []string{"active", "revoked", "expired"} {
		_, filtered, _ := getAPIKeyList(t, srv.URL+"/api-keys?status="+status)
		// The filtered list must be a subsequence of the full list:
		// filtering adds a predicate, never a re-sort.
		i := 0
		for _, name := range all {
			if i < len(filtered) && filtered[i] == name {
				i++
			}
		}
		if i != len(filtered) {
			t.Fatalf("status=%s order %v is not a subsequence of full order %v", status, filtered, all)
		}
	}
}

func TestListAPIKeysByStatusNoSecretMaterial(t *testing.T) {
	srv, _, secrets := setupAPIKeyStatusQueue(t)
	for _, suffix := range []string{"", "?status=active", "?status=revoked", "?status=expired"} {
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

func TestListAPIKeysByStatusLedgerSentinel(t *testing.T) {
	_, l, _ := setupAPIKeyStatusQueue(t)
	for _, status := range []string{"", "bogus", "ACTIVE", " active"} {
		if _, err := l.ListAPIKeysByStatus(status); !errors.Is(err, ledger.ErrInvalidAPIKeyStatus) {
			t.Errorf("ListAPIKeysByStatus(%q) err = %v, want ErrInvalidAPIKeyStatus", status, err)
		}
	}
	keys, err := l.ListAPIKeysByStatus("expired")
	if err != nil {
		t.Fatal(err)
	}
	if keys == nil || len(keys) != 1 || keys[0].Name != "expired-only" {
		t.Fatalf("expired keys = %v, want [expired-only]", keys)
	}
}
