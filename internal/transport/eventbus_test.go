package transport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
)

func TestEventBus_ReplayBaselineCoversQuietChannelsAtSubscription(t *testing.T) {
	bus := NewEventBus(0)
	defer bus.Close()
	started := string(eventchan.ProviderTurnStarted)
	completed := string(eventchan.ProviderTurnCompleted)
	bus.Emit(eventchan.ProviderTurnStarted, "before attach")
	sub, baseline := bus.SubscribeWithReplayBaseline()
	defer sub.Close()
	if seq, ok := baseline[completed]; !ok || seq != 0 {
		t.Fatalf("quiet completion baseline = %d, present %v", seq, ok)
	}
	if baseline[started] != 1 {
		t.Fatalf("started baseline = %d, want 1", baseline[started])
	}
	if len(baseline) > MaxReplayChannels {
		t.Fatalf("registered channels exceed the replay request limit: %d", len(baseline))
	}
	bus.Emit(eventchan.ProviderTurnCompleted, "finished during outage")
	replay := bus.Replay(baseline)
	if len(replay) != 1 || replay[0].Channel != completed || replay[0].Seq != 1 || replay[0].Gap {
		t.Fatalf("first completion must replay, pre-attach activity must not: %+v", replay)
	}
}

func TestEventBus_ReplayBaselineAndLiveDeliveryHaveOneBoundary(t *testing.T) {
	bus := NewEventBus(0)
	defer bus.Close()
	const channel = eventchan.ProviderTurnCompleted
	for range 100 {
		start := make(chan struct{})
		done := make(chan Event, 1)
		go func() {
			<-start
			event, _ := bus.Emit(channel, nil)
			done <- event
		}()
		close(start)
		sub, baseline := bus.SubscribeWithReplayBaseline()
		emitted := <-done
		select {
		case delivered := <-sub.Events():
			if delivered.Seq != baseline[string(channel)]+1 {
				t.Fatalf("baseline skipped live delivery: baseline %v, event %+v", baseline, delivered)
			}
		default:
			if baseline[string(channel)] != emitted.Seq {
				t.Fatalf("event absent from both baseline and delivery: baseline %v, event %+v", baseline, emitted)
			}
		}
		sub.Close()
	}
}

func TestEventBus_DropRetainedKeepsSequenceAndReplaysNothing(t *testing.T) {
	bus := NewEventBus(0)
	defer bus.Close()
	channel := string(eventchan.NotificationActivated)
	bus.Emit(eventchan.NotificationActivated, "before reset")
	bus.Emit(eventchan.NotificationActivated, "also before reset")
	bus.DropRetained()
	if replay := bus.Replay(map[string]uint64{channel: 0}); len(replay) != 0 {
		t.Fatalf("a cold cursor must replay nothing after the drop, got %+v", replay)
	}
	if replay := bus.Replay(map[string]uint64{channel: 2}); len(replay) != 0 {
		t.Fatalf("a cursor at the old head must stay valid, got %+v", replay)
	}
	event, err := bus.Emit(eventchan.NotificationActivated, "after reset")
	if err != nil {
		t.Fatal(err)
	}
	if event.Seq != 3 {
		t.Fatalf("seq after drop = %d, want 3", event.Seq)
	}
	for _, cursor := range []uint64{0, 1, 2} {
		replay := bus.Replay(map[string]uint64{channel: cursor})
		if len(replay) != 1 || replay[0].Seq != 3 || replay[0].Gap {
			t.Fatalf("cursor %d: only the post-drop event replays, without a gap: %+v", cursor, replay)
		}
	}
}

func TestEventBus_EmitAssignsSeq(t *testing.T) {
	bus := NewEventBus(0)
	defer bus.Close()

	a, _ := bus.Emit("ch1", map[string]int{"x": 1})
	b, _ := bus.Emit("ch1", map[string]int{"x": 2})
	c, _ := bus.Emit("ch2", map[string]int{"y": 1})

	if a.Seq != 1 || b.Seq != 2 {
		t.Fatalf("expected ch1 seq 1,2; got %d,%d", a.Seq, b.Seq)
	}
	if c.Seq != 1 {
		t.Fatalf("ch2 should have its own counter, got %d", c.Seq)
	}
}

// Five frames on one channel, replayed from one cursor. A cursor inside
// the ring gets every later frame in order and no gap marker; a cursor the
// ring evicted past gets one gap marker carrying the head seq, not partial
// history, and eviction leaves the surviving frames intact.
func TestEventBus_ReplayFromCursor(t *testing.T) {
	for _, tc := range []struct {
		name     string
		capacity int
		cursor   uint64
		wantSeqs []uint64
		wantGap  bool
	}{
		{"in window", 10, 2, []uint64{3, 4, 5}, false},
		{"at head", 10, 5, nil, false},
		{"fresh client", 10, 0, []uint64{1, 2, 3, 4, 5}, false},
		{"evicted cursor", 3, 0, []uint64{5}, true},
		{"in window after eviction", 3, 3, []uint64{4, 5}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bus := NewEventBus(tc.capacity)
			defer bus.Close()
			for i := 1; i <= 5; i++ {
				if _, err := bus.Emit("ch1", i); err != nil {
					t.Fatal(err)
				}
			}
			out := bus.Replay(map[string]uint64{"ch1": tc.cursor})
			if len(out) != len(tc.wantSeqs) {
				t.Fatalf("replay = %+v, want seqs %v with gap=%v", out, tc.wantSeqs, tc.wantGap)
			}
			for i, e := range out {
				if e.Seq != tc.wantSeqs[i] || e.Gap != tc.wantGap {
					t.Fatalf("replay[%d] = seq %d gap %v, want seq %d gap %v", i, e.Seq, e.Gap, tc.wantSeqs[i], tc.wantGap)
				}
			}
		})
	}
}

func TestEventBus_RingCapacityOne(t *testing.T) {
	// Smallest non-pathological size — exercises the index math edge.
	bus := NewEventBus(1)
	defer bus.Close()

	bus.Emit("ch1", "a")
	bus.Emit("ch1", "b")
	bus.Emit("ch1", "c")

	// Only "c" survives (seq=3). Client at seq 0 is way out of window.
	out := bus.Replay(map[string]uint64{"ch1": 0})
	if len(out) != 1 || !out[0].Gap || out[0].Seq != 3 {
		t.Fatalf("expected gap marker with seq=3, got %+v", out)
	}

	// Client at seq 2 catches the surviving entry.
	out = bus.Replay(map[string]uint64{"ch1": 2})
	if len(out) != 1 || out[0].Gap || out[0].Seq != 3 {
		t.Fatalf("expected single non-gap entry seq=3, got %+v", out)
	}
}

