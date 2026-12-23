package triage

import (
	"errors"
	"fmt"
	"log"
	"time"

	"agent-overflow/internal/store"
)

// Agent-owned rows (docs/architecture/turn-lifecycle.md, §Agent-owned
// rows). A background agent owns every row under its transcript root,
// whichever turn wrote it. A turn's end, a Stop and the crash sweep settle
// only the rows no agent owns; the agent's end settles its own: its
// completion sibling is written with store.UpsertAgentEnd, which settles
// every row the agent left open in the same transaction. The agent's open
// prompts are its own the same way (agent_requests.go).

// agentEnd is what persisting an agent's completion sibling does to the
// rows the agent left open.
type agentEnd struct {
	// rootID is the agent's transcript root, where every round's rows
	// are parented.
	rootID string
	// streamStatus is what the agent's streaming rows settle to
	// (settleAgentStreams).
	streamStatus string
	rule         store.AgentEndRule
}

// AgentEndRuleFor is what an agent's end with a completion sibling of
// status and source makes of the rows the agent left open. A completed
// agent's open text completes and a tool call it left running reads as a
// turn's unresolved tool does. A stopped agent's rows read "stopped"; an
// agent that failed, or died with its session, leaves them "interrupted",
// as a crashed turn does. The store's v124 phase applies the same rule
// (store.DeferredHost).
func AgentEndRuleFor(status, source string) store.AgentEndRule {
	switch {
	case status == statusCompleted:
		return store.AgentEndRule{StreamingCompletes: true, Summarise: ForceCloseSummary}
	case status == statusKilled && source != "session_died":
		return store.AgentEndRule{Summarise: stoppedSummary}
	default:
		return store.AgentEndRule{Summarise: interruptedSummary}
	}
}

// newAgentEnd is the end an agent's completion status and source make.
func newAgentEnd(rootID, status, source string) agentEnd {
	end := agentEnd{rootID: rootID, streamStatus: statusErrored, rule: AgentEndRuleFor(status, source)}
	if end.rule.StreamingCompletes {
		end.streamStatus = statusCompleted
	}
	return end
}

// persistAgentEndLocked writes an agent's completion sibling and ends the
// agent; the caller holds the thread's drain lock. The agent's streaming
// rows settle first (settleAgentStreams); the rows queued behind them
// persist next, since they precede the end; then the sibling is written
// with every row still open under the agent settled in its transaction.
// The prompts the agent left open end with it. A failed stream settle
// does not hold the sibling back: the store settles that row with it.
//
// committed reports whether UpsertAgentEnd durably committed the agent-end
// sibling. When committed is true, any non-nil error is an ancillary stream,
// queue, request, or flush error that must be reported without re-queueing
// the already-committed agent end (replaying UpsertAgentEnd would re-settle
// later resumed work under the same transcript root).
func (r *Router) persistAgentEndLocked(item store.Item, payload *store.Payload, end agentEnd) (committed bool, err error) {
	threadID := item.ThreadID
	streamErr := r.settleAgentStreams(threadID, end)
	queueErr := r.drainQueueLocked(threadID, false, idleScopeRow)
	requestErr := r.settleAgentRequests(threadID, end.rootID)

	if item.ParentID != "" {
		if dropped, reason := r.shouldDropParentID(threadID, item.ID, item.ParentID); dropped {
			log.Printf("triage: dropping parent_id %q on item %s: %s", item.ParentID, item.ID, reason)
			item.ParentID = ""
		}
	}
	r.markPostsRow(&item)
	persisted, settled, upsertErr := r.store.UpsertAgentEnd(item, payload, end.rootID, end.rule, time.Now().UnixMilli())
	if upsertErr != nil {
		return false, errors.Join(streamErr, queueErr, requestErr, fmt.Errorf("end agent %s/%s: %w", threadID, end.rootID, upsertErr))
	}
	rows := make([]store.Item, 0, 1+len(settled))
	rows = append(rows, persisted)
	for _, row := range settled {
		rows = append(rows, row.Item)
	}
	r.emitItemUpserts(threadID, rows)
	var flushErrs []error
	for _, row := range settled {
		if err := r.flushAndDropStreamingItem(threadID, row.Item.ID); err != nil {
			flushErrs = append(flushErrs, fmt.Errorf("flush settled agent item %s/%s: %w", threadID, row.Item.ID, err))
		}
	}
	for _, row := range rows {
		r.telemetry.itemPersisted(row.Kind)
	}
	if payload != nil {
		r.telemetry.payloadPersisted(payload.Kind)
	}
	return true, errors.Join(streamErr, queueErr, requestErr, errors.Join(flushErrs...))
}

