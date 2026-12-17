package triage

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// persistUserRowAt writes a user row into turn as a send does before the
// turn it opens starts.
func persistUserRowAt(t *testing.T, r *Router, threadID, id string, turn int) {
	t.Helper()
	now := time.Now().UnixMilli()
	if err := r.PersistItem(store.Item{
		ID: id, ThreadID: threadID, TurnIndex: turn, Kind: "user_text", Role: "user",
		Status: "completed", Summary: "hello", CreatedAt: now, UpdatedAt: now,
	}, nil); err != nil {
		t.Fatalf("persist user row %s: %v", id, err)
	}
}

func storedRow(t *testing.T, st *store.Store, threadID, id string) store.Item {
	t.Helper()
	for _, row := range mustListItems(t, st, threadID) {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("row %s not stored", id)
	return store.Item{}
}

// lastUpsertOf is the last item upsert the client was sent for id.
func lastUpsertOf(emissions *emissionLog, id string) (store.Item, bool) {
	var last store.Item
	found := false
	for _, event := range filterItemStreamEvents(emissions.snapshot()) {
		if event.Action == itemStreamActionUpsert && event.Item != nil && event.Item.ID == id {
			last, found = *event.Item, true
		}
	}
	return last, found
}

func startTurnOf(t *testing.T, r *Router, threadID, token string, turn int) {
	t.Helper()
	if err := r.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: threadID, SessionToken: token,
		TurnIndex: turn, Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("turn start %d: %v", turn, err)
	}
}

// A turn a posts session opens enters posts mode at its start, and the row
// a send persisted into it before it started is marked in the same step,
// in the store and in an upsert the client receives. A turn of a session
// that was not admitted marks nothing, its user row included.
func TestAPostsTurnMarksTheRowsItHeldWhenItStarted(t *testing.T) {
	r, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")

	r.MarkThreadActive("t1", "plain")
	persistUserRowAt(t, r, "t1", "user-plain", 1)
	startTurnOf(t, r, "t1", "plain", 1)
	if storedRow(t, st, "t1", "user-plain").Posts == store.PostsTurn {
		t.Fatal("a session that was not admitted marked its turn's user row")
	}
	if r.isPostsTurn("t1", 1) {
		t.Fatal("a session that was not admitted put its turn in posts mode")
	}

	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	persistUserRowAt(t, r, "t1", "user-posts", 2)
	if storedRow(t, st, "t1", "user-posts").Posts == store.PostsTurn {
		t.Fatal("the row was marked before its turn started")
	}
	startTurnOf(t, r, "t1", "posts", 2)
	if !r.isPostsTurn("t1", 2) {
		t.Fatal("the posts session's turn is not in posts mode")
	}
	if storedRow(t, st, "t1", "user-posts").Posts != store.PostsTurn {
		t.Fatal("the row the turn held when it started is not marked")
	}
	if upsert, ok := lastUpsertOf(emissions, "user-posts"); !ok || upsert.Posts != store.PostsTurn {
		t.Fatalf("the client's last copy of the row is not marked: %+v (sent %v)", upsert, ok)
	}
	if storedRow(t, st, "t1", "user-plain").Posts == store.PostsTurn {
		t.Fatal("the posts session marked a row of the earlier session's turn")
	}

	// The admission goes with the process: a replacement starts unadmitted.
	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	startTurnOf(t, r, "t1", "posts", 5)
	endTurnOf(t, r, "t1", "posts", &provider.SoftRoundCloseMeta{StopReason: "end_turn"})
	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("reminded a posts turn that had ended")
	}

	startTurnOf(t, r, "t1", "posts", 6)
	r.MarkThreadActive("t1", "next")
	persistUserRowAt(t, r, "t1", "user-next", 3)
	startTurnOf(t, r, "t1", "next", 3)
	if r.isPostsTurn("t1", 3) || storedRow(t, st, "t1", "user-next").Posts == store.PostsTurn {
		t.Fatal("a replacement session inherited the posts admission")
	}
}

// A retired session's admission records nothing: the thread's current
// session stays unadmitted.
func TestARetiredSessionIsNotAdmitted(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "old")
	r.MarkThreadActive("t1", "current")
	r.AdmitPostsSession("t1", "old")
	persistUserRowAt(t, r, "t1", "user", 1)
	startTurnOf(t, r, "t1", "current", 1)
	if r.isPostsTurn("t1", 1) || storedRow(t, st, "t1", "user").Posts == store.PostsTurn {
		t.Fatal("a retired session's admission put the current session's turn in posts mode")
	}
}

