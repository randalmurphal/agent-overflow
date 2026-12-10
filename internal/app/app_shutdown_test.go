package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/closer"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/forgeattach"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/gitwatch"
	"agent-overflow/internal/logging"
	obsotel "agent-overflow/internal/observability/otel"
	"agent-overflow/internal/observability/replay"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/rpcclient"
	"agent-overflow/internal/store"
	"agent-overflow/internal/terminal"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtitle"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workspacefiles"
	"agent-overflow/internal/worktreewatch"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/wailsapp/wails/v3/pkg/updater"
)

// TestRunParallelClosersRunsEveryCloserConcurrently pins that shutdown
// closers run at once rather than one after another: each closer finishes
// only after every closer has started, which a serial loop never reaches.
// The closer package covers errors, timeouts and the empty set.
func TestRunParallelClosersRunsEveryCloserConcurrently(t *testing.T) {
	t.Parallel()
	const count = 10
	var started sync.WaitGroup
	started.Add(count)
	allStarted := make(chan struct{})
	go func() {
		started.Wait()
		close(allStarted)
	}()
	closers := make([]closer.Task, 0, count)
	for i := 0; i < count; i++ {
		closers = append(closers, closer.Task{
			Label: fmt.Sprintf("slow-%d", i),
			Close: func() error {
				started.Done()
				select {
				case <-allStarted:
					return nil
				case <-time.After(2 * time.Second):
					return errors.New("closer ran before the others started")
				}
			},
		})
	}
	if errs := closer.RunParallel(closers, 5*time.Second); len(errs) != 0 {
		t.Fatalf("closers did not run concurrently: %v", errs)
	}
}

// newFullyWiredTestApp builds an App where every subsystem that Shutdown
// walks is real. Each subsystem uses t.TempDir() or a noop provider so
// the test stays hermetic, but Shutdown exercises the exact code paths
// production does. The returned recorder captures the step sequence for
// the order assertions below.
func newFullyWiredTestApp(t *testing.T) (*App, *shutdownRecorder) {
	t.Helper()
	app := newTestAppWithStore(t)
	app.terminals = terminal.NewManager(nil, nil)
	app.replay = replay.NewManager(replay.ManagerConfig{
		RootDir: t.TempDir(),
		Enabled: false,
	})
	tel, err := obsotel.NewProvider(context.Background(), obsotel.Config{Enabled: false})
	if err != nil {
		t.Fatalf("obsotel.NewProvider: %v", err)
	}
	app.telemetry = tel
	// The triage router does not expose in-flight work today; Shutdown
	// still dispatches drainTriage under a timeout and records the step.
	app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}}))
	// gitwatch.Manager has no real watchers in this test (no Subscribe
	// calls), but Close() still records the "close gitwatch" step, so
	// we wire it for parity with production.
	app.gitWatch = gitwatch.NewManager(gitwatch.ManagerConfig{
		StatusFn: func(context.Context, string) (gitops.GitStatus, error) {
			return gitops.GitStatus{}, nil
		},
	})
	// Force logger on so every step in Shutdown fires — the debug env
	// gate makes it nil by default which would hide the "close logger"
	// step from the ordering assertion.
	t.Setenv("AGENT_OVERFLOW_DEBUG", "provider")
	logger, err := logging.NewProviderEventLogger(t.TempDir())
	if err != nil {
		t.Fatalf("logging.NewProviderEventLogger: %v", err)
	}
	app.logger = logger

	rec := &shutdownRecorder{}
	app.shutdownStepFn = rec.record
	return app, rec
}

// shutdownRecorder captures the step sequence for Shutdown tests. The
// slice is guarded by a mutex because session closers run on goroutines
// and their "close provider sessions" step is recorded from the main
// shutdown goroutine only — but other tests may plug concurrent hooks.
type shutdownRecorder struct {
	mu    sync.Mutex
	steps []string
	errs  map[string]error
}

func (r *shutdownRecorder) record(step string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps = append(r.steps, step)
	if err != nil {
		if r.errs == nil {
			r.errs = make(map[string]error)
		}
		r.errs[step] = err
	}
}

func (r *shutdownRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.steps))
	copy(out, r.steps)
	return out
}

// TestShutdownWalksDocumentedOrder is the anchor test for Task A. The
// numbered comments in Shutdown(ctx) are a contract — this test fails if
// the order ever drifts. Keep the expected slice in sync with the
// in-code comments.
func TestShutdownWalksDocumentedOrder(t *testing.T) {
	app, rec := newFullyWiredTestApp(t)

	err := app.Shutdown(context.Background())
	if err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	want := []string{
		// "cancel app context" MUST appear before "drain triage" —
		// fire-and-forget goroutines bound to appCtx need to observe
		// ctx.Done() and stop filing triage.Handle calls BEFORE the
		// drain barrier runs. Cancelling after the drain would let
		// in-flight goroutines slip past it.
		"cancel app context",
		// "stop review diff pins" joins the background git runs that pin
		// review diffs' files; nothing they do outlives the app.
		"stop review diff pins",
		// "close review diffs" ends the git process and removes the
		// snapshot of every diff still open, and joins the closes that
		// connections started.
		"close review diffs",
		// "join hosted workflow element starts" precedes the workflow
		// runner's stop: a start a paired computer sent here must not
		// reach a runner that has stopped.
		"join hosted workflow element starts",
		"drain triage",
		// "drain notifications" MUST appear before "close store" — a queued
		// notification reads the thread's title out of SQLite to name it,
		// and it joins the other reactor drains because the events it
		// reacts to stop arriving once triage has drained.
		"drain notifications",
		// "drain worker prompts" MUST appear before "close store" — triage
		// feeds it the same way, and a delivery or settle reads and writes
		// the agent's queue rows in SQLite.
		"drain worker prompts",
		// "drain push" MUST follow "drain notifications" and precede
		// "close store" — the notification queue is what FEEDS it, and a
		// fan-out job reads the live registrations out of SQLite.
		"drain push",
		"close replay manager",
		"shutdown telemetry",
		"stop idle session reaper",
		// "stop retention cleanup" MUST appear between
		// "stop idle session reaper" and "close provider sessions" —
		// the sweep deletes threads, which mutates
		// a.sessions via stopSession; running it concurrently with
		// Step 4's snapshotAndClear would race the session map.
		"stop retention cleanup",
		// The merged-PR cleanup removes worktrees and stops the sessions
		// in them: joined before the session close for the same reason.
		"stop merged PR worktree cleanup",
		// "stop pending thread deletes" joins the boot-time completion
		// of interrupted deletes, which takes the sweep's delete path.
		"stop pending thread deletes",
		// "stop terminal thread ends" MUST appear before "close terminal
		// sessions": the PTYs that step closes must end no terminal thread
		// (the next boot does), and an end deletes through the same path.
		"stop terminal thread ends",
		// "stop deferred migrations" MUST appear before "close store" —
		// the run writes SQLite rows and its auto_vacuum conversion
		// replaces the database file under both pools.
		"stop deferred migrations",
		// "stop background git fetch" MUST appear before "close store" —
		// every pass reads the project list out of SQLite. It sits here,
		// with the other timer-driven loops, so teardown has exactly one
		// place where background cadences are joined.
		"stop background git fetch",
		// "stop worktree setups" MUST appear before "close store" — settling
		// a run writes the thread's durable worktree_setup_state. It joins
		// alongside the other background cadences for the same reason.
		"stop worktree setups",
		// "stop composer shell commands" MUST appear before "close provider
		// sessions" and "close store" — a run that settles saves an
		// attachment and sends a message; a stopped one sends nothing.
		"stop composer shell commands",
		// "stop session imports" MUST appear before "close store" — an
		// import run writes threads, items and turns straight into SQLite.
		// Same slot as the other background work for the same reason.
		"stop session imports",
		// "stop thread read stamps" MUST appear before "close store" —
		// SwitchThread's read-state stamp runs off the RPC path, so an
		// in-flight one is a SQLite write with nobody holding it open.
		"stop thread read stamps",
		// "stop provider logins" MUST appear before "close store" — a
		// sign-in that completes writes the account's metadata row, and
		// joining here is also what removes its temporary credential home
		// instead of leaving it for the next boot's sweep.
		"stop provider logins",
		"close provider sessions",
		// "drain provider events" follows session close, whose final
		// events it handles, and precedes "close store".
		"drain provider events",
		// "drain flush dispatch" MUST follow "close provider sessions" and
		// "drain provider events", and precede "close store" — final
		// turn-boundary events from closing sessions must not spawn flush
		// workers after the drain or race SQLite close.
		"drain flush dispatch",
		// "stop orphan reaper" follows session close: each session
		// releases its watched group on a clean close, so the sidecar has
		// nothing left to reap by the time we close its control pipe.
		"stop orphan reaper",
		"close gitwatch manager",
		"close PR update subscriptions",
		"close background task output tails",
		// "drain thread link announces" follows the tracker service's stop
		// (not recorded here: this App has none), which ends the calls
		// that feed it, and precedes "close store": its announces read rows.
		"drain thread link announces",
		"close terminal sessions",
		"close remote MCP server",
		// "stop thread search index" MUST appear before "close store" —
		// the boot-time FTS build writes straight into SQLite.
		"stop thread search index",
		"close thread MCP server",
		"close workflow MCP server",
		// "close tracker MCP server" joins the ticket calls in flight, which
		// read the connection and link rows, so it precedes "close store";
		// the tracker service stopped earlier, so those calls end at once.
		"close tracker MCP server",
		// "close read-only tools MCP server" joins the search and git calls
		// in flight; their children read only the workspace.
		"close read-only tools MCP server",
		// "drain workflow wakes" MUST follow "close workflow MCP server" and
		// precede "close store": a tool call's wait releases its hold on the
		// wake queue after its response, and that server's close joins the
		// calls; the wake work reads and writes the run rows.
		"drain workflow wakes",
		"close logger",
		"close store",
	}
	got := rec.snapshot()

	if len(got) != len(want) {
		t.Fatalf("step count = %d, want %d\n got: %v\nwant: %v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("step[%d] = %q, want %q\n got: %v\nwant: %v", i, got[i], want[i], got, want)
		}
	}
}

// Wake work a workflow tool call queues as its response goes out, after the
// engine's drain, still finishes before the store closes. Here the call
// ended without the rest a hold kept back, so its release goes to wake the
// thread, which the shutting-down app refuses and reports.
func TestShutdownFinishesWakeWorkQueuedByAWorkflowToolCall(t *testing.T) {
	app, rec := newFullyWiredTestApp(t)
	thread := store.Thread{
		ID: "waiting-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "waiting", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	item := store.WorkItem{
		ID: "held-run", ProjectID: defaultTestProjectID, Goal: "Ship it", WorkflowID: "build",
		WorkflowScope: "shared", State: string(engine.StateDone), Source: "manual", CreatedAt: 1, StartedAt: 1,
		OriginThreadID: thread.ID,
	}
	if err := app.store.CreateWorkItem(item); err != nil {
		t.Fatal(err)
	}
	// Once Shutdown runs, the wake work holds until Shutdown waits for it or
	// has reached the store's close without waiting.
	var settled, shuttingDown atomic.Bool
	release := make(chan struct{})
	var releaseOnce sync.Once
	letWakeFinish := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(letWakeFinish)
	app.setTestEmitHook(func(name string, _ any) {
		if name == string(eventchan.WorkflowError) {
			if shuttingDown.Load() {
				<-release
			}
			settled.Store(true)
		}
	})
	workflows := app.workflowApplication()
	hold := workflows.HoldRestWake(item.ID, thread.ID)
	workflows.AfterStateEvent(engine.StateEvent{ItemID: item.ID, ProjectID: item.ProjectID, From: engine.StateRunning, To: engine.StateDone})
	workflows.WaitWake()
	if settled.Load() {
		t.Fatal("the rest went to wake the thread while the hold stood")
	}
	settledAtStoreClose := make(chan bool, 1)
	storeClosed := make(chan struct{})
	app.shutdownStepFn = func(step string, err error) {
		rec.record(step, err)
		switch step {
		case "close thread MCP server":
			// The last moment a workflow tool call can still be answering.
			hold.Release(nil)
		case "close store":
			settledAtStoreClose <- settled.Load()
			close(storeClosed)
		}
	}
	shuttingDown.Store(true)
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- app.Shutdown(context.Background()) }()
	waitfor.Until(t, "Shutdown to wait for the wake work or close the store", func() bool {
		select {
		case <-storeClosed:
			return true
		default:
			return shutdownParkedIn("workflowapp.(*Service).WaitWake")
		}
	})
	letWakeFinish()
	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if !<-settledAtStoreClose {
		t.Fatal("wake work queued by a workflow tool call ran past the store's close")
	}
}

// An unattended loop that is mid-pass when the app context ends finishes
// before Shutdown goes on to close what it reads, and none starts after.
func TestShutdownWaitsForTheUnattendedLoops(t *testing.T) {
	app, _ := newFullyWiredTestApp(t)
	entered, release := make(chan struct{}), make(chan struct{})
	app.unattendedLoops.Go(func() { close(entered); <-release })
	<-entered

	shutdown := make(chan error, 1)
	go func() { shutdown <- app.Shutdown(context.Background()) }()
	var returned error
	shutdownReturned := false
	waitfor.Until(t, "Shutdown to wait for the unattended loop, or return", func() bool {
		select {
		case returned = <-shutdown:
			shutdownReturned = true
			return true
		default:
			return app.unattendedLoops.Waiting()
		}
	})
	if shutdownReturned {
		close(release)
		t.Fatalf("Shutdown returned (%v) while an unattended loop was running", returned)
	}
	close(release)
	select {
	case err := <-shutdown:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not return after the loop ended")
	}
	if app.unattendedLoops.Go(func() {}) {
		t.Error("an unattended loop started after Shutdown")
	}
}

// TestShutdownIsIdempotent verifies a second Shutdown call returns nil
// and does not re-run any subsystem close. Wails' lifecycle + tests that
// also call Shutdown must stay safe under double-invocation.
func TestShutdownIsIdempotent(t *testing.T) {
	app, rec := newFullyWiredTestApp(t)

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("first Shutdown() error = %v", err)
	}
	firstCount := len(rec.snapshot())

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown() error = %v", err)
	}
	secondCount := len(rec.snapshot())

	if secondCount != firstCount {
		t.Fatalf("second Shutdown recorded %d additional steps (total %d); want idempotent",
			secondCount-firstCount, secondCount)
	}
}

// TestShutdownContinuesAfterSubsystemError plays out the "one subsystem
// fails" scenario: Shutdown must not abort on the first error, every
// downstream step must still run, and the returned error must
// errors.Join every underlying failure.
func TestShutdownContinuesAfterSubsystemError(t *testing.T) {
	app, rec := newFullyWiredTestApp(t)

	// Inject a failure on the replay manager close (step 3). Every
	// step after it — provider sessions, terminals, logger, store —
	// must still execute.
	injected := errors.New("replay closed sideways")
	app.shutdownInjectErrFn = func(step string, err error) error {
		if step == "close replay manager" {
			return injected
		}
		return err
	}

	err := app.Shutdown(context.Background())
	if err == nil {
		t.Fatal("Shutdown() error = nil, want injected replay error")
	}
	if !errors.Is(err, injected) {
		t.Fatalf("Shutdown() error = %v, want errors.Is(injected)", err)
	}
	if !strings.Contains(err.Error(), "close replay manager") {
		t.Fatalf("Shutdown() error = %v, want wrapped replay close context", err)
	}

	got := rec.snapshot()
	// Every step must have run. The store step is the last one, so
	// seeing it after the failing replay step is the "did not abort
	// early" assertion.
	foundStore := false
	foundLogger := false
	for _, step := range got {
		if step == "close store" {
			foundStore = true
		}
		if step == "close logger" {
			foundLogger = true
		}
	}
	if !foundStore {
		t.Fatalf("store close step never ran; steps=%v", got)
	}
	if !foundLogger {
		t.Fatalf("logger close step never ran despite earlier replay error; steps=%v", got)
	}
}

// TestShutdownAggregatesMultipleErrorsWithErrorsJoin ensures the
// returned error surfaces every failing step, not just the first one.
// We inject failures on two independent steps; Shutdown should still
// walk the remaining steps and return a joined error whose Unwrap exposes
// both injected errors (the errors.Join contract).
func TestShutdownAggregatesMultipleErrorsWithErrorsJoin(t *testing.T) {
	app, _ := newFullyWiredTestApp(t)

	replayErr := errors.New("replay blew up")
	loggerErr := errors.New("logger refused to close")
	app.shutdownInjectErrFn = func(step string, err error) error {
		switch step {
		case "close replay manager":
			return replayErr
		case "close logger":
			return loggerErr
		}
		return err
	}

	err := app.Shutdown(context.Background())
	if err == nil {
		t.Fatal("Shutdown() error = nil, want joined error from two injected failures")
	}
	if !errors.Is(err, replayErr) {
		t.Fatalf("Shutdown() error = %v, want errors.Is(replayErr)", err)
	}
	if !errors.Is(err, loggerErr) {
		t.Fatalf("Shutdown() error = %v, want errors.Is(loggerErr)", err)
	}
}

// TestShutdownBlocksNewWork covers the first step of the Shutdown
// contract: after Shutdown returns, binding entry points must fail fast
// with ErrShuttingDown instead of spinning up subsystems we'd have to
// tear straight back down. The flag is what refuses them: before Shutdown,
// StartSession fails for another reason (the thread is unknown), never
// ErrShuttingDown.
func TestShutdownBlocksNewWork(t *testing.T) {
	app, _ := newFullyWiredTestApp(t)
	if err := app.startSessionTakingLock(context.Background(), "thread-x"); errors.Is(err, ErrShuttingDown) {
		t.Fatal("StartSession returned ErrShuttingDown before shutdown")
	}
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), "thread-x"); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("StartSession after shutdown = %v, want ErrShuttingDown", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), "thread-x", "hi", pageSendOptions(uuid.NewString())); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("SendMessage after shutdown = %v, want ErrShuttingDown", err)
	}
	if err := app.ReconnectSession("thread-x"); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("ReconnectSession after shutdown = %v, want ErrShuttingDown", err)
	}
	if err := app.startSession(context.Background(), "thread-x"); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("startSession after shutdown = %v, want ErrShuttingDown", err)
	}
}

// TestServiceShutdownDelegatesToShutdown verifies the Wails lifecycle
// wrapper ends up in the same code path as a direct Shutdown call.
// Matters because the existing TestServiceShutdownClosesSessions* tests
// use ServiceShutdown() and we kept that surface stable.
func TestServiceShutdownDelegatesToShutdown(t *testing.T) {
	app, rec := newFullyWiredTestApp(t)

	if err := app.ServiceShutdown(); err != nil {
		t.Fatalf("ServiceShutdown() error = %v", err)
	}
	if steps := rec.snapshot(); len(steps) == 0 {
		t.Fatal("ServiceShutdown recorded no steps; expected it to delegate to Shutdown")
	}
}

// Shared use of the store subsystem during shutdown is single-threaded
// — the session closers release their hold on a.store via closeProviderSession
// before Shutdown touches it. This test keeps that invariant honest by
// closing a real Claude session during shutdown and asserting no panic
// or deadlock. It complements the existing
// TestServiceShutdownClosesSessionsWithoutDeadlock (session-only) by
// exercising the full Shutdown pipeline.
func TestShutdownClosesLiveSessionsWithoutDeadlock(t *testing.T) {
	app, rec := newFullyWiredTestApp(t)

	thread := store.Thread{
		ID:            "thread-shutdown-live",
		ProjectID:     defaultTestProjectID,
		Title:         "Live",
		Provider:      "claude",
		WorkspacePath: t.TempDir(),
		Model:         "claude-sonnet-4-6",
		CreatedAt:     time.Now().UnixMilli(),
		UpdatedAt:     time.Now().UnixMilli(),
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- app.Shutdown(context.Background())
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown() error = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not return within 10s; possible deadlock")
	}

	if steps := rec.snapshot(); len(steps) == 0 {
		t.Fatal("Shutdown recorded no steps")
	}
}

