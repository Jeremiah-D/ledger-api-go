package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

func listedClosedPeriods(t *testing.T, url string) []string {
	t.Helper()
	code, body := getJSON(t, url+"/closed-periods")
	if code != http.StatusOK {
		t.Fatalf("GET /closed-periods status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {closed_periods}", body)
	}
	raw, ok := body["closed_periods"].([]any)
	if !ok {
		t.Fatalf("closed_periods = %v, want a JSON array", body["closed_periods"])
	}
	periods := make([]string, 0, len(raw))
	for _, item := range raw {
		periods = append(periods, item.(string))
	}
	return periods
}

func TestHTTPListClosedPeriodsEmpty(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/closed-periods")
	if err != nil {
		t.Fatalf("GET /closed-periods: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"closed_periods":[]`) {
		t.Errorf("body = %s, want empty array, never null", raw)
	}
	if got := listedClosedPeriods(t, srv.URL); len(got) != 0 {
		t.Errorf("periods = %v, want empty list", got)
	}
}

func TestHTTPListClosedPeriodsSortedAndReopen(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	t.Cleanup(srv.Close)
	for _, id := range []string{"2026-09", "2025-05", "2026-01"} {
		if code, body := postJSON(t, srv.URL+"/periods/"+id+"/close", ""); code != http.StatusOK {
			t.Fatalf("close %s status = %d, want 200 (body=%v)", id, code, body)
		}
	}
	want := []string{"2025-05", "2026-01", "2026-09"}
	if got := listedClosedPeriods(t, srv.URL); !reflect.DeepEqual(got, want) {
		t.Errorf("periods = %v, want %v (sorted ascending)", got, want)
	}
	if code, body := postJSON(t, srv.URL+"/periods/2026-01/reopen", ""); code != http.StatusOK {
		t.Fatalf("reopen status = %d, want 200 (body=%v)", code, body)
	}
	want = []string{"2025-05", "2026-09"}
	if got := listedClosedPeriods(t, srv.URL); !reflect.DeepEqual(got, want) {
		t.Errorf("periods after reopen = %v, want %v", got, want)
	}
}

func TestHTTPListClosedPeriodsPureRead(t *testing.T) {
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	if code, _ := postJSON(t, srv.URL+"/periods/2026-09/close", ""); code != http.StatusOK {
		t.Fatalf("close status = %d, want 200", code)
	}
	before := l.ClosedPeriods()
	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if got := listedClosedPeriods(t, srv.URL); !reflect.DeepEqual(got, before) {
			t.Fatalf("periods = %v, want %v", got, before)
		}
	}
	if after := l.ClosedPeriods(); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed closed periods: before=%v after=%v", before, after)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (listing must book nothing)", got, versionBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("Entries = %d, want %d", got, entriesBefore)
	}
	// The list route itself never closes a period: POST is refused
	// and the locked set is unchanged.
	resp, err := http.Post(srv.URL+"/closed-periods", "application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /closed-periods: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /closed-periods status = %d, want 405", resp.StatusCode)
	}
	if after := l.ClosedPeriods(); !reflect.DeepEqual(before, after) {
		t.Errorf("POST changed closed periods: before=%v after=%v", before, after)
	}
}
