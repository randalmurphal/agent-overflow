package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"agent-overflow/internal/provider"
)

// Provider events reach triage through a per-thread FIFO instead of on the
// provider's own goroutine. A provider read loop also carries the control
// channel: Claude's control_responses (the answer to Interrupt, a model
// switch, a permission-mode change) are read and delivered by the same loop
// that calls onEvent, and control requests the provider answers itself are
// written from it. Handling events on that loop would hold every later
// control_response behind the slowest event, long enough to fail a control
// request on its timeout. The read loop only enqueues; control requests and
// responses are handled by the provider and never enter this queue.
//
// One worker per thread drains the queue, so a thread's events are handled
// one at a time in exactly the order the provider emitted them, across
// consecutive sessions of the same thread as well. The worker is started by
// the first event of a burst and exits when the queue is empty, so no
// goroutine outlives the work. The queue itself lives while the thread's
// session does: it is retired once the session's final event (its
// "disconnected" status) has been handled and nothing is pending.
//
// Bounds. A full queue blocks the producer, which is the provider's read
// loop (or, for Codex, whichever goroutine emits under its event lock). That
// is backpressure onto the CLI's stdout: the unread lines wait in the pipe
// and the CLI's own write buffer, as they would if each event were handled
// before the next line is read, and the CLI slows to the rate AO persists.
// Nothing is dropped and nothing is reordered; the only alternatives are
// unbounded memory here or losing history. While the producer is blocked,
// control traffic behind it waits too, so the bounds are sized to make that
// the exception.
//
//   - providerEventQueueMaxEvents absorbs a burst. Triage can spend on the
//     order of 100 ms on one tool event in a large thread while a subagent
//     fan-out emits hundreds of events a second, so 1024 events keeps the
//     read loop free for several seconds of such a burst. A queued slot is
//     under 300 bytes, so a full ring costs about 300 KiB beyond the
//     events' own data.
//   - providerEventQueueMaxBytes bounds the event data the queue retains. It
//     counts every variable-length field an event carries (Content, Meta,
//     StructuredOutput, Raw), not only Content, because all of them stay
//     alive until the event is handled. Streaming deltas are tens of bytes
//     and most tool results kilobytes; an image or a large file read can
//     reach megabytes. 8 MiB holds a burst of ordinary events plus a few
//     large ones and caps a thread that emits many. A single event larger
//     than the bound is admitted when nothing else is pending, so it cannot
//     wedge the queue.
const (
	providerEventQueueMaxEvents = 1024
	providerEventQueueMaxBytes  = 8 << 20

	// providerEventDrainStall bounds how long a session stop or app
	// shutdown waits for the thread's worker to handle its next event.
	// A drain waits for every event read before it while the worker keeps
	// handling them, however long the backlog takes: a Stop of many agents
	// reads a kill frame for each agent and shell, and each one must be
	// recorded. It matches the settle drain and SQLite busy_timeout (5 s).
	// One slow write can hold a healthy worker past it, so it says only
	// that the stop goes on without the events, not that they are lost. A
	// live caller, which needs the events handled, waits as long as its own
	// call lasts instead (drainContext).
	providerEventDrainStall = 5 * time.Second

	// providerEventIdleRing is the ring capacity an idle queue keeps, so a
	// live session's steady stream reuses it. A larger ring, grown by a
	// burst, is released when the burst ends.
	providerEventIdleRing = 64
)

// providerEventQueues is the registry of per-thread provider event queues.
// Its zero value is ready to use.
type providerEventQueues struct {
	mu     sync.Mutex
	queues map[string]*providerEventQueue
	// drainStall overrides providerEventDrainStall when non-zero.
	drainStall time.Duration
	// stalls holds the release of each thread whose worker a harness spec
	// stalled (app_provider_event_stall.go). Guarded by mu.
	stalls map[string]chan struct{}
	// stallAcquire overrides providerEventStallAcquire when non-zero.
	stallAcquire time.Duration
}

type queuedProviderEvent struct {
	evt    provider.ProviderEvent
	handle func(provider.ProviderEvent)
	size   int
}

// providerEventQueue is one thread's FIFO. The ring holds queued events;
// bytes also counts the event the worker is handling, so the bound covers
// everything the queue keeps alive.
type providerEventQueue struct {
	threadID string

	mu      sync.Mutex
	ring    []queuedProviderEvent
	head    int
	n       int
	bytes   int
	running bool
	// retireWhenIdle is set once the session's final event is handled; the
	// worker then retires the queue when it next finds it empty.
	retireWhenIdle bool
	// retired is set when the queue leaves the registry. A producer that
	// looked the queue up just before must look again, or its event would
	// land in a queue no later producer or drainer can see.
	retired bool
	// enqueued and handled are sequence counters. A drain waits for
	// handled to reach the enqueued value it observed on entry.
	enqueued uint64
	handled  uint64
	// changed is closed when handled advances or room is freed. Created on
	// demand by a waiter, so the common case allocates nothing.
	changed chan struct{}
}

