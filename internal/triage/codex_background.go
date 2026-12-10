package triage

import (
	"encoding/json"
	"strings"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// codex_background.go: Codex-specific background-terminal projection.
//
// Invariant 25: is_background=true on a Codex item is set ONLY from a
// wire-typed signal, never from event-ordering heuristics. The sanctioned
// authorization signals today:
//
//   1. A typed empty write_stdin poll targeted the process. This is the
//      model-visible wait signal for unified exec.
//      Raw exec_command output may enrich live state, but it is not a chat
//      history source.
//   2. A collabAgentToolCall spawn_agent whose agentsStates map still
//      reports at least one child thread in a non-terminal state when
//      the parent yields or its turn closes.
//
// The projector sits between the wire signal and the is_background stamp.
// It tracks per-thread inProgress unifiedExec items in transient state
// and spawn_agent starts in transient state. A unifiedExec is shown in
// the running-task tray immediately, but it only becomes a background
// task when a typed trigger proves the model explicitly waited on it.
// Command completion transcript history comes from typed item/completed of a
// command the tracker still holds: on
// the agent's turn for an agent's command, and for a top-level one only while
// a Codex wire round is active, matching Codex TUI timing;
// non-empty terminal input owns interaction marker rows. A spawn_agent start
// becomes transcript history only when Codex emits the terminal spawn
// completion.
//
// The correlation is bounded: unifiedExec entries are dropped after typed
// item/completed clears the transient tracker,
// pending spawn_agent starts are dropped at the turn boundary if no
// terminal spawn completion arrived, completed spawn_agent entries are
// dropped on wait/subagent notification, and all thread state clears on
// CleanupThread. Nothing persists across sessions.
//
// Claude's handleBackgroundTaskTerminal remains the shape-of-truth for
// persisted completion sibling rows. Codex unifiedExec intentionally
// diverges: typed command item/completed owns the command row itself (a
// top-level one only while a Codex wire round is active), while
// TerminalInteraction persists only the separate input interaction marker
// rows.
//
// This file holds what the two halves SHARE: the per-thread correlation state,
// its constructor and accessor, the tray-changed emit, and the two
// tool-lifecycle entry points (observeCodexToolStart / observeCodexToolComplete)
// that dispatch into either half. The halves themselves are:
//
//   - codex_background_exec.go: unifiedExec trackers, the backgrounding
//     stamp, command output and command history.
//   - codex_background_subagents.go: spawn_agent launches, wait_agent
//     resolution, the child terminal-status ledger and the synthesized
//     completion row. Two narrower concerns sit beside it:
//     codex_background_mailbox.go (Codex's injected <subagent_notification>
//     deliveries) and codex_background_activity.go (standalone progress rows
//     and durable child-turn identity).

const codexLiveCommandOutputMaxBytes = 1024 * 1024

// BackgroundTasksChangedEvent is the `provider:background_tasks_changed`
// payload: a refresh nudge naming the thread whose live background work
// changed. ResetCodexAgents marks a session teardown, which ends every
// Codex agent's live progress.
type BackgroundTasksChangedEvent struct {
	ResetCodexAgents bool   `json:"resetCodexAgents,omitempty"`
	ThreadID         string `json:"threadId"`
}

// codexBackgroundState holds the per-thread correlation state for
// Codex's background projection. All access is synchronized via
// Router.mu: the per-observer functions each take the lock around
// their map reads/writes. Handle itself does not hold r.mu, so the
// projector is responsible for its own synchronization.
type codexBackgroundState struct {
	// unifiedExec maps launchID → tracker for inProgress unifiedExec
	// command_execution items. Typed item/completed removes the tracker and
	// persists the command row: an agent's under the agent, a top-level one
	// only when the frontend-visible Codex task is still running.
	unifiedExec map[string]*unifiedExecTracker
	// unifiedExecByProcess maps process_id → launchID so
	// TerminalInteraction events can correlate input marker rows without
	// scanning every tracker in the hot path.
	unifiedExecByProcess map[string]string
	// spawnAgent maps launchID → tracker for collabAgentToolCall
	// spawn_agent items that may outlive their parent turn.
	spawnAgent map[string]*spawnAgentTracker
	// Agent runtime is session state, never a mutation of a spawn/history item.
	agents map[string]store.Item
	// pendingAnswer maps launchID → a terminal execution whose completion
	// row waits for the child's FINAL_ANSWER (codex_answer_completion.go).
	pendingAnswer map[string]pendingCodexCompletion
	// tools maps launchID → the running execution's live tool count
	// (codex_execution_tools.go). An entry lives while its execution runs.
	tools map[string]codexExecutionTools
}

func newCodexBackgroundState() *codexBackgroundState {
	return &codexBackgroundState{
		unifiedExec:          make(map[string]*unifiedExecTracker),
		unifiedExecByProcess: make(map[string]string),
		spawnAgent:           make(map[string]*spawnAgentTracker),
		agents:               make(map[string]store.Item),
		pendingAnswer:        make(map[string]pendingCodexCompletion),
		tools:                make(map[string]codexExecutionTools),
	}
}

// codexBackgroundForThread returns (or lazily creates) the per-thread
// projector state. Must be called with r.mu held.
func (r *Router) codexBackgroundForThread(threadID string) *codexBackgroundState {
	st := r.state(threadID)
	if st.codexBackground == nil {
		st.codexBackground = newCodexBackgroundState()
	}
	return st.codexBackground
}

// codexBackgroundIfPresent returns the thread's projector state without
// creating one. Read paths use it so a probe for a thread that never ran
// Codex work stays allocation-free. Must be called with r.mu held.
func (r *Router) codexBackgroundIfPresent(threadID string) *codexBackgroundState {
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return nil
	}
	return st.codexBackground
}

