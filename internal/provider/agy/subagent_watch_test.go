package agy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/testutil/waitfor"
)

func TestParseAgyTranscriptModel(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw        string
		wantModel  string
		wantEffort string
	}{
		{"gemini-4-hydrogen-tiered-high", "gemini-4-hydrogen", "high"},
		{"gemini-4-neon-xhigh", "gemini-4-neon", "xhigh"},
		{"claude-sonnet-4-6-medium", "claude-sonnet-4-6", "medium"},
		{"gpt-oss-120b-medium", "gpt-oss-120b-medium", ""},
		{"gemini-pro-orchestrator", "gemini-pro-orchestrator", ""},
		{"", "", ""},
	}
	for _, tc := range cases {
		gotModel, gotEffort := ParseAgyTranscriptModel(tc.raw)
		if gotModel != tc.wantModel || gotEffort != tc.wantEffort {
			t.Errorf("ParseAgyTranscriptModel(%q) = (%q, %q), want (%q, %q)",
				tc.raw, gotModel, gotEffort, tc.wantModel, tc.wantEffort)
		}
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestWatchSubagentCorrelatesByInboxToolCallIDAndSettlesFromParentInbox(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	child1 := "8d1d87ec-d2f0-472e-8626-2c83eefc2bc1"
	child2 := "7e836975-0d1f-4944-a41f-9940e16715d1"

	// Two parallel subagents launched simultaneously — exact toolCall.id in
	// each child's inbox uniquely identifies them without touching transcript.jsonl.
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", child1+".json"), map[string]any{
		"conversationId": child1,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", child2+".json"), map[string]any{
		"conversationId": child2,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", child1, ".system_generated", "messages", "launch-1.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_sub_1", "name": "invoke_subagent"},
			},
		},
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", child2, ".system_generated", "messages", "launch-2.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_sub_2", "name": "invoke_subagent"},
			},
		},
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond
	flavor.subagentDiscoveryTimeout = 2 * time.Second

	// Live ResolveSubagentLaunch maps child conversation UUID -> parent launch ID.
	if gotLaunch, ok := flavor.ResolveSubagentLaunch(context.Background(), parentID, child2); !ok || gotLaunch != "call_sub_2" {
		t.Fatalf("ResolveSubagentLaunch(child2) = (%q, %v), want (call_sub_2, true)", gotLaunch, ok)
	}

	var mu sync.Mutex
	var events []provider.ProviderEvent
	var discovered string
	done := make(chan struct{})
	go func() {
		defer close(done)
		flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
			SessionID:    parentID,
			ThreadID:     "t1",
			TurnID:       "turn-1",
			ToolCallID:   "call_sub_1",
			RawInput:     json.RawMessage(`{"TypeName":"research","Role":"Queue Auditor","Model":"inherit"}`),
			Started:      acp.NormalizedToolStart{SubagentType: "research", Description: "Queue Auditor"},
			ParentModel:  "gemini-4-neon",
			ParentEffort: "high",
			Emit: func(evt provider.ProviderEvent) {
				mu.Lock()
				events = append(events, evt)
				mu.Unlock()
			},
			OnChildDiscovered: func(id string) {
				mu.Lock()
				discovered = id
				mu.Unlock()
			},
		})
	}()

	// Wait for discovery callback, then deliver child1's report into parent inbox.
	waitfor.Within(t, 2*time.Second, "child discovery", func() bool {
		mu.Lock()
		got := discovered
		mu.Unlock()
		return got == child1
	})

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "report-1.json"), map[string]any{
		"sender":   child1,
		"priority": "MESSAGE_PRIORITY_HIGH",
		"content":  "Found 7 queue bugs.",
	})

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchSubagent did not settle after parent inbox report arrived")
	}

	mu.Lock()
	defer mu.Unlock()
	var sawIdentity, sawCompleted bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolStart && ev.ItemID == "call_sub_1" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["agent_id"] == child1 && m["subagent_model"] == "gemini-4-neon" && m["run_effort"] == "high" {
				sawIdentity = true
			}
		}
		if ev.Kind == provider.EventBackgroundTaskNotification && ev.ItemID == "call_sub_1" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["status"] == "completed" && ev.Content == "Found 7 queue bugs." {
				sawCompleted = true
			}
		}
	}
	if !sawIdentity {
		t.Fatalf("missing identity meta stamp (agent_id + inherited parent model/effort); events=%+v", events)
	}
	if !sawCompleted {
		t.Fatalf("missing completed background task notification with inbox report; events=%+v", events)
	}
}

func TestWatchSubagentSettlesKilledFromSubagentRecord(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "2893f594-c39d-4623-b8af-0d15a65a717e"

	recPath := filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json")
	writeJSONFile(t, recPath, map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "launch.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_kill_1", "name": "invoke_subagent"},
			},
		},
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond
	flavor.subagentDiscoveryTimeout = 2 * time.Second

	var mu sync.Mutex
	var events []provider.ProviderEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
			SessionID:  parentID,
			ThreadID:   "t1",
			TurnID:     "turn-1",
			ToolCallID: "call_kill_1",
			Started:    acp.NormalizedToolStart{SubagentType: "research"},
			Emit: func(evt provider.ProviderEvent) {
				mu.Lock()
				events = append(events, evt)
				mu.Unlock()
			},
		})
	}()

	waitfor.Within(t, 2*time.Second, "watcher to register watch state", func() bool {
		flavor.subagentMu.Lock()
		active := flavor.subagentWatchStates[parentID+":"+childID] != nil
		flavor.subagentMu.Unlock()
		return active
	})
	writeJSONFile(t, recPath, map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_KILLED",
	})

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchSubagent did not settle on SUBAGENT_STATE_KILLED")
	}

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == provider.EventBackgroundTaskNotification {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["status"] == "killed" {
				return
			}
		}
	}
	t.Fatalf("expected killed notification, got events=%+v", events)
}

func TestWatchSubagentDiscoveryTimeoutDoesNotEmitFakeFailure(t *testing.T) {
	t.Parallel()
	flavor := NewFlavor(t.TempDir())
	flavor.subagentPollInterval = 10 * time.Millisecond
	flavor.subagentDiscoveryTimeout = 40 * time.Millisecond

	var events []provider.ProviderEvent
	flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
		SessionID:  "4d5f2b49-97b2-49e7-a214-7aff00575443",
		ThreadID:   "t1",
		TurnID:     "turn-1",
		ToolCallID: "call_missing",
		Emit: func(evt provider.ProviderEvent) {
			events = append(events, evt)
		},
	})
	if len(events) != 0 {
		t.Fatalf("discovery timeout must not emit fake failed agent notification, got %+v", events)
	}
}

func TestWatchSubagentWorksPast256InboxFiles(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "9d5f2b49-97b2-49e7-a214-7aff00575499"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "0001.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall": map[string]any{
					"id":   "call_past_256",
					"name": "invoke_subagent",
				},
			},
		},
	})
	msgDir := filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages")
	for i := 0; i < 270; i++ {
		name := "0" + string(rune('a'+(i/26)%26)) + string(rune('a'+i%26)) + "_" + time.Now().Format("150405") + "_" + string(rune('0'+(i/100)%10)) + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10)) + ".json"
		writeJSONFile(t, filepath.Join(msgDir, name), map[string]any{
			"sender":  "other-sender",
			"content": "filler",
		})
	}
	writeJSONFile(t, filepath.Join(msgDir, "zzz_report.json"), map[string]any{
		"sender":  childID,
		"content": "Final report past 256 messages",
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond
	var events []provider.ProviderEvent
	flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
		SessionID:  parentID,
		ThreadID:   "t1",
		TurnID:     "turn-1",
		ToolCallID: "call_past_256",
		Started:    acp.NormalizedToolStart{SubagentType: "research"},
		Emit: func(evt provider.ProviderEvent) {
			events = append(events, evt)
		},
	})
	for _, ev := range events {
		if ev.Kind == provider.EventBackgroundTaskNotification && ev.Content == "Final report past 256 messages" {
			return
		}
	}
	t.Fatalf("expected settlement past 256 inbox files, got %+v", events)
}

func TestWatchSubagentSettlesOnParentInboxSystemError(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "33333333-3333-3333-3333-333333333333"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "0001.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_crash", "name": "invoke_subagent"},
			},
		},
	})
	errMsg := `The subagent research with id "` + childID + `" encountered an error and has either stopped or failed to start execution: RESOURCE_EXHAUSTED`
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "0002_err.json"), map[string]any{
		"sender":    "system",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"content":   errMsg,
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond
	var events []provider.ProviderEvent
	flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
		SessionID:  parentID,
		ThreadID:   "t1",
		TurnID:     "turn-1",
		ToolCallID: "call_crash",
		Started:    acp.NormalizedToolStart{SubagentType: "research"},
		Emit: func(evt provider.ProviderEvent) {
			events = append(events, evt)
		},
	})
	for _, ev := range events {
		if ev.Kind == provider.EventBackgroundTaskNotification {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["status"] == "failed" && ev.Content == errMsg {
				return
			}
		}
	}
	t.Fatalf("expected failed settlement from parent inbox system error, got %+v", events)
}

