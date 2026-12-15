package sessionruntime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/waitfor"
)

type fakeConn struct {
	pid      int
	done     chan struct{}
	doneOnce sync.Once
	closed   atomic.Bool
	closeErr error
}

func newFakeConn(pid int) *fakeConn {
	return &fakeConn{
		pid:  pid,
		done: make(chan struct{}),
	}
}

func (c *fakeConn) PID() int                { return c.pid }
func (c *fakeConn) Done() <-chan struct{}   { return c.done }
func (c *fakeConn) Exited() <-chan struct{} { return c.done }
func (c *fakeConn) Close() error {
	c.closed.Store(true)
	c.doneOnce.Do(func() {
		close(c.done)
	})
	return c.closeErr
}

func (c *fakeConn) crash() {
	c.doneOnce.Do(func() {
		close(c.done)
	})
}

func TestConnPoolSingleFlightsAndReuses(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()

	var dials atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	dial := func(context.Context) (provider.Connection, error) {
		n := dials.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-gate
		return newFakeConn(int(100 + n)), nil
	}

	var wg sync.WaitGroup
	conns := make([]provider.Connection, 4)
	releases := make([]func(), 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			conns[idx], releases[idx], errs[idx] = pool.Acquire(context.Background(), "codex:key1", time.Minute, dial)
		}(i)
	}
	<-started
	close(gate)
	wg.Wait()

	if dials.Load() != 1 {
		t.Fatalf("dials = %d, want 1", dials.Load())
	}
	for i := range 4 {
		if errs[i] != nil {
			t.Fatalf("acquire %d failed: %v", i, errs[i])
		}
		if conns[i] != conns[0] {
			t.Fatalf("acquire %d got different connection", i)
		}
	}

	// Release all 4 references; idle grace keeps the connection open.
	fc := conns[0].(*fakeConn)
	for _, rel := range releases {
		rel()
	}
	if fc.closed.Load() {
		t.Fatal("connection closed immediately despite positive idle grace")
	}

	// Re-acquire before grace expires reuses the same connection.
	reused, rel2, err := pool.Acquire(context.Background(), "codex:key1", time.Minute, dial)
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	if reused != conns[0] {
		t.Fatal("expected cached connection reuse")
	}
	rel2()

	if err := pool.CloseAll(); err != nil {
		t.Fatalf("CloseAll: %v", err)
	}
	if !fc.closed.Load() {
		t.Fatal("CloseAll did not close active connection")
	}
}

