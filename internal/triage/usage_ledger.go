// Package triage — usage-ledger persistence for settled turns.
// Providers deliver per-turn per-model usage deltas on the turn-complete
// meta; this file projects them into append-only store rows. Context-meter
// state is a separate concern (usage_compaction.go).

package triage

import (
	"fmt"
	"log"
	"strings"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

const (
	maxSubagentWorkItemEntries = 256
	maxSeenSubagentUsageKeys   = 2048
)

// appendUsageLedger exchanges reported progress for final provider accounting.
func (r *Router) appendUsageLedger(evt provider.ProviderEvent, turnID string, meta turnCompleteMeta, now int64) (err error) {
	defer func() {
		if err != nil {
			r.emitUsageFailure(evt.ThreadID, err)
		}
	}()
	var own int64
	if meta.OwnUsage != nil {
		own = meta.OwnUsage.Spend()
	}
	if (len(meta.ModelUsage) == 0 && own == 0) || evt.ParentToolUseID != "" {
		return nil
	}
	rows := r.usageLedgerRows(evt, turnID, meta.ModelUsage, now)
	// The thread's own spend counts in its tally with the settlement that
	// accounts it.
	if err := r.store.AppendUsageAndReconcile(meta.UsageScope, rows, store.OwnSpend{ThreadID: evt.ThreadID, Tokens: own}); err != nil {
		return fmt.Errorf("usage accounting for %s: %w", evt.ThreadID, err)
	}
	r.throttledEmitUsage(evt.ThreadID, provider.UsageEvent{Action: "progress", ThreadID: evt.ThreadID})
	return nil
}

func (r *Router) handleUsageProgress(evt provider.ProviderEvent) (err error) {
	defer func() {
		if err != nil {
			r.emitUsageFailure(evt.ThreadID, err)
		}
	}()
	if evt.ParentToolUseID != "" {
		return nil
	}
	if evt.UsageProgress == nil {
		return fmt.Errorf("usage progress missing payload")
	}
	turnIndex, err := r.currentTurnIndex(evt.ThreadID)
	if err != nil {
		return fmt.Errorf("usage progress turn: %w", err)
	}
	progress := evt.UsageProgress
	rows := r.usageLedgerRows(evt, r.persistedTurnID(evt, turnIndex), progress.ModelUsage, eventTimestampMillis(evt))
	changed, err := r.store.PutUsageProgress(progress.Scope, progress.Segment, rows)
	if err != nil {
		return err
	}
	if changed {
		r.throttledEmitUsage(evt.ThreadID, provider.UsageEvent{Action: "progress", ThreadID: evt.ThreadID})
	}
	return nil
}

// handleSubagentUsage appends settled per-model usage deltas produced by a
// native subagent directly into usage_ledger. Unlike handleUsageProgress, rows
// land settled (so rate-table pricing prices them immediately) and add zero
// OwnSpend so thread_tallies keeps the parent thread's own spend separate.
// Turn ownership and workflow attribution are resolved from the originating
// launch or resume carrier so late child usage never bleeds into a later turn
// or loses its workflow work item, and BatchKey enforces idempotency.
func (r *Router) handleSubagentUsage(evt provider.ProviderEvent) (err error) {
	defer func() {
		if err != nil {
			r.emitUsageFailure(evt.ThreadID, err)
		}
	}()
	batch := evt.SubagentUsage
	if batch == nil || len(batch.Models) == 0 {
		return nil
	}
	batchKey := strings.TrimSpace(batch.BatchKey)
	if batchKey != "" && !r.claimSubagentUsageBatchKey(evt.ThreadID, batchKey) {
		return nil
	}

	turnID, err := r.resolveSubagentUsageTurnID(evt)
	if err != nil {
		r.unclaimSubagentUsageBatchKey(evt.ThreadID, batchKey)
		return fmt.Errorf("subagent usage turn: %w", err)
	}
	workItemID, ok := r.lookupSubagentWorkItem(evt.ThreadID, strings.TrimSpace(evt.ItemID))
	if !ok {
		workItemID = r.resolveUsageWorkItem(evt.ThreadID)
	}
	rows := r.usageLedgerRowsForWorkItem(evt, turnID, workItemID, batch.Models, eventTimestampMillis(evt))
	if err := r.store.AppendUsage(rows); err != nil {
		r.unclaimSubagentUsageBatchKey(evt.ThreadID, batchKey)
		return fmt.Errorf("subagent usage accounting for %s: %w", evt.ThreadID, err)
	}
	r.throttledEmitUsage(evt.ThreadID, provider.UsageEvent{Action: "progress", ThreadID: evt.ThreadID})
	return nil
}

func (r *Router) resolveSubagentUsageTurnID(evt provider.ProviderEvent) (string, error) {
	if itemID := strings.TrimSpace(evt.ItemID); itemID != "" {
		item, found, err := r.store.GetThreadItem(evt.ThreadID, itemID)
		if err != nil {
			log.Printf("triage: lookup subagent usage owner item %s/%s: %v", evt.ThreadID, itemID, err)
		} else if found {
			turn, turnFound, turnErr := r.store.GetTurnByThreadIndex(evt.ThreadID, item.TurnIndex)
			if turnErr != nil {
				log.Printf("triage: lookup turn %s/%d for subagent usage: %v", evt.ThreadID, item.TurnIndex, turnErr)
			} else if turnFound && strings.TrimSpace(turn.TurnID) != "" {
				return turn.TurnID, nil
			}
			if tid := strings.TrimSpace(evt.TurnID); tid != "" {
				return tid, nil
			}
			return resolveTurnID(evt, item.TurnIndex), nil
		}
	}
	if tid := strings.TrimSpace(evt.TurnID); tid != "" {
		return tid, nil
	}
	turnIndex, err := r.currentTurnIndex(evt.ThreadID)
	if err != nil {
		return "", err
	}
	return r.persistedTurnID(evt, turnIndex), nil
}

func (r *Router) resolveUsageWorkItem(threadID string) string {
	r.usageResolverMu.RLock()
	resolveWorkItem := r.usageWorkItemResolver
	r.usageResolverMu.RUnlock()
	if resolveWorkItem != nil {
		return resolveWorkItem(threadID)
	}
	return ""
}

func (r *Router) rememberSubagentWorkItem(threadID, itemID string) {
	if threadID == "" || itemID == "" {
		return
	}
	workItemID := r.resolveUsageWorkItem(threadID)
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(threadID)
	if st.subagentWorkItems == nil {
		st.subagentWorkItems = make(map[string]string, 8)
	}
	if _, exists := st.subagentWorkItems[itemID]; exists {
		return
	}
	if len(st.subagentWorkItemOrder) >= maxSubagentWorkItemEntries {
		oldest := st.subagentWorkItemOrder[0]
		st.subagentWorkItemOrder = st.subagentWorkItemOrder[1:]
		delete(st.subagentWorkItems, oldest)
	}
	st.subagentWorkItems[itemID] = workItemID
	st.subagentWorkItemOrder = append(st.subagentWorkItemOrder, itemID)
}

func (r *Router) lookupSubagentWorkItem(threadID, itemID string) (string, bool) {
	if threadID == "" || itemID == "" {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threads[threadID]
	if st == nil || st.subagentWorkItems == nil {
		return "", false
	}
	id, ok := st.subagentWorkItems[itemID]
	return id, ok
}

func (r *Router) claimSubagentUsageBatchKey(threadID, batchKey string) bool {
	if threadID == "" || batchKey == "" {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(threadID)
	if st.seenSubagentUsageKeys == nil {
		st.seenSubagentUsageKeys = make(map[string]struct{}, 16)
	}
	if _, exists := st.seenSubagentUsageKeys[batchKey]; exists {
		return false
	}
	if len(st.seenSubagentUsageOrder) >= maxSeenSubagentUsageKeys {
		oldest := st.seenSubagentUsageOrder[0]
		st.seenSubagentUsageOrder = st.seenSubagentUsageOrder[1:]
		delete(st.seenSubagentUsageKeys, oldest)
	}
	st.seenSubagentUsageKeys[batchKey] = struct{}{}
	st.seenSubagentUsageOrder = append(st.seenSubagentUsageOrder, batchKey)
	return true
}

func (r *Router) unclaimSubagentUsageBatchKey(threadID, batchKey string) {
	if threadID == "" || batchKey == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threads[threadID]
	if st == nil || st.seenSubagentUsageKeys == nil {
		return
	}
	delete(st.seenSubagentUsageKeys, batchKey)
}

func (r *Router) usageLedgerRows(evt provider.ProviderEvent, turnID string, models []provider.ModelTokenUsage, now int64) []store.UsageLedgerRow {
	return r.usageLedgerRowsForWorkItem(evt, turnID, r.resolveUsageWorkItem(evt.ThreadID), models, now)
}

func (r *Router) usageLedgerRowsForWorkItem(evt provider.ProviderEvent, turnID, workItemID string, models []provider.ModelTokenUsage, now int64) []store.UsageLedgerRow {
	attribution, err := r.store.GetThreadContextSettings(evt.ThreadID)
	if err != nil {
		// Thread row unavailable (already deleted mid-settle). Persist
		// unattributed rather than dropping spend.
		log.Printf("triage: usage ledger attribution for %s: %v", evt.ThreadID, err)
	}

	rows := make([]store.UsageLedgerRow, 0, len(models))
	for _, m := range models {
		source := ""
		if m.CostReported {
			source = "wire"
		}
		rows = append(rows, store.UsageLedgerRow{
			CreatedAt:                now,
			ThreadID:                 evt.ThreadID,
			ProjectID:                attribution.ProjectID,
			WorkItemID:               workItemID,
			TurnID:                   turnID,
			Provider:                 provider.UsageProviderFamily(attribution.Provider),
			Model:                    m.Model,
			AccountingModel:          m.AccountingModel,
			InputTokens:              m.InputTokens,
			OutputTokens:             m.OutputTokens,
			CacheReadInputTokens:     m.CacheReadInputTokens,
			CacheCreationInputTokens: m.CacheCreationInputTokens,
			ReasoningOutputTokens:    m.ReasoningOutputTokens,
			CostUSD:                  m.TotalCostUSD,
			CostSource:               source,
		})
	}
	return rows
}

func (r *Router) emitUsageFailure(threadID string, err error) {
	log.Printf("triage: persist reported usage for %s: %v", threadID, err)
	r.throttledEmitUsage(threadID, provider.UsageEvent{Action: "progress", ThreadID: threadID,
		Error: "Reported usage could not be saved. Totals may be incomplete."})
}
