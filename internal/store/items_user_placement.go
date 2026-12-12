package store

import (
	"database/sql"
	"errors"
	"fmt"

	"agent-overflow/internal/itemmeta"
)

// CaptureUserPlacementBoundary records a stable predecessor, excluding the
// user rows that will move. Call while the provider-order drain is serialized.
// Empty means the turn's head, including when only moving rows currently exist.
func (s *Store) CaptureUserPlacementBoundary(threadID string, turnIndex int, movingItemIDs []string) (string, error) {
	sel := timelineSelection{
		Columns: func(string, string) string { return "items.id AS id, items.item_index AS item_index" },
		Turn:    boundInt, TurnArgs: []any{turnIndex},
		OrderBy: "item_index DESC, id DESC",
		Limit:   1,
	}
	if len(movingItemIDs) != 0 {
		sel.Where = `items.id NOT IN (` + placeholders(len(movingItemIDs)) + `)`
		for _, id := range movingItemIDs {
			sel.WhereArgs = append(sel.WhereArgs, id)
		}
	}
	q := s.reader()
	query, args, err := timelineArms(q, threadID, sel)
	if err != nil {
		return "", fmt.Errorf("store: capture user placement boundary: %w", err)
	}
	var id string
	err = q.QueryRow(`SELECT id FROM (`+query+`)`, args...).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: capture user placement boundary: %w", err)
	}
	return id, nil
}

// PlaceUserItemsAfterBoundary inserts or moves a top-level user-message group
// after its captured predecessor. A retry uses that same predecessor even if
// response rows have since arrived. Existing content is preserved; only the
// first row's metadata is transformed using the predecessor's CURRENT index
// (the placed first-row index for head). All affected positions and numeric promotion boundaries commit
// atomically. Returns every changed row, with the user group first, for emission.
//
// posts is the target turn's posts value for the group (Item.Posts): every
// row of the group lands in that turn, so each takes it, and a row never
// falls below its own.
//
// The first row is the message the provider confirmed it consumed: the
// review-comment claims it carries settle in the same transaction
// (settleDiffReviewClaimsTx). The rest of the group moves with it
// unconfirmed.
func (s *Store) PlaceUserItemsAfterBoundary(threadID string, turnIndex int, boundaryID string, items []Item, transformFirstMeta func(string, int) (string, error), posts int, updatedAt int64) (_ []Item, err error) {
	if threadID == "" || len(items) == 0 {
		return nil, fmt.Errorf("store: user placement requires a thread and rows")
	}
	moving := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item.ID == "" || item.ID == boundaryID {
			return nil, fmt.Errorf("store: invalid user placement item %q", item.ID)
		}
		if _, found := moving[item.ID]; found {
			return nil, fmt.Errorf("store: duplicate user placement item %q", item.ID)
		}
		moving[item.ID] = struct{}{}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: begin user placement: %w", err)
	}
	defer rollbackTx(tx, "store: invalid user placement item", &err)
	// Shifting a turn's suffix moves agent rows too; the anchors above
	// them are recomputed before the rows are read back.
	w := s.bulkItemWrites(tx, threadID, false)
	boundary := -1
	if boundaryID != "" {
		if boundary, err = turnItemIndexTx(tx, threadID, turnIndex, boundaryID); err != nil {
			return nil, fmt.Errorf("store: resolve user placement boundary %s: %w", boundaryID, err)
		}
	}
	start := boundary + 1
	group, existing, err := loadUserPlacementGroupTx(tx, threadID, turnIndex, items)
	if err != nil {
		return nil, err
	}
	suffix, err := userPlacementSuffixTx(tx, threadID, turnIndex, boundaryID, boundary, moving)
	if err != nil {
		return nil, err
	}
	if boundaryID == "" && len(suffix) > 0 && suffix[0].index < start {
		start = suffix[0].index
	}
	delta := 0
	if len(suffix) > 0 && suffix[0].index < start+len(group) {
		delta = start + len(group) - suffix[0].index
	}
	changedIDs := make([]string, 0, len(group)+len(suffix))
	changed := make(map[string]bool, len(group)+len(suffix))
	mark := func(id string) {
		if !changed[id] {
			changed[id] = true
			changedIDs = append(changedIDs, id)
		}
	}
	for _, item := range group {
		mark(item.ID)
	}
	// UNIQUE(thread, turn, item_index) is immediate. Temporarily move the
	// existing group below the turn head so swaps and suffix shifts cannot
	// collide with its old slots; only final rows escape the transaction.
	// The group is top-level user rows (loadUserPlacementGroupTx), which
	// no subagent card counts, so its moves are not recorded in w.
	park := false
	for i, item := range group {
		if existing[i] && item.ItemIndex != start+i {
			park = true
			break
		}
	}
	if park {
		bound, err := turnItemIndexBound(tx, minTurnItemIndexSQL, threadID, turnIndex)
		if err != nil {
			return nil, err
		}
		if !bound.Valid {
			return nil, fmt.Errorf("store: place user rows in %s turn %d: the turn holds none of the rows to move", threadID, turnIndex)
		}
		minimum := int(bound.Int64)
		for i, item := range group {
			if !existing[i] {
				continue
			}
			if _, err := tx.Exec(`UPDATE items SET item_index = ? WHERE thread_id = ? AND id = ?`, minimum-i-1, threadID, item.ID); err != nil {
				return nil, err
			}
		}
	}
	if delta > 0 {
		if err := shiftUserPlacementSuffixTx(tx, w, turnIndex, suffix, delta, group, updatedAt, mark); err != nil {
			return nil, err
		}
	}
	for i, item := range group {
		if i == 0 && transformFirstMeta != nil {
			resolved := boundary
			if boundaryID == "" {
				resolved = start
			}
			item.Meta, err = transformFirstMeta(item.Meta, resolved)
			if err != nil {
				return nil, err
			}
		}
		item.ItemIndex = start + i
		item.UpdatedAt = updatedAt
		if existing[i] {
			if _, err := tx.Exec(`UPDATE items SET item_index = ?, meta = ?, posts = max(posts, ?), updated_at = ? WHERE thread_id = ? AND id = ?`, item.ItemIndex, item.Meta, posts, updatedAt, threadID, item.ID); err != nil {
				return nil, err
			}
		} else {
			applyItemDefaults(&item)
			item.Posts = max(item.Posts, posts)
			if err := insertItemTx(tx, w, item, "store: insert placed user message"); err != nil {
				return nil, err
			}
		}
	}
	if err := settleDiffReviewClaimsTx(tx, threadID, group[0].ID); err != nil {
		return nil, err
	}
	if err := w.finish(); err != nil {
		return nil, err
	}
	result := make([]Item, 0, len(changedIDs))
	for _, id := range changedIDs {
		item, err := readBackItemTx(tx, threadID, id)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit user placement: %w", err)
	}
	return result, nil
}

