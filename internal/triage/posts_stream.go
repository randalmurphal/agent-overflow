package triage

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"agent-overflow/internal/posttags"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// A posts turn's main agent marks its output in its own prose
// (internal/posttags). The router splits each root prose block of the turn
// into its segments as it streams: a post is a row at store.PostsPost, the
// scratch between posts a row at store.PostsTurn. Only a provider's text
// block of the main agent is read. A subagent's text, thinking and its
// narration, question cards, and images are never read for tags.
//
// A block's rows stay streaming until the block completes, so its final
// text can still correct them. They settle together in one write
// (store.SettleProse) with what the block's posts do to the thread's flag,
// and are history from then on. What the block says about the turn's output
// is known as each frame is handled, before any write (postsTurn).

// proseSource is one open root prose block of a posts turn.
type proseSource struct {
	turnIndex      int
	pt             *postsTurn
	providerItemID string
	// identity is the block's API response and index, set when identified
	// (abandoned_blocks.go).
	identity   streamBlockIdentity
	identified bool

	scanner posttags.Scanner
	raw     strings.Builder
	rows    []proseRow
	// count holds the source's one streaming count, taken with its first
	// row (counted).
	count   activeStreamBlock
	counted bool
}

// proseRow is the row of one segment: segment i's is rows[i].
type proseRow struct {
	itemID string
	posts  int
	// streamed is the byte length of the text sent for the row.
	streamed int64
}

// proseChunk is streamed text for one row; first creates the row.
type proseChunk struct {
	proseRow
	text  string
	first bool
}

// proseSegmentID is the row id of segment index of the block whose first
// segment's row is baseID.
func proseSegmentID(baseID string, index int) string {
	if index == 0 {
		return baseID
	}
	return fmt.Sprintf("%s:s%d", baseID, index)
}

// segmentPosts is the posts value of segment's row.
func segmentPosts(segment posttags.Segment) int {
	if segment.Post {
		return store.PostsPost
	}
	return store.PostsTurn
}

// postsProseTurn is the turn evt, a text event, belongs to when its text is
// read for tags: root prose of a posts turn of the live session.
func (r *Router) postsProseTurn(evt provider.ProviderEvent) (turn int, posts bool, err error) {
	if evt.ParentToolUseID != "" {
		return 0, false, nil
	}
	r.mu.Lock()
	st := r.threadStateIfPresent(evt.ThreadID)
	if st == nil || !st.postsSession {
		r.mu.Unlock()
		return 0, false, nil
	}
	if st.openTurnSet {
		turn = st.openTurn
		posts = st.postsTurns[turn] != nil
		r.mu.Unlock()
		return turn, posts, nil
	}
	r.mu.Unlock()
	if turn, err = r.turnIndexForEvent(evt); err != nil {
		return 0, false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st = r.threadStateIfPresent(evt.ThreadID)
	return turn, st != nil && st.postsTurns[turn] != nil, nil
}

// streamPostsProse handles evt, a text delta, when it is root prose of a
// posts turn: its text goes to the rows of the block's segments. It reports
// whether it took the delta.
func (r *Router) streamPostsProse(evt provider.ProviderEvent, now int64) (bool, error) {
	turn, posts, err := r.postsProseTurn(evt)
	if err != nil {
		return true, fmt.Errorf("text delta turn index: %w", err)
	}
	if !posts {
		return false, nil
	}
	r.mu.Lock()
	if r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		r.mu.Unlock()
		return true, nil
	}
	st := r.state(evt.ThreadID)
	pt := st.postsTurns[turn]
	if pt == nil {
		r.mu.Unlock()
		return false, nil
	}
	src := st.openProseSourceLocked(turn, pt, evt.ItemID)
	chunks := r.writeProseLocked(st, src, evt.ThreadID, evt.Content)
	r.mu.Unlock()

	for _, chunk := range chunks {
		if chunk.first {
			defer r.drainInterruptQueueIfIdle(evt.ThreadID)
			item, payload := src.newRow(evt, chunk.proseRow, statusStreaming, chunk.text, now)
			if err := r.emitStreamingBlockStart(item, &payload, chunk.text, now); err != nil {
				return true, err
			}
			continue
		}
		flush := r.stageTextPersistenceForEmit(evt.ThreadID, chunk.itemID, AssistantTextPayloadID(chunk.itemID), chunk.text, now)
		r.emitItemDelta(ItemDeltaEvent{
			ThreadID: evt.ThreadID, ItemID: chunk.itemID, Kind: itemKindAssistantText,
			Delta: chunk.text, Offset: chunk.streamed, UpdatedAt: now,
		})
		if flush {
			if err := r.flushStreamingItem(evt.ThreadID, chunk.itemID); err != nil {
				return true, fmt.Errorf("text delta flush %s: %w", chunk.itemID, err)
			}
		}
	}
	return true, r.emitInline(evt)
}

