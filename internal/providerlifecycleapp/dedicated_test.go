package providerlifecycleapp

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	claudeprovider "agent-overflow/internal/provider/claude"
)

// dedicatedRig is a service whose emit funnel feeds its own cache, as the
// app's tap does, with one dedicated account of each provider and a pooled
// account named "pooled".
type dedicatedRig struct {
	service   *Service
	cancel    context.CancelFunc
	reads     chan string
	read      func(ctx context.Context, providerName, accountID string, publish func(provider.RateLimitsSnapshot)) error
	activeOn  atomic.Bool
	mu        sync.Mutex
	persisted []string
	readings  []string
	published []provider.UsageEvent
}

const (
	dedicatedClaude = "dedicated-claude"
	dedicatedCodex  = "dedicated-codex"
)

func newDedicatedRig(t *testing.T) *dedicatedRig {
	t.Helper()
	rig := &dedicatedRig{reads: make(chan string, 16)}
	rig.read = func(_ context.Context, providerName, accountID string, publish func(provider.RateLimitsSnapshot)) error {
		publish(provider.RateLimitsSnapshot{Provider: providerName, AccountID: accountID, Limits: []provider.RateLimitEntry{{
			LimitID: "session", WindowMins: 300, UsedPercent: 9, ResetsAt: 1_784_823_600,
		}}})
		rig.reads <- accountID
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	rig.cancel = cancel
	rig.service = New(Deps{
		Context:          func() context.Context { return ctx },
		ProbeMinInterval: func() time.Duration { return time.Nanosecond },
		Emit: func(evt eventchan.Event) {
			if event, ok := evt.Data().(provider.UsageEvent); ok {
				rig.mu.Lock()
				rig.published = append(rig.published, event)
				rig.mu.Unlock()
			}
			rig.service.RememberEvent(evt)
		},
		OnReading: func(providerName, accountID string) {
			rig.mu.Lock()
			rig.readings = append(rig.readings, providerName+"/"+accountID)
			rig.mu.Unlock()
		},
		Accounts: AccountDeps{
			Dedicated: func(_, accountID string) bool {
				return accountID == dedicatedClaude || accountID == dedicatedCodex
			},
			RememberRateLimit: func(providerName, accountID string, _ provider.RateLimitsSnapshot) error {
				rig.mu.Lock()
				rig.persisted = append(rig.persisted, providerName+"/"+accountID)
				rig.mu.Unlock()
				return nil
			},
			RefreshUsage: func(context.Context, string, string) error {
				t.Error("a dedicated account's read ran the pool's refresh")
				return nil
			},
			ReadDedicatedUsage: func(ctx context.Context, providerName, accountID string, publish func(provider.RateLimitsSnapshot)) error {
				return rig.read(ctx, providerName, accountID, publish)
			},
		},
		Sessions: SessionDeps{DedicatedActiveWork: func(_, accountID string) bool {
			return accountID == dedicatedClaude && rig.activeOn.Load()
		}},
	})
	t.Cleanup(func() {
		cancel()
		rig.service.Close()
	})
	return rig
}

// closeAndCount ends the service, joining every read, and returns the reads
// not yet taken.
func (r *dedicatedRig) closeAndCount() int {
	r.cancel()
	r.service.Close()
	return len(r.reads)
}

func (r *dedicatedRig) take(t *testing.T) string {
	t.Helper()
	select {
	case id := <-r.reads:
		return id
	case <-time.After(10 * time.Second):
		t.Fatal("no dedicated read ran")
		return ""
	}
}

func usageReading(providerName, accountID string, percent float64) eventchan.Event {
	return provider.UsageChannel.With(provider.UsageEvent{Action: "rate_limits", RateLimits: &provider.RateLimitsSnapshot{
		Provider: providerName, AccountID: accountID,
		Limits: []provider.RateLimitEntry{{LimitID: "session", WindowMins: 300, UsedPercent: percent, ResetsAt: 1_784_823_600}},
	}})
}

// A pooled account's reading is cached, persisted and passed to OnReading
// exactly as before dedicated accounts existed.
func TestAPooledReadingStillPersistsAndReachesOnReading(t *testing.T) {
	t.Parallel()
	for _, providerName := range []string{stringProviderClaude, string(provider.Codex)} {
		rig := newDedicatedRig(t)
		rig.service.RememberEvent(usageReading(providerName, "pooled", 30))
		if snapshot, ok := rig.service.Snapshot(providerName, "pooled"); !ok || snapshot.Limits[0].UsedPercent != 30 {
			t.Fatalf("%s: cache = %+v, %v", providerName, snapshot, ok)
		}
		want := providerName + "/pooled"
		if len(rig.persisted) != 1 || rig.persisted[0] != want {
			t.Fatalf("%s: persisted = %v, want [%s]", providerName, rig.persisted, want)
		}
		if len(rig.readings) != 1 || rig.readings[0] != want {
			t.Fatalf("%s: OnReading = %v, want [%s]", providerName, rig.readings, want)
		}
	}
}

// A dedicated account's reading, a Claude read's or a Codex session's own
// stream reading, reaches the cache and the published event, never
// persistence or OnReading.
func TestADedicatedReadingIsCachedAndPublishedOnly(t *testing.T) {
	t.Parallel()
	t.Run("codex stream", func(t *testing.T) {
		t.Parallel()
		rig := newDedicatedRig(t)
		// The session's stream reading, as triage publishes it once the
		// session's account is stamped on it.
		rig.service.deps.Emit(usageReading(string(provider.Codex), dedicatedCodex, 55))
		rig.assertCachedAndPublishedOnly(t, string(provider.Codex), dedicatedCodex, 55)
	})
	t.Run("claude read", func(t *testing.T) {
		t.Parallel()
		rig := newDedicatedRig(t)
		rig.service.RequestDedicatedReading(stringProviderClaude, dedicatedClaude)
		if got := rig.take(t); got != dedicatedClaude {
			t.Fatalf("read %s", got)
		}
		rig.assertCachedAndPublishedOnly(t, stringProviderClaude, dedicatedClaude, 9)
	})
}

func (r *dedicatedRig) assertCachedAndPublishedOnly(t *testing.T, providerName, accountID string, percent float64) {
	t.Helper()
	if snapshot, ok := r.service.Snapshot(providerName, accountID); !ok || snapshot.Limits[0].UsedPercent != percent {
		t.Fatalf("cache = %+v, %v", snapshot, ok)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.published) != 1 || r.published[0].Action != "rate_limits" || r.published[0].RateLimits.AccountID != accountID {
		t.Fatalf("published = %+v, want the one reading", r.published)
	}
	if len(r.persisted) != 0 || len(r.readings) != 0 {
		t.Fatalf("persisted = %v, OnReading = %v, want neither", r.persisted, r.readings)
	}
}

// A dedicated session's turn marks only its account, and a pooled turn
// marks only the pool.
func TestDedicatedAndPooledTurnsMarkOnlyTheirOwnAccount(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	mark := time.Now().Add(-time.Second)
	rig.service.NoteDedicatedTurnActivity(stringProviderClaude, dedicatedClaude)
	if rig.service.TurnCompletedSince(stringProviderClaude, mark) {
		t.Fatal("a dedicated turn woke the pool's read")
	}
	rig.service.pollDedicated()
	if got := rig.take(t); got != dedicatedClaude {
		t.Fatalf("read %s", got)
	}
	rig.service.NoteTurnActivity(stringProviderClaude)
	if !rig.service.TurnCompletedSince(stringProviderClaude, mark) {
		t.Fatal("a pooled turn did not mark the pool")
	}
	rig.service.pollDedicated()
	if n := rig.closeAndCount(); n != 0 {
		t.Fatalf("a pooled turn read the dedicated account %d times", n)
	}
}

// The dedicated poll reads an account once after its turn, every tick while
// it has work open, and never otherwise; a provider whose dedicated usage
// is not read gets nothing.
func TestDedicatedPollReadsOnTurnsAndOpenWork(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	rig.service.pollDedicated()
	rig.service.NoteDedicatedTurnActivity(stringProviderClaude, dedicatedClaude)
	rig.service.pollDedicated()
	if got := rig.take(t); got != dedicatedClaude {
		t.Fatalf("read %s", got)
	}
	rig.service.pollDedicated()
	rig.activeOn.Store(true)
	rig.service.pollDedicated()
	if got := rig.take(t); got != dedicatedClaude {
		t.Fatalf("read %s", got)
	}
	rig.activeOn.Store(false)
	rig.service.pollDedicated()

	rig.service.NoteDedicatedTurnActivity(string(provider.Codex), dedicatedCodex)
	rig.service.RequestDedicatedReading(string(provider.Codex), dedicatedCodex)
	rig.service.pollDedicated()
	if n := rig.closeAndCount(); n != 0 {
		t.Fatalf("%d reads with no turn, no open work, or for Codex", n)
	}
}

// The ticker drives the same poll.
func TestDedicatedPollRunsOnItsTicks(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	ticks := make(chan time.Time)
	rig.service.startDedicatedPoll(ticks)
	rig.service.NoteDedicatedTurnActivity(stringProviderClaude, dedicatedClaude)
	ticks <- time.Now()
	if got := rig.take(t); got != dedicatedClaude {
		t.Fatalf("read %s", got)
	}
}

// A session start's request returns at once; the read it queued ends with
// the service's lifetime.
func TestRequestDedicatedReadingNeverWaits(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	started := make(chan struct{})
	ended := make(chan error, 1)
	rig.read = func(ctx context.Context, _, _ string, _ func(provider.RateLimitsSnapshot)) error {
		close(started)
		<-ctx.Done()
		ended <- ctx.Err()
		return ctx.Err()
	}
	rig.service.RequestDedicatedReading(stringProviderClaude, dedicatedClaude)
	<-started
	rig.closeAndCount()
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("the read ended without its context")
		}
	default:
		t.Fatal("Close returned before the read ended")
	}
}

