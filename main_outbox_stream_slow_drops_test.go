package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jeremiah-D/ledger-api-go/ledger"
)

// TestOutboxStreamSlowDropsRoute covers GET /events/stream/slow-drops
// (LG-610): the read-only slow-consumer drop count and its Prometheus
// twin ledger_outbox_stream_slow_drops_total.
func TestOutboxStreamSlowDropsRoute(t *testing.T) {
	t.Run("outbox not attached 404s fail-closed", func(t *testing.T) {
		srv := newServer(ledger.New())
		ts := httptest.NewServer(srv.handler())
		t.Cleanup(ts.Close)
		code, body := getJSON(t, ts.URL+"/events/stream/slow-drops")
		if code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (body %v)", code, body)
		}
		if msg, _ := body["error"].(string); !strings.Contains(msg, "outbox disabled") {
			t.Fatalf("error = %q, want the stream's disabled-outbox wording", msg)
		}
	})

	t.Run("attached with no drops reports zero", func(t *testing.T) {
		_, ts, _ := newOutboxStreamBufferTestServer(t)
		code, body := getJSON(t, ts.URL+"/events/stream/slow-drops")
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %v)", code, body)
		}
		if got, ok := body["slow_drops"].(float64); !ok || got != 0 {
			t.Fatalf("slow_drops = %v, want 0", body["slow_drops"])
		}
	})

	t.Run("a kicked slow consumer shows in the count and in metrics", func(t *testing.T) {
		srv, ts, ob := newOutboxStreamBufferTestServer(t)
		if prev, err := srv.ledger.SetOutboxStreamBufferSize(4); err != nil || prev != 512 {
			t.Fatalf("SetOutboxStreamBufferSize(4) = (%d, %v), want (512, nil)", prev, err)
		}
		cancel, r := openSSE(t, ts.URL+"/events/stream", nil)
		defer cancel()
		waitForGauge(t, srv, 1, 5*time.Second)
		// Flood without reading, as in the buffer-size test: the
		// handler stalls on its socket write, the 4-deep queue
		// fills, and Emit drops the subscription.
		pad := strings.Repeat("x", 200_000)
		for i := 0; i < 150; i++ {
			if !ob.Emit(ledger.OutboxEvent{Type: "buffer_probe", Details: map[string]any{"pad": pad}}) {
				t.Fatalf("Emit %d blocked or failed", i)
			}
		}
		code, body := getJSON(t, ts.URL+"/events/stream/slow-drops")
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %v)", code, body)
		}
		if got, ok := body["slow_drops"].(float64); !ok || got != 1 {
			t.Fatalf("slow_drops = %v, want 1", body["slow_drops"])
		}
		resp, err := http.Get(ts.URL + "/metrics")
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read /metrics: %v", err)
		}
		if !strings.Contains(string(raw), "ledger_outbox_stream_slow_drops_total 1\n") {
			t.Fatalf("/metrics missing ledger_outbox_stream_slow_drops_total 1")
		}
		// Drain the stalled socket so the handler can finish.
		waitSSECommentDiscarding(t, r, ": slow-consumer-disconnected", 15*time.Second)
		waitForGauge(t, srv, 0, 5*time.Second)
	})

	t.Run("reading the count drops nobody", func(t *testing.T) {
		srv, ts, _ := newOutboxStreamBufferTestServer(t)
		for i := 0; i < 3; i++ {
			code, body := getJSON(t, ts.URL+"/events/stream/slow-drops")
			if code != http.StatusOK || body["slow_drops"] != float64(0) {
				t.Fatalf("read %d = (%d, %v), want (200, slow_drops 0)", i, code, body)
			}
		}
		if drops, ok := srv.ledger.OutboxSlowDrops(); !ok || drops != 0 {
			t.Fatalf("OutboxSlowDrops() = %d, %v; want 0, true", drops, ok)
		}
		if got := srv.metrics.OutboxStreamConnections.Load(); got != 0 {
			t.Fatalf("stream connections gauge = %d, want 0 (the read must not subscribe)", got)
		}
	})

	t.Run("non-GET is 405", func(t *testing.T) {
		_, ts, _ := newOutboxStreamBufferTestServer(t)
		resp, err := http.Post(ts.URL+"/events/stream/slow-drops", "application/json", nil)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("POST status = %d, want 405", resp.StatusCode)
		}
	})
}