// TestShutdownStepFnObservesErrorsPerStep guards the shutdown hook's
// second contract: callers (tests + future observability) can observe
// per-step errors without waiting for the aggregated return value.
func TestShutdownStepFnObservesErrorsPerStep(t *testing.T) {
	app, rec := newFullyWiredTestApp(t)

	injected := errors.New("sentinel from store step")
	app.shutdownInjectErrFn = func(step string, err error) error {
		if step == "close store" {
			return injected
		}
		return err
	}

	_ = app.Shutdown(context.Background())

	rec.mu.Lock()
	storeErr := rec.errs["close store"]
	rec.mu.Unlock()
	if !errors.Is(storeErr, injected) {
		t.Fatalf("recorder captured %v, want errors.Is(injected)", storeErr)
	}
}

// Once shutdown has joined the request work, a settlement is refused
// rather than run past the join and the store's close: an idle close, a
// handed-off wake or a wake that won its slot after their own checks
// start nothing.
func TestASettlementAfterShutdownIsRefused(t *testing.T) {
	app, _ := newFullyWiredTestApp(t)
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	var ran atomic.Bool
	if app.goThreadRequestSettling(func() { ran.Store(true) }) {
		t.Error("goThreadRequestSettling started work after shutdown")
	}
	// Below the lifetime check: the group itself refuses.
	if app.threadRequestsWG.Go(func() { ran.Store(true) }) {
		t.Error("threadRequestsWG started a member after shutdown joined it")
	}
	dropped := false
	app.runThreadWakeDetached(func() { ran.Store(true) }, func() { dropped = true })
	if !dropped {
		t.Error("a wake refused at shutdown was not dropped")
	}
	app.threadRequestSettling.Wait()
	if ran.Load() {
		t.Fatal("work ran after shutdown")
	}
}

type shutdownTestUpdaterHost struct{}

func (shutdownTestUpdaterHost) Emit(string, ...any) bool                              { return true }
func (shutdownTestUpdaterHost) OnEvent(string, func(any)) func()                      { return func() {} }
func (shutdownTestUpdaterHost) OpenWindow(updater.WindowOptions) updater.WindowHandle { return nil }
func (shutdownTestUpdaterHost) Quit()                                                 {}

// TestShutdownCancelsBlockedUpdaterRPCOverTransport proves App.Shutdown cancels
// in-flight CheckForUpdate and ListReleases metadata calls BEFORE draining the
// transport server, so a stalled release feed cannot hold headless or desktop
// shutdown open for the 30-second check timeout.
func TestShutdownCancelsBlockedUpdaterRPCOverTransport(t *testing.T) {
	for _, method := range []string{"CheckForUpdate", "ListReleases"} {
		t.Run(method, func(t *testing.T) {
			reqStarted := make(chan struct{}, 1)
			reqAborted := make(chan struct{}, 1)
			feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case reqStarted <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case reqAborted <- struct{}{}:
				default:
				}
			}))
			t.Cleanup(feed.Close)

			app, _ := newFullyWiredTestApp(t)
			app.appCtx, app.appCancel = context.WithCancel(context.Background())
			t.Cleanup(app.appCancel)
			app.updater = appupdate.New("0.8.0", appupdate.Deps{
				Context:        app.lifeCtx,
				IsShuttingDown: func() bool { return app.shuttingDown.Load() },
			})

			up := updater.New(shutdownTestUpdaterHost{})
			t.Cleanup(func() { _ = up.DiscardStaging() })
			if err := app.updater.Configure(up, appupdate.Config{
				CurrentVersion: "0.8.0",
				Platform:       "linux",
				Arch:           "amd64",
				Repository:     "randalmurphal/agent-overflow",
				ChecksumAsset:  "SHASUMS256",
				BaseURL:        feed.URL,
				HTTPClient:     feed.Client(),
			}); err != nil {
				t.Fatalf("updater.Configure: %v", err)
			}

			dispatcher := transport.NewDispatcher()
			if _, err := dispatcher.Register(app, transport.RegisterOptions{
				Package:   "main",
				TypeName:  "App",
				AllowList: transport.NewMethodAllowList(),
			}); err != nil {
				t.Fatalf("dispatcher.Register: %v", err)
			}
			const token = "shutdown-updater-rpc-token"
			tsrv, err := transport.New(transport.Config{
				Dispatcher: dispatcher,
				EventBus:   transport.NewEventBus(8),
				Token:      token,
			})
			if err != nil {
				t.Fatalf("transport.New: %v", err)
			}
			app.SetTransportServer(tsrv)
			if err := tsrv.Start(); err != nil {
				t.Fatalf("transport.Start: %v", err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = tsrv.Shutdown(ctx)
			})

			dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer dialCancel()
			conn, _, err := websocket.Dial(dialCtx, fmt.Sprintf("ws://%s/ws?token=%s", tsrv.Addr(), token), nil)
			if err != nil {
				t.Fatalf("websocket.Dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.CloseNow() })

			rpcDone := make(chan error, 1)
			go func() {
				rpcDone <- rpcclient.New(conn).Call(context.Background(), method, nil)
			}()

			select {
			case <-reqStarted:
			case err := <-rpcDone:
				t.Fatalf("%s RPC returned %v before hitting release feed", method, err)
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for %s RPC to reach release feed", method)
			}

			shutDone := make(chan error, 1)
			go func() {
				shutDone <- app.Shutdown(context.Background())
			}()

			select {
			case err := <-shutDone:
				if err != nil {
					t.Fatalf("App.Shutdown returned error: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("App.Shutdown stalled waiting for blocked %s RPC to drain", method)
			}
			select {
			case <-reqAborted:
			case <-time.After(2 * time.Second):
				t.Fatalf("blocked %s HTTP request was not aborted by App.Shutdown", method)
			}
			select {
			case <-rpcDone:
			case <-time.After(2 * time.Second):
				t.Fatalf("blocked %s client RPC did not unwind after App.Shutdown", method)
			}
		})
	}
}

// TestShutdownRefusesAndJoinsFlushDispatchAcrossSessionClose verifies that:
//  1. A flush worker held open until drainFlushDispatch actually begins is
//     genuinely waited on and joined before "close store" runs.
//  2. A real triage flush handoff triggered during Step 4/4a (with a live
//     queued item and non-zero claim) is refused cleanly without spawning a
//     worker and releases triage's flush claim (dropping count from 1 to 0).
func TestShutdownRefusesAndJoinsFlushDispatchAcrossSessionClose(t *testing.T) {
	app, _ := newFullyWiredTestApp(t)
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "flush-shutdown-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "flush shutdown", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Seed a real queued item in triage so FlushQueuedItems during Step 4a
	// holds a real non-zero flush claim that enqueueFlushDispatch must release.
	app.triageRouter().RegisterQueueItem(thread.ID, triage.QueuedFlushItem{
		ID:                 "late-turn-boundary",
		Message:            "late",
		DispatchGeneration: app.currentFlushDispatchGeneration(thread.ID),
	})
	if count := app.triageRouter().QueuedFlushItemCount(thread.ID); count != 1 {
		t.Fatalf("pre-shutdown triage queue count = %d, want 1", count)
	}

	// Start an in-flight flush worker before shutdown and release it ONLY AFTER
	// drainFlushDispatch is parked waiting on flushDispatch.wg, proving
	// drainFlushDispatch genuinely blocked to join it before store close.
	workerStarted := make(chan struct{})
	releaseWorker := make(chan struct{})
	var releaseOnce sync.Once
	letWorkerFinish := func() { releaseOnce.Do(func() { close(releaseWorker) }) }
	t.Cleanup(letWorkerFinish)
	var workerFinished atomic.Bool
	if !app.flushDispatch.wg.Go(func() {
		close(workerStarted)
		<-releaseWorker
		workerFinished.Store(true)
	}) {
		t.Fatal("flushDispatch.wg refused pre-shutdown worker")
	}
	<-workerStarted

	var preHandoffCount int
	var postRefusalCount int
	var workerDoneBeforeStoreClose atomic.Bool
	prevHook := app.shutdownStepFn
	app.shutdownStepFn = func(step string, err error) {
		if prevHook != nil {
			prevHook(step, err)
		}
		if step == "drain provider events" {
			preHandoffCount = app.triageRouter().QueuedFlushItemCount(thread.ID)
			app.triageRouter().FlushQueuedItems(thread.ID)
			postRefusalCount = app.triageRouter().QueuedFlushItemCount(thread.ID)
		}
		if step == "close store" {
			workerDoneBeforeStoreClose.Store(workerFinished.Load())
		}
	}

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- app.Shutdown(context.Background()) }()
	var shutdownErr error
	shutdownReturned := false
	waitfor.Until(t, "drainFlushDispatch to wait on the worker, or Shutdown to return", func() bool {
		select {
		case shutdownErr = <-shutdownDone:
			shutdownReturned = true
			return true
		default:
			return app.flushDispatch.wg.Waiting()
		}
	})
	letWorkerFinish()
	if !shutdownReturned {
		shutdownErr = <-shutdownDone
	}
	if shutdownErr != nil {
		t.Fatalf("Shutdown() error = %v", shutdownErr)
	}
	if !workerDoneBeforeStoreClose.Load() {
		t.Fatal("in-flight flush dispatch worker was not joined before store close")
	}
	if preHandoffCount != 1 || postRefusalCount != 0 {
		t.Fatalf("triage queue count across refused shutdown handoff = %d -> %d, want 1 -> 0", preHandoffCount, postRefusalCount)
	}

	// After Shutdown, flushDispatch.wg and enqueueFlushDispatch both refuse work.
	var postShutdownRan atomic.Bool
	if app.flushDispatch.wg.Go(func() { postShutdownRan.Store(true) }) {
		t.Fatal("flushDispatch.wg started a worker after drainFlushDispatch closed it")
	}
	app.enqueueFlushDispatch(thread.ID, []triage.QueuedFlushItem{
		{ID: "after-shutdown", Message: "after", DispatchGeneration: app.currentFlushDispatchGeneration(thread.ID)},
	})
	app.flushDispatch.mu.Lock()
	inflight := app.flushDispatch.inflightItems[thread.ID]
	running := app.flushDispatch.running[thread.ID]
	app.flushDispatch.mu.Unlock()
	if inflight != 0 || running || postShutdownRan.Load() {
		t.Fatalf("post-shutdown flush state = (inflight=%d, running=%v, ran=%v), want all zero/false", inflight, running, postShutdownRan.Load())
	}
}

// TestShutdownCancelsRestoreUndeliveredSendsBlockedOnThreadLock verifies that
// an admitted restoreUndeliveredSends worker parked on a held thread action
// lock unblocks via appCtx cancellation during Shutdown and exits cleanly
// before store close instead of timing out drainFlushDispatch and later writing
// to a closed SQLite store.
func TestShutdownCancelsRestoreUndeliveredSendsBlockedOnThreadLock(t *testing.T) {
	app, _ := newFullyWiredTestApp(t)
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "restore-lock-shutdown-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "restore lock shutdown", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Hold the thread action lock across the entire Shutdown call.
	unlock := app.threadLocks().Lock(thread.ID)
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	// Admit a restoreUndeliveredSends worker on flushDispatch.wg and confirm it
	// is genuinely parked waiting on the held thread action lock.
	restoreReturned := make(chan struct{})
	if !app.flushDispatch.wg.Go(func() {
		defer close(restoreReturned)
		app.restoreUndeliveredSends(thread.ID)
	}) {
		t.Fatal("flushDispatch.wg refused pre-shutdown restoreUndeliveredSends")
	}
	waitUntil(t, 3*time.Second, func() bool {
		return app.threadLocks().Refs(thread.ID) == 2
	})

	var restoreDoneAtStoreClose atomic.Bool
	prevHook := app.shutdownStepFn
	app.shutdownStepFn = func(step string, err error) {
		if prevHook != nil {
			prevHook(step, err)
		}
		if step == "close store" {
			select {
			case <-restoreReturned:
				restoreDoneAtStoreClose.Store(true)
			default:
			}
		}
	}

	start := time.Now()
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed >= reactorDrainTimeout {
		t.Fatalf("Shutdown took %v (>= %v), restoreUndeliveredSends did not cancel promptly", elapsed, reactorDrainTimeout)
	}
	if !restoreDoneAtStoreClose.Load() {
		t.Fatal("restoreUndeliveredSends was still running when store closed")
	}

	// Releasing the lock after Shutdown must not trigger any post-close store access.
	unlock()
	unlock = nil
	app.flushDispatch.wg.Wait()
}

// TestShutdownRestoresCancelledDirectSendToComposerDraft verifies that a
// cancelled direct send (which has no durable flush-queue row and lives only in
// triage's undeliveredSends plus its unconfirmed user_text row) emitted during
// Shutdown Steps 4..4a — after shuttingDown=true and appCtx is already
// cancelled — is NOT dropped: restoreUndeliveredSends acquires the uncontended
// thread lock, deletes the unrun user_text row, and persists the text to the
// composer draft before Step 9 closes SQLite.
func TestShutdownRestoresCancelledDirectSendToComposerDraft(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "shutdown-direct-cancel-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "direct cancel shutdown", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const directText = "my unsent direct message"
	cmdUUID := uuid.NewString()
	userItem := store.Item{
		ID:        "user-direct-1",
		ThreadID:  thread.ID,
		TurnIndex: 1,
		ItemIndex: 0,
		Kind:      "user_text",
		Role:      "user",
		Status:    "completed",
		Summary:   directText,
		CreatedAt: 10,
		UpdatedAt: 10,
	}
	if err := app.store.InsertItem(userItem); err != nil {
		t.Fatalf("InsertItem: %v", err)
	}
	// Register as a direct pending send (no durable flush-queue row, no pendingFlush mark).
	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, userItem.ID, 1, triage.PendingSendExpectation{
		ProviderItemID: cmdUUID,
	})

	lifecycleMeta, err := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: cmdUUID,
		State:       provider.CommandCancelled,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle meta: %v", err)
	}

	// Simulate Claude's command_lifecycle `cancelled` frame arriving during
	// Step 4/4a (after Step 1 set shuttingDown and Step 1b cancelled appCtx,
	// before Step 4a2 drains flush dispatch and Step 9 closes SQLite).
	var lifeCtxWasCancelled atomic.Bool
	app.shutdownStepFn = func(step string, _ error) {
		if step == "drain provider events" {
			lifeCtxWasCancelled.Store(app.lifeCtx().Err() != nil)
			if err := app.triageRouter().Handle(provider.ProviderEvent{
				Kind:     provider.EventCommandLifecycle,
				ThreadID: thread.ID,
				ItemID:   cmdUUID,
				Meta:     lifecycleMeta,
			}); err != nil {
				t.Errorf("triage.Handle: %v", err)
			}
		}
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if !lifeCtxWasCancelled.Load() {
		t.Fatal("expected app.lifeCtx() to already be cancelled before Step 4a")
	}

	// Reopen the SQLite file like a fresh boot and confirm the cancelled direct
	// send was restored to the composer draft and its unrun user row removed.
	reopened := newTestAppAtStorePath(t, dbPath)
	if _, found, err := reopened.store.GetThreadItem(thread.ID, userItem.ID); err != nil {
		t.Fatalf("GetThreadItem after reopen: %v", err)
	} else if found {
		t.Fatalf("unrun direct send user_text row %q survived shutdown instead of being restored", userItem.ID)
	}
	draft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft after reopen: %v", err)
	}
	if !found || !strings.Contains(draft.Content, directText) {
		t.Fatalf("reopened composer draft = (found=%v, content=%q), want %q", found, draft.Content, directText)
	}
}

// TestShutdownCancelsRestoreStaleFlushHandoffBlockedOnMutationLock proves that
// an admitted restoreStaleFlushHandoff worker that already passed its shutdown
// check and acquired threadLocks before blocking on the thread's mutation lock
// unblocks via LockMutationsCtx during Shutdown and exits before store.Close(),
// leaving the durable queue row intact and causing zero post-close store writes.
func TestShutdownCancelsRestoreStaleFlushHandoffBlockedOnMutationLock(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "stale-handoff-mutlock-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "stale handoff mutlock", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	const queueItemID = "durable-stale-queue-item"
	if err := app.store.InsertFlushQueueItem(store.FlushQueueItem{
		ID:         queueItemID,
		ThreadID:   thread.ID,
		Message:    "preserve for next boot",
		EnqueuedAt: 10,
	}); err != nil {
		t.Fatalf("InsertFlushQueueItem: %v", err)
	}

	// Hold the thread's mutation lock across the entire Shutdown call.
	unlockMut := app.threadApplication().LockMutations(thread.ID)
	defer func() {
		if unlockMut != nil {
			unlockMut()
		}
	}()

	// Admit restoreStaleFlushHandoff while threadLocks is free so it passes the
	// initial shuttingDown check, acquires threadLocks, and parks on LockMutationsCtx.
	workerDone := make(chan struct{})
	if !app.flushDispatch.wg.Go(func() {
		defer close(workerDone)
		app.restoreStaleFlushHandoff(thread.ID, []triage.QueuedFlushItem{{
			ID:                 queueItemID,
			Message:            "preserve for next boot",
			EnqueuedAt:         10,
			DispatchGeneration: app.currentFlushDispatchGeneration(thread.ID),
		}})
	}) {
		t.Fatal("flushDispatch.wg refused pre-shutdown restoreStaleFlushHandoff")
	}

	waitUntil(t, 3*time.Second, func() bool {
		return app.threadApplication().MutationRefs(thread.ID) == 2
	})

	var workerDoneAtStoreClose atomic.Bool
	app.shutdownStepFn = func(step string, _ error) {
		if step == "close store" {
			select {
			case <-workerDone:
				workerDoneAtStoreClose.Store(true)
			default:
			}
		}
	}

	start := time.Now()
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed >= reactorDrainTimeout {
		t.Fatalf("Shutdown took %v (>= %v), restoreStaleFlushHandoff did not cancel on mutation lock", elapsed, reactorDrainTimeout)
	}
	if !workerDoneAtStoreClose.Load() {
		t.Fatal("restoreStaleFlushHandoff was still running when store closed")
	}

	// Release the mutation lock AFTER store.Close(); no post-close store access may occur.
	unlockMut()
	unlockMut = nil
	app.flushDispatch.wg.Wait()

	// Reopen the store and verify the durable flush queue row stayed intact.
	reopened := newTestAppAtStorePath(t, dbPath)
	items, err := reopened.store.ListFlushQueueItems(thread.ID)
	if err != nil {
		t.Fatalf("ListFlushQueueItems after reopen: %v", err)
	}
	if len(items) != 1 || items[0].ID != queueItemID {
		t.Fatalf("reopened flush queue items = %+v, want 1 durable row %q", items, queueItemID)
	}
}

