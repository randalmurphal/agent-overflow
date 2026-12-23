package triage

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/pathlinks"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

type activeStreamBlock struct {
	threadID  string
	turnIndex int
	scope     string
	itemID    string
	// streamed is the byte length of the text the block's deltas have
	// carried: the next delta's ItemDeltaEvent.Offset.
	streamed int64
	// owner is the thread state the block's streaming count was taken
	// on. A settle releases the count only while that state is still the
	// thread's: CleanupThread drops it, and a settle that finishes after
	// a replacement session opened its own streams on fresh state must
	// not release theirs.
	owner *threadState
}

type streamBlockKey struct {
	turnIndex      int
	scope          string
	providerItemID string
}

func makeStreamBlockKey(turnIndex int, scope, providerItemID string) streamBlockKey {
	return streamBlockKey{
		turnIndex:      turnIndex,
		scope:          scope,
		providerItemID: providerItemID,
	}
}

func providerItemMeta(providerItemID string) string {
	providerItemID = strings.TrimSpace(providerItemID)
	if providerItemID == "" {
		return ""
	}
	out, err := json.Marshal(map[string]string{"provider_item_id": providerItemID})
	if err != nil {
		return ""
	}
	return string(out)
}

func withProviderItemMeta(existing string, providerItemID string) string {
	meta := providerItemMeta(providerItemID)
	if meta == "" {
		return existing
	}
	return mergeItemMetaJSON(existing, json.RawMessage(meta))
}

// advanceActiveStreamAndStage fuses open-turn lookup, active-block offset
// reservation, and stream persistence staging under one r.mu acquisition
// for steady-state unscoped text/thinking deltas. Returns hit=false when
// the block has not opened yet or no open turn is cached, letting the
// caller fall through to the full start path.
func (r *Router) advanceActiveStreamAndStage(
	threadID, providerItemID, sessionToken, kind, delta string,
	updatedAt int64,
) (hit, retired bool, itemID string, offset int64, flushNow bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return false, true, "", 0, false
	}
	st := r.threadStateIfPresent(threadID)
	if st == nil || !st.openTurnSet {
		return false, false, "", 0, false
	}
	key := makeStreamBlockKey(st.openTurn, "", providerItemID)
	var ref *activeStreamBlock
	if kind == itemKindAssistantText {
		ref = st.activeTextBlocks[key]
	} else {
		ref = st.activeThinkingBlocks[key]
	}
	if ref == nil {
		return false, false, "", 0, false
	}
	offset = ref.streamed
	ref.streamed += int64(len(delta))
	itemID = ref.itemID
	var payloadID string
	if kind == itemKindAssistantText {
		payloadID = AssistantTextPayloadID(itemID)
	} else {
		payloadID = ThinkingPayloadID(itemID)
	}
	flushNow = r.stageStreamPersistenceLocked(st, pendingStreamFlush{
		threadID:     threadID,
		itemID:       itemID,
		kind:         kind,
		payloadID:    payloadID,
		summaryDelta: delta,
		payloadDelta: delta,
		updatedAt:    updatedAt,
	}, false)
	return true, false, itemID, offset, flushNow
}

// ensureTextBlockStarted opens the stream's block unless it is open,
// and reserves the next n bytes of its text for the delta being handled.
// It returns whether the block is new, the row id, and the delta's offset.
// It returns ok false, and writes nothing, for a retired session's delta:
// the stream would hold the replacement busy with nothing of its own to
// end it.
func (r *Router) ensureTextBlockStarted(threadID string, turnIndex int, scope, providerItemID string, n int, sessionToken string) (opened bool, itemID string, offset int64, ok bool) {
	key := makeStreamBlockKey(turnIndex, scope, providerItemID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return false, "", 0, false
	}
	st := r.state(threadID)
	if ref := st.activeTextBlocks[key]; ref != nil {
		offset := ref.streamed
		ref.streamed += int64(n)
		return false, ref.itemID, offset, true
	}
	itemID = scopedStreamItemID("text", turnIndex, scope, providerItemID, st.nextTextItemIDLocked(turnIndex, scope))
	if st.activeTextBlocks == nil {
		st.activeTextBlocks = make(map[streamBlockKey]*activeStreamBlock)
	}
	st.activeTextBlocks[key] = &activeStreamBlock{
		threadID:  threadID,
		turnIndex: turnIndex,
		scope:     scope,
		itemID:    itemID,
		streamed:  int64(n),
		owner:     st,
	}
	r.incStreamingCounts(threadID, scope)
	return true, itemID, 0, true
}

// ensureThinkingBlockStarted opens the stream's block unless it is open,
// and reserves the next n bytes of its text for the delta being handled.
// It returns whether the block is new, the row id, and the delta's offset.
// It returns ok false, and writes nothing, for a retired session's delta:
// the stream would hold the replacement busy with nothing of its own to
// end it.
func (r *Router) ensureThinkingBlockStarted(threadID string, turnIndex int, scope, providerItemID string, n int, sessionToken string) (opened bool, itemID string, offset int64, ok bool) {
	key := makeStreamBlockKey(turnIndex, scope, providerItemID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return false, "", 0, false
	}
	st := r.state(threadID)
	if ref := st.activeThinkingBlocks[key]; ref != nil {
		offset := ref.streamed
		ref.streamed += int64(n)
		return false, ref.itemID, offset, true
	}
	counterKey := scopeCounterKey(turnIndex, scope)
	if st.blockIndexByScope == nil {
		st.blockIndexByScope = make(map[string]int)
	}
	st.blockIndexByScope[counterKey] = st.blockIndexByScope[counterKey] + 1
	itemID = scopedStreamItemID("think", turnIndex, scope, providerItemID, ThinkingItemID(turnIndex, scope, st.blockIndexByScope[counterKey]))
	if st.activeThinkingBlocks == nil {
		st.activeThinkingBlocks = make(map[streamBlockKey]*activeStreamBlock)
	}
	st.activeThinkingBlocks[key] = &activeStreamBlock{
		threadID:  threadID,
		turnIndex: turnIndex,
		scope:     scope,
		itemID:    itemID,
		streamed:  int64(n),
		owner:     st,
	}
	r.incStreamingCounts(threadID, scope)
	return true, itemID, 0, true
}

func (r *Router) hasActiveStreamingItem(threadID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	return st != nil && st.streamingItemCount > 0
}

