package triage

import (
	"encoding/json"
	"fmt"
	"strings"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// Empty terminal polls update process state only. Non-empty stdin records a
// completed interaction without retaining potentially sensitive input bytes.

// terminalInteractionMeta is the Meta shape populated by
// buildTerminalInteractionMeta in the Codex parser. Only the fields we
// actually read are listed; unknown keys are tolerated.
type terminalInteractionMeta struct {
	ProcessID string `json:"process_id"`
	Stdin     string `json:"stdin"`
}

func decodeTerminalInteractionMeta(raw json.RawMessage) (terminalInteractionMeta, error) {
	var decoded terminalInteractionMeta
	if len(raw) == 0 {
		return decoded, nil
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return decoded, fmt.Errorf("decode terminal interaction: %w", err)
	}
	return decoded, nil
}

func (r *Router) handleTerminalInteraction(evt provider.ProviderEvent) error {
	meta, err := decodeTerminalInteractionMeta(evt.Meta)
	if err != nil {
		return err
	}
	// The notification arrives after the poll returns, potentially after its
	// turn was interrupted. Preserve process state without creating history.
	r.markCodexUnifiedExecProcessBackgrounded(evt.ThreadID, evt.ItemID, meta.ProcessID)
	if evt.Content == "" && meta.Stdin == "" {
		return nil
	}
	if !r.hasCodexBackgroundTerminalForProcess(evt.ThreadID, meta.ProcessID) {
		return nil
	}
	// An agent's interaction belongs to the agent's turn whether or not the
	// root is running, like the agent's command (persistCodexAgentCommand);
	// a top-level one is history only while a root turn is open.
	scope := eventParentID(evt)
	var turnIndex int
	if scope != "" {
		// The scope's turn names the row; the write itself checks the
		// scope and takes its turn (persistCodexAgentRow).
		link, _, err := r.lookupItemLink(evt.ThreadID, scope)
		if err != nil {
			return fmt.Errorf("terminal interaction scope %s: %w", scope, err)
		}
		turnIndex = link.turnIndex
	} else {
		open, ok := r.openTurnIndex(evt.ThreadID)
		if !ok {
			return nil
		}
		turnIndex = open
	}
	now := eventTimestampMillis(evt)
	itemID, release, err := r.reserveItemID(evt.ThreadID, func() string {
		seq := r.nextTerminalInteractionSequence(evt.ThreadID, turnIndex, meta.ProcessID)
		return fmt.Sprintf("interacted:%s:%d:%d", meta.ProcessID, turnIndex, seq)
	})
	defer release()
	if err != nil {
		return fmt.Errorf("terminal interaction id: %w", err)
	}
	metaMap := map[string]any{
		"process_id": meta.ProcessID,
		"kind":       "terminal_interaction",
		"has_stdin":  true,
	}
	if command := r.codexTerminalCommandForProcess(evt.ThreadID, meta.ProcessID); command != "" {
		metaMap["command"] = command
	}
	metaBlob, err := json.Marshal(metaMap)
	if err != nil {
		return fmt.Errorf("terminal interaction metadata: %w", err)
	}
	summary := "Interacted with background terminal"
	if command := r.codexTerminalSummaryForProcess(evt.ThreadID, meta.ProcessID); command != "" {
		summary += ": " + command
	}
	item := store.Item{
		ID:        itemID,
		ThreadID:  evt.ThreadID,
		TurnIndex: turnIndex,
		Kind:      string(provider.ItemTerminalInteraction),
		Role:      "assistant",
		Status:    statusCompleted,
		Summary:   summary,
		ParentID:  scope,
		Meta:      string(metaBlob),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if scope == "" {
		return r.persistItem(item, nil)
	}
	// The interaction belongs to the execution that wrote the stdin, which
	// Codex names on the event, not to the one that started the command.
	agentMeta, err := decodeCodexAgentMeta(item.Meta)
	if err != nil {
		return fmt.Errorf("terminal interaction %s: %w", item.ID, err)
	}
	_, _, err = r.persistCodexAgentRow(store.CodexAgentRow{
		ThreadID: item.ThreadID, ParentID: scope, ID: item.ID, Interaction: true,
		Status: item.Status, Summary: item.Summary,
		Meta: agentMeta, ExecutionTurnID: strings.TrimSpace(evt.TurnID),
		CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt,
	})
	return err
}

// nextTerminalInteractionSequence returns a monotonically-increasing counter
// per (thread, turn, processID). Stored on the Router so it survives
// clearOpenTurn and multi-result boundaries; CleanupThread drops it.
func (r *Router) nextTerminalInteractionSequence(threadID string, turnIndex int, processID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(threadID)
	if st.terminalInteractionSeq == nil {
		st.terminalInteractionSeq = make(map[string]int)
	}
	key := terminalInteractionSeqKey(turnIndex, processID)
	seq := st.terminalInteractionSeq[key]
	st.terminalInteractionSeq[key] = seq + 1
	return seq
}

// terminalInteractionSeqKey builds the key the sequence counter is stored
// under WITHIN the thread's state. Mirrors the `<turn>|<scope>` shape
// used by the other per-turn counters there.
func terminalInteractionSeqKey(turnIndex int, processID string) string {
	return fmt.Sprintf("%d|%s", turnIndex, processID)
}