func TestWatchSubagentSettlesOnParentInboxIdleGuard(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "55555555-5555-5555-5555-555555555555"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "0001.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_idle", "name": "invoke_subagent"},
			},
		},
	})
	idleMsg := "Subagent " + childID + " has gone idle. This was the subagent's most recent response: done"
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "0002_idle.json"), map[string]any{
		"sender":    "system",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"content":   idleMsg,
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond
	var events []provider.ProviderEvent
	flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
		SessionID:  parentID,
		ThreadID:   "t1",
		TurnID:     "turn-1",
		ToolCallID: "call_idle",
		Started:    acp.NormalizedToolStart{SubagentType: "research"},
		Emit: func(evt provider.ProviderEvent) {
			events = append(events, evt)
		},
	})
	for _, ev := range events {
		if ev.Kind == provider.EventBackgroundTaskNotification {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["status"] == "completed" && ev.Content == idleMsg {
				return
			}
		}
	}
	t.Fatalf("expected completed settlement from parent inbox idle guard, got %+v", events)
}

func TestLookupBackgroundCommandsCorrelatesConcurrentCommands(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	sessionID := "4d5f2b49-97b2-49e7-a214-7aff00575443"

	db := createTestConvDB(t, appDataDir, sessionID)
	defer func() { _ = db.Close() }()
	for _, stmt := range []string{
		`ALTER TABLE steps ADD COLUMN status INTEGER NOT NULL DEFAULT 3`,
		`ALTER TABLE steps ADD COLUMN metadata BLOB`,
		`ALTER TABLE steps ADD COLUMN task_details BLOB`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}

	logPath := filepath.Join(appDataDir, "brain", sessionID, ".system_generated", "tasks", "task-12.log")
	var taskBlob []byte
	taskBlob = appendProtoBytesField(taskBlob, 1, []byte(sessionID+"/task-12"))
	taskBlob = appendProtoBytesField(taskBlob, 2, []byte("file://"+filepath.ToSlash(logPath)))
	taskBlob = appendProtoBytesField(taskBlob, 10, []byte("logs"))
	// Step 11: inline running command (no task_details).
	if _, err := db.Exec(
		`INSERT INTO steps (idx, step_type, status, metadata, task_details, error_details, step_payload) VALUES (11, 132, ?, ?, NULL, X'', X'')`,
		cortexStepStatusRunning, appendProtoBytesField(appendProtoBytesField(nil, 1, []byte("call_1234")), 2, []byte("run_command")),
	); err != nil {
		t.Fatal(err)
	}
	// Step 12: backgrounded running command (task_details populated).
	if _, err := db.Exec(
		`INSERT INTO steps (idx, step_type, status, metadata, task_details, error_details, step_payload) VALUES (12, 132, ?, ?, ?, X'', X'')`,
		cortexStepStatusRunning, appendProtoBytesField(appendProtoBytesField(nil, 1, []byte("call_123")), 2, []byte("run_command")), taskBlob,
	); err != nil {
		t.Fatal(err)
	}

	flavor := NewFlavor(appDataDir)
	// Querying call_12 (prefix of call_123), call_123 (backgrounded), and call_1234 (inline):
	// ONLY call_123 must match!
	got := flavor.LookupBackgroundCommands(context.Background(), sessionID, []string{"call_12", "call_123", "call_1234"}, false, -1)
	if len(got) != 1 {
		t.Fatalf("LookupBackgroundCommands = %+v, want only call_123", got)
	}
	info, ok := got["call_123"]
	if !ok {
		t.Fatalf("missing call_123 in %+v", got)
	}
	if info.TaskID != sessionID+"/task-12" {
		t.Fatalf("TaskID = %q, want %q", info.TaskID, sessionID+"/task-12")
	}
	if info.OutputFile != filepath.Clean(logPath) {
		t.Fatalf("OutputFile = %q, want %q", info.OutputFile, filepath.Clean(logPath))
	}
}

func TestLookupBackgroundCommandsStatGateSkipsUnchangedDB(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	sessionID := "5d5f2b49-97b2-49e7-a214-7aff00575444"

	db := createTestConvDB(t, appDataDir, sessionID)
	defer func() { _ = db.Close() }()
	for _, stmt := range []string{
		`PRAGMA journal_mode=WAL`,
		`ALTER TABLE steps ADD COLUMN status INTEGER NOT NULL DEFAULT 3`,
		`ALTER TABLE steps ADD COLUMN metadata BLOB`,
		`ALTER TABLE steps ADD COLUMN task_details BLOB`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	// Step 1: inline running command (no task_details yet).
	if _, err := db.Exec(
		`INSERT INTO steps (idx, step_type, status, metadata, task_details, error_details, step_payload) VALUES (1, 132, ?, ?, NULL, X'', X'')`,
		cortexStepStatusRunning, []byte("\x0a\x07call_bg\x12\x0brun_command"),
	); err != nil {
		t.Fatal(err)
	}

	dbPath, err := conversationDBPath(appDataDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	ageConversationDB(t, dbPath)
	flavor := NewFlavor(appDataDir)
	var opens int
	flavor.bgLookupOpenHook = func() { opens++ }

	// 1st live call: opens DB, finds nothing, caches negative result for current DB/WAL stat.
	if got := flavor.LookupBackgroundCommands(context.Background(), sessionID, []string{"call_bg"}, false, -1); len(got) != 0 {
		t.Fatalf("1st lookup = %+v, want empty", got)
	}
	if opens != 1 {
		t.Fatalf("opens after 1st call = %d, want 1", opens)
	}

	// 2nd live call with unchanged DB/WAL and same IDs: skipped without opening SQLite.
	if got := flavor.LookupBackgroundCommands(context.Background(), sessionID, []string{"call_bg"}, false, -1); len(got) != 0 {
		t.Fatalf("2nd lookup = %+v, want empty", got)
	}
	if opens != 1 {
		t.Fatalf("opens after unchanged 2nd call = %d, want 1", opens)
	}

	// 3rd live call with an unchecked ID: must open SQLite.
	if got := flavor.LookupBackgroundCommands(context.Background(), sessionID, []string{"call_bg", "call_new"}, false, -1); len(got) != 0 {
		t.Fatalf("3rd lookup = %+v, want empty", got)
	}
	if opens != 2 {
		t.Fatalf("opens after new-ID 3rd call = %d, want 2", opens)
	}

	// Completion-time check (includeCompleted=true) must always bypass the live cache.
	if got := flavor.LookupBackgroundCommands(context.Background(), sessionID, []string{"call_bg"}, true, -1); len(got) != 0 {
		t.Fatalf("includeCompleted lookup = %+v, want empty", got)
	}
	if opens != 3 {
		t.Fatalf("opens after includeCompleted call = %d, want 3", opens)
	}

	// Writing task_details modifies the WAL/DB and invalidates the stat gate.
	logPath := filepath.Join(appDataDir, "brain", sessionID, ".system_generated", "tasks", "task-1.log")
	var taskBlob []byte
	taskBlob = appendProtoBytesField(taskBlob, 1, []byte(sessionID+"/task-1"))
	taskBlob = appendProtoBytesField(taskBlob, 2, []byte("file://"+filepath.ToSlash(logPath)))
	taskBlob = appendProtoBytesField(taskBlob, 10, []byte("logs"))
	if _, err := db.Exec(`UPDATE steps SET task_details = ? WHERE idx = 1`, taskBlob); err != nil {
		t.Fatal(err)
	}
	// minStepIdx == 1 excludes idx <= 1 via PRIMARY KEY range scan.
	if got := flavor.LookupBackgroundCommands(context.Background(), sessionID, []string{"call_bg"}, true, 1); len(got) != 0 {
		t.Fatalf("bounded lookup(minStepIdx=1) = %+v, want empty", got)
	}
	got := flavor.LookupBackgroundCommands(context.Background(), sessionID, []string{"call_bg"}, false, 0)
	if opens != 5 {
		t.Fatalf("opens after DB write + bounded check = %d, want 5", opens)
	}
	info, ok := got["call_bg"]
	if !ok || info.TaskID != sessionID+"/task-1" || info.OutputFile != filepath.Clean(logPath) {
		t.Fatalf("lookup after DB write = %+v, want call_bg with task-1", got)
	}
}

func TestDecodeTranscriptToolArgsPreservesNativeStringsInFullTranscript(t *testing.T) {
	t.Parallel()
	args := map[string]json.RawMessage{
		"Path":        json.RawMessage(`"/tmp/cfg.json"`),
		"Content":     json.RawMessage(`"{\"enabled\":true}"`),
		"Target":      json.RawMessage(`"42"`),
		"Replacement": json.RawMessage(`"true"`),
		"StartLine":   json.RawMessage(`10`),
	}
	// Full transcript must keep JSON/numeric/boolean string literals as strings.
	fullRaw := decodeTranscriptToolArgs(args, false)
	var full map[string]any
	if err := json.Unmarshal(fullRaw, &full); err != nil {
		t.Fatalf("unmarshal full args: %v", err)
	}
	if s, ok := full["Content"].(string); !ok || s != `{"enabled":true}` {
		t.Fatalf("full Content = %#v, want string {\"enabled\":true}", full["Content"])
	}
	if s, ok := full["Target"].(string); !ok || s != "42" {
		t.Fatalf("full Target = %#v, want string 42", full["Target"])
	}
	if s, ok := full["Replacement"].(string); !ok || s != "true" {
		t.Fatalf("full Replacement = %#v, want string true", full["Replacement"])
	}
	if n, ok := full["StartLine"].(float64); !ok || n != 10 {
		t.Fatalf("full StartLine = %#v, want number 10", full["StartLine"])
	}

	// Compact transcript unwraps string-encoded JSON values.
	compactRaw := decodeTranscriptToolArgs(map[string]json.RawMessage{
		"Path":      json.RawMessage(`"\"/tmp/cfg.json\""`),
		"StartLine": json.RawMessage(`"10"`),
	}, true)
	var compact map[string]any
	if err := json.Unmarshal(compactRaw, &compact); err != nil {
		t.Fatalf("unmarshal compact args: %v", err)
	}
	if s, ok := compact["Path"].(string); !ok || s != "/tmp/cfg.json" {
		t.Fatalf("compact Path = %#v, want /tmp/cfg.json", compact["Path"])
	}
	if n, ok := compact["StartLine"].(float64); !ok || n != 10 {
		t.Fatalf("compact StartLine = %#v, want 10", compact["StartLine"])
	}
}

func TestDetectCompactionAdvancesCursorWithoutCheckpoint(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	sid := "sess-compact-cursor"
	dbPath := seedRichConversationDB(t, appDataDir, sid, []testStepRow{
		{idx: 0, stepType: cortexStepTypeUserInput, payload: encodeTestUserInputStep("u0", "h0", 1000, false, false)},
		{idx: 5, stepType: cortexStepTypePlannerResponse, payload: []byte("r0")},
	})
	f := NewFlavor(appDataDir)
	cursor := f.InitCompactionCursor(context.Background(), sid)
	if cursor != 5 {
		t.Fatalf("InitCompactionCursor = %d, want 5 (O(1) MAX(idx))", cursor)
	}
	// Append non-checkpoint steps: DetectCompaction must advance nextIdx to 12.
	appendTestStepRows(t, dbPath, []testStepRow{
		{idx: 10, stepType: cortexStepTypeUserInput, payload: encodeTestUserInputStep("u1", "h1", 2000, false, false)},
		{idx: 12, stepType: cortexStepTypePlannerResponse, payload: []byte("r1")},
	})
	nextIdx, ev := f.DetectCompaction(context.Background(), sid, cursor)
	if ev != nil || nextIdx != 12 {
		t.Fatalf("DetectCompaction(no checkpoint) = (%d, %+v), want (12, nil)", nextIdx, ev)
	}
	// Append a real checkpoint at idx 15: must detect and advance cursor.
	appendTestStepRows(t, dbPath, []testStepRow{
		{idx: 15, stepType: cortexStepTypeCheckpoint, payload: []byte("cp")},
		{idx: 16, stepType: cortexStepTypePlannerResponse, payload: []byte("r2")},
	})
	nextIdx, ev = f.DetectCompaction(context.Background(), sid, nextIdx)
	if ev == nil || ev.ItemID != "agy-compact-15" || nextIdx != 16 {
		t.Fatalf("DetectCompaction(with checkpoint) = (%d, %+v), want (16, agy-compact-15)", nextIdx, ev)
	}
}

func TestWatchSubagentSettlesOnParentSystemStopNoticeAfterLaunch(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "44444444-4444-4444-4444-444444444444"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "0001.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_sys_stop", "name": "invoke_subagent"},
			},
		},
	})
	msgDir := filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages")
	// An older system stop notice from 10 minutes ago must NOT prematurely kill this subagent.
	writeJSONFile(t, filepath.Join(msgDir, "0001_old_stop.json"), map[string]any{
		"sender":    "system",
		"timestamp": time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339Nano),
		"content":   "[Notice] All your subagents and background tasks have been stopped due to server restart.",
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond
	var mu sync.Mutex
	var events []provider.ProviderEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
			SessionID:  parentID,
			ThreadID:   "t1",
			TurnID:     "turn-1",
			ToolCallID: "call_sys_stop",
			Started:    acp.NormalizedToolStart{SubagentType: "research"},
			Emit: func(evt provider.ProviderEvent) {
				mu.Lock()
				events = append(events, evt)
				mu.Unlock()
			},
		})
	}()

	waitfor.Within(t, 2*time.Second, "watcher to register watch state", func() bool {
		flavor.subagentMu.Lock()
		active := flavor.subagentWatchStates[parentID+":"+childID] != nil
		flavor.subagentMu.Unlock()
		return active
	})
	// Let the watcher's first inbox scan complete (which sees only the
	// stale stop and rejects it) before publishing the fresh stop. No
	// production-observable signal exists for "first scan completed."
	time.Sleep(35 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("stale system stop notice from before launch prematurely settled subagent")
	default:
	}

	writeJSONFile(t, filepath.Join(msgDir, "0002_new_stop.json"), map[string]any{
		"sender":    "system",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"content":   "[Notice] All your subagents and background tasks have been stopped due to user force cancellation.",
	})

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchSubagent did not settle on post-launch system stop notice")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == provider.EventBackgroundTaskNotification {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["status"] == "killed" {
				return
			}
		}
	}
	t.Fatalf("expected killed settlement on post-launch system stop notice, got %+v", events)
}

