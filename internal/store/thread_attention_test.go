package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/threadmode"
)

// readMarker is the read marker of threadID, -1 for NULL.
func readMarker(t *testing.T, s *Store, threadID string) int64 {
	t.Helper()
	got, err := s.GetThread(threadID)
	if err != nil {
		t.Fatalf("GetThread(%s): %v", threadID, err)
	}
	if got.LastReadAt == nil {
		return -1
	}
	return *got.LastReadAt
}

func setReadMarker(t *testing.T, s *Store, threadID string, at *int64) {
	t.Helper()
	if _, _, err := s.setThreadLastRead(threadID, at); err != nil {
		t.Fatalf("setThreadLastRead(%s): %v", threadID, err)
	}
}

func insertTurnAt(t *testing.T, s *Store, threadID, turnID string, index int, startedAt, completedAt int64) {
	t.Helper()
	if err := s.InsertTurn(Turn{TurnID: turnID, ThreadID: threadID, TurnIndex: index, StartedAt: startedAt}); err != nil {
		t.Fatalf("InsertTurn(%s): %v", turnID, err)
	}
	if err := s.UpdateTurnCompleted(turnID, completedAt, "end_turn", "", "", ""); err != nil {
		t.Fatalf("UpdateTurnCompleted(%s): %v", turnID, err)
	}
}

func int64Ptr(v int64) *int64 { return &v }

