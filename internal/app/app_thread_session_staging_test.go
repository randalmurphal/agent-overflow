package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/attachment"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/sessionswitch"
	"agent-overflow/internal/shellrun"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"

	"github.com/google/uuid"
)

// A session staged in the draft (docs/specs/thread-sessions.md): the
// person's send that consumes the draft starts it before its message, and
// nothing else does.

var differentWork = sessionswitch.Choice{Kind: sessionswitch.KindDifferent, Provider: string(provider.Codex), Model: "gpt-5.4"}

// stageDraft saves text as the thread's draft, stages choice in it, and
// returns the draft as the composer reads it.
func (f *switchFixture) stageDraft(t *testing.T, text string, choice sessionswitch.Choice) DraftSnapshot {
	t.Helper()
	if err := f.app.SaveDraft(context.Background(), f.caller.ID, text, nil, nil, nil); err != nil {
		t.Fatalf("save the draft: %v", err)
	}
	if err := f.app.stageNextSession(context.Background(), f.caller.ID, choice); err != nil {
		t.Fatalf("stage %+v: %v", choice, err)
	}
	draft, err := f.app.GetDraft(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if draft.Content != text || draft.NextSession != choice {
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

// A client's snapshot names the staged session by its value: a send whose
// snapshot spells the choice with its keys in another order starts the
// staged session, and a snapshot whose choice does not validate does not
// decode, so no send reads it.
func TestASnapshotNamesTheStagedSessionByItsValue(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first on claude")
	f.stageDraft(t, "on codex", differentWork)
	var snapshot DraftSnapshot
	if err := json.Unmarshal([]byte(`{"content":"on codex","attachmentIds":[],"terminalChips":[],
		"nextSession":{"model":"gpt-5.4","provider":"codex","kind":"different"}}`), &snapshot); err != nil {
		t.Fatal(err)
	}
	turn, err := f.sendDraft(snapshot, false)
	if err != nil {
		t.Fatalf("send of a snapshot naming the staged session in another key order: %v", err)
	}
	f.awaitTurnEnd(t, turn)
	if thread, err := f.app.store.GetThread(f.caller.ID); err != nil || thread.Provider != string(provider.Codex) {
		t.Fatalf("after the send the thread runs %s, %v; want the staged Codex session", thread.Provider, err)
	}
	for _, choice := range []string{`["codex"]`, `{"kind":"same","provider":"codex","model":"gpt-5.4"}`, `{"kind":"different","provider":"nobody","model":"gpt-5.4"}`} {
		var refused DraftSnapshot
		if err := json.Unmarshal([]byte(`{"content":"x","nextSession":`+choice+`}`), &refused); !errors.Is(err, sessionswitch.ErrInvalidChoice) {
			t.Errorf("a snapshot staging %s decodes with %v; want ErrInvalidChoice", choice, err)
		}
	}
}

// A queued message's repeated frame is answered as accepted although the
// draft staged a session after the first frame: the screen that lost the
// first answer reads the message accepted, restores no text, and the
// staged session stays.
func TestARepeatedQueueFrameAfterStagingIsAnsweredAsAccepted(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first on claude")
	if err := f.app.SaveDraft(t.Context(), f.caller.ID, "queued words", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	read := DraftSnapshot{Content: "queued words", AttachmentIDs: []string{}, TerminalChips: []TerminalChip{}}
	opts := pageSendOptions(uuid.NewString())
	opts.ConsumeDraft = &read
	first, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, "queued words", opts)
	if err != nil {
		t.Fatalf("queue the message: %v", err)
	}
	if err := f.app.stageNextSession(t.Context(), f.caller.ID, differentWork); err != nil {
		t.Fatalf("another screen stages a session: %v", err)
	}
	again, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, "queued words", opts)
	if err != nil {
		t.Fatalf("the repeated frame = %v; want the accepted message", err)
	}
	if again.SendID != opts.SendID || again.SendID != first.SendID {
		t.Fatalf("the repeated frame answered %+v, want the message the first frame queued (%+v)", again, first)
	}
	if draft, err := f.app.GetDraft(f.caller.ID); err != nil || draft.NextSession != differentWork {
		t.Fatalf("after the repeated frame the draft stages %+v, %v; want the staged session kept", draft.NextSession, err)
	}
}

// A queued /review that Claude ran is answered as accepted when its frame
// comes again after another screen switched the thread to Codex, where a
// fresh /review needs an idle thread and is refused.
func TestARepeatedQueuedReviewAfterASwitchToCodexIsAnsweredAsAccepted(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first on claude")
	next, err := f.app.store.NextTurnIndex(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	opts := pageSendOptions(uuid.NewString())
	if _, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, "/review", opts); err != nil {
		t.Fatalf("queue /review on Claude: %v", err)
	}
	f.awaitTurnEnd(t, next)
	f.switchTo(t, string(provider.Codex), "gpt-5.4")
	again, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, "/review", opts)
	if err != nil {
		t.Fatalf("the repeated frame = %v; want the accepted message", err)
	}
	if again.SendID != opts.SendID {
		t.Fatalf("the repeated frame answered %+v, want the message the first frame queued", again)
	}
	if _, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, "/review", pageSendOptions(uuid.NewString())); err == nil || !strings.Contains(err.Error(), "/review needs an idle thread") {
		t.Fatalf("a fresh /review on Codex = %v; want it refused", err)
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
	if draft, found := f.storedDraft(t); !found || draft.Content != "on codex" || !draft.NextSession.IsZero() {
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
	snapshot := f.stageDraft(t, "/release-notes now", sessionswitch.Choice{Kind: sessionswitch.KindDifferent, Provider: string(provider.Claude), Model: "claude-sonnet-4-6"})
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
		if draft, found := f.storedDraft(t); !found || draft.NextSession.IsZero() || draft.Content != "after the turn" {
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
		if err := f.app.stageNextSession(t.Context(), f.caller.ID, sessionswitch.Choice{Kind: sessionswitch.KindDifferent, Provider: string(provider.Claude), Model: "claude-sonnet-4-6"}); err != nil {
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
	unaware.NextSession = sessionswitch.Choice{}
	f.refusedSend(t, unaware, false, store.ErrStagedSessionChanged.Error())
	queue := pageSendOptions(uuid.NewString())
	queue.ConsumeDraft = &unaware
	if _, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, unaware.Content, queue); !errors.Is(err, store.ErrStagedSessionChanged) {
		t.Fatalf("queueing a snapshot without the staged session = %v; want ErrStagedSessionChanged", err)
	}
	if draft, found := f.storedDraft(t); !found || draft.Content != "on codex" || draft.NextSession.IsZero() {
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
	if draft, found := f.storedDraft(t); !found || draft.Content != "on codex" || draft.NextSession.IsZero() {
		t.Fatalf("a send with no snapshot took the staged draft: %+v, found %v", draft, found)
	}

	if err := f.app.stageNextSession(t.Context(), f.caller.ID, sessionswitch.Choice{}); err != nil {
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
	other := sessionswitch.Choice{Kind: sessionswitch.KindDifferent, Provider: string(provider.Claude), Model: "claude-sonnet-4-6"}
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
// thread could not switch to, and a thread that never ran a turn, a row
// with no turn the provider ran included, writing nothing; a staged
// session is announced as a draft write, and a clear removes it.
func TestStagingANextSessionRefusesWhatNoSwitchRuns(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	broadcasts := captureDraftBroadcasts(t, f.app)
	if err := f.app.stageNextSession(t.Context(), f.caller.ID, differentWork); !errors.Is(err, errSwitchRefused) || !strings.Contains(err.Error(), "ran no turn") {
		t.Fatalf("staging on a thread that never ran a turn = %v; want it refused", err)
	}
	if _, err := f.app.store.UpsertItem(store.Item{ID: "ran", ThreadID: f.caller.ID, TurnIndex: 0, Kind: "user_text",
		Role: "user", Status: "completed", Summary: "hi", CreatedAt: 1, UpdatedAt: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.app.stageNextSession(t.Context(), f.caller.ID, differentWork); !errors.Is(err, errSwitchRefused) || !strings.Contains(err.Error(), "ran no turn") {
		t.Fatalf("staging on a thread whose only row ran no turn = %v; want it refused", err)
	}
	insertCompletedTurnForAppTest(t, f.app, f.caller.ID, "ran-turn", 1, 2)
	for _, choice := range []sessionswitch.Choice{
		{Kind: "continue", Provider: string(provider.Codex), Model: "gpt-5.4"},
		{Kind: sessionswitch.KindDifferent, Provider: string(provider.ClaudeTUI), Model: "claude-opus-4-7"},
	} {
		if err := f.app.stageNextSession(t.Context(), f.caller.ID, choice); !errors.Is(err, errSwitchRefused) {
			t.Fatalf("staging %+v = %v; want it refused", choice, err)
		}
	}
	for _, choice := range []sessionswitch.Choice{
		{Kind: sessionswitch.KindDifferent, Provider: "nobody", Model: "m"},
		{Kind: sessionswitch.KindDifferent, Provider: string(provider.Codex), Model: " gpt-5.4"},
	} {
		if err := f.app.stageNextSession(t.Context(), f.caller.ID, choice); !errors.Is(err, errSwitchRefused) || !errors.Is(err, sessionswitch.ErrInvalidChoice) {
			t.Fatalf("staging %+v = %v; want it refused as an invalid choice", choice, err)
		}
	}
	if _, err := f.app.startStagedSession(t.Context(), f.caller.ID, sessionswitch.Choice{Kind: "continue", Provider: string(provider.Codex), Model: "gpt-5.4"}, false); !errors.Is(err, sessionswitch.ErrInvalidChoice) {
		t.Fatalf("a send's switch of a choice that does not validate = %v; want ErrInvalidChoice", err)
	}
	broadcasts.expectSilence("the refused stagings")
	if _, found, err := f.app.store.GetThreadDraft(f.caller.ID); err != nil || found {
		t.Fatalf("a refused staging wrote a draft: found %v, %v", found, err)
	}

	if err := f.app.stageNextSession(t.Context(), f.caller.ID, differentWork); err != nil {
		t.Fatalf("stage: %v", err)
	}
	broadcasts.expectOne("the staging")
	broadcasts.events = nil
	if err := f.app.stageNextSession(t.Context(), f.caller.ID, sessionswitch.Choice{}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	broadcasts.expectOne("the clear")
	if draft, err := f.app.GetDraft(f.caller.ID); err != nil || !draft.NextSession.IsZero() {
		t.Fatalf("after the clear the draft reads %+v, %v; want nothing staged", draft, err)
	}
}

var nextOnSonnet = sessionswitch.Choice{Kind: sessionswitch.KindDifferent, Provider: string(provider.Claude), Model: "claude-sonnet-4-6"}

// queueWaiting puts two messages of different kinds on the thread's queue,
// waiting for its next turn boundary or session start: a request another
// computer's thread sent, accepted and given back (held), and the person's
// own message a session end put back. It returns the request's token.
func (f *switchFixture) queueWaiting(t *testing.T) string {
	t.Helper()
	token, _ := queueRequestFromAnotherComputer(t, f.requestFixture)
	f.app.requeueUnconfirmedFlushItems(f.caller.ID, []triage.UnconfirmedFlushItem{{
		QueueItemID: "queue:mine", Message: "my earlier words", EnqueuedAt: time.Now().UnixMilli(),
		QueueMembers: []triage.FlushQueueMember{{QueueItemID: "queue:mine", NoRow: true}},
		Payload:      flushQueuePayloadJSON(t, flushQueuePayload{SendID: "mine"}),
	}}, queueRestoredReasonSessionDied)
	f.requireWaiting(t)
	return token
}

// requireWaiting requires the two messages of queueWaiting still waiting
// in the thread's queue, in their order, with their rows, and none handed
// to the dispatcher.
func (f *switchFixture) requireWaiting(t *testing.T) {
	t.Helper()
	queued := f.app.triageRouter().QueuedFlushItems(f.caller.ID)
	if len(queued) != 2 || !strings.Contains(queued[0].Message, "Fix the nil check.") || queued[1].Message != "my earlier words" {
		t.Fatalf("queued = %+v; want the request, then the person's message", queued)
	}
	if n := f.app.flushDispatchItemCount(f.caller.ID); n != 0 {
		t.Fatalf("the dispatcher holds %d messages, want none", n)
	}
	if rows := durableQueueRows(t, f.app, f.caller.ID); len(rows) != 2 {
		t.Fatalf("durable rows = %+v, want both messages'", rows)
	}
}

// awaitQueueSent waits until the thread's queue is sent and claude was
// written last, and returns what claude was written.
func (f *switchFixture) awaitQueueSent(t *testing.T, last string) []string {
	t.Helper()
	var sent []string
	waitfor.Until(t, "the queue to be sent", func() bool {
		sent = f.claudeSent(t)
		rows, err := f.app.store.ListFlushQueueItems(f.caller.ID)
		return err == nil && len(rows) == 0 && !f.app.hasUndispatchedFlushItems(f.caller.ID) &&
			strings.Contains(strings.Join(sent, "\n"), last)
	})
	if len(sent) < 3 {
		t.Fatalf("claude was written %q; want the first message, the person's, then what waited", sent)
	}
	return sent
}

// requireInOrder requires each of parts in text, each after the one before.
func requireInOrder(t *testing.T, text string, parts ...string) {
	t.Helper()
	at := 0
	for _, part := range parts {
		i := strings.Index(text[at:], part)
		if i < 0 {
			t.Fatalf("%q is not in order in %q; want %q", part, text, parts)
		}
		at += i + len(part)
	}
}

// A person's send of a staged draft goes ahead of what waits in the
// queue: its message is the next session's first and carries the opening,
// whose requests still open name the request that arrives next. The
// messages that waited follow it in their own order.
func TestAStagedSendGoesAheadOfWhatWaitsInTheQueue(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	token := f.queueWaiting(t)
	snapshot := f.stageDraft(t, "on sonnet", nextOnSonnet)

	if _, err := f.sendDraft(snapshot, false); err != nil {
		t.Fatalf("send of the staged draft: %v", err)
	}
	sent := f.awaitQueueSent(t, "my earlier words")
	opening := sent[1]
	if !strings.HasPrefix(opening, appMessageOpening+switchBlockOpening) || !strings.HasSuffix(opening, "on sonnet") {
		t.Fatalf("claude's second message %q; want the person's, opened by the block", opening)
	}
	if !strings.Contains(opening, "Requests to you still open: token "+token+` from "Lead" (t-lead)`) {
		t.Fatalf("the opening %q does not name the request still open", opening)
	}
	rest := strings.Join(sent[2:], "\n")
	t.Logf("the session's first message:\n%s\n\nthen:\n%s", opening, rest)
	if strings.Contains(rest, switchBlockOpening) {
		t.Fatalf("a message after the person's carries the opening: %q", rest)
	}
	requireInOrder(t, rest, "Fix the nil check.", "my earlier words")
}

// failStagedSendBeforeItsSession sends a staged draft while two messages
// wait in the queue, and fails the next session's start: the switch has
// committed and no session came up. It requires the messages still
// waiting, the draft's text kept with nothing staged, and no row of the
// message, and lets the next start run.
func (f *switchFixture) failStagedSendBeforeItsSession(t *testing.T) {
	t.Helper()
	f.send(t, "first")
	f.queueWaiting(t)
	snapshot := f.stageDraft(t, "on sonnet", nextOnSonnet)
	f.app.setStartSessionFn(func(string) error { return errors.New("the provider would not start") })
	if _, err := f.sendDraft(snapshot, false); err == nil || !strings.Contains(err.Error(), "the provider would not start") {
		t.Fatalf("send of the staged draft = %v; want the start's failure", err)
	}
	f.app.setStartSessionFn(nil)
	if next, start, err := f.app.store.NextTurn(f.caller.ID); err != nil || next != start.FirstTurn {
		t.Fatalf("after the failed start the next turn is %d, the session's first %d, %v; want no turn left behind", next, start.FirstTurn, err)
	}
	if thread, err := f.app.store.GetThread(f.caller.ID); err != nil || thread.Model != "claude-sonnet-4-6" {
		t.Fatalf("after the failed start the thread runs %s, %v; want the staged session's", thread.Model, err)
	}
	f.requireWaiting(t)
	if draft, found := f.storedDraft(t); !found || draft.Content != "on sonnet" || !draft.NextSession.IsZero() {
		t.Fatalf("after the failed start the draft = %+v, want the text with nothing staged", draft)
	}
	if f.hasUserRow(t, "on sonnet") {
		t.Fatal("the failed send wrote its row")
	}
}

// A staged send whose session does not come up leaves the queue waiting,
// so the person's retry is still the session's first message, opened by
// the block, and what waited follows it in its order.
func TestAStagedSendThatFailsBeforeItsSessionLeavesTheQueueWaiting(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.failStagedSendBeforeItsSession(t)

	draft, err := f.app.GetDraft(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.sendDraft(DraftSnapshot{Content: draft.Content}, false); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	sent := f.awaitQueueSent(t, "my earlier words")
	if !strings.HasPrefix(sent[1], appMessageOpening+switchBlockOpening) || !strings.HasSuffix(sent[1], "on sonnet") {
		t.Fatalf("claude's second message %q; want the retry, opened by the block", sent[1])
	}
	requireInOrder(t, strings.Join(sent[2:], "\n"), "Fix the nil check.", "my earlier words")
}

// After a staged send whose session did not come up, a message another
// thread sends is not the person's: it queues behind what waits, as any
// such message does, and the first of those carries the opening.
func TestAnAgentsMessageAfterAFailedStagedSendKeepsTheQueueOrder(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.failStagedSendBeforeItsSession(t)

	lead, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.adapter().Send(t.Context(), threadtools.Caller{ThreadID: lead.ID, Title: lead.Title, ComputerID: "local-computer", ComputerName: "This Mac"},
		threadtools.SendCall{ThreadID: f.caller.ID, Message: "from the lead"}); err != nil {
		t.Fatalf("thread_send: %v", err)
	}
	var sent []string
	waitfor.Until(t, "the queue to be sent", func() bool {
		sent = f.claudeSent(t)
		rows, err := f.app.store.ListFlushQueueItems(f.caller.ID)
		return err == nil && len(rows) == 0 && !f.app.hasUndispatchedFlushItems(f.caller.ID) && strings.Contains(strings.Join(sent, "\n"), "from the lead")
	})
	rest := strings.Join(sent[1:], "\n")
	if !strings.HasPrefix(rest, appMessageOpening+switchBlockOpening) {
		t.Fatalf("claude was written %q after the first message; want the opening first", rest)
	}
	requireInOrder(t, rest, switchBlockOpening, "Fix the nil check.", "my earlier words", "from the lead")
}

// A message another screen queues while the person's staged send runs,
// after its switch and before its message is placed, goes behind the
// person's message and behind what waited before it: none is lost.
func TestAMessageQueuedDuringAStagedSendGoesBehindIt(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.queueWaiting(t)
	snapshot := f.stageDraft(t, "on sonnet", nextOnSonnet)
	queuedErr := make(chan error, 1)
	f.app.sendStageFn = func(threadID, stage string) {
		if threadID != f.caller.ID || stage != "switched" {
			return
		}
		_, err := f.app.RegisterQueueItem(context.Background(), f.caller.ID, "from the other screen", SendMessageOptions{SendID: uuid.NewString()})
		queuedErr <- err
	}

	if _, err := f.sendDraft(snapshot, false); err != nil {
		t.Fatalf("send of the staged draft: %v", err)
	}
	if err := <-queuedErr; err != nil {
		t.Fatalf("the other screen's queued message: %v", err)
	}
	sent := f.awaitQueueSent(t, "from the other screen")
	if !strings.HasPrefix(sent[1], appMessageOpening+switchBlockOpening) || !strings.HasSuffix(sent[1], "on sonnet") {
		t.Fatalf("claude's second message %q; want the person's, opened by the block", sent[1])
	}
	requireInOrder(t, strings.Join(sent[2:], "\n"), "Fix the nil check.", "my earlier words", "from the other screen")
}

// A staged send with nothing waiting writes its row before its start, as
// any send does: a start that fails leaves the row and its failure in the
// thread and consumes the draft, nothing took the opening, and the retry
// carries the block.
func TestARetryAfterAFailedStartCarriesTheOpening(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	snapshot := f.stageDraft(t, "on sonnet", nextOnSonnet)
	f.app.setStartSessionFn(func(string) error { return errors.New("the provider would not start") })
	if _, err := f.sendDraft(snapshot, false); err == nil {
		t.Fatal("the send whose start failed was accepted")
	}
	items, err := f.app.store.ListItems(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	row := slices.IndexFunc(items, func(item store.Item) bool { return item.Kind == "user_text" && item.Summary == "on sonnet" })
	if row < 0 {
		t.Fatal("the failed send left no row")
	}
	if !slices.ContainsFunc(items, func(item store.Item) bool {
		return item.Kind == "error" && item.TurnIndex == items[row].TurnIndex && strings.HasPrefix(item.Summary, "Failed to send")
	}) {
		t.Fatalf("the failed send's turn %d shows no failure: %+v", items[row].TurnIndex, items)
	}
	if draft, found := f.storedDraft(t); found && !draftIsEmpty(draft) {
		t.Fatalf("the draft after the failed send = %+v; want it consumed", draft)
	}
	f.app.setStartSessionFn(nil)
	f.send(t, "the retry")
	sent := f.claudeSent(t)
	if last := sent[len(sent)-1]; !strings.HasPrefix(last, appMessageOpening+switchBlockOpening) || !strings.HasSuffix(last, "the retry") {
		t.Fatalf("claude's last message %q; want the retry opened by the block", last)
	}
}

// A shell command that finishes after a staged send whose session did not
// come up is not the person's message: its output queues behind what
// waits, as any such message does.
func TestAShellCommandAfterAFailedStagedSendQueuesBehindWhatWaits(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	attachments, err := attachment.NewStore(attachment.Config{RootDir: filepath.Join(t.TempDir(), "attachments")}, f.app.store)
	if err != nil {
		t.Fatal(err)
	}
	f.app.attachments = attachments
	f.failStagedSendBeforeItsSession(t)
	output := filepath.Join(t.TempDir(), "output")
	if err := os.WriteFile(output, []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.app.finishShellCommand(t.Context(), shellrun.Result{
		ThreadID: f.caller.ID, RunID: uuid.NewString(), Command: "echo hi", OutputPath: output,
	}); err != nil {
		t.Fatalf("finish the shell command: %v", err)
	}
	var sent []string
	waitfor.Until(t, "the queue to be sent", func() bool {
		sent = f.claudeSent(t)
		rows, err := f.app.store.ListFlushQueueItems(f.caller.ID)
		return err == nil && len(rows) == 0 && !f.app.hasUndispatchedFlushItems(f.caller.ID) && strings.Contains(strings.Join(sent, "\n"), "echo hi")
	})
	requireInOrder(t, strings.Join(sent[1:], "\n"), switchBlockOpening, "Fix the nil check.", "my earlier words", "echo hi")
}

// On Codex, the messages that waited follow the person's staged message
// into its running turn as turn/steer, in their order.
func TestAStagedSendOnCodexIsFollowedByWhatWaitedThroughSteer(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	if _, err := f.app.settings.Update(map[string]any{"codexBinaryPath": writeSwitchCodexSteering(t, f.codexLog)}); err != nil {
		t.Fatal(err)
	}
	f.send(t, "first")
	f.queueWaiting(t)
	snapshot := f.stageDraft(t, "on codex", differentWork)
	running := make(chan struct{})
	var once sync.Once
	f.app.flushGroupCommitForTest = func(threadID string, committed bool) {
		if threadID == f.caller.ID && !committed {
			once.Do(func() { <-running })
		}
	}
	release := sync.OnceFunc(func() { close(running) })
	t.Cleanup(release)
	if _, err := f.sendDraft(snapshot, false); err != nil {
		t.Fatalf("send of the staged draft: %v", err)
	}
	if !f.hasUserRow(t, "on codex") {
		t.Fatal("the person's staged message was queued; want it sent ahead of what waits")
	}
	waitfor.Until(t, "the person's turn to run", func() bool {
		_, active, err := f.app.store.GetActiveTurn(f.caller.ID)
		return err == nil && active
	})
	release()
	var inputs []codexInput
	waitfor.Until(t, "what waited to be steered", func() bool {
		inputs = codexInputs(t, f.codexLog)
		return len(inputs) >= 2 && !f.app.hasUndispatchedFlushItems(f.caller.ID)
	})
	if inputs[0].method != "turn/start" || !strings.Contains(inputs[0].text, switchBlockOpening) || !strings.HasSuffix(inputs[0].text, "on codex") {
		t.Fatalf("codex's first input %+v; want the person's turn/start, opened by the block", inputs[0])
	}
	var rest []string
	for _, input := range inputs[1:] {
		if input.method != "turn/steer" {
			t.Fatalf("codex inputs %+v; want what waited steered into the person's turn", inputs)
		}
		rest = append(rest, input.text)
	}
	joined := strings.Join(rest, "\n")
	if strings.Contains(joined, switchBlockOpening) {
		t.Fatalf("a steered message carries the opening: %q", joined)
	}
	requireInOrder(t, joined, "Fix the nil check.", "my earlier words")
}

// codexInput is one turn/start or turn/steer the mock Codex was sent.
type codexInput struct{ method, text string }

// codexInputs is the text of each turn/start and turn/steer the mock Codex
// was sent, in order.
func codexInputs(t *testing.T, logPath string) []codexInput {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var out []codexInput
	for line := range strings.SplitSeq(string(raw), "\n") {
		var request struct {
			Method string `json:"method"`
			Params struct {
				Input []struct {
					Text string `json:"text"`
				} `json:"input"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(line), &request) != nil || (request.Method != "turn/start" && request.Method != "turn/steer") {
			continue
		}
		var text []string
		for _, input := range request.Params.Input {
			text = append(text, input.Text)
		}
		out = append(out, codexInput{method: request.Method, text: strings.Join(text, "\n")})
	}
	return out
}

// writeSwitchCodexSteering is writeSwitchCodex whose turn runs until two
// turn/steers reached it: turn/start starts the turn and echoes its
// message, each turn/steer echoes the steered message, and the second ends
// the turn.
func writeSwitchCodexSteering(t *testing.T, logPath string) string {
	t.Helper()
	return writeSwitchCodexAnswering(t, logPath, `  if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/start"'; then
    turn=$((turn+1)); steers=0
    client=$(printf '%s' "$line" | sed -n 's/.*"clientUserMessageId":"\([^"]*\)".*/\1/p')
    printf '{"jsonrpc":"2.0","id":%s,"result":{"turn":{"id":"turn-%s"}}}\n' "$id" "$turn"
    printf '{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"%s","turn":{"id":"turn-%s"}}}\n' "$thread" "$turn"
    printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"%s","turnId":"turn-%s","item":{"id":"user-%s","type":"userMessage","clientId":"%s","content":[{"type":"text","text":"echo"}]}}}\n' "$thread" "$turn" "$turn" "$client"
    continue
  fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/steer"'; then
    client=$(printf '%s' "$line" | sed -n 's/.*"clientUserMessageId":"\([^"]*\)".*/\1/p')
    printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
    printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"%s","turnId":"turn-%s","item":{"id":"steer-%s","type":"userMessage","clientId":"%s","content":[{"type":"text","text":"echo"}]}}}\n' "$thread" "$turn" "$id" "$client"
    steers=$((steers+1))
    if [ "$steers" -lt 2 ]; then continue; fi
    printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"%s","turnId":"turn-%s","item":{"id":"msg-%s","type":"agentMessage","text":"done"}}}\n' "$thread" "$turn" "$turn"
    printf '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"%s","turn":{"id":"turn-%s","status":"completed"}}}\n' "$thread" "$turn"
    continue
  fi
`)
}

// A first send's row lands before Claude starts its turn. Staging in that
// window is refused: the row is not a turn the provider ran, and Claude
// can still retire the send unrun, which deletes the row and returns its
// text to the composer. Once the provider runs a turn, staging takes.
func TestStagingWaitsForTheFirstTurnTheProviderRuns(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	id := f.caller.ID
	next, err := f.app.store.NextTurnIndex(id)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	row := store.Item{ID: "user:unrun", ThreadID: id, TurnIndex: next, Kind: "user_text", Role: "user", Status: "completed", Summary: "never ran", CreatedAt: now, UpdatedAt: now}
	if _, err := f.app.store.AppendItem(row); err != nil {
		t.Fatal(err)
	}
	f.app.triageRouter().RegisterPendingSendWithExpectation(id, row.ID, next, triage.PendingSendExpectation{ProviderItemID: "u-unrun"})
	if err := f.app.stageNextSession(t.Context(), id, differentWork); !errors.Is(err, errSwitchRefused) || !strings.Contains(err.Error(), "ran no turn") {
		t.Fatalf("staging while the first send's turn has not started = %v; want it refused", err)
	}
	for _, state := range []provider.CommandLifecycleState{provider.CommandQueued, provider.CommandCancelled} {
		meta, err := json.Marshal(provider.CommandLifecycleMeta{CommandUUID: "u-unrun", State: state})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.app.triageRouter().Handle(provider.ProviderEvent{Kind: provider.EventCommandLifecycle, ThreadID: id, ItemID: "u-unrun", Meta: meta, Timestamp: time.Now()}); err != nil {
			t.Fatalf("lifecycle %s: %v", state, err)
		}
	}
	waitfor.Until(t, "the unrun send to reach the composer", func() bool {
		draft, _, err := f.app.store.GetThreadDraft(id)
		return err == nil && draft.Content == "never ran"
	})
	if draft, _, err := f.app.store.GetThreadDraft(id); err != nil || !draft.NextSession.IsZero() {
		t.Fatalf("the restored draft = %+v, %v; want nothing staged", draft, err)
	}
	if _, found, err := f.app.store.GetThreadItem(id, row.ID); err != nil || found {
		t.Fatalf("the unrun row: found %v, %v; want it deleted by the restore", found, err)
	}

	f.send(t, "first")
	if err := f.app.stageNextSession(t.Context(), id, differentWork); err != nil {
		t.Fatalf("staging after the first turn ran: %v", err)
	}
}

// A staged send whose commit fails leaves the thread on its old session
// with the session still staged, and the messages that waited go on to
// that session, as after any switch whose commit failed.
func TestAStagedSendWhoseCommitFailsSendsTheQueueToTheOldSession(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	before, err := f.app.store.GetThread(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.queueWaiting(t)
	snapshot := f.stageDraft(t, "on sonnet", nextOnSonnet)
	execOnStore(t, f.dbPath, `CREATE TRIGGER refuse_session_close BEFORE INSERT ON thread_sessions BEGIN SELECT RAISE(ABORT, 'injected close failure'); END`)

	if _, err := f.sendDraft(snapshot, false); err == nil || !strings.Contains(err.Error(), "injected close failure") {
		t.Fatalf("send of the staged draft = %v; want the commit's failure", err)
	}
	var sent []string
	waitfor.Until(t, "the queue to reach the old session", func() bool {
		sent = f.claudeSent(t)
		rows, err := f.app.store.ListFlushQueueItems(f.caller.ID)
		return err == nil && len(rows) == 0 && !f.app.hasUndispatchedFlushItems(f.caller.ID) &&
			strings.Contains(strings.Join(sent, "\n"), "my earlier words")
	})
	requireInOrder(t, strings.Join(sent[1:], "\n"), "Fix the nil check.", "my earlier words")
	if strings.Contains(strings.Join(sent, "\n"), switchBlockOpening) {
		t.Fatalf("claude was written %q; want no opening, as no session started", sent)
	}
	if after, err := f.app.store.GetThread(f.caller.ID); err != nil || after.Provider != before.Provider || after.Model != before.Model {
		t.Fatalf("after the failed commit the thread runs %s %s, %v; want %s %s", after.Provider, after.Model, err, before.Provider, before.Model)
	}
	if draft, found := f.storedDraft(t); !found || draft.Content != "on sonnet" || draft.NextSession != nextOnSonnet {
		t.Fatalf("after the failed commit the draft = %+v, want the text with the session still staged", draft)
	}
	if f.hasUserRow(t, "on sonnet") {
		t.Fatal("the failed send wrote its row")
	}
}

// A staged send to Codex of a /review the provider would refuse is
// refused before the switch, with consent to end background work given:
// the refusal reads only the input and the staged provider, so the old
// session, the thread, and the staged session stay as they were.
func TestAStagedReviewCodexWouldRefuseIsRefusedBeforeTheSwitch(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	snapshot := f.stageDraft(t, "/review typo", differentWork)
	f.refusedSend(t, snapshot, true, "unknown review target")
}

// A thread whose first message failed to start shows that message's failed
// turn, so the person can stage a different session on it, and the staged
// send switches and sends: the message opens the session the switch
// started.
func TestAThreadWhoseFirstStartFailedSwitchesOnAStagedSend(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.app.setStartSessionFn(func(string) error { return errors.New("the provider would not start") })
	if _, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, "first", pageSendOptions(uuid.NewString())); err == nil {
		t.Fatal("the send whose start failed was accepted")
	}
	f.app.setStartSessionFn(nil)
	if turn, found, err := f.app.store.GetTurnByThreadIndex(f.caller.ID, 0); err != nil || !found || turn.CompletedAt == nil {
		t.Fatalf("the failed send's turn = %+v, found %v, %v; want it recorded and settled", turn, found, err)
	}
	snapshot := f.stageDraft(t, "on sonnet", nextOnSonnet)
	if _, err := f.sendDraft(snapshot, false); err != nil {
		t.Fatalf("send of the staged draft: %v", err)
	}
	if live, err := f.app.store.LiveSession(f.caller.ID); err != nil || live.Seq() != 1 {
		t.Fatalf("live session after the staged send %+v, %v; want the next", live, err)
	}
	waitfor.Until(t, "the message to open the session", func() bool {
		sent := f.claudeSent(t)
		return len(sent) == 1 && strings.HasPrefix(sent[0], appMessageOpening+switchBlockOpening) && strings.HasSuffix(sent[0], "on sonnet")
	})
}

// A staged send's repeated frame is answered from the message the first
// frame sent, and starts no second session. A second message with its own
// id carrying the same snapshot is refused: the first send's switch took
// the staged session, so the snapshot no longer names what the draft
// stages, and nothing switches again.
func TestAStagedSendSwitchesOnceForItsIdAndForItsSnapshot(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	snapshot := f.stageDraft(t, "on sonnet", nextOnSonnet)
	opts := pageSendOptions(uuid.NewString())
	opts.ConsumeDraft = &snapshot
	if _, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, snapshot.Content, opts); err != nil {
		t.Fatalf("send of the staged draft: %v", err)
	}
	if _, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, snapshot.Content, opts); err != nil {
		t.Fatalf("the repeated frame = %v; want the message the first frame sent", err)
	}
	other := pageSendOptions(uuid.NewString())
	other.ConsumeDraft = &snapshot
	if _, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, snapshot.Content, other); !errors.Is(err, store.ErrStagedSessionChanged) {
		t.Fatalf("a second message with the staged snapshot = %v; want the staged session refused", err)
	}
	if live, err := f.app.store.LiveSession(f.caller.ID); err != nil || live.Seq() != 1 {
		t.Fatalf("live session %+v, %v; want the one switch's", live, err)
	}
	waitfor.Until(t, "the message to be sent once", func() bool {
		sent := f.claudeSent(t)
		return len(sent) == 2 && strings.HasSuffix(sent[1], "on sonnet")
	})
	items, err := f.app.store.ListItems(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	rows := 0
	for _, item := range items {
		if item.Kind == "user_text" && item.Summary == "on sonnet" {
			rows++
		}
	}
	if rows != 1 {
		t.Fatalf("the message has %d rows, want 1", rows)
	}
}

// An assistant's message that opens the session a switch started, sent from
// the draft when that session's saved transcript is gone, fails as any send
// that finds the session gone, from either start site: after its row lands
// when nothing waits, and before, ahead of the queue, when messages wait.
// The client is told the handoff carries the text, and the text is in the
// successor's composer once, not in the past thread's as well. A person's
// message that waited goes there too, ahead of the opener, and leaves the
// past thread's queue.
func TestAnOpenerThatFindsTheAssistantsSessionGoneIsCarriedOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		waiting bool
	}{
		{"nothing waiting, its row first", false},
		{"messages waiting, ahead of them", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSwitchFixture(t)
			f.send(t, "first")
			testAssistant(t, f.app, f.caller.ID)
			f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
			if _, err := f.app.store.UpdateSessionRef(f.caller.ID, uuid.NewString()); err != nil {
				t.Fatal(err)
			}
			token := ""
			if tc.waiting {
				token = f.queueWaiting(t)
			}
			attStore, err := attachment.NewStore(attachment.Config{RootDir: filepath.Join(t.TempDir(), "attachments")}, f.app.store)
			if err != nil {
				t.Fatal(err)
			}
			f.app.attachments = attStore
			att := uploadTestAttachment(t, f.app, f.caller.ID, "note.txt", "text/plain", []byte("hello"))
			release := holdSessionLossHandOff(t, f.app, nil)
			if err := f.app.SaveDraft(context.Background(), f.caller.ID, "the opener", []string{att.ID}, nil, nil); err != nil {
				t.Fatal(err)
			}
			opts := pageSendOptions(uuid.NewString())
			opts.AttachmentIDs = []string{att.ID}
			opts.ConsumeDraft = &DraftSnapshot{Content: "the opener", AttachmentIDs: []string{att.ID}, TerminalChips: []TerminalChip{}}
			if _, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, "the opener", opts); !isSessionGone(err) {
				t.Fatalf("the opener's send = %v; want %s", err, transport.ErrCodeAssistantSessionGone)
			}
			if landed := f.hasUserRow(t, "the opener"); landed == tc.waiting {
				t.Fatalf("the opener's row landed = %v; want %v", landed, !tc.waiting)
			}
			requestSent := len(sentContaining(t, f.claudeLog, "Fix the nil check."))
			release()
			successor := awaitCurrentThread(t, f.app, f.caller.ID)
			waitUntil(t, 20*time.Second, func() bool { return strings.Count(draftContent(t, f.app, successor), "the opener") == 1 })
			if old := draftContent(t, f.app, f.caller.ID); strings.Contains(old, "the opener") {
				t.Fatalf("the past thread's composer = %q, want the opener only in the successor's", old)
			}
			moved, _, err := f.app.store.GetThreadDraft(successor)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			if err := json.Unmarshal([]byte(moved.Attachments), &ids); err != nil || len(ids) != 1 {
				t.Fatalf("the successor's attachments = %s %v; want the opener's one", moved.Attachments, err)
			}
			if got, found, err := f.app.store.GetAttachment(ids[0]); err != nil || !found || got.ThreadID != successor {
				t.Fatalf("the moved attachment = %+v %v %v; want one owned by %s", got, found, err, successor)
			}
			if !tc.waiting {
				return
			}
			// The person's message that waited goes with the opener, ahead of
			// it, as a failed start of the queue's own puts it back.
			if moved := draftContent(t, f.app, successor); strings.Count(moved, "my earlier words") != 1 || strings.Index(moved, "my earlier words") > strings.Index(moved, "the opener") {
				t.Fatalf("the successor's composer = %q; want the waiting message once, then the opener", moved)
			}
			// The other thread's request waits on the successor's queue, where
			// the handoff takes it.
			awaitQueuedOrSent(t, f.app, successor, threadRequestSendID(token), f.claudeLog, "Fix the nil check.", requestSent)
			for _, row := range durableQueueRows(t, f.app, f.caller.ID) {
				if row.Message == "my earlier words" {
					t.Fatalf("the past thread's queue still holds the person's message %+v", row)
				}
			}
		})
	}
}

// An opener ahead of the queue that finds the assistant's session gone while
// the app stops runs no handoff: the send fails as any start failure does,
// the draft keeps the text, and the queue waits for the retry.
func TestAnOpenerAheadOfTheQueueThatFindsTheSessionGoneWithNoHandOffKeepsTheQueue(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	testAssistant(t, f.app, f.caller.ID)
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	if _, err := f.app.store.UpdateSessionRef(f.caller.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	f.queueWaiting(t)
	f.app.stopAgentNoticeWork()
	if err := f.app.SaveDraft(context.Background(), f.caller.ID, "the opener", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, err := f.sendDraft(DraftSnapshot{Content: "the opener", AttachmentIDs: []string{}, TerminalChips: []TerminalChip{}}, false)
	if err == nil || isSessionGone(err) {
		t.Fatalf("the opener's send = %v; want a start failure that carries nothing", err)
	}
	if draft := draftContent(t, f.app, f.caller.ID); draft != "the opener" {
		t.Fatalf("the composer = %q; want the opener alone", draft)
	}
	f.requireWaiting(t)
}

// An app that dies while a staged send's session start is blocked, with
// messages waiting, leaves them to the boot's restore as any death does:
// the person's queued message goes back to the composer ahead of the
// staged send's text, which the draft kept with nothing staged; the app's
// message leaves the composer alone; and the queue holds nothing. A replay
// of the staged send's id is refused: the draft no longer stages the
// session its snapshot names.
func TestABootAfterAStagedSendDiedInItsStartRestoresWhatWaitedAheadOfItsText(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.queueWaiting(t)
	snapshot := f.stageDraft(t, "on sonnet", nextOnSonnet)
	entered := make(chan struct{})
	release := make(chan struct{})
	f.app.setStartSessionFn(func(string) error {
		close(entered)
		<-release
		return errors.New("the app died")
	})
	opts := pageSendOptions(uuid.NewString())
	opts.ConsumeDraft = &snapshot
	sent := make(chan error, 1)
	go func() {
		_, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, snapshot.Content, opts)
		sent <- err
	}()
	t.Cleanup(func() {
		close(release)
		<-sent
	})
	<-entered

	after := &switchFixture{requestFixture: f.restart(t)}
	if err := after.app.restoreComposersAtBoot(); err != nil {
		t.Fatal(err)
	}
	if draft, found := after.storedDraft(t); !found || draft.Content != "my earlier words\n\non sonnet" || !draft.NextSession.IsZero() {
		t.Fatalf("after the boot the draft = %+v, found %v; want the person's queued message, then the staged send's text, with nothing staged", draft, found)
	}
	if rows := durableQueueRows(t, after.app, f.caller.ID); len(rows) != 0 {
		t.Fatalf("after the boot the queue holds %+v, want nothing", rows)
	}
	if after.hasUserRow(t, "on sonnet") {
		t.Fatal("the staged send's row landed")
	}
	if _, err := after.app.SendMessageWithOptions(context.Background(), f.caller.ID, snapshot.Content, opts); !errors.Is(err, store.ErrStagedSessionChanged) {
		t.Fatalf("the staged send's replay after the boot = %v; want the staged session refused", err)
	}
}

// A person's message with review comments, sent ahead of the queue, whose
// start finds the assistant's session gone, goes back with the queue as the
// person wrote it: the successor's composer holds the waiting message, then
// the opener, once each and without the rendered comments, and the comments
// are drafts again.
func TestAnOpenerWithReviewCommentsThatFindsTheSessionGoneIsCarriedWithoutThem(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	testAssistant(t, f.app, f.caller.ID)
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	if _, err := f.app.store.UpdateSessionRef(f.caller.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	f.queueWaiting(t)
	comment, err := f.app.CreateDiffReviewComment(t.Context(), f.caller.ID, diffReviewPRInput("Rename the counter."))
	if err != nil {
		t.Fatal(err)
	}
	release := holdSessionLossHandOff(t, f.app, nil)
	if err := f.app.SaveDraft(context.Background(), f.caller.ID, "the opener", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	opts := pageSendOptions(uuid.NewString())
	opts.RevisionSourceDiffReview = &SourceDiffReview{ThreadID: f.caller.ID, Scope: comment.Scope, SourceKey: comment.SourceKey}
	opts.RevisionSourceDiffCommentIDs = []string{comment.ID}
	opts.ConsumeDraft = &DraftSnapshot{Content: "the opener", AttachmentIDs: []string{}, TerminalChips: []TerminalChip{}}
	if _, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, "the opener", opts); !isSessionGone(err) {
		t.Fatalf("the opener's send = %v; want %s", err, transport.ErrCodeAssistantSessionGone)
	}
	if f.hasUserRow(t, "the opener") {
		t.Fatal("the opener's row landed")
	}
	release()
	successor := awaitCurrentThread(t, f.app, f.caller.ID)
	waitUntil(t, 20*time.Second, func() bool { return strings.Contains(draftContent(t, f.app, successor), "the opener") })
	if moved := draftContent(t, f.app, successor); moved != "my earlier words\n\nthe opener" {
		t.Fatalf("the successor's composer = %q; want the waiting message, then the opener without its comments", moved)
	}
	if got, err := f.app.store.GetDiffReviewComment(store.ThreadReviewOwner(f.caller.ID), comment.ID); err != nil || got.Status != "draft" {
		t.Fatalf("the opener's comment = %+v (%v); want it a draft again", got, err)
	}
}
