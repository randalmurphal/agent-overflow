package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
)

// A command a Codex agent left running is work its session's end would
// lose. Only the agent's own Codex thread holds its process, so every stop
// of it names that thread.

// seedCodexAgentCommand leaves threadID with a command the agent thread
// agentThreadID runs under spawnID, as the provider reports one. polled
// adds the agent's typed empty poll of it. It reports a failure with Errorf
// so a fake session's goroutine can call it.
func seedCodexAgentCommand(t *testing.T, app *App, threadID, spawnID, agentThreadID, itemID, processID string, polled bool) {
	t.Helper()
	startMeta, err := json.Marshal(map[string]any{
		"source": "unifiedExecStartup", "item_status": "inProgress", "process_id": processID,
		"toolName": "command_execution", "input": map[string]any{"command": "pnpm run dev"},
	})
	if err != nil {
		t.Errorf("marshal the command's start: %v", err)
		return
	}
	events := []provider.ProviderEvent{{
		Kind: provider.EventToolStart, ItemID: itemID, ItemType: "commandExecution", TurnID: "child-turn",
		ParentToolUseID: spawnID, ScopeThreadID: agentThreadID, Meta: startMeta,
	}}
	if polled {
		events = append(events, provider.ProviderEvent{
			Kind: provider.EventTerminalInteraction, ItemID: itemID,
			Meta: json.RawMessage(`{"process_id":"` + processID + `","stdin":""}`),
		})
	}
	for _, evt := range events {
		evt.ThreadID, evt.Timestamp = threadID, time.Now()
		if err := app.triageRouter().Handle(evt); err != nil {
			t.Errorf("%s for %s: %v", evt.Kind, itemID, err)
			return
		}
	}
}

// terminalCall is one background-terminal request a fake Codex session
// received: the agent thread it named, "" for the root's, and for a
// terminate the process id.
type terminalCall struct{ AgentThreadID, ProcessID string }

// terminalAnswers is what a fake Codex session answers: every terminate
// with terminated and terminateErr, and a clean of a thread with that
// thread's cleanErr. duringTerminate runs while a terminate is in flight.
type terminalAnswers struct {
	terminated      bool
	terminateErr    error
	cleanErr        map[string]error
	duringTerminate func()
}

// agentTerminalSession installs a Codex session on threadID that owns the
// agent threads child-1 and child-2 and records every terminate and clean.
func agentTerminalSession(t *testing.T, app *App, threadID string, answers terminalAnswers) (terminates, cleans func() []terminalCall) {
	t.Helper()
	var mu sync.Mutex
	var terminateCalls, cleanCalls []terminalCall
	fake := codex.NewAgentBackgroundTerminalsTestSession(
		map[string]string{"child-1": "spawn-1", "child-2": "spawn-2"},
		func(ctx context.Context, agentThreadID, processID string) (bool, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("terminate has no deadline")
			}
			if answers.duringTerminate != nil {
				answers.duringTerminate()
			}
			mu.Lock()
			defer mu.Unlock()
			terminateCalls = append(terminateCalls, terminalCall{agentThreadID, processID})
			return answers.terminated, answers.terminateErr
		},
		func(_ context.Context, agentThreadID string) error {
			mu.Lock()
			defer mu.Unlock()
			cleanCalls = append(cleanCalls, terminalCall{AgentThreadID: agentThreadID})
			return answers.cleanErr[agentThreadID]
		},
	)
	app.sessionManager().put(threadID, session{Provider: string(provider.Codex), Codex: fake})
	// The fake has no process to close.
	t.Cleanup(func() { app.sessionManager().take(threadID) })
	sorted := func(calls *[]terminalCall) func() []terminalCall {
		return func() []terminalCall {
			mu.Lock()
			defer mu.Unlock()
			out := slices.Clone(*calls)
			slices.SortFunc(out, func(a, b terminalCall) int {
				return strings.Compare(a.AgentThreadID+"\x00"+a.ProcessID, b.AgentThreadID+"\x00"+b.ProcessID)
			})
			return out
		}
	}
	return sorted(&terminateCalls), sorted(&cleanCalls)
}

// codexThreadWithAgentCommands returns a Codex thread whose agent child-1
// runs cmd-agent (polled) and cmd-unpolled, and whose root runs cmd-root.
func codexThreadWithAgentCommands(t *testing.T) (*App, store.Thread) {
	t.Helper()
	app, _ := setupE2EApp(t)
	thread, err := createTestThread(t, app, string(provider.Codex), t.TempDir(), "gpt-5", "chat")
	if err != nil {
		t.Fatalf("create Codex thread: %v", err)
	}
	seedCodexUnifiedExecTracker(t, app, thread.ID, "cmd-root", "1000", "pnpm run dev")
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventTerminalInteraction, ThreadID: thread.ID, ItemID: "cmd-root",
		Meta: json.RawMessage(`{"process_id":"1000","stdin":""}`), Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("poll the root's command: %v", err)
	}
	seedCodexAgentCommand(t, app, thread.ID, "spawn-1", "child-1", "cmd-agent", "2000", true)
	seedCodexAgentCommand(t, app, thread.ID, "spawn-1", "child-1", "cmd-unpolled", "3000", false)
	return app, thread
}

