package triage

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// codex_background_exec.go — the unified-exec half of the Codex background
// projection: the per-process trackers behind the running-task tray, the
// wire-typed backgrounding stamp and the
// command history a typed `item/completed` persists.
//
// The authorization rule it implements is invariant 25's first signal: a
// unifiedExec item is tray-visible from its start, but only a typed empty
// `write_stdin` poll against its process makes it a BACKGROUND task. Nothing
// here may infer that from event ordering.
//
// The spawn/subagent half lives in codex_background_subagents.go and its
// codex_background_mailbox.go / codex_background_activity.go siblings; the
// shared per-thread state, the two tool-lifecycle entry points that dispatch
// into both, and the file-level doc are in codex_background.go.

// unifiedExecTracker is the per-thread per-launchID state tracked for
// Codex unified exec command executions. Unlike Claude background
// tasks, these rows are not timeline history while they are live:
// they first appear only in the running-task tray. Typed item/completed removes
// the tracker; it persists the normal command row on the agent's turn for an
// agent's command, and for a top-level one only while a Codex wire round is
// still active. Empty write_stdin polls update background process state only.
type unifiedExecTracker struct {
	backgrounded bool
	launchID     string
	processID    string
	command      string
	summary      string
	parentID     string
	// agentThreadID is the Codex thread that runs an agent's command. Each
	// Codex thread holds its own processes, so a Stop and a clean of the
	// command name this thread. Empty for a top-level command, and for a
	// parented one the provider named no thread for (a code review's).
	agentThreadID string
	// ended marks a command Codex no longer runs though it reported no
	// completion: its agent's thread closed (endCodexAgentCommands), or a
	// terminate found no such process (EndCodexCommand). It is no longer
	// live work; the tracker stays only so a completion Codex still writes
	// saves the command's row.
	ended bool
	// executionTurnID is the agent turn that started an agent's command:
	// Codex stamps the command's start and its exit with it
	// (codex_execution_turn_id on the saved rows). Empty for a top-level
	// command.
	executionTurnID string
	status          string
	exitCode        int
	meta            json.RawMessage
	output          cappedCommandOutput
	createdAt       int64
	updatedAt       int64
}

type cappedCommandOutput struct {
	data  []byte
	ring  bool
	start int
	size  int
}

const (
	codexExecResultRunning = "running"
	codexExecResultExited  = "exited"
)

type codexExecResultMeta struct {
	ProcessID string `json:"process_id"`
	Result    string `json:"result"`
	Command   string `json:"command"`
}

func codexCommandFromMeta(raw json.RawMessage) string {
	var parsed struct {
		Command string `json:"command"`
		Input   struct {
			Command string `json:"command"`
		} `json:"input"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &parsed) != nil {
		return ""
	}
	if strings.TrimSpace(parsed.Command) != "" {
		return parsed.Command
	}
	return parsed.Input.Command
}

// codexLiveUnifiedExecMeta builds the transient tray row's meta. It is an
// ALLOWLIST, not a passthrough of the provider blob: raw Codex item meta
// stays off the wire, and a field earns a place here only when a renderer
// or a user affordance needs it.
//
//   - `source` is the wire-typed background-terminal marker
//     (invariant 25) every consumer branches on.
//   - `command` backs the command row's full-command hover text.
//   - `process_id` is the handle `thread/backgroundTerminals/terminate`
//     joins on, so it is what the tray's per-row Stop button targets.
//     It is empty until the wire names it; the row simply has no stop
//     affordance until then.
func codexLiveUnifiedExecMeta(command, processID string) string {
	meta := map[string]any{
		"source": "unifiedExecStartup",
	}
	if trimmed := strings.TrimSpace(command); trimmed != "" {
		meta["command"] = trimmed
	}
	if trimmed := strings.TrimSpace(processID); trimmed != "" {
		meta["process_id"] = trimmed
	}
	encoded, err := json.Marshal(meta)
	if err != nil {
		return `{"source":"unifiedExecStartup"}`
	}
	return string(encoded)
}

func codexExitCodeFromMeta(raw json.RawMessage) int {
	var parsed struct {
		ExitCode      int `json:"exitCode"`
		ExitCodeSnake int `json:"exit_code"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &parsed) != nil {
		return 0
	}
	if parsed.ExitCode != 0 {
		return parsed.ExitCode
	}
	return parsed.ExitCodeSnake
}

