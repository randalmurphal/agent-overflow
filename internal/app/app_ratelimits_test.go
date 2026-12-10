package app

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/providerlifecycleapp"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/testutil/waitfor"
)

func TestMergeRateLimitsSnapshotKeepsAccountAndDynamicBuckets(t *testing.T) {
	t.Parallel()
	incoming := provider.RateLimitsSnapshot{
		Provider:  string(provider.Codex),
		AccountID: "account-one",
		UpdatedAt: 10,
		Limits: []provider.RateLimitEntry{
			{LimitID: "codex", LimitName: "Codex", WindowMins: 300, UsedPercent: 100, ResetsAt: 1000},
			{LimitID: "spark", LimitName: "Spark", WindowMins: 300, UsedPercent: 46, ResetsAt: 1000},
		},
	}
	got, changed := providerlifecycleapp.MergeSnapshot(provider.RateLimitsSnapshot{}, incoming)
	if !changed {
		t.Fatal("merge reported unchanged")
	}
	if got.AccountID != "account-one" {
		t.Fatalf("AccountID = %q, want account-one", got.AccountID)
	}
	if len(got.Limits) != 2 {
		t.Fatalf("Limits len = %d, want 2", len(got.Limits))
	}
}

func TestMergeRateLimitsSnapshotCollapsesClaudeLegacyAliases(t *testing.T) {
	t.Parallel()
	current := provider.RateLimitsSnapshot{
		Provider:  string(provider.Claude),
		AccountID: "account-one",
		Limits: []provider.RateLimitEntry{
			{LimitID: "seven_day", LimitName: "seven_day", WindowMins: 10080, UsedPercent: 50, ResetsAt: 1000},
			{LimitID: "weekly_all", LimitName: "All models", WindowMins: 10080, UsedPercent: 49, ResetsAt: 1000},
			{LimitID: "weekly_scoped:fable", LimitName: "Fable", WindowMins: 10080, UsedPercent: 99, ResetsAt: 1000},
		},
	}
	incoming := provider.RateLimitsSnapshot{
		Provider:  string(provider.Claude),
		AccountID: "account-one",
		Limits: []provider.RateLimitEntry{
			{LimitID: "weekly_all", LimitName: "All models", WindowMins: 10080, UsedPercent: 50, ResetsAt: 1000},
		},
	}

	got, changed := providerlifecycleapp.MergeSnapshot(current, incoming)
	if !changed {
		t.Fatal("merge reported unchanged")
	}
	if len(got.Limits) != 2 {
		t.Fatalf("Limits len = %d, want canonical weekly plus Fable: %+v", len(got.Limits), got.Limits)
	}
	if got.Limits[0].LimitID != "weekly_all" || got.Limits[0].LimitName != "All models" {
		t.Fatalf("canonical weekly limit = %+v", got.Limits[0])
	}
	if got.Limits[0].UsedPercent != 50 {
		t.Fatalf("canonical weekly utilization = %v, want 50", got.Limits[0].UsedPercent)
	}
	if got.Limits[1].LimitID != "weekly_scoped:fable" {
		t.Fatalf("scoped limit was changed: %+v", got.Limits[1])
	}
}

