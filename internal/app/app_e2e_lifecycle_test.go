package app

import (
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil/mockexec"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/sessionruntime"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/workgroup"

	"github.com/google/uuid"
)

// --- Event capture plumbing for E2E tests ---

// capturedEvent is a single Wails-bound emission intercepted for assertions.
type capturedEvent struct {
	Name string
	Data any
}

// capturedEventBus is a thread-safe sink for events emitted via the triage
// emit function and the router's SetEventHook observer. Tests can Next()
// the channel to read events in order.
//
// Wire emissions go into `ch` under their real event name. Router
// eventHook callbacks are recorded under the synthetic name
// "provider:event" so tests that synchronize on a routing-pipeline step
// (EventTurnComplete, EventInit, EventTextDelta, etc.) can read through
// nextProviderEventOfKind. This keeps the hook private to tests while
// preserving the pre-migration test-bus API.
type capturedEventBus struct {
	mu  sync.Mutex
	ch  chan capturedEvent
	all []capturedEvent
	// tap, when set, sees each router emission as a.emit's taps would.
	tap func(eventchan.Event)
}

func newCapturedEventBus() *capturedEventBus {
	return &capturedEventBus{ch: make(chan capturedEvent, 256)}
}

func (b *capturedEventBus) emit(name string, data any) {
	b.mu.Lock()
	b.all = append(b.all, capturedEvent{Name: name, Data: data})
	b.mu.Unlock()
	// Drop if the channel is full so tests do not block Wails emission.
	select {
	case b.ch <- capturedEvent{Name: name, Data: data}:
	default:
	}
}

// emitChannel is the triage.Router emit callback: same recorder, typed
// channel. Two methods rather than one because testEmitHook observes
// a.emit's wire spelling (a string) while the router emits eventchan
// constants.
func (b *capturedEventBus) emitChannel(evt eventchan.Event) {
	b.mu.Lock()
	tap := b.tap
	b.mu.Unlock()
	if tap != nil {
		tap(evt)
	}
	b.emit(evt.Name().String(), evt.Data())
}

// triageRouter builds the router setupE2EAppWithStore gives app, with
// promptRoute app.routeWorkerPrompt: over its store with the App's
// flush-queue callbacks and promptRoute, as production's carries, but with
// dispatch held (holdFlushQueue), so queued messages stay in triage until a
// test resumes it (resumeFlushDispatch). It emits into b and reports every
// event it handles to b (observeRouterEvent).
func (b *capturedEventBus) triageRouter(app *App, promptRoute func(threadID string) *provider.PromptRoute) *triage.Router {
	cfg := app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: b.emitChannel, PromptRoute: promptRoute})
	cfg.FlushDispatcher = nil
	r := triage.NewRouter(cfg)
	r.SetEventHook(b.observeRouterEvent)
	return r
}

// observeRouterEvent is the router.SetEventHook callback. Each Handle
// call pipes its incoming ProviderEvent through here AFTER the routing
// switch returns, giving tests a deterministic sync point without a
// wire-channel emission. The synthetic "provider:event" name keeps
// nextProviderEventOfKind unchanged.
func (b *capturedEventBus) observeRouterEvent(evt provider.ProviderEvent) {
	b.emit("provider:event", evt)
}

// next reads the next event off the channel with a timeout. Fails the test if
// nothing arrives in time.
func (b *capturedEventBus) next(t *testing.T, d time.Duration) capturedEvent {
	t.Helper()
	select {
	case e := <-b.ch:
		return e
	case <-time.After(d):
		b.mu.Lock()
		recent := append([]capturedEvent(nil), b.all...)
		b.mu.Unlock()
		t.Fatalf("timed out waiting for event (captured so far: %d): %s", len(recent), summarizeEvents(recent))
		return capturedEvent{}
	}
}

// nextOfKind waits until an event of the given name arrives, or fails on
// timeout. Intermediate events are discarded from the channel (but still
// retained in the `all` log for diagnostics).
func (b *capturedEventBus) nextOfKind(t *testing.T, name string, d time.Duration) capturedEvent {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			b.mu.Lock()
			recent := append([]capturedEvent(nil), b.all...)
			b.mu.Unlock()
			t.Fatalf("timed out waiting for event %q (captured: %s)", name, summarizeEvents(recent))
			return capturedEvent{}
		}
		select {
		case e := <-b.ch:
			if e.Name == name {
				return e
			}
		case <-time.After(remaining):
			b.mu.Lock()
			recent := append([]capturedEvent(nil), b.all...)
			b.mu.Unlock()
			t.Fatalf("timed out waiting for event %q (captured: %s)", name, summarizeEvents(recent))
			return capturedEvent{}
		}
	}
}

// nextProviderEventOfKind blocks until a `provider:event` envelope of the
// given EventKind arrives.
func (b *capturedEventBus) nextProviderEventOfKind(t *testing.T, kind provider.EventKind, d time.Duration) provider.ProviderEvent {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for provider:event of kind %q", kind)
			return provider.ProviderEvent{}
		}
		select {
		case e := <-b.ch:
			if e.Name != "provider:event" {
				continue
			}
			evt, ok := e.Data.(provider.ProviderEvent)
			if !ok {
				continue
			}
			if evt.Kind == kind {
				return evt
			}
		case <-time.After(remaining):
			t.Fatalf("timed out waiting for provider:event of kind %q", kind)
			return provider.ProviderEvent{}
		}
	}
}

func (b *capturedEventBus) nextApprovalEvent(t *testing.T, action string, d time.Duration) provider.ApprovalEvent {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			b.mu.Lock()
			recent := append([]capturedEvent(nil), b.all...)
			b.mu.Unlock()
			t.Fatalf("timed out waiting for provider:approval action %q (captured: %s)", action, summarizeEvents(recent))
			return provider.ApprovalEvent{}
		}
		select {
		case e := <-b.ch:
			if e.Name != "provider:approval" {
				continue
			}
			evt, ok := e.Data.(provider.ApprovalEvent)
			if !ok {
				continue
			}
			if evt.Action == action {
				return evt
			}
		case <-time.After(remaining):
			b.mu.Lock()
			recent := append([]capturedEvent(nil), b.all...)
			b.mu.Unlock()
			t.Fatalf("timed out waiting for provider:approval action %q (captured: %s)", action, summarizeEvents(recent))
			return provider.ApprovalEvent{}
		}
	}
}

func (b *capturedEventBus) nextUsageEvent(t *testing.T, action string, d time.Duration) provider.UsageEvent {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for provider:usage action %q", action)
			return provider.UsageEvent{}
		}
		select {
		case e := <-b.ch:
			if e.Name != "provider:usage" {
				continue
			}
			evt, ok := e.Data.(provider.UsageEvent)
			if !ok {
				continue
			}
			if evt.Action == action {
				return evt
			}
		case <-time.After(remaining):
			t.Fatalf("timed out waiting for provider:usage action %q", action)
			return provider.UsageEvent{}
		}
	}
}

// allEvents returns a snapshot of every captured event (including ones already
// consumed via next/nextOfKind).
func (b *capturedEventBus) allEvents() []capturedEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]capturedEvent, len(b.all))
	copy(out, b.all)
	return out
}

func summarizeEvents(events []capturedEvent) string {
	var b strings.Builder
	for i, e := range events {
		if i > 0 {
			b.WriteString(", ")
		}
		if pe, ok := e.Data.(provider.ProviderEvent); ok {
			fmt.Fprintf(&b, "%s[%s]", e.Name, pe.Kind)
		} else {
			b.WriteString(e.Name)
		}
	}
	return b.String()
}

// --- Integration app builder ---

// setupE2EApp constructs a full App wired against a real SQLite store, a real
// triage router, and a captured event bus (no Wails app, no telemetry). The
// App is safe to call methods on directly; sessions will emit through the
// sessionEventHandler into the triage router, whose emit function pushes
// everything into the returned *capturedEventBus.
func setupE2EApp(t *testing.T) (*App, *capturedEventBus) {
	t.Helper()
	return setupE2EAppWithStore(t, storetest.Clone(t), t.TempDir())
}

