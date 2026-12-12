package store

import (
	"bytes"
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func storedPosts(t *testing.T, s *Store, threadID, itemID string) int {
	t.Helper()
	var posts int
	if err := s.db.QueryRow(`SELECT posts FROM items WHERE thread_id = ? AND id = ?`, threadID, itemID).Scan(&posts); err != nil {
		t.Fatalf("read posts of %s/%s: %v", threadID, itemID, err)
	}
	return posts
}

// A whole-row rewrite never lowers a top-level row's posts: a rewrite
// rebuilt from its event after the process that ran the turn is gone
// writes PostsNone, and the row keeps its turn; a post stays a post when
// a write puts it in its turn again. The row each write returns says so.
func TestItemRewritesKeepPosts(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	for _, tc := range []struct {
		id      string
		posts   int
		rewrite []int
	}{
		{"turn-row", PostsTurn, []int{PostsNone, PostsTurn}},
		{"post", PostsPost, []int{PostsNone, PostsTurn}},
		{"ordinary", PostsNone, []int{PostsNone}},
	} {
		item := contractItem("t", tc.id, 0)
		item.Kind, item.Posts = "assistant_text", tc.posts
		if _, err := s.UpsertItem(item, nil); err != nil {
			t.Fatalf("write %s: %v", tc.id, err)
		}
		for _, posts := range tc.rewrite {
			item.Posts, item.Summary = posts, item.Summary+" again"
			got, err := s.UpsertItem(item, nil)
			if err != nil {
				t.Fatalf("rewrite %s with posts %d: %v", tc.id, posts, err)
			}
			if got.Posts != tc.posts || storedPosts(t, s, "t", tc.id) != tc.posts {
				t.Errorf("%s rewritten with posts %d: returned %d, stored %d, want %d",
					tc.id, posts, got.Posts, storedPosts(t, s, "t", tc.id), tc.posts)
			}
		}
	}
	item := contractItem("t", "later", 0)
	item.Kind = "assistant_text"
	if _, err := s.UpsertItem(item, nil); err != nil {
		t.Fatal(err)
	}
	item.Posts = PostsTurn
	if got, err := s.UpsertItem(item, nil); err != nil || got.Posts != PostsTurn {
		t.Fatalf("a rewrite in a posts turn returned posts %d, %v; want %d", got.Posts, err, PostsTurn)
	}
}

// A confirmed message's placement puts every row of its group in the
// target turn's posts value, a row it moves and a row it inserts alike,
// and the in-place confirmation does the same for its row even when its
// meta does not change.
func TestUserConfirmationsTakeTheTurnsPosts(t *testing.T) {
	s := newTestStore(t)
	seedPlacement(t, s)
	boundary, err := s.CaptureUserPlacementBoundary("t", 0, []string{"a", "new"})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.PlaceUserItemsAfterBoundary("t", 0, boundary, []Item{{ID: "a"}, placementItem("t", "new", "user_text", 0)}, nil, PostsTurn, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows[:2] {
		if row.Posts != PostsTurn || storedPosts(t, s, "t", row.ID) != PostsTurn {
			t.Errorf("placed %s: returned posts %d, stored %d, want %d", row.ID, row.Posts, storedPosts(t, s, "t", row.ID), PostsTurn)
		}
	}
	if storedPosts(t, s, "t", "b") != PostsNone {
		t.Error("the placement changed a row outside its group")
	}

	same := func(meta string, _ int) (string, error) { return meta, nil }
	row, err := s.UpdateItemMetaAtBoundary("t", "b", "", same, PostsTurn, 21)
	if err != nil {
		t.Fatal(err)
	}
	if row.Posts != PostsTurn || storedPosts(t, s, "t", "b") != PostsTurn {
		t.Errorf("confirmed in place: returned posts %d, stored %d, want %d", row.Posts, storedPosts(t, s, "t", "b"), PostsTurn)
	}
	if row, err := s.UpdateItemMetaAtBoundary("t", "b", "", same, PostsNone, 22); err != nil || row.Posts != PostsTurn {
		t.Errorf("a confirmation outside posts mode lowered the row to %d, %v", row.Posts, err)
	}
}

// A write of posts alone is a write a read returns: it moves the row's
// revision and its thread's stamp.
func TestAPostsWriteMovesTheRevision(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	item := contractItem("t", "row", 0)
	if err := insertCarded(s, item); err != nil {
		t.Fatal(err)
	}
	thread, row := threadHistoryRevForTest(t, s, "t"), itemRevisionOf(t, s, "t", "row")
	if _, err := s.db.Exec(`UPDATE items SET posts = 1 WHERE thread_id = 't' AND id = 'row'`); err != nil {
		t.Fatal(err)
	}
	if got := threadHistoryRevForTest(t, s, "t"); got != thread+1 {
		t.Errorf("thread history_rev after a posts write = %d, want %d", got, thread+1)
	}
	if got := itemRevisionOf(t, s, "t", "row"); got != thread+1 || got == row {
		t.Errorf("row rev after a posts write = %d (was %d), want %d", got, row, thread+1)
	}
}

// A row a fork shows keeps its posts: the shown-history guard refuses a
// write of posts alone.
func TestAShownRowsPostsAreImmutable(t *testing.T) {
	s := newTestStore(t)
	seedLocalPostsTurn(t, s, "source", true)
	mustPointerFork(t, s, "source", "fork", throughTurn(0))
	if _, err := s.db.Exec(`UPDATE items SET posts = 0 WHERE thread_id = 'source' AND id = 'prose-1'`); err == nil || !strings.Contains(err.Error(), shownHistoryImmutable) {
		t.Fatalf("a posts write to a shown row = %v, want %q", err, shownHistoryImmutable)
	}
}

// A copy of a row a fork showed keeps the row's posts: a local row's own
// value, PostsNone for an imported row. The copies are the holder row a
// source's rewrite leaves its fork (holdCopiesTx) and the row a fork takes
// before it writes an inherited one (shadowInheritedItemTx); both are
// snapshotRowsTx's. The fork's writes say PostsNone, as a rewrite rebuilt
// from its event does, so the value each keeps is its copy's.
func TestForkCopiesKeepPosts(t *testing.T) {
	s := newTestStore(t)
	seedLocalPostsTurn(t, s, "source", true)
	mustPointerFork(t, s, "source", "fork", throughTurn(0))
	seedImportedPostsTurn(t, s, "imported")
	mustPointerFork(t, s, "imported", "imported-fork", throughTurn(0))

	rewrite := func(threadID, itemID string) {
		t.Helper()
		item, found, err := s.GetThreadItemForWrite(threadID, itemID)
		if err != nil || !found {
			t.Fatalf("read %s/%s: found=%v %v", threadID, itemID, found, err)
		}
		item.Summary, item.Posts = "rewritten by "+threadID, PostsNone
		if _, err := s.UpsertItem(item, nil); err != nil {
			t.Fatalf("rewrite %s/%s: %v", threadID, itemID, err)
		}
	}
	rewrite("source", "post")
	rewrite("fork", "prose-1")
	rewrite("imported-fork", "prose-1")

	for _, want := range []struct {
		threadID, itemID, summary string
		posts                     int
	}{
		{"fork", "post", "the post", PostsPost},
		{"fork", "prose-1", "rewritten by fork", PostsTurn},
		{"source", "prose-1", "thinking aloud", PostsTurn},
		{"imported-fork", "prose-1", "rewritten by imported-fork", PostsNone},
	} {
		row, found, err := s.GetThreadItem(want.threadID, want.itemID)
		if err != nil || !found || row.Summary != want.summary || row.Posts != want.posts {
			t.Errorf("%s reads %s as %q at posts %d (found=%v %v), want %q at posts %d",
				want.threadID, want.itemID, row.Summary, row.Posts, found, err, want.summary, want.posts)
		}
	}
	if got := storedPosts(t, s, "fork", "prose-1"); got != PostsTurn {
		t.Errorf("the fork's own copy of prose-1 stored posts %d, want %d", got, PostsTurn)
	}
}

// A conversation moved or copied to another store keeps each row's posts.
func TestTransferKeepsPosts(t *testing.T) {
	source, destination := newTestStore(t), newTestStore(t)
	seedLocalPostsTurn(t, source, "thread-a", true)
	var snapshot bytes.Buffer
	if err := source.ExportThreadHistory(context.Background(), "thread-a", &snapshot); err != nil {
		t.Fatal(err)
	}
	target, err := source.GetThread("thread-a")
	if err != nil {
		t.Fatal(err)
	}
	target.ID = "thread-b"
	if err := destination.ImportThreadHistory(context.Background(), target, bytes.NewReader(snapshot.Bytes())); err != nil {
		t.Fatal(err)
	}
	for _, want := range postsTurnRows("thread-b", true) {
		if got := storedPosts(t, destination, "thread-b", want.ID); got != want.Posts {
			t.Errorf("%s arrived with posts %d, want %d", want.ID, got, want.Posts)
		}
	}
}

// A turn raised to PostsTurn raises its own top-level rows that stand
// lower and returns them: a child row, a post, a row already in the turn
// and a row of another turn keep their values, and a second raise changes
// nothing.
func TestRaiseTurnPostsRaisesTheTurnsLowerTopLevelRows(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	index := 0
	write := func(id string, turn int, parent string, posts int) {
		item := contractItem("t", id, index)
		index++
		item.TurnIndex, item.ParentID, item.Posts = turn, parent, posts
		if parent != "" {
			if err := insertCarded(s, item); err != nil {
				t.Fatalf("write %s: %v", id, err)
			}
			return
		}
		if _, err := s.UpsertItem(item, nil); err != nil {
			t.Fatalf("write %s: %v", id, err)
		}
	}
	write("user", 1, "", PostsNone)
	write("child", 1, "user", PostsNone)
	write("post", 1, "", PostsPost)
	write("stood", 1, "", PostsTurn)
	write("other-turn", 0, "", PostsNone)

	raised, err := s.RaiseTurnPosts("t", 1, 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(raised) != 1 || raised[0].ID != "user" || raised[0].Posts != PostsTurn || raised[0].UpdatedAt != 42 {
		t.Fatalf("raised %+v, want only user at PostsTurn", raised)
	}
	for id, want := range map[string]int{"user": PostsTurn, "child": PostsNone, "post": PostsPost, "stood": PostsTurn, "other-turn": PostsNone} {
		if got := storedPosts(t, s, "t", id); got != want {
			t.Errorf("%s posts = %d, want %d", id, got, want)
		}
	}
	if again, err := s.RaiseTurnPosts("t", 1, 43); err != nil || len(again) != 0 {
		t.Fatalf("second raise = %+v, %v; want nothing", again, err)
	}
}

// postsIndexRows reads the posts through idx_items_posts_post and through
// a scan of items, as thread/id pairs in order: the two lists must match.
func postsIndexRows(t *testing.T, s *Store) (indexed, scanned []string) {
	t.Helper()
	read := func(from string) []string {
		return queryStrings(t, s.db, `SELECT thread_id || '/' || id FROM items `+from+` WHERE posts = `+strconv.Itoa(PostsPost)+` ORDER BY thread_id, id`)
	}
	return read("INDEXED BY idx_items_posts_post"), read("NOT INDEXED")
}

// idx_items_posts_post holds exactly the posts through every write that
// changes one: the insert, a whole-row rewrite that keeps it, the copy the
// fork's holder keeps when the source rewrites a row the fork shows, the
// rewrite that makes a post a child (a child is no post), and the delete.
func TestThePostsIndexHoldsExactlyThePosts(t *testing.T) {
	s := newTestStore(t)
	check := func(step string, want ...string) {
		t.Helper()
		indexed, scanned := postsIndexRows(t, s)
		if !slices.Equal(indexed, scanned) {
			t.Fatalf("%s: the index holds %q, the posts are %q", step, indexed, scanned)
		}
		if !slices.Equal(indexed, want) {
			t.Fatalf("%s: the posts are %q, want %q", step, indexed, want)
		}
	}
	seedLocalPostsTurn(t, s, "source", true)
	check("the insert", "source/post")

	mustPointerFork(t, s, "source", "fork", throughTurn(0))
	post, found, err := s.GetThreadItemForWrite("source", "post")
	if err != nil || !found {
		t.Fatalf("read the post: %v, %v", found, err)
	}
	post.Summary = "the post, rewritten"
	if _, err := s.UpsertItem(post, nil); err != nil {
		t.Fatal(err)
	}
	indexed, _ := postsIndexRows(t, s)
	held := slices.DeleteFunc(slices.Clone(indexed), func(row string) bool { return row == "source/post" })
	if len(held) != 1 || !strings.HasSuffix(held[0], "/post") {
		t.Fatalf("after the source's rewrite the posts are %q, want the source's and its holder's copy", indexed)
	}
	check("a rewrite the fork's copy keeps", slices.Sorted(slices.Values([]string{held[0], "source/post"}))...)

	post.ParentID = "tool"
	if err := withParentCardForTest(s, post, func(item Item) error { _, err := s.UpsertItem(item, nil); return err }); err != nil {
		t.Fatal(err)
	}
	if got := storedPosts(t, s, "source", "post"); got != PostsNone {
		t.Fatalf("the post made a child stored posts %d, want %d", got, PostsNone)
	}
	check("the post made a child", held[0])

	seedLocalPostsTurn(t, s, "solo", true)
	check("a second thread's post", slices.Sorted(slices.Values([]string{held[0], "solo/post"}))...)
	if err := s.DeleteThreadItem("solo", "post"); err != nil {
		t.Fatal(err)
	}
	check("the delete", held[0])
}
