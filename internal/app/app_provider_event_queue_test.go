package app

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
)

// waitProviderEvents is the observation point for tests that call a session
// event handler directly: the handler only queues the event, and this returns
// once every event queued for threadID so far has been handled.
func waitProviderEvents(t testing.TB, app *App, threadID string) {
	t.Helper()
	if err := app.providerEvents.drain(threadID); err != nil {
		t.Fatalf("wait for provider events: %v", err)
	}
}

// startedSessionEventHandler is sessionEventHandler for a session the test
// treats as started: it first commits the thread to token in triage, as
// startSessionNow does before it spawns, so triage admits the session's
// frames. Build a retired session's handler with sessionEventHandler.
func startedSessionEventHandler(app *App, threadID, token, providerType string) func(provider.ProviderEvent) {
	if app.triageRouter() != nil {
		app.triageRouter().MarkThreadActive(threadID, token)
	}
	return app.sessionEventHandler(threadID, token, providerType)
}

// seqEvent is a queue test event whose Content carries seq, padded to size
// bytes when size is larger.
func seqEvent(seq, size int) provider.ProviderEvent {
	content := strconv.Itoa(seq)
	if size > len(content) {
		content += strings.Repeat("x", size-len(content))
	}
	return provider.ProviderEvent{Kind: provider.EventTextDelta, Content: content}
}

func eventSeq(evt provider.ProviderEvent) int {
	seq, err := strconv.Atoi(strings.TrimRight(evt.Content, "x"))
	if err != nil {
		return -1
	}
	return seq
}

// seqRecorder records the sequence numbers a queue handled and whether two
// handlers for its thread ever overlapped.
type seqRecorder struct {
	mu      sync.Mutex
	seqs    []int
	active  atomic.Int32
	overlap atomic.Bool
}

func (r *seqRecorder) record(seq int) {
	if r.active.Add(1) != 1 {
		r.overlap.Store(true)
	}
	r.mu.Lock()
	r.seqs = append(r.seqs, seq)
	r.mu.Unlock()
	r.active.Add(-1)
}

func (r *seqRecorder) assertInOrder(t *testing.T, label string, want int) {
	t.Helper()
	if r.overlap.Load() {
		t.Errorf("%s: two handlers ran at once", label)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.seqs) != want {
		t.Fatalf("%s: handled %d events, want %d", label, len(r.seqs), want)
	}
	for i, seq := range r.seqs {
		if seq != i {
			t.Fatalf("%s: event %d handled at position %d", label, seq, i)
		}
	}
}

// queueHasWaiter reports whether a producer or a drain is parked on the
// thread's queue. The queue's change channel exists only while one is
// parked, and nothing closes it while the worker is blocked.
func queueHasWaiter(qs *providerEventQueues, threadID string) bool {
	q := qs.lookup(threadID)
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.changed != nil
}

// awaitQueueWaiter waits until a producer or a drain parks on the thread's
// queue; what fails the test names the waiter it expected.
func awaitQueueWaiter(t *testing.T, qs *providerEventQueues, threadID, waiter string) {
	t.Helper()
	waitfor.Until(t, waiter, func() bool { return queueHasWaiter(qs, threadID) })
}

// enqueueWithin fails the test instead of hanging when an enqueue that must
// be admitted blocks.
func enqueueWithin(t *testing.T, qs *providerEventQueues, threadID string, evt provider.ProviderEvent, handle func(provider.ProviderEvent)) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		qs.enqueue(threadID, evt, handle)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("enqueue of %d bytes blocked below the queue bound", providerEventSize(evt))
	}
}