// incStreamingCounts bumps the thread-wide and per-scope streaming
// counters together; decStreamingCounts is the inverse. They MUST move in
// lockstep: the thread-wide counter gates the interrupt-queue DRAIN, the
// scoped counter gates the QUEUE decision (invariant 11), so the two
// can't desync if a new streaming-block kind is added later. Both callers
// already hold r.mu.
func (r *Router) incStreamingCounts(threadID, scope string) {
	st := r.state(threadID)
	st.streamingItemCount++
	if st.streamingScopeCounts == nil {
		st.streamingScopeCounts = make(map[string]int)
	}
	st.streamingScopeCounts[scope] = st.streamingScopeCounts[scope] + 1
}

func (r *Router) decStreamingCounts(threadID, scope string) {
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return
	}
	if st.streamingItemCount > 0 {
		st.streamingItemCount--
	}
	// Delete the scoped key at zero instead of leaving a 0 entry: scope
	// keys are per-subagent (one per Agent tool_use_id) and unbounded over
	// a thread's life, whereas the thread-wide counter is a single int.
	if count := st.streamingScopeCounts[scope]; count > 0 {
		if count == 1 {
			delete(st.streamingScopeCounts, scope)
		} else {
			st.streamingScopeCounts[scope] = count - 1
		}
	}
}

// settleTurnStreaming waits for the thread's settles already in flight
// (a block stop settles on its own goroutine), then collects every
// active streaming scope in (threadID, turnIndex) and settles them in
// parallel before returning. The turns row UPDATE and the
// turn_completed announcement that follow it therefore see every
// streaming row of the turn settled.
//
// The scan runs against activeTextBlockRefs / activeThinkingBlockRefs so
// provider-keyed streams and legacy scope-keyed streams share the same
// settle path. Those maps are pruned aggressively: entries clear on
// content_block_stop (typical provider path), clearOpenTurn (turn
// completion), and CleanupThread (session teardown). In steady state they
// hold ~1-5 entries for the current in-flight turn on active threads, so a
// flat scan beats the bookkeeping overhead of a nested
// map[threadIDTurn]map[scope] structure.
//
// Per-scope goroutines parallelize the SQLite write work: on
// multi-scope turns (e.g. an interrupted turn with two text blocks
// and a thinking block all in flight) the total settle latency drops
// from O(N × per-block SQLite time) to ~O(per-block SQLite time).
// The per-turn local WaitGroup is the caller's barrier for these
// goroutines; goSettle counts them for shutdown and the thread's
// barrier like any other settle.
//
// A stream in one of agentScopes is an agent's, not the turn's: a turn's
// end leaves it open for the agent's end to settle (agentOwnedOpenScopes).
// A nil agentScopes settles every scope, which only a boundary inside a
// live turn asks for.
func (r *Router) settleTurnStreaming(threadID string, turnIndex int, status string, agentScopes map[string]bool) error {
	r.waitThreadSettles(threadID)
	return r.settleStreams(threadID, turnIndex, status, agentScopes, r.settleProseSources(threadID, turnIndex, status))
}

// settleStreams is settleTurnStreaming's settle of the turn's blocks, run
// with the settles in more. A posts turn's prose blocks are only in more: an
// error row inside a live turn (settleStreamingBeforeTimelineBoundary) ends
// none of them, because the provider still ends the block itself and its
// tags are read across the whole of it.
func (r *Router) settleStreams(threadID string, turnIndex int, status string, agentScopes map[string]bool, more []func() error) error {
	r.mu.Lock()
	var textKeys []streamBlockKey
	var thinkingKeys []streamBlockKey
	if st := r.threadStateIfPresent(threadID); st != nil {
		for key, ref := range st.activeTextBlocks {
			if ref != nil && ref.turnIndex == turnIndex && !agentScopes[ref.scope] {
				textKeys = append(textKeys, key)
			}
		}
		for key, ref := range st.activeThinkingBlocks {
			if ref != nil && ref.turnIndex == turnIndex && !agentScopes[ref.scope] {
				thinkingKeys = append(thinkingKeys, key)
			}
		}
	}
	r.mu.Unlock()

	var (
		turnWG   sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	captureErr := func(err error) {
		if err != nil {
			errOnce.Do(func() { firstErr = err })
		}
	}

	for _, settle := range more {
		turnWG.Add(1)
		r.goSettle(threadID, func() {
			defer turnWG.Done()
			captureErr(settle())
		})
	}
	for _, key := range textKeys {
		ref, active := r.takeActiveTextBlockByKey(threadID, key)
		if !active {
			continue
		}
		turnWG.Add(1)
		r.goSettle(threadID, func() {
			defer turnWG.Done()
			captureErr(r.doSettleStreamingText(ref, status, "", false, nil))
		})
	}
	for _, key := range thinkingKeys {
		ref, active := r.takeActiveThinkingBlockByKey(threadID, key)
		if !active {
			continue
		}
		turnWG.Add(1)
		r.goSettle(threadID, func() {
			defer turnWG.Done()
			captureErr(r.doSettleStreamingThinking(ref, status, "", false, false))
		})
	}
	turnWG.Wait()
	return firstErr
}

// InterruptedSummary is the exported alias of interruptedSummary, for
// the one non-live writer that must produce the same row shapes: fork
// creation (`threadapp.Service.CreatePointerFork`), which applies the
// interrupted treatment to the running rows a fork inherits through
// `store.CreatePointerFork`. That path may not drive the Router, since
// triage holds no state for a thread that has never had a session, so
// it shares the suffix function instead, the same exported-shape rule
// `ForceCloseSummary` follows for the importer.
func InterruptedSummary(summary string) string { return interruptedSummary(summary) }

func interruptedSummary(summary string) string {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return "Interrupted"
	}
	const suffix = " — interrupted"
	if strings.HasSuffix(summary, suffix) {
		return summary
	}
	return summary + suffix
}

// takeActiveTextBlock is the synchronous prelude shared by the turn-wide and
// async text-settle paths. It checks and clears the
// activeTextBlocks slot atomically so a duplicate settle attempt
// no-ops correctly. The streamingItemCounts AND streamingScopeCounts
// decrements are DEFERRED to finishSettle (which runs after persistItem
// completes in the heavy body) so both counters stay non-zero across
// the settle: maybeDeferOrPersist therefore continues to queue an
// incoming same-scope row while the settle is mid-flight (preserving
// FIFO), and drainInterruptQueueIfIdle holds off until the thread is
// fully idle.
//
// Returns (block, true) when the caller should proceed to the heavy
// body; (_, false) when another caller already settled this block.
func (r *Router) takeActiveTextBlock(threadID string, turnIndex int, scope, providerItemID string) (activeStreamBlock, bool) {
	key := makeStreamBlockKey(turnIndex, scope, providerItemID)
	ref, active := r.takeActiveTextBlockByKey(threadID, key)
	if active {
		return ref, true
	}
	if providerItemID != "" {
		return activeStreamBlock{}, false
	}
	return r.takeFirstActiveTextBlock(threadID, turnIndex, scope)
}

