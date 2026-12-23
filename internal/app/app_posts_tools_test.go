package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/notify"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
)

// postsToolsThread is a Claude posts session's thread: its posts
// registration, a live entry that reads Claude's _meta, and an open posts
// turn in which the main agent opened output call toolu_main and a
// subagent toolu_sub. It returns the registration's endpoint.
func postsToolsThread(t *testing.T, app *App) (store.Thread, string, string) {
	t.Helper()
	router := triage.NewRouter(app.triageRouterConfig(app.store))
	app.setTriageRouter(router)
	return postsToolsThreadOn(t, app, router)
}

// postsToolsThreadOn is postsToolsThread on router, which app already
// uses, so one router can hold several posts threads.
func postsToolsThreadOn(t *testing.T, app *App, router *triage.Router) (store.Thread, string, string) {
	t.Helper()
	thread, token := remoteMCPThread(t, app, string(provider.Claude))
	app.sessionManager().put(thread.ID, session{Token: token, Provider: string(provider.Claude), ToolCaller: claude.MCPToolCaller})
	servers, err := app.threadMCPServer().RegisterThread(thread.ID, token, threadMCPAccess{ThreadID: thread.ID, SessionToken: token, Posts: true})
	if err != nil {
		t.Fatal(err)
	}
	router.MarkThreadActive(thread.ID, token)
	router.AdmitPostsSession(thread.ID, token)
	output := func(id, parent string) provider.ProviderEvent {
		return provider.ProviderEvent{
			Kind: provider.EventToolStart, ItemID: id, ItemType: "mcp__ao-thread-tools__thread_post", ParentToolUseID: parent,
			Meta: json.RawMessage(`{"toolName":"MCP/thread_post","input":{},"mcp":{"server":"ao-thread-tools","tool":"thread_post"}}`),
		}
	}
	for _, evt := range []provider.ProviderEvent{
		{Kind: provider.EventTurnStart, TurnIndex: 1},
		output("toolu_main", ""),
		output("toolu_sub", "toolu_agent"),
	} {
		evt.ThreadID, evt.SessionToken, evt.Timestamp = thread.ID, token, time.Now()
		if err := router.Handle(evt); err != nil {
			t.Fatal(err)
		}
	}
	return thread, token, servers[threadMCPName].(map[string]any)["url"].(string)
}

// postsToolCall calls name on endpoint with _meta meta, and returns
// whether it was refused and its text.
func postsToolCall(t *testing.T, endpoint, name string, args, meta map[string]any) (bool, string) {
	t.Helper()
	params := map[string]any{"name": name, "arguments": args}
	if meta != nil {
		params["_meta"] = meta
	}
	status, reply := remoteMCPRequest(t, endpoint, "tools/call", params)
	if status != http.StatusOK || reply["error"] != nil {
		t.Fatalf("%s: %d %s", name, status, reply)
	}
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(reply["result"], &result); err != nil || len(result.Content) != 1 {
		t.Fatalf("%s result %s: %v", name, reply["result"], err)
	}
	return result.IsError, result.Content[0].Text
}

