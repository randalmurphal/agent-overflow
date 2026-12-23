package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const postsTurnAt = int64(1_700_000_200_000)

// postsTurnRows is one turn of a posts session: the person's ask, a tool
// call, prose, a generated image, a post, more prose and an async question
// card. marked=false is the same turn before posts mode existed.
func postsTurnRows(threadID string, marked bool) []Item {
	posts := func(value int) int {
		if !marked {
			return PostsNone
		}
		return value
	}
	image := `{"generatedImage":{"sourceItemId":"tool"}}`
	rows := []Item{
		{ID: "ask", Kind: "user_text", Role: "user", Summary: "the ask", Meta: "{}"},
		{ID: "tool", Kind: "tool_call", Role: "assistant", ToolName: "Bash", Summary: "Bash", Meta: "{}", Posts: posts(PostsTurn)},
		{ID: "prose-1", Kind: "assistant_text", Role: "assistant", Summary: "thinking aloud", Meta: "{}", Posts: posts(PostsTurn)},
		{ID: "image", Kind: "assistant_text", Role: "assistant", Summary: "an image", Meta: image, Posts: posts(PostsTurn)},
		{ID: "post", Kind: "assistant_text", Role: "assistant", Summary: "the post", Meta: "{}", Posts: posts(PostsPost)},
		{ID: "prose-2", Kind: "assistant_text", Role: "assistant", Summary: "more prose", Meta: "{}", Posts: posts(PostsTurn)},
		{ID: "question", Kind: "assistant_text", Role: "assistant", Summary: "a question", Meta: `{"questions":[{"title":"Which?"}]}`, Posts: posts(PostsTurn)},
	}
	for i := range rows {
		rows[i].ThreadID, rows[i].TurnIndex, rows[i].ItemIndex = threadID, 0, i
		rows[i].Status = "completed"
		rows[i].CreatedAt, rows[i].UpdatedAt = postsTurnAt+int64(i), postsTurnAt+int64(i)
	}
	return rows
}

// postsTurn is the turn row of postsTurnRows: completed, so a pointer
// fork shows its rows in place.
func postsTurn(threadID string) Turn {
	completed := postsTurnAt + 100
	return Turn{TurnID: threadID + ":0", ThreadID: threadID, TurnIndex: 0, StartedAt: postsTurnAt, CompletedAt: &completed}
}

func seedLocalPostsTurn(t *testing.T, s *Store, threadID string, marked bool) {
	t.Helper()
	mustCreateThread(t, s, threadID)
	if err := s.InsertTurn(postsTurn(threadID)); err != nil {
		t.Fatal(err)
	}
	for _, row := range postsTurnRows(threadID, marked) {
		if err := s.InsertItem(row); err != nil {
			t.Fatalf("insert %s: %v", row.ID, err)
		}
	}
	if _, err := s.db.Exec(`UPDATE turns SET completed_at = ? WHERE thread_id = ?`, *postsTurn(threadID).CompletedAt, threadID); err != nil {
		t.Fatal(err)
	}
}

// seedImportedPostsTurn imports the posts turn's rows unmarked: imported
// history has no posts column, and its writer refuses a marked row.
func seedImportedPostsTurn(t *testing.T, s *Store, threadID string) {
	t.Helper()
	newImportTargetThread(t, s, threadID)
	batch := ImportBatch{Turns: []Turn{postsTurn(threadID)}}
	for _, row := range postsTurnRows(threadID, false) {
		batch.Rows = append(batch.Rows, ImportRow{Item: row})
	}
	if err := s.ApplyImportBatch(threadID, batch); err != nil {
		t.Fatalf("import: %v", err)
	}
}