// A queued message's echo opens its turn when no turn start did. The row
// confirmation placed into that turn before it opened is marked by the
// opening, and the turn's mode is known to every write after it.
func TestAQueuedEchoTurnOfAPostsSessionMarksItsPlacedRow(t *testing.T) {
	r, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	persistUserRowAt(t, r, "t1", "queued", 1)

	r.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "posts")

	if !r.isPostsTurn("t1", 1) {
		t.Fatal("the queued echo's turn is not in posts mode")
	}
	if storedRow(t, st, "t1", "queued").Posts != store.PostsTurn {
		t.Fatal("the row placed before the queued echo's turn opened is not marked")
	}
	if upsert, ok := lastUpsertOf(emissions, "queued"); !ok || upsert.Posts != store.PostsTurn {
		t.Fatalf("the client's last copy of the placed row is not marked: %+v (sent %v)", upsert, ok)
	}
}

// A queued message whose row is deferred to its echo is committed into its
// own fresh turn before that turn opens (persistDeferredUserText), so its
// confirmation write takes the turn's value from before the turn had a
// mode. The opening raises it, in the store and on the client.
func TestAQueuedEchoCommittedBeforeItsPostsTurnOpensStandsInIt(t *testing.T) {
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	router.MarkThreadActive("t1", "posts")
	router.AdmitPostsSession("t1", "posts")
	startTurnOf(t, router, "t1", "posts", 0)
	now := time.Now().UnixMilli()
	queued := store.Item{
		ID: "user:1:flush:0", ThreadID: "t1", TurnIndex: 1, Kind: "user_text", Role: "user",
		Status: "completed", Summary: "queued", CreatedAt: now, UpdatedAt: now,
	}
	router.RegisterPendingFlushSendWithExpectation("t1", "queue:1", queued, now, PendingSendExpectation{})

	if err := router.Handle(provider.ProviderEvent{Kind: provider.EventUserText, ThreadID: "t1", SessionToken: "posts", Content: "queued",
		Meta: json.RawMessage(`{"provider_item_id":"echo-queued"}`), Timestamp: time.Now()}); err != nil {
		t.Fatalf("echo: %v", err)
	}
	if open, ok := router.openTurnIndex("t1"); !ok || open != 1 {
		t.Fatalf("open turn = %d/%v, want the queued message's turn 1", open, ok)
	}
	if got := storedRow(t, st, "t1", queued.ID).Posts; got != store.PostsTurn {
		t.Fatalf("the queued row's posts = %d, want %d", got, store.PostsTurn)
	}
	if upsert, ok := lastUpsertOf(emissions, queued.ID); !ok || upsert.Posts != store.PostsTurn {
		t.Fatalf("the client's last copy of the queued row: %+v (sent %v)", upsert, ok)
	}
}

// A direct send drained into a running turn opens its own turn at its
// consumption. When its row already carries the echo's ids, the
// consumption writes nothing, so the opening alone raises the row the
// sender wrote before it.
func TestADirectSendDrainedIntoAPostsTurnStandsInItsOwnTurn(t *testing.T) {
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	router.MarkThreadActive("t1", "posts")
	router.AdmitPostsSession("t1", "posts")
	startTurnOf(t, router, "t1", "posts", 0)
	now := time.Now().UnixMilli()
	if err := router.PersistItem(store.Item{
		ID: "user:1", ThreadID: "t1", TurnIndex: 1, Kind: "user_text", Role: "user", Status: "completed",
		Summary: "sent", Meta: `{"sendId":"send-direct","provider_item_id":"echo-direct"}`, CreatedAt: now, UpdatedAt: now,
	}, nil); err != nil {
		t.Fatalf("persist send row: %v", err)
	}
	router.RegisterPendingSendWithExpectation("t1", "user:1", 1, PendingSendExpectation{ProviderItemID: "echo-direct"})
	router.noteSendStarted("t1", "posts", "echo-direct")
	if storedRow(t, st, "t1", "user:1").Posts != store.PostsNone {
		t.Fatal("the direct send's row stood in a turn that had not opened")
	}

	if err := router.Handle(provider.ProviderEvent{Kind: provider.EventUserText, ThreadID: "t1", SessionToken: "posts", Content: "sent",
		Meta: json.RawMessage(`{"provider_item_id":"echo-direct"}`), Timestamp: time.Now()}); err != nil {
		t.Fatalf("echo: %v", err)
	}
	if open, ok := router.openTurnIndex("t1"); !ok || open != 1 {
		t.Fatalf("open turn = %d/%v, want the send's own turn 1", open, ok)
	}
	if got := storedRow(t, st, "t1", "user:1").Posts; got != store.PostsTurn {
		t.Fatalf("the direct send's row posts = %d, want %d", got, store.PostsTurn)
	}
	if upsert, ok := lastUpsertOf(emissions, "user:1"); !ok || upsert.Posts != store.PostsTurn {
		t.Fatalf("the client's last copy of the row: %+v (sent %v)", upsert, ok)
	}
}

