package acp

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestACPChildToolCallRoutingAndDrop(t *testing.T) {
	t.Parallel()
	knownChild := "8d1d87ec-d2f0-472e-8626-2c83eefc2bc1"
	unknownChild := "989ea20e-190d-4886-b619-52dcb3fcd838"

	flavor := &testChildAndCompactionFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		launchByCID:   map[string]string{knownChild: "call_launch_1"},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, flavor, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	// Open parent assistant text block; child tool call must NOT split it.
	rawText, _ := json.Marshal(ContentBlock{Type: "text", Text: "Parent streaming..."})
	s.handleUpdate(SessionUpdate{SessionUpdate: "agent_message_chunk", Content: rawText})

	// Known child tool call must route under ParentToolUseID="call_launch_1".
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    knownChild + ":call_bash_1",
		Name:          "run_command",
		Kind:          "execute",
		Status:        "in_progress",
	})
	// Unknown foreign child tool call must be DROPPED (never leak to main timeline).
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    unknownChild + ":call_bash_2",
		Name:          "run_command",
		Kind:          "execute",
		Status:        "in_progress",
	})

	mu.Lock()
	defer mu.Unlock()
	var sawNested, sawLeaked, sawBlockStop bool
	for _, ev := range events {
		if ev.Kind == provider.EventContentBlockStop {
			sawBlockStop = true
		}
		if ev.Kind == provider.EventToolStart {
			if ev.ItemID == knownChild+":call_bash_1" {
				if ev.ParentToolUseID != "call_launch_1" {
					t.Fatalf("known child ParentToolUseID = %q, want call_launch_1", ev.ParentToolUseID)
				}
				sawNested = true
			}
			if ev.ItemID == unknownChild+":call_bash_2" {
				sawLeaked = true
			}
		}
	}
	if !sawNested {
		t.Fatal("expected known child tool call to be routed under call_launch_1")
	}
	if sawLeaked {
		t.Fatal("unknown foreign child tool call leaked to timeline")
	}
	if sawBlockStop {
		t.Fatal("child tool call must not close parent's active assistant text block")
	}
}

func TestACPChildInteractionQuestionNotAutoApprovedAndCarriesParentID(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.sessionID = "4d5f2b49-97b2-49e7-a214-7aff00575443"
	s.permissionPolicy = PolicyAutoAllowNonQuestion
	childUUID := "8d1d87ec-d2f0-472e-8626-2c83eefc2bc1"
	s.registerChildLaunch(childUUID, "launch-sub-1")

	req := RequestPermissionParams{
		SessionID: s.sessionID,
		ToolCall: ToolCallUpdate{
			ToolCallID: childUUID + ":interaction_42",
			Title:      "Choose an approach",
		},
		Options: []PermissionOption{
			{OptionID: "opt_a", Name: "Option A", Kind: "allow_once"},
			{OptionID: "opt_b", Name: "Option B", Kind: "allow_once"},
		},
	}
	s.handlePermissionRequest(json.RawMessage(`99`), req)

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == provider.EventUserInputRequest {
			if ev.ParentToolUseID != "launch-sub-1" {
				t.Fatalf("ParentToolUseID = %q, want launch-sub-1", ev.ParentToolUseID)
			}
			return
		}
	}
	t.Fatalf("expected EventUserInputRequest (not auto-approved) for child interaction_*, got %+v", events)
}

func TestACPNestedSubagentRoutesGrandchildToChildLaunch(t *testing.T) {
	t.Parallel()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childA := "11111111-1111-1111-1111-111111111111"
	childB := "22222222-2222-2222-2222-222222222222"

	fl := &bgCommandStubFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		resolved: map[string]string{
			parentID + ":" + childA: "launch-A",
			childA + ":" + childB:   "call-launch-B",
		},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = parentID
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	// childA launches childB via invoke_subagent; trackedSubagents records it under childA.
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    childA + ":call-launch-B",
		Name:          "invoke_subagent",
		Status:        "in_progress",
	})
	// Grandchild childB runs a tool call -> must resolve parentToolUseID = childA:call-launch-B.
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    childB + ":call-read-1",
		Name:          "read_file",
		Status:        "in_progress",
	})

	mu.Lock()
	defer mu.Unlock()
	var sawGrandchild bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolStart && ev.ItemID == childB+":call-read-1" {
			if ev.ParentToolUseID != childA+":call-launch-B" {
				t.Fatalf("grandchild ParentToolUseID = %q, want %q", ev.ParentToolUseID, childA+":call-launch-B")
			}
			sawGrandchild = true
		}
	}
	if !sawGrandchild {
		t.Fatalf("expected grandchild tool_call routed to childA:call-launch-B, got %+v", events)
	}
}

type fakeResumeHandle struct {
	info        SubagentResumeInfo
	claimResult bool
	watchedCh   chan SubagentLaunchContext
	released    atomic.Int32
	onRelease   func()
}

