package engine

import (
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
)

func TestStartupCrashSweepStopsAndParksInterruptedAttempt(t *testing.T) {
	workflow := onePhaseWorkflow("crash", []string{"stack"}, []def.Route{{To: "done"}})
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, Config{}, map[string]def.Workflow{"crash": workflow}, []string{"project"}, func(database *store.Store) {
		item := testItem("crashed", "project", "crash", 0)
		if err := database.CreateWorkItem(item); err != nil {
			t.Fatal(err)
		}
		if err := database.UpdateWorkItemRunStart(item.ID, snapshot, "", "", "", 20); err != nil {
			t.Fatal(err)
		}
		if err := database.UpdateWorkItemState(item.ID, string(StateRunning), "", 0); err != nil {
			t.Fatal(err)
		}
		if err := database.CreateWorkItemPhase(store.WorkItemPhase{
			ItemID: item.ID, PhaseID: "work", Attempt: 1,
			InputEnvelope: json.RawMessage(`{}`), Status: "running", StartedAt: 21,
		}); err != nil {
			t.Fatal(err)
		}
	})
	requireItemState(t, h.store, "crashed", StateNeedsHuman, ReasonInterrupted)
	if h.runner.stopCount() != 1 {
		t.Fatalf("crash sweep stop count = %d, want 1", h.runner.stopCount())
	}
	if len(h.runner.started()) != 0 {
		t.Fatalf("crashed phase was auto-rerun: %+v", h.runner.started())
	}
	h.profiles.setCapacity("project", "stack", 1)
	if err := h.engine.StartItem(testItem("after-crash", "project", "crash", 1)); err != nil {
		t.Fatal(err)
	}
	starts := h.runner.started()
	if len(starts) != 1 || starts[0].Key.ItemID != "after-crash" {
		t.Fatalf("crash sweep left a phantom resource holder: %+v", starts)
	}
	phases, err := h.store.ListWorkItemPhases("crashed")
	if err != nil {
		t.Fatal(err)
	}
	if len(phases) != 1 || phases[0].Status != "parked" || phases[0].EndedAt == 0 {
		t.Fatalf("crash-swept phase = %+v", phases)
	}
}

func TestStartupCrashSweepPreservesPersistedAnswerAttempt(t *testing.T) {
	workflow := onePhaseWorkflow("answer-crash", nil, []def.Route{{To: "done"}})
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(PhaseInput{Vars: map[string]any{}, Feedback: &Feedback{Note: "persisted answer"}})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, Config{}, map[string]def.Workflow{"answer-crash": workflow}, []string{"project"}, func(database *store.Store) {
		item := testItem("answer-crash", "project", "answer-crash", 0)
		if err := database.CreateWorkItem(item); err != nil {
			t.Fatal(err)
		}
		if err := database.UpdateWorkItemRunStart(item.ID, snapshot, "", "", "", 20); err != nil {
			t.Fatal(err)
		}
		if err := database.UpdateWorkItemState(item.ID, string(StateRunning), "", 0); err != nil {
			t.Fatal(err)
		}
		if err := database.CreateWorkItemPhase(store.WorkItemPhase{
			ItemID: item.ID, PhaseID: "work", Attempt: 2, ThreadID: "question-thread",
			InputEnvelope: input, Status: "running", StartedAt: 21,
		}); err != nil {
			t.Fatal(err)
		}
	})
	requireItemState(t, h.store, "answer-crash", StateNeedsHuman, ReasonInterrupted)
	phases, err := h.store.ListWorkItemPhases("answer-crash")
	if err != nil {
		t.Fatal(err)
	}
	var persisted PhaseInput
	if len(phases) != 1 || phases[0].Status != "parked" || json.Unmarshal(phases[0].InputEnvelope, &persisted) != nil ||
		persisted.Feedback == nil || persisted.Feedback.Note != "persisted answer" {
		t.Fatalf("crash-swept answer phase = %+v, input=%+v", phases, persisted)
	}
}

// TestStartupRebuildRestoresPersistedPause pins that the kill switch survives
// a restart: the engine comes up paused, publishes that state, and holds every
// start until it is cleared.
func TestStartupRebuildRestoresPersistedPause(t *testing.T) {
	workflow := onePhaseWorkflow("paused", nil, []def.Route{{To: "done"}})
	h := newHarness(t, Config{Paused: true}, map[string]def.Workflow{"paused": workflow}, []string{"project"}, nil)
	if paused, err := h.engine.Paused(); err != nil || !paused {
		t.Fatalf("restored paused = %v err=%v, want true", paused, err)
	}
	if got := h.emitter.engineStateEvents(); len(got) != 1 || !got[0].Paused {
		t.Fatalf("rebuild engine state events = %+v, want one paused event", got)
	}
	if err := h.engine.StartItem(testItem("held", "project", "paused", 0)); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, "held", StateRunning, "")
	if got := len(h.runner.started()); got != 0 {
		t.Fatalf("restored pause started %d runners", got)
	}
}

// TestStartupRebuildParksRunningRowWithNoSnapshot covers the row shape a
// pre-rev-2 database produces after the direct-start migration turns an unstarted run
// into a parked one and any stale running row keeps no frozen workflow: it is
// unrunnable, so it parks with a typed reason instead of being resumed blind.
func TestStartupRebuildParksRunningRowWithNoSnapshot(t *testing.T) {
	workflow := onePhaseWorkflow("stale", nil, []def.Route{{To: "done"}})
	h := newHarness(t, Config{}, map[string]def.Workflow{"stale": workflow}, []string{"project"}, func(database *store.Store) {
		if err := database.CreateWorkItem(testItem("snapshotless", "project", "stale", 0)); err != nil {
			t.Fatal(err)
		}
	})
	requireItemState(t, h.store, "snapshotless", StateNeedsHuman, ReasonWiringError)
	if got := len(h.runner.started()); got != 0 {
		t.Fatalf("snapshotless row started: %+v", h.runner.started())
	}
	if got := h.emitter.errorEvents("snapshotless"); len(got) == 0 {
		t.Fatal("snapshotless rebuild failure did not emit workflow:error")
	}
}