func TestProviderEventQueueKeepsEachThreadInOrderUnderLoad(t *testing.T) {
	t.Parallel()
	const (
		threads   = 8
		perThread = 5000
	)
	var qs providerEventQueues
	recorders := make([]*seqRecorder, threads)
	// Slow consumers hold their worker at these events until their producer
	// has filled the queue and parked at its bound, so each slow producer
	// blocks and resumes.
	holdAt := []int{0, 2500}
	type hold struct {
		held, released chan struct{}
		release        func()
	}
	holds := make([][]hold, threads)
	var producers sync.WaitGroup
	for i := range threads {
		rec := &seqRecorder{seqs: make([]int, 0, perThread)}
		recorders[i] = rec
		threadID := fmt.Sprintf("thread-load-%d", i)
		slow := i%2 == 1
		if slow {
			for range holdAt {
				h := hold{held: make(chan struct{}), released: make(chan struct{})}
				h.release = sync.OnceFunc(func() { close(h.released) })
				holds[i] = append(holds[i], h)
				t.Cleanup(h.release)
			}
		}
		handle := func(evt provider.ProviderEvent) {
			seq := eventSeq(evt)
			rec.record(seq)
			// Stands in for a session's "disconnected": the queue retires
			// once idle and the next event starts a fresh one, which must
			// neither overlap nor reorder with the old worker.
			if seq%1000 == 999 {
				qs.retireWhenIdle(threadID)
			}
			if k := slices.Index(holdAt, seq); slow && k >= 0 {
				close(holds[i][k].held)
				<-holds[i][k].released
			}
		}
		producers.Add(1)
		go func() {
			defer producers.Done()
			for seq := range perThread {
				qs.enqueue(threadID, seqEvent(seq, 0), handle)
				// Fast threads pause now and then, so their worker runs
				// dry, exits, and is restarted by the next event.
				if !slow && seq%250 == 249 {
					if err := qs.drain(threadID); err != nil {
						t.Errorf("%s: drain: %v", threadID, err)
						return
					}
				}
			}
		}()
	}
	// A failed wait below lets every held worker go and joins the producers
	// before the test ends.
	t.Cleanup(func() {
		for _, threadHolds := range holds {
			for _, h := range threadHolds {
				h.release()
			}
		}
		producers.Wait()
	})
	budget := time.NewTimer(waitfor.Budget(t))
	defer budget.Stop()
	for i, threadHolds := range holds {
		threadID := fmt.Sprintf("thread-load-%d", i)
		for k, h := range threadHolds {
			select {
			case <-h.held:
			case <-budget.C:
				t.Fatalf("%s's worker never reached event %d", threadID, holdAt[k])
			}
			awaitQueueWaiter(t, &qs, threadID, fmt.Sprintf("%s's producer to park at the queue bound behind event %d", threadID, holdAt[k]))
			h.release()
		}
	}
	producers.Wait()
	if err := qs.drainAll(); err != nil {
		t.Fatalf("drainAll: %v", err)
	}
	for i, rec := range recorders {
		rec.assertInOrder(t, fmt.Sprintf("thread-load-%d", i), perThread)
	}
}

func TestProviderEventQueueBlocksProducerAtItsBoundThenResumes(t *testing.T) {
	t.Parallel()
	ones := make([]int, providerEventQueueMaxEvents)
	for i := range ones {
		ones[i] = 1
	}
	cases := []struct {
		name string
		// first is handled until the test releases it; its bytes still
		// count against the bound while it is.
		first    int
		admitted []int
		blocked  int
	}{
		{name: "event count", first: 1, admitted: ones, blocked: 1},
		{name: "content bytes", first: 5 << 20, admitted: []int{3 << 20}, blocked: 1},
		{name: "single event larger than the byte bound", first: providerEventQueueMaxBytes + 1, blocked: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const threadID = "thread-backpressure"
			var qs providerEventQueues
			rec := &seqRecorder{}
			started := make(chan struct{})
			release := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			t.Cleanup(releaseOnce)
			handle := func(evt provider.ProviderEvent) {
				seq := eventSeq(evt)
				rec.record(seq)
				if seq == 0 {
					close(started)
					<-release
				}
			}

			enqueueWithin(t, &qs, threadID, seqEvent(0, tc.first), handle)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("worker never started")
			}
			for i, size := range tc.admitted {
				enqueueWithin(t, &qs, threadID, seqEvent(i+1, size), handle)
			}

			blockedSeq := len(tc.admitted) + 1
			resumed := make(chan struct{})
			go func() {
				qs.enqueue(threadID, seqEvent(blockedSeq, tc.blocked), handle)
				close(resumed)
			}()
			waitfor.Until(t, "the producer to park at the queue bound", func() bool {
				select {
				case <-resumed:
					t.Fatal("producer was admitted past the queue bound")
				default:
				}
				return queueHasWaiter(&qs, threadID)
			})
			select {
			case <-resumed:
				t.Fatal("enqueue returned while the queue was at its bound")
			default:
			}

			releaseOnce()
			select {
			case <-resumed:
			case <-time.After(5 * time.Second):
				t.Fatal("producer did not resume after the worker made room")
			}
			if err := qs.drain(threadID); err != nil {
				t.Fatalf("drain: %v", err)
			}
			rec.assertInOrder(t, tc.name, blockedSeq+1)
		})
	}
}

