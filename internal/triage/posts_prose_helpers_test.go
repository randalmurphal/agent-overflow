package triage

import (
	"encoding/json"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// postText is a block that is one post of text.
func postText(text string) string { return "<ao:post>\n" + text + "\n</ao:post>\n" }

const quietText = "<ao:quiet/>\n"

// proseDelta is a chunk of t1's root prose block id.
func proseDelta(token, id, text string) provider.ProviderEvent {
	return provider.ProviderEvent{Kind: provider.EventTextDelta, ThreadID: "t1", SessionToken: token, ItemID: id, Content: text, Timestamp: time.Now()}
}

// proseStop ends t1's root prose block id with no text of its own, as
// Claude's and agy's block ends do.
func proseStop(token, id string) provider.ProviderEvent {
	return provider.ProviderEvent{Kind: provider.EventContentBlockStop, ThreadID: "t1", SessionToken: token, ItemID: id, Timestamp: time.Now()}
}

// proseFinal ends t1's root prose block id with its authoritative text, as
// a Codex item's completion does.
func proseFinal(token, id, text string) provider.ProviderEvent {
	evt := proseStop(token, id)
	evt.Content, evt.ContentPresent = text, true
	evt.Meta = json.RawMessage(`{"blockType":"text"}`)
	return evt
}

func proseEvents(token, id, text string) []provider.ProviderEvent {
	return []provider.ProviderEvent{proseDelta(token, id, text), proseStop(token, id)}
}

// proseAs streams text as t1's whole root prose block id in session "s".
func proseAs(t *testing.T, r *Router, id, text string) {
	t.Helper()
	handleAll(t, r, proseEvents("s", id, text)...)
}

func postAs(t *testing.T, r *Router, id, text string) {
	t.Helper()
	proseAs(t, r, id, postText(text))
}

func quietAs(t *testing.T, r *Router, id string) {
	t.Helper()
	proseAs(t, r, id, quietText)
}

// resumeProse starts a content block, which continues a soft-closed turn.
func resumeProse(t *testing.T, r *Router, token string) {
	t.Helper()
	handleAll(t, r, provider.ProviderEvent{Kind: provider.EventContentBlockStart, ThreadID: "t1", SessionToken: token,
		Meta: json.RawMessage(`{"index":0,"blockType":"text"}`), Timestamp: time.Now()})
}

func reportedPosts(r *Router, turn int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state("t1").postsTurns[turn].reported
}

// proseRowsOf are t1's stored assistant text rows once its settles ended.
func proseRowsOf(t *testing.T, r *Router, st *store.Store) []store.Item {
	t.Helper()
	r.waitThreadSettles("t1")
	var rows []store.Item
	for _, item := range mustListItems(t, st, "t1") {
		if item.Kind == itemKindAssistantText {
			rows = append(rows, item)
		}
	}
	return rows
}