func claudeCallMeta(toolUse string) map[string]any {
	return map[string]any{"claudecode/toolUseId": toolUse}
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

// The main agent's post is written into its turn and flags the thread with
// the post's first line; a subagent's call and one that does not say who
// made it are refused with what the caller can do, and
// the last warns the session once. The main agent's quiet end is taken.
func TestAPostsSessionsMainAgentPosts(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	recorder := &recordingNotificationSender{}
	app.osNotifications = recorder
	app.storeIdentity.Store(&store.Identity{BackendID: "backend-under-test"})
	thread, _, endpoint := postsToolsThread(t, app)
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
	status, reply := remoteMCPRequest(t, endpoint, "tools/list", map[string]any{})
	var listing struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if status != http.StatusOK || json.Unmarshal(reply["result"], &listing) != nil {
		t.Fatalf("list: %d %s", status, reply)
	}
	listed := map[string]bool{}
	for _, tool := range listing.Tools {
		listed[tool.Name] = true
	}
	if !listed[threadtools.ToolPost] || !listed[threadtools.ToolQuiet] || !listed["thread_search"] {
		t.Fatalf("a posts session lists %v", listed)
	}

	refused, text := postsToolCall(t, endpoint, threadtools.ToolPost,
		map[string]any{"text": "\n  Plan ready:\tpick one\nDetails below.", "needs": "review"}, claudeCallMeta("toolu_main"))
	if refused || text != `{"posted":true}` {
		t.Fatalf("the main agent's post: refused %v, %s", refused, text)
	}
	posts := postsOf(t, app, thread.ID)
	if len(posts) != 1 || posts[0].TurnIndex != 1 || posts[0].Summary != "\n  Plan ready:\tpick one\nDetails below." {
		t.Fatalf("posts %+v", posts)
	}
	got, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Attention == nil || got.Attention.Kind != store.AttentionReview || got.Attention.Reason != "Plan ready: pick one" {
		t.Fatalf("attention %+v", got.Attention)
	}
	raised := string(notify.KindThreadAttention) + " attention:" + thread.ID
	if got := sends(); !slices.Equal(got, []string{raised}) {
		t.Fatalf("sends after the flagged post %v, want %s", got, raised)
	}
	if refused, text := postsToolCall(t, endpoint, threadtools.ToolPost, map[string]any{"text": "Settled.", "needs": "none"}, claudeCallMeta("toolu_main")); refused {
		t.Fatalf("the main agent's second post: %s", text)
	}
	if got, err = app.store.GetThread(thread.ID); err != nil || got.Attention != nil {
		t.Fatalf("needs none left the flag %+v (%v)", got.Attention, err)
	}
	if got := sends(); !slices.Equal(got, []string{raised, "retract attention:" + thread.ID}) {
		t.Fatalf("sends after the lowering post %v", got)
	}

	for name, tc := range map[string]struct {
		meta map[string]any
		want string
	}{
		"a subagent's call": {claudeCallMeta("toolu_sub"), "Subagents cannot post or end quietly. Report your findings to the main assistant."},
		"no caller":         {nil, "Nothing was posted. Caller identity missing. Do not retry. The user was warned."},
		"another caller":    {map[string]any{"progressToken": 1}, "Nothing was posted. Caller identity missing. Do not retry. The user was warned."},
	} {
		refused, text := postsToolCall(t, endpoint, threadtools.ToolPost, map[string]any{"text": "x"}, tc.meta)
		if !refused || text != "["+postRefusedCode+"] "+tc.want {
			t.Errorf("%s: refused %v, %s", name, refused, text)
		}
	}
	if n := len(postsOf(t, app, thread.ID)); n != 2 {
		t.Fatalf("refused posts were written: %d posts, want 2", n)
	}
	warnings := 0
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Kind == "notification" && item.ToolName == store.PostCallerNotificationKind {
			warnings++
		}
	}
	if warnings != 1 {
		t.Fatalf("caller warnings = %d, want 1", warnings)
	}

	for name, tc := range map[string]struct {
		meta map[string]any
		want string
	}{
		"a subagent's call": {claudeCallMeta("toolu_sub"), "Subagents cannot post or end quietly. Report your findings to the main assistant."},
		"no caller":         {nil, "The turn was not ended. Caller identity missing. Do not retry. The user was warned."},
	} {
		if refused, text := postsToolCall(t, endpoint, threadtools.ToolQuiet, map[string]any{}, tc.meta); !refused || text != "["+postRefusedCode+"] "+tc.want {
			t.Errorf("quiet, %s: refused %v, %s", name, refused, text)
		}
	}
	// A second quiet end in the same turn is taken and answered the same.
	for range 2 {
		if refused, text := postsToolCall(t, endpoint, threadtools.ToolQuiet, map[string]any{}, claudeCallMeta("toolu_main")); refused || text != `{"quiet":true,"note":"Stop now; do not call again."}` {
			t.Fatalf("the main agent's quiet end: refused %v, %s", refused, text)
		}
	}
}

