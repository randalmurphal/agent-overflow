package transport

import (
	"bytes"
	"encoding/json"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/workgroup"
)

const maxRetainedEventPayloadBufCap = 256 << 10

var eventPayloadBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 2048))
	},
}

// DefaultRingCapacity and RingByteBudget bound a channel's replay ring,
// and together they are the reconnect budget: a client that reconnects
// within 30 s of losing its connection replays every channel without a
// gap while a thread runs 100 agents at the rate the CLI writes them. The
// harness measures that burst at about 150 frames/s on the busiest
// channel, provider:item_event (e2e/tests/transport-replay-burst.spec.ts),
// whose replayed frames that spec measures at 1,382 bytes on average:
// about 6.2 MB over 30 s. RingByteBudget holds 40 s of it. One ring serves
// every thread, so threads bursting at once share the window. Tests can
// configure smaller rings to exercise overflow.
const DefaultRingCapacity = 8192

// RingByteBudget bounds the wire bytes one ring retains, so a channel of
// large frames keeps what fits in it rather than DefaultRingCapacity of
// them. The newest frame is always retained.
const RingByteBudget = 8 << 20

// BulkOutputRingBytes is the byte budget of a ChannelPolicy.BulkOutput
// ring: output whose client recovers a gap from the output's own source
// (the policy's membership rule), so its ring need not hold a large burst.
const BulkOutputRingBytes = 2 << 20

// RingBytesCeiling bounds the wire bytes every ring retains together. Each
// ring stays within its own budget; the ceiling stops many channels that
// burst at once from each keeping a full one. Past it, Emit evicts the
// oldest frames of the ring retaining the most bytes, never a ring's
// newest frame, so a latest-only ring keeps its value.
const RingBytesCeiling = 24 << 20

// RingRetainFor bounds how long a RetentionDefault ring retains a frame.
// The ring serves reconnects, and the client's reconnect backoff caps at
// 5 s on loopback and 30 s remote (frontend/src/lib/transport/wsClient.ts
// RECONNECT_MAX_LOCAL_MS and RECONNECT_MAX_REMOTE_MS), so an older frame
// serves no reconnect the client attempts on its own. A cursor below a
// released frame replays as gap:true. A latest-only ring's frame does not
// age: it is the channel's current value.
const RingRetainFor = 5 * time.Minute

// RingSweepEvery is how often the bus releases aged frames from every
// ring, so a channel that stops emitting does not keep its last burst.
const RingSweepEvery = 30 * time.Second

// WatermarkEvery is how often a connection's pump sends watermarks for
// the frames its subscriber withheld (Subscriber.takeWithheld). When a
// connection drops, the client's cursor trails the newest frame withheld
// from it by at most WatermarkEvery. Of RingRetainFor's 5 minutes that
// leaves 4.5 minutes for the outage and the reconnect backoff (capped at
// 30 s for a remote client, 5 s for a local one), within which the
// reconnect replays without an age gap.
const WatermarkEvery = 30 * time.Second

// DefaultSubscriberBuffer sizes a subscriber's delivery channel: how far
// a connected client may fall behind live fanout before the channel is
// gapped for it. The replay ring serves a client that is not connected.
const DefaultSubscriberBuffer = 1024

// EventBus is the in-memory fanout for server-pushed events. Events
// are tagged with a monotonically increasing per-channel sequence and
// stored in a bounded circular buffer per channel; subscribers
// receive every new event live and can replay missed events when they
// reconnect.
//
// The ring is intentionally in-memory and bounded — it's a network
// replay buffer, not a persistent event store. CLAUDE.md principle 3
// (SQLite is a history cache, not an event store) prohibits us from
// persisting the stream; out-of-window gaps surface as a single
// {gap:true} marker so the client can re-fetch via list endpoints.
//
// Concurrency model:
//   - rings + subs maps are guarded by mu (RWMutex).
//   - Emit takes mu (writer) to bump the seq, append into the ring, and
//     fan out through each subscriber's non-blocking deliver. Fanout stays
//     inside the same critical section as sequence assignment. Provider
//     sessions emit concurrently onto one channel, so unlocking between
//     those operations lets seq N+1 reach a subscriber before seq N. The
//     client must treat that as a dropped event and the late seq N as a
//     duplicate, corrupting the stream even though the server lost nothing.
//   - Replay holds an RLock for the duration of the per-channel walk.
//   - The sweeper goroutine takes mu every RingSweepEvery to release
//     aged frames from every ring. Close stops it and waits for it.
//   - retainedBytes, the bytes every ring retains, changes with the rings
//     under mu, so Emit enforces RingBytesCeiling in its critical section
//     with one comparison, and scans the rings only past the ceiling.
//   - subList is a maintained slice mirroring subs map membership so
//     Emit doesn't allocate-and-copy a snapshot per call. Updated
//     inside Subscribe / Subscriber.Close under the same mu. Slice
//     mutations are copy-on-remove (and append-grow on add), so a
//     snapshot taken under Lock stays safe to iterate after Unlock —
//     subsequent Subscribe / Close don't touch the snapshot's
//     backing array slots.
//   - Subscribers' deliver() drops to a non-blocking select; a slow
//     consumer drops events. The drop is recorded per (subscriber,
//     channel) in Subscriber.gapped, and the next event that DOES fit is
//     stamped Gap:true (re-encoded per subscriber), so the client learns
//     about the loss even when the dropped events were the channel's
//     tail. The announcement names the entity keys of the dropped frames
//     (Event.GapThreads) when it can, so the client recovers only those
//     threads. The client's forward-skip detection (wsClient.ts
//     handleEventEntry) still covers the mid-stream case on its own; the
//     sticky flag exists because that detection needs a later same-channel
//     delivery to fire, which sustained traffic can delay for tens of seconds
//     (incident 2026-08-29: 30-40s standing timeline truncation under a
//     subagent fan-out storm). Other gapped channels piggyback: any
//     successful delivery first flushes standalone {gap:true} markers
//     (same shape Replay emits) for every other gapped channel that has
//     buffer room. Detection stays scoped to one connection client-side,
//     because across a reconnect a legitimate skip is expected (ephemeral
//     and latest-only channels — see event_visibility.go) and Replay is
//     the authority.
type EventBus struct {
	mu        sync.RWMutex
	rings     map[string]*ring
	subs      map[*Subscriber]struct{}
	subList   []*Subscriber
	emitOrder uint64
	capacity  int
	// ringBytes is each ring's byte budget (RingByteBudget).
	ringBytes int
	// retainedBytes is the WireBytes every ring retains together;
	// bytesCeiling (RingBytesCeiling) bounds it. Both are guarded by mu.
	retainedBytes int
	bytesCeiling  int
	subBuf        int
	closed        atomic.Bool
	// now is the bus clock, time.Now outside tests. epoch is its reading
	// at construction; ring stamps are durations since it (clock).
	now   func() time.Time
	epoch time.Time
	// stopSweep ends the sweeper, which runs as the one member of sweeper.
	stopSweep chan struct{}
	sweeper   workgroup.Group
	// onReplay, if non-nil (tests only), observes the channel map handed to
	// Replay before taking b.mu.RLock.
	onReplay func(map[string]uint64)
	// onPersonalDesktopInactive fires outside b.mu whenever the last active
	// personal-desktop subscriber transitions to inactive or disconnects.
	onPersonalDesktopInactive atomic.Pointer[func()]
}

// ring is a bounded circular buffer keyed by per-channel seq.
// head + count slide around backing[]; no copies on overflow. The
// backing array starts small and doubles up to capacity as events
// arrive — most channels never see more than a handful of events, so
// preallocating capacity slots per channel would waste the bulk of
// the bus's steady-state memory. It evicts its oldest entries to stay
// within capacity entries and byteBudget wire bytes, and an aging ring
// also releases entries older than RingRetainFor.
// ringDeliveryPolicy caches a channel's immutable registry flags on its ring
// so EmitScoped's per-subscriber fanout avoids repeated map hash probes under
// EventBus.mu.
type ringDeliveryPolicy struct {
	remoteVisible      bool
	scopeBit           scopeMask
	entityFiltered     bool
	scopeFiltered      bool
	backgroundWithheld bool
	retention          Retention
	bulkOutput         bool
}

func deliveryPolicyForChannel(channel string) ringDeliveryPolicy {
	policy, _ := policyForChannel(channel)
	bit, ok := channelScopeBits[channel]
	if !ok {
		bit = unregisteredChannelBit
	}
	return ringDeliveryPolicy{
		remoteVisible:      policy.Audience == AudienceAny,
		scopeBit:           bit,
		entityFiltered:     policy.EntityFiltered,
		scopeFiltered:      policy.EntityFiltered && policy.TranscriptScopeFiltered,
		backgroundWithheld: backgroundWithheldChannel(channel),
		retention:          policy.Retention,
		bulkOutput:         policy.BulkOutput,
	}
}

