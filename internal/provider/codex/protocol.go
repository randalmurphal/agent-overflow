package codex

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"agent-overflow/internal/provider"
)

// codexRetryCountsRE captures the first "N/M" attempt/total pair embedded
// in a Codex retry message. Both numbers are bounded to 5 digits so a stray
// long digit run can't be parsed as a retry count; non-digit boundaries
// stop us from picking up substrings of a longer number ("12345/67890" no
// longer matches as "1234/6789", which would be misleading).
var codexRetryCountsRE = regexp.MustCompile(`(?:^|[^0-9])(\d{1,5})/(\d{1,5})(?:[^0-9]|$)`)

// ClassifyNotification converts a Codex app-server notification into zero or
// more ProviderEvents. Parent/child linkage for CollabAgent children is
// resolved by the Session dispatch path, not here: the protocol only gives us
// child provider-thread IDs, so the session owns the receiver-thread ->
// parent-card mapping and stamps ParentToolUseID onto routed child events.
//
// The method catalog is grouped into per-family dispatchers (turn / item /
// thread / account / etc.) so each family's shape lives in one place. Each
// dispatcher returns (events, handled): when handled is false the caller
// falls through to the next group. Adding a new method means editing the
// dispatcher for its family, not the top-level switch.
func ClassifyNotification(threadID, method string, params json.RawMessage) []provider.ProviderEvent {
	events, _ := classifyNotification(threadID, method, params)
	return events
}

// classifyNotification is ClassifyNotification plus the answer to "did any
// dispatcher claim this method?". The bool is what makes protocol drift
// visible (the caller logs an unclaimed method once per session) and what
// makes the initialize-time opt-out list self-maintaining (an unclaimed
// method is one we can ask Codex to stop sending) — see
// notification_catalog.go. Returning no events is NOT the same answer:
// plenty of claimed methods deliberately produce none.
func classifyNotification(threadID, method string, params json.RawMessage) ([]provider.ProviderEvent, bool) {
	return classifyDecodedNotification(threadID, method, params, nil)
}

// classifyDecodedNotification is classifyNotification for a caller that
// already decoded the notification's item frame (decodeItemFrame); a nil
// frame is decoded here when the method has one.
func classifyDecodedNotification(threadID, method string, params json.RawMessage, frame *itemFrame) ([]provider.ProviderEvent, bool) {
	now := time.Now()

	if events, ok := classifyTurnNotification(threadID, method, params, now); ok {
		return events, true
	}
	if frame != nil {
		return classifyItemFrame(threadID, frame, now), true
	}
	if events, ok := classifyItemNotification(threadID, method, params, now); ok {
		return events, true
	}
	if events, ok := classifyRawResponseNotification(threadID, method, params, now); ok {
		return events, true
	}
	if events, ok := classifyThreadNotification(threadID, method, params, now); ok {
		return events, true
	}
	if events, ok := classifyAccountNotification(threadID, method, params, now); ok {
		return events, true
	}
	if events, ok := classifyHookNotification(threadID, method, params, now); ok {
		return events, true
	}
	if events, ok := classifyMiscNotification(threadID, method, params, now); ok {
		return events, true
	}
	return nil, false
}

func classifyHookNotification(threadID, method string, params json.RawMessage, now time.Time) ([]provider.ProviderEvent, bool) {
	switch method {
	case "hook/started":
		if isModelRequestHook(params) {
			return nil, true
		}
		return []provider.ProviderEvent{codexNotificationEvent(threadID, "hook", hookSummary(params, "started"), params, now)}, true
	case "hook/completed":
		if isModelRequestHook(params) {
			if status := readNestedString(params, "run", "status"); status == "" || status == "completed" {
				return nil, true
			}
		}
		return []provider.ProviderEvent{codexNotificationEvent(threadID, "hook", hookSummary(params, "completed"), params, now)}, true
	}
	return nil, false
}

// isModelRequestHook reports a run of the hook events that fire around every
// model request (HookEventName preModelRequest / postModelRequest, codex
// 0.164+). They get no row on start and none on a `completed` run; a failed,
// blocked or stopped run still shows.
func isModelRequestHook(params json.RawMessage) bool {
	switch readNestedString(params, "run", "eventName") {
	case "preModelRequest", "postModelRequest":
		return true
	}
	return false
}

func hookSummary(params json.RawMessage, fallbackStatus string) string {
	eventName := readNestedString(params, "run", "eventName")
	status := readNestedString(params, "run", "status")
	if status == "" {
		status = fallbackStatus
	}
	if eventName == "" {
		return "Hook " + status
	}
	return eventName + " hook (" + status + ")"
}