// TestShutdownMarksContendedCancelledDirectSendForBootRestore verifies that
// when a cancelled direct send (no durable queue row, no pendingFlush mark)
// arrives during Shutdown while the thread action lock stays held past
// shutdownRestoreGrace (250ms), Shutdown marks pendingFlush on the unrun
// user_text row before store.Close() so the next boot's
// restoreDurableFlushQueueAtBoot deletes the unrun row and restores its text
// into the composer draft instead of stranding it as "sent".
func TestShutdownMarksContendedCancelledDirectSendForBootRestore(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "shutdown-contended-direct-cancel-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "contended direct cancel", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const directText = "contended cancelled direct message"
	cmdUUID := uuid.NewString()
	userItem := store.Item{
		ID:        "user-direct-contended",
		ThreadID:  thread.ID,
		TurnIndex: 1,
		ItemIndex: 0,
		Kind:      "user_text",
		Role:      "user",
		Status:    "completed",
		Summary:   directText,
		CreatedAt: 10,
		UpdatedAt: 10,
	}
	if err := app.store.InsertItem(userItem); err != nil {
		t.Fatalf("InsertItem: %v", err)
	}
	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, userItem.ID, 1, triage.PendingSendExpectation{
		ProviderItemID: cmdUUID,
	})

	// Hold threadLocks across the ENTIRE Shutdown call (past 250ms grace).
	unlock := app.threadLocks().Lock(thread.ID)
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	lifecycleMeta, err := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: cmdUUID,
		State:       provider.CommandCancelled,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle meta: %v", err)
	}
	app.shutdownStepFn = func(step string, _ error) {
		if step == "drain provider events" {
			if err := app.triageRouter().Handle(provider.ProviderEvent{
				Kind:     provider.EventCommandLifecycle,
				ThreadID: thread.ID,
				ItemID:   cmdUUID,
				Meta:     lifecycleMeta,
			}); err != nil {
				t.Errorf("triage.Handle: %v", err)
			}
		}
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	unlock()
	unlock = nil

	// Reopen the SQLite file and run boot recovery like the next app launch.
	reopened := newTestAppAtStorePath(t, dbPath)
	reopened.restoreDurableFlushQueueAtBoot()

	if _, found, err := reopened.store.GetThreadItem(thread.ID, userItem.ID); err != nil {
		t.Fatalf("GetThreadItem after boot restore: %v", err)
	} else if found {
		t.Fatalf("unrun direct send row %q remained shown as sent after boot restore", userItem.ID)
	}
	draft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft after boot restore: %v", err)
	}
	if !found || !strings.Contains(draft.Content, directText) {
		t.Fatalf("reopened composer draft = (found=%v, content=%q), want %q", found, draft.Content, directText)
	}
}

// TestShutdownMarksDiscardedDirectSendForBootRestore verifies that a direct
// send reported as `discarded` by Claude during a clean Shutdown close (which
// deliberately does not fire sendUndelivered or EventSessionStatus("error"))
// is marked pendingFlush before store.Close() and recovered to the composer
// draft on next boot.
func TestShutdownMarksDiscardedDirectSendForBootRestore(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "shutdown-discarded-direct-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "discarded direct shutdown", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const directText = "discarded on clean shutdown"
	cmdUUID := uuid.NewString()
	userItem := store.Item{
		ID:        "user-direct-discarded",
		ThreadID:  thread.ID,
		TurnIndex: 1,
		ItemIndex: 0,
		Kind:      "user_text",
		Role:      "user",
		Status:    "completed",
		Summary:   directText,
		CreatedAt: 10,
		UpdatedAt: 10,
	}
	if err := app.store.InsertItem(userItem); err != nil {
		t.Fatalf("InsertItem: %v", err)
	}
	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, userItem.ID, 1, triage.PendingSendExpectation{
		ProviderItemID: cmdUUID,
	})

	lifecycleMeta, err := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: cmdUUID,
		State:       provider.CommandDiscarded,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle meta: %v", err)
	}
	app.shutdownStepFn = func(step string, _ error) {
		if step == "drain provider events" {
			if err := app.triageRouter().Handle(provider.ProviderEvent{
				Kind:     provider.EventCommandLifecycle,
				ThreadID: thread.ID,
				ItemID:   cmdUUID,
				Meta:     lifecycleMeta,
			}); err != nil {
				t.Errorf("triage.Handle: %v", err)
			}
		}
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	reopened := newTestAppAtStorePath(t, dbPath)
	reopened.restoreDurableFlushQueueAtBoot()

	if _, found, err := reopened.store.GetThreadItem(thread.ID, userItem.ID); err != nil {
		t.Fatalf("GetThreadItem after boot restore: %v", err)
	} else if found {
		t.Fatalf("discarded direct send row %q remained shown as sent after boot restore", userItem.ID)
	}
	draft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft after boot restore: %v", err)
	}
	if !found || !strings.Contains(draft.Content, directText) {
		t.Fatalf("reopened composer draft = (found=%v, content=%q), want %q", found, draft.Content, directText)
	}
}

// TestShutdownJoinsAndCancelsSessionDeathRestoreBlockedOnLock verifies that
// unexpected-death restore goroutines spawned from sessionEventHandler are
// tracked on flushDispatch.wg and cancel their thread-lock waits during
// Shutdown so they exit before store.Close() instead of touching SQLite late.
func TestShutdownJoinsAndCancelsSessionDeathRestoreBlockedOnLock(t *testing.T) {
	app, _ := newTestAppWithStorePath(t)
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "shutdown-death-restore-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "death restore shutdown", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: "tok-death"})

	// Hold threadLocks across Shutdown so the session-death restore goroutines
	// spawned by EventSessionStatus("error") and "disconnected" block on it.
	unlock := app.threadLocks().Lock(thread.ID)
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	handler := startedSessionEventHandler(app, thread.ID, "tok-death", string(provider.Claude))
	handler(provider.ProviderEvent{Kind: provider.EventSessionStatus, ThreadID: thread.ID, Content: "error"})
	handler(provider.ProviderEvent{Kind: provider.EventSessionStatus, ThreadID: thread.ID, Content: "disconnected"})

	// Wait until at least one death-restore goroutine is parked on threadLocks.
	waitUntil(t, 3*time.Second, func() bool {
		return app.threadLocks().Refs(thread.ID) >= 2
	})

	var refsAtStoreClose atomic.Int32
	app.shutdownStepFn = func(step string, _ error) {
		if step == "close store" {
			refsAtStoreClose.Store(int32(app.threadLocks().Refs(thread.ID)))
		}
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if got := refsAtStoreClose.Load(); got != 1 {
		t.Fatalf("threadLocks Refs at store close = %d, want 1 (only test holder; death restores must exit before store close)", got)
	}

	unlock()
	unlock = nil
	app.flushDispatch.wg.Wait()
}

// TestShutdownRecoversTurn1CancelledDirectSendEvenWhenTurn2Exists verifies that
// a cancelled direct send from Turn 1 followed by Turn 2 (while threadLocks is
// held across Shutdown) is marked confirmedUnrun=true before store.Close() and
// unconditionally restored to the composer draft on next boot while Turn 2
// stays intact in the timeline.
func TestShutdownRecoversTurn1CancelledDirectSendEvenWhenTurn2Exists(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "shutdown-turn1-before-turn2-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "turn1 before turn2", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const turn1Text = "turn 1 cancelled direct send"
	cmdUUID := uuid.NewString()
	turn1Item := store.Item{
		ID: "user-turn1-unrun", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: turn1Text,
		CreatedAt: 10, UpdatedAt: 10,
	}
	if err := app.store.InsertItem(turn1Item); err != nil {
		t.Fatalf("InsertItem turn 1: %v", err)
	}
	// Turn 2 already exists in SQLite (which would exclude ordinary pendingFlush!).
	if err := app.store.InsertTurn(store.Turn{
		TurnID: "turn-2-id", ThreadID: thread.ID, TurnIndex: 2, StartedAt: 20,
	}); err != nil {
		t.Fatalf("InsertTurn turn 2: %v", err)
	}
	turn2Item := store.Item{
		ID: "user-turn2-kept", ThreadID: thread.ID, TurnIndex: 2, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: "turn 2 stays",
		CreatedAt: 20, UpdatedAt: 20,
	}
	if err := app.store.InsertItem(turn2Item); err != nil {
		t.Fatalf("InsertItem turn 2: %v", err)
	}

	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, turn1Item.ID, 1, triage.PendingSendExpectation{
		ProviderItemID: cmdUUID,
	})

	// Hold threadLocks across Shutdown so live restore times out past 250ms grace.
	unlock := app.threadLocks().Lock(thread.ID)
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	lifecycleMeta, err := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: cmdUUID,
		State:       provider.CommandCancelled,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle meta: %v", err)
	}
	app.shutdownStepFn = func(step string, _ error) {
		if step == "drain provider events" {
			if err := app.triageRouter().Handle(provider.ProviderEvent{
				Kind:     provider.EventCommandLifecycle,
				ThreadID: thread.ID,
				ItemID:   cmdUUID,
				Meta:     lifecycleMeta,
			}); err != nil {
				t.Errorf("triage.Handle: %v", err)
			}
		}
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	unlock()
	unlock = nil

	reopened := newTestAppAtStorePath(t, dbPath)
	reopened.restoreDurableFlushQueueAtBoot()

	if _, found, err := reopened.store.GetThreadItem(thread.ID, turn1Item.ID); err != nil {
		t.Fatalf("GetThreadItem(turn1): %v", err)
	} else if found {
		t.Fatalf("Turn 1 cancelled direct send row %q survived boot restore", turn1Item.ID)
	}
	if _, found, err := reopened.store.GetThreadItem(thread.ID, turn2Item.ID); err != nil || !found {
		t.Fatalf("Turn 2 item missing after boot restore: found=%v err=%v", found, err)
	}
	draft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if !found || !strings.Contains(draft.Content, turn1Text) {
		t.Fatalf("reopened composer draft = (found=%v, content=%q), want %q", found, draft.Content, turn1Text)
	}
}

// TestShutdownCancelsReconnectDeadSessionBlockedOnMutationLock proves that
// reconnectDeadSession -> stopSessionForRestartCtx -> settleQueueForTeardownCtx
// honors dispatchCtx on LockMutationsCtx and exits cleanly before store.Close()
// when the thread's mutation lock is held across Shutdown.
func TestShutdownCancelsReconnectDeadSessionBlockedOnMutationLock(t *testing.T) {
	app, _ := newTestAppWithStorePath(t)
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "shutdown-reconnect-mutlock-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "reconnect mutlock shutdown", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Hold the thread's mutation lock across the entire Shutdown call.
	unlockMut := app.threadApplication().LockMutations(thread.ID)
	defer func() {
		if unlockMut != nil {
			unlockMut()
		}
	}()

	// Start reconnectDeadSession on flushDispatch.wg (mirroring sessionEventHandler).
	// threadLocks is free so it enters stopSessionForRestartCtx -> settleQueueForTeardownCtx
	// and parks on LockMutationsCtx.
	reconnectDone := make(chan error, 1)
	if !app.flushDispatch.wg.Go(func() {
		reconnectDone <- app.reconnectDeadSession(thread.ID)
	}) {
		t.Fatal("flushDispatch.wg refused pre-shutdown reconnectDeadSession")
	}

	waitUntil(t, 3*time.Second, func() bool {
		return app.threadApplication().MutationRefs(thread.ID) == 2
	})

	var doneAtStoreClose atomic.Bool
	app.shutdownStepFn = func(step string, _ error) {
		if step == "close store" {
			select {
			case <-reconnectDone:
				doneAtStoreClose.Store(true)
			default:
			}
		}
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if !doneAtStoreClose.Load() {
		t.Fatal("reconnectDeadSession was still blocked on mutation lock when store closed")
	}

	unlockMut()
	unlockMut = nil
	app.flushDispatch.wg.Wait()
}

// TestShutdownJoinsActiveRestoreUndeliveredSendPastExpiredCtxBeforeStoreClose
// deterministically gates restoreUndeliveredSends inside restoreQueuedDraft
// (right before SQLite GetThreadDraft), expires Shutdown's context while the
// worker is mid-read, verifies SQLite does NOT close underneath the worker,
// releases the read, and asserts zero closed-store/restore errors and that the
// unrun send is persisted in the composer draft (with its user row retired) on
// reopen.
func TestShutdownJoinsActiveRestoreUndeliveredSendPastExpiredCtxBeforeStoreClose(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	bus := transport.NewEventBus(0)
	defer bus.Close()
	sub := bus.Subscribe()
	defer sub.Close()
	app.SetEventBus(bus)
	var (
		triageErrMu   sync.Mutex
		triageErrMsgs []string
	)
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(evt eventchan.Event) {
		if strings.Contains(fmt.Sprint(evt.Data()), "Could not restore") || strings.Contains(fmt.Sprint(evt.Data()), "database is closed") {
			triageErrMu.Lock()
			triageErrMsgs = append(triageErrMsgs, fmt.Sprintf("%s: %+v", evt.Name(), evt.Data()))
			triageErrMu.Unlock()
		}
	}})))

	thread := store.Thread{
		ID: "shutdown-active-restore-join-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "active restore join", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const directText = "direct send mid-draft-read during shutdown"
	cmdUUID := uuid.NewString()
	userItem := store.Item{
		ID: "user-direct-mid-read", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: directText,
		CreatedAt: 10, UpdatedAt: 10,
	}
	if err := app.store.InsertItem(userItem); err != nil {
		t.Fatalf("InsertItem: %v", err)
	}
	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, userItem.ID, 1, triage.PendingSendExpectation{
		ProviderItemID: cmdUUID,
	})

	enteredDraftRead := make(chan struct{})
	releaseDraftRead := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseDraftRead) })
	app.flushDispatch.testBeforeRestoreDraftRead = func(gotThreadID string) {
		if gotThreadID != thread.ID {
			return
		}
		close(enteredDraftRead)
		<-releaseDraftRead
	}

	// Emit command_lifecycle cancelled before Shutdown so restoreUndeliveredSends
	// enters restoreQueuedDraft and parks right before GetThreadDraft.
	lifecycleMeta, err := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: cmdUUID,
		State:       provider.CommandCancelled,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle meta: %v", err)
	}
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind:     provider.EventCommandLifecycle,
		ThreadID: thread.ID,
		ItemID:   cmdUUID,
		Meta:     lifecycleMeta,
	}); err != nil {
		t.Fatalf("Handle(cancelled): %v", err)
	}
	select {
	case <-enteredDraftRead:
	case <-time.After(3 * time.Second):
		t.Fatal("restoreUndeliveredSends did not reach restoreQueuedDraft")
	}

	var storeClosed atomic.Bool
	app.shutdownStepFn = func(step string, _ error) {
		if step == "close store" {
			storeClosed.Store(true)
		}
	}
	enteredJoinActiveStore := make(chan struct{})
	var joinOnce sync.Once
	app.flushDispatch.testOnJoinActiveStoreWait = func() {
		joinOnce.Do(func() { close(enteredJoinActiveStore) })
	}

	// Expire Shutdown's ctx well before we release the draft read.
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelShutdown()
	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- app.Shutdown(shutdownCtx)
	}()

	// Wait until joinWorkGroup enters its post-deadline wait and Shutdown is
	// parked in its unbounded Group.Wait: no bounded wait can then let
	// store.Close() run underneath the active restore worker.
	<-shutdownCtx.Done()
	select {
	case <-enteredJoinActiveStore:
	case <-time.After(3 * time.Second):
		t.Fatal("drainFlushDispatch did not enter joinActiveStoreRestores post-deadline wait")
	}
	waitfor.Until(t, "Shutdown to park in the unbounded join of the restore", func() bool {
		return goroutineParked("[chan receive", "(*App).Shutdown(", "(*App).joinWorkGroup(", "workgroup.(*Group).Wait(")
	})
	if storeClosed.Load() {
		t.Fatal("store.Close() ran while active restoreUndeliveredSends was still mid-draft-read")
	}
	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned early (%v) while active restoreUndeliveredSends was mid-draft-read", err)
	default:
	}

	// Release the draft read: restore must finish cleanly against the still-open
	// SQLite store, then Shutdown completes and closes the store.
	releaseOnce.Do(func() { close(releaseDraftRead) })
	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not finish after active restoreUndeliveredSends was released")
	}
	app.flushDispatch.wg.Wait()

	// Drain emitted events and verify queue_restored committed with zero errors.
	var sawQueueRestored bool
	for {
		select {
		case evt := <-sub.Events():
			if evt.Channel == string(eventchan.ProviderQueueRestored) {
				sawQueueRestored = true
			}
			payload := string(evt.Data)
			if strings.Contains(payload, "Could not restore") || strings.Contains(payload, "database is closed") {
				t.Fatalf("unexpected restore error event on bus (%s): %s", evt.Channel, payload)
			}
		default:
			goto checkedEvents
		}
	}
checkedEvents:
	triageErrMu.Lock()
	gotTriageErrs := append([]string(nil), triageErrMsgs...)
	triageErrMu.Unlock()
	if len(gotTriageErrs) > 0 {
		t.Fatalf("unexpected triage error events during shutdown restore: %v", gotTriageErrs)
	}
	if !sawQueueRestored {
		t.Fatal("expected provider:queue_restored event after releasing gated draft read")
	}

	// Reopen SQLite and confirm the unrun row was retired and its text reached
	// the composer draft.
	reopened := newTestAppAtStorePath(t, dbPath)
	reopened.restoreDurableFlushQueueAtBoot()

	if _, found, err := reopened.store.GetThreadItem(thread.ID, userItem.ID); err != nil {
		t.Fatalf("GetThreadItem: %v", err)
	} else if found {
		t.Fatalf("unrun user row %q still exists in reopened store", userItem.ID)
	}
	draft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if !found || !strings.Contains(draft.Content, directText) {
		t.Fatalf("reopened composer draft = (found=%v, content=%q), want %q", found, draft.Content, directText)
	}
}

