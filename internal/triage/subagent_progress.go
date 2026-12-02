package triage

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// Live subagent progress (docs/specs/agent-visibility.md).
//
// A running subagent's counters — tool count, token spend, elapsed,
// current activity line — are live UI state, never history: Claude
// emits a `task_progress` tick after every tool round and Codex a
// `thread/tokenUsage/updated` per child turn (a Codex child's tool count
// is triage's own, codex_execution_tools.go), and persisting each tick
// would write a row per round for work the provider already records.
// Triage therefore holds the LATEST tick per launch in memory, fans it
// out on `provider:subagent_progress`, and persists only the FINAL
// numbers when the launch reaches its terminal, onto the record that
// settles it (see persistSubagentFinalProgress):
//
//   - an AWAITED launch settles in place, so its own row carries them;
//   - a DETACHED launch (background Claude agent, Codex spawn) never
//     changes after the spawn; its completion record carries them.
//
// This is coordination state in the same class as pendingApprovals and
// pendingWakeupByThread, not a read model: nothing is derived from it,
// it is replaced wholesale by every tick, and it dies with the session
// (cleanupThread / MarkThreadActive sweep the thread's entries, since a
// replacement process never carries the previous process's tasks).

const (
	// subagentProgressMetaKey is the meta key the final numbers persist
	// under (a provider.SubagentProgressMeta object) on the record that
	// settles the launch.
	subagentProgressMetaKey = "subagentProgress"
	// subagentBackgroundedAtMetaKey is the launch-row meta key stamped with
	// the epoch-ms timestamp at which a FOREGROUND agent was moved to the
	// background mid-flight — the point its sidechain streaming stopped.
	subagentBackgroundedAtMetaKey = "subagentBackgroundedAt"
)

// SubagentProgressEvent is the `provider:subagent_progress` payload.
type SubagentProgressEvent struct {
	CodexAgent *store.Item `json:"codexAgent,omitempty"`
	ThreadID   string      `json:"threadId"`
	// ItemID is the launch tool_use the progress belongs to.
	ItemID string `json:"itemId"`
	// ParentID is the launch's own parent tool_use ("" at top level), so a
	// consumer can attribute a nested agent's tick without a row lookup.
	ParentID  string                        `json:"parentId,omitempty"`
	Progress  provider.SubagentProgressMeta `json:"progress"`
	UpdatedAt int64                         `json:"updatedAt"`
}

func (e SubagentProgressEvent) EventThreadID() string    { return e.ThreadID }
func (e SubagentProgressEvent) EventScopeRootID() string { return e.ParentID }

// handleSubagentProgress merges a tick into the launch's live entry and
// fans the merged state out. Merge, not replace: every field is
// cumulative and a provider that cannot report one leaves it zero, so
// replacing would zero Claude's tool count on a tick that carried only
// tokens.
func (r *Router) handleSubagentProgress(evt provider.ProviderEvent) error {
	itemID := strings.TrimSpace(evt.ItemID)
	if itemID == "" {
		return nil
	}
	var tick provider.SubagentProgressMeta
	if len(evt.Meta) > 0 {
		if err := json.Unmarshal(evt.Meta, &tick); err != nil {
			return fmt.Errorf("triage: decode subagent progress meta for %s/%s: %w", evt.ThreadID, itemID, err)
		}
	}
	merged, applied := r.mergeLiveSubagentProgress(evt.ThreadID, itemID, tick, evt.SessionToken)
	if !applied {
		return nil
	}

	r.emit(SubagentProgressChannel.With(SubagentProgressEvent{
		ThreadID:  evt.ThreadID,
		ItemID:    itemID,
		ParentID:  eventParentID(evt),
		Progress:  merged,
		UpdatedAt: eventTimestampMillis(evt),
	}))
	return nil
}

const subagentProgressCap = 4096

// mergeLiveSubagentProgress merges a tick into the launch's live entry
// and returns the merged state. The terminal paths use it too: a final
// counter that cannot land yet (a background launch whose completion
// record is still to be written) waits in the live entry, which is the
// one place the completion writer reads.
// A tick from a retired session merges nothing: the replacement's live
// entries are its own.
func (r *Router) mergeLiveSubagentProgress(threadID, itemID string, tick provider.SubagentProgressMeta, sessionToken string) (provider.SubagentProgressMeta, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return provider.SubagentProgressMeta{}, false
	}
	merged := mergeSubagentProgress(r.state(threadID).subagentProgress[itemID], tick)
	r.putLiveSubagentProgressLocked(threadID, itemID, merged)
	return merged, true
}