// openProseSourceLocked is the open source of a block, made by its first
// text. The block's parked start names its API response once, for every
// row of the block.
func (st *threadState) openProseSourceLocked(turn int, pt *postsTurn, providerItemID string) *proseSource {
	key := makeStreamBlockKey(turn, "", providerItemID)
	if src := st.proseSources[key]; src != nil {
		return src
	}
	src := &proseSource{turnIndex: turn, pt: pt, providerItemID: providerItemID}
	src.identity, src.identified = st.openStreamBlock[""]
	delete(st.openStreamBlock, "")
	if st.proseSources == nil {
		st.proseSources = make(map[streamBlockKey]*proseSource)
	}
	st.proseSources[key] = src
	return src
}

// writeProseLocked reads content into src and returns the row text it
// settles, one chunk per row in order.
func (r *Router) writeProseLocked(st *threadState, src *proseSource, threadID, content string) []proseChunk {
	src.raw.WriteString(content)
	var chunks []proseChunk
	for _, text := range src.scanner.Write(content) {
		index := text.Segment.Index
		first := index == len(src.rows)
		if first {
			r.addProseRowLocked(st, src, threadID, segmentPosts(text.Segment))
		}
		chunks = append(chunks, proseChunk{proseRow: src.rows[index], text: text.Text, first: first})
		src.rows[index].streamed += int64(len(text.Text))
	}
	return chunks
}

// addProseRowLocked gives src's next segment its row id. The first row
// takes the turn's next text id and the source's streaming count.
func (r *Router) addProseRowLocked(st *threadState, src *proseSource, threadID string, posts int) {
	if len(src.rows) == 0 {
		src.count = activeStreamBlock{threadID: threadID, turnIndex: src.turnIndex, itemID: st.nextTextItemIDLocked(src.turnIndex, ""), owner: st}
		if !src.counted {
			src.counted = true
			r.incStreamingCounts(threadID, "")
		}
	}
	row := proseRow{itemID: proseSegmentID(src.count.itemID, len(src.rows)), posts: posts}
	src.rows = append(src.rows, row)
	if src.identified {
		st.addStreamBlockRowLocked(src.turnIndex, "", src.identity, row.itemID)
	}
}

// newRow is the item and payload of one of src's rows holding text.
func (src *proseSource) newRow(evt provider.ProviderEvent, row proseRow, status, text string, now int64) (store.Item, store.Payload) {
	meta := withProviderItemMeta(validJSONObjectString(evt.Meta), src.providerItemID)
	if src.identified {
		meta = mergeItemMetaJSON(meta, streamBlockRowMeta(src.identity))
	}
	item := store.Item{
		ID: row.itemID, ThreadID: evt.ThreadID, TurnIndex: src.turnIndex,
		Kind: itemKindAssistantText, Role: "assistant", Status: status,
		Summary: text, PayloadID: AssistantTextPayloadID(row.itemID), Posts: row.posts,
		Meta: meta, CreatedAt: now, UpdatedAt: now,
	}
	return item, assistantTextPayload(row.itemID, text, now)
}