// TestShutdownJoinsActiveSessionDeathAndStaleHandoffRestoresBeforeStoreClose
// verifies that BOTH restoreUnconfirmedQueueOnSessionDeathIf (session-death
// path) and restoreStaleFlushHandoff acquire the activeStoreWG gate before
// touching triage/SQLite, so joinActiveStoreRestores waits for them even past
// an expired Shutdown context and prevents store.Close() from running under
// an active draft read.
func TestShutdownJoinsActiveSessionDeathAndStaleHandoffRestoresBeforeStoreClose(t *testing.T) {
	cases := []struct {
		name  string
		start func(t *testing.T, app *App, threadID, queueID, text string)
	}{
		{
			name: "session_death",
			start: func(t *testing.T, app *App, threadID, queueID, text string) {
				t.Helper()
				app.triageRouter().RegisterQueueItem(threadID, triage.QueuedFlushItem{
					ID:                 queueID,
					Message:            text,
					EnqueuedAt:         10,
					DispatchGeneration: app.currentFlushDispatchGeneration(threadID),
				})
				if !app.flushDispatch.wg.Go(func() {
					app.restoreUnconfirmedQueueOnSessionDeathIf(threadID, nil)
				}) {
					t.Fatal("flushDispatch.wg refused pre-shutdown session-death restore")
				}
			},
		},
		{
			name: "stale_handoff",
			start: func(t *testing.T, app *App, threadID, queueID, text string) {
				t.Helper()
				gen := app.currentFlushDispatchGeneration(threadID)
				if !app.flushDispatch.wg.Go(func() {
					app.restoreStaleFlushHandoff(threadID, []triage.QueuedFlushItem{{
						ID:                 queueID,
						Message:            text,
						EnqueuedAt:         10,
						DispatchGeneration: gen,
					}})
				}) {
					t.Fatal("flushDispatch.wg refused pre-shutdown stale-handoff restore")
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, dbPath := newTestAppWithStorePath(t)
			app.appCtx, app.appCancel = context.WithCancel(context.Background())
			bus := transport.NewEventBus(0)
			defer bus.Close()
			sub := bus.Subscribe()
			defer sub.Close()
			app.SetEventBus(bus)
			var (
				triageErrMu   sync.Mutex
				triageErrMsgs []string
			)
			app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(evt eventchan.Event) {
				if strings.Contains(fmt.Sprint(evt.Data()), "Could not restore") || strings.Contains(fmt.Sprint(evt.Data()), "database is closed") {
					triageErrMu.Lock()
					triageErrMsgs = append(triageErrMsgs, fmt.Sprintf("%s: %+v", evt.Name(), evt.Data()))
					triageErrMu.Unlock()
				}
			}})))

			thread := store.Thread{
				ID: "shutdown-active-" + tc.name + "-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
				Title: tc.name, Provider: string(provider.Claude), Model: "sonnet",
				Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
			}
			if err := app.store.CreateThread(thread); err != nil {
				t.Fatalf("CreateThread: %v", err)
			}

			queueID := "q-" + tc.name
			queuedText := "queued text mid-read " + tc.name
			if err := app.store.InsertFlushQueueItem(store.FlushQueueItem{
				ID:         queueID,
				ThreadID:   thread.ID,
				Message:    queuedText,
				EnqueuedAt: 10,
			}); err != nil {
				t.Fatalf("InsertFlushQueueItem: %v", err)
			}

			enteredDraftRead := make(chan struct{})
			releaseDraftRead := make(chan struct{})
			var releaseOnce sync.Once
			defer releaseOnce.Do(func() { close(releaseDraftRead) })
			app.flushDispatch.testBeforeRestoreDraftRead = func(gotThreadID string) {
				if gotThreadID != thread.ID {
					return
				}
				close(enteredDraftRead)
				<-releaseDraftRead
			}

			tc.start(t, app, thread.ID, queueID, queuedText)

			select {
			case <-enteredDraftRead:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s did not reach restoreQueuedDraft", tc.name)
			}

			var storeClosed atomic.Bool
			app.shutdownStepFn = func(step string, _ error) {
				if step == "close store" {
					storeClosed.Store(true)
				}
			}
			enteredJoinActiveStore := make(chan struct{})
			var joinOnce sync.Once
			app.flushDispatch.testOnJoinActiveStoreWait = func() {
				joinOnce.Do(func() { close(enteredJoinActiveStore) })
			}

			shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancelShutdown()
			shutdownDone := make(chan error, 1)
			go func() {
				shutdownDone <- app.Shutdown(shutdownCtx)
			}()

			<-shutdownCtx.Done()
			select {
			case <-enteredJoinActiveStore:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s: drainFlushDispatch did not enter joinActiveStoreRestores wait", tc.name)
			}
			// Parked in the unbounded Group.Wait, no bounded wait can let the
			// store close underneath the restore.
			waitfor.Until(t, "Shutdown to park in the unbounded join of the restore", func() bool {
				return goroutineParked("[chan receive", "(*App).Shutdown(", "(*App).joinWorkGroup(", "workgroup.(*Group).Wait(")
			})
			if storeClosed.Load() {
				t.Fatalf("%s: store.Close() ran while restore was still mid-draft-read", tc.name)
			}

			releaseOnce.Do(func() { close(releaseDraftRead) })
			select {
			case <-shutdownDone:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: Shutdown did not finish after releasing draft read", tc.name)
			}
			app.flushDispatch.wg.Wait()

			for {
				select {
				case evt := <-sub.Events():
					payload := string(evt.Data)
					if strings.Contains(payload, "Could not restore") || strings.Contains(payload, "database is closed") {
						t.Fatalf("%s: unexpected restore error on bus (%s): %s", tc.name, evt.Channel, payload)
					}
				default:
					goto drained
				}
			}
		drained:
			triageErrMu.Lock()
			gotErrs := append([]string(nil), triageErrMsgs...)
			triageErrMu.Unlock()
			if len(gotErrs) > 0 {
				t.Fatalf("%s: unexpected triage error events: %v", tc.name, gotErrs)
			}

			reopened := newTestAppAtStorePath(t, dbPath)
			draft, found, err := reopened.store.GetThreadDraft(thread.ID)
			if err != nil {
				t.Fatalf("GetThreadDraft: %v", err)
			}
			if !found || !strings.Contains(draft.Content, queuedText) {
				t.Fatalf("%s: reopened draft = (found=%v, content=%q), want %q", tc.name, found, draft.Content, queuedText)
			}
		})
	}
}

// TestCancelledDirectSendSurvivesRefusedDraftWriteBeforeLaterTurnOnReopen
// verifies that when a Turn-1 cancelled direct send's draft restore fails
// (refuseDraftWrites) and falls back to rowless in-memory requeue, its
// timeline user row is marked confirmedUnrun=true in SQLite so next boot
// recovers the text into the composer draft even when Turn 2 already exists.
func TestCancelledDirectSendSurvivesRefusedDraftWriteBeforeLaterTurnOnReopen(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "refused-draft-turn1-direct-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "refused draft direct send", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const turn1Text = "turn 1 direct send surviving refused draft write"
	cmdUUID := uuid.NewString()
	turn1Item := store.Item{
		ID: "user-turn1-refused-draft", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: turn1Text,
		CreatedAt: 10, UpdatedAt: 10,
	}
	if err := app.store.InsertItem(turn1Item); err != nil {
		t.Fatalf("InsertItem turn 1: %v", err)
	}
	// Turn 2 already exists in SQLite (ordinary pendingFlush would treat Turn 1 as history).
	if err := app.store.InsertTurn(store.Turn{
		TurnID: "turn-2-after-refused", ThreadID: thread.ID, TurnIndex: 2, StartedAt: 20,
	}); err != nil {
		t.Fatalf("InsertTurn turn 2: %v", err)
	}
	turn2Item := store.Item{
		ID: "user-turn2-preserved", ThreadID: thread.ID, TurnIndex: 2, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: "turn 2 stays",
		CreatedAt: 20, UpdatedAt: 20,
	}
	if err := app.store.InsertItem(turn2Item); err != nil {
		t.Fatalf("InsertItem turn 2: %v", err)
	}

	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, turn1Item.ID, 1, triage.PendingSendExpectation{
		ProviderItemID: cmdUUID,
	})

	// Refuse draft writes (same triggers as refuseDraftWrites) while the live
	// cancelled-direct-send restore runs, forcing fallback to rowless requeue.
	restoreDraftWrites := refuseDraftWrites(t, reviewDispatch{dbPath: dbPath})

	lifecycleMeta, err := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: cmdUUID,
		State:       provider.CommandCancelled,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle meta: %v", err)
	}
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind:     provider.EventCommandLifecycle,
		ThreadID: thread.ID,
		ItemID:   cmdUUID,
		Meta:     lifecycleMeta,
	}); err != nil {
		t.Fatalf("Handle(cancelled): %v", err)
	}

	// Wait for the restore worker to finish its failed draft write + requeue.
	waitUntil(t, 3*time.Second, func() bool {
		return app.triageRouter().QueuedFlushItemCount(thread.ID) == 1
	})
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// Clear the transient draft-write refusal before next boot recovery.
	restoreDraftWrites()

	reopened := newTestAppAtStorePath(t, dbPath)
	reopened.restoreDurableFlushQueueAtBoot()

	if _, found, err := reopened.store.GetThreadItem(thread.ID, turn1Item.ID); err != nil {
		t.Fatalf("GetThreadItem(turn1): %v", err)
	} else if found {
		t.Fatalf("Turn 1 cancelled direct send row %q survived boot recovery after refused draft write", turn1Item.ID)
	}
	if _, found, err := reopened.store.GetThreadItem(thread.ID, turn2Item.ID); err != nil || !found {
		t.Fatalf("Turn 2 item missing after boot recovery: found=%v err=%v", found, err)
	}
	draft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if !found || !strings.Contains(draft.Content, turn1Text) {
		t.Fatalf("reopened composer draft = (found=%v, content=%q), want %q", found, draft.Content, turn1Text)
	}
}

type shutdownStubProviderSession struct {
	provider.Session
	sendFn  func(ctx context.Context, content string, opts provider.SendOptions) error
	closeFn func() error
}

func (s *shutdownStubProviderSession) Send(ctx context.Context, content string, opts provider.SendOptions) error {
	if s.sendFn != nil {
		return s.sendFn(ctx, content, opts)
	}
	return nil
}

func (s *shutdownStubProviderSession) Interrupt(context.Context) error { return nil }
func (s *shutdownStubProviderSession) PID() int                        { return 0 }
func (s *shutdownStubProviderSession) Connection() provider.Connection { return nil }
func (s *shutdownStubProviderSession) OwnedProcesses() []provider.OwnedProcess {
	return nil
}
func (s *shutdownStubProviderSession) Close() error {
	if s.closeFn != nil {
		return s.closeFn()
	}
	return nil
}

// TestDoubleFailureRetainsSingleOwnerAndRestoresOnce proves per-item ownership
// transfer when draft writes fail AND one item's confirmedUnrun update also
// fails: the healthy sibling transfers to the flush queue and leaves
// undeliveredSends, while the doubly-failed item stays owned solely by
// undeliveredSends (NOT registered in the flush queue). Lifting both refusals
// and re-running restore recovers each message exactly once.
func TestDoubleFailureRetainsSingleOwnerAndRestoresOnce(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}}))
	// Do NOT auto-spawn restore goroutine on Handle so both items enter
	// undeliveredSends together in one batch for restoreUndeliveredSends.

	thread := store.Thread{
		ID: "double-fail-single-owner-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "double fail single owner", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const textA = "sibling-a-transfers-to-queue"
	const textB = "sibling-b-double-fails-stays-in-undelivered"
	itemA := store.Item{
		ID: "user-double-fail-a", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: textA,
		CreatedAt: 10, UpdatedAt: 10,
	}
	itemB := store.Item{
		ID: "user-double-fail-b", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed", Summary: textB,
		CreatedAt: 11, UpdatedAt: 11,
	}
	for _, it := range []store.Item{itemA, itemB} {
		if err := app.store.InsertItem(it); err != nil {
			t.Fatalf("InsertItem(%s): %v", it.ID, err)
		}
	}
	cmdA := uuid.NewString()
	cmdB := uuid.NewString()
	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, itemA.ID, 1, triage.PendingSendExpectation{ProviderItemID: cmdA})
	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, itemB.ID, 1, triage.PendingSendExpectation{ProviderItemID: cmdB})

	for _, cmd := range []string{cmdA, cmdB} {
		meta, err := json.Marshal(provider.CommandLifecycleMeta{CommandUUID: cmd, State: provider.CommandCancelled})
		if err != nil {
			t.Fatalf("marshal lifecycle meta: %v", err)
		}
		if err := app.triageRouter().Handle(provider.ProviderEvent{
			Kind: provider.EventCommandLifecycle, ThreadID: thread.ID, ItemID: cmd, Meta: meta,
		}); err != nil {
			t.Fatalf("Handle(%s): %v", cmd, err)
		}
	}

	// Refuse ALL draft writes AND refuse confirmedUnrun UPDATE on itemB only.
	restoreDraftWrites := refuseDraftWrites(t, reviewDispatch{dbPath: dbPath})
	execOnStore(t, dbPath, `CREATE TRIGGER refuse_item_b_meta_update BEFORE UPDATE ON items WHEN NEW.id = 'user-double-fail-b' BEGIN SELECT RAISE(ABORT, 'injected meta update failure'); END`)
	restoreItemBUpdate := func() {
		execOnStore(t, dbPath, `DROP TRIGGER refuse_item_b_meta_update`)
	}

	app.restoreUndeliveredSends(thread.ID)

	// itemA transferred to the flush queue (1 queued item); itemB did NOT.
	if got := app.triageRouter().QueuedFlushItemCount(thread.ID); got != 1 {
		t.Fatalf("QueuedFlushItemCount = %d after partial double failure, want 1 (only itemA)", got)
	}
	// undeliveredSends must retain ONLY itemB (not itemA).
	remaining := app.triageRouter().PeekUndeliveredSends(thread.ID)
	if len(remaining) != 1 || remaining[0].QuietItem == nil || remaining[0].QuietItem.ID != itemB.ID {
		t.Fatalf("PeekUndeliveredSends = %+v, want only %s", remaining, itemB.ID)
	}

	// Lift both refusals and run restore again: itemB restores to draft ONCE,
	// itemA stays solely in the flush queue (not duplicated into draft).
	restoreItemBUpdate()
	restoreDraftWrites()

	app.restoreUndeliveredSends(thread.ID)

	if again := app.triageRouter().PeekUndeliveredSends(thread.ID); len(again) != 0 {
		t.Fatalf("PeekUndeliveredSends after retry = %+v, want empty", again)
	}
	draft, found, err := app.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if !found || strings.Count(draft.Content, textB) != 1 {
		t.Fatalf("composer draft after retry = (found=%v, content=%q), want %q exactly once", found, draft.Content, textB)
	}
	if strings.Count(draft.Content, textA) != 0 {
		t.Fatalf("composer draft unexpectedly duplicated healthy sibling %q: %q", textA, draft.Content)
	}

	// Shutdown and reopen: itemA (marked confirmedUnrun when transferred) now
	// recovers alongside itemB, each appearing exactly once.
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	reopened := newTestAppAtStorePath(t, dbPath)
	reopened.restoreDurableFlushQueueAtBoot()
	reopenedDraft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("reopened GetThreadDraft: %v", err)
	}
	if !found || strings.Count(reopenedDraft.Content, textA) != 1 || strings.Count(reopenedDraft.Content, textB) != 1 {
		t.Fatalf("reopened draft = (found=%v, content=%q), want %q once and %q once", found, reopenedDraft.Content, textA, textB)
	}
}

// TestRefusedDraftWriteRequeuedDirectSendSurvivesBlockedRedispatchShutdown
// extends the refuseDraftWrites scenario: after a Turn-1 cancelled direct send
// falls back to rowless requeue (marked confirmedUnrun), redispatching it to a
// blocked provider with no active turn (!eagerPersist) must preserve a durable
// copy across StaleUserItemID cleanup so Shutdown + reopen recovers the text
// exactly once.
func TestRefusedDraftWriteRequeuedDirectSendSurvivesBlockedRedispatchShutdown(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "refused-draft-redispatch-shutdown-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "refused draft redispatch shutdown", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const turn1Text = "turn 1 direct send surviving blocked redispatch shutdown"
	cmdUUID := uuid.NewString()
	turn1Item := store.Item{
		ID: "user-turn1-redispatch-blocked", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: turn1Text,
		CreatedAt: 10, UpdatedAt: 10,
	}
	if err := app.store.InsertItem(turn1Item); err != nil {
		t.Fatalf("InsertItem turn 1: %v", err)
	}
	if err := app.store.InsertTurn(store.Turn{
		TurnID: "turn-2-redispatch", ThreadID: thread.ID, TurnIndex: 2, StartedAt: 20,
	}); err != nil {
		t.Fatalf("InsertTurn turn 2: %v", err)
	}
	turn2Item := store.Item{
		ID: "user-turn2-redispatch", ThreadID: thread.ID, TurnIndex: 2, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: "turn 2 stays",
		CreatedAt: 20, UpdatedAt: 20,
	}
	if err := app.store.InsertItem(turn2Item); err != nil {
		t.Fatalf("InsertItem turn 2: %v", err)
	}

	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, turn1Item.ID, 1, triage.PendingSendExpectation{
		ProviderItemID: cmdUUID,
	})

	restoreDraftWrites := refuseDraftWrites(t, reviewDispatch{dbPath: dbPath})

	lifecycleMeta, err := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: cmdUUID,
		State:       provider.CommandCancelled,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle meta: %v", err)
	}
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventCommandLifecycle, ThreadID: thread.ID, ItemID: cmdUUID, Meta: lifecycleMeta,
	}); err != nil {
		t.Fatalf("Handle(cancelled): %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		return app.triageRouter().QueuedFlushItemCount(thread.ID) == 1
	})

	// Install a live provider session whose Send blocks until ctx cancels, then
	// redispatch the requeued rowless direct send (no active turn -> !eagerPersist).
	sendEntered := make(chan struct{})
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Claude),
		Token:    "tok-blocked-redispatch",
		Session: &shutdownStubProviderSession{
			sendFn: func(ctx context.Context, _ string, _ provider.SendOptions) error {
				close(sendEntered)
				<-ctx.Done()
				return ctx.Err()
			},
		},
	})
	if !app.triageRouter().FlushQueuedItems(thread.ID) {
		t.Fatal("FlushQueuedItems did not dispatch the requeued direct send")
	}

	select {
	case <-sendEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("redispatch did not reach blocked provider Send")
	}

	// Trigger Shutdown while provider Send is blocked after StaleUserItemID cleanup.
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	restoreDraftWrites()

	reopened := newTestAppAtStorePath(t, dbPath)
	reopened.restoreDurableFlushQueueAtBoot()

	if _, found, err := reopened.store.GetThreadItem(thread.ID, turn1Item.ID); err != nil {
		t.Fatalf("GetThreadItem(turn1): %v", err)
	} else if found {
		t.Fatalf("Turn 1 stale row %q still exists in reopened store", turn1Item.ID)
	}
	if _, found, err := reopened.store.GetThreadItem(thread.ID, turn2Item.ID); err != nil || !found {
		t.Fatalf("Turn 2 item missing: found=%v err=%v", found, err)
	}
	draft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if !found || strings.Count(draft.Content, turn1Text) != 1 {
		t.Fatalf("reopened composer draft = (found=%v, content=%q), want %q exactly once", found, draft.Content, turn1Text)
	}
}

// TestShutdownJoinsAcceptedFlushDispatchSettlementBeforeStoreClose gates a
// flush-dispatch worker right after provider acceptance and before durable
// queue row deletion, expires Shutdown's context, proves store.Close() waits
// for settlement, releases the gate, and asserts the delivered text does NOT
// reappear in the composer draft on reopen.
func TestShutdownJoinsAcceptedFlushDispatchSettlementBeforeStoreClose(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "shutdown-join-accepted-settle-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "accepted flush settle join", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const deliveredText = "already delivered queued message"
	const queueID = "q-accepted-settle"
	if err := app.store.InsertFlushQueueItem(store.FlushQueueItem{
		ID:         queueID,
		ThreadID:   thread.ID,
		Message:    deliveredText,
		EnqueuedAt: 10,
	}); err != nil {
		t.Fatalf("InsertFlushQueueItem: %v", err)
	}

	var sendAccepted atomic.Bool
	enteredAfterAccept := make(chan struct{})
	releaseAfterAccept := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseAfterAccept) })
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Claude),
		Token:    "tok-accepted-settle",
		Session: &shutdownStubProviderSession{
			sendFn: func(context.Context, string, provider.SendOptions) error {
				// Provider accepted the write, then delays returning to
				// dispatchFlushGroup/settleFlushGroup until after Shutdown's
				// context expires — proving postSendWG was reserved BEFORE the
				// provider write and keeps SQLite open through row retirement.
				sendAccepted.Store(true)
				close(enteredAfterAccept)
				<-releaseAfterAccept
				return nil
			},
		},
	})

	app.enqueueFlushDispatch(thread.ID, []triage.QueuedFlushItem{{
		ID:                 queueID,
		Message:            deliveredText,
		EnqueuedAt:         10,
		DispatchGeneration: app.currentFlushDispatchGeneration(thread.ID),
	}})

	select {
	case <-enteredAfterAccept:
	case <-time.After(3 * time.Second):
		t.Fatal("flush dispatch worker did not reach provider Send acceptance gate")
	}
	if !sendAccepted.Load() {
		t.Fatal("expected provider Send to have accepted before gating return")
	}

	var storeClosed atomic.Bool
	app.shutdownStepFn = func(step string, _ error) {
		if step == "close store" {
			storeClosed.Store(true)
		}
	}
	enteredJoinActiveStore := make(chan struct{})
	var joinOnce sync.Once
	app.flushDispatch.testOnJoinActiveStoreWait = func() {
		joinOnce.Do(func() { close(enteredJoinActiveStore) })
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelShutdown()
	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- app.Shutdown(shutdownCtx)
	}()

	<-shutdownCtx.Done()
	select {
	case <-enteredJoinActiveStore:
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not enter postSendWG wait for accepted post-send settlement")
	}
	// Parked in the unbounded Group.Wait, no bounded wait can let the store
	// close underneath the settlement.
	waitfor.Until(t, "Shutdown to park in the unbounded join of the settlement", func() bool {
		return goroutineParked("[chan receive", "(*App).Shutdown(", "(*App).joinWorkGroup(", "workgroup.(*Group).Wait(")
	})
	if storeClosed.Load() {
		t.Fatal("store.Close() ran while accepted flush dispatch settlement was still retiring durable queue row")
	}

	releaseOnce.Do(func() { close(releaseAfterAccept) })
	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not finish after releasing provider Send return")
	}
	app.flushDispatch.wg.Wait()

	reopened := newTestAppAtStorePath(t, dbPath)
	reopened.restoreDurableFlushQueueAtBoot()

	remainingRows, err := reopened.store.ListFlushQueueItems(thread.ID)
	if err != nil {
		t.Fatalf("ListFlushQueueItems: %v", err)
	}
	if len(remainingRows) != 0 {
		t.Fatalf("remaining durable flush_queue_items = %+v, want empty", remainingRows)
	}
	draft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if found && strings.Contains(draft.Content, deliveredText) {
		t.Fatalf("already-delivered message %q reappeared in composer draft after reopen: %q", deliveredText, draft.Content)
	}
}

