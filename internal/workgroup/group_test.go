package workgroup

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const deadline = 10 * time.Second

// awaitWaiting yields until a waiter is blocked on g's running members.
func awaitWaiting(t *testing.T, g *Group) {
	t.Helper()
	for end := time.Now().Add(deadline); !g.Waiting(); runtime.Gosched() {
		if time.Now().After(end) {
			t.Fatal("no waiter blocked on the group")
		}
	}
}

func receive(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(deadline):
		t.Fatal(what)
	}
}

// Work may start as the last member ends while a Wait is blocked: an emit,
// a settlement or a provider event starts work from its own goroutine
// whenever it happens. The Wait returns at the moment the count reached
// zero, and the new member is counted for the next one. With one P the
// waiter cannot run between the end and the start, which is the order a
// sync.WaitGroup panics on ("WaitGroup is reused before previous Wait has
// returned"). Serial: it sets GOMAXPROCS.
func TestWorkMayStartAsAWaitReturns(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	var g Group
	leave, _ := g.Enter()
	waited := make(chan struct{})
	go func() {
		g.Wait()
		close(waited)
	}()
	awaitWaiting(t, &g)
	select {
	case <-waited:
		t.Fatal("Wait returned with a member running")
	default:
	}

	leave()
	leave, _ = g.Enter()
	receive(t, waited, "Wait did not return at the moment the count reached zero")

	again := make(chan struct{})
	go func() {
		g.Wait()
		close(again)
	}()
	awaitWaiting(t, &g)
	leave()
	receive(t, again, "Wait did not return once the member that started during the last one ended")
	if g.Waiting() {
		t.Fatal("a returned Wait is still counted as waiting")
	}
	g.Wait()
}

// Close waits for the members running and refuses every later one.
func TestCloseJoinsAndRefuses(t *testing.T) {
	t.Parallel()
	var g Group
	release := make(chan struct{})
	if !g.Go(func() { <-release }) {
		t.Fatal("Go refused before Close")
	}
	closed := make(chan struct{})
	go func() {
		g.Close()
		close(closed)
	}()
	awaitWaiting(t, &g)
	select {
	case <-closed:
		t.Fatal("Close returned with a member running")
	default:
	}
	close(release)
	receive(t, closed, "Close did not return once the member ended")
	ran := false
	if g.Go(func() { ran = true }) || ran {
		t.Fatal("Go ran a member after Close")
	}
	if leave, ok := g.Enter(); ok || leave != nil {
		t.Fatal("Enter admitted a member after Close")
	}
	if g.Members() != 0 {
		t.Fatalf("%d members after Close", g.Members())
	}
	g.Close()
}

// Members started from many goroutines while Close runs either finish
// before Close returns or never start.
func TestCloseRacingStartsLeavesNoMemberRunning(t *testing.T) {
	t.Parallel()
	for range 20 {
		var g Group
		var running, escaped atomic.Int64
		var closed atomic.Bool
		member := func() {
			running.Add(1)
			if closed.Load() {
				escaped.Add(1)
			}
			runtime.Gosched()
			running.Add(-1)
		}
		var starters sync.WaitGroup
		for i := range 8 {
			starters.Go(func() {
				for range 50 {
					if i%2 == 0 {
						g.Go(member)
					} else if leave, ok := g.Enter(); ok {
						member()
						leave()
					}
				}
			})
		}
		g.Close()
		closed.Store(true)
		if n := running.Load(); n != 0 {
			t.Fatalf("%d members running after Close returned", n)
		}
		starters.Wait()
		if n := escaped.Load(); n != 0 {
			t.Fatalf("%d members started after Close returned", n)
		}
	}
}

// A member may start another while the group is open, and the running Wait
// joins it; once Stop is called the nested start is refused, not deadlocked.
func TestMemberStartsAnother(t *testing.T) {
	t.Parallel()
	var g Group
	release := make(chan struct{})
	var nestedEnded atomic.Bool
	g.Go(func() {
		if !g.Go(func() {
			<-release
			nestedEnded.Store(true)
		}) {
			t.Error("nested Go refused while open")
		}
	})
	waited := make(chan struct{})
	go func() {
		g.Wait()
		close(waited)
	}()
	awaitWaiting(t, &g)
	close(release)
	receive(t, waited, "Wait did not join the nested member")
	if !nestedEnded.Load() {
		t.Fatal("Wait returned before the nested member ended")
	}

	refused := make(chan bool, 1)
	g.Go(func() {
		g.Stop()
		ok := g.Go(func() {})
		_, entered := g.Enter()
		refused <- !ok && !entered
	})
	g.Wait()
	if !<-refused {
		t.Fatal("a member started another after Stop")
	}
}

func TestLeaveIsIdempotent(t *testing.T) {
	t.Parallel()
	var g Group
	first, _ := g.Enter()
	second, _ := g.Enter()
	first()
	first()
	if n := g.Members(); n != 1 {
		t.Fatalf("%d members after one member left twice, want 1", n)
	}
	second()
	if n := g.Members(); n != 0 {
		t.Fatalf("%d members after both left", n)
	}
}

