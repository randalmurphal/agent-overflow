package app

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/notify"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// openPostsTurn is a Claude posts session's thread with a live entry and
// turn 1 open. It returns the thread and its session token.
func openPostsTurn(t *testing.T, app *App) (store.Thread, string) {
	t.Helper()
	router := triage.NewRouter(app.triageRouterConfig(app.store))
	app.setTriageRouter(router)
	thread, token := remoteMCPThread(t, app, string(provider.Claude))
	router.MarkThreadActive(thread.ID, token)
	router.AdmitPostsSession(thread.ID, token)
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, TurnIndex: 1, ThreadID: thread.ID, SessionToken: token, Timestamp: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return thread, token
}

// claudeTextLine is one of Claude's messages holding text, from the main
// agent, or from the subagent the tool call parent launched.
func claudeTextLine(id, parent, text string) string {
	line := `{"type":"assistant","message":{"id":` + quoteJSON(id) + `,"role":"assistant","content":[{"type":"text","text":` + quoteJSON(text) + `}]}`
	if parent != "" {
		line += `,"parent_tool_use_id":` + quoteJSON(parent)
	}
	return line + "}"
}

func postsOf(t *testing.T, app *App, threadID string) []store.Item {
	t.Helper()
	items, err := app.store.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	var posts []store.Item
	for _, item := range items {
		if item.Posts == store.PostsPost {
			posts = append(posts, item)
		}
	}
	return posts
}

