package app

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/observability/replay"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/transport"
)

// countedPayload counts its JSON encodings. Its ThreadID field is what
// the emit funnel reads the thread from, without encoding it.
type countedPayload struct {
	ThreadID string
	Text     string
	marshals *atomic.Int32
}

func (p countedPayload) MarshalJSON() ([]byte, error) {
	p.marshals.Add(1)
	return json.Marshal(map[string]string{"threadId": p.ThreadID, "text": p.Text})
}

func newReplayTestManager(tb testing.TB, enabled bool, queue int) (*replay.Manager, string) {
	tb.Helper()
	dir := tb.TempDir()
	m := replay.NewManager(replay.ManagerConfig{RootDir: dir, QueueSize: queue, IdleTimeout: time.Hour, Enabled: enabled})
	tb.Cleanup(func() {
		if err := m.Shutdown(context.Background()); err != nil {
			tb.Errorf("replay shutdown: %v", err)
		}
	})
	return m, dir
}

// emitWithReplay encodes a payload once whatever the bus and replay
// state: the replay record reuses the bus's encoding, and encodes the
// payload itself only when the bus produced none.
func TestEmitWithReplayEncodesThePayloadOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		bus    string // "live", "none" or "closed"
		replay bool
	}{
		{"live bus, replay on", "live", true},
		{"no bus, replay on", "none", true},
		{"closed bus, replay on", "closed", true},
		{"live bus, replay off", "live", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := &App{}
			var sub *transport.Subscriber
			if tc.bus != "none" {
				bus := transport.NewEventBus(0)
				t.Cleanup(bus.Close)
				sub = bus.Subscribe()
				t.Cleanup(sub.Close)
				if tc.bus == "closed" {
					bus.Close()
				}
				a.SetEventBus(bus)
			}
			var dir string
			a.replay, dir = newReplayTestManager(t, tc.replay, 4)

			var marshals atomic.Int32
			a.emitWithReplay()(eventchan.Raw("test:replay", countedPayload{ThreadID: "t1", Text: "a<b", marshals: &marshals}))

			if got := marshals.Load(); got != 1 {
				t.Fatalf("payload encoded %d times, want 1", got)
			}
			if err := a.replay.WaitForDrain(t.Context()); err != nil {
				t.Fatal(err)
			}
			records := readReplayRecords(t, filepath.Join(dir, "t1.jsonl"))
			if !tc.replay {
				if len(records) != 0 {
					t.Fatalf("replay off wrote %d records", len(records))
				}
				return
			}
			if len(records) != 1 || records[0].Kind != "test:replay" || records[0].ThreadID != "t1" {
				t.Fatalf("replay records = %+v, want one test:replay record of t1", records)
			}
			want := `{"text":"a\u003cb","threadId":"t1"}`
			if string(records[0].Data) != want {
				t.Fatalf("replay data = %s, want %s", records[0].Data, want)
			}
			if tc.bus == "live" {
				evt := <-sub.Events()
				if string(evt.Data) != want {
					t.Fatalf("bus data = %s, want %s", evt.Data, want)
				}
			}
		})
	}
}

func readReplayRecords(t *testing.T, path string) []replay.Record {
	t.Helper()
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var records []replay.Record
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var rec replay.Record
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			t.Fatalf("decode %q: %v", scanner.Text(), err)
		}
		records = append(records, rec)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return records
}

// BenchmarkEmitWithReplay measures one emit through the funnel with the
// replay log off (the default) and on, for a short text delta and a 2 KB
// one. A one-slot replay queue keeps the background writer idle.
func BenchmarkEmitWithReplay(b *testing.B) {
	for _, payload := range []struct {
		name string
		evt  eventchan.Event
	}{
		{"delta", eventchan.Raw("test:bench", provider.ProviderEvent{ThreadID: "t1", Kind: provider.EventTextDelta, Content: "chunk"})},
		{"delta2KB", eventchan.Raw("test:bench", provider.ProviderEvent{ThreadID: "t1", Kind: provider.EventTextDelta, Content: strings.Repeat("x", 2048)})},
	} {
		for _, replayOn := range []bool{false, true} {
			name := payload.name + "/replay=off"
			if replayOn {
				name = payload.name + "/replay=on"
			}
			b.Run(name, func(b *testing.B) {
				bus := transport.NewEventBus(0)
				b.Cleanup(bus.Close)
				a := &App{}
				a.SetEventBus(bus)
				a.replay, _ = newReplayTestManager(b, replayOn, 1)
				emit := a.emitWithReplay()
				b.ReportAllocs()
				for b.Loop() {
					emit(payload.evt)
				}
			})
		}
	}
}
