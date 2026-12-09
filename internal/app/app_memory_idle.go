// app_memory_idle.go returns the backend's idle memory to the OS.
//
// Work leaves memory resident that nothing returns while the process idles:
// the owners' caches stay at their budgets, Go's heap keeps the pages its
// last busy period grew into (up to about twice the live heap at GOGC=100),
// and the C allocator keeps what tree-sitter freed. Once the backend has
// been quiet for memoryIdleQuiet, one release trims the owners' caches to
// their idle floors, then returns the Go heap's free pages
// (debug.FreeOSMemory, which runs a GC first, so it follows the trims), then
// the C allocator's (memtrim). It runs once per idle period: a backend that
// stays idle overnight releases once, not on every check.
//
// It does not depend on a client: a headless backend idles too. Quiet means
// no open provider turn, and no method call, turn lifecycle change or
// provider wire activity within memoryIdleQuiet. A forced GC is a few
// milliseconds of CPU, not a stall, but it is still kept out of interaction
// and turns.
package app

import (
	"context"
	"log"
	"runtime/debug"
	"runtime/metrics"
	"time"

	"agent-overflow/internal/memtrim"
)

const (
	// memoryIdleQuiet is how long the backend must be quiet before its
	// idle memory is released.
	memoryIdleQuiet = 5 * time.Minute
	// memoryIdleCheckInterval is how often the quiet is checked; a release
	// lands at most this long after the quiet period ends.
	memoryIdleCheckInterval = time.Minute
)

// memoryReleaseStep is one stage of an idle release.
type memoryReleaseStep struct {
	name string
	run  func()
}

// memoryIdleRelease decides when to release and runs the release. Only its
// loop goroutine calls tick.
type memoryIdleRelease struct {
	quiet time.Duration
	now   func() time.Time
	// turnOpen reports a provider turn or wire round in progress.
	turnOpen func() bool
	// activitySince reports activity after cutoff (Unix nanoseconds).
	activitySince func(cutoff int64) bool
	steps         []memoryReleaseStep

	// started counts as activity, so the first release waits for a quiet
	// period after boot rather than landing on the boot's own work.
	started int64
	// last is when the latest release ran, 0 before the first.
	last int64
}

// Outcomes of memoryIdleRelease.tick.
const (
	memoryIdleReleased          = "released"
	memoryIdleSkippedActiveTurn = "skipped-active-turn"
	memoryIdleSkippedRecent     = "skipped-recent"
	memoryIdleSkippedNoActivity = "skipped-no-activity"
)

// tick releases when the backend has been quiet for r.quiet and was active
// since the last release, and reports what it did.
func (r *memoryIdleRelease) tick() string {
	now := r.now().UnixNano()
	if r.turnOpen() {
		return memoryIdleSkippedActiveTurn
	}
	cutoff := now - int64(r.quiet)
	if r.started > cutoff || r.activitySince(cutoff) {
		return memoryIdleSkippedRecent
	}
	if r.last != 0 && !r.activitySince(r.last) {
		return memoryIdleSkippedNoActivity
	}
	r.last = now
	for _, step := range r.steps {
		step.run()
	}
	return memoryIdleReleased
}

// run checks every interval until ctx ends.
func (r *memoryIdleRelease) run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.tick()
		}
	}
}

// startMemoryIdleRelease starts the idle release loop on bgLoops, which
// Shutdown joins before it closes anything a release reaches.
//
// NOT behind the activation gate: a release acts only on this process's own
// memory and leaves nothing for a rollback to undo.
func (a *App) startMemoryIdleRelease() {
	ctx := a.lifeCtx()
	r := a.newMemoryIdleRelease()
	a.memoryIdle = r
	a.bgLoops.Go(func() { r.run(ctx, memoryIdleCheckInterval) })
}

func (a *App) newMemoryIdleRelease() *memoryIdleRelease {
	return &memoryIdleRelease{
		quiet: memoryIdleQuiet,
		now:   time.Now,
		turnOpen: func() bool {
			return a.shuttingDown.Load() || a.triageRouter().AnyInFlightTurnOrRound()
		},
		activitySince: a.memoryActivitySince,
		steps: []memoryReleaseStep{
			{name: "owners", run: a.releaseOwnersIdleMemory},
			{name: "go heap", run: releaseGoHeap},
			{name: "c heap", run: memtrim.ReleaseFreedMemory},
		},
		started: time.Now().UnixNano(),
	}
}

// memoryActivitySince reports a method call, a turn lifecycle change or
// provider wire activity after cutoff.
func (a *App) memoryActivitySince(cutoff int64) bool {
	if a.turnActivityUnixNano.Load() > cutoff {
		return true
	}
	if srv := a.transportServer.Load(); srv != nil && srv.LastCallUnixNano() > cutoff {
		return true
	}
	return a.sessionManager().runtime.HasActiveTurnOrRecent(cutoff)
}

// releaseOwnersIdleMemory trims each owner's caches to its idle floor.
func (a *App) releaseOwnersIdleMemory() {
	a.highlightService().ReleaseIdleMemory()
	if a.git != nil {
		a.git.ReleaseIdleMemory()
	}
}

// releaseGoHeap returns the Go heap's free pages to the OS and logs what it
// returned and how long the GC and scavenge took.
func releaseGoHeap() {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(sample)
	before := sample[0].Value.Uint64()
	started := time.Now()
	debug.FreeOSMemory()
	took := time.Since(started)
	metrics.Read(sample)
	released := int64(sample[0].Value.Uint64()) - int64(before)
	log.Printf("memory idle release: returned %d KiB of Go heap in %v", released>>10, took.Round(time.Microsecond))
}
