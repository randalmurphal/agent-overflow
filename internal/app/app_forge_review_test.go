package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/transport"
)

func TestMapSubmitPRReviewResult(t *testing.T) {
	t.Parallel()
	reviewRef := gitops.PRReference{Forge: "gitlab", Host: "gitlab.example.com", Namespace: "team", Repo: "app", Number: 42}
	cases := []struct {
		name    string
		result  gitops.SubmitReviewResult
		err     error
		want    SubmitPRReviewResult
		wantErr bool
	}{
		{
			name:   "success",
			result: gitops.SubmitReviewResult{PostedReview: true, PostedFileComments: 2},
			want:   SubmitPRReviewResult{PostedReview: true, PostedFileComments: 2},
		},
		{
			name: "partial",
			err: &gitops.PartialSubmitError{
				PostedReview:       true,
				PostedFileComments: 1,
				FailedPath:         "README.md",
				Err:                errors.New("denied"),
			},
			want: SubmitPRReviewResult{
				PostedReview:       true,
				PostedFileComments: 1,
				PartialFailurePath: "README.md",
				PartialFailure:     "GitLab did not review team/app!42: denied",
				PartialFailureKind: gitops.ForgeErrorForge,
			},
		},
		{
			// The follow-up's failure reads as the reviewed sentence and
			// kind, not the forge's error text.
			name: "partial refused for a scope",
			err: &gitops.PartialSubmitError{
				PostedReview: true,
				Err:          &forgeapi.ForbiddenError{Status: &forgeapi.StatusError{Status: http.StatusForbidden, Body: `{"error":"insufficient_scope"}`}, Scope: "api"},
			},
			want: SubmitPRReviewResult{
				PostedReview:       true,
				PartialFailure:     "Your gitlab.example.com token lacks the `api` scope, so the app cannot review team/app!42. Create a token with that scope and log glab in with it.",
				PartialFailureKind: gitops.ForgeErrorForbidden,
			},
		},
		{
			name:    "hard error",
			err:     errors.New("no auth"),
			wantErr: true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mapSubmitPRReviewResult(reviewRef, gitops.ActionReview, tt.result, tt.err)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v want %+v", got, tt.want)
			}
		})
	}
}

// SetPRThreadResolved refuses a bad argument before it can reach a forge;
// a call that went on would fail with a different error than the one
// asserted.
func TestSetPRThreadResolvedValidatesItsArguments(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	app := &App{}
	cases := []struct {
		name     string
		pr       gitops.PRReference
		threadID string
	}{
		{name: "zero number", pr: gitops.PRReference{Forge: "github", Host: "github.com", Namespace: "owner", Repo: "repo"}, threadID: "PRRT_1"},
		{name: "unsplittable project", pr: gitops.PRReference{Forge: "github", Host: "github.com", Repo: "repo", Number: 9}, threadID: "PRRT_1"},
		{name: "blank thread id", pr: testPR, threadID: "   "},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := app.SetPRThreadResolved(t.Context(), tt.pr, tt.threadID, true); err == nil {
				t.Fatal("SetPRThreadResolved returned nil")
			}
		})
	}
}

func TestSetPRThreadResolvedRefusedDuringShutdown(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.shuttingDown.Store(true)
	if _, err := app.SetPRThreadResolved(t.Context(), testPR, "PRRT_1", true); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("error = %v, want ErrShuttingDown", err)
	}
}

// testPR is the reference every pump test polls; prUpdateKey(testPR) is the
// wire key its events carry.
var testPR = gitops.PRReference{Forge: "github", Host: "github.com", Namespace: "owner", Repo: "repo", Number: 9}

// capturePRUpdates routes "pr:updated" emissions into a channel. Buffered
// deep enough that a pump ticking during an assertion cannot block.
// stubPRCIFetch gives a bare App a forge-free CI phase: an empty pipeline
// and empty logs. Every pump polls CI on start, and a test about the
// snapshot half must not reach for a forge to answer that poll.
func stubPRCIFetch(app *App) {
	app.prUpdates.ciFetchFn = func(context.Context, gitops.PRReference, *gitops.CIPipeline, []string) (gitops.CIPipeline, error) {
		return gitops.CIPipeline{}, nil
	}
	app.prUpdates.ciLogStreamFn = emptyCILogStream
	streams := true
	app.prUpdates.ciLogStreams = &streams
}

// emptyCILogStream answers every log request with an empty log.
func emptyCILogStream(_ context.Context, _ gitops.RepoReference, _ gitops.CIJobLogRequest, begin func(gitops.CIJobLogStart) (io.Writer, error)) (bool, error) {
	_, err := begin(gitops.CIJobLogStart{Status: http.StatusOK, ETag: `"empty"`})
	return false, err
}

func capturePRUpdates(t *testing.T, app *App) chan PRUpdatedEvent {
	t.Helper()
	events := make(chan PRUpdatedEvent, 16)
	app.setTestEmitHook(func(name string, data any) {
		if name != "pr:updated" {
			return
		}
		evt, ok := data.(PRUpdatedEvent)
		if !ok {
			t.Errorf("event payload type = %T", data)
			return
		}
		events <- evt
	})
	return events
}

func awaitPRUpdate(t *testing.T, events <-chan PRUpdatedEvent, why string) PRUpdatedEvent {
	t.Helper()
	select {
	case evt := <-events:
		return evt
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", why)
		return PRUpdatedEvent{}
	}
}

func expectNoPRUpdate(t *testing.T, events <-chan PRUpdatedEvent, why string) {
	t.Helper()
	select {
	case evt := <-events:
		t.Fatalf("unexpected emit (%s): %+v", why, evt)
	case <-time.After(60 * time.Millisecond):
	}
}