// A drain whose worker stalls mid-queue abandons only the wait: the events
// it was waiting for are still handled, in order, behind the ones already
// running, and events read after it keep their place.
func TestProviderEventDrainStallLeavesTheQueueIntact(t *testing.T) {
	t.Parallel()
	const threadID = "thread-drain-timeout"
	qs := providerEventQueues{drainStall: 50 * time.Millisecond}
	rec := &seqRecorder{}
	started := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	handle := func(evt provider.ProviderEvent) {
		seq := eventSeq(evt)
		if seq == 0 {
			close(started)
			<-release
		}
		rec.record(seq)
	}
	for seq := range 10 {
		enqueueWithin(t, &qs, threadID, seqEvent(seq, 0), handle)
	}
	<-started

	begin := time.Now()
	err := qs.drain(threadID)
	elapsed := time.Since(begin)
	if err == nil {
		t.Fatal("drain returned nil while the worker was blocked")
	}
	if !strings.Contains(err.Error(), "10 provider event(s) for thread "+threadID) {
		t.Fatalf("drain error = %q, want the pending count and thread", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("drain took %s past its 50ms bound", elapsed)
	}

	for seq := 10; seq < 20; seq++ {
		enqueueWithin(t, &qs, threadID, seqEvent(seq, 0), handle)
	}
	releaseOnce()
	qs.drainStall = 5 * time.Second
	if err := qs.drain(threadID); err != nil {
		t.Fatalf("second drain: %v", err)
	}
	rec.assertInOrder(t, threadID, 20)
}

// A drain waits for the events queued when it began, not for a stream that
// keeps arriving behind them.
func TestProviderEventDrainWaitsOnlyForEventsQueuedBeforeIt(t *testing.T) {
	t.Parallel()
	const threadID = "thread-drain-target"
	var qs providerEventQueues
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	releaseLater := make(chan struct{})
	releaseLaterOnce := sync.OnceFunc(func() { close(releaseLater) })
	t.Cleanup(releaseLaterOnce)
	handle := func(evt provider.ProviderEvent) {
		if eventSeq(evt) == 0 {
			close(firstStarted)
			<-releaseFirst
			return
		}
		<-releaseLater
	}
	enqueueWithin(t, &qs, threadID, seqEvent(0, 0), handle)
	<-firstStarted

	drained := make(chan error, 1)
	go func() { drained <- qs.drain(threadID) }()
	awaitQueueWaiter(t, &qs, threadID, "the drain to wait")
	enqueueWithin(t, &qs, threadID, seqEvent(1, 0), handle)
	close(releaseFirst)
	select {
	case err := <-drained:
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("drain waited for an event queued after it began")
	}
}

// stallCase is a queue whose worker is held by a gated event, with a stall
// being acquired behind it.
type stallCase struct {
	qs       *providerEventQueues
	threadID string
	openGate func()
	stalled  chan error
}

// startStallBehindGate queues a gated event, waits until the worker is
// inside it, and starts acquiring a stall behind it. Its cleanup opens the
// gate and releases a stall still held, before any assertion can fail.
func startStallBehindGate(t *testing.T, qs *providerEventQueues, threadID string) *stallCase {
	t.Helper()
	started := make(chan struct{})
	gate := make(chan struct{})
	c := &stallCase{qs: qs, threadID: threadID, openGate: sync.OnceFunc(func() { close(gate) }), stalled: make(chan error, 1)}
	t.Cleanup(func() {
		c.openGate()
		qs.mu.Lock()
		_, held := qs.stalls[threadID]
		qs.mu.Unlock()
		if held {
			if err := qs.releaseStall(threadID); err != nil {
				t.Error(err)
			}
		}
	})
	enqueueWithin(t, qs, threadID, seqEvent(0, 0), func(provider.ProviderEvent) {
		close(started)
		<-gate
	})
	<-started
	go func() { c.stalled <- qs.stall(threadID) }()
	waitForCondition(t, "the stall is queued behind the gated event", func() bool { return qs.pending(threadID) == 2 })
	return c
}

func (c *stallCase) result(t *testing.T) error {
	t.Helper()
	select {
	case err := <-c.stalled:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("stall did not return")
		return nil
	}
}

// A stall returns once the worker holds it, so the pending count read right
// after it is the stall alone, and it grows only by the events queued behind
// the stall.
func TestProviderEventStallReturnsOnceTheEventsAheadOfItAreHandled(t *testing.T) {
	t.Parallel()
	qs := &providerEventQueues{}
	c := startStallBehindGate(t, qs, "thread-stall-ahead")
	select {
	case err := <-c.stalled:
		t.Fatalf("stall returned (%v) while the event ahead of it was being handled", err)
	case <-time.After(100 * time.Millisecond):
	}
	c.openGate()
	if err := c.result(t); err != nil {
		t.Fatalf("stall: %v", err)
	}
	if got := qs.pending(c.threadID); got != 1 {
		t.Fatalf("pending after the stall = %d, want 1 (the stall alone)", got)
	}
	enqueueWithin(t, qs, c.threadID, seqEvent(1, 0), func(provider.ProviderEvent) {})
	if got := qs.pending(c.threadID); got != 2 {
		t.Fatalf("pending after one event queued behind the stall = %d, want 2", got)
	}
}

// A stall the worker does not reach within its bound fails holding nothing:
// its marker no longer holds the worker, and the next stall is taken.
func TestProviderEventStallThatTimesOutHoldsNothing(t *testing.T) {
	t.Parallel()
	qs := &providerEventQueues{stallAcquire: 50 * time.Millisecond}
	c := startStallBehindGate(t, qs, "thread-stall-timeout")
	err := c.result(t)
	if err == nil || !strings.Contains(err.Error(), "did not reach the stall") {
		t.Fatalf("stall error = %v, want the bound's failure", err)
	}
	c.openGate()
	if err := qs.drain(c.threadID); err != nil {
		t.Fatalf("the timed-out stall still holds the worker: %v", err)
	}
	if err := qs.stall(c.threadID); err != nil {
		t.Fatalf("second stall: %v", err)
	}
	if got := qs.pending(c.threadID); got != 1 {
		t.Fatalf("pending after the second stall = %d, want 1", got)
	}
}

// A release while the stall waits for the worker ends the acquisition with
// an error, and its marker passes when the worker reaches it.
func TestProviderEventStallReleasedDuringAcquisitionHoldsNothing(t *testing.T) {
	t.Parallel()
	qs := &providerEventQueues{}
	c := startStallBehindGate(t, qs, "thread-stall-released")
	if err := qs.releaseStall(c.threadID); err != nil {
		t.Fatalf("release: %v", err)
	}
	err := c.result(t)
	if err == nil || !strings.Contains(err.Error(), "released before the worker reached the stall") {
		t.Fatalf("stall error = %v, want the release's outcome", err)
	}
	c.openGate()
	if err := qs.drain(c.threadID); err != nil {
		t.Fatalf("the released stall still holds the worker: %v", err)
	}
	if got := qs.pending(c.threadID); got != 0 {
		t.Fatalf("pending after the drain = %d, want 0", got)
	}
}

// A marker the worker reaches after its stall was released does not report
// the worker held, however late the acquisition reads the outcome.
func TestProviderEventStallMarkerReachedAfterReleaseReportsNoHold(t *testing.T) {
	t.Parallel()
	qs := &providerEventQueues{}
	const threadID = "thread-stall-late-marker"
	started := make(chan struct{})
	gate := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(openGate)
	enqueueWithin(t, qs, threadID, seqEvent(0, 0), func(provider.ProviderEvent) {
		close(started)
		<-gate
	})
	<-started
	held, _, _, err := qs.beginStall(threadID)
	if err != nil {
		t.Fatalf("beginStall: %v", err)
	}
	if err := qs.releaseStall(threadID); err != nil {
		t.Fatalf("release: %v", err)
	}
	openGate()
	if err := qs.drain(threadID); err != nil {
		t.Fatalf("the released marker still holds the worker: %v", err)
	}
	select {
	case <-held:
		t.Fatal("the marker reported the worker held after its stall was released")
	default:
	}
}

// Retirement is what keeps a thread without a session from holding a queue:
// once the session's "disconnected" is handled and nothing is pending, the
// registry forgets the thread, and a later session starts a fresh queue.
func TestProviderEventQueueRetiresAfterDisconnect(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread := testThread("thread-queue-retire")
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	handler := startedSessionEventHandler(app, thread.ID, "retire-token", string(provider.Claude))
	handler(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: thread.ID, Timestamp: time.Now()})
	waitProviderEvents(t, app, thread.ID)
	if app.providerEvents.lookup(thread.ID) == nil {
		t.Fatal("a live session's queue retired before its disconnect")
	}

	handler(provider.ProviderEvent{Kind: provider.EventSessionStatus, ThreadID: thread.ID, Content: "disconnected", Timestamp: time.Now()})
	waitProviderEvents(t, app, thread.ID)
	waitForCondition(t, "queue retires after disconnect", func() bool {
		return app.providerEvents.lookup(thread.ID) == nil
	})

	var observed atomic.Int32
	unsubscribe := app.subscribeThreadTurnObserver(thread.ID, func(string, provider.ProviderEvent) { observed.Add(1) })
	t.Cleanup(unsubscribe)
	next := startedSessionEventHandler(app, thread.ID, "retire-token-2", string(provider.Claude))
	next(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: thread.ID, Timestamp: time.Now()})
	waitProviderEvents(t, app, thread.ID)
	if observed.Load() != 1 {
		t.Fatalf("event after retirement handled %d times, want 1", observed.Load())
	}
}