// ThreadsWithLiveCodexBackground returns every thread ID that currently holds
// live in-memory Codex background tasks (unified exec or active subagents).
func (r *Router) ThreadsWithLiveCodexBackground() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for threadID, st := range r.threads {
		if st == nil || st.codexBackground == nil {
			continue
		}
		if len(st.codexBackground.unifiedExec) > 0 {
			ids = append(ids, threadID)
			continue
		}
		for _, item := range st.codexBackground.agents {
			if codexRuntimeActive(item) {
				ids = append(ids, threadID)
				break
			}
		}
	}
	return ids
}

// emitBackgroundTasksChangedNudge sends the refetch nudge on
// provider:background_tasks_changed. Provider-neutral despite living beside
// the Codex projector: Claude's launch and terminal transitions fire it
// too, because its readers (the workspace-change lock, the environment
// picker, the remote-jobs listing) must hear about threads no pane shows,
// and an item upsert reaches only the connections watching its thread. The
// background tray reads provider:background_tray (background_tray.go).
func (r *Router) emitBackgroundTasksChangedNudge(threadID string) {
	if strings.TrimSpace(threadID) == "" {
		return
	}
	r.emit(BackgroundTasksChangedChannel.With(BackgroundTasksChangedEvent{ThreadID: threadID}))
}

// emitCodexBackgroundChanged announces a change to a Codex thread's live
// background projection: the nudge, and a tray refresh, because the tray
// reads the projection's runtime records, which no delta carries.
func (r *Router) emitCodexBackgroundChanged(threadID string) {
	r.emitBackgroundTasksChangedNudge(threadID)
	r.emitBackgroundTrayRefresh(threadID)
}

func mergeRawJSONObject(left, right json.RawMessage) json.RawMessage {
	out, ok := mergeJSONObjectBytes(left, right)
	if !ok {
		return right
	}
	return out
}

