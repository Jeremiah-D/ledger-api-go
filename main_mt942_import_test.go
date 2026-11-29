package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// mt942ImportDoc renders a minimal MT942 interim transaction
// report for the HTTP tests: :20: :25: :28C: :13D: :61: :90D:
// :90C:. The single :61: line foots the trailers (0 debit,
// 150,00 credit) and matches the seeded entry by its idempotency
// key, unless credit is overridden.
func mt942ImportDoc(ref, acct, dt13, line, credit string) string {
	return strings.Join([]string{
		":20:" + ref,
		":25:" + acct,
		":28C:1/1",
		":13D:" + dt13,
		":61:" + line,
		":90D:00,00",
		":90C:" + credit,
	}, "\n")
}

func TestMT942ImportEndpoint(t *testing.T) {
	srv := httptest.NewServer(newRouter(ledger.New()))
	defer srv.Close()
	acct := "acct1"

	code, _ := postJSON(t, srv.URL+"/entries",
		`{"debit_account":"`+acct+`","credit_account":"equity","amount_cents":15000,"currency":"USD","memo":"seed","idempotency_key":"mt942-imp-e1"}`)
	if code != http.StatusCreated {
		t.Fatalf("post e1: status=%d", code)
	}

	// The :13D: instant is tomorrow noon, after the seeded entry;
	// the :61: line is dated today, so the report window covers
	// the seed. No :34F: — the document names no currency, so the
	// line matches currency-agnostically and no trailer fold is
	// computed.
	tomorrow := time.Now().UTC().Add(24 * time.Hour)
	today := time.Now().UTC()
	dt13 := tomorrow.Format("0601021504")
	line := today.Format("060102") + today.Format("0102") + "C150,00NTRF//mt942-imp-e1"
	importBody := func(doc string) string {
		raw, err := json.Marshal(map[string]string{"account": acct, "mt942": doc})
		if err != nil {
			t.Fatalf("marshal import body: %v", err)
		}
		return string(raw)
	}

	// First import: 200, one matched line, not a duplicate.
	code, body := postJSON(t, srv.URL+"/mt942/import", importBody(mt942ImportDoc("HTTP-942-1", acct, dt13, line, "1150,00")))
	if code != http.StatusOK {
		t.Fatalf("POST /mt942/import: status=%d body=%v", code, body)
	}
	if dup, _ := body["duplicate"].(bool); dup {
		t.Errorf("first import: duplicate = true, want false")
	}
	if n, _ := body["matched"].(float64); n != 1 {
		t.Errorf("matched = %v, want 1", body["matched"])
	}
	if n, _ := body["credit_total_cents"].(float64); n != 15000 {
		t.Errorf("credit_total_cents = %v, want 15000", body["credit_total_cents"])
	}
	if _, ok := body["summary_mismatches"]; ok {
		t.Errorf("summary_mismatches present on a report with no :34F: currency: %v", body["summary_mismatches"])
	}

	// Re-importing the same document: 200 with duplicate=true.
	code, body = postJSON(t, srv.URL+"/mt942/import", importBody(mt942ImportDoc("HTTP-942-1", acct, dt13, line, "1150,00")))
	if code != http.StatusOK {
		t.Fatalf("POST /mt942/import duplicate: status=%d body=%v", code, body)
	}
	if dup, _ := body["duplicate"].(bool); !dup {
		t.Errorf("second import: duplicate = false, want true")
	}

	// 400s: missing account, empty document, trailer that does not
	// foot the :61: lines.
	badTrailer := mt942ImportDoc("HTTP-942-2", acct, dt13, line, "1151,00")
	for name, payload := range map[string]string{
		"missing account": `{"mt942":"` + strings.ReplaceAll(mt942ImportDoc("HTTP-942-1", acct, dt13, line, "1150,00"), "\n", `\n`) + `"}`,
		"empty document":  `{"account":"` + acct + `","mt942":""}`,
		"bad trailer":     importBody(badTrailer),
	} {
		if code, body := postJSON(t, srv.URL+"/mt942/import", payload); code != http.StatusBadRequest {
			t.Errorf("%s: status=%d body=%v, want 400", name, code, body)
		}
	}

	// 422: a report for an unknown account.
	ghostDoc := mt942ImportDoc("HTTP-942-3", "ghost-acct", dt13, line, "1150,00")
	raw, err := json.Marshal(map[string]string{"account": "ghost-acct", "mt942": ghostDoc})
	if err != nil {
		t.Fatalf("marshal ghost body: %v", err)
	}
	if code, body := postJSON(t, srv.URL+"/mt942/import", string(raw)); code != http.StatusUnprocessableEntity {
		t.Errorf("unknown account: status=%d body=%v, want 422", code, body)
	}

	// Metrics: 2 successful imports + 4 rejected payloads = 6 served.
	code, mbody, _ := getText(t, srv.URL+"/metrics")
	if code != http.StatusOK {
		t.Fatalf("GET /metrics: status=%d", code)
	}
	if !strings.Contains(mbody, "ledger_mt942_imports_total 6") {
		t.Errorf("metrics missing ledger_mt942_imports_total 6")
	}
}

