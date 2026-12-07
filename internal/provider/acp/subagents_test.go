package acp

import (
	"encoding/json"
	"sync"
	"testing"

	"agent-overflow/internal/provider"
)

func newResumeTestSession(t *testing.T) (*Session, *resumeSubagentFlavor) {
	t.Helper()
	fl := &resumeSubagentFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		claimResult:   true,
		prepareFound:  true,
		prepareInfo: SubagentResumeInfo{
			ChildID:          "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
			TranscriptRootID: "call_launch_1",
			Prompt:           "Continue.",
		},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-parent"
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	return s, fl
}

var sendMessageStart = ToolCallUpdate{
	ToolCallID: "call_send_1",
	Name:       "send_message",
	Status:     "in_progress",
	RawInput:   json.RawMessage(`{"Recipient":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","Message":"Continue."}`),
}

// A repeated tool start replaces the prepared resume and releases the
// previous handle without holding Session.mu: Release belongs to the
// flavor and may block or call back into the session.
func TestRepeatedToolStartReleasesReplacedResumeOutsideLock(t *testing.T) {
	t.Parallel()
	s, fl := newResumeTestSession(t)
	var heldOnRelease bool
	fl.onRelease = func() {
		if s.mu.TryLock() {
			s.mu.Unlock()
			return
		}
		heldOnRelease = true
	}

	start := sendMessageStart
	s.handleToolCallStart(&start, "")
	first := fl.lastHandle
	start = sendMessageStart
	s.handleToolCallStart(&start, "")

	if first == nil || first == fl.lastHandle {
		t.Fatal("expected a fresh resume handle per tool start")
	}
	if first.released.Load() != 1 {
		t.Fatalf("replaced handle Release calls = %d, want 1", first.released.Load())
	}
	if heldOnRelease {
		t.Fatal("replaced resume handle released while Session.mu was held")
	}
}

// A completion that the closed watcher group refuses still releases the
// claimed resume handle and starts no watch.
func TestRefusedSubagentWatchReleasesResumeHandle(t *testing.T) {
	t.Parallel()
	s, fl := newResumeTestSession(t)
	watched := make(chan SubagentLaunchContext, 1)
	fl.watchedCh = watched

	start := sendMessageStart
	s.handleToolCallStart(&start, "")
	s.subagentWatchers.Stop()
	done := sendMessageStart
	done.Status = "completed"
	s.handleToolCallComplete(&done, "")

	if fl.lastHandle.released.Load() != 1 {
		t.Fatalf("resume handle Release calls = %d, want 1", fl.lastHandle.released.Load())
	}
	select {
	case launch := <-watched:
		t.Fatalf("watch started after the group was stopped: %+v", launch)
	default:
	}
}
