package app

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// The background tray's Stop All is one call per thread. A call per row
// would meet the connection's in-flight bound (transport's
// DefaultMaxConcurrentRPCs) at a hundred agents, and would stop a parked
// agent's shell before the agent, which wakes the agent (claude-wire.md
// §E6b). The call names the launches the person saw, as a confirmed Stop
// does, and each is stopped by its provider's primitive: Claude's
// stop_task per task, Codex's subagent interrupt per agent and terminate
// per terminal. Every named launch gets one result.

// Background stop outcomes.
const (
	// BackgroundStopStopping: the provider accepted the stop. The row
	// settles when the task's terminal lands.
	BackgroundStopStopping = "stopping"
	// BackgroundStopWithAgent: the task dies with a named agent that owns
	// it, so no stop of its own was sent.
	BackgroundStopWithAgent = "withAgent"
	// BackgroundStopEnded: the task was no longer running.
	BackgroundStopEnded = "ended"
	// BackgroundStopFailed: the stop was refused or failed; Error says why.
	BackgroundStopFailed = "failed"
)

// backgroundStopsInFlight bounds the provider stops one call keeps in
// flight. Each provider answers its control requests in order, so more
// buy no speed.
const backgroundStopsInFlight = 16

// BackgroundTaskStop is the result of stopping one named launch.
type BackgroundTaskStop struct {
	LaunchItemID string `json:"launchItemId"`
	// Outcome is one of the BackgroundStop outcomes.
	Outcome string `json:"outcome"`
	// Error is why a failed stop failed.
	Error string `json:"error,omitempty"`
}

// StopBackgroundTasks stops the named background launches of a thread
// and returns one result per distinct named launch, in the order named.
//
//ao:scope threads:operate
func (a *App) StopBackgroundTasks(threadID string, launchIDs []string) ([]BackgroundTaskStop, error) {
	if a.shuttingDown.Load() {
		return nil, ErrShuttingDown
	}
	if err := a.store.CheckForkReady(threadID); err != nil {
		return nil, err
	}
	named := distinctLaunchIDs(launchIDs)
	if len(named) == 0 {
		return []BackgroundTaskStop{}, nil
	}
	if a.triageRouter() == nil {
		return nil, fmt.Errorf("stop background tasks: thread %s has no event router", threadID)
	}
	kind, _, err := a.store.GetThreadProviderWorkspace(threadID)
	if err != nil {
		return nil, fmt.Errorf("stop background tasks: load thread %s: %w", threadID, err)
	}
	// Codex resolves each named launch from its live trackers; the stored
	// tray rows decide a stop only for the other providers.
	var rows []store.Item
	if kind != string(provider.Codex) {
		cutoff := time.Now().UnixMilli() - store.BackgroundTaskRetentionMillis
		if rows, err = a.store.ListLiveBackgroundTasks(threadID, cutoff); err != nil {
			return nil, fmt.Errorf("stop background tasks: list live background tasks: %w", err)
		}
	}
	var results []BackgroundTaskStop
	switch kind {
	case string(provider.Claude):
		if results, err = a.stopClaudeBackgroundTasks(threadID, rows, named); err != nil {
			return nil, err
		}
	case string(provider.Codex):
		results = a.stopCodexBackgroundTasks(threadID, named)
	case string(provider.Agy):
		liveByID := make(map[string]bool, len(rows))
		settled := make(map[string]bool, len(rows))
		for _, r := range rows {
			if r.CompletionOf != "" {
				settled[r.CompletionOf] = true
			}
		}
		for _, r := range rows {
			if r.CompletionOf == "" && r.Kind == "tool_call" && r.IsBackground && r.Status == "running" && !settled[r.ID] {
				liveByID[r.ID] = true
			}
		}
		results = make([]BackgroundTaskStop, 0, len(named))
		for _, id := range named {
			if !liveByID[id] {
				results = append(results, BackgroundTaskStop{LaunchItemID: id, Outcome: BackgroundStopEnded})
				continue
			}
			results = append(results, BackgroundTaskStop{
				LaunchItemID: id,
				Outcome:      BackgroundStopFailed,
				Error:        "Antigravity does not support stopping individual background tasks; stop the turn or session instead.",
			})
		}
	default:
		return nil, fmt.Errorf("stop background tasks: thread %s has provider %q", threadID, kind)
	}
	// A launch named here that has ended was still listed running by the
	// caller, so its tray missed that end: announce it, and every tray
	// showing it drops it.
	var ended []string
	for _, result := range results {
		if result.Outcome == BackgroundStopEnded {
			ended = append(ended, result.LaunchItemID)
		}
	}
	a.triageRouter().AnnounceBackgroundTray(threadID, ended...)
	return results, nil
}