// The worker retires its queue after it finds it empty and stops, without
// holding the lock across both. A producer that queues an event in between
// keeps the queue: retiring it would start a second worker for the thread.
func TestProviderEventQueueRetireKeepsAQueueWithWork(t *testing.T) {
	t.Parallel()
	const threadID = "thread-retire-race"
	var qs providerEventQueues
	rec := &seqRecorder{}
	started := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	handle := func(evt provider.ProviderEvent) {
		seq := eventSeq(evt)
		if seq == 0 {
			close(started)
			<-release
		}
		rec.record(seq)
	}
	enqueueWithin(t, &qs, threadID, seqEvent(0, 0), handle)
	<-started
	enqueueWithin(t, &qs, threadID, seqEvent(1, 0), handle)

	q := qs.lookup(threadID)
	q.mu.Lock()
	q.retireWhenIdle = true
	q.mu.Unlock()
	qs.retireIfIdle(q)
	if qs.lookup(threadID) != q || q.retired {
		t.Fatal("a queue with pending events was retired")
	}

	releaseOnce()
	if err := qs.drain(threadID); err != nil {
		t.Fatalf("drain: %v", err)
	}
	rec.assertInOrder(t, threadID, 2)
}

// A producer waiting for room is woken when the worker frees it, and the
// worker can find the queue empty and retire it before the producer runs.
// The producer then queues on the thread's registered queue: an event on
// the retired one would be handled by a worker no drain or later producer
// can see.
func TestProviderEventProducerWokenOnARetiredQueueLooksItsQueueUpAgain(t *testing.T) {
	t.Parallel()
	const threadID = "thread-retired-while-parked"
	var qs providerEventQueues
	// A worker is handling an event that fills the byte bound.
	q := qs.queueFor(threadID)
	q.mu.Lock()
	q.running = true
	q.bytes = providerEventQueueMaxBytes
	q.mu.Unlock()

	handledOn := make(chan *providerEventQueue, 1)
	queued := make(chan struct{})
	go func() {
		qs.enqueue(threadID, seqEvent(0, 0), func(provider.ProviderEvent) { handledOn <- qs.lookup(threadID) })
		close(queued)
	}()
	// The made-up worker ends once: its event is handled, the queue is
	// empty and the session over. No real worker frees that state, so a
	// test that fails before this step still takes it, in cleanup, and
	// wakes the producer.
	workerEnds := sync.OnceFunc(func() {
		q.mu.Lock()
		q.bytes = 0
		q.running = false
		q.retireWhenIdle = true
		q.mu.Unlock()
	})
	wake := func() {
		q.mu.Lock()
		q.broadcastLocked()
		q.mu.Unlock()
	}
	t.Cleanup(func() {
		workerEnds()
		wake()
	})
	awaitQueueWaiter(t, &qs, threadID, "the producer to wait on the full queue")

	// The queue retires before the producer is woken, which is what the
	// producer finds when the worker wins the queue's lock.
	workerEnds()
	qs.retireIfIdle(q)
	if qs.lookup(threadID) != nil {
		t.Fatal("the empty queue of an ended session was not retired")
	}
	wake()

	select {
	case <-queued:
	case <-time.After(5 * time.Second):
		t.Fatal("the producer did not queue its event after the queue retired")
	}
	select {
	case on := <-handledOn:
		if on == nil || on == q {
			t.Fatalf("the event was handled while the thread's registered queue was %p, the retired queue %p", on, q)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the event was not handled")
	}
	q.mu.Lock()
	onRetired := q.enqueued
	q.mu.Unlock()
	if onRetired != 0 {
		t.Fatalf("%d event(s) queued on the retired queue, want none", onRetired)
	}
}

// A handler error is logged with its thread and event kind, and the worker
// goes on to the next event.
func TestProviderEventHandlerErrorIsLoggedAndTheWorkerContinues(t *testing.T) {
	app := newTestAppWithTriage(t)
	thread := testThread("thread-handler-error")
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	logs := testutil.CaptureLogOutput(t)
	var observed []provider.EventKind
	unsubscribe := app.subscribeThreadTurnObserver(thread.ID, func(_ string, evt provider.ProviderEvent) {
		observed = append(observed, evt.Kind)
	})
	t.Cleanup(unsubscribe)

	handler := startedSessionEventHandler(app, thread.ID, "error-token", string(provider.Claude))
	handler(provider.ProviderEvent{Kind: "not-a-kind", ThreadID: thread.ID, Timestamp: time.Now()})
	handler(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: thread.ID, Timestamp: time.Now()})
	waitProviderEvents(t, app, thread.ID)

	if want := "triage: thread " + thread.ID + ": not-a-kind event: "; !strings.Contains(logs.String(), want) {
		t.Fatalf("log = %q, want a line starting %q", logs.String(), want)
	}
	if want := []provider.EventKind{"not-a-kind", provider.EventTurnStart}; !slices.Equal(observed, want) {
		t.Fatalf("handled %v, want %v", observed, want)
	}
}