// postsBlock is what one completed prose block says about its turn's
// output.
type postsBlock struct {
	providerItemID string
	// identity is the block's API response, so an abandonment can take the
	// block back.
	identity   streamBlockIdentity
	identified bool
	// posts counts the block's closed posts.
	posts int
	quiet bool
	// unclosed is a post with text the block ended without closing. It
	// counts only at the turn's clean end (completePostsTurn).
	unclosed bool
	// flag is what the block's closed posts ask of the thread's flag and
	// unclosedFlag what its unclosed post asks, both still to be applied.
	flag, unclosedFlag store.PostAttention
	// seq is the block's place among the turn's completed blocks.
	seq int
	// lost is true for a block the store refused to settle (lostProse).
	lost bool
}

// recountLocked reads the turn's output back from its completed blocks.
func (pt *postsTurn) recountLocked() {
	pt.committed, pt.quiet = 0, false
	for _, block := range pt.blocks {
		pt.committed += block.posts
		pt.quiet = pt.quiet || block.quiet
	}
}

// proseSettle is one completed block on its way to the store.
type proseSettle struct {
	src      *proseSource
	block    *postsBlock
	evt      provider.ProviderEvent
	segments []posttags.Text
	// grows is true when the final text holds segments no row streamed for.
	// Their rows take their places in the turn as they are written, so the
	// thread's next event waits for this settle.
	grows bool
	// stale are rows streamed for segments the final text does not hold.
	stale []string
	// flag is the block's flag change when it is written with the rows: the
	// provider can no longer discard the block.
	flag store.PostAttention
}

// completePostsProse handles evt, a root text block's end, when the block
// is prose of a posts turn. It reports whether it took the event. accepted
// is the provider's word that it keeps the block's response.
func (r *Router) completePostsProse(evt provider.ProviderEvent, stop blockStopMeta) (bool, error) {
	turn, posts, err := r.postsProseTurn(evt)
	if err != nil || !posts {
		return err != nil, err
	}
	r.mu.Lock()
	if r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		r.mu.Unlock()
		return true, nil
	}
	st := r.state(evt.ThreadID)
	if src := st.proseSourceLocked(turn, evt.ItemID); src != nil {
		text := src.raw.String()
		if evt.ContentPresent {
			text = streamedText(evt.Content)
		}
		job := r.sealProseLocked(st, src, evt, text, stop.Accepted || evt.ContentPresent || !src.identified)
		r.mu.Unlock()
		if settle := func() { r.settleProse(job, blockDeliveryMeta(stop.Delivery)) }; job.grows {
			settle()
		} else {
			r.goSettle(evt.ThreadID, settle)
		}
		return true, nil
	}
	r.mu.Unlock()
	if evt.ContentPresent && evt.Content != "" {
		if err := r.recordCompletePostsProse(evt, turn, blockDeliveryMeta(stop.Delivery)); err != nil {
			r.reportCompletedHistoryConflict(evt.ThreadID, "", err)
		}
	}
	return true, nil
}

// recordCompletePostsProse writes a block that arrived whole, with no
// stream the router holds: one a snapshot recovered, or a repeat of one
// already written. A repeat of the same text writes and counts nothing,
// and different text is a completed-history conflict.
func (r *Router) recordCompletePostsProse(evt provider.ProviderEvent, turn int, blockMeta json.RawMessage) error {
	evt.Content = streamedText(evt.Content)
	var rows []proseRow
	if evt.ItemID != "" {
		r.waitThreadSettles(evt.ThreadID)
		items, err := r.store.StreamItemsByProviderItemID(evt.ThreadID, turn, itemKindAssistantText, "", evt.ItemID)
		if err != nil {
			return err
		}
		segments, _ := posttags.Split(evt.Content)
		same := len(items) == len(segments)
		for i, item := range items {
			switch item.Status {
			case statusStreaming:
				rows = append(rows, proseRow{itemID: item.ID, posts: item.Posts})
				continue
			case statusCompleted:
			default:
				return nil
			}
			same = same && item.Summary == segments[i].Text && item.Posts == segmentPosts(segments[i].Segment)
		}
		if len(items) > 0 && len(rows) == 0 {
			if same {
				return nil
			}
			return fmt.Errorf("provider attempted to replace completed text item %s", items[0].ID)
		}
	}
	r.mu.Lock()
	if r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		r.mu.Unlock()
		return nil
	}
	st := r.state(evt.ThreadID)
	pt := st.postsTurns[turn]
	if pt == nil {
		r.mu.Unlock()
		return nil
	}
	src := &proseSource{turnIndex: turn, pt: pt, providerItemID: evt.ItemID, rows: rows}
	if len(rows) > 0 {
		src.count = activeStreamBlock{threadID: evt.ThreadID, turnIndex: turn, itemID: rows[0].itemID, owner: st}
	}
	job := r.sealProseLocked(st, src, evt, evt.Content, true)
	r.mu.Unlock()
	r.settleProse(job, blockMeta)
	return nil
}

