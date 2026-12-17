package triage

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
)

// postsTurnWithCall opens posts turn turn of token's session of t1 with
// the main agent's output tool call id, as Claude's stream names it.
func postsTurnWithCall(t *testing.T, r *Router, token string, turn int, id string) provider.ToolCaller {
	t.Helper()
	r.MarkThreadActive("t1", token)
	r.AdmitPostsSession("t1", token)
	startTurnOf(t, r, "t1", token, turn)
	if err := r.Handle(outputToolStart("t1", token, id, "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	return provider.ToolCaller{ToolUse: id}
}

func postsTurnState(r *Router, turn int) postsTurn {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pt := r.state("t1").postsTurns[turn]; pt != nil {
		return *pt
	}
	return postsTurn{}
}

func postRows(t *testing.T, st *store.Store) []store.Item {
	t.Helper()
	var posts []store.Item
	for _, row := range mustListItems(t, st, "t1") {
		if row.Posts == store.PostsPost {
			posts = append(posts, row)
		}
	}
	return posts
}

// The main agent's post is written into its open posts turn as a post,
// with its flag change, sent to the client, and counted: the turn has
// resolved its output, so its check lets it end. A quiet end resolves it
// too, and writes nothing.
func TestThePostOfTheMainAgentIsWrittenIntoItsTurn(t *testing.T) {
	r, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	caller := postsTurnWithCall(t, r, "posts", 1, "toolu_post")

	result, err := r.PublishPost(t.Context(), "t1", "posts", Post{Caller: caller, Text: "Done: the plan is ready.",
		Attention: store.PostAttention{Kind: store.AttentionReview, Reason: "Done: the plan is ready.", At: time.Now().UnixMilli()}})
	if err != nil || result.Refusal != PostTaken {
		t.Fatalf("publish: %+v, %v", result, err)
	}
	if !result.FlagChanged || result.Thread.Attention == nil || result.Thread.Attention.Kind != store.AttentionReview {
		t.Fatalf("flag: changed %v, attention %+v", result.FlagChanged, result.Thread.Attention)
	}
	posts := postRows(t, st)
	if len(posts) != 1 || posts[0].TurnIndex != 1 || posts[0].Summary != "Done: the plan is ready." || posts[0].Kind != "assistant_text" {
		t.Fatalf("post rows %+v", posts)
	}
	if _, sent := lastUpsertOf(emissions, posts[0].ID); !sent {
		t.Fatal("the post was not sent to the client")
	}
	if pt := postsTurnState(r, 1); pt.committed != 1 || pt.publishing != 0 {
		t.Fatalf("turn counts: committed %d, publishing %d", pt.committed, pt.publishing)
	}
	if r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("a turn that posted was reminded")
	}

	endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	quietCall := postsTurnWithCall(t, r, "quiet", 2, "toolu_quiet")
	if refusal := r.EndTurnQuiet(t.Context(), "t1", "quiet", quietCall); refusal != PostTaken {
		t.Fatalf("quiet: %d", refusal)
	}
	if pt := postsTurnState(r, 2); !pt.quiet || pt.committed != 0 {
		t.Fatalf("quiet turn state %+v", pt)
	}
	if r.DecideTurnEnd("t1", "quiet", nil, NoPause) {
		t.Fatal("a turn that ended quiet was reminded")
	}
	if n := len(postRows(t, st)); n != 1 {
		t.Fatalf("a quiet end wrote a post: %d posts", n)
	}
}

// A post or a quiet end is taken only from the main agent of the
// registration's open, unclaimed posts turn. Every refusal writes
// nothing and counts nothing.
func TestAPostIsRefusedUnlessTheMainAgentsOpenTurnTakesIt(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "codex")
	r.AdmitPostsSession("t1", "codex")
	if refusal := r.EndTurnQuiet(t.Context(), "t1", "codex", provider.ToolCaller{Conversation: "root"}); refusal != PostNoTurn {
		t.Fatalf("quiet with no turn open: %d", refusal)
	}
	initWithRoot(t, r, "t1", "codex", "root")
	startProviderTurn(t, r, "t1", "codex", 1, "turn-1")
	if err := r.Handle(outputToolStart("t1", "codex", "toolu_sub", "thread_post", "toolu_agent")); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		token  string
		caller provider.ToolCaller
		want   PostRefusal
	}{
		"a child":           {"codex", provider.ToolCaller{Conversation: "child", Parent: "root", Turn: "turn-c"}, PostNotMain},
		"another turn":      {"codex", provider.ToolCaller{Conversation: "root", Turn: "turn-0"}, PostNotMain},
		"a subagent's call": {"codex", provider.ToolCaller{ToolUse: "toolu_sub"}, PostNotMain},
		"no caller":         {"codex", provider.ToolCaller{}, PostNotMain},
		"a retired session": {"retired", provider.ToolCaller{Conversation: "root", Turn: "turn-1"}, PostNoTurn},
	} {
		result, err := r.PublishPost(t.Context(), "t1", tc.token, Post{Caller: tc.caller, Text: "x"})
		if err != nil || result.Refusal != tc.want {
			t.Errorf("%s: post %+v, %v; want refusal %d", name, result, err, tc.want)
		}
		if refusal := r.EndTurnQuiet(t.Context(), "t1", tc.token, tc.caller); refusal != tc.want {
			t.Errorf("%s: quiet %d, want %d", name, refusal, tc.want)
		}
	}
	if pt := postsTurnState(r, 1); pt.committed != 0 || pt.quiet || len(postRows(t, st)) != 0 {
		t.Fatalf("a refused call left state %+v", pt)
	}

	// Once the turn's end claims its settlement, while it is still the
	// open turn, nothing is taken.
	main := provider.ToolCaller{Conversation: "root", Turn: "turn-1"}
	var late PostResult
	var lateQuiet PostRefusal
	r.SetTurnSettleGate(func(string) {
		late, _ = r.PublishPost(t.Context(), "t1", "codex", Post{Caller: main, Text: "late"})
		lateQuiet = r.EndTurnQuiet(t.Context(), "t1", "codex", main)
	})
	endTurnOf(t, r, "t1", "codex", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	if late.Refusal != PostNoTurn || lateQuiet != PostNoTurn {
		t.Fatalf("after the claim: post %+v, quiet %d", late, lateQuiet)
	}
	if n := len(postRows(t, st)); n != 0 {
		t.Fatalf("posts written after the claim: %d", n)
	}
}