func liveCommandIDs(t *testing.T, app *App, threadID string) []string {
	t.Helper()
	live, err := app.ListLiveBackgroundTasks(threadID)
	if err != nil {
		t.Fatalf("ListLiveBackgroundTasks: %v", err)
	}
	ids := make([]string, 0, len(live))
	for _, row := range live {
		ids = append(ids, row.ID)
	}
	slices.Sort(ids)
	return ids
}

// The idle reaper keeps a session while a command its agent left running
// is live, and closes it once the agent's thread unloaded, which ends the
// command without a completion.
func TestReapIdleSessionsSkipsACodexAgentCommandUntilItsThreadUnloads(t *testing.T) {
	t.Parallel()
	app := newTestAppWithTriage(t)
	thread := testThread("thread-agent-command")
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	seedCodexAgentCommand(t, app, thread.ID, "spawn-1", "child-1", "cmd-agent", "1000", true)
	if n, err := app.countRunningBackgroundTasks(thread.ID); err != nil || n != 1 {
		t.Fatalf("running background tasks = %d, %v; want the agent's command", n, err)
	}
	if live, err := app.ListLiveBackgroundTasks(thread.ID); err != nil || len(live) != 1 || live[0].ID != "cmd-agent" || live[0].ParentID != "spawn-1" {
		t.Fatalf("tray rows = %+v, %v; want cmd-agent under spawn-1", live, err)
	}

	now := time.Now()
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Codex),
		Token:    "tok",
		Liveness: newSessionLiveness(now.Add(-idleReapThreshold - time.Minute)),
	})
	app.reapIdleSessions(now)
	if _, present := app.sessionManager().get(thread.ID); !present {
		t.Fatal("session with a running agent command was reaped")
	}

	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventSubagentStatus, ThreadID: thread.ID, ItemID: "spawn-1",
		Meta: json.RawMessage(`{"agent_path":"child-1","status":"notLoaded"}`), Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("agent thread unload: %v", err)
	}
	app.reapIdleSessions(now)
	if _, present := app.sessionManager().get(thread.ID); present {
		t.Fatal("session was kept after its agent's thread unloaded")
	}
}

// Each Codex thread holds its own processes. A stop terminates the command
// it names in the thread that runs it, whether or not the agent polled it,
// and cleans no thread.
func TestStopBackgroundTasksTerminatesACodexCommandOnTheThreadThatRunsIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		named     []string
		wantCalls []terminalCall
	}{
		{name: "the agent's command alone", named: []string{"cmd-agent"}, wantCalls: []terminalCall{{"child-1", "2000"}}},
		{name: "the root's and the agent's", named: []string{"cmd-root", "cmd-agent"}, wantCalls: []terminalCall{{"", "1000"}, {"child-1", "2000"}}},
		{name: "a command its agent never polled", named: []string{"cmd-unpolled"}, wantCalls: []terminalCall{{"child-1", "3000"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, thread := codexThreadWithAgentCommands(t)
			terminates, cleans := agentTerminalSession(t, app, thread.ID, terminalAnswers{terminated: true})

			results, err := app.StopBackgroundTasks(thread.ID, tc.named)
			if err != nil {
				t.Fatalf("StopBackgroundTasks: %v", err)
			}
			want := make([]BackgroundTaskStop, len(tc.named))
			for i, id := range tc.named {
				want[i] = BackgroundTaskStop{LaunchItemID: id, Outcome: BackgroundStopStopping}
			}
			if !reflect.DeepEqual(results, want) {
				t.Fatalf("results = %+v, want %+v", results, want)
			}
			if got := terminates(); !slices.Equal(got, tc.wantCalls) {
				t.Fatalf("terminates = %+v, want %+v", got, tc.wantCalls)
			}
			if got := cleans(); len(got) != 0 {
				t.Fatalf("cleans = %+v, want none", got)
			}
		})
	}
}

// Codex answers false both when the thread holds no such process and when
// it could not confirm the kill, so false does not end the command: it
// stays listed, and a second Stop reaches Codex again.
func TestStopBackgroundTasksKeepsACodexCommandCodexDidNotStop(t *testing.T) {
	t.Parallel()
	app, thread := codexThreadWithAgentCommands(t)
	terminates, _ := agentTerminalSession(t, app, thread.ID, terminalAnswers{terminated: false})
	want := []BackgroundTaskStop{{LaunchItemID: "cmd-agent", Outcome: BackgroundStopFailed, Error: "the stop was not confirmed by Codex"}}

	for attempt := 1; attempt <= 2; attempt++ {
		results, err := app.StopBackgroundTasks(thread.ID, []string{"cmd-agent"})
		if err != nil || !reflect.DeepEqual(results, want) {
			t.Fatalf("stop %d = %+v, %v; want %+v", attempt, results, err, want)
		}
		if got := terminates(); len(got) != attempt {
			t.Fatalf("terminates after stop %d = %+v, want %d", attempt, got, attempt)
		}
	}
	if got, want := liveCommandIDs(t, app, thread.ID), []string{"cmd-agent", "cmd-root", "cmd-unpolled"}; !slices.Equal(got, want) {
		t.Fatalf("live commands = %v, want %v", got, want)
	}
}

