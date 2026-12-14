package main

import (
	"errors"
	"net/http"
	"testing"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// The direction tests reuse setupLargeTxAccountQueue: six reports —
// today USD A inflow/outflow and B inflow/outflow, yesterday EUR
// A inflow and C outflow. So inflow = yesterday EUR A, today USD
// A, USD B; outflow = yesterday EUR C, today USD A, USD B.

func TestHTTPListLargeTxReportsDirectionBothSidesOrder(t *testing.T) {
	ts, _, today := setupLargeTxAccountQueue(t)
	for direction, want := range map[string][][3]string{
		"inflow":  {{"A", "EUR", "inflow"}, {"A", "USD", "inflow"}, {"B", "USD", "inflow"}},
		"outflow": {{"C", "EUR", "outflow"}, {"A", "USD", "outflow"}, {"B", "USD", "outflow"}},
	} {
		code, reports, total := listLargeTxReportsQuery(t, ts, "?direction="+direction)
		if code != http.StatusOK || total != 3 || len(reports) != 3 {
			t.Fatalf("direction=%s: code = %d, total = %v, reports = %d, want 200/3/3", direction, code, total, len(reports))
		}
		for i, w := range want {
			rep, _ := reports[i].(map[string]any)
			wantToday := i > 0
			if rep["account"] != w[0] || rep["currency"] != w[1] || rep["direction"] != w[2] ||
				(rep["day"] == today) != wantToday {
				t.Errorf("%s row %d = %v, want %s/%s/%s (today=%v, four-part order)",
					direction, i, rep, w[0], w[1], w[2], wantToday)
			}
		}
	}
}

func TestHTTPListLargeTxReportsDirectionIntersections(t *testing.T) {
	ts, _, today := setupLargeTxAccountQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file",
		`{"account":"A","day":"`+today+`","currency":"USD","direction":"inflow"}`); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	for query, want := range map[string]float64{
		"?status=filed&direction=inflow":                             1,
		"?status=generated&direction=inflow":                         2,
		"?status=filed&direction=outflow":                            0,
		"?account=A&direction=inflow":                                2,
		"?account=A&direction=outflow":                               1,
		"?currency=USD&direction=inflow":                             2,
		"?currency=EUR&direction=outflow":                            1,
		"?status=generated&account=A&currency=USD&direction=outflow": 1,
		"?status=filed&account=A&currency=USD&direction=outflow":     0,
	} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != want || float64(len(reports)) != want {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/%v/%v",
				query, code, total, len(reports), want, want)
		}
	}
}

func TestHTTPListLargeTxReportsDirectionEmptyIsAll(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	for _, query := range []string{"?direction=", "?direction=%20%20", "?direction=%09"} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != 6 || len(reports) != 6 {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/6/6", query, code, total, len(reports))
		}
	}
}

func TestHTTPListLargeTxReportsDirectionUnknown400(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	for _, query := range []string{"?direction=sideways", "?direction=in", "?direction=both"} {
		code, out := getJSON(t, ts.URL+"/compliance/large-tx-reports"+query)
		if code != http.StatusBadRequest {
			t.Errorf("query %q: code = %d, want 400 (body %v, never degrade to [])", query, code, out)
		}
	}
}

func TestHTTPListLargeTxReportsDirectionCaseExactAndTrim(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	// Case-exact: "Inflow" is not a direction, never folded.
	if code, out := getJSON(t, ts.URL+"/compliance/large-tx-reports?direction=Inflow"); code != http.StatusBadRequest {
		t.Errorf("capitalized: code = %d, want 400 (body %v)", code, out)
	}
	// Surrounding whitespace is trimmed; total counts filtered rows.
	code, reports, total := listLargeTxReportsQuery(t, ts, "?direction=%20inflow%20")
	if code != http.StatusOK || total != 3 || len(reports) != 3 {
		t.Errorf("trimmed: code = %d, total = %v, reports = %d, want 200/3/3", code, total, len(reports))
	}
	if _, _, allTotal := listLargeTxReportsQuery(t, ts, ""); allTotal != 6 {
		t.Errorf("all total = %v, want 6", allTotal)
	}
}

func TestListLargeTxReportsByDirectionLedger(t *testing.T) {
	_, l, today := setupLargeTxAccountQueue(t)
	got, err := l.ListLargeTxReportsByDirection("inflow")
	if err != nil || len(got) != 3 {
		t.Fatalf("ListLargeTxReportsByDirection(inflow) = %d reports, err %v, want 3/nil", len(got), err)
	}
	for _, rep := range got {
		if rep.Direction != ledger.LargeTxInflow {
			t.Errorf("row direction = %q, want inflow", rep.Direction)
		}
	}
	if got[0].Currency != "EUR" || got[0].Day == today ||
		got[2].Account != "B" || got[2].Day != today {
		t.Errorf("order = %v..%v, want yesterday EUR first, today B last (four-part order)", got[0], got[2])
	}
	// Value copies: mutating a returned report must not leak back.
	got[0].Status = ledger.LargeTxFiled
	if again, _ := l.ListLargeTxReportsByDirection("inflow"); again[0].Status != ledger.LargeTxGenerated {
		t.Errorf("after mutation status = %q, want generated (copy)", again[0].Status)
	}
}

func TestListLargeTxReportsByDirectionUnknownSentinel(t *testing.T) {
	_, l, _ := setupLargeTxAccountQueue(t)
	for _, direction := range []string{"", "Inflow", "sideways"} {
		if _, err := l.ListLargeTxReportsByDirection(direction); !errors.Is(err, ledger.ErrInvalidLargeTxDirection) {
			t.Errorf("direction %q: err = %v, want ErrInvalidLargeTxDirection", direction, err)
		}
	}
	outflow, err := l.ListLargeTxReportsByDirection("outflow")
	if err != nil || outflow == nil || len(outflow) != 3 {
		t.Errorf("outflow = %v reports, err %v, want 3 non-nil/nil", len(outflow), err)
	}
}