// Three frames on a channel of each retention class, replayed from a
// cursor behind the head and from one above it. Behind, each class answers
// what it retains: every later frame, only the newest (superseded state is
// not lost history), or nothing and no gap (ephemeral frames were never
// history). A cursor above the head names a sequence space that is not
// ours (a restarted backend re-seeds every channel from 1), so every class
// answers a pre-encoded gap marker at the head: an empty, gapless answer
// would leave the client dropping every live event below its stale cursor.
// Live delivery and seq assignment are the same for every class.
func TestEventBus_Replay_CursorAboveHeadGaps(t *testing.T) {
	for _, tc := range []struct {
		name       string
		channel    string
		retention  Retention
		wantBehind []uint64
	}{
		{"default", "ch1", RetentionDefault, []uint64{2, 3}},
		{"latest only", "system:stats", RetentionLatestOnly, []uint64{3}},
		{"ephemeral", "highlight:live", RetentionEphemeral, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if channelRetention(tc.channel) != tc.retention {
				t.Fatalf("%s is no longer retention %v; pick another fixture", tc.channel, tc.retention)
			}
			bus := NewEventBus(10)
			defer bus.Close()
			sub := bus.Subscribe()
			defer sub.Close()
			for i := 1; i <= 3; i++ {
				evt, err := bus.Emit(eventchan.Channel(tc.channel), i)
				if err != nil || evt.Seq != uint64(i) {
					t.Fatalf("emit %d = seq %d, %v; want seq %d", i, evt.Seq, err, i)
				}
			}
			if live := drainEvents(t, sub, 3, time.Second); len(live) != 3 {
				t.Fatalf("live delivery = %d frames, want 3", len(live))
			}

			behind := bus.Replay(map[string]uint64{tc.channel: 1})
			if len(behind) != len(tc.wantBehind) {
				t.Fatalf("behind cursor = %+v, want seqs %v", behind, tc.wantBehind)
			}
			for i, e := range behind {
				if e.Gap || e.Seq != tc.wantBehind[i] {
					t.Fatalf("behind cursor = %+v, want seqs %v and no gap", behind, tc.wantBehind)
				}
			}

			ahead := bus.Replay(map[string]uint64{tc.channel: 900})
			if len(ahead) != 1 || !ahead[0].Gap || ahead[0].Seq != 3 || len(ahead[0].WireBytes) == 0 {
				t.Fatalf("ahead cursor = %+v, want one pre-encoded gap marker at head seq 3", ahead)
			}
		})
	}
}

// A cursor on a channel this process has NEVER emitted on is the
// restart signature: rings are created lazily at the first Emit, so
// "no ring" plus a non-zero cursor means the client is carrying the
// PREVIOUS process's sequence space. Without the marker the client
// drops every live frame below that cursor as a duplicate, silently,
// for as long as it takes the new sequence to overtake it.
//
// The marker's seq is 0, which is below every seq this bus can mint
// (Emit pre-increments), so the client resets to it and the very next
// live frame passes.
func TestEventBus_Replay_AbsentRingWithStaleCursorGaps(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	const channel = "provider:item_event"
	out := bus.Replay(map[string]uint64{channel: 4200})
	if len(out) != 1 {
		t.Fatalf("expected exactly one gap marker, got %d events: %+v", len(out), out)
	}
	if out[0].Channel != channel || !out[0].Gap {
		t.Fatalf("replay = %+v, want a gap marker on %s", out[0], channel)
	}
	if out[0].Seq != 0 {
		t.Fatalf("gap marker seq = %d, want 0 so the next live seq passes the client's cursor", out[0].Seq)
	}
	// Inspect the JSON field itself: unmarshalling into uint64 would hide
	// an omitted zero, but JavaScript rejects that absent sequence.
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(out[0].WireBytes, &wire); err != nil {
		t.Fatal(err)
	}
	if string(wire["seq"]) != "0" {
		t.Fatalf("restart marker must carry explicit seq:0: %s", out[0].WireBytes)
	}

	// And the very next frame this bus mints must sit ABOVE the marker,
	// which is the whole property the seq choice buys.
	first, err := bus.Emit(eventchan.Channel(channel), "after the restart")
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	if first.Seq <= out[0].Seq {
		t.Fatalf("first live seq %d is not above the gap marker's %d", first.Seq, out[0].Seq)
	}
}

// A ZERO cursor on a channel with no ring asks for nothing and gets
// nothing: a fresh client has no sequence space to be wrong about, and
// a marker there would make every boot log a gap.
func TestEventBus_Replay_AbsentRingWithZeroCursorIsSilent(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	if out := bus.Replay(map[string]uint64{"never-emitted": 0}); len(out) != 0 {
		t.Fatalf("zero cursor on an absent ring = %+v, want nothing", out)
	}
}

// Replay with a mix of known + unknown channels returns the known
// channel's events; an unknown channel named with a stale cursor gets
// the reset marker beside them.
func TestEventBus_Replay_MixedKnownUnknown(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	bus.Emit("ch1", "alpha")
	out := bus.Replay(map[string]uint64{
		"ch1":     0,
		"unknown": 5,
	})
	if len(out) != 2 {
		t.Fatalf("expected the ch1 event plus one gap marker, got %+v", out)
	}
	var events, gaps int
	for _, e := range out {
		switch {
		case e.Channel == "ch1" && !e.Gap:
			events++
		case e.Channel == "unknown" && e.Gap && e.Seq == 0:
			gaps++
		default:
			t.Fatalf("unexpected replay entry %+v", e)
		}
	}
	if events != 1 || gaps != 1 {
		t.Fatalf("replay = %+v, want one ch1 event and one unknown gap", out)
	}
}

// Empty LastSeqByChannel short-circuits — production fresh-connect
// flow sends {} and expects no replay (live deliveries take over).
func TestEventBus_Replay_EmptyMapIsNil(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()
	bus.Emit("ch1", "a")
	out := bus.Replay(map[string]uint64{})
	if len(out) != 0 {
		t.Fatalf("expected nil/empty replay for empty input, got %d", len(out))
	}
}

func TestEventBus_Subscribe_LiveDelivery(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	sub := bus.Subscribe()
	defer sub.Close()

	bus.Emit("ch1", "a")
	bus.Emit("ch1", "b")

	got := drainEvents(t, sub, 2, 200*time.Millisecond)
	if len(got) != 2 {
		t.Fatalf("expected 2 live events, got %d", len(got))
	}
	if got[0].Channel != "ch1" || got[1].Channel != "ch1" {
		t.Fatalf("channels lost: %+v", got)
	}
}

// Subscriber.Done() must close on bus.Close() so consumers in
// pumpEvents-style select loops exit promptly.
func TestEventBus_CloseSignalsSubscribers(t *testing.T) {
	bus := NewEventBus(10)
	sub := bus.Subscribe()

	bus.Close()

	select {
	case <-sub.Done():
		// expected
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("Subscriber.Done() not closed after bus.Close()")
	}
}

func TestEventBus_SubscriberCount(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	if got := bus.SubscriberCount(); got != 0 {
		t.Fatalf("empty bus reports %d subscribers", got)
	}

	a := bus.Subscribe()
	b := bus.Subscribe()
	if got := bus.SubscriberCount(); got != 2 {
		t.Fatalf("expected 2 subscribers, got %d", got)
	}

	a.Close()
	if got := bus.SubscriberCount(); got != 1 {
		t.Fatalf("expected 1 subscriber after Close, got %d", got)
	}
	b.Close()
}

func TestEventBus_ChannelFilteredSubscriber(t *testing.T) {
	bus := NewEventBus(8)
	t.Cleanup(bus.Close)
	sub := bus.Subscribe()
	t.Cleanup(sub.Close)
	sub.SetChannels([]string{"notification:send"})

	if got := bus.ChannelSubscriberCount("notification:send"); got != 1 {
		t.Fatalf("notification subscriber count = %d, want 1", got)
	}
	if got := bus.ChannelSubscriberCount("provider:item_event"); got != 0 {
		t.Fatalf("provider subscriber count = %d, want 0", got)
	}
	if _, err := bus.Emit("provider:item_event", "ignored"); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Emit("notification:send", "wanted"); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-sub.Events():
		if event.Channel != "notification:send" {
			t.Fatalf("delivered channel = %q, want notification:send", event.Channel)
		}
	case <-time.After(time.Second):
		t.Fatal("filtered subscriber did not receive selected channel")
	}
}

func TestEventBus_Subscribe_AfterClose(t *testing.T) {
	bus := NewEventBus(10)
	bus.Close()

	sub := bus.Subscribe()
	select {
	case <-sub.Done():
		// A late subscriber belongs to a closed bus and must already be done.
	default:
		t.Fatal("subscriber created after Close remained open")
	}
	if got := bus.SubscriberCount(); got != 0 {
		t.Fatalf("closed bus retained %d late subscribers", got)
	}

	// Emit after Close is silent no-op.
	if event, err := bus.Emit("ch1", "x"); err != nil {
		t.Fatalf("post-close Emit returned error: %v", err)
	} else if event.Seq != 0 {
		t.Fatalf("post-close Emit returned sequence %d, want zero event", event.Seq)
	}
}

