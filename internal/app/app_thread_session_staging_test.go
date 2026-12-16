package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"

	"github.com/google/uuid"
)

// A session staged in the draft (docs/specs/thread-sessions.md): the
// person's send that consumes the draft starts it before its message, and
// nothing else does.

var differentWork = NextSessionChoice{Kind: nextSessionDifferent, Provider: string(provider.Codex), Model: "gpt-5.4"}

// stageDraft saves text as the thread's draft, stages choice in it, and
// returns the draft as the composer reads it.
func (f *switchFixture) stageDraft(t *testing.T, text string, choice NextSessionChoice) DraftSnapshot {
	t.Helper()
	if err := f.app.SaveDraft(context.Background(), f.caller.ID, text, nil, nil, nil); err != nil {
		t.Fatalf("save the draft: %v", err)
	}
	if err := f.app.stageNextSession(context.Background(), f.caller.ID, &choice); err != nil {
		t.Fatalf("stage %+v: %v", choice, err)
	}
	draft, err := f.app.GetDraft(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if draft.Content != text || draft.NextSession == nil || *draft.NextSession != choice {
		t.Fatalf("the staged draft reads %+v, want %q staging %+v", draft, text, choice)
	}
	return DraftSnapshot{Content: draft.Content, AttachmentIDs: draft.AttachmentIDs, TerminalChips: draft.TerminalChips, NextSession: draft.NextSession}
}

// sendDraft sends the draft as the composer does, consuming snapshot, and
// returns the turn its message opened.
func (f *switchFixture) sendDraft(snapshot DraftSnapshot, kill bool) (int, error) {
	opts := pageSendOptions(uuid.NewString())
	opts.ConsumeDraft = &snapshot
	opts.KillRunningBackgroundTasks = kill
	if _, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, snapshot.Content, opts); err != nil {
		return 0, err
	}
	next, err := f.app.store.NextTurnIndex(f.caller.ID)
	return next - 1, err
}