// setupE2EAppOn builds the same fixture on a named database file, opened
// durably with store.New, and settings directory, so a test can boot a
// second App over the durable state the first one left and prove what
// survives a restart. A fixture that only needs the file's path for a
// later reopen opens its first App on storetest.CloneFile with
// setupE2EAppWithStore instead.
func setupE2EAppOn(t *testing.T, dbPath, settingsDir string) (*App, *capturedEventBus) {
	t.Helper()
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("store.New(%s) error = %v", dbPath, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return setupE2EAppWithStore(t, st, settingsDir)
}

// setupE2EAppWithStore builds setupE2EApp's fixture over st, whose close
// the caller registered before this call, so the App's teardown runs
// first.
func setupE2EAppWithStore(t *testing.T, st *store.Store, settingsDir string) (*App, *capturedEventBus) {
	t.Helper()
	bus := newCapturedEventBus()

	// The settings directory is the data directory, as in production, so
	// session prompt files land in it rather than in the shared temp root.
	app := &App{
		store:     st,
		settings:  settings.NewService(settingsDir),
		configDir: settingsDir,
	}
	app.setTriageRouter(bus.triageRouter(app, app.routeWorkerPrompt))
	ensureDefaultTestProject(t, app)
	// No test may reach a real provider binary or the developer's provider
	// homes; a session-starting test installs a mock over the poisoned
	// defaults. See isolateE2EProviderSpawns.
	isolateE2EProviderSpawns(t, app)

	tearDownTestAppAtCleanup(t, app)
	return app, bus
}

// Every App fixture's teardown ends what a test leaves running, as Shutdown
// does: it closes the sessions the App still holds, and it joins the notice
// work and request settlements, so none of them uses the store after it
// closes or writes into a temporary directory being removed. The fixtures
// share one teardown, so each kind of work is started on one fixture of its
// own: the settlement join also outlasts notice work started beside it.
// Request settlement runs on newTestAppWithStore too, the fixture most tests
// build.
func TestAppFixtureTeardownEndsBackgroundWorkAndSessions(t *testing.T) {
	t.Parallel()
	e2eApp := func(t *testing.T) *App { app, _ := setupE2EApp(t); return app }
	// The groups whose join holds the teardown until the work ends. A
	// settlement is joined by both threadRequestsWG's close and
	// closeLeftSessions' wait for the settlements, so either may hold it.
	noticeJoin := func(app *App) []*workgroup.Group { return []*workgroup.Group{&app.agentNoticeWork.wg} }
	settlementJoin := func(app *App) []*workgroup.Group {
		return []*workgroup.Group{&app.threadRequestsWG, &app.threadRequestSettling}
	}
	for _, tc := range []struct {
		name  string
		app   func(t *testing.T) *App
		start func(app *App, work func()) bool
		join  func(app *App) []*workgroup.Group
	}{
		{"setupE2EApp notice work", e2eApp, func(app *App, work func()) bool { return app.goAgentNoticeWork("teardown", work) }, noticeJoin},
		{"setupE2EApp request settlement", e2eApp, (*App).goThreadRequestSettling, settlementJoin},
		{"newTestApp", newTestApp, nil, nil},
		{"newTestAppWithStore request settlement", newTestAppWithStore, (*App).goThreadRequestSettling, settlementJoin},
		{"setupCascadeApp", func(t *testing.T) *App { app, _, _ := setupCascadeApp(t); return app }, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The work is held until the teardown waits on its join, so it
			// is still running when the teardown begins and is let go only
			// once the join under test is what holds the teardown.
			release := make(chan struct{})
			let := sync.OnceFunc(func() { close(release) })
			type result struct{ readErr error }
			finished := make(chan result, 1)
			built := make(chan *App, 1)
			ended := make(chan struct{})
			// The inner test runs on its own goroutine so this one can watch
			// its teardown while it runs.
			go func() {
				defer close(ended)
				t.Run("test", func(t *testing.T) {
					app := tc.app(t)
					built <- app
					app.sessionManager().put("teardown-thread", session{Provider: "claude"})
					if tc.start != nil && !tc.start(app, func() {
						<-release
						_, err := app.store.ListProjects()
						finished <- result{readErr: err}
					}) {
						t.Fatal("the work was refused before the test ended")
					}
				})
			}()
			// A failed wait below still lets the work go and joins the inner
			// test, which must return before this one does.
			defer func() {
				let()
				<-ended
			}()
			var app *App
			select {
			case app = <-built:
			case <-ended:
				t.Fatal("the test ended before it built its App")
			}
			if tc.start != nil {
				joins := tc.join(app)
				waitfor.Until(t, "the teardown to wait on the work's join", func() bool {
					select {
					case <-ended:
						return true
					default:
						return slices.ContainsFunc(joins, (*workgroup.Group).Waiting)
					}
				})
				select {
				case <-ended:
					t.Error("the teardown ended without waiting for the work")
				default:
				}
				let()
			}
			<-ended
			if tc.start != nil {
				select {
				case r := <-finished:
					if r.readErr != nil {
						t.Errorf("the work's store read after the teardown let it go: %v", r.readErr)
					}
				default:
					t.Error("the teardown returned before the work finished")
				}
			}
			if open := len(app.sessionManager().runtime.Snapshot()); open != 0 {
				t.Errorf("the App holds %d sessions after its test ended", open)
			}
			// A session start that begins after the teardown's wait is
			// refused at startSessionNow's admission, by this cancel.
			if app.lifeCtx().Err() == nil {
				t.Error("the App's lifetime context is live after its test ended")
			}
		})
	}
}

// The teardown refuses a session start that work it waits for sets off, as
// Shutdown's first step does. Without the refusal, a notice in flight at the
// teardown started a session, that start queued a flush worker after the
// teardown had joined the flush workers, and the worker started a second
// session after the teardown had taken the sessions.
func TestAppFixtureTeardownRefusesTheSessionStartsItSetsOff(t *testing.T) {
	t.Parallel()
	var (
		started  bool
		startErr error
	)
	t.Run("test", func(t *testing.T) {
		app, _ := setupE2EApp(t)
		thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
		if err != nil {
			t.Fatal(err)
		}
		app.setStartSessionFn(func(threadID string) error {
			started = true
			app.sessionManager().put(threadID, session{Provider: string(provider.Claude)})
			return nil
		})
		// The work goes on once the teardown has begun, which cancels the App.
		if !app.goAgentNoticeWork("teardown", func() {
			<-app.lifeCtx().Done()
			startErr = app.startSession(context.Background(), thread.ID)
		}) {
			t.Fatal("the notice work was refused before the test ended")
		}
	})
	if started || !errors.Is(startErr, ErrShuttingDown) {
		t.Errorf("a session start the teardown set off ran (started %v, error %v), want it refused", started, startErr)
	}
}

// A test fixture that installs a triage.Router after newTestAppWithStore must
// still drain pending triage timers (such as the 1s wire-item refresh timer)
// before st.Close() runs, otherwise those timers fire against the closed
// store during a later test.
func TestAppFixtureTeardownDrainsTriageWireItemRefresh(t *testing.T) {
	t.Parallel()
	const threadID = "teardown-wire-refresh-thread"
	const itemID = "user-wire-refresh-1"

	var (
		mu        sync.Mutex
		summaries []string
		storedID  string
	)
	t.Run("test", func(t *testing.T) {
		app := newTestAppWithStore(t)
		app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: func(evt eventchan.Event) {
			upsert, ok := evt.Data().(triage.ItemStreamEvent)
			if !ok || upsert.Item == nil {
				return
			}
			mu.Lock()
			summaries = append(summaries, upsert.Item.Summary)
			mu.Unlock()
		}}))
		if err := app.store.CreateThread(store.Thread{
			ID: threadID, ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
			Title: "wire refresh drain", Provider: string(provider.Claude), Model: "sonnet",
			CreatedAt: 1, UpdatedAt: 1,
		}); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
		if err := app.triageRouter().Handle(provider.ProviderEvent{
			Kind: provider.EventTurnStart, ThreadID: threadID, TurnIndex: 0, Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("Handle(EventTurnStart): %v", err)
		}
		if err := app.triageRouter().Handle(provider.ProviderEvent{
			Kind: provider.EventError, ThreadID: threadID, ItemID: itemID,
			Content: "initial", Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("Handle(EventError): %v", err)
		}
		items, err := app.store.ListItems(threadID)
		if err != nil || len(items) == 0 {
			t.Fatalf("ListItems: len=%d err=%v", len(items), err)
		}
		stored := items[0]
		storedID = stored.ID
		stored.Summary = "refreshed-before-close"
		if _, err := app.store.UpsertItem(stored, nil); err != nil {
			t.Fatalf("UpsertItem: %v", err)
		}
	})

	mu.Lock()
	got := append([]string(nil), summaries...)
	mu.Unlock()
	if !slices.Contains(got, "refreshed-before-close") {
		t.Fatalf("teardown did not drain triage wire refresh for %s before closing store; emitted summaries = %v", storedID, got)
	}
}

