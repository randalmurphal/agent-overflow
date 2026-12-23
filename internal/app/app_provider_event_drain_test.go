package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/provider"
)

// A drain waits for the whole backlog while its worker keeps handling it
// (providerEventDrainStall): a Stop of many agents reads a kill frame for
// each agent and shell, and a drain that gave up on the clock would leave
// the rest for CleanupThread to drop.

const (
	drainTestStall   = 80 * time.Millisecond
	drainTestEvents  = 12
	drainTestHandler = drainTestStall / 4
)

func slowHandler(rec *seqRecorder) func(provider.ProviderEvent) {
	return func(evt provider.ProviderEvent) {
		time.Sleep(drainTestHandler)
		rec.record(eventSeq(evt))
	}
}

// The drain tests run on synctest's clock: the handlers' sleeps and the
// stall bound are both virtual, so a starved host cannot stretch a 20ms
// handler past the 80ms bound.
func TestProviderEventDrainWaitsForABacklogThatKeepsMoving(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const threadID = "thread-drain-backlog"
		qs := providerEventQueues{drainStall: drainTestStall}
		rec := &seqRecorder{}
		for seq := range drainTestEvents {
			enqueueWithin(t, &qs, threadID, seqEvent(seq, 0), slowHandler(rec))
		}
		start := time.Now()
		if err := qs.drain(threadID); err != nil {
			t.Fatalf("drain after %s: %v", time.Since(start), err)
		}
		if elapsed := time.Since(start); elapsed < 2*drainTestStall {
			t.Fatalf("the backlog drained in %s; the case needs one longer than the stall bound", elapsed)
		}
		rec.assertInOrder(t, threadID, drainTestEvents)
	})
}

func TestProviderEventDrainAllWaitsForEveryBacklogThatKeepsMoving(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		qs := providerEventQueues{drainStall: drainTestStall}
		recs := map[string]*seqRecorder{}
		for n := range 3 {
			threadID := fmt.Sprintf("thread-drain-all-%d", n)
			recs[threadID] = &seqRecorder{}
			for seq := range drainTestEvents {
				enqueueWithin(t, &qs, threadID, seqEvent(seq, 0), slowHandler(recs[threadID]))
			}
		}
		if err := qs.drainAll(); err != nil {
			t.Fatalf("drainAll: %v", err)
		}
		for threadID, rec := range recs {
			rec.assertInOrder(t, threadID, drainTestEvents)
		}
	})
}

// holdProviderEvent queues an event of threadID whose handler blocks until
// release, as one slow write does, and returns once the worker holds it.
func holdProviderEvent(qs *providerEventQueues, threadID string) (release func()) {
	held, let := make(chan struct{}), make(chan struct{})
	qs.enqueue(threadID, provider.ProviderEvent{}, func(provider.ProviderEvent) {
		close(held)
		<-let
	})
	<-held
	return sync.OnceFunc(func() { close(let) })
}

// One event held past the stall bound ends a stop's drain and the
// shutdown's, each at the bound, and leaves a live call's wait going until
// the event is handled. That wait is for the events queued before it, not
// for one queued behind them.
func TestOneSlowEventEndsAStopsDrainAndNotALiveCalls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const threadID = "thread-drain-slow-event"
		var qs providerEventQueues
		release := holdProviderEvent(&qs, threadID)
		defer release()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		live := make(chan error, 1)
		go func() { live <- qs.drainContext(ctx, threadID) }()
		synctest.Wait()
		releaseLater := make(chan struct{})
		defer close(releaseLater)
		qs.enqueue(threadID, provider.ProviderEvent{}, func(provider.ProviderEvent) { <-releaseLater })

		for name, drain := range map[string]func() error{
			"a stop's drain":       func() error { return qs.drain(threadID) },
			"the shutdown's drain": qs.drainAll,
		} {
			start := time.Now()
			if err := drain(); err == nil {
				t.Fatalf("%s returned nil while the worker was held", name)
			}
			if elapsed := time.Since(start); elapsed != providerEventDrainStall {
				t.Fatalf("%s gave up after %s, want %s", name, elapsed, providerEventDrainStall)
			}
		}
		synctest.Wait()
		select {
		case err := <-live:
			t.Fatalf("the live wait ended while the worker was held: %v", err)
		default:
		}
		release()
		synctest.Wait()
		select {
		case err := <-live:
			if err != nil {
				t.Fatalf("the live wait: %v", err)
			}
		default:
			t.Fatal("the live wait went on for an event queued after it began")
		}
	})
}

// A live call's wait ends with its context while an event is held, and
// says which end it was.
func TestALiveDrainEndsWithItsContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const threadID = "thread-drain-context"
		var qs providerEventQueues
		release := holdProviderEvent(&qs, threadID)
		defer release()

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		start := time.Now()
		if err := qs.drainContext(ctx, threadID); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Minute {
			t.Fatalf("at its deadline: %v after %s", err, time.Since(start))
		}

		left := errors.New("the caller left")
		ctx, end := context.WithCancelCause(t.Context())
		defer end(nil)
		live := make(chan error, 1)
		go func() { live <- qs.drainContext(ctx, threadID) }()
		synctest.Wait()
		end(left)
		if err := <-live; !errors.Is(err, left) {
			t.Fatalf("ended with a cause: %v, want %v", err, left)
		}
	})
}

// A context that has ended ends the call though nothing is left to wait
// for: with no queue, and with an idle one.
func TestALiveDrainReportsAnEndedContextWithNothingToWaitFor(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const threadID = "thread-drain-ended"
		var qs providerEventQueues
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := qs.drainContext(ctx, threadID); !errors.Is(err, context.Canceled) {
			t.Fatalf("no queue: %v", err)
		}
		holdProviderEvent(&qs, threadID)()
		if err := qs.drain(threadID); err != nil {
			t.Fatal(err)
		}
		if err := qs.drainContext(ctx, threadID); !errors.Is(err, context.Canceled) {
			t.Fatalf("an idle queue: %v", err)
		}
	})
}

// A context that can never end is refused, with an event held and with
// nothing queued: it would leave the wait unbounded.
func TestALiveDrainRefusesAContextThatCannotEnd(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const threadID = "thread-drain-endless"
		var qs providerEventQueues
		endless := context.WithoutCancel(t.Context())
		if err := qs.drainContext(endless, threadID); err == nil {
			t.Fatal("no queue: the wait was taken")
		}
		release := holdProviderEvent(&qs, threadID)
		defer release()
		refused := make(chan error, 1)
		go func() { refused <- qs.drainContext(endless, threadID) }()
		synctest.Wait()
		select {
		case err := <-refused:
			if err == nil {
				t.Fatal("a held event: the wait was taken")
			}
		default:
			t.Fatal("a held event: the wait went on")
		}
	})
}
