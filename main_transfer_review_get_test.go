package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// LG-567: GET /transfers/reviews/{id} reads one dual-control review by
// transfer ID, the single-record twin of the LG-555 list.

func TestGetTransferReviewPendingFields(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	createReviewForList(t, srv, "tx-one")

	code, body := getJSON(t, srv.URL+"/transfers/reviews/tx-one")
	if code != http.StatusOK {
		t.Fatalf("GET single: status=%d, want 200 (body=%v)", code, body)
	}
	if body["transfer_id"] != "tx-one" || body["status"] != "pending_review" {
		t.Errorf("id/status = %v/%v, want tx-one/pending_review", body["transfer_id"], body["status"])
	}
	if body["threshold_cents"] != float64(10000) {
		t.Errorf("threshold_cents=%v, want 10000", body["threshold_cents"])
	}
	if body["total_outflow_cents"] != float64(20000) {
		t.Errorf("total_outflow_cents=%v, want 20000", body["total_outflow_cents"])
	}
	entries, ok := body["entries"].([]any)
	if !ok || len(entries) == 0 {
		t.Errorf("entries=%v, want the frozen legs", body["entries"])
	}
	if _, ok := body["reviewed_by"]; ok {
		t.Errorf("reviewed_by=%v, want absent while pending", body["reviewed_by"])
	}
}

func TestGetTransferReviewApprovedProvenance(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	createReviewForList(t, srv, "tx-appr")
	if code, _ := postJSON(t, srv.URL+"/transfers/tx-appr/approve", `{"reviewer":"op-a"}`); code != http.StatusOK {
		t.Fatalf("approve: status=%d, want 200", code)
	}
	code, body := getJSON(t, srv.URL+"/transfers/reviews/tx-appr")
	if code != http.StatusOK {
		t.Fatalf("GET single: status=%d, want 200 (body=%v)", code, body)
	}
	if body["status"] != "approved" || body["reviewed_by"] != "op-a" {
		t.Errorf("status/reviewed_by = %v/%v, want approved/op-a", body["status"], body["reviewed_by"])
	}
	if _, ok := body["reviewed_at"]; !ok {
		t.Errorf("reviewed_at absent, want the decision instant")
	}
}

func TestGetTransferReviewRejectedProvenance(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	createReviewForList(t, srv, "tx-rej")
	if code, _ := postJSON(t, srv.URL+"/transfers/tx-rej/reject", `{"reviewer":"op-b"}`); code != http.StatusOK {
		t.Fatalf("reject: status=%d, want 200", code)
	}
	code, body := getJSON(t, srv.URL+"/transfers/reviews/tx-rej")
	if code != http.StatusOK {
		t.Fatalf("GET single: status=%d, want 200 (body=%v)", code, body)
	}
	if body["status"] != "rejected" || body["reviewed_by"] != "op-b" {
		t.Errorf("status/reviewed_by = %v/%v, want rejected/op-b", body["status"], body["reviewed_by"])
	}
}

func TestGetTransferReviewUnknown404(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	createReviewForList(t, srv, "tx-one")
	code, body := getJSON(t, srv.URL+"/transfers/reviews/tx-nope")
	if code != http.StatusNotFound {
		t.Errorf("unknown id: status=%d, want 404 (body=%v)", code, body)
	}
	if body["error"] != "transfer review not found" {
		t.Errorf("error=%v, want transfer review not found", body["error"])
	}
}

func TestGetTransferReviewMatchesListRow(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	createReviewForList(t, srv, "tx-one")
	createReviewForList(t, srv, "tx-two")

	_, single := getJSON(t, srv.URL+"/transfers/reviews/tx-two")
	_, list := getJSON(t, srv.URL+"/transfers/reviews")
	rows := list["transfer_reviews"].([]any)
	var row map[string]any
	for _, r := range rows {
		if r.(map[string]any)["transfer_id"] == "tx-two" {
			row = r.(map[string]any)
		}
	}
	if row == nil {
		t.Fatalf("list rows=%v, want a tx-two row", rows)
	}
	if !reflect.DeepEqual(single, row) {
		t.Errorf("single=%v, want identical to list row %v", single, row)
	}
}

