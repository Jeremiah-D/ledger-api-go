package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedBalanceWatchListServer configures four watches through the
// ledger API: a high-only alpha/USD watch, a high-only cust-123/EUR
// watch, a low-only cust-123/USD watch, and a two-sided treasury/USD
// watch. (account, currency) order is alpha/USD, cust-123/EUR,
// cust-123/USD, treasury/USD.
func seedBalanceWatchListServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	al, err := ledger.NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(ledger.WithAuditLog(al))
	low := func(v int64) *int64 { return &v }
	high := func(v int64) *int64 { return &v }
	for _, tc := range []struct {
		account  ledger.AccountID
		currency string
		cfg      ledger.BalanceWatchConfig
	}{
		{"cust-123", "USD", ledger.BalanceWatchConfig{LowCents: low(50_000)}},
		{"treasury", "USD", ledger.BalanceWatchConfig{LowCents: low(100_000), HighCents: high(10_000_000)}},
		{"cust-123", "EUR", ledger.BalanceWatchConfig{HighCents: high(90_000)}},
		{"alpha", "USD", ledger.BalanceWatchConfig{HighCents: high(5_000)}},
	} {
		if err := l.SetBalanceWatch(tc.account, tc.currency, tc.cfg); err != nil {
			t.Fatalf("SetBalanceWatch %s/%s: %v", tc.account, tc.currency, err)
		}
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func balanceWatchListRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["watches"].([]any)
	if !ok {
		t.Fatalf("watches = %v, want a JSON array", body["watches"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func requireBalanceWatchKeys(t *testing.T, url string, want ...string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %v)", url, code, body)
	}
	rows := balanceWatchListRows(t, body)
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		got = append(got, row["account"].(string)+"/"+row["currency"].(string))
	}
	if len(got) != len(want) {
		t.Fatalf("GET %s keys = %v, want %v", url, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("GET %s keys = %v, want %v", url, got, want)
		}
	}
	return rows
}

func TestHTTPListBalanceWatchesEmpty(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	t.Cleanup(srv.Close)
	code, body := getJSON(t, srv.URL+"/balance-watches")
	if code != http.StatusOK {
		t.Fatalf("GET /balance-watches status = %d, want 200 (body %v)", code, body)
	}
	if rows := balanceWatchListRows(t, body); len(rows) != 0 {
		t.Errorf("GET /balance-watches rows = %v, want []", rows)
	}
}

func TestHTTPListBalanceWatchesSorted(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	rows := requireBalanceWatchKeys(t, url+"/balance-watches",
		"alpha/USD", "cust-123/EUR", "cust-123/USD", "treasury/USD")
	treasury := rows[3]
	if treasury["low_cents"] != float64(100_000) || treasury["high_cents"] != float64(10_000_000) {
		t.Errorf("treasury row = %v, want low_cents 100000 and high_cents 10000000", treasury)
	}
}

func TestHTTPListBalanceWatchesAccountFilter(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	requireBalanceWatchKeys(t, url+"/balance-watches?account=cust-123",
		"cust-123/EUR", "cust-123/USD")
}

func TestHTTPListBalanceWatchesCurrencyFilter(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	requireBalanceWatchKeys(t, url+"/balance-watches?currency=USD",
		"alpha/USD", "cust-123/USD", "treasury/USD")
}

func TestHTTPListBalanceWatchesBothFiltersIntersect(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	requireBalanceWatchKeys(t, url+"/balance-watches?account=cust-123&currency=USD",
		"cust-123/USD")
	requireBalanceWatchKeys(t, url+"/balance-watches?account=alpha&currency=EUR")
}

func TestHTTPListBalanceWatchesUnknownFiltersEmpty(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	requireBalanceWatchKeys(t, url+"/balance-watches?account=no-such-account")
	requireBalanceWatchKeys(t, url+"/balance-watches?currency=JPY")
}

func TestHTTPListBalanceWatchesWhitespaceMeansNoFilter(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	requireBalanceWatchKeys(t, url+"/balance-watches?account=%20%20&currency=%20",
		"alpha/USD", "cust-123/EUR", "cust-123/USD", "treasury/USD")
	// Surrounding whitespace is trimmed before the exact match.
	requireBalanceWatchKeys(t, url+"/balance-watches?account=%20cust-123%20&currency=%20USD%20",
		"cust-123/USD")
}

func TestHTTPListBalanceWatchesSingleSideOmitsUnset(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	rows := requireBalanceWatchKeys(t, url+"/balance-watches?account=cust-123&currency=USD",
		"cust-123/USD")
	if rows[0]["low_cents"] != float64(50_000) {
		t.Errorf("cust-123/USD row = %v, want low_cents 50000", rows[0])
	}
	if _, ok := rows[0]["high_cents"]; ok {
		t.Errorf("cust-123/USD row = %v, want high_cents absent", rows[0])
	}
	rows = requireBalanceWatchKeys(t, url+"/balance-watches?account=alpha", "alpha/USD")
	if rows[0]["high_cents"] != float64(5_000) {
		t.Errorf("alpha/USD row = %v, want high_cents 5000", rows[0])
	}
	if _, ok := rows[0]["low_cents"]; ok {
		t.Errorf("alpha/USD row = %v, want low_cents absent", rows[0])
	}
}

// The inventory is read-only: no audit event lands and the ledger
// version does not move.
func TestHTTPListBalanceWatchesReadOnly(t *testing.T) {
	l, url := seedBalanceWatchListServer(t)
	writtenBefore, _, _ := l.AuditStats()
	versionBefore := l.Version()
	requireBalanceWatchKeys(t, url+"/balance-watches",
		"alpha/USD", "cust-123/EUR", "cust-123/USD", "treasury/USD")
	writtenAfter, _, _ := l.AuditStats()
	if writtenAfter != writtenBefore {
		t.Errorf("audit written = %d -> %d, want unchanged", writtenBefore, writtenAfter)
	}
	if l.Version() != versionBefore {
		t.Errorf("version = %d -> %d, want unchanged", versionBefore, l.Version())
	}
}

func TestHTTPListBalanceWatchesMethodNotAllowed(t *testing.T) {
	_, url := seedBalanceWatchListServer(t)
	resp, err := http.Post(url+"/balance-watches", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /balance-watches: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /balance-watches status = %d, want 405", resp.StatusCode)
	}
}