// gatePosts holds each post admitted into a turn before its write until
// release is closed, and reports each claim that waits for one.
func gatePosts(r *Router) (admitted, claimWaits chan struct{}, release chan struct{}) {
	admitted, claimWaits, release = make(chan struct{}, 4), make(chan struct{}, 4), make(chan struct{})
	r.mu.Lock()
	r.postWriteGate = func(string) {
		admitted <- struct{}{}
		<-release
	}
	r.postsClaimWaitHook = func(string) { claimWaits <- struct{}{} }
	r.mu.Unlock()
	return admitted, claimWaits, release
}

// A turn's settlement claim waits for the posts admitted into it: the
// turn's end, its death, and a replacement's end of it each settle only
// once the post in flight is written, so what classifies the turn counts
// it. A post whose write fails is not counted and still wakes the claim.
func TestATurnsClaimWaitsForItsPostsInFlight(t *testing.T) {
	ends := map[string]func(t *testing.T, r *Router){
		"its end": func(t *testing.T, r *Router) {
			endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
		},
		"its death": func(t *testing.T, r *Router) {
			if err := r.Handle(provider.ProviderEvent{Kind: provider.EventSessionStatus, ThreadID: "t1", SessionToken: "posts", Content: "error", Timestamp: time.Now()}); err != nil {
				t.Error(err)
			}
		},
		"a replacement's end of it": func(_ *testing.T, r *Router) { r.EndReplacedSessionTurn("t1") },
		"the person's Stop": func(t *testing.T, r *Router) {
			endTurnOf(t, r, "t1", "posts", &provider.WireTurnCompleteMeta{StopReason: "interrupted"})
		},
		"a queued echo's split of it": func(_ *testing.T, r *Router) {
			r.openQueuedEchoTurn("t1", 2, time.Now().UnixMilli(), -1, "posts")
		},
	}
	for name, end := range ends {
		for _, fails := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				r, st, _ := newTestRouter(t)
				createTestThread(t, st, "t1")
				caller := postsTurnWithCall(t, r, "posts", 1, "toolu_post")
				var settledCommitted []int
				r.SetTurnSettleGate(func(string) {
					r.mu.Lock()
					settledCommitted = append(settledCommitted, r.state("t1").postsTurns[1].committed)
					r.mu.Unlock()
				})
				admitted, claimWaits, release := gatePosts(r)
				post := Post{Caller: caller, Text: "posted"}
				if fails {
					post.Attention = store.PostAttention{Kind: "not-a-kind", Reason: "x", At: 1}
				}
				published := make(chan error, 1)
				go func() {
					_, err := r.PublishPost(t.Context(), "t1", "posts", post)
					published <- err
				}()
				<-admitted
				ended := make(chan struct{})
				go func() {
					defer close(ended)
					end(t, r)
				}()
				select {
				case <-claimWaits:
				case <-ended:
					t.Fatal("the turn settled while its post was in flight")
				}
				close(release)
				select {
				case <-ended:
				case <-time.After(10 * time.Second):
					t.Fatal("the turn's settlement never woke after its post's write ended")
				}
				if err := <-published; (err != nil) != fails {
					t.Fatalf("publish error %v, want failure %v", err, fails)
				}
				want := 1
				if fails {
					want = 0
				}
				// A split settles the replaced turn without the settle
				// gate: its row is ended once the post's write ended.
				if name == "a queued echo's split of it" {
					turn, found, err := st.GetTurnByThreadIndex("t1", 1)
					if err != nil || !found || turn.CompletedAt == nil || postsTurnState(r, 1).committed != want {
						t.Fatalf("the replaced turn %+v (%v, %v) counting %d posts, want it ended counting %d", turn, found, err, postsTurnState(r, 1).committed, want)
					}
					return
				}
				if len(settledCommitted) != 1 || settledCommitted[0] != want {
					t.Fatalf("the turn settled counting %v posts, want %d", settledCommitted, want)
				}
				if pt := postsTurnState(r, 1); pt.publishing != 0 {
					t.Fatalf("posts still in flight: %d", pt.publishing)
				}
			})
		}
	}
}