// enqueue appends evt to the thread's queue and returns once it is queued,
// blocking while the queue is full. handle runs on the thread's worker.
func (qs *providerEventQueues) enqueue(threadID string, evt provider.ProviderEvent, handle func(provider.ProviderEvent)) {
	qs.enqueueCached(nil, threadID, evt, handle)
}

// enqueueCached is enqueue with a caller-held queue hint (such as the
// sessionEventHandler closure) so the steady-state hot path skips the
// registry mutex and map lookup on every event. When the cached queue has
// retired, it refreshes from qs.queueFor and returns the live queue.
func (qs *providerEventQueues) enqueueCached(hint *providerEventQueue, threadID string, evt provider.ProviderEvent, handle func(provider.ProviderEvent)) *providerEventQueue {
	item := queuedProviderEvent{evt: evt, handle: handle, size: providerEventSize(evt)}
	q := hint
	for {
		if q == nil {
			q = qs.queueFor(threadID)
		}
		start, queued := q.offer(item)
		if !queued {
			q = nil
			continue
		}
		if start {
			// A root: the worker ends when its queue empties, and shutdown
			// joins its events (drainAll, bounded by the stall bound), not
			// the goroutine, so a handler stuck past the bound cannot hang
			// it.
			go qs.run(q)
		}
		return q
	}
}

// offer queues item, waiting while the queue is full, and reports whether
// the caller must start the worker. It queues nothing when the queue has
// left the registry, before the call or while it waited for room: the
// producer looks the thread's queue up again.
func (q *providerEventQueue) offer(item queuedProviderEvent) (start, queued bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for !q.retired && !q.admitsLocked(item.size) {
		wait := q.waitLocked()
		q.mu.Unlock()
		<-wait
		q.mu.Lock()
	}
	if q.retired {
		return false, false
	}
	q.pushLocked(item)
	q.enqueued++
	// An event queued after the retire mark belongs to a replacement
	// session; that session's own end re-arms the mark.
	q.retireWhenIdle = false
	start = !q.running
	q.running = true
	return start, true
}

// drain waits until every event enqueued for threadID before the call has
// been handled. It returns an error when the worker handles nothing for
// the stall bound first; the events stay queued and are still handled, in
// order, after drain returns.
func (qs *providerEventQueues) drain(threadID string) error {
	q := qs.lookup(threadID)
	if q == nil {
		return nil
	}
	return q.waitHandled(qs.drainStallBound())
}

// drainContext is drain for a live call, which ends with ctx and not at the
// stall bound: one event can take longer to handle than a stop would wait,
// and the call still needs it handled. It returns ctx's cause once ctx has
// ended, even when every event was handled by then, so a caller that left
// never acts. ctx is all that bounds the wait, so one that can never end is
// refused; a caller takes its context from liveCallContext.
func (qs *providerEventQueues) drainContext(ctx context.Context, threadID string) error {
	if ctx.Done() == nil {
		return fmt.Errorf("wait for the provider events of thread %s: the context can never end", threadID)
	}
	if q := qs.lookup(threadID); q != nil {
		q.waitHandledUntil(ctx.Done())
	}
	return context.Cause(ctx)
}