// The teardown's take returns each session's Close error, and leaves the App
// holding none of the sessions it took, one whose Close failed included.
func TestCloseLeftSessionsReturnsEachCloseError(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	app.sessionManager().put("fails-thread", session{Provider: string(provider.Claude)})
	app.sessionManager().put("closes-thread", session{Provider: string(provider.Claude)})
	refused := errors.New("the provider would not end")
	var closed []string
	errs := closeLeftSessionsBy(app, func(threadID string, _ session) error {
		closed = append(closed, threadID)
		if threadID == "fails-thread" {
			return refused
		}
		return nil
	})
	if slices.Sort(closed); !slices.Equal(closed, []string{"closes-thread", "fails-thread"}) {
		t.Errorf("the take closed %v; want both sessions it took", closed)
	}
	if len(errs) != 1 || !errors.Is(errs[0], refused) {
		t.Errorf("the take returned %v; want the one Close error", errs)
	}
	if open := len(app.sessionManager().runtime.Snapshot()); open != 0 {
		t.Errorf("the App holds %d sessions after the take", open)
	}
}

// The teardown's wait for session starts fails at its bound and names each
// thread still starting.
func TestWaitForSessionStartsNamesTheThreadsStillStartingAtItsBound(t *testing.T) {
	t.Parallel()
	sessions := sessionruntime.New()
	start, _ := sessions.BeginStart("held-thread")
	defer sessions.FinishStart("held-thread", start)
	if err := waitForSessionStarts(sessions, 10*time.Millisecond); err == nil || !strings.Contains(err.Error(), "held-thread") {
		t.Fatalf("wait = %v, want a failure naming held-thread", err)
	}
}

// tearDownTestAppAtCleanup ends, when the test ends, what an App the test
// built still runs, in Shutdown's order. It refuses new session starts as
// Shutdown's first step does, so a start that work joined below sets off
// (a flush worker's, queued by a notice's session start) is refused. It
// cancels the App and joins its session-starting background work: thread
// request settlements, wake deliveries, the flush dispatch workers that
// start a session for a message queued without one, and notice work. It
// waits out the session starts that passed the refusal before it, closes
// the sessions the App holds that own a provider process, drains their
// events and waits for the settlements they started. Work that outlived the
// test would run against its removed directories and closed store, and a
// session left open keeps its provider process writing into them.
//
// An App without a lifetime context is given one, as the boot gives it, so
// the cancel reaches startSessionNow's admission.
//
// Every App fixture calls it once, after the cleanups that close its store
// and remove its directories are registered, so it runs before them.
func tearDownTestAppAtCleanup(t *testing.T, app *App) {
	t.Helper()
	app.ensureLifeCtx()
	t.Cleanup(func() {
		app.shuttingDown.Store(true)
		app.cancelLifeCtx()
		app.threadRequestsWG.Close()
		app.stopAgentNoticeWork()
		// Shutdown does not wait here (sessionruntime StartsInFlight).
		if err := waitForSessionStarts(app.sessionManager().runtime, sessionStartsBound); err != nil {
			t.Error(err)
		}
		for _, err := range closeLeftSessions(app) {
			t.Error(err)
		}
		if err := app.providerEvents.drainAll(); err != nil {
			t.Error(err)
		}
		if err := app.drainFlushDispatch(context.Background(), 30*time.Second); err != nil {
			t.Errorf("join flush dispatch workers: %v", err)
		}
		if app.triageRouter() != nil {
			drainCtx, cancelDrain := context.WithTimeout(context.Background(), sessionStartsBound)
			err := app.triageRouter().Wait(drainCtx)
			cancelDrain()
			if err != nil && !strings.Contains(err.Error(), "database is closed") {
				t.Errorf("drain triage router: %v", err)
			}
		}
		app.stopThreadAgentActivityTimers()
	})
}

// sessionStartsBound is how long the teardown waits for the session starts
// in flight. A start a test holds past its end fails the teardown here.
const sessionStartsBound = 30 * time.Second

// waitForSessionStarts returns once every session start in flight has
// finished, or fails at bound naming the threads still starting. One pass
// is enough after the teardown has cancelled the App: a start that passed
// shuttingDown's check before it was set, and begins after this read,
// reaches startSessionNow's admission after the cancel and is refused there.
func waitForSessionStarts(sessions *sessionruntime.Manager, bound time.Duration) error {
	deadline := time.NewTimer(bound)
	defer deadline.Stop()
	for _, start := range sessions.StartsInFlight() {
		select {
		case <-start.Done:
		case <-deadline.C:
			return fmt.Errorf("session starts still in flight %s after the test ended, for threads %v", bound, slices.Sorted(maps.Keys(sessions.StartsInFlight())))
		}
	}
	return nil
}

// closeLeftSessions takes the sessions the App holds in one step, as
// Shutdown does, closes those that own a provider process through the
// close every path uses, closes the provider connections, drains the
// sessions' events, waits for the settlements they started, and returns
// what failed. A session a test built by hand to
// stand in for one owns no process, and its constructor forbids Close.
func closeLeftSessions(app *App) []error {
	return closeLeftSessionsBy(app, func(threadID string, s session) error {
		if ps := s.ProviderSession(); ps == nil || ps.PID() == 0 {
			return nil
		}
		return app.closeProviderSession(threadID, s)
	})
}

// closeLeftSessionsBy is closeLeftSessions closing each session it takes
// through closeSession.
func closeLeftSessionsBy(app *App, closeSession func(threadID string, s session) error) []error {
	var errs []error
	for threadID, s := range app.sessionManager().snapshotAndClear() {
		if err := closeSession(threadID, s); err != nil {
			errs = append(errs, fmt.Errorf("close the session the test left open: %w", err))
		}
	}
	if err := app.sessionManager().runtime.Connections().CloseAll(); err != nil {
		errs = append(errs, fmt.Errorf("close provider connections: %w", err))
	}
	if err := app.providerEvents.drainAll(); err != nil {
		errs = append(errs, fmt.Errorf("drain provider events: %w", err))
	}
	app.threadRequestSettling.Wait()
	return errs
}

