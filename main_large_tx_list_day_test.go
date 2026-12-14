package main

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// The day tests reuse setupLargeTxAccountQueue: six reports —
// today USD A inflow/outflow and B inflow/outflow, yesterday EUR
// A inflow and C outflow. So today = 4 rows, yesterday = 2 rows.

func largeTxYesterday(t *testing.T, today string) string {
	t.Helper()
	parsed, err := time.Parse("2006-01-02", today)
	if err != nil {
		t.Fatalf("parse today %q: %v", today, err)
	}
	return parsed.AddDate(0, 0, -1).Format("2006-01-02")
}

func TestHTTPListLargeTxReportsDayBothDaysOrder(t *testing.T) {
	ts, _, today := setupLargeTxAccountQueue(t)
	yesterday := largeTxYesterday(t, today)
	for day, want := range map[string][][3]string{
		today: {
			{"A", "USD", "inflow"}, {"A", "USD", "outflow"},
			{"B", "USD", "inflow"}, {"B", "USD", "outflow"},
		},
		yesterday: {
			{"A", "EUR", "inflow"}, {"C", "EUR", "outflow"},
		},
	} {
		code, reports, total := listLargeTxReportsQuery(t, ts, "?day="+day)
		if code != http.StatusOK || total != float64(len(want)) || len(reports) != len(want) {
			t.Fatalf("day=%s: code = %d, total = %v, reports = %d, want 200/%d/%d",
				day, code, total, len(reports), len(want), len(want))
		}
		for i, w := range want {
			rep, _ := reports[i].(map[string]any)
			if rep["account"] != w[0] || rep["currency"] != w[1] ||
				rep["direction"] != w[2] || rep["day"] != day {
				t.Errorf("day=%s row %d = %v, want %s/%s/%s on %s (four-part order)",
					day, i, rep, w[0], w[1], w[2], day)
			}
		}
	}
}

func TestHTTPListLargeTxReportsDayIntersections(t *testing.T) {
	ts, _, today := setupLargeTxAccountQueue(t)
	yesterday := largeTxYesterday(t, today)
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file",
		`{"account":"A","day":"`+today+`","currency":"USD","direction":"inflow"}`); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	for query, want := range map[string]float64{
		"?day=" + today + "&status=filed":                                         1,
		"?day=" + today + "&status=generated":                                     3,
		"?day=" + yesterday + "&status=filed":                                     0,
		"?day=" + today + "&direction=inflow":                                     2,
		"?day=" + yesterday + "&direction=outflow":                                1,
		"?day=" + today + "&account=A":                                            2,
		"?day=" + yesterday + "&currency=EUR":                                     2,
		"?day=" + today + "&currency=EUR":                                         0,
		"?status=generated&account=A&currency=USD&direction=outflow&day=" + today: 1,
		"?status=filed&account=A&currency=USD&direction=outflow&day=" + today:     0,
	} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != want || float64(len(reports)) != want {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/%v/%v",
				query, code, total, len(reports), want, want)
		}
	}
}

func TestHTTPListLargeTxReportsDayEmptyIsAll(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	for _, query := range []string{"?day=", "?day=%20%20", "?day=%09"} {
		code, reports, total := listLargeTxReportsQuery(t, ts, query)
		if code != http.StatusOK || total != 6 || len(reports) != 6 {
			t.Errorf("query %q: code = %d, total = %v, reports = %d, want 200/6/6", query, code, total, len(reports))
		}
	}
}

func TestHTTPListLargeTxReportsDayNoReports(t *testing.T) {
	ts, _, today := setupLargeTxAccountQueue(t)
	parsed, err := time.Parse("2006-01-02", today)
	if err != nil {
		t.Fatalf("parse today %q: %v", today, err)
	}
	empty := parsed.AddDate(0, 0, 7).Format("2006-01-02")
	code, reports, total := listLargeTxReportsQuery(t, ts, "?day="+empty)
	if code != http.StatusOK || total != 0 || len(reports) != 0 {
		t.Errorf("empty day %s: code = %d, total = %v, reports = %d, want 200/0/0 ([] never null)",
			empty, code, total, len(reports))
	}
}

