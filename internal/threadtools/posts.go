package threadtools

import (
	"context"
	"encoding/json"
	"slices"
)

// thread_post and thread_quiet: how a posts session's main agent ends its
// turn, with text the user sees or with nothing. They are served only to a
// posts session (Shape.Posts, Caller.Posts) and run on the caller's own
// computer, so a forwarded call is refused. Who may call them, and into
// which turn, is the App's to decide (App.Post, App.EndTurnQuiet).

// The attention kinds a post's needs raises the thread's flag with, and
// AttentionNone, which lowers it. The store keeps the same three
// (store.AttentionDecision and the rest).
const (
	AttentionDecision = "decision"
	AttentionReview   = "review"
	AttentionProblem  = "problem"
	AttentionNone     = "none"
)

// PostsToolNames are the tools a posts session has beside ToolNames, in
// the order Tools lists them.
var PostsToolNames = []string{ToolPost, ToolQuiet}

// PostCall is one post: Text the user sees, and Needs, one of the
// attention kinds to flag the thread, AttentionNone to lower its flag, or
// empty to leave the flag as it is.
type PostCall struct {
	Text  string
	Needs string
}

type postArgs struct {
	Text  string `json:"text"`
	Needs string `json:"needs"`
}

type postResult struct {
	Posted bool `json:"posted"`
}

type quietResult struct {
	Quiet bool   `json:"quiet"`
	Note  string `json:"note,omitempty"`
}

// postDescription and quietDescription are what a model reads of the
// posts tools. quietNote is a quiet end's result: a model handed a bare
// result calls thread_quiet again instead of ending its turn.
const (
	postDescription  = "Post text to the user; only posts reach them. needs raises the thread flag; none clears it."
	quietDescription = "Show nothing this turn. Call once, then stop."
	quietNote        = "Stop now; do not call again."
)

// PostsTools are the schemas of the posts tools.
func PostsTools() []map[string]any {
	return []map[string]any{postSchema(), quietSchema()}
}

func postSchema() map[string]any {
	properties := map[string]any{
		"text":  map[string]any{"type": "string"},
		"needs": map[string]any{"type": "string", "enum": []string{AttentionDecision, AttentionReview, AttentionProblem, AttentionNone}},
	}
	return tool(ToolPost, postDescription, properties, "text")
}

func quietSchema() map[string]any {
	return tool(ToolQuiet, quietDescription, map[string]any{})
}

// IsPostsTool reports whether name is a posts tool: one that ends a posts
// turn's silence, and the tools a posts session keeps while thread tools
// are off.
func IsPostsTool(name string) bool {
	return slices.Contains(PostsToolNames, name)
}

func (c *session) post(ctx context.Context, raw json.RawMessage) (any, error) {
	var args postArgs
	if err := decode(raw, &args); err != nil {
		return nil, err
	}
	if Forwarded(ctx) {
		return nil, invalidf("thread_post posts to the calling thread on its own computer and is never forwarded.")
	}
	// The text is shown as written: leading spaces can make a code block.
	call := PostCall{Text: args.Text, Needs: trim(args.Needs)}
	if trim(call.Text) == "" {
		return nil, invalidf("text is required: what the user should see.")
	}
	switch call.Needs {
	case "", AttentionDecision, AttentionReview, AttentionProblem, AttentionNone:
	default:
		return nil, invalidf("needs must be one of decision, review, problem or none.")
	}
	if err := c.app.Post(ctx, c.caller, call); err != nil {
		return nil, err
	}
	return postResult{Posted: true}, nil
}

func (c *session) quiet(ctx context.Context, raw json.RawMessage) (any, error) {
	if err := decode(raw, &struct{}{}); err != nil {
		return nil, err
	}
	if Forwarded(ctx) {
		return nil, invalidf("thread_quiet ends the calling thread's turn on its own computer and is never forwarded.")
	}
	if err := c.app.EndTurnQuiet(ctx, c.caller); err != nil {
		return nil, err
	}
	return quietResult{Quiet: true, Note: quietNote}, nil
}