// TestDoubleFailureSurvivesRestartAndPreInitTeardownAndRestoresOnce proves that
// CleanupThread (restart teardown via stopSessionForRestart) and
// CleanupThreadIfEpoch (pre-init teardown via teardownDeadPreInitSessionLocked)
// both preserve doubly-failed untransferred direct sends in undeliveredSends so
// lifting write failures and running restore recovers the text exactly once.
func TestDoubleFailureSurvivesRestartAndPreInitTeardownAndRestoresOnce(t *testing.T) {
	cases := []struct {
		name     string
		teardown func(t *testing.T, app *App, threadID, token string)
	}{
		{
			name: "restart_teardown",
			teardown: func(t *testing.T, app *App, threadID, _ string) {
				t.Helper()
				unlock := app.threadLocks().Lock(threadID)
				defer unlock()
				if err := app.stopSessionForRestart(threadID); err != nil {
					t.Fatalf("stopSessionForRestart: %v", err)
				}
			},
		},
		{
			name: "pre_init_teardown",
			teardown: func(t *testing.T, app *App, threadID, token string) {
				t.Helper()
				unlock := app.threadLocks().Lock(threadID)
				defer unlock()
				if err := app.teardownDeadPreInitSessionLocked(threadID, token); err != nil {
					t.Fatalf("teardownDeadPreInitSessionLocked: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, dbPath := newTestAppWithStorePath(t)
			app.appCtx, app.appCancel = context.WithCancel(context.Background())
			app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}}))

			thread := store.Thread{
				ID: "double-fail-" + tc.name + "-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
				Title: tc.name, Provider: string(provider.Claude), Model: "sonnet",
				Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
			}
			if err := app.store.CreateThread(thread); err != nil {
				t.Fatalf("CreateThread: %v", err)
			}

			const text = "doubly-failed direct send surviving teardown"
			itemID := "user-double-fail-" + tc.name
			cmdUUID := uuid.NewString()
			if err := app.store.InsertItem(store.Item{
				ID: itemID, ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
				Kind: "user_text", Role: "user", Status: "completed", Summary: text,
				CreatedAt: 10, UpdatedAt: 10,
			}); err != nil {
				t.Fatalf("InsertItem: %v", err)
			}
			app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, itemID, 1, triage.PendingSendExpectation{
				ProviderItemID: cmdUUID,
			})
			meta, err := json.Marshal(provider.CommandLifecycleMeta{CommandUUID: cmdUUID, State: provider.CommandCancelled})
			if err != nil {
				t.Fatalf("marshal lifecycle meta: %v", err)
			}
			if err := app.triageRouter().Handle(provider.ProviderEvent{
				Kind: provider.EventCommandLifecycle, ThreadID: thread.ID, ItemID: cmdUUID, Meta: meta,
			}); err != nil {
				t.Fatalf("Handle(cancelled): %v", err)
			}

			token := "tok-" + tc.name
			app.sessionManager().put(thread.ID, session{
				Provider: string(provider.Claude),
				Token:    token,
				Session:  &shutdownStubProviderSession{},
			})

			// Inject both draft-write refusal AND items UPDATE refusal so
			// teardown's restore fails both draft save and confirmedUnrun mark.
			restoreDraftWrites := refuseDraftWrites(t, reviewDispatch{dbPath: dbPath})
			triggerName := "refuse_meta_update_" + tc.name
			execOnStore(t, dbPath, fmt.Sprintf(`CREATE TRIGGER %s BEFORE UPDATE ON items WHEN NEW.id = '%s' BEGIN SELECT RAISE(ABORT, 'injected meta failure'); END`, triggerName, itemID))
			restoreMetaUpdate := func() {
				execOnStore(t, dbPath, "DROP TRIGGER "+triggerName)
			}

			tc.teardown(t, app, thread.ID, token)

			// Must NOT be in flush queue (single owner), MUST survive in undeliveredSends.
			if got := app.triageRouter().QueuedFlushItemCount(thread.ID); got != 0 {
				t.Fatalf("%s: QueuedFlushItemCount = %d, want 0", tc.name, got)
			}
			remaining := app.triageRouter().PeekUndeliveredSends(thread.ID)
			if len(remaining) != 1 || remaining[0].QuietItem == nil || remaining[0].QuietItem.ID != itemID {
				t.Fatalf("%s: PeekUndeliveredSends after teardown = %+v, want [%s]", tc.name, remaining, itemID)
			}

			// Lift write failures and run restore: text recovers exactly once.
			restoreMetaUpdate()
			restoreDraftWrites()

			app.restoreUndeliveredSends(thread.ID)

			if after := app.triageRouter().PeekUndeliveredSends(thread.ID); len(after) != 0 {
				t.Fatalf("%s: PeekUndeliveredSends after restore = %+v, want empty", tc.name, after)
			}
			draft, found, err := app.store.GetThreadDraft(thread.ID)
			if err != nil {
				t.Fatalf("GetThreadDraft: %v", err)
			}
			if !found || strings.Count(draft.Content, text) != 1 {
				t.Fatalf("%s: draft = (found=%v, content=%q), want %q exactly once", tc.name, found, draft.Content, text)
			}
		})
	}
}

// TestEagerPersistFailureDuringActiveClaudeTurnPreservesPromotedDirectSendOnce
// proves that promoting a rowless confirmedUnrun direct-send retry runs even
// when eagerPersist is true (active Claude turn): if the fresh quiet-row insert
// fails, zero provider sends occur, the promoted flush_queue_items row stays
// durable across requeue and reopen, and boot recovery restores the text
// exactly once.
func TestEagerPersistFailureDuringActiveClaudeTurnPreservesPromotedDirectSendOnce(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "eager-persist-fail-direct-retry-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "eager persist fail retry", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const turn1Text = "turn 1 direct send surviving eager quiet-row insert failure"
	cmdUUID := uuid.NewString()
	turn1Item := store.Item{
		ID: "user-turn1-eager-fail", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: turn1Text,
		CreatedAt: 10, UpdatedAt: 10,
	}
	if err := app.store.InsertItem(turn1Item); err != nil {
		t.Fatalf("InsertItem turn 1: %v", err)
	}
	// Seed an active Turn 2 in SQLite (CompletedAt == nil) so
	// resolveUserMessagePlacement selects messagePersistQuiet (eagerPersist == true)
	// for Claude flush dispatch.
	if err := app.store.InsertTurn(store.Turn{
		TurnID: "turn-2-active", ThreadID: thread.ID, TurnIndex: 2, StartedAt: 20,
	}); err != nil {
		t.Fatalf("InsertTurn turn 2: %v", err)
	}
	if _, found, err := app.store.GetActiveTurn(thread.ID); err != nil || !found {
		t.Fatalf("GetActiveTurn: found=%v err=%v, want active turn", found, err)
	}
	turn2Item := store.Item{
		ID: "user-turn2-active", ThreadID: thread.ID, TurnIndex: 2, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: "turn 2 active",
		CreatedAt: 20, UpdatedAt: 20,
	}
	if err := app.store.InsertItem(turn2Item); err != nil {
		t.Fatalf("InsertItem turn 2: %v", err)
	}

	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, turn1Item.ID, 1, triage.PendingSendExpectation{
		ProviderItemID: cmdUUID,
	})

	// Step 1: refuse draft writes so Turn 1's cancelled direct send falls back
	// to rowless requeue (marked confirmedUnrun=true on turn1Item).
	restoreDraftWrites := refuseDraftWrites(t, reviewDispatch{dbPath: dbPath})
	lifecycleMeta, err := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: cmdUUID,
		State:       provider.CommandCancelled,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle meta: %v", err)
	}
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventCommandLifecycle, ThreadID: thread.ID, ItemID: cmdUUID, Meta: lifecycleMeta,
	}); err != nil {
		t.Fatalf("Handle(cancelled): %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		return app.triageRouter().QueuedFlushItemCount(thread.ID) == 1
	})

	// Step 2: install a live Claude session and refuse ONLY the fresh quiet
	// user_text insert during active-turn eagerPersist dispatch.
	var sendCalls atomic.Int32
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Claude),
		Token:    "tok-eager-fail",
		Session: &shutdownStubProviderSession{
			sendFn: func(context.Context, string, provider.SendOptions) error {
				sendCalls.Add(1)
				return nil
			},
		},
	})
	execOnStore(t, dbPath, `CREATE TRIGGER refuse_fresh_quiet_user_insert BEFORE INSERT ON items WHEN NEW.kind = 'user_text' BEGIN SELECT RAISE(ABORT, 'injected eager quiet-row failure'); END`)
	restoreQuietInsert := func() {
		execOnStore(t, dbPath, `DROP TRIGGER refuse_fresh_quiet_user_insert`)
	}

	// Dispatch during the active Claude turn (eagerPersist == true):
	// promoteStaleFlushRowToQueue atomically replaces turn1Item with a durable
	// flush_queue_items row, then the fresh quiet-row insert fails before Send,
	// and requeue re-registers the item in memory.
	if !app.triageRouter().FlushQueuedItems(thread.ID) {
		t.Fatal("FlushQueuedItems did not start dispatch")
	}
	// Wait for the dispatch worker to finish and requeue the item.
	waitUntil(t, 3*time.Second, func() bool {
		app.flushDispatch.mu.Lock()
		running := app.flushDispatch.running[thread.ID]
		app.flushDispatch.mu.Unlock()
		return !running && app.triageRouter().QueuedFlushItemCount(thread.ID) == 1
	})

	if got := sendCalls.Load(); got != 0 {
		t.Fatalf("provider Send called %d times after eager quiet-row insert failure, want 0", got)
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	restoreQuietInsert()
	restoreDraftWrites()

	// Reopen SQLite and run boot recovery: exactly one recoverable copy must
	// land in the composer draft, turn1Item must be gone, turn2Item intact.
	reopened := newTestAppAtStorePath(t, dbPath)
	reopened.restoreDurableFlushQueueAtBoot()

	if _, found, err := reopened.store.GetThreadItem(thread.ID, turn1Item.ID); err != nil {
		t.Fatalf("GetThreadItem(turn1): %v", err)
	} else if found {
		t.Fatalf("Turn 1 stale row %q still exists in reopened store", turn1Item.ID)
	}
	if _, found, err := reopened.store.GetThreadItem(thread.ID, turn2Item.ID); err != nil || !found {
		t.Fatalf("Turn 2 item missing: found=%v err=%v", found, err)
	}
	draft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if !found || strings.Count(draft.Content, turn1Text) != 1 {
		t.Fatalf("reopened composer draft = (found=%v, content=%q), want %q exactly once", found, draft.Content, turn1Text)
	}
}

// TestPromotedEmptySendIDDirectSendSessionDeathBeforeEchoRestoresOnce verifies
// that a promoted empty-SendID cancelled direct send dispatched eagerly on an
// active Claude turn retires its promoted flush_queue_items row in
// settleFlushGroup (calling NoteFlushRowRetired), and when the session dies
// before provider echo, session-death restore puts the message in the composer
// draft exactly once.
func TestPromotedEmptySendIDDirectSendSessionDeathBeforeEchoRestoresOnce(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "promoted-empty-sendid-death-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "promoted empty sendid death", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const turn1Text = "promoted empty-sendid message dying before echo"
	cmdUUID := uuid.NewString()
	turn1Item := store.Item{
		ID: "user-turn1-empty-sendid-death", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: turn1Text,
		CreatedAt: 10, UpdatedAt: 10,
	}
	if err := app.store.InsertItem(turn1Item); err != nil {
		t.Fatalf("InsertItem turn 1: %v", err)
	}
	if err := app.store.InsertTurn(store.Turn{
		TurnID: "turn-2-death", ThreadID: thread.ID, TurnIndex: 2, StartedAt: 20,
	}); err != nil {
		t.Fatalf("InsertTurn turn 2: %v", err)
	}
	if _, found, err := app.store.GetActiveTurn(thread.ID); err != nil || !found {
		t.Fatalf("GetActiveTurn: found=%v err=%v, want active turn", found, err)
	}
	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, turn1Item.ID, 1, triage.PendingSendExpectation{
		ProviderItemID: cmdUUID,
	})

	// Refuse draft writes so cancelled direct send requeues rowless with confirmedUnrun.
	restoreDraftWrites := refuseDraftWrites(t, reviewDispatch{dbPath: dbPath})
	lifecycleMeta, err := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: cmdUUID, State: provider.CommandCancelled,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle meta: %v", err)
	}
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventCommandLifecycle, ThreadID: thread.ID, ItemID: cmdUUID, Meta: lifecycleMeta,
	}); err != nil {
		t.Fatalf("Handle(cancelled): %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		return app.triageRouter().QueuedFlushItemCount(thread.ID) == 1
	})
	restoreDraftWrites()

	// Eager dispatch succeeds (provider accepts, settleFlushGroup deletes the
	// promoted flush_queue_items row and calls NoteFlushRowRetired), then the
	// session dies BEFORE provider echo arrives.
	var sendCalls atomic.Int32
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Claude),
		Token:    "tok-death-before-echo",
		Session: &shutdownStubProviderSession{
			sendFn: func(context.Context, string, provider.SendOptions) error {
				sendCalls.Add(1)
				return nil
			},
		},
	})
	if !app.triageRouter().FlushQueuedItems(thread.ID) {
		t.Fatal("FlushQueuedItems did not start dispatch")
	}
	waitUntil(t, 3*time.Second, func() bool {
		app.flushDispatch.mu.Lock()
		running := app.flushDispatch.running[thread.ID]
		app.flushDispatch.mu.Unlock()
		return !running && sendCalls.Load() == 1
	})

	// Promoted queue row must already be retired by settleFlushGroup.
	if rows, err := app.store.ListFlushQueueItems(thread.ID); err != nil {
		t.Fatalf("ListFlushQueueItems: %v", err)
	} else if len(rows) != 0 {
		t.Fatalf("flush_queue_items after settle = %+v, want empty", rows)
	}

	// Session dies before echo: restore must return the message to composer ONCE.
	app.restoreUnconfirmedQueueOnSessionDeath(thread.ID)

	draft, found, err := app.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if !found || strings.Count(draft.Content, turn1Text) != 1 {
		t.Fatalf("composer draft after death before echo = (found=%v, content=%q), want %q exactly once", found, draft.Content, turn1Text)
	}
	if _, found, err := app.store.GetThreadItem(thread.ID, turn1Item.ID); err != nil || found {
		t.Fatalf("stale turn 1 row after death restore: found=%v err=%v, want deleted", found, err)
	}
}

// TestPromotedEmptySendIDFailedThenSucceededQuietInsertCrashBeforeSettleRestoresOnce
// exercises the full two-attempt eager sequence for a promoted empty-SendID
// direct send:
//  1. Attempt 1 promotes the confirmedUnrun row to a durable flush_queue_items
//     row with a fresh non-empty SendID, then fails the quiet-row insert.
//  2. Attempt 2 succeeds in inserting the fresh quiet user_text row carrying
//     that same SendID, then Shutdown interrupts before settleFlushGroup can
//     retire the durable flush_queue_items row (leaving BOTH rows in SQLite).
//  3. Boot recovery deduplicates them via SendID and restores the message into
//     the composer draft exactly once.
func TestPromotedEmptySendIDFailedThenSucceededQuietInsertCrashBeforeSettleRestoresOnce(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))

	thread := store.Thread{
		ID: "promoted-retry-crash-dedupe-thread", ProjectID: defaultTestProjectID, ProjectPath: "/tmp/project",
		Title: "promoted retry crash dedupe", Provider: string(provider.Claude), Model: "sonnet",
		Mode: threadmode.ModeChat, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const turn1Text = "promoted direct send deduplicated across crash before settle"
	cmdUUID := uuid.NewString()
	turn1Item := store.Item{
		ID: "user-turn1-crash-dedupe", ThreadID: thread.ID, TurnIndex: 1, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: turn1Text,
		CreatedAt: 10, UpdatedAt: 10,
	}
	if err := app.store.InsertItem(turn1Item); err != nil {
		t.Fatalf("InsertItem turn 1: %v", err)
	}
	completedAt := int64(15)
	if err := app.store.InsertTurn(store.Turn{
		TurnID: "turn-1-dedupe", ThreadID: thread.ID, TurnIndex: 1, StartedAt: 10, CompletedAt: &completedAt,
	}); err != nil {
		t.Fatalf("InsertTurn turn 1: %v", err)
	}
	if err := app.store.InsertTurn(store.Turn{
		TurnID: "turn-2-dedupe", ThreadID: thread.ID, TurnIndex: 2, StartedAt: 20,
	}); err != nil {
		t.Fatalf("InsertTurn turn 2: %v", err)
	}
	if _, found, err := app.store.GetActiveTurn(thread.ID); err != nil || !found {
		t.Fatalf("GetActiveTurn: found=%v err=%v, want active turn", found, err)
	}
	turn2Item := store.Item{
		ID: "user-turn2-dedupe-kept", ThreadID: thread.ID, TurnIndex: 2, ItemIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed", Summary: "turn 2 stays",
		CreatedAt: 20, UpdatedAt: 20,
	}
	if err := app.store.InsertItem(turn2Item); err != nil {
		t.Fatalf("InsertItem turn 2: %v", err)
	}
	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, turn1Item.ID, 1, triage.PendingSendExpectation{
		ProviderItemID: cmdUUID,
	})

	// Refuse draft writes so cancelled direct send requeues rowless with confirmedUnrun.
	restoreDraftWrites := refuseDraftWrites(t, reviewDispatch{dbPath: dbPath})
	lifecycleMeta, err := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: cmdUUID, State: provider.CommandCancelled,
	})
	if err != nil {
		t.Fatalf("marshal lifecycle meta: %v", err)
	}
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventCommandLifecycle, ThreadID: thread.ID, ItemID: cmdUUID, Meta: lifecycleMeta,
	}); err != nil {
		t.Fatalf("Handle(cancelled): %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		return app.triageRouter().QueuedFlushItemCount(thread.ID) == 1
	})

	// Attempt 1: fail quiet-row insert after promotion.
	sendEntered := make(chan struct{})
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Claude),
		Token:    "tok-crash-dedupe",
		Session: &shutdownStubProviderSession{
			sendFn: func(ctx context.Context, _ string, _ provider.SendOptions) error {
				close(sendEntered)
				<-ctx.Done()
				return ctx.Err()
			},
		},
	})
	execOnStore(t, dbPath, `CREATE TRIGGER refuse_quiet_insert_once BEFORE INSERT ON items WHEN NEW.kind = 'user_text' BEGIN SELECT RAISE(ABORT, 'injected first quiet-row failure'); END`)
	if !app.triageRouter().FlushQueuedItems(thread.ID) {
		t.Fatal("attempt 1 FlushQueuedItems did not start")
	}
	waitUntil(t, 3*time.Second, func() bool {
		app.flushDispatch.mu.Lock()
		running := app.flushDispatch.running[thread.ID]
		app.flushDispatch.mu.Unlock()
		return !running && app.triageRouter().QueuedFlushItemCount(thread.ID) == 1
	})
	execOnStore(t, dbPath, `DROP TRIGGER refuse_quiet_insert_once`)

	// Attempt 2: quiet-row insert succeeds, then provider Send blocks until
	// Shutdown cancels it before settleFlushGroup — leaving BOTH the durable
	// flush_queue_items row and the fresh quiet user_text row in SQLite.
	if !app.triageRouter().FlushQueuedItems(thread.ID) {
		t.Fatal("attempt 2 FlushQueuedItems did not start")
	}
	select {
	case <-sendEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("attempt 2 did not reach provider Send after quiet-row insert")
	}

	// Confirm BOTH durable artifacts exist before Shutdown/restart.
	qRows, err := app.store.ListFlushQueueItems(thread.ID)
	if err != nil {
		t.Fatalf("ListFlushQueueItems before shutdown: %v", err)
	}
	unconfRows, err := app.store.ListUnconfirmedUserRows()
	if err != nil {
		t.Fatalf("ListUnconfirmedUserRows before shutdown: %v", err)
	}
	if len(qRows) != 1 || qRows[0].SendID == "" || len(unconfRows) != 1 {
		t.Fatalf("pre-shutdown durable state: queueRows=%+v unconfirmedRows=%+v, want 1 queue row with SendID and 1 unconfirmed user row", qRows, unconfRows)
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	restoreDraftWrites()

	// Reopen and run boot recovery: SendID deduplication must restore ONCE.
	reopened := newTestAppAtStorePath(t, dbPath)
	reopened.restoreDurableFlushQueueAtBoot()

	if rows, err := reopened.store.ListFlushQueueItems(thread.ID); err != nil {
		t.Fatalf("reopened ListFlushQueueItems: %v", err)
	} else if len(rows) != 0 {
		t.Fatalf("reopened flush_queue_items = %+v, want empty", rows)
	}
	if _, found, err := reopened.store.GetThreadItem(thread.ID, turn2Item.ID); err != nil || !found {
		t.Fatalf("Turn 2 item missing: found=%v err=%v", found, err)
	}
	draft, found, err := reopened.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if !found || strings.Count(draft.Content, turn1Text) != 1 {
		t.Fatalf("reopened composer draft = (found=%v, content=%q), want %q exactly once", found, draft.Content, turn1Text)
	}
}