// proseSourceLocked is the open source of the block providerItemID names; a
// stop with no id ends the turn's one open block.
func (st *threadState) proseSourceLocked(turn int, providerItemID string) *proseSource {
	if src := st.proseSources[makeStreamBlockKey(turn, "", providerItemID)]; src != nil || providerItemID != "" {
		return src
	}
	for _, src := range st.proseSources {
		if src.turnIndex == turn {
			return src
		}
	}
	return nil
}

// sealProseLocked closes src with text, the block's whole text, and records
// what it says about the turn's output. The caller settles the job once it
// released r.mu. accepted is false for a block the provider can still
// discard (Claude, abandoned_blocks.go) or did not end itself: its flag
// change then waits for the turn's clean end.
func (r *Router) sealProseLocked(st *threadState, src *proseSource, evt provider.ProviderEvent, text string, accepted bool) proseSettle {
	delete(st.proseSources, makeStreamBlockKey(src.turnIndex, "", src.providerItemID))
	segments, output := posttags.Split(text)
	grows := len(segments) > len(src.rows)
	block := &postsBlock{providerItemID: src.providerItemID, identity: src.identity, identified: src.identified, posts: output.Posts, quiet: output.Quiet, unclosed: output.Unclosed}
	for i, segment := range segments {
		posts := segmentPosts(segment.Segment)
		if i == len(src.rows) {
			r.addProseRowLocked(st, src, evt.ThreadID, posts)
		}
		src.rows[i].posts = posts
		if change := postFlag(segment); change != (store.PostAttention{}) {
			if segment.Segment.Closed {
				block.flag = change
			} else {
				block.unclosedFlag = change
			}
		}
	}
	job := proseSettle{src: src, block: block, evt: evt, segments: segments, grows: grows}
	if accepted {
		job.flag, block.flag = block.flag, store.PostAttention{}
	}
	for _, row := range src.rows[len(segments):] {
		job.stale = append(job.stale, row.itemID)
	}
	src.pt.addBlockLocked(block)
	src.pt.recountLocked()
	return job
}

// addBlockLocked gives block its place among the turn's completed blocks:
// after the others, or, for one the provider sends again because the store
// refused it, the place of the lost one, so a later block's flag stands.
func (pt *postsTurn) addBlockLocked(block *postsBlock) {
	again := slices.IndexFunc(pt.blocks, func(b *postsBlock) bool {
		return b.lost && b.providerItemID != "" && b.providerItemID == block.providerItemID
	})
	if again >= 0 {
		block.seq = pt.blocks[again].seq
		pt.blocks[again] = block
		return
	}
	pt.lastSeq++
	block.seq = pt.lastSeq
	pt.blocks = append(pt.blocks, block)
}

// settleProse writes a completed block's rows, and its flag change when it
// is due, then sends the client the result. A block whose write fails
// counts for nothing: its posts are not the turn's output, and the turn's
// settlement reports it (settleLostProse). One another write ended first, a
// Stop's flip of the turn's rows, counts for nothing too, with nothing to
// report.
func (r *Router) settleProse(job proseSettle, blockMeta json.RawMessage) {
	threadID := job.evt.ThreadID
	defer r.finishProse(job.src)
	written, err := r.writeProse(job, blockMeta)
	if err == nil {
		r.foundProse(job.src)
		r.emitSettledProse(job, written)
		return
	}
	lost := !errors.Is(err, store.ErrItemSettled)
	told := lost && r.providerWriteFailed(threadID, fmt.Sprintf("settle prose %s/%s", threadID, job.src.count.itemID), err)
	r.mu.Lock()
	defer r.mu.Unlock()
	pt, block := job.src.pt, job.block
	flag, unclosedFlag := block.flag, block.unclosedFlag
	block.drop()
	if lost {
		block.flag, block.unclosedFlag = raiseOnly(flag), raiseOnly(unclosedFlag)
		block.lost = true
		pt.lost = append(pt.lost, lostProse{
			block: block, rows: job.src.rows, flag: raiseOnly(job.flag), err: err, told: told,
		})
	}
	pt.recountLocked()
}

