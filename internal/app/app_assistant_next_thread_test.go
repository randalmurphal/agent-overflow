package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"

	"github.com/google/uuid"
)

// New Thread, Same Assistant opens a next thread on a new thread's
// defaults; the assistant stays where it is until the person's first send
// there, which carries the handoff block to the provider and shows only
// the person's text.
func TestTheFirstSendInTheNextThreadMovesTheAssistant(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	sent := f.mockClaudeRecordingEchoes(t, "on it")
	agent := f.assistantCaller(t)
	if _, err := f.app.UpdateThreadReasoningEffort(f.caller.ID, string(provider.EffortLow)); err != nil {
		t.Fatal(err)
	}
	defaults, err := f.app.GetThreadDefaults(CreateThreadOptions{Mode: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	loop := registerTestWake(t, f.app, store.AgentWake{ThreadID: f.caller.ID, Kind: store.AgentWakeLoop, Label: "board", Note: "check", IntervalSeconds: 3600, NextAt: time.Now().Add(time.Hour).UnixMilli()})

	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatalf("StartNextAssistantThread: %v", err)
	}
	if next.NextOfAgentID != agent.ID || next.AgentID != "" || next.ProjectID != "" || next.Title != f.caller.Title {
		t.Fatalf("next thread = next of %q agent %q project %q title %q", next.NextOfAgentID, next.AgentID, next.ProjectID, next.Title)
	}
	if next.Provider != defaults.Provider || next.Model != defaults.Model || next.ReasoningEffort != defaults.ReasoningEffort {
		t.Fatalf("next thread = %s %s %s, want the defaults %+v", next.Provider, next.Model, next.ReasoningEffort, defaults)
	}
	again, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil || again.ID != next.ID {
		t.Fatalf("a second click = %s %v, want %s", again.ID, err, next.ID)
	}
	if current, found, err := f.app.store.GetStandingAgent(f.caller.ID); err != nil || !found || current.ID != agent.ID {
		t.Fatalf("before the send the record = %+v %v %v", current, found, err)
	}
	if row, _, _ := f.app.store.GetAgentWake(loop.ID); row.ThreadID != f.caller.ID {
		t.Fatalf("before the send the loop is on %s", row.ThreadID)
	}
	if queued := queuedMessages(f.app, next.ID); len(queued) != 0 {
		t.Fatalf("the next thread was queued %q before the send", queued)
	}

	if _, err := f.app.UpdateThreadReasoningEffort(next.ID, string(provider.EffortHigh)); err != nil {
		t.Fatal(err)
	}
	const typed = "What is on the board today?"
	if _, err := f.app.SendMessageWithOptions(t.Context(), next.ID, typed, pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("first send: %v", err)
	}
	wire := awaitSent(t, sent, func(text string) bool { return strings.HasSuffix(text, typed) })
	block, ok := strings.CutPrefix(wire, appMessageOpening)
	block, closed := strings.CutSuffix(block, appMessageClosing+agentmeta.JoinSeparator+typed)
	if !ok || !closed || !strings.HasPrefix(block, `You are "`+f.caller.Title+`", a standing agent. The user replaced your previous thread `+f.caller.ID+` with this one`) || !strings.Contains(block, "1 loop or watch") {
		t.Fatalf("the provider was written:\n%s", wire)
	}
	if summary := awaitFirstUserText(t, f.app, next.ID); summary != typed {
		t.Fatalf("the row shows %q, want the person's text alone", summary)
	}

	moved, err := f.app.store.GetThread(next.ID)
	if err != nil {
		t.Fatal(err)
	}
	if moved.AgentID != agent.ID || moved.NextOfAgentID != "" || moved.ReasoningEffort != string(provider.EffortHigh) {
		t.Fatalf("after the send = agent %q next of %q effort %q", moved.AgentID, moved.NextOfAgentID, moved.ReasoningEffort)
	}
	if old, err := f.app.store.GetThread(f.caller.ID); err != nil || !old.Archived || old.PastAgentID != agent.ID {
		t.Fatalf("old row = %+v %v", old, err)
	}
	if row, _, _ := f.app.store.GetAgentWake(loop.ID); row.ThreadID != next.ID {
		t.Fatalf("after the send the loop is on %s", row.ThreadID)
	}
	// The row records the block apart from the text, so a rebuild from the
	// row sends what the provider had.
	var row store.Item
	if items, err := f.app.store.ListItems(next.ID); err != nil {
		t.Fatal(err)
	} else {
		for _, item := range items {
			if item.Kind == "user_text" {
				row = item
				break
			}
		}
	}
	if rebuilt, err := f.app.rowWireText(next.ID, row.Summary, row.Meta); err != nil || rebuilt != wire {
		t.Fatalf("rowWireText = %q, %v; want %q", rebuilt, err, wire)
	}
	// Only that message carries it: the next one goes as the person typed it.
	const later = "And tomorrow?"
	if _, err := f.app.SendMessageWithOptions(t.Context(), next.ID, later, pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("second send: %v", err)
	}
	if got := awaitSent(t, sent, func(text string) bool { return strings.HasSuffix(text, later) }); got != later {
		t.Fatalf("the second message reached the provider as:\n%s", got)
	}
	for _, text := range recordedUserTexts(t, sent) {
		if text != wire && strings.Contains(text, "a standing agent. The user replaced") {
			t.Fatalf("the block was also written on its own:\n%s", text)
		}
	}
}

// handOffWire is what the provider receives for typed when it carries the
// handoff: the block between the app's marks, then the person's text.
func handOffWire(t *testing.T, sent string, previous, typed string) string {
	t.Helper()
	wire := awaitSent(t, sent, func(text string) bool { return strings.HasSuffix(text, agentmeta.JoinSeparator+typed) })
	if !strings.HasPrefix(wire, appMessageOpening+`You are "`) || !strings.Contains(wire, "The user replaced your previous thread "+previous+" with this one") {
		t.Fatalf("the provider was written:\n%s", wire)
	}
	return wire
}

// A first send refused before it is admitted moves nothing: the assistant,
// its loops and its old thread stay where they were, and the person's next
// send moves it and carries the handoff.
func TestARefusedFirstSendMovesNothing(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	sent := f.mockClaudeRecording(t, "on it")
	agent := f.assistantCaller(t)
	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	refused := pageSendOptions(uuid.NewString())
	refused.AttachmentIDs = []string{"no-such-attachment"}
	if _, err := f.app.SendMessageWithOptions(t.Context(), next.ID, "hello", refused); err == nil {
		t.Fatal("a send naming a missing attachment was accepted")
	}
	if current, found, err := f.app.store.GetStandingAgent(f.caller.ID); err != nil || !found || current.ID != agent.ID {
		t.Fatalf("after the refused send the record = %+v %v %v, want it on the current thread", current, found, err)
	}
	if old, err := f.app.store.GetThread(f.caller.ID); err != nil || old.Archived {
		t.Fatalf("after the refused send the current thread = archived %v, %v", old.Archived, err)
	}
	if still, err := f.app.store.GetThread(next.ID); err != nil || still.NextOfAgentID != agent.ID {
		t.Fatalf("after the refused send the next thread = next of %q, %v", still.NextOfAgentID, err)
	}
	const again = "Second try."
	if _, err := f.app.SendMessageWithOptions(t.Context(), next.ID, again, pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("second send: %v", err)
	}
	wire := handOffWire(t, sent, f.caller.ID, again)
	for _, text := range recordedUserTexts(t, sent) {
		if text != wire {
			t.Fatalf("the provider was also written:\n%s", text)
		}
	}
}

// A first message the provider takes as a command goes as typed, as in any
// thread, and moves the assistant.
func TestACommandFirstGoesAsTyped(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	sent := f.mockClaudeRecording(t, "on it")
	agent := f.assistantCaller(t)
	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	const command = "/not-a-composer-command now"
	if _, err := f.app.SendMessageWithOptions(t.Context(), next.ID, command, pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("slash send: %v", err)
	}
	awaitSent(t, sent, func(text string) bool { return text == command })
	if current, found, err := f.app.store.GetStandingAgent(next.ID); err != nil || !found || current.ID != agent.ID {
		t.Fatalf("after the command the record = %+v %v %v, want it on the next thread", current, found, err)
	}
}

// A first message that only starts with a path is prose, and carries the
// block.
func TestAPathLedFirstMessageCarriesTheBlock(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	sent := f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/tmp/build.log explains the failure"
	if _, err := f.app.SendMessageWithOptions(t.Context(), next.ID, path, pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("path send: %v", err)
	}
	handOffWire(t, sent, f.caller.ID, path)
}

// Two first sends at once move the assistant once, and one message carries
// the handoff.
func TestTwoFirstSendsMoveTheAssistantOnce(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	sent := f.mockClaudeRecording(t, "on it")
	agent := f.assistantCaller(t)
	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	texts := []string{"From the laptop.", "From the phone."}
	errs := make(chan error, len(texts))
	for _, text := range texts {
		go func() {
			_, err := f.app.SendMessageWithOptions(t.Context(), next.ID, text, pageSendOptions(uuid.NewString()))
			errs <- err
		}()
	}
	for range texts {
		if err := <-errs; err != nil {
			t.Fatalf("a first send = %v", err)
		}
	}
	if current, found, err := f.app.store.GetStandingAgent(next.ID); err != nil || !found || current.ID != agent.ID {
		t.Fatalf("the record = %+v %v %v, want it on the next thread", current, found, err)
	}
	waitUntil(t, 20*time.Second, func() bool {
		joined := strings.Join(recordedUserTexts(t, sent), "\n")
		return strings.Contains(joined, texts[0]) && strings.Contains(joined, texts[1])
	})
	carried := 0
	for _, text := range recordedUserTexts(t, sent) {
		carried += strings.Count(text, "a standing agent. The user replaced")
	}
	if carried != 1 {
		t.Fatalf("the handoff was carried %d times:\n%s", carried, strings.Join(recordedUserTexts(t, sent), "\n----\n"))
	}
}

// New Thread, Same Assistant opens the next thread the person archived
// again, with its composer as they left it.
func TestAnArchivedNextThreadOpensAgain(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.SaveDraft(t.Context(), next.ID, "Archived note", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.app.store.ArchiveThread(next.ID); err != nil {
		t.Fatal(err)
	}
	again, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil || again.ID != next.ID || again.Archived {
		t.Fatalf("the click after the archive = %s archived %v, %v; want %s open", again.ID, again.Archived, err, next.ID)
	}
	if draft, _, err := f.app.store.GetThreadDraft(next.ID); err != nil || draft.Content != "Archived note" {
		t.Fatalf("its draft = %q %v", draft.Content, err)
	}
}

// What the app writes for an assistant's next thread goes to its current
// thread: an outside send starts nothing there before the person's first
// message.
func TestAnOutsideSendToTheNextThreadGoesToTheCurrentThread(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	sent := f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, live := f.app.sessionManager().get(f.caller.ID); live {
		t.Fatal("the current thread has a session before the send; the test proves nothing")
	}
	if _, err := f.app.SendExternalThreadMessage(t.Context(), next.ID, "From a script."); err != nil {
		t.Fatalf("SendExternalThreadMessage: %v", err)
	}
	awaitSent(t, sent, func(text string) bool { return strings.Contains(text, "From a script.") })
	f.app.waitAgentNoticeWork()
	if _, live := f.app.sessionManager().get(f.caller.ID); !live {
		t.Fatal("the outside send started no session on the current thread")
	}
	items, err := f.app.store.ListItems(next.ID)
	if err != nil || len(items) != 0 {
		t.Fatalf("the next thread holds %d rows, %v", len(items), err)
	}
	if _, ok := f.app.sessionManager().get(next.ID); ok {
		t.Fatal("the next thread has a session before the person's first message")
	}
}

// An outside send to a next thread is checked on the thread that runs it:
// a device that may operate threads but not run them on their own cannot
// reach a full-access current thread by naming its supervised next thread.
func TestAnOutsideSendIsCheckedOnTheThreadThatRunsIt(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.UpdateThreadRuntimeMode(t.Context(), next.ID, string(provider.RuntimeApprovalRequired)); err != nil {
		t.Fatal(err)
	}
	if current, err := f.app.store.GetThread(f.caller.ID); err != nil || current.RuntimeMode != string(provider.RuntimeFullAccess) {
		t.Fatalf("the current thread runs %q, %v; the test needs it full access", current.RuntimeMode, err)
	}
	if err := f.app.initIdentity("backend-under-test"); err != nil {
		t.Fatal(err)
	}
	session := pairSessionWithScopes(t, f.app, "outside-operator", []identity.Scope{identity.ScopeThreadsRead, identity.ScopeThreadsOperate})
	_, err = f.app.SendExternalThreadMessage(callFrom(session.ID, false), next.ID, "From a script.")
	wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	if queued := queuedMessages(f.app, f.caller.ID); len(queued) != 0 {
		t.Fatalf("the current thread was queued %q", queued)
	}
}

// The first send moves the assistant only for a caller allowed to run it:
// a device that may operate threads but not run them on their own is
// refused, as New Thread, Same Assistant itself is.
func TestTheFirstSendNeedsAutonomyToMoveTheAssistant(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.UpdateThreadRuntimeMode(t.Context(), next.ID, string(provider.RuntimeApprovalRequired)); err != nil {
		t.Fatal(err)
	}
	if err := f.app.initIdentity("backend-under-test"); err != nil {
		t.Fatal(err)
	}
	session := pairSessionWithScopes(t, f.app, "next-thread-operator", []identity.Scope{identity.ScopeThreadsRead, identity.ScopeThreadsOperate})
	_, err = f.app.SendMessageWithOptions(callFrom(session.ID, false), next.ID, "hello", pageSendOptions(uuid.NewString()))
	wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	if current, found, err := f.app.store.GetStandingAgent(f.caller.ID); err != nil || !found || current.ThreadID != f.caller.ID {
		t.Fatalf("after the refused send the record = %+v %v %v", current, found, err)
	}
}

// An archived assistant opens no next thread, whether or not it has one.
func TestAnArchivedAssistantOpensNoNextThread(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	if _, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.app.store.ArchiveThread(f.caller.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID); !errors.Is(err, store.ErrAssistantArchived) {
		t.Fatalf("StartNextAssistantThread of an archived assistant = %v", err)
	}
}

// The composer move after the first send waits for a save of the next
// thread's composer and keeps it: the person can type there already.
func TestTheComposerMoveKeepsASaveOfTheNextThread(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.SaveDraft(t.Context(), f.caller.ID, "left behind", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	handOff, err := f.app.handOffToNextThread(t.Context(), next.ID)
	if err != nil || handOff == nil {
		t.Fatalf("handOffToNextThread = %v %v", handOff, err)
	}
	unlock, err := f.app.threadApplication().LockMutable(t.Context(), next.ID)
	if err != nil {
		t.Fatal(err)
	}
	moved := make(chan struct{})
	go func() {
		f.app.finishNextThreadHandOff(handOff)
		close(moved)
	}()
	select {
	case <-moved:
		t.Fatal("the composer moved while a save of the next thread held its lock")
	case <-time.After(50 * time.Millisecond):
	}
	if _, err := f.app.store.UpsertThreadDraft(store.ThreadDraft{ThreadID: next.ID, Content: "typed meanwhile", Attachments: "[]"}); err != nil {
		t.Fatal(err)
	}
	unlock()
	<-moved
	draft, _, err := f.app.store.GetThreadDraft(next.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(draft.Content, "typed meanwhile") || !strings.Contains(draft.Content, "left behind") {
		t.Fatalf("the next thread's draft = %q, want both texts", draft.Content)
	}
}

// Deleting the assistant deletes its next thread; deleting the next thread
// alone leaves the assistant where it is, and the next click opens another.
func TestTheNextThreadGoesWithItsAssistant(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	first, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.DeleteThread(first.ID); err != nil {
		t.Fatalf("delete the next thread: %v", err)
	}
	if _, found, err := f.app.store.GetStandingAgent(f.caller.ID); err != nil || !found {
		t.Fatalf("the assistant after its next thread's delete = %v %v", found, err)
	}
	second, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil || second.ID == first.ID {
		t.Fatalf("the click after the delete = %s %v", second.ID, err)
	}
	if dependents, err := f.app.GetDeleteDependents([]string{f.caller.ID}); err != nil || !dependents.NextThread {
		t.Fatalf("the assistant's delete confirmation reads %+v, %v; want it to name the new thread", dependents, err)
	}
	if dependents, err := f.app.GetDeleteDependents([]string{second.ID}); err != nil || dependents.NextThread {
		t.Fatalf("the next thread's own delete confirmation reads %+v, %v", dependents, err)
	}
	if _, err := f.app.DeleteThread(f.caller.ID); err != nil {
		t.Fatalf("delete the assistant: %v", err)
	}
	if _, err := f.app.store.GetThread(second.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the next thread after the assistant's delete = %v", err)
	}
}

// New Assistant starts its thread on the provider, model and effort the
// dialog chose.
func TestCreateAssistantStartsOnTheChosenModel(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "ready")
	thread, err := f.app.CreateAssistant(t.Context(), CreateAssistantOptions{
		ProjectIDs: []string{f.caller.ProjectID}, Name: "Ops",
		Provider: string(provider.Claude), Model: "claude-sonnet-4-6", ReasoningEffort: string(provider.EffortLow),
	})
	if err != nil {
		t.Fatalf("CreateAssistant: %v", err)
	}
	if thread.Provider != string(provider.Claude) || thread.Model != "claude-sonnet-4-6" || thread.ReasoningEffort != string(provider.EffortLow) {
		t.Fatalf("thread = %s %s %s", thread.Provider, thread.Model, thread.ReasoningEffort)
	}
}

// recordedUserTexts is every user message text the provider was written.
func recordedUserTexts(t *testing.T, stdinLog string) []string {
	t.Helper()
	var out []string
	for _, envelope := range recordedUserEnvelopes(t, stdinLog) {
		text, _ := envelopeText(t, envelope)
		out = append(out, text)
	}
	return out
}

// A first send the account check refuses, a Codex login from outside the
// app that names no saved account, moves nothing.
func TestAFirstSendTheAccountRefusesMovesNothing(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "on it")
	agent := f.assistantCaller(t)
	next, err := f.app.StartNextAssistantThread(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := f.app.GetThreadDefaults(CreateThreadOptions{Mode: "chat", Provider: string(provider.Codex)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.UpdateThreadModelSelection(t.Context(), next.ID, defaults.Provider, defaults.Model); err != nil {
		t.Fatalf("pick Codex: %v", err)
	}

	codexLogin := func(token string) []byte {
		return []byte(`{"tokens":{"access_token":"` + token + `","refresh_token":"rt-` + token + `"}}`)
	}
	accounts, err := provideraccounts.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	credentials := newTestProviderCredentials(t, t.TempDir())
	saved := provideraccounts.Account{ID: "first", Provider: string(provider.Codex), Email: "first@example.com", OrgID: "ws-1"}
	if err := credentials.WriteAccountCredential(saved.Provider, saved.ID, codexLogin("first")); err != nil {
		t.Fatal(err)
	}
	if _, err := accounts.UpsertAndActivate(saved); err != nil {
		t.Fatal(err)
	}
	if err := credentials.WriteNativeCredentialForTest(saved.Provider, codexLogin("first")); err != nil {
		t.Fatal(err)
	}
	attachProviderAccountStoresForTest(t, f.app, accounts, credentials)
	f.app.providerAccounts.BlessCredentialForTest(saved.Provider, codexLogin("first"))
	if err := credentials.WriteNativeCredentialForTest(saved.Provider, codexLogin("outside")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.settings.Update(map[string]any{"codexBinaryPath": writeCodexAccountReadProbeBinary(t, `{"type":"chatgpt","planType":"pro"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := f.app.providerAccounts.ReconcileExternalProviderAccount(saved.Provider); err != nil {
		t.Fatalf("reconcile = %v, want the login left unattributed quietly", err)
	}

	_, err = f.app.SendMessageWithOptions(t.Context(), next.ID, "hello", pageSendOptions(uuid.NewString()))
	if code, _, _ := errorsx.PublicDetails(err); code != "account_login_unresolved" {
		t.Fatalf("first send = %v (code %q), want the unresolved login refused", err, code)
	}
	if current, found, err := f.app.store.GetStandingAgent(f.caller.ID); err != nil || !found || current.ID != agent.ID {
		t.Fatalf("after the refused send the record = %+v %v %v, want it on the current thread", current, found, err)
	}
	if old, err := f.app.store.GetThread(f.caller.ID); err != nil || old.Archived {
		t.Fatalf("after the refused send the current thread = archived %v, %v", old.Archived, err)
	}
}