func TestHTTPListLargeTxReportsDayInvalid400(t *testing.T) {
	ts, _, _ := setupLargeTxAccountQueue(t)
	for _, query := range []string{
		"?day=2026-13-01", "?day=2026-02-30", "?day=2026/10/15",
		"?day=20261015", "?day=2026-2-3", "?day=yesterday",
	} {
		code, out := getJSON(t, ts.URL+"/compliance/large-tx-reports"+query)
		if code != http.StatusBadRequest {
			t.Errorf("query %q: code = %d, want 400 (body %v, never degrade to [])", query, code, out)
		}
	}
}

func TestHTTPListLargeTxReportsDayTrim(t *testing.T) {
	ts, _, today := setupLargeTxAccountQueue(t)
	code, reports, total := listLargeTxReportsQuery(t, ts, "?day=%20"+today+"%20")
	if code != http.StatusOK || total != 4 || len(reports) != 4 {
		t.Errorf("trimmed: code = %d, total = %v, reports = %d, want 200/4/4", code, total, len(reports))
	}
	if _, _, allTotal := listLargeTxReportsQuery(t, ts, ""); allTotal != 6 {
		t.Errorf("all total = %v, want 6", allTotal)
	}
}

func TestListLargeTxReportsByDayLedger(t *testing.T) {
	ts, l, today := setupLargeTxAccountQueue(t)
	if code, _ := postJSON(t, ts.URL+"/compliance/large-tx-reports/file",
		`{"account":"A","day":"`+today+`","currency":"USD","direction":"inflow"}`); code != http.StatusOK {
		t.Fatalf("file: status = %d", code)
	}
	got, err := l.ListLargeTxReportsByDay(today)
	if err != nil || len(got) != 4 {
		t.Fatalf("ListLargeTxReportsByDay(%s) = %d reports, err %v, want 4/nil", today, len(got), err)
	}
	for _, rep := range got {
		if rep.Day != today {
			t.Errorf("row day = %q, want %s", rep.Day, today)
		}
	}
	if got[0].Account != "A" || got[0].Direction != ledger.LargeTxInflow ||
		got[3].Account != "B" || got[3].Direction != ledger.LargeTxOutflow {
		t.Errorf("order = %v..%v, want A/inflow first, B/outflow last (four-part order)", got[0], got[3])
	}
	// Deep copies: mutating a returned report or its FiledAt must
	// not leak back into the stored original.
	if got[0].FiledAt == nil {
		t.Fatalf("filed row FiledAt = nil, want set")
	}
	filedAt := *got[0].FiledAt
	got[0].Status = ledger.LargeTxGenerated
	*got[0].FiledAt = filedAt.AddDate(1, 0, 0)
	again, err := l.ListLargeTxReportsByDay(today)
	if err != nil || again[0].Status != ledger.LargeTxFiled ||
		again[0].FiledAt == nil || !again[0].FiledAt.Equal(filedAt) {
		t.Errorf("after mutation row = %v (err %v), want filed at %v (deep copy)", again[0], err, filedAt)
	}
}

func TestListLargeTxReportsByDayInvalidSentinel(t *testing.T) {
	_, l, today := setupLargeTxAccountQueue(t)
	for _, day := range []string{"", "2026-13-01", "2026-02-30", "2026/10/15", "2026-2-3"} {
		if _, err := l.ListLargeTxReportsByDay(day); !errors.Is(err, ledger.ErrInvalidLargeTxDay) {
			t.Errorf("day %q: err = %v, want ErrInvalidLargeTxDay", day, err)
		}
	}
	yesterday := largeTxYesterday(t, today)
	got, err := l.ListLargeTxReportsByDay(yesterday)
	if err != nil || got == nil || len(got) != 2 {
		t.Errorf("yesterday = %v reports, err %v, want 2 non-nil/nil", len(got), err)
	}
	empty, err := l.ListLargeTxReportsByDay("2000-01-01")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Errorf("empty day = %v, err %v, want empty non-nil/nil", empty, err)
	}
}
