package readonlytools

import (
	"slices"
	"testing"
)

// Every tool is classified as reading, and an unclassified or unknown one
// is not read-only, so the agy read-only policy cannot approve it.
func TestEveryToolIsClassifiedAndReadOnlyIsPinned(t *testing.T) {
	t.Parallel()
	if want := []string{"grep", "find_files", "git_read"}; !slices.Equal(ToolNames(), want) {
		t.Fatalf("ToolNames = %q, want %q", ToolNames(), want)
	}
	for _, spec := range toolTable {
		if spec.effect != effectRead {
			t.Errorf("%s effect = %d, want effectRead", spec.name, spec.effect)
		}
		if !IsKnownTool(spec.name) || !RunsReadOnly(spec.name) {
			t.Errorf("%s is not a known read-only tool", spec.name)
		}
	}
	if IsKnownTool("run_command") || RunsReadOnly("run_command") {
		t.Error("an unknown tool is known or read-only")
	}
	if runsReadOnlySpec(toolSpec{name: "unclassified"}) {
		t.Error("an unclassified tool runs read-only")
	}
}

func TestToolsListMatchesTheTable(t *testing.T) {
	t.Parallel()
	tools := Tools()
	if len(tools) != len(toolTable) {
		t.Fatalf("%d tools listed, table has %d", len(tools), len(toolTable))
	}
	for i, tool := range tools {
		schema, _ := tool["inputSchema"].(map[string]any)
		if tool["name"] != toolTable[i].name || schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Errorf("tool %d: %v", i, tool)
		}
	}
	if _, err := callTool(t, toolEnv{}, openRoot(t, t.TempDir()), "run_command", map[string]any{}); err == nil {
		t.Error("an unknown tool ran")
	}
}