// e2eThread builds a thread record suitable for E2E tests. Caller must insert
// it via app.store.CreateThread.
func e2eThread(id, providerName, workspace string) store.Thread {
	now := time.Now().UnixMilli()
	return store.Thread{
		ID:            id,
		ProjectID:     defaultTestProjectID,
		Title:         "E2E Thread",
		Provider:      providerName,
		WorkspacePath: workspace,
		Model:         "claude-opus-4-7",
		Mode:          "chat",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
}

// --- Part B: End-to-end lifecycle ---

// TestE2E_FullClaudeSessionHappyPath: CreateThread → StartSession → SendMessage
// → mock emits init + text + result → verify events arrive in order and
// assistant text is persisted.
func TestE2E_FullClaudeSessionHappyPath(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)

	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Mock: after first user message, emit init, assistant text, result.
	responses := [][]string{
		{
			`{"type":"system","subtype":"init","session_id":"sess-happy","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
			`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello from mock"}}}`,
			`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
			`{"type":"assistant","message":{"id":"msg-1","role":"assistant","content":[{"type":"text","text":"hello from mock"}]}}`,
			`{"type":"result","subtype":"success","is_error":false}`,
		},
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), responses)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "hi", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Expect init then text_delta then turn_complete (post triage processing).
	initEvt := bus.nextProviderEventOfKind(t, provider.EventInit, 5*time.Second)
	if initEvt.ThreadID != thread.ID {
		t.Fatalf("init threadID = %q", initEvt.ThreadID)
	}

	textEvt := bus.nextProviderEventOfKind(t, provider.EventTextDelta, 5*time.Second)
	if textEvt.Content != "hello from mock" {
		t.Fatalf("text content = %q", textEvt.Content)
	}

	bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 5*time.Second)

	// Assistant text should be persisted as a text item for turn 1 (SendMessage
	// incremented the turn index).
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	var foundText bool
	for _, it := range items {
		if it.Role == "assistant" && it.Kind == "assistant_text" && it.Summary == "hello from mock" {
			foundText = true
		}
	}
	if !foundText {
		t.Fatalf("assistant text not persisted: %+v", items)
	}

	if err := app.StopSession(thread.ID); err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	_, stillActive := app.sessionManager().get(thread.ID)
	if stillActive {
		t.Fatalf("sessions[%s] should be removed after StopSession", thread.ID)
	}
}

// TestE2E_FullCodexSessionHappyPath: same flow for Codex, verifying the
// provider-agnostic triage handles Codex notifications end-to-end.
func TestE2E_FullCodexSessionHappyPath(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)

	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Codex), workspace, "gpt-5", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	binary := testutil.WriteMockCodexSession(t, t.TempDir(), map[string]string{
		`"method":"initialize"`:   `{"jsonrpc":"2.0","id":%s,"result":{}}`,
		`"method":"thread/start"`: `{"jsonrpc":"2.0","id":%s,"result":{"thread":{"id":"codex-thread-happy"}}}`,
		`"method":"config/read"`:  `{"jsonrpc":"2.0","id":%s,"result":{"config":{},"origins":{}}}`,
		`"method":"turn/start"`:   `{"jsonrpc":"2.0","id":%s,"result":{"turn":{"id":"turn-1"}}}`,
	})
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	// Codex emits EventInit synchronously from NewSession after the thread/start
	// handshake. Verify we captured it.
	initEvt := bus.nextProviderEventOfKind(t, provider.EventInit, 5*time.Second)
	if initEvt.ThreadID != thread.ID {
		t.Fatalf("init threadID = %q", initEvt.ThreadID)
	}
	var info provider.SessionInfo
	if err := json.Unmarshal(initEvt.Meta, &info); err != nil {
		t.Fatalf("unmarshal init meta: %v", err)
	}
	if info.SessionID != "codex-thread-happy" {
		t.Fatalf("init sessionID = %q", info.SessionID)
	}

	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "hi", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// This mock answers the RPC without emitting a userMessage.
	pending := app.triageRouter().LiveStateSnapshotForThread(thread.ID).FlushedItems
	if len(pending) != 1 || pending[0].Message != "hi" {
		t.Fatalf("pending input = %+v", pending)
	}
	codexUserEcho(t, app, thread.ID, "codex-input", pending[0].UserItemID, "hi")
	if err := app.StopSession(thread.ID); err != nil {
		t.Fatalf("StopSession: %v", err)
	}

	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	var userMessage bool
	for _, it := range items {
		if it.Role == "user" && it.Summary == "hi" {
			userMessage = true
		}
	}
	if !userMessage {
		t.Fatalf("user message not persisted: %+v", items)
	}
}

// TestE2E_MultiTurnClaude: two consecutive SendMessage calls, each triggers a
// result/turn_complete. Verify turn indices are 1 and 2 and items route to the
// correct turn.
func TestE2E_MultiTurnClaude(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if _, err := app.UpdateThreadRuntimeMode(context.Background(), thread.ID, string(provider.RuntimeApprovalRequired)); err != nil {
		t.Fatalf("UpdateThreadRuntimeMode: %v", err)
	}
	storedThread, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if storedThread.RuntimeMode != string(provider.RuntimeApprovalRequired) {
		t.Fatalf("runtime mode = %q, want approval-required", storedThread.RuntimeMode)
	}

	responses := [][]string{
		{
			`{"type":"system","subtype":"init","session_id":"sess-multi","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
			testutil.MockReplayUserMessage(),
			`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"turn one"}}}`,
			`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
			`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"turn one"}]}}`,
			`{"type":"result","subtype":"success","is_error":false}`,
		},
		{
			testutil.MockReplayUserMessage(),
			`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"turn two"}}}`,
			`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
			`{"type":"assistant","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"turn two"}]}}`,
			`{"type":"result","subtype":"success","is_error":false}`,
		},
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), responses)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "first", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage 1: %v", err)
	}
	bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 5*time.Second)

	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "second", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage 2: %v", err)
	}
	bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 5*time.Second)

	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	// Expect: turn 0 user "first", turn 0 assistant "turn one",
	//         turn 1 user "second", turn 1 assistant "turn two"
	// (exact ordering depends on persist timing; check items per turn).
	turn0Summaries := map[string]bool{}
	turn1Summaries := map[string]bool{}
	for _, it := range items {
		switch it.TurnIndex {
		case 0:
			turn0Summaries[it.Summary] = true
		case 1:
			turn1Summaries[it.Summary] = true
		}
	}
	if !turn0Summaries["first"] || !turn0Summaries["turn one"] {
		t.Fatalf("turn 0 missing expected summaries: %v", turn0Summaries)
	}
	if !turn1Summaries["second"] || !turn1Summaries["turn two"] {
		t.Fatalf("turn 1 missing expected summaries: %v", turn1Summaries)
	}

	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_InterruptMidTurn: send a message that the mock is going to respond to
// with a slow partial text, then call InterruptTurn. Next SendMessage should
// still work.
func TestE2E_InterruptMidTurn(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	// The mock acknowledges interrupt without a terminal result. A subsequent
	// public send therefore uses the production queue until provider consumption.
	resumeFlushDispatch(app)
	t.Cleanup(func() { app.flushDispatch.wg.Wait() })
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if _, err := app.UpdateThreadRuntimeMode(context.Background(), thread.ID, string(provider.RuntimeApprovalRequired)); err != nil {
		t.Fatalf("UpdateThreadRuntimeMode: %v", err)
	}

	// The mock script auto-acks interrupt control_requests with a
	// success response and does not advance the index counter, so
	// responses[i] tracks user-message turns 1:1 instead of every
	// stdin line.
	responses := [][]string{
		{
			`{"type":"system","subtype":"init","session_id":"sess-int","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
			`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial..."}}}`,
			`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
			`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"partial..."}]}}`,
		},
		{
			`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"after interrupt"}}}`,
			`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
			`{"type":"assistant","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"after interrupt"}]}}`,
			`{"type":"result","subtype":"success","is_error":false}`,
		},
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), responses)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	if _, err := app.SendMessageWithOptions(t.Context(), thread.ID, "start", SendMessageOptions{SendID: "interrupt-start"}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Wait for the partial text delta before interrupting.
	text := bus.nextProviderEventOfKind(t, provider.EventTextDelta, 5*time.Second)
	if text.Content != "partial..." {
		t.Fatalf("partial content = %q", text.Content)
	}

	if err := app.InterruptTurn(thread.ID, nil); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}

	// Session should still be active.
	_, active := app.sessionManager().get(thread.ID)
	if !active {
		t.Fatal("session vanished after interrupt")
	}

	if _, err := app.SendMessageWithOptions(t.Context(), thread.ID, "continue", SendMessageOptions{SendID: "interrupt-continue"}); err != nil {
		t.Fatalf("SendMessage after interrupt: %v", err)
	}
	after := bus.nextProviderEventOfKind(t, provider.EventTextDelta, 5*time.Second)
	if after.Content != "after interrupt" {
		t.Fatalf("post-interrupt content = %q", after.Content)
	}
	bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 5*time.Second)

	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_ProviderExitsMidTurn: the mock exits after emitting one line,
