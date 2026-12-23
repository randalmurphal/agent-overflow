package app

import (
	"slices"
	"testing"

	"agent-overflow/internal/store"
)

// A thread's output texts leave out a posts turn's folded prose and a post
// Claude discarded, which the timeline still shows.
func TestThreadAssistantTextsLeaveOutADiscardedPost(t *testing.T) {
	t.Parallel()
	a := newTestAppWithStore(t)
	if err := a.store.CreateThread(store.Thread{ID: "worker", Provider: "claude", Title: "Worker", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	const response = `{"api_message_id":"msg_1"}`
	for index, item := range []store.Item{
		{ID: "folded", Kind: "assistant_text", Posts: store.PostsTurn},
		{ID: "kept", Kind: "assistant_text", Posts: store.PostsPost, Meta: response},
		{ID: "discarded", Kind: "assistant_text", Posts: store.PostsPost, Meta: response},
		{ID: store.AbandonedBlocksRecordID(0, "", "msg_1"), Kind: "notification", ToolName: store.AbandonedBlocksNotificationKind,
			Meta: `{"kind":"abandoned_blocks","api_message_id":"msg_1","item_ids":["discarded"]}`},
	} {
		item.ThreadID, item.ItemIndex, item.Role, item.Status, item.Summary, item.CreatedAt = "worker", index, "assistant", "completed", item.ID, 1
		if err := a.store.InsertItem(item); err != nil {
			t.Fatalf("insert %s: %v", item.ID, err)
		}
	}
	texts, err := a.threadAssistantTexts("worker")
	if err != nil || !slices.Equal(texts, []string{"kept"}) {
		t.Fatalf("texts = %q (%v), want the kept post alone", texts, err)
	}
}