// A turn nobody needs to read keeps a read thread read, and changes nothing
// on a thread that still owes the user a read or was never tracked.
func TestKeepThreadReadPast(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marker *int64
		setup  func(t *testing.T, s *Store, id string)
		// first leaves out the earlier turn, so the quiet turn is the
		// thread's only one.
		first bool
		// shownAt is when the caller last showed the person a post.
		shownAt int64
		moved   bool
	}{
		{name: "read thread", marker: int64Ptr(150), moved: true},
		{name: "read exactly at the earlier turn", marker: int64Ptr(100), moved: true},
		{name: "earlier turn unread", marker: int64Ptr(99)},
		{name: "marked unread", marker: int64Ptr(0)},
		{name: "first turn of a read thread", marker: int64Ptr(150), first: true, moved: true},
		{name: "first turn of a thread marked unread", marker: int64Ptr(0), first: true},
		{name: "never tracked", marker: nil},
		{name: "first turn of a thread never tracked", marker: nil, first: true},
		{name: "marker past the turn", marker: int64Ptr(500)},
		{name: "a post shown after the marker", marker: int64Ptr(150), shownAt: 160},
		{name: "a post read", marker: int64Ptr(150), shownAt: 150, moved: true},
		{name: "flag pending", marker: int64Ptr(150), setup: func(t *testing.T, s *Store, id string) {
			if _, _, err := s.setThreadAttention(id, AttentionReview, "PR ready", 160); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "flag read", marker: int64Ptr(150), moved: true, setup: func(t *testing.T, s *Store, id string) {
			if _, _, err := s.setThreadAttention(id, AttentionReview, "PR ready", 140); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "turn error unread", marker: int64Ptr(150), setup: func(t *testing.T, s *Store, id string) {
			if _, err := s.AppendItem(Item{
				ID: "err-1", ThreadID: id, TurnIndex: 2, Kind: "error", Role: "system",
				Status: "completed", Summary: "boom", CreatedAt: 170, UpdatedAt: 170,
			}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			thr := makeThread("keep-read", "claude")
			if err := s.CreateThread(thr); err != nil {
				t.Fatalf("CreateThread: %v", err)
			}
			if !tc.first {
				insertTurnAt(t, s, thr.ID, "turn-1", 1, 50, 100)
			}
			setReadMarker(t, s, thr.ID, tc.marker)
			if tc.setup != nil {
				tc.setup(t, s, thr.ID)
			}
			before := readMarker(t, s, thr.ID)
			// The quiet turn's own completion is written first, as triage
			// settles it before it keeps the thread read.
			insertTurnAt(t, s, thr.ID, "turn-2", 2, 200, 300)

			moved, err := s.KeepThreadReadPast(thr.ID, "turn-2", 300, tc.shownAt)
			if err != nil {
				t.Fatalf("KeepThreadReadPast: %v", err)
			}
			if moved != tc.moved {
				t.Fatalf("moved = %v, want %v", moved, tc.moved)
			}
			want := before
			if tc.moved {
				want = 300
			}
			if got := readMarker(t, s, thr.ID); got != want {
				t.Errorf("marker = %d, want %d", got, want)
			}
		})
	}
}

// A turn an earlier round of which failed stays owed a read when a later
// round of it ends cleanly and moves its completion.
func TestKeepThreadReadPastLeavesAFailedTurnOwed(t *testing.T) {
	s := newTestStore(t)
	thr := makeThread("keep-read-failed", "claude")
	if err := s.CreateThread(thr); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	insertTurnAt(t, s, thr.ID, "turn-1", 1, 50, 100)
	setReadMarker(t, s, thr.ID, int64Ptr(150))
	if err := s.InsertTurn(Turn{TurnID: "turn-2", ThreadID: thr.ID, TurnIndex: 2, StartedAt: 200}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateTurnCompleted("turn-2", 300, "error", "", "", "boom"); err != nil {
		t.Fatal(err)
	}
	if moved, err := s.KeepThreadReadPast(thr.ID, "turn-2", 400, 0); err != nil || moved {
		t.Fatalf("KeepThreadReadPast = %v, %v; want unmoved: the turn failed", moved, err)
	}
	if got := readMarker(t, s, thr.ID); got != 150 {
		t.Errorf("marker = %d, want 150", got)
	}
}

// Another completed turn the user has not read keeps the thread owed a
// read even when it completed after the quiet turn started.
func TestKeepThreadReadPastCountsEveryOtherTurn(t *testing.T) {
	s := newTestStore(t)
	thr := makeThread("keep-read-overlap", "claude")
	if err := s.CreateThread(thr); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	insertTurnAt(t, s, thr.ID, "turn-1", 1, 50, 100)
	setReadMarker(t, s, thr.ID, int64Ptr(100))
	insertTurnAt(t, s, thr.ID, "turn-2", 2, 200, 250)
	insertTurnAt(t, s, thr.ID, "turn-3", 3, 260, 300)
	if moved, err := s.KeepThreadReadPast(thr.ID, "turn-3", 300, 0); err != nil || moved {
		t.Fatalf("KeepThreadReadPast = %v, %v; want unmoved: turn-2 is unread", moved, err)
	}
	if got := readMarker(t, s, thr.ID); got != 100 {
		t.Errorf("marker = %d, want 100", got)
	}
}

// An attention flag is pending until a read covers it, the same way a
// completion is, and the agent can replace or lower it.
func TestThreadAttentionClearsLikeUnread(t *testing.T) {
	s := newTestStore(t)
	thr := makeThread("attention", "claude")
	if err := s.CreateThread(thr); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	insertTurnAt(t, s, thr.ID, "turn-1", 1, 50, 100)
	setReadMarker(t, s, thr.ID, int64Ptr(100))

	if _, _, err := s.setThreadAttention(thr.ID, "urgent", "x", 200); err == nil {
		t.Fatal("the raise accepted an unknown kind")
	}
	if _, _, err := s.setThreadAttention(thr.ID, AttentionDecision, "two\nlines", 200); err == nil {
		t.Fatal("the raise accepted a reason CheckAttentionReason refuses")
	}
	row, changed, err := s.setThreadAttention(thr.ID, AttentionDecision, "Pick a release date", 200)
	if err != nil || !changed {
		t.Fatalf("raise = %v, %v; want changed", changed, err)
	}
	if want := (ThreadAttention{Kind: AttentionDecision, Reason: "Pick a release date", At: 200}); row.Attention == nil || *row.Attention != want {
		t.Fatalf("Attention = %+v, want %+v", row.Attention, want)
	}
	if row.UpdatedAt < 200 {
		t.Fatalf("UpdatedAt = %d, want the flag's 200 at least: raising a flag is activity", row.UpdatedAt)
	}
	if _, changed, err := s.setThreadAttention(thr.ID, AttentionDecision, "Pick a release date", 200); err != nil || changed {
		t.Fatalf("repeat raise = %v, %v; want unchanged", changed, err)
	}

	// The flag is a read target: opening the thread reads it.
	read, changed, _, err := s.MarkThreadReadNow(context.Background(), thr.ID)
	if err != nil || !changed {
		t.Fatalf("MarkThreadReadNow = %v, %v; want the flag to be owed a read", changed, err)
	}
	if read.LastReadAt == nil || *read.LastReadAt < 200 {
		t.Fatalf("LastReadAt = %v, want past the flag at 200", read.LastReadAt)
	}

	row, changed, err = s.setThreadAttention(thr.ID, AttentionProblem, "CI is red", *read.LastReadAt+1)
	if err != nil || !changed || row.Attention == nil || row.Attention.Kind != AttentionProblem {
		t.Fatalf("replace = %+v, %v, %v", row.Attention, changed, err)
	}
	row, changed, err = s.clearThreadAttention(thr.ID)
	if err != nil || !changed || row.Attention != nil {
		t.Fatalf("lower = %+v, %v, %v; want the flag gone", row.Attention, changed, err)
	}
	if _, changed, err := s.clearThreadAttention(thr.ID); err != nil || changed {
		t.Fatalf("repeat lower = %v, %v; want unchanged", changed, err)
	}
}

// A reason is one short line of plain text: nothing that could break the
// row it shows on or make it read as something other than what is stored.
func TestCheckAttentionReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		ok     bool
	}{
		{"a short line", "The release notes are ready", true},
		{"at the bound", strings.Repeat("é", MaxAttentionReasonRunes), true},
		{"empty", "", false},
		{"past the bound", strings.Repeat("é", MaxAttentionReasonRunes+1), false},
		{"a line break", "one\ntwo", false},
		{"a tab", "one\ttwo", false},
		{"a right-to-left override", "fix \u202egnp.exe", false},
		{"a zero-width space", "re\u200bview", false},
		{"a line separator", "one\u2028two", false},
		{"a paragraph separator", "one\u2029two", false},
		{"invalid UTF-8", "bad \xff byte", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckAttentionReason(tc.reason); (err == nil) != tc.ok {
				t.Fatalf("CheckAttentionReason(%q) = %v, want ok %v", tc.reason, err, tc.ok)
			}
		})
	}
}