func endTurnOf(t *testing.T, r *Router, threadID, token string, meta provider.TurnCompleteMeta) {
	t.Helper()
	if err := r.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnComplete, ThreadID: threadID, SessionToken: token,
		TurnComplete: meta, Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("turn complete: %v", err)
	}
}

// A live conversation cut forgets the posts turns it deleted: the next
// turn reuses the cut turn's index and is reminded, though the person
// stopped the turn that held the index before. A turn before the cut keeps
// its state.
func TestALiveCutForgetsThePostsTurnsItDeleted(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")

	startTurnOf(t, r, "t1", "posts", 1)
	if !r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("turn 1 was not reminded")
	}
	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	startTurnOf(t, r, "t1", "posts", 2)
	r.MarkPostsTurnStopped("t1", 2)
	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "interrupted", Aborted: true})

	r.ForgetCutHistory("t1", 2)
	startTurnOf(t, r, "t1", "posts", 2)
	if !r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("the turn that reused the cut turn's index inherited its Stop")
	}
	r.mu.Lock()
	kept := r.state("t1").postsTurns[1]
	r.mu.Unlock()
	if kept == nil || kept.reminders != 1 {
		t.Fatalf("the turn before the cut = %+v, want its reminder kept", kept)
	}
}

// The turn-end check reminds a posts turn once: the open turn, or the one
// a soft round close settled ahead of its result. It lets every other end
// go: a turn of a session that is not a posts session, a retired
// session's, a second end of a reminded turn, a stopped turn, and an end
// with no posts turn ending.
func TestDecideTurnEndRemindsAPostsTurnOnce(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	r.MarkThreadActive("t1", "plain")
	startTurnOf(t, r, "t1", "plain", 1)
	if r.DecideTurnEnd("t1", "plain", nil, NoPause) {
		t.Fatal("reminded a turn of a session that is not a posts session")
	}
	endTurnOf(t, r, "t1", "plain", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})

	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("reminded with no turn open")
	}
	startTurnOf(t, r, "t1", "posts", 2)
	if r.DecideTurnEnd("t1", "plain", nil, NoPause) {
		t.Fatal("reminded for a retired session")
	}
	if !r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("the posts turn was not reminded")
	}
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("the posts turn was reminded twice")
	}
	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("reminded after the turn ended")
	}

	startTurnOf(t, r, "t1", "posts", 3)
	endTurnOf(t, r, "t1", "posts", &provider.SoftRoundCloseMeta{StopReason: "end_turn"})
	if !r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("the turn a soft round close settled was not reminded")
	}
	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})

	startTurnOf(t, r, "t1", "posts", 4)
	r.MarkPostsTurnStopped("t1", 4)
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("reminded a stopped turn")
	}

	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	startTurnOf(t, r, "t1", "posts", 5)
	endTurnOf(t, r, "t1", "posts", &provider.SoftRoundCloseMeta{StopReason: "end_turn"})
	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("reminded a posts turn that had ended")
	}

	startTurnOf(t, r, "t1", "posts", 6)
	r.MarkThreadActive("t1", "next")
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("reminded for a session another replaced")
	}
}

