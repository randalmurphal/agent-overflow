package triage

import (
	"slices"
	"testing"
)

// A concurrent admission sees the entire reservation before publication.
func TestQueuedFlushItemsCoverReservedHead(t *testing.T) {
	t.Parallel()
	r, _, _ := newTestRouter(t)
	check := func(want ...string) {
		t.Helper()
		var got []string
		for _, item := range r.QueuedFlushItems("t1") {
			got = append(got, item.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("snapshot %v, want %v", got, want)
		}
	}
	r.SetFlushDispatcher(func(threadID string, batch []QueuedFlushItem) {
		check("a", "b")
		r.RegisterQueueItem(threadID, makeQueueItem("c", "held"))
		check("a", "b", "c")
		r.SettleFlushGroup(threadID, batch)
		check("c")
	})
	r.RegisterQueueItem("t1", makeQueueItem("a", "first"))
	r.RegisterQueueItem("t1", makeQueueItem("b", "second"))
	if !r.FlushQueuedItems("t1") {
		t.Fatal("no dispatch")
	}
	check("c")
}
