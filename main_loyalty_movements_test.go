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

// seedLoyaltyMovementsServer builds a ledger with the gold
// and silver loyalty programs registered and no points
// issued; each test seeds its own.
func seedLoyaltyMovementsServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	for _, p := range []ledger.LoyaltyProgram{
		{Name: "gold", CentsPerPoint: 10, InactivityDays: 30, RevenueAccount: "revenue-loyalty", BreakageAccount: "breakage-loyalty"},
		{Name: "silver", CentsPerPoint: 5, InactivityDays: 30, RevenueAccount: "revenue-silver", BreakageAccount: "breakage-silver"},
	} {
		if err := l.RegisterLoyaltyProgram(p); err != nil {
			t.Fatalf("RegisterLoyaltyProgram %s: %v", p.Name, err)
		}
	}
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func listedLoyaltyMovements(t *testing.T, url, account, program string) []map[string]any {
	t.Helper()
	code, body := getJSON(t, url+"/loyalty-movements?account="+account+"&program="+program)
	if code != http.StatusOK {
		t.Fatalf("GET /loyalty-movements status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Fatalf("envelope keys = %v, want exactly {loyalty_movements}", body)
	}
	raw, ok := body["loyalty_movements"].([]any)
	if !ok {
		t.Fatalf("loyalty_movements = %v, want a JSON array", body["loyalty_movements"])
	}
	movements := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		movements = append(movements, item.(map[string]any))
	}
	return movements
}

func TestHTTPListLoyaltyMovementsUnknownPairEmpty(t *testing.T) {
	_, url := seedLoyaltyMovementsServer(t)
	resp, err := http.Get(url + "/loyalty-movements?account=acct-9999&program=gold")
	if err != nil {
		t.Fatalf("GET /loyalty-movements: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"loyalty_movements":[]`) {
		t.Errorf("body = %s, want empty array, never null", raw)
	}
	if got := listedLoyaltyMovements(t, url, "acct-9999", "gold"); len(got) != 0 {
		t.Errorf("movements = %v, want empty list", got)
	}
}

func TestHTTPListLoyaltyMovementsAccountAndProgramRequired(t *testing.T) {
	l, url := seedLoyaltyMovementsServer(t)
	if _, err := l.IssuePoints("acct-1", 250, "gold"); err != nil {
		t.Fatalf("IssuePoints: %v", err)
	}
	for _, suffix := range []string{
		"/loyalty-movements",
		"/loyalty-movements?account=acct-1",
		"/loyalty-movements?program=gold",
		"/loyalty-movements?account=&program=gold",
		"/loyalty-movements?account=acct-1&program=",
		"/loyalty-movements?account=%20%20&program=gold",
		"/loyalty-movements?account=acct-1&program=%20%20",
	} {
		code, body := getJSON(t, url+suffix)
		if code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (body=%v)", suffix, code, body)
		}
		if _, leaked := body["loyalty_movements"]; leaked {
			t.Errorf("GET %s leaked movements without both filters: %v", suffix, body)
		}
	}
}