// A posts registration keeps its posts tools while thread tools are off,
// by the settings switch or by the conversation's own toggle: they are the
// only tools listed, a post is taken, and every other tool is refused. A
// registration that is not a posts session's keeps nothing.
func TestThePostsToolsOutliveTheSwitches(t *testing.T) {
	t.Parallel()
	for _, off := range []string{"settings", "conversation"} {
		t.Run(off, func(t *testing.T) {
			app, _, _ := newMCPTestApp(t)
			t.Cleanup(func() { _ = app.threadMCPServer().Close() })
			thread, token, endpoint := postsToolsThread(t, app)
			if off == "settings" {
				if _, err := app.UpdateSettings(context.Background(), map[string]any{"threadToolsEnabled": false}); err != nil {
					t.Fatal(err)
				}
			} else if err := app.SetThreadMcpServerEnabled(t.Context(), thread.ID, threadMCPName, false); err != nil {
				t.Fatal(err)
			}
			status, reply := remoteMCPRequest(t, endpoint, "tools/list", map[string]any{})
			var listing struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			}
			if status != http.StatusOK || json.Unmarshal(reply["result"], &listing) != nil {
				t.Fatalf("list: %d %s", status, reply)
			}
			if len(listing.Tools) != 2 || listing.Tools[0].Name != threadtools.ToolPost || listing.Tools[1].Name != threadtools.ToolQuiet {
				t.Fatalf("tools listed while off: %+v", listing.Tools)
			}
			if refused, text := postsToolCall(t, endpoint, threadtools.ToolPost, map[string]any{"text": "still here"}, claudeCallMeta("toolu_main")); refused {
				t.Fatalf("the post was refused while off: %s", text)
			}
			if refused, text := postsToolCall(t, endpoint, threadtools.ToolQuiet, map[string]any{}, claudeCallMeta("toolu_main")); refused {
				t.Fatalf("the quiet end was refused while off: %s", text)
			}
			if refused, text := postsToolCall(t, endpoint, "thread_search", map[string]any{"limit": 1}, nil); !refused || !strings.Contains(text, threadToolsDisabledCode) {
				t.Fatalf("thread_search ran while off: %s", text)
			}
			if tools := app.threadMCPTools(threadMCPAccess{ThreadID: thread.ID, SessionToken: token}); off == "settings" && len(tools) != 0 {
				t.Fatalf("a registration that is not a posts session's kept %d tools", len(tools))
			}
			// The menu row says the tools stay on until the session restarts.
			wantReason := ""
			if off == "settings" {
				wantReason = "Thread tools are disabled in Settings. This session can still post until it restarts."
			}
			if rows := app.withThreadMCPRow(thread, nil, true); len(rows) != 1 || !rows[0].UntilRestart || rows[0].ToggleDisabledReason != wantReason {
				t.Fatalf("menu rows %+v, want the thread tools on until restart, reason %q", rows, wantReason)
			}
			// Once the registration is no posts session's, the row is off.
			if _, err := app.threadMCPServer().RegisterThread(thread.ID, token, threadMCPAccess{ThreadID: thread.ID, SessionToken: token}); err != nil {
				t.Fatal(err)
			}
			if rows := app.withThreadMCPRow(thread, nil, true); len(rows) != 1 || rows[0].UntilRestart ||
				(off == "settings" && rows[0].ToggleDisabledReason != "Thread tools are disabled in Settings.") {
				t.Fatalf("menu rows of a session that is not a posts session %+v", rows)
			}
		})
	}
}

