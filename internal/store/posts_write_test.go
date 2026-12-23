package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func postRow(threadID, id string) Item {
	item := contractItem(threadID, id, 0)
	item.Summary, item.Posts = "posted "+id, PostsPost
	return item
}

// settlePost settles one post row with attention's flag change.
func settlePost(s *Store, post Item, attention PostAttention) (ProseSettled, error) {
	return s.SettleProse(post.ThreadID, ProseSettlement{Rows: []ProseRow{{Item: post}}, Attention: attention})
}

// streamProse writes a streaming row of a prose block with its payload.
func streamProse(t *testing.T, s *Store, id, text string, posts int) Item {
	t.Helper()
	item := contractItem("t", id, 0)
	item.Status, item.Summary, item.Posts, item.PayloadID = "streaming", text, posts, "payload-"+id
	row, err := s.UpsertItem(item, &Payload{ID: item.PayloadID, Kind: "assistant_text", Meta: "{}", Data: []byte(text)})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func proseItem(t *testing.T, s *Store, id string) (Item, bool) {
	t.Helper()
	item, found, err := s.GetThreadItem("t", id)
	if err != nil {
		t.Fatal(err)
	}
	return item, found
}

// A post new to the store goes to the end of its turn, and its flag change
// is in the same write: raise, lower, or none.
func TestSettleProseWritesThePostAndItsFlag(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	if _, err := s.UpsertItem(contractItem("t", "earlier", 0), nil); err != nil {
		t.Fatal(err)
	}

	settled, err := settlePost(s, postRow("t", "p1"), PostAttention{Kind: AttentionDecision, Reason: "Pick a plan", At: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if row := settled.Rows[0]; row.Posts != PostsPost || row.ItemIndex != 1 || row.Summary != "posted p1" {
		t.Fatalf("post row = %+v, want a post at index 1", row)
	}
	if thread := settled.Thread; !settled.FlagChanged || thread.Attention == nil || thread.Attention.Kind != AttentionDecision || thread.Attention.Reason != "Pick a plan" {
		t.Fatalf("raise: changed %v, thread %+v", settled.FlagChanged, thread.Attention)
	}

	if settled, err = settlePost(s, postRow("t", "p2"), PostAttention{Lower: true}); err != nil {
		t.Fatal(err)
	}
	if !settled.FlagChanged || settled.Thread.Attention != nil {
		t.Fatalf("lower: changed %v, attention %+v", settled.FlagChanged, settled.Thread.Attention)
	}

	if _, _, err := s.setThreadAttention("t", AttentionReview, "Look", 100); err != nil {
		t.Fatal(err)
	}
	if settled, err = settlePost(s, postRow("t", "p3"), PostAttention{}); err != nil || settled.FlagChanged {
		t.Fatalf("no flag change: changed %v, err %v", settled.FlagChanged, err)
	}
	got, err := s.GetThread("t")
	if err != nil {
		t.Fatal(err)
	}
	if got.Attention == nil || got.Attention.Kind != AttentionReview || got.Attention.At != 100 {
		t.Fatalf("a post with no flag change moved the flag: %+v", got.Attention)
	}
}

// The final text of a block decides its rows while they stream: one
// changes class and text in place, one the text does not hold goes with its
// payload, and a new one joins the turn's end.
func TestSettleProseReconcilesStreamingRows(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	first := streamProse(t, s, "a", "streamed as a post", PostsPost)
	second := streamProse(t, s, "b", "kept", PostsTurn)
	streamProse(t, s, "c", "not in the final text", PostsPost)
	before := threadHistoryRevForTest(t, s, "t")

	first.Status, first.Summary, first.Posts = "completed", "folded text", PostsTurn
	second.Status = "completed"
	settled, err := s.SettleProse("t", ProseSettlement{
		Rows: []ProseRow{
			{Item: first, Payload: &Payload{ID: first.PayloadID, Kind: "assistant_text", Meta: "{}", Data: []byte("folded text")}},
			{Item: second},
			{Item: postRow("t", "d")},
		},
		Remove: []string{"c"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ids := itemIDs(settled.Rows); !slices.Equal(ids, []string{"a", "b", "d"}) {
		t.Fatalf("settled rows = %v", ids)
	}
	a, _ := proseItem(t, s, "a")
	if a.Posts != PostsTurn || a.Summary != "folded text" || a.Status != "completed" || a.ItemIndex != first.ItemIndex {
		t.Errorf("reclassified row = %+v", a)
	}
	if data, err := s.GetPayloadData("t", "payload-a"); err != nil || string(data) != "folded text" {
		t.Errorf("replaced payload = %q, %v", data, err)
	}
	if data, err := s.GetPayloadData("t", "payload-b"); err != nil || string(data) != "kept" {
		t.Errorf("kept payload = %q, %v", data, err)
	}
	if _, found := proseItem(t, s, "c"); found {
		t.Error("the row the final text does not hold stayed")
	}
	if data, err := s.GetPayloadData("t", "payload-c"); err == nil {
		t.Errorf("the removed row's payload stayed: %q", data)
	}
	if d, found := proseItem(t, s, "d"); !found || d.Posts != PostsPost || d.ItemIndex <= second.ItemIndex {
		t.Errorf("new row = %+v (found %v)", d, found)
	}
	if after := threadHistoryRevForTest(t, s, "t"); after <= before {
		t.Errorf("history_rev stayed at %d, so a held window still proves fresh", after)
	}
}

// A block another write ended first keeps every row and the flag as that
// write left them, whichever of its rows settled.
func TestSettleProseLeavesASettledBlock(t *testing.T) {
	for name, settledID := range map[string]string{"a rewritten row": "a", "a removed row": "b"} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			seedContractThread(t, s, "t")
			first := streamProse(t, s, "a", "first", PostsPost)
			streamProse(t, s, "b", "second", PostsPost)
			errored := "errored"
			if _, err := s.UpdateItemFields("t", settledID, ItemPartialUpdate{Status: &errored}); err != nil {
				t.Fatal(err)
			}
			first.Status, first.Summary = "completed", "rewritten"
			_, err := s.SettleProse("t", ProseSettlement{
				Rows: []ProseRow{{Item: postRow("t", "new")}, {Item: first}}, Remove: []string{"b"},
				Attention: PostAttention{Kind: AttentionDecision, Reason: "Pick", At: 5000},
			})
			if !errors.Is(err, ErrItemSettled) {
				t.Fatalf("err = %v, want ErrItemSettled", err)
			}
			if a, _ := proseItem(t, s, "a"); a.Summary != "first" {
				t.Errorf("row a = %+v, want it unchanged", a)
			}
			if _, found := proseItem(t, s, "b"); !found {
				t.Error("row b was removed")
			}
			if _, found := proseItem(t, s, "new"); found {
				t.Error("a new row was written")
			}
			if got, err := s.GetThread("t"); err != nil || got.Attention != nil {
				t.Errorf("attention %+v, err %v; want none", got.Attention, err)
			}
		})
	}
}

// The rows and the flag change are written together or not at all: a flag
// write that fails leaves no post.
func TestSettleProseIsOneWrite(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	if _, err := s.db.Exec(`CREATE TRIGGER fail_flag BEFORE UPDATE OF attention_kind ON threads BEGIN SELECT RAISE(ABORT, 'flag refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := settlePost(s, postRow("t", "p1"), PostAttention{Kind: AttentionProblem, Reason: "Stuck", At: 5000}); err == nil || !strings.Contains(err.Error(), "flag refused") {
		t.Fatalf("SettleProse error = %v, want the refused flag write", err)
	}
	if _, found := proseItem(t, s, "p1"); found {
		t.Fatal("the post stayed after its flag write failed")
	}
}

// SettleProse writes only completed root prose of a posts turn, and a flag
// change that is one thing and has a post.
func TestSettleProseRefusesWhatIsNotAPostsTurnBlock(t *testing.T) {
	s := newTestStore(t)
	seedContractThread(t, s, "t")
	ordinary := postRow("t", "a")
	ordinary.Posts = PostsNone
	child := postRow("t", "b")
	child.ParentID = "toolu_parent"
	tool := postRow("t", "c")
	tool.Kind = "tool_call"
	running := postRow("t", "e")
	running.Status = "streaming"
	scratch := postRow("t", "f")
	scratch.Posts = PostsTurn
	raise := PostAttention{Kind: AttentionReview, Reason: "Look"}
	both := raise
	both.Lower = true
	for name, tc := range map[string]struct {
		item Item
		flag PostAttention
	}{
		"an ordinary row":     {ordinary, PostAttention{}},
		"a child row":         {child, PostAttention{}},
		"a tool call":         {tool, PostAttention{}},
		"a running row":       {running, PostAttention{}},
		"raise and lower":     {postRow("t", "d"), both},
		"a flag with no post": {scratch, raise},
	} {
		if _, err := settlePost(s, tc.item, tc.flag); err == nil {
			t.Errorf("%s: SettleProse wrote it", name)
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
				if _, _, err := s.setThreadAttention("t", AttentionReview, "Agent's flag", tc.flagAt); err != nil {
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
