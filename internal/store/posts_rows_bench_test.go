package store

import (
	"context"
	"fmt"
	"testing"
)

// postsBenchTurns and postsBenchChildren size the benchmark thread: each
// turn holds the person's ask, eight tool calls, an Agent launch with
// postsBenchChildren subagent rows, three thinking rows and two
// assistant_text rows, about 13,500 rows in all.
const (
	postsBenchTurns    = 300
	postsBenchChildren = 30
)

// postsBenchToolMeta and postsBenchProseMeta are about 350 bytes each, the
// size of a tool call's and an answer's stored meta, so a read that parses
// meta pays what it pays on a real thread.
const (
	postsBenchToolMeta = `{"input":{"command":"go test ./internal/store -run TestOutputReadersSkipFoldedRows -count 1","description":"Run the store tests that read posts"},` +
		`"toolUseId":"toolu_01HbYk3mZQ9vT2xLpR7sWnAe","apiMessageId":"msg_01JcV8rT4uYq2Wz5kLm9NpXd","launch_stamps":{"started_at":1700000000000,"cwd":"/work/repo"},` +
		`"pathRefs":[{"path":"internal/store/posts_rows.go","line":42}]}`
	postsBenchProseMeta = `{"apiMessageId":"msg_01JcV8rT4uYq2Wz5kLm9NpXd","stop_reason":"end_turn","pathRefs":[{"path":"internal/store/posts_rows.go","line":42},` +
		`{"path":"internal/store/activity_run_scan.go","line":118},{"path":"internal/store/items_write.go","line":686},{"path":"frontend/src/lib/utils/postsRows.ts","line":31}],` +
		`"usage":{"input_tokens":18234,"output_tokens":912,"cache_read_input_tokens":120443}}`
)

// seedPostsBenchThread writes the benchmark thread. With posts, its last
// turn is a posts turn whose two answers are folded prose behind one post
// that opens the turn, the costliest shape for the output probe: the
// reads walk past every folded row of the turn.
func seedPostsBenchThread(b *testing.B, s *Store, threadID string, posts bool) (lastAsk string) {
	b.Helper()
	if err := s.CreateThread(makeThread(threadID, "claude")); err != nil {
		b.Fatal(err)
	}
	for turn := range postsBenchTurns {
		if err := s.InsertTurn(Turn{TurnID: fmt.Sprintf("%s:%d", threadID, turn), ThreadID: threadID, TurnIndex: turn, StartedAt: int64(turn + 1)}); err != nil {
			b.Fatal(err)
		}
		turnPosts := PostsNone
		if posts && turn == postsBenchTurns-1 {
			turnPosts = PostsTurn
		}
		index := 0
		add := func(id, kind, toolName, parent string, rowPosts int) {
			b.Helper()
			meta := "{}"
			switch kind {
			case "tool_call":
				meta = postsBenchToolMeta
			case "assistant_text":
				meta = postsBenchProseMeta
			}
			item := Item{
				ID: fmt.Sprintf("%s-%d-%s", threadID, turn, id), ThreadID: threadID, TurnIndex: turn, ItemIndex: index,
				Kind: kind, Role: "assistant", Status: "completed", Summary: id, ToolName: toolName,
				ParentID: parent, Meta: meta, Posts: rowPosts, CreatedAt: int64(turn*1000 + index + 1),
			}
			if kind == "user_text" {
				item.Role = "user"
			}
			index++
			if err := insertCarded(s, item); err != nil {
				b.Fatalf("insert %s: %v", item.ID, err)
			}
		}
		lastAsk = fmt.Sprintf("%s-%d-ask", threadID, turn)
		add("ask", "user_text", "", "", PostsNone)
		if turnPosts != PostsNone {
			add("post", "assistant_text", "", "", PostsPost)
		}
		launch := fmt.Sprintf("%s-%d-agent", threadID, turn)
		add("agent", "tool_call", "Agent", "", turnPosts)
		for child := range postsBenchChildren {
			add(fmt.Sprintf("child-%d", child), "tool_call", "Bash", launch, PostsNone)
		}
		for tool := range 8 {
			add(fmt.Sprintf("tool-%d", tool), "tool_call", "Read", "", turnPosts)
			if tool%3 == 0 {
				add(fmt.Sprintf("thinking-%d", tool), "thinking", "", "", turnPosts)
			}
		}
		add("prose", "assistant_text", "", "", turnPosts)
		add("answer", "assistant_text", "", "", turnPosts)
	}
	return lastAsk
}