// Events the provider emitted before a stop were read and must be persisted:
// the stop waits for them before CleanupThread marks the thread stopped,
// after which triage drops whatever reaches it.
func TestStopSessionPersistsEventsReadBeforeTheStop(t *testing.T) {
	t.Parallel()
	app := newTestAppWithTriage(t)
	thread := testThread("thread-stop-drain")
	thread.Provider = string(provider.Claude)
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	started := make(chan struct{})
	var startedOnce sync.Once
	unsubscribe := app.subscribeThreadTurnObserver(thread.ID, func(_ string, evt provider.ProviderEvent) {
		if evt.Content == "first" {
			startedOnce.Do(func() { close(started) })
			<-release
		}
	})
	t.Cleanup(unsubscribe)

	handler := startedSessionEventHandler(app, thread.ID, "stop-drain-token", string(provider.Claude))
	for _, summary := range []string{"first", "second"} {
		handler(provider.ProviderEvent{
			Kind:      provider.EventError,
			ThreadID:  thread.ID,
			Content:   summary,
			Meta:      json.RawMessage(`{"fatal":false}`),
			Timestamp: time.Now(),
		})
	}
	<-started

	stopped := make(chan error, 1)
	go func() { stopped <- app.StopSession(thread.ID) }()
	// Release the worker once the stop is waiting on it, so the stop's own
	// drain is what orders "second" ahead of CleanupThread.
	awaitQueueWaiter(t, &app.providerEvents, thread.ID, "the stop to wait on the worker")
	releaseOnce()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("StopSession() error = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("StopSession did not return")
	}

	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems() error = %v", err)
	}
	var summaries []string
	for _, item := range items {
		summaries = append(summaries, item.Summary)
	}
	for _, want := range []string{"first", "second"} {
		if !slices.Contains(summaries, want) {
			t.Fatalf("items = %q, want %q persisted before the stop", summaries, want)
		}
	}
}