// The notification facts carry a flag only while it is pending, by the
// same rule as Thread.AttentionPending.
func TestNotificationFactsCarryAPendingFlag(t *testing.T) {
	for _, tc := range []struct {
		name    string
		marker  *int64
		pending bool
	}{
		{"never tracked", nil, true},
		{"marked unread", int64Ptr(0), true},
		{"read before the flag", int64Ptr(150), true},
		{"read at the flag", int64Ptr(200), false},
		{"read after the flag", int64Ptr(250), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			thr := makeThread("facts-attention", "claude")
			if err := s.CreateThread(thr); err != nil {
				t.Fatalf("CreateThread: %v", err)
			}
			if _, _, err := s.setThreadAttention(thr.ID, AttentionReview, "PR ready", 200); err != nil {
				t.Fatal(err)
			}
			setReadMarker(t, s, thr.ID, tc.marker)
			row, err := s.GetThread(thr.ID)
			if err != nil {
				t.Fatal(err)
			}
			facts, err := s.GetThreadNotificationFacts(thr.ID)
			if err != nil {
				t.Fatal(err)
			}
			if row.AttentionPending() != tc.pending {
				t.Fatalf("AttentionPending = %v, want %v", row.AttentionPending(), tc.pending)
			}
			want := ThreadNotificationFacts{Title: row.Title, Mode: row.Mode, Exists: true}
			if tc.pending {
				want.Attention = AttentionReview
			}
			if facts != want {
				t.Fatalf("facts = %+v, want %+v", facts, want)
			}
		})
	}
	s := newTestStore(t)
	thr := makeThread("facts-no-flag", "claude")
	if err := s.CreateThread(thr); err != nil {
		t.Fatal(err)
	}
	if facts, err := s.GetThreadNotificationFacts(thr.ID); err != nil || facts.Attention != "" {
		t.Fatalf("facts with no flag = %+v, %v", facts, err)
	}
}