func TestShutdownJoinsBgLoopsAndClearsLazyCaches(t *testing.T) {
	t.Run("joins_bgLoops_before_subsequent_steps_and_clears_all_warm_caches", func(t *testing.T) {
		app := newTestAppWithStore(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		letGo := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(letGo)
		reachedCancelStep := make(chan struct{})
		reachedStoreClose := make(chan struct{})
		var exited atomic.Bool
		var exitedAtStoreClose atomic.Bool
		if !app.bgLoops.Go(func() {
			close(entered)
			<-release
			exited.Store(true)
		}) {
			t.Fatal("bgLoops.Go refused before Shutdown")
		}
		<-entered

		app.shutdownStepFn = func(step string, _ error) {
			switch step {
			case "cancel app context":
				close(reachedCancelStep)
			case "close store":
				exitedAtStoreClose.Store(exited.Load())
				close(reachedStoreClose)
			}
		}

		// Warm EVERY shutdown-cleared cache so removing any single Clear()/Close()
		// call causes this test to fail.
		root := t.TempDir()
		filePath := filepath.Join(root, "file.txt")
		if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
		app.workspaceFiles = workspacefiles.NewSearcher(workspacefiles.Config{TTL: time.Hour})
		if files, _, err := app.workspaceFiles.Search(root, "file", 10); err != nil || len(files) != 1 {
			t.Fatalf("Search before Shutdown = (%v, %v), want 1 file", files, err)
		}
		if err := os.Remove(filePath); err != nil {
			t.Fatalf("remove file: %v", err)
		}
		if files, _, err := app.workspaceFiles.Search(root, "file", 10); err != nil || len(files) != 1 {
			t.Fatalf("expected warm workspaceFiles cache hit before Shutdown, got (%v, %v)", files, err)
		}

		reviewEntry, err := app.reviewDiffImages().Load(context.Background(), "blob\x00shutdown-test", 4, func(buf []byte) (string, error) {
			copy(buf, "data")
			return "image/png", nil
		})
		if err != nil {
			t.Fatalf("reviewDiffImages.Load: %v", err)
		}
		if app.reviewDiffImages().Held() == 0 {
			t.Fatal("reviewDiffImages should hold bytes before Shutdown")
		}

		forgeEntry, err := app.forgeAttachments().Put("shutdown-attach", forgeattach.Attachment{
			Data:     []byte("hello"),
			MimeType: "text/plain",
			Kind:     "file",
			Filename: "note.txt",
		})
		if err != nil {
			t.Fatalf("forgeAttachments.Put: %v", err)
		}
		if _, ok := app.forgeAttachments().Get(forgeEntry.ID); !ok {
			t.Fatal("forgeAttachments should hit before Shutdown")
		}

		pngPath := filepath.Join(root, "pixel.png")
		imgFile, err := os.Create(pngPath)
		if err != nil {
			t.Fatalf("create png: %v", err)
		}
		pix := image.NewRGBA(image.Rect(0, 0, 1, 1))
		pix.Set(0, 0, color.RGBA{R: 1, G: 2, B: 3, A: 255})
		if err := png.Encode(imgFile, pix); err != nil {
			_ = imgFile.Close()
			t.Fatalf("encode png: %v", err)
		}
		if err := imgFile.Close(); err != nil {
			t.Fatalf("close png: %v", err)
		}
		resolvedImg, err := app.localImages().Resolve(pngPath, root, 0)
		if err != nil {
			t.Fatalf("localImages.Resolve: %v", err)
		}
		openedImg, err := app.localImages().Open(resolvedImg.ContentID)
		if err != nil {
			t.Fatalf("localImages.Open before Shutdown: %v", err)
		}
		_ = openedImg.Content.Close()

		done := make(chan error, 1)
		go func() {
			done <- app.Shutdown(context.Background())
		}()

		// Wait deterministically until Shutdown actually parks in bgLoops.Wait()
		// (observable join barrier, zero time.After sleep). If bgLoops.Close()
		// were downgraded to Stop(), Shutdown would reach close store and exit
		// without ever registering a waiter on bgLoops.
		<-reachedCancelStep
		waitfor.Until(t, "Shutdown to park in bgLoops.Wait()", func() bool {
			select {
			case <-reachedStoreClose:
				t.Fatal("Shutdown reached close store before parking in bgLoops.Close()")
			case err := <-done:
				t.Fatalf("Shutdown returned (%v) before parking in bgLoops.Close()", err)
			default:
			}
			return app.bgLoops.Waiting()
		})
		select {
		case <-reachedStoreClose:
			letGo()
			t.Fatal("Shutdown reached close store while bgLoops was still running")
		default:
		}

		letGo()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Shutdown error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Shutdown did not finish after bgLoops released")
		}

		if !exited.Load() {
			t.Fatal("bgLoops member had not exited when Shutdown returned")
		}
		if !exitedAtStoreClose.Load() {
			t.Fatal("bgLoops member had not exited before Shutdown reached close store")
		}
		if app.bgLoops.Go(func() {}) {
			t.Fatal("bgLoops admitted work after Shutdown")
		}
		if files, _, err := app.workspaceFiles.Search(root, "file", 10); err != nil || len(files) != 0 {
			t.Fatalf("Search after Shutdown = (%v, %v), want 0 (cached index must be cleared)", files, err)
		}
		if held := app.reviewDiffImages().Held(); held != 0 {
			t.Fatalf("reviewDiffImages held %d bytes after Shutdown, want 0", held)
		}
		if _, ok := app.reviewDiffImages().Open(reviewEntry.ID); ok {
			t.Fatal("reviewDiffImages still served entry after Shutdown")
		}
		if _, ok := app.forgeAttachments().Get(forgeEntry.ID); ok {
			t.Fatal("forgeAttachments still served entry after Shutdown")
		}
		if c, err := app.localImages().Open(resolvedImg.ContentID); err == nil {
			_ = c.Content.Close()
			t.Fatal("localImages still served entry after Shutdown")
		}
		// Late writes finishing after Shutdown must be rejected so no cache can
		// retain entries or re-arm a 30-minute sweep timer.
		if _, err := app.reviewDiffImages().Load(context.Background(), "late-review", 8, func(buf []byte) (string, error) {
			return "image/png", nil
		}); err == nil {
			t.Fatal("reviewDiffImages accepted a late Load after Shutdown")
		}
		if _, err := app.forgeAttachments().Put("late-forge", forgeattach.Attachment{Data: []byte("late")}); err == nil {
			t.Fatal("forgeAttachments accepted a late Put after Shutdown")
		}
		if _, err := app.localImages().Resolve(pngPath, root, 0); err == nil {
			t.Fatal("localImages accepted a late Resolve after Shutdown")
		}
		if held := app.reviewDiffImages().Held(); held != 0 {
			t.Fatalf("reviewDiffImages held %d bytes after late Load, want 0", held)
		}
		if bytes := app.forgeAttachments().Bytes(); bytes != 0 {
			t.Fatalf("forgeAttachments held %d bytes after late Put, want 0", bytes)
		}
	})

	t.Run("does_not_initialize_unused_lazy_caches", func(t *testing.T) {
		app := newTestAppWithStore(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())
		if err := app.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown error: %v", err)
		}
		if app.reviewDiffImageStore.Load() != nil || app.forgeAttachCache.Load() != nil || app.localImageService.Load() != nil {
			t.Fatal("Shutdown initialized unused lazy caches")
		}
	})
}

// captureDefaultLog redirects the process-global standard logger to an
// in-memory buffer for a serial test and returns a reader that restores the
// previous writer first (synchronizing through log.Default()'s mutex so the
// returned buffer read never races concurrent log.Printf calls).
func captureDefaultLog(t *testing.T) func() string {
	t.Helper()
	var (
		buf     bytes.Buffer
		restore sync.Once
	)
	prev := log.Writer()
	stop := func() {
		restore.Do(func() {
			log.SetOutput(prev)
		})
	}
	log.SetOutput(&buf)
	t.Cleanup(stop)
	return func() string {
		stop()
		return buf.String()
	}
}

