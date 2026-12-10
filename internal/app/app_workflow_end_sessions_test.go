package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/workflow/engine"
)

// Pause keeps the paused members' sessions, as it always did; Pause and End
// Sessions also ends them, a member already paused included, and Resume
// starts them again on the same provider session
// (docs/specs/standing-agents.md, "Workflow pause and end sessions").
func TestWorkflowPauseAndEndSessionsEndsThePausedMembersSessions(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	configRoot := t.TempDir()
	writeReliabilityWorkflow(t, configRoot, `
  - id: run
    driver: agent
    provider: claude
    model: claude-opus-4-7
    prompt: run.md
    gate:
      routes:
        - to: done`)
	startLog := filepath.Join(t.TempDir(), "starts")
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": writeRecordingStallClaude(t, startLog)}); err != nil {
		t.Fatal(err)
	}
	projectRow := testutil.EnsureProject(t, app.store, t.TempDir())
	projectRow = mustReloadProject(t, app.store, projectRow.ID)
	writeReliabilityProfile(t, configRoot, projectRow.Slug, "watchdog: 1h\n  backoff: [5ms]\n")
	startWorkflowEngineForTest(t, app, configRoot)
	ctx := context.Background()

	item, err := app.WorkflowStartRun(projectRow.ID, "reliability-flow", "shared", "hold", json.RawMessage(`{}`), nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	threadID := awaitLivePhaseSession(t, app, item.ID)
	// The provider session the resume must continue on.
	waitUntil(t, 8*time.Second, func() bool {
		row, err := app.store.GetThread(threadID)
		return err == nil && row.SessionRef == "stall"
	})

	if err := app.WorkflowPauseItem(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	waitForWorkflowItem(t, app, item.ID, engine.StateNeedsHuman, engine.ReasonPaused)
	if _, live := app.sessionManager().get(threadID); !live {
		t.Fatal("a plain Pause ended the member's session")
	}

	if err := app.WorkflowResumeItem(ctx, item.ID, "", false); err != nil {
		t.Fatal(err)
	}
	waitForWorkflowItem(t, app, item.ID, engine.StateRunning, "")
	if err := app.WorkflowPauseItemAndEndSessions(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	waitForWorkflowItem(t, app, item.ID, engine.StateNeedsHuman, engine.ReasonPaused)
	if _, live := app.sessionManager().get(threadID); live {
		t.Fatal("Pause and End Sessions left the member's session running")
	}
	if starts := readLines(t, startLog); len(starts) != 1 {
		t.Fatalf("provider starts before the second resume = %v, want the one process", starts)
	}

	if err := app.WorkflowResumeItem(ctx, item.ID, "", false); err != nil {
		t.Fatal(err)
	}
	waitForWorkflowItem(t, app, item.ID, engine.StateRunning, "")
	var starts []string
	waitfor.Until(t, "Resume to start the member's session again", func() bool {
		starts = readLines(t, startLog)
		return len(starts) >= 2
	})
	if len(starts) != 2 || !strings.Contains(starts[1], "--resume stall") {
		t.Fatalf("the resumed member started %q, want its provider session resumed once", starts)
	}
	if err := app.WorkflowPauseItem(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	waitForWorkflowItem(t, app, item.ID, engine.StateNeedsHuman, engine.ReasonPaused)
	if _, live := app.sessionManager().get(threadID); !live {
		t.Fatal("a plain Pause ended the member's session")
	}
	// A member already parked is reached too: its session ends and it stays
	// paused.
	if err := app.WorkflowPauseItemAndEndSessions(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	if _, live := app.sessionManager().get(threadID); live {
		t.Fatal("Pause and End Sessions left the parked member's session running")
	}
	waitForWorkflowItem(t, app, item.ID, engine.StateNeedsHuman, engine.ReasonPaused)
}

// awaitLivePhaseSession waits for the run's current phase thread to hold a
// live session and returns that thread.
func awaitLivePhaseSession(t *testing.T, app *App, itemID string) string {
	t.Helper()
	var threadID string
	waitfor.Until(t, "run "+itemID+" to hold a live phase session", func() bool {
		phases, err := app.store.ListWorkItemPhases(itemID)
		if err != nil {
			t.Fatal(err)
		}
		for _, phase := range phases {
			if phase.ThreadID == "" {
				continue
			}
			if _, live := app.sessionManager().get(phase.ThreadID); live {
				threadID = phase.ThreadID
				return true
			}
		}
		return false
	})
	return threadID
}

// writeRecordingStallClaude is writeStallingWorkflowClaude that records each
// process start with its arguments.
func writeRecordingStallClaude(t *testing.T, startLog string) string {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/bash
printf '%%s\n' "$*" >> %q
while IFS= read -r line; do
  if [[ "$line" == *'"subtype":"interrupt"'* ]]; then
    reqid=$(printf '%%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
    printf '{"type":"control_response","response":{"subtype":"success","request_id":"%%s","response":{}}}\n' "$reqid"
    continue
  fi
  if [[ "$line" == *'"subtype":"get_context_usage"'* ]]; then
    reqid=$(printf '%%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
    printf '{"type":"control_response","response":{"subtype":"success","request_id":"%%s","response":{"messageBreakdown":{"userMessageTokens":4}}}}\n' "$reqid"
    continue
  fi
  printf '%%s\n' '{"type":"system","subtype":"init","session_id":"stall","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}'
done
`, startLog)
	path := writeExecutable(t, "recording-stall-claude.sh", script)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	return path
}