// The main agent's post is a row of its turn and flags the thread with the
// post's first line, which notifies at once; a post that needs none takes
// both back. A subagent's tags are its report's text and change nothing.
func TestAPostFlagsItsThreadAndSaysSo(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	recorder := &recordingNotificationSender{}
	app.osNotifications = recorder
	app.storeIdentity.Store(&store.Identity{BackendID: "backend-under-test"})
	thread, token := openPostsTurn(t, app)
	feed := func(lines ...string) {
		t.Helper()
		for _, evt := range claudeWireFrames(t, thread.ID, lines...) {
			evt.ThreadID, evt.SessionToken, evt.Timestamp = thread.ID, token, time.Now()
			if err := app.triageRouter().Handle(evt); err != nil {
				t.Fatalf("handle %s: %v", evt.Kind, err)
			}
		}
	}
	attention := func() *store.ThreadAttention {
		t.Helper()
		row, err := app.store.GetThread(thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		return row.Attention
	}
	sends := func() []string {
		app.notifications.queue.Wait()
		var out []string
		for _, send := range recorder.snapshot() {
			if !strings.HasPrefix(send.ID, "attention:") {
				continue
			}
			if send.Retract {
				out = append(out, "retract "+send.ID)
			} else {
				out = append(out, string(send.Kind)+" "+send.ID)
			}
		}
		return out
	}

	feed(claudeTextLine("msg-1", "", "looking\n<ao:post needs=\"review\">\n  Plan ready:\tpick one\nDetails below.\n</ao:post>\n"))
	posts := postsOf(t, app, thread.ID)
	if len(posts) != 1 || posts[0].TurnIndex != 1 || posts[0].Summary != "  Plan ready:\tpick one\nDetails below." {
		t.Fatalf("posts %+v", posts)
	}
	if got := attention(); got == nil || got.Kind != store.AttentionReview || got.Reason != "Plan ready: pick one" {
		t.Fatalf("attention %+v", got)
	}
	raised := string(notify.KindThreadAttention) + " attention:" + thread.ID
	if got := sends(); !slices.Equal(got, []string{raised}) {
		t.Fatalf("sends after the flagged post %v, want %s", got, raised)
	}

	feed(
		`{"type":"assistant","message":{"id":"msg-2","role":"assistant","content":[{"type":"tool_use","id":"toolu_agent","name":"Agent","input":{"prompt":"look","description":"d"}}]}}`,
		claudeTextLine("msg-3", "toolu_agent", "<ao:post needs=\"none\">\nDone.\n</ao:post>\n<ao:quiet/>"),
	)
	if got := attention(); got == nil || len(postsOf(t, app, thread.ID)) != 1 || len(sends()) != 1 {
		t.Fatalf("a subagent's tags left attention %+v, %d posts, sends %v", got, len(postsOf(t, app, thread.ID)), sends())
	}

	feed(claudeTextLine("msg-4", "", "<ao:post needs=\"none\">\nSettled.\n</ao:post>"))
	if got := attention(); got != nil {
		t.Fatalf("needs none left the flag %+v", got)
	}
	if got := sends(); !slices.Equal(got, []string{raised, "retract attention:" + thread.ID}) {
		t.Fatalf("sends after the lowering post %v", got)
	}
}

// A posts turn's deferred soft close reaches no turn observer: the turn
// has not ended. Its result does, once. The end-only work the request
// observer schedules waits for it: a held answered read whose turn row
// already reads completed is not stamped, and an echo whose confirmation
// is owed is not written again, until the result.
func TestADeferredSoftCloseReachesNoTurnObserver(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread := testThread("thread-deferred-observers")
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	const token = "posts-deferred"
	handle := startedSessionEventHandler(app, thread.ID, token, string(provider.Claude))
	app.triageRouter().AdmitPostsSession(thread.ID, token)
	var mu sync.Mutex
	ends := 0
	unsubscribe := app.subscribeGlobalTurnObserver(func(threadID string, evt provider.ProviderEvent) {
		if threadID == thread.ID && evt.Kind == provider.EventTurnComplete {
			mu.Lock()
			ends++
			mu.Unlock()
		}
	})
	t.Cleanup(unsubscribe)
	send := func(frames []provider.ProviderEvent) int {
		for _, evt := range frames {
			evt.ThreadID, evt.Timestamp = thread.ID, time.Now()
			handle(evt)
		}
		waitProviderEvents(t, app, thread.ID)
		mu.Lock()
		defer mu.Unlock()
		return ends
	}
	send([]provider.ProviderEvent{{Kind: provider.EventTurnStart, TurnIndex: 0}})
	turn, found, err := app.store.GetTurnByThreadIndex(thread.ID, 0)
	if err != nil || !found {
		t.Fatalf("turn 0: %v, %v", found, err)
	}
	if err := app.store.UpdateTurnCompleted(turn.TurnID, time.Now().UnixMilli()+60_000, "end_turn", "", "", ""); err != nil {
		t.Fatal(err)
	}
	app.installThreadRequestObserver()
	app.holdAnsweredRead(thread.ID, 0)
	// A wake's confirmation whose request is gone: writing it again finds
	// nothing to confirm, which settles it.
	owedEcho := threadWakeSendID("request-gone")
	app.threadRequests.mu.Lock()
	app.threadRequests.echoes = map[string]ownedEcho{owedEcho: {threadID: thread.ID}}
	app.threadRequests.mu.Unlock()
	readAt := func() int64 {
		t.Helper()
		app.threadRequestsWG.Wait()
		row, err := app.store.GetThread(thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		return *row.LastReadAt
	}
	before := readAt()
	if n := send(claudeWireFrames(t, thread.ID, softCloseLine)); n != 0 {
		t.Fatalf("observers saw %d turn ends at the deferred soft close", n)
	}
	if got := readAt(); got != before || !app.echoed(owedEcho) {
		t.Fatalf("at the deferred soft close: read marker %d (was %d), owed echo kept %v; want neither touched", got, before, app.echoed(owedEcho))
	}
	if n := send(claudeWireFrames(t, thread.ID, mockClaudeResultLine)); n != 1 {
		t.Fatalf("observers saw %d turn ends at the result, want 1", n)
	}
	if got := readAt(); got == before || app.echoed(owedEcho) {
		t.Fatalf("at the result: read marker %d (was %d), owed echo kept %v; want the held read stamped and the echo written", got, before, app.echoed(owedEcho))
	}
}
