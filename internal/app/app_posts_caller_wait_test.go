package app

import (
	"encoding/json"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtools"
)

// A Claude CLI writes an output call's tool_use frame to its stdout and
// then makes the call over HTTP, so the call can reach the app while the
// frame is still in the pipe. These tests hold the frame, make the call,
// and deliver the frame through the thread's provider event queue only
// once the call waits in the router: the event path must handle it while
// the call waits, and the call is then answered by it.

// outputCallFrame is the frame that opens output call toolUse of the
// session token of threadID as the main agent's.
func outputCallFrame(threadID, token, toolUse string) provider.ProviderEvent {
	return provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: threadID, SessionToken: token, ItemID: toolUse,
		ItemType: "mcp__ao-thread-tools__thread_post", Timestamp: time.Now(),
		Meta: json.RawMessage(`{"toolName":"MCP/thread_post","input":{},"mcp":{"server":"ao-thread-tools","tool":"thread_post"}}`),
	}
}

// deliverFrame hands evt to its thread's provider event queue, which the
// router handles as it handles a live frame.
func deliverFrame(t *testing.T, app *App, evt provider.ProviderEvent) {
	t.Helper()
	app.providerEvents.enqueue(evt.ThreadID, evt, func(evt provider.ProviderEvent) {
		if err := app.triageRouter().Handle(evt); err != nil {
			t.Errorf("handle %s: %v", evt.ItemID, err)
		}
	})
}

type postAnswer struct {
	refused bool
	text    string
}

// postInBackground makes a post under toolUse on endpoint on its own
// goroutine.
func postInBackground(t *testing.T, endpoint, toolUse string) <-chan postAnswer {
	answered := make(chan postAnswer, 1)
	go func() {
		refused, text := postsToolCall(t, endpoint, threadtools.ToolPost, map[string]any{"text": "posted under " + toolUse}, claudeCallMeta(toolUse))
		answered <- postAnswer{refused, text}
	}()
	return answered
}

// awaitWaiting returns once n output calls of threadID wait to be placed,
// and fails if a call is answered first.
func awaitWaiting(t *testing.T, waits <-chan string, threadID string, n int, answers ...<-chan postAnswer) {
	t.Helper()
	for n > 0 {
		waitfor.Until(t, "an output call to wait for its frame", func() bool {
			for _, answered := range answers {
				select {
				case got := <-answered:
					t.Fatalf("a call was answered %+v before its frame", got)
				default:
				}
			}
			select {
			case id := <-waits:
				if id == threadID {
					n--
				}
				return true
			default:
				return false
			}
		})
	}
}

// awaitPosted waits for answered and fails unless it is a written post.
func awaitPosted(t *testing.T, what string, answered <-chan postAnswer) {
	t.Helper()
	var got postAnswer
	waitfor.Until(t, what+" to be answered", func() bool {
		select {
		case got = <-answered:
			return true
		default:
			return false
		}
	})
	if got.refused || got.text != `{"posted":true}` {
		t.Fatalf("%s was answered %+v", what, got)
	}
}

// postsCallerWaits reports the thread of each output call that starts to
// wait for its frame.
func postsCallerWaits(app *App) <-chan string {
	waits := make(chan string, 16)
	app.triageRouter().SetPostsCallerWaitHook(func(threadID string) { waits <- threadID })
	return waits
}

// A post whose frame is still in the pipe waits for it, the event queue
// handles the frame meanwhile, and the post is then written.
func TestAPostWaitsForTheFrameStillInThePipe(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, token, endpoint := postsToolsThread(t, app)
	waits := postsCallerWaits(app)
	answered := postInBackground(t, endpoint, "toolu_in_pipe")
	awaitWaiting(t, waits, thread.ID, 1, answered)
	deliverFrame(t, app, outputCallFrame(thread.ID, token, "toolu_in_pipe"))
	awaitPosted(t, "the post", answered)
	if n := len(postsOf(t, app, thread.ID)); n != 1 {
		t.Fatalf("posts %d, want 1", n)
	}
}

// Two calls of one session wait at once, and each is answered by its own
// frame, in the order the frames arrive.
func TestTwoCallsOfOneSessionWaitAtOnce(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, token, endpoint := postsToolsThread(t, app)
	waits := postsCallerWaits(app)
	first := postInBackground(t, endpoint, "toolu_first")
	second := postInBackground(t, endpoint, "toolu_second")
	awaitWaiting(t, waits, thread.ID, 2, first, second)
	deliverFrame(t, app, outputCallFrame(thread.ID, token, "toolu_second"))
	awaitPosted(t, "the second post", second)
	select {
	case got := <-first:
		t.Fatalf("the first post was answered %+v by another call's frame", got)
	default:
	}
	deliverFrame(t, app, outputCallFrame(thread.ID, token, "toolu_first"))
	awaitPosted(t, "the first post", first)
	if n := len(postsOf(t, app, thread.ID)); n != 2 {
		t.Fatalf("posts %d, want 2", n)
	}
}

// A call waiting on one thread holds up nothing of another: that thread's
// frames are handled and its posts written while the first waits.
func TestACallWaitingOnOneThreadHoldsUpNoOther(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	waiting, waitingToken, waitingEndpoint := postsToolsThread(t, app)
	other, otherToken, otherEndpoint := postsToolsThreadOn(t, app, app.triageRouter())
	waits := postsCallerWaits(app)
	held := postInBackground(t, waitingEndpoint, "toolu_held")
	awaitWaiting(t, waits, waiting.ID, 1, held)

	if refused, text := postsToolCall(t, otherEndpoint, threadtools.ToolPost, map[string]any{"text": "placed"}, claudeCallMeta("toolu_main")); refused {
		t.Fatalf("the other thread's placed post: %s", text)
	}
	deliverFrame(t, app, outputCallFrame(other.ID, otherToken, "toolu_other"))
	if err := app.providerEvents.drain(other.ID); err != nil {
		t.Fatal(err)
	}
	if refused, text := postsToolCall(t, otherEndpoint, threadtools.ToolPost, map[string]any{"text": "after its frame"}, claudeCallMeta("toolu_other")); refused {
		t.Fatalf("the other thread's post after its frame: %s", text)
	}
	if n := len(postsOf(t, app, other.ID)); n != 2 {
		t.Fatalf("the other thread's posts %d, want 2", n)
	}
	select {
	case got := <-held:
		t.Fatalf("the waiting post was answered %+v by another thread", got)
	default:
	}

	deliverFrame(t, app, outputCallFrame(waiting.ID, waitingToken, "toolu_held"))
	awaitPosted(t, "the waiting post", held)
}
