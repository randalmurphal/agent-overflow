package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"agent-overflow/internal/sessionswitch"
)

var stagedDifferent = sessionswitch.Choice{Kind: sessionswitch.KindDifferent, Provider: "codex", Model: "gpt-test"}

func mustStageNextSession(t *testing.T, s *Store, threadID string, choice sessionswitch.Choice) DraftWrite {
	t.Helper()
	write, err := s.SetThreadDraftNextSession(threadID, choice, 5)
	if err != nil {
		t.Fatalf("stage %+v on %s: %v", choice, threadID, err)
	}
	return write
}

// insertWarningRow adds a warning row at turn, the row an app notice such
// as an outside worktree removal writes, which no provider turn holds.
func insertWarningRow(t *testing.T, s *Store, threadID string, turn int) {
	t.Helper()
	if err := insertCarded(s, Item{ID: threadID + "-warning", ThreadID: threadID, TurnIndex: turn, Kind: "error", Role: "system",
		Status: "completed", Summary: "worktree is gone", Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
}

// appendRanTurns adds the rows of each turn in [from, to) and the turn row
// a provider writes when it starts the turn.
func appendRanTurns(t *testing.T, s *Store, threadID string, from, to int) {
	t.Helper()
	appendTurns(t, s, threadID, from, to)
	for turn := from; turn < to; turn++ {
		insertTurnAt(t, s, threadID, fmt.Sprintf("%s-turn-%d", threadID, turn), turn, 1, 2)
	}
}

func mustDraft(t *testing.T, s *Store, threadID string) ThreadDraft {
	t.Helper()
	draft, _, err := s.GetThreadDraft(threadID)
	if err != nil {
		t.Fatal(err)
	}
	return draft
}

// Staging writes only the staged session: on a thread with no draft row, on
// one whose text it keeps, again with the same choice (no change), and a
// clear, which a clear of nothing does not repeat. No staging lists a
// thread, and a save that does not know of the choice keeps it.
func TestADraftStagesItsNextSessionApartFromItsText(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendRanTurns(t, s, "T", 0, 1)

	if write := mustStageNextSession(t, s, "T", sessionswitch.Choice{}); write.Changed {
		t.Fatal("a clear of a draft that staged nothing reported a change")
	}
	if _, found, err := s.GetThreadDraft("T"); err != nil || found {
		t.Fatalf("a clear of nothing wrote a draft row: found %v, %v", found, err)
	}
	if write := mustStageNextSession(t, s, "T", stagedDifferent); !write.Changed || write.Listing != ListingUnchanged {
		t.Fatalf("staging on a thread with no draft = %+v, want changed and the listing unchanged", write)
	}
	if got := mustDraft(t, s, "T"); got.NextSession != stagedDifferent || got.Content != "" || got.Attachments != "[]" {
		t.Fatalf("the staged draft = %+v, want only the staged session", got)
	}
	if write := mustStageNextSession(t, s, "T", stagedDifferent); write.Changed {
		t.Fatal("staging the same session again reported a change")
	}

	if _, err := s.UpsertThreadDraft(ThreadDraft{ThreadID: "T", Content: "text", UpdatedAt: 6}); err != nil {
		t.Fatal(err)
	}
	if got := mustDraft(t, s, "T"); got.NextSession != stagedDifferent || got.Content != "text" {
		t.Fatalf("after a save of the text, the draft = %+v, want the text and the staged session", got)
	}
	if _, err := s.UpsertThreadDraft(ThreadDraft{ThreadID: "T", Content: "text", NextSession: sessionswitch.Choice{Kind: "other"}, UpdatedAt: 7}); err != nil {
		t.Fatal(err)
	}
	if got := mustDraft(t, s, "T"); got.NextSession != stagedDifferent {
		t.Fatalf("a whole-draft save wrote the staged session: %+v", got.NextSession)
	}

	if write := mustStageNextSession(t, s, "T", sessionswitch.Choice{}); !write.Changed {
		t.Fatal("clearing a staged session reported no change")
	}
	if got := mustDraft(t, s, "T"); !got.NextSession.IsZero() || got.Content != "text" {
		t.Fatalf("after the clear, the draft = %+v, want the text alone", got)
	}
	if write := mustStageNextSession(t, s, "T", sessionswitch.Choice{}); write.Changed {
		t.Fatal("a second clear reported a change")
	}
	if _, err := s.SetThreadDraftNextSession("gone", stagedDifferent, 1); !errors.Is(err, ErrDraftThreadMissing) {
		t.Fatalf("staging on a thread that does not exist = %v, want ErrDraftThreadMissing", err)
	}
}

// A draft is a comparable value with its staged session in it: two reads
// of one draft are equal, so every whole-draft comparison (a recovery's,
// a move's, a transfer's) reads a draft that did not change as unchanged.
func TestTwoReadsOfAStagedDraftAreEqual(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendRanTurns(t, s, "T", 0, 1)
	if _, err := s.UpsertThreadDraft(ThreadDraft{ThreadID: "T", Content: "text", UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	mustStageNextSession(t, s, "T", stagedDifferent)
	if first, second := mustDraft(t, s, "T"), mustDraft(t, s, "T"); first != second || !SameDraft(first, second) {
		t.Fatalf("two reads of one staged draft differ: %+v and %+v", first, second)
	}
}

// A consuming delete removes the draft only when it stages what the send
// read, a delete with no snapshot never removes a draft that stages a
// session, and the staged session is part of what SameDraft compares.
func TestAConsumingDeleteComparesTheStagedSession(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendRanTurns(t, s, "T", 0, 1)
	if _, err := s.UpsertThreadDraft(ThreadDraft{ThreadID: "T", Content: "text", UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	mustStageNextSession(t, s, "T", stagedDifferent)
	read := ThreadDraft{ThreadID: "T", Content: "text"}

	if SameDraft(mustDraft(t, s, "T"), read) {
		t.Error("SameDraft reads a draft that stages a session as one that stages none")
	}
	if write, err := s.DeleteThreadDraft("T", &read); err != nil || write.Changed {
		t.Fatalf("a delete of the draft without its staged session = %+v, %v; want nothing deleted", write, err)
	}
	if write, err := s.DeleteThreadDraft("T", nil); err != nil || write.Changed {
		t.Fatalf("a delete with no snapshot of a draft that stages a session = %+v, %v; want nothing deleted", write, err)
	}
	read.NextSession = stagedDifferent
	if write, err := s.DeleteThreadDraft("T", &read); err != nil || !write.Changed {
		t.Fatalf("a delete of the draft as it is = %+v, %v; want it deleted", write, err)
	}
}

// A switch a draft staged takes the staged session in its commit and keeps
// the draft's text; one whose draft no longer stages that session is
// refused by the check and by the commit, which change nothing.
func TestASwitchTakesTheSessionItsDraftStaged(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendRanTurns(t, s, "T", 0, 1)
	if _, err := s.UpsertThreadDraft(ThreadDraft{ThreadID: "T", Content: "text", UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	live := mustLiveSession(t, s, "T")
	if err := s.CheckStartNextSession(live, codexSession, stagedDifferent); !errors.Is(err, ErrStagedSessionChanged) {
		t.Fatalf("check of a switch the draft does not stage = %v, want ErrStagedSessionChanged", err)
	}
	if _, _, _, err := s.StartNextSession(live, codexSession, SessionBoundary{ItemID: "boundary", TakeStagedDraft: stagedDifferent}); !errors.Is(err, ErrStagedSessionChanged) {
		t.Fatalf("a switch the draft does not stage = %v, want ErrStagedSessionChanged", err)
	}
	if got := closedSessions(t, s, "T"); len(got) != 0 {
		t.Fatalf("the refused switch closed sessions: %+v", got)
	}

	mustStageNextSession(t, s, "T", stagedDifferent)
	if err := s.CheckStartNextSession(live, codexSession, stagedDifferent); err != nil {
		t.Fatalf("check of the switch the draft stages = %v", err)
	}
	if _, _, _, err := s.StartNextSession(live, codexSession, SessionBoundary{ItemID: "boundary", TakeStagedDraft: stagedDifferent}); err != nil {
		t.Fatalf("the switch the draft stages: %v", err)
	}
	if got := mustDraft(t, s, "T"); !got.NextSession.IsZero() || got.Content != "text" {
		t.Fatalf("after the switch, the draft = %+v, want the text and nothing staged", got)
	}
	if got := closedSessions(t, s, "T"); len(got) != 1 {
		t.Fatalf("the switch closed %d sessions, want 1", len(got))
	}
}

// A transfer carries the draft, and the session it stages with it: into a
// new thread by a copy and by a move, and back into the thread a return
// replaces.
func TestATransferCarriesTheSessionItsDraftStages(t *testing.T) {
	exported := func(t *testing.T, id string) (Thread, string) {
		t.Helper()
		there := newTestStore(t)
		mustCreateThread(t, there, id)
		appendTurns(t, there, id, 0, 1)
		insertTurnAt(t, there, id, id+"-turn-0", 0, 1, 2)
		if _, err := there.UpdateSessionRef(id, "first-ref"); err != nil {
			t.Fatal(err)
		}
		mustStartNextSession(t, there, id, codexSession, id+"-boundary-1")
		appendTurns(t, there, id, 2, 3)
		if _, err := there.UpsertThreadDraft(ThreadDraft{ThreadID: id, Content: "text", UpdatedAt: 1}); err != nil {
			t.Fatal(err)
		}
		mustStageNextSession(t, there, id, stagedDifferent)
		thread, err := there.GetThread(id)
		if err != nil {
			t.Fatal(err)
		}
		var archive strings.Builder
		if err := there.ExportThreadHistory(context.Background(), id, &archive); err != nil {
			t.Fatal(err)
		}
		return thread, archive.String()
	}
	// The archive carries a completed turn and a closed session ahead of
	// the draft, so a refused import has history rows to leave behind.
	if _, archive := exported(t, "T"); !strings.Contains(archive, `"kind":"turn"`) || !strings.Contains(archive, `"kind":"session"`) ||
		strings.Index(archive, `"kind":"session"`) > strings.Index(archive, `"kind":"draft"`) {
		t.Fatalf("the archive does not carry a turn and a session ahead of the draft:\n%s", archive)
	}
	// A tampered or foreign archive: the import decodes the staged session
	// with the draft and refuses one that does not validate, as it refuses
	// other malformed fields, and stores a valid one in its one encoding.
	staged := `"nextSession":{"kind":"different","provider":"codex","model":"gpt-test"}`
	for name, tc := range map[string]struct {
		replacement string
		refused     bool
	}{
		"reordered keys":       {replacement: `"nextSession":{"model":"gpt-test","provider":"codex","kind":"different"}`},
		"an array":             {replacement: `"nextSession":[{"kind":"different","provider":"codex","model":"gpt-test"}]`, refused: true},
		"an unknown kind":      {replacement: `"nextSession":{"kind":"same","provider":"codex","model":"gpt-test"}`, refused: true},
		"an unknown provider":  {replacement: `"nextSession":{"kind":"different","provider":"nobody","model":"gpt-test"}`, refused: true},
		"a model not a string": {replacement: `"nextSession":{"kind":"different","provider":"codex","model":{}}`, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			thread, archive := exported(t, "T")
			if strings.Count(archive, staged) != 1 {
				t.Fatalf("the archive does not carry the staged session once:\n%s", archive)
			}
			archive = strings.Replace(archive, staged, tc.replacement, 1)
			request := transferRequest("T", "copy", "incoming")
			if _, err := s.CreateThreadTransfer(request); err != nil {
				t.Fatal(err)
			}
			advanceTransfer(t, s, request.ID, "prepared")
			_, err := s.CommitIncomingThreadTransfer(context.Background(), request.ID, strings.Repeat("b", 64), transferTestSecret(),
				thread, strings.NewReader(archive))
			if tc.refused {
				if !errors.Is(err, sessionswitch.ErrInvalidChoice) {
					t.Fatalf("the import = %v, want it refused with ErrInvalidChoice", err)
				}
				if _, found, err := s.GetThreadDraft("T"); err != nil || found {
					t.Fatalf("the refused import wrote a draft: found %v, %v", found, err)
				}
				if _, err := s.GetThread("T"); err == nil {
					t.Fatal("the refused import left the thread")
				}
				var rows int
				if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM items WHERE thread_id = 'T') + (SELECT COUNT(*) FROM turns WHERE thread_id = 'T') + (SELECT COUNT(*) FROM thread_sessions WHERE thread_id = 'T')`).Scan(&rows); err != nil || rows != 0 {
					t.Fatalf("the refused import left %d rows of history, %v", rows, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var stored string
			if err := s.db.QueryRow(`SELECT next_session FROM thread_drafts WHERE thread_id = 'T'`).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if want, _ := sessionswitch.Encode(stagedDifferent); stored != want {
				t.Fatalf("the import stored %s, want the one encoding %s", stored, want)
			}
		})
	}

	for _, kind := range []string{"copy", "move", "return"} {
		t.Run(kind, func(t *testing.T) {
			s := newTestStore(t)
			thread, archive := exported(t, "T")
			request := transferRequest("T", kind, "incoming")
			if kind == "return" {
				mustCreateThread(t, s, "T")
				out := transferRequest("T", "move", "outgoing")
				if _, err := s.CreateThreadTransfer(out); err != nil {
					t.Fatal(err)
				}
				advanceTransfer(t, s, out.ID, "prepared", "committed", "complete")
				request = transferRequest("T", "move", "incoming")
				request.OwnershipEpoch = 2
			}
			if _, err := s.CreateThreadTransfer(request); err != nil {
				t.Fatal(err)
			}
			advanceTransfer(t, s, request.ID, "prepared")
			if _, err := s.CommitIncomingThreadTransfer(context.Background(), request.ID, strings.Repeat("b", 64), transferTestSecret(),
				thread, strings.NewReader(archive)); err != nil {
				t.Fatal(err)
			}
			if got := mustDraft(t, s, "T"); got.Content != "text" || got.NextSession != stagedDifferent {
				t.Fatalf("the transferred draft = %+v, want the text and the staged session", got)
			}
		})
	}
}

// A cut that removes the thread's last turn clears the next session its
// draft staged, in the cut's transaction, and reports the draft write; a
// cut that leaves a turn keeps it. The thread then refuses a new stage. A
// warning row ahead of the first turn survives the cut and is not a turn,
// as the warning an outside worktree removal posts is not.
func TestACutThatLeavesNoTurnClearsTheStagedSession(t *testing.T) {
	for name, cut := range map[string]func(*Store, LiveSession, int) (DraftWrite, error){
		"from a turn": func(s *Store, live LiveSession, turn int) (DraftWrite, error) {
			_, _, draft, err := s.DeleteConversationFromTurn(live, turn)
			return draft, err
		},
		"from an item": func(s *Store, live LiveSession, turn int) (DraftWrite, error) {
			_, _, draft, err := s.DeleteConversationFromItem(live, fmt.Sprintf("T-%d-0", turn))
			return draft, err
		},
		"from an item, starting fresh": func(s *Store, live LiveSession, turn int) (DraftWrite, error) {
			_, _, _, draft, err := s.DeleteConversationFromItemStartingFresh(live, fmt.Sprintf("T-%d-0", turn))
			return draft, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			mustCreateThread(t, s, "T")
			insertWarningRow(t, s, "T", 0)
			appendRanTurns(t, s, "T", 1, 3)
			if _, err := s.UpsertThreadDraft(ThreadDraft{ThreadID: "T", Content: "text", UpdatedAt: 1}); err != nil {
				t.Fatal(err)
			}
			mustStageNextSession(t, s, "T", stagedDifferent)

			draft, err := cut(s, mustLiveSession(t, s, "T"), 2)
			if err != nil || draft.Changed {
				t.Fatalf("a cut that keeps turn 1 = %+v, %v; want the draft untouched", draft, err)
			}
			if got := mustDraft(t, s, "T"); got.NextSession != stagedDifferent {
				t.Fatalf("after a cut that keeps turn 1, the draft = %+v, want the session still staged", got)
			}

			draft, err = cut(s, mustLiveSession(t, s, "T"), 1)
			if err != nil || !draft.Changed {
				t.Fatalf("a cut of the last turn = %+v, %v; want the draft changed", draft, err)
			}
			if got := mustDraft(t, s, "T"); !got.NextSession.IsZero() || got.Content != "text" {
				t.Fatalf("after a cut of the last turn, the draft = %+v, want the text and nothing staged", got)
			}
			if _, err := s.SetThreadDraftNextSession("T", stagedDifferent, 9); !errors.Is(err, ErrInvalidThreadSession) {
				t.Fatalf("a stage on the thread with no turn = %v, want ErrInvalidThreadSession", err)
			}
			if got := mustDraft(t, s, "T"); !got.NextSession.IsZero() {
				t.Fatalf("the refused stage wrote %+v", got.NextSession)
			}
			if _, found, err := s.GetThreadItem("T", "T-warning"); err != nil || !found {
				t.Fatalf("the warning row: found %v, %v; want it kept by the cut", found, err)
			}
		})
	}
}

// An archive whose draft stages a next session on a conversation with no
// turn is refused whole: no source keeps that state, so the import does
// not install it. Its warning row is not a turn.
func TestATransferRefusesAStagedSessionWithNoTurn(t *testing.T) {
	there := newTestStore(t)
	mustCreateThread(t, there, "T")
	insertWarningRow(t, there, "T", 0)
	staged, err := sessionswitch.Encode(stagedDifferent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := there.db.Exec(`INSERT INTO thread_drafts (thread_id, content, updated_at, has_content, next_session) VALUES ('T', 'text', 1, 1, ?)`, staged); err != nil {
		t.Fatal(err)
	}
	thread, err := there.GetThread("T")
	if err != nil {
		t.Fatal(err)
	}
	var archive strings.Builder
	if err := there.ExportThreadHistory(context.Background(), "T", &archive); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(archive.String(), `"kind":"item"`) || strings.Contains(archive.String(), `"kind":"turn"`) {
		t.Fatalf("the archive does not carry a row and no turn:\n%s", archive.String())
	}

	s := newTestStore(t)
	request := transferRequest("T", "copy", "incoming")
	if _, err := s.CreateThreadTransfer(request); err != nil {
		t.Fatal(err)
	}
	advanceTransfer(t, s, request.ID, "prepared")
	_, err = s.CommitIncomingThreadTransfer(context.Background(), request.ID, strings.Repeat("b", 64), transferTestSecret(),
		thread, strings.NewReader(archive.String()))
	if !errors.Is(err, ErrInvalidThreadSession) {
		t.Fatalf("the import = %v, want it refused with ErrInvalidThreadSession", err)
	}
	if _, err := s.GetThread("T"); err == nil {
		t.Fatal("the refused import left the thread")
	}
	if _, found, err := s.GetThreadDraft("T"); err != nil || found {
		t.Fatalf("the refused import wrote a draft: found %v, %v", found, err)
	}
}

// A draft stages a next session on a thread that shows a turn a provider
// ran, wherever the turn ran: an imported session's turn and a turn a
// pointer fork reads from its source qualify. Timeline rows with no turn
// row do not: a send's row lands before its provider starts the turn.
func TestADraftStagesOnATurnTheProviderRan(t *testing.T) {
	s := newTestStore(t)

	mustCreateThread(t, s, "rows")
	appendTurns(t, s, "rows", 0, 1)
	if _, err := s.SetThreadDraftNextSession("rows", stagedDifferent, 5); !errors.Is(err, ErrInvalidThreadSession) {
		t.Fatalf("a stage on rows with no turn row = %v, want ErrInvalidThreadSession", err)
	}

	newImportTargetThread(t, s, "imported")
	if err := s.ApplyImportBatch("imported", ImportBatch{
		Turns:           []Turn{{TurnID: "imported:1", ThreadID: "imported", TurnIndex: 1, StartedAt: 1}},
		TurnCompletions: []TurnCompletion{{TurnID: "imported:1", CompletedAt: 2, StopReason: "end_turn"}},
		Rows:            []ImportRow{{Item: Item{ID: "imported-user", TurnIndex: 1, Kind: "user_text", Role: "user", Status: "completed", Meta: "{}", CreatedAt: 1}}},
	}); err != nil {
		t.Fatal(err)
	}
	mustStageNextSession(t, s, "imported", stagedDifferent)

	// A fork copies the turn row of its cut turn. Forked while a send's
	// turn has not started, it copies none and reads the turn that ran from
	// its source.
	mustCreateThread(t, s, "src")
	appendRanTurns(t, s, "src", 0, 1)
	appendTurns(t, s, "src", 1, 2)
	mustPointerFork(t, s, "src", "fork", ForkCut{})
	var own int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM turns WHERE thread_id = 'fork'`).Scan(&own); err != nil || own != 0 {
		t.Fatalf("the fork holds %d turn rows of its own, %v; want it to read its turn from the source", own, err)
	}
	mustStageNextSession(t, s, "fork", stagedDifferent)
}