func appendJSONLLine(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestWatchSubagentTailsFullTranscriptAndStampsResolvedModelEffort(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "66666666-6666-6666-6666-666666666666"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "0001.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_full_1", "name": "invoke_subagent"},
			},
		},
	})

	// Populate both compact transcript.jsonl (truncated) and transcript_full.jsonl (full);
	// WatchSubagent must prefer transcript_full.jsonl.
	compactPath := filepath.Join(appDataDir, "brain", childID, ".system_generated", "logs", "transcript.jsonl")
	fullPath := filepath.Join(appDataDir, "brain", childID, ".system_generated", "logs", "transcript_full.jsonl")

	appendJSONLLine(t, compactPath, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "status": "DONE",
		"model": "gemini-4-hydrogen-tiered-high", "input_tokens": 1000, "output_tokens": 50,
		"tool_calls": []map[string]any{{"name": "read_file", "args": map[string]string{"Path": `"/repo/a.go"`}}},
	})
	appendJSONLLine(t, compactPath, map[string]any{
		"step_index": 2, "type": "GENERIC", "status": "DONE",
		"content": "COMPACT_TRUNCATED_ONLY",
	})

	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "status": "DONE",
		"created_at": "2026-11-24T19:54:26Z",
		"model":      "gemini-4-hydrogen-tiered-high", "input_tokens": 5781, "output_tokens": 88,
		"thinking": "Checking capabilities.go for MaxMCPWaitSeconds.",
		// Real transcript_full.jsonl writes native typed JSON values (numbers,
		// booleans, plain strings) rather than string-encoded values.
		"tool_calls": []map[string]any{
			{"name": "read_file", "args": map[string]any{"Path": "/repo/capabilities.go", "StartLine": 1, "EndLine": 30}},
			{"name": "run_command", "args": map[string]any{"CommandLine": "echo ok", "WaitMsBeforeAsync": 5000, "IsDaemon": false}},
		},
	})
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 2, "type": "GENERIC", "status": "DONE",
		"created_at": "2026-11-24T19:54:28Z",
		"content":    "FULL_UNTRUNCATED_FILE_OUTPUT_LINE_206_MAX_150",
	})
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 3, "type": "GENERIC", "status": "DONE",
		"created_at": "2026-11-24T19:54:29Z",
		"content":    "Command exited with code 0.\n\nCommand output:\nok\n",
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond
	var openMu sync.Mutex
	var openCount int
	flavor.subagentTranscriptOpenHook = func() {
		openMu.Lock()
		openCount++
		openMu.Unlock()
	}

	var mu sync.Mutex
	var events []provider.ProviderEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
			SessionID:    parentID,
			ThreadID:     "t1",
			TurnID:       "turn-1",
			ToolCallID:   "call_full_1",
			RawInput:     json.RawMessage(`{"TypeName":"research","Role":"Capabilities Checker","Model":"flash"}`),
			Started:      acp.NormalizedToolStart{SubagentType: "research", Description: "Capabilities Checker"},
			ParentModel:  "gemini-4-neon",
			ParentEffort: "high",
			Emit: func(evt provider.ProviderEvent) {
				mu.Lock()
				events = append(events, evt)
				mu.Unlock()
			},
		})
	}()

	// Wait until the first two transcript steps have been read and projected.
	waitfor.Within(t, 2*time.Second, "transcript_full.jsonl tool completion", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Kind == provider.EventToolComplete && ev.ParentToolUseID == "call_full_1" {
				return true
			}
		}
		return false
	})

	// Across several idle ticks at EOF, the os.Stat size gate must prevent
	// reopening the file. Wait for at least 6 poll intervals to have passed
	// (pollInterval is 10ms, so 60ms is 6 ticks), verifying openCount stays
	// stable.
	openMu.Lock()
	opensAtEOF := openCount
	openMu.Unlock()
	time.Sleep(60 * time.Millisecond)
	openMu.Lock()
	opensAfterIdle := openCount
	openMu.Unlock()
	if opensAfterIdle != opensAtEOF {
		t.Fatalf("expected 0 transcript opens while idle at EOF, went from %d to %d", opensAtEOF, opensAfterIdle)
	}

	// Append final PLANNER_RESPONSE and deliver parent inbox report to settle.
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 4, "type": "PLANNER_RESPONSE", "status": "DONE",
		"created_at": "2026-11-24T19:54:30Z",
		"model":      "gemini-4-hydrogen-tiered-high", "input_tokens": 1200, "output_tokens": 30,
		"content": "Reported MaxMCPWaitSeconds = 150.",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "report.json"), map[string]any{
		"sender":  childID,
		"content": "MaxMCPWaitSeconds is 150.",
	})

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchSubagent did not settle after parent inbox report")
	}

	mu.Lock()
	defer mu.Unlock()
	var sawResolvedModel, sawThinking, sawFullRead, sawBashStart, sawChildText, sawProgress, sawSettled bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolStart && ev.ItemID == "call_full_1" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["subagent_model"] == "flash" {
				t.Fatalf("must not prematurely stamp tier alias 'flash' as subagent_model: %+v", m)
			}
			if m["subagent_model"] == "gemini-4-hydrogen" && m["run_effort"] == "high" && m["agent_id"] == childID {
				sawResolvedModel = true
			}
		}
		if ev.Kind == provider.EventToolStart && ev.ParentToolUseID == "call_full_1" && ev.ItemType == "command_execution" {
			sawBashStart = true
		}
		if ev.Kind == provider.EventThinking && ev.ParentToolUseID == "call_full_1" && strings.Contains(ev.Content, "MaxMCPWaitSeconds") {
			sawThinking = true
		}
		if ev.Kind == provider.EventToolComplete && ev.ParentToolUseID == "call_full_1" && strings.Contains(ev.Content, "FULL_UNTRUNCATED_FILE_OUTPUT_LINE_206_MAX_150") {
			sawFullRead = true
		}
		if ev.Kind == provider.EventTextDelta && ev.ParentToolUseID == "call_full_1" && strings.Contains(ev.Content, "Reported MaxMCPWaitSeconds = 150.") {
			sawChildText = true
		}
		if ev.Kind == provider.EventSubagentProgress && ev.ItemID == "call_full_1" {
			var p provider.SubagentProgressMeta
			if json.Unmarshal(ev.Meta, &p) == nil && p.ToolUses == 2 && p.TotalTokens == 5781+88+1200+30 {
				sawProgress = true
			}
		}
		if ev.Kind == provider.EventBackgroundTaskNotification && ev.ItemID == "call_full_1" && ev.Content == "MaxMCPWaitSeconds is 150." {
			sawSettled = true
		}
	}
	if !sawResolvedModel || !sawThinking || !sawFullRead || !sawBashStart || !sawChildText || !sawProgress || !sawSettled {
		t.Fatalf("missing expected events: resolvedModel=%v thinking=%v fullRead=%v bashStart=%v childText=%v progress=%v settled=%v",
			sawResolvedModel, sawThinking, sawFullRead, sawBashStart, sawChildText, sawProgress, sawSettled)
	}
}

