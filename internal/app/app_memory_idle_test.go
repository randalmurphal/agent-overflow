package app

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// fakeMemoryIdle drives a memoryIdleRelease from a fake clock and fake
// activity stamps, and records the steps each release ran.
type fakeMemoryIdle struct {
	now      time.Time
	turnOpen bool
	activity int64 // latest activity, Unix nanoseconds
	ran      []string
}

func (f *fakeMemoryIdle) release(started time.Time) *memoryIdleRelease {
	step := func(name string) memoryReleaseStep {
		return memoryReleaseStep{name: name, run: func() { f.ran = append(f.ran, name) }}
	}
	return &memoryIdleRelease{
		quiet:         memoryIdleQuiet,
		now:           func() time.Time { return f.now },
		turnOpen:      func() bool { return f.turnOpen },
		activitySince: func(cutoff int64) bool { return f.activity > cutoff },
		steps:         []memoryReleaseStep{step("owners"), step("go heap"), step("c heap")},
		started:       started.UnixNano(),
	}
}

func (f *fakeMemoryIdle) act() { f.activity = f.now.UnixNano() }

func TestMemoryIdleReleaseGates(t *testing.T) {
	t.Parallel()
	boot := time.Unix(1_800_000_000, 0)
	f := &fakeMemoryIdle{now: boot}
	r := f.release(boot)
	expect := func(want string, runs int) {
		t.Helper()
		if got := r.tick(); got != want {
			t.Fatalf("tick at +%v = %q, want %q", f.now.Sub(boot), got, want)
		}
		if got := len(f.ran) / 3; got != runs {
			t.Fatalf("after tick at +%v, %d releases ran, want %d", f.now.Sub(boot), got, runs)
		}
	}

	// The boot is activity: the first release waits out a quiet period.
	f.now = boot.Add(memoryIdleQuiet - time.Second)
	expect(memoryIdleSkippedRecent, 0)
	f.now = boot.Add(memoryIdleQuiet)
	expect(memoryIdleReleased, 1)
	if want := []string{"owners", "go heap", "c heap"}; !slices.Equal(f.ran, want) {
		t.Fatalf("a release ran %v, want %v in that order", f.ran, want)
	}

	// Idle with nothing new: never again, however long it stays idle.
	for range 24 * 60 {
		f.now = f.now.Add(time.Minute)
		expect(memoryIdleSkippedNoActivity, 1)
	}

	// Activity, then an open turn: nothing runs during the turn.
	f.act()
	f.turnOpen = true
	f.now = f.now.Add(2 * memoryIdleQuiet)
	expect(memoryIdleSkippedActiveTurn, 1)
	f.turnOpen = false
	// Activity within the quiet period holds the release off.
	f.act()
	f.now = f.now.Add(memoryIdleQuiet - time.Nanosecond)
	expect(memoryIdleSkippedRecent, 1)
	// Quiet for the whole period after new activity: one more release.
	f.now = f.now.Add(time.Nanosecond)
	expect(memoryIdleReleased, 2)
	f.now = f.now.Add(time.Hour)
	expect(memoryIdleSkippedNoActivity, 2)
}

// The loop checks on its interval and returns once its context ends.
func TestMemoryIdleReleaseLoopStopsWithItsContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := &fakeMemoryIdle{}
		r := f.release(time.Now())
		r.now = time.Now
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			r.run(ctx, memoryIdleCheckInterval)
			close(done)
		}()
		<-time.After(memoryIdleQuiet + memoryIdleCheckInterval) // the bubble's clock
		synctest.Wait()
		if len(f.ran) != 3 {
			t.Fatalf("ran %v after a quiet period, want one release", f.ran)
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("the loop did not return after its context ended")
		}
	})
}

// The App's release trims the owners first, then the Go heap, then the C
// heap; a Go GC after the trims is what frees what they dropped.
func TestAppMemoryIdleReleaseOrder(t *testing.T) {
	t.Parallel()
	a := &App{}
	r := a.newMemoryIdleRelease()
	names := make([]string, len(r.steps))
	for i, step := range r.steps {
		names[i] = step.name
	}
	if want := []string{"owners", "go heap", "c heap"}; !slices.Equal(names, want) {
		t.Fatalf("release steps %v, want %v", names, want)
	}
	// An App with no git core (a boot that has not built one) still
	// trims its owners.
	a.releaseOwnersIdleMemory()
}

func TestAppMemoryActivitySince(t *testing.T) {
	t.Parallel()
	a := &App{}
	now := time.Now().UnixNano()
	if a.memoryActivitySince(0) {
		t.Fatal("an App that has done nothing reports activity")
	}
	a.turnActivityUnixNano.Store(now)
	if !a.memoryActivitySince(now - 1) {
		t.Fatal("a turn lifecycle change is not activity")
	}
	if a.memoryActivitySince(now) {
		t.Fatal("activity at the cutoff counts as after it")
	}
	// An open turn holds the release, as does shutdown.
	r := a.newMemoryIdleRelease()
	if r.turnOpen() {
		t.Fatal("an App with no triage reports an open turn")
	}
	a.shuttingDown.Store(true)
	if !r.turnOpen() {
		t.Fatal("a release can run during shutdown")
	}
}
