package triage

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/usageledger"
)

func TestAgyBackgroundSubagentLifecycleThroughTriage(t *testing.T) {
	router, st, bus := newTestRouter(t)
	createGeneratedImageThread(t, st, "t-agy-sub", "agy")

	now := time.Now()
	if err := router.Handle(provider.ProviderEvent{
		Kind:      provider.EventTurnStart,
		ThreadID:  "t-agy-sub",
		TurnID:    "turn-1",
		Timestamp: now,
	}); err != nil {
		t.Fatalf("turn start: %v", err)
	}

	// 1. Launch Agent tool_call marked background (as acp.Session emits for tracked agy invoke_subagent).
	launchStartMeta, _ := json.Marshal(map[string]any{
		"toolName":        "Agent",
		"subagent_launch": true,
		"description":     "Note Reader",
		"subagent_type":   "research",
		"is_background":   true,
		"provider":        "agy",
		"input": map[string]any{
			"subagent_type":     "research",
			"description":       "Note Reader",
			"prompt":            "Read note.txt",
			"model":             "flash",
			"run_in_background": true,
		},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind:      provider.EventToolStart,
		ThreadID:  "t-agy-sub",
		TurnID:    "turn-1",
		ItemID:    "launch-1",
		ItemType:  "Agent",
		Meta:      launchStartMeta,
		Timestamp: now,
	}); err != nil {
		t.Fatalf("launch start: %v", err)
	}

	// 2. Immediate ACP tool_call_update(completed) carries is_background:true so the launch stays running.
	launchAckMeta, _ := json.Marshal(map[string]any{
		"toolName":      "Agent",
		"is_background": true,
		"item_status":   "completed",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind:      provider.EventToolComplete,
		ThreadID:  "t-agy-sub",
		TurnID:    "turn-1",
		ItemID:    "launch-1",
		ItemType:  "Agent",
		Meta:      launchAckMeta,
		Timestamp: now.Add(20 * time.Millisecond),
	}); err != nil {
		t.Fatalf("launch ack: %v", err)
	}

	launch, found, err := st.GetThreadItem("t-agy-sub", "launch-1")
	if err != nil || !found {
		t.Fatalf("launch row missing: found=%v err=%v", found, err)
	}
	if launch.Status != statusRunning || !launch.IsBackground {
		t.Fatalf("launch after ack = status:%q bg:%v, want running + bg=true", launch.Status, launch.IsBackground)
	}

	// 3. Out-of-band watcher stamps task_id, agent_id, subagent_model, run_effort.
	stampMeta, _ := json.Marshal(map[string]any{
		"task_id":        "child-conv-1",
		"agent_id":       "child-conv-1",
		"subagent_model": "gemini-4-hydrogen",
		"run_effort":     "high",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind:      provider.EventToolStart,
		ThreadID:  "t-agy-sub",
		TurnID:    "turn-1",
		ItemID:    "launch-1",
		Meta:      stampMeta,
		Timestamp: now.Add(40 * time.Millisecond),
	}); err != nil {
		t.Fatalf("stamp meta: %v", err)
	}

	// 4. Child transcript items (thinking, Read tool call, text) + live SubagentProgress.
	thinkMeta, _ := json.Marshal(map[string]any{provider.MetaTranscriptSnapshotKey: true})
	if err := router.Handle(provider.ProviderEvent{
		Kind:            provider.EventThinking,
		ThreadID:        "t-agy-sub",
		TurnID:          "turn-1",
		ItemID:          "agy-sub:child-conv-1:think:1",
		ParentToolUseID: "launch-1",
		Content:         "Checking note.txt",
		Meta:            thinkMeta,
		Timestamp:       now.Add(50 * time.Millisecond),
	}); err != nil {
		t.Fatalf("child thinking: %v", err)
	}

	readStartMeta, _ := json.Marshal(map[string]any{
		"toolName": "Read",
		"input":    map[string]any{"file_path": "/tmp/note.txt"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind:            provider.EventToolStart,
		ThreadID:        "t-agy-sub",
		TurnID:          "turn-1",
		ItemID:          "agy-sub:child-conv-1:tool:1:0",
		ItemType:        "Read",
		ParentToolUseID: "launch-1",
		Meta:            readStartMeta,
		Timestamp:       now.Add(60 * time.Millisecond),
	}); err != nil {
		t.Fatalf("child read start: %v", err)
	}
	readDoneMeta, _ := json.Marshal(map[string]any{
		"toolName":    "Read",
		"item_status": "completed",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind:            provider.EventToolComplete,
		ThreadID:        "t-agy-sub",
		TurnID:          "turn-1",
		ItemID:          "agy-sub:child-conv-1:tool:1:0",
		ItemType:        "Read",
		ParentToolUseID: "launch-1",
		Content:         "1: SECRET_VALUE=42",
		ContentPresent:  true,
		Meta:            readDoneMeta,
		Timestamp:       now.Add(70 * time.Millisecond),
	}); err != nil {
		t.Fatalf("child read complete: %v", err)
	}

	progressMeta := provider.SubagentProgressMeta{
		TaskID:       "child-conv-1",
		ToolUses:     2,
		TotalTokens:  8634,
		DurationMs:   3100,
		Activity:     "Read: note.txt",
		LastToolName: "Read",
		AgentType:    "research",
	}
	progressJSON, _ := json.Marshal(progressMeta)
	if err := router.Handle(provider.ProviderEvent{
		Kind:      provider.EventSubagentProgress,
		ThreadID:  "t-agy-sub",
		TurnID:    "turn-1",
		ItemID:    "launch-1",
		Meta:      progressJSON,
		Timestamp: now.Add(80 * time.Millisecond),
	}); err != nil {
		t.Fatalf("subagent progress: %v", err)
	}

	// 5. Settlement notification closes the card and writes complete:launch-1 with final counters + report preview.
	notifMeta, _ := json.Marshal(map[string]any{
		"task_id":     "child-conv-1",
		"tool_use_id": "launch-1",
		"status":      "completed",
		"source":      "agy_transcript",
		"usage":       progressMeta,
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind:      provider.EventBackgroundTaskNotification,
		ThreadID:  "t-agy-sub",
		TurnID:    "turn-1",
		ItemID:    "launch-1",
		Content:   "SECRET_VALUE is 42.",
		Meta:      notifMeta,
		Timestamp: now.Add(100 * time.Millisecond),
	}); err != nil {
		t.Fatalf("background notification: %v", err)
	}

	// Verify launch row carries resolved subagent_model, run_effort, and task_id.
	launch, found, err = st.GetThreadItem("t-agy-sub", "launch-1")
	if err != nil || !found {
		t.Fatalf("launch lookup: found=%v err=%v", found, err)
	}
	var launchMeta map[string]any
	if err := json.Unmarshal([]byte(launch.Meta), &launchMeta); err != nil {
		t.Fatalf("unmarshal launch meta: %v", err)
	}
	if launchMeta["subagent_model"] != "gemini-4-hydrogen" ||
		launchMeta["run_effort"] != "high" ||
		launchMeta["task_id"] != "child-conv-1" {
		t.Fatalf("launch meta missing stamps: %+v", launchMeta)
	}

	// Verify child rows persisted under launch-1.
	allItems, err := st.ListItems("t-agy-sub")
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	var childCount int
	for _, it := range allItems {
		if it.ParentID == "launch-1" {
			childCount++
		}
	}
	if childCount < 2 {
		t.Fatalf("expected >= 2 child rows parented to launch-1, got %d", childCount)
	}

	// Verify completion sibling complete:launch-1 carries persisted subagentProgress and report preview.
	comp, found, err := st.GetThreadItem("t-agy-sub", ToolCompletionID("launch-1"))
	if err != nil || !found {
		t.Fatalf("completion sibling missing: found=%v err=%v", found, err)
	}
	if comp.Status != statusCompleted {
		t.Fatalf("completion status = %q, want completed", comp.Status)
	}
	if !strings.Contains(comp.PayloadMeta, "SECRET_VALUE is 42.") {
		t.Fatalf("completion payloadMeta missing report preview: %s", comp.PayloadMeta)
	}
	var compMeta struct {
		NotificationOutputLoaded bool                          `json:"notification_output_loaded"`
		SubagentProgress         provider.SubagentProgressMeta `json:"subagentProgress"`
	}
	if err := json.Unmarshal([]byte(comp.Meta), &compMeta); err != nil {
		t.Fatalf("unmarshal completion meta: %v", err)
	}
	if !compMeta.NotificationOutputLoaded {
		t.Fatalf("expected notification_output_loaded=true in %s", comp.Meta)
	}
	if compMeta.SubagentProgress.ToolUses != 2 || compMeta.SubagentProgress.TotalTokens != 8634 {
		t.Fatalf("completion subagentProgress = %+v, want toolUses=2 totalTokens=8634", compMeta.SubagentProgress)
	}

	// Verify live progress event was fanned out on the bus.
	var sawLiveProgress bool
	for _, emitted := range bus.snapshot() {
		if emitted.eventName == string(eventchan.ProviderSubagentProgress) {
			sawLiveProgress = true
			break
		}
	}
	if !sawLiveProgress {
		t.Fatal("expected provider:subagent_progress event on bus")
	}
}

func TestAgySubagentResumeCarrierAndUsageLedgerThroughTriage(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createGeneratedImageThread(t, st, "t-agy-resume", "agy")

	now := time.Now()
	if err := router.Handle(provider.ProviderEvent{
		Kind:      provider.EventTurnStart,
		ThreadID:  "t-agy-resume",
		TurnID:    "turn-1",
		Timestamp: now,
	}); err != nil {
		t.Fatalf("turn start: %v", err)
	}

	// Round 1: initial invoke_subagent launch, identity stamp, subagent usage, and settlement.
	launchStartMeta, _ := json.Marshal(map[string]any{
		"toolName":        "Agent",
		"subagent_launch": true,
		"description":     "Track 2 Implementer",
		"subagent_type":   "self",
		"is_background":   true,
		"provider":        "agy",
		"input": map[string]any{
			"subagent_type":     "self",
			"description":       "Track 2 Implementer",
			"prompt":            "Implement Track 2.",
			"run_in_background": true,
		},
	})
	for _, ev := range []provider.ProviderEvent{
		{Kind: provider.EventToolStart, ThreadID: "t-agy-resume", TurnID: "turn-1", ItemID: "launch-1", ItemType: "Agent", Meta: launchStartMeta, Timestamp: now},
		{Kind: provider.EventToolComplete, ThreadID: "t-agy-resume", TurnID: "turn-1", ItemID: "launch-1", ItemType: "Agent", Meta: json.RawMessage(`{"toolName":"Agent","is_background":true,"item_status":"completed"}`), Timestamp: now.Add(10 * time.Millisecond)},
		{Kind: provider.EventToolStart, ThreadID: "t-agy-resume", TurnID: "turn-1", ItemID: "launch-1", Meta: json.RawMessage(`{"task_id":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","agent_id":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","subagent_model":"gemini-4-neon","run_effort":"high"}`), Timestamp: now.Add(20 * time.Millisecond)},
		{
			Kind:     provider.EventSubagentUsage,
			ThreadID: "t-agy-resume",
			TurnID:   "turn-1",
			ItemID:   "launch-1",
			SubagentUsage: &provider.SubagentUsageBatch{
				BatchKey: "agy-sub:child-1:launch-1:steps:1-1",
				Models: []provider.ModelTokenUsage{{
					Model:      "gemini-4-neon",
					TokenUsage: provider.TokenUsage{InputTokens: 3000, CacheReadInputTokens: 40000, OutputTokens: 500},
				}},
			},
			Timestamp: now.Add(30 * time.Millisecond),
		},
		{
			Kind:      provider.EventBackgroundTaskNotification,
			ThreadID:  "t-agy-resume",
			TurnID:    "turn-1",
			ItemID:    "launch-1",
			Content:   "Round 1 complete.",
			Meta:      json.RawMessage(`{"task_id":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","tool_use_id":"launch-1","status":"completed","source":"agy_inbox","usage":{"taskId":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","toolUses":1,"totalTokens":3500,"durationMs":1000}}`),
			Timestamp: now.Add(40 * time.Millisecond),
		},
	} {
		if err := router.Handle(ev); err != nil {
			t.Fatalf("round 1 handle %s: %v", ev.Kind, err)
		}
	}

	// Round 2: SendMessage wakes idle subagent as a resume carrier.
	sendStartMeta, _ := json.Marshal(map[string]any{
		"toolName":              "SendMessage",
		"recipient_description": "Track 2 Implementer",
		"recipient_task_id":     "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
		"input": map[string]any{
			"to":      "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
			"message": "Fix cancelEvictedChild.",
		},
	})
	carrierMeta, _ := json.Marshal(provider.SubagentResumeCarrierMeta{
		MetaUpdateOnly:   true,
		TaskID:           "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
		AgentID:          "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
		Provider:         "agy",
		TranscriptRootID: "launch-1",
		ResumesToolUseID: "launch-1",
		SubagentType:     "self",
		Description:      "Track 2 Implementer",
		SubagentModel:    "gemini-4-neon",
		RunEffort:        "high",
	})
	resumePromptEvt := provider.NewSubagentResumePromptEvent("t-agy-resume", "turn-1", "send-2", "launch-1", "Fix cancelEvictedChild.", now.Add(115*time.Millisecond))
	for _, ev := range []provider.ProviderEvent{
		{Kind: provider.EventToolStart, ThreadID: "t-agy-resume", TurnID: "turn-1", ItemID: "send-2", ItemType: "SendMessage", Meta: sendStartMeta, Timestamp: now.Add(100 * time.Millisecond)},
		{Kind: provider.EventToolStart, ThreadID: "t-agy-resume", TurnID: "turn-1", ItemID: "send-2", Meta: carrierMeta, Timestamp: now.Add(110 * time.Millisecond)},
		*resumePromptEvt,
		{Kind: provider.EventToolComplete, ThreadID: "t-agy-resume", TurnID: "turn-1", ItemID: "send-2", ItemType: "SendMessage", Meta: json.RawMessage(`{"toolName":"SendMessage","is_background":true,"task_id":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","item_status":"completed"}`), Timestamp: now.Add(120 * time.Millisecond)},
		{
			Kind:     provider.EventSubagentUsage,
			ThreadID: "t-agy-resume",
			TurnID:   "turn-1",
			ItemID:   "send-2",
			SubagentUsage: &provider.SubagentUsageBatch{
				BatchKey: "agy-sub:child-1:send-2:steps:5-5",
				Models: []provider.ModelTokenUsage{{
					Model:      "gemini-4-neon",
					TokenUsage: provider.TokenUsage{InputTokens: 2000, CacheReadInputTokens: 80000, OutputTokens: 400},
				}},
			},
			Timestamp: now.Add(130 * time.Millisecond),
		},
		{
			Kind:      provider.EventBackgroundTaskNotification,
			ThreadID:  "t-agy-resume",
			TurnID:    "turn-1",
			ItemID:    "send-2",
			Content:   "cancelEvictedChild fixed.",
			Meta:      json.RawMessage(`{"task_id":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","tool_use_id":"send-2","status":"completed","source":"agy_inbox","usage":{"taskId":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","toolUses":2,"totalTokens":2400,"durationMs":2000}}`),
			Timestamp: now.Add(140 * time.Millisecond),
		},
	} {
		if err := router.Handle(ev); err != nil {
			t.Fatalf("round 2 handle %s: %v", ev.Kind, err)
		}
	}

	// Verify carrier flipped to background Agent identity copying model & effort from original launch.
	carrier, found, err := st.GetThreadItem("t-agy-resume", "send-2")
	if err != nil || !found {
		t.Fatalf("carrier lookup: found=%v err=%v", found, err)
	}
	if !carrier.IsBackground || carrier.Status != statusRunning {
		t.Fatalf("carrier = bg:%v status:%q, want bg=true status=running", carrier.IsBackground, carrier.Status)
	}
	if !strings.HasPrefix(carrier.Summary, "Agent: ") {
		t.Fatalf("carrier summary = %q, want Agent: prefix", carrier.Summary)
	}
	var cm map[string]any
	if err := json.Unmarshal([]byte(carrier.Meta), &cm); err != nil {
		t.Fatalf("unmarshal carrier meta: %v", err)
	}
	if cm["transcript_root_id"] != "launch-1" || cm["subagent_model"] != "gemini-4-neon" || cm["run_effort"] != "high" || cm["provider"] != "agy" {
		t.Fatalf("carrier meta missing copied identity: %+v", cm)
	}

	// Verify resume prompt row landed under transcript root launch-1.
	promptRow, found, err := st.GetThreadItem("t-agy-resume", provider.SubagentOpeningPromptItemID("send-2"))
	if err != nil || !found {
		t.Fatalf("resume prompt row missing: found=%v err=%v", found, err)
	}
	if promptRow.ParentID != "launch-1" || promptRow.Summary != "Fix cancelEvictedChild." {
		t.Fatalf("resume prompt row = parent:%q summary:%q", promptRow.ParentID, promptRow.Summary)
	}

	// Verify Round 2 completion sibling settled on send-2.
	comp2, found, err := st.GetThreadItem("t-agy-resume", ToolCompletionID("send-2"))
	if err != nil || !found || comp2.Status != statusCompleted {
		t.Fatalf("round 2 completion sibling = found:%v status:%q err:%v", found, comp2.Status, err)
	}
	if !strings.Contains(comp2.PayloadMeta, "cancelEvictedChild fixed.") {
		t.Fatalf("round 2 completion missing report preview: %s", comp2.PayloadMeta)
	}

	// Verify subagent spend landed in usage_ledger for thread stats/costs while keeping thread_tallies parent-only.
	buckets, details, err := st.ReadUsageStats(store.UsageQuery{ThreadID: "t-agy-resume"})
	if err != nil {
		t.Fatalf("ReadUsageStats: %v", err)
	}
	if len(buckets) != 1 || buckets[0].InputTokens != 5000 || buckets[0].CacheReadInputTokens != 120000 || buckets[0].OutputTokens != 900 {
		t.Fatalf("usage stats buckets = %+v, want in=5000 cache=120000 out=900", buckets)
	}
	if len(details) != 1 || details[0].Model != "gemini-4-neon" || details[0].CostSource != "none" {
		t.Fatalf("usage stats details = %+v, want model=gemini-4-neon cost_source=none", details)
	}
	tallies, err := st.ThreadTallies([]string{"t-agy-resume"}, now)
	if err != nil {
		t.Fatalf("ThreadTallies: %v", err)
	}
	if tallies["t-agy-resume"].Tokens != 0 {
		t.Fatalf("thread_tallies tokens = %d, want 0 (subagent spend must not inflate parent own spend)", tallies["t-agy-resume"].Tokens)
	}
}

func TestAgyNonCarrierSendMessageStampsRecipientDescription(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createGeneratedImageThread(t, st, "t-agy-msg", "agy")

	now := time.Now()
	launchMeta, _ := json.Marshal(map[string]any{
		"toolName":        "Agent",
		"subagent_launch": true,
		"task_id":         "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
		"input": map[string]any{
			"description":   "Track 2 Implementer",
			"subagent_type": "self",
			"prompt":        "Do work.",
		},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t-agy-msg", ItemID: "launch-1", ItemType: "Agent", Meta: launchMeta, Timestamp: now,
	}); err != nil {
		t.Fatalf("launch: %v", err)
	}

	sendStart, _ := json.Marshal(map[string]any{
		"toolName": "SendMessage",
		"input":    map[string]any{"to": "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d", "message": "status?"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t-agy-msg", ItemID: "send-1", ItemType: "SendMessage", Meta: sendStart, Timestamp: now.Add(10 * time.Millisecond),
	}); err != nil {
		t.Fatalf("send start: %v", err)
	}
	// Agy completion has no Claude tool_use_result ack.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolComplete, ThreadID: "t-agy-msg", ItemID: "send-1", ItemType: "SendMessage",
		Content: "Message queued.", Meta: json.RawMessage(`{"toolName":"SendMessage","item_status":"completed"}`), Timestamp: now.Add(20 * time.Millisecond),
	}); err != nil {
		t.Fatalf("send complete: %v", err)
	}

	row, found, err := st.GetThreadItem("t-agy-msg", "send-1")
	if err != nil || !found {
		t.Fatalf("send-1 lookup: found=%v err=%v", found, err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(row.Meta), &m); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if m[MetaRecipientDescriptionKey] != "Track 2 Implementer" {
		t.Fatalf("recipient_description = %v, want 'Track 2 Implementer'", m[MetaRecipientDescriptionKey])
	}
}

func TestSubagentUsageStableTurnWorkflowAttributionIdempotencyAndPricing(t *testing.T) {
	st, dbPath := storetest.CloneFile(t)
	router := NewRouter(RouterConfig{Store: st, Emit: func(eventchan.Event) {}})
	holdWireRefresh(router)
	t.Cleanup(router.flushAllUsage)
	t.Cleanup(router.DrainWireItemRefresh)
	createGeneratedImageThread(t, st, "t-sub-attr", "agy")

	currentWorkItem := "wi-turn-a"
	router.SetUsageWorkItemResolver(func(threadID string) string {
		if threadID == "t-sub-attr" {
			return currentWorkItem
		}
		return ""
	})

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	// Turn A opens and launches a background subagent under workItem "wi-turn-a".
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: "t-sub-attr", TurnID: "turn-A", Timestamp: now,
	}); err != nil {
		t.Fatalf("turn-A start: %v", err)
	}
	launchMeta, _ := json.Marshal(map[string]any{
		"toolName": "Agent", "subagent_launch": true, "is_background": true,
		"task_id": "child-a", "provider": "agy",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t-sub-attr", TurnID: "turn-A", ItemID: "launch-A", ItemType: "Agent", Meta: launchMeta, Timestamp: now,
	}); err != nil {
		t.Fatalf("launch-A start: %v", err)
	}
	// Parent Turn A finishes with same model ("claude-sonnet-4-6") as the child will use.
	parentOwn := provider.TokenUsage{InputTokens: 1000, OutputTokens: 200}
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnComplete, ThreadID: "t-sub-attr", TurnID: "turn-A", Timestamp: now.Add(time.Second),
		TurnComplete: &provider.WireTurnCompleteMeta{
			UsageScope: "acp:1:sess",
			StopReason: "end_turn",
			Usage:      &parentOwn,
			OwnUsage:   &parentOwn,
			ModelUsage: []provider.ModelTokenUsage{{Model: "claude-sonnet-4-6", TokenUsage: parentOwn}},
		},
	}); err != nil {
		t.Fatalf("turn-A complete: %v", err)
	}

	// Turn B opens AND workflow runner clears/changes workItem to "wi-turn-b".
	currentWorkItem = "wi-turn-b"
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: "t-sub-attr", TurnID: "turn-B", TurnIndex: 1, Timestamp: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("turn-B start: %v", err)
	}

	// Child launched in Turn A reports usage LATE (while Turn B is open and workItem changed).
	// Deliver the same BatchKey TWICE to verify idempotency.
	childUsageEvt := provider.ProviderEvent{
		Kind:     provider.EventSubagentUsage,
		ThreadID: "t-sub-attr",
		TurnID:   "turn-A",
		ItemID:   "launch-A",
		SubagentUsage: &provider.SubagentUsageBatch{
			BatchKey: "agy-sub:child-a:launch-A:steps:1-2",
			Models: []provider.ModelTokenUsage{{
				Model:      "claude-sonnet-4-6",
				TokenUsage: provider.TokenUsage{InputTokens: 4000, CacheReadInputTokens: 10000, OutputTokens: 800},
			}},
		},
		Timestamp: now.Add(3 * time.Second),
	}
	if err := router.Handle(childUsageEvt); err != nil {
		t.Fatalf("child usage #1: %v", err)
	}
	if err := router.Handle(childUsageEvt); err != nil {
		t.Fatalf("child usage duplicate #2: %v", err)
	}

	// Verify Turn A (and work item "wi-turn-a") owns both parent (1000/200) and child (4000/10000/800)
	// and duplicate delivery was ignored.
	wiAUsage, err := st.QueryWorkItemUsage("wi-turn-a")
	if err != nil {
		t.Fatalf("QueryWorkItemUsage wi-turn-a: %v", err)
	}
	if wiAUsage.InputTokens != 5000 || wiAUsage.CacheReadInputTokens != 10000 || wiAUsage.OutputTokens != 1000 {
		t.Fatalf("wi-turn-a usage = %+v, want in=5000 cache=10000 out=1000", wiAUsage)
	}
	// Verify Turn B / wi-turn-b received ZERO leaked child spend.
	wiBUsage, err := st.QueryWorkItemUsage("wi-turn-b")
	if err != nil {
		t.Fatalf("QueryWorkItemUsage wi-turn-b: %v", err)
	}
	if wiBUsage.InputTokens != 0 || wiBUsage.OutputTokens != 0 {
		t.Fatalf("wi-turn-b unexpectedly received leaked child spend: %+v", wiBUsage)
	}

	// Verify turn_id on persisted ledger rows is strictly Turn A's canonical persisted turn ID, never Turn B.
	const wantTurnA = "t-sub-attr:turn-A"
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = rawDB.Close() }()
	rows, err := rawDB.Query(`SELECT turn_id, work_item_id, input_tokens FROM usage_ledger WHERE thread_id = ? ORDER BY id ASC`, "t-sub-attr")
	if err != nil {
		t.Fatalf("query usage_ledger: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var count int
	for rows.Next() {
		var turnID, wi string
		var inTok int
		if err := rows.Scan(&turnID, &wi, &inTok); err != nil {
			t.Fatalf("scan usage_ledger: %v", err)
		}
		if turnID != wantTurnA || wi != "wi-turn-a" {
			t.Fatalf("usage_ledger row = turn:%q wi:%q in:%d, want %q / wi-turn-a", turnID, wi, inTok, wantTurnA)
		}
		count++
	}
	if count != 2 {
		t.Fatalf("usage_ledger row count = %d, want 2 (1 parent + 1 deduplicated child)", count)
	}

	// Verify estimated-dollar pricing through usageledger.PriceGroups.
	wiADetails, err := st.QueryWorkItemUsageDetail("wi-turn-a")
	if err != nil {
		t.Fatalf("QueryWorkItemUsageDetail wi-turn-a: %v", err)
	}
	spend, err := usageledger.PriceGroups(wiADetails)
	if err != nil {
		t.Fatalf("usageledger.PriceGroups: %v", err)
	}
	if spend.EstimatedUSD <= 0 || spend.UnpricedRows != 0 {
		t.Fatalf("usageledger spend = %+v, want EstimatedUSD > 0 and UnpricedRows == 0", spend)
	}

	// Verify parent own spend tally excludes child tokens (only 1200 from parentOwn).
	tallies, err := st.ThreadTallies([]string{"t-sub-attr"}, now.Add(4*time.Second))
	if err != nil {
		t.Fatalf("ThreadTallies: %v", err)
	}
	if tallies["t-sub-attr"].Tokens != 1200 {
		t.Fatalf("thread_tallies tokens = %d, want 1200 (parent own spend only)", tallies["t-sub-attr"].Tokens)
	}
}

func TestClaudeResumeCarrierPreservesPerRoundInheritedEffort(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createGeneratedImageThread(t, st, "t-claude-effort", "claude")

	now := time.Now()
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: "t-claude-effort", TurnID: "turn-1", Timestamp: now,
	}); err != nil {
		t.Fatalf("turn start: %v", err)
	}

	// Round 1 launch ran at run_effort="low" (without explicit subagent_effort).
	launchMeta, _ := json.Marshal(map[string]any{
		"toolName":        "Agent",
		"subagent_launch": true,
		"is_background":   true,
		"task_id":         "agent-1",
		"subagent_model":  "claude-sonnet-4-6",
		"run_effort":      "low",
		"input":           map[string]any{"description": "Investigator", "subagent_type": "Explore", "prompt": "Check logs"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t-claude-effort", TurnID: "turn-1", ItemID: "launch-1", ItemType: "Agent", Meta: launchMeta, Timestamp: now,
	}); err != nil {
		t.Fatalf("launch start: %v", err)
	}

	// Round 2 SendMessage carrier inherits session effort="high" (after user raised effort).
	sendStart, _ := json.Marshal(map[string]any{
		"toolName": "SendMessage",
		"input":    map[string]any{"to": "agent-1", "message": "Dig deeper"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t-claude-effort", TurnID: "turn-1", ItemID: "send-2", ItemType: "SendMessage", Meta: sendStart, Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("send start: %v", err)
	}
	rebindMeta, _ := json.Marshal(map[string]any{
		"meta_update_only": true,
		"task_id":          "agent-1",
		"subagent_type":    "Explore",
		"description":      "Investigator",
		"inherited_effort": "high",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t-claude-effort", TurnID: "turn-1", ItemID: "send-2", Meta: rebindMeta, Timestamp: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("rebind meta: %v", err)
	}
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolComplete, ThreadID: "t-claude-effort", TurnID: "turn-1", ItemID: "send-2", ItemType: "SendMessage",
		Meta: json.RawMessage(`{"toolName":"SendMessage","is_background":true,"task_id":"agent-1"}`), Timestamp: now.Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("send complete: %v", err)
	}

	carrier, found, err := st.GetThreadItem("t-claude-effort", "send-2")
	if err != nil || !found {
		t.Fatalf("carrier lookup: found=%v err=%v", found, err)
	}
	var cm map[string]any
	if err := json.Unmarshal([]byte(carrier.Meta), &cm); err != nil {
		t.Fatalf("unmarshal carrier meta: %v", err)
	}
	if cm["inherited_effort"] != "high" {
		t.Fatalf("carrier inherited_effort = %v, want high", cm["inherited_effort"])
	}
	if _, stamped := cm["run_effort"]; stamped {
		t.Fatalf("Claude resume carrier must not copy Round 1's run_effort='low' over Round 2's inherited_effort='high': %+v", cm)
	}
}
