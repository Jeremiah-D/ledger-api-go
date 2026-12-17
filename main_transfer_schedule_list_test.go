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

// LG-554: GET /transfer-schedules lists every recurring plan sorted by
// ID, with ?status= narrowing to one lifecycle queue.

func createScheduleForList(t *testing.T, srv *httptest.Server, id string) {
	t.Helper()
	code, body := postJSON(t, srv.URL+"/transfer-schedules", `{
		"schedule_id": "`+id+`",
		"from_account": "alice",
		"to_account": "bob",
		"amount_cents": 5000,
		"currency": "USD",
		"interval": "24h",
		"next_run_at": "2027-01-09T00:00:00Z"
	}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule %s: status=%d, want 201 (body=%v)", id, code, body)
	}
}

func listScheduleIDs(t *testing.T, url string) []string {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s: status=%d, want 200 (body=%v)", url, code, body)
	}
	rows, ok := body["transfer_schedules"].([]any)
	if !ok {
		t.Fatalf("transfer_schedules = %v, want array", body["transfer_schedules"])
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.(map[string]any)["id"].(string))
	}
	return ids
}

func TestListTransferSchedulesEmptyIsArrayNotNull(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/transfer-schedules")
	if err != nil {
		t.Fatalf("GET /transfer-schedules: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"transfer_schedules":[]`) {
		t.Errorf("body=%s, want empty array envelope, never null", raw)
	}
}

func TestListTransferSchedulesIDOrder(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	for _, id := range []string{"rent-c", "rent-a", "rent-b"} {
		createScheduleForList(t, srv, id)
	}
	got := listScheduleIDs(t, srv.URL+"/transfer-schedules")
	want := []string{"rent-a", "rent-b", "rent-c"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("ids=%v, want ID order %v", got, want)
	}
}

func TestListTransferSchedulesStatusFilter(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	for _, id := range []string{"keep-active", "to-pause", "to-cancel"} {
		createScheduleForList(t, srv, id)
	}
	if code, _ := postJSON(t, srv.URL+"/transfer-schedules/to-pause/pause", `{}`); code != http.StatusOK {
		t.Fatalf("pause: status=%d, want 200", code)
	}
	if code, _ := postJSON(t, srv.URL+"/transfer-schedules/to-cancel/cancel", `{}`); code != http.StatusOK {
		t.Fatalf("cancel: status=%d, want 200", code)
	}
	cases := map[string]string{
		"active":    "keep-active",
		"paused":    "to-pause",
		"cancelled": "to-cancel",
		"completed": "",
	}
	for status, want := range cases {
		got := listScheduleIDs(t, srv.URL+"/transfer-schedules?status="+status)
		if strings.Join(got, ",") != want {
			t.Errorf("status=%s ids=%v, want [%s]", status, got, want)
		}
	}
}

