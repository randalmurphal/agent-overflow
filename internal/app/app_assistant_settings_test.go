package app

import (
	"context"
	"encoding/json"
	"testing"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// thread_new_assistant's settings (docs/specs/agent-thread-tools.md#thread_new_assistant):
// chosen as a spawn's, through the tool call an assistant makes, and kept
// by every later thread of the assistant.

// newAssistantByTool calls thread_new_assistant as the fixture's caller and
// returns the created assistant's thread.
func (f *requestFixture) newAssistantByTool(t *testing.T, ctx context.Context, args map[string]any) (store.Thread, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.app.threadToolsServer().Call(ctx, f.callerIdentity(), "thread_new_assistant", raw)
	if err != nil {
		return store.Thread{}, err
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var ack struct {
		ThreadID string `json:"thread_id"`
	}
	if err := json.Unmarshal(encoded, &ack); err != nil || ack.ThreadID == "" {
		t.Fatalf("thread_new_assistant answered %s, %v", encoded, err)
	}
	return mustThread(t, f.app, ack.ThreadID), nil
}

// setProfiles replaces the agent roster.
func (f *requestFixture) setProfiles(t *testing.T, profiles ...map[string]any) {
	t.Helper()
	roster := make([]any, len(profiles))
	for i, profile := range profiles {
		roster[i] = profile
	}
	if _, err := f.app.settings.Update(map[string]any{"agentProfiles": roster}); err != nil {
		t.Fatal(err)
	}
}

type threadSettings struct{ provider, model, effort, runtimeMode, instructions string }

func settingsOf(thread store.Thread) threadSettings {
	return threadSettings{thread.Provider, thread.Model, thread.ReasoningEffort, thread.RuntimeMode, thread.SpawnInstructions}
}

// The settings a call or a profile names are the assistant's thread's, and
// a profile's instructions are not applied: the assistant's instructions
// are its home's instructions.md. The thread a handoff moves the assistant
// to runs with the same settings.
func TestNewAssistantToolTakesSettingsAndItsNextThreadKeepsThem(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	f.setProfiles(t, map[string]any{
		"name": "Careful", "useFor": "Reviews.", "provider": "claude", "model": "claude-sonnet-4-6",
		"effort": "low", "runtimeMode": string(provider.RuntimeApprovalRequired), "instructions": "Answer in one line.",
	})
	creator := settingsOf(f.caller)
	cases := []struct {
		name string
		args map[string]any
		want threadSettings
	}{
		{"explicit", map[string]any{
			"provider": "claude", "model": "claude-sonnet-4-6", "effort": "medium", "runtime_mode": string(provider.RuntimeReadOnly),
		}, threadSettings{"claude", "claude-sonnet-4-6", "medium", string(provider.RuntimeReadOnly), ""}},
		{"profile", map[string]any{"profile": "careful"},
			threadSettings{"claude", "claude-sonnet-4-6", "low", string(provider.RuntimeApprovalRequired), ""}},
		{"profile overridden", map[string]any{"profile": "Careful", "effort": "max", "runtime_mode": string(provider.RuntimeAutoAcceptEdits)},
			threadSettings{"claude", "claude-sonnet-4-6", "max", string(provider.RuntimeAutoAcceptEdits), ""}},
		{"omitted", map[string]any{}, threadSettings{creator.provider, creator.model, creator.effort, creator.runtimeMode, ""}},
	}
	for i, tc := range cases {
		args := map[string]any{"name": "Helper " + tc.name, "role": "Help."}
		for key, value := range tc.args {
			args[key] = value
		}
		thread, err := f.newAssistantByTool(t, t.Context(), args)
		if err != nil {
			t.Fatalf("%s: thread_new_assistant: %v", tc.name, err)
		}
		if got := settingsOf(thread); got != tc.want {
			t.Fatalf("%s: created thread runs %+v, want %+v", tc.name, got, tc.want)
		}
		awaitFirstUserText(t, f.app, thread.ID)
		if i > 1 {
			continue
		}
		// A session loss moves the assistant to a next thread made with
		// its current thread's settings. (New Thread, Same Assistant opens
		// on a new thread's defaults for the person to pick, by ruling.)
		agentID := assistantIDOf(t, f.app, thread.ID)
		if !f.app.assistantHandOffs.begin(agentID, thread.ID) {
			t.Fatalf("%s: begin the handoff", tc.name)
		}
		next, err := f.app.nextAssistantThread(t.Context(), thread.ID)
		f.app.endAssistantHandOff(agentID, thread.ID)
		if err != nil {
			t.Fatalf("%s: handoff: %v", tc.name, err)
		}
		agent, found, err := f.app.store.GetAgent(agentID)
		if err != nil || !found || agent.ThreadID != next.ID {
			t.Fatalf("%s: after the handoff the assistant is %+v %v %v, want it on %s", tc.name, agent, found, err, next.ID)
		}
		if got := settingsOf(mustThread(t, f.app, next.ID)); got != tc.want {
			t.Fatalf("%s: the assistant's next thread runs %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// A value thread_spawn refuses is refused by thread_new_assistant in the
// same words, and nothing is created.
func TestNewAssistantToolRefusesWhatSpawnRefuses(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	f.setProfiles(t, map[string]any{"name": "Ghost", "useFor": "x", "provider": "claude", "model": "claude-ghost-9"})
	before := threadIDsInStore(t, f.app)
	for _, settings := range []map[string]any{
		{"model": "claude-imaginary-9"},
		{"model": "claude-haiku-4-5", "effort": "max"},
		{"runtime_mode": "everything"},
		{"profile": "Nobody"},
		{"profile": "Ghost"},
		{"provider": "nonesuch"},
	} {
		spawnArgs := map[string]any{"prompt": "work"}
		assistantArgs := map[string]any{"name": "Refused", "role": "r"}
		for key, value := range settings {
			spawnArgs[key], assistantArgs[key] = value, value
		}
		raw, err := json.Marshal(spawnArgs)
		if err != nil {
			t.Fatal(err)
		}
		_, spawnErr := f.app.threadToolsServer().Call(t.Context(), f.callerIdentity(), "thread_spawn", raw)
		_, assistantErr := f.newAssistantByTool(t, t.Context(), assistantArgs)
		_, spawnMessage, spawnPublic := errorsx.PublicDetails(spawnErr)
		_, assistantMessage, assistantPublic := errorsx.PublicDetails(assistantErr)
		if !spawnPublic || !assistantPublic || spawnMessage != assistantMessage {
			t.Errorf("%v: thread_spawn = %v, thread_new_assistant = %v; want the same refusal", settings, spawnErr, assistantErr)
		}
	}
	if after := threadIDsInStore(t, f.app); len(after) != len(before) {
		t.Fatalf("refused calls left threads: %d, had %d", len(after), len(before))
	}
}

// A session that may operate threads but not run them on their own cannot
// create an assistant that runs full access, whether the call names it or
// a profile carries it.
func TestNewAssistantToolNeedsAutonomyForFullAccess(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaudeRecording(t, "on it")
	f.assistantCaller(t)
	if err := f.app.store.UpdateRuntimeMode(f.caller.ID, string(provider.RuntimeApprovalRequired)); err != nil {
		t.Fatal(err)
	}
	f.caller = mustThread(t, f.app, f.caller.ID)
	f.setProfiles(t, map[string]any{"name": "Unleashed", "useFor": "x", "runtimeMode": string(provider.RuntimeFullAccess)})
	if err := f.app.initIdentity("backend-under-test"); err != nil {
		t.Fatal(err)
	}
	limited := callFrom(pairSessionWithScopes(t, f.app, "assistant-maker", []identity.Scope{
		identity.ScopeThreadsRead, identity.ScopeThreadsOperate,
	}).ID, false)
	before := threadIDsInStore(t, f.app)
	t.Run("named", func(t *testing.T) {
		_, err := f.newAssistantByTool(t, limited, map[string]any{"name": "Named", "role": "r", "runtime_mode": string(provider.RuntimeFullAccess)})
		wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	})
	t.Run("by profile", func(t *testing.T) {
		_, err := f.newAssistantByTool(t, limited, map[string]any{"name": "Profiled", "role": "r", "profile": "Unleashed"})
		wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	})
	if after := threadIDsInStore(t, f.app); len(after) != len(before) {
		t.Fatalf("refused calls left threads: %d, had %d", len(after), len(before))
	}
	t.Run("supervised", func(t *testing.T) {
		thread, err := f.newAssistantByTool(t, limited, map[string]any{"name": "Supervised", "role": "r"})
		if err != nil || thread.RuntimeMode != string(provider.RuntimeApprovalRequired) {
			t.Fatalf("an inherited supervised mode = %q, %v; want it admitted", thread.RuntimeMode, err)
		}
	})
}
