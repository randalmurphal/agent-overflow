package triage

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// A Codex agent's command is live work of its own once the agent yielded it
// to the background or stopped running: the tray lists it under the agent's
// spawn, every gate on ending the session counts it, and a Stop names the
// agent thread that runs it. It stops being live work when Codex reports it
// complete or its agent's thread closes.

// agentCommandEvent is a frame of the command itemID that the agent thread
// agentThreadID runs under the spawn spawnID.
func agentCommandEvent(kind provider.EventKind, spawnID, agentThreadID, itemID string, meta json.RawMessage) provider.ProviderEvent {
	return provider.ProviderEvent{
		Kind: kind, ThreadID: "t1", ItemID: itemID, ItemType: "commandExecution",
		TurnID: "child-turn", ParentToolUseID: spawnID, ScopeThreadID: agentThreadID,
		Meta: meta, Timestamp: time.Now(),
	}
}

func handle(t *testing.T, r *Router, evt provider.ProviderEvent) {
	t.Helper()
	if err := r.Handle(evt); err != nil {
		t.Fatalf("handle %s %s: %v", evt.Kind, evt.ItemID, err)
	}
}

func childStatus(t *testing.T, r *Router, spawnID, agentThreadID, status string) {
	t.Helper()
	meta, err := json.Marshal(map[string]any{"agent_path": agentThreadID, "status": status})
	if err != nil {
		t.Fatalf("marshal child status: %v", err)
	}
	handle(t, r, provider.ProviderEvent{
		Kind: provider.EventSubagentStatus, ThreadID: "t1", ItemID: spawnID, Meta: meta, Timestamp: time.Now(),
	})
}

// yieldToBackground is the typed empty write_stdin poll that makes a command
// a background task.
func yieldToBackground(t *testing.T, r *Router, pid string) {
	t.Helper()
	handle(t, r, provider.ProviderEvent{
		Kind: provider.EventTerminalInteraction, ThreadID: "t1", TurnID: "child-turn",
		Meta: terminalInteractionMetaBlob(t, pid, ""), Timestamp: time.Now(),
	})
}

func liveCommandIDs(r *Router) []string {
	var ids []string
	for _, item := range r.ListLiveCodexBackgroundTasks("t1", time.Now().UnixMilli(), 0) {
		ids = append(ids, item.ID)
	}
	return ids
}

// newAgentCommandRouter returns a router whose thread t1 has a running agent
// (thread child-1) under the spawn spawn-1.
func newAgentCommandRouter(t *testing.T) (*Router, *store.Store) {
	t.Helper()
	router, st, _ := newTestRouter(t)
	createCodexBackgroundTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 0)
	seedCodexSpawnCard(t, router, st, "t1", "spawn-1", "child-1")
	childStatus(t, router, "spawn-1", "child-1", "running")
	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 1 {
		t.Fatalf("count with a running agent = %d, want 1", got)
	}
	return router, st
}

