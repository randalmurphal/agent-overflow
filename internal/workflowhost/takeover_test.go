package workflowhost

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/keyedlock"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
)

func TestFailedFinalizeStartClearsTakeoverTransition(t *testing.T) {
	runner := newTestRunner(t, nil, nil, nil)
	runner.takeovers["thread"] = workflowTakeover{itemID: "item", transitioning: true}
	launch, err := engine.FinalizeThread("thread")
	if err != nil {
		t.Fatal(err)
	}
	request := engine.RunRequest{
		Key:    engine.RunKey{ItemID: "item", PhaseID: "phase", Attempt: 2},
		Phase:  def.Phase{ID: "phase", Driver: def.DriverAgent, Shape: "fan-out"},
		Launch: launch,
	}
	if err := runner.Start(t.Context(), request, func() {}, func(engine.Outcome) {}); err == nil {
		t.Fatal("finalize start with unsupported shape succeeded")
	}
	runner.mu.Lock()
	takeover := runner.takeovers["thread"]
	runner.mu.Unlock()
	if takeover.itemID != "item" || takeover.transitioning {
		t.Fatalf("takeover after failed finalize start = %+v, want transition cleared", takeover)
	}
	if err := runner.RegisterTakeover(context.Background(), "item", "thread"); err != nil {
		t.Fatalf("steering re-registration after failed finalize start: %v", err)
	}
}

func TestSchemaRestartedTakeoverSessionIsOwnedByPreparation(t *testing.T) {
	const threadID = "schema-restarted-takeover"
	startCalls, stopCalls := 0, 0
	host := &fakeHost{
		startSessionTakingLock: func(_ context.Context, got string) error {
			startCalls++
			if got != threadID {
				t.Fatalf("start thread = %q, want %q", got, threadID)
			}
			return nil
		},
		stopSession: func(got string) error {
			stopCalls++
			if got != threadID {
				t.Fatalf("stop thread = %q, want %q", got, threadID)
			}
			return nil
		},
	}
	runner := newTestRunner(t, host, nil, nil)
	runner.takeovers[threadID] = workflowTakeover{itemID: "item", schemaAttached: false}

	restarted, err := runner.restartClaudeTakeoverWithSchema(t.Context(), threadID, json.RawMessage(`{"type":"object"}`))
	if err != nil || !restarted || startCalls != 1 {
		t.Fatalf("schema restart = restarted %v, starts %d, err %v", restarted, startCalls, err)
	}
	// The restart's own teardown of the schema-less session goes through the
	// same stopSession seam as every other runner stop.
	if stopCalls != 1 {
		t.Fatalf("schema restart stopped %d sessions, want the schema-less one", stopCalls)
	}
	prepared := preparedWorkflowAgentTurn{threadID: threadID, startedSession: restarted}
	_ = prepared.discard(runner, errors.New("later preparation failure"))
	if stopCalls != 2 {
		t.Fatalf("discard left stop count at %d, want 2 (restart teardown + discard)", stopCalls)
	}
	if schema := runner.schemaForThread(threadID); len(schema) != 0 {
		t.Fatalf("discard retained temporary schema: %s", schema)
	}
}

// TestConcurrentRegisterTakeoverWaitsForRollbackOnRestartFailure proves that
// the already-registered fast path runs INSIDE RunWithThreadLock: while Caller
// A has published r.takeovers[threadID] and is blocked inside a failing
// RestartSessionLocked, concurrent Caller B MUST wait for A to finish and roll
// back rather than hitting an unlocked fast path and returning false success.
func TestConcurrentRegisterTakeoverWaitsForRollbackOnRestartFailure(t *testing.T) {
	const (
		itemID   = "takeover-race-item"
		phaseID  = "work"
		threadID = "takeover-race-thread"
	)

	dataStore := newTestStore(t)
	project := testutil.EnsureProject(t, dataStore, t.TempDir())
	snapshotBytes, err := json.Marshal(engine.Snapshot{
		Workflow: def.Workflow{
			ID: "takeover-flow",
			Phases: []def.Phase{{
				ID:       phaseID,
				Driver:   def.DriverAgent,
				Shape:    def.ShapeSingle,
				Provider: string(provider.Claude),
			}},
		},
	})
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if err := dataStore.CreateWorkItem(store.WorkItem{
		ID:            itemID,
		ProjectID:     project.ID,
		Goal:          "test concurrent takeover",
		WorkflowID:    "takeover-flow",
		WorkflowScope: "shared",
		State:         string(engine.StateNeedsHuman),
		Reason:        string(engine.ReasonTakenOver),
		Source:        "manual",
		Snapshot:      snapshotBytes,
		CreatedAt:     1,
	}); err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}
	if err := dataStore.CreateWorkItemPhase(store.WorkItemPhase{
		ItemID:    itemID,
		PhaseID:   phaseID,
		Attempt:   1,
		ThreadID:  threadID,
		Status:    "running",
		StartedAt: 1,
	}); err != nil {
		t.Fatalf("CreateWorkItemPhase: %v", err)
	}

	locks := keyedlock.New()
	restartEntered := make(chan struct{})
	releaseRestart := make(chan struct{})
	var restartAttempts atomic.Int32

	host := &fakeHost{
		sessionActive: func(id string) bool { return id == threadID },
		runWithThreadLock: func(ctx context.Context, id string, fn func() error) error {
			unlock, err := locks.LockCtx(ctx, id)
			if err != nil {
				return err
			}
			defer unlock()
			return fn()
		},
		restartSessionLocked: func(_ context.Context, id string) error {
			if id != threadID {
				t.Fatalf("restart thread = %q, want %q", id, threadID)
			}
			attempt := restartAttempts.Add(1)
			if attempt == 1 {
				close(restartEntered)
				<-releaseRestart
				return errors.New("injected restart failure")
			}
			return nil
		},
	}

	runner := newTestRunner(t, host, dataStore, nil)

	// Caller A starts RegisterTakeover and pauses inside RestartSessionLocked
	// (after r.takeovers[threadID] has been published, before rollback).
	errACh := make(chan error, 1)
	go func() {
		errACh <- runner.RegisterTakeover(context.Background(), itemID, threadID)
	}()

	select {
	case <-restartEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("caller A never entered RestartSessionLocked")
	}

	// Caller B enters RegisterTakeover concurrently while Caller A is unresolved.
	errBCh := make(chan error, 1)
	go func() {
		errBCh <- runner.RegisterTakeover(context.Background(), itemID, threadID)
	}()

	// Caller B MUST block on RunWithThreadLock instead of returning false success.
	select {
	case err := <-errBCh:
		close(releaseRestart)
		t.Fatalf("caller B returned prematurely while caller A's restart was unresolved: err=%v", err)
	case <-time.After(100 * time.Millisecond):
	}

	// Let Caller A fail and roll back; Caller B must now acquire the lock,
	// observe the rolled-back state, and execute its own RestartSessionLocked.
	close(releaseRestart)

	select {
	case errA := <-errACh:
		if errA == nil {
			t.Fatal("caller A succeeded despite injected restart failure")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("caller A did not finish after release")
	}

	select {
	case errB := <-errBCh:
		if errB != nil {
			t.Fatalf("caller B failed after caller A rolled back: %v", errB)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("caller B did not finish after caller A rolled back")
	}

	if got := restartAttempts.Load(); got != 2 {
		t.Fatalf("RestartSessionLocked attempts = %d, want 2 (A failed+rolled back, B retried and succeeded)", got)
	}
}