func TestShutdownDoesNotHangWhenPendingConfigReconnectBlocks(t *testing.T) {
	t.Run("waiting_on_thread_action_lock", func(t *testing.T) {
		// Not parallel: mutates package-level pendingConfigReconnectLockHook.
		app := newTestAppWithStore(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())
		app.sessionManager().runtime.SetConfigReconnectOverrides(time.Millisecond, time.Millisecond)

		const threadID = "thread-pending-config-shutdown"
		app.sessionManager().put(threadID, session{Provider: "claude", Token: "tok-1"})

		reachedLock := make(chan struct{})
		var reachedOnce sync.Once
		prevHook := pendingConfigReconnectLockHook
		pendingConfigReconnectLockHook = func(id string) {
			if id == threadID {
				reachedOnce.Do(func() { close(reachedLock) })
			}
		}
		t.Cleanup(func() { pendingConfigReconnectLockHook = prevHook })

		unlock := app.threadLocks().Lock(threadID)
		defer func() {
			if unlock != nil {
				unlock()
			}
		}()

		app.schedulePendingConfigReconnect(threadID)
		select {
		case <-reachedLock:
		case <-time.After(2 * time.Second):
			t.Fatal("pendingConfigReconnectWatcher did not reach threadLocks().LockCtx")
		}

		done := make(chan error, 1)
		go func() {
			done <- app.Shutdown(context.Background())
		}()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Shutdown error: %v", err)
			}
		case <-time.After(3 * time.Second):
			unlock()
			unlock = nil
			t.Fatal("Shutdown hung while pendingConfigReconnectWatcher waited for the thread action lock")
		}

		unlock()
		unlock = nil
	})

	t.Run("leader_parked_on_thread_mutation_lock_during_queue_restore", func(t *testing.T) {
		app, _ := newFullyWiredTestApp(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())
		app.sessionManager().runtime.SetConfigReconnectOverrides(time.Millisecond, time.Millisecond)

		const threadID = "thread-pending-config-leader-mutation-lock"
		if err := app.store.CreateThread(store.Thread{
			ID:            threadID,
			ProjectID:     defaultTestProjectID,
			Title:         "Leader mutation lock",
			Provider:      string(provider.ClaudeTUI),
			WorkspacePath: t.TempDir(),
			Model:         "sonnet",
			Mode:          threadmode.ModeChat,
			CreatedAt:     time.Now().UnixMilli(),
			UpdatedAt:     time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
		app.sessionManager().put(threadID, session{Provider: string(provider.ClaudeTUI), Token: "tok-1"})
		app.triageRouter().ReaddUndeliveredSends(threadID, []triage.UnconfirmedFlushItem{
			{
				QueueItemID: "q-unsent",
				Message:     "unsent message",
				EnqueuedAt:  1,
				QueueMembers: []triage.FlushQueueMember{
					{QueueItemID: "q-unsent"},
				},
			},
		})

		// Hold the thread mutation lock BEFORE the deferred reconnect watcher
		// becomes the startSession leader and enters restoreUndeliveredSendsLockedCtx
		// (which acquires LockMutationsCtx(a.lifeCtx(), threadID) because the item
		// carries a row-bearing QueueMember). Keep it held until AFTER Shutdown returns.
		unlockMut := app.threadApplication().LockMutations(threadID)
		defer func() {
			if unlockMut != nil {
				unlockMut()
			}
		}()

		app.schedulePendingConfigReconnect(threadID)

		// Wait deterministically until the watcher has become startSession
		// leader and taken the old session inside stopExistingSessionLocked.
		waitfor.Until(t, "pendingConfigReconnectWatcher to become startSession leader and take the old session", func() bool {
			_, ok := app.sessionManager().get(threadID)
			return !ok
		})
		// Prove the leader is actively parked on unlockMut (not already exited
		// or past restore): the watcher is still running and the undelivered item
		// is still queued awaiting the mutation lock.
		if app.configReconnectLoops.Members() == 0 {
			t.Fatal("pendingConfigReconnectWatcher exited before blocking on thread mutation lock")
		}
		if got := len(app.triageRouter().PeekUndeliveredSends(threadID)); got != 1 {
			t.Fatalf("undelivered sends before Shutdown = %d, want 1 (restore must still be waiting on mutation lock)", got)
		}

		done := make(chan error, 1)
		go func() {
			done <- app.Shutdown(context.Background())
		}()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Shutdown error: %v", err)
			}
		case <-time.After(2 * time.Second):
			unlockMut()
			unlockMut = nil
			t.Fatal("Shutdown hung while pendingConfigReconnectWatcher leader was parked on the thread mutation lock")
		}

		// Still holding unlockMut: prove the watcher actually exited on appCtx
		// cancellation, released the thread action lock, registered no replacement,
		// and late PutIfOpen is refused after Step 4's CloseAndSnapshot.
		if app.configReconnectLoops.Members() != 0 {
			t.Fatal("configReconnectLoops remained active after Shutdown returned")
		}
		if app.configReconnectLoops.Go(func() {}) {
			t.Fatal("configReconnectLoops started a watcher after Shutdown")
		}
		actionLockDone := make(chan func(), 1)
		go func() {
			actionLockDone <- app.threadLocks().Lock(threadID)
		}()
		select {
		case unlockAction := <-actionLockDone:
			unlockAction()
		case <-time.After(time.Second):
			t.Fatal("thread action lock remained held by reconnect watcher after Shutdown")
		}
		if app.hasActiveSession(threadID) {
			t.Fatal("reconnect watcher registered a replacement session during Shutdown")
		}
		if app.sessionManager().putIfOpen(threadID, session{Provider: string(provider.ClaudeTUI), Token: "late"}) {
			t.Fatal("sessionManager admitted late registration after Shutdown")
		}

		unlockMut()
		unlockMut = nil
	})

	t.Run("leader_timed_out_in_provider_close_reports_timeout_and_never_touches_closed_sqlite", func(t *testing.T) {
		// Not parallel: temporarily shortens package-level sessionShutdownTimeout
		// and inspects log output to verify zero closed-database settlement errors.
		prevTimeout := sessionShutdownTimeout
		sessionShutdownTimeout = 25 * time.Millisecond
		t.Cleanup(func() { sessionShutdownTimeout = prevTimeout })

		app, _ := newFullyWiredTestApp(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())
		app.sessionManager().runtime.SetConfigReconnectOverrides(time.Millisecond, time.Millisecond)

		const threadID = "thread-pending-config-provider-close-timeout"
		if err := app.store.CreateThread(store.Thread{
			ID:            threadID,
			ProjectID:     defaultTestProjectID,
			Title:         "Provider close timeout",
			Provider:      string(provider.ClaudeTUI),
			WorkspacePath: t.TempDir(),
			Model:         "sonnet",
			Mode:          threadmode.ModeChat,
			CreatedAt:     time.Now().UnixMilli(),
			UpdatedAt:     time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		closeEntered := make(chan struct{})
		releaseClose := make(chan struct{})
		app.sessionManager().put(threadID, session{
			Provider: string(provider.ClaudeTUI),
			Token:    "tok-close-hang",
			Session: &shutdownStubProviderSession{
				closeFn: func() error {
					close(closeEntered)
					<-releaseClose
					return nil
				},
			},
		})

		app.schedulePendingConfigReconnect(threadID)
		select {
		case <-closeEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("reconnect leader did not enter provider Close()")
		}

		readLogs := captureDefaultLog(t)

		shutdownErr := app.Shutdown(context.Background())
		if shutdownErr == nil || !strings.Contains(shutdownErr.Error(), "config reconnect watchers did not finish") {
			close(releaseClose)
			t.Fatalf("Shutdown err = %v, want config reconnect timeout error", shutdownErr)
		}
		// Prove SQLite is already closed before releasing the hung provider Close.
		if _, err := app.store.GetThread(threadID); err == nil {
			close(releaseClose)
			t.Fatal("expected SQLite store to be closed after Shutdown")
		}

		// Release the hung provider Close AFTER store.Close(): the reconnect
		// leader must exit cleanly without running settlement or flush against
		// closed SQLite.
		close(releaseClose)
		waitfor.Until(t, "the reconnect leader to exit after provider Close unblocked", func() bool {
			return app.configReconnectLoops.Members() == 0
		})

		logged := readLogs()
		if strings.Contains(logged, "settle background launches") || strings.Contains(logged, "database is closed") {
			t.Fatalf("timed-out reconnect touched closed SQLite after store.Close(): %s", logged)
		}
	})

	t.Run("deferred_claude_worktree_exit_resweep_does_not_touch_closed_sqlite", func(t *testing.T) {
		app, _ := newFullyWiredTestApp(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())

		const threadID = "thread-deferred-exit-worktree-shutdown"
		if err := app.store.CreateThread(store.Thread{
			ID:            threadID,
			ProjectID:     defaultTestProjectID,
			Title:         "Deferred exit worktree",
			Provider:      string(provider.Claude),
			WorkspacePath: t.TempDir(),
			Model:         "sonnet",
			Mode:          threadmode.ModeChat,
			CreatedAt:     time.Now().UnixMilli(),
			UpdatedAt:     time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		// Register a live Claude session with a claimed (deferred) ExitWorktree
		// call: Step 4's closeProviderSession calls settlePendingWorktreeExit,
		// which must not spawn an untracked resweep goroutine past store.Close().
		app.sessionManager().put(threadID, session{
			Provider: string(provider.Claude),
			Token:    "tok-exit-wt",
			Session:  &shutdownStubProviderSession{},
		})
		app.pendingWorktreeExits.start(threadID, "tok-exit-wt", "tool-exit-1")
		if !app.pendingWorktreeExits.claim(threadID, "tok-exit-wt") {
			t.Fatal("failed to claim pending worktree exit")
		}

		readLogs := captureDefaultLog(t)

		if err := app.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if app.flushDispatch.activeStoreWG.Members() != 0 {
			t.Fatal("activeStoreWG remained non-idle after Shutdown")
		}
		logged := readLogs()
		if strings.Contains(logged, "database is closed") || strings.Contains(logged, "ExitWorktree") {
			t.Fatalf("deferred worktree resweep touched closed SQLite: %s", logged)
		}
	})

	t.Run("late_startup_assistant_session_loss_after_shutdown_does_not_touch_closed_sqlite", func(t *testing.T) {
		prevTimeout := sessionShutdownTimeout
		sessionShutdownTimeout = 25 * time.Millisecond
		t.Cleanup(func() { sessionShutdownTimeout = prevTimeout })

		app, _ := newFullyWiredTestApp(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())
		app.sessionManager().runtime.SetConfigReconnectOverrides(time.Millisecond, time.Millisecond)

		const threadID = "thread-late-startup-session-loss"
		if err := app.store.CreateThread(store.Thread{
			ID:            threadID,
			ProjectID:     defaultTestProjectID,
			Title:         "Late startup session loss",
			Provider:      string(provider.ClaudeTUI),
			WorkspacePath: t.TempDir(),
			Model:         "sonnet",
			Mode:          threadmode.ModeChat,
			CreatedAt:     time.Now().UnixMilli(),
			UpdatedAt:     time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		app.sessionManager().put(threadID, session{
			Provider: string(provider.ClaudeTUI),
			Token:    "tok-old",
			Session:  &shutdownStubProviderSession{},
		})

		startEntered := make(chan struct{})
		releaseStart := make(chan struct{})
		app.setStartSessionFn(func(id string) error {
			if id == threadID {
				close(startEntered)
				<-releaseStart
				return fmt.Errorf("start session: %w", errAssistantSessionGone)
			}
			return nil
		})

		app.schedulePendingConfigReconnect(threadID)
		select {
		case <-startEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("reconnect leader did not enter startSessionFn")
		}

		readLogs := captureDefaultLog(t)

		shutdownErr := app.Shutdown(context.Background())
		if shutdownErr == nil || !strings.Contains(shutdownErr.Error(), "config reconnect watchers did not finish") {
			close(releaseStart)
			t.Fatalf("Shutdown err = %v, want config reconnect timeout error", shutdownErr)
		}
		if _, err := app.store.GetThread(threadID); err == nil {
			close(releaseStart)
			t.Fatal("expected SQLite store to be closed after Shutdown")
		}

		// Release the hung provider startup with errAssistantSessionGone AFTER
		// SQLite closed: recoverAssistantSessionLoss must be skipped so it never
		// calls a.store.GetStandingAgent on a closed database.
		close(releaseStart)
		waitfor.Until(t, "the reconnect leader to exit after startSessionFn unblocked", func() bool {
			return app.configReconnectLoops.Members() == 0
		})

		logged := readLogs()
		if strings.Contains(logged, "database is closed") || strings.Contains(logged, "lost its provider session") {
			t.Fatalf("late startup assistant-session-loss touched closed SQLite: %s", logged)
		}
	})

	t.Run("deferred_worktree_resweep_in_teardown_with_held_mutation_lock_does_not_block_shutdown", func(t *testing.T) {
		app, _ := newFullyWiredTestApp(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())

		repo := initMainGitRepo(t)
		wtPath := filepath.Join(t.TempDir(), "removed-wt")
		testutil.RunGit(t, repo, "worktree", "add", "-b", "wt-gone", wtPath)
		if err := os.RemoveAll(wtPath); err != nil {
			t.Fatalf("remove wtPath: %v", err)
		}

		const projID = "proj-resweep-shutdown"
		const threadID = "thread-resweep-shutdown"
		now := time.Now().UnixMilli()
		if _, err := app.store.CreateProject(store.Project{
			ID:        projID,
			Name:      "Resweep Shutdown",
			Path:      repo,
			CreatedAt: now,
		}); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		if err := app.store.CreateThread(store.Thread{
			ID:            threadID,
			ProjectID:     projID,
			Title:         "Removed worktree",
			Provider:      string(provider.Claude),
			WorkspacePath: wtPath,
			WorktreePath:  wtPath,
			Branch:        "wt-gone",
			Model:         "sonnet",
			Mode:          threadmode.ModeChat,
			CreatedAt:     now,
			UpdatedAt:     now,
		}); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		app.sessionManager().put(threadID, session{
			Provider: string(provider.Claude),
			Token:    "tok-resweep",
			Session:  &shutdownStubProviderSession{},
		})

		// Hold the thread's mutation lock BEFORE launching resweepThreadProject
		// so the sweep detaches the live session and parks inside teardown's
		// LockMutationsCtx(a.lifeCtx(), threadID) wait.
		unlockMut := app.threadApplication().LockMutations(threadID)
		defer func() {
			if unlockMut != nil {
				unlockMut()
			}
		}()

		readLogs := captureDefaultLog(t)

		resweepDone := make(chan struct{})
		go func() {
			defer close(resweepDone)
			app.resweepThreadProject(threadID)
		}()

		// Wait deterministically until resweepThreadProject has taken the live
		// session off sessionManager and updated checkout before entering stop().
		waitfor.Until(t, "resweepThreadProject to detach the thread's session", func() bool {
			_, ok := app.sessionManager().get(threadID)
			return !ok
		})

		shutdownDone := make(chan error, 1)
		go func() {
			shutdownDone <- app.Shutdown(context.Background())
		}()
		select {
		case err := <-shutdownDone:
			if err != nil {
				t.Fatalf("Shutdown error: %v", err)
			}
		case <-time.After(3 * time.Second):
			unlockMut()
			unlockMut = nil
			t.Fatal("Shutdown blocked behind deferred worktree resweep waiting on thread mutation lock")
		}

		select {
		case <-resweepDone:
		case <-time.After(3 * time.Second):
			unlockMut()
			unlockMut = nil
			t.Fatal("resweepThreadProject did not exit on appCtx cancellation")
		}
		unlockMut()
		unlockMut = nil

		if app.flushDispatch.activeStoreWG.Members() != 0 {
			t.Fatal("activeStoreWG remained non-idle after Shutdown")
		}
		if logged := readLogs(); strings.Contains(logged, "database is closed") {
			t.Fatalf("deferred worktree resweep touched closed SQLite: %s", logged)
		}
	})

	t.Run("deferred_worktree_resweep_hung_in_provider_close_does_not_block_shutdown_or_touch_closed_sqlite", func(t *testing.T) {
		app, _ := newFullyWiredTestApp(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())

		repo := initMainGitRepo(t)
		wtPath := filepath.Join(t.TempDir(), "removed-wt-close")
		testutil.RunGit(t, repo, "worktree", "add", "-b", "wt-gone-close", wtPath)
		if err := os.RemoveAll(wtPath); err != nil {
			t.Fatalf("remove wtPath: %v", err)
		}

		const projID = "proj-resweep-close"
		const threadID = "thread-resweep-close"
		now := time.Now().UnixMilli()
		if _, err := app.store.CreateProject(store.Project{
			ID:        projID,
			Name:      "Resweep Close",
			Path:      repo,
			CreatedAt: now,
		}); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		if err := app.store.CreateThread(store.Thread{
			ID:            threadID,
			ProjectID:     projID,
			Title:         "Removed worktree close",
			Provider:      string(provider.Claude),
			WorkspacePath: wtPath,
			WorktreePath:  wtPath,
			Branch:        "wt-gone-close",
			Model:         "sonnet",
			Mode:          threadmode.ModeChat,
			CreatedAt:     now,
			UpdatedAt:     now,
		}); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		closeEntered := make(chan struct{})
		releaseClose := make(chan struct{})
		app.sessionManager().put(threadID, session{
			Provider: string(provider.Claude),
			Token:    "tok-resweep-close",
			Session: &shutdownStubProviderSession{
				closeFn: func() error {
					close(closeEntered)
					<-releaseClose
					return nil
				},
			},
		})

		readLogs := captureDefaultLog(t)

		resweepDone := make(chan struct{})
		go func() {
			defer close(resweepDone)
			app.resweepThreadProject(threadID)
		}()

		select {
		case <-closeEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("resweepThreadProject did not enter provider Close()")
		}

		shutdownDone := make(chan error, 1)
		go func() {
			shutdownDone <- app.Shutdown(context.Background())
		}()
		select {
		case err := <-shutdownDone:
			if err != nil {
				close(releaseClose)
				t.Fatalf("Shutdown error: %v", err)
			}
		case <-time.After(3 * time.Second):
			close(releaseClose)
			t.Fatal("Shutdown blocked behind deferred worktree resweep hung in provider Close()")
		}

		if _, err := app.store.GetThread(threadID); err == nil {
			close(releaseClose)
			t.Fatal("expected SQLite store to be closed after Shutdown")
		}
		close(releaseClose)
		select {
		case <-resweepDone:
		case <-time.After(3 * time.Second):
			t.Fatal("resweepThreadProject did not finish after provider Close() returned")
		}
		if logged := readLogs(); strings.Contains(logged, "database is closed") {
			t.Fatalf("post-close resweep touched closed SQLite: %s", logged)
		}
	})

	t.Run("resumed_codex_reconcile_post_probe_does_not_touch_closed_sqlite", func(t *testing.T) {
		app, _ := newFullyWiredTestApp(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())

		const threadID = "thread-codex-reconcile-shutdown"
		now := time.Now().UnixMilli()
		if err := app.store.CreateThread(store.Thread{
			ID:            threadID,
			ProjectID:     defaultTestProjectID,
			Title:         "Codex reconcile shutdown",
			Provider:      string(provider.Codex),
			WorkspacePath: t.TempDir(),
			Model:         "gpt-5.4",
			Mode:          threadmode.ModeChat,
			CreatedAt:     now,
			UpdatedAt:     now,
		}); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
		_ = seedRunningBackgroundTool(t, app.store, threadID, "tool-bg-codex-shutdown")

		probeEntered := make(chan struct{})
		releaseProbe := make(chan struct{})
		putCodexSession(app, threadID, "tok-codex-rec", func(_ context.Context) (codex.ProbeResult, error) {
			// Intentionally ignore ctx cancellation to reproduce a successful
			// thread/read response arriving right after Shutdown closes SQLite.
			close(probeEntered)
			<-releaseProbe
			return codex.ProbeResult{Status: codex.ThreadStatusSystemError}, nil
		}, nil)
		started := registeredSession(t, app, threadID)

		readLogs := captureDefaultLog(t)

		reconcileDone := make(chan struct{})
		go func() {
			defer close(reconcileDone)
			app.reconcileCodexAfterStart(threadID, started)
		}()

		select {
		case <-probeEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("reconcileCodexAfterStart did not enter Probe()")
		}

		if err := app.Shutdown(context.Background()); err != nil {
			close(releaseProbe)
			t.Fatalf("Shutdown error: %v", err)
		}
		if _, err := app.store.GetThread(threadID); err == nil {
			close(releaseProbe)
			t.Fatal("expected SQLite store to be closed after Shutdown")
		}

		close(releaseProbe)
		select {
		case <-reconcileDone:
		case <-time.After(3 * time.Second):
			t.Fatal("reconcileCodexAfterStart did not exit after Probe() returned")
		}
		if app.flushDispatch.activeStoreWG.Members() != 0 {
			t.Fatal("activeStoreWG remained non-idle after Shutdown")
		}
		if logged := readLogs(); strings.Contains(logged, "database is closed") {
			t.Fatalf("late Codex reconcile queried closed SQLite: %s", logged)
		}
	})

	t.Run("worktree_watcher_callback_hung_in_provider_close_does_not_hang_shutdown", func(t *testing.T) {
		prevTimeout := sessionShutdownTimeout
		sessionShutdownTimeout = 40 * time.Millisecond
		t.Cleanup(func() { sessionShutdownTimeout = prevTimeout })

		app, _ := newFullyWiredTestApp(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())
		app.startWorktreeWatch()

		repo := initMainGitRepo(t)
		wtPath := filepath.Join(t.TempDir(), "watched-removed-wt")
		testutil.RunGit(t, repo, "worktree", "add", "-b", "wt-watched-gone", wtPath)
		if err := os.RemoveAll(wtPath); err != nil {
			t.Fatalf("remove wtPath: %v", err)
		}

		const projID = "proj-watch-close-hang"
		const threadID = "thread-watch-close-hang"
		now := time.Now().UnixMilli()
		if _, err := app.store.CreateProject(store.Project{
			ID:        projID,
			Name:      "Watch Close Hang",
			Path:      repo,
			CreatedAt: now,
		}); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		if err := app.store.CreateThread(store.Thread{
			ID:            threadID,
			ProjectID:     projID,
			Title:         "Watched removed worktree",
			Provider:      string(provider.Claude),
			WorkspacePath: wtPath,
			WorktreePath:  wtPath,
			Branch:        "wt-watched-gone",
			Model:         "sonnet",
			Mode:          threadmode.ModeChat,
			CreatedAt:     now,
			UpdatedAt:     now,
		}); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		closeEntered := make(chan struct{})
		releaseClose := make(chan struct{})
		app.sessionManager().put(threadID, session{
			Provider: string(provider.Claude),
			Token:    "tok-watch-close",
			Session: &shutdownStubProviderSession{
				closeFn: func() error {
					close(closeEntered)
					<-releaseClose
					return nil
				},
			},
		})

		readLogs := captureDefaultLog(t)

		// Trigger the real worktreewatch.Manager callback via SetProjects.
		app.worktreeWatch.SetProjects([]string{repo})
		select {
		case <-closeEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("real worktree watcher callback did not enter provider Close()")
		}

		shutdownDone := make(chan error, 1)
		go func() {
			shutdownDone <- app.Shutdown(context.Background())
		}()
		select {
		case err := <-shutdownDone:
			if err == nil || !strings.Contains(err.Error(), "worktree watcher did not finish closing") {
				close(releaseClose)
				t.Fatalf("Shutdown err = %v, want worktree watcher timeout error", err)
			}
		case <-time.After(3 * time.Second):
			close(releaseClose)
			t.Fatal("Shutdown hung waiting for real worktree watcher callback in provider Close()")
		}

		if _, err := app.store.GetThread(threadID); err == nil {
			close(releaseClose)
			t.Fatal("expected SQLite store to be closed after Shutdown")
		}
		close(releaseClose)
		// Wait for the manager's dispatch goroutine to finish cleanly.
		app.worktreeWatch.Close()
		if logged := readLogs(); strings.Contains(logged, "database is closed") {
			t.Fatalf("post-close worktree watcher callback touched closed SQLite: %s", logged)
		}
	})

	t.Run("hung_provider_close_during_shutdown_flushes_committed_queue_restore_obligations", func(t *testing.T) {
		prevTimeout := sessionShutdownTimeout
		sessionShutdownTimeout = 40 * time.Millisecond
		t.Cleanup(func() { sessionShutdownTimeout = prevTimeout })

		app, dbPath := newTestAppWithStorePath(t)
		app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}}))
		app.appCtx, app.appCancel = context.WithCancel(context.Background())

		const threadID = "thread-restore-oblig-shutdown"
		now := time.Now().UnixMilli()
		thread := store.Thread{
			ID:            threadID,
			ProjectID:     defaultTestProjectID,
			Title:         "Restore obligations shutdown",
			Provider:      string(provider.Claude),
			WorkspacePath: t.TempDir(),
			Model:         "sonnet",
			Mode:          threadmode.ModeChat,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := app.store.CreateThread(thread); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
		app.setStartSessionFn(func(string) error { return nil })
		holdFlushQueue(app)

		wake := holdAgentWake(t, app, thread, store.AgentWakeLoop, "deploy")
		// Attach onDurable to the person's message: writeFlushDraft invokes
		// settlement.Settle("") immediately AFTER restoreQueuedDraft commits
		// (retiring the old queue rows) and BEFORE requeueRequest runs.
		// Spawning a contending LockMutations(threadID) holder there proves no
		// lock-release gap exists between committed restore and requeue.
		mutLocked := make(chan struct{})
		var unlockMutOnce sync.Once
		var releaseMutFn func()
		// onDurable holds the restore until the test goroutine has seen the
		// contender register on LockMutations(threadID) (refs >= 2) while the
		// teardown still holds the lock, proving no release gap exists between
		// committed restore and requeue.
		durableEntered := make(chan struct{})
		contenderSeen := make(chan struct{})
		var enteredOnce, seenOnce sync.Once
		markContenderSeen := func() { seenOnce.Do(func() { close(contenderSeen) }) }
		// Runs after the gates the cleanups below open: once the teardown
		// returns, a contender onDurable started takes LockMutations, and a
		// test that failed early releases it here.
		t.Cleanup(func() {
			select {
			case <-durableEntered:
			default:
				return // onDurable never ran, so no contender was started
			}
			select {
			case <-mutLocked:
				unlockMutOnce.Do(releaseMutFn)
			case <-time.After(waitfor.Budget(t)):
				t.Error("the contender never took LockMutations after the teardown returned")
			}
		})
		t.Cleanup(markContenderSeen)
		if _, err := app.registerQueueItem(threadID, "my own words", SendMessageOptions{
			SendID: "person-send",
		}, injectedQueueOptions{
			onDurable: func(string) {
				go func() {
					unlock := app.threadApplication().LockMutations(threadID)
					releaseMutFn = unlock
					close(mutLocked)
				}()
				enteredOnce.Do(func() { close(durableEntered) })
				<-contenderSeen
			},
		}); err != nil {
			t.Fatalf("registerQueueItem person: %v", err)
		}
		defer func() {
			select {
			case <-mutLocked:
				unlockMutOnce.Do(releaseMutFn)
			default:
			}
		}()

		reqToken := uuid.NewString()
		if _, _, err := app.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
			Token:              reqToken,
			OwnerDeviceID:      "device-desk",
			SourceComputerID:   "c-desk",
			SourceComputerName: "desk",
			SourceThreadID:     "t-lead",
			SourceThreadTitle:  "Lead",
			Kind:               store.ThreadRequestSend,
			TargetThreadID:     threadID,
		}); err != nil {
			t.Fatalf("AcceptThreadRequestReceipt: %v", err)
		}
		reqMsg, err := usermessage.Request(
			store.ThreadRequestSend,
			usermessage.Sender{ComputerID: "c-desk", ComputerName: "desk", ThreadID: "t-lead", Title: "Lead"},
			threadtools.Footer{Title: "Lead", ThreadID: "t-lead", Computer: "desk", Token: reqToken},
			"Fix the nil check.",
		)
		if err != nil {
			t.Fatalf("usermessage.Request: %v", err)
		}
		if err := app.threadTools().requeueRequest(reqToken, threadID, reqMsg); err != nil {
			t.Fatalf("requeueRequest: %v", err)
		}

		closeEntered := make(chan struct{})
		releaseClose := make(chan struct{})
		openClose := sync.OnceFunc(func() { close(releaseClose) })
		t.Cleanup(openClose) // a failed wait still lets the teardown return
		sess := session{
			Provider: string(provider.Claude),
			Token:    "tok-oblig",
			Session: &shutdownStubProviderSession{
				closeFn: func() error {
					close(closeEntered)
					<-releaseClose
					return nil
				},
			},
		}
		app.sessionManager().put(threadID, sess)

		teardownDone := make(chan error, 1)
		go func() {
			unlock := app.threadLocks().Lock(threadID)
			defer unlock()
			taken, _ := app.sessionManager().take(threadID)
			teardownDone <- app.teardownAndCloseSessionRestoringQueueCtx(app.lifeCtx(), threadID, taken)
		}()

		select {
		case <-durableEntered:
		case <-time.After(waitfor.Budget(t)):
			t.Fatal("teardown did not settle the person's message after committing its restore")
		}
		waitfor.Until(t, fmt.Sprintf("the contender to wait on LockMutations(%q)", threadID), func() bool {
			return app.threadApplication().MutationLockRefs(threadID) >= 2
		})
		markContenderSeen()
		select {
		case <-closeEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("teardown did not enter provider Close()")
		}
		select {
		case <-mutLocked:
		case <-time.After(3 * time.Second):
			t.Fatal("contending goroutine did not acquire LockMutations after teardown entered provider Close()")
		}

		// Shutdown runs and closes SQLite while BOTH provider Close() and
		// LockMutations(threadID) stay blocked.
		shutdownDone := make(chan error, 1)
		go func() {
			shutdownDone <- app.Shutdown(context.Background())
		}()
		select {
		case err := <-shutdownDone:
			if err != nil {
				openClose()
				t.Fatalf("Shutdown error: %v", err)
			}
		case <-time.After(3 * time.Second):
			unlockMutOnce.Do(releaseMutFn)
			openClose()
			t.Fatal("Shutdown hung while target thread mutation lock and provider Close() were held")
		}

		// Reopen the SQLite file while provider Close() is STILL blocked to prove
		// committed restore obligations were durably written before Shutdown closed SQLite.
		reopened, err := store.New(dbPath)
		if err != nil {
			openClose()
			t.Fatalf("reopen store: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		savedWake, found, err := reopened.GetAgentWake(wake.ID)
		if err != nil || !found {
			openClose()
			t.Fatalf("GetAgentWake after Shutdown: found=%v err=%v", found, err)
		}
		if savedWake.Undelivered != agentWakeOutcomeSessionEnded {
			openClose()
			t.Fatalf("wake Undelivered = %q, want %q", savedWake.Undelivered, agentWakeOutcomeSessionEnded)
		}
		draft, _, err := reopened.GetThreadDraft(threadID)
		if err != nil {
			openClose()
			t.Fatalf("GetThreadDraft: %v", err)
		}
		if draft.Content != "my own words" {
			openClose()
			t.Fatalf("composer draft = %q, want %q", draft.Content, "my own words")
		}
		rows, err := reopened.ListFlushQueueItems(threadID)
		if err != nil {
			openClose()
			t.Fatalf("ListFlushQueueItems: %v", err)
		}
		if len(rows) != 1 || rows[0].SendID != threadRequestSendID(reqToken) {
			openClose()
			t.Fatalf("flush queue after Shutdown = %+v, want only requeued request %q", rows, threadRequestSendID(reqToken))
		}
		receipt, found, err := reopened.GetThreadRequestReceipt(reqToken)
		if err != nil || !found {
			openClose()
			t.Fatalf("GetThreadRequestReceipt: found=%v err=%v", found, err)
		}
		if receipt.State != store.ThreadReceiptAccepted {
			openClose()
			t.Fatalf("receipt State = %q, want %q", receipt.State, store.ThreadReceiptAccepted)
		}

		openClose()
		<-teardownDone
	})

	t.Run("shutdown_settles_retargeted_unread_request_when_successor_mutation_lock_held", func(t *testing.T) {
		prevTimeout := sessionShutdownTimeout
		sessionShutdownTimeout = 80 * time.Millisecond
		t.Cleanup(func() { sessionShutdownTimeout = prevTimeout })

		app, dbPath := newTestAppWithStorePath(t)
		app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}}))
		app.appCtx, app.appCancel = context.WithCancel(context.Background())
		app.setStartSessionFn(func(string) error { return nil })
		holdFlushQueue(app)

		home := filepath.Join(t.TempDir(), "ops-home")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		oldID := "thread-handoff-old"
		nextID := "thread-handoff-next"
		now := time.Now().UnixMilli()
		for i, id := range []string{oldID, nextID} {
			if err := app.store.CreateThread(store.Thread{
				ID:            id,
				Title:         "Ops",
				Provider:      string(provider.Claude),
				RuntimeMode:   string(provider.RuntimeApprovalRequired),
				WorkspacePath: home,
				CreatedAt:     now + int64(i),
				UpdatedAt:     now + int64(i),
			}); err != nil {
				t.Fatalf("CreateThread(%s): %v", id, err)
			}
		}
		if err := app.store.CreateStandingAgent(store.StandingAgent{
			ID:        "agent-ops-shutdown",
			ThreadID:  oldID,
			Home:      home,
			CreatedAt: now,
		}); err != nil {
			t.Fatalf("CreateStandingAgent: %v", err)
		}

		reqToken := uuid.NewString()
		if _, _, err := app.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
			Token:              reqToken,
			OwnerDeviceID:      "device-desk",
			SourceComputerID:   "c-desk",
			SourceComputerName: "desk",
			SourceThreadID:     "t-lead",
			SourceThreadTitle:  "Lead",
			Kind:               store.ThreadRequestSend,
			TargetThreadID:     oldID,
		}); err != nil {
			t.Fatalf("AcceptThreadRequestReceipt: %v", err)
		}
		reqMsg, err := usermessage.Request(
			store.ThreadRequestSend,
			usermessage.Sender{ComputerID: "c-desk", ComputerName: "desk", ThreadID: "t-lead", Title: "Lead"},
			threadtools.Footer{Title: "Lead", ThreadID: "t-lead", Computer: "desk", Token: reqToken},
			"Investigate alert.",
		)
		if err != nil {
			t.Fatalf("usermessage.Request: %v", err)
		}
		if err := app.threadTools().requeueRequest(reqToken, oldID, reqMsg); err != nil {
			t.Fatalf("requeueRequest: %v", err)
		}
		// Mark the receipt running with no bound turn (the exact pre-delivery
		// state where teardown returns it to accepted and retargets it on handoff).
		if _, err := app.store.MarkThreadReceiptDispatched(reqToken, ""); err != nil {
			t.Fatalf("MarkThreadReceiptDispatched: %v", err)
		}
		if _, err := app.store.HandOffAssistant(oldID, nextID, now+10); err != nil {
			t.Fatalf("HandOffAssistant: %v", err)
		}

		// Hold the successor's mutation lock across teardown and Shutdown.
		unlockNext := app.threadApplication().LockMutations(nextID)
		var unlockNextOnce sync.Once
		defer func() { unlockNextOnce.Do(unlockNext) }()

		sess := session{
			Provider: string(provider.Claude),
			Token:    "tok-handoff-old",
			Session:  &shutdownStubProviderSession{},
		}
		app.sessionManager().put(oldID, sess)

		teardownDone := make(chan error, 1)
		go func() {
			unlock := app.threadLocks().Lock(oldID)
			defer unlock()
			taken, _ := app.sessionManager().take(oldID)
			teardownDone <- app.teardownAndCloseSessionRestoringQueueCtx(app.lifeCtx(), oldID, taken)
		}()

		// Wait deterministically until teardown has returned the receipt to
		// accepted, retargeted it to nextID, and registered on nextID's
		// mutation lock (refs >= 2).
		waitfor.Until(t, "teardown to retarget and queue on the successor's mutation lock", func() bool {
			return app.threadApplication().MutationLockRefs(nextID) >= 2
		})

		shutdownDone := make(chan error, 1)
		go func() {
			shutdownDone <- app.Shutdown(context.Background())
		}()
		select {
		case err := <-shutdownDone:
			if err != nil {
				t.Fatalf("Shutdown returned unexpected error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Shutdown hung while successor mutation lock was held")
		}

		unlockNextOnce.Do(unlockNext)
		select {
		case <-teardownDone:
		case <-time.After(5 * time.Second):
			t.Fatal("teardown did not finish after Shutdown")
		}

		reopened, err := store.New(dbPath)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		receipt, found, err := reopened.GetThreadRequestReceipt(reqToken)
		if err != nil || !found {
			t.Fatalf("GetThreadRequestReceipt: found=%v err=%v", found, err)
		}
		if receipt.TargetThreadID != nextID {
			t.Fatalf("receipt.TargetThreadID = %q, want %q", receipt.TargetThreadID, nextID)
		}
		if receipt.State != store.ThreadReceiptInterrupted {
			t.Fatalf("receipt.State = %q, want %q (must not strand accepted receipt without queued message)", receipt.State, store.ThreadReceiptInterrupted)
		}
		if receipt.Cause != threadtools.CauseSessionEndedUnread {
			t.Fatalf("receipt.Cause = %q, want %q", receipt.Cause, threadtools.CauseSessionEndedUnread)
		}
		rows, err := reopened.ListFlushQueueItems(nextID)
		if err != nil {
			t.Fatalf("ListFlushQueueItems(%s): %v", nextID, err)
		}
		if len(rows) != 0 {
			t.Fatalf("successor flush queue = %+v, want empty", rows)
		}
	})

	t.Run("restore_teardown_handoff_flushes_retargeted_request_to_idle_successor", func(t *testing.T) {
		app, _ := newTestAppWithStorePath(t)
		app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}}))
		app.appCtx, app.appCancel = context.WithCancel(context.Background())
		t.Cleanup(app.appCancel)
		app.setStartSessionFn(func(string) error { return nil })

		dispatched := make(chan []triage.QueuedFlushItem, 4)
		app.triageRouter().SetFlushDispatcher(func(threadID string, batch []triage.QueuedFlushItem) {
			if threadID == "thread-handoff-idle-next" {
				dispatched <- batch
			}
		})

		home := filepath.Join(t.TempDir(), "ops-idle-home")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		oldID := "thread-handoff-idle-old"
		nextID := "thread-handoff-idle-next"
		now := time.Now().UnixMilli()
		for i, id := range []string{oldID, nextID} {
			if err := app.store.CreateThread(store.Thread{
				ID:            id,
				Title:         "Ops",
				Provider:      string(provider.Claude),
				RuntimeMode:   string(provider.RuntimeApprovalRequired),
				WorkspacePath: home,
				CreatedAt:     now + int64(i),
				UpdatedAt:     now + int64(i),
			}); err != nil {
				t.Fatalf("CreateThread(%s): %v", id, err)
			}
		}
		if err := app.store.CreateStandingAgent(store.StandingAgent{
			ID:        "agent-ops-idle-flush",
			ThreadID:  oldID,
			Home:      home,
			CreatedAt: now,
		}); err != nil {
			t.Fatalf("CreateStandingAgent: %v", err)
		}

		reqToken := uuid.NewString()
		if _, _, err := app.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
			Token:              reqToken,
			OwnerDeviceID:      "device-desk",
			SourceComputerID:   "c-desk",
			SourceComputerName: "desk",
			SourceThreadID:     "t-lead",
			SourceThreadTitle:  "Lead",
			Kind:               store.ThreadRequestSend,
			TargetThreadID:     oldID,
		}); err != nil {
			t.Fatalf("AcceptThreadRequestReceipt: %v", err)
		}
		reqMsg, err := usermessage.Request(
			store.ThreadRequestSend,
			usermessage.Sender{ComputerID: "c-desk", ComputerName: "desk", ThreadID: "t-lead", Title: "Lead"},
			threadtools.Footer{Title: "Lead", ThreadID: "t-lead", Computer: "desk", Token: reqToken},
			"Run idle check.",
		)
		if err != nil {
			t.Fatalf("usermessage.Request: %v", err)
		}
		if err := app.threadTools().requeueRequest(reqToken, oldID, reqMsg); err != nil {
			t.Fatalf("requeueRequest: %v", err)
		}
		if _, err := app.store.MarkThreadReceiptDispatched(reqToken, ""); err != nil {
			t.Fatalf("MarkThreadReceiptDispatched: %v", err)
		}
		if _, err := app.store.HandOffAssistant(oldID, nextID, now+10); err != nil {
			t.Fatalf("HandOffAssistant: %v", err)
		}

		// Put a live, idle session on nextID and leave its mutation lock free.
		app.sessionManager().put(nextID, session{
			Provider: string(provider.Claude),
			Token:    "tok-handoff-idle-next",
			Session:  &shutdownStubProviderSession{},
		})
		app.sessionManager().put(oldID, session{
			Provider: string(provider.Claude),
			Token:    "tok-handoff-idle-old",
			Session:  &shutdownStubProviderSession{},
		})

		unlock := app.threadLocks().Lock(oldID)
		taken, _ := app.sessionManager().take(oldID)
		err = app.teardownAndCloseSessionRestoringQueueCtx(app.lifeCtx(), oldID, taken)
		unlock()
		if err != nil {
			t.Fatalf("teardownAndCloseSessionRestoringQueueCtx: %v", err)
		}

		select {
		case batch := <-dispatched:
			if len(batch) != 1 || !strings.Contains(batch[0].Message, "Run idle check.") || !strings.Contains(batch[0].Message, reqToken) {
				t.Fatalf("dispatched batch on idle successor = %+v, want requeued request %q", batch, reqToken)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("retargeted request stayed parked on live idle successor without flushing")
		}
	})

	t.Run("armWorktreeWatch_blocked_first_snapshot_does_not_hang_shutdown", func(t *testing.T) {
		prevTimeout := sessionShutdownTimeout
		sessionShutdownTimeout = 40 * time.Millisecond
		t.Cleanup(func() { sessionShutdownTimeout = prevTimeout })

		app, _ := newFullyWiredTestApp(t)
		app.appCtx, app.appCancel = context.WithCancel(context.Background())

		repo := initMainGitRepo(t)
		now := time.Now().UnixMilli()
		if _, err := app.store.CreateProject(store.Project{
			ID:        "proj-arm-watch-hang",
			Name:      "Arm Watch Hang",
			Path:      repo,
			CreatedAt: now,
		}); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		extraEntered := make(chan struct{})
		releaseExtra := make(chan struct{})
		var enterOnce sync.Once
		app.worktreeWatch = worktreewatch.NewManager(worktreewatch.Config{
			OnChange: app.reconcileProjectWorktrees,
			ExtraDir: func(string) string {
				enterOnce.Do(func() { close(extraEntered) })
				<-releaseExtra
				return ""
			},
		})
		app.firstReads.expire()
		app.armWorktreeWatch()

		select {
		case <-extraEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("armWorktreeWatch did not enter ExtraDir during initial SetProjects")
		}

		shutdownDone := make(chan error, 1)
		go func() {
			shutdownDone <- app.Shutdown(context.Background())
		}()
		select {
		case err := <-shutdownDone:
			if err == nil || !strings.Contains(err.Error(), "worktree watcher did not finish closing") {
				close(releaseExtra)
				t.Fatalf("Shutdown err = %v, want worktree watcher close timeout", err)
			}
		case <-time.After(3 * time.Second):
			close(releaseExtra)
			t.Fatal("Shutdown hung in unattendedLoops.Close() while armWorktreeWatch initial snapshot was blocked")
		}

		close(releaseExtra)
		app.worktreeWatch.Close()
	})
}

