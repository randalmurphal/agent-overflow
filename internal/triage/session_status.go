package triage

import (
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"strconv"
	"strings"

	"agent-overflow/internal/provider"
)

// handleSessionStatus is the entry point for EventSessionStatus
// envelopes. Both providers emit a small set of contents: transient
// lifecycle signals ("disconnected", "session_state_changed"), terminal
// process-death ("error"), and anything else falls through to the
// unknown-content log throttle. Retries (Claude `system.api_retry`,
// Codex `error+willRetry`) no longer arrive through this channel —
// they emit EventAPIRetry directly.
//
// "error" is the persistent case: it carries ProcessExitInfo on Meta,
// promotes to a session_died notification + provider:session_died
// frontend event, and synthesizes a truncated EventTurnComplete when a
// turn is open so the working indicator clears even without a wire
// turn-complete. The "disconnected" follow-on the read loop emits
// after "error" is intentionally a no-op — the error handler already
// drained the open turn.
func (r *Router) handleSessionStatus(evt provider.ProviderEvent) error {
	content := strings.TrimSpace(evt.Content)
	switch content {
	case "":
		return nil
	case "disconnected", "session_state_changed", "tool_progress":
		return nil
	case "error":
		return r.handleSessionDied(evt)
	default:
		r.logUnknownSessionStatusOnce(content)
		return nil
	}
}

// handleSessionDied promotes a process-exit signal into three loosely-
// coupled UI projections:
//
//  1. Persist a `notification` timeline row tagged
//     `meta.kind = "session_died"` so the chat history records what
//     happened.
//  2. Synthesize a truncated EventTurnComplete when a turn is open so
//     the frontend working indicator clears without waiting for a
//     wire turn-complete that will never arrive.
//  3. Emit a typed `provider:session_died` event so the frontend can
//     light the Reconnect banner.
//
// All three are idempotent: a duplicate session-status error (eg from
// a slow exit followed by stdout drain) replays through the same
// machinery without producing duplicate rows or banners. The
// notification row uses a deterministic id (`session_died:<turnIndex>`)
// so the second persist upserts in place. The emission fires once per
// death: not when a saved row for it already exists (a recorded death
// replayed), and not when this session already announced it (a replay
// while the store still refuses the row). A death whose row is refused is
// still announced the first time.
func (r *Router) handleSessionDied(evt provider.ProviderEvent) error {
	now := eventTimestampMillis(evt)

	info := decodeProcessExitInfo(evt.Meta)

	turnIndex := r.timelineNotificationTurnIndex(evt)
	deathID := sessionDiedNotificationID(turnIndex)
	firstReport, err := r.persistTimelineNotificationWithID(evt, deathID, sessionDiedNotificationKind, sessionDiedSummary(info))
	if err != nil {
		r.providerWriteFailed(evt.ThreadID, "persist session_died notification", err)
	}

	if r.HasInFlightTurnOrRound(evt.ThreadID) {
		if err := r.synthesizeTruncatedTurnComplete(evt.ThreadID, now); err != nil {
			r.providerWriteFailed(evt.ThreadID, "synthesize turn-complete on session_died", err)
		}
	}

	// The process is gone and its backgrounded shells with it. Settle
	// their launch rows now (session_died siblings, tool_lifecycle.go)
	// rather than leaving tray zombies until the next app boot — the
	// wire terminals that would have settled them died with the
	// process. Runs on every replay of the same death; the sibling
	// writes are idempotent. An auto-reconnect starts only after the
	// follow-on "disconnected", so a replacement session cannot have
	// launched new shells yet.
	if settled, err := r.SettleBackgroundLaunchesForSessionEnd(evt.ThreadID); err != nil {
		log.Printf("triage: settle background launches on session_died for thread %s: %v", evt.ThreadID, err)
		if reportErr := r.persistProviderErrorItem(evt.ThreadID, turnIndex, BackgroundSettleFailureSummary(err), nil, "", "", now); reportErr != nil {
			log.Printf("triage: report background settle failure on session_died for thread %s: %v", evt.ThreadID, reportErr)
		}
	} else if settled > 0 {
		log.Printf("triage: settled %d background launches on session_died for thread %s", settled, evt.ThreadID)
	}

	if firstReport && r.claimDeathAnnouncement(evt.ThreadID, deathID, evt.SessionToken) {
		r.emit(SessionDiedChannel.With(SessionDiedEvent{
			ThreadID:   evt.ThreadID,
			Reason:     info.Reason,
			ExitCode:   info.ExitCode,
			Signal:     info.Signal,
			StderrTail: info.StderrTail,
			OccurredAt: now,
		}))
	}
	return nil
}