// A read stamp reports the threads whose pending flag it covered, and only
// those: not a flag already read, not a thread with no flag, not a thread
// whose marker was already current, and not a thread with a pending flag it
// may not stamp (a holder).
func TestMarkThreadsReadNowReportsTheFlagsItCovered(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"flag-pending", "flag-read", "no-flag", "flag-never-tracked", "flag-holder"} {
		thr := makeThread(id, "claude")
		if err := s.CreateThread(thr); err != nil {
			t.Fatal(err)
		}
		setReadMarker(t, s, id, int64Ptr(100))
	}
	for id, at := range map[string]int64{"flag-pending": 200, "flag-read": 50, "flag-never-tracked": 200, "flag-holder": 200} {
		if _, _, err := s.setThreadAttention(id, AttentionReview, "PR ready", at); err != nil {
			t.Fatal(err)
		}
	}
	setReadMarker(t, s, "flag-never-tracked", nil)
	if _, err := s.db.Exec(`UPDATE threads SET mode = ? WHERE id = ?`, threadmode.ModeHolder, "flag-holder"); err != nil {
		t.Fatalf("make holder: %v", err)
	}
	changed, flagsRead, refused, err := s.MarkThreadsReadNow(ctx, []string{"flag-pending", "flag-read", "no-flag", "flag-never-tracked", "flag-holder", "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"flag-never-tracked", "flag-pending"}; !slices.Equal(flagsRead, want) {
		t.Fatalf("flagsRead = %v, want %v", flagsRead, want)
	}
	// The thread whose only read target is a flag already read is current.
	if len(changed) != 3 || !slices.Equal(refused, []string{"flag-holder", "gone"}) {
		t.Fatalf("changed %d rows, refused %v", len(changed), refused)
	}
	// Read again with nothing new, the stamp changes nothing and covers no
	// flag a second time.
	_, flagsRead, _, err = s.MarkThreadsReadNow(ctx, []string{"flag-pending"})
	if err != nil || len(flagsRead) != 0 {
		t.Fatalf("a second read reported %v, %v", flagsRead, err)
	}
	if _, _, err := s.setThreadAttention("flag-pending", AttentionDecision, "Pick one", nowMillis()+60_000); err != nil {
		t.Fatal(err)
	}
	if _, flagsRead, _, err := s.MarkThreadsReadNow(ctx, []string{"flag-pending"}); err != nil || !slices.Equal(flagsRead, []string{"flag-pending"}) {
		t.Fatalf("a read over a new flag reported %v, %v", flagsRead, err)
	}
}

