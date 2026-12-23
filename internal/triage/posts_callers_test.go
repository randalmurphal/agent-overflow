package triage

import (
	"encoding/json"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// initWithRoot is a session's top-level init naming root as its own
// conversation.
func initWithRoot(t *testing.T, r *Router, threadID, token, root string) {
	t.Helper()
	meta, err := json.Marshal(provider.SessionInfo{SessionID: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Handle(provider.ProviderEvent{Kind: provider.EventInit, ThreadID: threadID, SessionToken: token, Meta: meta, Timestamp: time.Now()}); err != nil {
		t.Fatalf("init: %v", err)
	}
}

// startProviderTurn starts turn as a provider that names its turns does.
func startProviderTurn(t *testing.T, r *Router, threadID, token string, turn int, providerTurn string) {
	t.Helper()
	if err := r.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: threadID, SessionToken: token,
		TurnIndex: turn, TurnID: providerTurn, Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("turn start %d: %v", turn, err)
	}
}

func turnEndChecked(r *Router, threadID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state(threadID).turnEndChecked
}

// A turn-end check counts only when the session's main agent ran it, as
// its input says against what the session's own stream said: the
// conversation its init named, and the turn its start named. A child's
// check, or one from another conversation or turn, lets the turn end and
// counts nothing; so does one the stream cannot place.
func TestTheTurnEndCheckCountsOnlyTheMainAgents(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	startProviderTurn(t, r, "t1", "posts", 1, "turn-1")
	main := provider.TurnEndAgent{Conversation: "root", Turn: "turn-1"}
	if r.DecideTurnEnd("t1", "posts", &main, NoPause) {
		t.Fatal("reminded a check before the session's init named its conversation")
	}
	initWithRoot(t, r, "t1", "posts", "root")

	for name, caller := range map[string]provider.TurnEndAgent{
		"a child":              {Conversation: "child", Turn: "turn-c"},
		"another conversation": {Conversation: "other", Turn: "turn-1"},
		"another turn":         {Conversation: "root", Turn: "turn-0"},
		"no caller":            {},
	} {
		if r.DecideTurnEnd("t1", "posts", &caller, NoPause) {
			t.Fatalf("%s's check reminded the turn", name)
		}
		if turnEndChecked(r, "t1") {
			t.Fatalf("%s's check counted as the session's", name)
		}
	}
	if !r.DecideTurnEnd("t1", "posts", &main, NoPause) || !turnEndChecked(r, "t1") {
		t.Fatal("the main agent's check did not remind the turn")
	}

	// A provider that names no turn (agy) is placed by its conversation.
	r.MarkThreadActive("t1", "agy")
	r.AdmitPostsSession("t1", "agy")
	initWithRoot(t, r, "t1", "agy", "conv")
	startTurnOf(t, r, "t1", "agy", 2)
	if !r.DecideTurnEnd("t1", "agy", &provider.TurnEndAgent{Conversation: "conv"}, NoPause) {
		t.Fatal("the main conversation's check did not remind the turn")
	}

	// A session that is not a posts session records no conversation.
	r.MarkThreadActive("t1", "plain")
	initWithRoot(t, r, "t1", "plain", "plain-root")
	r.mu.Lock()
	root := r.state("t1").postsRoot
	r.mu.Unlock()
	if root != "" {
		t.Fatalf("a plain session recorded %q", root)
	}
}

// outputToolStart is the whole message's start of an output tool call.
// outputBlockStart is the stream start of an output tool call's block.
// A Claude call is placed by the tool row its stream writes: a row with no
// parent makes it the main agent's, one with a parent a subagent's, and a
// call any row named a subagent's stays one. A block start writes no row
// and places nothing; neither does a tool that is not an output tool. The
// turn's settlement drops the record.
// The verdict tells a call the stream has not placed yet from one it
// places elsewhere: no init named the session's conversation, or the call
// names its turn when the stream named none, is unconfirmed; a parent,
// another conversation, another turn or no conversation at all is not the
// main agent. A call that names its tool call (Codex) is placed by that
// tool's row alone, once nothing it names refuses it.
// A retired session's init does not name its replacement's conversation.
func TestARetiredSessionsInitNamesNoConversation(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	startTurnOf(t, r, "t1", "posts", 1)
	r.notePostsRoot(provider.ProviderEvent{ThreadID: "t1", SessionToken: "retired"}, "stale-root")
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.state("t1")
	if state.postsRoot != "" {
		t.Fatalf("a retired session recorded root %q", state.postsRoot)
	}
}

// A Claude continuation after a kept soft close can begin with an output
// tool call's block: the block reopens the turn, and the whole message
// that writes the call's row places it as the main agent's.
// A turn start from a retired session records no provider turn id in its
// replacement's state, at the frame gate or at the open-turn write.
func TestARetiredSessionsTurnStartRecordsNoProviderTurn(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "old")
	r.MarkThreadActive("t1", "next")
	r.AdmitPostsSession("t1", "next")
	startProviderTurn(t, r, "t1", "next", 1, "turn-new")
	startProviderTurn(t, r, "t1", "old", 1, "turn-old")
	// The open-turn write refuses it too, whoever calls it.
	if opened, err := r.setOpenTurn("t1", 2, "old", "turn-old"); opened || err != nil {
		t.Fatalf("a retired session opened a turn: %v, %v", opened, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.state("t1")
	if state.openTurn != 1 || len(state.postsTurns) != 1 || state.postsTurns[1].providerTurn != "turn-new" {
		t.Fatalf("open turn %d, posts turns %v, want turn 1 named turn-new only", state.openTurn, state.postsTurns)
	}
}

// A posts turn whose only check could not be confirmed as the main
// agent's warns saying so, not that no check arrived. A refused check
// followed by the main agent's does not warn, and the next turn starts
// with no refusal.
func TestARefusedCheckIsWhatTheWarningSays(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	initWithRoot(t, r, "t1", "posts", "root")

	startProviderTurn(t, r, "t1", "posts", 1, "turn-1")
	child := provider.TurnEndAgent{Conversation: "child"}
	r.DecideTurnEnd("t1", "posts", &child, NoPause)
	main := provider.TurnEndAgent{Conversation: "root", Turn: "turn-1"}
	r.DecideTurnEnd("t1", "posts", &main, NoPause)
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 0 {
		t.Fatalf("warnings = %d after the main agent's check counted", n)
	}

	startProviderTurn(t, r, "t1", "posts", 2, "turn-2")
	stale := provider.TurnEndAgent{Conversation: "root", Turn: "turn-1"}
	r.DecideTurnEnd("t1", "posts", &stale, NoPause)
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	warnings := turnEndCheckWarnings(t, st, "t1")
	want := "Agent Overflow could not confirm that the assistant ran the turn-end check in this session, so the assistant is not reminded to post. Turns that end without a post are flagged."
	if len(warnings) != 1 || warnings[0].Summary != want {
		t.Fatalf("warnings = %+v, want one saying the check was refused", warnings)
	}

	r.MarkThreadActive("t1", "next")
	r.AdmitPostsSession("t1", "next")
	initWithRoot(t, r, "t1", "next", "root")
	startProviderTurn(t, r, "t1", "next", 3, "turn-3")
	r.DecideTurnEnd("t1", "next", &stale, NoPause)
	startProviderTurn(t, r, "t1", "next", 4, "turn-4")
	endTurnOf(t, r, "t1", "next", ordinaryEnd())
	warnings = turnEndCheckWarnings(t, st, "t1")
	if len(warnings) != 2 || warnings[1].Summary == want {
		t.Fatalf("a refusal in an earlier turn named the next turn's missing check: %+v", warnings)
	}
}

// providerTurnOf is the provider turn posts turn turnIndex recorded.
func providerTurnOf(r *Router, threadID string, turnIndex int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pt := r.state(threadID).postsTurns[turnIndex]; pt != nil {
		return pt.providerTurn
	}
	return ""
}

// codexWireTurnStart is Codex's turn/started: the turn's id, no index.
func codexWireTurnStart(t *testing.T, r *Router, providerTurn string) {
	t.Helper()
	if err := r.Handle(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", SessionToken: "s", TurnID: providerTurn, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// codexEcho is a userMessage echo of the AO row rowID, naming the provider
// turn it landed in (empty for a provider whose echo names none).
func codexEcho(t *testing.T, r *Router, rowID, providerTurn string) {
	t.Helper()
	if err := r.Handle(provider.ProviderEvent{Kind: provider.EventUserText, ThreadID: "t1", SessionToken: "s", TurnID: providerTurn, Content: "queued",
		Meta: json.RawMessage(`{"provider_item_id":"echo-` + rowID + `","client_id":"` + rowID + `"}`), Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// A Codex queued message is steered into the running provider turn: no
// turn/started follows, and the message's echo opens the logical turn it
// was queued for. The echo names the provider turn, and the posts turn it
// opens records it, so the main agent's turn-end check in it is placed. A
// provider whose echo names no turn leaves the turn with no id, and a check
// naming one is refused.
func TestACodexTurnASteeredEchoOpenedTakesItsProviderTurn(t *testing.T) {
	main := provider.TurnEndAgent{Conversation: "root", Turn: "turn-0"}
	for name, echoTurn := range map[string]string{"the echo names its turn": "turn-0", "the echo names none": ""} {
		t.Run(name, func(t *testing.T) {
			r, st, _ := newTestRouter(t)
			createTestThread(t, st, "t1")
			r.MarkThreadActive("t1", "s")
			r.AdmitPostsSession("t1", "s")
			initWithRoot(t, r, "t1", "s", "root")
			codexWireTurnStart(t, r, "turn-0")
			now := time.Now().UnixMilli()
			queued := store.Item{ID: "user:1:flush:0", ThreadID: "t1", TurnIndex: 1, Kind: "user_text", Role: "user", Status: "completed", Summary: "queued", CreatedAt: now, UpdatedAt: now}
			r.RegisterPendingFlushSendWithExpectation("t1", "queue:1", queued, now, PendingSendExpectation{ByClientID: true})
			codexEcho(t, r, queued.ID, echoTurn)
			if open, ok := r.openTurnIndex("t1"); !ok || open != 1 {
				t.Fatalf("open turn %d/%v, want the echo's turn 1", open, ok)
			}
			if got := providerTurnOf(r, "t1", 1); got != echoTurn {
				t.Fatalf("the echo's turn recorded provider turn %q, want %q", got, echoTurn)
			}
			reminded := r.DecideTurnEnd("t1", "s", &main, NoPause)
			r.mu.Lock()
			refused := r.state("t1").turnEndRefused
			r.mu.Unlock()
			if want := echoTurn != ""; reminded != want || refused == want {
				t.Fatalf("the main agent's check reminded %v, refused %v; want it placed %v", reminded, refused, want)
			}
		})
	}
}

// Every other way a Codex posts turn opens keeps or gets its provider
// turn: a steer the open turn takes keeps the turn's id, and a turn the
// session's init opened for a send waiting for one takes it from the
// turn/started that follows, before any item of the turn.
func TestACodexPostsTurnKeepsItsProviderTurnOnEveryOpening(t *testing.T) {
	main := provider.TurnEndAgent{Conversation: "root", Turn: "turn-0"}
	t.Run("a steer the open turn takes", func(t *testing.T) {
		r, st, _ := newTestRouter(t)
		createTestThread(t, st, "t1")
		r.MarkThreadActive("t1", "s")
		r.AdmitPostsSession("t1", "s")
		initWithRoot(t, r, "t1", "s", "root")
		codexWireTurnStart(t, r, "turn-0")
		steer := store.Item{ID: "user:0:steer:0", ThreadID: "t1", TurnIndex: 0, Kind: "user_text", Role: "user", Status: "completed", Summary: "steer", CreatedAt: 1, UpdatedAt: 1}
		r.RegisterPendingDeferredSteerSendWithExpectation("t1", steer, PendingSendExpectation{ByClientID: true})
		codexEcho(t, r, steer.ID, "turn-0")
		if open, ok := r.openTurnIndex("t1"); !ok || open != 0 {
			t.Fatalf("open turn %d/%v, want turn 0 still", open, ok)
		}
		if got := providerTurnOf(r, "t1", 0); got != "turn-0" {
			t.Fatalf("the steered turn's provider turn = %q, want turn-0", got)
		}
		if !r.DecideTurnEnd("t1", "s", &main, NoPause) {
			t.Fatal("the main agent's check was not placed")
		}
	})
	t.Run("the init opened it for a waiting send", func(t *testing.T) {
		r, st, _ := newTestRouter(t)
		createTestThread(t, st, "t1")
		r.MarkThreadActive("t1", "s")
		r.AdmitPostsSession("t1", "s")
		r.RegisterPendingSendWithExpectation("t1", "user:0:send", 0, PendingSendExpectation{ByClientID: true})
		initWithRoot(t, r, "t1", "s", "root")
		if open, ok := r.openTurnIndex("t1"); !ok || open != 0 || providerTurnOf(r, "t1", 0) != "" {
			t.Fatalf("after the init: open turn %d/%v, provider turn %q; want turn 0 with none yet", open, ok, providerTurnOf(r, "t1", 0))
		}
		codexWireTurnStart(t, r, "turn-0")
		if got := providerTurnOf(r, "t1", 0); got != "turn-0" {
			t.Fatalf("after turn/started the provider turn = %q, want turn-0", got)
		}
		if !r.DecideTurnEnd("t1", "s", &main, NoPause) {
			t.Fatal("the main agent's check was not placed")
		}
	})
}

// A check a child ran lets the turn end and records nothing: it neither
// counts as the session's check nor marks it refused. A check whose input
// names no caller, or one naming the session's own conversation that the
// stream does not place, marks the session refused.
func TestAChildsCheckRecordsNothing(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	refused := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.state("t1").turnEndRefused
	}
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	initWithRoot(t, r, "t1", "posts", "root")
	startProviderTurn(t, r, "t1", "posts", 1, "turn-1")

	for name, caller := range map[string]provider.TurnEndAgent{
		"a child":              {Conversation: "child", Turn: "turn-c"},
		"another conversation": {Conversation: "other", Turn: "turn-c"},
	} {
		if r.DecideTurnEnd("t1", "posts", &caller, NoPause) || turnEndChecked(r, "t1") || refused() {
			t.Fatalf("%s's check was recorded", name)
		}
	}
	for name, caller := range map[string]provider.TurnEndAgent{
		"no caller":    {},
		"another turn": {Conversation: "root", Turn: "turn-0"},
	} {
		r.MarkThreadActive("t1", name)
		r.AdmitPostsSession("t1", name)
		initWithRoot(t, r, "t1", name, "root")
		startProviderTurn(t, r, "t1", name, 2, "turn-2")
		if r.DecideTurnEnd("t1", name, &caller, NoPause) || !refused() {
			t.Fatalf("%s's check did not mark the session refused", name)
		}
	}
}