// putLiveSubagentProgressLocked stores a launch's live entry. Callers
// hold r.mu.
func (r *Router) putLiveSubagentProgressLocked(threadID, itemID string, progress provider.SubagentProgressMeta) {
	st := r.state(threadID)
	if len(st.subagentProgress) >= subagentProgressCap {
		if _, present := st.subagentProgress[itemID]; !present {
			// Bounded like the parser's task map: a runaway session must
			// not grow router memory without limit. Dropping the oldest
			// would need ordering state for a case that never happens in
			// practice (the cap is far above any real agent fan-out), so
			// the map resets and live cards re-fill on the next tick.
			log.Printf("triage: subagent progress map hit cap %d; resetting", subagentProgressCap)
			st.subagentProgress = nil
		}
	}
	if st.subagentProgress == nil {
		st.subagentProgress = make(map[string]provider.SubagentProgressMeta)
	}
	st.subagentProgress[itemID] = progress
}

func mergeSubagentProgress(base, tick provider.SubagentProgressMeta) provider.SubagentProgressMeta {
	out := base
	if tick.TaskID != "" {
		out.TaskID = tick.TaskID
	}
	if tick.ToolUses > out.ToolUses {
		out.ToolUses = tick.ToolUses
	}
	// Latest wins, not max. Codex's figure is cumulative and can only
	// grow, so the two rules agree there. CLAUDE's cannot: its
	// task_progress number is LATEST input plus all output (see
	// provider.SubagentProgressMeta), so an agent that compacts its own
	// context legitimately reports a SMALLER one afterwards, and a max
	// merge would pin the card to the pre-compaction peak for the rest of
	// the run while Claude's own UI moved on. Latest also lets a
	// terminal's authoritative usage correct an earlier, larger tick.
	// Zero still means "this provider did not report it", which is what
	// the guard is for — the other counters here are genuinely monotonic
	// and keep their max.
	if tick.TotalTokens > 0 {
		out.TotalTokens = tick.TotalTokens
	}
	if tick.DurationMs > out.DurationMs {
		out.DurationMs = tick.DurationMs
	}
	if tick.Activity != "" {
		out.Activity = tick.Activity
	}
	if tick.LastToolName != "" {
		out.LastToolName = tick.LastToolName
	}
	if tick.AgentType != "" {
		out.AgentType = tick.AgentType
	}
	if tick.Summary != "" {
		out.Summary = tick.Summary
	}
	return out
}

// TakeSubagentProgress returns and clears the launch's latest live
// progress. Single consumer: the terminal path that persists the final
// numbers onto the launch row (persistSubagentFinalProgress). ok=false
// when no tick was ever seen for the launch.
func (r *Router) TakeSubagentProgress(threadID, itemID string) (provider.SubagentProgressMeta, bool) {
	if r == nil {
		return provider.SubagentProgressMeta{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return provider.SubagentProgressMeta{}, false
	}
	progress, ok := st.subagentProgress[itemID]
	if ok {
		delete(st.subagentProgress, itemID)
	}
	return progress, ok
}

// LiveSubagentProgress returns the thread's live progress entries, one per
// launch, as the provider:subagent_progress frames last carried them: a
// client that starts watching the thread reads them instead of waiting
// for each agent's next tick. UpdatedAt is zero: an entry holds the
// merged counters, not the time of the tick.
func (r *Router) LiveSubagentProgress(threadID string) []SubagentProgressEvent {
	out := []SubagentProgressEvent{}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return out
	}
	for itemID, progress := range st.subagentProgress {
		out = append(out, SubagentProgressEvent{ThreadID: threadID, ItemID: itemID, Progress: progress})
	}
	slices.SortFunc(out, func(a, b SubagentProgressEvent) int { return strings.Compare(a.ItemID, b.ItemID) })
	return out
}