func (r *Router) takeActiveTextBlockByKey(threadID string, key streamBlockKey) (activeStreamBlock, bool) {
	r.mu.Lock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		r.mu.Unlock()
		return activeStreamBlock{}, false
	}
	ref := st.activeTextBlocks[key]
	if ref != nil {
		delete(st.activeTextBlocks, key)
	}
	r.mu.Unlock()
	if ref == nil {
		return activeStreamBlock{}, false
	}
	return *ref, true
}

func (r *Router) takeFirstActiveTextBlock(threadID string, turnIndex int, scope string) (activeStreamBlock, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return activeStreamBlock{}, false
	}
	for key, ref := range st.activeTextBlocks {
		if ref != nil && ref.turnIndex == turnIndex && ref.scope == scope {
			delete(st.activeTextBlocks, key)
			return *ref, true
		}
	}
	return activeStreamBlock{}, false
}

// finishSettle decrements streamingItemCounts and drains the interrupt
// queue if the thread has no remaining streaming rows. Runs after the
// SQLite write completes (or after a lookup miss / non-streaming row
// short-circuit) so the count's "0 → drain" transition is durable.
// Safe to call from any goroutine.
//
// The count belongs to the thread state the block was opened on. A
// settle that finishes after CleanupThread dropped that state releases
// nothing and drains nothing: the thread's current streams, a
// replacement session's among them, are not the block's.
func (r *Router) finishSettle(block activeStreamBlock) {
	r.mu.Lock()
	if !r.releaseStreamCountLocked(block) {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	r.drainInterruptQueueIfIdle(block.threadID)
}

// releaseStreamCountLocked releases block's streaming count if the thread
// state it was taken on is still the thread's, and reports whether it
// did. Caller holds r.mu.
func (r *Router) releaseStreamCountLocked(block activeStreamBlock) bool {
	if r.threadStateIfPresent(block.threadID) != block.owner {
		return false
	}
	r.decStreamingCounts(block.threadID, block.scope)
	return true
}

// doSettleStreamingText is the heavy body of the text-block settle:
// flush the stream-persist buffer, re-read the item from SQLite,
// stamp final status + pathRefs, persist only the changed fields, and
// emit a lightweight patch instead of the full Item. Called by both the
// turn-wide settle path and the async wrapper used at content-block-stop on
// the provider read-loop. Safe to run in any
// goroutine.
// doSettleStreamingText settles one streaming text row. blockMeta is the
// stop envelope's row-level meta (today only `delivery`, see
// blockDeliveryMeta); it is merged onto the row so the persisted item
// carries what the wire said about the block, not just what it streamed.
func (r *Router) doSettleStreamingText(block activeStreamBlock, status, finalContent string, finalContentPresent bool, blockMeta json.RawMessage) error {
	// finishSettle MUST fire whether we persist successfully, find no
	// row, or find a row that already settled. Each of those still
	// represents a streaming slot that just closed; without the drain,
	// queued non-streaming rows behind the lock would leak.
	defer r.finishSettle(block)
	return r.settleStreamingTextRow(block.threadID, block.itemID, status, interruptedSummary, finalContent, finalContentPresent, blockMeta)
}

// settleStreamingTextRow is doSettleStreamingText without the count
// release and drain, which its caller owns. An errored row's summary is
// summarise of its text.
func (r *Router) settleStreamingTextRow(threadID, itemID, status string, summarise func(string) string, finalContent string, finalContentPresent bool, blockMeta json.RawMessage) error {
	// The live-stream path-refs cache only exists for streaming rows.
	// Clear it AFTER flushStreamingItem so the final-flush emit still
	// sees the prior hash and short-circuits in the common case where
	// the last 250ms window added no new paths. Clearing before the
	// flush would force a redundant action:meta emit and UpdateItemMeta
	// for every settled text row with paths.
	defer r.clearStreamingPathRefs(threadID, itemID)
	// Every settle ends the row's observer stream once, including the
	// returns below that find no streaming row, so no observer state
	// outlives the stream. A release carries no text to seed.
	ended := false
	defer func() {
		if !ended {
			r.endAssistantText(threadID, itemID, "")
		}
	}()

	if err := r.flushAndDropStreamingItem(threadID, itemID); err != nil {
		return err
	}
	item, found, err := r.store.GetThreadItem(threadID, itemID)
	if err != nil || !found {
		return err
	}
	if item.Status != statusStreaming {
		return nil
	}
	pathRefSource := item.Summary
	if finalContentPresent {
		pathRefSource = finalContent
		item.Summary = finalContent
	}
	// End the observed stream with the row's final MODEL text
	// (pathRefSource, before the interrupted-summary decoration: the
	// decorated text differs from what streamed, and for a stream cut
	// mid-fence the suffix would land inside the fence). The observer
	// pushes the row's final code spans and drops its per-row state.
	ended = true
	r.endAssistantText(threadID, itemID, pathRefSource)
	if status == statusErrored {
		item.Summary = summarise(item.Summary)
	}
	now := time.Now().UnixMilli()
	r.stampSettledProse(&item, pathRefSource, blockMeta)
	if finalContentPresent && item.PayloadID != "" {
		metaJSON := BuildPayloadMeta(itemKindAssistantText, provider.ProviderEvent{
			ThreadID:  threadID,
			Content:   finalContent,
			Timestamp: time.UnixMilli(now),
		})
		if err := r.store.ReplacePayloadData(threadID, item.PayloadID, []byte(finalContent), metaJSON, now); err != nil {
			return fmt.Errorf("assistant text replace payload %s: %w", item.PayloadID, err)
		}
	}

	update := store.ItemPartialUpdate{
		Status:    &status,
		Meta:      &item.Meta,
		UpdatedAt: &now,
	}
	summaryChanged := finalContentPresent || status == statusErrored
	if summaryChanged {
		update.Summary = &item.Summary
	}
	return r.persistSettle(item, update)
}

// stampSettledProse writes onto item what every settled prose row carries
// beside its text: the stop envelope's row-level meta, the path refs of the
// model text, and the code spans of the summary. item.Summary must already
// be the FINAL summary (after any interrupted decoration): the spans must
// match exactly what the frontend renders, and for a stream cut mid-fence
// the decorated open fence is the rendered content. modelText is the text
// before that decoration.
func (r *Router) stampSettledProse(item *store.Item, modelText string, blockMeta json.RawMessage) {
	item.Meta = mergeItemMetaJSON(item.Meta, blockMeta)
	r.enrichPathRefsFromTexts(item.ThreadID, item, modelText)
	r.enrichCodeSpans(item)
}

// persistSettle writes a streaming row's settle while the row is still
// streaming. Another write can settle the row between a settle's read of
// it and its write: a Stop's flip of the turn's rows, an agent's end, or
// the other of two settles of one row (a block stop's and its agent's
// end's). The settle then leaves the row as that write left it.
func (r *Router) persistSettle(item store.Item, update store.ItemPartialUpdate) error {
	update.IfStreaming = true
	err := r.persistItemFieldsAndPatch(item, update)
	if errors.Is(err, store.ErrItemSettled) {
		return nil
	}
	return err
}

// settleStreamingTextAsync is the fire-and-forget text-block settle.
// Used by content-block-stop and stream-items lifecycle on the
// provider read-loop, where blocking on SQLite would stall the next
// provider event (the freeze hot path). The sync prelude runs in the
// calling goroutine so the activeTextBlocks slot is cleared
// immediately (duplicate settle calls no-op without spawning a second
// goroutine). The heavy body runs on a settle goroutine (goSettle), so
// app shutdown can drain it.
func (r *Router) settleStreamingTextAsync(threadID string, turnIndex int, scope, providerItemID, status, finalContent string, finalContentPresent bool, blockMeta json.RawMessage, at time.Time) {
	block, active := r.takeActiveTextBlock(threadID, turnIndex, scope, providerItemID)
	if !active {
		if finalContentPresent && finalContent != "" {
			if err := r.persistOrUpdateCompletedTextItem(threadID, turnIndex, scope, providerItemID, finalContent, blockMeta, at); err != nil {
				r.reportCompletedHistoryConflict(threadID, scope, err)
			}
		}
		return
	}
	r.goSettle(threadID, func() {
		if err := r.doSettleStreamingText(block, status, finalContent, finalContentPresent, blockMeta); err != nil {
			r.providerWriteFailed(threadID, fmt.Sprintf("async settle text %s/%s", threadID, block.itemID), err)
		}
	})
}

func (r *Router) settleStreamingTextScopeAsync(threadID string, turnIndex int, scope string, status string) {
	keys := r.activeTextKeysForScope(threadID, turnIndex, scope)
	for _, key := range keys {
		ref, active := r.takeActiveTextBlockByKey(threadID, key)
		if !active {
			continue
		}
		r.goSettle(threadID, func() {
			if err := r.doSettleStreamingText(ref, status, "", false, nil); err != nil {
				r.providerWriteFailed(threadID, fmt.Sprintf("async settle text %s/%s", threadID, ref.itemID), err)
			}
		})
	}
}

func (r *Router) activeTextKeysForScope(threadID string, turnIndex int, scope string) []streamBlockKey {
	r.mu.Lock()
	defer r.mu.Unlock()
	var keys []streamBlockKey
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return keys
	}
	for key, ref := range st.activeTextBlocks {
		if ref != nil && ref.turnIndex == turnIndex && ref.scope == scope {
			keys = append(keys, key)
		}
	}
	return keys
}

