package sessionimport

import (
	"encoding/json"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// No session Agent Overflow ran is offered for import
// (store.ListImportedSessionRefs), an assistant's included, so an imported
// session's text is nobody's posts: tags in it stay as the text they are, in
// one unmarked row, however the provider delivered the block.
func TestImportedPostTagsStayText(t *testing.T) {
	const text = "Before\n<ao:post needs=\"review\">\nShipped.\n</ao:post>\n<ao:quiet/>"
	workspace := t.TempDir()
	st := newTestStore(t)
	thread := seedThread(t, st, testThreadID, "claude", workspace)
	events := []provider.ProviderEvent{
		{Kind: provider.EventTurnStart, ThreadID: testThreadID, Timestamp: at(0)},
		{Kind: provider.EventUserText, ThreadID: testThreadID, Content: "Go.",
			Meta: json.RawMessage(`{"provider_item_id":"user-uuid-1"}`), Timestamp: at(1)},
		{Kind: provider.EventTextDelta, ThreadID: testThreadID, ItemID: "msg_1#0", Content: text, Role: "assistant", ContentPresent: true, Timestamp: at(2)},
		{Kind: provider.EventContentBlockStop, ThreadID: testThreadID, ItemID: "msg_2", Content: text, ContentPresent: true,
			Meta: json.RawMessage(`{"blockType":"text"}`), Timestamp: at(3)},
		{Kind: provider.EventTurnComplete, ThreadID: testThreadID, Timestamp: at(10),
			TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}},
	}
	if warnings := buildAndApply(t, st, thread, importEvents(events)); len(warnings) > 0 {
		t.Fatalf("import warnings: %+v", warnings)
	}
	items, err := st.ListItems(testThreadID)
	if err != nil {
		t.Fatal(err)
	}
	prose := 0
	for _, item := range items {
		if item.Kind != kindAssistantText {
			continue
		}
		prose++
		if item.Summary != text || item.Posts != store.PostsNone {
			t.Errorf("row %s = %q (posts %d), want the text as it is", item.ID, item.Summary, item.Posts)
		}
	}
	if prose != 2 {
		t.Fatalf("%d prose rows, want one per block", prose)
	}
	stored, err := st.GetThread(testThreadID)
	if err != nil || stored.Attention != nil {
		t.Fatalf("the import raised %+v, %v", stored.Attention, err)
	}
}