// Every reader of the thread's output skips a posts turn's prose, images
// and question card and reads its post, on the thread's own rows and on
// an ancestor's rows a fork shows. The same rows without posts read the
// last assistant text, as before posts existed, and so do imported rows,
// which have no posts value.
func TestOutputReadersSkipFoldedRows(t *testing.T) {
	s := newTestStore(t)
	// The posts thread is written first, so the local rows sharing the
	// imported rows' rowids are posts rows: a probe that read the wrong
	// table for an imported row would fold it.
	seedLocalPostsTurn(t, s, "posts-local", true)
	seedLocalPostsTurn(t, s, "posts-ordinary", false)
	mustPointerFork(t, s, "posts-local", "posts-fork", throughTurn(0))
	seedImportedPostsTurn(t, s, "posts-imported")

	folded := []string{"prose-1", "image", "prose-2", "question"}
	for _, tc := range []struct {
		threadID, answer, answerID string
		folded                     []string
	}{
		{"posts-local", "the post", "post", folded},
		{"posts-fork", "the post", "post", folded},
		{"posts-imported", "a question", "question", nil},
		{"posts-ordinary", "a question", "question", nil},
	} {
		t.Run(tc.threadID, func(t *testing.T) {
			last, found, err := s.LastOutputItem(tc.threadID)
			if err != nil || !found || last.ID != tc.answerID {
				t.Errorf("LastOutputItem = %s found=%v err=%v, want %s", last.ID, found, err, tc.answerID)
			}
			turnLast, found, err := s.LastTurnOutputItem(tc.threadID, 0)
			if err != nil || !found || turnLast.ID != tc.answerID {
				t.Errorf("LastTurnOutputItem = %s found=%v err=%v, want %s", turnLast.ID, found, err, tc.answerID)
			}
			messages, err := s.ListThreadLastMessages([]string{tc.threadID}, "")
			if err != nil {
				t.Fatal(err)
			}
			if got := messages[tc.threadID]; got.Kind != "assistant_text" || got.Tail != tc.answer {
				t.Errorf("last message = %#v, want %q", got, tc.answer)
			}
			preview, found, err := s.ThreadTurnPreview(tc.threadID, "ask")
			if err != nil || !found || preview.AssistantText != tc.answer {
				t.Errorf("turn preview = %#v found=%v err=%v, want %q", preview, found, err, tc.answer)
			}
			context, _, err := s.ThreadTitleContextItems(tc.threadID, 50)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, item := range context {
				ids = append(ids, item.ID)
			}
			for _, id := range tc.folded {
				if slices.Contains(ids, id) {
					t.Errorf("title context %v holds folded row %s", ids, id)
				}
			}
			if !slices.Contains(ids, "ask") || !slices.Contains(ids, tc.answerID) {
				t.Errorf("title context %v lacks the ask or %s", ids, tc.answerID)
			}
			// The turn's mode as its rows hold it (TurnInPosts): a posts
			// turn on the thread's own rows and on those a fork shows.
			inPosts, err := s.TurnInPosts(tc.threadID, 0)
			if want := tc.folded != nil; err != nil || inPosts != want {
				t.Errorf("TurnInPosts = %v, %v; want %v", inPosts, err, want)
			}
			if inPosts, err := s.TurnInPosts(tc.threadID, 1); err != nil || inPosts {
				t.Errorf("TurnInPosts of a turn with no rows = %v, %v; want false", inPosts, err)
			}
		})
	}
}

// IsOutputRow and outputRowSQL are one rule: every kind at every posts
// value gives the same answer in Go and in SQL, read from the row or by
// rowid.
func TestIsOutputRowMatchesTheSQL(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "parity")
	index := 0
	insert := func(item Item) {
		t.Helper()
		item.ThreadID, item.Status, item.Summary, item.CreatedAt, item.ItemIndex = "parity", "completed", "x", 1, index
		index++
		if err := s.InsertItem(item); err != nil {
			t.Fatalf("insert %s: %v", item.ID, err)
		}
	}
	for _, posts := range []int{PostsNone, PostsTurn, PostsPost} {
		for _, kind := range []string{"assistant_text", "user_text", "tool_call"} {
			insert(Item{ID: fmt.Sprintf("%s-%d", kind, posts), Kind: kind, Role: "assistant", Posts: posts})
		}
		insert(Item{ID: fmt.Sprintf("discarded-%d", posts), Kind: "assistant_text", Role: "assistant", Posts: posts,
			Meta: `{"api_message_id":"msg_1","block_index":` + strconv.Itoa(posts) + `}`})
	}
	insert(abandonedBlocksRecord(0, "", "msg_1", 0, "discarded-0", "discarded-1", "discarded-2"))
	loaded, err := s.ListItems("parity")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, item := range loaded {
		want[item.ID] = IsOutputRow(item)
	}
	var output []string
	for id, is := range want {
		if is {
			output = append(output, id)
		}
	}
	slices.Sort(output)
	if !slices.Equal(output, []string{"assistant_text-0", "assistant_text-2", "discarded-0"}) {
		t.Fatalf("output rows = %v; want assistant_text at posts 0 and 2, without the discarded post", output)
	}
	rows, err := s.db.Query(`SELECT items.id FROM items WHERE items.thread_id = 'parity' AND ` +
		localArmPosts.Replace(outputRowSQL(armPostsByRowID)))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		got[id] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	for id, output := range want {
		if got[id] != output {
			t.Errorf("%s: the SQL says output=%v, IsOutputRow says %v", id, got[id], output)
		}
	}
}

