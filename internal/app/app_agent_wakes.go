package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"agent-overflow/internal/entityid"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
)

// Loops (thread_remind with every_seconds) and thread_watch: a thread's own
// schedule
// (docs/specs/standing-agents.md, "Wake supervisor"). The rows live in
// `agent_wakes`; the thread request sweep fires them (app_agent_wake_runs.go)
// and delivers each wake through the queue reminders use
// (app_agent_wake_delivery.go).
//
// A wake's `running` state is the supervisor's own execution, never the
// agent's turn: a watch script in flight, a long-running watch's process
// alive, or a loop between its fire and its queued message.

const (
	// agentWakeFloor is the shortest interval a loop or watch may register.
	// A fire is a turn, so a shorter one spends the user's usage on a
	// clock; a harness boot lowers it (IsolationConfig.AgentWakeFloor).
	agentWakeFloor = threadtools.WakeFloorSeconds * time.Second
	// AgentWakeFloorUnit is what IsolationConfig.AgentWakeFloor must be a
	// whole number of: the thread tools state the floor in seconds
	// (threadtools.Tools.SetWakeFloor).
	AgentWakeFloorUnit = time.Second
)

// agentWakeState is the supervisor's in-process state. Zero value ready.
type agentWakeState struct {
	// lifecycle orders a run's admission against every cancel: a fire's
	// claim and its run's registration are one step under it, and so are a
	// cancel's durable write and its stop of the runs. A cancel therefore
	// either comes first, and the claim fails, or finds the run registered
	// and stops it. Taken before mu, and never while holding it.
	lifecycle sync.Mutex
	mu        sync.Mutex
	// floorOverride replaces agentWakeFloor on a harness boot.
	floorOverride time.Duration
	// runs is every run in flight by wake id: an interval run between its
	// claim and its finish, or a long-running watch's supervisor.
	runs map[string]*agentWakeRun
	// slots bounds the interval runs that execute at once. Built on first
	// use.
	slots chan struct{}
	// failures is each watch's failure episode (app_agent_watch_failure.go).
	failures agentWatchFailures
	// starts marks the turns only wakes started (app_agent_wake_starts.go).
	starts agentWakeStarts
}

// agentWakeRun is one run in flight.
type agentWakeRun struct {
	threadID string
	cancel   context.CancelFunc
	done     chan struct{}
	// stopped is set before cancel when the row was cancelled or replaced:
	// the run then writes nothing, because the row is no longer its own.
	// A cancel with stopped unset is the app shutting down.
	mu      sync.Mutex
	stopped bool
	// dir is the directory a watch's script is running in, empty while none
	// is (runningWorkIn's workAgentWatch).
	dir string
}

func (r *agentWakeRun) wasStopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

// runIn records the directory the run's script runs in, or "" once it ended.
func (r *agentWakeRun) runIn(dir string) {
	r.mu.Lock()
	r.dir = dir
	r.mu.Unlock()
}

// agentWatchDirs lists the directories watch scripts are running in, of one
// thread's runs or, with threadID empty, of every run.
func (a *App) agentWatchDirs(threadID string) []string {
	a.agentWakes.mu.Lock()
	runs := make([]*agentWakeRun, 0, len(a.agentWakes.runs))
	for _, run := range a.agentWakes.runs {
		if threadID == "" || run.threadID == threadID {
			runs = append(runs, run)
		}
	}
	a.agentWakes.mu.Unlock()
	var dirs []string
	for _, run := range runs {
		run.mu.Lock()
		if run.dir != "" {
			dirs = append(dirs, run.dir)
		}
		run.mu.Unlock()
	}
	return dirs
}

func (a *App) agentWakeFloor() time.Duration {
	if a.agentWakes.floorOverride > 0 {
		return a.agentWakes.floorOverride
	}
	return agentWakeFloor
}

func newAgentWakeID() string { return entityid.New() }

// Loop registers or replaces one loop of the caller's thread, for a
// thread_remind call with every_seconds.
func (t threadToolsApp) Loop(_ context.Context, caller threadtools.Caller, call threadtools.LoopCall) (threadtools.WakeState, error) {
	if _, err := t.localThread(caller.ThreadID); err != nil {
		return threadtools.WakeState{}, err
	}
	interval, err := t.app.checkAgentWakeInterval(call.EverySeconds)
	if err != nil {
		return threadtools.WakeState{}, err
	}
	row, err := t.app.registerAgentWake(store.AgentWake{
		ThreadID: caller.ThreadID, Kind: store.AgentWakeLoop, Label: call.Label, Note: call.Note,
		IntervalSeconds: int64(call.EverySeconds), NextAt: time.Now().Add(interval).UnixMilli(),
	}, caller.Session)
	if err != nil {
		return threadtools.WakeState{}, err
	}
	return agentWakeToolState(row), nil
}

