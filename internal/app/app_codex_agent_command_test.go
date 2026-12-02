package app

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
)

// A command a Codex agent left running is work its session's end would
// lose. Only the agent's own Codex thread holds its process, so every stop
// of it names that thread.

// seedCodexAgentCommand leaves threadID with a command the agent thread
// agentThreadID runs under spawnID, as the provider reports one. polled
// adds the agent's typed empty poll of it.
func seedCodexAgentCommand(t *testing.T, app *App, threadID, spawnID, agentThreadID, itemID, processID string, polled bool) {
	t.Helper()
	startMeta, err := json.Marshal(map[string]any{
		"source": "unifiedExecStartup", "item_status": "inProgress", "process_id": processID,
		"toolName": "command_execution", "input": map[string]any{"command": "pnpm run dev"},
	})
	if err != nil {
		t.Fatalf("marshal the command's start: %v", err)
	}
	events := []provider.ProviderEvent{{
		Kind: provider.EventToolStart, ItemID: itemID, ItemType: "commandExecution", TurnID: "child-turn",
		ParentToolUseID: spawnID, ScopeThreadID: agentThreadID, Meta: startMeta,
	}}
	if polled {
		events = append(events, provider.ProviderEvent{
			Kind: provider.EventTerminalInteraction, Meta: json.RawMessage(`{"process_id":"` + processID + `","stdin":""}`),
		})
	}
	for _, evt := range events {
		evt.ThreadID, evt.Timestamp = threadID, time.Now()
		if err := app.triage.Handle(evt); err != nil {
			t.Fatalf("%s for %s: %v", evt.Kind, itemID, err)
		}
	}
}

// terminalCall is one background-terminal request a fake Codex session
// received: the agent thread it named, "" for the root's, and for a
// terminate the process id.
type terminalCall struct{ AgentThreadID, ProcessID string }