func (h *fakeResumeHandle) Info() SubagentResumeInfo { return h.info }

func (h *fakeResumeHandle) Claim(string) bool { return h.claimResult }

func (h *fakeResumeHandle) Watch(_ context.Context, launch SubagentLaunchContext) {
	if h.watchedCh != nil {
		h.watchedCh <- launch
	}
}

func (h *fakeResumeHandle) Release() {
	if h.onRelease != nil {
		h.onRelease()
	}
	h.released.Add(1)
}

type resumeSubagentFlavor struct {
	DefaultFlavor
	claimResult  bool
	watchedCh    chan SubagentLaunchContext
	wakeUsage    *provider.TokenUsage
	wakeModels   []provider.ModelTokenUsage
	prepareInfo  SubagentResumeInfo
	prepareFound bool
	lastHandle   *fakeResumeHandle
	nudgedCh     chan string
	onRelease    func()
}

func (f *resumeSubagentFlavor) CanTrackSubagent(sessionID string) bool { return sessionID != "" }

func (f *resumeSubagentFlavor) NormalizeToolStart(u *ToolCallUpdate) NormalizedToolStart {
	norm := f.DefaultFlavor.NormalizeToolStart(u)
	if u.Name == "send_message" {
		norm.ToolName = "SendMessage"
		norm.ItemType = "SendMessage"
	}
	return norm
}

func (f *resumeSubagentFlavor) EnrichToolStart(_ context.Context, _, _ string, u *ToolCallUpdate, norm *NormalizedToolStart) {
	if u.Name == "send_message" && f.prepareInfo.Description != "" {
		if norm.ExtraMeta == nil {
			norm.ExtraMeta = map[string]any{}
		}
		norm.ExtraMeta["recipient_description"] = f.prepareInfo.Description
	}
}

func (f *resumeSubagentFlavor) PrepareSubagentResume(_ context.Context, _ string, u *ToolCallUpdate) SubagentResumeHandle {
	if u.Name == "send_message" && f.prepareFound {
		h := &fakeResumeHandle{
			info:        f.prepareInfo,
			claimResult: f.claimResult,
			watchedCh:   f.watchedCh,
			onRelease:   f.onRelease,
		}
		f.lastHandle = h
		return h
	}
	return nil
}

func (f *resumeSubagentFlavor) NudgeSubagentWatchers(sessionID string) {
	if f.nudgedCh != nil {
		select {
		case f.nudgedCh <- sessionID:
		default:
		}
	}
}

func (f *resumeSubagentFlavor) WatchSubagent(_ context.Context, launch SubagentLaunchContext) {
	if f.watchedCh != nil {
		f.watchedCh <- launch
	}
}

func (f *resumeSubagentFlavor) CollectSpontaneousWakeUsage(_ context.Context, _, _ string) (*provider.TokenUsage, []provider.ModelTokenUsage) {
	u, m := f.wakeUsage, f.wakeModels
	f.wakeUsage = nil
	f.wakeModels = nil
	return u, m
}

func TestACPSendMessageResumesIdleSubagentAsCarrierAndCollectsWakeUsage(t *testing.T) {
	t.Parallel()
	watched := make(chan SubagentLaunchContext, 1)
	fl := &resumeSubagentFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		claimResult:   true,
		watchedCh:     watched,
		prepareFound:  true,
		prepareInfo: SubagentResumeInfo{
			ChildID:          "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
			TranscriptRootID: "call_launch_1",
			SubagentType:     "self",
			Description:      "Track 2 Implementer",
			Model:            "gemini-4-neon",
			Effort:           "high",
			Prompt:           "Apply final fix.",
		},
		wakeUsage: &provider.TokenUsage{InputTokens: 2000, CacheReadInputTokens: 50000, OutputTokens: 300},
		wakeModels: []provider.ModelTokenUsage{{
			Model:      "gemini-4-neon",
			TokenUsage: provider.TokenUsage{InputTokens: 2000, CacheReadInputTokens: 50000, OutputTokens: 300},
		}},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-parent"
	s.model = "gemini-4-neon"
	s.turnOpen = true
	s.spontaneousTurnOpen = true
	s.activeTurnID = "acp-wake-1"

	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "call_send_2",
		Name:       "send_message",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"Recipient":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","Message":"Apply final fix."}`),
	}, "")
	// Even if activeTurnID advances before completion, carrier/prompt/watcher
	// must bind to the turn that started the send_message call.
	s.mu.Lock()
	s.activeTurnID = "acp-wake-later"
	s.mu.Unlock()

	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "call_send_2",
		Name:       "send_message",
		Status:     "completed",
	}, "")

	select {
	case launch := <-watched:
		if launch.ToolCallID != "call_send_2" || launch.TranscriptRootID != "call_launch_1" || launch.TurnID != "acp-wake-1" {
			t.Fatalf("WatchSubagent launch = %+v", launch)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WatchSubagent not spawned for send_message resume carrier")
	}

	// Trailing usage_update closes the spontaneous wake and attaches wake usage.
	s.handleUsageUpdate(120000, 1000000)

	mu.Lock()
	defer mu.Unlock()
	var sawCarrierMeta, sawResumePrompt, sawBgComplete, sawWakeTurnUsage bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolStart && ev.ItemID == "call_send_2" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["meta_update_only"] == true && m["transcript_root_id"] == "call_launch_1" && m["task_id"] == "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d" && ev.TurnID == "acp-wake-1" {
				sawCarrierMeta = true
			}
		} else if ev.Kind == provider.EventUserText && ev.ParentToolUseID == "call_send_2" && ev.ItemID == provider.SubagentOpeningPromptItemID("call_send_2") && ev.ContentPresent && ev.Content == "Apply final fix." && ev.TurnID == "acp-wake-1" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m[provider.MetaSubagentResumePromptKey] == true && m[provider.MetaTranscriptRootIDKey] == "call_launch_1" {
				sawResumePrompt = true
			}
		} else if ev.Kind == provider.EventToolComplete && ev.ItemID == "call_send_2" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["is_background"] == true && m["task_id"] == "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d" {
				sawBgComplete = true
			}
		} else if ev.Kind == provider.EventTurnComplete {
			if wire, ok := ev.TurnComplete.(*provider.WireTurnCompleteMeta); ok && wire.Usage != nil {
				if wire.Usage.InputTokens == 2000 && len(wire.ModelUsage) == 1 && wire.ModelUsage[0].Model == "gemini-4-neon" {
					sawWakeTurnUsage = true
				}
			}
		}
	}
	if !sawCarrierMeta || !sawResumePrompt || !sawBgComplete {
		t.Fatalf("missing carrier events: meta=%v prompt=%v bgComplete=%v", sawCarrierMeta, sawResumePrompt, sawBgComplete)
	}
	if !sawWakeTurnUsage {
		t.Fatal("spontaneous wake EventTurnComplete did not attach CollectSpontaneousWakeUsage")
	}
}

