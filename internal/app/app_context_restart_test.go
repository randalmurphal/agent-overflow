package app

import (
	"testing"
	"time"

	"agent-overflow/internal/provider/contextpolicy"
	"agent-overflow/internal/providerstatus"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
)

func seedPendingNativeWork(t *testing.T) (*App, string, chan string, int) {
	t.Helper()
	app := newTestAppWithStore(t)
	life := &sessionLiveness{}
	life.ActiveTurns.Store(1)
	id, started := seedConfigReconcileThread(t, app, "thread-pending-context", life)
	th, err := app.store.GetThread(id)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := app.buildSessionOptions(app.poolModels(), th)
	if err != nil {
		t.Fatal(err)
	}
	app.sessionManager().updateLaunchOpts(id, "cfg-token", opts)
	now := time.Now().UnixMilli()
	if _, err := app.store.AppendItem(store.Item{ID: "task", ThreadID: id, TurnIndex: 1, Kind: "tool_call", Role: "assistant", Status: "running", IsBackground: true, ToolName: "Bash", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.SetThreadContext(t.Context(), id, th.Model, contextpolicy.Preference{Compact: "tokens", Threshold: 150000}); err != nil {
		t.Fatal(err)
	}
	assertNoRestartWithin(t, started, 50*time.Millisecond, "a turn was active")
	if visible, _ := app.contextPending.shown(app, id); visible {
		t.Fatal("offered to kill a turn")
	}
	life.ActiveTurns.Store(0)
	app.showContextPending(id, true)
	visible, rev := app.contextPending.shown(app, id)
	if !visible || rev == 0 {
		t.Fatal("no restart offered")
	}
	return app, id, started, rev
}

func TestContextExplicitRestartStopsNativeWork(t *testing.T) {
	app, id, started, rev := seedPendingNativeWork(t)
	if err := app.RestartForContext(t.Context(), id, rev+1); err == nil {
		t.Fatal("accepted a stale revision")
	}
	if running, err := app.hasRunningBackgroundTasks(id); err != nil || !running {
		t.Fatalf("work before restart: %t, %v", running, err)
	}
	if err := app.RestartForContext(t.Context(), id, rev); err != nil {
		t.Fatal(err)
	}
	waitRestart(t, started, id)
	if running, err := app.hasRunningBackgroundTasks(id); err != nil || running {
		t.Fatalf("work after restart: %t, %v", running, err)
	}
}

func TestContextPendingOnlyAfterTurnWithNativeWork(t *testing.T) {
	app, id, started, rev := seedPendingNativeWork(t)
	now := time.Now().UnixMilli()
	if err := app.DismissSessionBanner(id, providerstatus.KindContextPending); err != nil {
		t.Fatal(err)
	}
	app.showContextPending(id, false)
	app.showContextPending(id, true)
	if visible, _ := app.contextPending.shown(app, id); visible {
		t.Fatal("dismissal did not stick")
	}
	if err := app.RestartForContext(t.Context(), id, rev); err == nil {
		t.Fatal("accepted dismissed banner")
	}
	assertNoRestartWithin(t, started, 50*time.Millisecond, "dismissed revision")
	if _, err := app.store.AppendItem(store.Item{ID: "done", ThreadID: id, TurnIndex: 1, ItemIndex: 1, Kind: "tool_completion", Role: "assistant", Status: "completed", CompletionOf: "task", ToolName: "Bash", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	waitRestart(t, started, id)
}

func TestContextPendingFollowsTheReconnectWatcher(t *testing.T) {
	app, id, started, _ := seedPendingNativeWork(t)
	visible := func() bool { shown, _ := app.contextPending.shown(app, id); return shown }
	app.clearContextPending(id)
	waitfor.Until(t, "the watcher to offer the restart", visible)
	now := time.Now().UnixMilli()
	if _, err := app.store.AppendItem(store.Item{ID: "done", ThreadID: id, TurnIndex: 1, ItemIndex: 1, Kind: "tool_completion", Role: "assistant", Status: "completed", CompletionOf: "task", ToolName: "Bash", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	waitRestart(t, started, id)
	waitfor.Until(t, "the watcher to withdraw the offer", func() bool { return !visible() })
}

func TestContextAppliesBeforeImmediateSend(t *testing.T) {
	app := newTestAppWithStore(t)
	life := &sessionLiveness{}
	id, started := seedConfigReconcileThread(t, app, "thread-context-send", life)
	th, err := app.store.GetThread(id)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := app.buildSessionOptions(app.poolModels(), th)
	if err != nil {
		t.Fatal(err)
	}
	app.sessionManager().updateLaunchOpts(id, "cfg-token", opts)
	unlock, err := app.threadLocks().LockCtx(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	pref := contextpolicy.Preference{Compact: "tokens", Threshold: 150000}
	if _, err := app.setContextLocked(th, pref); err != nil {
		t.Fatal(err)
	}
	life.ActiveTurns.Store(1)
	if err := app.applyContextBeforeTurn(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if len(started) != 0 {
		t.Fatal("replaced a session during a steer")
	}
	life.ActiveTurns.Store(0)
	if err := app.applyContextBeforeTurn(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if len(started) != 1 {
		t.Fatal("first send did not replace session before dispatch")
	}
}

func TestContextChangeWhileStarting(t *testing.T) {
	app := newTestAppWithStore(t)
	th := testThread("context-starting")
	if err := app.store.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	opts, err := app.buildSessionOptions(app.poolModels(), th)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 1)
	app.setStartSessionFn(func(id string) error { started <- id; return nil })
	m := app.sessionManager()
	m.runtime.SetConfigReconnectQuietOverride(time.Nanosecond)
	m.runtime.SetConfigReconnectPollOverride(10 * time.Millisecond)
	spawn, leader := m.beginStart(th.ID)
	if !leader {
		t.Fatal("unexpected active start")
	}
	_, err = app.UpdateSettings(t.Context(), map[string]any{"contextPreferences": map[string]contextpolicy.Preference{th.Provider: {Compact: "percent", Threshold: 44}}})
	if err != nil {
		m.finishStart(th.ID, spawn)
		t.Fatal(err)
	}
	assertNoRestartWithin(t, started, 50*time.Millisecond, "start is pending")
	m.put(th.ID, session{Provider: th.Provider, Token: "old", LaunchOptions: opts})
	m.finishStart(th.ID, spawn)
	waitRestart(t, started, th.ID)
}