// PeekSubagentProgress is the read-only companion of TakeSubagentProgress.
func (r *Router) PeekSubagentProgress(threadID, itemID string) (provider.SubagentProgressMeta, bool) {
	if r == nil {
		return provider.SubagentProgressMeta{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return provider.SubagentProgressMeta{}, false
	}
	progress, ok := st.subagentProgress[itemID]
	return progress, ok
}

// persistSubagentFinalProgress folds the launch's last live tick, plus
// any authoritative final counters the terminal itself carried (Claude's
// task_notification `usage`), into the record that settles the launch,
// under subagentProgressMetaKey. A launch with no tick and no final
// counters is left untouched.
//
// Which record depends on how the launch runs (docs/specs/agent-visibility.md
// §Immutable agent history):
//
//   - AWAITED: the launch row itself settles, so the numbers land on it
//     and the patch is emitted. Callers: the inline tool completion and
//     the authoritative task_notification for a foreground task.
//   - DETACHED (is_background): the launch row is the immutable spawn
//     event and never changes; the numbers belong to the completion
//     sibling. When that sibling already exists, it is patched here;
//     until it exists the counters wait in the live entry, and
//     completionMetaWithFinalProgress folds them in at the sibling's
//     write. A Codex spawn is detached by construction and its child
//     terminal snapshots the live entry itself
//     (codex_background_subagents.go), so it is left alone here.
//
// Idempotent and order-free across the terminal paths: the settling
// record's own subagentProgress is the merge base, so a task_updated
// terminal (live tick only) followed by a task_notification
// (authoritative usage) lands the same final numbers as the reverse
// order.
func (r *Router) persistSubagentFinalProgress(launch store.Item, final provider.SubagentProgressMeta, sessionToken string) error {
	if isCodexSpawnAgentLaunch(launch, nil) {
		return nil
	}
	if launch.IsBackground {
		if final != (provider.SubagentProgressMeta{}) {
			r.mergeLiveSubagentProgress(launch.ThreadID, launch.ID, final, sessionToken)
		}
		completionID := ToolCompletionID(launch.ID)
		lock := r.drainLock(launch.ThreadID)
		lock.Lock()
		r.mu.Lock()
		if st := r.threadStateIfPresent(launch.ThreadID); st != nil {
			for i := len(st.interruptQueue) - 1; i >= 0; i-- {
				if queued := &st.interruptQueue[i]; queued.item.ID == completionID {
					live := st.subagentProgress[launch.ID]
					if meta, changed := completionMetaFoldProgress(launch.ID, queued.item.Meta, live); changed {
						queued.item.Meta = meta
					}
					delete(st.subagentProgress, launch.ID)
					r.mu.Unlock()
					lock.Unlock()
					return nil
				}
			}
		}
		r.mu.Unlock()
		completion, found, err := r.store.GetThreadItemForWrite(launch.ThreadID, completionID)
		lock.Unlock()
		if err != nil {
			return fmt.Errorf("triage: final subagent progress completion lookup %s: %w", completionID, err)
		}
		if !found {
			// The sibling write folds the live entry in.
			return nil
		}
		if meta, changed := r.completionMetaWithFinalProgress(launch, completion.Meta); changed {
			if err := r.persistItemFieldsAndPatch(completion, store.ItemPartialUpdate{Meta: &meta}); err != nil {
				return err
			}
		}
		r.TakeSubagentProgress(launch.ThreadID, launch.ID)
		return nil
	}
	base := persistedSubagentProgress(launch.Meta)
	live, _ := r.TakeSubagentProgress(launch.ThreadID, launch.ID)
	merged := mergeSubagentProgress(mergeSubagentProgress(base, live), final)
	if merged == (provider.SubagentProgressMeta{}) {
		return nil
	}
	merged.Activity = ""
	encoded, err := json.Marshal(map[string]any{subagentProgressMetaKey: merged})
	if err != nil {
		return fmt.Errorf("triage: marshal final subagent progress for %s: %w", launch.ID, err)
	}
	// The merge base is the stored meta: the launch a caller holds was
	// read with its card served in it.
	stored, found, err := r.store.GetThreadItemForWrite(launch.ThreadID, launch.ID)
	if err != nil {
		return fmt.Errorf("triage: final subagent progress launch lookup %s: %w", launch.ID, err)
	}
	if !found {
		return nil
	}
	meta := mergeItemMetaJSON(stored.Meta, encoded)
	return r.persistItemFieldsAndPatch(stored, store.ItemPartialUpdate{Meta: &meta})
}

// completionMetaWithFinalProgress folds a detached launch's live entry
// over the final numbers a completion record already carries and
// returns the record's meta with the result under subagentProgressMetaKey.
// changed=false when there is nothing to write (no live entry and no
// persisted numbers, or the fold changes nothing). It only reads the live
// entry: the caller consumes it with TakeSubagentProgress once the record
// is durable, so a failed write leaves the counters for the next terminal.
func (r *Router) completionMetaWithFinalProgress(launch store.Item, completionMeta string) (string, bool) {
	live, _ := r.PeekSubagentProgress(launch.ThreadID, launch.ID)
	return completionMetaFoldProgress(launch.ID, completionMeta, live)
}

func completionMetaFoldProgress(launchID, completionMeta string, live provider.SubagentProgressMeta) (string, bool) {
	base := persistedSubagentProgress(completionMeta)
	merged := mergeSubagentProgress(base, live)
	merged.Activity = ""
	if merged == (provider.SubagentProgressMeta{}) || merged == base {
		return completionMeta, false
	}
	encoded, err := json.Marshal(map[string]any{subagentProgressMetaKey: merged})
	if err != nil {
		log.Printf("triage: marshal final subagent progress for %s: %v", launchID, err)
		return completionMeta, false
	}
	return mergeItemMetaJSON(completionMeta, encoded), true
}

// persistedSubagentProgress reads the final numbers already on a
// record's meta (zero value when absent or unreadable).
func persistedSubagentProgress(meta string) provider.SubagentProgressMeta {
	if strings.TrimSpace(meta) == "" {
		return provider.SubagentProgressMeta{}
	}
	var decoded struct {
		Progress provider.SubagentProgressMeta `json:"subagentProgress"`
	}
	if err := json.Unmarshal([]byte(meta), &decoded); err != nil {
		return provider.SubagentProgressMeta{}
	}
	return decoded.Progress
}

// withSubagentToolUses sets the tool count of the final numbers on a
// record's meta and keeps its other counters.
func withSubagentToolUses(meta string, tools int) (string, error) {
	progress := persistedSubagentProgress(meta)
	if progress.ToolUses == tools {
		return meta, nil
	}
	progress.ToolUses = tools
	encoded, err := json.Marshal(map[string]any{subagentProgressMetaKey: progress})
	if err != nil {
		return "", err
	}
	return mergeItemMetaJSON(meta, encoded), nil
}

// handleSubagentBackgrounded stamps the launch row as backgrounded
// mid-flight: IsBackground flips (the async-ack tool_result that follows
// also does this, but the patch is the earlier and the only typed
// statement) and the cut timestamp lands in meta as the durable fact that
// this launch changed from foreground to detached execution. The launch
// joins the background listings with this write, so the refetch nudge
// follows it.
func (r *Router) handleSubagentBackgrounded(evt provider.ProviderEvent) error {
	itemID := strings.TrimSpace(evt.ItemID)
	if itemID == "" {
		return nil
	}
	// Read for write: the launch is an agent anchor, and a plain read
	// serves its card in the meta, which the write below would freeze.
	launch, found, err := r.store.GetThreadItemForWrite(evt.ThreadID, itemID)
	if err != nil {
		return fmt.Errorf("triage: subagent backgrounded lookup %s: %w", itemID, err)
	}
	if !found || launch.Kind != itemKindToolCall {
		log.Printf("triage: subagent_backgrounded for unknown launch thread=%s item=%s", evt.ThreadID, itemID)
		return nil
	}
	var existing map[string]any
	if strings.TrimSpace(launch.Meta) != "" {
		if err := json.Unmarshal([]byte(launch.Meta), &existing); err == nil {
			if _, stamped := existing[subagentBackgroundedAtMetaKey]; stamped {
				return nil
			}
		}
	}
	now := eventTimestampMillis(evt)
	encoded, err := json.Marshal(map[string]any{subagentBackgroundedAtMetaKey: now})
	if err != nil {
		return fmt.Errorf("triage: marshal subagent backgrounded stamp for %s: %w", itemID, err)
	}
	launch.Meta = mergeItemMetaJSON(launch.Meta, encoded)
	launch.IsBackground = true
	launch.UpdatedAt = now
	if err := r.persistItem(launch, nil); err != nil {
		return err
	}
	r.emitBackgroundTasksChangedNudge(evt.ThreadID)
	return nil
}

// handleBackgroundTasksChanged forwards the provider's level signal as the
// nudge: its readers refresh on any frame, so it names only the thread.
// The tray's rows move with the writes that record each task's launch and
// terminal, which announce them (background_tray.go).
func (r *Router) handleBackgroundTasksChanged(evt provider.ProviderEvent) error {
	r.emitBackgroundTasksChangedNudge(evt.ThreadID)
	return nil
}
