package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedFtpCurvesServer builds a ledger with no FTP curves; each
// test seeds its own.
func seedFtpCurvesServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func ftpCurveRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["ftp_curves"].([]any)
	if !ok {
		t.Fatalf("ftp_curves = %v, want a JSON array", body["ftp_curves"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func mustSetFtpCurveHTTP(t *testing.T, l *ledger.Ledger, currency string, points []ledger.FtpTenorPoint) {
	t.Helper()
	if _, err := l.SetFtpCurve(currency, points); err != nil {
		t.Fatalf("SetFtpCurve %s: %v", currency, err)
	}
}

// seedThreeFtpCurves installs curves in scrambled currency order.
func seedThreeFtpCurves(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	mustSetFtpCurveHTTP(t, l, "USD", []ledger.FtpTenorPoint{
		{TenorMonths: 12, RateBps: 500}, {TenorMonths: 1, RateBps: 100},
	})
	mustSetFtpCurveHTTP(t, l, "EUR", []ledger.FtpTenorPoint{
		{TenorMonths: 6, RateBps: 250},
	})
	mustSetFtpCurveHTTP(t, l, "GBP", []ledger.FtpTenorPoint{
		{TenorMonths: 3, RateBps: 180}, {TenorMonths: 24, RateBps: 420},
	})
}

func TestHTTPListFtpCurvesEmpty(t *testing.T) {
	_, url := seedFtpCurvesServer(t)
	code, body := getJSON(t, url+"/ftp-curves")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {ftp_curves}", body)
	}
	if rows := ftpCurveRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListFtpCurvesRowShapeAndOrder(t *testing.T) {
	l, url := seedFtpCurvesServer(t)
	seedThreeFtpCurves(t, l)
	code, body := getJSON(t, url+"/ftp-curves")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := ftpCurveRows(t, body)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	wantOrder := []string{"EUR", "GBP", "USD"}
	for i, want := range wantOrder {
		if rows[i]["currency"] != want {
			t.Errorf("rows[%d].currency = %v, want %s (sorted by currency)", i, rows[i]["currency"], want)
		}
		if rows[i]["version"] != float64(1) {
			t.Errorf("rows[%d].version = %v, want 1", i, rows[i]["version"])
		}
		if _, ok := rows[i]["set_at"].(string); !ok {
			t.Errorf("rows[%d].set_at = %v, want a timestamp string", i, rows[i]["set_at"])
		}
	}
	usdPoints, ok := rows[2]["points"].([]any)
	if !ok || len(usdPoints) != 2 {
		t.Fatalf("USD points = %v, want 2 points", rows[2]["points"])
	}
	first := usdPoints[0].(map[string]any)
	if first["tenor_months"] != float64(1) || first["rate_bps"] != float64(100) {
		t.Errorf("USD points[0] = %v, want tenor 1 rate 100 (sorted by tenor)", first)
	}
	second := usdPoints[1].(map[string]any)
	if second["tenor_months"] != float64(12) || second["rate_bps"] != float64(500) {
		t.Errorf("USD points[1] = %v, want tenor 12 rate 500", second)
	}
}

func TestHTTPListFtpCurvesCurrencyFilter(t *testing.T) {
	l, url := seedFtpCurvesServer(t)
	seedThreeFtpCurves(t, l)
	code, body := getJSON(t, url+"/ftp-curves?currency=GBP")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := ftpCurveRows(t, body)
	if len(rows) != 1 || rows[0]["currency"] != "GBP" {
		t.Errorf("rows = %v, want only GBP", rows)
	}
}

func TestHTTPListFtpCurvesNoMatchIsEmpty(t *testing.T) {
	l, url := seedFtpCurvesServer(t)
	seedThreeFtpCurves(t, l)
	code, body := getJSON(t, url+"/ftp-curves?currency=JPY")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for a valid filter with no match (body=%v)", code, body)
	}
	if rows := ftpCurveRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list, not 404", rows)
	}
}

func TestHTTPListFtpCurvesResetBumpsVersion(t *testing.T) {
	l, url := seedFtpCurvesServer(t)
	mustSetFtpCurveHTTP(t, l, "USD", []ledger.FtpTenorPoint{{TenorMonths: 1, RateBps: 100}})
	mustSetFtpCurveHTTP(t, l, "USD", []ledger.FtpTenorPoint{{TenorMonths: 1, RateBps: 110}})
	_, body := getJSON(t, url+"/ftp-curves?currency=USD")
	rows := ftpCurveRows(t, body)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1 (replace, not append)", len(rows))
	}
	if rows[0]["version"] != float64(2) {
		t.Errorf("version = %v, want 2 after re-set", rows[0]["version"])
	}
	points := rows[0]["points"].([]any)
	if points[0].(map[string]any)["rate_bps"] != float64(110) {
		t.Errorf("points = %v, want the replacement rate 110", points)
	}
}

func TestHTTPListFtpCurvesReadOnly(t *testing.T) {
	l, url := seedFtpCurvesServer(t)
	seedThreeFtpCurves(t, l)
	before, ok := l.FtpCurveFor("USD")
	if !ok {
		t.Fatal("USD curve missing after seed")
	}
	for i := 0; i < 3; i++ {
		if code, _ := getJSON(t, url+"/ftp-curves"); code != http.StatusOK {
			t.Fatalf("GET %d status = %d, want 200", i, code)
		}
	}
	after, ok := l.FtpCurveFor("USD")
	if !ok {
		t.Fatal("USD curve missing after reads")
	}
	if after.Version != before.Version || !after.SetAt.Equal(before.SetAt) {
		t.Errorf("curve changed across reads: before v%d %v, after v%d %v",
			before.Version, before.SetAt, after.Version, after.SetAt)
	}
}

func TestFtpCurvesReturnsCopies(t *testing.T) {
	l, _ := seedFtpCurvesServer(t)
	seedThreeFtpCurves(t, l)
	curves := l.FtpCurves()
	if len(curves) != 3 {
		t.Fatalf("FtpCurves = %d, want 3", len(curves))
	}
	// Mutate the returned copy; the stored curve must not move.
	curves[2].Points[0].RateBps = 9999
	curves[2].Version = 99
	stored, ok := l.FtpCurveFor("USD")
	if !ok {
		t.Fatal("USD curve missing")
	}
	if stored.Points[0].RateBps != 100 || stored.Version != 1 {
		t.Errorf("stored curve mutated via returned copy: %+v", stored)
	}
}

func TestFtpCurvesEmptyIsNonNil(t *testing.T) {
	l, _ := seedFtpCurvesServer(t)
	if curves := l.FtpCurves(); curves == nil || len(curves) != 0 {
		t.Errorf("FtpCurves on empty ledger = %v, want empty non-nil slice", curves)
	}
}

func TestHTTPListFtpCurvesMethodNotAllowed(t *testing.T) {
	_, url := seedFtpCurvesServer(t)
	resp, err := http.Post(url+"/ftp-curves", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