type ring struct {
	head     int
	count    int
	seq      uint64
	capacity int
	// bytes is the WireBytes the retained entries hold; byteBudget bounds it.
	bytes      int
	byteBudget int
	backing    []Event
	// stamps[i] is the emit time of backing[i] (EventBus.clock). The two
	// share length and head: grow copies both, and releaseAged frees both.
	stamps []int64
	// ages is whether entries older than RingRetainFor are released:
	// RetentionDefault channels only.
	ages bool
	// dropped is the head at the last DropRetained. A cursor below it
	// missed nothing: that history was discarded, not evicted.
	dropped uint64
	// envPrefix is the fixed leading portion of every live event
	// envelope on this channel: `{"type":"event","channel":<escaped>,"seq":`.
	// Cached so Emit can assemble WireBytes with plain appends under the
	// bus mutex instead of a reflection marshal (see appendEventWire).
	envPrefix []byte
	// policy holds this channel's pre-resolved delivery flags.
	policy ringDeliveryPolicy
}

// ringInitialCapacity is the first backing allocation for a non-empty
// ring. Small on purpose: quiet channels stay small forever.
const ringInitialCapacity = 16

// newRing sizes channel's ring from its retention (event_channels.go):
// capacity is the depth of a RetentionDefault ring, and byteBudget the
// bytes of any ring but a BulkOutput one, which keeps at most
// BulkOutputRingBytes.
func newRing(channel string, capacity, byteBudget int) *ring {
	policy := deliveryPolicyForChannel(channel)
	if policy.bulkOutput {
		byteBudget = min(byteBudget, BulkOutputRingBytes)
	}
	r := &ring{capacity: capacity, byteBudget: byteBudget, policy: policy}
	switch policy.retention {
	case RetentionEphemeral:
		// Seed-style cache warmers and one-shot directives: sequence
		// tracking only, no replay retention.
		r.capacity = 0
	case RetentionLatestOnly:
		// Whole-state frames: the newest one supersedes all prior ones,
		// so retain exactly it. It never ages, because it is the
		// channel's current value and Replay serves it instead of a gap.
		r.capacity = 1
	case RetentionDefault:
		// Full-depth reconnect buffer.
		r.ages = true
	}
	// json.Marshal of a string cannot fail (invalid UTF-8 is replaced),
	// and matches exactly how the reflection encoder renders the
	// ServerFrame Channel field, HTML escaping included.
	name, _ := json.Marshal(channel)
	r.envPrefix = slices.Concat([]byte(eventFramePrefix), name, []byte(eventSeqKey))
	return r
}

const (
	eventFramePrefix = `{"type":"` + frameTypeEvent + `","channel":`
	eventSeqKey      = `,"seq":`
	// maxUint64Digits is the worst-case decimal width of a seq.
	maxUint64Digits = 20
)

var (
	eventDataKey    = []byte(`,"data":`)
	eventFrameClose = []byte{'}'}
)

// appendEventWire assembles the pre-encoded ServerFrame envelope for a
// live event in one allocation: envPrefix + seq + `,"data":`
// + data + `}`. Byte-identical to encodeEventFrame's reflection marshal
// for Emit-shaped events (seq >= 1, non-empty Data — itself compact,
// HTML-escaped json.Marshal output — and Gap always false, so every
// omitempty branch is fixed); TestEventBus_PreEncodedWireBytesMatchEnvelope
// and TestEventBus_EmitWireBytesByteIdentical pin the equivalence. Runs
// under the bus mutex, so no reflection walk or encoder buffer growth
// is paid inside the critical section.
func (r *ring) appendEventWire(seq uint64, data []byte) []byte {
	var digits [maxUint64Digits]byte
	// slices.Concat sizes the one allocation itself and refuses a total
	// that overflows.
	return slices.Concat(r.envPrefix, strconv.AppendUint(digits[:0], seq, 10), eventDataKey, data, eventFrameClose)
}

// append stores e, emitted at now (EventBus.clock), at the tail. It first
// releases aged entries, then evicts the oldest entries until e fits
// within capacity and the byte budget, and grows the backing up to
// capacity. Amortized O(1). The newest entry is kept even when it alone
// exceeds the byte budget. A zero-capacity ring (ephemeral channels)
// tracks sequence only and retains nothing.
func (r *ring) append(e Event, now int64) {
	if r.capacity == 0 {
		return
	}
	r.releaseAged(now)
	size := len(e.WireBytes)
	for r.count > 0 && (r.count == r.capacity || r.bytes+size > r.byteBudget) {
		r.evictOldest()
	}
	if r.count == len(r.backing) {
		r.grow()
	}
	slot := (r.head + r.count) % len(r.backing)
	r.backing[slot] = e
	r.stamps[slot] = now
	r.count++
	r.bytes += size
	r.seq = e.Seq
}

// releaseAged evicts the entries emitted more than RingRetainFor before
// now, oldest first, stopping at the first younger one. An aging ring
// left empty also frees its backing arrays, so a burst's grown backing
// is not kept; grow starts over from a nil backing. seq and dropped are
// unchanged: a cursor below a released entry missed it, and replayAfter
// answers that cursor with a gap.
func (r *ring) releaseAged(now int64) {
	if !r.ages {
		return
	}
	cutoff := now - int64(RingRetainFor)
	for r.count > 0 && r.stamps[r.head] < cutoff {
		r.evictOldest()
	}
	if r.count == 0 && r.backing != nil {
		r.backing, r.stamps, r.head = nil, nil, 0
		return
	}
	// Shrink an oversized burst backing once aged eviction drops occupancy
	// to <= 1/4 so a steady low-rate channel does not pin a multi-thousand
	// slot slice indefinitely.
	if len(r.backing) > ringInitialCapacity*4 && r.count <= len(r.backing)/4 {
		newCap := max(ringInitialCapacity, r.count*2)
		fresh := make([]Event, newCap)
		stamps := make([]int64, newCap)
		for i := range r.count {
			j := (r.head + i) % len(r.backing)
			fresh[i] = r.backing[j]
			stamps[i] = r.stamps[j]
		}
		r.backing, r.stamps = fresh, stamps
		r.head = 0
	}
}

// evictOldest drops the head entry and releases its frame.
func (r *ring) evictOldest() {
	r.bytes -= len(r.backing[r.head].WireBytes)
	r.backing[r.head] = Event{}
	r.head = (r.head + 1) % len(r.backing)
	r.count--
}

// grow re-linearizes the ring into larger backing and stamp arrays (head
// back to 0). Doubling bounded by capacity; at most log2(capacity)
// growths between releases of an empty backing.
func (r *ring) grow() {
	newCap := min(max(2*len(r.backing), ringInitialCapacity), r.capacity)
	fresh := make([]Event, newCap)
	stamps := make([]int64, newCap)
	for i := range r.count {
		j := (r.head + i) % len(r.backing)
		fresh[i] = r.backing[j]
		stamps[i] = r.stamps[j]
	}
	r.backing, r.stamps = fresh, stamps
	r.head = 0
}

