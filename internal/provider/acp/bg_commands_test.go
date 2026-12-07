package acp

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/waitfor"
)

type bgCommandStubFlavor struct {
	DefaultFlavor
	resolved map[string]string
}

func (f *bgCommandStubFlavor) NormalizeToolStart(u *ToolCallUpdate) NormalizedToolStart {
	if u.Name == "invoke_subagent" {
		return NormalizedToolStart{ToolName: "Agent", ItemType: "Agent", SubagentLaunch: true, SubagentType: "research"}
	}
	return NormalizedToolStart{ToolName: "Bash", ItemType: "command_execution"}
}

func (f *bgCommandStubFlavor) NormalizeToolComplete(u *ToolCallUpdate, started NormalizedToolStart) NormalizedToolComplete {
	if u.Status == "in_progress" {
		return NormalizedToolComplete{
			ToolName:         "Bash",
			ItemType:         "command_execution",
			IsBackground:     true,
			BackgroundTaskID: "sess/task-bg-1",
			OutputFile:       "/tmp/task-bg-1.log",
			CommandOut:       "Tool is running as a background task",
		}
	}
	zero := 0
	return NormalizedToolComplete{
		ToolName:   "Bash",
		ItemType:   "command_execution",
		ItemStatus: "completed",
		ExitCode:   &zero,
		CommandOut: "all tests passed",
	}
}

func (f *bgCommandStubFlavor) CanTrackSubagent(sessionID string) bool { return sessionID != "" }

func (f *bgCommandStubFlavor) ResolveSubagentLaunch(_ context.Context, sessionID, childID string) (string, bool) {
	if id, ok := f.resolved[sessionID+":"+childID]; ok {
		return id, true
	}
	return "", false
}

func TestACPBackgroundCommandEmitsTerminalSiblingInsteadOfInPlaceComplete(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, &bgCommandStubFlavor{DefaultFlavor: DefaultFlavor{Kind: provider.Agy}}, &events, &mu)
	s.sessionID = "sess-1"
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	s.handleToolCallStart(&ToolCallUpdate{ToolCallID: "cmd-bg-1", Name: "run_command", Kind: "execute", Status: "in_progress"}, "")
	s.handleToolCallInProgress(&ToolCallUpdate{ToolCallID: "cmd-bg-1", Name: "run_command", Kind: "execute", Status: "in_progress"}, "")
	s.handleToolCallComplete(&ToolCallUpdate{ToolCallID: "cmd-bg-1", Name: "run_command", Kind: "execute", Status: "completed"}, "")

	mu.Lock()
	defer mu.Unlock()
	var sawTerm bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolComplete {
			t.Fatalf("backgrounded command must emit EventBackgroundTaskTerminal, not in-place EventToolComplete: %+v", events)
		}
		if ev.Kind == provider.EventCommandOutput {
			t.Fatalf("backgrounded command with output_file must not pollute launch row with handoff EventCommandOutput: %+v", events)
		}
		if ev.Kind == provider.EventBackgroundTaskTerminal {
			sawTerm = true
			if ev.ItemID != "cmd-bg-1" || ev.Content != "all tests passed" {
				t.Fatalf("unexpected EventBackgroundTaskTerminal: %+v", ev)
			}
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["source"] != "agy_command_complete" || m["task_id"] != "sess/task-bg-1" || m["status"] != "completed" {
				t.Fatalf("unexpected terminal meta: %v", m)
			}
		}
	}
	if !sawTerm {
		t.Fatalf("expected EventBackgroundTaskTerminal for backgrounded command, got %+v", events)
	}
}

type lookupBgFlavor struct {
	DefaultFlavor
	mu                sync.Mutex
	byID              map[string]BackgroundCommandInfo
	liveCalls         int
	includeComplCalls int
}

func (f *lookupBgFlavor) NormalizeToolStart(u *ToolCallUpdate) NormalizedToolStart {
	return NormalizedToolStart{
		ToolName: "Bash",
		ItemType: "command_execution",
		Input:    u.EffectiveInput(),
	}
}

