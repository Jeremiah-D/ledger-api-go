package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedVANGetServer registers van-cust-1 and van-cust-2, both
// attributing to merchant (mapping version 2), and returns the ledger
// alongside the server URL so tests can assert the readback changed
// nothing.
func seedVANGetServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	for _, van := range []ledger.AccountID{"van-cust-1", "van-cust-2"} {
		if err := l.RegisterVirtualAccount(van, "merchant"); err != nil {
			t.Fatalf("RegisterVirtualAccount %s: %v", van, err)
		}
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func getVANRow(t *testing.T, url, van string) (map[string]any, float64) {
	t.Helper()
	code, body := getJSON(t, url+"/virtual-accounts/"+van)
	if code != http.StatusOK {
		t.Fatalf("GET /virtual-accounts/%s status = %d, want 200 (body=%v)", van, code, body)
	}
	if len(body) != 2 {
		t.Fatalf("envelope keys = %v, want exactly {virtual_account, version}", body)
	}
	row, ok := body["virtual_account"].(map[string]any)
	if !ok {
		t.Fatalf("virtual_account = %v, want a JSON object", body["virtual_account"])
	}
	version, ok := body["version"].(float64)
	if !ok {
		t.Fatalf("version = %v, want a number", body["version"])
	}
	return row, version
}

func TestHTTPGetVirtualAccountFields(t *testing.T) {
	_, url := seedVANGetServer(t)
	row, version := getVANRow(t, url, "van-cust-1")
	if len(row) != 2 || row["van"] != "van-cust-1" || row["parent"] != "merchant" {
		t.Errorf("row = %v, want exactly {van: van-cust-1, parent: merchant}", row)
	}
	if version != 2 {
		t.Errorf("version = %v, want 2 (two registrations)", version)
	}
}

func TestHTTPGetVirtualAccountReparentFollows(t *testing.T) {
	_, url := seedVANGetServer(t)
	if code, body := postJSON(t, url+"/virtual-accounts",
		`{"van":"van-cust-1","parent":"merchant-2"}`); code != http.StatusOK {
		t.Fatalf("re-register status = %d (body=%v)", code, body)
	}
	row, version := getVANRow(t, url, "van-cust-1")
	if row["parent"] != "merchant-2" {
		t.Errorf("row = %v, want parent merchant-2 after re-registering", row)
	}
	if version != 3 {
		t.Errorf("version = %v, want 3 (re-parenting bumps the counter)", version)
	}
	// The sibling mapping is untouched.
	if row, _ := getVANRow(t, url, "van-cust-2"); row["parent"] != "merchant" {
		t.Errorf("sibling row = %v, want parent merchant", row)
	}
}

func TestHTTPGetVirtualAccountAfterUnregister404(t *testing.T) {
	l := ledger.New()
	if err := l.RegisterVirtualAccount("van-solo", "merchant"); err != nil {
		t.Fatalf("RegisterVirtualAccount: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()
	if code, body := deleteJSON(t, srv.URL+"/virtual-accounts/van-solo"); code != http.StatusOK || body["deleted"] != true {
		t.Fatalf("DELETE van-solo: status=%d body=%v", code, body)
	}
	// The single read distinguishes "no longer registered" with a 404,
	// where the list filter for the same parent just goes empty.
	code, body := getJSON(t, srv.URL+"/virtual-accounts/van-solo")
	if code != http.StatusNotFound {
		t.Fatalf("GET unregistered status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != ledger.ErrVANNotFound.Error() {
		t.Errorf("error = %v, want %q", body["error"], ledger.ErrVANNotFound.Error())
	}
	list, _ := getVANList(t, srv.URL+"/virtual-accounts?parent=merchant")
	wantVANs(t, list)
	if list.Version != 2 {
		t.Errorf("list version = %d, want 2 (register + unregister)", list.Version)
	}
}

func TestHTTPGetVirtualAccountUnknown404(t *testing.T) {
	_, url := seedVANGetServer(t)
	code, body := getJSON(t, url+"/virtual-accounts/van-nope")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["error"] != "ledger: virtual account not found" {
		t.Errorf("error = %v, want %q", body["error"], "ledger: virtual account not found")
	}
	// Case is never normalized: a differently-cased VAN is unknown.
	if code, _ := getJSON(t, url+"/virtual-accounts/VAN-CUST-1"); code != http.StatusNotFound {
		t.Errorf("uppercase VAN status = %d, want 404 (exact match)", code)
	}
}

func TestHTTPGetVirtualAccountBlank400(t *testing.T) {
	_, url := seedVANGetServer(t)
	code, body := getJSON(t, url+"/virtual-accounts/%20%20")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%v)", code, body)
	}
	if body["error"] != "van is required" {
		t.Errorf("error = %v, want %q", body["error"], "van is required")
	}
	// Surrounding whitespace is trimmed before matching.
	if row, _ := getVANRow(t, url, "%20van-cust-1%20"); row["van"] != "van-cust-1" {
		t.Errorf("row = %v, want trimmed VAN to match van-cust-1", row)
	}
}

func TestHTTPGetVirtualAccountNonGET405(t *testing.T) {
	l, url := seedVANGetServer(t)
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodPost} {
		req, err := http.NewRequest(method, url+"/virtual-accounts/van-cust-1", strings.NewReader(""))
		if err != nil {
			t.Fatalf("NewRequest %s: %v", method, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /virtual-accounts/van-cust-1: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
	if parent, ok := l.VirtualAccountParent("van-cust-1"); !ok || parent != "merchant" {
		t.Errorf("mapping = %q, %v, want van-cust-1 still attributing to merchant", parent, ok)
	}
	if got := l.VirtualAccountVersion(); got != 2 {
		t.Errorf("VirtualAccountVersion = %d, want 2 (refused writes bump nothing)", got)
	}
}

func TestHTTPGetVirtualAccountPureRead(t *testing.T) {
	dir := t.TempDir()
	al, err := ledger.NewAuditLog(dir)
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	l := ledger.New(ledger.WithAuditLog(al))
	if err := l.RegisterVirtualAccount("van-cust-1", "merchant"); err != nil {
		t.Fatalf("RegisterVirtualAccount: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	versionBefore := l.Version()
	mappingBefore := l.VirtualAccountVersion()
	entriesBefore := len(l.Entries())
	listBefore := l.ListVirtualAccounts()
	var first map[string]any
	for i := 0; i < 3; i++ {
		row, version := getVANRow(t, srv.URL, "van-cust-1")
		if version != float64(mappingBefore) {
			t.Errorf("read %d version = %v, want %d", i, version, mappingBefore)
		}
		if first == nil {
			first = row
		} else if !reflect.DeepEqual(first, row) {
			t.Errorf("read %d = %v, want stable %v", i, row, first)
		}
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (readback must book nothing)", got, versionBefore)
	}
	if got := l.VirtualAccountVersion(); got != mappingBefore {
		t.Errorf("VirtualAccountVersion = %d, want %d", got, mappingBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("Entries = %d, want %d", got, entriesBefore)
	}
	if got := l.ListVirtualAccounts(); !reflect.DeepEqual(listBefore, got) {
		t.Errorf("list = %v, want unchanged %v", got, listBefore)
	}
	// No audit event beyond the registration itself.
	if err := al.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	events, corrupt, err := ledger.ReadAuditLog(dir, time.Now().UTC().Format("2006-01-02"))
	if err != nil {
		t.Fatalf("ReadAuditLog: %v", err)
	}
	if corrupt != 0 {
		t.Fatalf("corrupt = %d", corrupt)
	}
	ops := make([]string, 0, len(events))
	for _, ev := range events {
		ops = append(ops, ev.Op)
	}
	if want := []string{"audit_signing_disabled", "virtual_account_registered"}; !reflect.DeepEqual(ops, want) {
		t.Errorf("audit ops = %v, want %v (readback emits none)", ops, want)
	}
}

func TestHTTPGetVirtualAccountNoAttribution(t *testing.T) {
	l, url := seedVANGetServer(t)
	if code, body := postJSON(t, url+"/transfers",
		`{"transfer_id":"vg1","from_account":"payer","to_account":"van-cust-1","amount_cents":4200,"currency":"USD"}`); code != http.StatusCreated {
		t.Fatalf("transfer to VAN: status=%d body=%v", code, body)
	}
	parentBefore := l.Balance("merchant")
	entriesBefore := l.Entries()
	attributionsBefore := l.VANAttributionCount()
	if parentBefore != 4200 || attributionsBefore != 1 {
		t.Fatalf("seed: parent balance = %d, attributions = %d, want 4200 and 1", parentBefore, attributionsBefore)
	}
	for i := 0; i < 2; i++ {
		getVANRow(t, url, "van-cust-1")
	}
	if got := l.Balance("merchant"); got != parentBefore {
		t.Errorf("parent balance = %d, want %d (single read must not attribute)", got, parentBefore)
	}
	if got := l.Balance("van-cust-1"); got != 0 {
		t.Errorf("VAN balance = %d, want 0", got)
	}
	if got := l.Entries(); !reflect.DeepEqual(entriesBefore, got) {
		t.Errorf("journal changed across single reads: %v -> %v", entriesBefore, got)
	}
	if got := l.VANAttributionCount(); got != attributionsBefore {
		t.Errorf("VANAttributionCount = %d, want %d", got, attributionsBefore)
	}
}