// The output reads walk the covering top-level indexes on every arm, as
// TestNarrowTurnReadsPlans pins for the turn read, and read posts only by
// probing each candidate row by rowid on a local arm: a posts term on the
// arm itself would take it off the index and walk every row of the range,
// subagent children included. An imported arm has no posts to read.
func TestOutputReadsKeepTheCoveringWalk(t *testing.T) {
	s := newTestStore(t)
	seedNarrowTurnReads(t, s)
	rec := recordStatements(t, s)
	for _, threadID := range []string{keyedThreadID, keyedForkID} {
		levels := 1
		if threadID == keyedForkID {
			levels = 2
		}
		for name, read := range map[string]func() error{
			"turn":   func() error { _, _, err := s.LastTurnOutputItem(threadID, 4); return err },
			"thread": func() error { _, _, err := s.LastOutputItem(threadID); return err },
		} {
			t.Run(threadID+"/"+name, func(t *testing.T) {
				var readErr error
				stmts := rec.capture(func() { readErr = read() })
				if readErr != nil {
					t.Fatal(readErr)
				}
				checked := 0
				for i, stmt := range stmts {
					var plan []planRow
					if strings.HasPrefix(stmt.query, selectedIDsSQL) {
						at := i - 1
						for at >= 0 && stmts[at].query == forkLineageDepthSQL {
							at--
						}
						plan = explainPlan(t, s, stmts[at].query, stmts[at].args...)
					} else {
						plan = planSubtree(explainPlan(t, s, stmt.query, stmt.args...), "MATERIALIZE selected")
						if len(plan) == 0 {
							continue
						}
					}
					checked++
					assertCoveringOutputPlan(t, plan, levels)
				}
				if checked != 1 {
					t.Errorf("found %d selections in %d statements, want 1", checked, len(stmts))
				}
			})
		}
	}
}

// A posts run is one with any marked member, so the stub carries whether a
// member it does not ship is marked, and folding a shipped member back in
// (the byte trim) moves that fact with it.
func TestActivityRunStubFoldsPostsMarks(t *testing.T) {
	rows := []activityScanRow{
		{ID: "t1", Kind: "tool_call", ToolName: "Bash", Status: "completed", DisplayRows: 1},
		{ID: "t2", Kind: "tool_call", ToolName: "Read", Status: "completed", DisplayRows: 1, PostsMarked: true},
		{ID: "t3", Kind: "tool_call", ToolName: "Read", Status: "completed", DisplayRows: 1},
	}
	for from := range len(rows) + 1 {
		for to := from; to <= len(rows); to++ {
			built := buildActivityRunStub(rows, from, to)
			want := false
			for i, row := range rows {
				if (i < from || i >= to) && row.PostsMarked {
					want = true
				}
			}
			if built.UnshippedPosts != want {
				t.Errorf("span [%d,%d) unshippedPosts = %v, want %v", from, to, built.UnshippedPosts, want)
			}
			// Fold the shipped span away oldest first; the result must equal
			// a stub that ships nothing.
			folded := buildActivityRunStub(rows, from, to)
			for _, fold := range folded.shipped {
				folded.foldShippedMember(fold, true)
			}
			if wantAll := buildActivityRunStub(rows, 0, 0).UnshippedPosts; folded.UnshippedPosts != wantAll {
				t.Errorf("span [%d,%d) folded unshippedPosts = %v, want %v", from, to, folded.UnshippedPosts, wantAll)
			}
		}
	}
}

