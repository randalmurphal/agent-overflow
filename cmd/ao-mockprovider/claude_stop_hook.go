package main

import (
	"encoding/json"
	"strings"

	"agent-overflow/internal/harness/control"
	"agent-overflow/internal/harness/scenario"
)

// Stop hooks as Claude Code runs the ones its --settings declare
// (docs/references/claude-wire.md, Stop hook): after the main agent's
// `message_delta` with stop_reason `end_turn` and before the `result`, so
// the adapter runs them before the `result` of a scenario that wrote such
// a message (beforeScenarioFrame). A run that exits 0 with
// `{"decision":"block","reason":...}` on stdout blocks; any other outcome
// allows. The app's only Stop hook (internal/postshook) always exits 0, so
// the CLI's exit-2 block is not modelled. A block writes the CLI's
// feedback frame and notification and continues the turn with the model's
// next message, the turn's scripted continuation
// (engine.runStopContinuation); the hooks then run again with
// stop_hook_active true until every one allows. A block after the
// continuation, or with none scripted, continues with nothing of the
// model's.

// stopHookFeedback is the CLI's feedback frame for a block, which the
// model reads as its next input.
func stopHookFeedback(reason string) string {
	return mustJSON(map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Stop hook feedback:\n" + reason}}},
		"parent_tool_use_id": nil,
		"isSynthetic":        true,
	})
}

// stopHookNotification is the notification the CLI writes after a block's
// feedback frame, even when the block succeeded.
const stopHookNotification = `{"type":"system","subtype":"notification","key":"stop-hook-error","text":"stop hook problem · ctrl+o to see","priority":"immediate"}`

// stopBlock is the reason the run blocked the turn's end with; ok is false
// for a run that allows it.
func (r sessionStartRun) stopBlock() (reason string, ok bool) {
	if r.err != nil || r.exitCode != 0 {
		return "", false
	}
	var output struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(r.stdout)), &output) != nil || output.Decision != "block" {
		return "", false
	}
	return output.Reason, true
}

// runStopHooks runs the Stop hooks at the end of a turn the model ended,
// reporting each run as stop_hook before the frames of its outcome.
func (a *claudeAdapter) runStopHooks(vars scenario.Vars) {
	if len(a.stopHooks) == 0 {
		return
	}
	sessionID := vars["SESSION_ID"]
	for active := false; ; active = true {
		var reasons []string
		for _, hook := range a.stopHooks {
			run := a.e.hooks.run(hook, a.e.cwd, map[string]any{
				"session_id":       sessionID,
				"transcript_path":  a.transcriptPath(),
				"cwd":              a.e.cwd,
				"hook_event_name":  "Stop",
				"stop_hook_active": active,
			})
			reason, blocked := run.stopBlock()
			rep := control.Report{Kind: control.ReportStopHook, SessionRef: sessionID, Detail: "allow"}
			if blocked {
				rep.Detail, rep.Input = "block", reason
				reasons = append(reasons, reason)
			}
			a.e.rep.report(rep)
		}
		if len(reasons) == 0 {
			return
		}
		for _, reason := range reasons {
			a.w.writeLine(stopHookFeedback(reason), 0, 0)
		}
		a.w.writeLine(stopHookNotification, 0, 0)
		if a.e.runStopContinuation(vars) {
			return
		}
		// The continuation's own end is the one the next runs answer, and
		// its `result` is the turn's, already on its way.
		a.modelEnded.Store(false)
	}
}