type blockingJSONPayload struct {
	started chan<- struct{}
	release <-chan struct{}
}

func (payload blockingJSONPayload) MarshalJSON() ([]byte, error) {
	close(payload.started)
	<-payload.release
	return []byte(`{"value":true}`), nil
}

func TestEventBus_CloseWhileEmitMarshals_DoesNotReopenBus(t *testing.T) {
	bus := NewEventBus(10)
	started := make(chan struct{})
	release := make(chan struct{})
	result := make(chan Event, 1)
	errors := make(chan error, 1)

	go func() {
		event, err := bus.Emit("ch1", blockingJSONPayload{
			started: started,
			release: release,
		})
		result <- event
		errors <- err
	}()

	<-started
	bus.Close()
	close(release)

	if err := <-errors; err != nil {
		t.Fatalf("racing Emit returned error: %v", err)
	}
	if event := <-result; event.Seq != 0 {
		t.Fatalf("racing Emit returned sequence %d, want zero event", event.Seq)
	}
	if replay := bus.Replay(map[string]uint64{"ch1": 0}); len(replay) != 0 {
		t.Fatalf("racing Emit recreated %d replay events after Close", len(replay))
	}
}

func TestEventBus_ConcurrentEmit_AllPersist(t *testing.T) {
	bus := NewEventBus(1000)
	defer bus.Close()

	const publishers = 4
	const each = 100
	var wg sync.WaitGroup
	wg.Add(publishers)
	for p := 0; p < publishers; p++ {
		go func(pid int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				bus.Emit("ch1", map[string]int{"p": pid, "i": i})
			}
		}(p)
	}
	wg.Wait()

	out := bus.Replay(map[string]uint64{"ch1": 0})
	if len(out) != publishers*each {
		t.Fatalf("expected %d events, got %d (concurrent publish lost frames)",
			publishers*each, len(out))
	}
	// Sequences must be a contiguous 1..N (no gaps under concurrency).
	for i, e := range out {
		if e.Seq != uint64(i+1) {
			t.Fatalf("expected contiguous seq, got %d at index %d", e.Seq, i)
		}
	}
}

// TestEventBus_SlowSubscriberDropsButRingPersists pins the asymmetric
// drop contract: a slow subscriber that doesn't drain its delivery
// channel saturates at DefaultSubscriberBuffer, but the per-channel
// ring keeps storing every emit so a Replay request from the same
// subscriber (after it catches up) sees the full sequence.
//
// This is the load-bearing rule that makes wsClient's per-channel
// seq-gap detection work: the bus drops to the slow subscriber, the
// next event the subscriber reads carries a non-contiguous seq, and
// the client re-fetches via list endpoints. Without ring persistence,
// a slow subscriber would lose data permanently — even after catching
// up, no Replay path could recover it.
func TestEventBus_SlowSubscriberDropsButRingPersists(t *testing.T) {
	// A ring shallower than the emits below, so both edges of the window
	// are reachable.
	const ringCapacity = 1000
	bus := NewEventBus(ringCapacity)
	defer bus.Close()

	sub := bus.Subscribe()
	defer sub.Close()

	// Emit beyond the subscriber buffer cap. The bus's deliver() drops
	// silently on a full buffer; the ring keeps appending up to the
	// ring capacity.
	const overflow = DefaultSubscriberBuffer + 10
	for i := 0; i < overflow; i++ {
		if _, err := bus.Emit("ch1", i); err != nil {
			t.Fatalf("emit %d: %v", i, err)
		}
	}

	// The subscriber's buffered channel is at most DefaultSubscriberBuffer
	// items — the deliveries past that point dropped silently. Drain
	// what we can and assert we never see more than the cap.
	drained := drainEvents(t, sub, DefaultSubscriberBuffer+1, 200*time.Millisecond)
	if len(drained) > DefaultSubscriberBuffer {
		t.Fatalf("subscriber drained %d events, want <= %d (buffer cap)", len(drained), DefaultSubscriberBuffer)
	}

	// The ring kept the newest ringCapacity events. With 1034 emits the
	// oldest 34 evicted, so a replay from seq 0 returns a gap marker at
	// the head (seq=1034) instead of partial history.
	out := bus.Replay(map[string]uint64{"ch1": 0})
	if len(out) != 1 || !out[0].Gap {
		t.Fatalf("expected gap marker for out-of-window replay, got %d events (gap=%v)", len(out), out[0].Gap)
	}
	if out[0].Seq != uint64(overflow) {
		t.Fatalf("gap should carry head seq=%d, got %d", overflow, out[0].Seq)
	}

	// In-window replay (last surviving event is overflow-cap+1; ask for
	// everything since then-1) should return the surviving entries
	// without a gap marker — proving the ring kept N items even though
	// the subscriber dropped them.
	survivingStart := uint64(overflow - ringCapacity)
	out = bus.Replay(map[string]uint64{"ch1": survivingStart})
	if len(out) != ringCapacity {
		t.Fatalf("in-window replay got %d events, want %d", len(out), ringCapacity)
	}
	for _, e := range out {
		if e.Gap {
			t.Fatalf("in-window replay should not have gap markers")
		}
	}
}

// TestEventBus_PreEncodedWireBytesMatchEnvelope pins the contract that
// the WireBytes pre-encoding produced by Emit is byte-equivalent to the
// ServerFrame{type:"event", channel, seq, data} envelope a per-event
// marshal would produce. The conn pump writes WireBytes verbatim — if
// the encoding diverges (field order, omission, missing wrapper) the
// frontend either rejects the frame or sees ghost shape changes.
//
// We round-trip WireBytes through json.Unmarshal into ServerFrame and
// compare every field against what Emit reported and the original
// payload. The restart-marker test separately checks field presence:
// decoding into a Go zero value cannot detect an omitted field.
func TestEventBus_PreEncodedWireBytesMatchEnvelope(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	type payload struct {
		Title string `json:"title"`
		N     int    `json:"n"`
	}
	in := payload{Title: "hello", N: 7}
	evt, err := bus.Emit("ch1", in)
	if err != nil {
		t.Fatal(err)
	}
	if len(evt.WireBytes) == 0 {
		t.Fatalf("Emit must populate WireBytes; got empty")
	}

	var frame ServerFrame
	if err := json.Unmarshal(evt.WireBytes, &frame); err != nil {
		t.Fatalf("WireBytes is not valid JSON: %v (%s)", err, string(evt.WireBytes))
	}

	if frame.Type != frameTypeEvent {
		t.Errorf("WireBytes Type = %q, want %q", frame.Type, frameTypeEvent)
	}
	if frame.Channel != evt.Channel {
		t.Errorf("WireBytes Channel = %q, want %q", frame.Channel, evt.Channel)
	}
	if frame.Seq != evt.Seq {
		t.Errorf("WireBytes Seq = %d, want %d", frame.Seq, evt.Seq)
	}
	if frame.Gap != evt.Gap {
		t.Errorf("WireBytes Gap = %v, want %v", frame.Gap, evt.Gap)
	}
	// Data must round-trip back to the original payload — proves the
	// envelope didn't double-encode or lose the inner JSON.
	var got payload
	if err := json.Unmarshal(frame.Data, &got); err != nil {
		t.Fatalf("envelope Data not valid JSON: %v", err)
	}
	if got != in {
		t.Errorf("WireBytes Data round-trip = %+v, want %+v", got, in)
	}
}