// which should surface as a session disconnect; state is still recoverable.
func TestE2E_ProviderExitsMidTurn(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Emit init, then exit immediately on first stdin line.
	responses := [][]string{
		{
			`{"type":"system","subtype":"init","session_id":"sess-exit","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
		},
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), responses)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "hi", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	bus.nextProviderEventOfKind(t, provider.EventInit, 5*time.Second)

	// When the mock's stdin-read loop exits (after echoing responses and
	// returning), the session reader sees EOF and emits disconnected.
	// Give the mock time to exit naturally: scripted responses loop ends after
	// one iteration, then the while-read exits on next EOF.
	// Close stdin by telling StopSession to clean up — that triggers a
	// session_status disconnected event.
	stopSessionChecked(t, app, thread.ID)

	// After StopSession the session is gone from the map; but the disconnected
	// event may be in flight. Drain to verify eventually.
	// Accept either a disconnected SessionStatus or a session already removed.
	_, active := app.sessionManager().get(thread.ID)
	if active {
		t.Fatal("sessions map still contains thread after StopSession")
	}

	// Reconnect: reset binary to something that gives a fresh init.
	binary2 := testutil.WriteMockClaudeScript(t, t.TempDir(), [][]string{
		{
			`{"type":"system","subtype":"init","session_id":"sess-exit-2","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
			`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"back"}}}`,
			`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
			`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"back"}]}}`,
			`{"type":"result","subtype":"success","is_error":false}`,
		},
	})
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary2}); err != nil {
		t.Fatalf("set binary2: %v", err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("restart session: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "hello again", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage after restart: %v", err)
	}
	txt := bus.nextProviderEventOfKind(t, provider.EventTextDelta, 5*time.Second)
	if txt.Content != "back" {
		t.Fatalf("reconnect text = %q", txt.Content)
	}
	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_ReconnectToExistingSession: Start → Stop → StartSession (resume
// via SessionRef). Verify the stored SessionRef gets passed to the new Claude
// session as --resume.
func TestE2E_ReconnectToExistingSession(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// First binary emits init then receives and records the args via a marker
	// file. We write the second binary such that it writes its --resume value
	// to a sentinel file.
	sentinel := filepath.Join(t.TempDir(), "resume-arg.txt")
	resumeScript := fmt.Sprintf(`#!/bin/bash
# Record args to sentinel so the test can check --resume was forwarded.
printf '%%s\n' "$*" > %s
printf '%%s\n' '{"type":"system","subtype":"init","session_id":"sess-reconnected","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}'
read -r _ || true
printf '%%s\n' '{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
printf '%%s\n' '{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"resumed"}}}'
printf '%%s\n' '{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}'
printf '%%s\n' '{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"resumed"}]}}'
printf '%%s\n' '{"type":"result","subtype":"success","is_error":false}'
while read -r _; do :; done
exit 0
`, stringsx.ShellQuote(sentinel))

	binary := filepath.Join(t.TempDir(), "claude-reconnect.sh")
	mockexec.Write(t, binary, resumeScript)

	// First session: write a SessionRef manually since the mock's session id
	// flows through triage's UpdateSessionRef.
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	thread.SessionRef = "stored-session-id"
	if err := app.store.UpdateThread(thread); err != nil {
		t.Fatalf("UpdateThread: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	// Wait briefly for the mock to spawn so the sentinel file is written.
	waitUntil(t, 5*time.Second, func() bool {
		_, err := os.Stat(sentinel)
		return err == nil
	})

	if err := app.StopSession(thread.ID); err != nil {
		t.Fatalf("StopSession: %v", err)
	}

	// Read the forwarded args and verify --resume stored-session-id appears.
	data, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatalf("read sentinel: %v", err)
	}
	args := string(data)
	if !strings.Contains(args, "--resume stored-session-id") {
		t.Fatalf("resume arg missing, got: %q", args)
	}
}

// TestE2E_ParseErrorRecovery: mock emits a garbage line, then a valid event.
// Verify the parse failure logs but the valid event still reaches the router.
func TestE2E_ParseErrorRecovery(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	responses := [][]string{
		{
			`this is not json at all`,
			`{"type":"system","subtype":"init","session_id":"parse-err","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
			`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}}`,
			`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
			`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"ok"}]}}`,
			`{"type":"result","subtype":"success","is_error":false}`,
		},
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), responses)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "hi", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	bus.nextProviderEventOfKind(t, provider.EventInit, 5*time.Second)
	txt := bus.nextProviderEventOfKind(t, provider.EventTextDelta, 5*time.Second)
	if txt.Content != "ok" {
		t.Fatalf("text after garbage = %q", txt.Content)
	}
	bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 5*time.Second)
	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_SendMessageBeforeSessionStart: a thread created without an
// explicit StartSession must still accept the user's first message —
// SendMessage lazy-starts the provider subprocess before forwarding.
// This replaces the prior "returns error" expectation; drafts spawn the
// subprocess on first send so the "New Thread → type → send" path works
// without a disconnected banner or an explicit Start step.
func TestE2E_SendMessageBeforeSessionStart(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	responses := [][]string{
		{
			`{"type":"system","subtype":"init","session_id":"lazy-start","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
			`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"pong"}}}`,
			`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
			`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"pong"}]}}`,
			`{"type":"result","subtype":"success","is_error":false}`,
		},
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), responses)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "hello", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage (lazy-start): %v", err)
	}
	// Session must now be live and the mock must have delivered both the
	// init + the assistant response. Draining them also catches the case
	// where lazy-start silently succeeds but the send never made it.
	bus.nextProviderEventOfKind(t, provider.EventInit, 5*time.Second)
	bus.nextProviderEventOfKind(t, provider.EventTextDelta, 5*time.Second)
	bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 5*time.Second)

	_, sessionExists := app.sessionManager().get(thread.ID)
	if !sessionExists {
		t.Fatal("SendMessage should have lazy-started a session")
	}
	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_ClaudeSendsAfterOrphanedAdvisorStayOnLiveProcess is the
// production shape that used to block sends: the model emitted a Bash
// call and an advisor call in one response, the API never ran the
// advisor, and the turn finished with a background task still running.
// The CLI drops orphaned server_tool_use blocks from every API request,
// so the live process is healthy: both a queued flush and a direct send
// must reach its stdin, with no restart and no refusal over the
// background task. The mock echoes each user line as
// --replay-user-messages does, so AO sees every send start.
func TestE2E_ClaudeSendsAfterOrphanedAdvisorStayOnLiveProcess(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	scriptDir := t.TempDir()
	argsLog := filepath.Join(scriptDir, "args.log")
	stdinLog := filepath.Join(scriptDir, "stdin.log")
	script := `#!/bin/bash
set -e
printf '%s\n' "$*" >> ` + stringsx.ShellQuote(argsLog) + `
replay() { printf '{"isReplay":true,%s\n' "${1#\{}"; }
IFS= read -r first || true
printf '%s\n' '{"type":"system","subtype":"init","session_id":"orphan-sess","model":"claude-opus-4-7","cwd":"/tmp","tools":["Bash","advisor"],"claude_code_version":"1.0"}'
replay "$first"
printf '%s\n' '{"type":"assistant","uuid":"a-bash","parentUuid":"u1","message":{"id":"msg-1","role":"assistant","model":"claude-opus-4-7","content":[{"type":"tool_use","id":"toolu_bash","name":"Bash","input":{"command":"echo hi"}}]}}'
printf '%s\n' '{"type":"assistant","uuid":"a-advisor","parentUuid":"a-bash","message":{"id":"msg-1","role":"assistant","model":"claude-opus-4-7","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"advisor","input":{}}]}}'
printf '%s\n' '{"type":"user","uuid":"u-result","parentUuid":"a-bash","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_bash","content":"hi"}]}}'
printf '%s\n' '{"type":"assistant","uuid":"a-final","parentUuid":"u-result","message":{"id":"msg-2","role":"assistant","model":"claude-opus-4-7","content":[{"type":"text","text":"done"}]}}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false}'
n=0
while IFS= read -r line; do
  case "$line" in
    *'"type":"control_request"'*)
      reqid=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
      printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{}}}\n' "$reqid"
      ;;
    *'"type":"user"'*)
      printf '%s\n' "$line" >> ` + stringsx.ShellQuote(stdinLog) + `
      replay "$line"
      n=$((n + 1))
      printf '{"type":"assistant","message":{"id":"msg-pong-%s","role":"assistant","model":"claude-opus-4-7","content":[{"type":"text","text":"pong"}]}}\n' "$n"
      printf '%s\n' '{"type":"result","subtype":"success","is_error":false}'
      ;;
  esac