func TestCodexAgentCommandIsLiveWorkOnceItsAgentYieldsIt(t *testing.T) {
	router, _ := newAgentCommandRouter(t)

	handle(t, router, agentCommandEvent(provider.EventToolStart, "spawn-1", "child-1", "cmd-1", buildUnifiedExecStartMeta(t, "1000", "sleep 60")))
	// A foreground command is its running agent's work: the agent's row
	// and count stand for it.
	if ids := liveCommandIDs(router); len(ids) != 0 {
		t.Fatalf("a running agent's foreground command is listed: %v", ids)
	}
	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 1 {
		t.Fatalf("count with a running agent's foreground command = %d, want the agent alone", got)
	}
	if _, ok := router.LiveCodexCommandStopTarget("t1", "cmd-1"); ok {
		t.Fatal("a running agent's foreground command has a stop target")
	}

	yieldToBackground(t, router, "1000")
	live := router.ListLiveCodexBackgroundTasks("t1", time.Now().UnixMilli(), 0)
	if len(live) != 1 || live[0].ID != "cmd-1" || live[0].ParentID != "spawn-1" || !live[0].IsBackground {
		t.Fatalf("yielded agent command rows = %+v, want cmd-1 backgrounded under spawn-1", live)
	}
	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 2 {
		t.Fatalf("count = %d, want the agent and its yielded command", got)
	}
	target, ok := router.LiveCodexCommandStopTarget("t1", "cmd-1")
	if !ok || target != (CodexCommandStopTarget{AgentThreadID: "child-1", ProcessID: "1000"}) {
		t.Fatalf("stop target = %+v ok=%v, want process 1000 on child-1", target, ok)
	}

	// The agent's turn ends and its command keeps running: the command
	// alone now holds the session.
	childStatus(t, router, "spawn-1", "child-1", "completed")
	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 1 {
		t.Fatalf("count after the agent finished = %d, want its command", got)
	}
	if ids := router.ThreadIDsWithLiveCodexBackgroundTasks(); !slices.Equal(ids, []string{"t1"}) {
		t.Fatalf("threads with live work = %v, want t1", ids)
	}
	if threads := router.CodexAgentThreadsRunningCommands("t1"); !slices.Equal(threads, []string{"child-1"}) {
		t.Fatalf("agent threads running commands = %v, want child-1", threads)
	}

	handle(t, router, agentCommandEvent(provider.EventToolComplete, "spawn-1", "child-1", "cmd-1", buildUnifiedExecCompleteMeta(t, "completed", "1000", "sleep 60", 0)))
	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 0 {
		t.Fatalf("count after the command completed = %d, want 0", got)
	}
	if ids := router.ThreadIDsWithLiveCodexBackgroundTasks(); len(ids) != 0 {
		t.Fatalf("threads with live work after completion = %v, want none", ids)
	}
}

// An interrupt ends no terminal, so a command its agent never polled
// outlives the turn that started it. It is live work from the moment its
// agent stops, and a background row then, so a Stop can name it.
func TestCodexAgentForegroundCommandIsLiveWorkOnceItsAgentStops(t *testing.T) {
	router, _ := newAgentCommandRouter(t)
	handle(t, router, agentCommandEvent(provider.EventToolStart, "spawn-1", "child-1", "cmd-1", buildUnifiedExecStartMeta(t, "1000", "sleep 60")))

	childStatus(t, router, "spawn-1", "child-1", "interrupted")

	live := router.ListLiveCodexBackgroundTasks("t1", time.Now().UnixMilli(), 0)
	if len(live) != 1 || live[0].ID != "cmd-1" || !live[0].IsBackground {
		t.Fatalf("rows after the agent stopped = %+v, want cmd-1 as a background row", live)
	}
	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 1 {
		t.Fatalf("count after the agent stopped = %d, want its command", got)
	}
}

// A code review's command is parented to the review and runs in no agent
// thread. It lives inside the review's turn and no terminate reaches it.
func TestCodexParentedCommandWithNoAgentThreadIsNotLiveWork(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createCodexBackgroundTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 0)

	handle(t, router, agentCommandEvent(provider.EventToolStart, "review-1", "", "cmd-review", buildUnifiedExecStartMeta(t, "1000", "sleep 60")))
	yieldToBackground(t, router, "1000")

	if ids := liveCommandIDs(router); len(ids) != 0 {
		t.Fatalf("a review's command is listed: %v", ids)
	}
	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 0 {
		t.Fatalf("count = %d, want 0", got)
	}
	if _, ok := router.LiveCodexCommandStopTarget("t1", "cmd-review"); ok {
		t.Fatal("a review's command has a stop target")
	}
	if threads := router.CodexAgentThreadsRunningCommands("t1"); len(threads) != 0 {
		t.Fatalf("agent threads running commands = %v, want none", threads)
	}
}

