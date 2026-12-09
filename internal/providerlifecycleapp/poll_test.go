package providerlifecycleapp

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/waitfor"
)

// startTestPoll runs the production poll predicate for providerName and
// counts its probes. It runs in a synctest bubble: tick hands the loop n
// ticks and returns once the loop has handled them. The service is closed at
// cleanup.
func startTestPoll(t *testing.T, service *Service, cancel context.CancelFunc, providerName string) (probes *atomic.Int32, tick func(n int)) {
	t.Helper()
	probes = new(atomic.Int32)
	ticks := make(chan time.Time)
	loop := service.pollLoop(providerName, func() { probes.Add(1) })
	loop.ticks = ticks
	service.StartProbeLoop(loop)
	t.Cleanup(func() {
		cancel()
		service.Close()
	})
	return probes, func(n int) {
		for range n {
			ticks <- time.Now()
			synctest.Wait()
		}
	}
}

func newPollService(inFlight *atomic.Bool) (*Service, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	return New(Deps{
		Context: func() context.Context { return ctx },
		Sessions: SessionDeps{ActiveWork: func(providerName string) bool {
			return providerName == stringProviderClaude && inFlight.Load()
		}},
	}), cancel
}

func TestPollIdleProviderNeverProbes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var inFlight atomic.Bool
		service, cancel := newPollService(&inFlight)
		probes, tick := startTestPoll(t, service, cancel, stringProviderClaude)
		tick(20)
		if got := probes.Load(); got != 0 {
			t.Fatalf("idle provider probed %d times", got)
		}
	})
}

func TestPollProbesEveryTickWhileATurnIsInFlight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var inFlight atomic.Bool
		inFlight.Store(true)
		service, cancel := newPollService(&inFlight)
		probes, tick := startTestPoll(t, service, cancel, stringProviderClaude)
		tick(3)
		if got := probes.Load(); got != 3 {
			t.Fatalf("probes over three ticks with a turn in flight = %d, want 3", got)
		}

		inFlight.Store(false)
		tick(20)
		if got := probes.Load(); got != 3 {
			t.Fatalf("probes after the turn ended = %d, want 3", got)
		}
	})
}

func TestPollProbesOnceAfterACompletedTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var inFlight atomic.Bool
		service, cancel := newPollService(&inFlight)
		probes, tick := startTestPoll(t, service, cancel, stringProviderClaude)
		service.NoteTurnActivity(stringProviderClaude)
		tick(1)
		if got := probes.Load(); got != 1 {
			t.Fatalf("probes on the tick after a completed turn = %d, want 1", got)
		}
		tick(20)
		if got := probes.Load(); got != 1 {
			t.Fatalf("probes after one completed turn = %d, want 1", got)
		}
	})
}

// claude-tui runs the claude binary on the same account, so its turns drive
// the Claude poll and never a poll of their own.
func TestClaudeTUIActivityDrivesTheClaudePoll(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var inFlight atomic.Bool
		service, cancel := newPollService(&inFlight)
		probes, tick := startTestPoll(t, service, cancel, stringProviderClaude)
		service.NoteTurnActivity(string(provider.ClaudeTUI))
		if !service.TurnCompletedSince(stringProviderClaude, time.Time{}) {
			t.Fatal("a claude-tui turn did not record Claude activity")
		}
		tick(1)
		if got := probes.Load(); got != 1 {
			t.Fatalf("Claude probes after a claude-tui turn = %d, want 1", got)
		}
	})
}

func TestOnReadingFiresOncePerMergedReadingOutsideTheLock(t *testing.T) {
	t.Parallel()
	type call struct {
		providerName, accountID string
		percent                 float64
	}
	var service *Service
	var calls []call
	service = New(Deps{OnReading: func(providerName, accountID string) {
		// Reading the cache from the listener deadlocks if the listener
		// runs under the cache lock.
		snapshot, ok := service.Snapshot(providerName, accountID)
		if !ok {
			t.Errorf("listener for %s/%s found no cached snapshot", providerName, accountID)
			return
		}
		calls = append(calls, call{providerName, accountID, snapshot.Limits[0].UsedPercent})
	}})
	reading := func(accountID string, percent float64) provider.UsageEvent {
		return provider.UsageEvent{Action: "rate_limits", RateLimits: &provider.RateLimitsSnapshot{
			Provider: stringProviderClaude, AccountID: accountID,
			Limits: []provider.RateLimitEntry{{
				LimitID: "weekly_all", LimitName: "All models", WindowMins: 10080,
				UsedPercent: percent, ResetsAt: 1_788_000_000,
			}},
		}}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.RememberEvent(provider.UsageChannel.With(reading("selected", 20)))
		service.RememberEvent(provider.UsageChannel.With(reading("other", 70)))
		service.RememberEvent(provider.UsageChannel.With(reading("selected", 30)))
		// Not a reading: no listener call.
		service.RememberEvent(provider.UsageChannel.With(provider.UsageEvent{Action: "rate_limits_removed"}))
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("OnReading ran under the cache lock")
	}
	want := []call{
		{stringProviderClaude, "selected", 20},
		{stringProviderClaude, "other", 70},
		{stringProviderClaude, "selected", 30},
	}
	if len(calls) != len(want) {
		t.Fatalf("calls = %+v, want %+v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("calls = %+v, want %+v", calls, want)
		}
	}
	if _, ok := service.Snapshot(string(provider.ClaudeTUI), "other"); !ok {
		t.Fatal("Snapshot does not read claude-tui as the Claude family")
	}
	if _, ok := service.Snapshot(stringProviderClaude, "missing"); ok {
		t.Fatal("Snapshot found an account that has no reading")
	}
}

