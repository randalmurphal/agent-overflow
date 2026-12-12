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
	main := provider.ToolCaller{Conversation: "root", Turn: "turn-1"}
	if r.DecideTurnEnd("t1", "posts", &main) {
		t.Fatal("reminded a check before the session's init named its conversation")
	}
	initWithRoot(t, r, "t1", "posts", "root")

	for name, caller := range map[string]provider.ToolCaller{
		"a child":                 {Conversation: "child", Parent: "root", Turn: "turn-c"},
		"a child naming its root": {Conversation: "root", Parent: "root", Turn: "turn-1"},
		"another conversation":    {Conversation: "other", Turn: "turn-1"},
		"another turn":            {Conversation: "root", Turn: "turn-0"},
		"no caller":               {},
	} {
		if r.DecideTurnEnd("t1", "posts", &caller) {
			t.Fatalf("%s's check reminded the turn", name)
		}
		if turnEndChecked(r, "t1") {
			t.Fatalf("%s's check counted as the session's", name)
		}
	}
	if !r.DecideTurnEnd("t1", "posts", &main) || !turnEndChecked(r, "t1") {
		t.Fatal("the main agent's check did not remind the turn")
	}

	// A provider that names no turn (agy) is placed by its conversation.
	r.MarkThreadActive("t1", "agy")
	r.AdmitPostsSession("t1", "agy")
	initWithRoot(t, r, "t1", "agy", "conv")
	startTurnOf(t, r, "t1", "agy", 2)
	if !r.DecideTurnEnd("t1", "agy", &provider.ToolCaller{Conversation: "conv"}) {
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
func outputToolStart(threadID, token, id, tool, parent string) provider.ProviderEvent {
	return provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: threadID, SessionToken: token,
		ItemID: id, ItemType: "mcp__ao-thread-tools__" + tool, ParentToolUseID: parent,
		Meta:      json.RawMessage(`{"toolName":"MCP/` + tool + `","input":{},"mcp":{"server":"ao-thread-tools","tool":"` + tool + `"}}`),
		Timestamp: time.Now(),
	}
}

// outputBlockStart is the stream start of an output tool call's block.
func outputBlockStart(threadID, token, id, tool string) provider.ProviderEvent {
	return provider.ProviderEvent{
		Kind: provider.EventContentBlockStart, ThreadID: threadID, SessionToken: token,
		Meta:      json.RawMessage(`{"index":0,"blockType":"tool_use","toolUseId":"` + id + `","toolUseName":"mcp__ao-thread-tools__` + tool + `","mcp":{"server":"ao-thread-tools","tool":"` + tool + `"}}`),
		Timestamp: time.Now(),
	}
}

func toolUseVerdict(r *Router, threadID, id string) callerVerdict {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(threadID)
	pt := st.postsTurns[st.openTurn]
	if !st.openTurnSet || pt == nil {
		return callerUnconfirmed
	}
	return st.postsCallerLocked(pt, provider.ToolCaller{ToolUse: id})
}