func TestConnPoolIdleGraceExpires(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()

	fc := newFakeConn(200)
	_, rel, err := pool.Acquire(context.Background(), "agy:k", 25*time.Millisecond, func(context.Context) (provider.Connection, error) {
		return fc, nil
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	rel()

	select {
	case <-fc.Done():
	case <-time.After(time.Second):
		t.Fatal("idle connection did not close after grace")
	}
	if pool.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d, want 0", pool.ActiveCount())
	}
}

func TestConnPoolEvictsCrashedConnection(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()

	first := newFakeConn(301)
	second := newFakeConn(302)
	var dials atomic.Int32
	dial := func(context.Context) (provider.Connection, error) {
		if dials.Add(1) == 1 {
			return first, nil
		}
		return second, nil
	}

	c1, rel1, err := pool.Acquire(context.Background(), "codex:k", time.Minute, dial)
	if err != nil || c1 != first {
		t.Fatalf("first acquire = %v/%v", c1, err)
	}
	first.crash()
	rel1()

	c2, rel2, err := pool.Acquire(context.Background(), "codex:k", time.Minute, dial)
	if err != nil || c2 != second {
		t.Fatalf("second acquire after crash = %v/%v, want second", c2, err)
	}
	rel2()
	_ = pool.CloseAll()
}

func TestConnPoolDrainWhileBusyClosesOnLastRelease(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()

	first := newFakeConn(401)
	second := newFakeConn(402)
	var dials atomic.Int32
	dial := func(context.Context) (provider.Connection, error) {
		if dials.Add(1) == 1 {
			return first, nil
		}
		return second, nil
	}

	_, rel1, err := pool.Acquire(context.Background(), "codex:acct", time.Minute, dial)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	pool.DrainPrefix("codex:")

	// Busy connection stays alive while referenced, but a new acquire dials a replacement.
	if first.closed.Load() {
		t.Fatal("draining connection closed while still referenced")
	}
	c2, rel2, err := pool.Acquire(context.Background(), "codex:acct", time.Minute, dial)
	if err != nil || c2 != second {
		t.Fatalf("acquire after drain = %v/%v, want second", c2, err)
	}

	// Releasing last reference on drained connection closes it immediately despite idle grace.
	rel1()
	if !first.closed.Load() {
		t.Fatal("drained connection did not close on last release")
	}
	rel2()
	_ = pool.CloseAll()
}

func TestConnPoolBorrowPreventsIdleClose(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()

	fc := newFakeConn(501)
	_, rel, err := pool.Acquire(context.Background(), "codex:k", 30*time.Millisecond, func(context.Context) (provider.Connection, error) {
		return fc, nil
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	borrowed, unborrow, ok := pool.Borrow("codex:k")
	if !ok || borrowed != fc {
		t.Fatalf("borrow = %v/%v, want fc/true", borrowed, ok)
	}
	rel()
	// The borrow holds the last reference, so no idle timer is armed and
	// nothing can close the connection until it is returned.
	pool.mu.Lock()
	pc := pool.active["codex:k"]
	refs, armed := pc.refs, pc.idleTimer != nil
	pool.mu.Unlock()
	if refs != 1 || armed || fc.closed.Load() {
		t.Fatalf("borrowed connection: refs=%d idle timer armed=%t closed=%t, want 1/false/false", refs, armed, fc.closed.Load())
	}
	unborrow()
	select {
	case <-fc.Done():
	case <-time.After(time.Second):
		t.Fatal("connection did not close after unborrow and idle grace")
	}
}

func TestConnPoolResetAllowsFutureAcquires(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()

	first := newFakeConn(601)
	_, rel1, err := pool.Acquire(context.Background(), "codex:k", time.Minute, func(context.Context) (provider.Connection, error) {
		return first, nil
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	rel1()

	if err := pool.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if !first.closed.Load() {
		t.Fatal("Reset did not close pooled connection")
	}

	second := newFakeConn(602)
	got, rel2, err := pool.Acquire(context.Background(), "codex:k", 0, func(context.Context) (provider.Connection, error) {
		return second, nil
	})
	if err != nil || got != second {
		t.Fatalf("acquire after Reset = %v/%v", got, err)
	}
	rel2()
	if !second.closed.Load() {
		t.Fatal("zero-grace connection did not close on release")
	}

	if err := pool.CloseAll(); err != nil {
		t.Fatalf("CloseAll: %v", err)
	}
	if _, _, err := pool.Acquire(context.Background(), "codex:k", 0, func(context.Context) (provider.Connection, error) {
		return newFakeConn(603), nil
	}); !errors.Is(err, ErrConnPoolClosed) {
		t.Fatalf("Acquire after CloseAll err = %v, want ErrConnPoolClosed", err)
	}
}

type reentrantCloseConn struct {
	pid     int
	done    chan struct{}
	onClose func()
}

func (c *reentrantCloseConn) PID() int                { return c.pid }
func (c *reentrantCloseConn) Done() <-chan struct{}   { return c.done }
func (c *reentrantCloseConn) Exited() <-chan struct{} { return c.done }
func (c *reentrantCloseConn) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	close(c.done)
	return nil
}

func TestConnPoolCloseAllDoesNotDeadlockOnReentrantRelease(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()

	rc := &reentrantCloseConn{pid: 701, done: make(chan struct{})}
	_, rel, err := pool.Acquire(context.Background(), "codex:reentrant", time.Minute, func(context.Context) (provider.Connection, error) {
		return rc, nil
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	// Simulate conn.Close triggering session teardown that releases its pool
	// ref synchronously before Close returns.
	rc.onClose = rel

	done := make(chan error, 1)
	go func() { done <- pool.CloseAll() }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("CloseAll: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CloseAll deadlocked on re-entrant release")
	}
}

func TestConnPoolSingleFlightCancelDoesNotPoisonSiblingWaiter(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()
	started := make(chan struct{})
	releaseDial := make(chan struct{})
	fc := newFakeConn(801)

	ctxA, cancelA := context.WithCancel(context.Background())
	errChA := make(chan error, 1)
	go func() {
		_, _, err := pool.Acquire(ctxA, "agy:sf", time.Minute, func(dialCtx context.Context) (provider.Connection, error) {
			close(started)
			select {
			case <-releaseDial:
				return fc, nil
			case <-dialCtx.Done():
				return nil, dialCtx.Err()
			}
		})
		errChA <- err
	}()
	<-started

	type resB struct {
		conn provider.Connection
		rel  func()
		err  error
	}
	chB := make(chan resB, 1)
	go func() {
		c, rel, err := pool.Acquire(context.Background(), "agy:sf", time.Minute, func(context.Context) (provider.Connection, error) {
			t.Error("sibling should join in-flight dial, not start a second dial")
			return nil, errors.New("unexpected")
		})
		chB <- resB{c, rel, err}
	}()
	waitfor.Within(t, 5*time.Second, "caller B to join the in-flight dial", func() bool {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		lead := pool.dialing["agy:sf"]
		return lead != nil && len(lead.waiters) == 2
	})

	// Cancelling caller A must fail A without cancelling B's shared dial.
	cancelA()
	if err := <-errChA; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller A err = %v, want context.Canceled", err)
	}
	close(releaseDial)
	b := <-chB
	if b.err != nil || b.conn != fc {
		t.Fatalf("caller B = (%v, %v), want (fc, nil)", b.conn, b.err)
	}
	b.rel()
	_ = pool.CloseAll()
}

func TestConnPoolWatchDeadClosesIdleConnHandle(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()
	fc := newFakeConn(802)
	_, rel, err := pool.Acquire(context.Background(), "agy:dead-idle", time.Minute, func(context.Context) (provider.Connection, error) {
		return fc, nil
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	rel() // idle in pool
	fc.crash()
	waitfor.Within(t, 2*time.Second, "watchDead to close the crashed idle connection", fc.closed.Load)
}

func TestConnPoolDrainPrefixMarksInFlightDialStale(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()
	started := make(chan struct{})
	releaseFirst := make(chan struct{})
	staleConn := newFakeConn(803)
	freshConn := newFakeConn(804)
	var dials atomic.Int32

	resCh := make(chan provider.Connection, 1)
	relCh := make(chan func(), 1)
	go func() {
		c, rel, err := pool.Acquire(context.Background(), "agy|k", time.Minute, func(context.Context) (provider.Connection, error) {
			if dials.Add(1) == 1 {
				close(started)
				<-releaseFirst
				return staleConn, nil
			}
			return freshConn, nil
		})
		if err != nil {
			t.Errorf("Acquire: %v", err)
		}
		resCh <- c
		relCh <- rel
	}()
	<-started
	pool.DrainPrefix("agy|")
	close(releaseFirst)

	got := <-resCh
	rel := <-relCh
	if got != freshConn {
		t.Fatalf("got conn %v, want freshConn after DrainPrefix invalidated in-flight dial", got)
	}
	if !staleConn.closed.Load() {
		t.Fatal("stale in-flight connection was not closed")
	}
	rel()
	_ = pool.CloseAll()
}

func TestConnPoolLastWaiterCancelAllowsImmediateFreshDial(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()
	dial1Started := make(chan struct{})
	dial1Release := make(chan struct{})
	freshConn := newFakeConn(901)
	var dials atomic.Int32

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, _, err := pool.Acquire(ctx1, "agy|cancel", time.Minute, func(dialCtx context.Context) (provider.Connection, error) {
			if dials.Add(1) == 1 {
				close(dial1Started)
				<-dialCtx.Done()
				// Block unwinding briefly to simulate a slow cleanup after cancel.
				<-dial1Release
				return nil, dialCtx.Err()
			}
			return freshConn, nil
		})
		err1Ch <- err
	}()

	<-dial1Started
	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("first Acquire err = %v, want context.Canceled", err)
	}

	// While dial 1 is still unwinding, a fresh caller with a live context MUST
	// start dial 2 and succeed rather than joining the canceled dial.
	got, rel, err := pool.Acquire(context.Background(), "agy|cancel", time.Minute, func(context.Context) (provider.Connection, error) {
		dials.Add(1)
		return freshConn, nil
	})
	close(dial1Release)
	if err != nil {
		t.Fatalf("second Acquire err = %v, want nil", err)
	}
	if got != freshConn {
		t.Fatalf("got conn %v, want freshConn", got)
	}
	rel()
	_ = pool.CloseAll()
}

func TestConnPoolDialPanicRecoveredAsError(t *testing.T) {
	t.Parallel()
	pool := NewConnPool()
	_, _, err := pool.Acquire(context.Background(), "agy|panic", 0, func(context.Context) (provider.Connection, error) {
		panic("boom")
	})
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("Acquire panic err = %v, want recovered panic error", err)
	}
	_ = pool.CloseAll()
}
