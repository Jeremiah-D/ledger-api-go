package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// seedTimestampAnchorsServer builds a server whose audit
// directory already holds three anchors (seq 0 and 9 from
// tsa-a, seq 5 from tsa-b, oldest first in file order), so
// the lazy journal load surfaces them. Tokens are present
// in the journal and must never reach the HTTP list.
func seedTimestampAnchorsServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	dir := t.TempDir()
	base := time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC)
	anchors := []ledger.TimestampAnchor{
		{Seq: 0, HeadHash: "aa00", AnchoredAt: base, TSAURL: "https://tsa-a.example/tsa", GenTime: base, Serial: "01", Token: "dG9rZW4tYQ=="},
		{Seq: 5, HeadHash: "bb05", AnchoredAt: base.Add(time.Hour), TSAURL: "https://tsa-b.example/tsa", GenTime: base.Add(time.Hour), Serial: "02", Token: "dG9rZW4tYg=="},
		{Seq: 9, HeadHash: "cc09", AnchoredAt: base.Add(2 * time.Hour), TSAURL: "https://tsa-a.example/tsa", GenTime: base.Add(2 * time.Hour), Serial: "03", Token: "dG9rZW4tYw=="},
	}
	f, err := os.Create(filepath.Join(dir, "tsa_anchors.jsonl"))
	if err != nil {
		t.Fatalf("create anchors journal: %v", err)
	}
	enc := json.NewEncoder(f)
	for _, a := range anchors {
		if err := enc.Encode(a); err != nil {
			t.Fatalf("encode anchor: %v", err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close anchors journal: %v", err)
	}
	al, err := ledger.NewAuditLog(dir)
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	l := ledger.New(ledger.WithAuditLog(al))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func timestampAnchorRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["timestamp_anchors"].([]any)
	if !ok {
		t.Fatalf("timestamp_anchors = %v, want a JSON array", body["timestamp_anchors"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func listedAnchorSeqs(t *testing.T, url string) []float64 {
	t.Helper()
	code, body := getJSON(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body=%v)", url, code, body)
	}
	rows := timestampAnchorRows(t, body)
	seqs := make([]float64, 0, len(rows))
	for _, row := range rows {
		seqs = append(seqs, row["seq"].(float64))
	}
	return seqs
}

func TestHTTPListTimestampAnchorsEmpty(t *testing.T) {
	l := ledger.New()
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	code, body := getJSON(t, srv.URL+"/timestamp-anchors")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {timestamp_anchors}", body)
	}
	if rows := timestampAnchorRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListTimestampAnchorsOldestFirstNoToken(t *testing.T) {
	_, url := seedTimestampAnchorsServer(t)
	code, body := getJSON(t, url+"/timestamp-anchors")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := timestampAnchorRows(t, body)
	wantSeqs := []float64{0, 5, 9}
	if got := listedAnchorSeqs(t, url+"/timestamp-anchors"); !reflect.DeepEqual(got, wantSeqs) {
		t.Errorf("seqs = %v, want %v (oldest first)", got, wantSeqs)
	}
	first := rows[0]
	if first["head_hash"] != "aa00" || first["tsa_url"] != "https://tsa-a.example/tsa" ||
		first["serial"] != "01" || first["anchored_at"] != "2026-10-07T00:00:00Z" ||
		first["gen_time"] != "2026-10-07T00:00:00Z" {
		t.Errorf("row 0 = %v, want aa00/tsa-a/01/base times", first)
	}
	for i, row := range rows {
		if _, ok := row["token"]; ok {
			t.Errorf("row %d = %v, want no token key", i, row)
		}
		if len(row) != 6 {
			t.Errorf("row %d keys = %v, want exactly 6 fields", i, row)
		}
	}
}

func TestHTTPListTimestampAnchorsFilters(t *testing.T) {
	_, url := seedTimestampAnchorsServer(t)
	cases := []struct {
		query string
		want  []float64
	}{
		{"?tsa_url=https://tsa-a.example/tsa", []float64{0, 9}},
		{"?tsa_url=https://tsa-b.example/tsa", []float64{5}},
		{"?min_seq=0", []float64{0, 5, 9}},
		{"?min_seq=5", []float64{5, 9}},
		{"?min_seq=6", []float64{9}},
		{"?tsa_url=https://tsa-a.example/tsa&min_seq=5", []float64{9}},
	}
	for _, tc := range cases {
		if got := listedAnchorSeqs(t, url+"/timestamp-anchors"+tc.query); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s seqs = %v, want %v", tc.query, got, tc.want)
		}
	}
	// Valid filters with no match: empty list, not 404.
	for _, query := range []string{"?tsa_url=https://tsa-c.example/tsa", "?min_seq=100"} {
		code, body := getJSON(t, url+"/timestamp-anchors"+query)
		if code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200 (body=%v)", query, code, body)
		}
		if rows := timestampAnchorRows(t, body); len(rows) != 0 {
			t.Errorf("%s rows = %v, want empty list", query, rows)
		}
	}
	for _, bad := range []string{"?min_seq=-1", "?min_seq=abc", "?min_seq=1.5"} {
		code, body := getJSON(t, url+"/timestamp-anchors"+bad)
		if code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400 (body=%v)", bad, code, body)
		}
	}
}

func TestHTTPListTimestampAnchorsPureRead(t *testing.T) {
	l, url := seedTimestampAnchorsServer(t)
	before := l.TimestampAnchors()
	versionBefore := l.Version()
	entriesBefore := len(l.Entries())
	for _, query := range []string{"", "?min_seq=5", "?tsa_url=https://tsa-a.example/tsa"} {
		if code, _ := getJSON(t, url+"/timestamp-anchors"+query); code != http.StatusOK {
			t.Fatalf("GET /timestamp-anchors%s status = %d, want 200", query, code)
		}
	}
	if after := l.TimestampAnchors(); !reflect.DeepEqual(before, after) {
		t.Errorf("listing changed anchors:\nbefore=%+v\nafter=%+v", before, after)
	}
	if got := l.Version(); got != versionBefore {
		t.Errorf("Version = %d, want %d (listing must book nothing)", got, versionBefore)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("Entries = %d, want %d", got, entriesBefore)
	}
}