// prPumpState reads a PR's pump bookkeeping under the App's lock.
func prPumpState(app *App, prKey string) (refs, active int, paused, present bool) {
	app.prUpdates.mu.Lock()
	defer app.prUpdates.mu.Unlock()
	pump, ok := app.prUpdates.pumps[prKey]
	if !ok {
		return 0, 0, false, false
	}
	refs, active = pump.HandlesLocked()
	return refs, active, pump.Paused(), true
}

func TestPRUpdatePollingEmitsOnlyOnSnapshotChange(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = 5 * time.Millisecond
	calls := 0
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		calls++
		head := "head-a"
		if calls >= 2 {
			head = "head-b"
		}
		return prUpdateSnapshot{
			Detail: gitops.PRDetail{Number: got.Number, HeadSHA: head, Mergeability: gitops.MergeabilityChecking},
			Threads: []gitops.ReviewThread{{
				ID:   "thread-1",
				Path: "main.go",
				Side: "right",
			}},
		}, nil
	}
	events := capturePRUpdates(t, app)

	sub, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("SubscribePRUpdates: %v", err)
	}
	if sub.PRKey != prUpdateKey(testPR) {
		t.Fatalf("subscription PRKey = %q, want %q", sub.PRKey, prUpdateKey(testPR))
	}
	defer func() {
		if err := app.UnsubscribePRUpdates(context.Background(), sub.ID); err != nil {
			t.Fatalf("UnsubscribePRUpdates: %v", err)
		}
		app.prUpdates.wg.Wait()
	}()

	evt := awaitPRUpdate(t, events, "changed snapshot emit")
	if evt.PRKey != sub.PRKey || evt.HeadSHA != "head-b" || evt.Error != "" {
		t.Fatalf("event = %+v", evt)
	}
	expectNoPRUpdate(t, events, "unchanged snapshot")
}

// TestPRUpdatePumpIsSharedPerPRKey pins the refcount: a pull request is one
// entity, so N callers share ONE poller, ONE change-detection state, and get
// ONE wire event per change, not N pollers sending N forge requests and
// N copies of the same event.
func TestPRUpdatePumpIsSharedPerPRKey(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = 5 * time.Millisecond
	var changed atomic.Bool
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		head := "head-a"
		if changed.Load() {
			head = "head-b"
		}
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: head}}, nil
	}
	events := capturePRUpdates(t, app)

	subA, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe A: %v", err)
	}
	subB, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe B: %v", err)
	}
	if subA.ID == subB.ID {
		t.Fatalf("expected distinct subscription handles")
	}
	if subA.PRKey != subB.PRKey {
		t.Fatalf("same PR resolved to different keys: %q vs %q", subA.PRKey, subB.PRKey)
	}
	app.prUpdates.mu.Lock()
	pumpCount := len(app.prUpdates.pumps)
	app.prUpdates.mu.Unlock()
	if pumpCount != 1 {
		t.Fatalf("pump count = %d, want 1 for one PR", pumpCount)
	}
	if refs, active, _, present := prPumpState(app, subA.PRKey); !present || refs != 2 || active != 2 {
		t.Fatalf("pump refs=%d active=%d present=%v, want 2/2/true", refs, active, present)
	}

	changed.Store(true)
	evt := awaitPRUpdate(t, events, "shared emit")
	if evt.HeadSHA != "head-b" {
		t.Fatalf("event = %+v", evt)
	}
	// One change, one event: the pre-refactor per-subscription pump emitted
	// one copy per caller on the same channel.
	expectNoPRUpdate(t, events, "duplicate emit for the second subscriber")

	// Releasing one caller leaves the pump running for the other.
	if err := app.UnsubscribePRUpdates(context.Background(), subA.ID); err != nil {
		t.Fatalf("unsubscribe A: %v", err)
	}
	if refs, active, _, present := prPumpState(app, subA.PRKey); !present || refs != 1 || active != 1 {
		t.Fatalf("after releasing A: refs=%d active=%d present=%v, want 1/1/true", refs, active, present)
	}
	app.prUpdates.mu.Lock()
	pump := app.prUpdates.pumps[subA.PRKey]
	app.prUpdates.mu.Unlock()
	if err := app.UnsubscribePRUpdates(context.Background(), subB.ID); err != nil {
		t.Fatalf("unsubscribe B: %v", err)
	}
	if _, _, _, present := prPumpState(app, subA.PRKey); present {
		t.Fatalf("pump survived its last subscriber")
	}
	// The last release stamps the pump dead under the store lock, so a poll
	// it still has in flight cannot stamp state after a replacement exists.
	app.prUpdates.mu.Lock()
	dead := pump.DeadLocked()
	app.prUpdates.mu.Unlock()
	if !dead {
		t.Fatalf("released pump was not stamped dead")
	}
	app.prUpdates.wg.Wait()
}

// TestSubscribePRUpdatesJoinerDoesNotFetch: one PR is one poll stream AND
// one snapshot. A joiner that fetched its own doubled the forge traffic
// for every second pane, and — worse — could be handed an observation
// nobody else on that pump has, which is exactly the divergence the shared
// pump exists to prevent.
func TestSubscribePRUpdatesJoinerDoesNotFetch(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = time.Hour
	var fetches atomic.Int32
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		fetches.Add(1)
		return prUpdateSnapshot{Detail: gitops.PRDetail{
			Number:  got.Number,
			HeadSHA: fmt.Sprintf("head-%d", fetches.Load()),
		}}, nil
	}

	first, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe A: %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("the pump-creating subscribe made %d fetches, want 1", got)
	}

	second, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe B: %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("a joiner fetched: %d forge fetches total, want 1", got)
	}
	// The fetch stub answers differently every call, so an identical head
	// here can only mean the joiner took the pump's snapshot.
	if second.HeadSHA != first.HeadSHA {
		t.Fatalf("joiner headSHA = %q, want the pump's %q", second.HeadSHA, first.HeadSHA)
	}

	for _, id := range []string{first.ID, second.ID} {
		if err := app.UnsubscribePRUpdates(context.Background(), id); err != nil {
			t.Fatalf("unsubscribe: %v", err)
		}
	}
	app.prUpdates.wg.Wait()
}