func TestStartupRebuildCancelsItemsWhoseProjectWasDeleted(t *testing.T) {
	h := newHarness(t, Config{}, nil, []string{"project"}, func(database *store.Store) {
		orphan := testItem("orphan", "deleted-project", "missing", 0)
		if err := database.CreateWorkItem(orphan); err != nil {
			t.Fatal(err)
		}
	})
	requireItemState(t, h.store, "orphan", StateCancelled, ReasonInterrupted)
	if starts := h.runner.started(); len(starts) != 0 {
		t.Fatalf("orphan item started: %+v", starts)
	}
	events := h.emitter.stateEvents("orphan")
	if len(events) != 1 || events[0].From != StateRunning || events[0].To != StateCancelled || events[0].Reason != ReasonInterrupted {
		t.Fatalf("orphan cancellation events = %+v", events)
	}
	// Cancelled is terminal: a second cancel is refused by naming the state the
	// item is already in rather than by pretending it is parked.
	if err := h.engine.Cancel("orphan"); err == nil || !strings.Contains(err.Error(), "state is cancelled") {
		t.Fatalf("orphan accepted a second cancel: %v", err)
	}
}

func TestStartupIgnoresParkedSetupFailureUntilResume(t *testing.T) {
	workflow := onePhaseWorkflow("retry-setup", nil, []def.Route{{To: "done"}})
	h := newHarness(t, Config{}, map[string]def.Workflow{"retry-setup": workflow}, []string{"project"}, func(database *store.Store) {
		item := testItem("setup-failed", "project", "retry-setup", 0)
		item.State = string(StateNeedsHuman)
		item.Reason = string(ReasonSetupFailed)
		if err := database.CreateWorkItem(item); err != nil {
			t.Fatal(err)
		}
	})
	if err := h.engine.Resume("setup-failed", "", false); err != nil {
		t.Fatal(err)
	}
	starts := h.runner.started()
	if len(starts) != 1 || starts[0].Key.ItemID != "setup-failed" {
		t.Fatalf("setup retry starts = %+v", starts)
	}
	requireItemState(t, h.store, "setup-failed", StateRunning, "")
}

func TestStartupRebuildKeepsTakenOverItemParkedAndCompletable(t *testing.T) {
	workflow := onePhaseWorkflow("taken-over", nil, []def.Route{{To: "done"}})
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, Config{}, map[string]def.Workflow{"taken-over": workflow}, []string{"project"}, func(database *store.Store) {
		item := testItem("taken-over", "project", "taken-over", 0)
		item.Snapshot = snapshot
		item.State = string(StateNeedsHuman)
		item.Reason = string(ReasonTakenOver)
		item.StartedAt = 20
		item.EndedAt = 22
		if err := database.CreateWorkItem(item); err != nil {
			t.Fatal(err)
		}
		seedThread(t, database, "takeover-thread")
		if err := database.CreateWorkItemPhase(store.WorkItemPhase{
			ItemID: item.ID, PhaseID: "work", Attempt: 1, ThreadID: "takeover-thread",
			InputEnvelope: json.RawMessage(`{"vars":{}}`), Status: "parked", StartedAt: 21, EndedAt: 22,
		}); err != nil {
			t.Fatal(err)
		}
	})
	requireItemState(t, h.store, "taken-over", StateNeedsHuman, ReasonTakenOver)
	if len(h.runner.started()) != 0 || h.runner.stopCount() != 0 {
		t.Fatalf("startup touched taken-over item: starts=%+v stops=%d", h.runner.started(), h.runner.stopCount())
	}
	if err := h.engine.CompleteTakeover("taken-over"); err != nil {
		t.Fatal(err)
	}
	starts := h.runner.started()
	if len(starts) != 1 || !starts[0].Launch.FinalizesTakeover() || starts[0].Launch.ThreadID() != "takeover-thread" {
		t.Fatalf("rebuilt takeover finalize = %+v", starts)
	}
}

func TestStartupCompletesPersistedTeardownWindow(t *testing.T) {
	workflow := onePhaseWorkflow("window", nil, []def.Route{{Human: &def.HumanRoute{Approve: "done"}}})
	tests := []struct {
		name        string
		phaseStatus string
		trace       def.GateTrace
		wantState   State
		wantReason  Reason
	}{
		{"cancelled", "cancelled", def.GateTrace{}, StateCancelled, ReasonInterrupted},
		{"failed", "failed", def.GateTrace{}, StateFailed, ReasonCheckFailedGenuine},
		{"human gate", "parked", def.GateTrace{Decision: def.RouteDecision{Kind: def.DecisionHuman, RouteIndex: 0}}, StateNeedsHuman, ReasonGate},
		{"wiring error", "parked", def.GateTrace{Decision: def.RouteDecision{Kind: def.DecisionNoMatch, RouteIndex: -1}}, StateNeedsHuman, ReasonWiringError},
		{"loop limit exhausted", "parked", def.GateTrace{Decision: def.RouteDecision{Kind: def.DecisionRetriesExhausted, RouteIndex: -1}}, StateNeedsHuman, ReasonLoopLimitExhausted},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
			if err != nil {
				t.Fatal(err)
			}
			trace, err := json.Marshal(tc.trace)
			if err != nil {
				t.Fatal(err)
			}
			h := newHarness(t, Config{}, map[string]def.Workflow{"window": workflow}, []string{"project"}, func(database *store.Store) {
				item := testItem("window", "project", "window", 0)
				if err := database.CreateWorkItem(item); err != nil {
					t.Fatal(err)
				}
				if err := database.UpdateWorkItemRunStart(item.ID, snapshot, "", "", "", 20); err != nil {
					t.Fatal(err)
				}
				if err := database.UpdateWorkItemState(item.ID, string(StateRunning), "", 0); err != nil {
					t.Fatal(err)
				}
				if err := database.CreateWorkItemPhase(store.WorkItemPhase{
					ItemID: item.ID, PhaseID: "work", Attempt: 1, InputEnvelope: json.RawMessage(`{}`),
					OutputEnvelope: doneEnvelope(true), GateTrace: trace,
					Status: tc.phaseStatus, StartedAt: 21, EndedAt: 22,
				}); err != nil {
					t.Fatal(err)
				}
			})
			requireItemState(t, h.store, "window", tc.wantState, tc.wantReason)
			if h.runner.stopCount() != 0 {
				t.Fatalf("terminal teardown window called Stop %d times", h.runner.stopCount())
			}
		})
	}
}

