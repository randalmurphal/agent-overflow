package main

import (
	"encoding/json"
	"log"
	"os"
	"slices"
	"strings"

	"github.com/google/uuid"

	"agent-overflow/internal/harness/scenario"
)

// claudeSettingsHooks reads the SessionStart, the UserPromptSubmit and the
// Stop hooks of every --settings value, inline JSON or the path of a JSON
// file, in argv order. A value that does not read is logged and adds none.
func claudeSettingsHooks(args []string) (hooks, prompt, stop []sessionStartHook) {
	for _, value := range flagValues(args, "--settings") {
		data := []byte(value)
		if !strings.HasPrefix(strings.TrimSpace(value), "{") {
			read, err := os.ReadFile(value)
			if err != nil {
				log.Printf("claude: read --settings: %v (its hooks are ignored)", err)
				continue
			}
			data = read
		}
		var settings struct {
			Hooks struct {
				SessionStart     sessionStartHookGroups `json:"SessionStart"`
				UserPromptSubmit sessionStartHookGroups `json:"UserPromptSubmit"`
				Stop             sessionStartHookGroups `json:"Stop"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(data, &settings); err != nil {
			log.Printf("claude: decode --settings: %v (its hooks are ignored)", err)
			continue
		}
		hooks = append(hooks, commandHooks(settings.Hooks.SessionStart, "SessionStart")...)
		prompt = append(prompt, commandHooks(settings.Hooks.UserPromptSubmit, "UserPromptSubmit")...)
		stop = append(stop, commandHooks(settings.Hooks.Stop, "Stop")...)
	}
	return hooks, prompt, stop
}

// claudeStartSource is the SessionStart source of a process's start:
// "fork" for one launched with --resume and --fork-session, "resume" for one
// launched with --resume alone, "startup" otherwise.
func claudeStartSource(args []string) string {
	switch {
	case flagValue(args, "--resume") == "":
		return "startup"
	case slices.Contains(args, "--fork-session"):
		return "fork"
	default:
		return "resume"
	}
}

// runSessionStartHooks runs the hooks whose matcher takes source and writes
// the frames Claude Code reports them with: every hook's
// `system/hook_started`, then each `system/hook_response` in order
// (captured from 2.1.283, docs/references/claude-wire.md).
func (a *claudeAdapter) runSessionStartHooks(vars scenario.Vars, source string) {
	hooks := sessionStartHooksFor(a.sessionStart, source)
	if len(hooks) == 0 {
		return
	}
	sessionID := vars["SESSION_ID"]
	runs := make([]sessionStartRun, len(hooks))
	a.writeHookRuns("SessionStart", "SessionStart:"+source, sessionID, runs, func() {
		for i, hook := range hooks {
			runs[i] = a.e.runSessionStartHook(hook, sessionID, source)
		}
		a.e.reportSessionStartRuns(sessionID, source, runs)
	})
}

// runPromptHooks runs the UserPromptSubmit hooks for prompt, as Claude Code
// does for every prompt it takes, a queued one included, before the model
// sees it, with the same frames.
func (a *claudeAdapter) runPromptHooks(vars scenario.Vars, prompt string) {
	if len(a.promptHooks) == 0 {
		return
	}
	sessionID := vars["SESSION_ID"]
	runs := make([]sessionStartRun, len(a.promptHooks))
	a.writeHookRuns("UserPromptSubmit", "UserPromptSubmit", sessionID, runs, func() {
		for i, hook := range a.promptHooks {
			runs[i] = a.e.runPromptHook(hook, sessionID, prompt)
		}
		a.e.reportSessionStartRuns(sessionID, promptSource, runs)
	})
}

// writeHookRuns writes a hook_started frame per run, runs them (run fills
// runs), then writes each run's hook_response.
func (a *claudeAdapter) writeHookRuns(event, name, sessionID string, runs []sessionStartRun, run func()) {
	ids := make([]string, len(runs))
	for i := range runs {
		ids[i] = uuid.NewString()
		a.w.writeLine(mustJSON(map[string]any{
			"type":       "system",
			"subtype":    "hook_started",
			"hook_id":    ids[i],
			"hook_name":  name,
			"hook_event": event,
			"uuid":       uuid.NewString(),
			"session_id": sessionID,
		}), 0, 0)
	}
	run()
	for i, run := range runs {
		frame := map[string]any{
			"type":       "system",
			"subtype":    "hook_response",
			"hook_id":    ids[i],
			"hook_name":  name,
			"hook_event": event,
			"output":     run.stdout + run.stderr,
			"stdout":     run.stdout,
			"stderr":     run.stderr,
			"outcome":    "success",
			"uuid":       uuid.NewString(),
			"session_id": sessionID,
		}
		if run.err == nil {
			frame["exit_code"] = run.exitCode
		}
		if run.err != nil || run.exitCode != 0 {
			frame["outcome"] = "error"
		}
		a.w.writeLine(mustJSON(frame), 0, 0)
	}
}

// beforeScenarioFrame runs a compaction's SessionStart hooks before the
// `system/compact_boundary` a scenario writes for it: Claude Code runs them
// inside the compaction, ahead of the boundary. It notes a main-agent
// message the model ended and runs the Stop hooks before the `result` that
// follows it (runStopHooks): Claude Code runs them after the model's
// `message_delta` with stop_reason `end_turn` and before `result`
// (claude-wire.md, Stop hook). A result no model end precedes, such as a
// command's, runs none.
func (a *claudeAdapter) beforeScenarioFrame(vars scenario.Vars, line string) func() {
	if !strings.Contains(line, `"compact_boundary"`) && !strings.Contains(line, `"result"`) && !strings.Contains(line, `"message_delta"`) {
		return nil
	}
	var frame struct {
		Type            string          `json:"type"`
		Subtype         string          `json:"subtype"`
		ParentToolUseID *string         `json:"parent_tool_use_id"`
		Event           json.RawMessage `json:"event"`
	}
	if json.Unmarshal([]byte(line), &frame) != nil {
		return nil
	}
	switch {
	case frame.Type == "system" && frame.Subtype == "compact_boundary":
		return func() { a.runSessionStartHooks(vars, "compact") }
	case frame.Type == "stream_event" && (frame.ParentToolUseID == nil || *frame.ParentToolUseID == ""):
		if modelEndStopReason(frame.Event) {
			a.modelEnded.Store(true)
			a.noteTurnEnded()
		}
	case frame.Type == "result" && a.modelEnded.Swap(false):
		return func() { a.runStopHooks(vars) }
	}
	return nil
}

// noteTurnEnded records that the running turn's model ended, so a prompt
// that arrives before the turn ends is held (holdQueuedInput). A model end
// written outside a turn ends none.
func (a *claudeAdapter) noteTurnEnded() {
	a.heldMu.Lock()
	defer a.heldMu.Unlock()
	if a.e.turnActive() {
		a.turnEnded = true
	}
}

// modelEndStopReason reports whether a stream_event's event is the
// `message_delta` of a message the model ended: stop_reason `end_turn` or
// `stop_sequence`. A tool_use, max_tokens or pause_turn stop continues the
// turn.
func modelEndStopReason(event json.RawMessage) bool {
	var delta struct {
		Type  string `json:"type"`
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
	}
	if json.Unmarshal(event, &delta) != nil || delta.Type != "message_delta" {
		return false
	}
	return delta.Delta.StopReason == "end_turn" || delta.Delta.StopReason == "stop_sequence"
}

func (a *claudeAdapter) afterScenarioFrame(scenario.Vars, string) func() { return nil }
