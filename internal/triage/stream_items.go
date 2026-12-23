package triage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// thinkingPreviewRunes caps the persisted summary on thinking rows to
// the trailing N code points. The frontend mirrors this constant in
// `frontend/src/lib/stores/thread.svelte.ts` (`THINKING_TAIL_RUNES`)
// so the in-memory pane summary matches what the server writes at
// settle time: a divergence would cause the row to visibly shrink at
// the streaming → completed transition. Keep the two in sync.
//
// Sized to overflow the 3-line collapsed-view box (`max-h-[3lh]` at
// 12px italic with `leading-relaxed`) at realistic chat-pane widths so
// the CSS clip + tail scroll-pin in `ThinkingBlock.svelte` show a
// consistent 3 lines regardless of pane width. Below this, narrow
// content would only fill 1–2 lines on wide panes and the box would
// visibly collapse.
const thinkingPreviewRunes = 400

func (r *Router) handleTextDelta(evt provider.ProviderEvent) error {
	if evt.Content == "" {
		return nil
	}
	evt.Content = streamedText(evt.Content)
	now := evt.Timestamp.UnixMilli()
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	if handled, err := r.streamPostsProse(evt, now); handled {
		return err
	}
	if evt.ParentToolUseID == "" {
		if hit, retired, itemID, offset, flushAfterEmit := r.advanceActiveStreamAndStage(
			evt.ThreadID, evt.ItemID, evt.SessionToken, itemKindAssistantText, evt.Content, now,
		); retired {
			return nil
		} else if hit {
			r.emitItemDelta(ItemDeltaEvent{
				ThreadID:  evt.ThreadID,
				ItemID:    itemID,
				Kind:      itemKindAssistantText,
				Delta:     evt.Content,
				Offset:    offset,
				UpdatedAt: now,
			})
			if flushAfterEmit {
				if err := r.flushStreamingItem(evt.ThreadID, itemID); err != nil {
					return fmt.Errorf("text delta flush %s: %w", itemID, err)
				}
			}
			return r.emitInline(evt)
		}
	}
	turnIndex, err := r.turnIndexForEvent(evt)
	if err != nil {
		return fmt.Errorf("text delta turn index: %w", err)
	}
	scope := eventParentID(evt)
	firstBlock, itemID, offset, ok := r.ensureTextBlockStarted(evt.ThreadID, turnIndex, scope, evt.ItemID, len(evt.Content), evt.SessionToken)
	if !ok {
		return nil
	}
	if firstBlock {
		defer r.drainInterruptQueueIfIdle(evt.ThreadID)
	}

	payloadID := AssistantTextPayloadID(itemID)

	if firstBlock {
		item := store.Item{
			ID:        itemID,
			ThreadID:  evt.ThreadID,
			TurnIndex: turnIndex,
			Kind:      itemKindAssistantText,
			Role:      "assistant",
			Status:    statusStreaming,
			Summary:   evt.Content,
			PayloadID: payloadID,
			ParentID:  eventParentID(evt),
			Meta:      r.withStreamBlockMeta(withProviderItemMeta(validJSONObjectString(evt.Meta), evt.ItemID), evt.ThreadID, turnIndex, scope, itemID),
			CreatedAt: now,
			UpdatedAt: now,
		}
		payload := store.Payload{
			ID:        payloadID,
			Kind:      itemKindAssistantText,
			Meta:      BuildPayloadMeta(itemKindAssistantText, evt),
			Data:      []byte(evt.Content),
			CreatedAt: now,
		}
		return r.emitStreamingBlockStart(item, &payload, evt.Content, now)
	}
	flushTextAfterEmit := r.stageTextPersistenceForEmit(evt.ThreadID, itemID, payloadID, evt.Content, now)
	r.emitItemDelta(ItemDeltaEvent{
		ThreadID:  evt.ThreadID,
		ItemID:    itemID,
		ParentID:  scope,
		Kind:      itemKindAssistantText,
		Delta:     evt.Content,
		Offset:    offset,
		UpdatedAt: now,
	})
	if flushTextAfterEmit {
		if err := r.flushStreamingItem(evt.ThreadID, itemID); err != nil {
			return fmt.Errorf("text delta flush %s: %w", itemID, err)
		}
	}
	return r.emitInline(evt)
}