func (r *Router) persistOrUpdateCompletedTextItem(threadID string, turnIndex int, scope, providerItemID, content string, blockMeta json.RawMessage, at time.Time) error {
	if providerItemID != "" {
		r.waitThreadSettles(threadID)
		if item, found, err := r.store.FindStreamItemByProviderItemID(threadID, turnIndex, itemKindAssistantText, scope, providerItemID); err != nil {
			return err
		} else if found {
			if item.Status != statusStreaming && item.Status != statusCompleted {
				return nil
			}
			if item.Status == statusCompleted && item.Summary == content {
				// Idempotent re-assert (duplicate content-present stop):
				// the row already holds exactly this settled content, so
				// a write and an emit would change nothing.
				return nil
			}
			if item.Status == statusCompleted {
				return fmt.Errorf("provider attempted to replace completed text item %s", item.ID)
			}
			// A streaming row whose stream the router no longer holds
			// settles as that stream's stop would, with this content.
			return r.settleStreamingTextRow(threadID, item.ID, statusCompleted, interruptedSummary, content, true, blockMeta)
		}
	}
	return r.persistCompletedTextItem(threadID, turnIndex, scope, providerItemID, content, blockMeta, at)
}

func (r *Router) persistCompletedTextItem(threadID string, turnIndex int, scope, providerItemID, content string, blockMeta json.RawMessage, at time.Time) error {
	itemID := scopedStreamItemID("text", turnIndex, scope, providerItemID, r.nextTextItemID(threadID, turnIndex, scope))
	now := rowClockMillis(at)
	item := store.Item{
		ID:        itemID,
		ThreadID:  threadID,
		TurnIndex: turnIndex,
		Kind:      itemKindAssistantText,
		Role:      "assistant",
		Status:    statusCompleted,
		Summary:   content,
		PayloadID: AssistantTextPayloadID(itemID),
		ParentID:  scope,
		Meta:      providerItemMeta(providerItemID),
		CreatedAt: now,
		UpdatedAt: now,
	}
	r.stampSettledProse(&item, content, blockMeta)
	payload := assistantTextPayload(item.ID, content, now)
	if scope == "" {
		// Top-level recovery lands in the live transcript mid-view;
		// stream the wire projection so it reveals instead of mounting
		// wholesale, and leave a breadcrumb (rare: a CLI-internal API
		// retry delivered the reply snapshot-only). Subagent-scoped
		// blocks keep the single completed upsert: recovery is their
		// NORMAL delivery path (the CLI emits no partial stream events
		// for subagent messages), the scoped surfaces that show them
		// read one settled upsert, and the main window ignores another
		// scope's deltas and patches by parentId.
		log.Printf("triage: recovered never-streamed text block %s on thread %s (%d bytes)", itemID, threadID, len(content))
		return r.persistCompletedBlockEmitStreaming(item, &payload, content)
	}
	return r.persistItem(item, &payload)
}