// Readings of the one session window. Reset-boundary jitter within tolerance
// never moves the established boundary: a higher reading wins, an equal one
// is a no-op, and a lower one wins too (same-window usage may legitimately
// drop when the limit grows mid-window — see MergeSnapshot). A later boundary
// is a new quota window, whose lower reading replaces the old; an earlier one
// is an older window, which is rejected.
func TestMergeRateLimitsSnapshotReadingsOfOneWindow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		currentPercent  float64
		currentReset    int64
		incomingPercent float64
		incomingReset   int64
		wantChanged     bool
		wantPercent     float64
		wantReset       int64
	}{
		{name: "higher usage across jitter", currentPercent: 0, currentReset: 1784841601, incomingPercent: 8, incomingReset: 1784841599, wantChanged: true, wantPercent: 8, wantReset: 1784841601},
		{name: "equal usage across jitter", currentPercent: 8, currentReset: 1784841601, incomingPercent: 8, incomingReset: 1784841599, wantPercent: 8, wantReset: 1784841601},
		{name: "lower usage across jitter", currentPercent: 8, currentReset: 1784841601, incomingPercent: 7, incomingReset: 1784841599, wantChanged: true, wantPercent: 7, wantReset: 1784841601},
		{name: "lower usage in a new quota window", currentPercent: 95, currentReset: 1784823600, incomingPercent: 5, incomingReset: 1784841600, wantChanged: true, wantPercent: 5, wantReset: 1784841600},
		{name: "an older quota window", currentPercent: 5, currentReset: 1784841600, incomingPercent: 95, incomingReset: 1784823600, wantPercent: 5, wantReset: 1784841600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			snapshot := func(percent float64, reset int64) provider.RateLimitsSnapshot {
				return provider.RateLimitsSnapshot{
					Provider: string(provider.Claude),
					Limits: []provider.RateLimitEntry{{
						LimitID: "session", LimitName: "Current session",
						WindowMins: 300, UsedPercent: percent, ResetsAt: reset,
					}},
				}
			}
			got, changed := providerlifecycleapp.MergeSnapshot(
				snapshot(tc.currentPercent, tc.currentReset),
				snapshot(tc.incomingPercent, tc.incomingReset),
			)
			if changed != tc.wantChanged {
				t.Fatalf("merge changed = %v, want %v: %+v", changed, tc.wantChanged, got.Limits)
			}
			if len(got.Limits) != 1 || got.Limits[0].UsedPercent != tc.wantPercent || got.Limits[0].ResetsAt != tc.wantReset {
				t.Fatalf("limits = %+v, want %v%% at %d", got.Limits, tc.wantPercent, tc.wantReset)
			}
		})
	}
}