// TestCreatePRUpdatePumpReconcilesAConcurrentPump: the fetch on the
// pump-creating path runs without the lock, so another caller can register
// the pump in between. The loser must JOIN it and take ITS snapshot —
// keeping the one it fetched would put two subscribers of one pump on two
// different observations, however narrowly they raced.
func TestCreatePRUpdatePumpReconcilesAConcurrentPump(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = time.Hour
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a"}}, nil
	}

	ciPolled := make(chan struct{}, 1)
	app.setTestEmitHook(func(name string, _ any) {
		if name == "pr:ci_updated" {
			ciPolled <- struct{}{}
		}
	})
	winner, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	// The pump's first CI poll stamps its state; after it the pump is
	// quiet for the hour-long interval.
	select {
	case <-ciPolled:
	case <-time.After(2 * time.Second):
		t.Fatal("the pump's first CI poll never landed")
	}
	app.prUpdates.mu.Lock()
	liveSeq := app.prUpdates.pumps[winner.PRKey].seq
	app.prUpdates.mu.Unlock()

	// The loser finished its own fetch a moment later; the pump is already
	// there when it takes the lock.
	loser := prUpdateSnapshot{Detail: gitops.PRDetail{Number: testPR.Number, HeadSHA: "head-from-the-loser"}}
	encoded, err := encodePRUpdateSnapshot(loser)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	ref, start, err := app.createPRUpdatePump(testPR, winner.PRKey, loser, encoded, prForgeFailure{}, testConnection(t, connCtx(t)))
	if err != nil {
		t.Fatalf("createPRUpdatePump: %v", err)
	}
	if start != nil {
		t.Fatal("createPRUpdatePump started a second pump for one PR")
	}
	if ref.snapshot.Detail.HeadSHA != "head-a" {
		t.Fatalf("loser kept its own snapshot (%q), want the live pump's", ref.snapshot.Detail.HeadSHA)
	}
	if ref.seq != liveSeq {
		t.Fatalf("loser's seq = %d, want the live pump's %d", ref.seq, liveSeq)
	}
	if refs, active, _, present := prPumpState(app, winner.PRKey); !present || refs != 2 || active != 2 {
		t.Fatalf("pump refs=%d active=%d present=%v, want 2/2/true", refs, active, present)
	}

	for _, handle := range []string{ref.id, winner.ID} {
		if err := app.UnsubscribePRUpdates(context.Background(), handle); err != nil {
			t.Fatalf("unsubscribe: %v", err)
		}
	}
	app.prUpdates.wg.Wait()
}

func TestSubscribePRUpdatesReleasesOnConnectionClose(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = time.Hour
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a"}}, nil
	}
	// Mimics the per-connection ctx the transport layer installs: when the
	// WS connection ends, RunCleanups releases whatever it held.
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	sub, err := app.SubscribePRUpdates(ctx, testPR)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if _, _, _, present := prPumpState(app, sub.PRKey); !present {
		t.Fatalf("pump should be tracked after Subscribe")
	}

	state.RunCleanups()

	if _, _, _, present := prPumpState(app, sub.PRKey); present {
		t.Fatalf("connection cleanup did not release subscription %q", sub.ID)
	}
	// Idempotent: an explicit unsubscribe afterwards is a no-op.
	if err := app.UnsubscribePRUpdates(context.Background(), sub.ID); err != nil {
		t.Fatalf("Unsubscribe after connection cleanup: %v", err)
	}
	app.prUpdates.wg.Wait()
}

// prUpdatesConnectionTie is SubscribePRUpdates' row of connectionTieChecks:
// a handle on the PR's pump, released by any caller.
func prUpdatesConnectionTie(t *testing.T) connectionTie {
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = time.Hour
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a"}}, nil
	}
	lifetime := newCountedLifetime()
	app.appCtx = lifetime
	t.Cleanup(app.closePRUpdatePumps)
	return connectionTie{
		open: func(ctx context.Context) (string, error) {
			sub, err := app.SubscribePRUpdates(ctx, testPR)
			return sub.ID, err
		},
		// The handle and its pump's lifetime context.
		held: func() int {
			app.prUpdates.mu.Lock()
			defer app.prUpdates.mu.Unlock()
			return len(app.prUpdates.handles) + lifetime.count()
		},
		unit:      2,
		release:   app.UnsubscribePRUpdates,
		anyCaller: true,
		key:       prUpdatesCleanupKey,
	}
}

func TestPRUpdatePollingPausesWhileInactiveAndCatchesUpOnResume(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = 5 * time.Millisecond
	var calls atomic.Int32
	var changed atomic.Bool
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		calls.Add(1)
		head := "head-a"
		if changed.Load() {
			head = "head-b"
		}
		return prUpdateSnapshot{
			Detail: gitops.PRDetail{Number: got.Number, HeadSHA: head, Mergeability: gitops.MergeabilityChecking},
		}, nil
	}
	events := capturePRUpdates(t, app)

	sub, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("SubscribePRUpdates: %v", err)
	}
	defer func() {
		if err := app.UnsubscribePRUpdates(context.Background(), sub.ID); err != nil {
			t.Fatalf("UnsubscribePRUpdates: %v", err)
		}
		app.prUpdates.wg.Wait()
	}()

	if err := app.SetPRUpdatesActive(sub.ID, false); err != nil {
		t.Fatalf("SetPRUpdatesActive(false): %v", err)
	}
	// A tick already past the paused check may still complete one fetch;
	// let it drain, then require the count to hold across many intervals.
	// The ticker is real and a paused pump signals nothing, so the window
	// is real time.
	settlePumps(t, app)
	before := calls.Load()
	time.Sleep(60 * time.Millisecond)
	if after := calls.Load(); after != before {
		t.Fatalf("paused pump kept polling: calls %d -> %d", before, after)
	}

	changed.Store(true)
	if err := app.SetPRUpdatesActive(sub.ID, true); err != nil {
		t.Fatalf("SetPRUpdatesActive(true): %v", err)
	}
	if evt := awaitPRUpdate(t, events, "catch-up poll after resume"); evt.HeadSHA != "head-b" {
		t.Fatalf("event = %+v", evt)
	}
}