// A main agent's end that pauses to wait on background agents lets the
// turn end without spending its one reminder, so the end that follows
// the agents is reminded once and a later end is not; a pause after the
// reminder earns no second one. A pause that ends the invocation
// (Claude) counts as its check, so its end warns of no missing check and
// is not flagged. A child's or a retired session's check neither sets
// nor clears the pause, and a new invocation clears it.
func TestAPauseForBackgroundAgentsKeepsTheReminder(t *testing.T) {
	for _, pause := range []TurnEndPause{PauseEndsTurn, PauseInPrompt} {
		r, st, _ := newTestRouter(t)
		createTestThread(t, st, "t1")
		r.MarkThreadActive("t1", "posts")
		r.AdmitPostsSession("t1", "posts")
		startTurnOf(t, r, "t1", "posts", 0)
		for i, step := range []struct {
			pause  TurnEndPause
			remind bool
		}{
			{pause: pause},
			{pause: pause},
			{remind: true},
			{},
			{pause: pause},
			{},
		} {
			if got := r.DecideTurnEnd("t1", "posts", nil, step.pause); got != step.remind {
				t.Fatalf("pause %d: check %d (pause %d) reminded %v, want %v", pause, i, step.pause, got, step.remind)
			}
		}
	}

	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	child := &provider.ToolCaller{Conversation: "child", Parent: "root"}
	startTurnOf(t, r, "t1", "posts", 1)
	if r.DecideTurnEnd("t1", "posts", nil, PauseEndsTurn) {
		t.Fatal("a pause was reminded")
	}
	if r.DecideTurnEnd("t1", "posts", child, NoPause) || !postsTurnWaiting(r, "t1", 1) {
		t.Fatal("a child's end cleared the pause")
	}
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 0 {
		t.Fatalf("warnings = %d after a paused end", n)
	}
	if attention := attentionOf(t, st); attention != nil {
		t.Fatalf("a paused end was flagged: %+v", attention)
	}

	startTurnOf(t, r, "t1", "posts", 1)
	if postsTurnWaiting(r, "t1", 1) {
		t.Fatal("a new invocation kept the pause")
	}
	r.DecideTurnEnd("t1", "posts", child, PauseEndsTurn)
	if postsTurnWaiting(r, "t1", 1) {
		t.Fatal("a child's paused end set the pause")
	}
	r.MarkThreadActive("t1", "next")
	r.DecideTurnEnd("t1", "posts", nil, PauseEndsTurn)
	if postsTurnWaiting(r, "t1", 1) {
		t.Fatal("a retired session's paused end set the pause")
	}
}

// A pause inside the open prompt (agy) records nothing: when the end
// after the wake brings no check, the turn's end warns that the check did
// not arrive and flags the unposted turn, as it would with no pause.
func TestAPauseInsideThePromptIsNotTheTurnsCheck(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	startTurnOf(t, r, "t1", "posts", 0)
	if r.DecideTurnEnd("t1", "posts", nil, PauseInPrompt) || postsTurnWaiting(r, "t1", 0) {
		t.Fatal("a pause inside the prompt was reminded or recorded")
	}
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 1 {
		t.Fatalf("warnings = %d, want the missing-check warning", n)
	}
	if attention := attentionOf(t, st); attention == nil || attention.Reason != UnpostedTurnReason {
		t.Fatalf("attention %+v, want the unposted flag", attention)
	}
}

// postsTurnWaiting reports whether turnIndex's main agent paused for
// background agents at its latest check.
func postsTurnWaiting(r *Router, threadID string, turnIndex int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	return st != nil && st.postsTurns[turnIndex] != nil && st.postsTurns[turnIndex].waiting
}

// turnEndCheckWarnings are the thread's warnings that a session runs
// without its turn-end check.
func turnEndCheckWarnings(t *testing.T, st *store.Store, threadID string) []store.Item {
	t.Helper()
	var warnings []store.Item
	for _, row := range mustListItems(t, st, threadID) {
		if row.Kind == "notification" && row.ToolName == store.TurnEndCheckNotificationKind {
			warnings = append(warnings, row)
		}
	}
	return warnings
}

func ordinaryEnd() *provider.WireTurnCompleteMeta {
	return &provider.WireTurnCompleteMeta{StopReason: "end_turn", OrdinaryModelEnd: true}
}

