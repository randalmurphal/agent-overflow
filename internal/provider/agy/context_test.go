package agy

import (
	"strings"
	"testing"

	"agent-overflow/internal/provider"
)

func TestContextNativeAndPinnedThresholds(t *testing.T) {
	key := provider.AgyAutoCompactEnv
	t.Setenv(key.Name(), "50%")
	env := provider.EnvInput{Custom: map[string]string{key.Name(): "425000"}}
	for _, tc := range []struct {
		env             provider.EnvInput
		percent, tokens int
	}{
		{provider.EnvInput{}, 50, 0}, {env, 0, 425000}, {env.Pin(key, "60%"), 60, 0}, {env, 0, 425000},
	} {
		got := CompactSetting(tc.env)
		if got.Percent != tc.percent || got.Tokens != tc.tokens {
			t.Fatalf("%+v", got)
		}
	}
}

func TestContextBudgetFailureAndRecovery(t *testing.T) {
	for _, message := range []string{
		"INTERNAL: maxMessageTokens must be positive, got 0",
		"no messages fit within the context token budget",
	} {
		t.Run(message, func(t *testing.T) {
			dir := t.TempDir()
			f := NewFlavor(dir)
			const id = "context-budget"
			before := f.BeforePrompt(t.Context(), id)
			db := createTestConvDB(t, dir, id)
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			payload := appendProtoBytesField(nil, 9, []byte(message))
			if _, err := db.Exec("INSERT INTO steps(idx, step_type, error_details) VALUES(0, 17, ?)", payload); err != nil {
				t.Fatal(err)
			}
			got := f.AfterPrompt(t.Context(), id, "end_turn", before)
			if got == nil || got.Failure == nil || got.Failure.Class != provider.FailureFatal ||
				got.Failure.Boundary != provider.FailureBoundaryTurn || got.Failure.Code != "context_budget" ||
				!strings.Contains(got.ErrorMessage, "Auto-compact") || !strings.Contains(got.ErrorMessage, "reset") {
				t.Fatalf("expected actionable non-retryable error, got %+v", got)
			}
			before = f.BeforePrompt(t.Context(), id)
			if _, err := db.Exec("INSERT INTO steps(idx, step_type) VALUES(1, 15)"); err != nil {
				t.Fatal(err)
			}
			if got := f.AfterPrompt(t.Context(), id, "end_turn", before); got != nil {
				t.Fatalf("previous context error survived a successful turn: %+v", got)
			}
		})
	}
}
