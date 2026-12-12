package app

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
)

// TestShowFoldsAPostsTurnsTextAndKeepsItsPost: a posts turn's text that is
// not a post is an activity_text, whose body only include activity reads;
// its post stays an assistant message, and a thread with no posts rows
// reads its assistant text as it always has.
func TestShowFoldsAPostsTurnsTextAndKeepsItsPost(t *testing.T) {
	t.Parallel()
	f := newThreadToolsFixture(t)
	posts := f.thread(t, "posts-show")
	working := textItem("p-working", "assistant_text", "looking at the logs")
	working.Posts = store.PostsTurn
	post := textItem("p-post", "assistant_text", "the build is fixed")
	post.Posts = store.PostsPost
	f.turn(t, posts.ID, 0, 1_000, textItem("p-ask", "user_text", "fix the build"), working, post)
	plain := f.thread(t, "plain-show")
	f.turn(t, plain.ID, 0, 1_000, textItem("o-ask", "user_text", "fix the build"), textItem("o-answer", "assistant_text", "the build is fixed"))

	read := func(threadID string, include ...string) map[string]threadtools.Item {
		t.Helper()
		bounds, err := f.adapter.ResolveWindow(t.Context(), threadtools.WindowQuery{ThreadID: threadID, Kind: threadtools.WindowAll})
		if err != nil {
			t.Fatal(err)
		}
		page, err := f.adapter.Transcript(t.Context(), threadtools.TranscriptQuery{
			ThreadID: threadID, From: bounds.From, To: bounds.To, Limit: 10, Include: include,
		})
		if err != nil {
			t.Fatal(err)
		}
		items := map[string]threadtools.Item{}
		for _, item := range page.Items {
			items[item.ID] = item
		}
		return items
	}

	folded := read(posts.ID)
	if got := folded["p-working"]; got.Kind != "activity_text" || got.Role != "activity" || got.Text != "" || got.Size == 0 {
		t.Errorf("a posts turn's other text = %+v, want a bodiless activity_text with its size", got)
	}
	if got := folded["p-post"]; got.Kind != "assistant_text" || got.Role != "assistant" || got.Text != "the build is fixed" {
		t.Errorf("a post = %+v, want an assistant message with its text", got)
	}
	if got := read(posts.ID, threadtools.IncludeActivity)["p-working"]; got.Text != "looking at the logs" {
		t.Errorf("include activity read %+v, want the text", got)
	}
	if got := read(plain.ID)["o-answer"]; got.Kind != "assistant_text" || got.Role != "assistant" || got.Text != "the build is fixed" {
		t.Errorf("an ordinary thread's answer = %+v, want it read as before", got)
	}
}