// drainAll drains every thread's queue and reports the threads whose
// worker stalled. The queues drain concurrently, so the wait is the
// slowest thread's, not the sum.
func (qs *providerEventQueues) drainAll() error {
	stall := qs.drainStallBound()
	qs.mu.Lock()
	queues := make([]*providerEventQueue, 0, len(qs.queues))
	for _, q := range qs.queues {
		queues = append(queues, q)
	}
	qs.mu.Unlock()
	errs := make([]error, len(queues))
	var wg sync.WaitGroup
	for i, q := range queues {
		wg.Go(func() { errs[i] = q.waitHandled(stall) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// retireWhenIdle marks the thread's queue for retirement once it is empty,
// and retires it now if it already is. The session event handler calls it
// on the worker after handling the final event of the session that owns
// the thread; the worker retires the queue when it next finds it empty. A
// start that committed the thread and failed calls it from its own
// goroutine, where the worker may already have exited.
func (qs *providerEventQueues) retireWhenIdle(threadID string) {
	q := qs.lookup(threadID)
	if q == nil {
		return
	}
	q.mu.Lock()
	q.retireWhenIdle = true
	q.mu.Unlock()
	qs.retireIfIdle(q)
}

func (qs *providerEventQueues) drainStallBound() time.Duration {
	if qs.drainStall > 0 {
		return qs.drainStall
	}
	return providerEventDrainStall
}

func (qs *providerEventQueues) queueFor(threadID string) *providerEventQueue {
	qs.mu.Lock()
	defer qs.mu.Unlock()
	if q := qs.queues[threadID]; q != nil {
		return q
	}
	if qs.queues == nil {
		qs.queues = make(map[string]*providerEventQueue)
	}
	q := &providerEventQueue{threadID: threadID}
	qs.queues[threadID] = q
	return q
}

func (qs *providerEventQueues) lookup(threadID string) *providerEventQueue {
	qs.mu.Lock()
	defer qs.mu.Unlock()
	return qs.queues[threadID]
}

// run is the thread's worker. It handles queued events in order and exits
// when the queue is empty; the next enqueue starts a new worker.
func (qs *providerEventQueues) run(q *providerEventQueue) {
	for {
		q.mu.Lock()
		item, ok := q.popLocked()
		if !ok {
			q.running = false
			retire := q.retireWhenIdle
			q.mu.Unlock()
			if retire {
				qs.retireIfIdle(q)
			}
			return
		}
		q.mu.Unlock()

		item.handle(item.evt)

		q.mu.Lock()
		q.handled++
		q.bytes -= item.size
		q.broadcastLocked()
		q.mu.Unlock()
	}
}

// retireIfIdle removes an empty queue whose session has ended from the
// registry, so a thread without a session holds nothing. A producer that
// raced in first keeps the queue alive.
func (qs *providerEventQueues) retireIfIdle(q *providerEventQueue) {
	qs.mu.Lock()
	defer qs.mu.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running || q.n > 0 || q.bytes > 0 || !q.retireWhenIdle {
		return
	}
	if qs.queues[q.threadID] == q {
		delete(qs.queues, q.threadID)
	}
	q.retired = true
}

// lastEnqueued is the sequence number of the newest event queued: what a
// wait that starts now waits for.
func (q *providerEventQueue) lastEnqueued() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.enqueued
}

// unhandled is how many of the events up to target are not handled yet and,
// while any are, a channel that closes at the queue's next change.
func (q *providerEventQueue) unhandled(target uint64) (pending uint64, changed <-chan struct{}) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.handled >= target {
		return 0, nil
	}
	return target - q.handled, q.waitLocked()
}

// waitHandled waits until every event enqueued before the call has been
// handled, failing when the worker handles none for stall.
func (q *providerEventQueue) waitHandled(stall time.Duration) error {
	target := q.lastEnqueued()
	timer := time.NewTimer(stall)
	defer timer.Stop()
	var last uint64
	for {
		pending, changed := q.unhandled(target)
		if pending == 0 {
			return nil
		}
		if pending != last {
			last = pending
			timer.Reset(stall)
		}
		select {
		case <-changed:
		case <-timer.C:
			return fmt.Errorf("%d provider event(s) for thread %s not handled: none handled for %s", pending, q.threadID, stall)
		}
	}
}

// waitHandledUntil waits until every event enqueued before the call has
// been handled or done closes.
func (q *providerEventQueue) waitHandledUntil(done <-chan struct{}) {
	target := q.lastEnqueued()
	for {
		pending, changed := q.unhandled(target)
		if pending == 0 {
			return
		}
		select {
		case <-changed:
		case <-done:
			return
		}
	}
}

func (q *providerEventQueue) admitsLocked(size int) bool {
	if q.n == 0 && q.bytes == 0 {
		return true
	}
	return q.n < providerEventQueueMaxEvents && q.bytes+size <= providerEventQueueMaxBytes
}

func (q *providerEventQueue) pushLocked(item queuedProviderEvent) {
	if q.n == len(q.ring) {
		grown := make([]queuedProviderEvent, min(max(2*len(q.ring), 16), providerEventQueueMaxEvents))
		for i := range q.n {
			grown[i] = q.ring[(q.head+i)%len(q.ring)]
		}
		q.ring, q.head = grown, 0
	}
	q.ring[(q.head+q.n)%len(q.ring)] = item
	q.n++
	q.bytes += item.size
}

func (q *providerEventQueue) popLocked() (queuedProviderEvent, bool) {
	if q.n == 0 {
		// An idle queue keeps a small ring for the session's steady
		// stream but does not pin the capacity of its largest burst.
		if len(q.ring) > providerEventIdleRing {
			q.ring = nil
		}
		q.head = 0
		return queuedProviderEvent{}, false
	}
	item := q.ring[q.head]
	q.ring[q.head] = queuedProviderEvent{}
	q.head = (q.head + 1) % len(q.ring)
	q.n--
	// Room was freed for a blocked producer.
	q.broadcastLocked()
	return item, true
}

func (q *providerEventQueue) waitLocked() <-chan struct{} {
	if q.changed == nil {
		q.changed = make(chan struct{})
	}
	return q.changed
}

func (q *providerEventQueue) broadcastLocked() {
	if q.changed != nil {
		close(q.changed)
		q.changed = nil
	}
}

// providerEventSize is what an event costs the queue's byte bound: the
// variable-length fields it keeps alive until it is handled.
func providerEventSize(evt provider.ProviderEvent) int {
	return len(evt.Content) + len(evt.Meta) + len(evt.StructuredOutput) + len(evt.Raw)
}

// drainProviderEvents waits for the thread's events already read from its
// provider to be handled, for as long as its worker keeps handling them. A
// stalled worker is logged and the caller moves on: the remaining events
// are still handled in order, and triage drops the ones its session
// emitted once a stop's CleanupThread marks the thread stopped (invariant
// 29) or a replacement start commits the thread to another session.
func (a *App) drainProviderEvents(threadID, reason string) {
	if err := a.providerEvents.drain(threadID); err != nil {
		log.Printf("app: %s: %v", reason, err)
	}
}