func (r *Router) nextTextItemID(threadID string, turnIndex int, scope string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state(threadID).nextTextItemIDLocked(turnIndex, scope)
}

// nextTextItemIDLocked allocates the next text row id of scope in
// turnIndex. Caller holds r.mu.
func (st *threadState) nextTextItemIDLocked(turnIndex int, scope string) string {
	key := scopeCounterKey(turnIndex, scope)
	if st.segmentIndexByScope == nil {
		st.segmentIndexByScope = make(map[string]int)
	}
	st.segmentIndexByScope[key]++
	return TextItemID(turnIndex, scope, st.segmentIndexByScope[key])
}

// enrichPathRefsFromTexts is the explicit-source variant. It validates
// path-shaped tokens across one or more text sources against the
// workspace filesystem and stores the resulting allowlist on item.Meta.
// Per-item dedupe keeps the slice size bounded when several sources
// reference the same path. A source that holds a markdown image also
// records the workspace itself (pathlinks.RecordWorkspace): the thread's
// workspace moves (a worktree entered or left, a switch, an attach) while
// the row's text does not, and a relative image destination names a file
// in the checkout the text was written in.
//
// Failures are non-fatal: a missing thread record or a malformed
// existing meta JSON falls back to skipping enrichment so the
// persist path stays robust under partial state. The cost (Go regex
// + os.Stat × unique paths) is sub-frame for realistic messages:
// see internal/pathlinks/AGENTS.md for measured ranges.
func (r *Router) enrichPathRefsFromTexts(threadID string, item *store.Item, sources ...string) {
	workspacePath := r.workspacePathFor(threadID)
	if workspacePath == "" {
		return
	}
	if recorded, err := pathlinks.RecordWorkspace(item.Meta, workspacePath, sources...); err != nil {
		log.Printf("triage: authored workspace for %s: %v", item.ID, err)
	} else {
		item.Meta = recorded
	}
	refs := extractPathRefsFromTexts(workspacePath, sources)
	if len(refs) == 0 {
		return
	}
	merged, err := mergePathRefsIntoMeta(item.Meta, refs)
	if err != nil {
		log.Printf("triage: pathlinks merge meta for %s: %v", item.ID, err)
		return
	}
	item.Meta = merged
}

// extractPathRefsFromTexts runs the per-source pathlinks validator
// and concatenates the results. Duplicates across sources are kept
// because PathRefs carry occurrence-level info: the frontend wraps
// per-occurrence, and the per-source ExtractAndValidate already dedupes
// its own stat calls so cost stays bounded.
func extractPathRefsFromTexts(workspacePath string, sources []string) []pathlinks.PathRef {
	var all []pathlinks.PathRef
	for _, text := range sources {
		if text == "" {
			continue
		}
		refs := pathlinks.ExtractAndValidate(workspacePath, text)
		if len(refs) == 0 {
			continue
		}
		all = append(all, refs...)
	}
	return all
}

// clearStreamingPathRefs drops the live-stream pathRefs dedupe cache
// for a single (threadID, itemID). Called when a streaming row
// transitions out of streaming state (doSettleStreamingText) so the
// cache doesn't outlive the row. Per-thread sweeps in
// CleanupThread / dropTurnStreamsLocked
// cover the broader teardown paths.
func (r *Router) clearStreamingPathRefs(threadID, itemID string) {
	if threadID == "" || itemID == "" {
		return
	}
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil {
		delete(st.streamingPathRefsLast, itemID)
	}
	r.mu.Unlock()
}

// streamingPathRefsState is the per-streaming-row live pathRefs state.
// scanner does the incremental regex extraction (stat re-validation
// still runs over the full candidate set every tick: that is what
// keeps mid-stream link appearance/disappearance identical to a full
// rescan). lastMerged / lastRefs / lastMetaBase snapshot the last
// SUCCESSFULLY PERSISTED enrichment so an unchanged tick can skip the
// meta JSON round-trip entirely: mergePathRefsIntoMeta is
// deterministic, so identical refs over an identical meta base
// reproduce lastMerged byte for byte.
//
// Mutated only under streamFlushMu (all flush paths serialize there);
// the map itself is guarded by r.mu.
type streamingPathRefsState struct {
	scanner      *pathlinks.StreamScanner
	lastMerged   string
	lastRefs     []pathlinks.PathRef
	lastMetaBase string
}

// enrichStreamingPathRefsAndEmit re-validates path-shaped tokens
// against the live Summary of an in-flight assistant_text row,
// persists the resulting allowlist via UpdateItemMeta (which does NOT
// bump updated_at), and emits a `provider:item_event` with
// action:"meta" so the frontend can re-render path links mid-stream.
//
// Why this exists: settle-time enrichment only fires
// when the stream ends, so a user watching a long assistant_text
// stream sees raw paths until the model finishes. This helper runs on
// every flush-persistence tick for an assistant_text row, gated by a
// per-row last-merged cache so unchanged validator output
// short-circuits before the SQLite UPDATE and the event emit.
//
// `item` is the row the flush's summary append just returned to the
// caller: caller-side invariants (only fires from
// flushStreamPersistence's itemKindAssistantText case after a
// successful summary append) make the kind/status fields trustworthy
// without a re-fetch.
//
// An empty refs slice is a no-op: triage's settle path leaves meta
// untouched when nothing validates, so the streaming path mirrors
// that; no need to push `{"pathRefs":[]}` rows just to confirm
// "still no paths." Once a path appears the merged value differs
// from the cached one, emission fires.
//
// Best-effort: a thread without a workspace or a merge failure
// returns silently. The settle path will re-run enrichPathRefsFromTexts
// against the final summary either way (it stays the authoritative
// full-text scan).
func (r *Router) enrichStreamingPathRefsAndEmit(item store.Item, updatedAt int64) {
	r.mu.Lock()
	st := r.threadStateIfPresent(item.ThreadID)
	r.mu.Unlock()
	if st == nil {
		return
	}
	workspacePath := r.workspacePathFor(item.ThreadID)
	if workspacePath == "" {
		return
	}
	r.mu.Lock()
	if r.threadStateIfPresent(item.ThreadID) != st {
		r.mu.Unlock()
		return
	}
	state := st.streamingPathRefsLast[item.ID]
	if state == nil {
		state = &streamingPathRefsState{scanner: pathlinks.NewStreamScanner(workspacePath)}
		if st.streamingPathRefsLast == nil {
			st.streamingPathRefsLast = make(map[string]*streamingPathRefsState)
		}
		st.streamingPathRefsLast[item.ID] = state
	}
	r.mu.Unlock()
	refs := state.scanner.Update(item.Summary)
	if len(refs) == 0 {
		return
	}
	// Same validated set over the same meta base reproduces the merged
	// JSON byte for byte: skip the marshal round-trip, the UPDATE, and
	// the emit without computing any of them.
	if state.lastMerged != "" && item.Meta == state.lastMetaBase && slices.Equal(refs, state.lastRefs) {
		return
	}
	merged, err := mergePathRefsIntoMeta(item.Meta, refs)
	if err != nil {
		log.Printf("triage: streaming pathlinks merge meta for %s: %v", item.ID, err)
		return
	}
	if state.lastMerged == merged {
		return
	}
	if err := r.store.UpdateItemMeta(item.ThreadID, item.ID, merged); err != nil {
		r.providerWriteFailed(item.ThreadID, "streaming pathlinks UpdateItemMeta "+item.ID, err)
		return
	}
	state.lastMerged = merged
	state.lastRefs = refs
	state.lastMetaBase = item.Meta
	r.emit(ItemStreamChannel.With(newItemStreamMeta(item.ThreadID, item.ID, item.ParentID, item.Kind, merged, updatedAt)))
}