// UpdateItemMetaAtBoundary keeps an interrupt-anchored row in place while
// resolving the separate consumption boundary in the metadata transaction.
// The row is the message the provider confirmed it consumed: the
// review-comment claims it carries settle in the same transaction. posts
// is its turn's posts value, which the row takes unless its own is higher
// (PlaceUserItemsAfterBoundary).
func (s *Store) UpdateItemMetaAtBoundary(threadID, itemID, boundaryID string, transform func(string, int) (string, error), posts int, updatedAt int64) (Item, error) {
	var item Item
	err := s.writeItems(threadID, nil, "confirm user metadata", func(tx *sql.Tx, w *cardWrite) error {
		old, err := readMutableSubagentRowTx(tx, threadID, itemID, "store: confirm user metadata")
		if err != nil {
			return err
		}
		var stored string
		var storedPosts int
		if err := tx.QueryRow(`SELECT meta, posts FROM items WHERE thread_id = ? AND id = ?`, threadID, itemID).Scan(&stored, &storedPosts); err != nil {
			return fmt.Errorf("store: confirm user metadata lookup %s/%s: %w", threadID, itemID, err)
		}
		boundary := -1
		if boundaryID != "" {
			if boundary, err = turnItemIndexTx(tx, threadID, old.turn, boundaryID); err != nil {
				return err
			}
		}
		meta, err := transform(stored, boundary)
		if err != nil {
			return err
		}
		if meta != stored || posts > storedPosts {
			if err := updateItemMetaTx(tx, w, old, meta, posts, &updatedAt); err != nil {
				return err
			}
		}
		if err := settleDiffReviewClaimsTx(tx, threadID, itemID); err != nil {
			return err
		}
		item, err = readBackItemTx(tx, threadID, itemID)
		return err
	})
	if err != nil {
		return Item{}, err
	}
	return item, nil
}

func loadUserPlacementGroupTx(tx *sql.Tx, threadID string, turnIndex int, items []Item) ([]Item, []bool, error) {
	// Copy only the caller's small group. Existing row content always wins.
	group := append([]Item(nil), items...)
	existing := make([]bool, len(group))
	for i := range group {
		item := &group[i]
		err := requireMutableItemTx(tx, threadID, item.ID, "store: place user item")
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
		if err == nil {
			row, readErr := readBackItemTx(tx, threadID, item.ID)
			if readErr != nil {
				return nil, nil, readErr
			}
			*item = row
			existing[i] = true
		}
		if item.ThreadID != threadID || item.TurnIndex != turnIndex || item.Kind != "user_text" || item.Role != "user" || item.ParentID != "" {
			return nil, nil, fmt.Errorf("store: placement item %s is not a top-level user message in the target turn", item.ID)
		}
		if !existing[i] && (item.Status == "" || item.CreatedAt == 0) {
			return nil, nil, fmt.Errorf("store: missing user placement row %s requires complete content", item.ID)
		}
	}
	return group, existing, nil
}