// observeCodexToolStart records Codex items that may outlive the parent
// turn. It returns true when the event is fully handled by the Codex
// live projector and should not continue through the normal tool_call
// persistence path.
//
// Branches:
//   - unifiedExec startup: wire-typed `source == "unifiedExecStartup"`.
//     Tracked as transient live state for the running tray; not
//     persisted as a launch row.
//   - collabAgentToolCall spawn_agent: start is pending-only, matching
//     Codex TUI. Track it so item/completed can create the visible row
//     and stamp it backgrounded if agentsStates reports a running child.
//
// No-op for any other item type / provider: Claude runs a different
// background projection entirely (EventBackgroundTaskTerminal).
func (r *Router) observeCodexToolStart(evt provider.ProviderEvent) bool {
	itemID := strings.TrimSpace(evt.ItemID)
	if itemID == "" {
		return false
	}
	isUnifiedExecCandidate := evt.ItemType == "commandExecution" || evt.ItemType == "command_execution"
	isSpawnAgentCandidate := evt.ItemType == "collab_agent"
	if !isUnifiedExecCandidate && !isSpawnAgentCandidate {
		return false
	}
	meta := decodeCodexItemMeta(evt.Meta)
	if meta.Source != "unifiedExecStartup" && (!isSpawnAgentCandidate || meta.Tool != "spawn_agent") {
		return false
	}

	emitChanged := false
	r.mu.Lock()
	// A retired session's frame tracks nothing for the replacement's tray;
	// true drops it like any pending-only start.
	if r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		r.mu.Unlock()
		return true
	}
	state := r.codexBackgroundForThread(evt.ThreadID)
	now := eventTimestampMillis(evt)

	switch {
	case meta.Source == "unifiedExecStartup":
		if existing, ok := state.unifiedExec[itemID]; ok {
			rebindCodexUnifiedExecProcessLocked(state, existing, meta.ProcessID)
			r.mu.Unlock()
			if emitChanged {
				r.emitCodexBackgroundChanged(evt.ThreadID)
			}
			return true
		}
		startMeta := DecodeToolStartMeta(evt.Meta)
		summary := BuildToolCallSummary(startMeta, evt.ItemType)
		if strings.TrimSpace(summary) == "" {
			summary = "Bash"
		}
		tracker := &unifiedExecTracker{
			launchID:  itemID,
			processID: meta.ProcessID,
			command:   codexCommandFromMeta(evt.Meta),
			summary:   summary,
			parentID:  eventParentID(evt),
			status:    statusRunning,
			meta:      evt.Meta,
			createdAt: now,
			updatedAt: now,
		}
		if tracker.parentID != "" {
			tracker.executionTurnID = strings.TrimSpace(evt.TurnID)
			tracker.agentThreadID = strings.TrimSpace(evt.ScopeThreadID)
		}
		state.unifiedExec[itemID] = tracker
		if meta.ProcessID != "" {
			state.unifiedExecByProcess[meta.ProcessID] = itemID
		}
		emitChanged = true
		r.mu.Unlock()
		if emitChanged {
			r.emitCodexBackgroundChanged(evt.ThreadID)
		}
		return true
	case isSpawnAgentCandidate && meta.Tool == "spawn_agent":
		// Spawn_agent starts are pending-only. Codex TUI records the begin
		// event internally and renders only CollabAgentSpawnEnd; doing the
		// same here avoids persisted ghost rows when core rejects before it
		// can emit a terminal spawn event.
		if _, ok := state.spawnAgent[itemID]; ok {
			r.mu.Unlock()
			if emitChanged {
				r.emitCodexBackgroundChanged(evt.ThreadID)
			}
			return true
		}
		state.spawnAgent[itemID] = &spawnAgentTracker{}
	}
	r.mu.Unlock()
	if emitChanged {
		r.emitCodexBackgroundChanged(evt.ThreadID)
	}
	return isSpawnAgentCandidate && meta.Tool == "spawn_agent"
}

// ClearLiveCodexBackgroundTasks clears native background terminals. Cleaning
// terminals does not end agent executions; their own lifecycle still owns them.
func (r *Router) ClearLiveCodexBackgroundTasks(threadID string) {
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil && st.codexBackground != nil {
		prior := st.codexBackground
		st.codexBackground = newCodexBackgroundState()
		st.codexBackground.agents, st.codexBackground.spawnAgent, st.codexBackground.tools = prior.agents, prior.spawnAgent, prior.tools
		// An agent's command the clean killed stays, ended, so the kill's
		// completion still saves its row under a spawn the cut kept.
		for launchID, tracker := range prior.unifiedExec {
			if tracker != nil && tracker.agentThreadID != "" {
				endCodexCommandLocked(prior, tracker)
				st.codexBackground.unifiedExec[launchID] = tracker
			}
		}
	}
	r.mu.Unlock()
	r.emitCodexBackgroundChanged(threadID)
}

