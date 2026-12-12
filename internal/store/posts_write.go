package store

import (
	"database/sql"
	"fmt"
)

// PostAttention is what a post does to its thread's attention flag, in the
// post's own write: nothing (the zero value), raise the flag (Kind, one of
// AttentionKinds, with Reason, at At), or lower it (Lower).
type PostAttention struct {
	Kind   string
	Reason string
	At     int64
	Lower  bool
}

// InsertPost inserts post, a post of a posts turn (PostsPost), as a new
// row at the end of its turn, and makes attention's change to the thread's
// flag in the same transaction: the post and its flag are written together
// or not at all. Each post is a new row with its own id; a row that
// already has post's id is an error. It returns the row as written, the
// thread row when the flag changed, and whether it changed.
func (s *Store) InsertPost(post Item, attention PostAttention) (Item, Thread, bool, error) {
	applyItemDefaults(&post)
	if err := checkPost(post, attention); err != nil {
		return Item{}, Thread{}, false, err
	}
	var flag *rowWrite
	switch {
	case attention.Lower:
		write := lowerAttentionWrite(post.ThreadID)
		flag = &write
	case attention.Kind != "":
		write, err := raiseAttentionWrite(post.ThreadID, attention.Kind, attention.Reason, attention.At)
		if err != nil {
			return Item{}, Thread{}, false, err
		}
		flag = &write
	}
	var (
		written Item
		thread  Thread
		changed bool
	)
	err := s.groupWriteItems(post.ThreadID, nil, "insert post", func(tx *sql.Tx, w *cardWrite) error {
		if err := insertNewItem(tx, w, &post, nextItemIndexTx); err != nil {
			return err
		}
		if err := w.finish(); err != nil {
			return err
		}
		var err error
		if written, err = readBackItemTx(tx, post.ThreadID, post.ID); err != nil {
			return fmt.Errorf("store: read back post %s: %w", post.ID, err)
		}
		if flag != nil {
			thread, changed, err = applyThreadRowWriteTx(tx, *flag)
		}
		return err
	})
	if err != nil {
		return Item{}, Thread{}, false, err
	}
	return written, thread, changed, nil
}

// checkPost refuses a row that is not a completed post, or a flag change
// that both raises and lowers.
func checkPost(post Item, attention PostAttention) error {
	switch {
	case post.ID == "" || post.ThreadID == "":
		return fmt.Errorf("store: insert post: a post needs an id and a thread")
	case post.Kind != "assistant_text" || post.ParentID != "" || post.Posts != PostsPost || post.Status != "completed":
		return fmt.Errorf("store: insert post %s: a post is a completed top-level assistant_text row at PostsPost", post.ID)
	case attention.Lower && attention.Kind != "":
		return fmt.Errorf("store: insert post %s: a post cannot both raise and lower the flag", post.ID)
	}
	return nil
}