// TestEventBus_GapMarkerHasWireBytes mirrors the live-pump contract for
// the replay path: a synthetic gap-marker carries WireBytes too, so the
// conn pump can write it without re-marshalling. Without this the gap
// path silently fell back to the marshal slow path on every reconnect.
func TestEventBus_GapMarkerHasWireBytes(t *testing.T) {
	bus := NewEventBus(2)
	defer bus.Close()

	// Overflow the ring so a fresh client at seq=0 sees a gap marker.
	for i := 0; i < 5; i++ {
		bus.Emit("ch1", i)
	}

	out := bus.Replay(map[string]uint64{"ch1": 0})
	if len(out) != 1 || !out[0].Gap {
		t.Fatalf("expected single gap marker, got %d (%+v)", len(out), out)
	}
	gap := out[0]
	if len(gap.WireBytes) == 0 {
		t.Fatalf("gap marker missing WireBytes")
	}
	var frame ServerFrame
	if err := json.Unmarshal(gap.WireBytes, &frame); err != nil {
		t.Fatalf("gap WireBytes invalid JSON: %v", err)
	}
	if !frame.Gap || frame.Type != frameTypeEvent || frame.Channel != "ch1" {
		t.Fatalf("gap WireBytes envelope unexpected: %+v", frame)
	}
}

// TestEventBus_SubscribeMaintainsList pins the maintained-slice
// invariant: subList must mirror the subs map after every join/leave.
// A bug here either delivers events to closed subscribers (ghost in
// list) or silently drops live deliveries to attached subscribers
// (missing from list). Both regressions are silent in the user-facing
// streaming UX, so we assert the invariant explicitly.
func TestEventBus_SubscribeMaintainsList(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	a := bus.Subscribe()
	b := bus.Subscribe()
	c := bus.Subscribe()

	bus.mu.RLock()
	if len(bus.subList) != 3 || len(bus.subs) != 3 {
		bus.mu.RUnlock()
		t.Fatalf("expected 3 subs after 3 Subscribes, got list=%d map=%d", len(bus.subList), len(bus.subs))
	}
	bus.mu.RUnlock()

	b.Close()

	bus.mu.RLock()
	if len(bus.subList) != 2 || len(bus.subs) != 2 {
		bus.mu.RUnlock()
		t.Fatalf("expected 2 subs after Close, got list=%d map=%d", len(bus.subList), len(bus.subs))
	}
	for _, s := range bus.subList {
		if s == b {
			bus.mu.RUnlock()
			t.Fatalf("closed subscriber still in subList")
		}
	}
	bus.mu.RUnlock()

	a.Close()
	c.Close()

	bus.mu.RLock()
	got := len(bus.subList)
	bus.mu.RUnlock()
	if got != 0 {
		t.Fatalf("expected empty subList after all Closes, got %d", got)
	}
}

// drainEvents pulls up to n events from the subscriber within the
// given timeout. Returns whatever it got — caller asserts on len.
func drainEvents(t *testing.T, sub *Subscriber, n int, timeout time.Duration) []Event {
	t.Helper()
	out := make([]Event, 0, n)
	deadline := time.After(timeout)
	for len(out) < n {
		select {
		case e := <-sub.Events():
			out = append(out, e)
		case <-deadline:
			return out
		}
	}
	return out
}

// TestEventBus_RingGrowsThroughAllStagesThenEvicts drives one channel
// through every backing-array transition: empty → initial allocation →
// two doublings (the second clamped by capacity) → eviction. Replay
// after the growth chain must return the surviving window in order —
// proving grow() re-linearizes head/count correctly at each stage.
func TestEventBus_RingGrowsThroughAllStagesThenEvicts(t *testing.T) {
	// 40 sits between growth stages: 16 → 32 → clamp at 40 → evict.
	bus := NewEventBus(40)
	defer bus.Close()

	for i := 1; i <= 45; i++ {
		if _, err := bus.Emit("ch1", i); err != nil {
			t.Fatalf("emit %d: %v", i, err)
		}
	}

	// 45 emits into a 40-cap ring: surviving seqs are 6..45. A client
	// at lastSeq=5 sits exactly on the in-window edge.
	out := bus.Replay(map[string]uint64{"ch1": 5})
	if len(out) != 40 {
		t.Fatalf("replay returned %d events, want 40", len(out))
	}
	for i, e := range out {
		if want := uint64(6 + i); e.Seq != want {
			t.Fatalf("replay[%d].Seq = %d, want %d (growth must preserve order)", i, e.Seq, want)
		}
		if e.Gap {
			t.Fatalf("replay[%d] unexpectedly a gap marker", i)
		}
	}

	// One past the edge gaps.
	out = bus.Replay(map[string]uint64{"ch1": 4})
	if len(out) != 1 || !out[0].Gap {
		t.Fatalf("lastSeq=4 must gap, got %+v", out)
	}
}

// TestEventBus_RingRetainsWireBytesOnly pins the ring's single-copy
// payload retention: replayed events carry no Data (the ring drops it
// at append — retaining it would hold every payload twice) but their
// WireBytes still decode to a complete, correct envelope, which is
// what the replay write path sends verbatim.
func TestEventBus_RingRetainsWireBytesOnly(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	type payload struct {
		Title string `json:"title"`
	}
	if _, err := bus.Emit("ch1", payload{Title: "hello"}); err != nil {
		t.Fatal(err)
	}

	out := bus.Replay(map[string]uint64{"ch1": 0})
	if len(out) != 1 {
		t.Fatalf("replay returned %d events, want 1", len(out))
	}
	if out[0].Data != nil {
		t.Fatalf("ring retained Data (%s); WireBytes already embeds the payload", string(out[0].Data))
	}
	var frame ServerFrame
	if err := json.Unmarshal(out[0].WireBytes, &frame); err != nil {
		t.Fatalf("replayed WireBytes not valid JSON: %v", err)
	}
	var got payload
	if err := json.Unmarshal(frame.Data, &got); err != nil {
		t.Fatalf("envelope Data not valid JSON: %v", err)
	}
	if got.Title != "hello" || frame.Seq != 1 || frame.Channel != "ch1" {
		t.Fatalf("replayed envelope = %+v (payload %+v), want ch1 seq 1 title hello", frame, got)
	}
}

func TestEventBus_LatestOnlyChannel_RetainsOneAndNeverGaps(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	// system:stats is RetentionLatestOnly in channelPolicies: whole-state
	// frames where the newest supersedes everything prior.
	for i := 1; i <= 5; i++ {
		bus.Emit("system:stats", i)
	}

	// A fresh client (or one that missed any number of frames) gets
	// exactly the newest frame — never a gap marker, which would make
	// it log/recover for state the frame in hand already replaces.
	out := bus.Replay(map[string]uint64{"system:stats": 0})
	if len(out) != 1 || out[0].Gap || out[0].Seq != 5 {
		t.Fatalf("expected single non-gap newest frame seq=5, got %+v", out)
	}
	if string(out[0].WireBytes) == "" {
		t.Fatalf("replayed frame must carry pre-encoded wire bytes")
	}

	// A client already at head gets nothing.
	out = bus.Replay(map[string]uint64{"system:stats": 5})
	if len(out) != 0 {
		t.Fatalf("expected no replay at head, got %+v", out)
	}

	// Sequence numbering is unaffected by the shallow ring.
	evt, err := bus.Emit("system:stats", 6)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if evt.Seq != 6 {
		t.Fatalf("expected seq 6, got %d", evt.Seq)
	}
}

// TestEventBus_EmitWireBytesByteIdentical pins the append-splice
// encoding (appendEventWire) byte-for-byte against the reflection
// marshal it replaced. Channels with JSON-special and multibyte
// characters exercise the cached escaped-channel prefix; payload
// shapes exercise the data splice.
func TestEventBus_EmitWireBytesByteIdentical(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	channels := []string{
		"provider:item_event",
		`ch"quote\slash`,
		"ch<&>html",
		"chанал-ünïcode",
	}
	payloads := []any{
		map[string]any{"title": "hello", "n": 7},
		"plain <string> & escape",
		nil,
		[]int{1, 2, 3},
	}
	for _, ch := range channels {
		for i, p := range payloads {
			evt, err := bus.Emit(eventchan.Channel(ch), p)
			if err != nil {
				t.Fatalf("emit %q #%d: %v", ch, i, err)
			}
			want, err := encodeEventFrame(evt)
			if err != nil {
				t.Fatalf("reference encode %q #%d: %v", ch, i, err)
			}
			if !bytes.Equal(evt.WireBytes, want) {
				t.Fatalf("WireBytes diverged from reflection marshal for %q #%d:\n got %s\nwant %s",
					ch, i, evt.WireBytes, want)
			}
		}
	}
}