// A Claude call is placed by the stream frames that name its tool call: a
// block start or a top-level whole message makes it the main agent's, a
// whole message with a parent a subagent's, whatever came first. A call no
// frame named, or a tool that is not an output tool, is unconfirmed. The
// turn's settlement drops the record.
func TestAClaudeCallIsPlacedByTheFramesThatNameIt(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	startTurnOf(t, r, "t1", "posts", 1)
	for _, evt := range []provider.ProviderEvent{
		outputBlockStart("t1", "posts", "streamed", "thread_post"),
		outputToolStart("t1", "posts", "whole", "thread_quiet", ""),
		outputToolStart("t1", "posts", "sub", "thread_post", "toolu_agent"),
		outputBlockStart("t1", "posts", "both", "thread_post"),
		outputToolStart("t1", "posts", "both", "thread_post", ""),
		outputToolStart("t1", "posts", "claimed", "thread_post", "toolu_agent"),
		outputToolStart("t1", "posts", "claimed", "thread_post", ""),
		outputToolStart("t1", "posts", "send", "thread_send", ""),
	} {
		if err := r.Handle(evt); err != nil {
			t.Fatalf("%s %s: %v", evt.Kind, evt.ItemID, err)
		}
	}
	for id, want := range map[string]callerVerdict{
		"streamed": callerMain,
		"whole":    callerMain,
		"both":     callerMain,
		"sub":      callerNotMain,
		"claimed":  callerNotMain,
		"send":     callerUnconfirmed,
		"unseen":   callerUnconfirmed,
	} {
		if got := toolUseVerdict(r, "t1", id); got != want {
			t.Errorf("%s: verdict %d, want %d", id, got, want)
		}
	}
	if err := r.Handle(outputToolStart("t1", "posts", "streamed", "thread_post", "toolu_agent")); err != nil {
		t.Fatal(err)
	}
	if got := toolUseVerdict(r, "t1", "streamed"); got != callerNotMain {
		t.Fatalf("a call a later frame named a subagent's stayed the main agent's: %d", got)
	}

	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	r.mu.Lock()
	kept := r.state("t1").postsTurns[1].outputToolUses
	r.mu.Unlock()
	if kept != nil {
		t.Fatalf("the settled turn kept its calls: %v", kept)
	}

	// A session that is not a posts session records nothing.
	r.MarkThreadActive("t1", "plain")
	startTurnOf(t, r, "t1", "plain", 2)
	if err := r.Handle(outputToolStart("t1", "plain", "plain-call", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	turns := len(r.state("t1").postsTurns)
	r.mu.Unlock()
	if turns != 0 {
		t.Fatalf("a plain session holds posts turns: %d", turns)
	}
}

// The verdict tells a call the stream cannot place from one it places
// elsewhere: no init named the session's conversation, the call names no
// conversation, or its turn when the stream named none, is unconfirmed; a
// parent, another conversation or another turn is not the main agent.
func TestPostsCallerVerdicts(t *testing.T) {
	named := &postsTurn{providerTurn: "turn-1"}
	unnamed := &postsTurn{}
	for _, tc := range []struct {
		name   string
		root   string
		pt     *postsTurn
		caller provider.ToolCaller
		want   callerVerdict
	}{
		{"main", "root", named, provider.ToolCaller{Conversation: "root", Turn: "turn-1"}, callerMain},
		{"main, no turn named", "root", unnamed, provider.ToolCaller{Conversation: "root"}, callerMain},
		{"no root recorded", "", named, provider.ToolCaller{Conversation: "root", Turn: "turn-1"}, callerUnconfirmed},
		{"no conversation", "root", named, provider.ToolCaller{Turn: "turn-1"}, callerUnconfirmed},
		{"turn the stream did not name", "root", unnamed, provider.ToolCaller{Conversation: "root", Turn: "turn-1"}, callerUnconfirmed},
		{"child", "root", named, provider.ToolCaller{Conversation: "child", Parent: "root", Turn: "turn-c"}, callerNotMain},
		{"parent on the root", "root", named, provider.ToolCaller{Conversation: "root", Parent: "x", Turn: "turn-1"}, callerNotMain},
		{"another conversation", "root", named, provider.ToolCaller{Conversation: "other", Turn: "turn-1"}, callerNotMain},
		{"another turn", "root", named, provider.ToolCaller{Conversation: "root", Turn: "turn-0"}, callerNotMain},
	} {
		st := &threadState{processBound: processBound{postsRoot: tc.root}}
		if got := st.postsCallerLocked(tc.pt, tc.caller); got != tc.want {
			t.Errorf("%s: verdict %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A retired session's frame records nothing in its replacement's state:
// not its conversation, not its output tool calls.
func TestARetiredSessionsFramesRecordNoCaller(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	startTurnOf(t, r, "t1", "posts", 1)
	r.notePostsRoot(provider.ProviderEvent{ThreadID: "t1", SessionToken: "retired"}, "stale-root")
	r.notePostsToolUse(outputToolStart("t1", "retired", "stale-call", "thread_post", ""))
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.state("t1")
	if state.postsRoot != "" || len(state.postsTurns[1].outputToolUses) != 0 {
		t.Fatalf("a retired session recorded root %q, calls %v", state.postsRoot, state.postsTurns[1].outputToolUses)
	}
}

// A Claude continuation after a kept soft close can begin with an output
// tool call's block: the block reopens the turn, and the call is placed
// as the main agent's before the whole message names it.
func TestAContinuationsFirstOutputCallIsPlacedByItsBlock(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	startTurnOf(t, r, "t1", "posts", 1)
	endTurnOf(t, r, "t1", "posts", &provider.SoftRoundCloseMeta{StopReason: "end_turn"})
	if err := r.Handle(outputBlockStart("t1", "posts", "continued", "thread_post")); err != nil {
		t.Fatal(err)
	}
	if open, ok := r.openTurnIndex("t1"); !ok || open != 1 {
		t.Fatalf("open turn %d/%v, want the reopened turn 1", open, ok)
	}
	if got := toolUseVerdict(r, "t1", "continued"); got != callerMain {
		t.Fatalf("verdict %d, want the main agent's", got)
	}
}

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
	child := provider.ToolCaller{Conversation: "child", Parent: "root"}
	r.DecideTurnEnd("t1", "posts", &child)
	main := provider.ToolCaller{Conversation: "root", Turn: "turn-1"}
	r.DecideTurnEnd("t1", "posts", &main)
	endTurnOf(t, r, "t1", "posts", ordinaryEnd())
	if n := len(turnEndCheckWarnings(t, st, "t1")); n != 0 {
		t.Fatalf("warnings = %d after the main agent's check counted", n)
	}

	startProviderTurn(t, r, "t1", "posts", 2, "turn-2")
	stale := provider.ToolCaller{Conversation: "root", Turn: "turn-1"}
	r.DecideTurnEnd("t1", "posts", &stale)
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
	r.DecideTurnEnd("t1", "next", &stale)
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
// opens records it, so the main agent's post, quiet end and turn-end check
// in it are placed. A provider whose echo names no turn leaves the turn
// with no id, and a call naming a turn stays unconfirmed, as before.
func TestACodexTurnASteeredEchoOpenedTakesItsProviderTurn(t *testing.T) {
	main := provider.ToolCaller{Conversation: "root", Turn: "turn-0"}
	for name, echoTurn := range map[string]string{"the echo names its turn": "turn-0", "the echo names none": ""} {
		outputs := map[string]func(t *testing.T, r *Router) bool{
			"post": func(t *testing.T, r *Router) bool {
				result, err := r.PublishPost("t1", "s", Post{Caller: main, Text: "Done."})
				if err != nil {
					t.Fatal(err)
				}
				if result.Refusal == PostTaken && result.Row.TurnIndex != 1 {
					t.Fatalf("the post was written into turn %d, want the echo's turn 1", result.Row.TurnIndex)
				}
				return result.Refusal == PostTaken
			},
			"quiet": func(_ *testing.T, r *Router) bool { return r.EndTurnQuiet("t1", "s", main) == PostTaken },
			"turn-end check": func(_ *testing.T, r *Router) bool {
				reminded := r.DecideTurnEnd("t1", "s", &main)
				r.mu.Lock()
				refused := r.state("t1").turnEndRefused
				r.mu.Unlock()
				return reminded && !refused
			},
		}
		for output, placed := range outputs {
			t.Run(name+"/"+output, func(t *testing.T) {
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
				if got, want := placed(t, r), echoTurn != ""; got != want {
					t.Fatalf("the main agent's %s naming turn-0 placed %v, want %v", output, got, want)
				}
			})
		}
	}
}

// Every other way a Codex posts turn opens keeps or gets its provider
// turn: a steer the open turn takes keeps the turn's id, and a turn the
// session's init opened for a send waiting for one takes it from the
// turn/started that follows, before any item of the turn.
func TestACodexPostsTurnKeepsItsProviderTurnOnEveryOpening(t *testing.T) {
	main := provider.ToolCaller{Conversation: "root", Turn: "turn-0"}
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
		if result, err := r.PublishPost("t1", "s", Post{Caller: main, Text: "Done."}); err != nil || result.Refusal != PostTaken {
			t.Fatalf("post %+v, %v; want it taken", result, err)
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
		if result, err := r.PublishPost("t1", "s", Post{Caller: main, Text: "Done."}); err != nil || result.Refusal != PostTaken {
			t.Fatalf("post %+v, %v; want it taken", result, err)
		}
	})
}

// A Claude main agent's call whose tool-use frame the router has not yet
// handled is refused as unconfirmed. The model's retry is a new call
// under a fresh tool-use id, whose frame the stream names before the call
// reaches the app: it is taken.
func TestAClaudeCallRefusedBeforeItsFrameIsTakenOnRetry(t *testing.T) {
	r, _, _ := postsDeferralThread(t, "s", true)
	first := Post{Caller: provider.ToolCaller{ToolUse: "toolu_late"}, Text: "Done."}
	if result, err := r.PublishPost("t1", "s", first); err != nil || result.Refusal != PostUnconfirmed {
		t.Fatalf("a call before its frame: %+v, %v; want it unconfirmed", result, err)
	}
	if err := r.Handle(outputToolStart("t1", "s", "toolu_late", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	if err := r.Handle(outputToolStart("t1", "s", "toolu_retry", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	retry := Post{Caller: provider.ToolCaller{ToolUse: "toolu_retry"}, Text: "Done."}
	if result, err := r.PublishPost("t1", "s", retry); err != nil || result.Refusal != PostTaken {
		t.Fatalf("the retry under a fresh id: %+v, %v; want it taken", result, err)
	}
}