func addCodexWaitCarrierMeta(raw json.RawMessage, waitCarrierID string) json.RawMessage {
	waitCarrierID = strings.TrimSpace(waitCarrierID)
	if waitCarrierID == "" {
		return raw
	}
	extra, err := json.Marshal(map[string]any{"wait_carrier_id": waitCarrierID})
	if err != nil {
		return raw
	}
	return mergeRawJSONObject(raw, extra)
}

func (o *cappedCommandOutput) Append(delta string) {
	if delta == "" {
		return
	}
	if len(delta) >= codexLiveCommandOutputMaxBytes {
		o.data = []byte(delta[len(delta)-codexLiveCommandOutputMaxBytes:])
		o.ring = false
		o.start = 0
		o.size = len(o.data)
		return
	}
	if !o.ring && o.size+len(delta) <= codexLiveCommandOutputMaxBytes {
		o.data = append(o.data, delta...)
		o.size = len(o.data)
		return
	}
	if !o.ring {
		next := make([]byte, codexLiveCommandOutputMaxBytes)
		copy(next, o.data)
		o.data = next
		o.ring = true
		o.start = 0
	}
	for i := 0; i < len(delta); i++ {
		if o.size < codexLiveCommandOutputMaxBytes {
			pos := (o.start + o.size) % codexLiveCommandOutputMaxBytes
			o.data[pos] = delta[i]
			o.size++
			continue
		}
		o.data[o.start] = delta[i]
		o.start = (o.start + 1) % codexLiveCommandOutputMaxBytes
	}
}

func (o *cappedCommandOutput) Replace(output string) {
	*o = cappedCommandOutput{}
	o.Append(output)
}

func (o cappedCommandOutput) String() string {
	if o.size == 0 {
		return ""
	}
	if !o.ring {
		return string(o.data[:o.size])
	}
	out := make([]byte, o.size)
	first := copy(out, o.data[o.start:])
	copy(out[first:], o.data[:o.size-first])
	return string(out)
}

func (o cappedCommandOutput) Bytes() []byte {
	if o.size == 0 {
		return nil
	}
	if !o.ring {
		out := make([]byte, o.size)
		copy(out, o.data[:o.size])
		return out
	}
	out := make([]byte, o.size)
	first := copy(out, o.data[o.start:])
	copy(out[first:], o.data[:o.size-first])
	return out
}

func (o cappedCommandOutput) Empty() bool {
	return o.size == 0
}

func markCodexUnifiedExecTrackerYieldedLocked(state *codexBackgroundState, tracker *unifiedExecTracker, now int64) bool {
	if state == nil || tracker == nil || tracker.backgrounded {
		return false
	}
	tracker.backgrounded = true
	tracker.updatedAt = now
	return true
}

func (r *Router) markCodexUnifiedExecProcessBackgrounded(threadID, processID string) {
	processID = strings.TrimSpace(processID)
	if processID == "" {
		return
	}
	changed := false
	r.mu.Lock()
	state := r.codexBackgroundIfPresent(threadID)
	if state != nil {
		tracker := codexUnifiedExecTrackerByProcessLocked(state, processID)
		if tracker == nil {
			tracker = codexFirstUnboundUnifiedExecTrackerLocked(state)
			if tracker != nil {
				rebindCodexUnifiedExecProcessLocked(state, tracker, processID)
			}
		}
		if markCodexUnifiedExecTrackerYieldedLocked(state, tracker, time.Now().UnixMilli()) {
			changed = true
		}
	}
	r.mu.Unlock()
	if changed {
		r.emitCodexBackgroundChanged(threadID)
	}
}

func codexUnifiedExecTrackerByProcessLocked(state *codexBackgroundState, processID string) *unifiedExecTracker {
	processID = strings.TrimSpace(processID)
	if state == nil || processID == "" {
		return nil
	}
	if launchID := state.unifiedExecByProcess[processID]; launchID != "" {
		if tracker := state.unifiedExec[launchID]; tracker != nil {
			if tracker.processID == "" {
				tracker.processID = processID
			}
			if tracker.processID == processID {
				return tracker
			}
		}
		delete(state.unifiedExecByProcess, processID)
	}
	for _, tracker := range state.unifiedExec {
		if tracker != nil && !tracker.ended && tracker.processID == processID {
			state.unifiedExecByProcess[processID] = tracker.launchID
			return tracker
		}
	}
	return nil
}