// replayAfter walks the ring and returns every event with seq > lastSeq.
// Returns hadGap=true when lastSeq fell outside the ring — either the
// eviction end (the events the client wanted are gone) or the head end
// (the client's cursor is ahead of ours) — so the caller can emit a
// single gap marker instead of partial history.
func (r *ring) replayAfter(lastSeq uint64) (events []Event, hadGap bool) {
	if lastSeq < r.dropped {
		lastSeq = r.dropped
	}
	if lastSeq > r.seq {
		// The client's cursor is above our head, so its sequence space
		// is not ours: a restarted backend re-seeds every channel from
		// 1. Reporting "nothing missed" would leave the client dropping
		// every live event below its stale cursor forever (wsClient
		// handleEventEntry dedups on seq), so the invalid state must
		// surface as a gap the client resyncs from. Deliberately ahead
		// of the empty-ring check: a zero-capacity (ephemeral) or
		// not-yet-filled ring says nothing about whose sequence space
		// the cursor belongs to.
		return nil, true
	}
	if r.count == 0 {
		// An ephemeral ring retains nothing, so its frames were never
		// history. A retaining ring is empty after DropRetained, whose
		// floor already raised lastSeq to the head, or after aging
		// released every frame above the cursor.
		return nil, r.capacity > 0 && lastSeq < r.seq
	}
	oldest := r.backing[r.head].Seq
	if lastSeq+1 < oldest {
		return nil, true
	}
	backingCap := len(r.backing)
	// Entries in [head, head+count) have strictly increasing Seq: binary
	// search for the first slot with Seq > lastSeq and exact-size the slice.
	lo, hi := 0, r.count
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if r.backing[(r.head+mid)%backingCap].Seq <= lastSeq {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == r.count {
		return nil, false
	}
	out := make([]Event, 0, r.count-lo)
	for i := lo; i < r.count; i++ {
		out = append(out, r.backing[(r.head+i)%backingCap])
	}
	return out, false
}

// Event is one frame on the wire (encoded by encodeEventFrame).
// Data is kept as json.RawMessage so the bus can store the encoded
// bytes once and broadcast them to N subscribers without re-marshalling.
//
// WireBytes is the pre-encoded event envelope (type="event",
// channel, seq, data, gap?) assembled once at Emit time. The conn
// event-pump writes WireBytes verbatim — single events and spliced
// batch frames alike — so a multi-subscriber LAN bind doesn't pay
// N×marshal cost. On live-fanout events Data is a subslice of
// WireBytes (the payload bytes inside the envelope), so a queued event
// holds ONE payload copy, not two, across up-to-1024-deep subscriber
// buffers; Data stays populated because non-wire subscribers (the
// harness workflow waiter) decode payloads from it.
//
// EntityKey is the id of the entity this frame is addressed to — a thread
// id today — derived ONCE by the emitter (internal/app's emit funnel, which
// shares the derivation with the replay log) rather than per subscriber. It
// is the input to per-thread subscription narrowing on EntityFiltered
// channels (event_entity.go) and is empty on every other frame, including
// one whose payload the extractor could not attribute. Empty means
// "deliver": see event_entity.go for why that direction is the safe one.
//
// EntityScope is the frame's second attribution on a
// TranscriptScopeFiltered channel: the transcript scope root (the row's
// `parentId`) inside the EntityKey thread, derived once by the same
// emitter. Empty means a root-scope row, or a payload the extractor could
// not attribute; both take the thread rule (event_entity.go). Ignored on
// every other channel.
//
// GapThreads, on a Gap frame that announces a subscriber-buffer drop, is
// the sorted entity keys of the frames dropped. Nil means the loss is not
// attributed and the client recovers everything: a dropped frame had no
// key, the keys outnumbered MaxWatchThreads, or the frame is a replay
// marker, whose lost frames the ring no longer holds. It never names
// scopes: a loss recovers every surface of the thread.
//
// Watermark marks a per-connection frame with no Data (watermarkEvent): it
// tells the client that every frame on Channel at or below Seq that it is
// entitled to has been delivered, so the client may advance its cursor to
// Seq. It is never emitted on the bus or retained in a ring.
type Event struct {
	Channel     string
	Seq         uint64
	Data        json.RawMessage
	Gap         bool
	GapThreads  []string
	Watermark   bool
	WireBytes   []byte
	EntityKey   string
	EntityScope string
	emitOrder   uint64
}

// NewEventBus returns a new bus with the given per-channel capacity.
// Pass 0 to use DefaultRingCapacity. The bus runs a sweeper goroutine
// until Close.
func NewEventBus(capacity int) *EventBus {
	return newEventBus(capacity, time.Now)
}

// newEventBus is NewEventBus reading the given clock; tests inject one.
func newEventBus(capacity int, now func() time.Time) *EventBus {
	if capacity <= 0 {
		capacity = DefaultRingCapacity
	}
	b := &EventBus{
		rings:        make(map[string]*ring),
		subs:         make(map[*Subscriber]struct{}),
		subList:      nil,
		capacity:     capacity,
		ringBytes:    RingByteBudget,
		bytesCeiling: RingBytesCeiling,
		subBuf:       DefaultSubscriberBuffer,
		now:          now,
		epoch:        now(),
		stopSweep:    make(chan struct{}),
	}
	b.sweeper.Go(b.runSweeper)
	return b
}

// clock reads the bus clock as nanoseconds since epoch. Readings of
// time.Now carry the monotonic clock, so their difference is elapsed
// time and a wall-clock step does not age frames early or hold them late.
func (b *EventBus) clock() int64 {
	return int64(b.now().Sub(b.epoch))
}

// runSweeper releases aged frames every RingSweepEvery until Close.
func (b *EventBus) runSweeper() {
	tick := time.NewTicker(RingSweepEvery)
	defer tick.Stop()
	for {
		select {
		case <-b.stopSweep:
			return
		case <-tick.C:
			b.SweepAged()
		}
	}
}

// SweepAged releases every ring's frames older than RingRetainFor now,
// as the sweeper does every RingSweepEvery. Only aging rings hold frames
// it can release. Safe at any time, including after Close.
func (b *EventBus) SweepAged() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock()
	for _, r := range b.rings {
		before := r.bytes
		r.releaseAged(now)
		b.retainedBytes += r.bytes - before
	}
}

// trimToCeiling evicts the oldest frames of the ring retaining the most
// bytes until every ring together retains at most bytesCeiling, never a
// ring's newest frame. Emit calls it with mu held, only past the ceiling.
func (b *EventBus) trimToCeiling() {
	for b.retainedBytes > b.bytesCeiling {
		var largest *ring
		for _, r := range b.rings {
			if r.count > 1 && (largest == nil || r.bytes > largest.bytes) {
				largest = r
			}
		}
		if largest == nil {
			return
		}
		for largest.count > 1 && b.retainedBytes > b.bytesCeiling {
			before := largest.bytes
			largest.evictOldest()
			b.retainedBytes += largest.bytes - before
		}
	}
}

// Emit publishes a new event on the given channel. The channel is an
// eventchan.Channel rather than a string so a call site cannot typo a
// name or invent one without adding both its constant and its
// ChannelPolicy row; the three paths that legitimately publish a
// caller-named channel (HarnessEmit, harness.Replayer, and the harness
// replay-log republisher) spell an explicit eventchan.Channel(name)
// conversion and land on the fail-closed loopback-only default.
// Returns the event so
// callers can synchronously inspect the seq if needed (replay tests
// exercise this). Emitting after Close is a silent no-op — late
// publishers shouldn't crash the app during shutdown.
//
// Wire pre-encoding: the ServerFrame envelope (type="event", channel,
// seq, data) is assembled once here and reused by every subscriber.
// The payload marshal (reflection, arbitrary size) happens before the
// lock; only seq assignment, the cheap append-splice of the envelope
// (appendEventWire), and the ring append run under the bus-wide mutex,
// so concurrent emitters and Replay/Subscribe don't serialize behind a
// reflection walk. Seq assignment and ring append stay atomic per
// channel. Live fanout runs before unlock so subscribers observe that same
// order even when several goroutines emit onto one channel concurrently.
func (b *EventBus) Emit(typedChannel eventchan.Channel, payload any) (Event, error) {
	return b.EmitScoped(typedChannel, "", "", payload)
}

// EmitEvent publishes a typed eventchan.Event onto the bus with empty entity
// and scope attribution.
func (b *EventBus) EmitEvent(evt eventchan.Event) (Event, error) {
	return b.EmitScopedEvent(evt, "", "")
}

// EmitScopedEvent publishes a typed eventchan.Event with entity and scope
// attribution derived by the owning emit funnel.
func (b *EventBus) EmitScopedEvent(evt eventchan.Event, entityKey, entityScope string) (Event, error) {
	return b.EmitScoped(evt.Name(), entityKey, entityScope, evt.Data())
}

// ChannelSequence returns the last published sequence without creating a ring.
// A destructive mutation can carry this boundary in both its event and RPC reply.
func (b *EventBus) ChannelSequence(channel eventchan.Channel) uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if r := b.rings[string(channel)]; r != nil {
		return r.seq
	}
	return 0
}

// EmitEntity is Emit for a caller that has already derived the frame's
// entity key (event_entity.go). Emit is the same call with an empty key,
// which delivers to every subscriber exactly as it always has.
//
// The key is a PARAMETER rather than something this package extracts,
// because the one caller that needs it also needs it for the NDJSON replay
// log, and the extraction is a reflect walk with a JSON round-trip fallback
// — paying it twice per emit to keep the signature shorter would be the
// wrong trade on the transcript-stream hot path. internal/app's emit funnel
// is where the single derivation lives.
func (b *EventBus) EmitEntity(typedChannel eventchan.Channel, entityKey string, payload any) (Event, error) {
	return b.EmitScoped(typedChannel, entityKey, "", payload)
}

