package store

import "testing"

// A cut that keeps nothing of the provider history clears the session
// reference and the lazy-fork pin in the cut's own transaction, and
// reports whether the reference changed. A cut it refuses leaves both.
func TestAFreshCutClearsTheSessionWithItsTruncation(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendTurns(t, s, "T", 0, 2)
	if err := s.SetThreadForkResume("T", "", "source-session", "leaf-uuid"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := s.DeleteConversationFromItemStartingFresh(mustLiveSession(t, s, "T"), "no-such-row"); err == nil {
		t.Fatal("a cut at a row the thread does not hold was accepted")
	}
	if got := mustGetThread(t, s, "T"); got.PendingForkRef != "source-session" || got.PendingForkResumeAt != "leaf-uuid" {
		t.Fatalf("a refused cut left pin (%q, %q); want it kept", got.PendingForkRef, got.PendingForkResumeAt)
	}
	_, _, changed, _, err := s.DeleteConversationFromItemStartingFresh(mustLiveSession(t, s, "T"), "T-1-0")
	if err != nil || changed {
		t.Fatalf("a fresh cut of a thread with no session ref = (changed %v, %v); want no ref change", changed, err)
	}
	if got := mustGetThread(t, s, "T"); got.SessionRef != "" || got.PendingForkRef != "" || got.PendingForkResumeAt != "" {
		t.Fatalf("after a fresh cut: ref %q, pin (%q, %q); want all cleared", got.SessionRef, got.PendingForkRef, got.PendingForkResumeAt)
	}
	if _, err := s.UpdateSessionRef("T", "live-session"); err != nil {
		t.Fatal(err)
	}
	if _, _, changed, _, err := s.DeleteConversationFromItemStartingFresh(mustLiveSession(t, s, "T"), "T-0-1"); err != nil || !changed {
		t.Fatalf("a fresh cut of a thread with a session ref = (changed %v, %v); want the ref changed", changed, err)
	}
	if got := mustGetThread(t, s, "T"); got.SessionRef != "" {
		t.Fatalf("after a fresh cut: ref %q; want cleared", got.SessionRef)
	}
}

func mustGetThread(t *testing.T, s *Store, id string) Thread {
	t.Helper()
	thread, err := s.GetThread(id)
	if err != nil {
		t.Fatal(err)
	}
	return thread
}
