package transport

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"github.com/coder/websocket"
)

func sendPingFrame(t *testing.T, conn *websocket.Conn, id string) {
	t.Helper()
	buf, err := json.Marshal(ClientFrame{Type: frameTypePing, ID: id})
	if err != nil {
		t.Fatalf("marshal ping: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, buf); err != nil {
		t.Fatalf("write ping: %v", err)
	}
}

func sendLeaseFrame(t *testing.T, conn *websocket.Conn, state string) {
	t.Helper()
	buf, err := json.Marshal(ClientFrame{Type: frameTypeLease, State: state})
	if err != nil {
		t.Fatalf("marshal lease: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, buf); err != nil {
		t.Fatalf("write lease: %v", err)
	}
}

func readUntilPingEcho(t *testing.T, conn *websocket.Conn, id string) []batchEventEntry {
	t.Helper()
	var events []batchEventEntry
	for {
		raw := readPastHello(t, conn)
		var probe ServerFrame
		if err := json.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		if probe.Type == frameTypePing {
			if probe.ID == id {
				return events
			}
			continue
		}
		events = append(events, wireEntries(t, raw)...)
	}
}

// A tagged ping acts as a delivery boundary: queued events and coalesced
// batches already emitted ahead of it arrive before the echoed ping ID, even
// when the batching window has not elapsed.
func TestTaggedPingFollowsQueuedEvents(t *testing.T) {
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.CoalesceWindow = time.Hour
	})
	conn := f.dial(t)
	// Synchronize subscription readiness before emitting.
	sendPingFrame(t, conn, "ready")
	_ = readUntilPingEcho(t, conn, "ready")

	for i := range 4 {
		if _, err := f.bus.EmitEntity(eventchan.ProviderItemEvent, "thread-1", map[string]any{
			"threadId": "thread-1",
			"n":        i,
		}); err != nil {
			t.Fatalf("emit %d: %v", i, err)
		}
	}

	sendPingFrame(t, conn, "wake-1")
	events := readUntilPingEcho(t, conn, "wake-1")
	if len(events) != 4 {
		t.Fatalf("want 4 events before wake-1 echo, got %d: %+v", len(events), events)
	}
	for i, entry := range events {
		var payload struct {
			N int `json:"n"`
		}
		if err := json.Unmarshal(entry.Data, &payload); err != nil {
			t.Fatalf("decode payload %d: %v", i, err)
		}
		if payload.N != i {
			t.Fatalf("event %d has n=%d, want %d", i, payload.N, i)
		}
	}
}

// When a client returns from background lease and sends lease:active followed
// by a tagged ping with zero subsequent events, held background-lease delta
// merges flush strictly ahead of the ping echo.
func TestTaggedPingAfterActiveLeaseFlushesHeldBackgroundDeltas(t *testing.T) {
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.CoalesceWindow = time.Hour
	})
	conn := f.dial(t)

	sendLeaseFrame(t, conn, "background")
	// Synchronize background lease application with a tagged ping (while still
	// backgrounded, so no deltas are flushed yet).
	sendPingFrame(t, conn, "bg-ack")
	_ = readUntilPingEcho(t, conn, "bg-ack")

	for _, chunk := range []string{"hello ", "from ", "background"} {
		if _, err := f.bus.EmitEntity(eventchan.ProviderItemEvent, "thread-1", map[string]any{
			"action":    "delta",
			"threadId":  "thread-1",
			"itemId":    "item-1",
			"kind":      "assistant_text",
			"delta":     chunk,
			"updatedAt": 1000,
		}); err != nil {
			t.Fatalf("emit delta: %v", err)
		}
	}

	// Emit a turn-completed marker and flush the coalesce buffer with a tagged
	// ping while still backgrounded: the marker arrives (proving the pump
	// absorbed all three deltas into the background merger) while the held
	// deltas remain merged until active lease resumes.
	emitMarker(t, f, "thread-1")
	sendPingFrame(t, conn, "bg-marker")
	bgEvents := readUntilPingEcho(t, conn, "bg-marker")
	for _, entry := range bgEvents {
		if entry.Channel == string(eventchan.ProviderItemEvent) {
			t.Fatalf("background deltas should stay held while leased background, got %+v", entry)
		}
	}

	sendLeaseFrame(t, conn, "active")
	sendPingFrame(t, conn, "wake-2")
	events := readUntilPingEcho(t, conn, "wake-2")
	if len(events) == 0 {
		t.Fatal("expected held background deltas to flush ahead of wake-2 echo")
	}
	var combined strings.Builder
	for _, entry := range events {
		var payload struct {
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal(entry.Data, &payload); err != nil {
			t.Fatalf("decode delta payload: %v", err)
		}
		combined.WriteString(payload.Delta)
	}
	if combined.String() != "hello from background" {
		t.Fatalf("flushed delta text = %q, want %q", combined.String(), "hello from background")
	}
}

