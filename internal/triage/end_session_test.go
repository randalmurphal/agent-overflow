package triage

import (
	"testing"

	"agent-overflow/internal/provider"
)

// EndSession drops the session's state and stops the thread, as
// CleanupThread does, and keeps the messages queued for the thread, which
// CleanupThread drops. The next session's start admits the thread again,
// and only its own frames.
func TestEndSessionKeepsTheThreadsQueue(t *testing.T) {
	t.Parallel()
	for _, keep := range []bool{true, false} {
		router, _, _ := newTestRouter(t)
		router.MarkThreadActive("t1", "session-1")
		router.AdmitPostsSession("t1", "session-1")
		router.RegisterQueueItem("t1", QueuedFlushItem{ID: "queue:1", Message: "after the switch"})
		if keep {
			router.EndSession("t1")
		} else {
			router.CleanupThread("t1")
		}
		if got := router.HasQueuedFlushItems("t1"); got != keep {
			t.Fatalf("keep=%v: the queue held its message = %v", keep, got)
		}
		router.mu.Lock()
		st := router.threads["t1"]
		posts := st != nil && st.postsSession
		refused := router.frameRefusalLocked(frameOf("t1", "session-1"))
		router.mu.Unlock()
		if posts {
			t.Fatalf("keep=%v: the ended session's posts admission outlived it", keep)
		}
		if refused == "" {
			t.Fatalf("keep=%v: a frame of the ended session is admitted", keep)
		}
		router.MarkThreadActive("t1", "session-2")
		router.mu.Lock()
		next, old := router.frameRefusalLocked(frameOf("t1", "session-2")), router.frameRefusalLocked(frameOf("t1", "session-1"))
		router.mu.Unlock()
		if next != "" || old == "" {
			t.Fatalf("keep=%v: after the next start, its frame refused %q and the ended session's %q", keep, next, old)
		}
		if got := router.HasQueuedFlushItems("t1"); got != keep {
			t.Fatalf("keep=%v: the next start changed the queue to %v", keep, got)
		}
	}
}

// frameOf is a provider frame of session's session of threadID.
func frameOf(threadID, session string) provider.ProviderEvent {
	return provider.ProviderEvent{Kind: provider.EventTextDelta, ThreadID: threadID, SessionToken: session}
}

// The sends a provider retired unrun are the thread's: EndSession keeps
// them for the restore that returns them to the composer, and
// CleanupThread drops them.
func TestEndSessionKeepsTheUndeliveredSends(t *testing.T) {
	t.Parallel()
	for _, keep := range []bool{true, false} {
		router, _, _ := newTestRouter(t)
		router.MarkThreadActive("t1", "session-1")
		router.ReaddUndeliveredSends("t1", []UnconfirmedFlushItem{{UserItemID: "user:unrun", Message: "never ran"}})
		if keep {
			router.EndSession("t1")
		} else {
			router.CleanupThread("t1")
		}
		if got := len(router.PeekUndeliveredSends("t1")); got != map[bool]int{true: 1, false: 0}[keep] {
			t.Fatalf("keep=%v: %d undelivered sends after the session ended", keep, got)
		}
	}
}
