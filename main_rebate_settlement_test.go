package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// rebateSettlementTestServer builds a server whose ledger has
// a two-band rebate ladder installed, ready to record maker
// trades and settle months through the Go API.
func rebateSettlementTestServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	if err := l.SetRebateTiers([]ledger.RebateTier{
		{MinVolumeCents: 0, RebateBps: 0},
		{MinVolumeCents: 1000000, RebateBps: 50},
	}); err != nil {
		t.Fatalf("SetRebateTiers: %v", err)
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

// listedRebateSettlement fetches the LG-600 list for one
// month and returns its rows and settled flag, asserting the
// envelope holds exactly the rebate_settlement/settled keys.
func listedRebateSettlement(t *testing.T, url, month string) ([]map[string]any, bool) {
	t.Helper()
	code, body := getJSON(t, url+"/rebate-settlement?month="+month)
	if code != http.StatusOK {
		t.Fatalf("GET /rebate-settlement status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 2 {
		t.Fatalf("envelope keys = %v, want exactly {rebate_settlement, settled}", body)
	}
	raw, ok := body["rebate_settlement"].([]any)
	if !ok {
		t.Fatalf("rebate_settlement = %v, want a JSON array", body["rebate_settlement"])
	}
	settled, ok := body["settled"].(bool)
	if !ok {
		t.Fatalf("settled = %v, want a bool", body["settled"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows, settled
}

func TestHTTPListRebateSettlementMonthRequiredAndWellFormed(t *testing.T) {
	_, url := rebateSettlementTestServer(t)
	for _, suffix := range []string{
		"/rebate-settlement",
		"/rebate-settlement?month=",
		"/rebate-settlement?month=%20%20",
		"/rebate-settlement?month=2026-13",
		"/rebate-settlement?month=2026/11",
		"/rebate-settlement?month=nov",
	} {
		code, body := getJSON(t, url+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", suffix, code, body)
		}
		if _, leaked := body["rebate_settlement"]; leaked {
			t.Errorf("GET %s leaked a schedule without a valid month: %v", suffix, body)
		}
	}
}

func TestHTTPListRebateSettlementUnsettledVsSettledEmpty(t *testing.T) {
	l, url := rebateSettlementTestServer(t)
	// An unsettled month is 200 [] with settled=false, never
	// null, never 404.
	resp, err := http.Get(url + "/rebate-settlement?month=2026-10")
	if err != nil {
		t.Fatalf("GET /rebate-settlement: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unsettled status = %d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"rebate_settlement":[]`) ||
		!strings.Contains(string(raw), `"settled":false`) {
		t.Errorf("unsettled body = %s, want empty array and settled:false", raw)
	}
	// A settled zero-activity month is the same empty array
	// but settled=true.
	if _, err := l.SettleMakerRebates("2026-09"); err != nil {
		t.Fatalf("SettleMakerRebates: %v", err)
	}
	rows, settled := listedRebateSettlement(t, url, "2026-09")
	if !settled || len(rows) != 0 {
		t.Errorf("settled empty month = rows %v settled %v, want [] true", rows, settled)
	}
}

func TestHTTPListRebateSettlementAccountOrderWithWash(t *testing.T) {
	l, url := rebateSettlementTestServer(t)
	at := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	// Record maker-b first so account order cannot be
	// insertion order.
	trades := []struct {
		maker, counterparty ledger.AccountID
		amount              int64
	}{
		{"maker-b", "taker-1", 500000},
		{"maker-a", "taker-1", 2000000},
		{"maker-a", "maker-a", 300000}, // wash: excluded, disclosed
	}
	for _, tr := range trades {
		if _, err := l.RecordMakerTrade(tr.maker, tr.counterparty, tr.amount, at); err != nil {
			t.Fatalf("RecordMakerTrade %s: %v", tr.maker, err)
		}
	}
	if _, err := l.SettleMakerRebates("2026-11"); err != nil {
		t.Fatalf("SettleMakerRebates: %v", err)
	}

	rows, settled := listedRebateSettlement(t, url, "2026-11")
	if !settled {
		t.Fatalf("settled = false, want true")
	}
	want := []map[string]any{
		{
			"account": "maker-a", "month": "2026-11",
			"volume_cents": float64(2000000), "tier_index": float64(1),
			"rebate_bps": float64(50), "rebate_cents": float64(10000),
			"wash_excluded_cents": float64(300000), "wash_excluded_trades": float64(1),
		},
		{
			"account": "maker-b", "month": "2026-11",
			"volume_cents": float64(500000), "tier_index": float64(0),
			"rebate_bps": float64(0), "rebate_cents": float64(0),
			"wash_excluded_cents": float64(0), "wash_excluded_trades": float64(0),
		},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
}

func TestHTTPListRebateSettlementPureRead(t *testing.T) {
	l, url := rebateSettlementTestServer(t)
	// Reading an unsettled month must not settle or close
	// it: a fill for that month still records afterwards.
	if _, settled := listedRebateSettlement(t, url, "2026-10"); settled {
		t.Fatalf("2026-10 settled = true before any settlement")
	}
	at := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	if _, err := l.RecordMakerTrade("maker-a", "taker-1", 2000000, at); err != nil {
		t.Fatalf("RecordMakerTrade after read: %v (read closed the month?)", err)
	}
	if _, err := l.SettleMakerRebates("2026-10"); err != nil {
		t.Fatalf("SettleMakerRebates: %v", err)
	}

	before, _ := listedRebateSettlement(t, url, "2026-10")
	for i := 0; i < 3; i++ {
		if got, _ := listedRebateSettlement(t, url, "2026-10"); !reflect.DeepEqual(before, got) {
			t.Fatalf("listing %d changed schedule: before=%v after=%v", i, before, got)
		}
	}
	// The list route itself settles nothing: POST is refused
	// and the schedule is unchanged.
	resp, err := http.Post(url+"/rebate-settlement?month=2026-10",
		"application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /rebate-settlement: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /rebate-settlement status = %d, want 405", resp.StatusCode)
	}
	if got, _ := listedRebateSettlement(t, url, "2026-10"); !reflect.DeepEqual(before, got) {
		t.Errorf("POST changed schedule: before=%v after=%v", before, got)
	}
}
