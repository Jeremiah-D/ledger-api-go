package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedRfPGetServer builds a funded customer plus one issued RfP
// (r-issued, merchant->customer USD 5000) and returns the ledger
// alongside the server URL so tests can drive lifecycle transitions
// and assert the readback changed nothing.
func seedRfPGetServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-customer", DebitAccount: "customer",
		CreditAccount: "equity", AmountCents: 1_000_000,
		Currency: "USD", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	if _, dup, err := l.CreateRfP(context.Background(), ledger.RfP{
		ID: "r-issued", Creditor: "merchant", Debtor: "customer",
		AmountCents: 5_000, Currency: "USD",
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil || dup {
		t.Fatalf("CreateRfP r-issued: %v dup=%v", err, dup)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func rfpRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {rfp}", body)
	}
	row, ok := body["rfp"].(map[string]any)
	if !ok {
		t.Fatalf("rfp = %v, want a JSON object", body["rfp"])
	}
	return row
}

func getRfPRow(t *testing.T, url, id string) map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/rfp/"+id)
	if code != http.StatusOK {
		t.Fatalf("GET /rfp/%s status = %d, want 200 (body=%v)", id, code, body)
	}
	return rfpRow(t, body)
}

func TestHTTPGetRfPIssuedFields(t *testing.T) {
	_, url := seedRfPGetServer(t)
	row := getRfPRow(t, url, "r-issued")
	if row["id"] != "r-issued" || row["creditor"] != "merchant" ||
		row["debtor"] != "customer" || row["amount_cents"] != float64(5_000) ||
		row["currency"] != "USD" || row["status"] != ledger.RfPStatusIssued {
		t.Errorf("row = %v, want issued r-issued merchant->customer 5000 USD", row)
	}
	for _, field := range []string{"expires_at", "created_at"} {
		if at, ok := row[field].(string); !ok || at == "" || strings.HasPrefix(at, "0001-") {
			t.Errorf("%s = %v, want a real timestamp", field, row[field])
		}
	}
	if _, ok := row["transfer_id"]; ok {
		t.Errorf("row = %v, want no transfer_id before payment", row)
	}
}

func TestHTTPGetRfPPaidTransferID(t *testing.T) {
	l, url := seedRfPGetServer(t)
	if _, err := l.AcceptRfP(context.Background(), "r-issued", "customer"); err != nil {
		t.Fatalf("AcceptRfP: %v", err)
	}
	row := getRfPRow(t, url, "r-issued")
	if row["status"] != ledger.RfPStatusPaid {
		t.Errorf("row = %v, want paid after accept", row)
	}
	rec, _ := l.GetRfP("r-issued")
	if row["transfer_id"] != rec.TransferID || rec.TransferID != "rfp/r-issued/payout" {
		t.Errorf("transfer_id = %v, want the payout transfer %q", row["transfer_id"], "rfp/r-issued/payout")
	}
}

func TestHTTPGetRfPRejected(t *testing.T) {
	l, url := seedRfPGetServer(t)
	if _, err := l.RejectRfP(context.Background(), "r-issued", "customer"); err != nil {
		t.Fatalf("RejectRfP: %v", err)
	}
	row := getRfPRow(t, url, "r-issued")
	if row["status"] != ledger.RfPStatusRejected {
		t.Errorf("row = %v, want rejected terminal readback", row)
	}
	if _, ok := row["transfer_id"]; ok {
		t.Errorf("row = %v, want no transfer_id on a rejected request", row)
	}
}

