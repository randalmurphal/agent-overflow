package triage

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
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
	childTurnStatus(t, r, "t1", spawnID, agentThreadID, "", status)
}

// yieldToBackground is the typed empty write_stdin poll that makes the
// command itemID a background task. The poll names its command's item.
func yieldToBackground(t *testing.T, r *Router, itemID, pid string) {
	t.Helper()
	handle(t, r, provider.ProviderEvent{
		Kind: provider.EventTerminalInteraction, ThreadID: "t1", TurnID: "child-turn", ItemID: itemID,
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

	yieldToBackground(t, router, "cmd-1", "1000")
	live := router.ListLiveCodexBackgroundTasks("t1", time.Now().UnixMilli(), 0)
	if len(live) != 1 || live[0].ID != "cmd-1" || live[0].ParentID != "spawn-1" || !live[0].IsBackground {
		t.Fatalf("yielded agent command rows = %+v, want cmd-1 backgrounded under spawn-1", live)
	}
	if strings.Contains(live[0].Meta, "process_id") {
		t.Fatalf("an agent's row carries a process id a client could send to the root thread: %s", live[0].Meta)
	}
	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 2 {
		t.Fatalf("count = %d, want the agent and its yielded command", got)
	}
	target, ok := router.LiveCodexCommandStopTarget("t1", "cmd-1")
	want := CodexCommandStopTarget{AgentThreadID: "child-1", ProcessID: "1000", AgentThreadLaunchIDs: []string{"cmd-1"}}
	if !ok || !reflect.DeepEqual(target, want) {
		t.Fatalf("stop target = %+v ok=%v, want %+v", target, ok, want)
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
	yieldToBackground(t, router, "cmd-review", "1000")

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
	for name, closeThread := range map[string]func(t *testing.T, r *Router){
		// Codex's own report, or the provider's once it confirmed a
		// close_agent closed the thread.
		"the thread is reported not loaded": func(t *testing.T, r *Router) {
			childStatus(t, r, "spawn-1", "child-1", "notLoaded")
		},
		// The thread closed with no signal, and Codex refused a Stop of
		// the command because it no longer holds the thread.
		"Codex refused a Stop of it": func(_ *testing.T, r *Router) {
			r.EndCodexCommands("t1", "cmd-1")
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
				yieldToBackground(t, router, cmd.item, cmd.pid)
				childStatus(t, router, cmd.spawn, cmd.agentThread, "completed")
			}
			if got := router.CountLiveCodexBackgroundTasks("t1"); got != 2 {
				t.Fatalf("count before the close = %d, want both commands", got)
			}
			if target, _ := router.LiveCodexCommandStopTarget("t1", "cmd-1"); !slices.Equal(target.AgentThreadLaunchIDs, []string{"cmd-1"}) {
				t.Fatalf("commands on child-1 = %v, want cmd-1 only", target.AgentThreadLaunchIDs)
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

// A queued message waits for a running command. When the command's agent
// thread closes, the message is sent then, not at some later boundary,
// whether the agent had finished or the close ended its run too.
func TestCodexQueuedMessageIsSentWhenTheLastAgentCommandEnds(t *testing.T) {
	for name, agentFinished := range map[string]bool{"the agent had finished": true, "the agent was still running": false} {
		t.Run(name, func(t *testing.T) {
			router, _ := newAgentCommandRouter(t)
			rec := &recordingDispatcher{}
			router.SetFlushDispatcher(rec.dispatch)
			handle(t, router, agentCommandEvent(provider.EventToolStart, "spawn-1", "child-1", "cmd-1", buildUnifiedExecStartMeta(t, "1000", "sleep 60")))
			if agentFinished {
				childStatus(t, router, "spawn-1", "child-1", "completed")
			}
			router.RegisterQueueItem("t1", makeQueueItem("queue:0", "next"))
			if router.maybeFlushQueueAtBoundary("t1", "") || !router.HasQueuedFlushItems("t1") {
				t.Fatal("a running command did not hold the queued message")
			}

			childStatus(t, router, "spawn-1", "child-1", "notLoaded")

			calls := rec.waitForAtLeastCalls(t, 1)
			if len(calls) != 1 || len(calls[0].Items) != 1 || calls[0].Items[0].ID != "queue:0" {
				t.Fatalf("dispatches after the command ended = %+v, want queue:0 once", calls)
			}

			// A repeat of the unload ends no command, so it is no boundary:
			// a message queued since stays queued.
			router.RegisterQueueItem("t1", makeQueueItem("queue:1", "later"))
			childStatus(t, router, "spawn-1", "child-1", "notLoaded")
			if !router.HasQueuedFlushItems("t1") {
				t.Fatal("a repeated unload sent a queued message")
			}
		})
	}
}

// Two agents can each run a command under one process id. An interaction
// names its command by item id: a poll yields that command and no other, one
// that names a command no longer running yields none, and typed stdin is
// saved under the command it went to.
func TestCodexInteractionReachesTheCommandItNamesAmongSharedProcessIDs(t *testing.T) {
	router, st := newAgentCommandRouter(t)
	seedCodexSpawnCard(t, router, st, "t1", "spawn-2", "child-2")
	childStatus(t, router, "spawn-2", "child-2", "running")
	handle(t, router, agentCommandEvent(provider.EventToolStart, "spawn-1", "child-1", "cmd-1", buildUnifiedExecStartMeta(t, "1000", "first-cmd")))
	handle(t, router, agentCommandEvent(provider.EventToolStart, "spawn-2", "child-2", "cmd-2", buildUnifiedExecStartMeta(t, "1000", "second-cmd")))

	yieldToBackground(t, router, "cmd-finished-earlier", "1000")
	if ids := liveCommandIDs(router); len(ids) != 0 {
		t.Fatalf("live commands after a poll of a finished command = %v, want none", ids)
	}

	yieldToBackground(t, router, "cmd-1", "1000")
	if ids := liveCommandIDs(router); !slices.Equal(ids, []string{"cmd-1"}) {
		t.Fatalf("live commands after child-1's poll = %v, want cmd-1 only", ids)
	}

	handle(t, router, provider.ProviderEvent{
		Kind: provider.EventTerminalInteraction, ThreadID: "t1", TurnID: "child-turn", ItemID: "cmd-1",
		ParentToolUseID: "spawn-1", Content: "y\n", Meta: terminalInteractionMetaBlob(t, "1000", "y\n"), Timestamp: time.Now(),
	})
	rows := rowsOfKind(t, st, "t1", string(provider.ItemTerminalInteraction))
	if len(rows) != 1 || rows[0].ParentID != "spawn-1" || !strings.Contains(rows[0].Meta, "first-cmd") {
		t.Fatalf("interaction rows = %+v, want one under spawn-1 naming first-cmd", rows)
	}
}

// An agent that is sent another message runs a new execution. The command
// its earlier execution left running stays listed and counted beside it:
// stopping the agent's new turn would not stop that command.
func TestCodexAgentCommandStaysLiveWhenItsAgentRunsAgain(t *testing.T) {
	router, _ := newAgentCommandRouter(t)
	childTurnStatus(t, router, "t1", "spawn-1", "child-1", "child-turn", "running")
	handle(t, router, agentCommandEvent(provider.EventToolStart, "spawn-1", "child-1", "cmd-1", buildUnifiedExecStartMeta(t, "1000", "sleep 60")))
	if ids := liveCommandIDs(router); len(ids) != 0 {
		t.Fatalf("live commands while its execution runs = %v, want none", ids)
	}
	childTurnStatus(t, router, "t1", "spawn-1", "child-1", "child-turn", "completed")

	// Codex reports the follow-up active before it names the new turn, so
	// the first running status still carries the turn that ended.
	for _, turnID := range []string{"child-turn", "child-turn-2"} {
		childTurnStatus(t, router, "t1", "spawn-1", "child-1", turnID, "running")
		if ids := liveCommandIDs(router); !slices.Equal(ids, []string{"cmd-1"}) {
			t.Fatalf("live commands once the agent runs again (turn %s) = %v, want cmd-1", turnID, ids)
		}
	}
	if _, ok := router.LiveCodexCommandStopTarget("t1", "cmd-1"); !ok {
		t.Fatal("the earlier command has no stop target while the agent runs again")
	}
	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 2 {
		t.Fatalf("count in the agent's next execution = %d, want the agent and its earlier command", got)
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

	if router.endCodexAgentCommands("t1", "session-a", "child-1") {
		t.Fatal("a retired session's unload ended a command")
	}
	if got := router.CountLiveCodexBackgroundTasks("t1"); got != 1 {
		t.Fatalf("count after a retired session's unload = %d, want the command still live", got)
	}
}

// A revert kills the thread's commands and clears them from the tray. The
// kill's completion still saves an agent's command under a spawn the cut
// kept, and a top-level command's tracker is dropped as before.
func TestCodexClearedAgentCommandStillSavesItsCompletion(t *testing.T) {
	router, st := newAgentCommandRouter(t)
	handle(t, router, agentCommandEvent(provider.EventToolStart, "spawn-1", "child-1", "cmd-1", buildUnifiedExecStartMeta(t, "1000", "sleep 60")))
	handle(t, router, agentCommandEvent(provider.EventToolStart, "", "", "cmd-root", buildUnifiedExecStartMeta(t, "2000", "sleep 60")))
	childStatus(t, router, "spawn-1", "child-1", "completed")

	router.ClearLiveCodexBackgroundTasks("t1")

	if ids := liveCommandIDs(router); len(ids) != 0 {
		t.Fatalf("live commands after the clear = %v, want none", ids)
	}
	if codexTrackerPresent(router, "t1", "cmd-root") {
		t.Fatal("the clear kept a top-level command's tracker")
	}
	handle(t, router, agentCommandEvent(provider.EventToolComplete, "spawn-1", "child-1", "cmd-1", buildUnifiedExecCompleteMeta(t, "failed", "1000", "sleep 60", -1)))
	if row, found, err := st.GetThreadItem("t1", "cmd-1"); err != nil || !found || row.ParentID != "spawn-1" {
		t.Fatalf("the killed command's row = %+v found=%v err=%v, want cmd-1 under spawn-1", row, found, err)
	}
}

// A close_agent item completes the same way whether the close happened or
// failed, so the item ends no command: after a failed close the command
// still runs. The provider asks Codex and reports the thread not loaded.
func TestCodexCloseAgentItemAloneEndsNoCommand(t *testing.T) {
	router, _ := newAgentCommandRouter(t)
	handle(t, router, agentCommandEvent(provider.EventToolStart, "spawn-1", "child-1", "cmd-1", buildUnifiedExecStartMeta(t, "1000", "sleep 60")))
	childStatus(t, router, "spawn-1", "child-1", "completed")
	closeAgent, err := json.Marshal(map[string]any{
		"toolName": "close_agent",
		"input":    map[string]any{"tool": "close_agent", "receiverThreadIds": []string{"child-1"}},
	})
	if err != nil {
		t.Fatalf("marshal close_agent: %v", err)
	}

	handle(t, router, provider.ProviderEvent{
		Kind: provider.EventToolComplete, ThreadID: "t1", ItemID: "close-1", ItemType: "close_agent",
		TurnID: "turn-0", Meta: closeAgent, Timestamp: time.Now(),
	})

	if ids := liveCommandIDs(router); !slices.Equal(ids, []string{"cmd-1"}) {
		t.Fatalf("live commands after a close_agent item = %v, want cmd-1", ids)
	}
}
