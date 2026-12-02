package triage

import (
	"encoding/json"
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

// TestDuplicateToolStartPreservesCompletedToolCallStatus pins the
// invariant that a late-arriving EventToolStart for an
// already-settled tool_call row (completed or errored) does NOT reopen
// it or overwrite Summary, ToolName, IsBackground, or UpdatedAt, and
// does not re-emit when nothing legitimately changes.
func TestDuplicateToolStartPreservesCompletedToolCallStatus(t *testing.T) {
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")

	t0 := time.UnixMilli(1_700_000_000_000)
	startMeta, _ := json.Marshal(map[string]any{
		"toolName": "Bash",
		"input":    map[string]any{"command": "ls"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "tool-ix",
		ItemType: "Bash", Meta: startMeta, Timestamp: t0,
	}); err != nil {
		t.Fatalf("start: %v", err)
	}

	completeMeta, _ := json.Marshal(map[string]any{"exit_code": 0})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolComplete, ThreadID: "t1", ItemID: "tool-ix",
		Meta: completeMeta, Content: "stdout", Timestamp: t0.Add(time.Second),
	}); err != nil {
		t.Fatalf("complete: %v", err)
	}

	before, _, _ := st.GetThreadItem("t1", "tool-ix")
	if before.Status != statusCompleted {
		t.Fatalf("prerequisite: status after complete = %q, want completed", before.Status)
	}

	emitsBefore := len(emissions.snapshot())

	// Simulated re-delivery carrying mutated launch fields (is_background=true,
	// different toolName/input, newer timestamp). Must be ignored on settled row.
	dupMeta, _ := json.Marshal(map[string]any{
		"toolName":      "Read",
		"is_background": true,
		"input":         map[string]any{"file_path": "/tmp/other"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "tool-ix",
		ItemType: "Read", Meta: dupMeta, Replace: true, Timestamp: t0.Add(5 * time.Second),
	}); err != nil {
		t.Fatalf("second start: %v", err)
	}

	after, _, _ := st.GetThreadItem("t1", "tool-ix")
	if after.Status != statusCompleted {
		t.Errorf("status after duplicate start = %q, want completed", after.Status)
	}
	if after.Summary != before.Summary {
		t.Errorf("summary drifted: before=%q after=%q", before.Summary, after.Summary)
	}
	if after.ToolName != before.ToolName {
		t.Errorf("toolName drifted: before=%q after=%q", before.ToolName, after.ToolName)
	}
	if after.IsBackground != before.IsBackground {
		t.Errorf("isBackground drifted: before=%v after=%v", before.IsBackground, after.IsBackground)
	}
	if after.CreatedAt != before.CreatedAt {
		t.Errorf("createdAt drifted: before=%d after=%d", before.CreatedAt, after.CreatedAt)
	}
	if after.UpdatedAt != before.UpdatedAt {
		t.Errorf("updatedAt drifted: before=%d after=%d", before.UpdatedAt, after.UpdatedAt)
	}
	for _, em := range emissions.snapshot()[emitsBefore:] {
		if em.eventName == "provider:item_event" || em.eventName == "provider:item_patch" {
			t.Errorf("unexpected item stream emission on no-op duplicate tool_start: %+v", em)
		}
	}
}

func TestDuplicateToolStartPreservesErroredSummaryAndMetadata(t *testing.T) {
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")

	t0 := time.UnixMilli(1_700_000_000_000)
	startMeta, _ := json.Marshal(map[string]any{
		"toolName": "Bash",
		"input":    map[string]any{"command": "ls"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "tool-err",
		ItemType: "Bash", Meta: startMeta, Timestamp: t0,
	}); err != nil {
		t.Fatalf("start: %v", err)
	}

	errMeta, _ := json.Marshal(map[string]any{"is_error": true, "exit_code": 1})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolComplete, ThreadID: "t1", ItemID: "tool-err",
		Meta: errMeta, Content: "ls: no such file", Timestamp: t0.Add(time.Second),
	}); err != nil {
		t.Fatalf("complete error: %v", err)
	}

	before, found, err := st.GetThreadItem("t1", "tool-err")
	if err != nil || !found {
		t.Fatalf("lookup errored tool: found=%v err=%v", found, err)
	}
	if before.Status != statusErrored {
		t.Fatalf("prerequisite: status = %q, want %q", before.Status, statusErrored)
	}
	if before.Summary != "Bash: ls (error)" {
		t.Fatalf("prerequisite: summary = %q, want %q", before.Summary, "Bash: ls (error)")
	}

	emitsBefore := len(emissions.snapshot())

	// Re-delivered EventToolStart (both full launch and meta_update_only) must
	// preserve "Bash: ls (error)", IsBackground=false, ToolName="Bash", UpdatedAt.
	dupStartMeta, _ := json.Marshal(map[string]any{
		"toolName":      "Bash",
		"is_background": true,
		"input":         map[string]any{"command": "ls"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "tool-err",
		ItemType: "Bash", Meta: dupStartMeta, Timestamp: t0.Add(5 * time.Second),
	}); err != nil {
		t.Fatalf("duplicate start: %v", err)
	}

	after, _, err := st.GetThreadItem("t1", "tool-err")
	if err != nil {
		t.Fatalf("lookup after dup start: %v", err)
	}
	if after.Status != statusErrored {
		t.Errorf("status = %q, want %q", after.Status, statusErrored)
	}
	if after.Summary != "Bash: ls (error)" {
		t.Errorf("summary = %q, want %q", after.Summary, "Bash: ls (error)")
	}
	if after.ToolName != "Bash" {
		t.Errorf("toolName = %q, want Bash", after.ToolName)
	}
	if after.IsBackground {
		t.Errorf("isBackground = true, want false")
	}
	if after.UpdatedAt != before.UpdatedAt {
		t.Errorf("updatedAt = %d, want %d", after.UpdatedAt, before.UpdatedAt)
	}
	for _, em := range emissions.snapshot()[emitsBefore:] {
		if em.eventName == "provider:item_event" || em.eventName == "provider:item_patch" {
			t.Errorf("unexpected item stream emission on duplicate errored tool_start: %+v", em)
		}
	}

	// Also verify meta_update_only does not clobber summary/UpdatedAt on settled row.
	metaOnly, _ := json.Marshal(map[string]any{
		"meta_update_only": true,
		"toolName":         "Bash",
		"is_background":    true,
		"input":            map[string]any{"command": "ls"},
		"task_id":          "task-late",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "tool-err",
		ItemType: "Bash", Meta: metaOnly, Timestamp: t0.Add(6 * time.Second),
	}); err != nil {
		t.Fatalf("meta_update_only start: %v", err)
	}
	afterMeta, _, err := st.GetThreadItem("t1", "tool-err")
	if err != nil {
		t.Fatalf("lookup after meta_update_only: %v", err)
	}
	if afterMeta.Summary != "Bash: ls (error)" {
		t.Errorf("summary after meta_update_only = %q, want %q", afterMeta.Summary, "Bash: ls (error)")
	}
	if afterMeta.IsBackground {
		t.Errorf("isBackground after meta_update_only = true, want false")
	}
	if afterMeta.UpdatedAt != before.UpdatedAt {
		t.Errorf("updatedAt after meta_update_only = %d, want %d", afterMeta.UpdatedAt, before.UpdatedAt)
	}
}