func TestWatchSubagentFallsBackToCompactTranscriptAndEmitsReportInPane(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "77777777-7777-7777-7777-777777777777"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "0001.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_compact_1", "name": "invoke_subagent"},
			},
		},
	})
	// Only compact transcript.jsonl exists, with no assistant text block before reporting.
	compactPath := filepath.Join(appDataDir, "brain", childID, ".system_generated", "logs", "transcript.jsonl")
	appendJSONLLine(t, compactPath, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "status": "DONE",
		"model": "gemini-4-neon-medium", "input_tokens": 500, "output_tokens": 40,
		"tool_calls": []map[string]any{{"name": "send_message", "args": map[string]string{"Message": `"Done!"`}}},
	})
	appendJSONLLine(t, compactPath, map[string]any{
		"step_index": 2, "type": "GENERIC", "status": "DONE",
		"content": "Message sent.",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "report.json"), map[string]any{
		"sender":  childID,
		"content": "Done!",
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond
	var events []provider.ProviderEvent
	flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
		SessionID:  parentID,
		ThreadID:   "t1",
		TurnID:     "turn-1",
		ToolCallID: "call_compact_1",
		RawInput:   json.RawMessage(`{"TypeName":"research","Role":"Quick Check","Model":"pro"}`),
		Started:    acp.NormalizedToolStart{SubagentType: "research"},
		Emit: func(evt provider.ProviderEvent) {
			events = append(events, evt)
		},
	})

	var sawModel, sawReportText bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolStart && ev.ItemID == "call_compact_1" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["subagent_model"] == "gemini-4-neon" && m["run_effort"] == "medium" {
				sawModel = true
			}
		}
		if ev.Kind == provider.EventTextDelta && ev.ParentToolUseID == "call_compact_1" && ev.Content == "Done!" {
			sawReportText = true
		}
	}
	if !sawModel || !sawReportText {
		t.Fatalf("expected compact fallback model=%v and reportText=%v; events=%+v", sawModel, sawReportText, events)
	}
}

func TestWatchSubagentFailedAndCancelledEditSuppressesDiff(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "99999999-9999-9999-9999-999999999999"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "0001.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_edit_child", "name": "invoke_subagent"},
			},
		},
	})

	fullPath := filepath.Join(appDataDir, "brain", childID, ".system_generated", "logs", "transcript_full.jsonl")
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "status": "DONE",
		"model": "gemini-4-neon-medium", "input_tokens": 500, "output_tokens": 40,
		"tool_calls": []map[string]any{
			{"name": "edit_file", "args": map[string]any{"Path": "/repo/a.go", "Target": "old1", "Replacement": "new1"}},
			{"name": "write_file", "args": map[string]any{"Path": "/repo/b.go", "Content": "package b\n"}},
			{"name": "edit_file", "args": map[string]any{"Path": "/repo/c.go", "Target": "old3", "Replacement": "new3"}},
		},
	})
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 2, "type": "GENERIC", "status": "ERROR",
		"error": "target not found",
	})
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 3, "type": "GENERIC", "status": "CANCELLED",
	})
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 4, "type": "GENERIC", "status": "DECLINED",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "report.json"), map[string]any{
		"sender":  childID,
		"content": "Finished.",
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond
	var events []provider.ProviderEvent
	flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
		SessionID:  parentID,
		ThreadID:   "t1",
		TurnID:     "turn-1",
		ToolCallID: "call_edit_child",
		Started:    acp.NormalizedToolStart{SubagentType: "self"},
		Emit: func(evt provider.ProviderEvent) {
			events = append(events, evt)
		},
	})

	gotStatuses := map[string]int{}
	for _, ev := range events {
		if ev.Kind == provider.EventDiff || ev.Kind == provider.EventProposedPlan {
			t.Fatalf("watcher emitted unexpected %s for non-applied child edits: %+v", ev.Kind, ev)
		}
		if ev.Kind == provider.EventToolComplete && ev.ParentToolUseID == "call_edit_child" {
			var meta map[string]any
			if err := json.Unmarshal(ev.Meta, &meta); err != nil {
				t.Fatalf("unmarshal child meta: %v", err)
			}
			if _, hasItem := meta["item"]; hasItem {
				t.Fatalf("child edit %s unexpectedly attached item.changes: %s", ev.ItemID, string(ev.Meta))
			}
			status, _ := meta["item_status"].(string)
			gotStatuses[status]++
		}
	}
	if gotStatuses["failed"] != 1 || gotStatuses["killed"] != 1 || gotStatuses["declined"] != 1 {
		t.Fatalf("child completion statuses = %+v, want failed=1 killed=1 declined=1", gotStatuses)
	}
}

