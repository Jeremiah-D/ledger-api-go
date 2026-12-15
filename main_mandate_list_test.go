package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// LG-541: GET /mandates list with ?status= / ?payer= / ?payee= /
// ?currency= filters. Queue (ID order):
//
//	m-a cust  -> merchant USD active
//	m-b cust  -> gym      EUR active
//	m-c alice -> merchant USD suspended
//	m-d bob   -> merchant USD cancelled
//	m-e cust  -> merchant USD stored active, ValidUntil past (lazy expired)

func setupMandateListQueue(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	// Fund cust so the debit-unaffected test can pull under m-a.
	code, _ := postJSON(t, srv.URL+"/entries", `{"debit_account":"cust","credit_account":"bank","amount_cents":100000,"currency":"USD"}`)
	if code != http.StatusCreated {
		t.Fatalf("seed fund status = %d, want 201", code)
	}
	now := time.Now().UTC()
	for _, m := range []ledger.Mandate{
		{ID: "m-a", Payer: "cust", Payee: "merchant", MaxAmountCents: 5000, Currency: "USD", Frequency: ledger.MandateFrequencyPerDay, ValidFrom: now.Add(-time.Hour), ValidUntil: now.Add(24 * time.Hour)},
		{ID: "m-b", Payer: "cust", Payee: "gym", MaxAmountCents: 3000, Currency: "EUR", Frequency: ledger.MandateFrequencyPerMonth, ValidFrom: now.Add(-time.Hour), ValidUntil: now.Add(24 * time.Hour)},
		{ID: "m-c", Payer: "alice", Payee: "merchant", MaxAmountCents: 2000, Currency: "USD", Frequency: ledger.MandateFrequencyPerWeek, ValidFrom: now.Add(-time.Hour), ValidUntil: now.Add(24 * time.Hour)},
		{ID: "m-d", Payer: "bob", Payee: "merchant", MaxAmountCents: 2000, Currency: "USD", Frequency: ledger.MandateFrequencyPerWeek, ValidFrom: now.Add(-time.Hour), ValidUntil: now.Add(24 * time.Hour)},
		{ID: "m-e", Payer: "cust", Payee: "merchant", MaxAmountCents: 1000, Currency: "USD", Frequency: ledger.MandateFrequencyPerDay, ValidFrom: now.Add(-48 * time.Hour), ValidUntil: now.Add(-time.Hour)},
	} {
		if _, err := l.CreateMandate(m); err != nil {
			t.Fatalf("CreateMandate %s: %v", m.ID, err)
		}
	}
	if _, err := l.SuspendMandate("m-c"); err != nil {
		t.Fatalf("SuspendMandate m-c: %v", err)
	}
	if _, err := l.CancelMandate("m-d"); err != nil {
		t.Fatalf("CancelMandate m-d: %v", err)
	}
	return srv, l
}

func listMandatesQuery(t *testing.T, srv *httptest.Server, query string) (int, []any) {
	t.Helper()
	code, body := getJSON(t, srv.URL+"/mandates"+query)
	rows, ok := body["mandates"].([]any)
	if !ok {
		t.Fatalf("GET %s: mandates = %v, want array (not null)", query, body["mandates"])
	}
	return code, rows
}

func mandateRowIDs(rows []any) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.(map[string]any)["id"].(string))
	}
	return ids
}

func wantMandateIDs(t *testing.T, query string, code int, rows []any, want ...string) {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("GET %s: code = %d, want 200", query, code)
	}
	got := mandateRowIDs(rows)
	if len(got) != len(want) {
		t.Fatalf("GET %s: ids = %v, want %v", query, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("GET %s: ids = %v, want %v", query, got, want)
		}
	}
}

func TestMandateListEmpty(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	t.Cleanup(srv.Close)
	code, rows := listMandatesQuery(t, srv, "")
	wantMandateIDs(t, "", code, rows)
}

func TestMandateListFullIDOrderEffectiveStatus(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	code, rows := listMandatesQuery(t, srv, "")
	wantMandateIDs(t, "", code, rows, "m-a", "m-b", "m-c", "m-d", "m-e")
	for i, want := range []string{"active", "active", "suspended", "cancelled", "expired"} {
		if got := rows[i].(map[string]any)["status"]; got != want {
			t.Errorf("row %d status = %v, want %s (effective status)", i, got, want)
		}
	}
	// Empty / whitespace-only filter values mean no filter.
	for _, q := range []string{"?status=", "?payer=%20&payee=&currency=%20%20"} {
		code, rows := listMandatesQuery(t, srv, q)
		wantMandateIDs(t, q, code, rows, "m-a", "m-b", "m-c", "m-d", "m-e")
	}
}

func TestMandateListFilterByStatus(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	code, rows := listMandatesQuery(t, srv, "?status=active")
	wantMandateIDs(t, "?status=active", code, rows, "m-a", "m-b")
}

func TestMandateListFilterByPayer(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	code, rows := listMandatesQuery(t, srv, "?payer=cust")
	wantMandateIDs(t, "?payer=cust", code, rows, "m-a", "m-b", "m-e")
}

func TestMandateListFilterByPayee(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	code, rows := listMandatesQuery(t, srv, "?payee=merchant")
	wantMandateIDs(t, "?payee=merchant", code, rows, "m-a", "m-c", "m-d", "m-e")
}