// A stop whose drain stalls logs it and still completes.
func TestStopSessionLogsADrainThatStalls(t *testing.T) {
	app := newTestAppWithTriage(t)
	app.providerEvents.drainStall = 50 * time.Millisecond
	thread := testThread("thread-stop-drain-bound")
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	logs := testutil.CaptureLogOutput(t)
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	started := make(chan struct{})
	unsubscribe := app.subscribeThreadTurnObserver(thread.ID, func(string, provider.ProviderEvent) {
		close(started)
		<-release
	})
	t.Cleanup(func() {
		releaseOnce()
		waitProviderEvents(t, app, thread.ID)
		unsubscribe()
	})

	startedSessionEventHandler(app, thread.ID, "bound-token", string(provider.Claude))(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: thread.ID, Timestamp: time.Now(),
	})
	<-started

	stopped := make(chan error, 1)
	go func() { stopped <- app.StopSession(thread.ID) }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("StopSession() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StopSession waited past its drain bound")
	}
	want := "app: stop session: 1 provider event(s) for thread " + thread.ID + " not handled: none handled for 50ms"
	if !strings.Contains(logs.String(), want) {
		t.Fatalf("log = %q, want %q", logs.String(), want)
	}
}

// Shutdown handles every event already read before it closes the store.
func TestShutdownHandlesProviderEventsAlreadyRead(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	const (
		threadID = "thread-shutdown-drain"
		events   = 10
	)
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	var handled atomic.Int32
	unsubscribe := app.subscribeThreadTurnObserver(threadID, func(_ string, evt provider.ProviderEvent) {
		if evt.Content == "0" {
			<-release
		}
		handled.Add(1)
	})
	t.Cleanup(unsubscribe)
	handler := startedSessionEventHandler(app, threadID, "shutdown-drain-token", string(provider.Claude))
	for i := range events {
		handler(provider.ProviderEvent{Kind: provider.EventNotification, ThreadID: threadID, Content: strconv.Itoa(i)})
	}

	atDrain, atClose := int32(-1), int32(-1)
	var drainErr error
	sessionsClosed := make(chan struct{})
	app.shutdownStepFn = func(step string, err error) {
		switch step {
		case "close provider sessions":
			close(sessionsClosed)
		case "drain provider events":
			atDrain, drainErr = handled.Load(), err
		case "close store":
			atClose = handled.Load()
		}
	}
	shutdown := make(chan error, 1)
	go func() { shutdown <- app.ServiceShutdown() }()
	// Let the worker go once shutdown is waiting on it, so the drain step
	// is what holds the store open.
	<-sessionsClosed
	awaitQueueWaiter(t, &app.providerEvents, threadID, "shutdown to wait on the worker")
	releaseOnce()
	if err := <-shutdown; err != nil {
		t.Fatalf("ServiceShutdown() error = %v", err)
	}
	if drainErr != nil {
		t.Fatalf("drain provider events: %v", drainErr)
	}
	if atDrain != events || atClose != events {
		t.Fatalf("handled %d events at the drain step and %d at store close, want %d at both", atDrain, atClose, events)
	}
}