func (r *Router) handleThinking(evt provider.ProviderEvent) error {
	if evt.Content == "" {
		return nil
	}
	if eventMetaBool(evt.Meta, provider.MetaTranscriptSnapshotKey) {
		turnIndex, err := r.turnIndexForEvent(evt)
		if err != nil {
			return fmt.Errorf("snapshot thinking turn index: %w", err)
		}
		return r.persistOrUpdateCompletedThinkingItem(
			evt.ThreadID,
			turnIndex,
			eventParentID(evt),
			strings.TrimSpace(evt.ItemID),
			evt.Content,
			eventMetaBool(evt.Meta, provider.MetaNarrationKey),
			evt.Timestamp,
		)
	}
	evt.Content = streamedText(evt.Content)
	now := evt.Timestamp.UnixMilli()
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	if evt.ParentToolUseID == "" {
		if hit, retired, itemID, offset, flushAfterEmit := r.advanceActiveStreamAndStage(
			evt.ThreadID, evt.ItemID, evt.SessionToken, itemKindThinking, evt.Content, now,
		); retired {
			return nil
		} else if hit {
			r.emitItemDelta(ItemDeltaEvent{
				ThreadID:  evt.ThreadID,
				ItemID:    itemID,
				Kind:      itemKindThinking,
				Delta:     evt.Content,
				Offset:    offset,
				UpdatedAt: now,
			})
			if flushAfterEmit {
				if err := r.flushStreamingItem(evt.ThreadID, itemID); err != nil {
					return fmt.Errorf("thinking delta flush %s: %w", itemID, err)
				}
			}
			return r.emitInline(evt)
		}
	}
	turnIndex, err := r.turnIndexForEvent(evt)
	if err != nil {
		return fmt.Errorf("thinking turn index: %w", err)
	}
	scope := eventParentID(evt)
	firstBlock, itemID, offset, ok := r.ensureThinkingBlockStarted(evt.ThreadID, turnIndex, scope, evt.ItemID, len(evt.Content), evt.SessionToken)
	if !ok {
		return nil
	}
	if firstBlock {
		defer r.drainInterruptQueueIfIdle(evt.ThreadID)
	}

	// Payload id is deterministic so subsequent deltas can address the
	// same blob without a Store round-trip. The live UI gets an ordered
	// provider:item_event delta immediately; SQLite receives buffered
	// appends by interval, threshold, or lifecycle boundary.
	payloadID := ThinkingPayloadID(itemID)

	if firstBlock {
		metaEvt := evt
		item := store.Item{
			ID:        itemID,
			ThreadID:  evt.ThreadID,
			TurnIndex: turnIndex,
			Kind:      itemKindThinking,
			Role:      "assistant",
			Status:    statusStreaming,
			Summary:   ThinkingSummaryPreview(evt.Content),
			PayloadID: payloadID,
			ParentID:  eventParentID(evt),
			Meta:      r.withStreamBlockMeta(withProviderItemMeta(validJSONObjectString(evt.Meta), evt.ItemID), evt.ThreadID, turnIndex, scope, itemID),
			CreatedAt: now,
			UpdatedAt: now,
		}
		payload := store.Payload{
			ID:        payloadID,
			Kind:      itemKindThinking,
			Meta:      BuildPayloadMeta(itemKindThinking, metaEvt),
			Data:      []byte(evt.Content),
			CreatedAt: now,
		}
		return r.emitStreamingBlockStart(item, &payload, evt.Content, now)
	}
	flushThinkingAfterEmit := r.stageThinkingPersistenceForEmit(evt.ThreadID, itemID, payloadID, evt.Content, now)
	r.emitItemDelta(ItemDeltaEvent{
		ThreadID:  evt.ThreadID,
		ItemID:    itemID,
		ParentID:  scope,
		Kind:      itemKindThinking,
		Delta:     evt.Content,
		Offset:    offset,
		UpdatedAt: now,
	})
	if flushThinkingAfterEmit {
		if err := r.flushStreamingItem(evt.ThreadID, itemID); err != nil {
			return fmt.Errorf("thinking delta flush %s: %w", itemID, err)
		}
	}
	return r.emitInline(evt)
}

