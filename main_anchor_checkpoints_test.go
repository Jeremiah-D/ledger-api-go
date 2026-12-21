package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// anchorCheckpointKeyIDs are the deterministic signing keys the
// seed uses: key 1 anchors the first two checkpoints, then the
// key rotates and key 2 re-attests the unchanged head.
func anchorCheckpointKey(seed string) (ed25519.PrivateKey, string) {
	key := ed25519.NewKeyFromSeed([]byte(seed))
	pub := key.Public().(ed25519.PublicKey)
	return key, hex.EncodeToString(pub[:8])
}

// seedAnchorCheckpointsServer builds a ledger with an audit log
// (the durable home of checkpoints.jsonl) and a deterministic
// anchor key, but no entries and no checkpoints yet; each test
// seeds its own.
func seedAnchorCheckpointsServer(t *testing.T) (*ledger.Ledger, string) {
	t.Helper()
	al, err := ledger.NewAuditLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewAuditLog: %v", err)
	}
	t.Cleanup(func() { al.Close() })
	key, _ := anchorCheckpointKey("anchor-checkpoints-test-seed-01!")
	l := ledger.New(ledger.WithAuditLog(al), ledger.WithAnchorKey(key))
	srv := httptest.NewServer(newRouter(l))
	t.Cleanup(srv.Close)
	return l, srv.URL
}

func anchorCheckpointRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["anchor_checkpoints"].([]any)
	if !ok {
		t.Fatalf("anchor_checkpoints = %v, want a JSON array", body["anchor_checkpoints"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		rows = append(rows, item.(map[string]any))
	}
	return rows
}

func postAnchorCheckpointEntry(t *testing.T, l *ledger.Ledger, n int) {
	t.Helper()
	e := ledger.JournalEntry{
		ID:             "e-anchor-checkpoints-" + string(rune('0'+n)),
		DebitAccount:   "cash",
		CreditAccount:  "equity",
		AmountCents:    100,
		IdempotencyKey: "key-anchor-checkpoints-" + string(rune('0'+n)),
		CreatedAt:      time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Hour),
	}
	if _, dup, err := l.Post(e); err != nil || dup {
		t.Fatalf("seed Post %d = dup=%v err=%v", n, dup, err)
	}
}

// seedThreeAnchorCheckpoints anchors seq 1 and seq 2 under key
// 1, rotates to key 2, and re-attests the unchanged seq-2 head
// under key 2 — three checkpoints, seqs 1, 2, 2. It returns
// the two key IDs.
func seedThreeAnchorCheckpoints(t *testing.T, l *ledger.Ledger) (string, string) {
	t.Helper()
	_, keyID1 := anchorCheckpointKey("anchor-checkpoints-test-seed-01!")
	key2, keyID2 := anchorCheckpointKey("anchor-checkpoints-test-seed-02!")
	postAnchorCheckpointEntry(t, l, 1)
	if _, err := l.Anchor(); err != nil {
		t.Fatalf("Anchor seq 1: %v", err)
	}
	postAnchorCheckpointEntry(t, l, 2)
	if _, err := l.Anchor(); err != nil {
		t.Fatalf("Anchor seq 2: %v", err)
	}
	if err := l.SetAnchorKey(key2); err != nil {
		t.Fatalf("SetAnchorKey: %v", err)
	}
	if _, err := l.Anchor(); err != nil {
		t.Fatalf("Anchor re-attest: %v", err)
	}
	if got := len(l.AnchorCheckpoints()); got != 3 {
		t.Fatalf("seeded checkpoints = %d, want 3", got)
	}
	return keyID1, keyID2
}

func TestHTTPListAnchorCheckpointsEmpty(t *testing.T) {
	// No anchor key configured at all: an empty inventory,
	// not an error.
	srv := httptest.NewServer(newRouter(ledger.New()))
	t.Cleanup(srv.Close)
	code, body := getJSON(t, srv.URL+"/anchor-checkpoints")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if len(body) != 1 {
		t.Errorf("envelope keys = %v, want exactly {anchor_checkpoints}", body)
	}
	if rows := anchorCheckpointRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty list", rows)
	}
}

func TestHTTPListAnchorCheckpointsRowShapeAndOrder(t *testing.T) {
	l, url := seedAnchorCheckpointsServer(t)
	keyID1, keyID2 := seedThreeAnchorCheckpoints(t, l)
	code, body := getJSON(t, url+"/anchor-checkpoints")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	rows := anchorCheckpointRows(t, body)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	want := []struct {
		seq   float64
		keyID string
	}{
		{1, keyID1},
		{2, keyID1},
		{2, keyID2},
	}
	for i, w := range want {
		if rows[i]["seq"] != w.seq {
			t.Errorf("rows[%d].seq = %v, want %v (oldest first)", i, rows[i]["seq"], w.seq)
		}
		if rows[i]["key_id"] != w.keyID {
			t.Errorf("rows[%d].key_id = %v, want %s", i, rows[i]["key_id"], w.keyID)
		}
		if head, _ := rows[i]["head_hash"].(string); len(head) != 64 {
			t.Errorf("rows[%d].head_hash = %q, want 64 hex chars", i, head)
		}
		if sig, _ := rows[i]["signature"].(string); len(sig) != 128 {
			t.Errorf("rows[%d].signature = %q, want 128 hex chars", i, sig)
		}
		if at, _ := rows[i]["anchored_at"].(string); at == "" {
			t.Errorf("rows[%d].anchored_at = %v, want a timestamp", i, rows[i]["anchored_at"])
		}
		if len(rows[i]) != 5 {
			t.Errorf("rows[%d] keys = %v, want exactly seq/head_hash/anchored_at/key_id/signature", i, rows[i])
		}
	}
	// The seq-2 re-attestation under key 2 covers the same head
	// as the seq-2 checkpoint under key 1.
	if rows[1]["head_hash"] != rows[2]["head_hash"] {
		t.Errorf("head_hash seq2 key1 = %v, key2 = %v, want the same head", rows[1]["head_hash"], rows[2]["head_hash"])
	}
}