// lostProse is a completed block the store refused to settle, until the
// turn's settlement has reported it (settleLostProse).
type lostProse struct {
	block *postsBlock
	rows  []proseRow
	// flag is the raise that was refused with the rows.
	flag store.PostAttention
	err  error
	// told is true once the person was told of err.
	told bool
}

// foundProse forgets that an earlier settle of src's block was lost: the
// provider sent the block again, and it is saved in the lost one's place
// (addBlockLocked).
func (r *Router) foundProse(src *proseSource) {
	r.mu.Lock()
	defer r.mu.Unlock()
	src.pt.lost = slices.DeleteFunc(src.pt.lost, func(lost lostProse) bool {
		return src.providerItemID != "" && lost.block.providerItemID == src.providerItemID
	})
}

// raiseOnly is change when it raises the flag. A post the person may not
// see whole can still call for them, but lowers nothing.
func raiseOnly(change store.PostAttention) store.PostAttention {
	if change.Lower {
		return store.PostAttention{}
	}
	return change
}

// UnsavedPostSummary is the error row of a turn with a prose block the
// store refused to settle.
const UnsavedPostSummary = "The app could not save all of the assistant's text in this turn, so a post may be missing or incomplete."

// settleLostProse ends what turnIndex's refused blocks left (settleProse):
// it settles their rows as errored with the text that streamed, puts an
// error row on the turn, and makes the raises refused with them. A block
// any of that fails for stays for the turn's next settlement. The caller
// settled the turn's streams, and the error it returns is the turn's.
func (r *Router) settleLostProse(threadID string, turnIndex int, at int64) error {
	r.mu.Lock()
	var pt *postsTurn
	if st := r.threadStateIfPresent(threadID); st != nil {
		pt = st.postsTurns[turnIndex]
	}
	if pt == nil {
		r.mu.Unlock()
		return nil
	}
	lost := pt.lost
	pt.lost = nil
	r.mu.Unlock()

	var errs, kept = []error(nil), []lostProse(nil)
	for _, block := range lost {
		errs = append(errs, block.err)
		var failed []error
		for _, row := range block.rows {
			failed = append(failed, r.settleStreamingTextRow(threadID, row.itemID, statusErrored, func(text string) string { return text }, "", false, nil))
		}
		if !block.told {
			err := r.persistProviderErrorItem(threadID, turnIndex, UnsavedPostSummary, nil, "", "", at)
			block.told = err == nil
			failed = append(failed, err)
		}
		failed = append(failed, r.writePostFlag(threadID, pt, block.flag, block.block.seq, at))
		if err := errors.Join(failed...); err != nil {
			errs = append(errs, err)
			kept = append(kept, block)
		}
	}
	if len(kept) > 0 {
		r.mu.Lock()
		pt.lost = append(kept, pt.lost...)
		r.mu.Unlock()
	}
	return errors.Join(errs...)
}

// drop makes the block say nothing: its text did not reach the timeline, or
// the provider discarded it.
func (b *postsBlock) drop() {
	b.posts, b.quiet, b.unclosed, b.lost = 0, false, false, false
	b.flag, b.unclosedFlag = store.PostAttention{}, store.PostAttention{}
}

// finishProse releases src's streaming count, and lets the rows queued
// behind it through.
func (r *Router) finishProse(src *proseSource) {
	if src.counted {
		r.finishSettle(src.count)
	}
}

// writtenProse is one settled row and what the client has of it.
type writtenProse struct {
	row store.Item
	// fresh: the client never saw the row. whole: its text or class is not
	// what streamed.
	fresh, whole bool
	// streamEnd is the stream end the row was read at before its settle.
	streamEnd *int64
}