func (a *App) stopClaudeBackgroundTasks(threadID string, rows []store.Item, named []string) ([]BackgroundTaskStop, error) {
	plan, err := planClaudeBackgroundStop(rows, named, func(launch store.Item) (string, error) {
		return a.triageRouter().TranscriptRootID(threadID, launch)
	})
	if err != nil {
		return nil, fmt.Errorf("stop background tasks: %w", err)
	}
	claude := a.claudeAppService()
	runBounded(len(plan.stops), backgroundStopsInFlight, func(j int) {
		stop := plan.stops[j]
		if err := claude.StopTask(threadID, stop.taskID); err != nil {
			plan.results[stop.result] = BackgroundTaskStop{
				LaunchItemID: plan.results[stop.result].LaunchItemID,
				Outcome:      BackgroundStopFailed,
				Error:        err.Error(),
			}
		}
	})
	return plan.results, nil
}

// claudeBackgroundStop is what planClaudeBackgroundStop decided: a result
// per named launch, and the stop_task each result waits on.
type claudeBackgroundStop struct {
	results []BackgroundTaskStop
	stops   []claudeTaskStop
}

type claudeTaskStop struct {
	result int
	taskID string
}

// planClaudeBackgroundStop decides, from the tray's rows, which named
// launches get a stop_task of their own. A named launch that is not a
// live tray row has ended. A background agent is always stopped itself:
// an async agent launched by another is a task of its own and outlives
// its parent's stop (claude-wire.md §E6b, fixture D). Any other task
// (a shell, a watch, a foreground agent) dies with the nearest background
// agent above it when that agent is stopped here (fixture E), so it is
// not sent a stop, which for a parked agent's shell would wake the agent.
// rootOf resolves an agent's transcript root, the id its rows are
// parented to.
func planClaudeBackgroundStop(rows []store.Item, named []string, rootOf func(store.Item) (string, error)) (claudeBackgroundStop, error) {
	byID := make(map[string]store.Item, len(rows))
	settled := make(map[string]bool)
	for _, row := range rows {
		if row.CompletionOf != "" {
			settled[row.CompletionOf] = true
			continue
		}
		byID[row.ID] = row
	}
	live := func(row store.Item) bool {
		if settled[row.ID] || row.Kind != "tool_call" || row.Status != "running" {
			return false
		}
		state := store.AgentRunState(row)
		return state == "" || interruptKillsAgent(state)
	}
	isAgent := func(row store.Item) bool {
		return row.IsBackground && store.IsAgentTranscriptLaunch(row)
	}

	plan := claudeBackgroundStop{results: make([]BackgroundTaskStop, len(named))}
	// The transcript roots of the background agents stopped here.
	stoppedRoots := make(map[string]string)
	for i, id := range named {
		plan.results[i] = BackgroundTaskStop{LaunchItemID: id, Outcome: BackgroundStopEnded}
		row, ok := byID[id]
		if !ok || !live(row) || !isAgent(row) {
			continue
		}
		root, err := rootOf(row)
		if err != nil {
			return claudeBackgroundStop{}, fmt.Errorf("transcript root of %s: %w", id, err)
		}
		stoppedRoots[root] = id
		if root != id {
			stoppedRoots[id] = id
		}
	}
	for i, id := range named {
		row, ok := byID[id]
		if !ok || !live(row) {
			continue
		}
		if !isAgent(row) {
			if owner := stoppedOwner(row, byID, stoppedRoots, isAgent); owner != "" {
				plan.results[i].Outcome = BackgroundStopWithAgent
				continue
			}
		}
		taskID := triage.TaskIDFromItemMeta(row.Meta)
		if taskID == "" {
			plan.results[i] = BackgroundTaskStop{LaunchItemID: id, Outcome: BackgroundStopFailed,
				Error: "the task has no id to stop it by"}
			continue
		}
		plan.results[i].Outcome = BackgroundStopStopping
		plan.stops = append(plan.stops, claudeTaskStop{result: i, taskID: taskID})
	}
	return plan, nil
}