// A pending review past its ExpiresAt reads expired in the single read
// (lazy expiry, like the list) but the read never sweeps: the stored
// record stays pending until ExpireReviews marks it.
func TestGetTransferReviewExpiredPendingReadsExpired(t *testing.T) {
	l := ledger.New(ledger.WithReviewThreshold(10000), ledger.WithReviewExpiry(time.Nanosecond))
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	if code, _ := postJSON(t, srv.URL+"/entries",
		`{"debit_account":"alice","credit_account":"funding","amount_cents":100000}`); code != http.StatusCreated {
		t.Fatalf("funding post: status=%d, want 201", code)
	}
	createReviewForList(t, srv, "tx-lapsed")

	code, body := getJSON(t, srv.URL+"/transfers/reviews/tx-lapsed")
	if code != http.StatusOK {
		t.Fatalf("GET single: status=%d, want 200 (body=%v)", code, body)
	}
	if body["status"] != "expired" {
		t.Errorf("lapsed pending status=%v, want expired", body["status"])
	}
	stored, ok := l.GetTransferReview("tx-lapsed")
	if !ok {
		t.Fatalf("GetTransferReview: not found")
	}
	if stored.Status != ledger.ReviewStatusPending {
		t.Errorf("stored status=%q, want pending_review (single read must not sweep)", stored.Status)
	}
	if marked := l.ExpireReviews(); marked != 1 {
		t.Errorf("ExpireReviews marked=%d, want 1", marked)
	}
}

func TestGetTransferReviewReadOnly(t *testing.T) {
	l := ledger.New(ledger.WithReviewThreshold(10000))
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	if code, _ := postJSON(t, srv.URL+"/entries",
		`{"debit_account":"alice","credit_account":"funding","amount_cents":100000}`); code != http.StatusCreated {
		t.Fatalf("funding post: status=%d, want 201", code)
	}
	createReviewForList(t, srv, "tx-one")
	before := l.Version()
	for i := 0; i < 3; i++ {
		if code, _ := getJSON(t, srv.URL+"/transfers/reviews/tx-one"); code != http.StatusOK {
			t.Fatalf("GET single %d: status=%d, want 200", i, code)
		}
	}
	if got := l.Version(); got != before {
		t.Errorf("version %d -> %d, want unchanged (read-only, no audit)", before, got)
	}
	stored, _ := l.GetTransferReview("tx-one")
	if stored.Status != ledger.ReviewStatusPending {
		t.Errorf("stored status=%q, want pending_review after reads", stored.Status)
	}
}

func TestGetTransferReviewNonGetMethodNotAllowed(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	createReviewForList(t, srv, "tx-one")
	req, err := http.NewRequest(http.MethodDelete, srv.URL+"/transfers/reviews/tx-one", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE single: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE status=%d, want 405", resp.StatusCode)
	}
}

func TestGetTransferReviewBlankID400(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	code, body := getJSON(t, srv.URL+"/transfers/reviews/%20%20")
	if code != http.StatusBadRequest {
		t.Errorf("blank id: status=%d, want 400 (body=%v)", code, body)
	}
}

// The shared GET /transfers/{a}/{b} dispatcher 404s any second segment
// that is neither the reviews literal nor fee-split.
func TestGetTransferSubresourceUnknown404(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	code, _ := getJSON(t, srv.URL+"/transfers/tx-one/bogus")
	if code != http.StatusNotFound {
		t.Errorf("unknown subresource: status=%d, want 404", code)
	}
}

// GET on the POST-only literal review subroutes stays 405 through the
// dispatcher, never a review-ID lookup.
func TestGetTransferReviewLiteralSubroutes405(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	for _, sub := range []string{"approve", "expire"} {
		code, _ := getJSON(t, srv.URL+"/transfers/reviews/"+sub)
		if code != http.StatusMethodNotAllowed {
			t.Errorf("GET /transfers/reviews/%s: status=%d, want 405", sub, code)
		}
	}
}
