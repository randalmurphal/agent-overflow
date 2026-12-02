package triage

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"agent-overflow/internal/store"
)

// codexCommandLiveLocked is the one rule for whether a tracked command is
// live work of its own: work the tray lists and ending the session would
// lose. The tray, the count every gate on ending a session reads, and the
// project-wide listing all apply it, so what one counts another shows.
//
//   - A top-level command is, from its start.
//   - An agent's command is once the agent yielded it to the background or
//     the execution that started it ended. Until then it is the running
//     agent's own work, which the agent's row and count stand for. A later
//     execution of the same agent does not take it back.
//   - A command whose agent thread closed is not (endCodexAgentCommands).
//   - A parented command the provider named no thread for is a code
//     review's. It runs inside the review's turn, which is in flight for
//     every gate, and no background-terminal request reaches it.
//
// The caller holds r.mu.
func codexCommandLiveLocked(state *codexBackgroundState, tracker *unifiedExecTracker) bool {
	switch {
	case tracker == nil || tracker.ended:
		return false
	case tracker.parentID == "":
		return true
	case tracker.agentThreadID == "":
		return false
	}
	return tracker.backgrounded || !codexAgentRunsExecution(state.agents[tracker.parentID], tracker.executionTurnID)
}

// codexAgentRunsExecution reports whether agent's live runtime is running
// the execution executionTurnID. An execution either side does not name is
// taken as the running one.
func codexAgentRunsExecution(agent store.Item, executionTurnID string) bool {
	var meta struct {
		Active  bool             `json:"live_background_active"`
		Runtime codexRuntimeMeta `json:"codex_runtime"`
	}
	if json.Unmarshal([]byte(agent.Meta), &meta) != nil || !meta.Active {
		return false
	}
	return executionTurnID == "" || meta.Runtime.TurnID == "" || meta.Runtime.TurnID == executionTurnID
}

// codexCommandStoppableLocked reports whether a Stop can name tracker: a
// live command nothing holds in a foreground. A pending top-level command
// belongs to the root's running turn, which is what stops it.
func codexCommandStoppableLocked(state *codexBackgroundState, tracker *unifiedExecTracker) bool {
	return codexCommandLiveLocked(state, tracker) && (tracker.backgrounded || tracker.parentID != "")
}

// ListLiveCodexBackgroundTasks returns transient Codex unified exec tray
// rows (codexCommandLiveLocked). A pending top-level command is included
// with IsBackground=false; a yielded PTY is included with IsBackground=true,
// and so is every listed command of an agent (codexCommandStoppableLocked).
// An agent's command carries its spawn as ParentID, so the tray nests it
// under the agent's row while that row is listed. Its row carries no
// process id: the id names it only in its agent's thread, and a client
// that sent it to the root's terminate could stop a root command. Its Stop
// names the launch (LiveCodexCommandStopTarget). Completed commands leave
// the live tray when typed item/completed removes the transient tracker.
func (r *Router) ListLiveCodexBackgroundTasks(threadID string, _ int64, _ int64) []store.Item {
	r.mu.Lock()
	state := r.codexBackgroundIfPresent(threadID)
	if state == nil {
		r.mu.Unlock()
		return nil
	}
	trackers := make([]unifiedExecTracker, 0, len(state.unifiedExec))
	for _, tracker := range state.unifiedExec {
		if codexCommandLiveLocked(state, tracker) {
			listed := *tracker
			listed.backgrounded = codexCommandStoppableLocked(state, tracker)
			if listed.parentID != "" {
				listed.processID = ""
			}
			trackers = append(trackers, listed)
		}
	}
	r.mu.Unlock()

	sort.SliceStable(trackers, func(i, j int) bool {
		if trackers[i].createdAt != trackers[j].createdAt {
			return trackers[i].createdAt < trackers[j].createdAt
		}
		return trackers[i].launchID < trackers[j].launchID
	})

	items := make([]store.Item, 0, len(trackers))
	for _, tracker := range trackers {
		launch := store.Item{
			ID:           tracker.launchID,
			ThreadID:     threadID,
			TurnIndex:    0,
			ItemIndex:    0,
			Kind:         itemKindToolCall,
			Role:         "assistant",
			Status:       statusRunning,
			Summary:      tracker.summary,
			ParentID:     tracker.parentID,
			IsBackground: tracker.backgrounded,
			ToolName:     "command_execution",
			Meta:         codexLiveUnifiedExecMeta(tracker.command, tracker.processID),
			CreatedAt:    tracker.createdAt,
			UpdatedAt:    tracker.updatedAt,
		}
		items = append(items, launch)
	}
	return items
}

