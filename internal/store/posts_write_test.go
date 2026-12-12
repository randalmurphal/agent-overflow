package store

import (
	"strings"
	"testing"
)

func postRow(threadID, id string) Item {
	item := contractItem(threadID, id, 0)
	item.Summary, item.Posts = "posted "+id, PostsPost
	return item
}

// A post goes to the end of its turn as a post, and its flag change is in
// the same write: raise, lower, or none.
func TestInsertPostWritesThePostAndItsFlag(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	if _, err := s.UpsertItem(contractItem("t", "earlier", 0), nil); err != nil {
		t.Fatal(err)
	}

	row, thread, changed, err := s.InsertPost(postRow("t", "p1"), PostAttention{Kind: AttentionDecision, Reason: "Pick a plan", At: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if row.Posts != PostsPost || row.ItemIndex != 1 || row.Summary != "posted p1" {
		t.Fatalf("post row = %+v, want a post at index 1", row)
	}
	if !changed || thread.Attention == nil || thread.Attention.Kind != AttentionDecision || thread.Attention.Reason != "Pick a plan" {
		t.Fatalf("raise: changed %v, thread %+v", changed, thread.Attention)
	}

	if _, thread, changed, err = s.InsertPost(postRow("t", "p2"), PostAttention{Lower: true}); err != nil {
		t.Fatal(err)
	}
	if !changed || thread.Attention != nil {
		t.Fatalf("lower: changed %v, attention %+v", changed, thread.Attention)
	}

	if _, _, changed, err = s.InsertPost(postRow("t", "p3"), PostAttention{}); err != nil || changed {
		t.Fatalf("no flag change: changed %v, err %v", changed, err)
	}
	got, err := s.GetThread("t")
	if err != nil {
		t.Fatal(err)
	}
	if got.Attention != nil {
		t.Fatalf("a post with no flag change moved the flag: %+v", got.Attention)
	}
}

// A post with no flag change leaves a raised flag raised.
func TestAPlainPostLeavesTheFlag(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	if _, _, err := s.SetThreadAttention("t", AttentionReview, "Look", 100); err != nil {
		t.Fatal(err)
	}
	if _, _, changed, err := s.InsertPost(postRow("t", "p1"), PostAttention{}); err != nil || changed {
		t.Fatalf("changed %v, err %v", changed, err)
	}
	got, err := s.GetThread("t")
	if err != nil {
		t.Fatal(err)
	}
	if got.Attention == nil || got.Attention.Kind != AttentionReview || got.Attention.Reason != "Look" || got.Attention.At != 100 {
		t.Fatalf("attention %+v, want the raised review flag", got.Attention)
	}
}

// A post whose id a row already has is an error, and leaves that row and
// the flag as they were.
func TestInsertPostRefusesAnIDInUse(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	first, _, _, err := s.InsertPost(postRow("t", "p1"), PostAttention{})
	if err != nil {
		t.Fatal(err)
	}
	again := postRow("t", "p1")
	again.Summary = "replaced"
	if _, _, _, err := s.InsertPost(again, PostAttention{Kind: AttentionDecision, Reason: "Pick", At: 5000}); err == nil {
		t.Fatal("a second post with the id was written")
	}
	row, found, err := s.getThreadItem(s.db, "t", "p1")
	if err != nil || !found || row.Summary != first.Summary || row.ItemIndex != first.ItemIndex {
		t.Fatalf("row %+v (found %v, err %v), want the first post", row, found, err)
	}
	got, err := s.GetThread("t")
	if err != nil {
		t.Fatal(err)
	}
	if got.Attention != nil {
		t.Fatalf("the refused post raised the flag: %+v", got.Attention)
	}
}

// The post and its flag change are written together or not at all: a flag
// write that fails leaves no post.
func TestInsertPostIsOneWrite(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	if _, err := s.db.Exec(`CREATE TRIGGER fail_flag BEFORE UPDATE OF attention_kind ON threads BEGIN SELECT RAISE(ABORT, 'flag refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.InsertPost(postRow("t", "p1"), PostAttention{Kind: AttentionProblem, Reason: "Stuck", At: 5000}); err == nil || !strings.Contains(err.Error(), "flag refused") {
		t.Fatalf("InsertPost error = %v, want the refused flag write", err)
	}
	if _, found, err := s.getThreadItem(s.db, "t", "p1"); err != nil || found {
		t.Fatalf("the post stayed after its flag write failed: found %v, err %v", found, err)
	}
}

// InsertPost writes only a post, and a flag change that is one thing.
func TestInsertPostRefusesWhatIsNotAPost(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	notPost := postRow("t", "a")
	notPost.Posts = PostsTurn
	child := postRow("t", "b")
	child.ParentID = "toolu_parent"
	tool := postRow("t", "c")
	tool.Kind = "tool_call"
	running := postRow("t", "e")
	running.Status = "streaming"
	for name, tc := range map[string]struct {
		item Item
		flag PostAttention
	}{
		"a posts turn row": {notPost, PostAttention{}},
		"a child row":      {child, PostAttention{}},
		"a tool call":      {tool, PostAttention{}},
		"a running row":    {running, PostAttention{}},
		"raise and lower":  {postRow("t", "d"), PostAttention{Kind: AttentionReview, Reason: "Look", Lower: true}},
	} {
		if _, _, _, err := s.InsertPost(tc.item, tc.flag); err == nil {
			t.Errorf("%s: InsertPost wrote it", name)
		}
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM items WHERE thread_id = 't'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows written: %d, err %v", n, err)
	}
}

// The app's own flag stands aside for a pending flag, whoever raised it,
// and replaces one the user has read.
func TestSetThreadAttentionIfNonePending(t *testing.T) {
	for _, tc := range []struct {
		name   string
		flagAt int64 // 0: no flag
		marker *int64
		raised bool
	}{
		{name: "no flag", marker: int64Ptr(100), raised: true},
		{name: "flag read", flagAt: 100, marker: int64Ptr(150), raised: true},
		{name: "flag read at its own time", flagAt: 150, marker: int64Ptr(150), raised: true},
		{name: "flag unread", flagAt: 200, marker: int64Ptr(150)},
		{name: "flag on a never-read thread", flagAt: 200},
		{name: "flag on a thread marked unread", flagAt: 200, marker: int64Ptr(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			mustCreateThread(t, s, "t")
			if tc.flagAt != 0 {
				if _, _, err := s.SetThreadAttention("t", AttentionReview, "Agent's flag", tc.flagAt); err != nil {
					t.Fatal(err)
				}
			}
			setReadMarker(t, s, "t", tc.marker)
			_, changed, err := s.SetThreadAttentionIfNonePending("t", AttentionProblem, "Ended a turn without posting", 300)
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.GetThread("t")
			if err != nil {
				t.Fatal(err)
			}
			raised := got.Attention != nil && got.Attention.Kind == AttentionProblem && got.Attention.At == 300
			if changed != tc.raised || raised != tc.raised {
				t.Fatalf("changed %v, attention %+v; want raised %v", changed, got.Attention, tc.raised)
			}
		})
	}
}
