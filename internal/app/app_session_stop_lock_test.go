package app

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
)

func TestStopSessionSerializesWithSessionStart(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("createTestThread: %v", err)
	}

	// 1. StopSession must wait until an in-flight startSessionTakingLock releases
	// the per-thread action lock before taking/closing the session.
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	closeEntered := make(chan struct{}, 1)

	app.startSessionFn = func(id string) error {
		close(startEntered)
		<-releaseStart
		app.sessionManager().put(id, session{Provider: string(provider.Claude), Token: "tok-1"})
		return nil
	}
	app.closeProviderSessionFn = func(string) error {
		closeEntered <- struct{}{}
		return nil
	}

	startDone := make(chan error, 1)
	go func() {
		startDone <- app.startSessionTakingLock(context.Background(), thread.ID)
	}()
	<-startEntered

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- app.StopSession(thread.ID)
	}()

	select {
	case <-closeEntered:
		t.Fatal("StopSession entered teardown while startSessionTakingLock held the thread action lock")
	case <-time.After(80 * time.Millisecond):
	}

	close(releaseStart)
	if err := <-startDone; err != nil {
		t.Fatalf("startSessionTakingLock: %v", err)
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	select {
	case <-closeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("StopSession did not close the session after start finished")
	}
	if _, active := app.sessionManager().get(thread.ID); active {
		t.Fatal("session still registered after StopSession completed")
	}

	// 2. Conversely, startSessionTakingLock must wait while StopSession holds the
	// thread action lock inside teardown.
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: "tok-2"})
	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	secondStartEntered := make(chan struct{}, 1)

	app.closeProviderSessionFn = func(string) error {
		close(stopEntered)
		<-releaseStop
		return nil
	}
	app.startSessionFn = func(id string) error {
		secondStartEntered <- struct{}{}
		app.sessionManager().put(id, session{Provider: string(provider.Claude), Token: "tok-3"})
		return nil
	}

	go func() {
		stopDone <- app.StopSession(thread.ID)
	}()
	<-stopEntered

	go func() {
		startDone <- app.startSessionTakingLock(context.Background(), thread.ID)
	}()

	select {
	case <-secondStartEntered:
		t.Fatal("startSessionTakingLock started while StopSession held the thread action lock")
	case <-time.After(80 * time.Millisecond):
	}

	close(releaseStop)
	if err := <-stopDone; err != nil {
		t.Fatalf("second StopSession: %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("second startSessionTakingLock: %v", err)
	}
	if got, active := app.sessionManager().get(thread.ID); !active || got.Token != "tok-3" {
		t.Fatalf("post-race session = (%+v, %v), want tok-3 active", got, active)
	}
}