// Untagged pings preserve the existing bare heartbeat response, and an
// oversized ping ID is rejected with bad_params without dropping the socket.
func TestPingUntaggedAndOversizedID(t *testing.T) {
	f := newServerFixtureWith(t, func(cfg *Config) {})
	conn := f.dial(t)

	sendPingFrame(t, conn, "")
	raw := readPastHello(t, conn)
	var bare ServerFrame
	if err := json.Unmarshal(raw, &bare); err != nil {
		t.Fatalf("decode bare ping: %v", err)
	}
	if bare.Type != frameTypePing || bare.ID != "" {
		t.Fatalf("bare ping reply = %+v, want type=ping with empty ID", bare)
	}

	sendPingFrame(t, conn, strings.Repeat("x", MaxPingIDBytes+1))
	rawErr := readPastHello(t, conn)
	var errFrame ServerFrame
	if err := json.Unmarshal(rawErr, &errFrame); err != nil {
		t.Fatalf("decode error frame: %v", err)
	}
	if errFrame.Error == nil || errFrame.Error.Code != ErrCodeBadParams {
		t.Fatalf("oversized ping reply = %+v, want bad_params error", errFrame)
	}

	// Socket remains usable after bad_params.
	sendPingFrame(t, conn, "still-alive")
	_ = readUntilPingEcho(t, conn, "still-alive")
}

// Directly exercises the pump race where an ordered reply (tagged ping) is
// selected before leaseWake after leaseBackground has flipped back to active:
// flushQueued(buf, deltas, true) flushes held deltas, while flushDeltas=false
// (ordinary RPC replies) keeps them held.
func TestFlushQueuedActiveHeldDeltasBranch(t *testing.T) {
	bus := NewEventBus(16)
	sub := bus.Subscribe()
	defer sub.Close()

	var flushed []Event
	buf := newCoalesceBuffer(DefaultCoalesceMaxEvents, time.Hour, func(batch []Event) {
		flushed = append(flushed, batch...)
	})
	defer buf.stop()

	h := &connHandler{sub: sub}
	deltas := deltaCoalescer{window: time.Hour, emit: buf.add}
	defer deltas.stop()

	// Accumulate deltas while backgrounded.
	h.leaseBackground.Store(true)
	for _, chunk := range []string{"part-1 ", "part-2"} {
		raw, err := json.Marshal(map[string]any{
			"action":    "delta",
			"threadId":  "thread-1",
			"itemId":    "item-1",
			"kind":      "assistant_text",
			"delta":     chunk,
			"updatedAt": 1000,
		})
		if err != nil {
			t.Fatalf("marshal delta: %v", err)
		}
		h.pumpEvent(Event{Channel: string(eventchan.ProviderItemEvent), Data: raw}, buf, &deltas)
	}

	// Still backgrounded: even flushDeltas=true must keep deltas held.
	h.flushQueued(buf, &deltas, true)
	if len(flushed) != 0 {
		t.Fatalf("want 0 flushed events while backgrounded, got %d", len(flushed))
	}

	// Flip to active without firing leaseWake.
	h.leaseBackground.Store(false)

	// Ordinary RPC (flushDeltas=false) leaves held deltas untouched.
	h.flushQueued(buf, &deltas, false)
	if len(flushed) != 0 {
		t.Fatalf("want 0 flushed events when flushDeltas=false, got %d", len(flushed))
	}

	// Tagged ping (flushDeltas=true) flushes held deltas immediately.
	h.flushQueued(buf, &deltas, true)
	if len(flushed) != 1 {
		t.Fatalf("want 1 merged flushed event when flushDeltas=true, got %d", len(flushed))
	}
	var payload struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal(flushed[0].Data, &payload); err != nil {
		t.Fatalf("unmarshal flushed delta: %v", err)
	}
	if payload.Delta != "part-1 part-2" {
		t.Fatalf("merged delta = %q, want %q", payload.Delta, "part-1 part-2")
	}
}
