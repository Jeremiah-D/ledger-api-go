package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// seedDisputeListServer raises d1 (open) and d2 (resolved) on t1.
func seedDisputeListServer(t *testing.T) string {
	t.Helper()
	srv := seedDisputeServer(t)
	t.Cleanup(srv.Close)
	for _, id := range []string{"d1", "d2"} {
		code, body := postJSON(t, srv.URL+"/disputes",
			`{"dispute_id":"`+id+`","transfer_id":"t1","reason_code":"unauthorized","amount_cents":1000}`)
		if code != http.StatusCreated {
			t.Fatalf("POST /disputes %s status = %d (body %v)", id, code, body)
		}
	}
	if code, body := postJSON(t, srv.URL+"/disputes/d2/resolve", `{"uphold":false}`); code != http.StatusOK {
		t.Fatalf("resolve d2 status = %d (body %v)", code, body)
	}
	return srv.URL
}

func disputeIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["disputes"].([]any)
	if !ok {
		t.Fatalf("disputes = %v, want a JSON array", body["disputes"])
	}
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids
}

func TestHTTPListDisputesAll(t *testing.T) {
	url := seedDisputeListServer(t)
	code, body := getJSON(t, url+"/disputes")
	if code != http.StatusOK {
		t.Fatalf("GET /disputes status = %d, want 200 (body %v)", code, body)
	}
	if ids := disputeIDs(t, body); len(ids) != 2 || ids[0] != "d1" || ids[1] != "d2" {
		t.Errorf("GET /disputes ids = %v, want [d1 d2]", ids)
	}
}

func TestHTTPListDisputesStatusOpen(t *testing.T) {
	url := seedDisputeListServer(t)
	code, body := getJSON(t, url+"/disputes?status=open")
	if code != http.StatusOK {
		t.Fatalf("GET /disputes?status=open status = %d, want 200", code)
	}
	if ids := disputeIDs(t, body); len(ids) != 1 || ids[0] != "d1" {
		t.Errorf("open ids = %v, want [d1]", ids)
	}
	code, body = getJSON(t, url+"/disputes?status=resolved")
	if code != http.StatusOK {
		t.Fatalf("GET /disputes?status=resolved status = %d, want 200", code)
	}
	if ids := disputeIDs(t, body); len(ids) != 1 || ids[0] != "d2" {
		t.Errorf("resolved ids = %v, want [d2]", ids)
	}
}

func TestHTTPListDisputesInvalidStatus(t *testing.T) {
	url := seedDisputeListServer(t)
	code, body := getJSON(t, url+"/disputes?status=bogus")
	if code != http.StatusBadRequest {
		t.Fatalf("GET /disputes?status=bogus status = %d, want 400 (body %v)", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "invalid status") {
		t.Errorf("error = %q, want it to name invalid status", msg)
	}
}

func TestHTTPListDisputesEmpty(t *testing.T) {
	srv := seedDisputeServer(t)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/disputes")
	if err != nil {
		t.Fatalf("GET /disputes: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"disputes":[]`) {
		t.Errorf("empty GET /disputes = %d %s, want 200 with {\"disputes\":[]}", resp.StatusCode, raw)
	}
}
