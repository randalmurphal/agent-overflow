package coalescer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestGroupCoalescesAndDetachesCallerCancellation(t *testing.T) {
	t.Parallel()
	var g Group[string, string]
	started := make(chan struct{})
	joined := make(chan struct{})
	release := make(chan struct{})
	g.onJoin = func(string) { close(joined) }
	var calls atomic.Int32

	fn := func(ctx context.Context, _ *Flight) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "ok", nil
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1 := make(chan error, 1)
	go func() {
		_, err := g.Do(ctx1, "k", fn)
		err1 <- err
	}()
	<-started

	res2 := make(chan string, 1)
	err2 := make(chan error, 1)
	go func() {
		v, err := g.Do(context.Background(), "k", fn)
		res2 <- v
		err2 <- err
	}()
	<-joined

	// Cancelling the initiating caller must end only its wait, not the shared flight.
	cancel1()
	if err := <-err1; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller err = %v, want context.Canceled", err)
	}

	close(release)
	if err := <-err2; err != nil {
		t.Fatalf("peer caller err = %v, want nil", err)
	}
	if got := <-res2; got != "ok" {
		t.Fatalf("peer caller result = %q, want ok", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("fn called %d times, want 1", calls.Load())
	}
}

func TestGroupResetDetachesActiveFlights(t *testing.T) {
	t.Parallel()
	var g Group[string, string]
	started := make(chan struct{})
	release := make(chan struct{})
	var firstDetached atomic.Bool

	var wg sync.WaitGroup
	wg.Add(1)
	var firstVal string
	var firstErr error
	go func() {
		defer wg.Done()
		firstVal, firstErr = g.Do(context.Background(), "k", func(_ context.Context, f *Flight) (string, error) {
			close(started)
			<-release
			firstDetached.Store(f.Detached())
			return "stale", nil
		})
	}()
	<-started

	g.Reset()

	// Start a post-reset flight and hold it open while the detached pre-reset
	// flight finishes, proving the detached flight's cleanup does not delete
	// the replacement entry from g.flights.
	secondStarted := make(chan struct{})
	secondJoined := make(chan struct{})
	releaseSecond := make(chan struct{})
	g.onJoin = func(string) { close(secondJoined) }

	secondErr := make(chan error, 1)
	secondVal := make(chan string, 1)
	go func() {
		v, err := g.Do(context.Background(), "k", func(_ context.Context, f *Flight) (string, error) {
			if f.Detached() {
				return "", errors.New("fresh flight unexpectedly marked detached")
			}
			close(secondStarted)
			<-releaseSecond
			return "fresh", nil
		})
		secondVal <- v
		secondErr <- err
	}()
	<-secondStarted

	// Release the pre-reset flight while the replacement is active.
	close(release)
	wg.Wait()
	if firstErr != nil || firstVal != "stale" {
		t.Fatalf("detached Do = (%q, %v), want (stale, nil)", firstVal, firstErr)
	}
	if !firstDetached.Load() {
		t.Fatal("expected pre-reset flight to report Detached() == true")
	}

	// A third caller must still join the replacement flight (not launch a new one).
	thirdVal := make(chan string, 1)
	thirdErr := make(chan error, 1)
	go func() {
		v, err := g.Do(context.Background(), "k", func(context.Context, *Flight) (string, error) {
			return "", errors.New("unexpected third flight launched")
		})
		thirdVal <- v
		thirdErr <- err
	}()
	<-secondJoined
	close(releaseSecond)

	if err := <-secondErr; err != nil {
		t.Fatalf("post-reset Do err = %v", err)
	}
	if got := <-secondVal; got != "fresh" {
		t.Fatalf("post-reset Do = %q, want fresh", got)
	}
	if err := <-thirdErr; err != nil {
		t.Fatalf("joined post-reset Do err = %v", err)
	}
	if got := <-thirdVal; got != "fresh" {
		t.Fatalf("joined post-reset Do = %q, want fresh", got)
	}
}

func TestGroupAlreadyCancelledContextStartsDetachedFlight(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	var g Group[string, int]
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "marker"))
	cancel()

	started := make(chan any, 1)
	release := make(chan struct{})
	done := make(chan struct{})
	_, err := g.Do(ctx, "k", func(flightCtx context.Context, _ *Flight) (int, error) {
		defer close(done)
		if flightCtx.Err() != nil {
			t.Errorf("flightCtx.Err() = %v, want nil", flightCtx.Err())
		}
		started <- flightCtx.Value(ctxKey{})
		<-release
		return 1, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Do(cancelled) err = %v, want context.Canceled", err)
	}
	if got := <-started; got != "marker" {
		t.Fatalf("flightCtx value = %v, want marker", got)
	}
	close(release)
	<-done
}