// CodexCommandStopTarget is what a Stop of one live Codex command names:
// the agent thread whose process table holds it, empty for the root's, and
// its process id there, empty until the wire names it.
type CodexCommandStopTarget struct {
	AgentThreadID string
	ProcessID     string
}

// LiveCodexCommandStopTarget resolves launchID to its stop target. ok is
// false when launchID is not a command of threadID a Stop can name.
func (r *Router) LiveCodexCommandStopTarget(threadID, launchID string) (target CodexCommandStopTarget, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.codexBackgroundIfPresent(threadID)
	if state == nil {
		return CodexCommandStopTarget{}, false
	}
	tracker := state.unifiedExec[launchID]
	if !codexCommandStoppableLocked(state, tracker) {
		return CodexCommandStopTarget{}, false
	}
	return CodexCommandStopTarget{AgentThreadID: tracker.agentThreadID, ProcessID: strings.TrimSpace(tracker.processID)}, true
}

// CodexAgentThreadsWithCommands returns the agent threads of threadID that
// started a command Codex has not reported complete, sorted. A clean of the
// thread's background terminals has to name each: the root's clean reaches
// only the root's processes. A thread whose commands ended on a close is
// included, because a close_agent item does not say the close happened.
func (r *Router) CodexAgentThreadsWithCommands(threadID string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.codexBackgroundIfPresent(threadID)
	if state == nil {
		return nil
	}
	var agentThreadIDs []string
	for _, tracker := range state.unifiedExec {
		if tracker == nil || tracker.agentThreadID == "" || slices.Contains(agentThreadIDs, tracker.agentThreadID) {
			continue
		}
		agentThreadIDs = append(agentThreadIDs, tracker.agentThreadID)
	}
	sort.Strings(agentThreadIDs)
	return agentThreadIDs
}

// CountLiveCodexBackgroundTasks counts the thread's active agents and live
// commands (codexCommandLiveLocked).
func (r *Router) CountLiveCodexBackgroundTasks(threadID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.codexBackgroundIfPresent(threadID)
	if state == nil {
		return 0
	}
	count := 0
	for _, item := range state.agents {
		if codexRuntimeActive(item) {
			count++
		}
	}
	for _, tracker := range state.unifiedExec {
		if codexCommandLiveLocked(state, tracker) {
			count++
		}
	}
	return count
}

// ThreadIDsWithLiveCodexBackgroundTasks snapshots the threads that currently
// own active Codex agents or live commands (codexCommandLiveLocked).
// Project-wide availability can take one router lock instead of probing
// every historical thread independently.
func (r *Router) ThreadIDsWithLiveCodexBackgroundTasks() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for threadID, st := range r.threads {
		state := st.codexBackground
		if state == nil {
			continue
		}
		agentActive := false
		for _, item := range state.agents {
			if codexRuntimeActive(item) {
				agentActive = true
				break
			}
		}
		if agentActive {
			ids = append(ids, threadID)
			continue
		}
		for _, tracker := range state.unifiedExec {
			if codexCommandLiveLocked(state, tracker) {
				ids = append(ids, threadID)
				break
			}
		}
	}
	sort.Strings(ids)
	return ids
}
