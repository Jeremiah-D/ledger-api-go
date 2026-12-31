package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func slaWatchRow(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {sla_watch}", body)
	}
	row, ok := body["sla_watch"].(map[string]any)
	if !ok {
		t.Fatalf("sla_watch = %v, want a JSON object", body["sla_watch"])
	}
	return row
}

func TestHTTPGetSLAWatchOpenFields(t *testing.T) {
	url, l := seedSLAWatchListServer(t)
	want, ok := l.SLAWatch("po-sla-list-fednow")
	if !ok {
		t.Fatal("seed watch missing")
	}

	code, body := getJSON(t, url+"/sla/watches/po-sla-list-fednow")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := slaWatchRow(t, body)
	if row["id"] != "po-sla-list-fednow" || row["kind"] != ledger.SLAWatchKindPayout ||
		row["rail"] != ledger.RailFedNow || row["breached"] != false {
		t.Errorf("row = %v, want open fednow payout watch, unbreached", row)
	}
	if row["opened_at"] != want.OpenedAt.Format(time.RFC3339Nano) ||
		row["deadline"] != want.Deadline.Format(time.RFC3339Nano) ||
		row["last_progress_at"] != want.LastProgressAt.Format(time.RFC3339Nano) {
		t.Errorf("row = %v, want opened/deadline/last_progress of %+v", row, want)
	}
	// closed_at is a time.Time, so omitempty does not drop the
	// zero value: an open watch carries the zero timestamp,
	// exactly like a list row.
	if row["closed_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("row = %v, want zero closed_at on an open watch", row)
	}
	if _, present := row["close_reason"]; present {
		t.Errorf("row = %v, want no close_reason on an open watch", row)
	}
	if _, present := row["state"]; present {
		t.Errorf("row = %v, want no derived state field", row)
	}
}

func TestHTTPGetSLAWatchTransferFields(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)

	code, body := getJSON(t, url+"/sla/watches/tx-sla-list-ach")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := slaWatchRow(t, body)
	if row["id"] != "tx-sla-list-ach" || row["kind"] != ledger.SLAWatchKindTransfer ||
		row["rail"] != ledger.RailACH || row["breached"] != false {
		t.Errorf("row = %v, want open ach transfer watch, unbreached", row)
	}
}

func TestHTTPGetSLAWatchBreachedAfterCheck(t *testing.T) {
	url, l := seedSLAWatchListServer(t)
	w, _ := l.SLAWatch("po-sla-list-fednow")
	if fired := l.CheckSLAClocks(w.Deadline.Add(time.Second)); len(fired) != 1 {
		t.Fatalf("fired %d breaches, want 1", len(fired))
	}

	code, body := getJSON(t, url+"/sla/watches/po-sla-list-fednow")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := slaWatchRow(t, body)
	if row["breached"] != true {
		t.Errorf("row = %v, want breached=true after the clock check fired", row)
	}
	if row["closed_at"] != "0001-01-01T00:00:00Z" {
		t.Errorf("row = %v, want still open (zero closed_at) after breaching", row)
	}
}

func TestHTTPGetSLAWatchClosedStickyBreach(t *testing.T) {
	url, l := seedSLAWatchListServer(t)
	w, _ := l.SLAWatch("po-sla-list-fednow")
	if fired := l.CheckSLAClocks(w.Deadline.Add(time.Second)); len(fired) != 1 {
		t.Fatalf("fired %d breaches, want 1", len(fired))
	}
	if _, err := l.FailPayout("po-sla-list-fednow", "beneficiary bank rejected"); err != nil {
		t.Fatalf("FailPayout: %v", err)
	}

	code, body := getJSON(t, url+"/sla/watches/po-sla-list-fednow")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row := slaWatchRow(t, body)
	if row["close_reason"] != ledger.SLACloseFailed {
		t.Errorf("row = %v, want close_reason failed", row)
	}
	if closed, present := row["closed_at"]; !present || closed == "" ||
		closed == "0001-01-01T00:00:00Z" {
		t.Errorf("row = %v, want a non-zero closed_at", row)
	}
	if row["breached"] != true {
		t.Errorf("row = %v, want sticky breached=true after closing late", row)
	}

	// The seeded closed-but-never-breached watch reads back clean.
	code, body = getJSON(t, url+"/sla/watches/po-sla-list-sepa")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	row = slaWatchRow(t, body)
	if row["close_reason"] != ledger.SLACloseFailed || row["breached"] != false {
		t.Errorf("row = %v, want closed failed, never breached", row)
	}
}

