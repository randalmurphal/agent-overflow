package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/testutil"
)

// agentLaunchResponses is a turn whose agent launches a subagent on the
// alias "haiku".
var agentLaunchResponses = [][]string{{
	`{"type":"system","subtype":"init","session_id":"sess-alias","model":"claude-opus-4-7","cwd":"/tmp","tools":["Agent"],"claude_code_version":"1.0"}`,
	`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"tu-agent","name":"Agent","input":{"prompt":"p","model":"haiku"}}]}}`,
	`{"type":"result","subtype":"success","is_error":false}`,
}}

// agentLaunchRequestedModel starts threadID's session, sends it a prompt,
// and returns the model its agent launch is recorded as running on, which
// the session resolves from the alias map it was started with.
func agentLaunchRequestedModel(t *testing.T, app *App, bus *capturedEventBus, threadID string) any {
	t.Helper()
	if err := app.startSessionTakingLock(context.Background(), threadID); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := app.SendMessageWithOptions(context.Background(), threadID, "go", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("send: %v", err)
	}
	launch := bus.nextProviderEventOfKind(t, provider.EventToolStart, 5*time.Second)
	if launch.ItemID != "tu-agent" {
		t.Fatalf("tool start = %q, want the agent launch", launch.ItemID)
	}
	var meta map[string]any
	if err := json.Unmarshal(launch.Meta, &meta); err != nil {
		t.Fatalf("launch meta %s: %v", launch.Meta, err)
	}
	stopSessionChecked(t, app, threadID)
	return meta["requested_model"]
}

// A Claude session resolves an agent's model alias by the alias map its
// account's CLI reported. Serial: it stores a Claude report.
func TestAClaudeSessionResolvesAgentAliasesByTheReportedMap(t *testing.T) {
	resetClaudeReports(t)
	app, bus := setupE2EApp(t)
	thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": testutil.WriteMockClaudeScript(t, t.TempDir(), agentLaunchResponses)}); err != nil {
		t.Fatal(err)
	}
	storeClaudeReport(t, app, claude.WireModel{Value: "haiku", ResolvedModel: "claude-haiku-4-5"})
	if got := agentLaunchRequestedModel(t, app, bus, thread.ID); got != "claude-haiku-4-5" {
		t.Fatalf("the agent launch runs on %v, want the reported alias target", got)
	}
}

// A Claude session's start, its live config reconcile and its effort sync
// judge the thread's settings by the reported model list: a fast setting the
// list does not offer is dropped at the start and stays off through a
// reconcile, and an effort the list does not offer is not recorded. Serial:
// it stores a Claude report.
func TestAClaudeSessionJudgesItsSettingsByTheReportedList(t *testing.T) {
	resetClaudeReports(t)
	app, _ := setupE2EApp(t)
	thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), reportedSlowModel, "chat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": testutil.WriteMockClaudeScript(t, t.TempDir(), nil)}); err != nil {
		t.Fatal(err)
	}
	storeClaudeReport(t, app, claude.WireModel{Value: reportedSlowModel, SupportsEffort: true, SupportedEffortLevels: []string{"low"}})
	row, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	row.FastMode = true
	row.ReasoningEffort = "low"
	if err := app.store.UpdateThread(row); err != nil {
		t.Fatal(err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { stopSessionChecked(t, app, thread.ID) })
	if started, err := app.store.GetThread(thread.ID); err != nil || started.FastMode {
		t.Fatalf("after the start FastMode = %v, %v; want the unoffered setting dropped", started.FastMode, err)
	}

	row.FastMode = true
	if err := app.store.UpdateThread(row); err != nil {
		t.Fatal(err)
	}
	if converged := app.liveApplySessionConfigCtx(t.Context(), thread.ID, false); !converged {
		t.Fatal("the reconcile found a change in a fast setting the list does not offer")
	}
	entry, ok := app.sessionManager().get(thread.ID)
	if !ok || entry.LaunchOptions.FastMode {
		t.Fatalf("after the reconcile the session's fast mode = %v (live %v), want off", entry.LaunchOptions.FastMode, ok)
	}

	app.syncThreadEffortFromWire(thread.ID, entry.Token, provider.ReasoningEffort("high"), false)
	if synced, err := app.store.GetThread(thread.ID); err != nil || synced.ReasoningEffort != "low" {
		t.Fatalf("after the effort sync the row's effort = %q, %v; want the unoffered tier left out", synced.ReasoningEffort, err)
	}
}