func (r *Router) loadProviderWorkspace(threadID string) (providerName, workspacePath string, err error) {
	r.mu.Lock()
	st := r.threadStateIfPresent(threadID)
	if st != nil && st.providerSet && st.workspacePathSet {
		providerName, workspacePath = st.provider, st.workspacePath
		r.mu.Unlock()
		return providerName, workspacePath, nil
	}
	r.mu.Unlock()
	providerName, workspacePath, err = r.store.GetThreadProviderWorkspace(threadID)
	if err != nil {
		return "", "", err
	}
	r.mu.Lock()
	// A final settle can outlive CleanupThread. Reads never resurrect its
	// caches, and a lookup begun by an old session cannot seed its replacement.
	// A move the process reported during the read is newer than the row.
	if st != nil && r.threadStateIfPresent(threadID) == st {
		st.provider = providerName
		st.providerSet = true
		if st.workspacePathSet {
			workspacePath = st.workspacePath
		} else {
			st.workspacePath = workspacePath
			st.workspacePathSet = true
		}
	}
	r.mu.Unlock()
	return providerName, workspacePath, nil
}

// providerFor returns threads.provider for threadID, using the per-session
// cache populated alongside workspacePathFor.
func (r *Router) providerFor(threadID string) (string, error) {
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil && st.providerSet {
		cached := st.provider
		r.mu.Unlock()
		return cached, nil
	}
	r.mu.Unlock()
	providerName, _, err := r.loadProviderWorkspace(threadID)
	return providerName, err
}

// workspacePathFor returns the directory threadID's provider process works
// in, through the thread state's cache (see threadState.workspacePath) so
// the streaming flushes and prose settles of a turn do not each pay a
// SQLite read. A failed lookup logs and returns empty so the caller skips
// enrichment cleanly.
func (r *Router) workspacePathFor(threadID string) string {
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil && st.workspacePathSet {
		cached := st.workspacePath
		r.mu.Unlock()
		return cached
	}
	r.mu.Unlock()
	_, workspacePath, err := r.loadProviderWorkspace(threadID)
	if err != nil {
		log.Printf("triage: pathlinks lookup thread %s: %v", threadID, err)
		return ""
	}
	return workspacePath
}

// followWorkspaceChange moves the thread's cached workspace to the directory
// the provider process reports it now works in, so the rows that settle
// after the move are validated against, and record, the checkout they were
// written in. An event with no readable directory drops the cache; the next
// read takes the thread row.
func (r *Router) followWorkspaceChange(evt provider.ProviderEvent) {
	var change provider.WorkspaceChangeMeta
	cwd := ""
	if err := json.Unmarshal(evt.Meta, &change); err != nil {
		log.Printf("triage: workspace change for %s: %v", evt.ThreadID, err)
	} else {
		cwd = strings.TrimSpace(change.Cwd)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		return
	}
	if st := r.threadStateIfPresent(evt.ThreadID); st != nil {
		st.workspacePath, st.workspacePathSet = cwd, cwd != ""
	}
}

// mergePathRefsIntoMeta returns the item.Meta JSON string with a
// `pathRefs` key set to the supplied slice, preserving any other
// existing top-level keys (e.g. `task_id`: its partial index
// idx_items_meta_task_id must keep working). An empty / whitespace-only input
// is treated as `{}`. Existing values that aren't JSON objects are
// replaced: that's a corruption state the store shouldn't produce,
// but the helper degrades cleanly rather than refusing to persist.
//
// A separate helper exists (rather than reusing the deep-merge
// `mergeItemMetaJSON` patterns in tool_lifecycle.go) because the
// `pathRefs` key needs whole-value overwrite on every settle:
// re-enriching must replace, not append. Deep merge would append.
func mergePathRefsIntoMeta(meta string, refs []pathlinks.PathRef) (string, error) {
	// Fast path: empty / whitespace / `{}` meta. The hot case at
	// settle time (pre-pathlinks items rarely carry sibling meta)
	// skips both the unmarshal and the map allocation.
	trimmed := strings.TrimSpace(meta)
	if trimmed == "" || trimmed == "{}" {
		return pathlinks.MarshalRefsJSON(refs)
	}
	obj := map[string]json.RawMessage{}
	// json.Unmarshal into the map preserves the raw bytes of
	// non-conflicting siblings so they round-trip untouched.
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		// Not a JSON object: overwrite. Log so corruption is visible.
		log.Printf("triage: pathlinks merge skipped corrupt meta: %v", err)
		return pathlinks.MarshalRefsJSON(refs)
	}
	encoded, err := json.Marshal(refs)
	if err != nil {
		return "", err
	}
	obj[pathlinks.MetaKey] = encoded
	out, err := json.Marshal(obj)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// takeActiveThinkingBlock mirrors takeActiveTextBlock for the thinking
// block lifecycle. Same lock discipline: clear the slot synchronously,
// defer the count decrement to finishSettle so the streaming-active
// signal survives the async heavy body.
func (r *Router) takeActiveThinkingBlock(threadID string, turnIndex int, scope, providerItemID string) (activeStreamBlock, bool) {
	key := makeStreamBlockKey(turnIndex, scope, providerItemID)
	ref, active := r.takeActiveThinkingBlockByKey(threadID, key)
	if active {
		return ref, true
	}
	if providerItemID != "" {
		return activeStreamBlock{}, false
	}
	return r.takeFirstActiveThinkingBlock(threadID, turnIndex, scope)
}

