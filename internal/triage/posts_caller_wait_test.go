package triage

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

// waitingCalls counts the output calls that started waiting for the
// stream to place them (SetPostsCallerWaitHook). The hook runs holding
// r.mu, so it only sends.
func waitingCalls(r *Router) <-chan string {
	waits := make(chan string, 16)
	r.SetPostsCallerWaitHook(func(threadID string) { waits <- threadID })
	return waits
}

// outputCall is an output call made on its own goroutine: a post, or a
// quiet end when post is false.
func outputCall(ctx context.Context, r *Router, token string, caller provider.ToolCaller, post bool) <-chan PostRefusal {
	answer := make(chan PostRefusal, 1)
	go func() {
		if !post {
			answer <- r.EndTurnQuiet(ctx, "t1", token, caller)
			return
		}
		result, err := r.PublishPost(ctx, "t1", token, Post{Caller: caller, Text: "Done."})
		if err != nil {
			answer <- PostRefusal(255)
			return
		}
		answer <- result.Refusal
	}()
	return answer
}

// A Claude output call that reaches the router before the frame naming its
// tool call waits for the frame, and the frame decides it: the main
// agent's is taken, a subagent's refused. A post and a quiet end wait the
// same way.
func TestAnOutputCallWaitsForTheFrameThatPlacesIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		post   bool
		parent string
		want   PostRefusal
	}{
		{"main post", true, "", PostTaken},
		{"main quiet", false, "", PostTaken},
		{"subagent post", true, "toolu_agent", PostNotMain},
		{"subagent quiet", false, "toolu_agent", PostNotMain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, st, _ := postsDeferralThread(t, "s", true)
			waits := waitingCalls(r)
			answer := outputCall(t.Context(), r, "s", provider.ToolCaller{ToolUse: "toolu_late"}, tc.post)
			<-waits
			if err := r.Handle(outputToolStart("t1", "s", "toolu_late", "thread_post", tc.parent)); err != nil {
				t.Fatal(err)
			}
			if got := <-answer; got != tc.want {
				t.Fatalf("answer %d, want %d", got, tc.want)
			}
			wantPosts := 0
			if tc.post && tc.want == PostTaken {
				wantPosts = 1
			}
			if n := len(postRows(t, st)); n != wantPosts {
				t.Fatalf("posts %d, want %d", n, wantPosts)
			}
		})
	}
}

// A waiting call ends refused, writing nothing, when what it waits in
// ends first: the turn settles, soft-closes or fails, the session is
// replaced or stopped, or
// the caller leaves. The log names the call its stream never placed.
func TestAWaitingOutputCallEndsWithItsTurnSessionOrCaller(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, r *Router, cancel context.CancelFunc)
		want PostRefusal
	}{
		{"turn settled", func(t *testing.T, r *Router, _ context.CancelFunc) {
			endTurnOf(t, r, "t1", "s", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
		}, PostNoTurn},
		{"turn soft-closed", func(t *testing.T, r *Router, _ context.CancelFunc) {
			// A soft close settles only a turn that resolved its output.
			if err := r.Handle(outputToolStart("t1", "s", "toolu_main", "thread_post", "")); err != nil {
				t.Fatal(err)
			}
			if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done."}); err != nil || result.Refusal != PostTaken {
				t.Fatalf("the main agent's post: %+v, %v", result, err)
			}
			frame(t, r, softCloseOf("s", "msg_soft"))
		}, PostNoTurn},
		{"fatal provider error", func(t *testing.T, r *Router, _ context.CancelFunc) {
			if err := r.Handle(provider.ProviderEvent{Kind: provider.EventError, ThreadID: "t1", SessionToken: "s", Content: "boom",
				Meta: json.RawMessage(`{"fatal":true}`), Timestamp: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}, PostNoTurn},
		{"session replaced", func(_ *testing.T, r *Router, _ context.CancelFunc) { r.MarkThreadActive("t1", "s2") }, PostNoTurn},
		{"session stopped", func(_ *testing.T, r *Router, _ context.CancelFunc) { r.CleanupThread("t1") }, PostNoTurn},
		{"caller left", func(_ *testing.T, _ *Router, cancel context.CancelFunc) { cancel() }, PostAbandoned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			r, st, _ := postsDeferralThread(t, "s", true)
			waits := waitingCalls(r)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			quiet := outputCall(ctx, r, "s", provider.ToolCaller{ToolUse: "toolu_never"}, false)
			<-waits
			tc.end(t, r, cancel)
			if got := <-quiet; got != tc.want {
				t.Fatalf("answer %d, want %d", got, tc.want)
			}
			if logged := logs.String(); !strings.Contains(logged, "never placed output call") || !strings.Contains(logged, "toolu_never") {
				t.Fatalf("no log names the unplaced call: %q", logged)
			}
			if postsTurnState(r, 0).quiet {
				t.Fatal("a quiet end its stream never placed was taken")
			}
			if n := len(postRows(t, st)); n > 1 {
				t.Fatalf("posts %d: the unplaced call wrote one", n)
			}
		})
	}
}

// A Codex call that names its turn before the stream named the open turn
// waits for the turn start that names it.
func TestACodexCallWaitsForItsTurnStart(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "s")
	r.AdmitPostsSession("t1", "s")
	r.RegisterPendingSendWithExpectation("t1", "user:0:send", 0, PendingSendExpectation{ByClientID: true})
	initWithRoot(t, r, "t1", "s", "root")
	if open, ok := r.openTurnIndex("t1"); !ok || open != 0 || providerTurnOf(r, "t1", 0) != "" {
		t.Fatalf("after the init: open turn %d/%v, provider turn %q; want turn 0 with none yet", open, ok, providerTurnOf(r, "t1", 0))
	}
	waits := waitingCalls(r)
	answer := outputCall(t.Context(), r, "s", provider.ToolCaller{Conversation: "root", Turn: "turn-0"}, true)
	<-waits
	codexWireTurnStart(t, r, "turn-0")
	if got := <-answer; got != PostTaken {
		t.Fatalf("answer %d, want taken", got)
	}
}

// A Codex or agy call that reaches the router before the init that names
// the session's conversation waits for that init.
func TestACallWaitsForTheInitThatNamesItsConversation(t *testing.T) {
	r, _, _ := postsDeferralThread(t, "s", true)
	waits := waitingCalls(r)
	answer := outputCall(t.Context(), r, "s", provider.ToolCaller{Conversation: "root"}, true)
	<-waits
	initWithRoot(t, r, "t1", "s", "root")
	if got := <-answer; got != PostTaken {
		t.Fatalf("answer %d, want taken", got)
	}
}