func TestACPSendMessageToRunningSubagentStaysOrdinaryRow(t *testing.T) {
	t.Parallel()
	watched := make(chan SubagentLaunchContext, 1)
	fl := &resumeSubagentFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		claimResult:   false, // already active
		watchedCh:     watched,
		prepareFound:  true,
		prepareInfo: SubagentResumeInfo{
			ChildID:          "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
			TranscriptRootID: "call_launch_1",
			Description:      "Track 2 Implementer",
			Prompt:           "Also check X.",
		},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-parent"
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "call_send_live",
		Name:       "send_message",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"Recipient":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","Message":"Also check X."}`),
	}, "")
	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "call_send_live",
		Name:       "send_message",
		Status:     "completed",
	}, "")

	select {
	case l := <-watched:
		t.Fatalf("WatchSubagent unexpectedly spawned for already-running subagent: %+v", l)
	default:
	}
	if fl.lastHandle == nil || fl.lastHandle.released.Load() != 1 {
		t.Fatalf("unclaimed resume handle released = %v, want 1", fl.lastHandle)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawRecipientDesc bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolStart && ev.ItemID == "call_send_live" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["recipient_description"] == "Track 2 Implementer" {
				sawRecipientDesc = true
			}
		}
		if ev.Kind == provider.EventToolComplete && ev.ItemID == "call_send_live" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["is_background"] == true {
				t.Fatal("mid-flight SendMessage to running subagent must not become a background carrier")
			}
		}
	}
	if !sawRecipientDesc {
		t.Fatal("ordinary SendMessage missing recipient_description from EnrichToolStart")
	}
}

func TestACPFinishPromptScrubsAndReleasesOrphanedResumeHandles(t *testing.T) {
	t.Parallel()
	fl := &resumeSubagentFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		claimResult:   true,
		prepareFound:  true,
		prepareInfo: SubagentResumeInfo{
			ChildID:          "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
			TranscriptRootID: "call_launch_1",
			Description:      "Track 2 Implementer",
			Prompt:           "Never completed.",
		},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-parent"
	s.turnOpen = true
	s.inFlightPrompts = 1
	s.activeFinishers = 1
	s.activeTurnID = "turn-1"

	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "call_send_orphan",
		Name:       "send_message",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"Recipient":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","Message":"Never completed."}`),
	}, "")
	if fl.lastHandle == nil {
		t.Fatal("expected PrepareSubagentResume to create a handle")
	}

	// End the prompt without a terminal tool_call_update for call_send_orphan.
	s.finishPrompt(json.RawMessage(`{"stopReason":"cancelled"}`), nil, nil, nil)

	if fl.lastHandle.released.Load() != 1 {
		t.Fatalf("orphaned handle Release() calls = %d, want 1", fl.lastHandle.released.Load())
	}
	s.mu.Lock()
	remaining := len(s.trackedSubagentResumes)
	s.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("trackedSubagentResumes = %d after finishPrompt, want 0", remaining)
	}
}