// A posts thread read page by page through thread_show's cursor shows
// each post once and no activity text, and an export writes a post the
// page clipped whole, with its activity text only under include all.
func TestAPostsThreadPagesAndExportsByItsPosts(t *testing.T) {
	t.Parallel()
	f := newThreadToolsFixture(t)
	caller := f.thread(t, "posts-reader")
	thread := f.thread(t, "posts-paged")
	const turns = 4
	for turn := range turns {
		working := textItem(fmt.Sprintf("w%d", turn), "assistant_text", fmt.Sprintf("working %d ", turn)+strings.Repeat("w", 300))
		working.Posts = store.PostsTurn
		post := textItem(fmt.Sprintf("p%d", turn), "assistant_text", fmt.Sprintf("posted %d ", turn)+strings.Repeat("p", 300))
		post.Posts = store.PostsPost
		f.turn(t, thread.ID, turn, int64(1_000*(turn+1)), textItem(fmt.Sprintf("u%d", turn), "user_text", fmt.Sprintf("ask %d", turn)), working, post)
	}
	big := textItem("p-big", "assistant_text", "big post "+strings.Repeat("b", threadtools.MaxItemBytes+4096))
	big.Posts = store.PostsPost
	bigWorking := textItem("w-big", "assistant_text", "big working")
	bigWorking.Posts = store.PostsTurn
	f.turn(t, thread.ID, turns, 9_000, textItem("u-big", "user_text", "ask big"), bigWorking, big)

	server := f.app.threadToolsServer()
	who := threadtools.Caller{ThreadID: caller.ID}
	var pages []string
	ended := false
	args := `{"thread_id":"` + thread.ID + `","window":"all","max_bytes":1024}`
	for len(pages) < 20 {
		answer, err := server.Call(t.Context(), who, "thread_show", json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(answer)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(encoded, &result); err != nil {
			t.Fatal(err)
		}
		text, _ := result["transcript"].(string)
		pages = append(pages, text)
		cursor, _ := result["cursor"].(string)
		if cursor == "" {
			ended = true
			break
		}
		args = `{"thread_id":"` + thread.ID + `","window":"all","max_bytes":1024,"cursor":"` + cursor + `"}`
	}
	if len(pages) < 2 {
		t.Fatalf("the read fit one page; the test needs a cursor: %q", pages)
	}
	if !ended {
		t.Fatalf("the cursor did not end after %d pages", len(pages))
	}
	all := strings.Join(pages, "\n")
	for turn := range turns {
		if n := strings.Count(all, fmt.Sprintf("posted %d ", turn)); n != 1 {
			t.Errorf("post %d shown %d times across %d pages", turn, n, len(pages))
		}
	}
	if n := strings.Count(all, "big post "); n != 1 {
		t.Errorf("the big post shown %d times across %d pages, want once", n, len(pages))
	}
	if strings.Contains(all, "working ") {
		t.Errorf("the pages showed activity text:\n%s", all)
	}

	bounds, err := f.adapter.ResolveWindow(t.Context(), threadtools.WindowQuery{ThreadID: thread.ID, Kind: threadtools.WindowAll})
	if err != nil {
		t.Fatal(err)
	}
	export := func(include ...string) string {
		t.Helper()
		file, err := f.adapter.ExportTranscript(t.Context(), threadtools.ExportQuery{ThreadID: thread.ID, Bounds: bounds, Include: include})
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(file.Path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	plain := export()
	if !strings.Contains(plain, big.Summary) {
		t.Errorf("the export clipped the big post: %d bytes written", len(plain))
	}
	if strings.Contains(plain, "big working") || strings.Contains(plain, "working 0") {
		t.Error("an export without include activity wrote activity text")
	}
	if everything := export(threadtools.IncludeAll); !strings.Contains(everything, "big working") || !strings.Contains(everything, "working 0 ") {
		t.Error("include all left out the activity text")
	}
}

// A request answered by a posts turn reads the turn's post; a posts turn
// with no post answers that it ended without a message, at its turn's end
// and at the thread's rest alike, never with the text it did not post. An
// ordinary turn answers with its last text, as it always has.
func TestAPostsTurnWithNoPostAnswersWithoutAMessage(t *testing.T) {
	t.Parallel()
	f := newThreadToolsFixture(t)
	unposted := f.thread(t, "posts-unposted")
	working := textItem("u-working", "assistant_text", "looking at the logs")
	working.Posts = store.PostsTurn
	f.turn(t, unposted.ID, 0, 1_000, textItem("u-ask", "user_text", "fix the build"), working)
	posted := f.thread(t, "posts-posted")
	before := textItem("q-working", "assistant_text", "looking at the logs")
	before.Posts = store.PostsTurn
	post := textItem("q-post", "assistant_text", "the build is fixed")
	post.Posts = store.PostsPost
	after := textItem("q-after", "assistant_text", "tidying up")
	after.Posts = store.PostsTurn
	f.turn(t, posted.ID, 0, 1_000, textItem("q-ask", "user_text", "fix the build"), before, post, after)
	plain := f.thread(t, "plain-answer")
	f.turn(t, plain.ID, 0, 1_000, textItem("o-ask", "user_text", "fix the build"), textItem("o-answer", "assistant_text", "the build is fixed"))

	for threadID, want := range map[string]string{
		unposted.ID: "That thread's turn ended without a message.",
		posted.ID:   "the build is fixed",
		plain.ID:    "the build is fixed",
	} {
		atEnd, err := f.app.turnSettlement(threadID, store.Turn{ThreadID: threadID, TurnIndex: 0, StopReason: "end_turn"})
		if err != nil {
			t.Fatal(err)
		}
		atRest, err := f.app.restAnswer(threadID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if string(atEnd.Answer) != want || string(atRest.Answer) != want {
			t.Errorf("%s answered %q at its end and %q at rest, want %q", threadID, atEnd.Answer, atRest.Answer, want)
		}
	}
}