// TestSetPRUpdatesActiveComposesAcrossSubscribers drives the whole
// on/off matrix for a SHARED pump. Visibility is per subscriber but the
// pump is per PR, so it must poll while ANY subscriber is active and only
// stop once every one of them has gone quiet — and a repeated report in
// the same direction must not shift the count either way.
func TestSetPRUpdatesActiveComposesAcrossSubscribers(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = 5 * time.Millisecond
	var calls atomic.Int32
	fetched := make(chan struct{}, 1)
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		calls.Add(1)
		select {
		case fetched <- struct{}{}:
		default:
		}
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a"}}, nil
	}
	// polls waits for a fetch after any signalled before the call.
	polls := func() bool {
		select {
		case <-fetched:
		default:
		}
		select {
		case <-fetched:
			return true
		case <-time.After(3 * time.Second):
			return false
		}
	}
	// idle reports no fetch across many intervals once an in-flight one
	// drains; an absence has no event to wait for, so the window is real
	// time.
	idle := func() bool {
		settlePumps(t, app)
		before := calls.Load()
		time.Sleep(40 * time.Millisecond)
		return calls.Load() == before
	}

	subA, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe A: %v", err)
	}
	subB, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe B: %v", err)
	}
	defer func() {
		_ = app.UnsubscribePRUpdates(context.Background(), subA.ID)
		_ = app.UnsubscribePRUpdates(context.Background(), subB.ID)
		app.prUpdates.wg.Wait()
	}()

	// One hidden client must not stop the pump for the visible one.
	if err := app.SetPRUpdatesActive(subA.ID, false); err != nil {
		t.Fatalf("A inactive: %v", err)
	}
	if _, active, paused, _ := prPumpState(app, subA.PRKey); active != 1 || paused {
		t.Fatalf("after A hidden: active=%d paused=%v, want 1/false", active, paused)
	}
	if !polls() {
		t.Fatal("pump paused while a subscriber was still active")
	}

	// Repeating the same report is idempotent: the second call must not
	// decrement a vote A already spent.
	if err := app.SetPRUpdatesActive(subA.ID, false); err != nil {
		t.Fatalf("A inactive twice: %v", err)
	}
	if _, active, paused, _ := prPumpState(app, subA.PRKey); active != 1 || paused {
		t.Fatalf("after A hidden twice: active=%d paused=%v, want 1/false", active, paused)
	}

	// Every subscriber hidden: now it stops.
	if err := app.SetPRUpdatesActive(subB.ID, false); err != nil {
		t.Fatalf("B inactive: %v", err)
	}
	if _, active, paused, _ := prPumpState(app, subA.PRKey); active != 0 || !paused {
		t.Fatalf("after both hidden: active=%d paused=%v, want 0/true", active, paused)
	}
	if !idle() {
		t.Fatal("pump kept polling with every subscriber hidden")
	}

	// off -> on for the subscriber that went quiet first resumes it.
	if err := app.SetPRUpdatesActive(subA.ID, true); err != nil {
		t.Fatalf("A active again: %v", err)
	}
	if _, active, paused, _ := prPumpState(app, subA.PRKey); active != 1 || paused {
		t.Fatalf("after A visible again: active=%d paused=%v, want 1/false", active, paused)
	}
	if !polls() {
		t.Fatal("pump stayed paused after a subscriber became visible again")
	}

	// A subscriber that leaves while ACTIVE releases its vote: the pump
	// pauses because the only one left is hidden.
	if err := app.UnsubscribePRUpdates(context.Background(), subA.ID); err != nil {
		t.Fatalf("unsubscribe A: %v", err)
	}
	if _, active, paused, present := prPumpState(app, subB.PRKey); !present || active != 0 || !paused {
		t.Fatalf("after active subscriber left: active=%d paused=%v present=%v, want 0/true/true", active, paused, present)
	}
	if !idle() {
		t.Fatal("pump kept polling for a hidden subscriber after the visible one left")
	}
}

// TestSubscribingToAPausedPumpWakesIt covers the transition the
// compose-across-subscribers matrix above does not: the resume is caused by
// a NEW subscriber rather than by an existing one's visibility flip. Both
// unpause the pump, so both owe it the same nudge — without one, the pane
// that just opened waits out a full poll interval (45s in production)
// staring at whatever the last visible client saw.
func TestSubscribingToAPausedPumpWakesIt(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = 400 * time.Millisecond
	var changed atomic.Bool
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		head := "head-a"
		if changed.Load() {
			head = "head-b"
		}
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: head}}, nil
	}
	events := capturePRUpdates(t, app)

	subA, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe A: %v", err)
	}
	if err := app.SetPRUpdatesActive(subA.ID, false); err != nil {
		t.Fatalf("A hidden: %v", err)
	}
	// Let a tick elapse while paused so there is a catch-up poll owed. The
	// owed poll is the pump goroutine's own state and the ticker is real, so
	// the wait is real time.
	time.Sleep(500 * time.Millisecond)

	changed.Store(true)
	woke := time.Now()
	subB, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe B onto a paused pump: %v", err)
	}
	defer func() {
		_ = app.UnsubscribePRUpdates(context.Background(), subA.ID)
		_ = app.UnsubscribePRUpdates(context.Background(), subB.ID)
		app.prUpdates.wg.Wait()
	}()

	evt := awaitPRUpdate(t, events, "catch-up poll after a new subscriber unpaused the pump")
	if evt.HeadSHA != "head-b" {
		t.Fatalf("event = %+v", evt)
	}
	if waited := time.Since(woke); waited > 200*time.Millisecond {
		t.Fatalf("new subscriber waited %v for the next tick instead of waking the pump", waited)
	}
}