// A switched account's identity probe adopts accounts and writes the model
// catalog, so Shutdown joins it with the startup probes before the store
// closes, and refuses one asked for after.
func TestShutdownJoinsSwitchedAccountProbe(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseProbe)
	var probes atomic.Int32
	var probeDone atomic.Bool
	app.switchedAccountProbeFn = func() error {
		if probes.Add(1) == 1 {
			close(entered)
			<-release
			probeDone.Store(true)
		}
		return nil
	}
	var storeClosedEarly atomic.Bool
	app.shutdownStepFn = func(step string, _ error) {
		if step == "close store" && !probeDone.Load() {
			storeClosedEarly.Store(true)
		}
	}
	app.probeSwitchedProviderAccount(string(provider.Claude))
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the switched-account probe never started")
	}

	done := make(chan error, 1)
	go func() { done <- app.Shutdown(context.Background()) }()
	waitfor.Within(t, 10*time.Second, "Shutdown waits for the switched-account probe", func() bool {
		select {
		case err := <-done:
			t.Fatalf("Shutdown returned (%v) while the probe ran", err)
		default:
		}
		return app.startupProbeWG.Waiting()
	})
	releaseProbe()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not finish after the probe returned")
	}
	if storeClosedEarly.Load() {
		t.Fatal("the store closed before the probe returned")
	}
	app.probeSwitchedProviderAccount(string(provider.Claude))
	if n := app.startupProbeWG.Members(); n != 0 || probes.Load() != 1 {
		t.Fatalf("a probe asked for after Shutdown ran: members=%d probes=%d", n, probes.Load())
	}
}

// A thread title generation applies its title to the thread row, so
// Shutdown joins it before the store closes and refuses one started after.
// Serial: it reads every goroutine's stack to see Shutdown parked in the
// join, which another test's Shutdown would also match.
func TestShutdownJoinsThreadTitleGeneration(t *testing.T) {
	app := newTestAppWithStore(t)
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseRun := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRun)
	var runs atomic.Int32
	var runDone atomic.Bool
	app.threadTitleGenerator = func(store.Thread, string, []string) (string, error) {
		if runs.Add(1) == 1 {
			close(entered)
			<-release
			runDone.Store(true)
		}
		return "", nil
	}
	var storeClosedEarly atomic.Bool
	app.shutdownStepFn = func(step string, _ error) {
		if step == "close store" && !runDone.Load() {
			storeClosedEarly.Store(true)
		}
	}
	thread := store.Thread{ID: "thread-title-join", Title: threadtitle.Default}
	app.threadTitleApplication().Auto(thread, "name this thread", nil, false)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the title generation never started")
	}

	done := make(chan error, 1)
	go func() { done <- app.Shutdown(context.Background()) }()
	waitfor.Within(t, 10*time.Second, "Shutdown parks in the title generation join", func() bool {
		select {
		case err := <-done:
			t.Fatalf("Shutdown returned (%v) while the title generation ran", err)
		default:
		}
		return shutdownParkedIn("threadtitleapp.(*Service).Close")
	})
	releaseRun()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not finish after the title generation returned")
	}
	if storeClosedEarly.Load() {
		t.Fatal("the store closed before the title generation returned")
	}
	other := store.Thread{ID: "thread-title-after", Title: threadtitle.Default}
	app.threadTitleApplication().Auto(other, "name this thread", nil, false)
	if runs.Load() != 1 {
		t.Fatalf("a title generation started after Shutdown ran: runs=%d", runs.Load())
	}
}

// shutdownParkedIn reports whether a goroutine running App.Shutdown is
// inside frame.
func shutdownParkedIn(frame string) bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "(*App).Shutdown(") && strings.Contains(g, frame) {
			return true
		}
	}
	return false
}