func (f *lookupBgFlavor) NormalizeToolComplete(u *ToolCallUpdate, started NormalizedToolStart) NormalizedToolComplete {
	zero := 0
	return NormalizedToolComplete{
		ToolName:   "Bash",
		ItemType:   "command_execution",
		ItemStatus: "completed",
		ExitCode:   &zero,
		CommandOut: "output for " + u.ToolCallID,
	}
}

func (f *lookupBgFlavor) CanLookupBackgroundCommands(sessionID string) bool { return sessionID != "" }

func (f *lookupBgFlavor) LookupBackgroundCommands(_ context.Context, _ string, toolCallIDs []string, includeCompleted bool, _ int) map[string]BackgroundCommandInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if includeCompleted {
		f.includeComplCalls++
	} else {
		f.liveCalls++
	}
	out := make(map[string]BackgroundCommandInfo)
	for _, id := range toolCallIDs {
		if info, ok := f.byID[id]; ok {
			out[id] = info
		}
	}
	return out
}

func TestACPConcurrentRunCommandsPromoteOnlyTimedOutCommand(t *testing.T) {
	t.Parallel()
	fl := &lookupBgFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		byID:          map[string]BackgroundCommandInfo{},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-concurrent"
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	// Launch two concurrent commands: cmd-fast finishes inline, cmd-slow backgrounds after 50ms.
	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "cmd-fast",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"timeout":5000}`),
	}, "")
	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "cmd-slow",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"timeout":50}`),
	}, "")

	// cmd-fast finishes synchronously before timeout -> must stay inline (EventToolComplete).
	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "cmd-fast",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "completed",
	}, "")

	// Simulate agy backgrounding cmd-slow (populating task_details on disk, zero in_progress wire output).
	fl.mu.Lock()
	fl.byID["cmd-slow"] = BackgroundCommandInfo{
		TaskID:     "sess-concurrent/task-42",
		OutputFile: "/tmp/task-42.log",
	}
	fl.mu.Unlock()

	// Wait for the per-command watcher to promote cmd-slow after its 50ms timeout + 100ms grace.
	promoted := false
	waitfor.Within(t, 10*time.Second, "the watcher to promote cmd-slow", func() bool {
		mu.Lock()
		for _, ev := range events {
			if ev.Kind == provider.EventToolStart && ev.ItemID == "cmd-slow" {
				var m map[string]any
				_ = json.Unmarshal(ev.Meta, &m)
				if m["meta_update_only"] == true && m["is_background"] == true && m["task_id"] == "sess-concurrent/task-42" && m["output_file"] == "/tmp/task-42.log" {
					promoted = true
					break
				}
			}
		}
		mu.Unlock()
		return promoted
	})
	if !promoted {
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("cmd-slow was not promoted to background via LookupBackgroundCommands; events=%+v", events)
	}

	// Now cmd-slow completes -> must emit EventBackgroundTaskTerminal, NOT EventToolComplete.
	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "cmd-slow",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "completed",
	}, "")

	mu.Lock()
	defer mu.Unlock()
	var sawFastComplete, sawSlowTerminal bool
	for _, ev := range events {
		if ev.ItemID == "cmd-fast" {
			if ev.Kind == provider.EventBackgroundTaskTerminal {
				t.Fatalf("inline cmd-fast must not emit EventBackgroundTaskTerminal: %+v", events)
			}
			if ev.Kind == provider.EventToolComplete {
				sawFastComplete = true
			}
		}
		if ev.ItemID == "cmd-slow" {
			if ev.Kind == provider.EventToolComplete {
				t.Fatalf("backgrounded cmd-slow must emit EventBackgroundTaskTerminal, not EventToolComplete: %+v", events)
			}
			if ev.Kind == provider.EventBackgroundTaskTerminal {
				sawSlowTerminal = true
			}
		}
	}
	if !sawFastComplete || !sawSlowTerminal {
		t.Fatalf("expected fast EventToolComplete (%v) and slow EventBackgroundTaskTerminal (%v); events=%+v", sawFastComplete, sawSlowTerminal, events)
	}
}