func TestWatchSubagentResumeWakeRoundAndSubagentUsage(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
		"subagentDescriptor": map[string]any{
			"typeName": "self",
			"role":     "Track 2 Triage & Store Implementer",
		},
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "launch.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_launch_1", "name": "invoke_subagent"},
			},
		},
	})

	fullPath := filepath.Join(appDataDir, "brain", childID, ".system_generated", "logs", "transcript_full.jsonl")
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index":        1,
		"type":              "PLANNER_RESPONSE",
		"status":            "DONE",
		"model":             "gemini-4-neon-high",
		"input_tokens":      3000,
		"cache_read_tokens": 40000,
		"output_tokens":     500,
		"content":           "Round 1 work done.",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "report-1.json"), map[string]any{
		"sender":    childID,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"content":   "Round 1 report.",
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond
	var round1Events []provider.ProviderEvent
	flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
		SessionID:        parentID,
		ThreadID:         "t-wake",
		TurnID:           "turn-1",
		ToolCallID:       "call_launch_1",
		TranscriptRootID: "call_launch_1",
		RawInput:         json.RawMessage(`{"TypeName":"self","Role":"Track 2 Triage & Store Implementer","Model":"inherit"}`),
		Started:          acp.NormalizedToolStart{SubagentType: "self", Description: "Track 2 Triage & Store Implementer"},
		ParentModel:      "gemini-4-neon",
		ParentEffort:     "high",
		Emit: func(evt provider.ProviderEvent) {
			round1Events = append(round1Events, evt)
		},
	})

	var r1Usage provider.TokenUsage
	var r1UsageModel string
	var r1BatchKey string
	for _, ev := range round1Events {
		if ev.Kind == provider.EventSubagentUsage && ev.SubagentUsage != nil {
			r1BatchKey = ev.SubagentUsage.BatchKey
			for _, m := range ev.SubagentUsage.Models {
				r1UsageModel = m.Model
				r1Usage.Add(m.TokenUsage)
			}
		}
	}
	if r1BatchKey == "" {
		t.Fatal("round 1 EventSubagentUsage missing BatchKey")
	}
	if r1UsageModel != "gemini-4-neon" || r1Usage.InputTokens != 3000 || r1Usage.CacheReadInputTokens != 40000 || r1Usage.OutputTokens != 500 {
		t.Fatalf("round 1 usage = model:%q %+v, want gemini-4-neon in=3000 cache=40000 out=500", r1UsageModel, r1Usage)
	}

	// Round 2: parent calls send_message to wake the idle subagent.
	sendTC := &acp.ToolCallUpdate{
		ToolCallID: "call_send_2",
		Name:       "send_message",
		RawInput:   json.RawMessage(`{"Recipient":"` + childID + `","Message":"Fix the final sibling case."}`),
	}
	handle := flavor.PrepareSubagentResume(context.Background(), parentID, sendTC)
	if handle == nil {
		t.Fatal("PrepareSubagentResume returned nil for idle child subagent")
	}
	info := handle.Info()
	if info.ChildID != childID || info.TranscriptRootID != "call_launch_1" || info.Description != "Track 2 Triage & Store Implementer" || info.SubagentType != "self" || info.Model != "gemini-4-neon" || info.Effort != "high" {
		t.Fatalf("PrepareSubagentResume info = %+v", info)
	}
	if !handle.Claim("call_send_2") {
		t.Fatal("handle.Claim returned false for idle child")
	}

	// Append Round 2 transcript step (including child calling send_message back to parent).
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index":        5,
		"type":              "PLANNER_RESPONSE",
		"status":            "DONE",
		"model":             "gemini-4-neon-high",
		"input_tokens":      1200,
		"cache_read_tokens": 90000,
		"output_tokens":     250,
		"content":           "Round 2 fix complete.",
		"tool_calls": []map[string]any{
			{"name": "send_message", "args": map[string]any{"Recipient": parentID, "Message": "Round 2 report."}},
		},
	})
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 6,
		"type":       "GENERIC",
		"status":     "DONE",
		"content":    "Message sent.",
	})

	var mu sync.Mutex
	var round2Events []provider.ProviderEvent
	step5Seen := make(chan struct{})
	var step5Once sync.Once
	done := make(chan struct{})
	go func() {
		defer close(done)
		handle.Watch(context.Background(), acp.SubagentLaunchContext{
			SessionID:        parentID,
			ThreadID:         "t-wake",
			TurnID:           "turn-2",
			ToolCallID:       "call_send_2",
			TranscriptRootID: info.TranscriptRootID,
			Started:          acp.NormalizedToolStart{SubagentType: info.SubagentType, Description: info.Description},
			ParentModel:      "gemini-4-neon",
			ParentEffort:     "high",
			Emit: func(evt provider.ProviderEvent) {
				mu.Lock()
				round2Events = append(round2Events, evt)
				mu.Unlock()
				if evt.Kind == provider.EventTextDelta && evt.ItemID == "agy-sub:"+childID+":text:5" {
					step5Once.Do(func() { close(step5Seen) })
				}
			},
		})
	}()

	// Wait deterministically until Round 2 has polled past scanParentInbox and
	// streamed step 5, then confirm it has NOT prematurely settled on Round 1's report-1.json.
	select {
	case <-step5Seen:
	case <-done:
		t.Fatal("Round 2 WatchSubagent prematurely settled on Round 1's old parent inbox report")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Round 2 step 5 text")
	}
	select {
	case <-done:
		t.Fatal("Round 2 WatchSubagent prematurely settled before report-2.json arrived")
	default:
	}

	// Deliver Round 2's report to parent inbox.
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "report-2.json"), map[string]any{
		"sender":    childID,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"content":   "Round 2 report.",
	})

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Round 2 WatchSubagent did not settle after report-2.json arrived")
	}

	mu.Lock()
	defer mu.Unlock()
	var r2Usage provider.TokenUsage
	var sawRound2Text, sawRound1Dup, sawParentRecipientLabel, sawRound2Notif bool
	for _, ev := range round2Events {
		if ev.Kind == provider.EventSubagentUsage && ev.SubagentUsage != nil {
			for _, m := range ev.SubagentUsage.Models {
				r2Usage.Add(m.TokenUsage)
			}
		} else if ev.Kind == provider.EventTextDelta {
			if ev.ItemID == "agy-sub:"+childID+":text:1" {
				sawRound1Dup = true
			}
			if ev.ItemID == "agy-sub:"+childID+":text:5" && ev.ParentToolUseID == "call_launch_1" {
				sawRound2Text = true
			}
		} else if ev.Kind == provider.EventToolStart && ev.ParentToolUseID == "call_launch_1" && ev.ItemType == "SendMessage" {
			var m map[string]any
			if json.Unmarshal(ev.Meta, &m) == nil && m["recipient_description"] == "Parent Agent" {
				sawParentRecipientLabel = true
			}
		} else if ev.Kind == provider.EventBackgroundTaskNotification && ev.ItemID == "call_send_2" && ev.Content == "Round 2 report." {
			sawRound2Notif = true
		}
	}
	if sawRound1Dup {
		t.Fatal("Round 2 re-emitted Round 1 transcript step 1")
	}
	if !sawRound2Text {
		t.Fatalf("Round 2 missing step 5 text parented to transcript root call_launch_1; events=%+v", round2Events)
	}
	if !sawParentRecipientLabel {
		t.Fatalf("child send_message to parent missing recipient_description='Parent Agent'; events=%+v", round2Events)
	}
	if !sawRound2Notif {
		t.Fatalf("Round 2 missing settlement notification on carrier call_send_2; events=%+v", round2Events)
	}
	if r2Usage.InputTokens != 1200 || r2Usage.CacheReadInputTokens != 90000 || r2Usage.OutputTokens != 250 {
		t.Fatalf("round 2 usage = %+v, want ONLY round 2 (in=1200 cache=90000 out=250)", r2Usage)
	}
}

func TestWatchSubagentClaimHandoffsSettledRoundWithoutBlockingAndRejectsMidFlight(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d"
	base := time.Now().UTC()

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "launch.json"), map[string]any{
		"sender":    parentID,
		"timestamp": base.Add(-2 * time.Minute).Format(time.RFC3339Nano),
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_launch_1", "name": "invoke_subagent"},
			},
		},
	})

	flavor := NewFlavor(appDataDir)
	// Deliberately long poll interval so Round 1 can ONLY settle promptly via nudgeCh.
	flavor.subagentPollInterval = 5 * time.Second

	discovered := make(chan struct{})
	r1Settling := make(chan struct{})
	releaseR1Settle := make(chan struct{})
	var r1SettleGateOnce sync.Once
	var orderMu sync.Mutex
	var eventOrder []string
	r1Done := make(chan struct{})
	go func() {
		defer close(r1Done)
		flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
			SessionID:  parentID,
			ThreadID:   "t-nudge",
			TurnID:     "turn-1",
			ToolCallID: "call_launch_1",
			Started:    acp.NormalizedToolStart{SubagentType: "self"},
			Emit: func(ev provider.ProviderEvent) {
				if ev.Kind == provider.EventBackgroundTaskNotification {
					// Gate Round 1 right in the middle of emitting its settlement so
					// we deterministically exercise handoff while Round 1 is still active.
					r1SettleGateOnce.Do(func() {
						close(r1Settling)
						<-releaseR1Settle
					})
					orderMu.Lock()
					eventOrder = append(eventOrder, "r1:settle:"+ev.Content)
					orderMu.Unlock()
				}
			},
			OnChildDiscovered: func(string) {
				close(discovered)
			},
		})
	}()

	// Because initial WatchSubagent claims atomically BEFORE invoking
	// OnChildDiscovered, the watch state is already active the instant discovered closes.
	select {
	case <-discovered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for child discovery")
	}

	// Part A: No report in inbox yet -> Claim must reject mid-flight steer immediately.
	midHandle := flavor.PrepareSubagentResume(context.Background(), parentID, &acp.ToolCallUpdate{
		ToolCallID: "call_midflight",
		Name:       "send_message",
		RawInput:   json.RawMessage(`{"Recipient":"` + childID + `","Message":"still running steer"}`),
	})
	if midHandle == nil {
		t.Fatal("expected PrepareSubagentResume handle for active child")
	}
	if midHandle.Claim("call_midflight") {
		t.Fatal("handle.Claim succeeded while Round 1 was genuinely still running")
	}
	midHandle.Release()

	// Part B: Write Round 1 report and nudge Round 1 into its gated settlement.
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "report-1.json"), map[string]any{
		"sender":    childID,
		"timestamp": base.Add(-10 * time.Second).Format(time.RFC3339Nano),
		"content":   "Done round 1",
	})
	flavor.NudgeSubagentWatchers(parentID)
	select {
	case <-r1Settling:
	case <-time.After(2 * time.Second):
		t.Fatal("Round 1 did not enter settlement after nudge")
	}

	// While Round 1 is STILL blocked inside Emit (st.active == true), Claim MUST
	// succeed immediately without blocking and queue Round 2 behind Round 1's doneCh.
	resumeHandle := flavor.PrepareSubagentResume(context.Background(), parentID, &acp.ToolCallUpdate{
		ToolCallID: "call_send_2",
		Name:       "send_message",
		RawInput:   json.RawMessage(`{"Recipient":"` + childID + `","Message":"round 2"}`),
	})
	if resumeHandle == nil {
		t.Fatal("PrepareSubagentResume returned nil for settled round 1 child")
	}
	if !resumeHandle.Claim("call_send_2") {
		t.Fatal("handle.Claim failed to hand off active settling Round 1 into Round 2")
	}

	// Write Round 2 report now and start Round 2's Watch BEFORE releasing Round 1's gate.
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "report-2.json"), map[string]any{
		"sender":    childID,
		"timestamp": base.Add(10 * time.Second).Format(time.RFC3339Nano),
		"content":   "Done round 2",
	})
	r2Done := make(chan struct{})
	go func() {
		defer close(r2Done)
		resumeHandle.Watch(context.Background(), acp.SubagentLaunchContext{
			SessionID:        parentID,
			ThreadID:         "t-nudge",
			TurnID:           "turn-2",
			ToolCallID:       "call_send_2",
			TranscriptRootID: "call_launch_1",
			Started:          acp.NormalizedToolStart{SubagentType: "self"},
			Emit: func(ev provider.ProviderEvent) {
				if ev.Kind == provider.EventBackgroundTaskNotification {
					orderMu.Lock()
					eventOrder = append(eventOrder, "r2:settle:"+ev.Content)
					orderMu.Unlock()
				}
			},
		})
	}()

	// Release Round 1's gate; both rounds must settle in strict order: Round 1 then Round 2.
	close(releaseR1Settle)
	select {
	case <-r1Done:
	case <-time.After(2 * time.Second):
		t.Fatal("Round 1 watcher did not finish after gate release")
	}
	select {
	case <-r2Done:
	case <-time.After(2 * time.Second):
		t.Fatal("Round 2 watcher did not finish after Round 1 handoff")
	}

	orderMu.Lock()
	defer orderMu.Unlock()
	if len(eventOrder) != 2 || eventOrder[0] != "r1:settle:Done round 1" || eventOrder[1] != "r2:settle:Done round 2" {
		t.Fatalf("settlement order = %v, want [r1:settle:Done round 1, r2:settle:Done round 2]", eventOrder)
	}
}

