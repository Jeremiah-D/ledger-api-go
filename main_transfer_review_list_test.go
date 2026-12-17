package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// LG-555: GET /transfers/reviews lists every dual-control review sorted
// by transfer ID, with ?status= narrowing to one lifecycle queue.

func createReviewForList(t *testing.T, srv *httptest.Server, id string) {
	t.Helper()
	code, body := postJSON(t, srv.URL+"/transfers",
		`{"transfer_id":"`+id+`","from_account":"alice","to_account":"bob","amount_cents":20000}`)
	if code != http.StatusCreated {
		t.Fatalf("create review %s: status=%d, want 201 (body=%v)", id, code, body)
	}
	if body["review_status"] != "pending_review" {
		t.Fatalf("create review %s: review_status=%v, want pending_review", id, body["review_status"])
	}
}

func listReviewIDs(t *testing.T, url string) []string {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s: status=%d, want 200 (body=%v)", url, code, body)
	}
	rows, ok := body["transfer_reviews"].([]any)
	if !ok {
		t.Fatalf("transfer_reviews = %v, want array", body["transfer_reviews"])
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.(map[string]any)["transfer_id"].(string))
	}
	return ids
}

func TestListTransferReviewsEmptyIsArrayNotNull(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/transfers/reviews")
	if err != nil {
		t.Fatalf("GET /transfers/reviews: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"transfer_reviews":[]`) {
		t.Errorf("body=%s, want empty array envelope, never null", raw)
	}
}

func TestListTransferReviewsTransferIDOrder(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	for _, id := range []string{"tx-c", "tx-a", "tx-b"} {
		createReviewForList(t, srv, id)
	}
	got := listReviewIDs(t, srv.URL+"/transfers/reviews")
	want := []string{"tx-a", "tx-b", "tx-c"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("ids=%v, want transfer ID order %v", got, want)
	}
}

func TestListTransferReviewsStatusFilter(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	for _, id := range []string{"keep-pending", "to-approve", "to-reject"} {
		createReviewForList(t, srv, id)
	}
	if code, _ := postJSON(t, srv.URL+"/transfers/to-approve/approve", `{"reviewer":"op"}`); code != http.StatusOK {
		t.Fatalf("approve: status=%d, want 200", code)
	}
	if code, _ := postJSON(t, srv.URL+"/transfers/to-reject/reject", `{"reviewer":"op"}`); code != http.StatusOK {
		t.Fatalf("reject: status=%d, want 200", code)
	}
	cases := map[string]string{
		"pending_review": "keep-pending",
		"approved":       "to-approve",
		"rejected":       "to-reject",
		"expired":        "",
	}
	for status, want := range cases {
		got := listReviewIDs(t, srv.URL+"/transfers/reviews?status="+status)
		if strings.Join(got, ",") != want {
			t.Errorf("status=%s ids=%v, want [%s]", status, got, want)
		}
	}
	// The unfiltered list still carries all three, in ID order.
	got := listReviewIDs(t, srv.URL+"/transfers/reviews")
	if strings.Join(got, ",") != "keep-pending,to-approve,to-reject" {
		t.Errorf("all ids=%v, want all three in ID order", got)
	}
}

func TestListTransferReviewsFollowsApproveReject(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	createReviewForList(t, srv, "tx-one")
	if got := listReviewIDs(t, srv.URL+"/transfers/reviews?status=pending_review"); strings.Join(got, ",") != "tx-one" {
		t.Errorf("before decision, pending ids=%v, want [tx-one]", got)
	}
	if code, _ := postJSON(t, srv.URL+"/transfers/tx-one/approve", `{"reviewer":"op"}`); code != http.StatusOK {
		t.Fatalf("approve: status=%d, want 200", code)
	}
	if got := listReviewIDs(t, srv.URL+"/transfers/reviews?status=pending_review"); len(got) != 0 {
		t.Errorf("after approve, pending ids=%v, want empty", got)
	}
	if got := listReviewIDs(t, srv.URL+"/transfers/reviews?status=approved"); strings.Join(got, ",") != "tx-one" {
		t.Errorf("after approve, approved ids=%v, want [tx-one]", got)
	}

	createReviewForList(t, srv, "tx-two")
	if code, _ := postJSON(t, srv.URL+"/transfers/tx-two/reject", `{"reviewer":"op"}`); code != http.StatusOK {
		t.Fatalf("reject: status=%d, want 200", code)
	}
	if got := listReviewIDs(t, srv.URL+"/transfers/reviews?status=rejected"); strings.Join(got, ",") != "tx-two" {
		t.Errorf("after reject, rejected ids=%v, want [tx-two]", got)
	}
	if got := listReviewIDs(t, srv.URL+"/transfers/reviews?status=pending_review"); len(got) != 0 {
		t.Errorf("after reject, pending ids=%v, want empty", got)
	}
}

func TestListTransferReviewsInvalidStatus(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	for _, status := range []string{"bogus", "Pending_review", "pending"} {
		code, body := getJSON(t, srv.URL+"/transfers/reviews?status="+status)
		if code != http.StatusBadRequest {
			t.Errorf("status=%s: code=%d, want 400 (body=%v)", status, code, body)
		}
		if msg, _ := body["error"].(string); !strings.Contains(msg, "pending_review, approved, rejected, or expired") {
			t.Errorf("status=%s: error=%q, want enum named", status, msg)
		}
	}
}

func TestListTransferReviewsWhitespaceStatusIsNoFilter(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	createReviewForList(t, srv, "tx-one")
	got := listReviewIDs(t, srv.URL+"/transfers/reviews?status=%20%20")
	if strings.Join(got, ",") != "tx-one" {
		t.Errorf("whitespace status ids=%v, want [tx-one] (no filter)", got)
	}
	got = listReviewIDs(t, srv.URL+"/transfers/reviews?status=%20pending_review%20")
	if strings.Join(got, ",") != "tx-one" {
		t.Errorf("padded status ids=%v, want [tx-one] (TrimSpace)", got)
	}
}

func TestListTransferReviewsRowFields(t *testing.T) {
	srv := reviewHTTPServer(t)
	defer srv.Close()
	createReviewForList(t, srv, "tx-one")
	code, body := getJSON(t, srv.URL+"/transfers/reviews")
	if code != http.StatusOK {
		t.Fatalf("list: status=%d, want 200", code)
	}
	rows := body["transfer_reviews"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows=%v, want one", rows)
	}
	row := rows[0].(map[string]any)
	if row["transfer_id"] != "tx-one" || row["status"] != "pending_review" {
		t.Errorf("row id/status = %v/%v, want tx-one/pending_review", row["transfer_id"], row["status"])
	}
	if row["threshold_cents"] != float64(10000) {
		t.Errorf("threshold_cents=%v, want 10000", row["threshold_cents"])
	}
	if row["total_outflow_cents"] != float64(20000) {
		t.Errorf("total_outflow_cents=%v, want 20000", row["total_outflow_cents"])
	}
	entries, ok := row["entries"].([]any)
	if !ok || len(entries) == 0 {
		t.Errorf("entries=%v, want the frozen legs", row["entries"])
	}
}

func TestListTransferReviewsNonGetMethodNotAllowed(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	req, err := http.NewRequest(http.MethodDelete, srv.URL+"/transfers/reviews", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE /transfers/reviews: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE status=%d, want 405", resp.StatusCode)
	}
}

// A pending review past its ExpiresAt reads expired in the list (lazy
// expiry, like the pending queue) but the read never sweeps: the stored
// record stays pending until ExpireReviews marks it.
func TestListTransferReviewsExpiredPendingReadsExpired(t *testing.T) {
	l := ledger.New(ledger.WithReviewThreshold(10000), ledger.WithReviewExpiry(time.Nanosecond))
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	if code, _ := postJSON(t, srv.URL+"/entries",
		`{"debit_account":"alice","credit_account":"funding","amount_cents":100000}`); code != http.StatusCreated {
		t.Fatalf("funding post: status=%d, want 201", code)
	}
	createReviewForList(t, srv, "tx-lapsed")

	code, body := getJSON(t, srv.URL+"/transfers/reviews")
	if code != http.StatusOK {
		t.Fatalf("list: status=%d, want 200", code)
	}
	rows := body["transfer_reviews"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows=%v, want one", rows)
	}
	if got := rows[0].(map[string]any)["status"]; got != "expired" {
		t.Errorf("lapsed pending status=%v, want expired", got)
	}
	if got := listReviewIDs(t, srv.URL+"/transfers/reviews?status=expired"); strings.Join(got, ",") != "tx-lapsed" {
		t.Errorf("expired ids=%v, want [tx-lapsed]", got)
	}
	if got := listReviewIDs(t, srv.URL+"/transfers/reviews?status=pending_review"); len(got) != 0 {
		t.Errorf("pending ids=%v, want empty for a lapsed review", got)
	}
	// Read-only: the stored record is still pending, and the sweep
	// still owns the transition.
	stored, ok := l.GetTransferReview("tx-lapsed")
	if !ok {
		t.Fatalf("GetTransferReview: not found")
	}
	if stored.Status != ledger.ReviewStatusPending {
		t.Errorf("stored status=%q, want pending_review (list must not sweep)", stored.Status)
	}
	if marked := l.ExpireReviews(); marked != 1 {
		t.Errorf("ExpireReviews marked=%d, want 1", marked)
	}
	stored, _ = l.GetTransferReview("tx-lapsed")
	if stored.Status != ledger.ReviewStatusExpired {
		t.Errorf("after sweep stored status=%q, want expired", stored.Status)
	}
}

func TestListTransferReviewsCopyIsolation(t *testing.T) {
	// Chain progress rides the copy.
	l := ledger.New(ledger.WithReviewThreshold(10000))
	if err := l.SetApprovalChain(ledger.ApprovalChain{Stages: []ledger.ApprovalChainStage{
		{Approvers: []string{"alice", "bob"}, ThresholdN: 1},
		{Approvers: []string{"carol"}, ThresholdN: 1},
	}}); err != nil {
		t.Fatalf("SetApprovalChain: %v", err)
	}
	if _, err := l.PostTransfer(ledger.Transfer{ID: "tx-chain", From: "alice", To: "bob", AmountCents: 20000}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	rows := l.ListTransferReviews()
	if len(rows) != 1 || rows[0].ChainProgress == nil {
		t.Fatalf("rows=%+v, want one row with chain progress", rows)
	}
	rows[0].Status = ledger.ReviewStatusRejected
	rows[0].Entries[0].AmountCents = 1
	rows[0].ChainProgress.Stage = 99
	rows[0].ChainProgress.Votes[0].ApproveVotes = append(rows[0].ChainProgress.Votes[0].ApproveVotes, "mallory")
	got, ok := l.GetTransferReview("tx-chain")
	if !ok {
		t.Fatalf("GetTransferReview: not found")
	}
	if got.Status != ledger.ReviewStatusPending || got.Entries[0].AmountCents != 20000 {
		t.Errorf("registry mutated through returned copy: status=%q amount=%d", got.Status, got.Entries[0].AmountCents)
	}
	if got.ChainProgress.Stage != 0 || len(got.ChainProgress.Votes[0].ApproveVotes) != 0 {
		t.Errorf("chain progress mutated through returned copy: %+v", got.ChainProgress)
	}

	// Staged approval progress rides the copy too.
	l2 := ledger.New(ledger.WithReviewThreshold(10000))
	if _, err := l2.PostTransfer(ledger.Transfer{ID: "tx-staged", From: "alice", To: "bob", AmountCents: 20000}); err != nil {
		t.Fatalf("PostTransfer: %v", err)
	}
	if err := l2.SetApprovalStages("tx-staged", []ledger.ApprovalStage{{Role: "maker"}, {Role: "checker"}}); err != nil {
		t.Fatalf("SetApprovalStages: %v", err)
	}
	rows = l2.ListTransferReviews()
	if len(rows) != 1 || rows[0].StagedApproval == nil {
		t.Fatalf("rows=%+v, want one row with staged approval", rows)
	}
	rows[0].StagedApproval.Stage = 99
	rows[0].StagedApproval.Stages[0].Role = "mallory"
	rows[0].StagedApproval.Approvers = append(rows[0].StagedApproval.Approvers, "mallory")
	got, ok = l2.GetTransferReview("tx-staged")
	if !ok {
		t.Fatalf("GetTransferReview: not found")
	}
	if got.StagedApproval.Stage != 0 || got.StagedApproval.Stages[0].Role != "maker" || len(got.StagedApproval.Approvers) != 0 {
		t.Errorf("staged approval mutated through returned copy: %+v", got.StagedApproval)
	}

	if _, err := l.TransferReviewsByStatus(""); !errors.Is(err, ledger.ErrInvalidReviewStatus) {
		t.Errorf("empty status err=%v, want ErrInvalidReviewStatus", err)
	}
	if _, err := l.TransferReviewsByStatus("bogus"); !errors.Is(err, ledger.ErrInvalidReviewStatus) {
		t.Errorf("bogus status err=%v, want ErrInvalidReviewStatus", err)
	}
	if empty := ledger.New().ListTransferReviews(); empty == nil || len(empty) != 0 {
		t.Errorf("empty registry list=%v, want non-nil empty slice", empty)
	}
}