func TestHTTPGetSLAWatchUnknown(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)

	code, body := getJSON(t, url+"/sla/watches/po-sla-list-nope")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != "ledger: sla watch not found" {
		t.Errorf("error = %v, want ledger: sla watch not found", body["error"])
	}
	// Case is preserved, never normalized.
	code, _ = getJSON(t, url+"/sla/watches/PO-SLA-LIST-FEDNOW")
	if code != http.StatusNotFound {
		t.Errorf("upper-case id status = %d, want 404", code)
	}
}

func TestHTTPGetSLAWatchBlankID(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	code, body := getJSON(t, url+"/sla/watches/%20%20")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "id is required" {
		t.Errorf("error = %v, want id is required", body["error"])
	}
}

func TestHTTPGetSLAWatchMethodNotAllowed(t *testing.T) {
	url, _ := seedSLAWatchListServer(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPut} {
		req, err := http.NewRequest(method, url+"/sla/watches/po-sla-list-fednow", nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /sla/watches/po-sla-list-fednow: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}

// The single read is pure: a watch already past its deadline but
// never evaluated still reads breached=false — breach firing
// belongs to POST /sla/check and the sweeper, not to this read.
// Repeated reads are identical, the list is unchanged, and no
// audit event lands.
func TestHTTPGetSLAWatchReadOnlyNoBreachFiring(t *testing.T) {
	al, err := ledger.NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(ledger.WithAuditLog(al),
		ledger.WithPayoutClearingAccount("payout-clearing"))
	if err := l.SetSLAConfig("fednow", time.Nanosecond); err != nil {
		t.Fatalf("SetSLAConfig: %v", err)
	}
	if _, _, err := l.Post(ledger.JournalEntry{
		ID: "fund-saver", DebitAccount: "saver", CreditAccount: "equity",
		AmountCents: 1_000_000, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed Post: %v", err)
	}
	if _, dup, err := l.CreatePayout(ledger.PayoutInstruction{
		ID: "po-sla-get-overdue", PayeeAccount: "saver", AmountCents: 10_000,
		Destination: "FPS:6222000012345678", Maker: "alice", Rail: "fednow",
	}); err != nil || dup {
		t.Fatalf("CreatePayout: %v dup=%v", err, dup)
	}
	if _, err := l.ApprovePayout("po-sla-get-overdue", "bob"); err != nil {
		t.Fatalf("ApprovePayout: %v", err)
	}
	if _, err := l.SubmitPayout("po-sla-get-overdue"); err != nil {
		t.Fatalf("SubmitPayout: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	url := srv.URL

	// The deadline (opened + 1ns) is already in the past, but no
	// evaluation has run.
	w, ok := l.SLAWatch("po-sla-get-overdue")
	if !ok || !w.Deadline.Before(time.Now()) || w.Breached {
		t.Fatalf("watch = %+v ok=%v, want overdue and unbreached", w, ok)
	}

	// Wait for the audit writer to drain the seeding events so
	// the no-audit assertion below is meaningful.
	deadline := time.Now().Add(5 * time.Second)
	for {
		written, _, _ := l.AuditStats()
		time.Sleep(50 * time.Millisecond)
		again, _, _ := l.AuditStats()
		if written == again && written > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("audit writer did not drain")
		}
	}
	auditBefore, _, _ := l.AuditStats()
	_, listBefore := getJSON(t, url+"/sla/watches")

	code, first := getJSON(t, url+"/sla/watches/po-sla-get-overdue")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, first)
	}
	if row := slaWatchRow(t, first); row["breached"] != false {
		t.Errorf("row = %v, want breached=false: the read must not fire the breach", row)
	}
	code, second := getJSON(t, url+"/sla/watches/po-sla-get-overdue")
	if code != http.StatusOK {
		t.Fatalf("second status = %d, want 200 (body=%v)", code, second)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("repeated reads differ: %v vs %v", first, second)
	}
	if w, _ := l.SLAWatch("po-sla-get-overdue"); w.Breached {
		t.Error("watch breached after reads, want the read to leave it unfired")
	}
	_, listAfter := getJSON(t, url+"/sla/watches")
	if !reflect.DeepEqual(listBefore, listAfter) {
		t.Errorf("list changed across reads: %v vs %v", listBefore, listAfter)
	}
	time.Sleep(100 * time.Millisecond)
	if auditAfter, _, _ := l.AuditStats(); auditAfter != auditBefore {
		t.Errorf("audit written %d -> %d across reads, want no audit event",
			auditBefore, auditAfter)
	}
}