// The title context window and the turn preview walk select by kind and
// position with the same output probe, so they keep their covering walk
// too.
func TestOutputWindowsKeepTheCoveringWalk(t *testing.T) {
	s := newTestStore(t)
	seedNarrowTurnReads(t, s)
	for _, threadID := range []string{keyedThreadID, keyedForkID} {
		levels := 1
		if threadID == keyedForkID {
			levels = 2
		}
		for name, sel := range map[string]timelineSelection{
			"title context window": threadTitleContextWindow(200),
			"turn preview walk":    turnPreviewWalk(mainTimelineFilterFor("items."), nil, TimelineCursor{}),
		} {
			t.Run(threadID+"/"+name, func(t *testing.T) {
				query, args, err := timelineArms(s.reader(), threadID, sel)
				if err != nil {
					t.Fatal(err)
				}
				assertCoveringOutputPlan(t, explainPlan(t, s, query, args...), levels)
			})
		}
	}
}

// assertCoveringOutputPlan requires every arm of a plan to walk a covering
// top-level index, levels local and levels imported, with an output probe
// by rowid on each local arm, and nothing else to read items.
func assertCoveringOutputPlan(t *testing.T, plan []planRow, levels int) {
	t.Helper()
	local, imported, probes := 0, 0, 0
	for _, r := range plan {
		switch {
		case strings.HasPrefix(r.detail, "SEARCH items USING COVERING INDEX idx_items_top_level "):
			local++
		case strings.HasPrefix(r.detail, "SEARCH items USING COVERING INDEX idx_import_history_items_top_level "):
			imported++
		case strings.HasPrefix(r.detail, "SEARCH output_probe USING INTEGER PRIMARY KEY (rowid=?)"):
			probes++
		case strings.HasPrefix(r.detail, "SEARCH items ") || strings.HasPrefix(r.detail, "SCAN items") ||
			strings.HasPrefix(r.detail, "SEARCH output_probe ") || strings.HasPrefix(r.detail, "SCAN output_probe"):
			t.Errorf("an output read leaves the covering walk: %q\n%s", r.detail, planText(plan))
		}
	}
	if local != levels || imported != levels || probes != levels {
		t.Errorf("local arms %d, imported arms %d, probes %d; want %d, %d, %d\n%s",
			local, imported, probes, levels, levels, levels, planText(plan))
	}
}

// insertAbandonedRecord records that Claude discarded itemIDs of a
// response, as triage writes it.
func insertAbandonedRecord(t *testing.T, s *Store, threadID string, turnIndex int, apiMessageID string, itemIDs ...string) {
	t.Helper()
	meta, err := json.Marshal(map[string]any{"kind": AbandonedBlocksNotificationKind, "api_message_id": apiMessageID, "item_ids": itemIDs})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InsertItem(Item{ID: AbandonedBlocksRecordID(turnIndex, "", apiMessageID), ThreadID: threadID, TurnIndex: turnIndex, ItemIndex: 90,
		Kind: notificationKind, ToolName: AbandonedBlocksNotificationKind, Role: "system", Status: "completed", Meta: string(meta), CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
}

// A post Claude discarded is no answer: the readers return the post before
// it, on the thread's own rows and on those a fork shows. A post of the
// same response that the record does not name stays the answer.
func TestADiscardedPostIsNoAnswer(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "own")
	if err := s.InsertTurn(postsTurn("own")); err != nil {
		t.Fatal(err)
	}
	for i, summary := range []string{"kept", "discarded"} {
		if err := s.InsertItem(Item{ID: summary, ThreadID: "own", ItemIndex: i, Kind: "assistant_text", Role: "assistant", Status: "completed",
			Summary: summary, Meta: `{"api_message_id":"msg_1"}`, Posts: PostsPost, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	insertAbandonedRecord(t, s, "own", 0, "msg_1", "discarded")
	mustPointerFork(t, s, "own", "fork", throughTurn(0))
	for _, threadID := range []string{"own", "fork"} {
		last, found, err := s.LastOutputItem(threadID)
		if err != nil || !found || last.Summary != "kept" {
			t.Errorf("%s: LastOutputItem = %q, %v, %v; want the kept post", threadID, last.Summary, found, err)
		}
		messages, err := s.ListThreadLastMessages([]string{threadID}, "")
		if err != nil || messages[threadID].Tail != "kept" {
			t.Errorf("%s: last message = %q, %v; want the kept post", threadID, messages[threadID].Tail, err)
		}
	}
	if row, found, err := s.GetThreadItem("own", "discarded"); err != nil || !found || row.Posts != PostsPost {
		t.Errorf("the discarded post reads as posts %d, %v; want it still a post", row.Posts, err)
	}
}