done
`
	binary := filepath.Join(scriptDir, "mock-claude-orphan.sh")
	mockexec.Write(t, binary, script)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}
	waitForIdleTurn := func() {
		t.Helper()
		bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 5*time.Second)
		waitUntil(t, 5*time.Second, func() bool {
			_, active, err := app.store.GetActiveTurn(thread.ID)
			return err == nil && !active
		})
	}

	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "run bash and ask the advisor", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	bus.nextProviderEventOfKind(t, provider.EventInit, 5*time.Second)
	waitForIdleTurn()
	seedClaudeBackgroundTaskRow(t, app, thread.ID, "toolu_affected_gate", "task-affected-gate", time.Now().UnixMilli())

	dispatchThroughWorker(t, app, thread.ID, []triage.QueuedFlushItem{{
		ID:      "queue:after-orphan",
		Message: "queued after orphaned advisor",
		Payload: json.RawMessage(`{}`),
	}})
	waitForFileText(t, stdinLog, func(text string) bool {
		return strings.Contains(text, "queued after orphaned advisor")
	})
	waitForIdleTurn()

	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "direct send after orphaned advisor", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage with a live background task after an orphaned advisor call: %v", err)
	}
	waitForFileText(t, stdinLog, func(text string) bool {
		return strings.Contains(text, "direct send after orphaned advisor")
	})

	args, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	if spawns := strings.Count(string(args), "\n"); spawns != 1 {
		t.Fatalf("claude spawned %d times, want 1 (no restart after the orphaned advisor call):\n%s", spawns, args)
	}
	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_ToolCallFullCycle: mock emits a tool_use event (via assistant) and
// a subsequent tool_result. Verify item ordering + payloads.
func TestE2E_ToolCallFullCycle(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Assistant emits a tool_use then text; result closes the turn.
	responses := [][]string{
		{
			`{"type":"system","subtype":"init","session_id":"sess-tool","model":"claude-opus-4-7","cwd":"/tmp","tools":["Bash"],"claude_code_version":"1.0"}`,
			`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"tu-1","name":"Bash","input":{"command":"ls"}}]}}`,
			`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"done"}}}`,
			`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
			`{"type":"assistant","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"done"}]}}`,
			`{"type":"result","subtype":"success","is_error":false}`,
		},
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), responses)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "ls", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Wait for tool_start + tool text + turn complete.
	toolEvt := bus.nextProviderEventOfKind(t, provider.EventToolStart, 5*time.Second)
	if toolEvt.ItemType != "Bash" {
		t.Fatalf("tool item type = %q", toolEvt.ItemType)
	}
	if toolEvt.ItemID != "tu-1" {
		t.Fatalf("tool itemID = %q", toolEvt.ItemID)
	}
	bus.nextProviderEventOfKind(t, provider.EventTextDelta, 5*time.Second)
	bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 5*time.Second)

	// The assistant text is persisted on turn_complete.
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	var assistantText bool
	for _, it := range items {
		if it.Role == "assistant" && it.Summary == "done" {
			assistantText = true
		}
	}
	if !assistantText {
		t.Fatalf("assistant text not persisted: %+v", items)
	}
	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_DiffItemPersistsWithPayload verifies that a diff event persists both
// the item and the payload round-trip.
func TestE2E_DiffItemPersistsWithPayload(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Synthesise a diff event directly. A diff names the file change it
	// belongs to (the Codex rollout shape); this one's row does not exist
	// yet, so the diff creates it and exercises the diff-payload
	// persistence round-trip.
	evt := provider.ProviderEvent{
		Kind:      provider.EventDiff,
		ThreadID:  thread.ID,
		ItemID:    "patch-1",
		Content:   "diff --git a/file.txt b/file.txt\n@@ -0,0 +1 @@\n+hello\n",
		Timestamp: time.Now(),
	}
	// Seed an item so LastTurnIndex is deterministic (>=1).
	if err := app.store.InsertItem(store.Item{
		ID: "seed-user", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
		Kind: "user_text", Role: "user", Summary: "seed", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := app.triageRouter().Handle(evt); err != nil {
		t.Fatalf("Handle diff: %v", err)
	}

	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	var diffItem store.Item
	for _, it := range items {
		if it.Kind == "tool_call" && it.PayloadID != "" {
			diffItem = it
		}
	}
	if diffItem.ID == "" {
		t.Fatalf("no tool_call with diff payload persisted: %+v", items)
	}
	if diffItem.PayloadID == "" {
		t.Fatalf("tool_call has no diff payload: %+v", diffItem)
	}

	// Round-trip the payload via the binding.
	got, err := app.GetPayloadData(thread.ID, diffItem.PayloadID)
	if err != nil {
		t.Fatalf("GetPayloadData: %v", err)
	}
	if got.Data != evt.Content {
		t.Fatalf("payload round-trip = %q", got.Data)
	}
}

// TestE2E_ThreadModelSwitchMidSession: updating a thread's model while the
// session is active applies the selection without replacing its process.
func TestE2E_ThreadModelSwitchMidSession(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Acknowledge live controls so an unanswered set_model cannot pass
	// merely because its deferred reconnect still holds a session entry.
	binary, _ := modelSwitchMockBinary(t)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	before, active := app.sessionManager().get(thread.ID)
	if !active {
		t.Fatal("session not registered after StartSession")
	}

	updated, err := app.UpdateThreadModelSelection(context.Background(), thread.ID, thread.Provider, "claude-fable-5")
	if err != nil {
		t.Fatalf("UpdateThreadModelSelection: %v", err)
	}
	if updated.Model != "claude-fable-5" {
		t.Fatalf("updated model = %q", updated.Model)
	}

	stored, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if stored.Model != "claude-fable-5" {
		t.Fatalf("stored model = %q", stored.Model)
	}

	// Preserve the process identity, not just a populated session map.
	after, stillActive := app.sessionManager().get(thread.ID)
	if !stillActive || after.Token != before.Token || after.Claude != before.Claude {
		t.Fatal("model switch replaced the session")
	}

	if app.sessionManager().runtime.PendingConfigReconnect(thread.ID) {
		t.Fatal("model switch scheduled a restart")
	}

	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_ClaudeApprovalRoundTrip: mock emits can_use_tool → backend surfaces
// approval → RespondToApproval writes a control_response. We verify the
// approval reached triage and that RespondToApproval doesn't error.
func TestE2E_ClaudeApprovalRoundTrip(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if _, err := app.UpdateThreadRuntimeMode(context.Background(), thread.ID, string(provider.RuntimeApprovalRequired)); err != nil {
		t.Fatalf("UpdateThreadRuntimeMode: %v", err)
	}

	responses := [][]string{
		{
			`{"type":"system","subtype":"init","session_id":"sess-approve","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
			`{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"}}}`,
		},
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), responses)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "go", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	approval := bus.nextApprovalEvent(t, "request", 5*time.Second)
	if approval.Request == nil {
		t.Fatal("approval request missing payload")
	}
	if approval.Request.RequestID != "req-1" {
		t.Fatalf("approval requestID = %q", approval.Request.RequestID)
	}
	if approval.Request.ToolName != "Bash" {
		t.Fatalf("approval tool = %q", approval.Request.ToolName)
	}

	if err := app.RespondToApproval(context.Background(), thread.ID, provider.ApprovalResponse{
		RequestID: "req-1",
		Decision:  "allow",
	}); err != nil {
		t.Fatalf("RespondToApproval: %v", err)
	}

	resolved := bus.nextApprovalEvent(t, "resolve", 5*time.Second)
	if resolved.RequestID != "req-1" || resolved.Decision != "approved" {
		t.Fatalf("resolved approval = %+v, want requestId=req-1 decision=approved", resolved)
	}

	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_InterruptCancelsPendingApproval: the CLI abandons an unanswered
// can_use_tool request when the turn is interrupted, and the abandoned prompt
// must resolve for the frontend the same as an answered one. A prompt that
// stays open after the turn ended pins the sidebar on pending approval and
// leaves a dead card in the composer.
func TestE2E_InterruptCancelsPendingApproval(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if _, err := app.UpdateThreadRuntimeMode(context.Background(), thread.ID, string(provider.RuntimeApprovalRequired)); err != nil {
		t.Fatalf("UpdateThreadRuntimeMode: %v", err)
	}

	responses := [][]string{
		{
			`{"type":"system","subtype":"init","session_id":"sess-cancel","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
			`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"tu-1","name":"Bash","input":{"command":"ls"}}]}}`,
			`{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"},"tool_use_id":"tu-1"}}`,
		},
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), responses)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "go", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	approval := bus.nextApprovalEvent(t, "request", 5*time.Second)
	if approval.Request == nil || approval.Request.RequestID != "req-1" {
		t.Fatalf("approval request = %+v", approval)
	}

	if err := app.InterruptTurn(thread.ID, nil); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}

	resolved := bus.nextApprovalEvent(t, "resolve", 5*time.Second)
	if resolved.RequestID != "req-1" || resolved.Decision != "lost" {
		t.Fatalf("resolved approval = %+v, want requestId=req-1 decision=lost", resolved)
	}
	item, found, err := app.store.GetThreadItem(thread.ID, "tu-1")
	if err != nil || !found {
		t.Fatalf("GetThreadItem(tu-1): found=%v err=%v", found, err)
	}
	if item.Status != "errored" || item.Decision != "lost" {
		t.Fatalf("abandoned tool row = status %q decision %q, want errored/lost", item.Status, item.Decision)
	}
	live, err := app.GetThreadLiveState(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadLiveState: %v", err)
	}
	if len(live.Interactive.Approvals) != 0 {
		t.Fatalf("live state still lists %d approvals after the interrupt", len(live.Interactive.Approvals))
	}

	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_StopSessionWithoutStartIsClean: calling StopSession on a thread