func TestWorkflowTakeoverRestartHoldsActionLockAcrossStopAndStart(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread := store.Thread{
		ID:            "workflow-takeover-lock-thread",
		ProjectID:     defaultTestProjectID,
		ProjectPath:   t.TempDir(),
		WorkspacePath: t.TempDir(),
		Title:         "takeover lock test",
		Provider:      string(provider.Claude),
		Model:         "claude-opus-4-7",
		Mode:          "workflow",
		CreatedAt:     1,
		UpdatedAt:     1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	phase := def.Phase{
		ID:       "review",
		Driver:   def.DriverAgent,
		Provider: string(provider.Claude),
	}
	snapshot, err := json.Marshal(engine.Snapshot{
		Workflow: def.Workflow{ID: "flow", Phases: []def.Phase{phase}},
	})
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	item := store.WorkItem{
		ID: "taken-over-lock-test", ProjectID: defaultTestProjectID, Goal: "goal",
		WorkflowID: "flow", WorkflowScope: "shared", Snapshot: snapshot,
		State: string(engine.StateNeedsHuman), Reason: string(engine.ReasonTakenOver),
		Source: "manual", CreatedAt: 1,
	}
	if err := app.store.CreateWorkItem(item); err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}
	if err := app.store.CreateWorkItemPhase(store.WorkItemPhase{
		ItemID: item.ID, PhaseID: phase.ID, Attempt: 1, ThreadID: thread.ID,
		Status: "running", StartedAt: 1,
	}); err != nil {
		t.Fatalf("CreateWorkItemPhase: %v", err)
	}

	runner := newWorkflowAppRunner(app, t.TempDir(), nil)
	app.workflowApplication().SetRunnerForTesting(runner)
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: "schema-attached"})

	var (
		mu             sync.Mutex
		order          []string
		stopEntered    = make(chan struct{})
		releaseStop    = make(chan struct{})
		rivalEntered   = make(chan struct{}, 1)
		restartApplied = false
	)
	record := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, event)
	}

	app.stopSessionFn = func(id string) error {
		record("takeover-stop")
		app.sessionManager().take(id)
		close(stopEntered)
		<-releaseStop
		return nil
	}
	app.startSessionFn = func(id string) error {
		record("takeover-start")
		restartApplied = true
		app.sessionManager().put(id, session{Provider: string(provider.Claude), Token: "schema-less"})
		return nil
	}
	app.closeProviderSessionFn = func(string) error {
		record("rival-stop")
		rivalEntered <- struct{}{}
		return nil
	}

	takeoverDone := make(chan error, 1)
	go func() {
		takeoverDone <- runner.RegisterTakeover(context.Background(), item.ID, thread.ID)
	}()
	<-stopEntered

	// A concurrent StopSession on the same thread must not interleave between
	// takeover's stop and start: the action lock is held across the whole restart.
	rivalDone := make(chan error, 1)
	go func() {
		rivalDone <- app.StopSession(thread.ID)
	}()

	select {
	case <-rivalEntered:
		t.Fatal("concurrent StopSession interleaved during takeover restart")
	case <-time.After(80 * time.Millisecond):
	}

	close(releaseStop)
	if err := <-takeoverDone; err != nil {
		t.Fatalf("RegisterTakeover: %v", err)
	}
	if err := <-rivalDone; err != nil {
		t.Fatalf("rival StopSession: %v", err)
	}
	if !restartApplied {
		t.Fatal("takeover restart never ran startSessionFn")
	}

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if len(gotOrder) != 3 || gotOrder[0] != "takeover-stop" || gotOrder[1] != "takeover-start" || gotOrder[2] != "rival-stop" {
		t.Fatalf("event order = %v, want [takeover-stop takeover-start rival-stop]", gotOrder)
	}

	// BeginTakeoverTransition (called by WorkflowResume / WorkflowCompleteTakeover
	// while holding the thread action lock) must restart without deadlocking even
	// when the takeover was not previously registered and a Claude session is live.
	runner.ClearTakeover(item.ID)
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: "live-again"})
	var lockedStops, lockedStarts int
	app.stopSessionFn = func(id string) error {
		lockedStops++
		app.sessionManager().take(id)
		return nil
	}
	app.startSessionFn = func(id string) error {
		lockedStarts++
		app.sessionManager().put(id, session{Provider: string(provider.Claude), Token: "restarted-under-lock"})
		return nil
	}

	unlock := app.threadLocks().Lock(thread.ID)
	transitionDone := make(chan error, 1)
	go func() {
		transitionDone <- runner.BeginTakeoverTransition(context.Background(), item.ID, thread.ID)
	}()
	select {
	case err := <-transitionDone:
		unlock()
		if err != nil {
			t.Fatalf("BeginTakeoverTransition under held action lock: %v", err)
		}
	case <-time.After(3 * time.Second):
		unlock()
		t.Fatal("BeginTakeoverTransition deadlocked while caller held thread action lock")
	}
	if lockedStops != 1 || lockedStarts != 1 {
		t.Fatalf("locked restart counts = (stops=%d, starts=%d), want (1, 1)", lockedStops, lockedStarts)
	}
}