// TestSubscribePRUpdatesRefusesADyingPump: a pump whose goroutine has begun
// tearing down polls nothing ever again, so a caller must not be handed a
// reference on it — it would get a subscription that never emits and a
// visibility vote nothing reads. The fresh pump takes the map entry, and the
// dying one's own drop releases exactly the handles that referenced IT.
func TestSubscribePRUpdatesRefusesADyingPump(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = time.Hour
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a"}}, nil
	}

	first, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// Stand in for the goroutine's teardown having begun: the pump is
	// stopped but its drop may not have removed it from the map yet.
	app.prUpdates.mu.Lock()
	dying := app.prUpdates.pumps[first.PRKey]
	if dying == nil {
		app.prUpdates.mu.Unlock()
		t.Fatalf("no pump tracked for %q after Subscribe", first.PRKey)
	}
	dying.StopLocked()
	app.prUpdates.mu.Unlock()

	second, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe onto a dying pump: %v", err)
	}

	app.prUpdates.mu.Lock()
	fresh := app.prUpdates.pumps[first.PRKey]
	held := app.prUpdates.handles[second.ID]
	app.prUpdates.mu.Unlock()
	if fresh == dying {
		t.Fatalf("Subscribe shared the dying pump instead of minting a fresh one")
	}
	if held == nil || held.pump != fresh {
		t.Fatalf("the new handle does not reference the fresh pump")
	}

	// The dying pump's own drop must take only what belonged to IT.
	app.dropPRUpdatePump(dying)

	app.prUpdates.mu.Lock()
	stillMapped := app.prUpdates.pumps[first.PRKey]
	stillHeld, ok := app.prUpdates.handles[second.ID]
	_, staleHeld := app.prUpdates.handles[first.ID]
	app.prUpdates.mu.Unlock()
	if stillMapped != fresh {
		t.Fatalf("the dying pump's drop evicted its successor")
	}
	if !ok || stillHeld.pump != fresh {
		t.Fatalf("the dying pump's drop released a handle it did not own")
	}
	if staleHeld {
		t.Fatalf("the dying pump's own handle survived its drop")
	}

	if err := app.UnsubscribePRUpdates(context.Background(), second.ID); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}
	if _, _, _, present := prPumpState(app, first.PRKey); present {
		t.Fatalf("fresh pump survived its last unsubscribe")
	}
	app.prUpdates.wg.Wait()
}

// TestPollPRUpdateStoresNothingOnADeadPump: per PR key, sequence order has
// to equal content order — the frontend ranks frames against the seq its
// subscribe returned and drops anything at or below it. A detached pump's
// in-flight poll started BEFORE its replacement's, so a stamp taken after
// the replacement exists would let an older observation outrank a newer one.
// Both critical sections therefore refuse a dead pump: no store, no stamp,
// no emit — which is what keeps successive pumps' live windows from
// overlapping for a key.
func TestPollPRUpdateStoresNothingOnADeadPump(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = time.Hour
	var fetchErr error
	head := "head-a"
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		if fetchErr != nil {
			return prUpdateSnapshot{}, fetchErr
		}
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: head}}, nil
	}

	sub, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	app.prUpdates.mu.Lock()
	pump := app.prUpdates.pumps[sub.PRKey]
	app.prUpdates.mu.Unlock()
	if pump == nil {
		t.Fatalf("no pump tracked for %q after Subscribe", sub.PRKey)
	}

	// Stand in for the goroutine's teardown having begun while this poll's
	// fetch was already out on the wire.
	app.prUpdates.mu.Lock()
	pump.StopLocked()
	globalSeq := app.prUpdates.seq
	pumpSeq := pump.seq
	last := string(pump.last)
	app.prUpdates.mu.Unlock()

	assertUnstamped := func(phase string) {
		t.Helper()
		app.prUpdates.mu.Lock()
		defer app.prUpdates.mu.Unlock()
		if app.prUpdates.seq != globalSeq {
			t.Fatalf("%s: global seq moved %d -> %d", phase, globalSeq, app.prUpdates.seq)
		}
		if pump.seq != pumpSeq {
			t.Fatalf("%s: pump seq moved %d -> %d", phase, pumpSeq, pump.seq)
		}
		if string(pump.last) != last {
			t.Fatalf("%s: dead pump stored a snapshot: %s", phase, pump.last)
		}
		if pump.fail.failing() {
			t.Fatalf("%s: dead pump stored an error: %+v", phase, pump.fail)
		}
	}

	// A snapshot that WOULD have been a change on a live pump.
	head = "head-b"
	if evt, changed := app.pollPRUpdate(pump.Context(), pump); changed {
		t.Fatalf("dead pump published a snapshot change: %+v", evt)
	}
	assertUnstamped("snapshot path")

	// And a failure, which stamps through a second critical section.
	fetchErr = errors.New("gh: boom")
	if evt, changed := app.pollPRUpdate(pump.Context(), pump); changed {
		t.Fatalf("dead pump published a failure: %+v", evt)
	}
	assertUnstamped("error path")

	if err := app.UnsubscribePRUpdates(context.Background(), sub.ID); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}
	app.prUpdates.wg.Wait()
}