func codexFirstUnboundUnifiedExecTrackerLocked(state *codexBackgroundState) *unifiedExecTracker {
	if state == nil {
		return nil
	}
	for _, tracker := range state.unifiedExec {
		if tracker != nil && !tracker.ended && tracker.processID == "" {
			return tracker
		}
	}
	return nil
}

func (r *Router) hasCodexBackgroundTerminalForProcess(threadID, processID string) bool {
	processID = strings.TrimSpace(processID)
	if processID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.codexBackgroundIfPresent(threadID)
	if state == nil {
		return false
	}
	tracker := codexUnifiedExecTrackerByProcessLocked(state, processID)
	return tracker != nil && tracker.backgrounded
}

func (r *Router) codexTerminalSummaryForProcess(threadID, processID string) string {
	processID = strings.TrimSpace(processID)
	if processID == "" {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.codexBackgroundIfPresent(threadID)
	if state == nil {
		return ""
	}
	launchID := state.unifiedExecByProcess[processID]
	tracker := state.unifiedExec[launchID]
	if tracker == nil {
		return ""
	}
	return tracker.summary
}

func (r *Router) codexTerminalCommandForProcess(threadID, processID string) string {
	processID = strings.TrimSpace(processID)
	if processID == "" {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.codexBackgroundIfPresent(threadID)
	if state == nil {
		return ""
	}
	launchID := state.unifiedExecByProcess[processID]
	tracker := state.unifiedExec[launchID]
	if tracker == nil {
		return ""
	}
	return strings.TrimSpace(tracker.command)
}

func rebindCodexUnifiedExecProcessLocked(state *codexBackgroundState, tracker *unifiedExecTracker, processID string) {
	processID = strings.TrimSpace(processID)
	if state == nil || tracker == nil || processID == "" || tracker.processID == processID {
		return
	}
	if tracker.processID != "" {
		delete(state.unifiedExecByProcess, tracker.processID)
	}
	tracker.processID = processID
	state.unifiedExecByProcess[processID] = tracker.launchID
}

func decodeCodexExecResultMeta(raw json.RawMessage) codexExecResultMeta {
	var decoded codexExecResultMeta
	if len(raw) == 0 {
		return decoded
	}
	_ = json.Unmarshal(raw, &decoded)
	decoded.ProcessID = strings.TrimSpace(decoded.ProcessID)
	decoded.Result = strings.TrimSpace(decoded.Result)
	decoded.Command = strings.TrimSpace(decoded.Command)
	return decoded
}

// handleCodexExecResult records the model-visible result of the original
// exec_command call. Codex TUI does not use this raw model transcript to decide
// whether command history is visible; typed item/completed owns that. We keep
// the signal only to enrich the live process tracker when it arrives.
func (r *Router) handleCodexExecResult(evt provider.ProviderEvent) error {
	meta := decodeCodexExecResultMeta(evt.Meta)
	itemID := strings.TrimSpace(evt.ItemID)
	if itemID == "" || meta.Result == "" {
		return nil
	}

	r.mu.Lock()
	state := r.codexBackgroundIfPresent(evt.ThreadID)
	if state != nil {
		tracker := state.unifiedExec[itemID]
		if tracker == nil && meta.ProcessID != "" {
			tracker = codexUnifiedExecTrackerByProcessLocked(state, meta.ProcessID)
		}
		if tracker != nil {
			rebindCodexUnifiedExecProcessLocked(state, tracker, meta.ProcessID)
			if meta.Command != "" {
				tracker.command = meta.Command
			}
			tracker.meta = mergeRawJSONObject(tracker.meta, evt.Meta)
			tracker.updatedAt = eventTimestampMillis(evt)
		}
	}
	r.mu.Unlock()
	return nil
}

func removeCodexUnifiedExecTrackerLocked(state *codexBackgroundState, tracker *unifiedExecTracker) {
	if state == nil || tracker == nil {
		return
	}
	if tracker.processID != "" {
		delete(state.unifiedExecByProcess, tracker.processID)
	}
	delete(state.unifiedExec, tracker.launchID)
}

// endCodexAgentCommands ends the commands the agent threads in agentThreadIDs
// run: those threads closed. A Codex thread's shutdown terminates every
// process it holds (codex-rs shutdown_session_runtime calls
// terminate_all_processes), and nothing routes a closed thread's frames here,
// so the close is the last evidence the command's end can have. Without it
// the command would stay counted until the session ended.
func (r *Router) endCodexAgentCommands(threadID, sessionToken string, agentThreadIDs ...string) {
	ended := false
	r.mu.Lock()
	state := r.codexBackgroundIfPresent(threadID)
	if state != nil && !r.frameRetiredLocked(threadID, sessionToken) {
		for _, tracker := range state.unifiedExec {
			if tracker != nil && tracker.agentThreadID != "" && slices.Contains(agentThreadIDs, tracker.agentThreadID) &&
				endCodexCommandLocked(state, tracker) {
				ended = true
			}
		}
	}
	r.mu.Unlock()
	if ended {
		r.emitCodexBackgroundChanged(threadID)
	}
}

// EndCodexCommand ends one command Codex answered it does not run: a
// terminate found no such process in the table of the thread that ran it.
// Codex promises no completion for it, so that answer is the last evidence
// of its end.
func (r *Router) EndCodexCommand(threadID, launchID string) {
	r.mu.Lock()
	state := r.codexBackgroundIfPresent(threadID)
	ended := state != nil && endCodexCommandLocked(state, state.unifiedExec[launchID])
	r.mu.Unlock()
	if ended {
		r.emitCodexBackgroundChanged(threadID)
	}
}

// endCodexCommandLocked marks tracker ended and releases what only a
// running command needs. It reports whether the tracker changed.
func endCodexCommandLocked(state *codexBackgroundState, tracker *unifiedExecTracker) bool {
	if tracker == nil || tracker.ended {
		return false
	}
	tracker.ended = true
	tracker.output = cappedCommandOutput{}
	if state.unifiedExecByProcess[tracker.processID] == tracker.launchID {
		delete(state.unifiedExecByProcess, tracker.processID)
	}
	return true
}

// observeCodexCommandOutput buffers output for live Codex unified exec
// commands and prevents the generic command-output path from creating
// ghost timeline rows for background PTYs.
func (r *Router) observeCodexCommandOutput(evt provider.ProviderEvent) bool {
	itemID := strings.TrimSpace(eventItemID(evt))
	if itemID == "" {
		return false
	}
	meta := decodeCodexItemMeta(evt.Meta)
	command := codexCommandFromMeta(evt.Meta)
	r.mu.Lock()
	state := r.codexBackgroundIfPresent(evt.ThreadID)
	if state == nil {
		r.mu.Unlock()
		return false
	}
	now := eventTimestampMillis(evt)
	tracker := state.unifiedExec[itemID]
	if tracker == nil {
		r.mu.Unlock()
		return false
	}
	rebindCodexUnifiedExecProcessLocked(state, tracker, meta.ProcessID)
	if evt.Replace {
		tracker.output.Replace(evt.Content)
	} else {
		tracker.output.Append(evt.Content)
	}
	if strings.TrimSpace(command) != "" {
		tracker.command = command
	}
	tracker.meta = mergeRawJSONObject(tracker.meta, evt.Meta)
	tracker.updatedAt = now
	r.mu.Unlock()
	return true
}

// observeCodexUnifiedExecComplete owns item/completed for tracked unified exec
// startups. Late completions always clear background process state. A
// top-level command mirrors Codex TUI: chat history only changes while the task
// indicator is running. An agent's command is always saved on its agent's turn
// (persistCodexAgentCommand). TerminalInteraction owns only explicit
// stdin interaction marker rows.
func (r *Router) observeCodexUnifiedExecComplete(evt provider.ProviderEvent) (bool, error) {
	itemID := strings.TrimSpace(eventItemID(evt))
	if itemID == "" {
		return false, nil
	}

	// Every tool completion of every provider passes here and few are a
	// tracked unified exec, so that is checked before the meta is decoded.
	r.mu.Lock()
	state := r.codexBackgroundIfPresent(evt.ThreadID)
	tracked := state != nil && state.unifiedExec[itemID] != nil
	r.mu.Unlock()
	if !tracked {
		return false, nil
	}

	meta := decodeCodexItemMeta(evt.Meta)
	command := codexCommandFromMeta(evt.Meta)
	status := codexBackgroundCompletionStatus(evt.Meta)
	exitCode := codexExitCodeFromMeta(evt.Meta)

	var tracker unifiedExecTracker
	handled := false
	r.mu.Lock()
	state = r.codexBackgroundIfPresent(evt.ThreadID)
	now := eventTimestampMillis(evt)
	if state != nil && state.unifiedExec[itemID] != nil {
		live := state.unifiedExec[itemID]
		handled = true
		live.status = status
		live.exitCode = exitCode
		live.updatedAt = now
		if strings.TrimSpace(command) != "" {
			live.command = command
		}
		live.meta = mergeRawJSONObject(live.meta, evt.Meta)
		rebindCodexUnifiedExecProcessLocked(state, live, meta.ProcessID)
		if evt.Content != "" {
			live.output.Replace(evt.Content)
		}
		if live.parentID != "" && live.executionTurnID == "" {
			live.executionTurnID = strings.TrimSpace(evt.TurnID)
		}
		tracker = *live
		removeCodexUnifiedExecTrackerLocked(state, live)
	}
	r.mu.Unlock()
	if !handled {
		return false, nil
	}
	r.emitCodexBackgroundChanged(evt.ThreadID)
	item := r.codexUnifiedExecCommandItem(evt, tracker)
	if item.ParentID != "" {
		return true, r.persistCodexAgentCommand(evt, item, tracker)
	}
	// A top-level command follows Codex TUI: it becomes history only while
	// the root's round is running.
	turnIndex, ok := r.activeRoundTurnIndex(evt.ThreadID)
	if !ok {
		return true, nil
	}
	item.TurnIndex = turnIndex
	return true, r.persistCodexUnifiedExecCommand(evt, item, tracker)
}

// persistCodexAgentCommand saves an agent's completed command under the
// agent, in the agent's turn, whether or not the root is running: the root's
// later round is not the agent's history, and reverting it must not delete
// the agent's command. A cut that removed the agent writes nothing
// (persistCodexAgentRow). The row carries the agent execution that started
// it, so only that execution's card counts it.
func (r *Router) persistCodexAgentCommand(evt provider.ProviderEvent, item store.Item, tracker unifiedExecTracker) error {
	meta, err := decodeCodexAgentMeta(item.Meta)
	if err != nil {
		return fmt.Errorf("agent command %s: %w", item.ID, err)
	}
	row := store.CodexAgentRow{
		ThreadID: item.ThreadID, ParentID: item.ParentID, ID: item.ID,
		Status: item.Status, Summary: item.Summary,
		Meta: meta, ExecutionTurnID: strings.TrimSpace(tracker.executionTurnID),
		CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt,
	}
	if output := tracker.output.String(); output != "" {
		outputEvt := evt
		outputEvt.Content = output
		row.Output = &store.CodexAgentOutput{
			Meta: BuildPayloadMeta("command_output", outputEvt), Data: []byte(output), CreatedAt: eventTimestampMillis(evt),
		}
	}
	_, _, err = r.persistCodexAgentRow(row)
	return err
}

// decodeCodexAgentMeta decodes an agent row's meta object for
// store.CodexAgentRow, which encodes it. An empty meta, the sentinel
// validJSONObjectString returns for a meta that is no object, has no
// fields, as an empty item meta is stored ({}) on every other path.
func decodeCodexAgentMeta(meta string) (map[string]json.RawMessage, error) {
	if meta == "" {
		return nil, nil
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal([]byte(meta), &decoded); err != nil {
		return nil, fmt.Errorf("decode meta: %w", err)
	}
	return decoded, nil
}

func (r *Router) codexUnifiedExecCommandItem(evt provider.ProviderEvent, tracker unifiedExecTracker) store.Item {
	meta := DecodeToolStartMeta(evt.Meta)
	summary := BuildToolCallSummary(meta, evt.ItemType)
	if strings.TrimSpace(summary) == "" {
		summary = tracker.summary
	}
	now := eventTimestampMillis(evt)
	item := store.Item{
		ID:        tracker.launchID,
		ThreadID:  evt.ThreadID,
		Kind:      itemKindToolCall,
		Role:      "assistant",
		Status:    tracker.status,
		Summary:   BuildCompletionSummary(summary, DecodeToolCompleteMeta(evt.Meta)),
		ParentID:  tracker.parentID,
		ToolName:  "command_execution",
		Meta:      validJSONObjectString(mergeRawJSONObject(tracker.meta, evt.Meta)),
		CreatedAt: tracker.createdAt,
		UpdatedAt: now,
	}
	if item.CreatedAt == 0 {
		item.CreatedAt = now
	}
	return item
}

func (r *Router) persistCodexUnifiedExecCommand(evt provider.ProviderEvent, item store.Item, tracker unifiedExecTracker) error {
	output := tracker.output.String()
	if output == "" {
		return r.persistItem(item, nil)
	}
	outputEvt := evt
	outputEvt.Content = output
	outputEvt.Replace = true
	return r.attachPayloadToItem(item, outputEvt, "command_output", item.Summary, true)
}
