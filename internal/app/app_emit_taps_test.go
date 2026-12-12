package app

import (
	"context"
	"testing"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"
)

// wakeTurnStarted emits the start of turn 2 of the mapping fixture's thread
// after recording that the turn took in only a loop's wake.
func wakeTurnStarted(a *App) func() {
	return func() {
		a.noteAgentTurnIntake(mappingThreadID, triage.SendDelivery{
			UserItemID: "user:2", TurnIndex: 2, Members: []string{"agent-wake:w1:2"},
		})
		a.emit(triage.TurnStartedChannel.With(triage.TurnStartedEvent{
			ThreadID: mappingThreadID, TurnID: "turn-2", TurnIndex: 2,
		}))
	}
}

// The mark a turn start leaves is written before the notification tap
// reads it: the start of a turn only wakes started does not withdraw the
// rest notification the thread's last turn presented, as a person's turn's
// start does.
func TestAWakesTurnStartIsMarkedBeforeItsNotificationIsMapped(t *testing.T) {
	t.Parallel()
	app, recorder := newNotificationMappingApp(t)
	sends := settled(t, app, recorder, turnCompleted(app, false), wakeTurnStarted(app))
	if len(sends) != 1 || sends[0].Retract {
		t.Fatalf("sends = %#v, want only the rest notification: a wake's turn's start withdraws nothing", sends)
	}
}

// Every tap has run by the time the event is published: a reader of the
// published frame finds what the taps recorded from it.
func TestTheEmitTapsRunBeforeTheEventIsPublished(t *testing.T) {
	t.Parallel()
	app, _ := newNotificationMappingApp(t)
	c := &app.mergedPRs
	c.waitingIdle.Store(true)
	var actedAtPublish, published bool
	app.setTestEmitHook(func(name string, _ any) {
		if name == string(eventchan.ProviderTurnCompleted) {
			c.mu.Lock()
			published, actedAtPublish = true, c.act
			c.mu.Unlock()
		}
	})
	app.emit(triage.TurnCompletedChannel.With(triage.TurnCompletedEvent{ThreadID: mappingThreadID, TurnID: "turn-1", CountsAsActivity: true}))
	if !published || !actedAtPublish {
		t.Fatalf("published = %v, cleanup woken at publish = %v; want the tap run first", published, actedAtPublish)
	}
}

// A top-level turn's end wakes the merged pull request cleanup only while
// a merged pull request waits for its threads to go idle.
func TestATurnsEndWakesTheMergedPRCleanupWaitingOnIt(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	c := &app.mergedPRs
	acted := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		act := c.act
		c.act = false
		return act
	}
	turnEnd := triage.TurnCompletedChannel.With(triage.TurnCompletedEvent{ThreadID: "t1", TurnID: "turn-1", CountsAsActivity: true})

	app.emit(turnEnd)
	if acted() {
		t.Fatal("a turn's end woke the cleanup with no merged pull request waiting")
	}
	c.waitingIdle.Store(true)
	app.emit(triage.TurnStartedChannel.With(triage.TurnStartedEvent{ThreadID: "t1", TurnID: "turn-2"}))
	if acted() {
		t.Fatal("a turn's start woke the cleanup")
	}
	app.emit(turnEnd)
	if !acted() {
		t.Fatal("a turn's end did not wake the cleanup a merged pull request waits on")
	}
}

// A tray delta that names a launch's completion ends the live tail of its
// output; one that names a launch still running leaves it.
func TestATrayDeltaThatEndsALaunchEndsItsTail(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	path := writeTaskOutput(t, t.TempDir(), "task-tray.output", "building\n")
	seedTaskOutputThread(t, app, "thread-tail-tray", "launch-tray", `{"task_id":"task-tray","output_file":"`+path+`"}`)
	t.Cleanup(app.closeBackgroundTaskTailer)
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	snap, err := app.WatchBackgroundTaskOutput(ctx, "thread-tail-tray", "launch-tray")
	if err != nil {
		t.Fatal(err)
	}
	key := backgroundTaskOutputCleanupKey(snap.WatchID)
	running := store.Item{ID: "launch-tray", ThreadID: "thread-tail-tray", Kind: "tool_call", Status: "running", IsBackground: true}

	app.emit(triage.BackgroundTrayChannel.With(triage.BackgroundTrayEvent{
		ThreadID: "thread-tail-tray", LaunchIDs: []string{"launch-tray"}, Rows: []store.Item{running},
	}))
	if !state.Bound(key) || app.backgroundTaskTailer().Watching() != 1 {
		t.Fatal("a tray delta of a running launch ended its tail")
	}
	app.emit(triage.BackgroundTrayChannel.With(triage.BackgroundTrayEvent{
		ThreadID: "thread-tail-tray", LaunchIDs: []string{"launch-tray"},
		Rows: []store.Item{running, {ID: "launch-tray:done", ThreadID: "thread-tail-tray", Kind: "tool_result", CompletionOf: "launch-tray"}},
	}))
	if state.Bound(key) || app.backgroundTaskTailer().Watching() != 0 {
		t.Fatal("the launch's completion did not end its tail")
	}
}
