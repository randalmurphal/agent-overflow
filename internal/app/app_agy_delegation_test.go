package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflowhost"
)

func TestAgyDelegationGateDynamicDiscoveryAndRefusals(t *testing.T) {
	f := newThreadToolsFixture(t)
	claudeThread := f.thread(t, "claude-caller", func(th *store.Thread) {
		th.Provider = string(provider.Claude)
		th.Model = "claude-opus-4-7"
	})
	agyThread := f.thread(t, "agy-target", func(th *store.Thread) {
		th.Provider = string(provider.Agy)
		th.Model = "gemini-3-pro-high"
	})
	f.turn(t, agyThread.ID, 0, 1000,
		textItem("agy-u0", "user_text", "hello"),
		textItem("agy-a0", "assistant_text", "world from agy"),
	)
	concrete := f.app.threadTools()

	// 1. Default OFF: agy is omitted from thread_options, spawnShape, and CheckAgentProfiles explains why.
	if f.app.currentSettings().AgyAllowAgentDelegation {
		t.Fatalf("AgyAllowAgentDelegation defaulted to true")
	}
	catalog, err := f.adapter.Catalog(t.Context(), threadtools.CatalogQuery{What: threadtools.OptionsModels})
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	for _, opt := range catalog.Providers {
		if opt.ID == string(provider.Agy) {
			t.Fatalf("agy unexpectedly listed in thread_options while gate is off")
		}
	}
	checks, err := f.app.CheckAgentProfiles(t.Context(), []settings.AgentProfile{
		{Name: "Gemini", Provider: string(provider.Agy), Model: "gemini-3-pro-high"},
	})
	if err != nil {
		t.Fatalf("CheckAgentProfiles: %v", err)
	}
	if len(checks) != 1 || !strings.Contains(checks[0].Missing, "Antigravity agent delegation is turned off") {
		t.Fatalf("CheckAgentProfiles(agy) = %#v, want delegation-off explanation", checks)
	}

	// 2. An agy session gets SchedulingOff=true (no thread_remind/loop/watch) and omits agy from spawn shape.
	agyShape := f.app.threadToolsShape(agyThread.ID, subThreadPlace{level: 0, limit: 2})
	if !agyShape.SchedulingOff {
		t.Fatalf("agy shape SchedulingOff = false, want true while gate is off")
	}
	if agyShape.Defaults.Provider != "" {
		t.Fatalf("agy shape Defaults.Provider = %q, want empty while agy cannot be spawned", agyShape.Defaults.Provider)
	}
	for _, p := range agyShape.Spawn.Providers {
		if p == string(provider.Agy) {
			t.Fatalf("agy unexpectedly present in agy session Spawn.Providers: %v", agyShape.Spawn.Providers)
		}
	}
	agyTools := f.app.threadToolsServer().Tools(agyShape)
	for _, tool := range agyTools {
		switch tool["name"] {
		case "thread_remind", "thread_loop", "thread_watch":
			t.Fatalf("agy session unexpectedly offered %s while gate is off", tool["name"])
		}
	}
	claudeShape := f.app.threadToolsShape(claudeThread.ID, subThreadPlace{level: 0, limit: 2})
	if claudeShape.SchedulingOff {
		t.Fatalf("claude shape SchedulingOff = true, want false")
	}

	// App guide on agy omits scheduling tools while gate is off.
	guide, err := f.app.agentGuideFor(agyThread, map[string]any{threadMCPName: map[string]any{}})
	if err != nil {
		t.Fatalf("agentGuideFor(agy): %v", err)
	}
	if strings.Contains(guide, "thread_remind") || strings.Contains(guide, "thread_loop") {
		t.Fatalf("agy app guide unexpectedly advertised scheduling tools while gate is off: %q", guide)
	}

	// 3. API-boundary refusals: Claude -> agy and agy -> agy spawn/fork/send/ask are refused.
	claudeCaller := threadtools.Caller{ThreadID: claudeThread.ID, Title: claudeThread.Title}
	agyCaller := threadtools.Caller{ThreadID: agyThread.ID, Title: agyThread.Title}

	assertRefused := func(label string, err error, wantSubstr string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected refusal, got nil", label)
		}
		if !errors.Is(err, errProviderDelegationDisabled) {
			t.Fatalf("%s: err = %v, want errProviderDelegationDisabled", label, err)
		}
		if _, msg, ok := errorsx.PublicDetails(err); !ok || !strings.Contains(msg, wantSubstr) {
			t.Fatalf("%s: public details = (%q, %v), want substring %q", label, msg, ok, wantSubstr)
		}
	}

	_, err = f.adapter.Spawn(t.Context(), claudeCaller, threadtools.SpawnCall{
		ProjectID: f.project.ID, Provider: string(provider.Agy), Prompt: "hi",
	})
	assertRefused("Claude -> agy spawn", err, "Settings -> Antigravity")

	_, err = f.adapter.Spawn(t.Context(), agyCaller, threadtools.SpawnCall{
		ProjectID: f.project.ID, Prompt: "hi (inherited agy)",
	})
	assertRefused("agy -> inherited agy spawn", err, "Settings -> Antigravity")

	_, err = f.adapter.Spawn(t.Context(), claudeCaller, threadtools.SpawnCall{
		FromThread: agyThread.ID, Prompt: "fork agy",
	})
	assertRefused("Claude -> fork agy spawn", err, "thread_show")

	_, err = f.adapter.Send(t.Context(), claudeCaller, threadtools.SendCall{
		ThreadID: agyThread.ID, Message: "continue",
	})
	assertRefused("Claude -> agy send", err, "thread_show")

	_, err = concrete.acceptSend(t.Context(), threadRequestOrigin{foreign: true, caller: claudeCaller}, newThreadRequestToken(), threadtools.SendCall{
		ThreadID: agyThread.ID, Message: "forwarded continue",
	})
	assertRefused("forwarded -> agy acceptSend", err, "thread_show")

	_, err = f.adapter.Ask(t.Context(), claudeCaller, threadtools.AskCall{
		ThreadID: agyThread.ID, Question: "what happened?",
	})
	assertRefused("Claude -> agy ask", err, "thread_show")

	_, err = concrete.acceptAsk(t.Context(), threadRequestOrigin{foreign: true, caller: claudeCaller}, newThreadRequestToken(), threadtools.AskCall{
		ThreadID: agyThread.ID, Question: "forwarded question",
	})
	assertRefused("forwarded -> agy acceptAsk", err, "thread_show")

	// 4. Read-only thread_show on agy thread still succeeds!
	bounds, err := f.adapter.ResolveWindow(t.Context(), threadtools.WindowQuery{
		ThreadID: agyThread.ID, Kind: threadtools.WindowTail, Turns: 5,
	})
	if err != nil || bounds.Empty {
		t.Fatalf("ResolveWindow on agy thread = (%+v, %v), want readable transcript", bounds, err)
	}
	slice, err := f.adapter.Transcript(t.Context(), threadtools.TranscriptQuery{
		ThreadID: agyThread.ID, From: bounds.From, To: bounds.To, Limit: 20,
	})
	if err != nil || len(slice.Items) == 0 {
		t.Fatalf("Transcript on agy thread = (%d items, %v), want readable transcript", len(slice.Items), err)
	}

	// 5. agy -> Claude spawn options resolve cleanly (only agy targets are gated).
	agyOrigin, err := concrete.localOrigin(agyCaller)
	if err != nil {
		t.Fatalf("localOrigin(agy): %v", err)
	}
	spawnOpts, err := concrete.spawnThreadOptions(t.Context(), agyOrigin, threadtools.SpawnCall{
		ProjectID: f.project.ID, Provider: string(provider.Claude), Prompt: "delegate to claude",
	})
	if err != nil {
		t.Fatalf("agy -> claude spawnThreadOptions failed unexpectedly: %v", err)
	}
	if spawnOpts.Provider != string(provider.Claude) {
		t.Fatalf("spawnOpts.Provider = %q, want claude", spawnOpts.Provider)
	}

	// 6. Remind / Loop / Watch refused on agy thread while gate is off.
	_, err = f.adapter.Remind(t.Context(), agyCaller, threadtools.RemindCall{
		DueAtUnixMs: time.Now().Add(time.Minute).UnixMilli(), Note: "ping",
	})
	assertRefused("agy Remind", err, "Settings -> Antigravity")

	_, err = f.adapter.Loop(t.Context(), agyCaller, threadtools.LoopCall{
		Label: "poll", EverySeconds: 60, Note: "check",
	})
	assertRefused("agy Loop", err, "Settings -> Antigravity")

	_, err = f.adapter.Watch(t.Context(), agyCaller, threadtools.WatchCall{
		Label: "watch", EverySeconds: 60, Command: "echo hi",
	})
	assertRefused("agy Watch", err, "Settings -> Antigravity")

	// 7. CreateAssistant and createWorkflowThread refuse agy while gate is off.
	if _, err := f.app.UpdateSettings(t.Context(), map[string]any{"assistantsEnabled": true}); err != nil {
		t.Fatalf("UpdateSettings(assistantsEnabled=true): %v", err)
	}
	_, err = f.app.CreateAssistant(t.Context(), CreateAssistantOptions{
		Name: "AgyHelper", ProjectIDs: []string{f.project.ID}, Provider: string(provider.Agy),
	})
	assertRefused("CreateAssistant(agy)", err, "Settings -> Antigravity")

	_, err = f.app.createWorkflowThread(workflowhost.ThreadSpec{
		ProviderName: string(provider.Agy),
		Model:        "gemini-3-pro-high",
		Label:        "phase-1",
		Title:        "Phase 1",
		Access:       def.AccessReadOnly,
		Workspace:    workflowhost.PreparedWorkspace{Path: f.project.Path, Project: f.project},
	})
	if !errors.Is(err, engine.ErrWiringFailed) || !errors.Is(err, errProviderDelegationDisabled) {
		t.Fatalf("createWorkflowThread(agy) = %v, want ErrWiringFailed wrapping errProviderDelegationDisabled", err)
	}
}