// EmitScoped is EmitEntity with the frame's scope attribution as well: the
// transcript scope root inside entityKey's thread (Event.EntityScope). Same
// reason for taking it as a parameter; internal/app derives both once.
func (b *EventBus) EmitScoped(typedChannel eventchan.Channel, entityKey, entityScope string, payload any) (Event, error) {
	if b.closed.Load() {
		return Event{}, nil
	}

	buf := eventPayloadBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxRetainedEventPayloadBufCap {
			eventPayloadBufPool.Put(buf)
		}
	}()
	if err := encodeCompactJSONValue(buf, payload); err != nil {
		return Event{}, err
	}
	data := buf.Bytes()

	// The wire spelling. Free — string and eventchan.Channel share a
	// representation — and it is what every map below is keyed by, since
	// replay cursors and subscribe filters arrive from the peer as
	// strings.
	channel := string(typedChannel)

	b.mu.Lock()
	// Close marks the bus before taking mu so an Emit already spending time in
	// payload marshaling can observe shutdown here. Without this second check,
	// that in-flight call could recreate a ring after Close cleared the bus.
	if b.closed.Load() {
		b.mu.Unlock()
		return Event{}, nil
	}
	r, ok := b.rings[channel]
	if !ok {
		if _, registered := policyForChannel(channel); !registered {
			// Once per channel (ring creation), not per frame. Loud on
			// purpose: fail-closed visibility silently withholds an
			// unregistered channel from remote clients, and this line is
			// how that omission surfaces instead of presenting as a
			// remote-only "events stopped arriving" mystery.
			log.Printf("transport: event channel %q has no ChannelPolicy row; delivering to loopback connections only (add a row in event_channels.go)", channel)
		}
		r = newRing(channel, b.capacity, b.ringBytes)
		b.rings[channel] = r
	}
	r.seq++
	b.emitOrder++
	wire := r.appendEventWire(r.seq, data)
	// Alias Data to the payload bytes inside WireBytes (full slice
	// expression so an accidental append can't clobber the envelope's
	// closing brace) — one payload copy per queued event instead of
	// two, and the standalone marshal buffer is released immediately.
	dataEnd := len(wire) - 1
	evt := Event{
		Channel:     channel,
		Seq:         r.seq,
		Data:        json.RawMessage(wire[dataEnd-len(data) : dataEnd : dataEnd]),
		WireBytes:   wire,
		EntityKey:   entityKey,
		EntityScope: entityScope,
		emitOrder:   b.emitOrder,
	}
	// The ring retains WireBytes only: replay splices it verbatim into
	// its batch frames (or writes it through writeEventFrame's fast
	// path when a chunk holds one event). Data is dropped to keep ring
	// entries to the one WireBytes reference. EntityKey and EntityScope
	// stay, because replay applies the same watch filter live delivery
	// does and has nothing else to read the frame's address from.
	ringEvt := evt
	ringEvt.Data = nil
	// Stamped under mu, so stamps rise in ring order and releaseAged can
	// stop at the first young frame.
	before := r.bytes
	r.append(ringEvt, b.clock())
	b.retainedBytes += r.bytes - before
	if b.retainedBytes > b.bytesCeiling {
		b.trimToCeiling()
	}

	// deliver is non-blocking. Keeping fanout under mu makes sequence
	// assignment, ring append, and live delivery one ordered operation. A
	// subscriber that cannot accept immediately still uses the existing
	// seq-gap recovery contract; a healthy subscriber can no longer see a
	// false gap caused by two Emit goroutines racing after the lock.
	for _, s := range b.subList {
		s.deliver(evt, r.policy)
	}
	b.mu.Unlock()
	return evt, nil
}

// encodeEventFrame marshals the event envelope
// for evt. Replay's gap markers (which carry Gap:true and null Data —
// shapes appendEventWire deliberately doesn't handle) pre-encode
// through here, and it doubles as the reference encoding the
// appendEventWire fast path is pinned against
// (see TestEventBus_PreEncodedWireBytesMatchEnvelope).
func encodeEventFrame(evt Event) ([]byte, error) {
	// Event sequences are required, including a restart marker's zero.
	// ServerFrame is a shared RPC/event union; its optional fields must
	// not decide what an event omits on the wire.
	frame := struct {
		Type       string          `json:"type"`
		Channel    string          `json:"channel"`
		Seq        uint64          `json:"seq"`
		Data       json.RawMessage `json:"data,omitempty"`
		Gap        bool            `json:"gap,omitempty"`
		GapThreads []string        `json:"gapThreads,omitempty"`
		Watermark  bool            `json:"watermark,omitempty"`
	}{
		Type:       frameTypeEvent,
		Channel:    evt.Channel,
		Seq:        evt.Seq,
		Data:       evt.Data,
		Gap:        evt.Gap,
		GapThreads: evt.GapThreads,
		Watermark:  evt.Watermark,
	}
	return json.Marshal(frame)
}

// Subscribe registers a subscriber and returns it. The caller must
// invoke Subscriber.Close when finished. Buffered channel sized for
// burst absorption; if a subscriber falls behind, deliveries drop
// silently and the client detects the resulting per-channel seq skip to
// trigger a re-fetch (see the EventBus doc comment).
//
// The bus does NOT replay history on subscribe. Callers wanting replay
// invoke Replay(lastSeqByChannel) which returns a slice of missed
// events plus gap markers.
func (b *EventBus) Subscribe() *Subscriber {
	s, _ := b.subscribe(false, false, false, nil)
	return s
}

// SubscribeWithReplayBaseline captures the channel heads at the same instant
// delivery begins. Zero is meaningful: a channel's first event may occur
// while the client is disconnected. Reading heads after subscribing would
// let the baseline skip buffered events; reading before would leave a gap.
func (b *EventBus) SubscribeWithReplayBaseline() (*Subscriber, map[string]uint64) {
	return b.subscribe(true, false, false, nil)
}

// SubscribeWithReplayBaselineFiltered arms the subscriber's origin (both
// loopback and remote) and scope filters BEFORE publishing it to the bus
// under the same lock that captures the replay baseline, so denied events
// can never enter the queue and RemoteReceiverCount immediately sees remote
// subscribers.
func (b *EventBus) SubscribeWithReplayBaselineFiltered(originLoopback bool, scopes eventScopeFilter) (*Subscriber, map[string]uint64) {
	return b.subscribe(true, true, originLoopback, &scopes)
}

func (b *EventBus) subscribe(captureBaseline, setOrigin, originLoopback bool, scopes *eventScopeFilter) (*Subscriber, map[string]uint64) {
	s := &Subscriber{
		ch:         make(chan Event, b.subBuf),
		done:       make(chan struct{}),
		gapped:     make(map[string]map[string]struct{}),
		latestWake: make(chan struct{}, 1),
	}
	if setOrigin {
		s.SetOriginLoopback(originLoopback)
	}
	if scopes != nil {
		s.SetScopeFilter(*scopes)
	}
	b.mu.Lock()
	if b.closed.Load() {
		b.mu.Unlock()
		s.close()
		return s, nil
	}
	var baseline map[string]uint64
	if captureBaseline {
		baseline = make(map[string]uint64, len(channelPolicies))
		for _, policy := range channelPolicies {
			channel := string(policy.Channel)
			var seq uint64
			if r := b.rings[channel]; r != nil {
				seq = r.seq
			}
			baseline[channel] = seq
		}
	}
	b.subs[s] = struct{}{}
	b.subList = append(b.subList, s)
	s.bus = b
	b.mu.Unlock()
	return s, baseline
}

// SubscriberCount returns the current number of registered subscribers.
// Exposed so tests can wait for the connHandler's goroutine to attach
// without reaching into private fields.
func (b *EventBus) SubscriberCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subs)
}

// ChannelSubscriberCount returns the number of subscribers that explicitly
// opted into channel filtering and selected channel. Default all-channel SPA
// subscribers are deliberately excluded so service-presence checks do not
// mistake an ordinary webview for a dedicated bridge consumer.
func (b *EventBus) ChannelSubscriberCount(channel string) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	count := 0
	for _, subscriber := range b.subList {
		if subscriber.explicitlySubscribes(channel) {
			count++
		}
	}
	return count
}

// RemoteReceiverCount returns the number of live subscribers that are
// BOTH off this machine and granted the scope this channel takes. It is
// the "is anybody out there who could use this" question, and it exists
// for work a backend should not do at all when the answer is nobody: the
// dev-server scan (internal/previewapp) polls every 3 seconds, and a
// desktop-only install must never pay for it.
//
// Channel SUBSCRIPTION is deliberately not consulted, unlike
// ChannelSubscriberCount. An SPA subscriber takes every channel by
// default, so subscription answers "is a client attached", not "does a
// client want this". The grant does answer it: a session that never
// asked for the capability cannot receive the frame either way.
//
// A subscriber with no origin recorded (the harness waiter and every
// other non-connection subscriber) is not remote and does not count. Nor
// is one whose scope filter is absent or inactive: both mean no session
// named its grants, and this asks about a session that did.
func (b *EventBus) RemoteReceiverCount(channel string) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	count := 0
	for _, subscriber := range b.subList {
		if subscriber.closed.Load() {
			continue
		}
		loopback := subscriber.loopback.Load()
		if loopback == nil || *loopback {
			continue
		}
		scopes := subscriber.scopes.Load()
		if scopes == nil || !scopes.active || !scopes.allows(channel) {
			continue
		}
		count++
	}
	return count
}

// LocalScreenAttended evaluates match(focused, threadVisible) PER loopback
// subscriber and returns whether ANY local screen matches, along with the
// aggregate focused/visible summary for decision logging.
//
// Evaluating per subscriber rather than ORing focused and threadVisible
// independently prevents two separate windows (Window A focused on thread B,
// Window B unfocused showing thread A) from falsely synthesizing
// "focused AND threadVisible" for thread A.
func (b *EventBus) LocalScreenAttended(threadID string, match func(focused, threadVisible bool) bool) (attended, anyFocused, anyVisible bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, subscriber := range b.subList {
		if subscriber.closed.Load() {
			continue
		}
		loopback := subscriber.loopback.Load()
		if loopback == nil || !*loopback {
			continue
		}
		presence := subscriber.presence.Load()
		if presence == nil {
			continue
		}
		subFocused := presence.focused
		subVisible := false
		if threadID != "" {
			_, subVisible = presence.threads[threadID]
		}
		if subFocused {
			anyFocused = true
		}
		if subVisible {
			anyVisible = true
		}
		if match != nil && match(subFocused, subVisible) {
			attended = true
		}
	}
	return attended, anyFocused, anyVisible
}

