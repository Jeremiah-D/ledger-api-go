package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func seedReviewDelegationsServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func reviewDelegationRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["review_delegations"].([]any)
	if !ok {
		t.Fatalf("review_delegations = %v, want a JSON array", body["review_delegations"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func grantDelegation(t *testing.T, l *ledger.Ledger, principal, scope, reviewID, delegatee string, expiresAt time.Time) {
	t.Helper()
	ctx := ledger.ContextWithActor(context.Background(), principal)
	if _, err := l.DelegateVoteCtx(ctx, scope, reviewID, delegatee, expiresAt); err != nil {
		t.Fatalf("DelegateVote %s %s->%s: %v", scope, principal, delegatee, err)
	}
}

// seedThreeReviewDelegations grants out of sorted order:
// alice->bob (quorum), dave->bob (chain), alice->carol
// (review, scoped to rev-1, expiring).
func seedThreeReviewDelegations(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	grantDelegation(t, l, "alice", ledger.DelegationScopeQuorum, "", "bob", time.Time{})
	grantDelegation(t, l, "dave", ledger.DelegationScopeChain, "", "bob", time.Time{})
	grantDelegation(t, l, "alice", ledger.DelegationScopeReview, "rev-1", "carol", time.Now().Add(time.Hour))
	if got := len(l.ReviewDelegations()); got != 3 {
		t.Fatalf("seeded delegations = %d, want 3", got)
	}
}

func TestHTTPListReviewDelegationsEmpty(t *testing.T) {
	_, url := seedReviewDelegationsServer(t)
	code, body := getJSON(t, url+"/review-delegations")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {review_delegations}", body)
	}
	if rows := reviewDelegationRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListReviewDelegationsSortedWithFields(t *testing.T) {
	l, url := seedReviewDelegationsServer(t)
	seedThreeReviewDelegations(t, l)
	code, body := getJSON(t, url+"/review-delegations")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := reviewDelegationRows(t, body)
	want := []struct{ scope, principal, delegatee string }{
		{"chain", "dave", "bob"},
		{"quorum", "alice", "bob"},
		{"review", "alice", "carol"},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %v, want %d rows", rows, len(want))
	}
	for i, w := range want {
		if rows[i]["scope"] != w.scope || rows[i]["principal"] != w.principal || rows[i]["delegatee"] != w.delegatee {
			t.Errorf("row %d = %v, want %s %s->%s", i, rows[i], w.scope, w.principal, w.delegatee)
		}
		if rows[i]["granted_at"] == nil || rows[i]["granted_at"] == "" {
			t.Errorf("row %d missing granted_at: %v", i, rows[i])
		}
	}
	if rows[2]["review_id"] != "rev-1" || rows[2]["expires_at"] == nil {
		t.Errorf("review row = %v, want review_id rev-1 with expires_at", rows[2])
	}
	if _, ok := rows[0]["review_id"]; ok {
		t.Errorf("unscoped row carries review_id: %v", rows[0])
	}
}

func TestHTTPListReviewDelegationsFilters(t *testing.T) {
	l, url := seedReviewDelegationsServer(t)
	seedThreeReviewDelegations(t, l)
	cases := []struct {
		query string
		want  int
	}{
		{"?scope=quorum", 1},
		{"?scope=QUORUM", 1},
		{"?principal=alice", 2},
		{"?delegatee=bob", 2},
		{"?principal=alice&delegatee=bob", 1},
		{"?scope=review&principal=dave", 0},
		{"?principal=nobody", 0},
	}
	for _, c := range cases {
		code, body := getJSON(t, url+"/review-delegations"+c.query)
		if code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200 (body=%v)", c.query, code, body)
		}
		if rows := reviewDelegationRows(t, body); len(rows) != c.want {
			t.Errorf("%s rows = %d, want %d", c.query, len(rows), c.want)
		}
	}
	code, _ := getJSON(t, url+"/review-delegations?scope=board")
	if code != http.StatusBadRequest {
		t.Errorf("invalid scope status = %d, want 400", code)
	}
}

func TestHTTPListReviewDelegationsRevokedHiddenExpiredListed(t *testing.T) {
	l, url := seedReviewDelegationsServer(t)
	grantDelegation(t, l, "alice", ledger.DelegationScopeQuorum, "", "bob", time.Time{})
	grantDelegation(t, l, "alice", ledger.DelegationScopeQuorum, "", "carol", time.Now().Add(30*time.Millisecond))
	ctx := ledger.ContextWithActor(context.Background(), "alice")
	if ok, err := l.RevokeDelegationCtx(ctx, ledger.DelegationScopeQuorum, "", "bob"); err != nil || !ok {
		t.Fatalf("RevokeDelegation = %v, %v; want true, nil", ok, err)
	}
	// Wait past carol's expiry: lazy expiry keeps her listed
	// until revoked, while bob's revoked grant never appears.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ds := l.ReviewDelegations()
		if len(ds) == 1 && !ds[0].ExpiresAt.IsZero() && time.Now().After(ds[0].ExpiresAt) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	code, body := getJSON(t, url+"/review-delegations")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := reviewDelegationRows(t, body)
	if len(rows) != 1 || rows[0]["delegatee"] != "carol" {
		t.Errorf("rows = %v, want only the expired-but-unrevoked carol delegation", rows)
	}
	// Pure read: listing changed nothing.
	if got := len(l.ReviewDelegations()); got != 1 {
		t.Errorf("delegations after list = %d, want 1", got)
	}
}