// Two requests in a burst probe once, then once more as one trailing run, the
// same coalescing the poll gets.
func TestRequestReadingGoesThroughTheGate(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 4)
	release := make(chan struct{}, 4)
	var probes atomic.Int32
	service := New(Deps{
		Context: func() context.Context { return ctx },
		Accounts: AccountDeps{
			Selection: func(string) Selection { return Selection{AccountID: "selected"} },
			RefreshUsage: func(_ context.Context, providerName, accountID string) error {
				if providerName != stringProviderClaude || accountID != "selected" {
					t.Errorf("refreshed %s/%s, want the selected Claude account", providerName, accountID)
				}
				probes.Add(1)
				started <- struct{}{}
				<-release
				return nil
			},
		},
	})
	var timerMu sync.Mutex
	var timers []func()
	service.afterFunc = func(_ time.Duration, run func()) {
		timerMu.Lock()
		timers = append(timers, run)
		timerMu.Unlock()
	}
	gate := service.claudeUsageGate()

	service.RequestReading(string(provider.ClaudeTUI))
	<-started
	service.RequestReading(stringProviderClaude)
	waitfor.Until(t, "the second request to queue a trailing run", func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.trailing
	})
	release <- struct{}{}
	waitfor.Until(t, "the trailing run's timer", func() bool {
		timerMu.Lock()
		defer timerMu.Unlock()
		return len(timers) == 1
	})
	if got := probes.Load(); got != 1 {
		t.Fatalf("probes before the trailing run = %d, want 1", got)
	}
	gate.now = func() time.Time { return time.Now().Add(probeMinInterval) }
	release <- struct{}{}
	timers[0]()
	if got := probes.Load(); got != 2 {
		t.Fatalf("probes after the trailing run = %d, want 2", got)
	}

	service.RequestReading("unknown")
	cancel()
	service.Close()
	service.RequestReading(stringProviderClaude)
	if n := service.work.Members(); n != 0 {
		t.Fatalf("%d readings started after Close", n)
	}
	if got := probes.Load(); got != 2 {
		t.Fatalf("probes after Close = %d, want 2", got)
	}
}

// Close waits for a trailing run its timer started, and a trailing run
// whose timer fires after Close probes nothing.
func TestTrailingRunsAreJoinedByCloseAndRefusedAfterIt(t *testing.T) {
	t.Parallel()
	started := make(chan struct{}, 4)
	release := make(chan struct{}, 4)
	var probes atomic.Int32
	service := New(Deps{
		Context:          t.Context,
		ProbeMinInterval: func() time.Duration { return time.Nanosecond },
		Accounts: AccountDeps{
			Selection: func(string) Selection { return Selection{AccountID: "selected"} },
			RefreshUsage: func(context.Context, string, string) error {
				probes.Add(1)
				started <- struct{}{}
				<-release
				return nil
			},
		},
	})
	timers := make(chan func(), 4)
	service.afterFunc = func(_ time.Duration, run func()) { timers <- run }
	gate := service.claudeUsageGate()
	// trail asks for a reading while one runs, which queues a trailing run.
	trail := func() {
		gate.Request()
		gate.mu.Lock()
		defer gate.mu.Unlock()
		if !gate.trailing {
			t.Fatal("the request did not queue a trailing run")
		}
	}

	go gate.Request()
	<-started
	trail()
	release <- struct{}{}
	first := <-timers
	go first()
	<-started
	trail()

	closed := make(chan struct{})
	go func() {
		service.Close()
		close(closed)
	}()
	waitfor.Until(t, "Close to wait for the trailing run", service.work.Waiting)
	select {
	case <-closed:
		t.Fatal("Close returned with a trailing run probing")
	default:
	}
	release <- struct{}{}
	<-closed

	second := <-timers
	second()
	if got := probes.Load(); got != 2 {
		t.Fatalf("probes = %d, want 2: a trailing run fired after Close probed", got)
	}
	if n := service.work.Members(); n != 0 {
		t.Fatalf("%d members after Close", n)
	}
}

func TestPollIntervalReplacesTheTickOnlyWhenSet(t *testing.T) {
	t.Parallel()
	if got := New(Deps{}).pollLoop(stringProviderClaude, func() {}).Interval; got != 0 {
		t.Fatalf("default poll interval = %s, want 0 so StartProbeLoop keeps %s", got, defaultProbeInterval)
	}
	service := New(Deps{PollInterval: func() time.Duration { return time.Hour }})
	for _, name := range []string{stringProviderClaude, stringProviderCodex} {
		if got := service.pollLoop(name, func() {}).Interval; got != time.Hour {
			t.Fatalf("%s poll interval = %s, want the configured 1h", name, got)
		}
	}
}

func TestProbeMinIntervalReplacesTheGateGapOnlyWhenSet(t *testing.T) {
	t.Parallel()
	if got := New(Deps{}).claudeUsageGate().minInterval; got != probeMinInterval {
		t.Fatalf("default gate gap = %s, want %s", got, probeMinInterval)
	}
	service := New(Deps{ProbeMinInterval: func() time.Duration { return time.Millisecond }})
	for name, gate := range map[string]*usageProbeGate{"claude": service.claudeUsageGate(), "codex": service.codexUsageGate()} {
		if gate.minInterval != time.Millisecond {
			t.Fatalf("%s gate gap = %s, want the configured 1ms", name, gate.minInterval)
		}
	}
}
