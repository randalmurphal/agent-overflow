package attachedbackends

import (
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/workgroup"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRunClockJumpWatchDetectsJumpAndIgnoresNormalTicks exercises the
// cross-platform wall-clock jump watcher used in noremote builds and as a
// fallback when netmon is unavailable.
func TestRunClockJumpWatchDetectsJumpAndIgnoresNormalTicks(t *testing.T) {
	prevInterval, prevCeiling, prevNow := clockWatchInterval, clockWatchCeiling, clockWatchNow
	t.Cleanup(func() {
		clockWatchInterval, clockWatchCeiling, clockWatchNow = prevInterval, prevCeiling, prevNow
	})

	var mu sync.Mutex
	fakeNow := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var ticks atomic.Int32
	clockWatchInterval = 5 * time.Millisecond
	clockWatchCeiling = 30 * time.Second
	clockWatchNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		n := ticks.Add(1)
		switch {
		case n <= 3:
			// Normal ticks (well below 30s ceiling).
			fakeNow = fakeNow.Add(10 * time.Millisecond)
		case n == 4:
			// Simulated OS sleep jump (2 minutes > 30s ceiling).
			fakeNow = fakeNow.Add(2 * time.Minute)
		default:
			fakeNow = fakeNow.Add(10 * time.Millisecond)
		}
		return fakeNow
	}

	var jumps atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	var wg workgroup.Group
	runClockJumpWatch(ctx, &wg, func() {
		jumps.Add(1)
	})
	waitfor.Until(t, "clock jump detected once", func() bool { return jumps.Load() == 1 })
	// Let a couple more normal ticks pass to verify no spurious second jump.
	waitfor.Until(t, "normal ticks after jump", func() bool { return ticks.Load() >= 6 })
	cancel()
	wg.Wait()

	if got := jumps.Load(); got != 1 {
		t.Fatalf("jump count = %d, want 1", got)
	}
}

// TestStartNetworkWatchAndClose verifies StartNetworkWatch is idempotent and
// shuts down cleanly with Manager.Close under both default and noremote builds.
func TestStartNetworkWatchAndClose(t *testing.T) {
	manager, _ := newManager(t)
	manager.StartNetworkWatch()
	manager.StartNetworkWatch()
	manager.Close()
}