// writeProse writes the block's rows as its final text has them.
func (r *Router) writeProse(job proseSettle, blockMeta json.RawMessage) ([]writtenProse, error) {
	threadID := job.evt.ThreadID
	now := rowClockMillis(job.evt.Timestamp)
	settle := store.ProseSettlement{Remove: job.stale, Attention: job.flag}
	written := make([]writtenProse, 0, len(job.segments))
	// Every streamed row's observers end once, whatever becomes of the
	// write; a row with no final text to name releases them.
	ended := make(map[string]bool)
	defer func() {
		for _, row := range job.src.rows {
			if !ended[row.itemID] {
				r.endAssistantText(threadID, row.itemID, "")
			}
			r.clearStreamingPathRefs(threadID, row.itemID)
		}
	}()
	for i, segment := range job.segments {
		row := job.src.rows[i]
		if err := r.flushAndDropStreamingItem(threadID, row.itemID); err != nil {
			return nil, err
		}
		item, found, err := r.store.GetThreadItem(threadID, row.itemID)
		if err != nil {
			return nil, err
		}
		if found && item.Status != statusStreaming {
			return nil, store.ErrItemSettled
		}
		prose := store.ProseRow{}
		out := writtenProse{fresh: !found, streamEnd: item.StreamEnd}
		out.whole = !found || item.Summary != segment.Text || item.Posts != row.posts
		if out.whole {
			fresh, payload := job.src.newRow(provider.ProviderEvent{ThreadID: threadID}, row, statusCompleted, segment.Text, now)
			if found {
				fresh.Meta = item.Meta
			}
			item, prose.Payload = fresh, &payload
		}
		item.Status, item.UpdatedAt = statusCompleted, now
		ended[row.itemID] = true
		if found {
			r.endAssistantText(threadID, row.itemID, segment.Text)
		}
		r.stampSettledProse(&item, segment.Text, blockMeta)
		prose.Item = item
		settle.Rows = append(settle.Rows, prose)
		written = append(written, out)
	}
	for _, id := range job.stale {
		if err := r.flushAndDropStreamingItem(threadID, id); err != nil {
			return nil, err
		}
	}
	if len(settle.Rows) == 0 && len(settle.Remove) == 0 {
		return written, nil
	}
	pt := job.src.pt
	pt.flagMu.Lock()
	defer pt.flagMu.Unlock()
	settle.Attention = pt.dueFlag(job.flag, job.block.seq, now)
	settled, err := r.store.SettleProse(threadID, settle)
	if err != nil {
		return nil, err
	}
	for i := range written {
		written[i].row = settled.Rows[i]
	}
	r.flagWritten(threadID, pt, settle.Attention, job.block.seq, settled.Thread, settled.FlagChanged)
	return written, nil
}

// emitSettledProse sends the client a settled block: a row whose text or
// class changed whole, one it never saw as a stream, and any other as the
// settle of what it streamed.
func (r *Router) emitSettledProse(job proseSettle, written []writtenProse) {
	for i, out := range written {
		row := out.row
		switch {
		case out.fresh:
			r.afterItemPersisted(row, nil, nil, false, false)
			r.emitCompletedAsStream(row, job.segments[i].Text)
		case out.whole:
			r.afterItemPersisted(row, nil, nil, false, true)
		default:
			r.pushItemFields(row, store.ItemPartialUpdate{Status: &row.Status, Meta: &row.Meta, UpdatedAt: &row.UpdatedAt}, out.streamEnd)
		}
	}
	for _, id := range job.stale {
		r.emitItemRemove(job.evt.ThreadID, id, itemKindAssistantText)
	}
}

// postFlag is what a post segment asks of the thread's flag: raise it with
// the post's first line as its reason, lower it, or nothing.
func postFlag(segment posttags.Text) store.PostAttention {
	switch needs := segment.Segment.Needs; needs {
	case posttags.NeedsUnset:
		return store.PostAttention{}
	case posttags.NeedsNone:
		return store.PostAttention{Lower: true}
	default:
		return store.PostAttention{Kind: needs, Reason: cmp.Or(postReason(segment.Text), needs)}
	}
}