// A posts turn the provider ended ordinarily without the turn-end check
// reaching the router warns, once per session registration: a later missed
// turn of the same session adds nothing, a new registration warns again.
// The warning names no cause, and its row is a top-level notification of
// the turn that missed the check. The same end flags the unposted turn: the
// warning says so, and the two come together.
func TestAPostsTurnEndedWithoutItsCheckWarnsOncePerRegistration(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")

	startTurnOf(t, r, "t1", "posts", 1)
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	warnings := turnEndCheckWarnings(t, st, "t1")
	attention := attentionOf(t, st)
	if flagged := attention != nil && attention.Reason == UnpostedTurnReason; len(warnings) != 1 || !flagged {
		t.Fatalf("warnings = %d, attention %+v; want the warning and the flag together", len(warnings), attention)
	}
	want := "Agent Overflow did not receive the turn-end check in this session, so the assistant is not reminded to post. Turns that end without a post are flagged."
	if w := warnings[0]; w.Summary != want || w.TurnIndex != 1 || w.ParentID != "" {
		t.Fatalf("warning = %+v", w)
	}

	startTurnOf(t, r, "t1", "posts", 2)
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 1 {
		t.Fatalf("warnings after a second missed turn = %d, want 1", n)
	}

	r.MarkThreadActive("t1", "next")
	r.AdmitPostsSession("t1", "next")
	startTurnOf(t, r, "t1", "next", 3)
	endTurnOf(t, r, "t1", "next", ordinaryEnd())
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 2 {
		t.Fatalf("warnings after the next registration missed = %d, want 2", n)
	}
}

// A turn whose check reached the router does not warn, and neither does a
// turn a queued echo opens later in the same invocation: here the check
// kept the turn going, and the model then took a queued message. The next
// turn start begins a new invocation, which must be checked again.
func TestAPostsTurnWhoseCheckArrivedDoesNotWarn(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")

	startTurnOf(t, r, "t1", "posts", 0)
	r.DecideTurnEnd("t1", "posts", nil, NoPause)
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())

	startTurnOf(t, r, "t1", "posts", 1)
	if !r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("the check did not keep the turn going")
	}
	now := time.Now().UnixMilli()
	queued := store.Item{
		ID: "user:2:flush:0", ThreadID: "t1", TurnIndex: 2, Kind: "user_text", Role: "user",
		Status: "completed", Summary: "queued", CreatedAt: now, UpdatedAt: now,
	}
	r.RegisterPendingFlushSendWithExpectation("t1", "queue:2", queued, now, PendingSendExpectation{})
	if err := r.Handle(provider.ProviderEvent{Kind: provider.EventUserText, ThreadID: "t1", SessionToken: "posts", Content: "queued",
		Meta: json.RawMessage(`{"provider_item_id":"echo-queued"}`), Timestamp: time.Now()}); err != nil {
		t.Fatalf("echo: %v", err)
	}
	if open, ok := r.openTurnIndex("t1"); !ok || open != 2 {
		t.Fatalf("open turn = %d/%v, want the queued echo's turn 2", open, ok)
	}
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 0 {
		t.Fatalf("warnings = %d for turns whose check arrived", n)
	}

	startTurnOf(t, r, "t1", "posts", 3)
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 1 {
		t.Fatalf("warnings = %d after a new invocation missed its check, want 1", n)
	}
}

// A check that arrives when no posts turn is ending is not the session's
// check: a turn a queued echo opens after it still warns when its own end
// comes without one.
func TestACheckPlacedOnNoTurnDoesNotCount(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	startTurnOf(t, r, "t1", "posts", 1)
	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) || turnEndChecked(r, "t1") {
		t.Fatal("a check with no turn ending counted")
	}
	now := time.Now().UnixMilli()
	queued := store.Item{
		ID: "user:2:flush:0", ThreadID: "t1", TurnIndex: 2, Kind: "user_text", Role: "user",
		Status: "completed", Summary: "queued", CreatedAt: now, UpdatedAt: now,
	}
	r.RegisterPendingFlushSendWithExpectation("t1", "queue:2", queued, now, PendingSendExpectation{})
	if err := r.Handle(provider.ProviderEvent{Kind: provider.EventUserText, ThreadID: "t1", SessionToken: "posts", Content: "queued",
		Meta: json.RawMessage(`{"provider_item_id":"echo-queued"}`), Timestamp: time.Now()}); err != nil {
		t.Fatalf("echo: %v", err)
	}
	if open, ok := r.openTurnIndex("t1"); !ok || open != 2 {
		t.Fatalf("open turn = %d/%v, want the queued echo's turn 2", open, ok)
	}
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 1 {
		t.Fatalf("warnings = %d, want 1", n)
	}
}

