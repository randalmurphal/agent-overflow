package app

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/accountswitch"
	"agent-overflow/internal/claudecatalog"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// openClaudeTurn puts thread into the triage state a running Claude turn
// leaves: an acknowledged user message after system/init. Claude never moves
// the runtime turn counter, so this is the only in-flight signal it gives.
func openClaudeTurn(t *testing.T, app *App, threadID string) {
	t.Helper()
	if _, err := app.store.UpsertItem(store.Item{ID: "user:0", ThreadID: threadID, TurnIndex: 0, Kind: "user_text", Role: "user", Status: "completed", Summary: "go"}, nil); err != nil {
		t.Fatal(err)
	}
	userItem := "user-" + threadID
	app.triageRouter().RegisterPendingSendWithExpectation(threadID, "user:0", 0, triage.PendingSendExpectation{ProviderItemID: userItem})
	frames, err := claude.ParseLine(threadID, []byte(`{"type":"system","subtype":"init","session_id":"session-`+threadID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, frame := range frames {
		if err := app.triageRouter().Handle(frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.triageRouter().Handle(provider.ProviderEvent{Kind: provider.EventUserText, ThreadID: threadID, ItemID: userItem, Content: "go", Meta: json.RawMessage(`{"provider_item_id":"` + userItem + `"}`), Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if !app.triageRouter().HasInFlightTurnOrRound(threadID) {
		t.Fatal("fixture must leave a Claude turn in flight")
	}
}

func openCodexTurn(t *testing.T, app *App, threadID string) {
	t.Helper()
	if err := app.triageRouter().Handle(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: threadID, TurnID: "turn-" + threadID, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if !app.triageRouter().HasInFlightTurnOrRound(threadID) {
		t.Fatal("fixture must leave a Codex turn in flight")
	}
}

func putLiveSession(t *testing.T, app *App, threadID, providerName, launchModel, storedModel string) {
	t.Helper()
	thread := testThread(threadID)
	thread.Provider = providerName
	thread.Model = storedModel
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	app.sessionManager().put(threadID, session{
		Provider: providerName, Token: "token-" + threadID,
		LaunchOptions: provider.SessionOptions{Model: launchModel},
		Liveness:      newSessionLiveness(time.Now()),
	})
}

func TestProviderTurnsInFlightGroupsByUsageFamily(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.ensureTriageRouter()

	putLiveSession(t, app, "claude-running", string(provider.Claude), "claude-opus-5", "claude-opus-5")
	openClaudeTurn(t, app, "claude-running")
	putLiveSession(t, app, "tui-running", string(provider.ClaudeTUI), "claude-sonnet-5", "claude-sonnet-5")
	openClaudeTurn(t, app, "tui-running")
	putLiveSession(t, app, "claude-idle", string(provider.Claude), "claude-opus-5", "claude-opus-5")
	putLiveSession(t, app, "codex-running", string(provider.Codex), "gpt-5.4", "gpt-5.4")
	openCodexTurn(t, app, "codex-running")
	putLiveSession(t, app, "codex-idle", string(provider.Codex), "gpt-5.4", "gpt-5.4")

	sorted := func(active []accountswitch.ThreadModel) []accountswitch.ThreadModel {
		slices.SortFunc(active, func(a, b accountswitch.ThreadModel) int {
			if a.ThreadID < b.ThreadID {
				return -1
			}
			if a.ThreadID > b.ThreadID {
				return 1
			}
			return 0
		})
		return active
	}
	equalActive := func(got, want []accountswitch.ThreadModel) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i].ThreadID != want[i].ThreadID || !slices.Equal(got[i].Models, want[i].Models) {
				return false
			}
		}
		return true
	}
	wantClaude := []accountswitch.ThreadModel{
		{ThreadID: "claude-running", Models: []string{"claude-opus-5"}},
		{ThreadID: "tui-running", Models: []string{"claude-sonnet-5"}},
	}
	for _, family := range []string{string(provider.Claude), string(provider.ClaudeTUI)} {
		if got := sorted(app.providerActiveWork(family)); !equalActive(got, wantClaude) {
			t.Fatalf("%s active work = %+v, want %+v", family, got, wantClaude)
		}
	}
	wantCodex := []accountswitch.ThreadModel{{ThreadID: "codex-running", Models: []string{"gpt-5.4"}}}
	if got := app.providerActiveWork(string(provider.Codex)); !equalActive(got, wantCodex) {
		t.Fatalf("codex active work = %+v, want %+v", got, wantCodex)
	}
	if !app.providerHasActiveWork(string(provider.Claude)) || !app.providerHasActiveWork(string(provider.Codex)) {
		t.Fatal("providerHasActiveWork disagrees with providerActiveWork")
	}
	if app.providerHasActiveWork("other") {
		t.Fatal("an unknown provider reported active work")
	}
}

func TestProviderActiveWorkIncludesRunningSubagentsAndExcludesParked(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.ensureTriageRouter()

	// Closed-turn Claude session with a running background Haiku subagent that
	// runs a synchronous foreground Fable child reports both models (and not
	// the idle parent's Opus).
	putLiveSession(t, app, "bg-active", string(provider.Claude), "claude-opus-5-5", "claude-opus-5-5")
	if _, err := app.store.UpsertItem(store.Item{
		ID: "agent-bg", ThreadID: "bg-active", TurnIndex: 0, ItemIndex: 1,
		Kind: "tool_call", Role: "assistant", Status: "running", IsBackground: true, ToolName: "Agent",
		Meta: `{"subagent_launch":true,"subagent_model":"claude-haiku-5-5"}`, CreatedAt: 1000, UpdatedAt: 1000,
	}, nil); err != nil {
		t.Fatal(err)
	}
	card, err := app.store.OpenSubagentCard("bg-active", "agent-bg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.store.UpsertItem(store.Item{
		ID: "agent-bg-fg-child", ThreadID: "bg-active", ParentID: "agent-bg", TurnIndex: 0, ItemIndex: 2,
		Kind: "tool_call", Role: "assistant", Status: "running", ToolName: "Agent",
		Meta: `{"subagent_launch":true,"subagent_model":"claude-fable-5-2"}`, CreatedAt: 1500, UpdatedAt: 1500,
		SubagentCard: card,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := card.Close(); err != nil {
		t.Fatal(err)
	}
	if !app.providerHasActiveWork(string(provider.Claude)) {
		t.Fatal("running background subagent must report active work")
	}
	active := app.providerActiveWork(string(provider.Claude))
	if len(active) != 1 || active[0].ThreadID != "bg-active" || !slices.Equal(active[0].Models, []string{"claude-haiku-5-5", "claude-fable-5-2"}) {
		t.Fatalf("active work = %+v, want bg-active with [claude-haiku-5-5 claude-fable-5-2]", active)
	}

	// Parking that background subagent drops it from active work and polling.
	if _, err := app.store.UpsertItem(store.Item{
		ID: "agent-bg-parked", ThreadID: "bg-active", TurnIndex: 0, ItemIndex: 3,
		Kind: "tool_call", Role: "assistant", Status: store.ItemStatusParked, CompletionOf: "agent-bg", ToolName: "Agent",
		Meta: `{}`, CreatedAt: 2000, UpdatedAt: 2000,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if app.providerHasActiveWork(string(provider.Claude)) {
		t.Fatal("parked background subagent must not report active work")
	}
	if got := app.providerActiveWork(string(provider.Claude)); len(got) != 0 {
		t.Fatalf("active work when parked = %+v, want empty", got)
	}

	// Open-turn Opus thread with a foreground Fable subagent reports both models.
	putLiveSession(t, app, "fg-sub", string(provider.Claude), "claude-opus-5-5", "claude-opus-5-5")
	openClaudeTurn(t, app, "fg-sub")
	if _, err := app.store.UpsertItem(store.Item{
		ID: "agent-fg", ThreadID: "fg-sub", TurnIndex: 0, ItemIndex: 2,
		Kind: "tool_call", Role: "assistant", Status: "running", ToolName: "Agent",
		Meta: `{"subagent_launch":true,"subagent_model":"claude-fable-5-2"}`, CreatedAt: 3000, UpdatedAt: 3000,
	}, nil); err != nil {
		t.Fatal(err)
	}
	active = app.providerActiveWork(string(provider.Claude))
	if len(active) != 1 || active[0].ThreadID != "fg-sub" || !slices.Equal(active[0].Models, []string{"claude-opus-5-5", "claude-fable-5-2"}) {
		t.Fatalf("open turn + foreground subagent = %+v, want [claude-opus-5-5 claude-fable-5-2]", active)
	}
}

// An unstamped live background child on an idle Fable parent thread must demand
// only provider-wide limits (""), never the idle parent's scoped Fable bucket.
func TestUnstampedBackgroundChildDemandsOnlyProviderWideLimits(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.ensureTriageRouter()
	rig := newAutoSwitchRig(t, app, string(provider.Claude), "second", "first")
	rig.reading("second", usageLimit("session", 5, time.Hour), usageLimit("weekly_scoped:fable", 5, 24*time.Hour))
	rig.reading("first", usageLimit("session", 5, time.Hour), usageLimit("weekly_scoped:fable", 5, 24*time.Hour))
	rig.start(t)

	putLiveSession(t, app, "idle-fable", string(provider.Claude), "claude-fable-5-2", "claude-fable-5-2")
	if _, err := app.store.UpsertItem(store.Item{
		ID: "agent-unstamped", ThreadID: "idle-fable", TurnIndex: 0, ItemIndex: 1,
		Kind: "tool_call", Role: "assistant", Status: "running", IsBackground: true, ToolName: "Agent",
		Meta: `{}`, CreatedAt: 1000, UpdatedAt: 1000,
	}, nil); err != nil {
		t.Fatal(err)
	}
	active := app.providerActiveWork(string(provider.Claude))
	if len(active) != 1 || active[0].ThreadID != "idle-fable" || !slices.Equal(active[0].Models, []string{""}) {
		t.Fatalf("active work = %+v, want idle-fable with empty-model demand [\"\"]", active)
	}

	// Exhausting only the idle parent's Fable bucket must not switch.
	rig.reading("first", usageLimit("session", 5, time.Hour), usageLimit("weekly_scoped:fable", 100, 24*time.Hour))
	rig.holdsOnceSettled(t, "unstamped child switched on idle parent's Fable-only limit", func() bool {
		return rig.selected() == "first"
	})

	// Exhausting the provider-wide session limit must switch to second.
	rig.reading("first", usageLimit("session", 100, time.Hour), usageLimit("weekly_scoped:fable", 100, 24*time.Hour))
	waitForCondition(t, "switch on provider-wide limit", func() bool { return rig.selected() == "second" })
}

func TestRunningModelPrecedence(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.ensureTriageRouter()

	putLiveSession(t, app, "fallback", string(provider.Claude), "claude-opus-5", "claude-opus-5")
	openClaudeTurn(t, app, "fallback")
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventModelFallback, ThreadID: "fallback", ItemID: "model-fallback:1",
		Meta: json.RawMessage(`{"originalModel":"claude-opus-5","fallbackModel":"claude-sonnet-5"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if got := app.providerActiveWork(string(provider.Claude)); len(got) != 1 || !slices.Equal(got[0].Models, []string{"claude-sonnet-5"}) {
		t.Fatalf("active work = %+v, want the fallback model", got)
	}
	thread, err := app.store.GetThread("fallback")
	if err != nil {
		t.Fatal(err)
	}
	if got := app.threadRunningModel(thread); got != "claude-sonnet-5" {
		t.Fatalf("running model with a fallback = %q", got)
	}

	// The launch model wins over a stored model a later change rewrote.
	putLiveSession(t, app, "launched", string(provider.Claude), "claude-opus-5", "claude-haiku-5")
	launched, err := app.store.GetThread("launched")
	if err != nil {
		t.Fatal(err)
	}
	if got := app.threadRunningModel(launched); got != "claude-opus-5" {
		t.Fatalf("running model of a live session = %q, want its launch model", got)
	}

	// No live session: the stored model.
	stored := testThread("stored")
	stored.Model = "gpt-5.4"
	if got := app.threadRunningModel(stored); got != "gpt-5.4" {
		t.Fatalf("running model with no session = %q, want the stored model", got)
	}
}

// A launch or stored alias is read through the alias map the Claude CLI
// reported, so a limit scoped to the model it names applies to the thread.
// An alias the CLI did not report, and any Codex model, is returned as
// written. Serial: it replaces the process-wide model catalog.
func TestRunningModelResolvesReportedClaudeAlias(t *testing.T) {
	app := newTestAppWithStore(t)
	app.ensureTriageRouter()
	claudecatalog.Reset()
	t.Cleanup(claudecatalog.Reset)
	capture := claudecatalog.ModelCapture{}
	capture.Capture([]claude.WireModel{{Value: "opus[1m]", ResolvedModel: "claude-fable-5-2[1m]"}}, nil)
	capture.Store(app.claudeProbeModelKey())

	for _, tc := range []struct{ provider, model, want string }{
		{string(provider.Claude), "opus", "claude-fable-5-2"},
		{string(provider.Claude), "opus[1m]", "claude-fable-5-2"},
		{string(provider.ClaudeTUI), "opus", "claude-fable-5-2"},
		{string(provider.Claude), "sonnet", "sonnet"},
		{string(provider.Claude), "claude-opus-5", "claude-opus-5"},
		{string(provider.Codex), "opus", "opus"},
	} {
		stored := testThread("stored")
		stored.Provider, stored.Model = tc.provider, tc.model
		if got := app.threadRunningModel(stored); got != tc.want {
			t.Errorf("running model of %s %q = %q, want %q", tc.provider, tc.model, got, tc.want)
		}
	}

	putLiveSession(t, app, "launched", string(provider.Claude), "opus", "claude-haiku-5")
	entry, _ := app.sessionManager().get("launched")
	if got := app.sessionRunningModel("launched", entry); got != "claude-fable-5-2" {
		t.Fatalf("running model of a session launched on an alias = %q", got)
	}
}

// A claude-tui session runs the claude binary on the Claude account, so its
// completed turn is Claude activity for the usage poll.
func TestClaudeTUITurnCompleteRecordsClaudeActivity(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	mark := time.Now().Add(-time.Millisecond)
	handler := app.sessionEventHandler("thread-tui", "tok-tui", string(provider.ClaudeTUI), "")
	handler(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "thread-tui", Timestamp: time.Now()})
	waitProviderEvents(t, app, "thread-tui")
	if !app.providerLifecycleService().TurnCompletedSince(string(provider.Claude), mark) {
		t.Fatal("a claude-tui turn did not record Claude activity")
	}
	if app.providerLifecycleService().TurnCompletedSince(string(provider.Codex), mark) {
		t.Fatal("a claude-tui turn recorded Codex activity")
	}
}