// that never had a session must not error; it also must clean up any
// lingering triage state. Covers the no-op path explicitly.
func TestE2E_StopSessionWithoutStartIsClean(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	if err := app.StopSession(thread.ID); err != nil {
		t.Fatalf("StopSession no-op: %v", err)
	}

	// App still usable.
	if _, err := app.listThreadItems(thread.ID, true); err != nil {
		t.Fatalf("ListItems: %v", err)
	}
}

// TestE2E_TokenUsagePersists: assistant usage should flow through the triage
// router as a context-window snapshot. Output tokens are turn spend, not
// current context occupancy, so they are excluded from the meter value.
func TestE2E_TokenUsagePersists(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	resp := [][]string{{
		`{"type":"system","subtype":"init","session_id":"sess-usage","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
		`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":100,"output_tokens":50}}}`,
		`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":100,"output_tokens":50,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`,
	}}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), resp)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "go", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	usage := bus.nextUsageEvent(t, "usage", 5*time.Second)
	if usage.UsedTokens != 100 {
		t.Fatalf("usage = %+v, want usedTokens=100", usage)
	}
	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_ThinkingBlockPersistsAsItem: a thinking block should end up in the
// store with a thinking item + payload.
func TestE2E_ThinkingBlockPersistsAsItem(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	resp := [][]string{{
		`{"type":"system","subtype":"init","session_id":"sess-think","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
		// Thinking block (index 0) streamed as content_block_delta — the
		// assistant envelope's thinking block is skipped by the parser.
		`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}}`,
		`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"reasoning about the problem"}}}`,
		`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
		// Text block (index 1) streamed as content_block_delta.
		`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}}`,
		`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"answer"}}}`,
		`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":1}}`,
		`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"thinking","thinking":"reasoning about the problem"},{"type":"text","text":"answer"}]}}`,
		`{"type":"result","subtype":"success","is_error":false}`,
	}}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), resp)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "think", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Wait until BOTH the thinking and the assistant-text items are
	// persisted. With stream_event deltas, the thinking row appears
	// first (as soon as the first thinking_delta lands), then the text
	// row after the next content_block_start. Waiting on only one
	// leaves the assertion racing the second block.
	waitUntil(t, 5*time.Second, func() bool {
		items, _ := app.store.ListItems(thread.ID)
		var gotThinking, gotText bool
		for _, it := range items {
			if it.Kind == string(provider.ItemThinking) {
				gotThinking = true
			}
			if it.Kind == "assistant_text" {
				gotText = true
			}
		}
		return gotThinking && gotText
	})

	items, _ := app.store.ListItems(thread.ID)
	var thinking, textCnt int
	for _, it := range items {
		switch it.Kind {
		case string(provider.ItemThinking):
			thinking++
			if it.PayloadID == "" {
				t.Fatalf("thinking item has no payload: %+v", it)
			}
		case "assistant_text":
			textCnt++
		}
	}
	if thinking == 0 {
		t.Fatalf("no thinking items persisted; items = %+v", items)
	}
	if textCnt == 0 {
		t.Fatalf("no text item persisted; items = %+v", items)
	}

	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_CommandOutputPersistsToPayload: a command_output heavy event is
// persisted as a tool_call item with payload, and the payload round-trips
// as raw bytes, ANSI escapes included; rendering is a frontend projection.
func TestE2E_CommandOutputPersistsToPayload(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Seed a turn so LastTurnIndex > 0.
	if err := app.store.InsertItem(store.Item{
		ID: "seed", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
		Kind: "user_text", Role: "user", Summary: "seed", CreatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The authoritative snapshot a command's completion carries (Codex
	// aggregatedOutput): it names its command, whose row it creates here.
	for _, evt := range []provider.ProviderEvent{
		{ItemID: "cmd-ls", Content: "line 1\nline 2\nline 3\n", Meta: json.RawMessage(`{"command":"ls -la","exitCode":0}`)},
		{ItemID: "cmd-run", Content: "\x1b[31merror: boom\x1b[0m", Meta: json.RawMessage(`{"command":"run","exitCode":1}`)},
	} {
		evt.Kind, evt.ThreadID, evt.Replace, evt.Timestamp = provider.EventCommandOutput, thread.ID, true, time.Now()
		if err := app.triageRouter().Handle(evt); err != nil {
			t.Fatalf("triage.Handle(%s): %v", evt.ItemID, err)
		}
		cmd, found, err := app.store.GetThreadItem(thread.ID, evt.ItemID)
		if err != nil || !found || cmd.Kind != "tool_call" || cmd.ToolName != "command_execution" {
			t.Fatalf("command tool_call %s = %+v (found %v, %v), want it persisted", evt.ItemID, cmd, found, err)
		}
		if cmd.PayloadID == "" {
			t.Fatalf("command item missing payload: %+v", cmd)
		}
		got, err := app.GetPayloadData(thread.ID, cmd.PayloadID)
		if err != nil {
			t.Fatalf("GetPayloadData: %v", err)
		}
		if got.Data != evt.Content {
			t.Fatalf("payload round-trip = %q, want %q", got.Data, evt.Content)
		}
	}
}

// TestE2E_RenameThreadUpdatesTitle: verifies the basic rename binding.
func TestE2E_RenameThreadUpdatesTitle(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	before := thread.UpdatedAt

	if err := app.RenameThread(thread.ID, "Refactored Flow"); err != nil {
		t.Fatalf("RenameThread: %v", err)
	}
	got, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if got.Title != "Refactored Flow" {
		t.Fatalf("Title = %q, want %q", got.Title, "Refactored Flow")
	}
	if got.UpdatedAt != before {
		t.Fatalf("UpdatedAt = %d, want %d", got.UpdatedAt, before)
	}
}

// TestE2E_GetPayloadDataReturnsEmptyForMissing: unknown payloadID should
// return an error, not silent empty string.
func TestE2E_GetPayloadDataReturnsEmptyForMissing(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	_, err := app.GetPayloadData("thread-missing", "no-such-id")
	if err == nil {
		t.Fatal("GetPayloadData missing: err = nil, want error")
	}
}

// TestE2E_SendMessageTouchesThreadUpdatedAt: sending a message must bump the
// thread's updated_at so the sidebar reshuffles.
func TestE2E_SendMessageTouchesThreadUpdatedAt(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), [][]string{{}})
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	before, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	// The stamp has millisecond resolution: send once the clock has passed it.
	waitfor.Until(t, "the clock to pass the thread's updated_at", func() bool { return time.Now().UnixMilli() > before.UpdatedAt })

	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "touch", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	acknowledgeMockClaudeSend(t, app, thread.ID)

	after, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("GetThread post: %v", err)
	}
	if after.UpdatedAt <= before.UpdatedAt {
		t.Fatalf("updated_at not bumped: before=%d after=%d", before.UpdatedAt, after.UpdatedAt)
	}
	stopSessionChecked(t, app, thread.ID)
}