// A replacement that retires the session while its post is written
// leaves the post in the turn it was admitted into, and the replacement's
// own state counts nothing.
func TestAPostWrittenAcrossAReplacementStaysInItsTurn(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	caller := postsTurnWithCall(t, r, "posts", 1, "toolu_post")
	admitted, _, release := gatePosts(r)
	published := make(chan error, 1)
	go func() {
		_, err := r.PublishPost(t.Context(), "t1", "posts", Post{Caller: caller, Text: "posted"})
		published <- err
	}()
	<-admitted
	r.MarkThreadActive("t1", "next")
	r.AdmitPostsSession("t1", "next")
	close(release)
	if err := <-published; err != nil {
		t.Fatal(err)
	}
	if posts := postRows(t, st); len(posts) != 1 || posts[0].TurnIndex != 1 {
		t.Fatalf("posts %+v", posts)
	}
	r.mu.Lock()
	turns := len(r.state("t1").postsTurns)
	r.mu.Unlock()
	if turns != 0 {
		t.Fatalf("the replacement holds %d posts turns", turns)
	}
}

// A post is stamped as a settled assistant message is: its workspace
// paths and its code spans are saved with it.
func TestAPostIsStampedAsAnAssistantMessage(t *testing.T) {
	r, st, _ := newTestRouterWith(t, storetest.Clone(t), RouterConfig{CodeSpans: echoCodeSpans(t)})
	createWorkspaceThread(t, st, "t1", "internal/app/app.go")
	caller := postsTurnWithCall(t, r, "posts", 0, "toolu_post")
	const text = "Changed `internal/app/app.go`.\n```go\npackage app\n```"
	if result, err := r.PublishPost(t.Context(), "t1", "posts", Post{Caller: caller, Text: text}); err != nil || result.Refusal != PostTaken {
		t.Fatalf("publish: %+v, %v", result, err)
	}
	rows := postRows(t, st)
	if len(rows) != 1 {
		t.Fatalf("post rows %+v", rows)
	}
	var meta struct {
		PathRefs  []struct{ Path string } `json:"pathRefs"`
		CodeSpans json.RawMessage         `json:"codeSpans"`
	}
	if err := json.Unmarshal([]byte(rows[0].Meta), &meta); err != nil {
		t.Fatalf("meta %q: %v", rows[0].Meta, err)
	}
	if want := fmt.Sprintf(`{"got":%q}`, text); string(meta.CodeSpans) != want {
		t.Fatalf("code spans %s, want %s", meta.CodeSpans, want)
	}
	if len(meta.PathRefs) != 1 || meta.PathRefs[0].Path != "internal/app/app.go" {
		t.Fatalf("path refs %+v in %s", meta.PathRefs, rows[0].Meta)
	}
}

func postCallerWarnings(t *testing.T, st *store.Store) []store.Item {
	t.Helper()
	var warnings []store.Item
	for _, row := range mustListItems(t, st, "t1") {
		if row.Kind == "notification" && row.ToolName == store.PostCallerNotificationKind {
			warnings = append(warnings, row)
		}
	}
	return warnings
}

// A posts session whose output call does not say who made it is warned
// once per registration; a retired session or one that is not a posts
// session is not.
func TestAnUnnamedCallerWarnsOncePerRegistration(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "plain")
	if err := r.WarnPostCaller("t1", "plain"); err != nil {
		t.Fatal(err)
	}
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	for range 2 {
		if err := r.WarnPostCaller("t1", "posts"); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.WarnPostCaller("t1", "plain"); err != nil {
		t.Fatal(err)
	}
	warnings := postCallerWarnings(t, st)
	if len(warnings) != 1 || warnings[0].Summary != PostCallerWarningText || warnings[0].ParentID != "" {
		t.Fatalf("warnings %+v", warnings)
	}
	r.MarkThreadActive("t1", "next")
	r.AdmitPostsSession("t1", "next")
	if err := r.WarnPostCaller("t1", "next"); err != nil {
		t.Fatal(err)
	}
	if n := len(postCallerWarnings(t, st)); n != 2 {
		t.Fatalf("warnings after the next registration = %d, want 2", n)
	}
}