func (r *Router) takeActiveThinkingBlockByKey(threadID string, key streamBlockKey) (activeStreamBlock, bool) {
	r.mu.Lock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		r.mu.Unlock()
		return activeStreamBlock{}, false
	}
	ref := st.activeThinkingBlocks[key]
	if ref != nil {
		delete(st.activeThinkingBlocks, key)
	}
	r.mu.Unlock()
	if ref == nil {
		return activeStreamBlock{}, false
	}
	return *ref, true
}

func (r *Router) takeFirstActiveThinkingBlock(threadID string, turnIndex int, scope string) (activeStreamBlock, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return activeStreamBlock{}, false
	}
	for key, ref := range st.activeThinkingBlocks {
		if ref != nil && ref.turnIndex == turnIndex && ref.scope == scope {
			delete(st.activeThinkingBlocks, key)
			return *ref, true
		}
	}
	return activeStreamBlock{}, false
}

// doSettleStreamingThinking is the heavy body of the thinking-block
// settle: flush the stream-persist buffer, re-read, flip status,
// persist, finishSettle. Mirrors doSettleStreamingText shape so the
// sync wrapper and async wrapper share one body.
//
// `item.Summary` already reflects the running tail. AppendItemSummaryTail
// keeps the last `thinkingPreviewRunes` characters in place on every
// streaming flush; the frontend mirrors that cap in
// applyItemDelta so the settle is a visual no-op. No payload re-read
// on the hot path: that would block the next provider event (a
// tool_use or text_delta following thinking) and produce the
// perceived end-of-thinking freeze.
func (r *Router) doSettleStreamingThinking(block activeStreamBlock, status, finalContent string, finalContentPresent, narration bool) error {
	defer r.finishSettle(block)
	return r.settleStreamingThinkingRow(block.threadID, block.itemID, status, interruptedSummary, finalContent, finalContentPresent, narration)
}

// settleStreamingThinkingRow is doSettleStreamingThinking without the
// count release and drain, which its caller owns. An errored row's
// summary is summarise of its preview. narration is the block stop's
// provider.MetaNarrationKey: a thinking row that completes with it
// settles as assistant text (settleNarrationRow).
func (r *Router) settleStreamingThinkingRow(threadID, itemID, status string, summarise func(string) string, finalContent string, finalContentPresent, narration bool) error {
	if err := r.flushAndDropStreamingItem(threadID, itemID); err != nil {
		return err
	}
	item, found, err := r.store.GetThreadItem(threadID, itemID)
	if err != nil || !found {
		return err
	}
	if item.Status != statusStreaming {
		return nil
	}
	if narration && status == statusCompleted && item.Kind == itemKindThinking && item.PayloadID != "" {
		return r.settleNarrationRow(item, finalContent, finalContentPresent)
	}
	now := time.Now().UnixMilli()
	update := store.ItemPartialUpdate{
		Status:    &status,
		UpdatedAt: &now,
	}
	if finalContentPresent {
		summary := ThinkingSummaryPreview(finalContent)
		update.Summary = &summary
		if item.PayloadID != "" {
			if err := r.store.ReplacePayloadData(threadID, item.PayloadID, []byte(finalContent), item.PayloadMeta, now); err != nil {
				return fmt.Errorf("thinking final replace payload %s: %w", item.PayloadID, err)
			}
		}
	}
	if status == statusErrored {
		summary := summarise(item.Summary)
		update.Summary = &summary
	}
	return r.persistSettle(item, update)
}

func (r *Router) settleStreamingThinkingAsync(threadID string, turnIndex int, scope, providerItemID, status, finalContent string, finalContentPresent, narration bool, at time.Time) {
	block, active := r.takeActiveThinkingBlock(threadID, turnIndex, scope, providerItemID)
	if !active {
		if finalContentPresent && finalContent != "" {
			if err := r.persistOrUpdateCompletedThinkingItem(threadID, turnIndex, scope, providerItemID, finalContent, narration, at); err != nil {
				r.reportCompletedHistoryConflict(threadID, scope, err)
			}
		}
		return
	}
	r.goSettle(threadID, func() {
		if err := r.doSettleStreamingThinking(block, status, finalContent, finalContentPresent, narration); err != nil {
			r.providerWriteFailed(threadID, fmt.Sprintf("async settle thinking %s/%s", threadID, block.itemID), err)
		}
	})
}

func (r *Router) settleStreamingThinkingScopeAsync(threadID string, turnIndex int, scope string, status string) {
	keys := r.activeThinkingKeysForScope(threadID, turnIndex, scope)
	for _, key := range keys {
		ref, active := r.takeActiveThinkingBlockByKey(threadID, key)
		if !active {
			continue
		}
		r.goSettle(threadID, func() {
			if err := r.doSettleStreamingThinking(ref, status, "", false, false); err != nil {
				r.providerWriteFailed(threadID, fmt.Sprintf("async settle thinking %s/%s", threadID, ref.itemID), err)
			}
		})
	}
}

func (r *Router) activeThinkingKeysForScope(threadID string, turnIndex int, scope string) []streamBlockKey {
	r.mu.Lock()
	defer r.mu.Unlock()
	var keys []streamBlockKey
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return keys
	}
	for key, ref := range st.activeThinkingBlocks {
		if ref != nil && ref.turnIndex == turnIndex && ref.scope == scope {
			keys = append(keys, key)
		}
	}
	return keys
}