// Only the provider's last ordinary end of a posts turn can warn: not an
// end that is not ordinary, not a soft round close (Claude's check runs
// after it, before the result), not a turn of a session that is not a
// posts session, and not a retired session's end. A kept soft close's
// result is the last end: it warns when the check did not arrive, and not
// when it arrived after the soft close.
func TestOnlyTheLastOrdinaryEndOfAPostsTurnWarns(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	r.MarkThreadActive("t1", "plain")
	startTurnOf(t, r, "t1", "plain", 1)
	endTurnOf(t, r, "t1", "plain", ordinaryEnd())

	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	startTurnOf(t, r, "t1", "posts", 2)
	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	startTurnOf(t, r, "t1", "posts", 3)
	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{ErrorMessage: "overloaded"})
	startTurnOf(t, r, "t1", "posts", 4)
	endTurnOf(t, r, "t1", "posts", &provider.SoftRoundCloseMeta{StopReason: "end_turn"})
	r.DecideTurnEnd("t1", "posts", nil, NoPause)
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	startTurnOf(t, r, "t1", "posts", 5)
	endTurnOf(t, r, "t1", "plain", ordinaryEnd())
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 0 {
		t.Fatalf("warnings = %d from ends that cannot warn", n)
	}

	endTurnOf(t, r, "t1", "posts", &provider.SoftRoundCloseMeta{StopReason: "end_turn"})
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 0 {
		t.Fatalf("warnings = %d after a soft close", n)
	}
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	warnings := turnEndCheckWarnings(t, st, "t1")
	if len(warnings) != 1 || warnings[0].TurnIndex != 5 {
		t.Fatalf("warnings after the kept soft close's result = %+v, want one in turn 5", warnings)
	}
}

// A setup failure warns with its cause and takes the session's one
// warning, so a turn that then misses the check adds nothing. A retired
// session is not warned.
func TestASetupFailureIsTheSessionsOneWarning(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")

	if err := r.WarnTurnEndCheck("t1", "stale", errors.New("no grant")); err != nil {
		t.Fatalf("warn a retired session: %v", err)
	}
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 0 {
		t.Fatalf("warnings = %d for a retired session", n)
	}
	if err := r.WarnTurnEndCheck("t1", "posts", errors.New("no grant")); err != nil {
		t.Fatalf("warn: %v", err)
	}
	startTurnOf(t, r, "t1", "posts", 1)
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	warnings := turnEndCheckWarnings(t, st, "t1")
	want := "Agent Overflow did not receive the turn-end check in this session (setting it up failed: no grant), so the assistant is not reminded to post. Turns that end without a post are flagged."
	if len(warnings) != 1 || warnings[0].Summary != want {
		t.Fatalf("warnings = %+v, want the setup failure's alone", warnings)
	}
}

// A Stop the app accepted lets the session's turn end unreminded from its
// acceptance: any turn, one that opens after it included, until it knows
// the turn it cuts, then that turn alone. Released, refused or failed, it
// leaves nothing: the turn is reminded. A retired session's Stop holds
// nothing, and a replacement session's turn is not covered by its
// predecessor's Stop.
func TestAnAcceptedStopLetsTheTurnItStopsEnd(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	r.MarkThreadActive("t1", "plain")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	if r.AcceptStop("t1", "plain", -1) != nil {
		t.Fatal("a retired session's stop was held")
	}

	stop := r.AcceptStop("t1", "posts", -1)
	startTurnOf(t, r, "t1", "posts", 1)
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("a turn that opened after the Stop was accepted was reminded")
	}
	stop.Narrow(2)
	startTurnOf(t, r, "t1", "posts", 2)
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("the turn the Stop cuts was reminded")
	}
	startTurnOf(t, r, "t1", "posts", 3)
	if !r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("a turn the Stop does not cut was not reminded")
	}

	startTurnOf(t, r, "t1", "posts", 4)
	stop.Release()
	stop.Release()
	if !r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("a released Stop kept the turn from its reminder")
	}

	startTurnOf(t, r, "t1", "posts", 5)
	r.AcceptStop("t1", "posts", 5).Narrow(-1)
	if !r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("a Stop that cut no turn kept the turn from its reminder")
	}

	stale := r.AcceptStop("t1", "posts", -1)
	r.MarkThreadActive("t1", "next")
	r.AdmitPostsSession("t1", "next")
	startTurnOf(t, r, "t1", "next", 6)
	stale.Narrow(6)
	if !r.DecideTurnEnd("t1", "next", nil, NoPause) {
		t.Fatal("the replacement session's turn was covered by its predecessor's Stop")
	}
	stale.Release()
}