// TestSubscribePRUpdatesCapsOutstandingHandles: every distinct PR behind a
// handle costs a goroutine that sends forge requests every tick, so the handle map
// is bounded rather than trusting callers to unsubscribe. The refusal is
// typed — retrying the same call never fixes it.
func TestSubscribePRUpdatesCapsOutstandingHandles(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = time.Hour
	var fetches atomic.Int32
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		fetches.Add(1)
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a"}}, nil
	}
	ids := make([]string, 0, maxPRUpdateHandles)
	defer func() {
		for _, id := range ids {
			_ = app.UnsubscribePRUpdates(context.Background(), id)
		}
		app.prUpdates.wg.Wait()
	}()

	for i := 0; i < maxPRUpdateHandles; i++ {
		sub, err := app.SubscribePRUpdates(connCtx(t), testPR)
		if err != nil {
			t.Fatalf("subscribe %d: %v", i, err)
		}
		ids = append(ids, sub.ID)
	}
	if _, err := app.SubscribePRUpdates(connCtx(t), testPR); !errors.Is(err, ErrTooManyPRUpdateSubscriptions) {
		t.Fatalf("subscribe past the cap = %v, want ErrTooManyPRUpdateSubscriptions", err)
	}

	// The refusal costs nothing. A cold PR at the cap must be turned away
	// before the forge fetch, not after: the fetch is the expensive part
	// (a forge request per call), so checking capacity afterwards would
	// let a capped caller keep paying full price on every retry.
	fresh := gitops.PRReference{Forge: "github", Host: "github.com", Namespace: "owner", Repo: "repo", Number: 10}
	before := fetches.Load()
	if _, err := app.SubscribePRUpdates(connCtx(t), fresh); !errors.Is(err, ErrTooManyPRUpdateSubscriptions) {
		t.Fatalf("cold subscribe past the cap = %v, want ErrTooManyPRUpdateSubscriptions", err)
	}
	if got := fetches.Load() - before; got != 0 {
		t.Fatalf("a refused subscribe ran %d forge fetches, want 0", got)
	}

	// Releasing one makes room again — the cap bounds what is HELD, not how
	// many subscriptions a session may make over its lifetime.
	if err := app.UnsubscribePRUpdates(context.Background(), ids[0]); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}
	ids = ids[1:]
	sub, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe after releasing one: %v", err)
	}
	ids = append(ids, sub.ID)
}

// settleResumedPump waits until the pump goroutine has taken the wake a
// resume queued, then settles the pumps: the goroutine finishes handling the
// wake before it serves the settle request.
func settleResumedPump(t *testing.T, app *App, prKey string) {
	t.Helper()
	app.prUpdates.mu.Lock()
	pump := app.livePRUpdatePumpLocked(prKey)
	app.prUpdates.mu.Unlock()
	if pump == nil {
		t.Fatal("no live pump for the subscription")
	}
	waitfor.Until(t, "the pump to take its wake", func() bool { return len(pump.Wake()) == 0 })
	settlePumps(t, app)
}

func TestPRUpdateResumeWithoutMissedTickDoesNotPoll(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = 300 * time.Millisecond
	var calls atomic.Int32
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		calls.Add(1)
		return prUpdateSnapshot{
			Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a", Mergeability: gitops.MergeabilityChecking},
		}, nil
	}

	sub, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("SubscribePRUpdates: %v", err)
	}
	defer func() {
		if err := app.UnsubscribePRUpdates(context.Background(), sub.ID); err != nil {
			t.Fatalf("UnsubscribePRUpdates: %v", err)
		}
		app.prUpdates.wg.Wait()
	}()

	// Quick hide/show flip well inside one interval: no tick was missed,
	// so resume must not spend a fetch.
	if err := app.SetPRUpdatesActive(sub.ID, false); err != nil {
		t.Fatalf("SetPRUpdatesActive(false): %v", err)
	}
	if err := app.SetPRUpdatesActive(sub.ID, true); err != nil {
		t.Fatalf("SetPRUpdatesActive(true): %v", err)
	}
	settleResumedPump(t, app, sub.PRKey)
	if got := calls.Load(); got != 1 {
		t.Fatalf("resume without missed tick polled: calls = %d (want 1, the subscribe fetch)", got)
	}
}

// TestPRUpdateFetchFailureSurfacesOnTheEvent pins the doctrine: a forge that
// stops answering is state the reviewer must see on the PR, not a line in a
// log nobody reads. It is emitted once per distinct failure (a poller
// hammering a dead `gh` must not spray the wire) and cleared by the first
// recovery, even when the recovered snapshot is byte-identical to the last
// one broadcast.
func TestPRUpdateFetchFailureSurfacesOnTheEvent(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = 5 * time.Millisecond
	var failing atomic.Bool
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		if failing.Load() {
			return prUpdateSnapshot{}, errors.New("gh: could not reach github.com")
		}
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a"}}, nil
	}
	events := capturePRUpdates(t, app)

	sub, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("SubscribePRUpdates: %v", err)
	}
	defer func() {
		_ = app.UnsubscribePRUpdates(context.Background(), sub.ID)
		app.prUpdates.wg.Wait()
	}()

	failing.Store(true)
	evt := awaitPRUpdate(t, events, "fetch failure emit")
	if evt.PRKey != sub.PRKey || evt.Error == "" {
		t.Fatalf("failure event = %+v", evt)
	}
	// The forge's own error text never reaches the wire: it can carry
	// request URLs and response bodies, and this frame goes to every
	// subscriber of the PR. Only a caller-safe summary plus the correlation
	// id that finds the full text in the server log.
	if strings.Contains(evt.Error, "could not reach github.com") {
		t.Fatalf("raw forge error reached the wire: %q", evt.Error)
	}
	if !strings.HasPrefix(evt.Error, "failed to refresh pull request (id: ") {
		t.Fatalf("failure message = %q, want the caller-safe summary + correlation id", evt.Error)
	}
	// Same failure every tick — one event, not one per tick.
	expectNoPRUpdate(t, events, "repeated identical failure")

	failing.Store(false)
	recovered := awaitPRUpdate(t, events, "recovery emit")
	if recovered.Error != "" || recovered.HeadSHA != "head-a" {
		t.Fatalf("recovery event = %+v", recovered)
	}
	expectNoPRUpdate(t, events, "unchanged snapshot after recovery")
}