// storedDraft is the thread's draft row; found is false when there is none.
func (f *switchFixture) storedDraft(t *testing.T) (store.ThreadDraft, bool) {
	t.Helper()
	draft, found, err := f.app.store.GetThreadDraft(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	return draft, found
}

// refusedSend sends the draft and requires a refusal naming reason that
// changed nothing: the thread's session and settings, its rows, and the
// draft, text and staged session both.
func (f *switchFixture) refusedSend(t *testing.T, snapshot DraftSnapshot, kill bool, reason string) {
	t.Helper()
	before, ok := f.app.sessionManager().get(f.caller.ID)
	if !ok {
		t.Fatal("the thread has no live session to keep")
	}
	threadBefore, err := f.app.store.GetThread(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	itemsBefore, err := f.app.store.ListItems(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	draftBefore, _ := f.storedDraft(t)
	if _, err := f.sendDraft(snapshot, kill); err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("send of the staged draft = %v; want it refused: %s", err, reason)
	}
	threadAfter, err := f.app.store.GetThread(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if threadAfter.Provider != threadBefore.Provider || threadAfter.Model != threadBefore.Model || threadAfter.SessionRef != threadBefore.SessionRef {
		t.Fatalf("a refused send changed the thread from %+v to %+v", threadBefore, threadAfter)
	}
	if itemsAfter, err := f.app.store.ListItems(f.caller.ID); err != nil || len(itemsAfter) != len(itemsBefore) {
		t.Fatalf("a refused send wrote rows: %d before, %d after, %v", len(itemsBefore), len(itemsAfter), err)
	}
	if after, ok := f.app.sessionManager().get(f.caller.ID); !ok || after.Token != before.Token {
		t.Fatal("a refused send ended the session")
	}
	if draftAfter, found := f.storedDraft(t); !found || !store.SameDraft(draftAfter, draftBefore) {
		t.Fatalf("a refused send changed the draft from %+v to %+v", draftBefore, draftAfter)
	}
}

// The person's send of a draft that stages the next session starts it
// first, on the staged provider and model and in the thread's own runtime
// mode, and the message is its first: it carries the opening block. The
// send consumes the draft, text and staged session both, and the next
// message opens with nothing.
func TestAPersonsSendStartsTheSessionItsDraftStaged(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first on claude")
	before, err := f.app.store.GetThread(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := f.stageDraft(t, "on codex", differentWork)

	turn, err := f.sendDraft(snapshot, false)
	if err != nil {
		t.Fatalf("send of the staged draft: %v", err)
	}
	f.awaitTurnEnd(t, turn)
	thread, err := f.app.store.GetThread(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if thread.Provider != string(provider.Codex) || thread.Model != "gpt-5.4" || thread.RuntimeMode != before.RuntimeMode {
		t.Fatalf("after the send the thread runs %s %s in %q; want codex gpt-5.4 in its own mode %q", thread.Provider, thread.Model, thread.RuntimeMode, before.RuntimeMode)
	}
	if closed := f.closedSession(t, 0); closed.Provider != string(provider.Claude) {
		t.Fatalf("the closed session = %+v, want the Claude one", closed)
	}
	inputs := codexTurnInputs(t, f.codexLog)
	if len(inputs) != 1 || !strings.Contains(inputs[0], switchBlockOpening) || !strings.HasSuffix(inputs[0], "on codex") {
		t.Fatalf("codex inputs %q; want the message opened by the block", inputs)
	}
	if draft, found := f.storedDraft(t); found {
		t.Fatalf("the send left the draft %+v", draft)
	}
	f.send(t, "second on codex")
	if inputs := codexTurnInputs(t, f.codexLog); len(inputs) != 2 || inputs[1] != "second on codex" {
		t.Fatalf("codex inputs %q; want the second message as typed", inputs)
	}
}

// A message that fails after the switch committed keeps the draft's text
// with nothing staged, and every screen hears that the draft changed: the
// thread is on its next session, and the next send opens it.
func TestAMessageThatFailsAfterTheSwitchKeepsTheTextWithNothingStaged(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first on claude")
	snapshot := f.stageDraft(t, "on codex", differentWork)
	broadcasts := captureDraftBroadcasts(t, f.app)
	opts := pageSendOptions(uuid.NewString())
	opts.ConsumeDraft = &snapshot
	opts.AttachmentIDs = []string{"gone"}
	if _, err := f.app.SendMessageWithOptions(t.Context(), f.caller.ID, snapshot.Content, opts); err == nil {
		t.Fatal("the send of a message with a missing attachment was accepted")
	}
	if thread, err := f.app.store.GetThread(f.caller.ID); err != nil || thread.Provider != string(provider.Codex) {
		t.Fatalf("after the failed message the thread runs %s, %v; want the next session's codex", thread.Provider, err)
	}
	if draft, found := f.storedDraft(t); !found || draft.Content != "on codex" || draft.NextSession != "" {
		t.Fatalf("after the failed message the draft = %+v, want the text with nothing staged", draft)
	}
	if event := broadcasts.expectOne("the switch's take of the staged session"); event.ThreadID != f.caller.ID {
		t.Fatalf("draft:updated names %s, want %s", event.ThreadID, f.caller.ID)
	}
	f.send(t, "on codex")
	if inputs := codexTurnInputs(t, f.codexLog); len(inputs) != 1 || !strings.Contains(inputs[0], switchBlockOpening) {
		t.Fatalf("codex inputs %q; want the next send opened by the block", inputs)
	}
}

// A staged draft whose text is a command the provider routes starts the
// session, and the command goes as typed: its turn does not take the
// opening block, which the next message carries.
func TestAStagedCommandStartsTheSessionAndGoesAsTyped(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	snapshot := f.stageDraft(t, "/release-notes now", NextSessionChoice{Kind: nextSessionDifferent, Provider: string(provider.Claude), Model: "claude-sonnet-4-6"})
	turn, err := f.sendDraft(snapshot, false)
	if err != nil {
		t.Fatalf("send of the staged command: %v", err)
	}
	f.awaitTurnEnd(t, turn)
	if thread, err := f.app.store.GetThread(f.caller.ID); err != nil || thread.Model != "claude-sonnet-4-6" {
		t.Fatalf("after the staged command the thread runs %s, %v; want the staged claude-sonnet-4-6", thread.Model, err)
	}
	f.send(t, "after the command")
	sent := f.claudeSent(t)
	if len(sent) != 3 || sent[1] != "/release-notes now" || !strings.HasPrefix(sent[2], appMessageOpening+switchBlockOpening) {
		t.Fatalf("claude was written %q; want the command as typed, then the block", sent)
	}
}

// A message the app sends to the thread, here another thread's
// thread_send, neither starts the staged session nor takes it: the thread
// stays on its session, and the draft keeps its text and staged session,
// which the person's send then starts.
func TestAnAppSendNeitherSwitchesNorTakesTheStagedSession(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first on claude")
	snapshot := f.stageDraft(t, "unsent", differentWork)
	draftBefore, _ := f.storedDraft(t)
	lead, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.adapter().Send(t.Context(), threadtools.Caller{ThreadID: lead.ID, Title: lead.Title, ComputerID: "local-computer", ComputerName: "This Mac"},
		threadtools.SendCall{ThreadID: f.caller.ID, Message: "from the lead"}); err != nil {
		t.Fatalf("thread_send: %v", err)
	}
	var next int
	waitfor.Until(t, "the lead's message to land", func() bool {
		items, err := f.app.store.ListItems(f.caller.ID)
		if err != nil {
			return false
		}
		for _, item := range items {
			if item.Kind == "user_text" && strings.Contains(item.Summary, "from the lead") {
				next = item.TurnIndex
				return true
			}
		}
		return false
	})
	f.awaitTurnEnd(t, next)

	if thread, err := f.app.store.GetThread(f.caller.ID); err != nil || thread.Provider != string(provider.Claude) {
		t.Fatalf("after the app's send the thread runs %s, %v; want Claude still", thread.Provider, err)
	}
	if owner, err := f.app.store.SessionForTurn(f.caller.ID, next); err != nil {
		t.Fatal(err)
	} else if _, live := owner.Live(); !live {
		t.Fatalf("the app's send closed the session: %+v", owner)
	}
	sent := f.claudeSent(t)
	if last := sent[len(sent)-1]; !strings.Contains(last, "from the lead") || strings.Contains(last, switchBlockOpening) {
		t.Fatalf("claude's last message %q; want the lead's, with no opening block", last)
	}
	if draft, found := f.storedDraft(t); !found || !store.SameDraft(draft, draftBefore) {
		t.Fatalf("the app's send changed the draft from %+v to %+v", draftBefore, draft)
	}

	turn, err := f.sendDraft(snapshot, false)
	if err != nil {
		t.Fatalf("the person's send after the app's: %v", err)
	}
	f.awaitTurnEnd(t, turn)
	if inputs := codexTurnInputs(t, f.codexLog); len(inputs) != 1 || !strings.Contains(inputs[0], switchBlockOpening) {
		t.Fatalf("codex inputs %q; want the person's message opened by the block", inputs)
	}
}

// The send of a staged draft is refused, with the draft as it was and the
// thread on its session, when the switch cannot run: a turn still running,
// a staged session another screen changed, and running background work
// without the person's consent, which the send with consent then kills.
// A queued message never starts a staged session.
func TestASendOfAStagedDraftRefusesBeforeItStopsAnything(t *testing.T) {
	t.Parallel()
	t.Run("turn running", func(t *testing.T) {
		t.Parallel()
		f := newSwitchFixture(t)
		gate := filepath.Join(t.TempDir(), "release")
		f.claudeTurns(t, []string{testutil.MockWaitForFile(gate), mockClaudeResultLine})
		next, err := f.app.store.NextTurnIndex(f.caller.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.SendMessageWithOptions(t.Context(), f.caller.ID, "hold", pageSendOptions(uuid.NewString())); err != nil {
			t.Fatal(err)
		}
		waitfor.Until(t, "the turn to run", func() bool {
			_, active, err := f.app.store.GetActiveTurn(f.caller.ID)
			return err == nil && active
		})
		snapshot := f.stageDraft(t, "after the turn", differentWork)
		f.refusedSend(t, snapshot, false, "a turn is running")
		opts := pageSendOptions(uuid.NewString())
		opts.ConsumeDraft = &snapshot
		if _, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, snapshot.Content, opts); !errors.Is(err, errSwitchRefused) {
			t.Fatalf("queueing the staged draft = %v; want it refused", err)
		}
		if draft, found := f.storedDraft(t); !found || draft.NextSession == "" || draft.Content != "after the turn" {
			t.Fatalf("the refused queueing changed the draft to %+v", draft)
		}
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f.awaitTurnEnd(t, next)
	})
	t.Run("staged session changed", func(t *testing.T) {
		t.Parallel()
		f := newSwitchFixture(t)
		f.send(t, "first")
		snapshot := f.stageDraft(t, "on codex", differentWork)
		if err := f.app.stageNextSession(t.Context(), f.caller.ID, &NextSessionChoice{Kind: nextSessionDifferent, Provider: string(provider.Claude), Model: "claude-sonnet-4-6"}); err != nil {
			t.Fatal(err)
		}
		f.refusedSend(t, snapshot, false, store.ErrStagedSessionChanged.Error())
	})
	t.Run("background work without consent", func(t *testing.T) {
		t.Parallel()
		f := newSwitchFixture(t)
		f.claudeTurns(t, append(restShellLaunch("bg-1", "task-1", "Watching."), mockClaudeResultLine))
		f.send(t, "watch the deploy")
		snapshot := f.stageDraft(t, "on codex", differentWork)
		f.refusedSend(t, snapshot, false, "running background tasks must be killed first")

		turn, err := f.sendDraft(snapshot, true)
		if err != nil {
			t.Fatalf("send with consent: %v", err)
		}
		f.awaitTurnEnd(t, turn)
		if running, err := f.app.countRunningBackgroundTasks(f.caller.ID); err != nil || running != 0 {
			t.Fatalf("running background tasks after the send %d, %v; want none", running, err)
		}
		if inputs := codexTurnInputs(t, f.codexLog); len(inputs) != 1 || !strings.Contains(inputs[0], "- Background tasks ended with the previous session: 1\n") {
			t.Fatalf("codex inputs %q; want the block to say one background task ended", inputs)
		}
	})
}

// A send or a queueing that consumes the draft acts only on a snapshot that
// names what the draft stages: a snapshot without the staged session, and
// one naming a session the draft does not stage, are refused with nothing
// sent and the draft as it was. A send with no snapshot never takes a
// draft that stages a session: it goes to the thread's session, and the
// draft keeps its text and staged session.
func TestASnapshotThatDisagreesWithTheStagedSessionIsRefused(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first on claude")
	snapshot := f.stageDraft(t, "on codex", differentWork)
	unaware := snapshot
	unaware.NextSession = nil
	f.refusedSend(t, unaware, false, store.ErrStagedSessionChanged.Error())
	queue := pageSendOptions(uuid.NewString())
	queue.ConsumeDraft = &unaware
	if _, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, unaware.Content, queue); !errors.Is(err, store.ErrStagedSessionChanged) {
		t.Fatalf("queueing a snapshot without the staged session = %v; want ErrStagedSessionChanged", err)
	}
	if draft, found := f.storedDraft(t); !found || draft.Content != "on codex" || draft.NextSession == "" {
		t.Fatalf("the refused queueing changed the draft to %+v", draft)
	}

	opts := pageSendOptions(uuid.NewString())
	opts.ConsumeDraft = nil
	next, err := f.app.store.NextTurnIndex(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.SendMessageWithOptions(t.Context(), f.caller.ID, "no snapshot", opts); err != nil {
		t.Fatalf("send with no snapshot: %v", err)
	}
	f.awaitTurnEnd(t, next)
	if thread, err := f.app.store.GetThread(f.caller.ID); err != nil || thread.Provider != string(provider.Claude) {
		t.Fatalf("after a send with no snapshot the thread runs %s, %v; want Claude still", thread.Provider, err)
	}
	if draft, found := f.storedDraft(t); !found || draft.Content != "on codex" || draft.NextSession == "" {
		t.Fatalf("a send with no snapshot took the staged draft: %+v, found %v", draft, found)
	}

	if err := f.app.stageNextSession(t.Context(), f.caller.ID, nil); err != nil {
		t.Fatal(err)
	}
	f.refusedSend(t, snapshot, false, store.ErrStagedSessionChanged.Error())
}

// A staged session another screen changes while the send waits for the
// thread mutation lock, after the send's first check of it, refuses the
// send before the switch stops anything: the session, the thread and the
// draft are as the other screen left them.
func TestAStagedSessionChangedDuringTheSendRefusesBeforeTheSwitchStopsAnything(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first on claude")
	snapshot := f.stageDraft(t, "on codex", differentWork)
	before, ok := f.app.sessionManager().get(f.caller.ID)
	if !ok {
		t.Fatal("the thread has no live session")
	}
	id := f.caller.ID
	unlockMutable, err := f.app.threadApplication().LockMutable(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	sent := make(chan error, 1)
	go func() {
		_, err := f.sendDraft(snapshot, false)
		sent <- err
	}()
	waitfor.Until(t, "the switch to wait on the mutation lock", func() bool { return f.app.threadApplication().MutationRefs(id) == 2 })
	// What another screen's staging writes under the lock it holds.
	other, err := encodeNextSession(&NextSessionChoice{Kind: nextSessionDifferent, Provider: string(provider.Claude), Model: "claude-sonnet-4-6"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.store.SetThreadDraftNextSession(id, other, 2); err != nil {
		t.Fatal(err)
	}
	unlockMutable()
	if err := <-sent; !errors.Is(err, store.ErrStagedSessionChanged) {
		t.Fatalf("send of the draft changed during it = %v; want ErrStagedSessionChanged", err)
	}
	if after, ok := f.app.sessionManager().get(id); !ok || after.Token != before.Token {
		t.Fatal("the refused send ended the session")
	}
	if thread, err := f.app.store.GetThread(id); err != nil || thread.Provider != string(provider.Claude) {
		t.Fatalf("after the refused send the thread runs %s, %v; want Claude still", thread.Provider, err)
	}
	if draft, found := f.storedDraft(t); !found || draft.NextSession != other || draft.Content != "on codex" {
		t.Fatalf("after the refused send the draft = %+v, want the text and the other screen's session", draft)
	}
}

// Staging refuses a kind of session it does not know, a session the
// thread could not switch to, and a thread that never ran a turn, writing
// nothing; a staged session is announced as a draft write, and a clear
// removes it.
func TestStagingANextSessionRefusesWhatNoSwitchRuns(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	broadcasts := captureDraftBroadcasts(t, f.app)
	if err := f.app.stageNextSession(t.Context(), f.caller.ID, &differentWork); !errors.Is(err, errSwitchRefused) || !strings.Contains(err.Error(), "ran no turn") {
		t.Fatalf("staging on a thread that never ran a turn = %v; want it refused", err)
	}
	if _, err := f.app.store.UpsertItem(store.Item{ID: "ran", ThreadID: f.caller.ID, TurnIndex: 0, Kind: "user_text",
		Role: "user", Status: "completed", Summary: "hi", CreatedAt: 1, UpdatedAt: 1}, nil); err != nil {
		t.Fatal(err)
	}
	for _, choice := range []NextSessionChoice{
		{Kind: "continue", Provider: string(provider.Codex), Model: "gpt-5.4"},
		{Kind: nextSessionDifferent, Provider: string(provider.ClaudeTUI), Model: "claude-opus-4-7"},
	} {
		if err := f.app.stageNextSession(t.Context(), f.caller.ID, &choice); !errors.Is(err, errSwitchRefused) {
			t.Fatalf("staging %+v = %v; want it refused", choice, err)
		}
	}
	if err := f.app.stageNextSession(t.Context(), f.caller.ID, &NextSessionChoice{Kind: nextSessionDifferent, Provider: "nobody", Model: "m"}); err == nil {
		t.Fatal("staging a provider that does not exist was accepted")
	}
	broadcasts.expectSilence("the refused stagings")
	if _, found, err := f.app.store.GetThreadDraft(f.caller.ID); err != nil || found {
		t.Fatalf("a refused staging wrote a draft: found %v, %v", found, err)
	}

	if err := f.app.stageNextSession(t.Context(), f.caller.ID, &differentWork); err != nil {
		t.Fatalf("stage: %v", err)
	}
	broadcasts.expectOne("the staging")
	broadcasts.events = nil
	if err := f.app.stageNextSession(t.Context(), f.caller.ID, nil); err != nil {
		t.Fatalf("clear: %v", err)
	}
	broadcasts.expectOne("the clear")
	if draft, err := f.app.GetDraft(f.caller.ID); err != nil || draft.NextSession != nil {
		t.Fatalf("after the clear the draft reads %+v, %v; want nothing staged", draft, err)
	}
}