func TestACPBgCmdWatcherSkipsPendingApprovalAndCatchesNearTimeoutCompletion(t *testing.T) {
	t.Parallel()
	fl := &lookupBgFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		byID: map[string]BackgroundCommandInfo{
			"cmd-gated": {TaskID: "sess-gate/task-1", OutputFile: "/tmp/task-1.log"},
			"cmd-near":  {TaskID: "sess-gate/task-2", OutputFile: "/tmp/task-2.log"},
		},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-gate"
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	// Block cmd-gated on a pending approval before starting it so the watcher
	// must skip lookups even after its short timeout expires.
	s.mu.Lock()
	s.pendingPerms["perm-1"] = pendingPermission{toolCallID: "cmd-gated"}
	s.mu.Unlock()

	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "cmd-gated",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"timeout":20}`),
	}, "")

	// Wait longer than 20ms + 100ms grace; while approval is pending, zero live lookups may run.
	time.Sleep(200 * time.Millisecond)
	fl.mu.Lock()
	callsWhilePending := fl.liveCalls
	fl.mu.Unlock()
	if callsWhilePending != 0 {
		t.Fatalf("expected 0 live lookups while approval is pending, got %d", callsWhilePending)
	}

	// Clearing the approval and resetting the command lets the watcher promote cmd-gated.
	s.mu.Lock()
	delete(s.pendingPerms, "perm-1")
	s.resetBgCommandAfterApprovalLocked("cmd-gated")
	s.mu.Unlock()

	promoted := false
	waitfor.Within(t, 10*time.Second, "the watcher to promote cmd-gated after approval", func() bool {
		mu.Lock()
		for _, ev := range events {
			if ev.Kind == provider.EventToolStart && ev.ItemID == "cmd-gated" {
				var m map[string]any
				_ = json.Unmarshal(ev.Meta, &m)
				if m["meta_update_only"] == true && m["is_background"] == true {
					promoted = true
					break
				}
			}
		}
		mu.Unlock()
		return promoted
	})
	if !promoted {
		t.Fatalf("cmd-gated was not promoted after approval resolved")
	}

	// Verify completion-boundary check catches a command that finished near its
	// timeout (before liveCheckDelay fires) without needing prose heuristics.
	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "cmd-near",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"timeout":5000}`),
	}, "")
	// Simulate elapsed = 4800ms (past completionCheckAfter = 4750ms, before nextCheckAt = 5100ms).
	s.mu.Lock()
	p := s.pendingBgCommands["cmd-near"]
	p.completionCheckAfter = time.Now().Add(-50 * time.Millisecond)
	p.nextCheckAt = time.Now().Add(10 * time.Second)
	s.pendingBgCommands["cmd-near"] = p
	s.mu.Unlock()

	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "cmd-near",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "completed",
	}, "")

	fl.mu.Lock()
	complCalls := fl.includeComplCalls
	fl.mu.Unlock()
	if complCalls != 1 {
		t.Fatalf("expected 1 completion-boundary lookup for cmd-near, got %d", complCalls)
	}
	mu.Lock()
	defer mu.Unlock()
	var sawNearTerminal bool
	for _, ev := range events {
		if ev.ItemID == "cmd-near" {
			if ev.Kind == provider.EventToolComplete {
				t.Fatalf("cmd-near must emit EventBackgroundTaskTerminal, not EventToolComplete")
			}
			if ev.Kind == provider.EventBackgroundTaskTerminal {
				sawNearTerminal = true
			}
		}
	}
	if !sawNearTerminal {
		t.Fatalf("expected EventBackgroundTaskTerminal for cmd-near, events=%+v", events)
	}
}

type genericAsyncBgFlavor struct {
	DefaultFlavor
	mu        sync.Mutex
	byID      map[string]BackgroundCommandInfo
	liveCalls int
	compCalls int
}

func (f *genericAsyncBgFlavor) NormalizeToolStart(u *ToolCallUpdate) NormalizedToolStart {
	return NormalizedToolStart{
		ToolName: u.Name,
		ItemType: "tool_call",
		Input:    u.EffectiveInput(),
	}
}