// TestE2E_StartSessionUnknownThread: StartSession against a non-existent
// thread ID must fail cleanly without registering anything in app.sessions.
func TestE2E_StartSessionUnknownThread(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)

	err := app.startSessionTakingLock(context.Background(), "missing-thread-id")
	if err == nil {
		t.Fatal("StartSession unknown thread: err = nil, want failure")
	}

	_, registered := app.sessionManager().get("missing-thread-id")
	if registered {
		t.Fatal("session map should not contain failed-start thread")
	}
}

// TestE2E_SendMessageUnknownThread: calling SendMessage with a thread ID
// that does not exist must report a clear error and not crash the app.
// Since SendMessage now lazy-starts the session, the failure surface
// moves from "no active session" (old manual-start flow) to the
// lazy-start trying to load the thread row — either way the caller
// receives a user-visible error and the app stays healthy.
func TestE2E_SendMessageUnknownThread(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)

	_, err := app.SendMessageWithOptions(context.Background(), "ghost-thread-id", "hello", pageSendOptions(uuid.NewString()))
	if err == nil {
		t.Fatal("SendMessage unknown thread: err = nil, want failure")
	}
	if !strings.Contains(err.Error(), "ghost-thread-id") {
		t.Fatalf("error = %v, want mention of the missing thread id", err)
	}

	if _, err := app.ListThreads(); err != nil {
		t.Fatalf("ListThreads after failed send: %v", err)
	}
}

// TestE2E_InterruptTurnWithoutSession: InterruptTurn on a thread with no
// active session should silently no-op. The FE may call interrupt during
// recovery (after a crashed/disconnected session) and surfacing an error
// banner during recovery is worse than dropping the call — the session is
// already gone and there is nothing to interrupt.
func TestE2E_InterruptTurnWithoutSession(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	before := len(bus.allEvents())

	if err := app.InterruptTurn(thread.ID, nil); err != nil {
		t.Fatalf("InterruptTurn without session: err = %v, want nil (silent no-op)", err)
	}

	// The no-op contract is stronger than just "returns nil": the call
	// MUST NOT synthesize a turn_completed, a stop marker, or an error
	// event behind the user's back. A regression that swallows the
	// missing-session check but accidentally fans out a spurious event
	// (e.g. by routing through triage's MarkInterrupt before the
	// session-presence guard) would pass an err-only assertion.
	after := bus.allEvents()
	if len(after) != before {
		t.Fatalf("InterruptTurn without session emitted %d unexpected events: %s",
			len(after)-before, summarizeEvents(after[before:]))
	}
}

// TestE2E_StartSessionTwiceReplacesOldSession: calling StartSession twice on
// the same thread should tear down the first session and register the second.
// The session token in the map must change.
func TestE2E_StartSessionTwiceReplacesOldSession(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), [][]string{{}})
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession #1: %v", err)
	}
	first, ok := app.sessionManager().get(thread.ID)
	if !ok {
		t.Fatal("first session not registered")
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession #2: %v", err)
	}
	second, ok := app.sessionManager().get(thread.ID)
	if !ok {
		t.Fatal("second session not registered")
	}

	if first.Token == second.Token {
		t.Fatalf("session token should change on restart (both=%q)", first.Token)
	}
	stopSessionChecked(t, app, thread.ID)
}

// --- Utilities private to this file ---

// waitUntil polls until the predicate returns true or d passes.
func waitUntil(t *testing.T, d time.Duration, predicate func() bool) {
	t.Helper()
	waitfor.Within(t, d, "waitUntil predicate", predicate)
}

func waitForFileText(t *testing.T, path string, predicate func(string) bool) string {
	t.Helper()
	var last string
	waitUntil(t, 5*time.Second, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		last = string(data)
		return predicate(last)
	})
	return last
}

// TestE2E_ClaudeStoppedThreadPreInitErrorResultSurfaces reproduces the
// 2026-06-10 wedged-thread incident end-to-end: a thread whose session
// was stopped (StopSession → CleanupThread sets the stopped-thread
// marker, exactly what a conversation rollback does) is restarted by a
// send, and the replacement Claude process dies during startup —
// emitting a single result{error_during_execution} BEFORE system/init,
// then lingering alive (the real CLI does not exit after a failed
// --resume-session-at validation).
//
// Pre-fix, every link failed silently: the stopped marker dropped the
// error result (only EventInit cleared it, and init never came), no
// error item was persisted, the lingering process stayed registered,
// and the frontend showed "Working" forever. Post-fix:
//
//  1. startSessionNow re-admits the thread (MarkThreadActive) before
//     spawning, so the pre-init error result routes.
//  2. handleTurnComplete's orphan branch persists an error item on the
//     send's turn (the provider:item_event upsert is what clears the
//     frontend's optimistic pending-send state).
//  3. sessionEventHandler reaps the dead-on-arrival session, so the
//     lingering subprocess is closed and the next send starts fresh.
//  4. No session_died banner row — the error item is the single surface.
func TestE2E_ClaudeStoppedThreadPreInitErrorResultSurfaces(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)

	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Turn 1: a healthy session completes a normal turn.
	happy := [][]string{
		{
			`{"type":"system","subtype":"init","session_id":"sess-incident","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"2.1"}`,
			`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"all good"}}}`,
			`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
			`{"type":"assistant","message":{"id":"msg-1","role":"assistant","content":[{"type":"text","text":"all good"}]}}`,
			`{"type":"result","subtype":"success","is_error":false}`,
		},
	}
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), happy)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "hi", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage 1: %v", err)
	}
	bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 5*time.Second)

	// Stop the session — the incident's revert path reduces to this
	// (teardownAndCloseSession → CleanupThread → stopped marker set).
	if err := app.StopSession(thread.ID); err != nil {
		t.Fatalf("StopSession: %v", err)
	}

	// Replacement binary: dies during startup. Its only output is the
	// incident-shaped error result (emitted pre-init), then it lingers
	// reading stdin like the real CLI.
	doa := [][]string{
		{
			`{"type":"result","subtype":"error_during_execution","duration_ms":1313,"is_error":true,"num_turns":0,"errors":["No message found with message.uuid of: ea6789cd-390e-4ab9-aff7-902c09f1ed98"]}`,
		},
	}
	doaBinary := testutil.WriteMockClaudeScript(t, t.TempDir(), doa)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": doaBinary}); err != nil {
		t.Fatalf("swap binary: %v", err)
	}

	// The retry send lazy-starts the replacement session.
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "are you there?", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessage 2: %v", err)
	}

	// The pre-init error result must route (not be dropped by the
	// stopped marker)...
	bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 5*time.Second)

	// ...and persist an error item carrying the wire message on the
	// retry's turn.
	var errorItem *store.Item
	waitfor.Within(t, 5*time.Second, "an error item persisted for the pre-init failure", func() bool {
		items, listErr := app.store.ListItems(thread.ID)
		if listErr != nil {
			t.Fatalf("ListItems: %v", listErr)
		}
		for i := range items {
			if items[i].Kind == "error" && strings.Contains(items[i].Summary, "No message found") {
				errorItem = &items[i]
				return true
			}
		}
		return false
	})

	// The failed resume never accepted the retry.
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	var sawRetryUserRow bool
	for _, it := range items {
		if it.Kind == "user_text" && strings.Contains(it.Summary, "are you there?") {
			sawRetryUserRow = true
		}
		if strings.HasPrefix(it.ID, "session_died:") {
			t.Fatalf("session_died banner row persisted — the error item must be the single surface: %+v", it)
		}
	}
	if sawRetryUserRow {
		t.Fatal("retry appeared in history without confirmation")
	}
	// Exact attribution: the thread's first send lands on turn 0
	// (NextTurnIndex starts an empty thread at zero), so the retry's
	// dispatcher-stamped pending send — the
	// orphan branch's attribution source — is turn 1.
	if errorItem.TurnIndex != 1 {
		t.Fatalf("error item turn = %d, want the retry send's turn 1", errorItem.TurnIndex)
	}

	// The dead-on-arrival session must be reaped (async goroutine —
	// poll). Pre-fix the lingering process stayed registered forever.
	waitfor.Within(t, 5*time.Second, "the dead pre-init session to be reaped", func() bool {
		_, stillRegistered := app.sessionManager().get(thread.ID)
		return !stillRegistered
	})
}
