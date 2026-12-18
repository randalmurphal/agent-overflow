package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
)

// FoldUserTextRows rewrites one user_text row to the JOIN of itself and a set
// of earlier rows, and deletes those earlier rows, in ONE transaction.
//
// It exists for the Claude CLI's queue-boundary merge: several messages AO
// dispatched at separate drains can reach the provider as a single transcript
// entry carrying only the last message's uuid. AO folds its rows to match, so
// one AO message stays one transcript entry and a revert slices SQLite and the
// session file at the same place (internal/triage/claude_merge_fold.go).
//
// Atomic because a partial fold is a visibly wrong conversation: a summary
// rewritten without the deletes shows every folded message twice, and deletes
// without the rewrite lose the text outright. Message anchors for the deleted
// rows follow them through the items FK cascade.
//
// The survivor keeps its own (turn_index, item_index): the provider consumed
// the merged message where the LAST member was written, which is where that
// row already sits. Gaps left in item_index are ordering-irrelevant — nothing
// reads the values, only their order — so no renumber runs.
//
// deferredIDs are the merged messages that never had a row. The review
// drafts a queued message claimed settle when the provider confirms it
// (ClaimDiffReviewCommentsSent); the fold is that confirmation for every
// merged message, folded or deferred, since the survivor carries their
// text.
//
// When the joined meta marks the opening of a session
// (MetaKeyOpensSession), the survivor's turn holds the message that
// carried it, and the session's opening is taken there
// (takeFoldedOpeningTx).
//
// Returns the survivor row as stored.
func (s *Store) FoldUserTextRows(threadID, survivorID string, foldedIDs, deferredIDs []string, summary, meta string, updatedAt int64) (Item, error) {
	if threadID == "" || survivorID == "" {
		return Item{}, fmt.Errorf("store: fold user text rows: thread id and survivor id are required")
	}
	if slices.Contains(foldedIDs, survivorID) || slices.Contains(deferredIDs, survivorID) {
		return Item{}, fmt.Errorf("store: fold user text rows %s/%s: the survivor cannot also be folded away", threadID, survivorID)
	}
	if len(foldedIDs) == 0 && len(deferredIDs) == 0 {
		return Item{}, fmt.Errorf("store: fold user text rows %s/%s: no rows to fold", threadID, survivorID)
	}
	merged, err := json.Marshal(uniqueNonEmptyStrings(append(slices.Clone(foldedIDs), deferredIDs...)))
	if err != nil {
		return Item{}, fmt.Errorf("store: fold user text rows %s/%s: encode merged ids: %w", threadID, survivorID, err)
	}

	// The fold carries no card: it recomputes the chains of the rows it
	// rewrites and deletes before it commits.
	var survivor Item
	err = s.bulkWriteItems(threadID, "fold user text rows "+threadID+"/"+survivorID, func(tx *sql.Tx, w *cardWrite) error {
		// Localize any imported row this touches BEFORE mutating, so an
		// overlay thread folds its own copies rather than the shared base.
		old, err := readMutableSubagentRowTx(tx, threadID, survivorID, "store: fold user text rows")
		if err != nil {
			return err
		}
		for _, id := range foldedIDs {
			if err := requireMutableItemTx(tx, threadID, id, "store: fold user text rows"); err != nil {
				return err
			}
		}

		row := old
		row.summary = summary
		row.setMeta(meta)
		if err := w.updated(old, row); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE items SET summary = ?, meta = ?, updated_at = ? WHERE thread_id = ? AND id = ?`,
			summary, meta, updatedAt, threadID, survivorID,
		); err != nil {
			return fmt.Errorf("store: fold survivor %s/%s: %w", threadID, survivorID, err)
		}
		for _, id := range foldedIDs {
			deleted, err := scanSubagentRow(tx.QueryRow(
				`DELETE FROM items WHERE thread_id = ? AND id = ? RETURNING `+subagentRowColumns(""),
				threadID, id,
			))
			if err != nil {
				return fmt.Errorf("store: fold delete %s/%s: %w", threadID, id, err)
			}
			w.deleted(deleted)
		}
		if _, err := tx.Exec(
			`UPDATE diff_review_comments
			    SET claim_settles = ''
			  WHERE claim_item_id <> '' AND claim_thread_id = ? AND claim_item_id IN (SELECT value FROM json_each(?)) AND claim_settles <> ''`,
			threadID, string(merged),
		); err != nil {
			return fmt.Errorf("store: fold %s/%s: settle the review claims of merged messages: %w", threadID, survivorID, err)
		}
		if _, err := tx.Exec(`DELETE FROM flush_queue_items WHERE thread_id=? AND dispatch_item_id<>'' AND dispatch_item_id IN (SELECT value FROM json_each(?))`, threadID, string(merged)); err != nil {
			return fmt.Errorf("store: retire folded flush rows: %w", err)
		}
		if err := w.finish(); err != nil {
			return err
		}
		if survivor, err = readBackItemTx(tx, threadID, survivorID); err != nil {
			return fmt.Errorf("store: fold re-read %s/%s: %w", threadID, survivorID, err)
		}
		return takeFoldedOpeningTx(tx, threadID, meta, survivor.TurnIndex)
	})
	if err != nil {
		return Item{}, err
	}
	return survivor, nil
}

// MetaKeyOpensSession is the user-row meta key that names the session
// whose opening the row's message carried (usermessage.Meta.OpensSession).
const MetaKeyOpensSession = "opensSession"

// takeFoldedOpeningTx records that the session whose opening a folded row
// carries was taken in turn, the survivor's: the provider's merge put the
// message that carried it there, whatever turn an earlier acceptance of
// that message recorded. The merge's echo is the provider's acceptance, so
// an opening no acceptance recorded yet is taken too, and a later one
// changes nothing (MarkSessionOpeningTaken keeps the first). A fold whose
// row carries no opening runs no statement.
func takeFoldedOpeningTx(tx *sql.Tx, threadID, meta string, turn int) error {
	endTurn, err := opensSessionOf(meta)
	if err != nil || endTurn == 0 {
		return err
	}
	if _, err := tx.Exec(`UPDATE thread_sessions SET opening_turn = ?
		WHERE thread_id = ? AND end_turn = ?`, turn, threadID, endTurn); err != nil {
		return fmt.Errorf("store: fold %s: take the opening its merged message carried in turn %d: %w", threadID, turn, err)
	}
	return nil
}

// opensSessionOf is the session a user row's meta marks its message as
// opening (MetaKeyOpensSession), 0 for none.
func opensSessionOf(meta string) (int, error) {
	if meta == "" {
		return 0, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(meta), &fields); err != nil {
		return 0, fmt.Errorf("store: read the session a user row opens: %w", err)
	}
	raw, ok := fields[MetaKeyOpensSession]
	if !ok {
		return 0, nil
	}
	var endTurn int
	if err := json.Unmarshal(raw, &endTurn); err != nil {
		return 0, fmt.Errorf("store: read the session a user row opens: %w", err)
	}
	return endTurn, nil
}