// persistOrUpdateCompletedThinkingItem persists a complete thinking block,
// or settles the row that already holds it. narration is the block's
// provider.MetaNarrationKey: the block is then stored as assistant text
// (narration.go).
func (r *Router) persistOrUpdateCompletedThinkingItem(threadID string, turnIndex int, scope, providerItemID, content string, narration bool, at time.Time) error {
	if providerItemID != "" {
		r.waitThreadSettles(threadID)
		if item, found, err := r.store.FindStreamItemByProviderItemID(threadID, turnIndex, itemKindThinking, scope, providerItemID); err != nil {
			return err
		} else if !found {
			// The block's row is assistant text once it settled as
			// narration; a re-assert must find that row, not write a
			// second one or turn it back into thinking.
			if handled, err := r.reassertNarrationItem(threadID, turnIndex, scope, providerItemID, content); handled || err != nil {
				return err
			}
		} else {
			if item.Status != statusStreaming && item.Status != statusCompleted {
				return nil
			}
			if item.Status == statusCompleted && item.Summary == ThinkingSummaryPreview(content) {
				// Idempotent re-assert (duplicate content-present stop),
				// as in the text branch above. The preview is the
				// trailing 400 runes, so for a same-provider-item-id
				// re-assert a matching tail means the same content: the
				// payload rewrite is skipped with the row write.
				return nil
			}
			if item.Status == statusCompleted {
				return fmt.Errorf("provider attempted to replace completed thinking item %s", item.ID)
			}
			// A streaming row whose stream the router no longer holds
			// settles as that stream's stop would, with this content.
			return r.settleStreamingThinkingRow(threadID, item.ID, statusCompleted, interruptedSummary, content, true, narration)
		}
	}
	return r.persistCompletedThinkingItem(threadID, turnIndex, scope, providerItemID, content, narration, at)
}

func (r *Router) persistCompletedThinkingItem(threadID string, turnIndex int, scope, providerItemID, content string, narration bool, at time.Time) error {
	itemID := scopedStreamItemID("think", turnIndex, scope, providerItemID, r.nextThinkingItemID(threadID, turnIndex, scope))
	payloadID := ThinkingPayloadID(itemID)
	now := rowClockMillis(at)
	if narration {
		return r.persistCompletedNarrationItem(threadID, turnIndex, scope, providerItemID, itemID, content, now)
	}
	item := store.Item{
		ID:        itemID,
		ThreadID:  threadID,
		TurnIndex: turnIndex,
		Kind:      itemKindThinking,
		Role:      "assistant",
		Status:    statusCompleted,
		Summary:   ThinkingSummaryPreview(content),
		PayloadID: payloadID,
		ParentID:  scope,
		Meta:      providerItemMeta(providerItemID),
		CreatedAt: now,
		UpdatedAt: now,
	}
	payload := store.Payload{
		ID:        payloadID,
		Kind:      itemKindThinking,
		Meta:      BuildPayloadMeta(itemKindThinking, provider.ProviderEvent{ThreadID: threadID, Content: content, Timestamp: time.UnixMilli(now)}),
		Data:      []byte(content),
		CreatedAt: now,
	}
	if scope == "" {
		// Same top-level-only streaming projection as the text branch:
		// see persistCompletedTextItem for the rationale and the
		// subagent carve-out.
		log.Printf("triage: recovered never-streamed thinking block %s on thread %s (%d bytes)", itemID, threadID, len(content))
		return r.persistCompletedBlockEmitStreaming(item, &payload, content)
	}
	return r.persistItem(item, &payload)
}

func (r *Router) nextThinkingItemID(threadID string, turnIndex int, scope string) string {
	key := scopeCounterKey(turnIndex, scope)
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(threadID)
	if st.blockIndexByScope == nil {
		st.blockIndexByScope = make(map[string]int)
	}
	st.blockIndexByScope[key] = st.blockIndexByScope[key] + 1
	return ThinkingItemID(turnIndex, scope, st.blockIndexByScope[key])
}

func (r *Router) nextErrorSequence(threadID string, turnIndex int, scope string) int {
	key := scopeCounterKey(turnIndex, scope)
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(threadID)
	if st.errorSeqByScope == nil {
		st.errorSeqByScope = make(map[string]int)
	}
	seq := st.errorSeqByScope[key]
	st.errorSeqByScope[key] = seq + 1
	return seq
}

// reserveItemID returns the first id mint yields that no saved row of the
// thread holds, and keeps the thread's other reservations waiting until
// release is called. The caller writes the row, then releases.
//
// mint draws from one of the thread's sequence counters. A counter does not
// outlive the thread's state (CleanupThread, a restart) and the rows do, so
// a counter alone can mint the id of a saved row, and the upsert would
// replace that row. The id is checked against the store, and the
// reservation spans the write so a counter that restarts between another
// caller's check and its write cannot hand out the same id twice. Every row
// id built from a sequence counter (errors, notices, command results,
// compactions, terminal interactions) comes from here. Text and thinking
// block ids do not need it: their indexes are never restarted while the
// state lives, and a turn starts on a new index after the state is gone.
//
// release is never nil. On a failed lookup the id is the one that could not
// be checked, so the caller can still name the row it did not write.
func (r *Router) reserveItemID(threadID string, mint func() string) (id string, release func(), err error) {
	lock := &r.identity(threadID).itemIDLock
	lock.Lock()
	for {
		id = mint()
		_, found, err := r.store.GetThreadItem(threadID, id)
		if err != nil {
			return id, lock.Unlock, fmt.Errorf("item id lookup %s: %w", id, err)
		}
		if !found {
			return id, lock.Unlock, nil
		}
	}
}

// reserveErrorItemID reserves the next free error row id of (turnIndex,
// scope).
func (r *Router) reserveErrorItemID(threadID string, turnIndex int, scope string) (string, func(), error) {
	return r.reserveItemID(threadID, func() string {
		return ErrorItemID(turnIndex, scope, r.nextErrorSequence(threadID, turnIndex, scope))
	})
}

func (r *Router) nextCompactionSequence(threadID string, turnIndex int) int {
	key := scopeCounterKey(turnIndex, "compaction")
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(threadID)
	if st.compactionSeqByScope == nil {
		st.compactionSeqByScope = make(map[string]int)
	}
	seq := st.compactionSeqByScope[key]
	st.compactionSeqByScope[key] = seq + 1
	return seq
}

// backgroundCompletionID returns the stable id for a backgrounded
// task's tool_completion sibling. Steady-state callers must resolve a
// launch tool_use_id before writing a sibling. The task_id fallback is
// defensive only, and keeps any accidental no-launch id distinct from a
// future real tool_use id.
func backgroundCompletionID(launchID, taskID string) string {
	if launchID != "" {
		return ToolCompletionID(launchID)
	}
	return "complete:by-task:" + taskID
}

func (r *Router) reportCompletedHistoryConflict(threadID, scope string, err error) {
	if reportErr := r.handleError(provider.ProviderEvent{ThreadID: threadID, ParentToolUseID: scope, Content: err.Error(), Timestamp: time.Now()}); reportErr != nil {
		log.Printf("triage: report completed history conflict: %v (original: %v)", reportErr, err)
	}
}