// The read mark a spawned thread gets for answering its spawner leaves a
// flag the thread raised pending: its agent asked for the user.
func TestMarkThreadReadThroughLeavesAPendingFlag(t *testing.T) {
	s := newTestStore(t)
	thr := makeThread("worker-flag", "claude")
	if err := s.CreateThread(thr); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	insertTurnAt(t, s, thr.ID, "turn-1", 1, 50, 100)
	setReadMarker(t, s, thr.ID, int64Ptr(100))
	insertTurnAt(t, s, thr.ID, "turn-2", 2, 200, 300)
	if _, _, err := s.setThreadAttention(thr.ID, AttentionDecision, "Pick the API shape", 250); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := s.MarkThreadReadThrough(context.Background(), thr.ID, 300); err != nil || changed {
		t.Fatalf("MarkThreadReadThrough = %v, %v; want no change while the flag is pending", changed, err)
	}
	row, err := s.GetThread(thr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !row.AttentionPending() {
		t.Fatalf("attention = %+v, read %v; want the flag still pending", row.Attention, row.LastReadAt)
	}
	// With the flag read, the answer's read mark applies again.
	if _, _, _, err := s.MarkThreadReadNow(context.Background(), thr.ID); err != nil {
		t.Fatal(err)
	}
	insertTurnAt(t, s, thr.ID, "turn-3", 3, time.Now().UnixMilli()+60_000, time.Now().UnixMilli()+61_000)
	third, err := s.GetThread(thr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, changed, err := s.MarkThreadReadThrough(context.Background(), thr.ID, *third.LatestTurnCompletedAt); err != nil || !changed {
		t.Fatalf("MarkThreadReadThrough after the flag was read = %v, %v; want changed", changed, err)
	}
}

// TestMarkThreadReadThroughLeavesAnUnreadPost: an answer's read mark does
// not pass a post of any turn that completed after the marker, the
// answering turn's own included, which only the person reading settles; a
// post already read and a turn's text that is not a post do not hold it.
func TestMarkThreadReadThroughLeavesAnUnreadPost(t *testing.T) {
	cases := []struct {
		name     string
		postTurn int
		posts    int
		marker   int64
		// completed is when turn 1 completed; 200 when zero.
		completed int64
		// discarded records that Claude discarded the row's response.
		discarded bool
		want      bool
	}{
		{name: "an earlier turn's unread post", postTurn: 1, posts: PostsPost, marker: 100, want: false},
		{name: "an earlier turn's post completed in the answer's millisecond", postTurn: 1, posts: PostsPost, marker: 100, completed: 300, want: false},
		{name: "the answering turn's own post", postTurn: 2, posts: PostsPost, marker: 100, want: false},
		{name: "an earlier turn's post Claude discarded", postTurn: 1, posts: PostsPost, marker: 100, discarded: true, want: true},
		{name: "an earlier turn's post already read", postTurn: 1, posts: PostsPost, marker: 200, want: true},
		{name: "an earlier turn's text that is not a post", postTurn: 1, posts: PostsTurn, marker: 100, want: true},
		{name: "an ordinary turn's answer", postTurn: 1, posts: PostsNone, marker: 100, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			thr := makeThread("posts-read-through", "claude")
			if err := s.CreateThread(thr); err != nil {
				t.Fatal(err)
			}
			completed := tc.completed
			if completed == 0 {
				completed = 200
			}
			insertTurnAt(t, s, thr.ID, "turn-1", 1, 50, completed)
			insertTurnAt(t, s, thr.ID, "turn-2", 2, 200, 300)
			if err := s.InsertItem(Item{ID: "row", ThreadID: thr.ID, TurnIndex: tc.postTurn, Kind: "assistant_text", Role: "assistant",
				Summary: "Done: PR ready.", Status: "completed", Meta: `{"api_message_id":"msg_1"}`, Posts: tc.posts, CreatedAt: 150, UpdatedAt: 150}); err != nil {
				t.Fatal(err)
			}
			if tc.discarded {
				insertAbandonedRecord(t, s, thr.ID, tc.postTurn, "msg_1", "row")
			}
			setReadMarker(t, s, thr.ID, int64Ptr(tc.marker))
			if _, changed, err := s.MarkThreadReadThrough(context.Background(), thr.ID, 300); err != nil || changed != tc.want {
				t.Fatalf("MarkThreadReadThrough = changed %v, %v; want %v", changed, err, tc.want)
			}
		})
	}
}

// An answer's read mark reads the thread's posts first, through
// idx_items_posts_post, and the completed turns only for a post it found:
// on a thread with no post its guard reads one empty index range, however
// many turns completed after the marker.
func TestMarkThreadReadThroughReadsThePostsFirst(t *testing.T) {
	s := newTestStore(t)
	thr := makeThread("read-through-plan", "claude")
	if err := s.CreateThread(thr); err != nil {
		t.Fatal(err)
	}
	insertTurnAt(t, s, thr.ID, "turn-1", 1, 50, 200)
	setReadMarker(t, s, thr.ID, int64Ptr(0))
	rec := recordStatements(t, s)
	var markErr error
	stmts := rec.capture(func() { _, _, markErr = s.MarkThreadReadThrough(context.Background(), thr.ID, 300) })
	if markErr != nil {
		t.Fatal(markErr)
	}
	var plan []planRow
	for _, stmt := range stmts {
		if strings.HasPrefix(strings.TrimSpace(stmt.query), "UPDATE threads SET last_read_at") {
			plan = explainPlan(t, s, stmt.query, stmt.args...)
		}
	}
	var guard []string
	for _, row := range plan {
		if strings.HasPrefix(row.detail, "SEARCH items") || strings.HasPrefix(row.detail, "SCAN items") ||
			strings.HasPrefix(row.detail, "SEARCH turns") || strings.HasPrefix(row.detail, "SCAN turns") {
			guard = append(guard, row.detail)
		}
	}
	if len(guard) != 2 || !strings.HasPrefix(guard[0], "SEARCH items USING INDEX idx_items_posts_post ") || !strings.HasPrefix(guard[1], "SEARCH turns") {
		t.Fatalf("the guard reads %q, want the posts index first and then the turn of each post\n%s", guard, planText(plan))
	}
}

// setThreadAttention raises threadID's flag with the write a post's needs
// makes (SettleProse), without the post: a flag as a test needs it, or as
// the retired thread_attention tool left it.
func (s *Store) setThreadAttention(threadID, kind, reason string, at int64) (Thread, bool, error) {
	write, err := raiseAttentionWrite(threadID, kind, reason, at)
	if err != nil {
		return Thread{}, false, err
	}
	return s.applyThreadRowWrite(write)
}

// clearThreadAttention lowers threadID's flag with the write a post's
// needs none makes, without the post.
func (s *Store) clearThreadAttention(threadID string) (Thread, bool, error) {
	return s.applyThreadRowWrite(lowerAttentionWrite(threadID))
}