// A shutdown whose drain stalls reports it in its error, which the
// process logs, and still closes the store.
func TestShutdownReportsADrainThatStalls(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.providerEvents.drainStall = 50 * time.Millisecond
	const threadID = "thread-shutdown-drain-bound"
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	started := make(chan struct{})
	finished := make(chan struct{})
	unsubscribe := app.subscribeThreadTurnObserver(threadID, func(string, provider.ProviderEvent) {
		close(started)
		<-release
		close(finished)
	})
	t.Cleanup(func() {
		releaseOnce()
		<-finished
		unsubscribe()
	})
	startedSessionEventHandler(app, threadID, "bound-token", string(provider.Claude))(provider.ProviderEvent{
		Kind: provider.EventNotification, ThreadID: threadID,
	})
	<-started

	var closedStore bool
	app.shutdownStepFn = func(step string, _ error) {
		if step == "close store" {
			closedStore = true
		}
	}
	err := app.ServiceShutdown()
	if err == nil || !strings.Contains(err.Error(), "drain provider events") || !strings.Contains(err.Error(), threadID) {
		t.Fatalf("ServiceShutdown() error = %v, want the drain step naming %s", err, threadID)
	}
	if !closedStore {
		t.Fatal("shutdown stopped at the drain instead of finishing")
	}
}

// Closing a session leaves its final events (its own "disconnected" among
// them) queued; the close handles them before returning, so a stop or a
// replacement start never races the old session's teardown.
func TestStopSessionHandlesTheSessionsFinalEvents(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread := testThread("thread-final-events")
	thread.Provider = string(provider.Claude)
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	initSeen := make(chan struct{})
	var initOnce sync.Once
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	var disconnectHandled atomic.Bool
	unsubscribe := app.subscribeThreadTurnObserver(thread.ID, func(_ string, evt provider.ProviderEvent) {
		switch {
		case evt.Kind == provider.EventInit:
			initOnce.Do(func() { close(initSeen) })
		case evt.Kind == provider.EventSessionStatus && evt.Content == "disconnected":
			<-release
			disconnectHandled.Store(true)
		}
	})
	t.Cleanup(unsubscribe)

	const token = "final-events-token"
	sess, err := claude.NewSession(
		context.Background(),
		thread.ID,
		claude.Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Retention: claude.UserHomeRetention(0), Binary: writeSilentClaudeBinary(t), WorkDir: thread.WorkspacePath},
		startedSessionEventHandler(app, thread.ID, token, string(provider.Claude)),
	)
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: token, Claude: sess})
	select {
	case <-initSeen:
	case <-time.After(10 * time.Second):
		t.Fatal("init never reached the event handler")
	}
	waitProviderEvents(t, app, thread.ID)

	stopped := make(chan error, 1)
	go func() { stopped <- app.StopSession(thread.ID) }()
	awaitQueueWaiter(t, &app.providerEvents, thread.ID, "StopSession to wait for the session's final events")
	select {
	case <-stopped:
		t.Fatal("StopSession returned before its session's disconnect was handled")
	default:
	}
	releaseOnce()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("StopSession() error = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("StopSession did not return")
	}
	if !disconnectHandled.Load() {
		t.Fatal("StopSession returned before its session's disconnect was handled")
	}
}