// Turning thread tools off leaves a posts registration's provider-side
// server on, by the settings switch or by the conversation's toggle, so
// the session can still post.
func TestTurningThreadToolsOffKeepsAPostsSessionsServerOn(t *testing.T) {
	t.Parallel()
	for _, off := range []string{"settings", "conversation"} {
		t.Run(off, func(t *testing.T) {
			app, _, _ := newMCPTestApp(t)
			ctx, cancel := context.WithCancel(context.Background())
			app.appCtx = ctx
			t.Cleanup(func() { cancel(); _ = app.threadMCPServer().Close() })
			thread, token, _ := postsToolsThread(t, app)
			capture := t.TempDir()
			sess, err := claude.NewSession(ctx, thread.ID, claude.Config{
				Home:    testHome(t, app),
				Reaper:  procutiltest.Reaper(),
				Cleanup: claude.CleanupDays(0),
				Binary:  writeClaudeMcpToggleCaptureBinary(t, capture), WorkDir: thread.WorkspacePath,
			}, func(provider.ProviderEvent) {})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { closeSessionChecked(t, sess) })
			app.sessionManager().put(thread.ID, session{Token: token, Provider: string(provider.Claude), Claude: sess, ToolCaller: claude.MCPToolCaller})
			if off == "settings" {
				if _, err := app.UpdateSettings(context.Background(), map[string]any{"threadToolsEnabled": false}); err != nil {
					t.Fatal(err)
				}
			} else if err := app.SetThreadMcpServerEnabled(t.Context(), thread.ID, threadMCPName, false); err != nil {
				t.Fatal(err)
			}
			envelope := readClaudeMcpToggleCapture(t, capture, 3*time.Second)
			if envelope.Request["serverName"] != threadMCPName || envelope.Request["enabled"] != true {
				t.Fatalf("toggle %v", envelope.Request)
			}
		})
	}
}

// A post is decided after the thread's events the app received before it:
// with the stream's start of the call still queued, the post waits for it
// and is taken as the main agent's.
func TestAPostIsDecidedAfterTheEventsQueuedBeforeIt(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, token, endpoint := postsToolsThread(t, app)
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	app.providerEvents.enqueue(thread.ID, provider.ProviderEvent{}, func(provider.ProviderEvent) { <-release })
	app.providerEvents.enqueue(thread.ID, provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: thread.ID, SessionToken: token, ItemID: "toolu_late",
		ItemType: "mcp__ao-thread-tools__thread_post", Timestamp: time.Now(),
		Meta: json.RawMessage(`{"toolName":"MCP/thread_post","input":{},"mcp":{"server":"ao-thread-tools","tool":"thread_post"}}`),
	}, func(evt provider.ProviderEvent) {
		if err := app.triageRouter().Handle(evt); err != nil {
			t.Errorf("handle: %v", err)
		}
	})
	type answer struct {
		refused bool
		text    string
	}
	answered := make(chan answer, 1)
	go func() {
		refused, text := postsToolCall(t, endpoint, threadtools.ToolPost, map[string]any{"text": "late"}, claudeCallMeta("toolu_late"))
		answered <- answer{refused, text}
	}()
	waitfor.Until(t, "the post to wait for the queued events", func() bool {
		select {
		case got := <-answered:
			t.Fatalf("the post was answered %+v before the queued events were handled", got)
		default:
		}
		return eventQueueHasWaiter(app, thread.ID)
	})
	close(release)
	if got := <-answered; got.refused || got.text != `{"posted":true}` {
		t.Fatalf("the post was answered %+v", got)
	}
}

// A flag's reason is the post's first line with text, as one plain line of
// at most 120 characters.
func TestAPostsReasonIsItsFirstLine(t *testing.T) {
	long := strings.Repeat("é", threadtools.MaxAttentionReasonRunes+5)
	for text, want := range map[string]string{
		"Done.\nMore.":           "Done.",
		"\n \t\nPick:\tA or B\n": "Pick: A or B",
		"Zero\u200bwidth":        "Zerowidth",
		long:                     long[:2*threadtools.MaxAttentionReasonRunes],
	} {
		if got := postReason(text); got != want {
			t.Errorf("postReason(%q) = %q, want %q", text, got, want)
		}
	}
}