// Watch registers or replaces one watch of the caller's thread. Only an
// assistant's current thread may: a watch runs a script with the
// assistant's home, and no other thread has one. A Read-only thread may
// not: the app runs the script itself, outside every provider permission
// check, so the thread's own runtime mode is the only gate it has.
func (t threadToolsApp) Watch(_ context.Context, caller threadtools.Caller, call threadtools.WatchCall) (threadtools.WakeState, error) {
	thread, err := t.localThread(caller.ThreadID)
	if err != nil {
		return threadtools.WakeState{}, err
	}
	_, standing, err := t.app.store.GetStandingAgent(caller.ThreadID)
	if err != nil {
		return threadtools.WakeState{}, err
	}
	if !standing {
		return threadtools.WakeState{}, errorsx.Public(threadtools.CodeInvalidRequest,
			"thread_watch needs an assistant's current thread. Ask the user to create an assistant, or use thread_remind with every_seconds for a loop.", nil)
	}
	if provider.NormalizeRuntimeMode(thread.RuntimeMode) == provider.RuntimeReadOnly {
		return threadtools.WakeState{}, errorsx.Public(threadtools.CodeInvalidRequest,
			"Read-only blocks creating or replacing a watch. Ask the user to change this thread's access mode if a watch is needed. thread_status, thread_cancel label, and thread_remind still work.", nil)
	}
	row := store.AgentWake{
		ThreadID: caller.ThreadID, Kind: store.AgentWakeWatch, Label: call.Label,
		Command: call.Command, Cwd: call.Cwd, LongRunning: call.LongRunning,
	}
	if !call.LongRunning {
		interval, err := t.app.checkAgentWakeInterval(call.EverySeconds)
		if err != nil {
			return threadtools.WakeState{}, err
		}
		switch {
		case call.TimeoutSeconds == 0:
			row.TimeoutSeconds = threadtools.DefaultWakeTimeoutSeconds
		case call.TimeoutSeconds < 1 || call.TimeoutSeconds > threadtools.MaxWakeTimeoutSeconds:
			return threadtools.WakeState{}, errorsx.Public(threadtools.CodeInvalidRequest, fmt.Sprintf(
				"timeout_seconds must be between 1 and %d.", threadtools.MaxWakeTimeoutSeconds), nil)
		default:
			row.TimeoutSeconds = int64(call.TimeoutSeconds)
		}
		// The first run is one interval out, as a loop's first fire is, so
		// it never lands inside the turn that registered it.
		row.IntervalSeconds, row.NextAt = int64(call.EverySeconds), time.Now().Add(interval).UnixMilli()
	}
	stored, err := t.app.registerAgentWake(row, caller.Session)
	if err != nil {
		return threadtools.WakeState{}, err
	}
	return agentWakeToolState(stored), nil
}

// ListWakes lists the caller's live loops and watches.
func (t threadToolsApp) ListWakes(_ context.Context, caller threadtools.Caller) ([]threadtools.WakeState, error) {
	rows, err := t.app.store.ListAgentWakes(caller.ThreadID)
	if err != nil {
		return nil, err
	}
	out := make([]threadtools.WakeState, 0, len(rows))
	for _, row := range rows {
		out = append(out, agentWakeToolState(row))
	}
	return out, nil
}

// CancelWake cancels the caller's live loop or watch with this label, stops
// what it has running and withdraws its wake still queued.
func (t threadToolsApp) CancelWake(_ context.Context, caller threadtools.Caller, label, kind string) (threadtools.WakeState, bool, error) {
	row, cancelled, err := t.app.cancelAgentWake(caller.ThreadID, label, kind)
	if err != nil || !cancelled {
		return threadtools.WakeState{}, false, err
	}
	return agentWakeToolState(row), true, nil
}

// cancelAgentWake cancels a thread's live loop or watch by label, stops what
// it has running and withdraws its wake still queued. It is the one cancel of
// a single row: thread_cancel and the activity rail's Cancel both take it.
// Not cancelled is no live row of that kind under that label. A wake that
// could not be taken back is an error, with the row already cancelled.
func (a *App) cancelAgentWake(threadID, label, kind string) (store.AgentWake, bool, error) {
	a.agentWakes.lifecycle.Lock()
	row, cancelled, err := a.store.CancelAgentWake(threadID, label, kind, agentWakeOutcomeCancelled)
	if err == nil && cancelled {
		a.emitAgentWakeChanged(threadID, row.ID)
		a.stopAgentWakeRun(row.ID)
	}
	a.agentWakes.lifecycle.Unlock()
	if err != nil || !cancelled {
		return store.AgentWake{}, false, err
	}
	a.endAgentWatchFailure(row.ID)
	if err := a.withdrawCancelledAgentWakes(row.ThreadID, row.ID); err != nil {
		log.Printf("agent wakes: %v", err)
		return store.AgentWake{}, false, fmt.Errorf("the %s %q is cancelled, but its wake already queued could not be taken back and may still arrive", row.Kind, row.Label)
	}
	row.State, row.NextAt = store.AgentWakeCancelled, 0
	return row, true, nil
}