func TestPrepareSubagentResumeColdRestartSkipsHistoricalStepsAndReports(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d"
	killedID := "c22025e2-6981-41b9-acea-26f78015e8c8"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
		"subagentDescriptor": map[string]any{
			"typeName": "research",
			"role":     "Security Auditor",
		},
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", killedID+".json"), map[string]any{
		"conversationId": killedID,
		"state":          "SUBAGENT_STATE_KILLED",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "launch.json"), map[string]any{
		"sender":    parentID,
		"timestamp": time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339Nano),
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_old_launch", "name": "invoke_subagent"},
			},
		},
	})
	fullPath := filepath.Join(appDataDir, "brain", childID, ".system_generated", "logs", "transcript_full.jsonl")
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "status": "DONE",
		"model": "gemini-4-neon-high", "input_tokens": 50000, "output_tokens": 2000,
		"content": "Historical round 1 text.",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "old-report.json"), map[string]any{
		"sender":    childID,
		"timestamp": time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339Nano),
		"content":   "Historical report.",
	})

	// Fresh Flavor (zero in-memory state, simulating cold resume / restart).
	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond

	// Killed child must NOT be prepared for resume.
	if h := flavor.PrepareSubagentResume(context.Background(), parentID, &acp.ToolCallUpdate{
		ToolCallID: "call_send_killed",
		Name:       "send_message",
		RawInput:   json.RawMessage(`{"Recipient":"` + killedID + `","Message":"hi"}`),
	}); h != nil {
		t.Fatal("PrepareSubagentResume returned non-nil for SUBAGENT_STATE_KILLED child")
	}

	handle := flavor.PrepareSubagentResume(context.Background(), parentID, &acp.ToolCallUpdate{
		ToolCallID: "call_cold_resume",
		Name:       "send_message",
		RawInput:   json.RawMessage(`{"Recipient":"` + childID + `","Message":"Check one more file."}`),
	})
	if handle == nil {
		t.Fatal("PrepareSubagentResume returned nil on cold resume")
	}
	info := handle.Info()
	if info.TranscriptRootID != "call_old_launch" || info.Description != "Security Auditor" || info.SubagentType != "research" {
		t.Fatalf("cold resume info = %+v", info)
	}
	if !handle.Claim("call_cold_resume") {
		t.Fatal("handle.Claim failed on cold resume")
	}

	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 2, "type": "PLANNER_RESPONSE", "status": "DONE",
		"model": "gemini-4-neon-high", "input_tokens": 900, "cache_read_tokens": 20000, "output_tokens": 100,
		"content": "Cold resumed round 2 answer.",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "new-report.json"), map[string]any{
		"sender":    childID,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"content":   "New round 2 report.",
	})

	var events []provider.ProviderEvent
	handle.Watch(context.Background(), acp.SubagentLaunchContext{
		SessionID:        parentID,
		ThreadID:         "t-cold",
		TurnID:           "turn-3",
		ToolCallID:       "call_cold_resume",
		TranscriptRootID: info.TranscriptRootID,
		Started:          acp.NormalizedToolStart{SubagentType: info.SubagentType, Description: info.Description},
		Emit: func(evt provider.ProviderEvent) {
			events = append(events, evt)
		},
	})

	var billedIn int
	var sawNewReport bool
	for _, ev := range events {
		if ev.Kind == provider.EventSubagentUsage && ev.SubagentUsage != nil {
			for _, m := range ev.SubagentUsage.Models {
				billedIn += m.InputTokens
			}
		}
		if ev.Kind == provider.EventBackgroundTaskNotification {
			if ev.Content == "Historical report." {
				t.Fatal("cold resume settled on historical round 1 report")
			}
			if ev.Content == "New round 2 report." {
				sawNewReport = true
			}
		}
	}
	if billedIn != 900 {
		t.Fatalf("cold resume billed InputTokens = %d, want 900 (must not re-bill historical 50000)", billedIn)
	}
	if !sawNewReport {
		t.Fatal("cold resume did not settle on new round 2 report")
	}
}

func TestPrepareSubagentResumeColdRestartRejectsWorkingChild(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d"
	base := time.Now().UTC()

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "launch.json"), map[string]any{
		"sender":    parentID,
		"timestamp": base.Add(-10 * time.Minute).Format(time.RFC3339Nano),
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_launch_1", "name": "invoke_subagent"},
			},
		},
	})
	// Round 1 settled at -5m, then parent sent a Round 2 message at -10s that has NOT settled yet.
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "report-1.json"), map[string]any{
		"sender":    childID,
		"timestamp": base.Add(-5 * time.Minute).Format(time.RFC3339Nano),
		"content":   "Round 1 done.",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "msg-2.json"), map[string]any{
		"sender":    parentID,
		"timestamp": base.Add(-10 * time.Second).Format(time.RFC3339Nano),
		"content":   "Still working on Round 2.",
	})

	flavor := NewFlavor(appDataDir)
	if h := flavor.PrepareSubagentResume(context.Background(), parentID, &acp.ToolCallUpdate{
		ToolCallID: "call_send_while_working",
		Name:       "send_message",
		RawInput:   json.RawMessage(`{"Recipient":"` + childID + `","Message":"mid-flight steer"}`),
	}); h != nil {
		t.Fatal("cold PrepareSubagentResume admitted a child whose latest parent message has not settled")
	}
}

func TestWatchSubagentEvictionPreservesActiveOwnersAndCursors(t *testing.T) {
	t.Parallel()
	flavor := NewFlavor(t.TempDir())
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	liveChild := "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d"

	// Claim a live child watcher with a non-zero cursor.
	liveClaimID, _, liveDone, ok := flavor.claimInitialSubagentWatch(parentID, liveChild, "call_live", "self", "Live Worker", time.Now())
	if !ok {
		t.Fatal("failed to claim live watcher")
	}
	flavor.subagentMu.Lock()
	flavor.subagentWatchStates[parentID+":"+liveChild].hasCursor = true
	flavor.subagentWatchStates[parentID+":"+liveChild].transcriptOffset = 4096
	// Fill the remaining capacity with inactive entries.
	base := time.Now().Add(-time.Hour)
	for i := 0; i < maxSubagentCacheEntries; i++ {
		k := fmt.Sprintf("%s:inactive-%04d", parentID, i)
		flavor.subagentWatchStates[k] = &subagentWatchState{
			active:         false,
			hasCursor:      true,
			lastActivityAt: base.Add(time.Duration(i) * time.Second),
		}
	}
	flavor.subagentMu.Unlock()

	// Claiming another entry past maxSubagentCacheEntries must evict inactive
	// entries only and NEVER wipe the live watcher or its cursor.
	newChild := "cb06ebdb-f8c4-4d47-a239-5dc478c59333"
	newClaimID, _, newDone, ok := flavor.claimInitialSubagentWatch(parentID, newChild, "call_new", "self", "New Worker", time.Now())
	if !ok {
		t.Fatal("failed to claim new watcher after eviction")
	}
	defer flavor.releaseSubagentWatch(parentID, newChild, newClaimID, newDone, nil)
	defer flavor.releaseSubagentWatch(parentID, liveChild, liveClaimID, liveDone, nil)

	flavor.subagentMu.Lock()
	liveState := flavor.subagentWatchStates[parentID+":"+liveChild]
	flavor.subagentMu.Unlock()
	if liveState == nil || !liveState.active || liveState.claimID != liveClaimID || liveState.transcriptOffset != 4096 {
		t.Fatalf("live watcher state corrupted by eviction: %+v", liveState)
	}
}

