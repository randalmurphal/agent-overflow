package git

import (
	"context"
	"sync"

	"agent-overflow/internal/workgroup"
)

// fetchFlights runs one fetch per repository for every caller waiting on
// it. A caller leaving ends only its own wait; the fetch's context ends
// when its last waiter leaves, so one caller's bound or cancellation never
// ends a fetch another caller still waits for, and a cadence shutting down
// still kills a fetch hanging on a dead network.
type fetchFlights struct {
	mu      sync.Mutex
	flights map[string]*fetchFlight
	// fetches holds each flight's fetch, which outlives the caller that
	// started it.
	fetches workgroup.Group
}

type fetchFlight struct {
	done    chan struct{}
	fetched bool
	err     error
	waiters int
	cancel  context.CancelFunc
}

// do joins key's fetch or starts fn as it. The fetch keeps the starting
// caller's values, not its cancellation.
func (f *fetchFlights) do(ctx context.Context, key string, fn func(context.Context) (bool, error)) (bool, error) {
	return f.doGuarded(ctx, key, nil, fn)
}

// doGuarded joins key's flight or starts fn as a new flight only if admit
// permits it while f.mu is held. admit receives creating=true when a new flight
// worker is being spawned and may return a workerRelease closure held for the
// worker goroutine's entire lifetime (so cancelling all waiters cannot release
// the worker's epoch before publication). Calling admit under f.mu serializes
// flight admission with detachWith.
func (f *fetchFlights) doGuarded(
	ctx context.Context,
	key string,
	admit func(creating bool) (workerRelease func(), ok bool),
	fn func(context.Context) (bool, error),
) (bool, error) {
	f.mu.Lock()
	flight := f.flights[key]
	creating := flight == nil
	var workerRelease func()
	if admit != nil {
		var ok bool
		workerRelease, ok = admit(creating)
		if !ok {
			f.mu.Unlock()
			return false, nil
		}
	}
	if creating {
		runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		flight = &fetchFlight{done: make(chan struct{}), cancel: cancel}
		if f.flights == nil {
			f.flights = make(map[string]*fetchFlight)
		}
		f.flights[key] = flight
		f.fetches.Go(func() {
			fetched, err := func() (bool, error) {
				if workerRelease != nil {
					defer workerRelease()
				}
				return fn(runCtx)
			}()
			cancel()
			f.mu.Lock()
			f.forget(key, flight)
			flight.fetched, flight.err = fetched, err
			f.mu.Unlock()
			close(flight.done)
		})
	}
	flight.waiters++
	f.mu.Unlock()

	select {
	case <-flight.done:
		return flight.fetched, flight.err
	case <-ctx.Done():
		f.mu.Lock()
		flight.waiters--
		if flight.waiters == 0 {
			// Nobody waits: end the fetch, and let the next caller start
			// a fresh one rather than join it.
			flight.cancel()
			f.forget(key, flight)
		}
		f.mu.Unlock()
		return false, ctx.Err()
	}
}

// detachWith removes key's active flight and runs onDetach while f.mu is held,
// serializing flight detachment and epoch advancement against doGuarded.
func (f *fetchFlights) detachWith(key string, onDetach func()) {
	f.mu.Lock()
	delete(f.flights, key)
	if onDetach != nil {
		onDetach()
	}
	f.mu.Unlock()
}

// detachAllWith removes every active flight and runs onDetach while f.mu is
// held, serializing flight detachment and epoch advancement against doGuarded.
func (f *fetchFlights) detachAllWith(onDetach func()) {
	f.mu.Lock()
	clear(f.flights)
	if onDetach != nil {
		onDetach()
	}
	f.mu.Unlock()
}

// forget drops flight from the table if it is still key's. Callers hold mu.
func (f *fetchFlights) forget(key string, flight *fetchFlight) {
	if f.flights[key] == flight {
		delete(f.flights, key)
	}
}