// HasLoopbackSoundReceiver reports whether at least one open loopback
// subscriber can receive `notification:sound` (i.e. an unfiltered SPA page
// or a subscriber explicitly subscribed to NotificationSound). Narrow
// launcher bridges that subscribe only to directive channels are excluded.
// When false (e.g. a headless host or a minimized/suspended renderer whose
// socket dropped), the OS banner falls back to the platform sound instead
// of going completely silent.
func (b *EventBus) HasLoopbackSoundReceiver() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	channel := string(eventchan.NotificationSound)
	for _, subscriber := range b.subList {
		if subscriber.closed.Load() {
			continue
		}
		loopback := subscriber.loopback.Load()
		if loopback == nil || !*loopback {
			continue
		}
		if subscriber.accepts(channel) {
			return true
		}
	}
	return false
}

// SetOnPersonalDesktopInactive registers a callback invoked whenever the last
// active personal-desktop subscriber becomes inactive or disconnects.
func (b *EventBus) SetOnPersonalDesktopInactive(fn func()) {
	if fn == nil {
		b.onPersonalDesktopInactive.Store(nil)
		return
	}
	b.onPersonalDesktopInactive.Store(&fn)
}

// HasActivePersonalDesktop reports whether at least one connected trusted
// personal-desktop subscriber currently reports recent human activity.
func (b *EventBus) HasActivePersonalDesktop() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.hasActivePersonalDesktopLocked()
}

// HasActiveLoopbackPersonalDesktop reports whether this loopback host is
// currently actively attended by a personal desktop. When a loopback native
// OS-idle reporter (such as the Windows WSL launcher) is connected, its
// report is authoritative over any lingering in-page SPA active bit on the
// same host so locking the screen flushes held pushes immediately.
func (b *EventBus) HasActiveLoopbackPersonalDesktop() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.hasActiveLoopbackPersonalDesktopLocked()
}

// HasActiveRemotePersonalDesktop reports whether at least one non-loopback
// personal-desktop subscriber (e.g. a paired MacBook or own-device browser)
// reports active=true.
func (b *EventBus) HasActiveRemotePersonalDesktop() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.hasActiveRemotePersonalDesktopLocked()
}

func (b *EventBus) hasActiveLoopbackPersonalDesktopLocked() bool {
	hasNative := false
	nativeActive := false
	pageActive := false
	for _, subscriber := range b.subList {
		if subscriber.closed.Load() || !subscriber.personalDesktop.Load() {
			continue
		}
		loopback := subscriber.loopback.Load()
		if loopback == nil || !*loopback {
			continue
		}
		presence := subscriber.presence.Load()
		if presence == nil {
			continue
		}
		if presence.nativeActive {
			hasNative = true
			if presence.active {
				nativeActive = true
			}
		} else if presence.active {
			pageActive = true
		}
	}
	if hasNative {
		return nativeActive
	}
	return pageActive
}

func (b *EventBus) hasActiveRemotePersonalDesktopLocked() bool {
	for _, subscriber := range b.subList {
		if subscriber.closed.Load() || !subscriber.personalDesktop.Load() {
			continue
		}
		loopback := subscriber.loopback.Load()
		if loopback != nil && *loopback {
			continue
		}
		presence := subscriber.presence.Load()
		if presence != nil && presence.active {
			return true
		}
	}
	return false
}

func (b *EventBus) hasActivePersonalDesktopLocked() bool {
	return b.hasActiveLoopbackPersonalDesktopLocked() || b.hasActiveRemotePersonalDesktopLocked()
}

// HasLoopbackPersonalDesktop reports whether at least one local loopback
// personal-desktop subscriber is connected (embedded webview, local browser,
// or WSL launcher).
func (b *EventBus) HasLoopbackPersonalDesktop() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, subscriber := range b.subList {
		if subscriber.closed.Load() || !subscriber.personalDesktop.Load() {
			continue
		}
		loopback := subscriber.loopback.Load()
		if loopback != nil && *loopback {
			return true
		}
	}
	return false
}

func (b *EventBus) notifyPersonalDesktopInactive() {
	if ptr := b.onPersonalDesktopInactive.Load(); ptr != nil && *ptr != nil {
		(*ptr)()
	}
}

// LocalScreenPresence answers what the BACKEND MACHINE's own screen is
// already showing, ORed across loopback subscribers. Callers evaluating
// correlated predicates like focused && threadVisible must use
// LocalScreenAttended so two different windows cannot combine their flags.
func (b *EventBus) LocalScreenPresence(threadID string) (focused, threadVisible bool) {
	_, focused, threadVisible = b.LocalScreenAttended(threadID, nil)
	return focused, threadVisible
}

// Replay returns the events the client missed since lastSeqByChannel.
// For each channel:
//   - If lastSeq is older than the oldest event in the ring, a single
//     {gap:true, seq:<current>} marker is emitted so the client knows
//     to re-fetch via list endpoints. Actual events in the ring are
//     NOT returned in this case — the client is on the wrong side of
//     the buffer and shouldn't act on partial history.
//   - If lastSeq is within the ring, every event with seq > lastSeq
//     is returned in order.
//   - If lastSeq equals or exceeds the current head, returns nothing
//     for that channel.
//
// Channels not present in lastSeqByChannel are skipped. A channel the
// bus has NO RING for is answered with a gap marker at seq 0 whenever
// the cursor is non-zero: rings are created lazily at the first Emit,
// so "no ring" after a restart means this cursor belongs to the
// previous process's sequence space and every frame the new one is
// about to send would be dropped as a duplicate. Seq 0 is below every
// seq this bus can mint, so the client resets to it and the next live
// frame passes. A zero cursor asks for nothing and gets nothing.
//
// Caller must cap the input map size before invoking — see
// MaxReplayChannels in frame.go for the wire-level cap.
// DropRetained discards every ring's history and keeps each channel's
// sequence: a cursor from before the drop missed nothing, later emits
// continue the same sequence space, and only they replay. A harness
// reset uses it: a retained activation from one test would otherwise
// reach the next test's fresh loopback page, which replays that channel
// from zero.
func (b *EventBus) DropRetained() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.rings {
		clear(r.backing)
		r.head, r.count, r.bytes = 0, 0, 0
		r.dropped = r.seq
	}
	b.retainedBytes = 0
}

