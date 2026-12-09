package codexthread

import "strings"

// sessionEndedSuffix is appended to a retired background row's summary so
// the timeline labels why the launch landed in `errored`. The em dash is
// part of the persisted value: ghostSummary's idempotence matches it.
const sessionEndedSuffix = " — session ended"

// ghostSummary rewrites a backgrounded tool_call's summary for the Codex
// runtime retirement (the ghost-row flip). A blank summary becomes the
// standalone label "Session ended"; any other gets sessionEndedSuffix once.
// A repeat call leaves its own result unchanged, so a row that Codex replays
// back to running and a later crash retires again accumulates no suffixes.
func ghostSummary(summary string) string {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return "Session ended"
	}
	if strings.HasSuffix(summary, sessionEndedSuffix) {
		return summary
	}
	return summary + sessionEndedSuffix
}
