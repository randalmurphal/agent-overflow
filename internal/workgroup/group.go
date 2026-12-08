// Package workgroup joins goroutines and synchronous callers that start at
// any time, from any goroutine, and refuses new ones once the owner stops.
//
// Use a Group for work an owner must join before it releases what that work
// uses: shutdown joining an emit, a settlement or a teardown before the store
// closes. Use serialqueue.Queue for jobs that must run one at a time in
// order, coalescer.Group to share one in-flight call per key, and errgroup
// for a fan-out whose result is an error.
package workgroup

import (
	"context"
	"sync"
)

// Group counts members as a sync.WaitGroup does, without its precondition
// that every Add from zero happens before a Wait it might race. A Wait
// returns at the first moment no member runs; a member that starts after
// that moment is counted for the next Wait. Stop refuses every later member,
// so a Wait after Stop joins every member that started.
//
// The Group owns no context: an owner cancels what its members block on
// before it waits for them. Members return no error and the Group recovers
// no panic. A member that calls Wait or Close on its own Group deadlocks,
// as with a sync.WaitGroup; it calls Stop instead.
//
// The zero value is ready. A Group must not be copied after first use.
type Group struct {
	mu      sync.Mutex
	n       int
	waiters int
	closed  bool
	// idle is closed when n next reaches zero. A waiter makes it; the
	// member that ends the count closes and clears it, so a member that
	// starts later belongs to the next one.
	idle chan struct{}
}

// Go runs fn on its own goroutine as a member and reports true, or runs
// nothing and reports false once Stop has been called. A nil fn panics.
func (g *Group) Go(fn func()) bool {
	if fn == nil {
		panic("workgroup: nil func")
	}
	if !g.admit() {
		return false
	}
	go func() {
		defer g.done()
		fn()
	}()
	return true
}

// Enter admits the calling goroutine as a member and returns the func that
// ends its membership, which may be called more than once. It returns
// (nil, false) once Stop has been called.
func (g *Group) Enter() (leave func(), ok bool) {
	if !g.admit() {
		return nil, false
	}
	var once sync.Once
	return func() { once.Do(g.done) }, true
}

// GoEntered runs fn on its own goroutine as a member that entered with
// Enter. The caller must have called Enter successfully; this takes
// ownership of leave, calling it when fn returns. It routes the goroutine
// through the Group without a second admission, for callers that need
// synchronous setup between Enter and the goroutine launch.
func (g *Group) GoEntered(leave func(), fn func()) {
	go func() {
		defer leave()
		fn()
	}()
}

// Stop refuses every later Go and Enter without waiting. It may be called
// more than once.
func (g *Group) Stop() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}

// Wait returns at the first moment no member runs.
func (g *Group) Wait() {
	g.mu.Lock()
	if g.n == 0 {
		g.mu.Unlock()
		return
	}
	idle := g.idleLocked()
	g.mu.Unlock()
	<-idle
	g.leaveWait()
}

// WaitContext is Wait bounded by ctx. It returns nil once no member runs,
// or context.Cause(ctx) if ctx ends first while a member still runs.
func (g *Group) WaitContext(ctx context.Context) error {
	g.mu.Lock()
	if g.n == 0 {
		g.mu.Unlock()
		return nil
	}
	if ctx.Err() != nil {
		g.mu.Unlock()
		return context.Cause(ctx)
	}
	idle := g.idleLocked()
	g.mu.Unlock()
	defer g.leaveWait()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
	}
	select {
	case <-idle:
		return nil
	default:
		return context.Cause(ctx)
	}
}

// Close is Stop followed by Wait.
func (g *Group) Close() {
	g.Stop()
	g.Wait()
}

// Members reports how many members run.
func (g *Group) Members() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.n
}

// Waiting reports whether a Wait, WaitContext or Close is blocked on a
// running member. A test uses it to know that a waiter has committed to the
// count before it lets the members end.
func (g *Group) Waiting() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.waiters > 0
}

func (g *Group) admit() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.n++
	return true
}

func (g *Group) done() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n--
	if g.n == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

// idleLocked registers a waiter and returns the channel closed when the
// running members end. g.mu is held and g.n > 0.
func (g *Group) idleLocked() chan struct{} {
	if g.idle == nil {
		g.idle = make(chan struct{})
	}
	g.waiters++
	return g.idle
}

func (g *Group) leaveWait() {
	g.mu.Lock()
	g.waiters--
	g.mu.Unlock()
}
