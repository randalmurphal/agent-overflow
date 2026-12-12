package threadtools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func postsCaller() Caller {
	caller := localCaller()
	caller.Posts = true
	return caller
}

// A posts session alone has the posts tools: listed after
// thread_attention, known for approval, and dispatched only for a posts
// caller. Any other caller is told there is no such tool.
func TestOnlyAPostsSessionHasThePostsTools(t *testing.T) {
	server := New(newFakeApp("Laptop"))
	for _, posts := range []bool{false, true} {
		shape := soloShape()
		shape.Posts = posts
		var names []string
		for _, tool := range server.Tools(shape) {
			names = append(names, tool["name"].(string))
		}
		at := slices.Index(names, "thread_attention")
		listed := at >= 0 && len(names) > at+2 && names[at+1] == ToolPost && names[at+2] == ToolQuiet
		if listed != posts || slices.Contains(names, ToolPost) != posts {
			t.Fatalf("posts=%v: tools %v", posts, names)
		}
	}
	for _, name := range PostsToolNames {
		if !IsKnownTool(name) {
			t.Errorf("%s is not known", name)
		}
		message := callErr(t, server, localCaller(), name, `{"text":"hi"}`, CodeInvalidRequest)
		if want := `There is no tool named "` + name + `"`; len(message) < len(want) || message[:len(want)] != want {
			t.Errorf("%s from a session that is not a posts session: %q", name, message)
		}
	}
}

// A post hands the app its text as written and its needs; a quiet end
// hands it nothing.
// The arguments are checked first, and a forwarded call is refused.
func TestThePostsToolsHandTheAppTheCall(t *testing.T) {
	app := newFakeApp("Laptop")
	server := New(app)
	caller := postsCaller()
	caller.Meta = json.RawMessage(`{"threadId":"root"}`)
	if _, err := server.Call(context.Background(), caller, ToolPost, json.RawMessage(`{"text":"    go test ./...\nDone. ","needs":" review "}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Call(context.Background(), caller, ToolQuiet, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if len(app.posts) != 2 || app.posts[0].call != (PostCall{Text: "    go test ./...\nDone. ", Needs: "review"}) || !app.posts[1].quiet ||
		string(app.posts[0].caller.Meta) != `{"threadId":"root"}` {
		t.Fatalf("posts %+v", app.posts)
	}
	for args, want := range map[string]string{
		`{}`:                          "text is required: what the user should see.",
		`{"text":"  "}`:               "text is required: what the user should see.",
		`{"text":"x","needs":"soon"}`: "needs must be one of decision, review, problem or none.",
	} {
		if got := callErr(t, server, caller, ToolPost, args, CodeInvalidRequest); got != want {
			t.Errorf("%s: %q, want %q", args, got, want)
		}
	}
	callErr(t, server, caller, ToolQuiet, `{"why":"x"}`, CodeInvalidRequest)
	for name, args := range map[string]string{ToolPost: `{"text":"x"}`, ToolQuiet: `{}`} {
		_, err := server.CallForwarded(context.Background(), caller, name, json.RawMessage(args))
		if err == nil || !strings.Contains(err.Error(), "never forwarded") {
			t.Errorf("forwarded %s: %v, want it refused as forwarded", name, err)
		}
	}
	if len(app.posts) != 2 {
		t.Fatalf("a refused call reached the app: %+v", app.posts)
	}
}

// The posts tools are one set: their schemas are named by PostsToolNames,
// in order, and IsPostsTool answers for exactly those names.
func TestThePostsToolSchemasAreThePostsTools(t *testing.T) {
	var names []string
	for _, tool := range PostsTools() {
		names = append(names, tool["name"].(string))
	}
	if !slices.Equal(names, PostsToolNames) {
		t.Fatalf("posts schemas %v, names %v", names, PostsToolNames)
	}
	for _, name := range PostsToolNames {
		if !IsPostsTool(name) {
			t.Errorf("%s is not a posts tool", name)
		}
	}
	for _, name := range ToolNames {
		if IsPostsTool(name) {
			t.Errorf("%s is a posts tool", name)
		}
	}
}