func TestMandateListFilterByCurrency(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	code, rows := listMandatesQuery(t, srv, "?currency=EUR")
	wantMandateIDs(t, "?currency=EUR", code, rows, "m-b")
	code, rows = listMandatesQuery(t, srv, "?currency=USD")
	wantMandateIDs(t, "?currency=USD", code, rows, "m-a", "m-c", "m-d", "m-e")
}

func TestMandateListLazyExpiredMatchesExpiredNotActive(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	// m-e is stored active but past ValidUntil and never swept: the
	// status filter runs over effective statuses.
	code, rows := listMandatesQuery(t, srv, "?status=expired")
	wantMandateIDs(t, "?status=expired", code, rows, "m-e")
	code, rows = listMandatesQuery(t, srv, "?status=active")
	for _, id := range mandateRowIDs(rows) {
		if id == "m-e" {
			t.Errorf("status=active includes lazy-expired m-e: %v", mandateRowIDs(rows))
		}
	}
}

func TestMandateListSuspendedCancelledFilters(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	code, rows := listMandatesQuery(t, srv, "?status=suspended")
	wantMandateIDs(t, "?status=suspended", code, rows, "m-c")
	code, rows = listMandatesQuery(t, srv, "?status=cancelled")
	wantMandateIDs(t, "?status=cancelled", code, rows, "m-d")
}

func TestMandateListIntersection(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	code, rows := listMandatesQuery(t, srv, "?payer=cust&currency=USD")
	wantMandateIDs(t, "?payer=cust&currency=USD", code, rows, "m-a", "m-e")
	code, rows = listMandatesQuery(t, srv, "?status=active&payer=cust&payee=merchant&currency=USD")
	wantMandateIDs(t, "all four filters", code, rows, "m-a")
	// alice has no EUR mandate: empty intersection, not an error.
	code, rows = listMandatesQuery(t, srv, "?payer=alice&currency=EUR")
	wantMandateIDs(t, "?payer=alice&currency=EUR", code, rows)
}

func TestMandateListUnknownPayerPayeeCurrencyEmpty(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	for _, q := range []string{"?payer=nobody", "?payee=nobody", "?currency=GBP"} {
		code, rows := listMandatesQuery(t, srv, q)
		wantMandateIDs(t, q, code, rows)
	}
}

func TestMandateListInvalidStatus400(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	for _, q := range []string{"?status=bogus", "?status=ACTIVE", "?status=pending&payer=cust"} {
		code, body := getJSON(t, srv.URL+"/mandates"+q)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s: code = %d, want 400", q, code)
		}
		msg, _ := body["error"].(string)
		for _, want := range []string{"active", "suspended", "cancelled", "expired"} {
			if !strings.Contains(msg, want) {
				t.Errorf("GET %s: error = %q, want it to name %q", q, msg, want)
			}
		}
	}
}

func TestMandateListLowercaseCurrencyEmpty(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	code, rows := listMandatesQuery(t, srv, "?currency=usd")
	wantMandateIDs(t, "?currency=usd", code, rows)
	// Payer/payee matching is case-sensitive too.
	code, rows = listMandatesQuery(t, srv, "?payer=CUST")
	wantMandateIDs(t, "?payer=CUST", code, rows)
}

func TestMandateListSingleGetAndDebitUnaffected(t *testing.T) {
	srv, _ := setupMandateListQueue(t)
	code, body := getJSON(t, srv.URL+"/mandates/m-a")
	if code != http.StatusOK || body["payer"] != "cust" || body["status"] != "active" {
		t.Fatalf("GET /mandates/m-a = %d %v, want 200 active cust mandate", code, body)
	}
	code, _ = getJSON(t, srv.URL+"/mandates/nope")
	if code != http.StatusNotFound {
		t.Errorf("GET /mandates/nope = %d, want 404", code)
	}
	code, body = postJSON(t, srv.URL+"/mandates/m-a/debits", `{"id":"d-list-1","amount_cents":1200}`)
	if code != http.StatusCreated || body["mandate_id"] != "m-a" {
		t.Fatalf("debit = %d %v, want 201 under m-a", code, body)
	}
	// The list still reads the same registry after the debit.
	code, rows := listMandatesQuery(t, srv, "?status=active")
	wantMandateIDs(t, "?status=active after debit", code, rows, "m-a", "m-b")
}

func TestListMandatesByStatusSentinelAndEmptyNonNil(t *testing.T) {
	l := ledger.New()
	for _, bad := range []string{"", "bogus", "ACTIVE"} {
		if _, err := l.ListMandatesByStatus(bad); !errors.Is(err, ledger.ErrInvalidMandateStatus) {
			t.Errorf("ListMandatesByStatus(%q) err = %v, want ErrInvalidMandateStatus", bad, err)
		}
	}
	if got, err := l.ListMandatesByStatus(ledger.MandateStatusActive); err != nil || got == nil || len(got) != 0 {
		t.Errorf("ListMandatesByStatus(active) on empty = %v, %v; want non-nil empty, nil error", got, err)
	}
	if got := l.ListMandatesByPayer("cust"); got == nil || len(got) != 0 {
		t.Errorf("ListMandatesByPayer on empty = %v, want non-nil empty", got)
	}
	if got := l.ListMandatesByPayee("merchant"); got == nil || len(got) != 0 {
		t.Errorf("ListMandatesByPayee on empty = %v, want non-nil empty", got)
	}
	if got := l.ListMandatesByCurrency("USD"); got == nil || len(got) != 0 {
		t.Errorf("ListMandatesByCurrency on empty = %v, want non-nil empty", got)
	}
}