func TestHTTPListLoyaltyMovementsAppendOrderFiltered(t *testing.T) {
	l, url := seedLoyaltyMovementsServer(t)
	if _, err := l.IssuePoints("acct-1", 250, "gold"); err != nil {
		t.Fatalf("IssuePoints acct-1 gold: %v", err)
	}
	if _, err := l.IssuePoints("acct-2", 100, "gold"); err != nil {
		t.Fatalf("IssuePoints acct-2 gold: %v", err)
	}
	if _, err := l.IssuePoints("acct-1", 40, "silver"); err != nil {
		t.Fatalf("IssuePoints acct-1 silver: %v", err)
	}
	if _, err := l.RedeemPoints("acct-1", 50, "gold"); err != nil {
		t.Fatalf("RedeemPoints acct-1 gold: %v", err)
	}
	// Sweep 40 days out: every balance is past the 30-day
	// inactivity window, so acct-1's remaining 200 gold
	// points expire into breakage.
	l.ExpirePoints(time.Now().UTC().AddDate(0, 0, 40))
	got := listedLoyaltyMovements(t, url, "acct-1", "gold")
	type row struct {
		kind        string
		points      float64
		cashCents   float64
		cashAccount string
	}
	want := []row{
		{"issue", 250, 0, ""},
		{"redeem", 50, 500, "revenue-loyalty"},
		{"expire", 200, 2000, "breakage-loyalty"},
	}
	if len(got) != len(want) {
		t.Fatalf("movements = %v, want %d rows for acct-1/gold only", got, len(want))
	}
	for i, w := range want {
		if got[i]["kind"] != w.kind || got[i]["account"] != "acct-1" ||
			got[i]["program"] != "gold" || got[i]["points"] != w.points ||
			got[i]["cash_cents"] != w.cashCents || got[i]["cash_account"] != w.cashAccount {
			t.Errorf("row %d = %v, want kind=%s account=acct-1 program=gold points=%v cash_cents=%v cash_account=%s",
				i, got[i], w.kind, w.points, w.cashCents, w.cashAccount)
		}
		if at, ok := got[i]["at"].(string); !ok || at == "" {
			t.Errorf("row %d at = %v, want a timestamp string", i, got[i]["at"])
		}
		if _, leaked := got[i]["cardholder"]; leaked {
			t.Errorf("row %d leaks cardholder identity: %v", i, got[i])
		}
	}
	// The other account and the other program stay under
	// their own filters.
	other := listedLoyaltyMovements(t, url, "acct-2", "gold")
	if len(other) != 2 || other[0]["kind"] != "issue" || other[1]["kind"] != "expire" {
		t.Errorf("acct-2/gold movements = %v, want issue + expire", other)
	}
	silver := listedLoyaltyMovements(t, url, "acct-1", "silver")
	if len(silver) != 2 || silver[0]["points"] != float64(40) || silver[1]["kind"] != "expire" {
		t.Errorf("acct-1/silver movements = %v, want issue 40 + expire", silver)
	}
}

func TestHTTPListLoyaltyMovementsPureRead(t *testing.T) {
	l, url := seedLoyaltyMovementsServer(t)
	if _, err := l.IssuePoints("acct-1", 250, "gold"); err != nil {
		t.Fatalf("IssuePoints: %v", err)
	}
	if _, err := l.RedeemPoints("acct-1", 50, "gold"); err != nil {
		t.Fatalf("RedeemPoints: %v", err)
	}
	before := l.LoyaltyMovements("acct-1", "gold")
	balanceBefore := l.PointsBalance("acct-1", "gold")
	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if got := listedLoyaltyMovements(t, url, "acct-1", "gold"); len(got) != len(before) {
			t.Fatalf("movements = %v, want %d rows", got, len(before))
		}
	}
	if after := l.LoyaltyMovements("acct-1", "gold"); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed movements: before=%v after=%v", before, after)
	}
	if got := l.PointsBalance("acct-1", "gold"); got != balanceBefore {
		t.Errorf("PointsBalance = %d, want %d (listing must issue/redeem/expire nothing)", got, balanceBefore)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (listing must book nothing)", got, versionBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("Entries = %d, want %d", got, entriesBefore)
	}
	// The list route itself never issues or redeems: POST is
	// refused and the movement log is unchanged.
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	resp, err := http.Post(srv.URL+"/loyalty-movements?account=acct-1&program=gold", "application/json", strings.NewReader(""))
	if err != nil {
		t.Fatalf("POST /loyalty-movements: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /loyalty-movements status = %d, want 405", resp.StatusCode)
	}
	if after := l.LoyaltyMovements("acct-1", "gold"); !reflect.DeepEqual(before, after) {
		t.Errorf("POST changed movements: before=%v after=%v", before, after)
	}
}
