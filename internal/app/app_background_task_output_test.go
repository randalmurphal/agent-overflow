package app

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/store"
	"agent-overflow/internal/tasktail"
	"agent-overflow/internal/transport"
)

// seedTaskOutputThread writes a Claude thread with one running background
// launch row and returns the output file the launch names.
func seedTaskOutputThread(t *testing.T, app *App, threadID, launchID, meta string) {
	t.Helper()
	now := time.Now().UnixMilli()
	if err := app.store.CreateThread(store.Thread{
		ID:            threadID,
		Title:         "tail",
		Provider:      "claude",
		WorkspacePath: "/tmp/tail",
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if _, err := app.store.AppendItem(store.Item{
		ID:           launchID,
		ThreadID:     threadID,
		TurnIndex:    1,
		Kind:         "tool_call",
		Role:         "assistant",
		Status:       "running",
		IsBackground: true,
		Summary:      "Bash: make build",
		ToolName:     "Bash",
		Meta:         meta,
		CreatedAt:    now,
		UpdatedAt:    now,
	}); err != nil {
		t.Fatalf("seed launch: %v", err)
	}
}

func writeTaskOutput(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// A watch is the calling connection's: another connection naming its id
// releases nothing, and the connection's own release does.
func TestWatchBackgroundTaskOutputIsOwnedByItsConnection(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	path := writeTaskOutput(t, t.TempDir(), "task-a.output", "line 1\n")
	seedTaskOutputThread(t, app, "thread-tail-owner", "launch-a", `{"task_id":"task-a","output_file":"`+path+`"}`)

	ctxA, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	ctxB, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	snap, err := app.WatchBackgroundTaskOutput(ctxA, "thread-tail-owner", "launch-a")
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	if snap.WatchID == "" || snap.Data != "line 1\n" {
		t.Fatalf("snapshot: %+v", snap)
	}
	tailer := app.backgroundTaskTailer()
	if err := app.UnwatchBackgroundTaskOutput(ctxB, "thread-tail-owner", snap.WatchID); err != nil {
		t.Fatalf("unwatch from another connection: %v", err)
	}
	if got := tailer.Watching(); got != 1 {
		t.Fatalf("another connection's release must not land; watching %d", got)
	}
	// Nor a call that came over no connection: it leaves the watch and the
	// owner's record of it.
	if err := app.UnwatchBackgroundTaskOutput(context.Background(), "thread-tail-owner", snap.WatchID); err != nil {
		t.Fatalf("unwatch with no connection: %v", err)
	}
	if got := tailer.Watching(); got != 1 || !app.taskOutput.has(snap.WatchID) {
		t.Fatalf("a release with no connection landed; watching %d, record kept %v", got, app.taskOutput.has(snap.WatchID))
	}
	if err := app.UnwatchBackgroundTaskOutput(ctxA, "thread-tail-owner", snap.WatchID); err != nil {
		t.Fatalf("unwatch: %v", err)
	}
	if got := tailer.Watching(); got != 0 {
		t.Fatalf("the owner's release lands; watching %d", got)
	}
}

// A Monitor's launch names no file; the watch reads it off the task's
// newest notification row, and the launch row stays as it was written.
func TestWatchBackgroundTaskOutputResolvesMonitorFileFromItsNotification(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	path := writeTaskOutput(t, t.TempDir(), "task-w.output", "matched: build done\n")
	seedTaskOutputThread(t, app, "thread-tail-monitor", "launch-w", `{"task_id":"task-w","watch_task":true}`)
	launchBefore, _, err := app.store.GetThreadItem("thread-tail-monitor", "launch-w")
	if err != nil {
		t.Fatal(err)
	}

	ctx, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	if _, err := app.WatchBackgroundTaskOutput(ctx, "thread-tail-monitor", "launch-w"); err != ErrBackgroundTaskOutputNoFile {
		t.Fatalf("before any notification: %v, want ErrBackgroundTaskOutputNoFile", err)
	}
	if _, err := app.store.AppendItem(store.Item{
		ID:        "note-w-1",
		ThreadID:  "thread-tail-monitor",
		TurnIndex: 1,
		Kind:      "notification",
		Role:      "system",
		Status:    "completed",
		Summary:   "matched: build done",
		Meta:      `{"task_id":"task-w","watch_task":true,"output_file":"` + path + `"}`,
		CreatedAt: time.Now().UnixMilli(),
		UpdatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed notification: %v", err)
	}
	snap, err := app.WatchBackgroundTaskOutput(ctx, "thread-tail-monitor", "launch-w")
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	if snap.Data != "matched: build done\n" {
		t.Fatalf("snapshot: %+v", snap)
	}
	launchAfter, _, err := app.store.GetThreadItem("thread-tail-monitor", "launch-w")
	if err != nil {
		t.Fatal(err)
	}
	if launchAfter.Meta != launchBefore.Meta || launchAfter.UpdatedAt != launchBefore.UpdatedAt {
		t.Fatalf("the launch row is history: %+v -> %+v", launchBefore, launchAfter)
	}
	if err := app.UnwatchBackgroundTaskOutput(ctx, "thread-tail-monitor", snap.WatchID); err != nil {
		t.Fatal(err)
	}
}

// A release that names another thread leaves the watch and its
// connection cleanup alone, so the connection's end still releases it.
func TestUnwatchOnAnotherThreadKeepsTheConnectionCleanup(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	path := writeTaskOutput(t, t.TempDir(), "task-c.output", "line 1\n")
	seedTaskOutputThread(t, app, "thread-tail-cleanup", "launch-c", `{"task_id":"task-c","output_file":"`+path+`"}`)

	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	snap, err := app.WatchBackgroundTaskOutput(ctx, "thread-tail-cleanup", "launch-c")
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	tailer := app.backgroundTaskTailer()
	if err := app.UnwatchBackgroundTaskOutput(ctx, "thread-elsewhere", snap.WatchID); err != nil {
		t.Fatalf("unwatch with another thread: %v", err)
	}
	if got := tailer.Watching(); got != 1 {
		t.Fatalf("a release naming another thread releases nothing; watching %d", got)
	}
	if !state.Bound(backgroundTaskOutputCleanupKey(snap.WatchID)) {
		t.Fatal("a release naming another thread leaves the connection's cleanup bound")
	}
	state.RunCleanups()
	if got := tailer.Watching(); got != 0 {
		t.Fatalf("the connection's end releases the watch; watching %d", got)
	}
}

// A task that ended took its watch with it; the page's Unwatch that
// follows still drops the connection's cleanup for it, and a page that
// never unwatches is covered by the end itself.
func TestWatchBindingsGoWithTheTaskOrTheUnwatch(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	dir := t.TempDir()
	pathA := writeTaskOutput(t, dir, "task-ea.output", "a\n")
	pathB := writeTaskOutput(t, dir, "task-eb.output", "b\n")
	seedTaskOutputThread(t, app, "thread-tail-end", "launch-ea", `{"task_id":"task-ea","output_file":"`+pathA+`"}`)
	if _, err := app.store.AppendItem(store.Item{
		ID: "launch-eb", ThreadID: "thread-tail-end", TurnIndex: 1, Kind: "tool_call", Role: "assistant",
		Status: "running", IsBackground: true, Summary: "Bash: make b", ToolName: "Bash",
		Meta: `{"task_id":"task-eb","output_file":"` + pathB + `"}`, CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	tailer := app.backgroundTaskTailer()

	// Ended, then unwatched by the page.
	snapA, err := app.WatchBackgroundTaskOutput(ctx, "thread-tail-end", "launch-ea")
	if err != nil {
		t.Fatal(err)
	}
	keyA := backgroundTaskOutputCleanupKey(snapA.WatchID)
	if !state.Bound(keyA) {
		t.Fatal("the watch binds a cleanup on its connection")
	}
	tailer.EndLaunch("thread-tail-end", "launch-ea")
	if err := app.UnwatchBackgroundTaskOutput(ctx, "thread-tail-end", snapA.WatchID); err != nil {
		t.Fatal(err)
	}
	if state.Bound(keyA) {
		t.Fatal("after the task ended, the page's unwatch must still drop the connection's cleanup")
	}

	// Ended with no unwatch at all.
	snapB, err := app.WatchBackgroundTaskOutput(ctx, "thread-tail-end", "launch-eb")
	if err != nil {
		t.Fatal(err)
	}
	keyB := backgroundTaskOutputCleanupKey(snapB.WatchID)
	tailer.EndLaunch("thread-tail-end", "launch-eb")
	if state.Bound(keyB) {
		t.Fatal("the task's end drops the cleanup of a watch it took")
	}
	app.taskOutput.mu.Lock()
	left := len(app.taskOutput.bindings)
	app.taskOutput.mu.Unlock()
	if left != 0 {
		t.Fatalf("no binding record outlives its watch; %d left", left)
	}
}

// collectBackgroundTaskOutputFrames records every frame the app emits on
// provider:background_task_output.
func collectBackgroundTaskOutputFrames(app *App) func() []tasktail.Event {
	var mu sync.Mutex
	var frames []tasktail.Event
	app.setTestEmitHook(func(name string, data any) {
		if name != string(eventchan.ProviderBackgroundTaskOutput) {
			return
		}
		if evt, ok := data.(tasktail.Event); ok {
			mu.Lock()
			frames = append(frames, evt)
			mu.Unlock()
		}
	})
	return func() []tasktail.Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]tasktail.Event(nil), frames...)
	}
}

// The task ends while the watch is being opened, after the tailer holds
// it and before the method answers: nothing stays bound for a watch that
// is already gone, and the reply is the seed under its id, so the page
// takes the frames the end emitted past it (the last line, then Ended)
// as it would a live end.
func TestWatchEndedWhileOpeningHoldsNoCleanup(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	frames := collectBackgroundTaskOutputFrames(app)
	path := writeTaskOutput(t, t.TempDir(), "task-r.output", "line 1\n")
	seedTaskOutputThread(t, app, "thread-tail-race", "launch-r", `{"task_id":"task-r","output_file":"`+path+`"}`)
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	tailer := app.backgroundTaskTailer()
	var acquired string
	app.taskOutput.afterAcquire = func(watchID string) {
		acquired = watchID
		if err := os.WriteFile(path, []byte("line 1\nline 2\n"), 0o644); err != nil {
			t.Error(err)
		}
		tailer.EndLaunch("thread-tail-race", "launch-r")
	}
	snap, err := app.WatchBackgroundTaskOutput(ctx, "thread-tail-race", "launch-r")
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	if acquired == "" {
		t.Fatal("the hook did not run")
	}
	if state.Bound(backgroundTaskOutputCleanupKey(acquired)) {
		t.Fatal("a watch the task's end took must leave no connection cleanup")
	}
	if app.taskOutput.has(acquired) {
		t.Fatal("no record outlives the watch")
	}
	if tailer.Watching() != 0 {
		t.Fatalf("the tailer holds nothing; watching %d", tailer.Watching())
	}
	if snap.WatchID != acquired || snap.Ended || snap.Data != "line 1\n" {
		t.Fatalf("the reply is the seed under its id: %+v", snap)
	}
	got := frames()
	if len(got) != 2 || got[0].Seq <= snap.Seq || got[0].Append != "line 2\n" || !got[1].Ended || got[1].Error != "" {
		t.Fatalf("the end's frames follow the seed: %+v", got)
	}
}

// The read fails while the watch is being opened: the reply is the seed
// under its id and the failure frame, with its error, follows it, as a
// live read failure does; an ended reply would show frozen output and
// no error.
func TestWatchReadFailedWhileOpeningShowsTheFailure(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	frames := collectBackgroundTaskOutputFrames(app)
	// Not yet written at the seed, so the follow holds no file; a
	// directory at the path then fails the next read.
	path := filepath.Join(t.TempDir(), "task-f.output")
	seedTaskOutputThread(t, app, "thread-tail-fail", "launch-f", `{"task_id":"task-f","output_file":"`+path+`"}`)
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	tailer := app.backgroundTaskTailer()
	var acquired string
	app.taskOutput.afterAcquire = func(watchID string) {
		acquired = watchID
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Error(err)
		}
		tailer.Poll()
	}
	snap, err := app.WatchBackgroundTaskOutput(ctx, "thread-tail-fail", "launch-f")
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	if acquired == "" {
		t.Fatal("the hook did not run")
	}
	if state.Bound(backgroundTaskOutputCleanupKey(acquired)) || app.taskOutput.has(acquired) || tailer.Watching() != 0 {
		t.Fatalf("a failed read leaves nothing bound: cleanup %v record %v watching %d",
			state.Bound(backgroundTaskOutputCleanupKey(acquired)), app.taskOutput.has(acquired), tailer.Watching())
	}
	if snap.WatchID != acquired || snap.Ended || snap.Error != "" {
		t.Fatalf("the reply is the seed under its id: %+v", snap)
	}
	got := frames()
	if len(got) != 1 || got[0].Seq <= snap.Seq || !got[0].Ended || got[0].Error == "" {
		t.Fatalf("the failure frame, with its error, follows the seed: %+v", got)
	}
}

// A watch the tailer refuses leaves no record behind (the record's unbind
// takes the connection cleanup with it): both were made before the tailer
// was asked.
func TestWatchRefusedByTheTailerBindsNothing(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	path := writeTaskOutput(t, t.TempDir(), "task-x.output", "line 1\n")
	seedTaskOutputThread(t, app, "thread-tail-refused", "launch-x", `{"task_id":"task-x","output_file":"`+path+`"}`)
	ctx, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	app.backgroundTaskTailer().Close()
	if _, err := app.WatchBackgroundTaskOutput(ctx, "thread-tail-refused", "launch-x"); err == nil {
		t.Fatal("a closed tailer refuses the watch")
	}
	app.taskOutput.mu.Lock()
	records := len(app.taskOutput.bindings)
	app.taskOutput.mu.Unlock()
	if records != 0 {
		t.Fatalf("%d records for a refused watch", records)
	}
}

// backgroundTaskOutputConnectionTie is WatchBackgroundTaskOutput's row of
// connectionTieChecks: a follow of the task's file, which only its own
// connection unwatches.
func backgroundTaskOutputConnectionTie(t *testing.T) connectionTie {
	app := newTestAppWithStore(t)
	t.Cleanup(app.closeBackgroundTaskTailer)
	path := writeTaskOutput(t, t.TempDir(), "task-tie.output", "line 1\n")
	seedTaskOutputThread(t, app, "thread-tail-tie", "launch-tie", `{"task_id":"task-tie","output_file":"`+path+`"}`)
	return connectionTie{
		open: func(ctx context.Context) (string, error) {
			snap, err := app.WatchBackgroundTaskOutput(ctx, "thread-tail-tie", "launch-tie")
			return snap.WatchID, err
		},
		held: func() int {
			if tailer := app.taskOutput.tailer.Load(); tailer != nil {
				return tailer.Watching()
			}
			return 0
		},
		release: func(ctx context.Context, id string) error {
			return app.UnwatchBackgroundTaskOutput(ctx, "thread-tail-tie", id)
		},
		key: backgroundTaskOutputCleanupKey,
	}
}

// An unwatch that names no watch of the caller's builds nothing: the tail
// follower starts with the first watch, and a release of a watch nobody
// opened, or one after shutdown closed the follower, must not start it.
func TestUnwatchOfNoWatchBuildsNoTailer(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	if err := app.UnwatchBackgroundTaskOutput(connCtx(t), "thread", "watch-nobody-opened"); err != nil {
		t.Fatalf("unwatch of an unknown watch: %v", err)
	}
	if app.taskOutput.tailer.Load() != nil {
		t.Fatal("an unwatch of an unknown watch built the tail follower")
	}
	app.closeBackgroundTaskTailer()
	if err := app.UnwatchBackgroundTaskOutput(connCtx(t), "thread", "watch-nobody-opened"); err != nil {
		t.Fatalf("unwatch after shutdown: %v", err)
	}
}