// observeCodexToolComplete handles spawn_agent and wait_agent completion:
//
//  1. A spawn_agent item closed: the spawn row itself is `completed`
//     on the wire immediately, but the child thread may still be
//     running. Refresh hasRunningChildren from the end envelope's
//     agentsStates and stamp the persisted spawn row as backgrounded
//     immediately when any child is still live.
//
//  2. A wait_agent item closed: the agent used `wait` to block on
//     children; the wait's agentsStates reports each awaited child's
//     terminal status. Any incomplete spawn_agent launch whose children
//     are now terminal gets a sibling completion row, and is cleared from
//     the projector state.
//
// Called from handleToolComplete AFTER tool_lifecycle has written the
// terminal status so the sibling row lands at the right (launch,
// completion) boundary.
func (r *Router) observeCodexToolComplete(evt provider.ProviderEvent) error {
	itemID := strings.TrimSpace(evt.ItemID)
	if itemID == "" {
		return nil
	}

	r.mu.Lock()
	state := r.codexBackgroundIfPresent(evt.ThreadID)
	var spawnTracker *spawnAgentTracker
	if state != nil {
		spawnTracker = state.spawnAgent[itemID]
	}
	r.mu.Unlock()

	if spawnTracker != nil {
		meta := decodeCodexItemMeta(evt.Meta)
		running := hasRunningChild(meta.AgentsStates)
		shouldStamp := false
		r.mu.Lock()
		spawnTracker.hasRunningChildren = running
		spawnTracker.receiverThreadIDs = meta.ReceiverThreadIDs
		if running && !spawnTracker.backgrounded {
			spawnTracker.backgrounded = true
			shouldStamp = true
		}
		if !spawnTracker.hasRunningChildren {
			if state := r.codexBackgroundIfPresent(evt.ThreadID); state != nil {
				delete(state.spawnAgent, itemID)
			}
		}
		r.mu.Unlock()
		if shouldStamp {
			return r.stampCodexItemBackgrounded(evt.ThreadID, itemID, evt.SessionToken)
		}
	}

	// A V1 close_agent shut its receivers' threads down, and the provider
	// stopped routing their frames with this item. The item reads the same
	// when Codex failed the close, which the wire gives no way to tell. The
	// caller's boundary check sends a queued message that waited on them.
	if evt.ItemType == "close_agent" {
		r.endCodexAgentCommands(evt.ThreadID, evt.SessionToken, decodeCodexItemMeta(evt.Meta).ReceiverThreadIDs...)
	}

	// wait_agent completion: the parent just resumed after blocking on
	// children. Each awaited child is terminal per the wait's
	// agentsStates map. Find any backgrounded spawn_agent trackers
	// whose receiver thread ids intersect with the just-closed children
	// and emit their sibling completion rows.
	if evt.ItemType == "wait_agent" {
		return r.resolveSubagentsForWait(evt)
	}
	return nil
}

// observeCodexTurnComplete clears pending agent starts and releases held
// completions. Command completion remains owned by typed item/completed.
func (r *Router) observeCodexTurnComplete(threadID string) {
	r.mu.Lock()
	state := r.codexBackgroundIfPresent(threadID)
	if state == nil {
		r.mu.Unlock()
		return
	}
	spawnChanged := clearPendingCodexSpawnTrackersLocked(state)
	heldCompletions := takePendingCodexCompletionsLocked(state)
	r.mu.Unlock()
	// No envelope can land in a turn that is over: every held execution
	// completion is written now, answerless (codex_answer_completion.go).
	r.persistHeldCodexCompletionsAnswerless(threadID, heldCompletions)
	if spawnChanged {
		r.emitCodexBackgroundChanged(threadID)
	}
}