func TestStartupContinuesPersistedHumanRejectDecision(t *testing.T) {
	workflow := humanWorkflow()
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	trace, err := json.Marshal(def.GateTrace{Decision: def.RouteDecision{
		Kind: def.DecisionLoop, RouteIndex: 0, Target: "build",
		LoopEdge: def.GateEdgeKey("review", 0), Max: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	intervention, err := json.Marshal(HumanIntervention{Decision: HumanReject, Note: "persisted note"})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, Config{}, map[string]def.Workflow{"human": workflow}, []string{"project"}, func(database *store.Store) {
		item := testItem("human-window", "project", "human", 0)
		item.State = string(StateNeedsHuman)
		item.Reason = string(ReasonGate)
		item.Snapshot = snapshot
		item.StartedAt = 20
		if err := database.CreateWorkItem(item); err != nil {
			t.Fatal(err)
		}
		if err := database.CreateWorkItemPhase(store.WorkItemPhase{
			ItemID: item.ID, PhaseID: "review", Attempt: 1,
			InputEnvelope: json.RawMessage(`{"vars":{}}`), OutputEnvelope: doneEnvelope(true),
			GateTrace: trace, Intervention: intervention,
			Status: "completed", StartedAt: 21, EndedAt: 22,
		}); err != nil {
			t.Fatal(err)
		}
	})
	starts := h.runner.started()
	if len(starts) != 1 || starts[0].Key.PhaseID != "build" || starts[0].Feedback == nil || starts[0].Feedback.Note != "persisted note" {
		t.Fatalf("recovered human decision starts = %+v", starts)
	}
	requireItemState(t, h.store, "human-window", StateRunning, "")
}

func TestPendingPersistedHumanDecisionsShareProviderCapacity(t *testing.T) {
	workflow := humanWorkflow()
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	trace, err := json.Marshal(def.GateTrace{Decision: def.RouteDecision{
		Kind: def.DecisionLoop, RouteIndex: 0, Target: "build",
		LoopEdge: def.GateEdgeKey("review", 0), Max: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	intervention := json.RawMessage(`{"decision":"reject","note":"retry"}`)
	h := newHarnessWith(t, harnessOptions{
		workflows:  map[string]def.Workflow{"human": workflow},
		projectIDs: []string{"project"},
		capacities: map[string]map[string]int{"project": {ProviderResource(testProvider): 1}},
		beforeStart: func(database *store.Store) {
			for position, id := range []string{"first", "second"} {
				item := testItem(id, "project", "human", position)
				item.State, item.Reason, item.Snapshot = string(StateNeedsHuman), string(ReasonGate), snapshot
				if err := database.CreateWorkItemPhase(store.WorkItemPhase{
					ItemID: id, PhaseID: "review", Attempt: 1,
					InputEnvelope: json.RawMessage(`{"vars":{}}`), OutputEnvelope: doneEnvelope(true),
					GateTrace: trace, Intervention: intervention,
					Status: "completed", StartedAt: int64(20 + position), EndedAt: int64(30 + position),
				}); err != nil {
					t.Fatal(err)
				}
				if err := database.CreateWorkItem(item); err != nil {
					t.Fatal(err)
				}
			}
		},
	})
	starts := h.runner.started()
	if len(starts) != 1 || starts[0].Key.ItemID != "first" {
		t.Fatalf("initial recovered starts = %+v, want only the first within provider capacity", starts)
	}
	// The second recovered decision is running with its phase held, not parked.
	requireItemState(t, h.store, "second", StateRunning, "")
	h.runner.complete(t, "first", Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	starts = h.runner.started()
	if len(starts) != 2 || starts[1].Key.ItemID != "second" || starts[1].Key.PhaseID != "build" {
		t.Fatalf("freed capacity did not release the held decision: %+v", starts)
	}
}

func TestMalformedRecoveredDecisionDoesNotBlockOtherItems(t *testing.T) {
	workflow := onePhaseWorkflow("recover", nil, []def.Route{{To: "done"}})
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, Config{}, map[string]def.Workflow{"recover": workflow}, []string{"project"}, func(database *store.Store) {
		broken := testItem("broken", "project", "recover", 0)
		if err := database.CreateWorkItem(broken); err != nil {
			t.Fatal(err)
		}
		if err := database.UpdateWorkItemRunStart(broken.ID, snapshot, "", "", "", 20); err != nil {
			t.Fatal(err)
		}
		if err := database.UpdateWorkItemState(broken.ID, string(StateRunning), "", 0); err != nil {
			t.Fatal(err)
		}
		if err := database.CreateWorkItemPhase(store.WorkItemPhase{
			ItemID: broken.ID, PhaseID: "work", Attempt: 1,
			InputEnvelope: json.RawMessage(`{"vars":{}}`), OutputEnvelope: doneEnvelope(true),
			GateTrace: json.RawMessage(`{"predicates":[],"decision":{"kind":"bogus","routeIndex":0}}`),
			Status:    "completed", StartedAt: 21, EndedAt: 22,
		}); err != nil {
			t.Fatal(err)
		}
		healthy := testItem("healthy", "project", "recover", 1)
		healthy.State = string(StateNeedsHuman)
		healthy.Reason = string(ReasonSetupFailed)
		if err := database.CreateWorkItem(healthy); err != nil {
			t.Fatal(err)
		}
	})
	requireItemState(t, h.store, "broken", StateNeedsHuman, ReasonWiringError)
	if starts := h.runner.started(); len(starts) != 0 {
		t.Fatalf("rebuild started a phase: %+v", starts)
	}
	// The unrelated item is untouched and still resumable after the broken one
	// failed to recover.
	if err := h.engine.Resume("healthy", "", false); err != nil {
		t.Fatal(err)
	}
	starts := h.runner.started()
	if len(starts) != 1 || starts[0].Key.ItemID != "healthy" {
		t.Fatalf("unrelated item did not continue: %+v", starts)
	}
}

// TestCrashSweepTeardownFailureDoesNotAbortRebuild pins C11-a: a teardown error
// while crash-sweeping one item is emitted via emitError and isolated to that
// item so rebuild finishes sweeping remaining items and startup succeeds.
func TestCrashSweepTeardownFailureDoesNotAbortRebuild(t *testing.T) {
	workflow := onePhaseWorkflow("crash-isolate", nil, []def.Route{{To: "done"}})
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	seedCrashed := func(database *store.Store, id string, pos int) {
		item := testItem(id, "project", "crash-isolate", pos)
		if err := database.CreateWorkItem(item); err != nil {
			t.Fatal(err)
		}
		if err := database.UpdateWorkItemRunStart(item.ID, snapshot, "", "", "", 20); err != nil {
			t.Fatal(err)
		}
		if err := database.UpdateWorkItemState(item.ID, string(StateRunning), "", 0); err != nil {
			t.Fatal(err)
		}
		if err := database.CreateWorkItemPhase(store.WorkItemPhase{
			ItemID: item.ID, PhaseID: "work", Attempt: 1,
			InputEnvelope: json.RawMessage(`{}`), Status: "running", StartedAt: 21,
		}); err != nil {
			t.Fatal(err)
		}
	}

	h := newHarnessWith(t, harnessOptions{
		workflows:  map[string]def.Workflow{"crash-isolate": workflow},
		projectIDs: []string{"project"},
		beforeStart: func(database *store.Store) {
			seedCrashed(database, "failing-crash", 0)
			seedCrashed(database, "sibling-crash", 1)
		},
		beforeStartRunner: func(runner *fakeRunner) {
			runner.stopErrs[runMapKey(RunKey{ItemID: "failing-crash", PhaseID: "work", Attempt: 1})] = errors.New("runner stop failed")
		},
	})

	// Rebuild emitted the per-item crash sweep error instead of failing Start.
	errs := h.emitter.errorEvents("failing-crash")
	if len(errs) == 0 || errs[0].detail == nil || !strings.Contains(errs[0].detail.Error(), "crash sweep item") {
		t.Fatalf("expected crash sweep error emitted for failing-crash, got %+v", errs)
	}
	// Sibling crashed item was still swept and parked.
	requireItemState(t, h.store, "sibling-crash", StateNeedsHuman, ReasonInterrupted)
	// Engine remains healthy and can start new runs.
	if err := h.engine.StartItem(testItem("fresh-after-rebuild", "project", "crash-isolate", 2)); err != nil {
		t.Fatalf("StartItem after isolated crash-sweep failure: %v", err)
	}
	starts := h.runner.started()
	if len(starts) != 1 || starts[0].Key.ItemID != "fresh-after-rebuild" {
		t.Fatalf("started runs = %+v, want [fresh-after-rebuild]", starts)
	}
}

type failListPhasesOnce struct {
	persistence
	targetID string
	failed   atomic.Bool
}

func (f *failListPhasesOnce) ListWorkItemPhases(itemID string) ([]store.WorkItemPhase, error) {
	if itemID == f.targetID && f.failed.CompareAndSwap(false, true) {
		return nil, errors.New("injected list phases error")
	}
	return f.persistence.ListWorkItemPhases(itemID)
}

// TestListWorkItemPhasesFailureDuringRebuildParksItemAndLeavesItResumable pins
// Must-Fix #6: if ListWorkItemPhases fails during startup rebuild, the item is
// NOT left registered in e.items as a permanently-unresumable half-built entry;
// it is parked as NeedsHuman/Interrupted, sibling recovery still completes, and
// Resume succeeds once the read error clears.
func TestListWorkItemPhasesFailureDuringRebuildParksItemAndLeavesItResumable(t *testing.T) {
	workflow := onePhaseWorkflow("phase-read-fail", nil, []def.Route{{To: "done"}})
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	seedRunning := func(database *store.Store, id string, pos int) {
		item := testItem(id, "project", "phase-read-fail", pos)
		if err := database.CreateWorkItem(item); err != nil {
			t.Fatal(err)
		}
		if err := database.UpdateWorkItemRunStart(item.ID, snapshot, "", "", "", 20); err != nil {
			t.Fatal(err)
		}
		if err := database.UpdateWorkItemState(item.ID, string(StateRunning), "", 0); err != nil {
			t.Fatal(err)
		}
		if err := database.CreateWorkItemPhase(store.WorkItemPhase{
			ItemID: item.ID, PhaseID: "work", Attempt: 1,
			InputEnvelope: json.RawMessage(`{"vars":{}}`), Status: "running", StartedAt: 21,
		}); err != nil {
			t.Fatal(err)
		}
	}

	wrapper := &failListPhasesOnce{targetID: "bad-phases"}
	h := newHarnessWith(t, harnessOptions{
		workflows:  map[string]def.Workflow{"phase-read-fail": workflow},
		projectIDs: []string{"project"},
		beforeStart: func(database *store.Store) {
			seedRunning(database, "bad-phases", 0)
			seedRunning(database, "sibling", 1)
		},
		wrapStore: func(handle persistence) persistence {
			wrapper.persistence = handle
			return wrapper
		},
	})

	// Error was emitted for bad-phases without aborting Start.
	errs := h.emitter.errorEvents("bad-phases")
	if len(errs) == 0 || errs[0].detail == nil || !strings.Contains(errs[0].detail.Error(), "list phases") {
		t.Fatalf("expected list phases error emitted for bad-phases, got %+v", errs)
	}
	// Both bad-phases and its sibling were parked cleanly.
	requireItemState(t, h.store, "sibling", StateNeedsHuman, ReasonInterrupted)
	requireItemState(t, h.store, "bad-phases", StateNeedsHuman, ReasonInterrupted)

	// Once the read error clears, bad-phases is NOT stuck in e.items and can be Resumed.
	if err := h.engine.Resume("bad-phases", "", false); err != nil {
		t.Fatalf("Resume(bad-phases) failed: %v", err)
	}
	starts := h.runner.started()
	if len(starts) != 1 || starts[0].Key.ItemID != "bad-phases" {
		t.Fatalf("resumed starts = %+v, want [bad-phases]", starts)
	}
	requireItemState(t, h.store, "bad-phases", StateRunning, "")
}

// TestFanOutListWorkItemPhasesFailureDuringRebuildRecoversOnBareResume pins
// Must-Fix #1: when ListWorkItemPhases fails transiently during rebuild on a
// fan-out run with a running agent unit, rebuild parks the item cleanly
// without disrupting sibling recovery, and bare Resume sweeps the dead
// running unit + unswept attempt and relaunches it once reads succeed.
func TestFanOutListWorkItemPhasesFailureDuringRebuildRecoversOnBareResume(t *testing.T) {
	workflow := fanOutWorkflow("fanout-phase-read-fail", 2)
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	siblingWorkflow := onePhaseWorkflow("fanout-sibling", nil, []def.Route{{To: "done"}})
	siblingSnapshot, err := json.Marshal(Snapshot{Workflow: siblingWorkflow})
	if err != nil {
		t.Fatal(err)
	}

	wrapper := &failListPhasesOnce{targetID: "bad-fanout"}
	h := newHarnessWith(t, harnessOptions{
		workflows: map[string]def.Workflow{
			"fanout-phase-read-fail": workflow,
			"fanout-sibling":         siblingWorkflow,
		},
		projectIDs: []string{"project"},
		beforeStart: func(database *store.Store) {
			fanItem := testItem("bad-fanout", "project", "fanout-phase-read-fail", 0)
			if err := database.CreateWorkItem(fanItem); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateWorkItemRunStart(fanItem.ID, snapshot, "", "", "", 20); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateWorkItemState(fanItem.ID, string(StateRunning), "", 0); err != nil {
				t.Fatal(err)
			}
			if err := database.CreateWorkItemPhase(store.WorkItemPhase{
				ItemID: fanItem.ID, PhaseID: "work", Attempt: 1,
				InputEnvelope: json.RawMessage(`{"vars":{}}`), Status: "running", StartedAt: 21,
			}); err != nil {
				t.Fatal(err)
			}
			if err := database.CreateWorkItemUnits([]store.WorkItemUnit{
				{
					ItemID: fanItem.ID, PhaseID: "work", Attempt: 1, UnitID: "work-unit-0",
					UnitIndex: 0, Kind: store.WorkItemUnitKindUnit, Provider: testProvider,
					Status: store.WorkItemUnitDone, UnitAttempt: 1,
					Envelope: doneEnvelope(true), StartedAt: 22, EndedAt: 23,
				},
				{
					ItemID: fanItem.ID, PhaseID: "work", Attempt: 1, UnitID: "work-unit-1",
					UnitIndex: 1, Kind: store.WorkItemUnitKindUnit, Provider: testProvider,
					Status: store.WorkItemUnitRunning, UnitAttempt: 1, StartedAt: 22,
				},
				{
					ItemID: fanItem.ID, PhaseID: "work", Attempt: 1, UnitID: "work-join",
					UnitIndex: 2, Kind: store.WorkItemUnitKindJoin, Provider: testProvider,
					Status: store.WorkItemUnitPending, UnitAttempt: 1,
				},
			}); err != nil {
				t.Fatal(err)
			}

			// Sibling running item must still crash-sweep cleanly despite bad-fanout's read error.
			sib := testItem("sibling-ok", "project", "fanout-sibling", 1)
			if err := database.CreateWorkItem(sib); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateWorkItemRunStart(sib.ID, siblingSnapshot, "", "", "", 20); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateWorkItemState(sib.ID, string(StateRunning), "", 0); err != nil {
				t.Fatal(err)
			}
			if err := database.CreateWorkItemPhase(store.WorkItemPhase{
				ItemID: sib.ID, PhaseID: "work", Attempt: 1,
				InputEnvelope: json.RawMessage(`{"vars":{}}`), Status: "running", StartedAt: 21,
			}); err != nil {
				t.Fatal(err)
			}
		},
		wrapStore: func(handle persistence) persistence {
			wrapper.persistence = handle
			return wrapper
		},
	})

	errs := h.emitter.errorEvents("bad-fanout")
	if len(errs) == 0 || errs[0].detail == nil || !strings.Contains(errs[0].detail.Error(), "list phases") {
		t.Fatalf("expected list phases error emitted for bad-fanout, got %+v", errs)
	}
	requireItemState(t, h.store, "sibling-ok", StateNeedsHuman, ReasonInterrupted)
	requireItemState(t, h.store, "bad-fanout", StateNeedsHuman, ReasonInterrupted)

	// Bare Resume must finish the deferred crash sweep on work-unit-1, preserve
	// done work-unit-0, reopen the fan-out attempt, and relaunch work-unit-1.
	if err := h.engine.Resume("bad-fanout", "", false); err != nil {
		t.Fatalf("bare Resume(bad-fanout) failed: %v", err)
	}
	requireItemState(t, h.store, "bad-fanout", StateRunning, "")
	starts := h.runner.started()
	if len(starts) != 1 || starts[0].Key.ItemID != "bad-fanout" || starts[0].Key.UnitID != "work-unit-1" {
		t.Fatalf("resumed fan-out starts = %+v, want only [bad-fanout/work-unit-1]", starts)
	}
	h.requireUnitStatuses(t, "bad-fanout", "work", 1, map[string]string{
		"work-unit-0": store.WorkItemUnitDone,
		"work-unit-1": store.WorkItemUnitRunning,
		"work-join":   store.WorkItemUnitPending,
	})
}

// TestListWorkItemPhasesFailureNamedResumeSweepsStaleRunningAttempt pins
// Must-Fix #4 (named Resume): after startup ListWorkItemPhases fails and parks
// an item with an unswept running attempt, named Resume(phaseID) sweeps the
// stale running attempt to parked before starting the new phase, so a later
// park + bare Resume selects the new attempt rather than the stale old one.
func TestListWorkItemPhasesFailureNamedResumeSweepsStaleRunningAttempt(t *testing.T) {
	workflow := def.Workflow{
		ID: "two-phase-named-resume",
		Phases: []def.Phase{
			agentPhase("build", nil, []def.Route{{To: "review"}}),
			agentPhase("review", nil, []def.Route{{To: "done"}}),
		},
	}
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}

	wrapper := &failListPhasesOnce{targetID: "bad-named"}
	h := newHarnessWith(t, harnessOptions{
		workflows:  map[string]def.Workflow{"two-phase-named-resume": workflow},
		projectIDs: []string{"project"},
		beforeStart: func(database *store.Store) {
			item := testItem("bad-named", "project", "two-phase-named-resume", 0)
			if err := database.CreateWorkItem(item); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateWorkItemRunStart(item.ID, snapshot, "", "", "", 20); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateWorkItemState(item.ID, string(StateRunning), "", 0); err != nil {
				t.Fatal(err)
			}
			if err := database.CreateWorkItemPhase(store.WorkItemPhase{
				ItemID: item.ID, PhaseID: "build", Attempt: 1,
				InputEnvelope: json.RawMessage(`{"vars":{}}`), Status: "running", StartedAt: 21,
			}); err != nil {
				t.Fatal(err)
			}
		},
		wrapStore: func(handle persistence) persistence {
			wrapper.persistence = handle
			return wrapper
		},
	})
	requireItemState(t, h.store, "bad-named", StateNeedsHuman, ReasonInterrupted)

	// Named Resume onto "review" must sweep stale "build"/1 to parked first.
	if err := h.engine.Resume("bad-named", "review", false); err != nil {
		t.Fatalf("named Resume(review): %v", err)
	}
	starts := h.runner.started()
	if len(starts) != 1 || starts[0].Key.PhaseID != "review" || starts[0].Key.Attempt != 1 {
		t.Fatalf("starts after named Resume = %+v, want [review/1]", starts)
	}
	phases, err := h.store.ListWorkItemPhases("bad-named")
	if err != nil {
		t.Fatal(err)
	}
	if buildRow, ok := phaseAttempt(phases, "build", 1); !ok || buildRow.Status != "parked" {
		t.Fatalf("stale build/1 row after named Resume = %+v (ok=%v), want status=parked", buildRow, ok)
	}

	// Park review/1 and run bare Resume -> must select review, NOT stale build/1.
	h.runner.complete(t, "bad-named", Outcome{Kind: OutcomeStopped})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, "bad-named", StateNeedsHuman, ReasonInterrupted)

	if err := h.engine.Resume("bad-named", "", false); err != nil {
		t.Fatalf("bare Resume after review park: %v", err)
	}
	starts = h.runner.started()
	if len(starts) != 2 || starts[1].Key.PhaseID != "review" || starts[1].Key.Attempt != 2 {
		t.Fatalf("bare Resume after named Resume started %+v, want review/2", starts)
	}
}

// TestListWorkItemPhasesFailureCancelSweepsRunningAttemptAndUnits pins
// Must-Fix #4 (Cancel): cancelling an item parked after a startup
// ListWorkItemPhases failure sweeps its stale running attempt to cancelled and
// fails its stale running units instead of leaving them recorded as running.
func TestListWorkItemPhasesFailureCancelSweepsRunningAttemptAndUnits(t *testing.T) {
	workflow := fanOutWorkflow("fanout-cancel-sweep", 2)
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}

	wrapper := &failListPhasesOnce{targetID: "bad-cancel"}
	h := newHarnessWith(t, harnessOptions{
		workflows:  map[string]def.Workflow{"fanout-cancel-sweep": workflow},
		projectIDs: []string{"project"},
		beforeStart: func(database *store.Store) {
			item := testItem("bad-cancel", "project", "fanout-cancel-sweep", 0)
			if err := database.CreateWorkItem(item); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateWorkItemRunStart(item.ID, snapshot, "", "", "", 20); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateWorkItemState(item.ID, string(StateRunning), "", 0); err != nil {
				t.Fatal(err)
			}
			if err := database.CreateWorkItemPhase(store.WorkItemPhase{
				ItemID: item.ID, PhaseID: "work", Attempt: 1,
				InputEnvelope: json.RawMessage(`{"vars":{}}`), Status: "running", StartedAt: 21,
			}); err != nil {
				t.Fatal(err)
			}
			if err := database.CreateWorkItemUnits([]store.WorkItemUnit{
				{
					ItemID: item.ID, PhaseID: "work", Attempt: 1, UnitID: "work-unit-0",
					UnitIndex: 0, Kind: store.WorkItemUnitKindUnit, Provider: testProvider,
					Status: store.WorkItemUnitDone, UnitAttempt: 1,
					Envelope: doneEnvelope(true), StartedAt: 22, EndedAt: 23,
				},
				{
					ItemID: item.ID, PhaseID: "work", Attempt: 1, UnitID: "work-unit-1",
					UnitIndex: 1, Kind: store.WorkItemUnitKindUnit, Provider: testProvider,
					Status: store.WorkItemUnitRunning, UnitAttempt: 1, StartedAt: 22,
				},
				{
					ItemID: item.ID, PhaseID: "work", Attempt: 1, UnitID: "work-join",
					UnitIndex: 2, Kind: store.WorkItemUnitKindJoin, Provider: testProvider,
					Status: store.WorkItemUnitPending, UnitAttempt: 1,
				},
			}); err != nil {
				t.Fatal(err)
			}
		},
		wrapStore: func(handle persistence) persistence {
			wrapper.persistence = handle
			return wrapper
		},
	})
	requireItemState(t, h.store, "bad-cancel", StateNeedsHuman, ReasonInterrupted)

	if err := h.engine.Cancel("bad-cancel"); err != nil {
		t.Fatalf("Cancel(bad-cancel): %v", err)
	}
	requireItemState(t, h.store, "bad-cancel", StateCancelled, ReasonInterrupted)

	phases, err := h.store.ListWorkItemPhases("bad-cancel")
	if err != nil {
		t.Fatal(err)
	}
	if len(phases) != 1 || phases[0].Status != "cancelled" {
		t.Fatalf("phases after Cancel = %+v, want status=cancelled", phases)
	}
	h.requireUnitStatuses(t, "bad-cancel", "work", 1, map[string]string{
		"work-unit-0": store.WorkItemUnitDone,
		"work-unit-1": store.WorkItemUnitFailed,
		"work-join":   store.WorkItemUnitPending,
	})
}

// TestListWorkItemPhasesFailureBareResumeReusesDurableTerminalDecision pins
// Must-Fix #5: when a phase already persisted a durable terminal done envelope
// (with or without its persisted gate decision) before a transient startup
// ListWorkItemPhases failure parked the item, bare Resume replays terminal
// recovery and advances to the next phase instead of re-executing the finished
// phase.
func TestListWorkItemPhasesFailureBareResumeReusesDurableTerminalDecision(t *testing.T) {
	workflow := def.Workflow{
		ID: "two-phase-terminal-recover",
		Phases: []def.Phase{
			agentPhase("build", nil, []def.Route{{To: "review"}}),
			agentPhase("review", nil, []def.Route{{To: "done"}}),
		},
	}
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	advanceTrace, err := json.Marshal(def.GateTrace{
		Decision: def.RouteDecision{Kind: def.DecisionAdvance, RouteIndex: 0, Target: "review"},
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		status    string
		gateTrace json.RawMessage
		endedAt   int64
	}{
		{name: "completed_with_gate_trace", status: "completed", gateTrace: advanceTrace, endedAt: 22},
		{name: "running_with_done_envelope", status: "running", gateTrace: nil, endedAt: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			itemID := "bad-terminal-" + tc.name
			wrapper := &failListPhasesOnce{targetID: itemID}
			h := newHarnessWith(t, harnessOptions{
				workflows:  map[string]def.Workflow{"two-phase-terminal-recover": workflow},
				projectIDs: []string{"project"},
				beforeStart: func(database *store.Store) {
					item := testItem(itemID, "project", "two-phase-terminal-recover", 0)
					if err := database.CreateWorkItem(item); err != nil {
						t.Fatal(err)
					}
					if err := database.UpdateWorkItemRunStart(item.ID, snapshot, "", "", "", 20); err != nil {
						t.Fatal(err)
					}
					if err := database.UpdateWorkItemState(item.ID, string(StateRunning), "", 0); err != nil {
						t.Fatal(err)
					}
					if err := database.CreateWorkItemPhase(store.WorkItemPhase{
						ItemID: item.ID, PhaseID: "build", Attempt: 1,
						InputEnvelope: json.RawMessage(`{"vars":{}}`), OutputEnvelope: doneEnvelope(true),
						GateTrace: tc.gateTrace, Status: tc.status, StartedAt: 21, EndedAt: tc.endedAt,
					}); err != nil {
						t.Fatal(err)
					}
				},
				wrapStore: func(handle persistence) persistence {
					wrapper.persistence = handle
					return wrapper
				},
			})
			requireItemState(t, h.store, itemID, StateNeedsHuman, ReasonInterrupted)

			if err := h.engine.Resume(itemID, "", false); err != nil {
				t.Fatalf("bare Resume(%s): %v", itemID, err)
			}
			requireItemState(t, h.store, itemID, StateRunning, "")
			starts := h.runner.started()
			if len(starts) != 1 || starts[0].Key.PhaseID != "review" || starts[0].Key.Attempt != 1 {
				t.Fatalf("bare Resume started %+v, want direct advance to [review/1] without re-running build", starts)
			}
		})
	}
}

// TestListWorkItemPhasesFailureNamedResumeRetiresLiveCallChild pins Must-Fix #2
// and #3: named Resume (enterPhaseFresh) abandoning a fan-out attempt must
// retire both its running call units and its live child runs — whether the
// attempt is still unswept "running" or was already marked "parked" by a prior
// restoreFanOut / RetryFailedUnits call.
func TestListWorkItemPhasesFailureNamedResumeRetiresLiveCallChild(t *testing.T) {
	childWf := childWorkflow("child-wf")
	parentWf := def.Workflow{
		ID: "parent-call-fanout",
		Phases: []def.Phase{
			callUnitFanOutPhase("wave", "child-wf", 1, []def.Route{{To: "review"}}),
			agentPhase("review", nil, []def.Route{{To: "done"}}),
		},
	}
	parentSnap, err := json.Marshal(Snapshot{Workflow: parentWf})
	if err != nil {
		t.Fatal(err)
	}
	childSnap, err := json.Marshal(Snapshot{Workflow: childWf})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name               string
		runRetryFailedUnit bool
		cancelInstead      bool
	}{
		{name: "unswept_running_attempt", runRetryFailedUnit: false},
		{name: "already_parked_by_retry_failed_units", runRetryFailedUnit: true},
		{name: "cancel_after_retry_failed_units_parks_attempt", runRetryFailedUnit: true, cancelInstead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapper := &failListPhasesOnce{targetID: "bad-parent"}
			h := newHarnessWith(t, harnessOptions{
				workflows: map[string]def.Workflow{
					"parent-call-fanout": parentWf,
					"child-wf":           childWf,
				},
				projectIDs: []string{"project"},
				beforeStart: func(database *store.Store) {
					parent := testItem("bad-parent", "project", "parent-call-fanout", 0)
					if err := database.CreateWorkItem(parent); err != nil {
						t.Fatal(err)
					}
					if err := database.UpdateWorkItemRunStart(parent.ID, parentSnap, "", "", "", 20); err != nil {
						t.Fatal(err)
					}
					if err := database.UpdateWorkItemState(parent.ID, string(StateRunning), "", 0); err != nil {
						t.Fatal(err)
					}
					if err := database.CreateWorkItemPhase(store.WorkItemPhase{
						ItemID: parent.ID, PhaseID: "wave", Attempt: 1,
						InputEnvelope: json.RawMessage(`{"vars":{}}`), Status: "running", StartedAt: 21,
					}); err != nil {
						t.Fatal(err)
					}
					if err := database.CreateWorkItemUnits([]store.WorkItemUnit{
						{
							ItemID: parent.ID, PhaseID: "wave", Attempt: 1, UnitID: "wave-unit-0",
							UnitIndex: 0, Kind: store.WorkItemUnitKindUnit,
							Status: store.WorkItemUnitRunning, UnitAttempt: 1, StartedAt: 22,
						},
						{
							ItemID: parent.ID, PhaseID: "wave", Attempt: 1, UnitID: "wave-join",
							UnitIndex: 1, Kind: store.WorkItemUnitKindJoin, Provider: testProvider,
							Status: store.WorkItemUnitPending, UnitAttempt: 1,
						},
					}); err != nil {
						t.Fatal(err)
					}

					// Live child run owned by wave/1/wave-unit-0.
					child := testItem("live-call-child", "project", "child-wf", 1)
					child.ParentItemID = parent.ID
					child.ParentPhaseID = "wave"
					child.ParentAttempt = 1
					child.ParentUnitID = "wave-unit-0"
					child.CallDepth = 1
					if err := database.CreateWorkItem(child); err != nil {
						t.Fatal(err)
					}
					if err := database.UpdateWorkItemRunStart(child.ID, childSnap, "", "", "", 22); err != nil {
						t.Fatal(err)
					}
					if err := database.UpdateWorkItemState(child.ID, string(StateRunning), "", 0); err != nil {
						t.Fatal(err)
					}
					if err := database.CreateWorkItemPhase(store.WorkItemPhase{
						ItemID: child.ID, PhaseID: "work", Attempt: 1,
						InputEnvelope: json.RawMessage(`{"vars":{}}`), Status: "running", StartedAt: 23,
					}); err != nil {
						t.Fatal(err)
					}
				},
				wrapStore: func(handle persistence) persistence {
					wrapper.persistence = handle
					return wrapper
				},
			})
			requireItemState(t, h.store, "bad-parent", StateNeedsHuman, ReasonInterrupted)
			requireItemState(t, h.store, "live-call-child", StateNeedsHuman, ReasonInterrupted)

			if tc.runRetryFailedUnit {
				// RetryFailedUnits calls restoreFanOut, which marks wave/1 "parked"
				// while retaining wave-unit-0 and live-call-child, then refuses
				// because no unit is failed.
				if err := h.engine.RetryFailedUnits("bad-parent", ""); err == nil || !strings.Contains(err.Error(), "no unit") {
					t.Fatalf("RetryFailedUnits err = %v, want no-failed-unit refusal", err)
				}
				phases, err := h.store.ListWorkItemPhases("bad-parent")
				if err != nil {
					t.Fatal(err)
				}
				if waveRow, ok := phaseAttempt(phases, "wave", 1); !ok || waveRow.Status != "parked" {
					t.Fatalf("prerequisite: wave/1 after RetryFailedUnits = %+v (ok=%v), want status=parked", waveRow, ok)
				}
			}

			if tc.cancelInstead {
				// Cancelling the already-parked fan-out must cancel both parent and
				// child, preserve wave/1 as "parked", and settle wave-unit-0 so it
				// is not left permanently "running".
				if err := h.engine.Cancel("bad-parent"); err != nil {
					t.Fatalf("Cancel(bad-parent): %v", err)
				}
				requireItemState(t, h.store, "bad-parent", StateCancelled, ReasonInterrupted)
				requireItemState(t, h.store, "live-call-child", StateCancelled, ReasonInterrupted)
				phases, err := h.store.ListWorkItemPhases("bad-parent")
				if err != nil {
					t.Fatal(err)
				}
				if waveRow, ok := phaseAttempt(phases, "wave", 1); !ok || waveRow.Status != "parked" {
					t.Fatalf("wave/1 after Cancel of already-parked attempt = %+v (ok=%v), want status=parked", waveRow, ok)
				}
				h.requireUnitStatuses(t, "bad-parent", "wave", 1, map[string]string{
					"wave-unit-0": store.WorkItemUnitFailed,
					"wave-join":   store.WorkItemUnitPending,
				})
				return
			}

			// Named Resume onto "review" must retire wave/1, fail wave-unit-0, and cancel live-call-child.
			if err := h.engine.Resume("bad-parent", "review", false); err != nil {
				t.Fatalf("named Resume(review): %v", err)
			}
			requireItemState(t, h.store, "bad-parent", StateRunning, "")
			requireItemState(t, h.store, "live-call-child", StateCancelled, ReasonInterrupted)
			h.requireUnitStatuses(t, "bad-parent", "wave", 1, map[string]string{
				"wave-unit-0": store.WorkItemUnitFailed,
				"wave-join":   store.WorkItemUnitPending,
			})
			starts := h.runner.started()
			if len(starts) != 1 || starts[0].Key.ItemID != "bad-parent" || starts[0].Key.PhaseID != "review" {
				t.Fatalf("starts after named Resume = %+v, want [bad-parent/review/1]", starts)
			}
		})
	}
}

