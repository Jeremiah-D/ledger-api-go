package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func TestHTTPFileLargeTxReport(t *testing.T) {
	l := ledger.New(ledger.WithLargeTxThresholds(map[string]int64{"USD": 100000}))
	srv := newServer(l)
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	day := time.Now().UTC().Format("2006-01-02")
	if _, _, err := l.Post(ledger.JournalEntry{ID: "e1", DebitAccount: "A", CreditAccount: "B", AmountCents: 150000, Currency: "USD", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if status, out := postLargeTxReports(t, ts, `{"day":"`+day+`"}`); status != http.StatusOK || out["generated"] != float64(2) {
		t.Fatalf("generate: status = %d, body = %v", status, out)
	}

	fileBody := `{"account":"A","day":"` + day + `","currency":"USD","direction":"inflow"}`
	code, filed := postJSON(t, ts.URL+"/compliance/large-tx-reports/file", fileBody)
	if code != http.StatusOK {
		t.Fatalf("file: status = %d, body = %v", code, filed)
	}
	if filed["status"] != "filed" {
		t.Errorf("status = %v, want filed", filed["status"])
	}
	hash, _ := filed["content_hash"].(string)
	if hash == "" {
		t.Errorf("filed report has no content_hash: %v", filed)
	}
	if filed["filed_at"] == nil {
		t.Errorf("filed report has no filed_at: %v", filed)
	}
	if got := srv.metrics.LargeTxFiledTotal.Load(); got != 1 {
		t.Errorf("ledger_large_tx_filed_total = %d, want 1", got)
	}

	// A second filing is a conflict.
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file", fileBody); code != http.StatusConflict {
		t.Errorf("refile status = %d, want 409", code)
	}
	// An ungenerated report is a 404.
	unknown := `{"account":"Z","day":"` + day + `","currency":"USD","direction":"inflow"}`
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file", unknown); code != http.StatusNotFound {
		t.Errorf("unknown status = %d, want 404", code)
	}
	// An invalid currency code is a 400.
	badCur := `{"account":"A","day":"` + day + `","currency":"XX","direction":"inflow"}`
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file", badCur); code != http.StatusBadRequest {
		t.Errorf("bad currency status = %d, want 400", code)
	}
	// Malformed JSON is a 400.
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file", `{bad`); code != http.StatusBadRequest {
		t.Errorf("malformed status = %d, want 400", code)
	}
	// The metric counts only the one successful filing.
	if got := srv.metrics.LargeTxFiledTotal.Load(); got != 1 {
		t.Errorf("ledger_large_tx_filed_total = %d, want 1", got)
	}
}