// A lapsed-but-unswept issued request reads back expired (lazy
// expiry, copy-only) and matches the list's ?status=expired, while
// the stored record stays issued: repeated reads are stable, accept
// keeps its 422 expired semantics, and the sweep still owns (and
// reports) the transition afterwards.
func TestHTTPGetRfPLapsedUnsweptReadsExpiredNoSweep(t *testing.T) {
	l := ledger.New()
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-customer", DebitAccount: "customer",
		CreditAccount: "equity", AmountCents: 1_000_000,
		Currency: "USD", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	for _, id := range []string{"r-lapsed", "r-lapsed-accept"} {
		if _, dup, err := l.CreateRfP(context.Background(), ledger.RfP{
			ID: id, Creditor: "merchant", Debtor: "customer",
			AmountCents: 100, Currency: "USD",
			ExpiresAt: time.Now().Add(50 * time.Millisecond),
		}); err != nil || dup {
			t.Fatalf("CreateRfP %s: %v dup=%v", id, err, dup)
		}
	}
	time.Sleep(150 * time.Millisecond)
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	for i := 0; i < 2; i++ {
		if row := getRfPRow(t, srv.URL, "r-lapsed"); row["status"] != ledger.RfPStatusExpired {
			t.Fatalf("read %d row = %v, want effective expired", i, row)
		}
	}
	requireRfPIDs(t, srv.URL+"/rfp?status=expired", "r-lapsed", "r-lapsed-accept")
	requireRfPIDs(t, srv.URL+"/rfp?status=issued")

	// Accept semantics unchanged by the reads: still 422 expired
	// (checked on the twin record, since accept itself persists
	// the expired mark on the record it touches).
	if row := getRfPRow(t, srv.URL, "r-lapsed-accept"); row["status"] != ledger.RfPStatusExpired {
		t.Fatalf("twin row = %v, want effective expired", row)
	}
	if code, resp := postJSON(t, srv.URL+"/rfp/r-lapsed-accept/accept", `{}`); code != http.StatusUnprocessableEntity {
		t.Errorf("accept lapsed status = %d, want 422 (body %v)", code, resp)
	}
	// The reads did not sweep: the sweep still marks r-lapsed.
	if marked := l.ExpireRfPs(time.Now()); marked != 1 {
		t.Errorf("ExpireRfPs after single reads marked = %d, want 1 (read must not sweep)", marked)
	}
	if row := getRfPRow(t, srv.URL, "r-lapsed"); row["status"] != ledger.RfPStatusExpired {
		t.Errorf("row after sweep = %v, want expired", row)
	}
}

func TestHTTPGetRfPUnknown404(t *testing.T) {
	_, url := seedRfPGetServer(t)
	code, body := getJSON(t, url+"/rfp/r-nope")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrRfPNotFound.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrRfPNotFound.Error())
	}
	// Case is never normalized: a differently-cased id is unknown.
	code, _ = getJSON(t, url+"/rfp/R-ISSUED")
	if code != http.StatusNotFound {
		t.Errorf("uppercase id status = %d, want 404 (exact match)", code)
	}
}

func TestHTTPGetRfPBlankID400(t *testing.T) {
	_, url := seedRfPGetServer(t)
	code, body := getJSON(t, url+"/rfp/%20%20")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "id is required" {
		t.Errorf("error = %v, want %q", body["error"], "id is required")
	}
	// Surrounding whitespace is trimmed before matching.
	if row := getRfPRow(t, url, "%20r-issued%20"); row["id"] != "r-issued" {
		t.Errorf("row = %v, want trimmed id to match r-issued", row)
	}
}

func TestHTTPGetRfPNonGET405(t *testing.T) {
	l, url := seedRfPGetServer(t)
	for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodPatch} {
		req, err := http.NewRequest(method, url+"/rfp/r-issued", strings.NewReader(""))
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /rfp/r-issued: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
	if rec, _ := l.GetRfP("r-issued"); rec.Status != ledger.RfPStatusIssued {
		t.Errorf("rec = %v, want still issued after refused writes", rec)
	}
}

func TestHTTPGetRfPPureRead(t *testing.T) {
	l, url := seedRfPGetServer(t)
	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	listBefore := l.ListRfPs()
	var first map[string]any
	for i := 0; i < 3; i++ {
		row := getRfPRow(t, url, "r-issued")
		if first == nil {
			first = row
		} else if !reflect.DeepEqual(first, row) {
			t.Errorf("read %d = %v, want stable %v", i, row, first)
		}
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (readback must book nothing)", got, versionBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("Entries = %d, want %d", got, entriesBefore)
	}
	if got := l.ListRfPs(); !reflect.DeepEqual(listBefore, got) {
		t.Errorf("list = %v, want unchanged %v", got, listBefore)
	}
	if rec, _ := l.GetRfP("r-issued"); rec.Status != ledger.RfPStatusIssued || rec.TransferID != "" {
		t.Errorf("rec = %v, want still issued with no transfer (readback must accept/reject nothing)", rec)
	}
}