func TestWatchSubagentTwoReportsOnDiskDelimitsRoundsByTimestampAndOffset(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d"
	base := time.Now().UTC().Add(-2 * time.Minute)

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
		"subagentDescriptor": map[string]any{
			"typeName": "self",
			"role":     "Two-Round Worker",
		},
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "launch.json"), map[string]any{
		"sender":    parentID,
		"timestamp": base.Format(time.RFC3339Nano),
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_launch_1", "name": "invoke_subagent"},
			},
		},
	})

	// Put BOTH rounds' transcript steps and BOTH rounds' reports on disk
	// (with reverse-sorted filenames: "z-report-1.json" is earlier than "a-report-2.json"!)
	// BEFORE Round 1's watcher drains!
	fullPath := filepath.Join(appDataDir, "brain", childID, ".system_generated", "logs", "transcript_full.jsonl")
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "status": "DONE",
		"created_at": base.Add(10 * time.Second).Format(time.RFC3339Nano),
		"model":      "gemini-4-neon-high", "input_tokens": 1111, "output_tokens": 100,
		"content": "Round 1 answer.",
	})
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 2, "type": "PLANNER_RESPONSE", "status": "DONE",
		"created_at": base.Add(40 * time.Second).Format(time.RFC3339Nano),
		"model":      "gemini-4-neon-high", "input_tokens": 2222, "output_tokens": 200,
		"content": "Round 2 answer.",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "z-report-1.json"), map[string]any{
		"sender":    childID,
		"timestamp": base.Add(12 * time.Second).Format(time.RFC3339Nano),
		"content":   "Round 1 report.",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "a-report-2.json"), map[string]any{
		"sender":    childID,
		"timestamp": base.Add(42 * time.Second).Format(time.RFC3339Nano),
		"content":   "Round 2 report.",
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond

	var r1Events []provider.ProviderEvent
	flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
		SessionID:        parentID,
		ThreadID:         "t-two-reports",
		TurnID:           "turn-1",
		ToolCallID:       "call_launch_1",
		TranscriptRootID: "call_launch_1",
		Started:          acp.NormalizedToolStart{SubagentType: "self", Description: "Two-Round Worker"},
		Emit: func(evt provider.ProviderEvent) {
			r1Events = append(r1Events, evt)
		},
	})

	var r1In int
	var r1Report string
	for _, ev := range r1Events {
		if ev.Kind == provider.EventSubagentUsage && ev.SubagentUsage != nil {
			for _, m := range ev.SubagentUsage.Models {
				r1In += m.InputTokens
			}
		}
		if ev.Kind == provider.EventBackgroundTaskNotification {
			r1Report = ev.Content
		}
		if ev.Kind == provider.EventTextDelta && ev.Content == "Round 2 answer." {
			t.Fatal("Round 1 consumed Round 2 transcript step past signalTime boundary")
		}
	}
	if r1Report != "Round 1 report." {
		t.Fatalf("Round 1 report = %q, want 'Round 1 report.' (earliest timestamp must win over reverse filename order)", r1Report)
	}
	if r1In != 1111 {
		t.Fatalf("Round 1 InputTokens = %d, want 1111", r1In)
	}

	// Now Round 2 resumes and must consume ONLY Round 2's step (2222) and report ("Round 2 report.").
	handle := flavor.PrepareSubagentResume(context.Background(), parentID, &acp.ToolCallUpdate{
		ToolCallID: "call_send_2",
		Name:       "send_message",
		RawInput:   json.RawMessage(`{"Recipient":"` + childID + `","Message":"Continue."}`),
	})
	if handle == nil || !handle.Claim("call_send_2") {
		t.Fatal("failed to prepare/claim Round 2")
	}
	var r2Events []provider.ProviderEvent
	handle.Watch(context.Background(), acp.SubagentLaunchContext{
		SessionID:        parentID,
		ThreadID:         "t-two-reports",
		TurnID:           "turn-2",
		ToolCallID:       "call_send_2",
		TranscriptRootID: "call_launch_1",
		Started:          acp.NormalizedToolStart{SubagentType: "self", Description: "Two-Round Worker"},
		Emit: func(evt provider.ProviderEvent) {
			r2Events = append(r2Events, evt)
		},
	})
	var r2In int
	var r2Report string
	for _, ev := range r2Events {
		if ev.Kind == provider.EventSubagentUsage && ev.SubagentUsage != nil {
			for _, m := range ev.SubagentUsage.Models {
				r2In += m.InputTokens
			}
		}
		if ev.Kind == provider.EventBackgroundTaskNotification {
			r2Report = ev.Content
		}
	}
	if r2Report != "Round 2 report." {
		t.Fatalf("Round 2 report = %q, want 'Round 2 report.'", r2Report)
	}
	if r2In != 2222 {
		t.Fatalf("Round 2 InputTokens = %d, want 2222", r2In)
	}
}

func TestWatchSubagentInitialLaunchDoesNotOverwritePriorResumeClaim(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childID := "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", childID+".json"), map[string]any{
		"conversationId": childID,
		"state":          "SUBAGENT_STATE_ALIVE",
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", childID, ".system_generated", "messages", "launch.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_launch_1", "name": "invoke_subagent"},
			},
		},
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "messages", "report-1.json"), map[string]any{
		"sender":    childID,
		"timestamp": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano),
		"content":   "Fast round 1 report.",
	})

	flavor := NewFlavor(appDataDir)
	flavor.subagentPollInterval = 10 * time.Millisecond

	// Simulate send_message claiming Round 2 BEFORE the initial WatchSubagent attaches.
	handle := flavor.PrepareSubagentResume(context.Background(), parentID, &acp.ToolCallUpdate{
		ToolCallID: "call_send_2",
		Name:       "send_message",
		RawInput:   json.RawMessage(`{"Recipient":"` + childID + `","Message":"Next"}`),
	})
	if handle == nil || !handle.Claim("call_send_2") {
		t.Fatal("resume Claim failed before initial attach")
	}
	defer handle.Release()

	var initialEvents []provider.ProviderEvent
	flavor.WatchSubagent(context.Background(), acp.SubagentLaunchContext{
		SessionID:  parentID,
		ThreadID:   "t-race",
		TurnID:     "turn-1",
		ToolCallID: "call_launch_1",
		Started:    acp.NormalizedToolStart{SubagentType: "self"},
		Emit: func(evt provider.ProviderEvent) {
			initialEvents = append(initialEvents, evt)
		},
	})
	if len(initialEvents) != 0 {
		t.Fatalf("late initial WatchSubagent emitted %d events over active resume claim", len(initialEvents))
	}
	flavor.subagentMu.Lock()
	st := flavor.subagentWatchStates[parentID+":"+childID]
	flavor.subagentMu.Unlock()
	if st == nil || !st.active || st.activeCallID != "call_send_2" {
		t.Fatalf("resume claim overwritten by late initial WatchSubagent: %+v", st)
	}
}