// Forgetting a dedicated account drops its reading, publishing the removal,
// its usage hold, on disk too, and its pacing; the read of its old gate
// reads nothing.
func TestForgetDedicatedDropsReadingHoldAndPacing(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	rig.service.LoadBackoff(t.TempDir() + "/usage-backoff.json")
	rig.service.RequestDedicatedReading(stringProviderClaude, dedicatedClaude)
	rig.take(t)
	rig.service.Note(stringProviderClaude, dedicatedClaude, &claudeprovider.RateLimitedError{RetryAfter: time.Hour})
	rig.service.Note(stringProviderClaude, "pooled", &claudeprovider.RateLimitedError{RetryAfter: time.Hour})
	rig.service.NoteDedicatedTurnActivity(stringProviderClaude, dedicatedClaude)
	_, usage := rig.service.dedicatedUsageFor(stringProviderClaude, dedicatedClaude)

	rig.service.ForgetDedicated(stringProviderClaude, dedicatedClaude)

	if _, ok := rig.service.Snapshot(stringProviderClaude, dedicatedClaude); ok {
		t.Fatal("the reading survived")
	}
	rig.mu.Lock()
	last := rig.published[len(rig.published)-1]
	rig.mu.Unlock()
	if last.Action != "rate_limits_removed" || last.RateLimits.AccountID != dedicatedClaude {
		t.Fatalf("last event = %+v, want the reading's removal", last)
	}
	if rig.service.Remaining(stringProviderClaude, dedicatedClaude) != 0 {
		t.Fatal("the hold survived")
	}
	if rig.service.Remaining(stringProviderClaude, "pooled") == 0 {
		t.Fatal("the pool's hold went with it")
	}
	rig.service.pollDedicated()
	if err := rig.service.readDedicated(t.Context(), dedicatedKey{stringProviderClaude, dedicatedClaude}, usage); err != nil {
		t.Fatalf("the forgotten gate's read: %v", err)
	}
	if n := rig.closeAndCount(); n != 0 {
		t.Fatalf("%d reads of a forgotten account", n)
	}
}