// A :61: D line citing an outbound MT202 registered over HTTP
// matches through the export tier (LG-489): matched,
// ExportReference carrying the :20:, no entry_id. No :34F: —
// the document names no currency, so the match is
// currency-agnostic and no trailer fold is computed.
func TestMT942ImportEndpoint_MatchesOutboundMT202Export(t *testing.T) {
	l := ledger.New()
	if err := l.SetExternalMapping("acct1", ledger.ExternalSystemMT942, "DE89370400440532013000", "test"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	exportBody := `{"sender_lt":"BANKUS33","receiver_lt":"BANKDEFFXXXX","transaction_reference":"MT202-REF-1","related_reference":"ORIG-REF-9","value_date":"2026-10-22","currency":"USD","amount_cents":250000,"ordering_institution_bic":"BANKUS33","beneficiary_institution_bic":"BANKDEFF"}`
	code, _, msg := postTextResp(t, srv.URL+"/exports/mt202", exportBody)
	if code != http.StatusOK {
		t.Fatalf("POST /exports/mt202: status=%d body=%s, want 200", code, msg)
	}

	doc := strings.Join([]string{
		":20:HTTP-942-EX",
		":25:acct1",
		":28C:1/1",
		":13D:2610101200",
		":61:2610051005D2500,00NTRF//MT202-REF-1",
		":90D:12500,00",
		":90C:00,00",
	}, "\n")
	raw, err := json.Marshal(map[string]string{"account": "acct1", "mt942": doc})
	if err != nil {
		t.Fatalf("marshal import body: %v", err)
	}
	code, body := postJSON(t, srv.URL+"/mt942/import", string(raw))
	if code != http.StatusOK {
		t.Fatalf("POST /mt942/import: status=%d body=%v, want 200", code, body)
	}
	if n, _ := body["matched"].(float64); n != 1 {
		t.Errorf("matched = %v, want 1", body["matched"])
	}
	if n, _ := body["unmatched"].(float64); n != 0 {
		t.Errorf("unmatched = %v, want 0", body["unmatched"])
	}
	lines, _ := body["lines"].([]any)
	if len(lines) != 1 {
		t.Fatalf("lines = %v, want 1", body["lines"])
	}
	line, _ := lines[0].(map[string]any)
	if line["status"] != "matched" {
		t.Errorf("line status = %v, want matched", line["status"])
	}
	if line["export_reference"] != "MT202-REF-1" {
		t.Errorf("export_reference = %v, want MT202-REF-1", line["export_reference"])
	}
	if _, hasEntry := line["entry_id"]; hasEntry {
		t.Errorf("entry_id present = %v, want absent (the export posts no journal row)", line["entry_id"])
	}
}

// A :61: D line citing an outbound MT202 registered over HTTP
// matches through the export tier and counts into the debit fold
// (LG-490): 200, one matched line, and no summary_mismatches —
// the :90D: trailer's 250000 is covered by the export line, not
// the journal. With :34F: present the fold runs, unlike the
// no-currency export test above.
func TestMT942ImportEndpoint_ExportFoldClearsSummaryMismatch(t *testing.T) {
	l := ledger.New()
	if err := l.SetExternalMapping("acct1", ledger.ExternalSystemMT942, "DE89370400440532013000", "test"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newRouter(l))
	defer srv.Close()

	exportBody := `{"sender_lt":"BANKUS33","receiver_lt":"BANKDEFFXXXX","transaction_reference":"MT202-REF-1","related_reference":"ORIG-REF-9","value_date":"2026-10-22","currency":"USD","amount_cents":250000,"ordering_institution_bic":"BANKUS33","beneficiary_institution_bic":"BANKDEFF"}`
	code, _, msg := postTextResp(t, srv.URL+"/exports/mt202", exportBody)
	if code != http.StatusOK {
		t.Fatalf("POST /exports/mt202: status=%d body=%s, want 200", code, msg)
	}

	doc := strings.Join([]string{
		":20:HTTP-942-EXF",
		":25:acct1",
		":28C:1/1",
		":34F:USDC1000,00",
		":13D:2610101200",
		":61:2610051005D2500,00NTRF//MT202-REF-1",
		":90D:12500,00",
		":90C:00,00",
	}, "\n")
	raw, err := json.Marshal(map[string]string{"account": "acct1", "mt942": doc})
	if err != nil {
		t.Fatalf("marshal import body: %v", err)
	}
	code, body := postJSON(t, srv.URL+"/mt942/import", string(raw))
	if code != http.StatusOK {
		t.Fatalf("POST /mt942/import: status=%d body=%v, want 200", code, body)
	}
	if n, _ := body["matched"].(float64); n != 1 {
		t.Errorf("matched = %v, want 1", body["matched"])
	}
	lines, _ := body["lines"].([]any)
	if len(lines) != 1 {
		t.Fatalf("lines = %v, want 1", body["lines"])
	}
	line, _ := lines[0].(map[string]any)
	if line["status"] != "matched" {
		t.Errorf("line status = %v, want matched", line["status"])
	}
	if line["export_reference"] != "MT202-REF-1" {
		t.Errorf("export_reference = %v, want MT202-REF-1", line["export_reference"])
	}
	if _, ok := body["summary_mismatches"]; ok {
		t.Errorf("summary_mismatches present on a fully matched report: %v", body["summary_mismatches"])
	}
}
