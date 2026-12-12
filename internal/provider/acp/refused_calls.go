package acp

import (
	"encoding/json"
	"strings"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/stringsx"
)

// A session whose policy refuses some tools (SessionConfig.AccessGuard)
// relies on the provider's own guard to stop those calls before they run.
// The guard can fail open: agy runs a call whose hook crashed or timed out.
// The session follows each call it cannot yet clear, by the name and input
// any of its frames carries, since a later frame may add or omit them. Only
// a refused call that failed with the guard's denial in its raw output, the
// shape the provider gives a denied call, is cleared. Any other end is an
// EventAccessBreach: confirmed when the provider says it completed, whatever
// its output says, possible when it failed or was cancelled for another
// reason.

// AccessGuard is a session's access policy as the provider's own guard
// enforces it.
type AccessGuard struct {
	// Refuses reports whether the policy refuses a call to the tool the
	// provider names.
	Refuses func(rawName string) bool
	// Denied reports whether the raw output of a failed call is the guard's
	// own refusal.
	Denied func(rawOutput string) bool
	// Breached, when set, runs on the session's read loop for each breach,
	// after the process is marked guard-failed (Session.ProcessGuardFailed)
	// and before the breach's event is emitted, so the owner of the process
	// retires it and reports the breach however the event is later handled.
	Breached func(provider.AccessBreachMeta)
}

// guardedCall is a call the session cannot clear yet: one the policy
// refuses, or one whose name has not arrived.
type guardedCall struct {
	tool    string
	target  string
	refused bool
}

// maxBreachTarget bounds the target a breach names.
const maxBreachTarget = 300

// followGuardedCall merges what tc says about its call into the session's
// record of it, and keeps the record while the call is refused or unnamed.
func (s *Session) followGuardedCall(tc *ToolCallUpdate) {
	if s.accessGuard.Refuses == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	call := s.mergeGuardedCallLocked(tc)
	if call.refused || call.tool == "" {
		s.guardedCalls[tc.ToolCallID] = call
	} else {
		delete(s.guardedCalls, tc.ToolCallID)
	}
}

func (s *Session) mergeGuardedCallLocked(tc *ToolCallUpdate) guardedCall {
	call := s.guardedCalls[tc.ToolCallID]
	if name := strings.TrimSpace(tc.Name); name != "" && call.tool == "" {
		call.tool = name
		call.refused = s.accessGuard.Refuses(name)
	}
	if call.target == "" {
		call.target = callTarget(tc)
	}
	return call
}

// settleGuardedCall ends the record of a call that reached a terminal status
// and reports a breach when the policy refuses it and it did not fail with
// the guard's denial.
func (s *Session) settleGuardedCall(tc *ToolCallUpdate, parentToolUseID string) {
	if s.accessGuard.Refuses == nil {
		return
	}
	s.mu.Lock()
	call := s.mergeGuardedCallLocked(tc)
	delete(s.guardedCalls, tc.ToolCallID)
	turnID := s.activeTurnID
	s.mu.Unlock()
	denied := tc.Status == "failed" && s.accessGuard.Denied != nil && s.accessGuard.Denied(rawOutputText(tc))
	if !call.refused || denied {
		return
	}
	breach := provider.AccessBreachMeta{
		Tool:      call.tool,
		Target:    call.target,
		Status:    tc.Status,
		Confirmed: tc.Status == "completed",
	}
	if s.conn != nil {
		s.conn.guardFailed.Store(true)
	}
	if s.accessGuard.Breached != nil {
		s.accessGuard.Breached(breach)
	}
	meta, _ := json.Marshal(breach)
	s.emitEvent(provider.ProviderEvent{
		Kind:            provider.EventAccessBreach,
		ThreadID:        s.threadID,
		TurnID:          turnID,
		ItemID:          tc.ToolCallID,
		ParentToolUseID: parentToolUseID,
		Meta:            meta,
		Timestamp:       time.Now(),
	})
}

// ProcessGuardFailed reports whether a session on this session's process
// ran a call its access guard refuses: the process's guard failed, and no
// session should be published onto it.
func (s *Session) ProcessGuardFailed() bool {
	return s != nil && s.conn != nil && s.conn.guardFailed.Load()
}

// rawOutputText is a call's raw output when that is a string, else "". The
// call's content items are not read: they can carry what the call itself
// printed.
func rawOutputText(tc *ToolCallUpdate) string {
	var raw string
	if json.Unmarshal(tc.RawOutput, &raw) != nil {
		return ""
	}
	return raw
}

// callTarget is what a call acts on, as its input names it: a file path or a
// command line, bounded; "" when it names neither.
func callTarget(tc *ToolCallUpdate) string {
	var input map[string]json.RawMessage
	if json.Unmarshal(tc.EffectiveInput(), &input) != nil {
		return ""
	}
	for _, key := range []string{"Path", "TargetFile", "AbsolutePath", "file_path", "path", "CommandLine", "command"} {
		var value string
		if json.Unmarshal(input[key], &value) == nil && strings.TrimSpace(value) != "" {
			return stringsx.TruncateRunes(strings.Join(strings.Fields(value), " "), maxBreachTarget, "…")
		}
	}
	return ""
}