// postReason is a post's first line that has text, as one plain line of at
// most store.MaxAttentionReasonRunes characters: the sidebar shows it on
// the thread's row.
func postReason(text string) string {
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(strings.Map(func(r rune) rune {
			switch {
			case r == '\t':
				return ' '
			case unicode.In(r, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Zl, unicode.Zp):
				return -1
			}
			return r
		}, line))
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > store.MaxAttentionReasonRunes {
			line = strings.TrimSpace(string([]rune(line)[:store.MaxAttentionReasonRunes]))
		}
		return line
	}
	return ""
}

// dueFlag is change, the flag change of the turn's block seq, unless a
// later block's was written already: blocks settle on their own goroutines,
// and the last one's needs stands. Caller holds flagMu.
func (pt *postsTurn) dueFlag(change store.PostAttention, seq int, now int64) store.PostAttention {
	if seq < pt.flaggedSeq {
		return store.PostAttention{}
	}
	if change.Kind != "" {
		change.At = now
	}
	return change
}

// flagWritten records and announces a committed flag change. Caller holds
// flagMu, so the announcements keep the order of the writes.
func (r *Router) flagWritten(threadID string, pt *postsTurn, change store.PostAttention, seq int, thread store.Thread, changed bool) {
	if change == (store.PostAttention{}) {
		return
	}
	pt.flaggedSeq = seq
	if changed && r.postFlagChanged != nil {
		r.postFlagChanged(threadID, thread)
	}
}

// writePostFlag makes change, a flag change of the turn's block seq, unless
// a later block's stands.
func (r *Router) writePostFlag(threadID string, pt *postsTurn, change store.PostAttention, seq int, at int64) error {
	pt.flagMu.Lock()
	defer pt.flagMu.Unlock()
	change = pt.dueFlag(change, seq, at)
	if change == (store.PostAttention{}) {
		return nil
	}
	thread, changed, err := r.store.SetPostAttention(threadID, change)
	if err != nil {
		return fmt.Errorf("triage: set the flag of %s for a post: %w", threadID, err)
	}
	r.flagWritten(threadID, pt, change, seq, thread, changed)
	return nil
}

// UnsavedPostFlagSummary is the error row of a turn whose flag change the
// store refused at its end.
const UnsavedPostFlagSummary = "The app could not save what a post in this turn asked of the thread's flag, so the sidebar may show the wrong flag."

// completePostsTurn ends turnIndex's output at the turn's clean end: a post
// its block left unclosed is complete, and the flag changes still waiting
// are made, the last one standing. When the write fails, the turn gets an
// error row, and they wait on for its next settlement. A turn that lost a
// block (settleProse) lowers nothing here. Its caller settled the turn's
// streams.
func (r *Router) completePostsTurn(threadID string, turnIndex int, at int64) error {
	r.mu.Lock()
	st := r.threadStateIfPresent(threadID)
	if st == nil || st.postsTurns[turnIndex] == nil {
		r.mu.Unlock()
		return nil
	}
	pt := st.postsTurns[turnIndex]
	var change store.PostAttention
	seq, lost := 0, false
	for _, block := range pt.blocks {
		lost = lost || block.lost
		if block.unclosed {
			block.unclosed = false
			block.posts++
		}
		if due := cmp.Or(block.unclosedFlag, block.flag); due != (store.PostAttention{}) {
			change, seq = due, block.seq
		}
	}
	if lost {
		change = raiseOnly(change)
	}
	pt.recountLocked()
	r.mu.Unlock()

	if err := r.writePostFlag(threadID, pt, change, seq, at); err != nil {
		return errors.Join(err, r.persistProviderErrorItem(threadID, turnIndex, UnsavedPostFlagSummary, nil, "", "", at))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, block := range pt.blocks {
		block.flag, block.unclosedFlag = store.PostAttention{}, store.PostAttention{}
	}
	return nil
}

// cleanPostsEnd reports whether evt ends turnIndex, a posts turn, cleanly:
// an ordinary end of the model's (OrdinaryModelEnd) that postsTurnEndsWhole
// allows.
func (r *Router) cleanPostsEnd(evt provider.ProviderEvent, turnIndex int) bool {
	end, ok := evt.TurnComplete.(*provider.WireTurnCompleteMeta)
	return ok && end.OrdinaryModelEnd && r.postsTurnEndsWhole(evt.ThreadID, evt.SessionToken, turnIndex)
}

// postsTurnEndsWhole reports whether turnIndex, a posts turn of
// sessionToken's session whose model ended its text, ends as the model left
// it: no Stop covers it, one accepted and not yet sent included, and the end
// is not a pause for background agents.
func (r *Router) postsTurnEndsWhole(threadID, sessionToken string, turnIndex int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return false
	}
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	pt := st.postsTurns[turnIndex]
	return pt != nil && !pt.waiting && !st.postsTurnStoppedLocked(turnIndex, pt)
}