// An output call that comes before its session is published, from a
// turn the provider starts during its start, is told no turn is open and
// to call again, and writes nothing. Every other thread tool, and an
// output call of a session that is not a posts session, still reads that
// the session is no longer active.
func TestAPostBeforeTheSessionIsPublishedIsRefused(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, _, endpoint := postsToolsThread(t, app)
	const inactive = "[thread_session_inactive] The agent session is no longer active. Resume the conversation before using thread tools."
	// The registry holds no session of the thread at all, and then the
	// session the new one replaces.
	for _, held := range []string{"", "the-previous-session"} {
		if held == "" {
			app.sessionManager().take(thread.ID)
		} else {
			app.sessionManager().put(thread.ID, session{Token: held, Provider: string(provider.Claude)})
		}
		for name, want := range map[string]string{
			threadtools.ToolPost:  "[post_refused] Nothing was posted. No open turn. Retry only if you're the main assistant still in this turn.",
			threadtools.ToolQuiet: "[post_refused] The turn was not ended. No open turn. Retry only if you're the main assistant still in this turn.",
			"thread_status":       inactive,
		} {
			if refused, text := postsToolCall(t, endpoint, name, map[string]any{"text": "early"}, claudeCallMeta("toolu_main")); !refused || text != want {
				t.Fatalf("%s before the session was published (registry holds %q): refused %v, %s", name, held, refused, text)
			}
		}
	}
	plain, token := remoteMCPThread(t, app, string(provider.Claude))
	servers, err := app.threadMCPServer().RegisterThread(plain.ID, token, threadMCPAccess{ThreadID: plain.ID, SessionToken: token})
	if err != nil {
		t.Fatal(err)
	}
	app.sessionManager().put(plain.ID, session{Token: "the-previous-session", Provider: string(provider.Claude)})
	if refused, text := postsToolCall(t, servers[threadMCPName].(map[string]any)["url"].(string), threadtools.ToolPost, map[string]any{"text": "early"}, nil); !refused || text != inactive {
		t.Fatalf("an ordinary session's thread_post before it was published: refused %v, %s", refused, text)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Posts == store.PostsPost || item.Kind == "notification" {
			t.Fatalf("a refused early call wrote %+v", item)
		}
	}
}

// A call its provider abandoned is not admitted, though nothing was left
// to wait for: neither tool writes or ends anything.
func TestAnAbandonedOutputCallIsNotAdmitted(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, token, _ := postsToolsThread(t, app)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	caller := threadtools.Caller{ThreadID: thread.ID, Session: token, Posts: true}
	caller.Meta, _ = json.Marshal(claudeCallMeta("toolu_main"))
	tools := threadToolsApp{app: app}
	if err := tools.Post(ctx, caller, threadtools.PostCall{Text: "Done."}); !errors.Is(err, context.Canceled) {
		t.Fatalf("post: %v, want the abandoned call refused", err)
	}
	if err := tools.EndTurnQuiet(ctx, caller); !errors.Is(err, context.Canceled) {
		t.Fatalf("quiet end: %v, want the abandoned call refused", err)
	}
	if posts := postsOf(t, app, thread.ID); len(posts) != 0 {
		t.Fatalf("posts %+v, want none", posts)
	}
	if app.triageRouter().DecideTurnEnd(thread.ID, token, nil, triage.NoPause) != true {
		t.Fatal("the turn resolved its output from an abandoned call")
	}
}

// postsCalls is each posts tool as the main agent, or toolUse, calls it.
func postsCalls(app *App, threadID, token, toolUse string) map[string]func(context.Context) error {
	meta, _ := json.Marshal(claudeCallMeta(toolUse))
	caller := threadtools.Caller{ThreadID: threadID, Session: token, Posts: true, Meta: meta}
	tools := app.threadTools()
	return map[string]func(context.Context) error{
		threadtools.ToolPost:  func(ctx context.Context) error { return tools.Post(ctx, caller, threadtools.PostCall{Text: "Done."}) },
		threadtools.ToolQuiet: func(ctx context.Context) error { return tools.EndTurnQuiet(ctx, caller) },
	}
}

// One event that takes longer to handle than a stop would wait does not
// fail a post or a quiet end: the call waits for it and is taken.
func TestAnOutputCallWaitsOutOneSlowEvent(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{threadtools.ToolPost, threadtools.ToolQuiet} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			h := newHeldCheck(t)
			call := postsCalls(h.app, h.thread.ID, h.token, "toolu_main")[tool]
			release := h.holdForAStop(t)
			answered := make(chan error, 1)
			go func() { answered <- call(t.Context()) }()
			h.outlastAStopsDrain(t)
			select {
			case err := <-answered:
				t.Fatalf("the call was answered while the event was held: %v", err)
			default:
			}
			release()
			if err := <-answered; err != nil {
				t.Fatal(err)
			}
			if h.app.triageRouter().DecideTurnEnd(h.thread.ID, h.token, nil, triage.NoPause) {
				t.Fatal("the turn's output was not taken")
			}
		})
	}
}