// stoppedOwner walks up from a task to the nearest background agent that
// owns it and returns that agent's launch when it is stopped here. Rows
// between are foreground calls, which die with it; a parent outside the
// tray is resolved only as a stopped agent's root.
func stoppedOwner(row store.Item, byID map[string]store.Item, stoppedRoots map[string]string, isAgent func(store.Item) bool) string {
	parent := strings.TrimSpace(row.ParentID)
	for range len(byID) + 1 {
		if parent == "" {
			return ""
		}
		if owner, ok := stoppedRoots[parent]; ok {
			return owner
		}
		up, ok := byID[parent]
		if !ok || isAgent(up) {
			return ""
		}
		parent = strings.TrimSpace(up.ParentID)
	}
	return ""
}

// stopCodexBackgroundTasks interrupts each named live Codex subagent and
// terminates each named live background terminal. An interrupt ends no
// terminal, so an agent's terminal is stopped only when it is named. A
// launch that is neither had already ended.
func (a *App) stopCodexBackgroundTasks(threadID string, named []string) []BackgroundTaskStop {
	results := make([]BackgroundTaskStop, len(named))
	runBounded(len(named), backgroundStopsInFlight, func(i int) {
		var (
			stopped bool
			err     error
		)
		if a.triageRouter().CodexAgentIsLive(threadID, named[i]) {
			stopped, err = a.codexAppService().StopSubagent(threadID, named[i])
		} else {
			stopped, err = a.terminateCodexBackgroundCommand(threadID, named[i])
		}
		results[i] = BackgroundTaskStop{LaunchItemID: named[i], Outcome: BackgroundStopEnded}
		switch {
		case err != nil:
			results[i] = BackgroundTaskStop{LaunchItemID: named[i], Outcome: BackgroundStopFailed, Error: err.Error()}
		case stopped:
			results[i].Outcome = BackgroundStopStopping
		}
	})
	return results
}

// terminateCodexBackgroundCommand terminates one Codex command a Stop can
// name, by its process id in the Codex thread that runs it: the root's, or
// its agent's (triage.CodexCommandStopTarget). False with no error means the
// command had already ended.
func (a *App) terminateCodexBackgroundCommand(threadID, launchID string) (bool, error) {
	target, live := a.triageRouter().LiveCodexCommandStopTarget(threadID, launchID)
	if !live {
		return false, nil
	}
	if target.ProcessID == "" {
		return false, errors.New("the command has no process id to stop it by")
	}
	terminated, err := a.codexAppService().TerminateBackgroundTerminal(threadID, target.AgentThreadID, target.ProcessID)
	switch {
	case errors.Is(err, codex.ErrAgentThreadClosed):
		// The thread's shutdown ended every command it ran when the Stop
		// was sent, with no signal here.
		a.triageRouter().EndCodexCommands(threadID, target.AgentThreadLaunchIDs...)
		return false, nil
	case err == nil && !terminated:
		// Codex found no such process or could not confirm the kill. Its
		// answer does not say which, so the command stays listed.
		return false, errors.New("the stop was not confirmed by Codex")
	}
	return terminated, err
}

// runBounded calls fn(0..n-1) with at most limit calls in flight and
// returns when every call has. Each call may write only its own index's
// state.
func runBounded(n, limit int, fn func(int)) {
	sem := make(chan struct{}, max(limit, 1))
	var wg sync.WaitGroup
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			fn(i)
		})
	}
	wg.Wait()
}

// startBounded runs runBounded on its own goroutine and returns the func
// that joins it, for a caller that consumes fn's results as they arrive.
func startBounded(n, limit int, fn func(int)) (join func()) {
	var wg sync.WaitGroup
	wg.Go(func() { runBounded(n, limit, fn) })
	return wg.Wait
}

// distinctLaunchIDs trims, drops blank and dedupes ids, keeping order.
func distinctLaunchIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}