// abandonPostsBlocksLocked takes back what the discarded blocks of a response
// said about the turn's output, from block index from on.
func (st *threadState) abandonPostsBlocksLocked(turnIndex int, apiMessageID string, from int) {
	pt := st.postsTurns[turnIndex]
	if pt == nil {
		return
	}
	for _, block := range pt.blocks {
		if block.identified && block.identity.apiMessageID == apiMessageID && block.identity.index >= from {
			block.drop()
		}
	}
	pt.recountLocked()
}

// settleProseSources ends the open prose blocks of turnIndex. A completed
// status seals each with the text it streamed. Any other keeps the
// streamed rows with that status, and the block says nothing about the
// turn's output. It returns the settles for its caller to run off r.mu.
func (r *Router) settleProseSources(threadID string, turnIndex int, status string) (settles []func() error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return nil
	}
	for key, src := range st.proseSources {
		if src.turnIndex != turnIndex {
			continue
		}
		if status == statusCompleted {
			evt := provider.ProviderEvent{ThreadID: threadID, Timestamp: time.Now()}
			job := r.sealProseLocked(st, src, evt, src.raw.String(), false)
			settles = append(settles, func() error {
				r.settleProse(job, nil)
				return nil
			})
			continue
		}
		delete(st.proseSources, key)
		settles = append(settles, func() error {
			defer r.finishProse(src)
			var errs []error
			for _, row := range src.rows {
				errs = append(errs, r.settleStreamingTextRow(threadID, row.itemID, status, interruptedSummary, "", false, nil))
			}
			return errors.Join(errs...)
		})
	}
	return settles
}

// dropProseSourcesLocked forgets the open prose blocks of turnIndex, or of
// every turn when allTurns is set, without settling them.
func (r *Router) dropProseSourcesLocked(threadID string, st *threadState, turnIndex int, allTurns bool) {
	for key, src := range st.proseSources {
		if !allTurns && src.turnIndex != turnIndex {
			continue
		}
		delete(st.proseSources, key)
		if src.counted {
			r.decStreamingCounts(threadID, "")
		}
		for _, row := range src.rows {
			st.dropStreamRowLocked(row.itemID)
		}
		if len(src.rows) > 0 {
			log.Printf("triage: dropped the open prose block %s of %s/%d unsettled", src.count.itemID, threadID, src.turnIndex)
		}
	}
}

// endPostsProseBeforeTool ends the root prose block still open when evt, a
// root tool start, arrives: tags never join text across a tool call. It is
// for a provider whose tool start follows its text's end on the wire, which
// a missing block end would leave open. It settles the block before it
// returns, so no row the settle adds lands after the tool's.
func (r *Router) endPostsProseBeforeTool(evt provider.ProviderEvent) {
	turn, posts, err := r.postsProseTurn(evt)
	if err != nil || !posts {
		if err != nil {
			r.providerWriteFailed(evt.ThreadID, "end prose before tool start", err)
		}
		return
	}
	for _, settle := range r.settleProseSources(evt.ThreadID, turn, statusCompleted) {
		if err := settle(); err != nil {
			r.providerWriteFailed(evt.ThreadID, "end prose before tool start", err)
		}
	}
}