// Codex reports its thread in an EventInit emitted before NewSession returns.
// The start handles it before returning, so a caller acting on the started
// session (a send, a fork reading the session ref) finds it handled.
func TestCodexStartHandlesItsInitBeforeReturning(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread := testThread("codex-start-init")
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	app.ensureTriageRouter()
	codexBinary := writeThreadCostCodex(t, `{"jsonrpc":"2.0","id":%s,"result":{}}`, filepath.Join(t.TempDir(), "usage-read.jsonl"))
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": codexBinary}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	var initHandled atomic.Bool
	unsubscribe := app.subscribeThreadTurnObserver(thread.ID, func(_ string, evt provider.ProviderEvent) {
		if evt.Kind == provider.EventInit {
			<-release
			initHandled.Store(true)
		}
	})
	t.Cleanup(func() {
		releaseOnce()
		app.codexThreadService().Close()
		if err := app.StopSession(thread.ID); err != nil {
			t.Errorf("StopSession() error = %v", err)
		}
		unsubscribe()
	})

	type startResult struct {
		err         error
		initHandled bool
	}
	started := make(chan startResult, 1)
	go func() {
		err := app.startSessionTakingLock(context.Background(), thread.ID)
		started <- startResult{err: err, initHandled: initHandled.Load()}
	}()
	awaitQueueWaiter(t, &app.providerEvents, thread.ID, "StartSession to wait for the events its provider emitted while starting")
	select {
	case result := <-started:
		t.Fatalf("StartSession returned (err=%v) before its init was handled", result.err)
	default:
	}
	releaseOnce()
	var result startResult
	select {
	case result = <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("StartSession did not return")
	}
	if result.err != nil {
		t.Fatalf("StartSession() error = %v", result.err)
	}
	if !result.initHandled {
		t.Fatal("StartSession returned before its init was handled")
	}
	row, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("GetThread() error = %v", err)
	}
	if row.SessionRef != threadCostProviderThread {
		t.Fatalf("SessionRef = %q when StartSession returned, want %q", row.SessionRef, threadCostProviderThread)
	}
}

// A Claude read loop answers control traffic itself. With event handling
// on the thread's worker, a handler blocked on one event does not hold the
// control_response that Interrupt waits for.
func TestClaudeInterruptAnswersWhileEventHandlingIsBlocked(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread := testThread("thread-blocked-handler-interrupt")
	thread.Provider = string(provider.Claude)
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	blocked := make(chan struct{})
	var blockedOnce sync.Once
	unsubscribe := app.subscribeThreadTurnObserver(thread.ID, func(_ string, evt provider.ProviderEvent) {
		if evt.Kind != provider.EventInit {
			return
		}
		blockedOnce.Do(func() { close(blocked) })
		<-release
	})
	t.Cleanup(unsubscribe)

	sess, err := claude.NewSession(
		context.Background(),
		thread.ID,
		claude.Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Retention: claude.UserHomeRetention(0), Binary: writeSilentClaudeBinary(t), WorkDir: thread.WorkspacePath},
		startedSessionEventHandler(app, thread.ID, "blocked-handler-token", string(provider.Claude)),
	)
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}
	t.Cleanup(func() {
		releaseOnce()
		if err := sess.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		waitProviderEvents(t, app, thread.ID)
	})
	select {
	case <-blocked:
	case <-time.After(10 * time.Second):
		t.Fatal("init never reached the event handler")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	begin := time.Now()
	err = sess.Interrupt(ctx)
	elapsed := time.Since(begin)
	if err != nil {
		t.Fatalf("Interrupt() error = %v after %s: its control_response waited behind the blocked handler", err, elapsed)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("Interrupt() took %s, want tens of milliseconds", elapsed)
	}
	t.Logf("Interrupt answered in %s with the event handler blocked", elapsed)
}