func TestCodexAgentCommandEndsWhenItsAgentThreadCloses(t *testing.T) {
	closeAgent, err := json.Marshal(map[string]any{
		"toolName": "close_agent",
		"input":    map[string]any{"tool": "close_agent", "receiverThreadIds": []string{"child-1"}},
	})
	if err != nil {
		t.Fatalf("marshal close_agent: %v", err)
	}
	for name, closeThread := range map[string]func(t *testing.T, r *Router){
		"the thread unloads": func(t *testing.T, r *Router) {
			childStatus(t, r, "spawn-1", "child-1", "notLoaded")
		},
		"a close_agent item completes": func(t *testing.T, r *Router) {
			handle(t, r, provider.ProviderEvent{
				Kind: provider.EventToolComplete, ThreadID: "t1", ItemID: "close-1", ItemType: "close_agent",
				TurnID: "turn-0", Meta: closeAgent, Timestamp: time.Now(),
			})
		},
		// The thread closed with no signal; a terminate of the command
		// found no such process.
		"a terminate finds no process": func(_ *testing.T, r *Router) {
			r.EndCodexCommand("t1", "cmd-1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			router, st := newAgentCommandRouter(t)
			// A second agent, child-2 under spawn-2, whose thread stays open.
			seedCodexSpawnCard(t, router, st, "t1", "spawn-2", "child-2")
			for _, cmd := range []struct{ spawn, agentThread, item, pid string }{
				{"spawn-1", "child-1", "cmd-1", "1000"},
				{"spawn-2", "child-2", "cmd-2", "2000"},
			} {
				handle(t, router, agentCommandEvent(provider.EventToolStart, cmd.spawn, cmd.agentThread, cmd.item, buildUnifiedExecStartMeta(t, cmd.pid, "sleep 60")))
				yieldToBackground(t, router, cmd.pid)
				childStatus(t, router, cmd.spawn, cmd.agentThread, "completed")
			}
			if got := router.CountLiveCodexBackgroundTasks("t1"); got != 2 {
				t.Fatalf("count before the close = %d, want both commands", got)
			}

			closeThread(t, router)

			if ids := liveCommandIDs(router); !slices.Equal(ids, []string{"cmd-2"}) {
				t.Fatalf("rows after child-1 closed = %v, want only child-2's command", ids)
			}
			if got := router.CountLiveCodexBackgroundTasks("t1"); got != 1 {
				t.Fatalf("count after child-1 closed = %d, want child-2's command", got)
			}
			if _, ok := router.LiveCodexCommandStopTarget("t1", "cmd-1"); ok {
				t.Fatal("the closed thread's command still has a stop target")
			}
			if threads := router.CodexAgentThreadsRunningCommands("t1"); !slices.Equal(threads, []string{"child-2"}) {
				t.Fatalf("agent threads running commands = %v, want child-2", threads)
			}

			// A completion Codex still writes for the ended command saves
			// its row under its agent.
			handle(t, router, agentCommandEvent(provider.EventToolComplete, "spawn-1", "child-1", "cmd-1", buildUnifiedExecCompleteMeta(t, "failed", "1000", "sleep 60", -1)))
			row, found, err := st.GetThreadItem("t1", "cmd-1")
			if err != nil || !found || row.ParentID != "spawn-1" {
				t.Fatalf("late completion row = %+v found=%v err=%v, want cmd-1 under spawn-1", row, found, err)
			}
			if codexTrackerPresent(router, "t1", "cmd-1") {
				t.Fatal("the completed command's tracker stayed")
			}
		})
	}
}

// A queued message waits for a running command. One whose agent thread
// closed is no longer running, so it must not hold the queue.
func TestCodexEndedAgentCommandDoesNotHoldTheQueue(t *testing.T) {
	router, _ := newAgentCommandRouter(t)
	handle(t, router, agentCommandEvent(provider.EventToolStart, "spawn-1", "child-1", "cmd-1", buildUnifiedExecStartMeta(t, "1000", "sleep 60")))
	if !router.hasActiveCodexUnifiedExec("t1") {
		t.Fatal("a running command does not hold the queue")
	}

	childStatus(t, router, "spawn-1", "child-1", "notLoaded")

	if router.hasActiveCodexUnifiedExec("t1") {
		t.Fatal("an ended command holds the queue")
	}
}

// A frame of a session that was replaced says nothing of the replacement's
// commands, whose agent thread can carry the same id after a resume.
func TestCodexRetiredSessionUnloadEndsNoCommand(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createCodexBackgroundTestThread(t, st, "t1")
	router.MarkThreadActive("t1", "session-b")
	seedOpenTurn(t, router, st, "t1", 0)
	start := agentCommandEvent(provider.EventToolStart, "spawn-1", "child-1", "cmd-1", buildUnifiedExecStartMeta(t, "1000", "sleep 60"))
	start.SessionToken = "session-b"
	handle(t, router, start)

	router.endCodexAgentCommands("t1", "session-a", "child-1")

	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 1 {
		t.Fatalf("count after a retired session's unload = %d, want the command still live", got)
	}
}
