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

// setupInvoiceStatusQueue seeds nine invoices covering all five
// lifecycle states (LG-539) and returns the server and ledger.
// Expected partition, in (issued_at, id) order:
//
//	issued:  inv-issued-early (acme/EUR), inv-issued-a (globex/EUR),
//	         inv-issued-b (acme/USD) — the last two share an issue
//	         date, so the ID tie-break decides their order
//	partial: inv-partial (partial-acct/USD)
//	paid:    inv-paid (paid-acct/EUR), inv-paid-acme (acme/USD)
//	overdue: inv-overdue-acme (acme/EUR), inv-overdue (overdue-acct/USD)
//	voided:  inv-voided (void-acct/USD)
func setupInvoiceStatusQueue(t *testing.T) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	day := func(d int) time.Time { return time.Date(2026, 10, d, 0, 0, 0, 0, time.UTC) }
	dueLater := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	issue := func(id, account, currency string, issuedAt, due time.Time) {
		t.Helper()
		if _, err := l.IssueInvoice(ledger.Invoice{
			ID: id, Account: ledger.AccountID(account), Currency: currency,
			AmountCents: 1000, IssuedAt: issuedAt, DueDate: due,
		}); err != nil {
			t.Fatalf("issue %s: %v", id, err)
		}
	}
	pay := func(account, currency string, cents int64) {
		t.Helper()
		if _, _, err := l.ApplyPayment(ledger.AccountID(account), currency, cents, day(10)); err != nil {
			t.Fatalf("pay %s/%s: %v", account, currency, err)
		}
	}
	// Paid invoices are settled before any sibling on the same
	// (account, currency) exists, so the FIFO apply lands on them.
	issue("inv-paid-acme", "acme", "USD", day(4), dueLater)
	pay("acme", "USD", 1000)
	issue("inv-paid", "paid-acct", "EUR", day(2), dueLater)
	pay("paid-acct", "EUR", 1000)
	issue("inv-partial", "partial-acct", "USD", day(2), dueLater)
	pay("partial-acct", "USD", 400)
	issue("inv-overdue-acme", "acme", "EUR", time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC))
	issue("inv-overdue", "overdue-acct", "USD", day(1),
		time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC))
	issue("inv-voided", "void-acct", "USD", day(2), dueLater)
	if err := l.VoidInvoice("inv-voided"); err != nil {
		t.Fatalf("void inv-voided: %v", err)
	}
	issue("inv-issued-early", "acme", "EUR", day(1), dueLater)
	issue("inv-issued-a", "globex", "EUR", day(3), dueLater)
	issue("inv-issued-b", "acme", "USD", day(3), dueLater)
	// Only the two past-due open invoices move; everything else is
	// due 2026-12-31, paid, or voided.
	if got := l.SweepOverdueInvoices(time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)); len(got) != 2 {
		t.Fatalf("sweep = %v, want the two overdue invoices", got)
	}
	ts := httptest.NewServer(newRouter(l))
	t.Cleanup(ts.Close)
	return ts, l
}

