// Package coalescer deduplicates concurrent context-aware reads per key.
//
// Each shared read runs in its own goroutine with context.WithoutCancel(ctx)
// so one waiter cancelling never aborts peers sharing the same flight. Each
// waiter observes either the finished flight or its own context cancellation.
package coalescer

import (
	"context"
	"sync"
	"sync/atomic"
)

// Flight describes an active shared call.
type Flight struct {
	detached atomic.Bool
}

// Detached reports whether Reset detached this flight before it completed.
// Callers that cache results check !flight.Detached() under their cache mutex
// (matching Reset calling Group.Reset under that same mutex) so an invalidated
// read cannot repopulate a cleared cache.
func (f *Flight) Detached() bool {
	return f.detached.Load()
}

type call[V any] struct {
	Flight
	done chan struct{}
	val  V
	err  error
}

// Group coalesces concurrent calls per key. Its zero value is ready to use.
type Group[K comparable, V any] struct {
	mu      sync.Mutex
	flights map[K]*call[V]
	// onJoin, for tests, is called under mu whenever a caller joins an active flight.
	onJoin func(K)
}

// Do joins an active call for key or starts fn in a detached goroutine
// receiving context.WithoutCancel(ctx). Each caller waits on its own ctx.
// An already-cancelled ctx still starts or joins the detached flight (carrying
// ctx's values) before returning ctx.Err(), so callers can trigger a lookup
// without blocking.
func (g *Group[K, V]) Do(ctx context.Context, key K, fn func(context.Context, *Flight) (V, error)) (V, error) {
	g.mu.Lock()
	c, joined := g.flights[key]
	if joined {
		if g.onJoin != nil {
			g.onJoin(key)
		}
	} else {
		c = &call[V]{done: make(chan struct{})}
		if g.flights == nil {
			g.flights = make(map[K]*call[V])
		}
		g.flights[key] = c
		go g.run(context.WithoutCancel(ctx), key, c, fn)
	}
	g.mu.Unlock()

	select {
	case <-ctx.Done():
		var zero V
		return zero, ctx.Err()
	case <-c.done:
		return c.val, c.err
	}
}

func (g *Group[K, V]) run(ctx context.Context, key K, c *call[V], fn func(context.Context, *Flight) (V, error)) {
	defer func() {
		g.mu.Lock()
		if g.flights[key] == c {
			delete(g.flights, key)
		}
		g.mu.Unlock()
		close(c.done)
	}()
	c.val, c.err = fn(ctx, &c.Flight)
}

// Reset detaches every active call. Detached calls still finish for their
// existing waiters, report Detached() == true, and do not capture callers that
// arrive after Reset.
func (g *Group[K, V]) Reset() {
	g.mu.Lock()
	for _, c := range g.flights {
		c.detached.Store(true)
	}
	clear(g.flights)
	g.mu.Unlock()
}