// TestEventBus_AppendEventWireAllocatesOnce pins the cost the envelope
// encoding runs under the bus mutex: one allocation.
func TestEventBus_AppendEventWireAllocatesOnce(t *testing.T) {
	r := newRing("provider:item_event", 10, 0)
	data := []byte(`{"title":"hello","n":7}`)
	var wire []byte
	if allocs := testing.AllocsPerRun(200, func() { wire = r.appendEventWire(18446744073709551615, data) }); allocs != 1 && !raceEnabled {
		t.Fatalf("appendEventWire allocated %v times, want 1", allocs)
	}
	if want := `{"type":"event","channel":"provider:item_event","seq":18446744073709551615,"data":{"title":"hello","n":7}}`; string(wire) != want {
		t.Fatalf("wire = %s, want %s", wire, want)
	}
}

// TestEventBus_LiveEventDataAliasesWireBytes pins the single-copy
// contract for live fanout: Data is a subslice of WireBytes (payload
// bytes inside the envelope), so a queued event retains one payload
// buffer, not two, while non-wire subscribers can still decode Data.
func TestEventBus_LiveEventDataAliasesWireBytes(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()

	sub := bus.Subscribe()
	defer sub.Close()

	payload := map[string]string{"k": "v"}
	emitted, err := bus.Emit("ch1", payload)
	if err != nil {
		t.Fatal(err)
	}
	for _, evt := range []Event{emitted, drainEvents(t, sub, 1, time.Second)[0]} {
		if len(evt.Data) == 0 {
			t.Fatal("live event must carry Data (harness consumers decode it)")
		}
		var got map[string]string
		if err := json.Unmarshal(evt.Data, &got); err != nil {
			t.Fatalf("Data does not decode: %v", err)
		}
		if got["k"] != "v" {
			t.Fatalf("Data round-trip = %v", got)
		}
		dataStart := len(evt.WireBytes) - 1 - len(evt.Data)
		if &evt.Data[0] != &evt.WireBytes[dataStart] {
			t.Fatal("Data must alias the payload bytes inside WireBytes (one copy per queued event)")
		}
	}
}

// TestEventBus_ConcurrentEmit_SubscriberSeqOrderedPerChannel pins the
// ordering contract under the narrowed critical section: with one
// emitter goroutine per channel, a subscriber must observe each
// channel's seqs strictly contiguous — restructuring Emit's locking
// must not let ring/seq assignment and fanout race into reordering
// within a channel.
func TestEventBus_ConcurrentEmit_SubscriberSeqOrderedPerChannel(t *testing.T) {
	bus := NewEventBus(0)
	defer bus.Close()

	sub := bus.Subscribe()
	defer sub.Close()

	const chans = 4
	const each = 100 // chans*each < DefaultSubscriberBuffer: no drops
	var wg sync.WaitGroup
	for c := range chans {
		wg.Go(func() {
			channel := fmt.Sprintf("ch%d", c)
			for range each {
				if _, err := bus.Emit(eventchan.Channel(channel), "x"); err != nil {
					t.Errorf("emit %s: %v", channel, err)
					return
				}
			}
		})
	}
	wg.Wait()

	got := drainEvents(t, sub, chans*each, 2*time.Second)
	if len(got) != chans*each {
		t.Fatalf("drained %d events, want %d", len(got), chans*each)
	}
	next := make(map[string]uint64, chans)
	for i, e := range got {
		if e.Seq != next[e.Channel]+1 {
			t.Fatalf("event %d on %s: seq %d after %d (must be contiguous per channel)",
				i, e.Channel, e.Seq, next[e.Channel])
		}
		next[e.Channel] = e.Seq
	}
}