// checkAgentWakeInterval refuses an interval below the computer's floor.
func (a *App) checkAgentWakeInterval(seconds int) (time.Duration, error) {
	interval := time.Duration(seconds) * time.Second
	if floor := a.agentWakeFloor(); interval < floor {
		return 0, errorsx.Public(threadtools.CodeInvalidRequest, fmt.Sprintf(
			"every_seconds must be at least %d on this computer: each fire is a turn.", int(floor/time.Second)), nil)
	}
	return interval, nil
}

// registerAgentWake writes one registration and brings the supervisor in
// line with it: a long-running watch's process is restarted with the new
// command, a row that stopped being one has its process stopped, and the
// sweep is woken for an interval row whose first fire may be sooner than its
// sleep.
//
// session is the calling session's token (admitWork).
func (a *App) registerAgentWake(row store.AgentWake, session string) (store.AgentWake, error) {
	done, err := a.admitWork(row.ThreadID, session)
	if err != nil {
		return store.AgentWake{}, err
	}
	defer done()
	row.ID = newAgentWakeID()
	stored, err := a.store.RegisterAgentWake(row)
	switch {
	case errors.Is(err, store.ErrAgentWakeLabelTaken):
		return store.AgentWake{}, errorsx.Public(threadtools.CodeInvalidRequest, fmt.Sprintf(
			"Another of this thread's loops or watches is already named %q. Choose another label, or stop that one first with thread_cancel label.", row.Label), err)
	case errors.Is(err, store.ErrAgentWakeLimit):
		return store.AgentWake{}, errorsx.Public(threadtools.CodeInvalidRequest, fmt.Sprintf(
			"This thread already has %d loops and watches, the most one thread keeps. Stop one with thread_cancel label first.", store.MaxAgentWakesPerThread), err)
	case err != nil:
		return store.AgentWake{}, err
	}
	a.emitAgentWakeChanged(stored.ThreadID, stored.ID)
	if stored.Kind == store.AgentWakeWatch {
		a.stopLongRunningAgentWatch(stored.ID)
		// A replaced watch's failures were the old command's.
		a.endAgentWatchFailure(stored.ID)
		if stored.LongRunning {
			a.startAgentWatchProcess(stored)
		}
	}
	a.nudgeThreadRequestSweep()
	return stored, nil
}

// agentWakeToolState is one row as thread_status lists it.
func agentWakeToolState(row store.AgentWake) threadtools.WakeState {
	return threadtools.WakeState{
		Kind: row.Kind, Label: row.Label, State: row.State, Note: row.Note,
		Command: row.Command, Cwd: row.Cwd, EverySeconds: row.IntervalSeconds,
		TimeoutSeconds: row.TimeoutSeconds, LongRunning: row.LongRunning, NextFireAt: row.NextAt,
		LastRunAt: row.LastRunAt, LastOutcome: row.LastOutcome, LastOutput: row.LastOutput,
		Undelivered: row.Undelivered, Missed: row.Missed,
	}
}

// cancelAgentWakesForThread cancels every loop and watch of a thread that is
// being archived, deleted or moved, and stops what they have running. Rows a
// delete has already cascaded away still have their runs stopped by thread.
// It may run under the thread's locks, as a delete's and an archive's do,
// and stopping a run does not wait for it. So the callers that keep the
// thread withdraw its queued wakes themselves (withdrawCancelledAgentWakes);
// a deleted thread's queue goes with it. The runs stop even when the rows
// could not be cancelled, and that failure is returned.
func (a *App) cancelAgentWakesForThread(threadID, outcome string) error {
	a.agentWakes.lifecycle.Lock()
	ids, err := a.store.CancelAgentWakesForThread(threadID, "", outcome)
	if len(ids) > 0 {
		a.emitAgentWakesRemoved(threadID, ids)
	}
	a.stopAgentWakeRunsForThread(threadID)
	a.agentWakes.lifecycle.Unlock()
	for _, id := range ids {
		a.endAgentWatchFailure(id)
	}
	if err != nil {
		return fmt.Errorf("cancel the loops and watches of %s: %w", threadID, err)
	}
	return nil
}

// onSendDelivered is triage's send-delivered hook: the delivery is what a
// turn took in (noteAgentTurnIntake), binds the requests it carries
// (bindDeliveredRequests), and takes a session's opening when the message
// carries one (recordOpeningTaken).
func (a *App) onSendDelivered(threadID string, delivery triage.SendDelivery) {
	a.recordOpeningTaken(threadID, delivery)
	a.noteAgentTurnIntake(threadID, delivery)
	a.bindDeliveredRequests(threadID, delivery)
}