func TestHTTPListAnchorCheckpointsKeyIDFilter(t *testing.T) {
	l, url := seedAnchorCheckpointsServer(t)
	keyID1, keyID2 := seedThreeAnchorCheckpoints(t, l)
	_, body := getJSON(t, url+"/anchor-checkpoints?key_id="+keyID1)
	rows := anchorCheckpointRows(t, body)
	if len(rows) != 2 || rows[0]["seq"] != float64(1) || rows[1]["seq"] != float64(2) {
		t.Errorf("key_id=%s rows = %v, want the seq 1 and 2 checkpoints", keyID1, rows)
	}
	_, body = getJSON(t, url+"/anchor-checkpoints?key_id="+keyID2)
	rows = anchorCheckpointRows(t, body)
	if len(rows) != 1 || rows[0]["seq"] != float64(2) || rows[0]["key_id"] != keyID2 {
		t.Errorf("key_id=%s rows = %v, want only the re-attestation", keyID2, rows)
	}
}

func TestHTTPListAnchorCheckpointsFilterCaseInsensitive(t *testing.T) {
	l, url := seedAnchorCheckpointsServer(t)
	keyID1, _ := seedThreeAnchorCheckpoints(t, l)
	_, body := getJSON(t, url+"/anchor-checkpoints?key_id=%20"+strings.ToUpper(keyID1)+"%20")
	rows := anchorCheckpointRows(t, body)
	if len(rows) != 2 {
		t.Errorf("rows = %v, want both key-1 checkpoints for an uppercase padded filter", rows)
	}
}

func TestHTTPListAnchorCheckpointsEmptyFilterIsNoFilter(t *testing.T) {
	l, url := seedAnchorCheckpointsServer(t)
	seedThreeAnchorCheckpoints(t, l)
	for _, q := range []string{"?key_id=", "?key_id=%20%20"} {
		code, body := getJSON(t, url+"/anchor-checkpoints"+q)
		if code != http.StatusOK {
			t.Fatalf("GET %s code = %d, want 200 (body=%v)", q, code, body)
		}
		if rows := anchorCheckpointRows(t, body); len(rows) != 3 {
			t.Errorf("GET %s rows = %d, want all 3 (empty filter means no filter)", q, len(rows))
		}
	}
}

func TestHTTPListAnchorCheckpointsNoMatchIsEmpty(t *testing.T) {
	l, url := seedAnchorCheckpointsServer(t)
	seedThreeAnchorCheckpoints(t, l)
	// An unknown well-formed key ID and a malformed one are
	// both an empty list, never a 404 or 400 (the mandate_id
	// filter's contract).
	for _, q := range []string{"?key_id=0000000000000000", "?key_id=not-a-key"} {
		code, body := getJSON(t, url+"/anchor-checkpoints"+q)
		if code != http.StatusOK {
			t.Fatalf("GET %s code = %d, want 200 (body=%v)", q, code, body)
		}
		if rows := anchorCheckpointRows(t, body); len(rows) != 0 {
			t.Errorf("GET %s rows = %v, want empty list", q, rows)
		}
	}
}

func TestHTTPListAnchorCheckpointsReadOnly(t *testing.T) {
	l, url := seedAnchorCheckpointsServer(t)
	keyID1, _ := seedThreeAnchorCheckpoints(t, l)
	before := l.AnchorCheckpoints()
	entriesBefore := len(l.Entries())
	for i := 0; i < 3; i++ {
		if code, _ := getJSON(t, url+"/anchor-checkpoints"); code != http.StatusOK {
			t.Fatalf("GET %d code = %d, want 200", i, code)
		}
		if code, _ := getJSON(t, url+"/anchor-checkpoints?key_id="+keyID1); code != http.StatusOK {
			t.Fatalf("GET filtered %d code = %d, want 200", i, code)
		}
	}
	if after := l.AnchorCheckpoints(); !reflect.DeepEqual(before, after) {
		t.Errorf("checkpoints changed across reads:\nbefore = %+v\nafter  = %+v", before, after)
	}
	if got := len(l.Entries()); got != entriesBefore {
		t.Errorf("entries = %d after reads, want unchanged %d", got, entriesBefore)
	}
}

func TestHTTPListAnchorCheckpointsDoesNotAnchor(t *testing.T) {
	l, url := seedAnchorCheckpointsServer(t)
	postAnchorCheckpointEntry(t, l, 1)
	code, body := getJSON(t, url+"/anchor-checkpoints")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if rows := anchorCheckpointRows(t, body); len(rows) != 0 {
		t.Errorf("rows = %v, want empty before any explicit anchor", rows)
	}
	if got := len(l.AnchorCheckpoints()); got != 0 {
		t.Errorf("checkpoints = %d after listing, want 0 (listing must not anchor)", got)
	}
	// The explicit anchor still works afterwards.
	if _, err := l.Anchor(); err != nil {
		t.Fatalf("Anchor after listing: %v", err)
	}
	_, body = getJSON(t, url+"/anchor-checkpoints")
	if rows := anchorCheckpointRows(t, body); len(rows) != 1 {
		t.Errorf("rows = %v, want the one explicit checkpoint", rows)
	}
}

func TestHTTPListAnchorCheckpointsMethodNotAllowed(t *testing.T) {
	_, url := seedAnchorCheckpointsServer(t)
	resp, err := http.Post(url+"/anchor-checkpoints", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", resp.StatusCode)
	}
}