// agentTerminalSession installs a Codex session on threadID that owns the
// agent thread child-1 and records every terminate and clean. terminated is
// each terminate's answer, and cleanErr the error of a clean of the thread
// it names.
func agentTerminalSession(t *testing.T, app *App, threadID string, terminated bool, cleanErr map[string]error) (terminates, cleans func() []terminalCall) {
	t.Helper()
	var mu sync.Mutex
	var terminateCalls, cleanCalls []terminalCall
	fake := codex.NewAgentBackgroundTerminalsTestSession(
		map[string]string{"child-1": "spawn-1"},
		func(ctx context.Context, agentThreadID, processID string) (bool, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("terminate has no deadline")
			}
			mu.Lock()
			defer mu.Unlock()
			terminateCalls = append(terminateCalls, terminalCall{agentThreadID, processID})
			return terminated, nil
		},
		func(_ context.Context, agentThreadID string) error {
			mu.Lock()
			defer mu.Unlock()
			cleanCalls = append(cleanCalls, terminalCall{AgentThreadID: agentThreadID})
			return cleanErr[agentThreadID]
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

	if err := app.triage.Handle(provider.ProviderEvent{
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
// it names in the thread that runs it, whether or not the agent polled it.
func TestStopBackgroundTasksTerminatesACodexCommandOnTheThreadThatRunsIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		named      []string
		terminated bool
		wantCalls  []terminalCall
		want       []BackgroundTaskStop
		// wantLive is the commands still live after the stop.
		wantLive []string
	}{
		{
			name: "the agent's command alone", named: []string{"cmd-agent"}, terminated: true,
			wantCalls: []terminalCall{{"child-1", "2000"}},
			want:      []BackgroundTaskStop{{LaunchItemID: "cmd-agent", Outcome: BackgroundStopStopping}},
			wantLive:  []string{"cmd-agent", "cmd-root", "cmd-unnamed", "cmd-unpolled"},
		},
		{
			name: "the root's and the agent's", named: []string{"cmd-root", "cmd-agent"}, terminated: true,
			wantCalls: []terminalCall{{"", "1000"}, {"child-1", "2000"}},
			want: []BackgroundTaskStop{
				{LaunchItemID: "cmd-root", Outcome: BackgroundStopStopping},
				{LaunchItemID: "cmd-agent", Outcome: BackgroundStopStopping},
			},
			wantLive: []string{"cmd-agent", "cmd-root", "cmd-unnamed", "cmd-unpolled"},
		},
		{
			name: "a command its agent never polled", named: []string{"cmd-unpolled"}, terminated: true,
			wantCalls: []terminalCall{{"child-1", "3000"}},
			want:      []BackgroundTaskStop{{LaunchItemID: "cmd-unpolled", Outcome: BackgroundStopStopping}},
			wantLive:  []string{"cmd-agent", "cmd-root", "cmd-unnamed", "cmd-unpolled"},
		},
		{
			// Codex found no such process and sends no completion for it,
			// so the answer ends the command.
			name: "a terminate Codex answers false", named: []string{"cmd-agent"}, terminated: false,
			wantCalls: []terminalCall{{"child-1", "2000"}},
			want:      []BackgroundTaskStop{{LaunchItemID: "cmd-agent", Outcome: BackgroundStopEnded}},
			wantLive:  []string{"cmd-root", "cmd-unnamed", "cmd-unpolled"},
		},
		{
			name: "a command the wire named no process for", named: []string{"cmd-unnamed"}, terminated: true,
			want: []BackgroundTaskStop{
				{LaunchItemID: "cmd-unnamed", Outcome: BackgroundStopFailed, Error: "the command has no process id to stop it by"},
			},
			wantLive: []string{"cmd-agent", "cmd-root", "cmd-unnamed", "cmd-unpolled"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, _ := setupE2EApp(t)
			thread, err := createTestThread(t, app, string(provider.Codex), t.TempDir(), "gpt-5", "chat")
			if err != nil {
				t.Fatalf("create Codex thread: %v", err)
			}
			seedCodexUnifiedExecTracker(t, app, thread.ID, "cmd-root", "1000", "pnpm run dev")
			if err := app.triage.Handle(provider.ProviderEvent{
				Kind: provider.EventTerminalInteraction, ThreadID: thread.ID,
				Meta: json.RawMessage(`{"process_id":"1000","stdin":""}`), Timestamp: time.Now(),
			}); err != nil {
				t.Fatalf("poll the root's command: %v", err)
			}
			seedCodexAgentCommand(t, app, thread.ID, "spawn-1", "child-1", "cmd-agent", "2000", true)
			seedCodexAgentCommand(t, app, thread.ID, "spawn-1", "child-1", "cmd-unpolled", "3000", false)
			seedCodexAgentCommand(t, app, thread.ID, "spawn-1", "child-1", "cmd-unnamed", "", false)
			terminates, cleans := agentTerminalSession(t, app, thread.ID, tc.terminated, nil)

			results, err := app.StopBackgroundTasks(thread.ID, tc.named)
			if err != nil {
				t.Fatalf("StopBackgroundTasks: %v", err)
			}
			if !reflect.DeepEqual(results, tc.want) {
				t.Fatalf("results = %+v, want %+v", results, tc.want)
			}
			if got := terminates(); !slices.Equal(got, tc.wantCalls) {
				t.Fatalf("terminates = %+v, want %+v", got, tc.wantCalls)
			}
			// A stop of named commands ends no command it does not name.
			if got := cleans(); len(got) != 0 {
				t.Fatalf("cleans = %+v, want none", got)
			}
			live, err := app.ListLiveBackgroundTasks(thread.ID)
			if err != nil {
				t.Fatalf("ListLiveBackgroundTasks: %v", err)
			}
			var liveIDs []string
			for _, row := range live {
				liveIDs = append(liveIDs, row.ID)
			}
			slices.Sort(liveIDs)
			if !slices.Equal(liveIDs, tc.wantLive) {
				t.Fatalf("live commands after the stop = %v, want %v", liveIDs, tc.wantLive)
			}
		})
	}
}

// A revert and a thread delete end every command the thread runs. The
// root's clean reaches only the root's, so each agent thread that runs one
// is cleaned too, and one thread's failure does not skip the others.
func TestCleanCodexBackgroundTerminalsCleansEachAgentThreadThatRunsACommand(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread, err := createTestThread(t, app, string(provider.Codex), t.TempDir(), "gpt-5", "chat")
	if err != nil {
		t.Fatalf("create Codex thread: %v", err)
	}
	seedCodexAgentCommand(t, app, thread.ID, "spawn-1", "child-1", "cmd-agent", "1000", true)
	rootFailed := errors.New("root clean refused")
	_, cleans := agentTerminalSession(t, app, thread.ID, true, map[string]error{"": rootFailed})

	err = app.cleanCodexBackgroundTerminals(thread.ID)

	if !errors.Is(err, rootFailed) {
		t.Fatalf("clean error = %v, want the root's failure", err)
	}
	if got, want := cleans(), []terminalCall{{AgentThreadID: ""}, {AgentThreadID: "child-1"}}; !slices.Equal(got, want) {
		t.Fatalf("cleans = %+v, want the root and the agent thread", got)
	}
}