type userPlacementPosition struct {
	id    string
	index int
}

func userPlacementSuffixTx(tx *sql.Tx, threadID string, turnIndex int, boundaryID string, boundary int, moving map[string]struct{}) ([]userPlacementPosition, error) {
	// Find the first nonmoving suffix row. Most confirmations append and have
	// no suffix; delayed retries pay only for the rows they actually displace.
	sel := timelineSelection{
		Columns: func(string, string) string { return "items.id AS id, items.item_index AS item_index" },
		Turn:    boundInt, TurnArgs: []any{turnIndex},
		OrderBy: "item_index, id",
	}
	if boundaryID != "" {
		sel.Where, sel.WhereArgs = `items.item_index > `+boundInt, []any{boundary}
	}
	suffixQuery, suffixArgs, err := timelineArms(tx, threadID, sel)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(suffixQuery, suffixArgs...)
	if err != nil {
		return nil, err
	}
	var suffix []userPlacementPosition
	for rows.Next() {
		var row userPlacementPosition
		if err := rows.Scan(&row.id, &row.index); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		if _, skip := moving[row.id]; !skip {
			suffix = append(suffix, row)
		}
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return nil, err
	}
	return suffix, nil
}

func shiftUserPlacementSuffixTx(tx *sql.Tx, w *cardWrite, turnIndex int, suffix []userPlacementPosition, delta int, group []Item, updatedAt int64, mark func(string)) error {
	threadID := w.threadID
	olds := make([]subagentRow, len(suffix))
	for i, row := range suffix {
		old, err := readMutableSubagentRowTx(tx, threadID, row.id, "store: shift user placement suffix")
		if err != nil {
			return err
		}
		olds[i] = old
	}
	// Localize the entire suffix before changing positions: a moved row
	// must not collide with a still-imported sibling's old slot.
	for i := len(suffix) - 1; i >= 0; i-- {
		row := suffix[i]
		moved := olds[i]
		moved.index = row.index + delta
		if err := w.updated(olds[i], moved); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE items SET item_index = ?, updated_at = ? WHERE thread_id = ? AND id = ?`, row.index+delta, updatedAt, threadID, row.id); err != nil {
			return err
		}
		mark(row.id)
	}
	// Boundaries are numeric history metadata. User rows moving around them
	// do not change provider-order membership, but displaced content does.
	metaQuery, metaArgs, err := timelineArms(tx, threadID, timelineSelection{
		Columns: func(string, string) string { return "items.id, items.meta" },
		Turn:    boundInt, TurnArgs: []any{turnIndex},
		Where: `items.meta LIKE '%"promoted_echo_boundary"%'`,
	})
	if err != nil {
		return err
	}
	metas, err := tx.Query(metaQuery, metaArgs...)
	if err != nil {
		return err
	}
	type metaUpdate struct{ id, meta string }
	var updates []metaUpdate
	for metas.Next() {
		var id, meta string
		if err := metas.Scan(&id, &meta); err != nil {
			return errors.Join(err, metas.Close())
		}
		state, err := itemmeta.DecodePromotionState(meta)
		if err != nil {
			return errors.Join(err, metas.Close())
		}
		if state.HasEchoBoundary && state.EchoBoundary >= suffix[0].index {
			meta, err = itemmeta.MarkPromotedEchoBoundary(meta, state.EchoBoundary+delta)
			if err != nil {
				return errors.Join(err, metas.Close())
			}
			updates = append(updates, metaUpdate{id, meta})
		}
	}
	err = errors.Join(metas.Err(), metas.Close())
	if err != nil {
		return err
	}
	for _, update := range updates {
		old, err := readMutableSubagentRowTx(tx, threadID, update.id, "store: rebase user placement boundary")
		if err != nil {
			return err
		}
		if err := updateItemMetaTx(tx, w, old, update.meta, PostsNone, &updatedAt); err != nil {
			return err
		}
		for i := range group {
			if group[i].ID == update.id {
				group[i].Meta = update.meta
			}
		}
		mark(update.id)
	}
	return nil
}

// turnItemIndexTx resolves a row of the turn to its item_index through
// each arm's id index; sql.ErrNoRows when the turn has no such row.
func turnItemIndexTx(q sqlQueryer, threadID string, turnIndex int, id string) (int, error) {
	query, args, err := timelineArms(q, threadID, timelineSelection{
		Columns:   func(string, string) string { return "items.item_index" },
		KeyFirst:  true,
		Where:     "items.id = ? AND items.turn_index = " + boundInt,
		WhereArgs: []any{id, turnIndex},
	})
	if err != nil {
		return 0, err
	}
	var index int
	err = q.QueryRow(query, args...).Scan(&index)
	return index, err
}