func TestDisablingAgyDelegationCancelsExistingAgyWakesAndReminders(t *testing.T) {
	f := newThreadToolsFixture(t)
	if _, err := f.app.UpdateSettings(t.Context(), map[string]any{"agyAllowAgentDelegation": true}); err != nil {
		t.Fatalf("enable agyAllowAgentDelegation: %v", err)
	}
	agyThread := f.thread(t, "agy-scheduled", func(th *store.Thread) {
		th.Provider = string(provider.Agy)
		th.Model = "gemini-3-pro-high"
	})
	claudeThread := f.thread(t, "claude-scheduled", func(th *store.Thread) {
		th.Provider = string(provider.Claude)
		th.Model = "claude-opus-4-7"
	})

	agyCaller := threadtools.Caller{ThreadID: agyThread.ID, Title: agyThread.Title}
	claudeCaller := threadtools.Caller{ThreadID: claudeThread.ID, Title: claudeThread.Title}

	if _, err := f.adapter.Loop(t.Context(), agyCaller, threadtools.LoopCall{
		Label: "agy-loop", EverySeconds: 60, Note: "check",
	}); err != nil {
		t.Fatalf("agy Loop while enabled: %v", err)
	}
	if _, err := f.adapter.Remind(t.Context(), agyCaller, threadtools.RemindCall{
		DueAtUnixMs: time.Now().Add(time.Hour).UnixMilli(), Note: "agy ping",
	}); err != nil {
		t.Fatalf("agy Remind while enabled: %v", err)
	}
	if _, err := f.adapter.Loop(t.Context(), claudeCaller, threadtools.LoopCall{
		Label: "claude-loop", EverySeconds: 60, Note: "check",
	}); err != nil {
		t.Fatalf("claude Loop: %v", err)
	}
	if _, err := f.adapter.Remind(t.Context(), claudeCaller, threadtools.RemindCall{
		DueAtUnixMs: time.Now().Add(time.Hour).UnixMilli(), Note: "claude ping",
	}); err != nil {
		t.Fatalf("claude Remind: %v", err)
	}

	// Workflow thread creation also succeeds while enabled.
	wfThread, err := f.app.createWorkflowThread(workflowhost.ThreadSpec{
		ProviderName: string(provider.Agy),
		Model:        "gemini-3-pro-high",
		Label:        "phase-1",
		Title:        "Phase 1",
		Access:       def.AccessReadOnly,
		Workspace:    workflowhost.PreparedWorkspace{Path: f.project.Path, Project: f.project},
	})
	if err != nil || wfThread.Provider != string(provider.Agy) {
		t.Fatalf("createWorkflowThread(agy) while enabled = (%+v, %v)", wfThread, err)
	}

	// Now toggle agyAllowAgentDelegation OFF: agy wakes and reminders must clear; Claude's stay intact.
	if _, err := f.app.UpdateSettings(t.Context(), map[string]any{"agyAllowAgentDelegation": false}); err != nil {
		t.Fatalf("disable agyAllowAgentDelegation: %v", err)
	}
	agyWakes, err := f.app.store.ListAgentWakes(agyThread.ID)
	if err != nil {
		t.Fatalf("ListAgentWakes(agy): %v", err)
	}
	for _, w := range agyWakes {
		if w.State != store.AgentWakeCancelled {
			t.Fatalf("agy wake %q still state=%q after disabling delegation", w.Label, w.State)
		}
	}
	agyRem, _, err := f.app.store.ListOpenThreadReminders(agyThread.ID, 10)
	if err != nil {
		t.Fatalf("ListOpenThreadReminders(agy): %v", err)
	}
	if len(agyRem) != 0 {
		t.Fatalf("agy still has %d open reminders after disabling delegation", len(agyRem))
	}

	claudeWakes, err := f.app.store.ListAgentWakes(claudeThread.ID)
	if err != nil {
		t.Fatalf("ListAgentWakes(claude): %v", err)
	}
	if len(claudeWakes) != 1 || claudeWakes[0].State != store.AgentWakeArmed {
		t.Fatalf("claude wakes unexpectedly disturbed: %+v", claudeWakes)
	}
	claudeRem, _, err := f.app.store.ListOpenThreadReminders(claudeThread.ID, 10)
	if err != nil {
		t.Fatalf("ListOpenThreadReminders(claude): %v", err)
	}
	if len(claudeRem) != 1 {
		t.Fatalf("claude open reminders = %d, want 1", len(claudeRem))
	}

	// Boot recovery with agyAllowAgentDelegation=false also cancels any stale
	// armed agy wake row left in SQLite without disturbing Claude wakes.
	staleAgyWake := store.AgentWake{
		ID:              newAgentWakeID(),
		ThreadID:        agyThread.ID,
		Kind:            store.AgentWakeLoop,
		Label:           "stale-boot-loop",
		Note:            "stale",
		IntervalSeconds: 60,
		NextAt:          time.Now().Add(time.Hour).UnixMilli(),
	}
	if _, err := f.app.store.RegisterAgentWake(staleAgyWake); err != nil {
		t.Fatalf("RegisterAgentWake(stale): %v", err)
	}
	f.app.recoverAgentWakesAtBoot()
	agyWakesAfterBoot, err := f.app.store.ListAgentWakes(agyThread.ID)
	if err != nil {
		t.Fatalf("ListAgentWakes(agy after boot): %v", err)
	}
	for _, w := range agyWakesAfterBoot {
		if w.State != store.AgentWakeCancelled {
			t.Fatalf("stale agy wake %q still state=%q after boot recovery", w.Label, w.State)
		}
	}

	// A direct fireAgentWake on an armed agy wake while disabled refuses and
	// cancels the row before claiming or executing it.
	directAgyWake, err := f.app.store.RegisterAgentWake(store.AgentWake{
		ID:              newAgentWakeID(),
		ThreadID:        agyThread.ID,
		Kind:            store.AgentWakeLoop,
		Label:           "direct-fire-loop",
		Note:            "stale",
		IntervalSeconds: 60,
		NextAt:          time.Now().Add(-time.Second).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("RegisterAgentWake(direct): %v", err)
	}
	if err := f.app.fireAgentWake(directAgyWake, time.Now(), agentWakeFire{at: time.Now().UnixMilli()}); !errors.Is(err, errProviderDelegationDisabled) {
		t.Fatalf("fireAgentWake(agy) = %v, want errProviderDelegationDisabled", err)
	}
	refetched, found, err := f.app.store.GetAgentWake(directAgyWake.ID)
	if err != nil || !found || refetched.State != store.AgentWakeCancelled {
		t.Fatalf("direct agy wake after refused fire = (%+v, found=%v, err=%v), want cancelled", refetched, found, err)
	}
}

func TestAgyDelegationGateCoversAssistantNextThreadAndModelSwitch(t *testing.T) {
	f := newAssistantFixture(t)
	f.mockClaude(t, "ready")
	if _, err := f.app.UpdateSettings(t.Context(), map[string]any{
		"assistantsEnabled":       true,
		"agyAllowAgentDelegation": false,
	}); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	// Make agy the global new-thread default while delegation is off.
	if _, err := f.app.UpdateNewThreadDefaults(t.Context(), NewThreadDefaultsUpdate{
		ProjectID: f.caller.ProjectID,
		Provider:  string(provider.Agy),
		Model:     "gemini-3-pro-high",
	}); err != nil {
		t.Fatalf("UpdateNewThreadDefaults(agy): %v", err)
	}

	// Create an unlocked assistant thread (no items yet) via createAssistant directly
	// so UpdateThreadModelSelection exercises provider switching on an assistant thread.
	assistantThread, _, err := f.app.createAssistant(t.Context(), assistantSpec{
		name:        "Ops",
		projects:    assistantProjects{ids: []string{f.caller.ProjectID}},
		provider:    string(provider.Claude),
		model:       "claude-opus-4-7",
		effort:      string(provider.EffortHigh),
		runtimeMode: "full-access",
	})
	if err != nil {
		t.Fatalf("createAssistant(claude): %v", err)
	}

	// 1. UpdateThreadModelSelection refuses switching an unused assistant thread to agy (including whitespace-padded).
	if _, err := f.app.UpdateThreadModelSelection(assistantThread.ID, string(provider.Agy), "gemini-3-pro-high"); !errors.Is(err, errProviderDelegationDisabled) {
		t.Fatalf("UpdateThreadModelSelection(assistant -> agy) = %v, want errProviderDelegationDisabled", err)
	}
	if _, err := f.app.UpdateThreadModelSelection(assistantThread.ID, " agy ", "gemini-3-pro-high"); !errors.Is(err, errProviderDelegationDisabled) {
		t.Fatalf("UpdateThreadModelSelection(assistant -> ' agy ') = %v, want errProviderDelegationDisabled", err)
	}

	// 2. StartNextAssistantThread must not inherit agy from global defaults when delegation is off.
	nextThread, err := f.app.StartNextAssistantThread(t.Context(), assistantThread.ID)
	if err != nil {
		t.Fatalf("StartNextAssistantThread: %v", err)
	}
	if nextThread.Provider == string(provider.Agy) {
		t.Fatalf("StartNextAssistantThread created provider=%q while agyAllowAgentDelegation=false", nextThread.Provider)
	}

	// 3. UpdateThreadModelSelection also refuses switching the pending next thread to agy.
	if _, err := f.app.UpdateThreadModelSelection(nextThread.ID, string(provider.Agy), "gemini-3-pro-high"); !errors.Is(err, errProviderDelegationDisabled) {
		t.Fatalf("UpdateThreadModelSelection(nextThread -> agy) = %v, want errProviderDelegationDisabled", err)
	}

	// 4. If delegation was enabled to select agy on the next thread and then disabled before send, handOffToNextThread refuses.
	if _, err := f.app.UpdateSettings(t.Context(), map[string]any{"agyAllowAgentDelegation": true}); err != nil {
		t.Fatalf("enable delegation: %v", err)
	}
	if _, err := f.app.UpdateThreadModelSelection(nextThread.ID, string(provider.Agy), "gemini-3-pro-high"); err != nil {
		t.Fatalf("UpdateThreadModelSelection(nextThread -> agy while enabled): %v", err)
	}
	if _, err := f.app.UpdateSettings(t.Context(), map[string]any{"agyAllowAgentDelegation": false}); err != nil {
		t.Fatalf("disable delegation: %v", err)
	}
	if _, err := f.app.handOffToNextThread(t.Context(), nextThread.ID); !errors.Is(err, errProviderDelegationDisabled) {
		t.Fatalf("handOffToNextThread(agy while disabled) = %v, want errProviderDelegationDisabled", err)
	}

	// 5. Session-loss recovery (nextAssistantThread) refuses an agy assistant when delegation is off
	//    and refuses any assistant when assistantsEnabled is off.
	if _, err := f.app.UpdateSettings(t.Context(), map[string]any{"agyAllowAgentDelegation": true}); err != nil {
		t.Fatalf("re-enable delegation: %v", err)
	}
	agyAssistant, _, err := f.app.createAssistant(t.Context(), assistantSpec{
		name:        "AgyOps",
		projects:    assistantProjects{ids: []string{f.caller.ProjectID}},
		provider:    string(provider.Agy),
		model:       "gemini-3-pro-high",
		effort:      string(provider.EffortHigh),
		runtimeMode: "full-access",
	})
	if err != nil {
		t.Fatalf("createAssistant(agy while enabled): %v", err)
	}
	if _, err := f.app.UpdateSettings(t.Context(), map[string]any{"agyAllowAgentDelegation": false}); err != nil {
		t.Fatalf("disable delegation: %v", err)
	}
	if _, err := f.app.nextAssistantThread(t.Context(), agyAssistant.ID); !errors.Is(err, errProviderDelegationDisabled) {
		t.Fatalf("nextAssistantThread(agy while delegation off) = %v, want errProviderDelegationDisabled", err)
	}
	f.app.store.PauseAssistants(true)
	if _, err := f.app.nextAssistantThread(t.Context(), assistantThread.ID); !errors.Is(err, errAssistantsOff) {
		t.Fatalf("nextAssistantThread(while assistants off) = %v, want errAssistantsOff", err)
	}
}

func TestProbeAgyModelsSkipsMissingBinary(t *testing.T) {
	app := newTestApp(t)
	lookedUp := ""
	app.lookPathFn = func(bin string) error {
		lookedUp = bin
		return errors.New("executable file not found in $PATH")
	}
	// Call the ProbeAgyModels callback directly so the test exercises the lookPath
	// guard even though newTestApp disables live model probes in default caches.
	models, err := app.providerDiscoveryService().AgyModelsForBinary(t.Context(), "agy")
	if models != nil || err {
		t.Fatalf("AgyModelsForBinary with default test cache = (%v, %v)", models, err)
	}
	if _, probeErr := app.probeAgyModels(t.Context(), "agy"); probeErr == nil {
		t.Fatal("probeAgyModels(agy) succeeded with missing binary, want error")
	}
	if lookedUp != "agy" {
		t.Fatalf("lookPathFn called with %q, want %q", lookedUp, "agy")
	}
}
