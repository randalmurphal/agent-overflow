package settings

import (
	"encoding/json"
	"os"
	"testing"

	"agent-overflow/internal/testutil/reporoot"
)

// The settings editor validates a tool memory limit with the
// CLAUDE_TOOL_MEMORY_SIZE internal/constgen generates from
// claudeToolMemoryLimitSize. Go's RE2 and JavaScript read some syntax
// differently (\s, ., case folding), so both sides check the same vectors:
// this test against the Go grammar, utils/claudeSessionAxes.test.ts against
// the generated one.
func TestClaudeToolMemorySizeVectors(t *testing.T) {
	raw, err := os.ReadFile(reporoot.Path(t, "frontend/src/test/fixtures/claudeToolMemorySizeVectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Accepted []string `json:"accepted"`
		Rejected []string `json:"rejected"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Accepted) == 0 || len(vectors.Rejected) == 0 {
		t.Fatalf("vectors = %+v, want both lists", vectors)
	}
	for _, value := range vectors.Accepted {
		if !claudeToolMemoryLimitSize.MatchString(value) {
			t.Errorf("claudeToolMemoryLimitSize refuses %q, which the vectors accept", value)
		}
	}
	for _, value := range vectors.Rejected {
		if claudeToolMemoryLimitSize.MatchString(value) {
			t.Errorf("claudeToolMemoryLimitSize accepts %q, which the vectors refuse", value)
		}
	}
}
