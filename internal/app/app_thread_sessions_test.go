package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/store"
)

// closeLiveSession closes threadID's live session the way a switch does:
// the thread runs next from the turn after the boundary turn, whose only
// row marks the switch. It returns the new live session.
func closeLiveSession(t *testing.T, app *App, threadID string, next store.ThreadModelSettings) store.LiveSession {
	t.Helper()
	live := mustLiveSession(t, app.store, threadID)
	last, err := app.store.LastTurnIndex(threadID)
	if err != nil {
		t.Fatal(err)
	}
	boundary := fmt.Sprintf("%s-boundary-%d", threadID, last+1)
	started, err := app.store.StartNextSession(live, next, boundary)
	if err != nil {
		t.Fatalf("start the next session of %s: %v", threadID, err)
	}
	now := time.Now().UnixMilli()
	if _, err := app.store.AppendItem(store.Item{ID: boundary, ThreadID: threadID, TurnIndex: last + 1, Kind: "notification",
		Role: "system", Status: "completed", Summary: "new session", Meta: "{}", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if started.FirstTurn() != last+2 {
		t.Fatalf("the next session of %s starts at turn %d, want %d", threadID, started.FirstTurn(), last+2)
	}
	return started
}

// A revert of a message a closed session ran is refused before anything
// is staged, stopped or cut: the message, the session ref and the
// composer's recovery state are as they were.
func TestRevertOfAClosedSessionsMessageIsRefusedFirst(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "closed-revert", "claude", t.TempDir())
	insertUserItem(t, app.store, thread.ID, "user:0", 0, "closed")
	if _, err := app.store.UpdateSessionRef(thread.ID, "closed-ref"); err != nil {
		t.Fatal(err)
	}
	closeLiveSession(t, app, thread.ID, store.ThreadModelSettings{Provider: "claude", Model: thread.Model})
	insertUserItem(t, app.store, thread.ID, "user:2", 2, "live")
	if _, err := app.store.UpdateSessionRef(thread.ID, "live-ref"); err != nil {
		t.Fatal(err)
	}

	_, err := app.RevertConversationAndResendMessage(context.Background(), thread.ID, "user:0", RevertAndResendOptions{Content: "edited"})
	if !errors.Is(err, store.ErrCutInClosedSession) {
		t.Fatalf("revert of a closed session's message = %v, want ErrCutInClosedSession", err)
	}
	if recoveries, err := app.store.ListThreadDraftRecoveries(); err != nil || len(recoveries) != 0 {
		t.Errorf("the refused revert staged %+v, %v", recoveries, err)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil || len(items) != 3 {
		t.Errorf("rows after the refused revert = %d, %v; want 3", len(items), err)
	}
	if got, err := app.store.GetThread(thread.ID); err != nil || got.SessionRef != "live-ref" {
		t.Errorf("session ref after the refused revert = %q, %v", got.SessionRef, err)
	}
}

// codexThreadWithClosedSession is a Codex thread whose closed Codex session
// ran turn 0, which reached the provider, and whose live session's
// opening prompt, turn 2, reached it too.
func codexThreadWithClosedSession(t *testing.T, app *App, id string) store.Thread {
	t.Helper()
	thread := createAppTestThread(t, app, id, "codex", t.TempDir())
	insertUserItemWithMeta(t, app.store, thread.ID, "user:0", 0, "closed", `{"provider_item_id":"closed-user-0"}`)
	insertCodexTurn(t, app.store, thread.ID, 0, id+"-closed-turn")
	if _, err := app.store.UpdateSessionRef(thread.ID, "closed-codex-thread"); err != nil {
		t.Fatal(err)
	}
	closeLiveSession(t, app, thread.ID, store.ThreadModelSettings{Provider: "codex", Model: thread.Model})
	insertUserItemWithMeta(t, app.store, thread.ID, "user:2", 2, "live", `{"provider_item_id":"live-user-2"}`)
	insertCodexTurn(t, app.store, thread.ID, 2, id+"-live-turn")
	seedMessageAnchor(t, app.store, thread.ID, "user:2", 2, "", "")
	if _, err := app.store.UpdateSessionRef(thread.ID, "live-codex-thread"); err != nil {
		t.Fatal(err)
	}
	return thread
}

// A Codex anchor walk reads the live session's turns only: a kept prefix
// that ends before them holds no provider turn of the live Codex thread,
// though a closed session's turn id and its provider-confirmed message
// sit below it, and a revert's forward walk skips the closed turn.
func TestCodexForkAnchorStopsAtTheLiveSession(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := codexThreadWithClosedSession(t, app, "codex-anchor-closed")
	live := mustLiveSession(t, app.store, thread.ID)
	anchor, found, err := app.resolveCodexForkAnchor(t.Context(), live, live.FirstTurn()-1)
	if err != nil || found || anchor != "" {
		t.Fatalf("anchor before the live session = (%q, %v, %v), want a fresh-session miss", anchor, found, err)
	}
	anchor, found, err = app.resolveCodexForkAnchor(t.Context(), live, live.FirstTurn())
	if err != nil || !found || anchor != thread.ID+"-live-turn" {
		t.Fatalf("anchor at the live session's first turn = (%q, %v, %v), want its turn", anchor, found, err)
	}
	// The forward walk of a revert starts no lower than the live session.
	anchor, found, err = app.resolveCodexRevertAnchor(live, 0)
	if err != nil || !found || anchor != thread.ID+"-live-turn" {
		t.Fatalf("revert anchor from turn 0 = (%q, %v, %v), want the live session's first turn", anchor, found, err)
	}
}

// A Codex rollback to the live session's opening prompt starts the next
// send fresh, as one to a thread's first prompt does: no cut of any Codex
// thread, the session ref cleared, and the boundary turn and the closed
// session's rows kept.
func TestCodexRollbackToTheLiveSessionsOpeningPromptStartsFresh(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := codexThreadWithClosedSession(t, app, "codex-rollback-closed")
	if err := rollbackToMessage(app, thread.ID, "user:2"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	got, err := app.store.GetThread(thread.ID)
	if err != nil || got.SessionRef != "" {
		t.Fatalf("session ref = %q, %v; want cleared", got.SessionRef, err)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	if fmt.Sprint(ids) != fmt.Sprintf("[user:0 %s-boundary-1]", thread.ID) {
		t.Errorf("rows after the rollback = %v, want the closed session's and the boundary", ids)
	}
}

// A Codex tail fork of a switched thread whose live session holds no turn
// starts the fork fresh. One whose live session ran a turn and lost its
// ref is an inconsistent row and is refused, and so is a thread that never
// switched and has no ref.
func TestCodexTailForkOfAnUnstartedSessionStartsFresh(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	unstarted := createAppTestThread(t, app, "codex-tail-fresh", "codex", t.TempDir())
	insertUserItem(t, app.store, unstarted.ID, "user:0", 0, "closed")
	if _, err := app.store.UpdateSessionRef(unstarted.ID, "closed-codex-thread"); err != nil {
		t.Fatal(err)
	}
	closeLiveSession(t, app, unstarted.ID, store.ThreadModelSettings{Provider: "codex", Model: unstarted.Model})
	fork, err := app.ForkThread(context.Background(), unstarted.ID, nil)
	if err != nil {
		t.Fatalf("tail fork of an unstarted session: %v", err)
	}
	if fork.SessionRef != "" || fork.PendingForkRef != "" {
		t.Fatalf("fork resumes %q / %q, want a fresh session", fork.SessionRef, fork.PendingForkRef)
	}

	other := newTestApp(t)
	lost := codexThreadWithClosedSession(t, other, "codex-tail-lost")
	if _, err := other.store.UpdateSessionRef(lost.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := other.ForkThread(context.Background(), lost.ID, nil); err == nil || !strings.Contains(err.Error(), "missing a Codex thread reference") {
		t.Fatalf("tail fork of a live session that ran a turn and lost its ref = %v, want refused", err)
	}

	third := newTestApp(t)
	plain := createAppTestThread(t, third, "codex-tail-plain", "codex", t.TempDir())
	insertUserItem(t, third.store, plain.ID, "user:0", 0, "never connected")
	if _, err := third.ForkThread(context.Background(), plain.ID, nil); err == nil {
		t.Fatal("tail fork of a thread with no Codex thread reference succeeded")
	}

	// A thread that never switched is refused even when its only row sits
	// before turn 0, as an imported history may have it.
	fourth := newTestApp(t)
	early := createAppTestThread(t, fourth, "codex-tail-early", "codex", t.TempDir())
	insertUserItem(t, fourth.store, early.ID, "user:-1", -1, "before turn 0")
	if _, err := fourth.ForkThread(context.Background(), early.ID, nil); err == nil || !strings.Contains(err.Error(), "missing a Codex thread reference") {
		t.Fatalf("tail fork of a never-switched thread whose only row is at turn -1 = %v, want refused", err)
	}
}

// claudeThreadWithClosedSession is a Claude thread whose closed session ran
// turn 0 and whose live session ran turns 2 and 3 in liveSession's file,
// with no wire ids stamped, so a cut falls back to counting prompts.
func claudeThreadWithClosedSession(t *testing.T, app *App, id string) (store.Thread, string) {
	t.Helper()
	home := testProviderHome(t, app)
	workspace := filepath.Join(home, "workspace-"+id)
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	liveSession := id + "-live"
	writeClaudeProjectSession(t, home, workspace, liveSession, `{"type":"user","uuid":"u2","parentUuid":null,"sessionId":"`+liveSession+`","message":{"role":"user","content":"second"}}
{"type":"assistant","uuid":"a2","parentUuid":"u2","sessionId":"`+liveSession+`","message":{"role":"assistant","content":[{"type":"text","text":"reply 2"}]}}
{"type":"user","uuid":"u3","parentUuid":"a2","sessionId":"`+liveSession+`","message":{"role":"user","content":"third"}}
{"type":"assistant","uuid":"a3","parentUuid":"u3","sessionId":"`+liveSession+`","message":{"role":"assistant","content":[{"type":"text","text":"reply 3"}]}}
`)
	thread := createAppTestThread(t, app, id, "claude", workspace)
	insertUserItem(t, app.store, thread.ID, "user:0", 0, "first")
	if _, err := app.store.UpdateSessionRef(thread.ID, id+"-closed"); err != nil {
		t.Fatal(err)
	}
	closeLiveSession(t, app, thread.ID, store.ThreadModelSettings{Provider: "claude", Model: thread.Model})
	insertUserItem(t, app.store, thread.ID, "user:2", 2, "second")
	insertUserItem(t, app.store, thread.ID, "user:3", 3, "third")
	seedMessageAnchor(t, app.store, thread.ID, "user:2", 2, "", "")
	seedMessageAnchor(t, app.store, thread.ID, "user:3", 3, "", "")
	if _, err := app.store.UpdateSessionRef(thread.ID, liveSession); err != nil {
		t.Fatal(err)
	}
	return thread, workspace
}

// Claude's prompt-counting fallback counts the live session's file from
// its first turn: a rollback to turn 3 keeps the file's first prompt,
// turn 2, and nothing after it.
func TestClaudeRollbackCountsTheLiveSessionsPrompts(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread, workspace := claudeThreadWithClosedSession(t, app, "claude-ordinal-closed")
	if err := rollbackToMessage(app, thread.ID, "user:3"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	got, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionRef == "" || got.SessionRef == thread.ID+"-live" {
		t.Fatalf("session ref = %q, want a slice of the live session", got.SessionRef)
	}
	assertClaudeSessionText(t, app, workspace, got.SessionRef, []string{"second"}, []string{"third"})
}

// A Claude rollback to the live session's opening prompt starts the next
// send fresh, and a fork through the boundary turn starts the fork fresh:
// neither keeps a turn of the live session.
func TestClaudeCutAtTheLiveSessionsStartIsFresh(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread, _ := claudeThreadWithClosedSession(t, app, "claude-fresh-closed")
	live := mustLiveSession(t, app.store, thread.ID)
	boundaryTurn := live.FirstTurn() - 1
	state, err := app.forkClaudeThread(thread, live, testHome(t, app), &boundaryTurn, nil)
	if err != nil || state.SessionRef != "" || state.PendingForkRef != "" {
		t.Fatalf("fork through the boundary turn = (%+v, %v), want a fresh fork", state, err)
	}
	if fork, err := app.ForkThreadFromMessage(context.Background(), thread.ID, "user:2"); err != nil || fork.SessionRef != "" || fork.PendingForkRef != "" {
		t.Fatalf("fork from the live session's opening message = (%q, %q, %v), want a fresh fork", fork.SessionRef, fork.PendingForkRef, err)
	}
	if err := rollbackToMessage(app, thread.ID, "user:2"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got, err := app.store.GetThread(thread.ID); err != nil || got.SessionRef != "" {
		t.Fatalf("session ref = %q, %v; want cleared", got.SessionRef, err)
	}
}

// Antigravity counts the prompts before a cut in the live session only:
// its opening prompt has none before it, so a cut there starts fresh.
func TestAgyCutCountsTheLiveSessionsPrompts(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "agy-closed", "agy", t.TempDir())
	insertUserItem(t, app.store, thread.ID, "user:0", 0, "closed")
	closeLiveSession(t, app, thread.ID, store.ThreadModelSettings{Provider: "agy", Model: thread.Model})
	insertUserItem(t, app.store, thread.ID, "user:2", 2, "live")
	insertUserItemWithMeta(t, app.store, thread.ID, "user:3", 3, "anchored", `{"provider_parent_uuid":"agy-step:4:abc"}`)
	live := mustLiveSession(t, app.store, thread.ID)
	opening, _, err := app.store.GetThreadItem(thread.ID, "user:2")
	if err != nil {
		t.Fatal(err)
	}
	target, err := app.buildAgyCutTargetForItem(live, store.MessageAnchor{}, opening)
	if err != nil || target.PromptsBefore != 0 || target.Prev != nil {
		t.Fatalf("cut at the opening prompt = (%+v, %v), want no prompt before it", target, err)
	}
	anchored, _, err := app.store.GetThreadItem(thread.ID, "user:3")
	if err != nil {
		t.Fatal(err)
	}
	if target, err := app.buildAgyCutTargetForItem(live, store.MessageAnchor{}, anchored); err != nil || target.PromptsBefore != 1 {
		t.Fatalf("anchored cut after the opening prompt = (%+v, %v), want one prompt before it", target, err)
	}
}

// A fork at a closed session's turn is refused with the store's typed
// error before any native work, and leaves no thread behind.
func TestForkInAClosedSessionIsRefused(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread, _ := claudeThreadWithClosedSession(t, app, "claude-fork-closed")
	before, err := app.store.ListThreads()
	if err != nil {
		t.Fatal(err)
	}
	closedTurn := 0
	if _, err := app.ForkThread(context.Background(), thread.ID, &closedTurn); !errors.Is(err, store.ErrForkInClosedSession) {
		t.Fatalf("fork at a closed session's turn = %v, want ErrForkInClosedSession", err)
	}
	if after, err := app.store.ListThreads(); err != nil || len(after) != len(before) {
		t.Errorf("threads after the refused fork = %d, %v; want %d", len(after), err, len(before))
	}
}

// A fork that keeps nothing keeps no closed turn: a Codex fork from a
// closed session's opening message cuts before every turn, and it is
// refused with the store's typed error like any other cut into closed
// history, leaving no thread behind.
func TestForkThatKeepsNothingOfAClosedSessionIsRefused(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := codexThreadWithClosedSession(t, app, "codex-empty-cut")
	before, err := app.store.ListThreads()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.ForkThreadFromMessage(context.Background(), thread.ID, "user:0"); !errors.Is(err, store.ErrForkInClosedSession) {
		t.Fatalf("fork from the closed session's opening message = %v, want ErrForkInClosedSession", err)
	}
	if after, err := app.store.ListThreads(); err != nil || len(after) != len(before) {
		t.Errorf("threads after the refused fork = %d, %v; want %d", len(after), err, len(before))
	}
}

// An idle Claude fork of a live session that holds no turn yet starts the
// fork fresh, at the boundary turn and at the tail, as a Codex or
// Antigravity fork does. A thread that never switched and has no Claude
// session is still refused.
func TestIdleClaudeForkAtTheBoundaryStartsFresh(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "claude-boundary-fork", "claude", t.TempDir())
	insertUserItem(t, app.store, thread.ID, "user:0", 0, "closed")
	if _, err := app.store.UpdateSessionRef(thread.ID, "closed-claude"); err != nil {
		t.Fatal(err)
	}
	live := closeLiveSession(t, app, thread.ID, store.ThreadModelSettings{Provider: "claude", Model: thread.Model})
	boundaryTurn := live.FirstTurn() - 1
	for _, at := range []*int{&boundaryTurn, nil} {
		fork, err := app.ForkThread(context.Background(), thread.ID, at)
		if err != nil {
			t.Fatalf("fork at %v: %v", at, err)
		}
		if fork.SessionRef != "" || fork.PendingForkRef != "" {
			t.Fatalf("fork at %v resumes %q / %q, want a fresh session", at, fork.SessionRef, fork.PendingForkRef)
		}
	}

	other := newTestApp(t)
	plain := createAppTestThread(t, other, "claude-plain-fork", "claude", t.TempDir())
	insertUserItem(t, other.store, plain.ID, "user:0", 0, "never resumed")
	if _, err := other.ForkThread(context.Background(), plain.ID, nil); err == nil {
		t.Fatal("tail fork of a thread with no Claude session succeeded")
	}

	// A thread that never switched is refused even when its only row sits
	// before turn 0, as an imported history may have it.
	third := newTestApp(t)
	early := createAppTestThread(t, third, "claude-early-fork", "claude", t.TempDir())
	insertUserItem(t, third.store, early.ID, "user:-1", -1, "before turn 0")
	if _, err := third.ForkThread(context.Background(), early.ID, nil); err == nil || !strings.Contains(err.Error(), "no resumable Claude session") {
		t.Fatalf("tail fork of a never-switched thread whose only row is at turn -1 = %v, want refused", err)
	}
}

// Antigravity forks and rolls back through the public entries counting the
// live session's prompts only: its opening prompt has none before it, so a
// fork from it starts fresh and a rollback to it clears the session ref,
// with no Antigravity conversation on disk to clone. That holds whether
// the cut counts prompts or reads a stored step anchor.
func TestAgyForkAndRollbackAtTheLiveSessionsOpeningPromptStartFresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, meta string }{
		{"counted", "{}"},
		{"anchored", `{"provider_parent_uuid":"agy-step:1:abc"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := newTestApp(t)
			thread := createAppTestThread(t, app, "agy-opening-"+tc.name, "agy", t.TempDir())
			insertUserItem(t, app.store, thread.ID, "user:0", 0, "closed")
			if _, err := app.store.UpdateSessionRef(thread.ID, "closed-agy"); err != nil {
				t.Fatal(err)
			}
			closeLiveSession(t, app, thread.ID, store.ThreadModelSettings{Provider: "agy", Model: thread.Model})
			insertUserItemWithMeta(t, app.store, thread.ID, "user:2", 2, "live", tc.meta)
			seedMessageAnchor(t, app.store, thread.ID, "user:2", 2, "", "")

			fork, err := app.ForkThreadFromMessage(context.Background(), thread.ID, "user:2")
			if err != nil {
				t.Fatalf("fork from the opening prompt: %v", err)
			}
			if fork.SessionRef != "" || fork.PendingForkRef != "" {
				t.Fatalf("fork resumes %q / %q, want a fresh session", fork.SessionRef, fork.PendingForkRef)
			}
			if err := rollbackToMessage(app, thread.ID, "user:2"); err != nil {
				t.Fatalf("rollback: %v", err)
			}
			if got, err := app.store.GetThread(thread.ID); err != nil || got.SessionRef != "" {
				t.Fatalf("session ref = %q, %v; want cleared", got.SessionRef, err)
			}
		})
	}
}

// Claude's task list follows the live session: a thread at its first
// session keeps the list named by its id, and the next session gets a
// list of its own. A Codex thread names none.
func TestTaskListFollowsTheLiveSession(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "task-list", "claude", t.TempDir())
	opts, err := app.buildSessionOptions(thread)
	if err != nil {
		t.Fatal(err)
	}
	if opts.TaskListID != thread.ID {
		t.Fatalf("first session's task list = %q, want %q", opts.TaskListID, thread.ID)
	}

	insertUserItem(t, app.store, thread.ID, "user:0", 0, "first")
	closeLiveSession(t, app, thread.ID, store.ThreadModelSettings{Provider: "claude", Model: thread.Model})
	thread, err = app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	opts, err = app.buildSessionOptions(thread)
	if err != nil {
		t.Fatal(err)
	}
	if want := thread.ID + "-session-1"; opts.TaskListID != want {
		t.Fatalf("next session's task list = %q, want %q", opts.TaskListID, want)
	}

	// Codex has no task list to name.
	other := newTestApp(t)
	codex := codexThreadWithClosedSession(t, other, "task-list-codex")
	codex, err = other.store.GetThread(codex.ID)
	if err != nil {
		t.Fatal(err)
	}
	if opts, err := other.buildSessionOptions(codex); err != nil || opts.TaskListID != "" {
		t.Fatalf("Codex task list = %q, %v; want none", opts.TaskListID, err)
	}
}