// A member that panics and is recovered by its caller still ends.
func TestRecoveredPanicEndsTheMember(t *testing.T) {
	t.Parallel()
	var g Group
	func() {
		defer func() { _ = recover() }()
		leave, _ := g.Enter()
		defer leave()
		panic("member")
	}()
	done := make(chan struct{})
	g.Go(func() {
		defer close(done)
		defer func() { _ = recover() }()
		panic("member")
	})
	<-done
	g.Wait()
	if n := g.Members(); n != 0 {
		t.Fatalf("%d members after the panics", n)
	}
}

func TestGoNilPanicsWithoutCounting(t *testing.T) {
	t.Parallel()
	var g Group
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Go(nil) did not panic")
			}
		}()
		g.Go(nil)
	}()
	if n := g.Members(); n != 0 {
		t.Fatalf("Go(nil) counted %d members", n)
	}
}

func TestWaitContext(t *testing.T) {
	t.Parallel()
	cause := errors.New("drain deadline")

	t.Run("idle with an ended context", func(t *testing.T) {
		t.Parallel()
		var g Group
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)
		if err := g.WaitContext(ctx); err != nil {
			t.Fatalf("idle group answered %v", err)
		}
	})

	t.Run("busy with an ended context", func(t *testing.T) {
		t.Parallel()
		var g Group
		leave, _ := g.Enter()
		defer leave()
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)
		if err := g.WaitContext(ctx); !errors.Is(err, cause) {
			t.Fatalf("WaitContext = %v, want %v", err, cause)
		}
		if g.Waiting() {
			t.Fatal("an ended WaitContext is still counted as waiting")
		}
	})

	t.Run("cancelled while waiting", func(t *testing.T) {
		t.Parallel()
		var g Group
		leave, _ := g.Enter()
		ctx, cancel := context.WithCancelCause(context.Background())
		result := make(chan error, 1)
		go func() { result <- g.WaitContext(ctx) }()
		awaitWaiting(t, &g)
		cancel(cause)
		if err := <-result; !errors.Is(err, cause) {
			t.Fatalf("WaitContext = %v, want %v", err, cause)
		}
		if g.Waiting() {
			t.Fatal("a cancelled WaitContext is still counted as waiting")
		}
		// The abandoned wait leaves the group usable: a later Wait joins
		// the member still running.
		waited := make(chan struct{})
		go func() {
			g.Wait()
			close(waited)
		}()
		awaitWaiting(t, &g)
		leave()
		receive(t, waited, "Wait after a cancelled WaitContext did not return")
	})

	t.Run("drained", func(t *testing.T) {
		t.Parallel()
		var g Group
		leave, _ := g.Enter()
		result := make(chan error, 1)
		go func() { result <- g.WaitContext(context.Background()) }()
		awaitWaiting(t, &g)
		leave()
		if err := <-result; err != nil {
			t.Fatalf("WaitContext = %v after the members ended", err)
		}
	})
}

// When the members end and the context ends before the waiter runs, the
// drain wins: the group is idle, so the wait did not time out. Serial: it
// sets GOMAXPROCS so the waiter resumes only after both happened, and
// repeats because the waiter's select picks a ready case at random.
func TestWaitContextPrefersADrainThatTiesWithTheContext(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for range 64 {
		var g Group
		leave, _ := g.Enter()
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { result <- g.WaitContext(ctx) }()
		awaitWaiting(t, &g)
		cancel()
		leave()
		if err := <-result; err != nil {
			t.Fatalf("WaitContext = %v with the group drained", err)
		}
	}
}

// Joining an idle group allocates nothing; a synchronous member costs its
// leave func and its once.
func TestAllocations(t *testing.T) {
	var g Group
	ctx := context.Background()
	if n := testing.AllocsPerRun(100, g.Wait); n != 0 {
		t.Errorf("idle Wait allocates %v", n)
	}
	if n := testing.AllocsPerRun(100, func() { _ = g.WaitContext(ctx) }); n != 0 {
		t.Errorf("idle WaitContext allocates %v", n)
	}
	if n := testing.AllocsPerRun(100, func() {
		leave, _ := g.Enter()
		leave()
	}); n > 2 {
		t.Errorf("Enter and leave allocate %v, want at most 2", n)
	}
}

// GoEntered hands a goroutine to a member that already entered, and Close
// waits until that goroutine finishes.
func TestGoEnteredIsJoinedByClose(t *testing.T) {
	t.Parallel()
	var g Group
	leave, ok := g.Enter()
	if !ok {
		t.Fatal("Enter refused on an open group")
	}
	release := make(chan struct{})
	var finished atomic.Bool
	closed := make(chan struct{})
	go func() {
		g.Close()
		close(closed)
	}()
	awaitWaiting(t, &g)
	g.GoEntered(leave, func() {
		<-release
		finished.Store(true)
	})
	select {
	case <-closed:
		t.Fatal("Close returned with the GoEntered worker still running")
	default:
	}
	close(release)
	receive(t, closed, "Close did not wait for the GoEntered worker")
	if !finished.Load() {
		t.Fatal("Close returned before the GoEntered worker finished")
	}
}