// TestPRUpdateJoinCarriesTheActivePumpError closes the joiner's blind spot:
// identical failures are deduped, so a subscriber that arrives during an
// outage gets NO frame of its own. Without the pump's active failure on the
// subscribe result it would render the pump's stale snapshot with no banner
// until the forge recovered or started failing differently.
func TestPRUpdateJoinCarriesTheActivePumpError(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = 5 * time.Millisecond
	var failing atomic.Bool
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		if failing.Load() {
			return prUpdateSnapshot{}, errors.New("gh: could not reach github.com")
		}
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a"}}, nil
	}
	events := capturePRUpdates(t, app)

	first, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if first.Error != "" {
		t.Fatalf("healthy pump handed a joiner an error: %q", first.Error)
	}

	failing.Store(true)
	evt := awaitPRUpdate(t, events, "fetch failure emit")
	joined, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe during outage: %v", err)
	}
	// The same string the subscribers already here are showing, so two panes
	// on one PR cannot disagree about whether it is failing.
	if joined.Error != evt.Error {
		t.Fatalf("joined error = %q, want the emitted %q", joined.Error, evt.Error)
	}
	if strings.Contains(joined.Error, "could not reach github.com") {
		t.Fatalf("raw forge error reached the wire: %q", joined.Error)
	}
	// The failure does not blank what the pump last observed.
	if joined.HeadSHA != "head-a" {
		t.Fatalf("joined headSHA = %q, want the pump's last good observation", joined.HeadSHA)
	}

	failing.Store(false)
	if recovered := awaitPRUpdate(t, events, "recovery emit"); recovered.Error != "" {
		t.Fatalf("recovery event = %+v", recovered)
	}
	third, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe after recovery: %v", err)
	}
	if third.Error != "" {
		t.Fatalf("a joiner after recovery carries a stale error: %q", third.Error)
	}

	for _, id := range []string{first.ID, joined.ID, third.ID} {
		if err := app.UnsubscribePRUpdates(context.Background(), id); err != nil {
			t.Fatalf("unsubscribe: %v", err)
		}
	}
	app.prUpdates.wg.Wait()
}

// TestPRUpdateJoinCarriesThePumpSequence pins the ordering a subscriber
// needs to close the join→push handoff race: it reads the pump's state under
// the mutex, but its alias for "pr:updated" is only installed once the
// response gets home. A frame emitted in that window routes nowhere, and the
// pump does not re-emit until the PR moves again. The sequence is what lets
// the subscriber replay exactly the frames its reference does not already
// account for.
func TestPRUpdateJoinCarriesThePumpSequence(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = 5 * time.Millisecond
	var head atomic.Value
	head.Store("head-a")
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		return prUpdateSnapshot{Detail: gitops.PRDetail{
			Number:  got.Number,
			HeadSHA: head.Load().(string),
		}}, nil
	}
	events := capturePRUpdates(t, app)

	first, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if first.Seq == 0 {
		t.Fatal("a fresh pump handed out seq 0, which orders below every frame")
	}

	head.Store("head-b")
	changed := awaitPRUpdate(t, events, "changed snapshot emit")
	if changed.Seq <= first.Seq {
		t.Fatalf("frame seq %d does not outrank the reference it postdates (%d)", changed.Seq, first.Seq)
	}

	// A joiner is handed the state that emit published, stamped with the
	// same sequence — so replaying that frame over it would be a no-op, and
	// the guard skips it.
	joined, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if joined.Seq != changed.Seq {
		t.Fatalf("joined seq = %d, want the emitted frame's %d", joined.Seq, changed.Seq)
	}
	if joined.HeadSHA != "head-b" {
		t.Fatalf("joined headSHA = %q, want head-b", joined.HeadSHA)
	}

	head.Store("head-c")
	later := awaitPRUpdate(t, events, "second change emit")
	if later.Seq <= joined.Seq {
		t.Fatalf("frame seq %d does not outrank the join it postdates (%d)", later.Seq, joined.Seq)
	}

	for _, id := range []string{first.ID, joined.ID} {
		if err := app.UnsubscribePRUpdates(context.Background(), id); err != nil {
			t.Fatalf("unsubscribe: %v", err)
		}
	}
	app.prUpdates.wg.Wait()
}

func TestSetPRUpdatesActiveUnknownIDIsNoOp(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	if err := app.SetPRUpdatesActive("nope", true); err != nil {
		t.Fatalf("SetPRUpdatesActive: %v", err)
	}
}