func eventMetaBool(meta json.RawMessage, key string) bool {
	if len(meta) == 0 || !bytes.Contains(meta, []byte(key)) {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(meta, &fields) != nil {
		return false
	}
	var value bool
	return json.Unmarshal(fields[key], &value) == nil && value
}

// blankedStreamingWireRow is the wire copy of a row whose text the client
// is about to receive as deltas: no summary, a stream end of 0, streaming
// status, and no revision stamp.
//
// These go together, which is why they are one helper. Blanking the
// summary is what routes the content through the delta path so it
// animates; the row is then NOT what a read of SQLite returns, and a wire
// row that is not the stored row must not carry the stored row's revision
// (store.UnstampedItemRev). A client folds these events into a row it
// holds and only gets back to a copy of the stored row when the settle
// patch lands with the real revision; until then a held window containing
// this row must not be provable fresh.
func blankedStreamingWireRow(persisted store.Item) store.Item {
	var start int64
	persisted.Summary = ""
	persisted.StreamEnd = &start
	persisted.Status = statusStreaming
	persisted.Rev = store.UnstampedItemRev
	return persisted
}

// streamedText is a streaming chunk as the wire carries it. Delta offsets
// count the bytes of the persisted text, and the JSON encoder replaces
// invalid UTF-8, so a chunk is made valid before either sees it.
func streamedText(content string) string {
	if utf8.ValidString(content) {
		return content
	}
	return strings.ToValidUTF8(content, "\uFFFD")
}

// emitStreamingBlockStart persists a new streaming text/thinking row (with
// its optional payload) for history / mid-stream restore, then emits row
// creation with an EMPTY summary and ships the first chunk as a delta.
//
// If the creation upsert carried the content, the frontend per-item smoother
// would seed it as already-revealed and it would snap in as one block with no
// animation: very visible when the first chunk is large (a whole
// assistant-message text block from parse_assistant, or the opening burst
// after a thinking block). Routing ALL content through deltas lets every
// chunk animate; the non-first delta path already does this, so this just
// makes the first chunk consistent.
//
// It emits the PERSISTED row (summary blanked), not the pre-persist struct:
// the store assigns item_index via nextItemIndexTx, so the pre-persist struct
// still carries item_index 0 and would mis-sort against a preceding row (e.g.
// a thinking block before the text) and feed a wrong position into the
// frontend reveal gate.
func (r *Router) emitStreamingBlockStart(
	item store.Item,
	payload *store.Payload,
	content string,
	now int64,
) error {
	persisted, err := r.persistItemQuietReturning(item, payload)
	if err != nil {
		return err
	}
	r.emitItemUpsert(blankedStreamingWireRow(persisted))
	r.emitItemDelta(ItemDeltaEvent{
		ThreadID:  persisted.ThreadID,
		ItemID:    persisted.ID,
		ParentID:  persisted.ParentID,
		Kind:      persisted.Kind,
		Delta:     content,
		UpdatedAt: now,
	})
	return nil
}

// persistCompletedBlockEmitStreaming persists an already-complete
// text/thinking row (with its payload), then emits it in the STREAMING
// wire shape (creation upsert with a blanked summary and streaming
// status, the full content as one delta, and a settle patch) instead
// of a single completed upsert.
//
// Used for top-level blocks recovered from a never-streamed assistant
// snapshot (CLI-internal retry: see parse_assistant.go's
// appendRecoveredBlockEvent). The frontend animates only content that
// arrives as deltas (a per-item smoother reveals a streaming row's
// deltas); a completed upsert mounts the row fully formed, which lands
// as a multi-viewport one-frame jump when the recovery races a
// still-revealing thinking row (the reveal gate withholds the new row
// behind the draining frontier, then releases it wholesale).
// Streaming the wire projection lets a recovered block reveal at the
// same cadence as live streamed text.
//
// SQLite is unaffected: the row persists as completed BEFORE any event
// is emitted, so crash/reload reads the settled row; only the wire
// projection streams. The trailing patch re-asserts the persisted
// summary so a dropped delta still leaves the row's visible text
// correct. For thinking rows that summary is the tail-trimmed preview,
// which the frontend reveal store treats as equal to the streamed text
// (not an overwrite): see threadStreamingReveal's applyPatch.
func (r *Router) persistCompletedBlockEmitStreaming(
	item store.Item,
	payload *store.Payload,
	content string,
) error {
	persisted, err := r.persistItemQuietReturning(item, payload)
	if err != nil {
		return err
	}
	r.emitCompletedAsStream(persisted, content)
	return nil
}

// emitCompletedAsStream emits persisted, a completed text or thinking row
// the client does not have, in the streaming wire shape
// (persistCompletedBlockEmitStreaming). content is its whole text.
func (r *Router) emitCompletedAsStream(persisted store.Item, content string) {
	r.emitItemUpsert(blankedStreamingWireRow(persisted))
	r.emitItemDelta(ItemDeltaEvent{
		ThreadID:  persisted.ThreadID,
		ItemID:    persisted.ID,
		ParentID:  persisted.ParentID,
		Kind:      persisted.Kind,
		Delta:     content,
		UpdatedAt: persisted.UpdatedAt,
	})
	if persisted.Kind == itemKindAssistantText {
		r.endAssistantText(persisted.ThreadID, persisted.ID, content)
	}
	completed := statusCompleted
	r.emitItemPatch(persisted.ThreadID, persisted.ID, persisted.ParentID, persisted.Kind, persisted.Rev, ItemPatchFields{
		Status:    &completed,
		Summary:   &persisted.Summary,
		UpdatedAt: &persisted.UpdatedAt,
	})
}

// scopeCounterKey keys the per-thread id-allocating counters and the
// active-block maps on threadState. The thread dimension is the map
// those live in, so it is deliberately absent here.
func scopeCounterKey(turnIndex int, scope string) string {
	return fmt.Sprintf("%d|%s", turnIndex, scope)
}

// ThinkingSummaryPreview seeds a new thinking row's items.summary with
// the tail of the first delta. Subsequent deltas land via
// `AppendItemSummaryTail`, which keeps the row tail-bounded at
// `thinkingPreviewRunes` characters across the whole streaming run.
// The frontend renders the END of the reasoning (a sliding 3-line tail
// clipped via CSS); a raw character slice with no ellipsis prefix is
// fine because the leading characters fall outside the visible window
// regardless.
func ThinkingSummaryPreview(content string) string {
	runes := []rune(content)
	if len(runes) <= thinkingPreviewRunes {
		return content
	}
	return string(runes[len(runes)-thinkingPreviewRunes:])
}

func assistantTextPayload(itemID, content string, now int64) store.Payload {
	return prosePayload(AssistantTextPayloadID(itemID), content, now)
}

// prosePayload is a settled assistant text row's payload under payloadID.
func prosePayload(payloadID, content string, now int64) store.Payload {
	return store.Payload{
		ID:        payloadID,
		Kind:      itemKindAssistantText,
		Meta:      BuildPayloadMeta(itemKindAssistantText, provider.ProviderEvent{Content: content, Timestamp: time.UnixMilli(now)}),
		Data:      []byte(content),
		CreatedAt: now,
	}
}

// settleStreamingScope is the per-scope settle hook used by
// settleStreamingBeforeTimelineBoundary when a parent_tool_use_id
// scopes the in-flight blocks (Claude subagent / nested tool path).
// The actual SQLite write moves to async goroutines so the next
// provider event on the read-loop can flow without waiting on the
// settle's persist. Returns nil always; errors surface via the
// settle goroutine's log line.
func (r *Router) settleStreamingScope(threadID, scope string) error {
	turnIndex, err := r.turnIndexForScope(threadID, scope)
	if err != nil {
		return err
	}
	r.settleStreamingTextScopeAsync(threadID, turnIndex, scope, statusCompleted)
	r.settleStreamingThinkingScopeAsync(threadID, turnIndex, scope, statusCompleted)
	return nil
}
