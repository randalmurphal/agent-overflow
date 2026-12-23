package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// PostAttention is what a post does to its thread's attention flag:
// nothing (the zero value), raise the flag (Kind, one of AttentionKinds,
// with Reason, at At), or lower it (Lower).
type PostAttention struct {
	Kind   string
	Reason string
	At     int64
	Lower  bool
}

// changes reports whether a makes any change to the flag.
func (a PostAttention) changes() bool { return a.Lower || a.Kind != "" }

// ProseSettlement is the end of one prose block of a posts turn: the rows
// its segments stand in, and what its posts do to the thread's flag.
type ProseSettlement struct {
	// Rows are the block's rows, in order. A row already stored is
	// rewritten in place, a new one goes to the end of its turn.
	Rows []ProseRow
	// Remove names streamed rows the block's final text does not hold.
	Remove    []string
	Attention PostAttention
}

// ProseRow is one completed row of a prose block, with the payload that
// replaces the stored one; a nil Payload keeps it.
type ProseRow struct {
	Item    Item
	Payload *Payload
}

// ProseSettled is what SettleProse wrote: the rows as stored, in
// ProseSettlement.Rows' order, and the thread row when the flag changed.
type ProseSettled struct {
	Rows        []Item
	Thread      Thread
	FlagChanged bool
}

// SettleProse ends one prose block of threadID in one transaction: its rows
// and its flag change are written together or not at all. The rows it
// rewrites or removes must still be streaming. When one is not, another
// write ended the block first: SettleProse writes nothing and returns
// ErrItemSettled. A row takes exactly the posts value it names, so a row
// that streamed as a post can settle as folded text.
func (s *Store) SettleProse(threadID string, settle ProseSettlement) (ProseSettled, error) {
	if err := checkProse(threadID, settle); err != nil {
		return ProseSettled{}, err
	}
	flag, err := postAttentionWrite(threadID, settle.Attention)
	if err != nil {
		return ProseSettled{}, err
	}
	var settled ProseSettled
	err = s.groupWriteItems(threadID, nil, "settle prose", func(tx *sql.Tx, w *cardWrite) error {
		settled = ProseSettled{Rows: make([]Item, 0, len(settle.Rows))}
		for _, row := range settle.Rows {
			if err := settleProseRowTx(tx, w, row); err != nil {
				return err
			}
		}
		for _, id := range settle.Remove {
			if err := removeProseRowTx(tx, w, id); err != nil {
				return err
			}
		}
		if err := w.finish(); err != nil {
			return err
		}
		for _, row := range settle.Rows {
			item, err := readBackItemTx(tx, threadID, row.Item.ID)
			if err != nil {
				return fmt.Errorf("store: read back prose %s: %w", row.Item.ID, err)
			}
			settled.Rows = append(settled.Rows, item)
		}
		if flag == nil {
			return nil
		}
		var err error
		settled.Thread, settled.FlagChanged, err = applyThreadRowWriteTx(tx, *flag)
		return err
	})
	if err != nil {
		return ProseSettled{}, err
	}
	return settled, nil
}

// SetPostAttention makes attention's change to threadID's flag, for a post
// whose row settled before its flag change was due.
func (s *Store) SetPostAttention(threadID string, attention PostAttention) (Thread, bool, error) {
	flag, err := postAttentionWrite(threadID, attention)
	if err != nil || flag == nil {
		return Thread{}, false, err
	}
	return s.applyThreadRowWrite(*flag)
}

// settleProseRowTx writes one row of a settled block.
func settleProseRowTx(tx *sql.Tx, w *cardWrite, row ProseRow) error {
	item := row.Item
	applyItemDefaults(&item)
	stored, err := readMutableSubagentRowTx(tx, item.ThreadID, item.ID, "store: settle prose")
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case stored.status != "streaming":
		return ErrItemSettled
	}
	if err := upsertPayload(tx, row.Payload, &item); err != nil {
		return err
	}
	if err := writeItemWithIndexFn(tx, w, &item, nextItemIndexTx); err != nil {
		return err
	}
	// An upsert never lowers posts; the block's final text decides it here.
	if _, err := tx.Exec(`UPDATE items SET posts = ? WHERE thread_id = ? AND id = ? AND posts <> ?`,
		item.Posts, item.ThreadID, item.ID, item.Posts); err != nil {
		return fmt.Errorf("store: settle prose %s: set posts: %w", item.ID, err)
	}
	return nil
}

// removeProseRowTx deletes one streamed row the block's final text does not
// hold.
func removeProseRowTx(tx *sql.Tx, w *cardWrite, id string) error {
	stored, err := readMutableSubagentRowTx(tx, w.threadID, id, "store: settle prose")
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if stored.status != "streaming" {
		return ErrItemSettled
	}
	_, err = deleteItemRowsTx(tx, w, "id = ?", []any{id}, "store: settle prose: remove row")
	return err
}

// postAttentionWrite is the thread write of attention; nil when it changes
// nothing.
func postAttentionWrite(threadID string, attention PostAttention) (*rowWrite, error) {
	switch {
	case attention.Lower && attention.Kind != "":
		return nil, fmt.Errorf("store: thread %s: a post cannot both raise and lower the flag", threadID)
	case !attention.changes():
		return nil, nil
	case attention.Lower:
		write := lowerAttentionWrite(threadID)
		return &write, nil
	}
	write, err := raiseAttentionWrite(threadID, attention.Kind, attention.Reason, attention.At)
	if err != nil {
		return nil, err
	}
	return &write, nil
}

// checkProse refuses rows that are not one block's completed top-level
// prose of a posts turn, and a flag change with no post to make it.
func checkProse(threadID string, settle ProseSettlement) error {
	if threadID == "" {
		return errors.New("store: settle prose: no thread")
	}
	posts := 0
	for _, row := range settle.Rows {
		item := row.Item
		switch {
		case item.ID == "" || item.ThreadID != threadID:
			return fmt.Errorf("store: settle prose %q: not a row of thread %s", item.ID, threadID)
		case item.Kind != "assistant_text" || item.ParentID != "" || item.Status != "completed":
			return fmt.Errorf("store: settle prose %s: not a completed top-level assistant_text row", item.ID)
		case item.Posts != PostsTurn && item.Posts != PostsPost:
			return fmt.Errorf("store: settle prose %s: not a row of a posts turn", item.ID)
		case item.Posts == PostsPost:
			posts++
		}
	}
	if settle.Attention.changes() && posts == 0 {
		return errors.New("store: settle prose: a flag change needs a post")
	}
	return nil
}