// A provider:item_event channel has one emitter goroutine per live provider
// session. Sequence assignment and live fanout are one ordered operation: a
// subscriber must never observe a later session's event before an earlier
// sequence from another session on the same channel.
func TestEventBus_ConcurrentSameChannelEmit_PreservesLiveSequence(t *testing.T) {
	const emitters = 16
	const each = 2_000
	const total = emitters * each

	bus := NewEventBus(0)
	// Keep this test about ordering rather than the subscriber's deliberate
	// bounded-overflow behavior. Production drains concurrently; a test that
	// waits until every emitter returns needs room for the whole burst.
	bus.subBuf = total
	defer bus.Close()

	sub := bus.Subscribe()
	defer sub.Close()

	start := make(chan struct{})
	var wg sync.WaitGroup
	for emitter := range emitters {
		wg.Go(func() {
			<-start
			for index := range each {
				if _, err := bus.Emit(eventchan.ProviderItemEvent, struct {
					Emitter int `json:"emitter"`
					Index   int `json:"index"`
				}{Emitter: emitter, Index: index}); err != nil {
					t.Errorf("emit %d/%d: %v", emitter, index, err)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()

	got := drainEvents(t, sub, total, 5*time.Second)
	if len(got) != total {
		t.Fatalf("drained %d events, want %d", len(got), total)
	}
	for index, event := range got {
		if want := uint64(index + 1); event.Seq != want {
			t.Fatalf("event %d has seq %d, want %d", index, event.Seq, want)
		}
	}
}

// TestEventBus_SubscriberOriginFilterAtEnqueue pins that an armed
// origin filter keeps invisible channels from ever occupying buffer
// slots, and that the delivered set exactly matches what pump-side
// eventVisibleToOrigin filtering would have produced — with an unset
// filter preserving the deliver-everything default for non-conn
// subscribers.
func TestEventBus_SubscriberOriginFilterAtEnqueue(t *testing.T) {
	channels := []string{
		// backend:attach, not one of the state channels: loopback-only is
		// a host-directive residue now (see
		// TestLoopbackOnlyIsForHostDirectivesOnly), and this fixture needs
		// a member of each class with the DEFAULT retention so every
		// channel below is really retained and really drained.
		"backend:attach", // loopback-only
		"thread:updated", // universal
	}
	cases := []struct {
		name     string
		loopback *bool
	}{
		{"remote", ptrBool(false)},
		{"loopback", ptrBool(true)},
		{"unfiltered", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus := NewEventBus(10)
			defer bus.Close()
			sub := bus.Subscribe()
			defer sub.Close()
			if tc.loopback != nil {
				sub.SetOriginLoopback(*tc.loopback)
			}

			want := make(map[string]bool, len(channels))
			for _, ch := range channels {
				if _, err := bus.Emit(eventchan.Channel(ch), "x"); err != nil {
					t.Fatalf("emit %s: %v", ch, err)
				}
				want[ch] = tc.loopback == nil || eventVisibleToOrigin(ch, *tc.loopback)
			}

			got := make(map[string]bool, len(channels))
			for _, e := range drainEvents(t, sub, len(channels), 200*time.Millisecond) {
				got[e.Channel] = true
			}
			for _, ch := range channels {
				if got[ch] != want[ch] {
					t.Errorf("channel %s delivered=%v, want %v", ch, got[ch], want[ch])
				}
			}
		})
	}
}

func ptrBool(v bool) *bool { return &v }

// TestEventBus_DropStampsNextSameChannelEventWithGap: a subscriber that
// dropped an event learns about the loss from the NEXT event that fits
// on that channel — it arrives Gap-stamped with a re-encoded envelope —
// even though nothing else ever exposes a seq skip. The wave after that
// is clean again.
func TestEventBus_DropStampsNextSameChannelEventWithGap(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()
	bus.subBuf = 1
	sub := bus.Subscribe()
	defer sub.Close()

	if _, err := bus.Emit("test:chA", 1); err != nil { // fills the buffer
		t.Fatalf("emit 1: %v", err)
	}
	if _, err := bus.Emit("test:chA", 2); err != nil { // dropped
		t.Fatalf("emit 2: %v", err)
	}
	first := drainEvents(t, sub, 1, time.Second)
	if len(first) != 1 || first[0].Seq != 1 || first[0].Gap {
		t.Fatalf("expected clean seq-1 event first, got %+v", first)
	}

	if _, err := bus.Emit("test:chA", 3); err != nil {
		t.Fatalf("emit 3: %v", err)
	}
	stamped := drainEvents(t, sub, 1, time.Second)
	if len(stamped) != 1 {
		t.Fatalf("expected the stamped event, got none")
	}
	got := stamped[0]
	if !got.Gap || got.Seq != 3 || got.Channel != "test:chA" {
		t.Fatalf("expected gap-stamped seq-3 event, got %+v", got)
	}
	var frame ServerFrame
	if err := json.Unmarshal(got.WireBytes, &frame); err != nil {
		t.Fatalf("decode stamped WireBytes: %v", err)
	}
	if !frame.Gap || frame.Seq != 3 || string(frame.Data) != "3" {
		t.Fatalf("stamped envelope wrong: gap=%v seq=%d data=%s", frame.Gap, frame.Seq, frame.Data)
	}

	if _, err := bus.Emit("test:chA", 4); err != nil {
		t.Fatalf("emit 4: %v", err)
	}
	clean := drainEvents(t, sub, 1, time.Second)
	if len(clean) != 1 || clean[0].Gap {
		t.Fatalf("expected the flag cleared after the announcement, got %+v", clean)
	}
}

// TestEventBus_DropOnOtherChannelFlushesStandaloneMarker: a loss on a
// channel that never sees another event is announced by a standalone
// {gap:true, data:null} marker (Replay's marker shape) enqueued ahead of
// the next delivery on any other channel.
func TestEventBus_DropOnOtherChannelFlushesStandaloneMarker(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()
	bus.subBuf = 2
	sub := bus.Subscribe()
	defer sub.Close()

	if _, err := bus.Emit("test:chA", 1); err != nil {
		t.Fatalf("emit a1: %v", err)
	}
	if _, err := bus.Emit("test:chA", 2); err != nil { // buffer now full
		t.Fatalf("emit a2: %v", err)
	}
	if _, err := bus.Emit("test:chB", 1); err != nil { // dropped
		t.Fatalf("emit b1: %v", err)
	}
	if got := drainEvents(t, sub, 2, time.Second); len(got) != 2 {
		t.Fatalf("expected the two buffered events, got %d", len(got))
	}

	if _, err := bus.Emit("test:chA", 3); err != nil {
		t.Fatalf("emit a3: %v", err)
	}
	got := drainEvents(t, sub, 2, time.Second)
	if len(got) != 2 {
		t.Fatalf("expected marker + event, got %d", len(got))
	}
	marker, evt := got[0], got[1]
	if !marker.Gap || marker.Channel != "test:chB" || marker.Seq != 1 || len(marker.Data) != 0 {
		t.Fatalf("expected standalone chB gap marker with omitted Data first, got %+v", marker)
	}
	var frame ServerFrame
	if err := json.Unmarshal(marker.WireBytes, &frame); err != nil {
		t.Fatalf("decode marker WireBytes: %v", err)
	}
	if !frame.Gap || frame.Channel != "test:chB" {
		t.Fatalf("marker envelope wrong: %+v", frame)
	}
	if evt.Gap || evt.Channel != "test:chA" || evt.Seq != 3 {
		t.Fatalf("expected clean chA event after marker, got %+v", evt)
	}
}

// TestEventBus_MarkerThatDoesNotFitSurvivesForNextDelivery: a standing
// full buffer keeps the loss flagged rather than forgetting it.
func TestEventBus_MarkerThatDoesNotFitSurvivesForNextDelivery(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()
	bus.subBuf = 1
	sub := bus.Subscribe()
	defer sub.Close()

	if _, err := bus.Emit("test:chA", 1); err != nil { // fills the buffer
		t.Fatalf("emit a1: %v", err)
	}
	if _, err := bus.Emit("test:chB", 1); err != nil { // dropped
		t.Fatalf("emit b1: %v", err)
	}
	// Buffer still full: the flush attempt cannot place chB's marker, and
	// chA's event itself drops too (flagging chA as well).
	if _, err := bus.Emit("test:chA", 2); err != nil {
		t.Fatalf("emit a2: %v", err)
	}
	if got := drainEvents(t, sub, 1, time.Second); len(got) != 1 || got[0].Seq != 1 {
		t.Fatalf("expected only the seq-1 event, got %+v", got)
	}
	// Room for one frame now exists: the next delivery flushes chB's
	// marker into it, and the chA event behind it drops. Delivery runs
	// synchronously inside Emit, so the buffer is settled when Emit returns.
	if _, err := bus.Emit("test:chA", 3); err != nil {
		t.Fatalf("emit a3: %v", err)
	}
	if got := drainEvents(t, sub, 1, time.Second); len(got) != 1 || !got[0].Gap || got[0].Channel != "test:chB" {
		t.Fatalf("expected the chB marker, got %+v", got)
	}
	select {
	case e := <-sub.Events():
		t.Fatalf("the chA event behind the marker was delivered: %+v", e)
	default:
	}
}

// TestEventBus_LatestOnlyDropIsNotAnnounced: whole-state channels get no
// gap treatment on drop — the next frame supersedes the lost one, the
// same reasoning as Replay's latest-only carve-out.
func TestEventBus_LatestOnlyDropIsNotAnnounced(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()
	bus.subBuf = 1
	sub := bus.Subscribe()
	defer sub.Close()

	channel := string(eventchan.SystemStats)
	if _, err := bus.Emit(eventchan.SystemStats, 1); err != nil { // fills the buffer
		t.Fatalf("emit 1: %v", err)
	}
	if _, err := bus.Emit(eventchan.SystemStats, 2); err != nil { // dropped, no flag
		t.Fatalf("emit 2: %v", err)
	}
	if got := drainEvents(t, sub, 1, time.Second); len(got) != 1 {
		t.Fatalf("expected the buffered frame, got %d", len(got))
	}
	if _, err := bus.Emit(eventchan.SystemStats, 3); err != nil {
		t.Fatalf("emit 3: %v", err)
	}
	got := drainEvents(t, sub, 1, time.Second)
	if len(got) != 1 || got[0].Gap || got[0].Channel != channel {
		t.Fatalf("expected clean superseding frame, got %+v", got)
	}
	if pending := sub.takeDeferred(); pending != nil {
		t.Fatalf("periodic system:stats drop must stay disposable, got pending=%+v", pending)
	}
}

// TestEventBus_LatestOnlyStateDropCoalescesAndDeliversWithoutFurtherEmits verifies
// that non-periodic RetentionLatestOnly channels (e.g. workflow:engine-state,
// power:keepawake) coalesce their newest dropped frame on live buffer overflow
// and deliver the real payload once the queue drains, even when no producer emits again.
func TestEventBus_LatestOnlyStateDropCoalescesAndDeliversWithoutFurtherEmits(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()
	bus.subBuf = 1
	sub := bus.Subscribe()
	defer sub.Close()

	// Fill the subscriber queue with an unrelated channel.
	if _, err := bus.Emit(eventchan.ProviderItemEvent, map[string]string{"id": "fill"}); err != nil {
		t.Fatalf("emit filler: %v", err)
	}
	// Two toggles overflow the full queue; only the final toggle should survive.
	if _, err := bus.Emit(eventchan.WorkflowEngineState, map[string]bool{"paused": true}); err != nil {
		t.Fatalf("emit toggle 1: %v", err)
	}
	if _, err := bus.Emit(eventchan.WorkflowEngineState, map[string]bool{"paused": false}); err != nil {
		t.Fatalf("emit toggle 2: %v", err)
	}
	if _, err := bus.Emit(eventchan.PowerKeepAwake, map[string]string{"mode": "awake"}); err != nil {
		t.Fatalf("emit keepawake: %v", err)
	}

	// Drain the filler and verify latestReady fired with zero subsequent emissions.
	_ = drainEvents(t, sub, 1, time.Second)
	select {
	case <-sub.latestReady():
	case <-time.After(time.Second):
		t.Fatal("latestReady did not signal after RetentionLatestOnly state drop")
	}
	pending := sub.takeDeferred()
	if len(pending) != 2 {
		t.Fatalf("takeDeferred() len = %d, want 2: %+v", len(pending), pending)
	}
	if pending[0].Channel != string(eventchan.WorkflowEngineState) || pending[0].Gap || string(pending[0].Data) != `{"paused":false}` {
		t.Fatalf("pending[0] = %+v, want clean coalesced workflow:engine-state payload in emission order", pending[0])
	}
	if pending[1].Channel != string(eventchan.PowerKeepAwake) || pending[1].Gap || string(pending[1].Data) != `{"mode":"awake"}` {
		t.Fatalf("pending[1] = %+v, want clean power:keepawake payload in emission order", pending[1])
	}
	// A subsequent live emit that fits clears any stale pending frame for that channel.
	if _, err := bus.Emit(eventchan.ProviderItemEvent, map[string]string{"id": "fill-2"}); err != nil {
		t.Fatalf("emit filler 2: %v", err)
	}
	if _, err := bus.Emit(eventchan.WorkflowEngineState, map[string]bool{"paused": true}); err != nil {
		t.Fatalf("emit dropped toggle: %v", err)
	}
	_ = drainEvents(t, sub, 1, time.Second)
	if _, err := bus.Emit(eventchan.WorkflowEngineState, map[string]bool{"paused": false}); err != nil {
		t.Fatalf("emit superseding live toggle: %v", err)
	}
	if got := drainEvents(t, sub, 1, time.Second); len(got) != 1 || string(got[0].Data) != `{"paused":false}` {
		t.Fatalf("live toggle = %+v, want paused=false", got)
	}
	if leftover := sub.takeDeferred(); leftover != nil {
		t.Fatalf("superseding live emit should have cleared pending latest, got %+v", leftover)
	}
}

// TestEventBus_StandaloneGapMarkerOmitsData verifies that standalone gap markers
// (both replay and mid-connection flush) omit the wire "data" key so clients can
// unambiguously distinguish them from a piggybacked gap riding a real null Signal.
func TestEventBus_StandaloneGapMarkerOmitsData(t *testing.T) {
	marker := replayGapMarker(string(eventchan.KeybindingsUpdated), 4)
	var raw map[string]any
	if err := json.Unmarshal(marker.WireBytes, &raw); err != nil {
		t.Fatalf("unmarshal replay gap marker: %v", err)
	}
	if _, hasData := raw["data"]; hasData {
		t.Fatalf("standalone replay gap marker must omit data key, got %s", marker.WireBytes)
	}

	bus := NewEventBus(10)
	defer bus.Close()
	bus.subBuf = 1
	sub := bus.Subscribe()
	defer sub.Close()
	if _, err := bus.Emit(eventchan.ProviderItemEvent, map[string]string{"id": "fill"}); err != nil {
		t.Fatalf("emit fill: %v", err)
	}
	if _, err := bus.Emit(eventchan.ThreadUpdated, map[string]string{"action": "patch"}); err != nil {
		t.Fatalf("emit dropped: %v", err)
	}
	_ = drainEvents(t, sub, 1, time.Second)
	if _, err := bus.Emit(eventchan.ProjectUpdated, map[string]string{"action": "updated"}); err != nil {
		t.Fatalf("emit flush trigger: %v", err)
	}
	got := drainEvents(t, sub, 1, time.Second)
	if len(got) != 1 || !got[0].Gap || got[0].Channel != string(eventchan.ThreadUpdated) {
		t.Fatalf("expected flushed standalone gap marker for thread:updated, got %+v", got)
	}
	raw = nil
	if err := json.Unmarshal(got[0].WireBytes, &raw); err != nil {
		t.Fatalf("unmarshal flushed gap marker: %v", err)
	}
	if _, hasData := raw["data"]; hasData {
		t.Fatalf("standalone flushed gap marker must omit data key, got %s", got[0].WireBytes)
	}
}

// emitItem publishes one transcript frame addressed to thread.
func emitItem(t *testing.T, bus *EventBus, thread string, payload any) {
	t.Helper()
	if _, err := bus.EmitEntity(eventchan.ProviderItemEvent, thread, payload); err != nil {
		t.Fatalf("emit for %q: %v", thread, err)
	}
}

// decodedGapThreads reads an announcement's attribution back off the wire.
func decodedGapThreads(t *testing.T, e Event) []string {
	t.Helper()
	var frame ServerFrame
	if err := json.Unmarshal(e.WireBytes, &frame); err != nil {
		t.Fatalf("decode WireBytes: %v", err)
	}
	if !frame.Gap {
		t.Fatalf("frame carries no gap: %s", e.WireBytes)
	}
	return frame.GapThreads
}

// TestEventBus_DropAnnouncementNamesDroppedThreads: the loss announcement
// names the threads whose frames were dropped, sorted, and only them. A
// frame the watch filter withheld is not a loss and is not named, and the
// set starts empty again once announced.
func TestEventBus_DropAnnouncementNamesDroppedThreads(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()
	bus.subBuf = 1
	sub := bus.Subscribe()
	defer sub.Close()
	sub.SetWatch([]string{"thread-A", "thread-B", "thread-C"}, nil, nil)

	emitItem(t, bus, "thread-A", 1) // fills the buffer
	emitItem(t, bus, "thread-C", 2) // dropped
	emitItem(t, bus, "thread-X", 3) // withheld: not watched
	emitItem(t, bus, "thread-B", 4) // dropped
	emitItem(t, bus, "thread-C", 5) // dropped
	if got := drainEvents(t, sub, 1, time.Second); len(got) != 1 || got[0].Gap {
		t.Fatalf("expected the clean first frame, got %+v", got)
	}

	emitItem(t, bus, "thread-A", 6)
	got := drainEvents(t, sub, 1, time.Second)
	if len(got) != 1 || !got[0].Gap {
		t.Fatalf("expected the stamped frame, got %+v", got)
	}
	if want := []string{"thread-B", "thread-C"}; !slices.Equal(got[0].GapThreads, want) {
		t.Fatalf("GapThreads = %v, want %v", got[0].GapThreads, want)
	}
	if wire := decodedGapThreads(t, got[0]); !slices.Equal(wire, []string{"thread-B", "thread-C"}) {
		t.Fatalf("wire gapThreads = %v", wire)
	}
	// Spelled out: the client (frontend/src/lib/transport/wsClient.ts
	// gapEvent) reads this name, not this package's struct tag.
	if !bytes.Contains(got[0].WireBytes, []byte(`"gapThreads":["thread-B","thread-C"]`)) {
		t.Fatalf("attribution is not on the wire under the name the client reads: %s", got[0].WireBytes)
	}

	emitItem(t, bus, "thread-A", 7) // fills the buffer
	emitItem(t, bus, "thread-A", 8) // dropped
	drainEvents(t, sub, 1, time.Second)
	emitItem(t, bus, "thread-B", 9)
	got = drainEvents(t, sub, 1, time.Second)
	if len(got) != 1 || !slices.Equal(got[0].GapThreads, []string{"thread-A"}) {
		t.Fatalf("second announcement = %+v, want only thread-A", got)
	}
}

// TestEventBus_UnattributedDropAnnouncesNoThreads: one dropped frame with
// no entity key, before or after keyed drops, makes the announcement name
// nothing, so the client recovers everything. So do more keys than a watch
// set may hold, and the wire then omits the field. Exactly as many keys as
// a watch set may hold is still an attributed loss.
func TestEventBus_UnattributedDropAnnouncesNoThreads(t *testing.T) {
	cases := map[string]struct {
		drop  func(t *testing.T, bus *EventBus)
		named int // threads the announcement names; 0 is unattributed
	}{
		"keyless after keyed": {drop: func(t *testing.T, bus *EventBus) {
			emitItem(t, bus, "thread-B", 2)
			emitItem(t, bus, "", 3)
		}},
		"keyed after keyless": {drop: func(t *testing.T, bus *EventBus) {
			emitItem(t, bus, "", 2)
			emitItem(t, bus, "thread-B", 3)
		}},
		"more keys than a watch set": {drop: func(t *testing.T, bus *EventBus) {
			for i := 0; i <= MaxWatchThreads; i++ {
				emitItem(t, bus, fmt.Sprintf("thread-%d", i), i)
			}
		}},
		"exactly a watch set of keys": {named: MaxWatchThreads, drop: func(t *testing.T, bus *EventBus) {
			for i := 0; i < MaxWatchThreads; i++ {
				emitItem(t, bus, fmt.Sprintf("thread-%03d", i), i)
			}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			bus := NewEventBus(10)
			defer bus.Close()
			bus.subBuf = 1
			sub := bus.Subscribe()
			defer sub.Close()

			emitItem(t, bus, "thread-A", 1) // fills the buffer
			tc.drop(t, bus)
			drainEvents(t, sub, 1, time.Second)
			emitItem(t, bus, "thread-A", 1)
			got := drainEvents(t, sub, 1, time.Second)
			if len(got) != 1 || !got[0].Gap || len(got[0].GapThreads) != tc.named || (got[0].GapThreads == nil) != (tc.named == 0) {
				t.Fatalf("expected an announcement naming %d threads, got %+v", tc.named, got)
			}
			if bytes.Contains(got[0].WireBytes, []byte("gapThreads")) != (tc.named > 0) {
				t.Fatalf("gapThreads on the wire must match the %d named threads: %s", tc.named, got[0].WireBytes)
			}
		})
	}
}

// TestEventBus_StandaloneMarkerNamesDroppedThreads: a loss announced by a
// standalone marker, ahead of another channel's delivery, carries the same
// attribution as one riding a frame.
func TestEventBus_StandaloneMarkerNamesDroppedThreads(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()
	bus.subBuf = 1
	sub := bus.Subscribe()
	defer sub.Close()

	if _, err := bus.Emit("test:chA", 1); err != nil { // fills the buffer
		t.Fatalf("emit a1: %v", err)
	}
	emitItem(t, bus, "thread-B", 1) // dropped
	drainEvents(t, sub, 1, time.Second)

	if _, err := bus.Emit("test:chA", 2); err != nil {
		t.Fatalf("emit a2: %v", err)
	}
	got := drainEvents(t, sub, 1, time.Second)
	if len(got) != 1 || got[0].Channel != string(eventchan.ProviderItemEvent) {
		t.Fatalf("expected the item_event marker first, got %+v", got)
	}
	if wire := decodedGapThreads(t, got[0]); !slices.Equal(wire, []string{"thread-B"}) {
		t.Fatalf("marker gapThreads = %v, want [thread-B]", wire)
	}
}

func TestChannelSequenceReadsThePublishedBoundary(t *testing.T) {
	bus := NewEventBus(0)
	defer bus.Close()
	if got := bus.ChannelSequence(eventchan.ProviderItemEvent); got != 0 {
		t.Fatal(got)
	}
	bus.Emit(eventchan.ProviderTurnStarted, nil)
	event, err := bus.Emit(eventchan.ProviderItemEvent, "before cut")
	if err != nil {
		t.Fatal(err)
	}
	if got := bus.ChannelSequence(eventchan.ProviderItemEvent); got != event.Seq {
		t.Fatalf("boundary %d, event %d", got, event.Seq)
	}
	bus.Emit(eventchan.ProviderItemEvent, "replacement")
	if got := bus.ChannelSequence(eventchan.ProviderItemEvent); got != event.Seq+1 {
		t.Fatal(got)
	}
}

// A change of one board's dashboards and then another's, told on the
// board channel (trackerapp.BoardEvent.Dashboards), both replay to a
// client that missed them, with no gap: the channel keeps each frame, so
// a change of one board is never lost behind another's.
func TestEventBus_TrackerBoardChannelReplaysEachDashboardsChange(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()
	for _, board := range []string{"1", "2"} {
		if _, err := bus.Emit("tracker:board_updated", map[string]any{"scope": map[string]string{"connection": "c1", "board": board}, "dashboards": map[string]any{"project": "p1", "counts": true}}); err != nil {
			t.Fatal(err)
		}
	}
	out := bus.Replay(map[string]uint64{"tracker:board_updated": 0})
	if len(out) != 2 || out[0].Gap || out[1].Gap || out[0].Seq != 1 || out[1].Seq != 2 {
		t.Fatalf("replay = %+v; want both changes, no gap", out)
	}
}

// TestEventBus_LatestOnlyPendingFlushesAheadOfNewerChannels verifies that when
// a RetentionLatestOnly frame sits in latestPending and a queue slot opens, a
// newer emission on another channel cannot jump ahead of it into s.ch.
func TestEventBus_LatestOnlyPendingFlushesAheadOfNewerChannels(t *testing.T) {
	bus := NewEventBus(10)
	defer bus.Close()
	bus.subBuf = 1
	sub := bus.Subscribe()
	defer sub.Close()

	// Fill the single queue slot, then overflow updater:progress into latestPending.
	if _, err := bus.Emit(eventchan.ProviderItemEvent, map[string]any{"step": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Emit(eventchan.UpdaterProgress, map[string]any{"written": 50, "total": 100, "rate": 1}); err != nil {
		t.Fatal(err)
	}
	if !sub.hasLatestPending.Load() {
		t.Fatal("expected updater:progress in latestPending")
	}

	// Open the single slot; emitting updater:ready must move older
	// updater:progress into the slot FIRST rather than enqueuing updater:ready
	// ahead of it. Then emitting power:keepawake onto the full queue places it
	// into latestPending behind updater:ready's gap marker.
	<-sub.Events()
	if _, err := bus.Emit(eventchan.UpdaterReady, map[string]any{"version": "1.2.3"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Emit(eventchan.PowerKeepAwake, map[string]any{"mode": "on"}); err != nil {
		t.Fatal(err)
	}
	first := <-sub.Events()
	if first.Channel != string(eventchan.UpdaterProgress) {
		t.Fatalf("first drained event = %q, want %q ahead of newer updater:ready", first.Channel, eventchan.UpdaterProgress)
	}
	// With zero subsequent emissions, takeDeferred() must surface updater:ready's
	// standalone gap marker BEFORE the later power:keepawake payload in strict
	// global emitOrder.
	deferred := sub.takeDeferred()
	if len(deferred) != 2 {
		t.Fatalf("takeDeferred() len = %d, want 2: %+v", len(deferred), deferred)
	}
	if deferred[0].Channel != string(eventchan.UpdaterReady) || !deferred[0].Gap || deferred[0].Seq != 1 {
		t.Fatalf("deferred[0] = %+v, want standalone updater:ready gap marker seq=1", deferred[0])
	}
	if deferred[1].Channel != string(eventchan.PowerKeepAwake) || deferred[1].Gap || string(deferred[1].Data) != `{"mode":"on"}` {
		t.Fatalf("deferred[1] = %+v, want power:keepawake payload mode=on", deferred[1])
	}
	if sub.takeDeferred() != nil {
		t.Fatal("expected deferred state empty after draining updater:ready and power:keepawake")
	}
}