// A dedicated session's reading carries its account from its first frame,
// before the session is registered; a pooled session's is attributed from
// the registry as before.
func TestPrepareEventStampsADedicatedSessionsReadingsWithoutTheRegistry(t *testing.T) {
	t.Parallel()
	registered := false
	service := New(Deps{Sessions: SessionDeps{Account: func(string) (RuntimeAccount, bool) {
		return RuntimeAccount{SessionToken: "token", CredentialAccountID: "pooled"}, registered
	}}})
	meta, _ := json.Marshal(provider.RateLimitsSnapshot{Provider: string(provider.Codex)})
	reading := provider.ProviderEvent{Kind: provider.EventRateLimits, Meta: meta}
	account := func(event provider.ProviderEvent) string {
		var snapshot provider.RateLimitsSnapshot
		if err := json.Unmarshal(event.Meta, &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot.AccountID
	}
	if got := account(service.PrepareEvent("thread", "token", dedicatedCodex, reading)); got != dedicatedCodex {
		t.Fatalf("dedicated reading before registration names %q", got)
	}
	if got := account(service.PrepareEvent("thread", "token", "", reading)); got != "" {
		t.Fatalf("pooled reading before registration names %q, want none", got)
	}
	registered = true
	if got := account(service.PrepareEvent("thread", "token", "", reading)); got != "pooled" {
		t.Fatalf("pooled reading after registration names %q", got)
	}
	if got := account(service.PrepareEvent("thread", "token", dedicatedCodex, reading)); got != dedicatedCodex {
		t.Fatalf("dedicated reading after registration names %q", got)
	}
}