func TestEnrichToolStartTranslatesSubagentAndTaskIDs(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	parentID := "11e12b7c-2611-46da-aab9-cac3b08655d1"
	child1 := "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d"
	child2 := "cb06ebdb-f8c4-4d47-a239-5dc478c59333"

	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", child1+".json"), map[string]any{
		"conversationId": child1,
		"state":          "SUBAGENT_STATE_ALIVE",
		"subagentDescriptor": map[string]any{
			"typeName": "self",
			"role":     "Track 2 Triage & Store Implementer",
		},
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", parentID, ".system_generated", "subagents", child2+".json"), map[string]any{
		"conversationId": child2,
		"state":          "SUBAGENT_STATE_ALIVE",
		"subagentDescriptor": map[string]any{
			"typeName": "self",
			"role":     "Track 3 Security Auditor",
		},
	})
	writeJSONFile(t, filepath.Join(appDataDir, "brain", child1, ".system_generated", "messages", "launch.json"), map[string]any{
		"sender": parentID,
		"sourceMetadata": map[string]any{
			"tool": map[string]any{
				"conversationId": parentID,
				"toolCall":       map[string]any{"id": "call_launch_1", "name": "invoke_subagent"},
			},
		},
	})

	flavor := NewFlavor(appDataDir)
	ctx := context.Background()

	// 1. Parent send_message -> child1
	uSend := &acp.ToolCallUpdate{
		Name:     "send_message",
		RawInput: json.RawMessage(`{"Recipient":"` + child1 + `","Message":"ping"}`),
	}
	normSend := flavor.NormalizeToolStart(uSend)
	flavor.EnrichToolStart(ctx, parentID, "", uSend, &normSend)
	if normSend.ExtraMeta["recipient_description"] != "Track 2 Triage & Store Implementer" {
		t.Fatalf("parent send_message recipient_description = %v, want Track 2 Triage & Store Implementer", normSend.ExtraMeta["recipient_description"])
	}

	// 2. Child1 send_message -> parent
	uChildToParent := &acp.ToolCallUpdate{
		Name:     "send_message",
		RawInput: json.RawMessage(`{"Recipient":"` + parentID + `","Message":"done"}`),
	}
	normC2P := flavor.NormalizeToolStart(uChildToParent)
	flavor.EnrichToolStart(ctx, child1, "call_launch_1", uChildToParent, &normC2P)
	if normC2P.ExtraMeta["recipient_description"] != "Parent Agent" {
		t.Fatalf("child->parent recipient_description = %v, want Parent Agent", normC2P.ExtraMeta["recipient_description"])
	}

	// 3. Child1 send_message -> sibling child2
	uChildToSib := &acp.ToolCallUpdate{
		Name:     "send_message",
		RawInput: json.RawMessage(`{"Recipient":"` + child2 + `","Message":"check"}`),
	}
	normC2S := flavor.NormalizeToolStart(uChildToSib)
	flavor.EnrichToolStart(ctx, child1, "call_launch_1", uChildToSib, &normC2S)
	if normC2S.ExtraMeta["recipient_description"] != "Track 3 Security Auditor" {
		t.Fatalf("child->sibling recipient_description = %v, want Track 3 Security Auditor", normC2S.ExtraMeta["recipient_description"])
	}

	// 4. manage_subagents kill with UUIDs -> resolved role names
	uKill := &acp.ToolCallUpdate{
		Name:     "manage_subagents",
		RawInput: json.RawMessage(`{"Action":"kill","ConversationIds":["` + child1 + `","` + child2 + `"]}`),
	}
	normKill := flavor.NormalizeToolStart(uKill)
	flavor.EnrichToolStart(ctx, parentID, "", uKill, &normKill)
	var killIn struct {
		Description string   `json:"description"`
		Targets     []string `json:"targets"`
	}
	if err := json.Unmarshal(normKill.Input, &killIn); err != nil {
		t.Fatalf("unmarshal manage_subagents input: %v", err)
	}
	if killIn.Description != "Kill Track 2 Triage & Store Implementer, Track 3 Security Auditor" {
		t.Fatalf("manage_subagents kill description = %q", killIn.Description)
	}

	// 5. manage_task strips own UUID and resolves subagent UUID
	uOwnTask := &acp.ToolCallUpdate{
		Name:     "manage_task",
		RawInput: json.RawMessage(`{"Action":"status","TaskId":"` + parentID + `/task-42"}`),
	}
	normOwnTask := flavor.NormalizeToolStart(uOwnTask)
	flavor.EnrichToolStart(ctx, parentID, "", uOwnTask, &normOwnTask)
	var taskIn struct {
		Description string `json:"description"`
	}
	_ = json.Unmarshal(normOwnTask.Input, &taskIn)
	if taskIn.Description != "status task-42" {
		t.Fatalf("own manage_task description = %q, want 'status task-42'", taskIn.Description)
	}

	uChildTask := &acp.ToolCallUpdate{
		Name:     "manage_task",
		RawInput: json.RawMessage(`{"Action":"status","TaskId":"` + child1 + `/task-893"}`),
	}
	normChildTask := flavor.NormalizeToolStart(uChildTask)
	flavor.EnrichToolStart(ctx, parentID, "", uChildTask, &normChildTask)
	_ = json.Unmarshal(normChildTask.Input, &taskIn)
	if taskIn.Description != "status Track 2 Triage & Store Implementer / task-893" {
		t.Fatalf("child manage_task description = %q", taskIn.Description)
	}
}

func TestSpontaneousWakeUsageCollectionAndCursorAdvance(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	sessionID := "11e12b7c-2611-46da-aab9-cac3b08655d1"
	fullPath := filepath.Join(appDataDir, "brain", sessionID, ".system_generated", "logs", "transcript_full.jsonl")

	// Steps 1-2 belong to an explicit session/prompt turn (already accounted by ACP result.usage).
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "status": "DONE",
		"model": "gemini-4-neon-high", "input_tokens": 10000, "cache_read_tokens": 50000, "output_tokens": 500,
	})
	flavor := NewFlavor(appDataDir)
	flavor.AdvanceSpontaneousWakeUsageCursor(context.Background(), sessionID)

	// Spontaneous wake appends steps 2-3.
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 2, "type": "PLANNER_RESPONSE", "status": "DONE",
		"model": "gemini-4-neon-high", "input_tokens": 2500, "cache_read_tokens": 80000, "output_tokens": 300,
	})
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 3, "type": "PLANNER_RESPONSE", "status": "DONE",
		"model": "gemini-4-neon-high", "input_tokens": 1500, "cache_read_tokens": 82000, "output_tokens": 200,
	})

	total, models := flavor.CollectSpontaneousWakeUsage(context.Background(), sessionID, "gemini-4-neon")
	if total == nil || total.InputTokens != 4000 || total.CacheReadInputTokens != 162000 || total.OutputTokens != 500 {
		t.Fatalf("wake total = %+v, want in=4000 cache=162000 out=500", total)
	}
	if len(models) != 1 || models[0].Model != "gemini-4-neon" || models[0].InputTokens != 4000 {
		t.Fatalf("wake models = %+v", models)
	}
	// Second call with no new lines must return nil (no double-counting).
	if total2, models2 := flavor.CollectSpontaneousWakeUsage(context.Background(), sessionID, "gemini-4-neon"); total2 != nil || len(models2) != 0 {
		t.Fatalf("second CollectSpontaneousWakeUsage = (%+v, %+v), want (nil, nil)", total2, models2)
	}
}

func TestSpontaneousWakeUsageDrainsSplitLineLargerThanOneMiB(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	sessionID := "11e12b7c-2611-46da-aab9-cac3b08655d1"
	fullPath := filepath.Join(appDataDir, "brain", sessionID, ".system_generated", "logs", "transcript_full.jsonl")

	// Construct a single valid PLANNER_RESPONSE JSONL line of ~1.4 MiB (between
	// maxTranscriptReadChunkBytes=1 MiB and maxTranscriptLineBytes=2 MiB) so
	// readNewJSONLLinesContained must span two 1 MiB reads before reaching '\n'.
	flavor := NewFlavor(appDataDir)
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "status": "DONE",
		"model": "gemini-4-neon-high", "input_tokens": 500, "output_tokens": 50,
	})
	flavor.AdvanceSpontaneousWakeUsageCursor(context.Background(), sessionID)

	bigContent := strings.Repeat("x", (1400 * 1024))
	appendJSONLLine(t, fullPath, map[string]any{
		"step_index": 2, "type": "PLANNER_RESPONSE", "status": "DONE",
		"model": "gemini-4-neon-high", "input_tokens": 3333, "cache_read_tokens": 44444, "output_tokens": 555,
		"content": bigContent,
	})

	total, models := flavor.CollectSpontaneousWakeUsage(context.Background(), sessionID, "gemini-4-neon")
	if total == nil || total.InputTokens != 3333 || total.CacheReadInputTokens != 44444 || total.OutputTokens != 555 {
		t.Fatalf("split-line wake total = %+v, want in=3333 cache=44444 out=555", total)
	}
	if len(models) != 1 || models[0].Model != "gemini-4-neon" {
		t.Fatalf("split-line wake models = %+v", models)
	}
}

// A lookup whose read fails records no miss: the next lookup of the same
// unchanged DB+WAL reads it again instead of trusting a scan that never
// finished.
func TestLookupBackgroundCommandsReadErrorRecordsNoMiss(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	sessionID := "8a1d0c55-4f0e-4c59-9a43-3b7f5f0b8b11"
	dbPath := filepath.Join(appDataDir, "conversations", sessionID+".db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// idx without INTEGER affinity holds a value no scan into int accepts:
	// the row read fails the way a damaged page does.
	if _, err := db.Exec(`CREATE TABLE steps (idx, step_type INTEGER, status INTEGER, metadata BLOB, task_details BLOB, error_details BLOB, step_payload BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`INSERT INTO steps (idx, step_type, status, metadata, task_details) VALUES ('unreadable', 132, ?, X'00', X'00')`,
		cortexStepStatusRunning,
	); err != nil {
		t.Fatal(err)
	}

	flavor := NewFlavor(appDataDir)
	var opens int
	flavor.bgLookupOpenHook = func() { opens++ }
	for range 2 {
		if got := flavor.LookupBackgroundCommands(context.Background(), sessionID, []string{"call_bg"}, false, -1); len(got) != 0 {
			t.Fatalf("lookup = %+v, want empty", got)
		}
	}
	if opens != 2 {
		t.Fatalf("opens = %d, want 2: a failed read cached a miss", opens)
	}
}