// claimDeathAnnouncement records that the thread's session announced the
// death deathID, and reports whether this call is the first to. A retired
// session's frame claims nothing: the thread's session is another one.
func (r *Router) claimDeathAnnouncement(threadID, deathID, sessionToken string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return false
	}
	st := r.state(threadID)
	if st.announcedDeath == deathID {
		return false
	}
	st.announcedDeath = deathID
	return true
}

// sessionDiedNotificationID is the deterministic id pattern for the
// timeline notification row. Keying on the turn the session died
// during means a re-emitted EventSessionStatus{"error"} (slow exit
// followed by a stdout drain, retry of the same death from the read
// loop) upserts in place rather than allocating a fresh
// `notification:N:M` counter id. A subsequent death after reconnect
// targets a fresh turnIndex and gets its own row.
func sessionDiedNotificationID(turnIndex int) string {
	return fmt.Sprintf("session_died:%d", turnIndex)
}

// sessionDiedNotificationKind is the meta.kind discriminator the
// frontend matches on to render a SessionDiedNotification component
// instead of a generic notification row. Kept as a typed constant so
// renames stay in one place.
const sessionDiedNotificationKind = "session_died"

// sessionDiedSummary chooses the one-line summary the timeline row
// renders verbatim (and the banner falls back to). Prefer the most
// specific reason: signal name, exit code, then the raw error message
// from MarshalProcessExitMeta. Empty inputs fall through to a generic
// label so the row is never blank.
func sessionDiedSummary(info provider.ProcessExitInfo) string {
	switch {
	case info.Signal != "":
		return "Provider session terminated by signal " + info.Signal
	case info.ExitCode != 0:
		return "Provider session exited with code " + strconv.Itoa(info.ExitCode)
	case info.Reason != "":
		return info.Reason
	default:
		return "Provider session exited unexpectedly"
	}
}

func decodeProcessExitInfo(raw json.RawMessage) provider.ProcessExitInfo {
	var info provider.ProcessExitInfo
	if len(raw) == 0 {
		return info
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		slog.Warn("internal/triage: decode session_status JSON", "error", err)
	}
	return info
}

// unknownSessionStatusCap bounds the throttle set so a long-running
// process that sees a stream of novel session-status strings — a
// provider regression, a wire-format drift, or a fuzzed input — cannot
// grow the map without bound. When the cap is hit the oldest entries
// are dropped wholesale (map reset) which re-admits one extra log line
// per distinct value after a cap rollover. That is acceptable because
// the cap is orders of magnitude higher than the known-good enumeration
// (~6 persistent kinds today).
const unknownSessionStatusCap = 256

func (r *Router) logUnknownSessionStatusOnce(content string) {
	key := strings.TrimSpace(content)
	r.mu.Lock()
	if _, seen := r.unknownSessionStatusLogged[key]; seen {
		r.mu.Unlock()
		return
	}
	if len(r.unknownSessionStatusLogged) >= unknownSessionStatusCap {
		r.unknownSessionStatusLogged = make(map[string]struct{})
	}
	r.unknownSessionStatusLogged[key] = struct{}{}
	r.mu.Unlock()
	log.Printf("triage: unknown session-status content %q — dropping", key)
}

// BackgroundSettleFailureSummary is the thread error row a failed
// session-end settle of background work leaves, so the user learns that
// some of the ended session's agents or commands may still read as
// running.
func BackgroundSettleFailureSummary(err error) string {
	return "Background work from the ended session could not all be settled: " + err.Error()
}
