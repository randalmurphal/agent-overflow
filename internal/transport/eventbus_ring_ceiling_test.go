package transport

import (
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
)

// checkRetainedBytes fails when the bus's retained total differs from what
// its rings hold, or passes the ceiling.
func checkRetainedBytes(t *testing.T, bus *EventBus) {
	t.Helper()
	bus.mu.RLock()
	defer bus.mu.RUnlock()
	sum := 0
	for _, r := range bus.rings {
		sum += r.bytes
	}
	if bus.retainedBytes != sum {
		t.Fatalf("the bus counts %d retained bytes, its rings hold %d", bus.retainedBytes, sum)
	}
	if sum > bus.bytesCeiling {
		t.Fatalf("the rings retain %d bytes, past the %d byte ceiling", sum, bus.bytesCeiling)
	}
}

// TestBulkOutputRingsKeepTheirBudget: a BulkOutput channel's ring keeps at
// most BulkOutputRingBytes, the newest frames, while a default channel fed
// the same frames keeps RingByteBudget.
func TestBulkOutputRingsKeepTheirBudget(t *testing.T) {
	bulk := []eventchan.Channel{
		eventchan.TerminalOutput,
		eventchan.ProviderTerminalOutput,
		eventchan.ProviderBackgroundTaskOutput,
		eventchan.PRCILog,
	}
	for _, channel := range bulk {
		if policy, _ := policyForChannel(string(channel)); !policy.BulkOutput || policy.Retention != RetentionDefault {
			t.Fatalf("%s: BulkOutput %v, retention %v; want a bulk-output default ring", channel, policy.BulkOutput, policy.Retention)
		}
	}
	bus := NewEventBus(0)
	defer bus.Close()
	item := fixtureChannel(t, eventchan.ProviderItemEvent, RetentionDefault)
	payload := strings.Repeat("o", 64<<10)
	frames := 3 * BulkOutputRingBytes / len(payload)
	for _, channel := range append(bulk, item) {
		for range frames {
			if _, err := bus.EmitEntity(channel, "thread-A", payload); err != nil {
				t.Fatalf("emit %s: %v", channel, err)
			}
		}
	}
	for _, channel := range bulk {
		v := viewRing(t, bus, channel)
		if v.bytes > BulkOutputRingBytes || v.bytes < BulkOutputRingBytes-2*len(payload) {
			t.Fatalf("%s retains %d bytes, want just under %d", channel, v.bytes, BulkOutputRingBytes)
		}
		if events, gap := replayFrom(bus, string(channel), v.seq-1); gap || events != 1 {
			t.Fatalf("%s: the newest frame did not replay (%d events, gap %v)", channel, events, gap)
		}
	}
	if v := viewRing(t, bus, item); v.bytes <= BulkOutputRingBytes {
		t.Fatalf("a default ring retains %d bytes of %d emitted, want more than %d", v.bytes, frames*len(payload), BulkOutputRingBytes)
	}
	checkRetainedBytes(t, bus)
}

// TestRingBytesCeilingEvictsTheLargestRing: past the ceiling, Emit evicts
// the oldest frames of the ring retaining the most bytes, never a ring's
// newest frame, so a latest-only ring keeps its value. The bus's retained
// total tracks emits, sweeps and DropRetained.
func TestRingBytesCeilingEvictsTheLargestRing(t *testing.T) {
	clock := newRingClock()
	bus := newEventBus(0, clock.now)
	defer bus.Close()
	large := fixtureChannel(t, eventchan.ProviderItemEvent, RetentionDefault)
	small := fixtureChannel(t, eventchan.TerminalOutput, RetentionDefault)
	latest := fixtureChannel(t, eventchan.ThemeChanged, RetentionLatestOnly)

	theme := emitOn(t, bus, latest)
	var largeFrames []Event
	for range 5 {
		largeFrames = append(largeFrames, emitOn(t, bus, large))
	}
	// The ceiling sits exactly at what the bus retains now.
	bus.mu.Lock()
	bus.bytesCeiling = bus.retainedBytes
	bus.mu.Unlock()
	checkRetainedBytes(t, bus)

	smallFrame := emitOn(t, bus, small)
	checkRetainedBytes(t, bus)
	if v := viewRing(t, bus, large); v.count != 4 {
		t.Fatalf("the largest ring holds %d frames after the ceiling, want 4", v.count)
	}
	if _, gap := replayFrom(bus, string(large), 0); !gap {
		t.Fatal("a cursor before the evicted frame replayed without a gap")
	}
	if events, gap := replayFrom(bus, string(large), 1); gap || events != 4 {
		t.Fatalf("the largest ring replays %d events after its first (gap %v), want 4", events, gap)
	}
	if events, gap := replayFrom(bus, string(small), 0); gap || events != 1 {
		t.Fatalf("the emitting ring replays %d events (gap %v), want its frame", events, gap)
	}

	// Frames larger than everything else retained: the ring holding them
	// becomes the largest and gives up its own oldest frames, down to its
	// newest; the latest-only ring always keeps its value.
	for range 10 {
		if _, err := bus.EmitEntity(small, "thread-A", strings.Repeat("s", wireBytes(largeFrames...))); err != nil {
			t.Fatalf("emit: %v", err)
		}
		if v := viewRing(t, bus, latest); v.count != 1 {
			t.Fatalf("the latest-only ring holds %d frames, want its value", v.count)
		}
		if v := viewRing(t, bus, small); v.count < 1 {
			t.Fatal("the ceiling evicted a ring's newest frame")
		}
	}
	if out := bus.Replay(map[string]uint64{string(latest): 0}); len(out) != 1 || out[0].Seq != theme.Seq {
		t.Fatalf("the latest-only ring replays %s, want its value", describeReplay(out))
	}
	if v := viewRing(t, bus, small); v.count != 1 {
		t.Fatalf("the emitting ring holds %d frames, want its newest alone", v.count)
	}
	if _, gap := replayFrom(bus, string(small), smallFrame.Seq); !gap {
		t.Fatal("the emitting ring replayed its evicted frames without a gap")
	}

	clock.advance(RingRetainFor + time.Nanosecond)
	bus.SweepAged()
	checkRetainedBytes(t, bus)
	bus.DropRetained()
	checkRetainedBytes(t, bus)
	bus.mu.RLock()
	retained := bus.retainedBytes
	bus.mu.RUnlock()
	if retained != 0 {
		t.Fatalf("DropRetained left %d bytes counted", retained)
	}
}

// TestServerSweepAgedFrames: the server's sweep releases aged frames from
// its bus at once, and the bus's sweep is safe after Close.
func TestServerSweepAgedFrames(t *testing.T) {
	clock := newRingClock()
	bus := newEventBus(0, clock.now)
	srv, err := New(Config{Dispatcher: NewDispatcher(), EventBus: bus, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	item := fixtureChannel(t, eventchan.ProviderItemEvent, RetentionDefault)
	emitOn(t, bus, item)
	clock.advance(RingRetainFor)
	srv.SweepAgedFrames()
	if v := viewRing(t, bus, item); v.count != 1 {
		t.Fatalf("at RingRetainFor: ring holds %d frames, want 1", v.count)
	}
	clock.advance(time.Nanosecond)
	srv.SweepAgedFrames()
	if v := viewRing(t, bus, item); v.count != 0 || !v.backingNil {
		t.Fatalf("past RingRetainFor: ring = %+v, want empty with nil backing", v)
	}
	checkRetainedBytes(t, bus)
	bus.Close()
	bus.SweepAged()
}