// settleAgentStreams settles every streaming row end's agent owns through
// the same row settle a turn's end uses, and releases the counts of the
// streams the router holds, without draining: the caller drains. A row
// the router no longer holds can be one a block stop's settle took and
// has not written yet; the first of the two settles to write settles
// the row (persistSettle), with its whole text, spans and path refs. A
// thread with no open stream asks the store nothing.
func (r *Router) settleAgentStreams(threadID string, end agentEnd) error {
	if !r.hasActiveStreamingItem(threadID) {
		return nil
	}
	streams, err := r.store.AgentStreams(threadID, end.rootID)
	if err != nil {
		return err
	}
	var errs []error
	for _, stream := range streams {
		ref, held := r.takeAgentStream(threadID, stream)
		switch stream.Kind {
		case itemKindThinking:
			err = r.settleStreamingThinkingRow(threadID, stream.ID, end.streamStatus, end.rule.Summarise, "", false, false)
		default:
			err = r.settleStreamingTextRow(threadID, stream.ID, end.streamStatus, end.rule.Summarise, "", false, nil)
		}
		if held {
			r.mu.Lock()
			r.releaseStreamCountLocked(ref)
			r.mu.Unlock()
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("settle agent stream %s/%s: %w", threadID, stream.ID, err))
		}
	}
	return errors.Join(errs...)
}

// takeAgentStream takes the live stream that writes stream's row, if the
// router holds it: the entry its key names, when that entry writes this
// row.
func (r *Router) takeAgentStream(threadID string, stream store.AgentStream) (activeStreamBlock, bool) {
	key := makeStreamBlockKey(stream.TurnIndex, stream.ParentID, stream.ProviderItemID)
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return activeStreamBlock{}, false
	}
	blocks := st.activeTextBlocks
	if stream.Kind == itemKindThinking {
		blocks = st.activeThinkingBlocks
	}
	ref := blocks[key]
	if ref == nil || ref.itemID != stream.ID {
		return activeStreamBlock{}, false
	}
	delete(blocks, key)
	return *ref, true
}

// agentOwnedOpenScopes reports which scopes of the thread's open streams,
// queued rows and open prompts an agent owns, for a turn boundary to leave
// alone. A thread whose open work is all top-level asks the store nothing.
func (r *Router) agentOwnedOpenScopes(threadID string) (map[string]bool, error) {
	r.mu.Lock()
	var scopes []string
	if st := r.threadStateIfPresent(threadID); st != nil {
		seen := make(map[string]bool)
		add := func(scope string) {
			if scope != "" && !seen[scope] {
				seen[scope] = true
				scopes = append(scopes, scope)
			}
		}
		for _, ref := range st.activeTextBlocks {
			if ref != nil {
				add(ref.scope)
			}
		}
		for _, ref := range st.activeThinkingBlocks {
			if ref != nil {
				add(ref.scope)
			}
		}
		for _, queued := range st.interruptQueue {
			add(queued.item.ParentID)
		}
		eachOpenRequestScopeLocked(st, add)
	}
	r.mu.Unlock()
	if len(scopes) == 0 {
		return nil, nil
	}
	owners, err := r.store.AgentOwners(threadID, scopes)
	if err != nil {
		return nil, fmt.Errorf("agent-owned scopes of %s: %w", threadID, err)
	}
	owned := make(map[string]bool, len(owners))
	for scope, owner := range owners {
		owned[scope] = owner != ""
	}
	return owned, nil
}

// dropTurnStreamsLocked forgets the open streams a turn boundary ends
// without settling, releasing each one's count: those of turnIndex, or of
// every turn when allTurns is set, except the ones an agent owns. Caller
// holds r.mu.
func (r *Router) dropTurnStreamsLocked(threadID string, st *threadState, turnIndex int, allTurns bool, agentScopes map[string]bool) {
	drop := func(blocks map[streamBlockKey]*activeStreamBlock) {
		for key, ref := range blocks {
			if ref == nil || (!allTurns && ref.turnIndex != turnIndex) || agentScopes[ref.scope] {
				continue
			}
			r.decStreamingCounts(threadID, ref.scope)
			delete(blocks, key)
			st.dropStreamRowLocked(ref.itemID)
		}
	}
	drop(st.activeTextBlocks)
	drop(st.activeThinkingBlocks)
	r.dropProseSourcesLocked(threadID, st, turnIndex, allTurns)
	dropStreamBlockRowsLocked(st, turnIndex, allTurns, agentScopes)
}

// dropStreamRowLocked forgets a streaming row's path refs and its persist
// buffer when that holds nothing to write. Caller holds r.mu.
func (st *threadState) dropStreamRowLocked(itemID string) {
	delete(st.streamingPathRefsLast, itemID)
	if buffer := st.streamPersistBuffers[itemID]; buffer != nil && buffer.content.Len() == 0 {
		if buffer.timer != nil {
			buffer.timer.Stop()
			buffer.timer = nil
			buffer.timerArmed = false
		}
		delete(st.streamPersistBuffers, itemID)
	}
}