// A post or quiet end still waiting when its provider abandons it, at the
// call ceiling, or at shutdown ends there with that cause and is not
// taken, both while an event before it is held and while the stream has
// not placed it.
func TestAWaitingOutputCallEndsWithItsCall(t *testing.T) {
	t.Parallel()
	ends := map[string]struct {
		end  func(abandon, shutDown context.CancelFunc)
		want error
		took time.Duration
	}{
		"abandoned":   {func(abandon, _ context.CancelFunc) { abandon() }, context.Canceled, 0},
		"shutdown":    {func(_, shutDown context.CancelFunc) { shutDown() }, ErrShuttingDown, 0},
		"the ceiling": {func(_, _ context.CancelFunc) {}, context.DeadlineExceeded, threadMCPCallCeiling},
	}
	for _, tool := range []string{threadtools.ToolPost, threadtools.ToolQuiet} {
		for waiting, toolUse := range map[string]string{"for a held event": "toolu_main", "to be placed": "toolu_unplaced"} {
			for name, tc := range ends {
				t.Run(tool+" "+waiting+" "+name, func(t *testing.T) {
					t.Parallel()
					h := newHeldCheck(t)
					call := postsCalls(h.app, h.thread.ID, h.token, toolUse)[tool]
					life, shutDown := newLife(t)
					h.app.setLifeCtx(life, shutDown)
					synctest.Test(t, func(t *testing.T) {
						ctx, abandon := context.WithCancel(t.Context())
						defer abandon()
						if toolUse == "toolu_main" {
							defer holdProviderEvent(&h.app.providerEvents, h.thread.ID)()
						}
						start := time.Now()
						answered := make(chan error, 1)
						go func() { answered <- call(ctx) }()
						synctest.Wait()
						tc.end(abandon, shutDown)
						if err := <-answered; !errors.Is(err, tc.want) {
							t.Fatalf("answered %v, want %v", err, tc.want)
						}
						if took := time.Since(start); took != tc.took {
							t.Fatalf("the call waited %s, want %s", took, tc.took)
						}
						if !h.app.triageRouter().DecideTurnEnd(h.thread.ID, h.token, nil, triage.NoPause) {
							t.Fatal("a call that ended resolved the turn's output")
						}
					})
					if posts := postsOf(t, h.app, h.thread.ID); len(posts) != 0 {
						t.Fatalf("posts %+v, want none", posts)
					}
				})
			}
		}
	}
}

// A request that settles while thread tools are switched off returns the
// session to the switch, which keeps a posts session's server on: no
// toggle turns it off, and the session can still post and end quiet.
func TestASettledRequestKeepsAPostsSessionsServerOn(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	ctx, cancel := context.WithCancel(context.Background())
	app.appCtx = ctx
	t.Cleanup(func() { cancel(); _ = app.threadMCPServer().Close() })
	thread, token, endpoint := postsToolsThread(t, app)
	capture := t.TempDir()
	sess, err := claude.NewSession(ctx, thread.ID, claude.Config{
		Home:    testHome(t, app),
		Reaper:  procutiltest.Reaper(),
		Cleanup: claude.CleanupDays(0),
		Binary:  writeClaudeMcpToggleCaptureBinary(t, capture), WorkDir: thread.WorkspacePath,
	}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeSessionChecked(t, sess) })
	app.sessionManager().put(thread.ID, session{Token: token, Provider: string(provider.Claude), Claude: sess, ToolCaller: claude.MCPToolCaller})
	if _, err := app.UpdateSettings(context.Background(), map[string]any{"threadToolsEnabled": false}); err != nil {
		t.Fatal(err)
	}
	readClaudeMcpToggleCapture(t, capture, 3*time.Second)

	app.runThreadSettlementWorks([]threadSettlementWork{{token: "request-1", targetThread: thread.ID}})

	raw, err := os.ReadFile(filepath.Join(capture, "capture.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		var envelope claudeControlRequestEnvelope
		if err := json.Unmarshal([]byte(line), &envelope); err != nil {
			t.Fatalf("capture %q: %v", line, err)
		}
		if envelope.Request["serverName"] == threadMCPName && envelope.Request["enabled"] != true {
			t.Fatalf("the settlement turned the posts session's server off: %v", envelope.Request)
		}
	}
	if refused, text := postsToolCall(t, endpoint, threadtools.ToolPost, map[string]any{"text": "still here"}, claudeCallMeta("toolu_main")); refused {
		t.Fatalf("the post was refused: %s", text)
	}
	if refused, text := postsToolCall(t, endpoint, threadtools.ToolQuiet, map[string]any{}, claudeCallMeta("toolu_main")); refused {
		t.Fatalf("the quiet end was refused: %s", text)
	}
}

