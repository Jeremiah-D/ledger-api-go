package main

import (
	"net/http"
	"testing"
)

// LG-609: GET /disputes/{id}/representment reads back the submitted
// evidence package (and, after adjudication, the decision) so the
// operator/arbiter does not depend on the submission response.

func TestHTTPGetRepresentmentUnknownDispute(t *testing.T) {
	srv := seedRepresentmentServer(t)
	defer srv.Close()

	code, body := getJSON(t, srv.URL+"/disputes/nope/representment")
	if code != http.StatusNotFound {
		t.Fatalf("GET unknown dispute representment = %d, want 404 (body %v)", code, body)
	}
	if body["error"] != "ledger: dispute not found" {
		t.Errorf("error = %v, want dispute-not-found message", body["error"])
	}
}

func TestHTTPGetRepresentmentNotSubmitted(t *testing.T) {
	srv := seedRepresentmentServer(t)
	defer srv.Close()

	// d1 exists but no evidence was submitted: also 404, but the
	// message must distinguish it from an unknown dispute.
	code, body := getJSON(t, srv.URL+"/disputes/d1/representment")
	if code != http.StatusNotFound {
		t.Fatalf("GET unsubmitted representment = %d, want 404 (body %v)", code, body)
	}
	if body["error"] != "ledger: dispute has no representment submitted" {
		t.Errorf("error = %v, want no-representment-submitted message", body["error"])
	}
}

func TestHTTPGetRepresentmentAfterSubmit(t *testing.T) {
	srv := seedRepresentmentServer(t)
	defer srv.Close()

	if code, body := postJSON(t, srv.URL+"/disputes/d1/representment",
		`{"document_hashes":["sha256:receipt-001","sha256:pod-002"],"statement":"delivered, signed"}`); code != http.StatusCreated {
		t.Fatalf("submit status = %d, want 201 (body %v)", code, body)
	}

	code, body := getJSON(t, srv.URL+"/disputes/d1/representment")
	if code != http.StatusOK {
		t.Fatalf("GET representment = %d, want 200 (body %v)", code, body)
	}
	rep, ok := body["representment"].(map[string]any)
	if !ok {
		t.Fatalf("body = %v, want representment envelope", body)
	}
	if rep["dispute_id"] != "d1" || rep["statement"] != "delivered, signed" || rep["adjudicated"] != false {
		t.Errorf("representment = %v, want d1 package unadjudicated", rep)
	}
	hashes, ok := rep["document_hashes"].([]any)
	if !ok || len(hashes) != 2 || hashes[0] != "sha256:receipt-001" || hashes[1] != "sha256:pod-002" {
		t.Errorf("document_hashes = %v, want both submitted hashes", rep["document_hashes"])
	}
	if rep["submitted_at"] == "" || rep["submitted_at"] == nil ||
		rep["window_expires_at"] == "" || rep["window_expires_at"] == nil {
		t.Errorf("representment = %v, want submitted_at and window_expires_at set", rep)
	}
}

func TestHTTPGetRepresentmentStatementOnlyHashesEmpty(t *testing.T) {
	srv := seedRepresentmentServer(t)
	defer srv.Close()

	if code, body := postJSON(t, srv.URL+"/disputes/d1/representment",
		`{"statement":"authorized in writing"}`); code != http.StatusCreated {
		t.Fatalf("submit status = %d, want 201 (body %v)", code, body)
	}

	code, body := getJSON(t, srv.URL+"/disputes/d1/representment")
	if code != http.StatusOK {
		t.Fatalf("GET representment = %d, want 200 (body %v)", code, body)
	}
	rep := body["representment"].(map[string]any)
	hashes, ok := rep["document_hashes"].([]any)
	if !ok || len(hashes) != 0 {
		t.Errorf("document_hashes = %v, want [] (never null) for statement-only package", rep["document_hashes"])
	}
}

func TestHTTPGetRepresentmentAfterAdjudication(t *testing.T) {
	srv := seedRepresentmentServer(t)
	defer srv.Close()

	if code, _ := postJSON(t, srv.URL+"/disputes/d1/representment",
		`{"document_hashes":["sha256:x"],"statement":"s"}`); code != http.StatusCreated {
		t.Fatalf("submit status = %d, want 201", code)
	}
	if code, body := postJSON(t, srv.URL+"/disputes/d1/adjudicate",
		`{"decision":"reverse","adjudicator":"ops-alice"}`); code != http.StatusOK {
		t.Fatalf("adjudicate status = %d, want 200 (body %v)", code, body)
	}

	// The adjudicated package stays readable with its terminal state.
	code, body := getJSON(t, srv.URL+"/disputes/d1/representment")
	if code != http.StatusOK {
		t.Fatalf("GET adjudicated representment = %d, want 200 (body %v)", code, body)
	}
	rep := body["representment"].(map[string]any)
	if rep["adjudicated"] != true || rep["decision"] != "reverse" || rep["adjudicator"] != "ops-alice" {
		t.Errorf("representment = %v, want adjudicated reverse by ops-alice", rep)
	}
	if rep["adjudicated_at"] == "" || rep["adjudicated_at"] == nil {
		t.Errorf("representment = %v, want adjudicated_at set", rep)
	}
}

func TestHTTPGetRepresentmentMethodNotAllowed(t *testing.T) {
	srv := seedRepresentmentServer(t)
	defer srv.Close()

	req, err := http.NewRequest(http.MethodDelete, srv.URL+"/disputes/d1/representment", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE representment = %d, want 405", resp.StatusCode)
	}
}