// BenchmarkOutputReads times every read whose SQL the posts column
// changed, on an ordinary thread and on one whose last turn is a posts
// turn: the output reads, the tail page and one 512-row chunk of the run
// scan (activityScanChunkRows). Run it on the parent commit with the
// output readers replaced by LastTopLevelTurnItem/LastTopLevelItem(...,
// "assistant_text") for the before numbers (this change removed those
// two).
func BenchmarkOutputReads(b *testing.B) {
	for _, posts := range []bool{false, true} {
		s := newBenchStore(b)
		threadID := fmt.Sprintf("bench-posts-%v", posts)
		lastAsk := seedPostsBenchThread(b, s, threadID, posts)
		last := postsBenchTurns - 1
		reads := []struct {
			name string
			read func() error
		}{
			{"turn answer", func() error { _, _, err := s.LastTurnOutputItem(threadID, last); return err }},
			{"thread answer", func() error { _, _, err := s.LastOutputItem(threadID); return err }},
			{"last message", func() error { _, err := s.ListThreadLastMessages([]string{threadID}, ""); return err }},
			{"title context", func() error { _, _, err := s.ThreadTitleContextItems(threadID, 200); return err }},
			{"turn preview", func() error { _, _, err := s.ThreadTurnPreview(threadID, lastAsk); return err }},
			{"tail page", func() error {
				_, err := s.ListItemsBeforeCursor(context.Background(), threadID, timelineTailBound(), 60, RunShipPolicy{WindowRows: 30}, TimelineSelection{})
				return err
			}},
			{"run scan chunk", func() error {
				walk := newActivityScanWalk(s.reader(), threadID, timelineTailBound(), false, timelineScope{})
				if err := walk.fill(); err != nil {
					return err
				}
				if len(walk.buf) != activityScanChunkRows {
					return fmt.Errorf("scanned %d rows, want %d", len(walk.buf), activityScanChunkRows)
				}
				return nil
			}},
		}
		for _, read := range reads {
			b.Run(fmt.Sprintf("posts=%v/%s", posts, read.name), func(b *testing.B) {
				for b.Loop() {
					if err := read.read(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// seedLongOrdinaryThread writes threadID with turns completed turns of 100
// top-level rows each and no post, in one transaction, and leaves its read
// marker at zero.
func seedLongOrdinaryThread(b *testing.B, s *Store, threadID string, turns int) (lastCompleted int64) {
	b.Helper()
	if err := s.CreateThread(makeThread(threadID, "claude")); err != nil {
		b.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for turn := range turns {
		started := int64(turn+1) * 1000
		lastCompleted = started + 500
		if _, err := tx.Exec(`INSERT INTO turns (turn_id, thread_id, turn_index, started_at, completed_at, stop_reason) VALUES (?, ?, ?, ?, ?, 'end_turn')`,
			fmt.Sprintf("%s:%d", threadID, turn), threadID, turn, started, lastCompleted); err != nil {
			b.Fatal(err)
		}
		for index := range 100 {
			kind, role, meta := "tool_call", "assistant", postsBenchToolMeta
			switch {
			case index == 0:
				kind, role, meta = "user_text", "user", "{}"
			case index%25 == 0:
				kind, meta = "assistant_text", postsBenchProseMeta
			}
			if _, err := tx.Exec(`INSERT INTO items (id, thread_id, turn_index, item_index, kind, role, status, summary, meta, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, 'completed', 'row', ?, ?, ?)`,
				fmt.Sprintf("%s-%d-%d", threadID, turn, index), threadID, turn, index, kind, role, meta, started+int64(index), started+int64(index)); err != nil {
				b.Fatal(err)
			}
		}
	}
	if _, err := tx.Exec(`UPDATE threads SET last_read_at = 0 WHERE id = ?`, threadID); err != nil {
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return lastCompleted
}

// BenchmarkMarkThreadReadThroughOnALongOrdinaryThread is an answer's read
// mark on a thread whose marker is at zero, the most completed turns the
// guard against another turn's unread post can see. The thread has no
// post, so the guard finds none.
func BenchmarkMarkThreadReadThroughOnALongOrdinaryThread(b *testing.B) {
	for _, turns := range []int{50, 500, 2000} {
		b.Run(fmt.Sprintf("%d turns", turns), func(b *testing.B) {
			s := newBenchStore(b)
			threadID := fmt.Sprintf("long-%d", turns)
			at := seedLongOrdinaryThread(b, s, threadID, turns)
			ctx := context.Background()
			for b.Loop() {
				b.StopTimer()
				if _, err := s.db.Exec(`UPDATE threads SET last_read_at = 0 WHERE id = ?`, threadID); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if _, changed, err := s.MarkThreadReadThrough(ctx, threadID, at); err != nil || !changed {
					b.Fatalf("MarkThreadReadThrough = %v, %v; want the mark", changed, err)
				}
			}
		})
	}
}