// TestStartRateLimitProbeLoop_ExitsOnAppCtxCancel pins Step 1b's wiring
// into the probe loop: a regression that swapped a.lifeCtx() back to
// context.Background() (or dropped the <-ctx.Done() select arm) would
// keep the goroutine alive after Shutdown returned. Drive the loop
// with a probe stub that signals on each call, cancel appCtx after the
// startup probe lands, and confirm no further probe fires.
func TestStartRateLimitProbeLoop_ExitsOnAppCtxCancel(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)

	probeFired := make(chan struct{}, 4)
	probe := func() {
		select {
		case probeFired <- struct{}{}:
		default:
		}
	}

	app.providerLifecycleService().StartProbeLoop(providerlifecycleapp.ProbeLoop{
		ProbeImmediately:   true,
		TurnCompletedSince: func(time.Time) bool { return true },
		Probe:              probe,
	})

	// Wait for the startup probe so we know the goroutine reached the
	// select-loop body, not still mid-spawn.
	select {
	case <-probeFired:
	case <-time.After(10 * time.Second):
		t.Fatal("startup probe never fired")
	}

	// Cancel appCtx the same way Shutdown step 1b does.
	app.appCancel()

	// The select arm on ctx.Done() must win — no further probe calls.
	// The production interval is one minute, so any probe inside this
	// window is the spurious post-cancel call we're guarding against.
	select {
	case <-probeFired:
		t.Fatal("probe fired after appCancel — loop did not honour ctx.Done()")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestSessionEventHandlerTurnCompleteRecordsActivityWithoutProbing pins the
// turn-complete contract after the per-turn-probe removal: a completing turn
// records the provider's activity mark for the periodic poll and sends
// NOTHING itself. Per-turn probing multiplied across parallel sessions (and
// machines sharing one account bearer) is what earned server 429s on the
// usage endpoint; a regression that probes from the event chokepoint again
// would reintroduce it.
func TestSessionEventHandlerTurnCompleteRecordsActivityWithoutProbing(t *testing.T) {
	t.Parallel()
	hits := atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	srvURL, _ := url.Parse(srv.URL)

	app := newTestAppWithStore(t)
	// Seed the canonical credential in the fixture's provider home so a
	// probe, if one incorrectly fired, would reach the fake server rather
	// than dying on a missing credential.
	tmpHome := testProviderHome(t, app)
	credsDir := filepath.Join(tmpHome, ".claude")
	if err := os.MkdirAll(credsDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(credsDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"bearer-x"}}`), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	app.settings = settings.NewService(t.TempDir())
	app.rateLimitProbeClientOverride = &http.Client{
		Transport: redirectRoundTripper{target: srvURL, inner: http.DefaultTransport},
	}

	mark := time.Now().Add(-time.Millisecond)
	claudeHandler := startedSessionEventHandler(app, "thread-claude", "tok-claude", string(provider.Claude))
	claudeHandler(provider.ProviderEvent{
		Kind:      provider.EventTurnComplete,
		ThreadID:  "thread-claude",
		Timestamp: time.Now(),
	})
	waitProviderEvents(t, app, "thread-claude")

	if !app.providerLifecycleService().TurnCompletedSince(string(provider.Claude), mark) {
		t.Fatalf("Claude turn-complete did not record turn activity")
	}
	if app.providerLifecycleService().TurnCompletedSince(string(provider.Codex), mark) {
		t.Fatalf("Claude turn-complete recorded Codex activity")
	}
	// Negative window: a regressed probe would run on a goroutine of its
	// own that signals nothing, so it is given real time to reach the server.
	time.Sleep(50 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatalf("turn-complete sent %d usage request(s), want 0 — polling belongs to the ticker", hits.Load())
	}
}

// TestStartRateLimitProbeLoop_PollsOnlyAfterTurnActivity drives the loop with
// a short interval and pins the polling economics: an idle loop never polls,
// one activity mark earns exactly one poll, and the next poll requires fresh
// activity.
func TestStartRateLimitProbeLoop_PollsOnlyAfterTurnActivity(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	const testProvider = "test-provider"

	probes := atomic.Int32{}
	probed := make(chan struct{}, 16)
	// ticks counts the loop's activity checks. The loop checks and then
	// probes on one goroutine, so once the count passes n+1, the tick that
	// made check n has finished deciding whether to probe.
	var ticks atomic.Int32
	ticksPass := func(n int32, what string) {
		t.Helper()
		target := ticks.Load() + n + 1
		waitfor.Until(t, what, func() bool { return ticks.Load() >= target })
	}
	app.providerLifecycleService().StartProbeLoop(providerlifecycleapp.ProbeLoop{
		Interval: 5 * time.Millisecond,
		TurnCompletedSince: func(mark time.Time) bool {
			ticks.Add(1)
			return app.providerLifecycleService().TurnCompletedSince(testProvider, mark)
		},
		Probe: func() {
			probes.Add(1)
			select {
			case probed <- struct{}{}:
			default:
			}
		},
	})

	// Idle boot: ticks pass, nothing polls.
	ticksPass(3, "idle ticks")
	if got := probes.Load(); got != 0 {
		t.Fatalf("probes before any turn activity = %d, want 0", got)
	}

	// One completed turn earns exactly one poll.
	app.providerLifecycleService().NoteTurnActivity(testProvider)
	select {
	case <-probed:
	case <-time.After(10 * time.Second):
		t.Fatal("no poll after turn activity")
	}
	ticksPass(3, "ticks after the poll")
	if got := probes.Load(); got != 1 {
		t.Fatalf("probes after one turn = %d, want 1 — the mark must advance past consumed activity", got)
	}

	// Fresh activity earns the next poll.
	app.providerLifecycleService().NoteTurnActivity(testProvider)
	select {
	case <-probed:
	case <-time.After(10 * time.Second):
		t.Fatal("no poll after fresh turn activity")
	}
}