func TestListTransferSchedulesCompletedFilter(t *testing.T) {
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	if code, _ := postJSON(t, srv.URL+"/entries",
		`{"debit_account":"alice","credit_account":"funding","amount_cents":100000}`); code != http.StatusCreated {
		t.Fatalf("funding post: status=%d, want 201", code)
	}
	code, body := postJSON(t, srv.URL+"/transfer-schedules", `{
		"schedule_id": "one-shot",
		"from_account": "alice",
		"to_account": "bob",
		"amount_cents": 5000,
		"currency": "USD",
		"interval": "24h",
		"next_run_at": "2026-01-01T00:00:00Z",
		"ends_at": "2026-01-01T12:00:00Z"
	}`)
	if code != http.StatusCreated {
		t.Fatalf("create one-shot: status=%d, want 201 (body=%v)", code, body)
	}
	l.SweepDue(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	got := listScheduleIDs(t, srv.URL+"/transfer-schedules?status=completed")
	if strings.Join(got, ",") != "one-shot" {
		t.Errorf("completed ids=%v, want [one-shot]", got)
	}
	if got := listScheduleIDs(t, srv.URL+"/transfer-schedules?status=active"); len(got) != 0 {
		t.Errorf("active ids=%v, want empty after completion", got)
	}
}

func TestListTransferSchedulesInvalidStatus(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	for _, status := range []string{"bogus", "Active", "fired"} {
		code, body := getJSON(t, srv.URL+"/transfer-schedules?status="+status)
		if code != http.StatusBadRequest {
			t.Errorf("status=%s: code=%d, want 400 (body=%v)", status, code, body)
		}
		if msg, _ := body["error"].(string); !strings.Contains(msg, "active, paused, cancelled, or completed") {
			t.Errorf("status=%s: error=%q, want enum named", status, msg)
		}
	}
}

func TestListTransferSchedulesWhitespaceStatusIsNoFilter(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	createScheduleForList(t, srv, "rent")
	got := listScheduleIDs(t, srv.URL+"/transfer-schedules?status=%20%20")
	if strings.Join(got, ",") != "rent" {
		t.Errorf("whitespace status ids=%v, want [rent] (no filter)", got)
	}
	got = listScheduleIDs(t, srv.URL+"/transfer-schedules?status=%20active%20")
	if strings.Join(got, ",") != "rent" {
		t.Errorf("padded status ids=%v, want [rent] (TrimSpace)", got)
	}
}

func TestListTransferSchedulesFollowsTransitions(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	createScheduleForList(t, srv, "rent")
	if code, _ := postJSON(t, srv.URL+"/transfer-schedules/rent/pause", `{}`); code != http.StatusOK {
		t.Fatalf("pause: status=%d, want 200", code)
	}
	if got := listScheduleIDs(t, srv.URL+"/transfer-schedules?status=paused"); strings.Join(got, ",") != "rent" {
		t.Errorf("after pause, paused ids=%v, want [rent]", got)
	}
	if code, _ := postJSON(t, srv.URL+"/transfer-schedules/rent/resume", `{}`); code != http.StatusOK {
		t.Fatalf("resume: status=%d, want 200", code)
	}
	if got := listScheduleIDs(t, srv.URL+"/transfer-schedules?status=active"); strings.Join(got, ",") != "rent" {
		t.Errorf("after resume, active ids=%v, want [rent]", got)
	}
	if code, _ := postJSON(t, srv.URL+"/transfer-schedules/rent/cancel", `{}`); code != http.StatusOK {
		t.Fatalf("cancel: status=%d, want 200", code)
	}
	if got := listScheduleIDs(t, srv.URL+"/transfer-schedules?status=cancelled"); strings.Join(got, ",") != "rent" {
		t.Errorf("after cancel, cancelled ids=%v, want [rent]", got)
	}
}

func TestListTransferSchedulesRowMatchesSingleGet(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	createScheduleForList(t, srv, "rent")
	code, single := getJSON(t, srv.URL+"/transfer-schedules/rent")
	if code != http.StatusOK {
		t.Fatalf("single get: status=%d, want 200", code)
	}
	code, body := getJSON(t, srv.URL+"/transfer-schedules")
	if code != http.StatusOK {
		t.Fatalf("list: status=%d, want 200", code)
	}
	rows := body["transfer_schedules"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows=%v, want one", rows)
	}
	row := rows[0].(map[string]any)
	for _, field := range []string{"id", "from_account", "to_account", "amount_cents", "currency", "interval", "next_run_at", "status", "run_seq"} {
		if row[field] != single[field] {
			t.Errorf("row[%s]=%v, single=%v, want identical", field, row[field], single[field])
		}
	}
}

func TestListTransferSchedulesNonGetMethodNotAllowed(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	req, err := http.NewRequest(http.MethodDelete, srv.URL+"/transfer-schedules", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE /transfer-schedules: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE status=%d, want 405", resp.StatusCode)
	}
}

func TestListTransferSchedulesCopyIsolation(t *testing.T) {
	l := ledger.New()
	if _, _, err := l.CreateTransferSchedule(ledger.TransferSchedule{
		ID:          "rent",
		From:        "alice",
		To:          "bob",
		AmountCents: 5000,
		Currency:    "USD",
		Interval:    24 * time.Hour,
		NextRunAt:   time.Date(2027, 1, 9, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("CreateTransferSchedule: %v", err)
	}
	rows := l.ListTransferSchedules()
	if len(rows) != 1 {
		t.Fatalf("rows=%v, want one", rows)
	}
	rows[0].Status = ledger.ScheduleCancelled
	rows[0].AmountCents = 1
	got, err := l.GetTransferSchedule("rent")
	if err != nil {
		t.Fatalf("GetTransferSchedule: %v", err)
	}
	if got.Status != ledger.ScheduleActive || got.AmountCents != 5000 {
		t.Errorf("registry mutated through returned copy: %+v", got)
	}
	if _, err := l.ListTransferSchedulesByStatus(""); !errors.Is(err, ledger.ErrInvalidScheduleStatus) {
		t.Errorf("empty status err=%v, want ErrInvalidScheduleStatus", err)
	}
	if _, err := l.ListTransferSchedulesByStatus("bogus"); !errors.Is(err, ledger.ErrInvalidScheduleStatus) {
		t.Errorf("bogus status err=%v, want ErrInvalidScheduleStatus", err)
	}
}