// A thread Codex no longer holds was shut down, which ended every command
// it ran when the Stop was sent: the one the Stop named and the thread's
// others. A command the thread starts after a resume, while the Stop is in
// flight, is not one of them.
func TestStopBackgroundTasksEndsTheCommandsOfAnAgentThreadCodexClosed(t *testing.T) {
	t.Parallel()
	app, thread := codexThreadWithAgentCommands(t)
	agentTerminalSession(t, app, thread.ID, terminalAnswers{
		terminateErr: codex.ErrAgentThreadClosed,
		duringTerminate: func() {
			seedCodexAgentCommand(t, app, thread.ID, "spawn-1", "child-1", "cmd-after-resume", "5000", true)
		},
	})

	results, err := app.StopBackgroundTasks(thread.ID, []string{"cmd-agent"})

	if want := []BackgroundTaskStop{{LaunchItemID: "cmd-agent", Outcome: BackgroundStopEnded}}; err != nil || !reflect.DeepEqual(results, want) {
		t.Fatalf("results = %+v, %v; want %+v", results, err, want)
	}
	if got, want := liveCommandIDs(t, app, thread.ID), []string{"cmd-after-resume", "cmd-root"}; !slices.Equal(got, want) {
		t.Fatalf("live commands = %v, want %v", got, want)
	}
}

// A command the wire named no process for cannot be terminated, and the
// stop says so instead of reporting it ended.
func TestStopBackgroundTasksFailsACodexCommandWithNoProcessID(t *testing.T) {
	t.Parallel()
	app, thread := codexThreadWithAgentCommands(t)
	seedCodexAgentCommand(t, app, thread.ID, "spawn-1", "child-1", "cmd-unnamed", "", false)
	terminates, _ := agentTerminalSession(t, app, thread.ID, terminalAnswers{terminated: true})

	results, err := app.StopBackgroundTasks(thread.ID, []string{"cmd-unnamed"})

	want := []BackgroundTaskStop{{LaunchItemID: "cmd-unnamed", Outcome: BackgroundStopFailed, Error: "the command has no process id to stop it by"}}
	if err != nil || !reflect.DeepEqual(results, want) {
		t.Fatalf("results = %+v, %v; want %+v", results, err, want)
	}
	if got := terminates(); len(got) != 0 {
		t.Fatalf("terminates = %+v, want none", got)
	}
}

// A revert, the kill a session switch runs with consent, and a thread
// delete end every command the thread runs. The root's clean reaches only
// the root's, so each agent thread that runs one is cleaned too, and one
// thread's refusal does not skip the others. The revert and the kill stop
// on the refusal; the delete goes on.
func TestRevertAndDeleteCleanEachCodexThreadThatRunsACommand(t *testing.T) {
	t.Parallel()
	refused := errors.New("child-1 clean refused")
	for name, clean := range map[string]func(app *App, thread store.Thread) error{
		"revert": func(app *App, thread store.Thread) error {
			if err := app.cleanRunningBackgroundTasksBeforeProviderRevert(thread, "revert"); !errors.Is(err, refused) {
				return fmt.Errorf("the revert's clean = %v, want the refusal", err)
			}
			return nil
		},
		"kill": func(app *App, thread store.Thread) error {
			if err := app.killRunningBackgroundTasks(thread, "start a new session"); !errors.Is(err, refused) {
				return fmt.Errorf("the kill = %v, want the refusal", err)
			}
			return nil
		},
		"delete": func(app *App, thread store.Thread) error {
			return app.cleanThreadProviderBackground(thread)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, thread := codexThreadWithAgentCommands(t)
			seedCodexAgentCommand(t, app, thread.ID, "spawn-2", "child-2", "cmd-agent-2", "4000", true)
			_, cleans := agentTerminalSession(t, app, thread.ID, terminalAnswers{cleanErr: map[string]error{"child-1": refused}})

			if err := clean(app, thread); err != nil {
				t.Fatal(err)
			}

			want := []terminalCall{{AgentThreadID: ""}, {AgentThreadID: "child-1"}, {AgentThreadID: "child-2"}}
			if got := cleans(); !slices.Equal(got, want) {
				t.Fatalf("cleans = %+v, want the root and both agent threads", got)
			}
		})
	}
}