func (f *genericAsyncBgFlavor) NormalizeToolComplete(u *ToolCallUpdate, started NormalizedToolStart) NormalizedToolComplete {
	return NormalizedToolComplete{
		ToolName:   started.ToolName,
		ItemType:   started.ItemType,
		ItemStatus: "completed",
		Content:    "completed " + u.ToolCallID,
	}
}

func (f *genericAsyncBgFlavor) CanLookupBackgroundCommands(sessionID string) bool {
	return sessionID != ""
}

func (f *genericAsyncBgFlavor) LookupBackgroundCommands(_ context.Context, _ string, toolCallIDs []string, includeCompleted bool, _ int) map[string]BackgroundCommandInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if includeCompleted {
		f.compCalls++
	} else {
		f.liveCalls++
	}
	out := make(map[string]BackgroundCommandInfo)
	for _, id := range toolCallIDs {
		if info, ok := f.byID[id]; ok {
			out[id] = info
		}
	}
	return out
}

func TestACPNonCommandAsyncToolsPromoteToBackgroundAndCloseSpontaneousWake(t *testing.T) {
	t.Parallel()

	t.Run("schedule promotes on usage_update and closes spontaneous wake without hanging", func(t *testing.T) {
		t.Parallel()
		fl := &genericAsyncBgFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			byID: map[string]BackgroundCommandInfo{
				"sched-1": {
					TaskID:     "sess-sched/task-1040",
					OutputFile: "/tmp/task-1040.log",
				},
			},
		}
		var mu sync.Mutex
		var events []provider.ProviderEvent
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-sched"

		// Fast synchronous read_file finishes well under 250ms -> zero DB lookups, inline completion.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "read-fast",
			Name:          "read_file",
			Kind:          "read",
			Status:        "in_progress",
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "read-fast",
			Status:        "completed",
		})

		fl.mu.Lock()
		readsBeforeSched := fl.liveCalls + fl.compCalls
		fl.mu.Unlock()
		if readsBeforeSched != 0 {
			t.Fatalf("fast synchronous read_file should not trigger DB lookups, got %d", readsBeforeSched)
		}

		// Spontaneous wake invokes schedule (non-command_execution tool), streams final
		// text, and immediately emits usage_update before the 500ms watcher tick.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "sched-1",
			Name:          "schedule",
			Kind:          "other",
			Status:        "in_progress",
			RawInput:      json.RawMessage(`{"DurationSeconds":120,"Prompt":"Check CI"}`),
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"Checking back in 2 minutes."}`),
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "usage_update",
			Used:          540800,
			Size:          1000000,
		})

		mu.Lock()
		var sawPromote, sawTurnComplete bool
		for _, ev := range events {
			if ev.Kind == provider.EventToolStart && ev.ItemID == "sched-1" {
				var m map[string]any
				_ = json.Unmarshal(ev.Meta, &m)
				if m["meta_update_only"] == true && m["is_background"] == true && m["task_id"] == "sess-sched/task-1040" {
					sawPromote = true
				}
			}
			if ev.Kind == provider.EventTurnComplete {
				sawTurnComplete = true
			}
		}
		mu.Unlock()
		if !sawPromote {
			t.Fatalf("schedule tool was not promoted to background on usage_update; events=%+v", events)
		}
		if !sawTurnComplete {
			t.Fatalf("spontaneous wake turn hung open after schedule promoted to background; events=%+v", events)
		}

		// Later, when the timer fires and agy completes schedule, it must emit
		// EventBackgroundTaskTerminal sibling instead of mutating the launch row.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "sched-1",
			Status:        "completed",
		})

		mu.Lock()
		defer mu.Unlock()
		var sawFastComplete, sawSchedTerminal bool
		for _, ev := range events {
			if ev.ItemID == "read-fast" {
				if ev.Kind == provider.EventBackgroundTaskTerminal {
					t.Fatalf("fast read_file must not emit EventBackgroundTaskTerminal")
				}
				if ev.Kind == provider.EventToolComplete {
					sawFastComplete = true
				}
			}
			if ev.ItemID == "sched-1" {
				if ev.Kind == provider.EventToolComplete {
					t.Fatalf("backgrounded schedule must emit EventBackgroundTaskTerminal, not EventToolComplete")
				}
				if ev.Kind == provider.EventBackgroundTaskTerminal {
					sawSchedTerminal = true
				}
			}
		}
		if !sawFastComplete || !sawSchedTerminal {
			t.Fatalf("expected read-fast EventToolComplete (%v) and sched-1 EventBackgroundTaskTerminal (%v)", sawFastComplete, sawSchedTerminal)
		}
	})

	t.Run("future unknown async tool promotes on watcher tick and closes held spontaneous wake", func(t *testing.T) {
		t.Parallel()
		fl := &genericAsyncBgFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			byID:          map[string]BackgroundCommandInfo{},
		}
		var mu sync.Mutex
		var events []provider.ProviderEvent
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-future-async"

		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "async-future-1",
			Name:          "custom_future_async_tool",
			Kind:          "other",
			Status:        "in_progress",
		})
		// usage_update arrives before agy commits task_details -> must NOT close turn yet.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "usage_update",
			Used:          1000,
			Size:          100000,
		})
		mu.Lock()
		for _, ev := range events {
			if ev.Kind == provider.EventTurnComplete {
				mu.Unlock()
				t.Fatalf("spontaneous wake closed prematurely while foreground tool was still unpromoted")
			}
		}
		mu.Unlock()

		// Now agy commits task_details; watcher promotes custom_future_async_tool and closes the wake turn.
		fl.mu.Lock()
		fl.byID["async-future-1"] = BackgroundCommandInfo{
			TaskID:     "sess-future-async/task-99",
			OutputFile: "/tmp/task-99.log",
		}
		fl.mu.Unlock()

		var sawPromote, sawTurnComplete bool
		waitfor.Within(t, 10*time.Second, "watcher promotion and spontaneous turn close", func() bool {
			mu.Lock()
			for _, ev := range events {
				if ev.Kind == provider.EventToolStart && ev.ItemID == "async-future-1" {
					var m map[string]any
					_ = json.Unmarshal(ev.Meta, &m)
					if m["meta_update_only"] == true && m["is_background"] == true {
						sawPromote = true
					}
				}
				if ev.Kind == provider.EventTurnComplete {
					sawTurnComplete = true
				}
			}
			mu.Unlock()
			return sawPromote && sawTurnComplete
		})
		if !sawPromote || !sawTurnComplete {
			mu.Lock()
			defer mu.Unlock()
			t.Fatalf("expected watcher promotion (%v) and spontaneous turn close (%v); events=%+v", sawPromote, sawTurnComplete, events)
		}
	})

	t.Run("mixed foreground completion after usage_update prevents premature spontaneous close", func(t *testing.T) {
		t.Parallel()
		fl := &genericAsyncBgFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			byID:          map[string]BackgroundCommandInfo{},
		}
		var mu sync.Mutex
		var events []provider.ProviderEvent
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-mixed-wake"

		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "fg-read",
			Name:          "read_file",
			Kind:          "read",
			Status:        "in_progress",
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "bg-sched",
			Name:          "schedule",
			Kind:          "other",
			Status:        "in_progress",
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "usage_update",
			Used:          2000,
			Size:          100000,
		})
		// fg-read completes -> model still needs to respond to fg-read's result!
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "fg-read",
			Status:        "completed",
		})
		// bg-sched promotes -> must NOT close the turn because fg-read completed after usage_update.
		s.promoteBackgroundCommand("bg-sched", "", s.activeTurnID, BackgroundCommandInfo{
			TaskID:     "sess-mixed-wake/task-2",
			OutputFile: "/tmp/task-2.log",
		})

		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Kind == provider.EventTurnComplete {
				t.Fatalf("spontaneous wake closed prematurely after foreground tool completed; events=%+v", events)
			}
		}
	})
}