type failRebuildAndFirstCompletePhase struct {
	persistence
	targetID           string
	failedList         atomic.Bool
	failedCompleteOnce atomic.Bool
}

func (f *failRebuildAndFirstCompletePhase) ListWorkItemPhases(itemID string) ([]store.WorkItemPhase, error) {
	if itemID == f.targetID && f.failedList.CompareAndSwap(false, true) {
		return nil, errors.New("injected startup list phases error")
	}
	return f.persistence.ListWorkItemPhases(itemID)
}

func (f *failRebuildAndFirstCompletePhase) CompleteWorkItemPhase(
	itemID, phaseID string, attempt int, output, gateTrace json.RawMessage,
	status, parkCause string, providerUsageScopeID store.WorkflowProviderUsageScopeID, endedAt int64,
) error {
	if itemID == f.targetID && f.failedCompleteOnce.CompareAndSwap(false, true) {
		return errors.New("injected transient sweep complete error")
	}
	return f.persistence.CompleteWorkItemPhase(itemID, phaseID, attempt, output, gateTrace, status, parkCause, providerUsageScopeID, endedAt)
}

// TestListWorkItemPhasesFailureRefreshResumePreservesOriginalSnapshotOnSweepError
// pins Must-Fix #3: enterPhaseFresh validates the refreshed definition, sweeps
// the unswept attempt using the original frozen definition, and only THEN
// persists the refreshed snapshot, so a transient sweep error after a phase
// rename does not overwrite the durable original snapshot and retry succeeds.
func TestListWorkItemPhasesFailureRefreshResumePreservesOriginalSnapshotOnSweepError(t *testing.T) {
	originalWf := def.Workflow{
		ID:     "rename-wf",
		Phases: []def.Phase{agentPhase("old-build", nil, []def.Route{{To: "done"}})},
	}
	refreshedWf := def.Workflow{
		ID:     "rename-wf",
		Phases: []def.Phase{agentPhase("new-build", nil, []def.Route{{To: "done"}})},
	}
	originalSnap, err := json.Marshal(Snapshot{Workflow: originalWf})
	if err != nil {
		t.Fatal(err)
	}

	wrapper := &failRebuildAndFirstCompletePhase{targetID: "bad-refresh"}
	h := newHarnessWith(t, harnessOptions{
		workflows:  map[string]def.Workflow{"rename-wf": refreshedWf},
		projectIDs: []string{"project"},
		beforeStart: func(database *store.Store) {
			item := testItem("bad-refresh", "project", "rename-wf", 0)
			if err := database.CreateWorkItem(item); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateWorkItemRunStart(item.ID, originalSnap, "", "", "", 20); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateWorkItemState(item.ID, string(StateRunning), "", 0); err != nil {
				t.Fatal(err)
			}
			if err := database.CreateWorkItemPhase(store.WorkItemPhase{
				ItemID: item.ID, PhaseID: "old-build", Attempt: 1,
				InputEnvelope: json.RawMessage(`{"vars":{}}`), Status: "running", StartedAt: 21,
			}); err != nil {
				t.Fatal(err)
			}
		},
		wrapStore: func(handle persistence) persistence {
			wrapper.persistence = handle
			return wrapper
		},
	})
	requireItemState(t, h.store, "bad-refresh", StateNeedsHuman, ReasonInterrupted)

	// First refreshed named Resume fails transiently during sweep; original
	// snapshot MUST remain intact on disk so retry still finds "old-build".
	if err := h.engine.Resume("bad-refresh", "new-build", true); err == nil || !strings.Contains(err.Error(), "injected transient sweep complete error") {
		t.Fatalf("first Resume(new-build, refresh=true) err = %v, want transient sweep error", err)
	}
	stored, err := h.store.GetWorkItem("bad-refresh")
	if err != nil {
		t.Fatal(err)
	}
	snapAfterFail, err := decodeSnapshot(stored.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := findPhase(snapAfterFail.Workflow, "old-build"); !ok {
		t.Fatalf("original snapshot was overwritten before sweep succeeded: phases=%+v", snapAfterFail.Workflow.Phases)
	}

	// Retry once the transient sweep error clears -> sweeps old-build/1,
	// persists refreshed definition, and starts new-build/1.
	if err := h.engine.Resume("bad-refresh", "new-build", true); err != nil {
		t.Fatalf("retry Resume(new-build, refresh=true) failed: %v", err)
	}
	requireItemState(t, h.store, "bad-refresh", StateRunning, "")
	phases, err := h.store.ListWorkItemPhases("bad-refresh")
	if err != nil {
		t.Fatal(err)
	}
	if oldRow, ok := phaseAttempt(phases, "old-build", 1); !ok || oldRow.Status != "parked" {
		t.Fatalf("old-build/1 row after retry = %+v (ok=%v), want status=parked", oldRow, ok)
	}
	starts := h.runner.started()
	if len(starts) != 1 || starts[0].Key.PhaseID != "new-build" || starts[0].Key.Attempt != 1 {
		t.Fatalf("starts after refreshed Resume retry = %+v, want [new-build/1]", starts)
	}
}
