package triage

import (
	"encoding/json"
	"strings"
	"testing"
)

// benchLaunchMeta is a collab_agent launch row's meta at a realistic size:
// identity, runtime, progress and the spawn input with its prompt.
func benchLaunchMeta() string {
	meta, _ := json.Marshal(map[string]any{
		"toolName":               "collab_agent",
		"itemId":                 "spawn-1",
		"item_status":            "inProgress",
		"live_background_active": true,
		"codex_runtime":          map[string]any{"status": "running", "startedAt": 1700000000000, "turnId": "turn-1"},
		"subagentProgress":       map[string]any{"toolUses": 12, "tokens": 48211},
		"input": map[string]any{
			"tool":              "spawn_agent",
			"prompt":            strings.Repeat("review the change and report findings ", 64),
			"receiverThreadIds": []string{"child-1"},
			"model":             "gpt-sol",
		},
	})
	return string(meta)
}

func BenchmarkItemMetaMerge(b *testing.B) {
	launch := benchLaunchMeta()
	completion := json.RawMessage(`{"item_status":"completed","codex_runtime":{"status":"completed","completedAt":1700000060000},"input":{"receiverThreadIds":["child-1"]}}`)
	progress := json.RawMessage(`{"subagentProgress":{"toolUses":14,"tokens":50110}}`)
	b.Run("completionSnapshot", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			mergeItemMetaJSON(launch, completion, json.RawMessage(`{"codex_live_projection":false}`), progress)
		}
	})
	b.Run("metaUpdateCorrelation", func(b *testing.B) {
		update := json.RawMessage(`{"toolName":"collab_agent","item_status":"inProgress"}`)
		b.ReportAllocs()
		for b.Loop() {
			patch := newItemMetaPatch(launch)
			patch.merge(update)
			if err := patch.setCorrelation(itemMetaCorrelationFields{TaskID: "task-1", ParentToolUseID: "parent-1"}); err != nil {
				b.Fatal(err)
			}
			if _, err := patch.encode(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