func TestPRUpdateKeyMatchesTheFrontendSourceKey(t *testing.T) {
	t.Parallel()
	// The frontend's PR sourceKey is "pr:" + this key; one spelling of
	// "which PR" on both sides of the wire.
	cases := []struct {
		pr   gitops.PRReference
		want string
	}{
		{gitops.PRReference{Forge: "github", Host: "github.com", Namespace: "owner", Repo: "repo", Number: 5}, "github:owner/repo:5"},
		{gitops.PRReference{Forge: "gitlab", Host: "gitlab.com", Namespace: "group/sub", Repo: "repo", Number: 12}, "gitlab:group/sub/repo:12"},
		{gitops.PRReference{Forge: "github", Host: "ghe.example.com", Namespace: "owner", Repo: "repo", Number: 5}, "github@ghe.example.com:owner/repo:5"},
		{gitops.PRReference{Forge: "gitlab", Host: "gitlab.example.com:8443", Namespace: "group/sub", Repo: "repo", Number: 12}, "gitlab@gitlab.example.com:8443:group/sub/repo:12"},
	}
	for _, tt := range cases {
		if got := prUpdateKey(tt.pr); got != tt.want {
			t.Fatalf("prUpdateKey(%+v) = %q, want %q", tt.pr, got, tt.want)
		}
	}
}

// GitLab reports a merge request it just created with no base tip until it
// has computed the diff, and the review waits on that tip. The pump polls on
// the retry schedule rather than the hour-long interval until a snapshot
// carries it, and stops once one does.
func TestPRUpdatePumpRetriesUntilTheBaseTipArrives(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = time.Hour
	app.prUpdates.retryBase = 5 * time.Millisecond
	var preparing atomic.Bool
	preparing.Store(true)
	var fetches atomic.Int32
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		fetches.Add(1)
		detail := gitops.PRDetail{Number: got.Number, HeadSHA: "head-a", BaseRefSHA: "base-a"}
		if preparing.Load() {
			detail.BaseRefSHA = ""
		}
		return prUpdateSnapshot{Detail: detail}, nil
	}
	events := capturePRUpdates(t, app)

	sub, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer func() {
		_ = app.UnsubscribePRUpdates(context.Background(), sub.ID)
		app.prUpdates.wg.Wait()
	}()
	if sub.Detail.BaseRefSHA != "" {
		t.Fatalf("subscribe base tip = %q, want none yet", sub.Detail.BaseRefSHA)
	}
	// The subscribe read once; the retry schedule keeps reading.
	waitfor.Within(t, 5*time.Second, "the retry schedule to poll while the base tip is missing", func() bool { return fetches.Load() >= 4 })
	expectNoPRUpdate(t, events, "unchanged polls while the base tip is missing")

	preparing.Store(false)
	filled := awaitPRUpdate(t, events, "base tip arrived")
	if filled.Detail.BaseRefSHA != "base-a" {
		t.Fatalf("update base tip = %q, want base-a", filled.Detail.BaseRefSHA)
	}
	// The retry timer is the pump goroutine's own and real, so a retry
	// left armed shows only across a real-time window.
	settled := fetches.Load()
	time.Sleep(100 * time.Millisecond)
	if got := fetches.Load(); got != settled {
		t.Fatalf("fetches after the base tip arrived = %d, want none on an hour interval", got-settled)
	}
}

// TestSubscribePRUpdatesSurvivesAFailingFirstFetch pins boot-time
// resilience: the first forge call for a PR failing (a DNS lookup timing
// out before the resolver is up) must not fail the subscribe and leave the
// pane with nothing that will ever retry. The pump is created carrying the
// failure, retries on the fast schedule rather than the poll interval, and
// the recovery frame brings the first snapshot.
func TestSubscribePRUpdatesSurvivesAFailingFirstFetch(t *testing.T) {
	t.Parallel()
	app := NewApp()
	stubPRCIFetch(app)
	app.prUpdates.interval = 2 * time.Second
	app.prUpdates.retryBase = 5 * time.Millisecond
	var failing atomic.Bool
	failing.Store(true)
	app.prUpdates.fetchFn = func(_ context.Context, got gitops.PRReference) (prUpdateSnapshot, error) {
		if failing.Load() {
			return prUpdateSnapshot{}, errors.New("glab: lookup gitlab.com: i/o timeout")
		}
		return prUpdateSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a"}}, nil
	}
	events := capturePRUpdates(t, app)

	sub, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("a failing first fetch failed the subscribe: %v", err)
	}
	defer func() {
		_ = app.UnsubscribePRUpdates(context.Background(), sub.ID)
		app.prUpdates.wg.Wait()
	}()
	if !strings.HasPrefix(sub.Error, "failed to refresh pull request (id: ") || sub.HeadSHA != "" || sub.Detail.Number != 0 {
		t.Fatalf("subscribe result = %+v, want the caller-safe failure and no snapshot", sub)
	}
	if strings.Contains(sub.Error, "i/o timeout") {
		t.Fatalf("raw forge error reached the wire: %q", sub.Error)
	}
	// Identical failures on the retries emit nothing.
	expectNoPRUpdate(t, events, "repeated identical first failure")

	// A joiner during the outage sees the same failure.
	joined, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("join during outage: %v", err)
	}
	if joined.Error != sub.Error {
		t.Fatalf("joined error = %q, want %q", joined.Error, sub.Error)
	}

	started := time.Now()
	failing.Store(false)
	recovered := awaitPRUpdate(t, events, "recovery emit")
	if recovered.Error != "" || recovered.HeadSHA != "head-a" {
		t.Fatalf("recovery event = %+v", recovered)
	}
	// The retry schedule, not the poll interval, brought the recovery.
	if elapsed := time.Since(started); elapsed >= app.prUpdates.interval {
		t.Fatalf("recovery took %v, want under the %v poll interval", elapsed, app.prUpdates.interval)
	}
	third, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("subscribe after recovery: %v", err)
	}
	if third.Error != "" || third.HeadSHA != "head-a" {
		t.Fatalf("joiner after recovery = %+v", third)
	}
	for _, id := range []string{joined.ID, third.ID} {
		if err := app.UnsubscribePRUpdates(context.Background(), id); err != nil {
			t.Fatalf("unsubscribe: %v", err)
		}
	}
}