// While thread tools are off, a call from a registration that keeps no
// tools is refused as off before its arguments are read: a malformed call
// gets the same answer.
func TestACallWhileOffIsRefusedBeforeItIsRead(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, token := remoteMCPThread(t, app, string(provider.Claude))
	app.sessionManager().put(thread.ID, session{Token: token, Provider: string(provider.Claude), ToolCaller: claude.MCPToolCaller})
	servers, err := app.threadMCPServer().RegisterThread(thread.ID, token, threadMCPAccess{ThreadID: thread.ID, SessionToken: token})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := servers[threadMCPName].(map[string]any)["url"].(string)
	if _, err := app.UpdateSettings(context.Background(), map[string]any{"threadToolsEnabled": false}); err != nil {
		t.Fatal(err)
	}
	status, reply := remoteMCPRequest(t, endpoint, "tools/call", map[string]any{"arguments": map[string]any{}})
	if status != http.StatusOK || reply["error"] != nil || !strings.Contains(string(reply["result"]), threadToolsDisabledCode) {
		t.Fatalf("malformed call while off: %d %s", status, reply)
	}
}

// A posts session's registration gains the posts tools on the route its
// provider was first given: with thread tools off, that route lists them.
func TestAPostsRegistrationKeepsTheSessionsRoute(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, token := remoteMCPThread(t, app, string(provider.Claude))
	servers, err := app.threadMCPConfigForThread(thread, token, subThreadPlace{})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := servers[threadMCPName].(map[string]any)["url"].(string)
	if err := app.registerPostsTools(thread, token, subThreadPlace{}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.UpdateSettings(context.Background(), map[string]any{"threadToolsEnabled": false}); err != nil {
		t.Fatal(err)
	}
	status, reply := remoteMCPRequest(t, endpoint, "tools/list", map[string]any{})
	var listing struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if status != http.StatusOK || json.Unmarshal(reply["result"], &listing) != nil {
		t.Fatalf("list: %d %s", status, reply)
	}
	if len(listing.Tools) != 2 || listing.Tools[0].Name != threadtools.ToolPost || listing.Tools[1].Name != threadtools.ToolQuiet {
		t.Fatalf("the session's first route lists %+v", listing.Tools)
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

// A Codex or agy posts session's output calls are placed by what their
// _meta says against the session's own stream: the conversation its init
// named, on Codex the turn its start named, and on Codex the call's own
// tool row. A child's call, a call from another conversation or turn, and
// one that says nothing are refused; the main agent's post is taken.
func TestCodexAndAgyOutputCallsArePlacedByTheirMeta(t *testing.T) {
	t.Parallel()
	notMain := "Subagents cannot post or end quietly. Report your findings to the main assistant."
	noCaller := "Nothing was posted. Caller identity missing. Do not retry. The user was warned."
	codexMeta := func(thread, turn, parent string) map[string]any {
		turnMeta := map[string]any{"turn_id": turn}
		if parent != "" {
			turnMeta["parent_thread_id"] = parent
		}
		return map[string]any{"callId": "call-main", "threadId": thread, "x-codex-turn-metadata": turnMeta}
	}
	agyMeta := func(conversation, parent string) map[string]any {
		meta := map[string]any{"antigravity.google/conversation_id": conversation}
		if parent != "" {
			meta["antigravity.google/parent_conversation_id"] = parent
		}
		return meta
	}
	for _, tc := range []struct {
		provider string
		caller   func(json.RawMessage) (provider.ToolCaller, error)
		main     map[string]any
		refused  map[string]map[string]any
	}{
		{provider: string(provider.Codex), caller: codex.MCPToolCaller, main: codexMeta("root", "turn-1", ""), refused: map[string]map[string]any{
			"a child's call":                      codexMeta("child", "turn-c", "root"),
			"a call naming the root and a parent": codexMeta("root", "turn-1", "root"),
			"another conversation":                codexMeta("other", "turn-1", ""),
			"another turn":                        codexMeta("root", "turn-0", ""),
			"a call that names no thread":         {"callId": "call-main", "x-codex-turn-metadata": map[string]any{"turn_id": "turn-1"}},
			"a call that names no tool call":      {"threadId": "root", "x-codex-turn-metadata": map[string]any{"turn_id": "turn-1"}},
			"a call with no metadata at all":      nil,
		}},
		{provider: string(provider.Agy), caller: agy.MCPToolCaller, main: agyMeta("root", ""), refused: map[string]map[string]any{
			"a child's call":                    agyMeta("child", "root"),
			"another conversation":              agyMeta("other", ""),
			"a call that names no conversation": {"antigravity.google/parent_conversation_id": "root"},
			"a call with no metadata at all":    nil,
		}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			t.Parallel()
			app, _, _ := newMCPTestApp(t)
			t.Cleanup(func() { _ = app.threadMCPServer().Close() })
			thread, token := remoteMCPThread(t, app, tc.provider)
			app.sessionManager().put(thread.ID, session{Token: token, Provider: tc.provider, ToolCaller: tc.caller})
			servers, err := app.threadMCPServer().RegisterThread(thread.ID, token, threadMCPAccess{ThreadID: thread.ID, SessionToken: token, Posts: true})
			if err != nil {
				t.Fatal(err)
			}
			endpoint := servers[threadMCPName].(map[string]any)["url"].(string)
			router := triage.NewRouter(app.triageRouterConfig(app.store))
			app.setTriageRouter(router)
			router.MarkThreadActive(thread.ID, token)
			router.AdmitPostsSession(thread.ID, token)
			info, err := json.Marshal(provider.SessionInfo{SessionID: "root"})
			if err != nil {
				t.Fatal(err)
			}
			// The main agent's call's tool row, which places a Codex call.
			row := outputCallFrame(thread.ID, token, "call-main")
			for _, evt := range []provider.ProviderEvent{
				{Kind: provider.EventInit, Meta: info},
				{Kind: provider.EventTurnStart, TurnIndex: 1, TurnID: "turn-1"},
				{Kind: row.Kind, ItemID: row.ItemID, ItemType: row.ItemType, Meta: row.Meta},
			} {
				evt.ThreadID, evt.SessionToken, evt.Timestamp = thread.ID, token, time.Now()
				if err := router.Handle(evt); err != nil {
					t.Fatal(err)
				}
			}
			for name, meta := range tc.refused {
				want := notMain
				if _, err := tc.caller(json.RawMessage(mustJSON(t, meta))); errors.Is(err, provider.ErrNoToolCaller) {
					want = noCaller
				}
				for _, tool := range threadtools.PostsToolNames {
					args := map[string]any{"text": "x"}
					if tool == threadtools.ToolQuiet {
						args = map[string]any{}
						want = strings.Replace(want, "Nothing was posted", "The turn was not ended", 1)
					}
					refused, text := postsToolCall(t, endpoint, tool, args, meta)
					if !refused || text != "["+postRefusedCode+"] "+want {
						t.Errorf("%s by %s: refused %v, %s; want %s", tool, name, refused, text, want)
					}
				}
			}
			if refused, text := postsToolCall(t, endpoint, threadtools.ToolPost, map[string]any{"text": "Done."}, tc.main); refused || text != `{"posted":true}` {
				t.Fatalf("the main agent's post: refused %v, %s", refused, text)
			}
			if posts := postsOf(t, app, thread.ID); len(posts) != 1 || posts[0].Summary != "Done." {
				t.Fatalf("posts %+v, want the main agent's only", posts)
			}
		})
	}
}