func (b *EventBus) Replay(lastSeqByChannel map[string]uint64) []Event {
	if b.onReplay != nil {
		b.onReplay(lastSeqByChannel)
	}
	if len(lastSeqByChannel) == 0 {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()

	out := make([]Event, 0)
	for channel, lastSeq := range lastSeqByChannel {
		r, ok := b.rings[channel]
		if !ok {
			// No ring: nothing has been emitted on this channel in THIS
			// process. A non-zero cursor therefore names a sequence space
			// that is not ours, which is exactly the condition
			// replayAfter's above-head branch exists for and cannot reach
			// here because there is no ring to ask. Answer the marker
			// itself, at seq 0, so the client's cursor drops below every
			// seq this bus can mint (Emit pre-increments, so the first
			// frame is 1). Without it the client silently discards every
			// live frame on this channel until the new sequence overtakes
			// the stale cursor.
			if lastSeq > 0 {
				out = append(out, replayGapMarker(channel, 0))
			}
			continue
		}
		evts, hadGap := r.replayAfter(lastSeq)
		if hadGap && lastSeq <= r.seq && channelRetention(channel) == RetentionLatestOnly {
			// Whole-state channel: frames the ring evicted are
			// superseded state, not lost history — deliver the newest
			// frame instead of a gap marker (a gap would make clients
			// log/recover for data the next frame replaces anyway).
			// Only for an eviction-side gap (lastSeq <= r.seq): a
			// cursor ABOVE our head keeps its gap marker, because the
			// newest frame carries a seq the stale cursor would
			// discard as a duplicate — the marker is what resets it.
			evts, hadGap = r.replayAfter(r.seq - 1)
		}
		if hadGap {
			out = append(out, replayGapMarker(channel, r.seq))
			continue
		}
		out = append(out, evts...)
	}
	return out
}

// replayGapMarker builds the {gap:true} frame Replay answers a
// re-fetch-needed cursor with. One constructor for both callers, so the
// ring-absent marker and the out-of-ring one cannot differ in shape.
//
// Pre-encoded here so the conn pump can write it without falling back to
// marshal: the live-pump path is the hot path, but replay stays
// symmetric with it.
func replayGapMarker(channel string, seq uint64) Event {
	// Standalone gap markers omit Data so clients can distinguish a control
	// marker from a piggybacked gap stamped onto a real null-payload Signal.
	gap := Event{
		Channel: channel,
		Seq:     seq,
		Gap:     true,
	}
	if wire, err := encodeEventFrame(gap); err == nil {
		gap.WireBytes = wire
	}
	return gap
}

// watermarkEvent builds the per-connection frame that advances a client's
// cursor on channel to seq: {"type":"event","channel":…,"seq":…,
// "watermark":true}, with no data. Pre-encoded like replayGapMarker, so
// the pump's single-event fast path and spliceBatchFrame carry it as is.
func watermarkEvent(channel string, seq uint64) Event {
	mark := Event{Channel: channel, Seq: seq, Watermark: true}
	if wire, err := encodeEventFrame(mark); err == nil {
		mark.WireBytes = wire
	}
	return mark
}

// Close stops accepting new emissions, stops the sweeper and waits for it
// to return, and signals every subscriber. Idempotent — late callers see
// closed==true and bail.
func (b *EventBus) Close() {
	if !b.closed.CompareAndSwap(false, true) {
		return
	}
	// Outside mu: a sweep in progress holds it until it finishes.
	close(b.stopSweep)
	b.sweeper.Close()
	b.mu.Lock()
	subs := b.subList
	b.subs = nil
	b.subList = nil
	b.mu.Unlock()
	for _, s := range subs {
		s.close()
	}
}

// Subscriber is a per-WS event channel. The subscriber owns the
// channel and the goroutine that pumps it; the bus only knows it
// exists.
//
// We deliberately do NOT close the events channel on shutdown — that
// would race deliver() and panic on send-after-close. Instead, a Done
// channel is closed which the consumer selects on alongside Events().
type Subscriber struct {
	ch       chan Event
	done     chan struct{}
	bus      *EventBus
	closed   atomic.Bool
	channels atomic.Pointer[subscriberChannelFilter]
	// loopback, when set, applies the per-origin channel-visibility
	// filter (event_visibility.go) at enqueue time so frames the
	// connection could never emit don't consume buffer slots — a burst
	// of invisible traffic (terminal:output toward a remote peer) could
	// otherwise force drops of visible events and gap-driven re-fetches.
	// nil means unfiltered (non-conn subscribers like the harness
	// workflow waiter).
	loopback atomic.Pointer[bool]
	// scopes, when set, applies the per-GRANT channel filter at the same
	// point and for the same reason (event_visibility.go): a
	// session-carrying connection must not spend buffer slots on channels
	// its grants never open. nil means unfiltered, which is what every
	// non-conn subscriber and every connection naming no session gets.
	scopes atomic.Pointer[eventScopeFilter]
	// watched, when set, narrows EntityFiltered channels to the entities
	// this connection named in a `watch` frame (event_entity.go). nil
	// means wildcard, which is what every subscriber gets until the first
	// such frame arrives and what every non-SPA client keeps forever.
	watched atomic.Pointer[subscriberWatchFilter]
	// background is this connection's lease (lease.go): true while the
	// client says its whole app is paused. A plain bool rather than the
	// pointer shape beside it, because "never leased" and "leased active"
	// want the same behavior — the frame states a lifecycle, not a filter
	// that latches out of wildcard.
	background atomic.Bool
	// presence is what this connection's screen is already showing
	// (presence.go): nil until the first `presence` frame, which reads as
	// "not attended". Never consulted by deliver — it changes what the OS
	// notification gate RAISES, never what this subscriber is sent.
	presence atomic.Pointer[subscriberPresence]
	// personalDesktop is true for the local host's own clients and for
	// owner-owned paired desktop/browser sessions (never phones or guests).
	personalDesktop atomic.Bool
	// gapped records the channels this subscriber has dropped events on
	// since it last learned about the loss, each with the entity keys of
	// the frames dropped (nil when the loss is not attributed, see
	// noteDropLocked). Guarded by latestMu alongside latestPending so both
	// coalesced latest-only frames and standalone gap markers drain in global
	// emitOrder even if no subsequent event ever arrives on any channel.
	hasGapped   atomic.Bool
	gapped      map[string]map[string]struct{}
	gappedSeq   map[string]uint64
	gappedOrder map[string]uint64
	// withheld maps a channel to the newest seq deliver withheld from this
	// subscriber by the connection's own election (its watch set or its
	// background lease) since the pump last took it. The pump turns each
	// entry into a watermark (takeWithheld). deliver writes it under the
	// bus mutex and the pump takes it without, hence withheldMu. hasWithheld
	// lets clearWithheld skip withheldMu on the common path where nothing
	// has been withheld.
	hasWithheld atomic.Bool
	withheldMu  sync.Mutex
	withheld    map[string]uint64
	// latestPending coalesces the newest dropped frame per RetentionLatestOnly
	// state channel when s.ch overflows, so a final toggle or outcome is still
	// delivered once the queue drains even if no producer emits again.
	// Periodic system:stats samples remain disposable.
	hasLatestPending atomic.Bool
	latestMu         sync.Mutex
	latestPending    map[string]Event
	latestWake       chan struct{}
}

type subscriberChannelFilter map[string]struct{}

// Events returns the receive-only event channel. Callers must select
// on Events() AND Done() simultaneously — Events never closes, Done
// closes on shutdown.
func (s *Subscriber) Events() <-chan Event { return s.ch }

// Done returns a channel that's closed when the subscriber has been
// shut down. Receive returns immediately when closed.
func (s *Subscriber) Done() <-chan struct{} { return s.done }

// DeferredReady signals when coalesced RetentionLatestOnly frames or standalone
// gap markers are waiting to be drained via TakeDeferred after Events() empties.
func (s *Subscriber) DeferredReady() <-chan struct{} { return s.latestReady() }

// TakeDeferred returns deferred RetentionLatestOnly frames and standalone gap
// markers in global emission order once Events() is empty. If queued frames
// still sit in Events(), it re-arms DeferredReady and returns nil so callers
// drain Events() first.
func (s *Subscriber) TakeDeferred() []Event { return s.takeDeferred() }

// SetChannels opts this subscriber into a narrow event set. Before this is
// called a subscriber receives every channel, preserving the existing SPA
// wire contract.
func (s *Subscriber) SetChannels(channels []string) {
	filter := make(subscriberChannelFilter, len(channels))
	for _, channel := range channels {
		filter[channel] = struct{}{}
	}
	s.channels.Store(&filter)
}

// SetWatch narrows this subscriber's EntityFiltered channels to the given
// entity ids, and its TranscriptScopeFiltered channels further to the given
// transcript scopes (event_entity.go). Both sets are ABSOLUTE and replace
// the previous ones together, and an EMPTY slice is a legal, meaningful
// value meaning "watching nothing", which is what a client with no panes
// open has.
//
// Like SetChannels this is a ONE-WAY LATCH out of wildcard: once a
// subscriber has a set, every later call replaces it, and there is no call
// that restores the nil. A client that wants wildcard again reconnects.
// Deliberate — "" as a wildcard sentinel inside the set, or a nil slice
// meaning "unset" while an empty one means "none", are both shapes where a
// client bug reads as a silent full-stream subscription.
//
// scopes is the one place a nil slice and an empty one differ. Nil states
// no scope set: every scope of a watched thread is admitted, which is what
// a client that does not narrow by scope receives. The latch argument above
// does not apply to it, because the widest reading it allows is the watched
// threads' own rows; a client bug that drops the field costs wire bytes for
// threads it named, never rows a surface needs. scopeThreads completes a
// stated set with the threads whose every scope is admitted
// (frame.go ClientFrame.ScopeThreads).
func (s *Subscriber) SetWatch(entityIDs []string, scopes []WatchScope, scopeThreads []string) {
	filter := subscriberWatchFilter{threads: make(map[string]struct{}, len(entityIDs))}
	for _, id := range entityIDs {
		filter.threads[id] = struct{}{}
	}
	if scopes != nil {
		filter.scopes = make(map[WatchScope]struct{}, len(scopes))
		for _, scope := range scopes {
			filter.scopes[scope] = struct{}{}
		}
		filter.scopeThreads = make(map[string]struct{}, len(scopeThreads))
		for _, id := range scopeThreads {
			filter.scopeThreads[id] = struct{}{}
		}
	}
	s.watched.Store(&filter)
}

// SetBackground records this subscriber's lease state (lease.go). Unlike
// SetChannels and SetWatch this is NOT a latch: a client that
// backgrounds and resumes says so both times, and `active` restores exactly
// the delivery it had. Read on the fanout path, so it is stored as an
// atomic and never read under a lock.
func (s *Subscriber) SetBackground(background bool) {
	s.background.Store(background)
}

// SetPersonalDesktop marks whether this subscriber represents a trusted
// personal desktop/browser screen eligible to hold phone pushes while active.
func (s *Subscriber) SetPersonalDesktop(personal bool) {
	prev := s.personalDesktop.Swap(personal)
	if prev && !personal && s.bus != nil {
		p := s.presence.Load()
		if p != nil && p.active && !s.bus.HasActivePersonalDesktop() {
			s.bus.notifyPersonalDesktopInactive()
		}
	}
}

// SetPresence records what this connection's screen is showing (presence.go).
// Like SetBackground and unlike SetChannels / SetWatch this is NOT a
// latch: each call replaces both halves at once, because they describe one
// instant and a focus bit paired with a stale thread set is a fact that was
// never true.
func (s *Subscriber) SetPresence(focused bool, threadIDs []string) {
	s.SetPresenceState(focused, false, threadIDs)
}

// SetPresenceState replaces this subscriber's focus, activity, and visible
// thread set atomically.
func (s *Subscriber) SetPresenceState(focused, active bool, threadIDs []string) {
	s.SetPresenceStateWithSource(focused, active, false, threadIDs)
}

// SetPresenceStateWithSource replaces this subscriber's focus, activity,
// native-probe provenance, and visible thread set atomically. If the bus
// transitions from active personal desktop to inactive, the inactivity
// observer fires outside the bus mutex.
func (s *Subscriber) SetPresenceStateWithSource(focused, active, nativeActive bool, threadIDs []string) {
	next := &subscriberPresence{focused: focused, active: active, nativeActive: nativeActive}
	if len(threadIDs) > 0 {
		next.threads = make(map[string]struct{}, len(threadIDs))
		for _, id := range threadIDs {
			next.threads[id] = struct{}{}
		}
	}
	prev := s.presence.Swap(next)
	if s.bus != nil && s.personalDesktop.Load() && ((prev != nil && prev.active && !active) || (nativeActive && !active)) {
		if !s.bus.HasActivePersonalDesktop() {
			s.bus.notifyPersonalDesktopInactive()
		}
	}
}

// SetOriginLoopback arms enqueue-time origin-visibility filtering for a
// connection-owned subscriber. Call it before any event matters (the
// conn handler sets it between Subscribe and starting the pump); the
// pump keeps its own visibility check as the correctness gate, this one
// only decides what may occupy buffer slots.
func (s *Subscriber) SetOriginLoopback(isLoopback bool) {
	s.loopback.Store(&isLoopback)
}

// SetScopeFilter arms the grant half of the same enqueue-time filtering.
// Same timing contract as SetOriginLoopback: set it before any event
// matters, and the pump's own check stays the correctness gate.
func (s *Subscriber) SetScopeFilter(filter eventScopeFilter) {
	s.scopes.Store(&filter)
}

func (s *Subscriber) accepts(channel string) bool {
	filter := s.channels.Load()
	if filter == nil {
		return true
	}
	_, ok := (*filter)[channel]
	return ok
}

// watches reports whether this subscriber's watch set admits a frame on
// channel addressed to entityKey, in transcript scope entityScope. True for
// every subscriber that never sent a watch frame, every channel the
// registry does not mark EntityFiltered, and every frame with no entity key
// (event_entity.go argues that last one). The scope applies only on a
// TranscriptScopeFiltered channel (subscriberWatchFilter.admits).
//
// The check order is the hot path's: the empty-key test is free and answers
// almost every frame in the process today, the atomic load is next, and the
// registry probe runs only once a filter is actually armed.
func (s *Subscriber) watches(channel, entityKey, entityScope string) bool {
	if entityKey == "" {
		return true
	}
	filter := s.watched.Load()
	if filter == nil {
		return true
	}
	if !channelEntityFiltered(channel) {
		return true
	}
	return filter.admits(channel, entityKey, entityScope)
}

func (s *Subscriber) watchesWithPolicy(entityKey, entityScope string, policy ringDeliveryPolicy) bool {
	if entityKey == "" || !policy.entityFiltered {
		return true
	}
	filter := s.watched.Load()
	if filter == nil {
		return true
	}
	return filter.admitsWithScope(entityKey, entityScope, policy.scopeFiltered)
}

func (s *Subscriber) explicitlySubscribes(channel string) bool {
	filter := s.channels.Load()
	if filter == nil {
		return false
	}
	_, ok := (*filter)[channel]
	return ok
}

// deliver pushes an event into the subscriber's buffered channel. A
// full channel drops the event and records the channel in s.gapped; the
// next event that does fit on that channel is stamped Gap:true so the
// client resyncs even when nothing else ever arrives to expose a seq
// skip. Runs only from Emit's fanout, under the bus mutex.
func (s *Subscriber) deliver(e Event, policy ringDeliveryPolicy) {
	if s.closed.Load() {
		return
	}
	if !s.accepts(e.Channel) {
		return
	}
	if lb := s.loopback.Load(); lb != nil && !*lb && !policy.remoteVisible {
		return
	}
	if scopes := s.scopes.Load(); scopes != nil && scopes.active && scopes.granted&policy.scopeBit == 0 {
		return
	}
	// Ahead of every gap concern, exactly like the three filters above it:
	// a frame this connection was never addressed by is not a frame it
	// lost, so it must not mark the channel gapped and must not trigger the
	// announce protocol. The client's own forward-skip detection is
	// exempted for these channels for the same reason
	// (frontend/src/lib/transport/entityFilteredChannels.ts). A frame
	// withheld by scope takes this branch too.
	//
	// This branch and the lease branch below are the only withholds that
	// record a watermark (noteWithheld): the connection is entitled to the
	// channel and elected not to receive this frame now. The three filters
	// above mark nothing, because their channels never reach this
	// connection's cursor: hello's baseline and handleReplay apply the same
	// visibility filter, and a connection that subscribed to named channels
	// keeps cursors for those channels only.
	if !s.watchesWithPolicy(e.EntityKey, e.EntityScope, policy) {
		s.noteWithheld(e)
		return
	}
	// The last of the withholding filters, and ahead of gap accounting for
	// the same reason all of them are: a cache warmer this paused client
	// was not sent is not a frame it lost, so it must not flag the channel
	// (lease.go). The atomic is read FIRST because it is false on every
	// connection that never leased background, which short-circuits the
	// policy check away on the fanout hot path.
	if s.background.Load() && policy.backgroundWithheld {
		s.noteWithheld(e)
		return
	}
	isCoalescedLatest := policy.retention == RetentionLatestOnly && e.Channel != string(eventchan.SystemStats)

	// Fast path: nothing sits in latestPending or gapped, so no lock is needed
	// unless s.ch overflows.
	if !s.hasLatestPending.Load() && !s.hasGapped.Load() {
		// Delivered or dropped, this frame's seq is above the channel's mark:
		// a delivered one moves the client's cursor past the mark itself, and
		// a dropped one must not be passed by it.
		s.clearWithheld(e.Channel)
		select {
		case s.ch <- e:
		case <-s.done:
		default:
			if isCoalescedLatest {
				s.noteLatestDrop(e)
			} else if policy.retention != RetentionLatestOnly {
				s.noteDrop(e)
			}
		}
		return
	}

	// Overflow-pending path: preserve global emission order across s.ch,
	// latestPending, and standalone gap markers by serializing against
	// takeDeferred() under latestMu.
	// Invariant: while any deferred item exists, every frame in s.ch has
	// emitOrder < min(deferred), and no newer frame enters s.ch until all
	// older deferred frames/markers have moved into s.ch first.
	s.latestMu.Lock()
	defer s.latestMu.Unlock()
	if isCoalescedLatest {
		// Supersede any older dropped frame for this channel before flushing
		// deferred items or pushing the newer frame into s.ch.
		delete(s.latestPending, e.Channel)
		s.hasLatestPending.Store(len(s.latestPending) > 0)
	}
	if !s.flushDeferredIntoChannelLocked(e.Channel) {
		// s.ch is still full behind older deferred items; do not jump ahead.
		s.clearWithheld(e.Channel)
		if isCoalescedLatest {
			s.storeLatestPendingLocked(e)
		} else if policy.retention != RetentionLatestOnly {
			s.noteDropLocked(e)
		}
		return
	}
	out, wasGapped := s.prepareDeliverEventLocked(e)
	s.clearWithheld(e.Channel)
	select {
	case s.ch <- out:
		if wasGapped {
			s.clearGappedLocked(e.Channel)
		}
	case <-s.done:
	default:
		if isCoalescedLatest {
			s.storeLatestPendingLocked(e)
		} else if policy.retention != RetentionLatestOnly {
			s.noteDropLocked(e)
		}
	}
}

func (s *Subscriber) prepareDeliverEventLocked(e Event) (Event, bool) {
	threads, isGapped := s.gapped[e.Channel]
	if !isGapped {
		return e, false
	}
	// Ride the loss announcement on this frame rather than spending
	// a buffer slot on a standalone marker. Per-subscriber re-encode:
	// WireBytes is shared across subscribers and must not be mutated.
	stamped := e
	stamped.Gap = true
	stamped.GapThreads = slices.Sorted(maps.Keys(threads))
	if wire, err := encodeEventFrame(stamped); err == nil {
		stamped.WireBytes = wire
		return stamped, true
	}
	return e, true
}

// noteWithheld records e as the newest frame on its channel this
// subscriber elected not to receive, for the pump's next watermark. Runs
// only from deliver, under the bus mutex.
//
// A watermark must never advance the cursor past a frame this connection
// LOST. A dropped frame is recovered by replay from the cursor, and a mark
// past it would skip it silently once this subscriber, and the gapped set
// that still announces the loss, is gone. So nothing is recorded while the
// channel has an unannounced loss, and deliver clears the mark on every
// frame that reaches the enqueue attempt (clearWithheld), delivered or
// dropped.
func (s *Subscriber) noteWithheld(e Event) {
	if s.hasGapped.Load() {
		s.latestMu.Lock()
		_, lost := s.gapped[e.Channel]
		s.latestMu.Unlock()
		if lost {
			return
		}
	}
	s.withheldMu.Lock()
	if s.withheld == nil {
		s.withheld = make(map[string]uint64)
	}
	s.withheld[e.Channel] = e.Seq
	s.hasWithheld.Store(true)
	s.withheldMu.Unlock()
}

// clearWithheld drops channel's mark; see noteWithheld.
func (s *Subscriber) clearWithheld(channel string) {
	if !s.hasWithheld.Load() {
		return
	}
	s.withheldMu.Lock()
	delete(s.withheld, channel)
	if len(s.withheld) == 0 {
		s.hasWithheld.Store(false)
	}
	s.withheldMu.Unlock()
}

// takeWithheld hands the pump every mark recorded since the last call and
// starts a new set. Nil when there are none, without allocating.
func (s *Subscriber) takeWithheld() map[string]uint64 {
	s.withheldMu.Lock()
	marks := s.withheld
	s.withheld = nil
	s.hasWithheld.Store(false)
	s.withheldMu.Unlock()
	if len(marks) == 0 {
		return nil
	}
	return marks
}

func (s *Subscriber) latestReady() <-chan struct{} {
	return s.latestWake
}

func (s *Subscriber) signalLatestWake() {
	if s.latestWake != nil {
		select {
		case s.latestWake <- struct{}{}:
		default:
		}
	}
}

func (s *Subscriber) storeLatestPendingLocked(e Event) {
	if s.latestPending == nil {
		s.latestPending = make(map[string]Event)
	}
	s.latestPending[e.Channel] = e
	s.hasLatestPending.Store(true)
	s.signalLatestWake()
}

func (s *Subscriber) hasDeferred() bool {
	return s.hasLatestPending.Load() || s.hasGapped.Load()
}

type deferredItem struct {
	isGap   bool
	channel string
	order   uint64
	event   Event
}

func (s *Subscriber) clearGappedLocked(channel string) {
	delete(s.gapped, channel)
	delete(s.gappedSeq, channel)
	delete(s.gappedOrder, channel)
	s.hasGapped.Store(len(s.gapped) > 0)
}

func (s *Subscriber) buildGapMarkerLocked(channel string, threads map[string]struct{}) (Event, bool) {
	marker := Event{
		Channel:    channel,
		Seq:        s.gappedSeq[channel],
		Gap:        true,
		GapThreads: slices.Sorted(maps.Keys(threads)),
		emitOrder:  s.gappedOrder[channel],
	}
	wire, err := encodeEventFrame(marker)
	if err != nil {
		return Event{}, false
	}
	marker.WireBytes = wire
	return marker, true
}

func (s *Subscriber) sortedDeferredLocked(skipGapChannel string) []deferredItem {
	out := make([]deferredItem, 0, len(s.latestPending)+len(s.gapped))
	for ch, evt := range s.latestPending {
		out = append(out, deferredItem{isGap: false, channel: ch, order: evt.emitOrder, event: evt})
	}
	for ch, threads := range s.gapped {
		if ch == skipGapChannel {
			continue
		}
		marker, ok := s.buildGapMarkerLocked(ch, threads)
		if !ok {
			continue
		}
		out = append(out, deferredItem{isGap: true, channel: ch, order: marker.emitOrder, event: marker})
	}
	slices.SortFunc(out, func(a, b deferredItem) int {
		switch {
		case a.order < b.order:
			return -1
		case a.order > b.order:
			return 1
		default:
			return strings.Compare(a.channel, b.channel)
		}
	})
	return out
}

// flushDeferredIntoChannelLocked pushes older latestPending frames and
// other-channel standalone gap markers into s.ch in ascending emitOrder.
// Returns true iff every such item entered s.ch (so the caller's newer event
// may now attempt to enter s.ch without jumping ahead).
func (s *Subscriber) flushDeferredIntoChannelLocked(deliveringChannel string) bool {
	items := s.sortedDeferredLocked(deliveringChannel)
	for _, item := range items {
		select {
		case s.ch <- item.event:
			if item.isGap {
				s.clearGappedLocked(item.channel)
			} else {
				delete(s.latestPending, item.channel)
				s.hasLatestPending.Store(len(s.latestPending) > 0)
			}
		case <-s.done:
			clear(s.latestPending)
			s.hasLatestPending.Store(false)
			clear(s.gapped)
			clear(s.gappedSeq)
			clear(s.gappedOrder)
			s.hasGapped.Store(false)
			return false
		default:
			s.signalLatestWake()
			return false
		}
	}
	return true
}

func (s *Subscriber) noteLatestDrop(e Event) {
	s.latestMu.Lock()
	s.storeLatestPendingLocked(e)
	s.latestMu.Unlock()
}

// takeDeferred returns coalesced dropped RetentionLatestOnly frames and
// standalone gap markers for dropped RetentionDefault channels in global
// emission order once s.ch is empty. If lower-order frames still sit in s.ch,
// it re-arms latestWake and returns nil so the pump drains s.ch first.
func (s *Subscriber) takeDeferred() []Event {
	if !s.hasDeferred() {
		return nil
	}
	s.latestMu.Lock()
	defer s.latestMu.Unlock()
	if len(s.latestPending) == 0 && len(s.gapped) == 0 {
		s.hasLatestPending.Store(false)
		s.hasGapped.Store(false)
		return nil
	}
	if len(s.ch) > 0 {
		s.signalLatestWake()
		return nil
	}
	items := s.sortedDeferredLocked("")
	out := make([]Event, len(items))
	for i, item := range items {
		out[i] = item.event
	}
	clear(s.latestPending)
	s.hasLatestPending.Store(false)
	clear(s.gapped)
	clear(s.gappedSeq)
	clear(s.gappedOrder)
	s.hasGapped.Store(false)
	return out
}

// noteDrop records a frame this subscriber could not take. The channel's
// set collects the dropped frames' entity keys so the announcement can
// name the threads that lost frames. A frame with no key cannot be
// attributed, and neither can more keys than a watch set may hold, so
// either leaves the channel's loss unattributed (a nil set) until it is
// announced. An armed watch filter keeps the set within the threads it
// names, directly or through a scope: deliver drops only frames it would
// have sent. A scoped frame is recorded by its thread, never its scope.
func (s *Subscriber) noteDrop(e Event) {
	s.latestMu.Lock()
	s.noteDropLocked(e)
	s.latestMu.Unlock()
}

func (s *Subscriber) noteDropLocked(e Event) {
	if s.gapped == nil {
		s.gapped = make(map[string]map[string]struct{})
	}
	if s.gappedSeq == nil {
		s.gappedSeq = make(map[string]uint64)
	}
	if s.gappedOrder == nil {
		s.gappedOrder = make(map[string]uint64)
	}
	threads, gapped := s.gapped[e.Channel]
	switch {
	case gapped && threads == nil:
		// Already unattributed.
	case e.EntityKey == "":
		s.gapped[e.Channel] = nil
	case !gapped:
		s.gapped[e.Channel] = map[string]struct{}{e.EntityKey: {}}
	default:
		threads[e.EntityKey] = struct{}{}
		if len(threads) > MaxWatchThreads {
			s.gapped[e.Channel] = nil
		}
	}
	if e.Seq > s.gappedSeq[e.Channel] {
		s.gappedSeq[e.Channel] = e.Seq
	}
	if e.emitOrder > s.gappedOrder[e.Channel] {
		s.gappedOrder[e.Channel] = e.emitOrder
	}
	s.hasGapped.Store(true)
	s.signalLatestWake()
}

// Close detaches the subscriber from the bus and signals Done. Safe
// to call multiple times. The events channel is intentionally not
// closed to avoid send-on-closed races in deliver().
func (s *Subscriber) Close() {
	wasActiveDesktop := s.personalDesktop.Load()
	if wasActiveDesktop {
		p := s.presence.Load()
		wasActiveDesktop = p != nil && p.active
	}
	s.close()
	notifyInactive := false
	if s.bus != nil {
		s.bus.mu.Lock()
		delete(s.bus.subs, s)
		s.bus.subList = removeSub(s.bus.subList, s)
		if wasActiveDesktop && !s.bus.hasActivePersonalDesktopLocked() {
			notifyInactive = true
		}
		s.bus.mu.Unlock()
		if notifyInactive {
			s.bus.notifyPersonalDesktopInactive()
		}
	}
}

// removeSub returns subs with the first occurrence of target removed,
// preserving order. Tens of subscribers in a deployment make linear
// scan cheap relative to allocation; the swap-with-tail pattern would
// shuffle delivery order across reconnects without buying anything.
// Returns the input slice unchanged when target is not present.
func removeSub(subs []*Subscriber, target *Subscriber) []*Subscriber {
	for i, s := range subs {
		if s == target {
			out := make([]*Subscriber, 0, len(subs)-1)
			out = append(out, subs[:i]...)
			out = append(out, subs[i+1:]...)
			return out
		}
	}
	return subs
}

func (s *Subscriber) close() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	close(s.done)
}
