package main

import (
	"time"

	"agent-overflow/internal/harness/control"
	"agent-overflow/internal/harness/scenario"
)

// Stop hooks as Codex runs the trusted ones of a thread's config
// (docs/references/codex-wire.md, Stop hook): after the turn's last item
// and before its `turn/completed`, so the adapter runs them before a
// scenario's `turn/completed` with status completed and no error
// (beforeScenarioFrame), for the turn that frame completes. Each run is
// reported on hook/started and hook/completed of the session-flags layer
// with scope `turn`. A run that exits 0 with
// `{"decision":"block","reason":...}` completes `blocked` and keeps the
// turn going with the model's next items, the turn's scripted continuation
// (engine.runStopContinuation); the hooks then run again with
// stop_hook_active true until every one allows. A block after the
// continuation, or with none scripted, continues with nothing of the
// model's. The run read as a block and the hook input are
// claude_stop_hook.go's. The app's only Stop hook (internal/postshook)
// always exits 0, so the exit-2 block is not modelled, and neither is the
// hookPrompt item a block adds, whose fields no capture holds and which
// the app drops.

// runStopHooks runs the Stop hooks at the end of turnID, a turn the model
// ended, reporting each run as stop_hook before its hook/completed.
func (a *codexAdapter) runStopHooks(vars scenario.Vars, turnID string) {
	a.mu.Lock()
	hooks := a.stopHooks
	a.mu.Unlock()
	if len(hooks) == 0 {
		return
	}
	threadID := vars["THREAD_ID"]
	for active := false; ; active = true {
		blocked := false
		for _, hook := range hooks {
			started := time.Now()
			a.writeHookNotification("hook/started", threadID, turnID, codexHookRun("stop", "turn", hook, started, nil))
			run := a.e.hooks.run(hook, a.e.cwd, map[string]any{
				"session_id":       threadID,
				"turn_id":          turnID,
				"cwd":              a.e.cwd,
				"hook_event_name":  "Stop",
				"stop_hook_active": active,
			})
			summary := codexHookRun("stop", "turn", hook, started, &run)
			rep := control.Report{Kind: control.ReportStopHook, SessionRef: threadID, Detail: "allow"}
			if reason, ok := run.stopBlock(); ok {
				blocked = true
				rep.Detail, rep.Input = "block", reason
				summary["status"] = "blocked"
				summary["entries"] = []any{map[string]any{"kind": "feedback", "text": reason}}
			}
			a.e.rep.report(rep)
			a.writeHookNotification("hook/completed", threadID, turnID, summary)
		}
		if !blocked || a.e.runStopContinuation(vars) {
			return
		}
	}
}
