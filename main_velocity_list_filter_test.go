package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// LG-540: GET /velocity-limits ?account= / ?currency= filters.
// Queue: alpha EUR, alpha USD, bravo USD.

func setupVelocityListQueue(t *testing.T) *httptest.Server {
	t.Helper()
	srv := seedHTTPServer(t)
	t.Cleanup(srv.Close)
	for _, body := range []string{
		`{"account":"alpha","currency":"EUR","window":"1h","max_count":5,"max_amount_cents":1000}`,
		`{"account":"alpha","currency":"USD","window":"1h","max_count":6,"max_amount_cents":2000}`,
		`{"account":"bravo","currency":"USD","window":"1h","max_count":7,"max_amount_cents":3000}`,
	} {
		code, _, resp := doJSON(t, http.MethodPut, srv.URL+"/velocity-limits", body)
		if code != http.StatusOK {
			t.Fatalf("PUT %s: status = %d (%v)", body, code, resp)
		}
	}
	return srv
}

func listVelocityQuery(t *testing.T, srv *httptest.Server, query string) (int, []any) {
	t.Helper()
	code, _, body := doJSON(t, http.MethodGet, srv.URL+"/velocity-limits"+query, "")
	rows, ok := body["velocity_limits"].([]any)
	if !ok {
		t.Fatalf("GET %s: velocity_limits = %v, want array (not null)", query, body["velocity_limits"])
	}
	return code, rows
}

func TestVelocityListFilterByAccount(t *testing.T) {
	srv := setupVelocityListQueue(t)
	code, rows := listVelocityQuery(t, srv, "?account=alpha")
	if code != http.StatusOK || len(rows) != 2 {
		t.Fatalf("account=alpha: code = %d, rows = %v, want 200 with two rows", code, rows)
	}
	for i, want := range []string{"EUR", "USD"} {
		row := rows[i].(map[string]any)
		if row["account"] != "alpha" || row["currency"] != want {
			t.Errorf("row %d = %v, want alpha/%s", i, row, want)
		}
	}
}

func TestVelocityListFilterByCurrency(t *testing.T) {
	srv := setupVelocityListQueue(t)
	code, rows := listVelocityQuery(t, srv, "?currency=USD")
	if code != http.StatusOK || len(rows) != 2 {
		t.Fatalf("currency=USD: code = %d, rows = %v, want 200 with two rows", code, rows)
	}
	for i, want := range []string{"alpha", "bravo"} {
		row := rows[i].(map[string]any)
		if row["account"] != want || row["currency"] != "USD" {
			t.Errorf("row %d = %v, want %s/USD", i, row, want)
		}
	}
}

func TestVelocityListFilterIntersection(t *testing.T) {
	srv := setupVelocityListQueue(t)
	code, rows := listVelocityQuery(t, srv, "?account=alpha&currency=USD")
	if code != http.StatusOK || len(rows) != 1 {
		t.Fatalf("alpha+USD: code = %d, rows = %v, want one row", code, rows)
	}
	row := rows[0].(map[string]any)
	if row["account"] != "alpha" || row["currency"] != "USD" || row["max_count"] != float64(6) {
		t.Errorf("row = %v, want alpha/USD max_count 6", row)
	}
	// bravo has no EUR row: empty intersection, not an error.
	code, rows = listVelocityQuery(t, srv, "?account=bravo&currency=EUR")
	if code != http.StatusOK || len(rows) != 0 {
		t.Errorf("bravo+EUR: code = %d, rows = %v, want 200 []", code, rows)
	}
}

func TestVelocityListFilterEmptyValuesFullList(t *testing.T) {
	srv := setupVelocityListQueue(t)
	for _, q := range []string{"", "?account=", "?currency=", "?account=%20%20&currency=%20"} {
		code, rows := listVelocityQuery(t, srv, q)
		if code != http.StatusOK || len(rows) != 3 {
			t.Errorf("query %q: code = %d, rows = %d, want 200 with three rows", q, code, len(rows))
		}
	}
}

func TestVelocityListFilterUnknownAccountEmpty(t *testing.T) {
	srv := setupVelocityListQueue(t)
	code, rows := listVelocityQuery(t, srv, "?account=nobody")
	if code != http.StatusOK || len(rows) != 0 {
		t.Errorf("account=nobody: code = %d, rows = %v, want 200 []", code, rows)
	}
}

func TestVelocityListFilterLowercaseCurrencyEmpty(t *testing.T) {
	srv := setupVelocityListQueue(t)
	code, rows := listVelocityQuery(t, srv, "?currency=usd")
	if code != http.StatusOK || len(rows) != 0 {
		t.Errorf("currency=usd: code = %d, rows = %v, want 200 [] (no normalization)", code, rows)
	}
}

func TestVelocityListFilterAfterClear(t *testing.T) {
	srv := setupVelocityListQueue(t)
	code, _, _ := doJSON(t, http.MethodDelete, srv.URL+"/velocity-limits?account=alpha&currency=USD", "")
	if code != http.StatusOK {
		t.Fatalf("DELETE: status = %d", code)
	}
	code, rows := listVelocityQuery(t, srv, "?account=alpha")
	if code != http.StatusOK || len(rows) != 1 || rows[0].(map[string]any)["currency"] != "EUR" {
		t.Errorf("after clear account=alpha: code = %d, rows = %v, want only alpha/EUR", code, rows)
	}
	code, rows = listVelocityQuery(t, srv, "?currency=USD")
	if code != http.StatusOK || len(rows) != 1 || rows[0].(map[string]any)["account"] != "bravo" {
		t.Errorf("after clear currency=USD: code = %d, rows = %v, want only bravo/USD", code, rows)
	}
}

func TestVelocityLimitsByAccountCurrencyEmptyNonNil(t *testing.T) {
	l := ledger.New()
	if got := l.VelocityLimitsByAccount("alpha"); got == nil || len(got) != 0 {
		t.Errorf("VelocityLimitsByAccount on empty = %v, want non-nil empty", got)
	}
	if got := l.VelocityLimitsByCurrency("USD"); got == nil || len(got) != 0 {
		t.Errorf("VelocityLimitsByCurrency on empty = %v, want non-nil empty", got)
	}
}