// listInvoiceIDsQuery GETs /invoices+query, requires a 200 with an
// {"invoices": [...]} envelope (an array, never null, and no total
// key), and returns the invoice IDs in response order.
func listInvoiceIDsQuery(t *testing.T, ts *httptest.Server, query string) []string {
	t.Helper()
	code, out := getJSON(t, ts.URL+"/invoices"+query)
	if code != http.StatusOK {
		t.Fatalf("GET /invoices%s: code = %d, body = %v, want 200", query, code, out)
	}
	if _, ok := out["total"]; ok {
		t.Fatalf("GET /invoices%s: envelope = %v, want no total key", query, out)
	}
	rows, ok := out["invoices"].([]any)
	if !ok {
		t.Fatalf("GET /invoices%s: invoices = %v (%T), want JSON array (never null)",
			query, out["invoices"], out["invoices"])
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			t.Fatalf("GET /invoices%s: row = %v (%T), want object", query, row, row)
		}
		id, _ := m["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func TestHTTPListInvoicesStatusFiveStates(t *testing.T) {
	ts, _ := setupInvoiceStatusQueue(t)
	want := map[string][]string{
		"issued":  {"inv-issued-early", "inv-issued-a", "inv-issued-b"},
		"partial": {"inv-partial"},
		"paid":    {"inv-paid", "inv-paid-acme"},
		"overdue": {"inv-overdue-acme", "inv-overdue"},
		"voided":  {"inv-voided"},
	}
	for status, ids := range want {
		if got := listInvoiceIDsQuery(t, ts, "?status="+status); !reflect.DeepEqual(got, ids) {
			t.Errorf("status=%s: ids = %v, want %v", status, got, ids)
		}
	}
}

func TestHTTPListInvoicesStatusAccountIntersection(t *testing.T) {
	ts, _ := setupInvoiceStatusQueue(t)
	cases := map[string][]string{
		"?status=issued&account=acme":  {"inv-issued-early", "inv-issued-b"},
		"?status=overdue&account=acme": {"inv-overdue-acme"},
		"?status=paid&account=acme":    {"inv-paid-acme"},
		"?account=acme&status=issued":  {"inv-issued-early", "inv-issued-b"},
	}
	for query, ids := range cases {
		if got := listInvoiceIDsQuery(t, ts, query); !reflect.DeepEqual(got, ids) {
			t.Errorf("%s: ids = %v, want %v", query, got, ids)
		}
	}
}

func TestHTTPListInvoicesStatusCurrencyIntersection(t *testing.T) {
	ts, _ := setupInvoiceStatusQueue(t)
	cases := map[string][]string{
		"?status=issued&currency=EUR":              {"inv-issued-early", "inv-issued-a"},
		"?status=paid&currency=USD":                {"inv-paid-acme"},
		"?status=paid&currency=EUR":                {"inv-paid"},
		"?status=issued&account=acme&currency=USD": {"inv-issued-b"},
	}
	for query, ids := range cases {
		if got := listInvoiceIDsQuery(t, ts, query); !reflect.DeepEqual(got, ids) {
			t.Errorf("%s: ids = %v, want %v", query, got, ids)
		}
	}
}

func TestHTTPListInvoicesStatusEmptyIsAll(t *testing.T) {
	ts, _ := setupInvoiceStatusQueue(t)
	for _, query := range []string{"", "?status=", "?status=%20%20", "?status=+issued+"} {
		got := listInvoiceIDsQuery(t, ts, query)
		want := 9
		if strings.Contains(query, "issued") {
			want = 3 // surrounding whitespace is trimmed, filter applies
		}
		if len(got) != want {
			t.Errorf("query %q: %d invoices, want %d (%v)", query, len(got), want, got)
		}
	}
}

func TestHTTPListInvoicesStatusUnknown(t *testing.T) {
	ts, _ := setupInvoiceStatusQueue(t)
	for _, query := range []string{"?status=pending", "?status=ISSUED", "?status=Paid", "?status=open"} {
		code, out := getJSON(t, ts.URL+"/invoices"+query)
		if code != http.StatusBadRequest {
			t.Errorf("query %q: code = %d, want 400 (body %v)", query, code, out)
			continue
		}
		if msg, _ := out["error"].(string); !strings.Contains(msg, "invalid status") {
			t.Errorf("query %q: error = %q, want invalid status", query, msg)
		}
	}
}

func TestHTTPListInvoicesStatusNoMatchEmpty(t *testing.T) {
	ts, _ := setupInvoiceStatusQueue(t)
	if got := listInvoiceIDsQuery(t, ts, "?status=voided&account=acme"); len(got) != 0 {
		t.Errorf("voided+acme: ids = %v, want [] (never null)", got)
	}
	empty := httptest.NewServer(newRouter(ledger.New()))
	defer empty.Close()
	if got := listInvoiceIDsQuery(t, empty, "?status=issued"); len(got) != 0 {
		t.Errorf("empty ledger issued: ids = %v, want [] (never null)", got)
	}
}

func TestHTTPListInvoicesStatusOrderPreserved(t *testing.T) {
	ts, _ := setupInvoiceStatusQueue(t)
	// (issued_at, id): inv-issued-early is oldest; inv-issued-a and
	// inv-issued-b share an issue date, so the ID decides.
	if got, want := listInvoiceIDsQuery(t, ts, "?status=issued"),
		[]string{"inv-issued-early", "inv-issued-a", "inv-issued-b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("issued order = %v, want %v", got, want)
	}
	if got, want := listInvoiceIDsQuery(t, ts, "?status=overdue"),
		[]string{"inv-overdue-acme", "inv-overdue"}; !reflect.DeepEqual(got, want) {
		t.Errorf("overdue order = %v, want %v", got, want)
	}
}

func TestHTTPListInvoicesStatusMovesOnPayment(t *testing.T) {
	ts, l := setupInvoiceStatusQueue(t)
	// inv-issued-b is acme's only open USD invoice; paying it in
	// full moves it from the issued queue to the paid set.
	if _, _, err := l.ApplyPayment("acme", "USD", 1000,
		time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("pay inv-issued-b: %v", err)
	}
	if got, want := listInvoiceIDsQuery(t, ts, "?status=issued"),
		[]string{"inv-issued-early", "inv-issued-a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("issued after payment = %v, want %v", got, want)
	}
	if got, want := listInvoiceIDsQuery(t, ts, "?status=paid&account=acme"),
		[]string{"inv-issued-b", "inv-paid-acme"}; !reflect.DeepEqual(got, want) {
		t.Errorf("paid+acme after payment = %v, want %v", got, want)
	}
}

func TestListInvoicesByStatusLedger(t *testing.T) {
	_, l := setupInvoiceStatusQueue(t)
	for status, want := range map[string]int{
		"issued": 3, "partial": 1, "paid": 2, "overdue": 2, "voided": 1,
	} {
		got, err := l.ListInvoicesByStatus(status)
		if err != nil || len(got) != want {
			t.Errorf("status %q: %d invoices, err = %v, want %d/nil", status, len(got), err, want)
		}
		for _, inv := range got {
			if string(inv.Status) != status {
				t.Errorf("status %q: row %s has status %q", status, inv.ID, inv.Status)
			}
		}
	}
	for _, status := range []string{"", "pending", "ISSUED", " issued"} {
		if _, err := l.ListInvoicesByStatus(status); !errors.Is(err, ledger.ErrInvalidInvoiceStatus) {
			t.Errorf("status %q: err = %v, want ErrInvalidInvoiceStatus", status, err)
		}
	}
	got, err := ledger.New().ListInvoicesByStatus("issued")
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("empty ledger: got = %v, err = %v, want non-nil []/nil", got, err)
	}
}