// classifyMiscNotification handles the remaining grab-bag: errors, server
// request resolution, and pure-informational notices.
func classifyMiscNotification(threadID, method string, params json.RawMessage, now time.Time) ([]provider.ProviderEvent, bool) {
	switch method {
	case "error":
		errorMsg := readNestedString(params, "error", "message")
		willRetry := readTopLevelBool(params, "willRetry")
		if willRetry {
			// Codex doesn't structure attempt/max separately; the count
			// is embedded in the message text ("Reconnecting... 2/5").
			// Try to parse it for parity with Claude's `system.api_retry`
			// shape (which carries `attempt`/`max_retries` directly).
			// Failed parse leaves attempt=0 — triage's hide-first-three
			// rule treats unknown counts as "show" so a one-off Codex
			// reconnect still surfaces. Don't over-classify.
			attempt, maxRetries := parseCodexRetryCounts(errorMsg)
			meta, _ := json.Marshal(map[string]any{
				"attempt":     attempt,
				"max_retries": maxRetries,
				"error":       errorMsg,
				"wire":        json.RawMessage(params),
			})
			return []provider.ProviderEvent{{
				Kind:      provider.EventAPIRetry,
				ThreadID:  threadID,
				Meta:      meta,
				Failure:   &provider.FailureMeta{Class: provider.FailureTransient},
				Timestamp: now,
			}}, true
		}
		// willRetry:false — fatal. Tag meta.fatal so the triage router's
		// fatal branch fires (closes the open turn, synthesizes
		// TurnComplete since the subprocess EOF will follow).
		fatalMeta, _ := json.Marshal(map[string]any{
			"fatal": true,
			"error": errorMsg,
			"wire":  json.RawMessage(params),
		})
		failure := codexErrorFailure(params)
		return []provider.ProviderEvent{{
			Kind:      provider.EventError,
			ThreadID:  threadID,
			Content:   errorMsg,
			Meta:      fatalMeta,
			Failure:   failure,
			Timestamp: now,
		}}, true

	case "serverRequest/resolved":
		requestID := readTopLevelIDString(params, "providerRequestId")
		if requestID == "" {
			requestID = readTopLevelIDString(params, "requestId")
		}
		return []provider.ProviderEvent{{
			Kind:      provider.EventApprovalResolved,
			ThreadID:  threadID,
			ItemID:    requestID,
			Meta:      params,
			Timestamp: now,
		}}, true

	case "warning":
		return []provider.ProviderEvent{codexNotificationEvent(threadID, "warning", readTopLevelString(params, "message"), params, now)}, true

	case "guardianWarning":
		return []provider.ProviderEvent{codexNotificationEvent(threadID, "warning", readTopLevelString(params, "message"), params, now)}, true

	case "autoApprovalReview/strictReviewRequired":
		// Codex 0.149. Only reachable in AO's `auto` runtime mode, the one
		// tier that routes approvals to Codex's own reviewer subagent: the
		// async risk scorer decided this turn needs STRICT review (a stale
		// score, or elevated risk — `StrictReviewReason` in
		// codex-rs/ext/guardian-v2/src/async_scorer/extension.rs), so the
		// cheap in-line assessment is replaced by a slower one and tool calls
		// start taking noticeably longer. That is user-facing state, not a log
		// line: without it the session simply appears to stall. Upstream's own
		// TUI renders it as a warning cell with the same message
		// (codex-rs/tui/src/chatwidget/protocol.rs).
		//
		// Payload is `{threadId, turnId, startedAtMs}` and carries no reason,
		// so the copy cannot name one.
		return []provider.ProviderEvent{codexNotificationEvent(
			threadID,
			"warning",
			"Additional safety checks are running for this turn; some tool calls may take extra time",
			params,
			now,
		)}, true

	case "configWarning":
		summary := readTopLevelString(params, "summary")
		if details := readTopLevelString(params, "details"); details != "" {
			summary = strings.TrimSpace(summary + ": " + details)
		}
		return []provider.ProviderEvent{codexNotificationEvent(threadID, "warning", summary, params, now)}, true

	case "deprecationNotice":
		summary := readTopLevelString(params, "summary")
		if details := readTopLevelString(params, "details"); details != "" {
			summary = strings.TrimSpace(summary + ": " + details)
		}
		return []provider.ProviderEvent{codexNotificationEvent(threadID, "deprecation_notice", summary, params, now)}, true
	}
	return nil, false
}

func codexErrorFailure(params json.RawMessage) *provider.FailureMeta {
	var payload struct {
		Error struct {
			Info json.RawMessage `json:"codexErrorInfo"`
		} `json:"error"`
	}
	if json.Unmarshal(params, &payload) == nil {
		code := codexErrorInfoKind(payload.Error.Info)
		if code == "usageLimitExceeded" {
			return &provider.FailureMeta{
				Class: provider.FailureTransient, Boundary: provider.FailureBoundaryTurn,
				Reason: provider.FailureReasonUsageLimit, Code: code,
			}
		}
		if codexTransientErrorInfo(payload.Error.Info) {
			return &provider.FailureMeta{
				Class: provider.FailureTransient, Boundary: provider.FailureBoundaryTurn, Code: code,
			}
		}
		return &provider.FailureMeta{
			Class: provider.FailureFatal, Boundary: provider.FailureBoundaryEvent, Code: code,
		}
	}
	return &provider.FailureMeta{Class: provider.FailureFatal, Boundary: provider.FailureBoundaryEvent}
}

func codexErrorInfoKind(raw json.RawMessage) string {
	var scalar string
	if json.Unmarshal(raw, &scalar) == nil {
		return scalar
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) == nil && len(object) == 1 {
		for kind := range object {
			return kind
		}
	}
	return ""
}

func codexTransientErrorInfo(raw json.RawMessage) bool {
	switch codexErrorInfoKind(raw) {
	case "serverOverloaded", "usageLimitExceeded",
		"httpConnectionFailed", "responseStreamConnectionFailed", "responseStreamDisconnected":
		return true
	default:
		return false
	}
}

func codexNotificationEvent(threadID, kind, summary string, params json.RawMessage, now time.Time) provider.ProviderEvent {
	if strings.TrimSpace(summary) == "" {
		summary = "Provider notification"
	}
	return provider.ProviderEvent{
		Kind:      provider.EventNotification,
		ThreadID:  threadID,
		Content:   summary,
		Meta:      mergeMetaKeys(params, map[string]any{"kind": kind, "title": summary}),
		Timestamp: now,
	}
}

func reviewStatusSummary(prefix, review string) string {
	review = strings.TrimSpace(review)
	if review == "" {
		return prefix
	}
	return prefix + ": " + review
}
