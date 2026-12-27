package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// doPIIActor issues a request with an x-ledger-actor identity, which
// the maker-checker erasure flow keys on.
func doPIIActor(t *testing.T, method, url, actor, payload string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if actor != "" {
		req.Header.Set("x-ledger-actor", actor)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode %s %s: %v", method, url, err)
	}
	return resp.StatusCode, body
}

func filePIIErasure(t *testing.T, srv *httptest.Server, actor string) string {
	t.Helper()
	code, body := doPIIActor(t, http.MethodPost, srv.URL+"/pii/erase", actor, `{"account":"cash","fields":["memo","holder_name"]}`)
	if code != http.StatusAccepted {
		t.Fatalf("POST /pii/erase = %d: %v", code, body)
	}
	return body["request"].(map[string]any)["id"].(string)
}

func TestGetPIIErasurePending(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	id := filePIIErasure(t, srv, "alice")

	code, body := doKeyed(t, http.MethodGet, srv.URL+"/pii/erasures/"+id, "", "")
	if code != http.StatusOK {
		t.Fatalf("GET /pii/erasures/{id} = %d: %v", code, body)
	}
	req, ok := body["request"].(map[string]any)
	if !ok {
		t.Fatalf("body = %v, want request envelope", body)
	}
	if req["id"] != id || req["account"] != "cash" || req["status"] != "pending" || req["requested_by"] != "alice" {
		t.Fatalf("request = %v", req)
	}
	fields, ok := req["fields"].([]any)
	if !ok || len(fields) != 2 || fields[0] != "holder_name" || fields[1] != "memo" {
		t.Fatalf("fields = %v", req["fields"])
	}
	if req["requested_at"] == nil || req["requested_at"] == "" {
		t.Fatalf("requested_at missing: %v", req)
	}
	if _, present := req["reviewer"]; present {
		t.Fatalf("pending request carries reviewer: %v", req)
	}
}

func TestGetPIIErasureAfterApprove(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	id := filePIIErasure(t, srv, "alice")
	if code, body := doPIIActor(t, http.MethodPost, srv.URL+"/pii/erase/"+id+"/approve", "bob", ""); code != http.StatusOK {
		t.Fatalf("approve = %d: %v", code, body)
	}

	code, body := doKeyed(t, http.MethodGet, srv.URL+"/pii/erasures/"+id, "", "")
	if code != http.StatusOK {
		t.Fatalf("GET approved = %d: %v", code, body)
	}
	req := body["request"].(map[string]any)
	if req["status"] != "approved" || req["reviewer"] != "bob" {
		t.Fatalf("request = %v, want approved by bob", req)
	}
	if req["reviewed_at"] == nil || req["reviewed_at"] == "" {
		t.Fatalf("reviewed_at missing: %v", req)
	}
}

func TestGetPIIErasureAfterReject(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	id := filePIIErasure(t, srv, "alice")
	if code, body := doPIIActor(t, http.MethodPost, srv.URL+"/pii/erase/"+id+"/reject", "bob", `{"reason":"legal hold"}`); code != http.StatusOK {
		t.Fatalf("reject = %d: %v", code, body)
	}

	code, body := doKeyed(t, http.MethodGet, srv.URL+"/pii/erasures/"+id, "", "")
	if code != http.StatusOK {
		t.Fatalf("GET rejected = %d: %v", code, body)
	}
	req := body["request"].(map[string]any)
	if req["status"] != "rejected" || req["reviewer"] != "bob" || req["reason"] != "legal hold" {
		t.Fatalf("request = %v, want rejected by bob with reason", req)
	}
}

func TestGetPIIErasureUnknown(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	code, body := doKeyed(t, http.MethodGet, srv.URL+"/pii/erasures/nope", "", "")
	if code != http.StatusNotFound {
		t.Fatalf("GET unknown = %d: %v, want 404", code, body)
	}
	if body["error"] != ledger.ErrErasureNotFound.Error() {
		t.Fatalf("error = %v, want %q", body["error"], ledger.ErrErasureNotFound.Error())
	}
}

func TestGetPIIErasureMethodNotAllowed(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	id := filePIIErasure(t, srv, "alice")
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		req, err := http.NewRequest(method, srv.URL+"/pii/erasures/"+id, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s /pii/erasures/{id} = %d, want 405", method, resp.StatusCode)
		}
	}
}

func TestGetPIIErasureReadOnly(t *testing.T) {
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	id := filePIIErasure(t, srv, "alice")

	version, erasureVersion := l.Version(), l.ErasureVersion()
	for i := 0; i < 3; i++ {
		if code, body := doKeyed(t, http.MethodGet, srv.URL+"/pii/erasures/"+id, "", ""); code != http.StatusOK {
			t.Fatalf("GET #%d = %d: %v", i, code, body)
		}
	}
	if l.Version() != version || l.ErasureVersion() != erasureVersion {
		t.Fatalf("read mutated versions: %d/%d -> %d/%d", version, erasureVersion, l.Version(), l.ErasureVersion())
	}
	if got := l.ErasureRecords("cash"); len(got) != 0 {
		t.Fatalf("read produced tombstones: %v", got)
	}
	if req, ok := l.GetErasureRequest(id); !ok || req.Status != "pending" {
		t.Fatalf("request after reads = %+v ok=%v, want still pending", req, ok)
	}
}

func TestGetPIIErasureScopedAuth(t *testing.T) {
	srv := newAPIKeyTestServer(t)
	root := bootstrapKey(t, srv, "admin:keys")
	code, body := doKeyed(t, http.MethodPost, srv.URL+"/api-keys", root, `{"name":"auditor","scopes":["admin:audit"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create auditor = %d: %v", code, body)
	}
	auditor := body["secret"].(string)
	code, body = doKeyed(t, http.MethodPost, srv.URL+"/api-keys", root, `{"name":"reader","scopes":["read:ledger"]}`)
	if code != http.StatusCreated {
		t.Fatalf("create reader = %d: %v", code, body)
	}
	reader := body["secret"].(string)

	code, body = doKeyed(t, http.MethodPost, srv.URL+"/pii/erase", auditor, `{"account":"cash","fields":["memo"]}`)
	if code != http.StatusAccepted {
		t.Fatalf("file as auditor = %d: %v", code, body)
	}
	id := body["request"].(map[string]any)["id"].(string)

	// /pii/* needs admin:audit even for the read-back: read:ledger 403s.
	if code, _ := doKeyed(t, http.MethodGet, srv.URL+"/pii/erasures/"+id, reader, ""); code != http.StatusForbidden {
		t.Fatalf("reader GET = %d, want 403", code)
	}
	if code, _ := doKeyed(t, http.MethodGet, srv.URL+"/pii/erasures/"+id, auditor, ""); code != http.StatusOK {
		t.Fatalf("auditor GET = %d, want 200", code)
	}
}
