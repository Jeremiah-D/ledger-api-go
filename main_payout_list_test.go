package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// seedPayoutListServer drafts po-a (stays draft) and po-b (approved).
func seedPayoutListServer(t *testing.T) string {
	t.Helper()
	srv := seedPayoutServer(t)
	t.Cleanup(srv.Close)
	for _, id := range []string{"po-a", "po-b"} {
		code, body := postJSON(t, srv.URL+"/payouts",
			`{"id":"`+id+`","payee_account":"saver","amount_cents":10000,"destination":"FPS:6222000012345678","maker":"alice"}`)
		if code != http.StatusCreated {
			t.Fatalf("POST /payouts %s status = %d (body %v)", id, code, body)
		}
	}
	if code, body := postJSON(t, srv.URL+"/payouts/po-b/approve", `{"approver":"bob"}`); code != http.StatusOK {
		t.Fatalf("approve po-b status = %d (body %v)", code, body)
	}
	return srv.URL
}

func payoutListIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["payouts"].([]any)
	if !ok {
		t.Fatalf("payouts = %v, want a JSON array", body["payouts"])
	}
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids
}

func TestHTTPListPayoutsAll(t *testing.T) {
	url := seedPayoutListServer(t)
	code, body := getJSON(t, url+"/payouts")
	if code != http.StatusOK {
		t.Fatalf("GET /payouts status = %d, want 200 (body %v)", code, body)
	}
	if ids := payoutListIDs(t, body); len(ids) != 2 || ids[0] != "po-a" || ids[1] != "po-b" {
		t.Errorf("GET /payouts ids = %v, want [po-a po-b]", ids)
	}
	// Whitespace-only status means no filter.
	code, body = getJSON(t, url+"/payouts?status=%20")
	if code != http.StatusOK {
		t.Fatalf("GET /payouts?status=%%20 status = %d, want 200", code)
	}
	if ids := payoutListIDs(t, body); len(ids) != 2 {
		t.Errorf("whitespace status ids = %v, want both payouts", ids)
	}
}

func TestHTTPListPayoutsStatusDraft(t *testing.T) {
	url := seedPayoutListServer(t)
	code, body := getJSON(t, url+"/payouts?status=draft")
	if code != http.StatusOK {
		t.Fatalf("GET /payouts?status=draft status = %d, want 200", code)
	}
	if ids := payoutListIDs(t, body); len(ids) != 1 || ids[0] != "po-a" {
		t.Errorf("draft ids = %v, want [po-a]", ids)
	}
	code, body = getJSON(t, url+"/payouts?status=approved")
	if code != http.StatusOK {
		t.Fatalf("GET /payouts?status=approved status = %d, want 200", code)
	}
	if ids := payoutListIDs(t, body); len(ids) != 1 || ids[0] != "po-b" {
		t.Errorf("approved ids = %v, want [po-b]", ids)
	}
}

func TestHTTPListPayoutsInvalidStatus(t *testing.T) {
	url := seedPayoutListServer(t)
	code, body := getJSON(t, url+"/payouts?status=bogus")
	if code != http.StatusBadRequest {
		t.Fatalf("GET /payouts?status=bogus status = %d, want 400 (body %v)", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "invalid status") {
		t.Errorf("error = %q, want it to name invalid status", msg)
	}
}

func TestHTTPListPayoutsEmpty(t *testing.T) {
	srv := seedPayoutServer(t)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/payouts")
	if err != nil {
		t.Fatalf("GET /payouts: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"payouts":[]`) {
		t.Errorf("empty GET /payouts = %d %s, want 200 with {\"payouts\":[]}", resp.StatusCode, raw)
	}
}
