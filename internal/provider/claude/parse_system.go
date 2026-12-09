// Package claude — parser for `system`-type NDJSON lines (init metadata,
// compact_boundary, and the task_started / task_progress / task_updated /
// task_notification family plus background_tasks_changed that drive
// Claude's background-task and subagent-visibility lifecycle).

package claude

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"strconv"
	"strings"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/slicesx"
	"agent-overflow/internal/stringsx"
)

func (p *Parser) parseSystem(threadID string, raw map[string]json.RawMessage, now time.Time, line []byte) ([]provider.ProviderEvent, error) {
	var subtype string
	if err := json.Unmarshal(raw["subtype"], &subtype); err != nil {
		return nil, nil // no subtype — skip
	}

	switch subtype {
	case "init":
		info := extractSessionInfo(raw)
		// Remember the model id so result usage can be priced without a
		// round-trip to the store. p is nil only in the package-level
		// ParseLine helper's test-only fast path; in that path we can't
		// price anyway, so skip the assignment.
		if p != nil {
			p.model = strings.TrimSpace(info.Model)
			if version := strings.TrimSpace(info.Version); version != "" {
				p.cliVersion = version
			}
			info.TurnOpener = p.turnOpener()
		}
		meta, _ := json.Marshal(info)
		// init's `permissionMode` is not a change report: it restates the
		// startup resolution, which for a supervised spawn (no
		// --permission-mode flag) includes the user's own defaultMode
		// setting. Changes arrive on system/status; the session reads init
		// only for the auto drop (permission_mode.go).
		return append([]provider.ProviderEvent{{
			Kind:      provider.EventInit,
			ThreadID:  threadID,
			Meta:      meta,
			Timestamp: now,
			Raw:       line,
		}}, p.settleSessionStart(threadID, now)...), nil

	case "commands_changed":
		// Spontaneous full-list push after mid-session skill discovery or a
		// plugin reload (verified 2.1.219, 2026-08-03 live probe;
		// claude-wire.md §"Slash commands"). REPLACE semantics: the payload is
		// the whole answer, and a name that fell off the list is gone. An
		// envelope with no `commands` key says nothing and is dropped —
		// see decodeCommandsChanged for why that is not the same as `[]`.
		commands, present := decodeCommandsChanged(raw["commands"])
		if !present {
			return nil, nil
		}
		meta, err := json.Marshal(provider.CommandsChangedMeta{
			Commands: slicesx.OrEmpty(commands),
		})
		if err != nil {
			return nil, fmt.Errorf("parse commands_changed: marshal meta: %w", err)
		}
		return []provider.ProviderEvent{{
			Kind:      provider.EventCommandsChanged,
			ThreadID:  threadID,
			Meta:      meta,
			Timestamp: now,
		}}, nil

	case "session_state_changed":
		return []provider.ProviderEvent{{
			Kind:      provider.EventSessionStatus,
			ThreadID:  threadID,
			Content:   "session_state_changed",
			Meta:      raw["data"],
			Timestamp: now,
		}}, nil

	case "status":
		return parseStatusEvent(threadID, raw, now)

	case "tool_progress":
		// Older system envelopes carry the same liveness-only signal.
		return toolProgressActivity(threadID, now), nil

	case "compact_boundary":
		meta := extractCompactBoundaryMeta(raw)
		events := []provider.ProviderEvent{{
			Kind:      provider.EventCompactBoundary,
			ThreadID:  threadID,
			ItemID:    readRawString(raw["uuid"]),
			Content:   readRawString(raw["content"]),
			Meta:      meta,
			Timestamp: now,
		}}
		// The compaction's SessionStart hooks have run by its boundary.
		if p != nil {
			p.sessionStart.Expect(provider.SessionStartAfterCompaction)
		}
		return append(events, p.settleSessionStart(threadID, now)...), nil

	case "api_retry":
		// Normalize the SDK's `data` payload into a shape both providers
		// share: `attempt` (1-indexed), `max_retries`, and an `error`
		// string. Triage uses these to render the timeline retry row
		// (hiding attempts < 4, mirroring Claude Code's TUI). The raw
		// `data` is preserved under `wire` for diagnostics.
		retryPayload := apiRetryPayload(raw)
		retryMeta := buildClaudeAPIRetryMeta(retryPayload)
		return []provider.ProviderEvent{{
			Kind:      provider.EventAPIRetry,
			ThreadID:  threadID,
			Meta:      retryMeta,
			Failure:   claudeAPIRetryFailure(retryPayload),
			Timestamp: now,
		}}, nil

	case "api_error":
		// The RICHER twin of `api_retry`: the CLI emits both for one
		// retryable API failure (2.1.237 — `api_error` carries the
		// plain-data snapshot the REPL's retry banner renders, and
		// `api_retry` is the flattened SDK message). Routing it onto the
		// same EventAPIRetry is deliberate: triage upserts a single
		// per-turn row keyed `retry:<turnIndex>`, so the pair collapses
		// onto one row instead of double-rendering, and whichever
		// envelope a given CLI build emits produces the same surface.
		//
		// Wire shape (2.1.237 SDK schema + the internal SystemMessage it
		// is built from): `error:{message, status?, request_id?,
		// formatted, connection:{code,message,is_ssl_error}|null,
		// is_network_down, rate_limits:{resets_at?,rate_limit_type?}|null}`
		// plus retry counters. The counters are spelled `retry_attempt` /
		// `max_retries` / `retry_in_ms` in the schema and
		// `retryAttempt` / `maxRetries` / `retryInMs` on the internal
		// object that the passthrough branch of the serializer emits —
		// buildClaudeAPIRetryMeta reads both spellings.
		errorPayload := apiRetryPayload(raw)
		errorMeta := buildClaudeAPIRetryMeta(errorPayload)
		return []provider.ProviderEvent{{
			Kind:      provider.EventAPIRetry,
			ThreadID:  threadID,
			Meta:      errorMeta,
			Failure:   claudeAPIRetryFailure(errorPayload),
			Timestamp: now,
		}}, nil

	case "model_refusal_fallback", "model_fallback", "model_consent_fallback":
		return p.parseModelFallbackEvent(subtype, threadID, raw, now, line)

	case "model_refusal_no_fallback":
		return parseModelRefusalNoFallbackEvent(threadID, raw, now, line)

	case "session_writes_lost":
		p.recordSessionWritesLost(raw)
		return nil, nil

	case "permission_denied":
		return parsePermissionDeniedEvent(threadID, raw, now, line)

	case "permission_retry":
		return parsePermissionRetryEvent(threadID, raw, now, line)

	case "task_started":
		return p.parseTaskStartedEvent(threadID, raw, now)

	case "task_updated":
		return p.parseTaskLifecycleEvent(threadID, raw, now)

	case "task_notification":
		return p.parseTaskNotificationEvent(threadID, raw, now)

	case "task_progress":
		return p.parseTaskProgressEvent(threadID, raw, now)

	case "background_tasks_changed":
		return p.parseBackgroundTasksChangedEvent(threadID, now), nil

	case "hook_response":
		return p.observeHookResponse(threadID, raw, now), nil

	// Explicitly skipped subtypes — no action, no error.
	case "hook_started", "hook_progress",
		"notification",
		"files_persisted",
		"tool_use_summary",
		"memory_recall",
		"local_command_output":
		return nil, nil

	default:
		// Unknown system subtype — skip.
		return nil, nil
	}
}

const (
	maxClaudeFallbackReasonRunes      = 1000
	maxClaudeFallbackExplanationRunes = 300
	maxClaudeFallbackModelRunes       = 128
	maxClaudeFallbackLabelRunes       = 64
	maxClaudeFallbackIDRunes          = 128

	// maxTaskNotificationUUIDRunes bounds the `system/task_notification`
	// envelope uuid before it becomes part of a persisted row id. The
	// wire value is a 36-character UUID; the cap is what keeps a
	// malformed or hostile envelope from minting an unbounded id.
	maxTaskNotificationUUIDRunes = 128
)

// parseStatusEvent handles `system/status`, the CLI's general activity
// status channel (claude-wire.md §system/status; verified 2.1.219):
//
//   - `{"status":"compacting"}` — a compaction (manual /compact or
//     auto, both route through the CLI's shared compactConversation)
//     just started, and the wire will now go silent until it resolves.
//     Remote sessions may re-emit it as a 30s keep-alive; triage treats
//     repeats as idempotent.
//   - `{"status":null,"compact_result":"success"}` — compaction
//     finished; `system/compact_boundary` follows within milliseconds.
//   - `{"status":null,"compact_result":"failed","compact_error":…}` —
//     compaction failed or was interrupted; no boundary follows.
//   - `{"status":"requesting"}` — the CLI opened an API request. Fires
//     constantly during ordinary turns; deliberately dropped because
//     turn activity is already wire-pushed through the round lifecycle.
//   - `{"status":null,"permissionMode":"default"}` — the session's
//     permission mode changed, whoever changed it (2.1.300 bundle). Becomes
//     EventPermissionModeChanged; the session drops echoes of AO's own
//     set_permission_mode requests (permission_mode.go).
//
// Unknown status values are dropped like `requesting` — this channel is
// additive and a new value must not become an event nothing routes.
func parseStatusEvent(threadID string, raw map[string]json.RawMessage, now time.Time) ([]provider.ProviderEvent, error) {
	var events []provider.ProviderEvent
	if mode, ok := permissionModeEvent(threadID, raw, now); ok {
		events = append(events, mode)
	}
	compaction, err := compactionStatusEvent(threadID, raw, now)
	if err != nil {
		return nil, err
	}
	if compaction != nil {
		events = append(events, *compaction)
	}
	return events, nil
}

// compactionStatusEvent is the compaction half of parseStatusEvent: nil for a
// status frame that says nothing about compaction.
func compactionStatusEvent(threadID string, raw map[string]json.RawMessage, now time.Time) (*provider.ProviderEvent, error) {
	status := readRawString(raw["status"])
	compactResult := readRawString(raw["compact_result"])
	var meta provider.CompactionStatusMeta
	switch {
	case status == "compacting":
		meta = provider.CompactionStatusMeta{Active: true}
	case compactResult != "":
		meta = provider.CompactionStatusMeta{
			Active:       false,
			Result:       compactResult,
			ErrorMessage: readRawString(raw["compact_error"]),
		}
	default:
		return nil, nil
	}
	encoded, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("parse system status: marshal compaction meta: %w", err)
	}
	return &provider.ProviderEvent{
		Kind:      provider.EventCompactionStatus,
		ThreadID:  threadID,
		Meta:      encoded,
		Timestamp: now,
	}, nil
}

// permissionModeEvent reads the `permissionMode` key of a `system/status`
// frame. Absent or empty is no signal.
func permissionModeEvent(threadID string, raw map[string]json.RawMessage, now time.Time) (provider.ProviderEvent, bool) {
	mode := strings.TrimSpace(readRawString(raw["permissionMode"]))
	if mode == "" {
		return provider.ProviderEvent{}, false
	}
	meta, err := json.Marshal(provider.PermissionModeChangeMeta{Mode: mode})
	if err != nil {
		return provider.ProviderEvent{}, false
	}
	return provider.ProviderEvent{
		Kind:      provider.EventPermissionModeChanged,
		ThreadID:  threadID,
		Meta:      meta,
		Timestamp: now,
	}, true
}

// readRawStringAny returns the first non-empty string among the named
// keys. The model-fallback family is spelled snake_case ON THE WIRE
// (`fallback_model`, `api_refusal_category`, … — verified in the
// stream-json serializer of 2.1.214, 2.1.219 and 2.1.237) while the
// CLI's own INTERNAL message objects use camelCase, and the passthrough
// branch of one serializer path emits an internal object verbatim. Every
// field in this family therefore accepts both spellings: reading only one
// is how the pre-existing camelCase-only reads silently rejected every
// real `model_refusal_fallback` envelope.
func readRawStringAny(raw map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(readRawString(raw[key])); value != "" {
			return value
		}
	}
	return ""
}

// parseModelFallbackEvent handles the three system subtypes that mean
// "the turn survived, but on a different model than the user asked for".
// All three land on EventModelFallback, which triage persists as a
// timeline notification AND projects as the session-scoped effective
// model — the reason they share one path is that the user-visible
// consequence is identical; only the CAUSE differs, and the cause rides
// meta.kind.
//
// Wire shapes (2.1.237 SDK schema; snake_case on the wire, camelCase on
// the CLI's internal object — both accepted):
//
//   - model_refusal_fallback   trigger, direction, scope?, original_model,
//     fallback_model, request_id, api_refusal_category,
//     api_refusal_explanation, refused_user_message_uuid,
//     retracted_message_uuids?, saw_cyber_refusal?, provisional?, content
//   - model_fallback           trigger ("model_not_found" |
//     "permission_denied" | "model_blocked" | …), original_model,
//     fallback_model, content
//   - model_consent_fallback   choice, original_model, fallback_model,
//     persisted_as_default, content
//
// `fallback_model` is required on all three (triage refuses an empty one)
// — without it there is no "now running as" to report and the event is a
// parse error rather than a silent drop.
func (p *Parser) parseModelFallbackEvent(
	subtype, threadID string,
	raw map[string]json.RawMessage,
	now time.Time,
	line []byte,
) ([]provider.ProviderEvent, error) {
	fallbackModel := readRawStringAny(raw, "fallback_model", "fallbackModel")
	if fallbackModel == "" {
		return nil, fmt.Errorf("parse %s: empty fallback_model", subtype)
	}
	if len([]rune(fallbackModel)) > maxClaudeFallbackModelRunes {
		return nil, fmt.Errorf("parse %s: fallback_model exceeds %d runes", subtype, maxClaudeFallbackModelRunes)
	}
	// The following assistant snapshot carries message.model and a
	// content block of type "fallback", but this system envelope is the
	// authoritative user-facing signal: it includes the classifier reason,
	// category, requested model, and refused user-message identity.
	if p != nil {
		p.model = fallbackModel
	}
	originalModel := boundedClaudeFallbackField(
		readRawStringAny(raw, "original_model", "originalModel"), maxClaudeFallbackModelRunes)
	reason := stringsx.TruncateRunes(strings.TrimSpace(readRawString(raw["content"])), maxClaudeFallbackReasonRunes, "...")
	if reason == "" {
		reason = fallbackReasonFallbackCopy(subtype, originalModel, fallbackModel)
	}
	fields := map[string]any{
		"kind":                   subtype,
		"originalModel":          originalModel,
		"fallbackModel":          fallbackModel,
		"reason":                 reason,
		"trigger":                boundedClaudeFallbackField(readRawStringAny(raw, "trigger"), maxClaudeFallbackLabelRunes),
		"apiRefusalCategory":     boundedClaudeFallbackField(readRawStringAny(raw, "api_refusal_category", "apiRefusalCategory"), maxClaudeFallbackLabelRunes),
		"apiRefusalExplanation":  stringsx.TruncateRunes(readRawStringAny(raw, "api_refusal_explanation", "apiRefusalExplanation"), maxClaudeFallbackExplanationRunes, "..."),
		"refusedUserMessageUuid": boundedClaudeFallbackField(readRawStringAny(raw, "refused_user_message_uuid", "refusedUserMessageUuid"), maxClaudeFallbackIDRunes),
	}
	// model_consent_fallback's own two fields: WHICH consent choice the
	// user (or the CLI's default) made, and whether it was written back as
	// the account default rather than applying for this session only.
	if choice := boundedClaudeFallbackField(readRawStringAny(raw, "choice"), maxClaudeFallbackLabelRunes); choice != "" {
		fields["choice"] = choice
	}
	// Only recorded when TRUE: the shared readBoolValue helper reports
	// "saw a true", not "saw a value", and `false` here means "for this
	// session only" — which the composed sentence already says.
	if readBoolValue(raw, "persisted_as_default", "persistedAsDefault") {
		fields["persistedAsDefault"] = true
	}
	meta, _ := json.Marshal(fields)

	requestID := readRawStringAny(raw, "request_id", "requestId", "uuid")
	return []provider.ProviderEvent{{
		Kind:      provider.EventModelFallback,
		ThreadID:  threadID,
		ItemID:    claudeFallbackItemID(subtype, requestID),
		Content:   reason,
		Meta:      meta,
		Timestamp: now,
		Raw:       line,
	}}, nil
}

// fallbackReasonFallbackCopy is used only when the CLI sent an empty
// `content`. It is observed empty on at least one producer of
// `model_refusal_no_fallback` and is optional on the rest, and a
// notification with no sentence is worse than a generic one.
func fallbackReasonFallbackCopy(subtype, originalModel, fallbackModel string) string {
	if originalModel == "" {
		originalModel = "the requested model"
	}
	switch subtype {
	case "model_consent_fallback":
		return fmt.Sprintf("Switched to %s — %s requires usage credits.", fallbackModel, originalModel)
	case "model_fallback":
		return fmt.Sprintf("Switched to %s because %s is not available.", fallbackModel, originalModel)
	default:
		return fmt.Sprintf("%s could not handle this request and switched to %s.", originalModel, fallbackModel)
	}
}

// parseModelRefusalNoFallbackEvent handles the ONE member of the refusal
// family that does not continue on another model: the request was
// refused and no fallback route matched, so the turn produces nothing.
// That makes it an ERROR notice, not the informational "now running as
// X" notice its three siblings get (core principle 5 — errors are
// user-facing state).
//
// Wire shape (2.1.237): `original_model`, `request_id`,
// `api_refusal_category`, `api_refusal_explanation`,
// `refused_user_message_uuid`, `content` — every one of which the CLI
// may send as null, and `content` is observed EMPTY on the live
// producer, so the human sentence is composed here.
//
// The meta deliberately carries no top-level `fatal` and no top-level
// `error` string: the session is alive (only the turn died), and triage
// reads those two keys as "the provider process is gone" and "this is an
// SDK error enum" respectively.
func parseModelRefusalNoFallbackEvent(
	threadID string,
	raw map[string]json.RawMessage,
	now time.Time,
	line []byte,
) ([]provider.ProviderEvent, error) {
	originalModel := boundedClaudeFallbackField(
		readRawStringAny(raw, "original_model", "originalModel"), maxClaudeFallbackModelRunes)
	category := boundedClaudeFallbackField(
		readRawStringAny(raw, "api_refusal_category", "apiRefusalCategory"), maxClaudeFallbackLabelRunes)
	explanation := stringsx.TruncateRunes(
		readRawStringAny(raw, "api_refusal_explanation", "apiRefusalExplanation"), maxClaudeFallbackExplanationRunes, "...")

	summary := stringsx.TruncateRunes(strings.TrimSpace(readRawString(raw["content"])), maxClaudeFallbackReasonRunes, "...")
	if summary == "" {
		named := originalModel
		if named == "" {
			named = "The model"
		}
		summary = named + " refused this request and no fallback model was available."
		if explanation != "" {
			summary += " " + explanation
		}
	}

	meta, _ := json.Marshal(map[string]any{
		"kind":                   "model_refusal_no_fallback",
		"originalModel":          originalModel,
		"reason":                 summary,
		"apiRefusalCategory":     category,
		"apiRefusalExplanation":  explanation,
		"refusedUserMessageUuid": boundedClaudeFallbackField(readRawStringAny(raw, "refused_user_message_uuid", "refusedUserMessageUuid"), maxClaudeFallbackIDRunes),
		"requestId":              boundedClaudeFallbackField(readRawStringAny(raw, "request_id", "requestId"), maxClaudeFallbackIDRunes),
	})

	return []provider.ProviderEvent{{
		Kind:      provider.EventError,
		ThreadID:  threadID,
		Content:   summary,
		Meta:      meta,
		Timestamp: now,
		Raw:       line,
	}}, nil
}

func boundedClaudeFallbackField(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return string(runes[:maxRunes])
}

// claudeFallbackItemID builds the timeline row id for one member of the
// model-fallback family.
//
// The SUBTYPE is part of the id, not decoration. `request_id` names the
// API REQUEST, and one request can produce more than one notice from this
// family — a `model_consent_fallback` moving the session and a
// `model_refusal_fallback` for the same refused request both carry it.
// Triage UPSERTS on the item id, so a subtype-less id would let the
// second notice overwrite the first and the timeline would show one
// event where two happened.
//
// `subtype` needs no bounding or sanitising: the only caller is the
// dispatch switch in parseSystemEvent, which reaches this family through
// three string literals. A request id, by contrast, is wire-controlled,
// so it keeps its own charset + length gate and falls back to a hash of
// itself.
func claudeFallbackItemID(subtype, requestID string) string {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return ""
	}
	prefix := "model-fallback:" + subtype + ":"
	if len(requestID) <= maxClaudeFallbackIDRunes {
		valid := true
		for _, char := range requestID {
			if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
				(char >= '0' && char <= '9') || char == '_' || char == '-' || char == '.' || char == ':' {
				continue
			}
			valid = false
			break
		}
		if valid {
			return prefix + requestID
		}
	}
	sum := sha256.Sum256([]byte(requestID))
	return fmt.Sprintf("%ssha256:%x", prefix, sum[:16])
}

// Bounds for the permission-notice family. Every field is
// provider-authored prose or an identifier that becomes user-facing
// state, so each is capped before it reaches items.meta and the WS
// frame.
const (
	maxClaudePermissionToolNameRunes = 128
	maxClaudePermissionIDRunes       = 128
	maxClaudePermissionReasonRunes   = 500
	maxClaudePermissionCommands      = 16
	maxClaudePermissionCommandRunes  = 120
)

// permissionDeniedNoticeKind / permissionRetryNoticeKind are the
// `meta.kind` discriminators the notice family rides, mirroring the
// model-fallback family: one event kind, one meta.kind per wire subtype.
const (
	permissionDeniedNoticeKind = "permission_denied"
	permissionRetryNoticeKind  = "permission_retry"
)

// parsePermissionDeniedEvent handles `system/permission_denied` — a tool
// call the CLI refused BEFORE any interactive permission prompt, which
// is why the user never sees an approval card for it. Without this
// notice the only trace in AO is a tool_result carrying the CLI's
// rejection sentence, so a rule- or classifier-denied tool reads as "the
// model decided not to run it". Core principle 5: that is user-facing
// state.
//
// Wire shape (2.1.237). Two producers, one shape:
//
//   - the stream-json engine's CanUseTool wrapper —
//     `if(Ln.behavior==="deny"&&Czs(Ln))_e({type:"system",
//     subtype:"permission_denied",tool_name:ur.name,tool_use_id:xn,
//     agent_id:Wr.agentId,decision_reason_type:Ln.decisionReason?.type,
//     decision_reason:Y8n(Ln.decisionReason),message:Ln.message})`,
//     gated by `function Czs(e){return e.decideLocation==="pre-ask"}`
//   - the control-protocol client's `emitPermissionDenied(e,t,r,n)`,
//     which enqueues the same object plus `uuid` and `session_id`
//
// and the published schema (`NpH`):
//
//	{type:"system", subtype:"permission_denied",
//	 tool_name: string, tool_use_id: string,
//	 agent_id?: string,          // "Subagent ID when the denied tool call
//	                             //  originated inside a subagent"
//	 decision_reason_type?: string,
//	 decision_reason?: string,   // "Human-readable reason from the
//	                             //  deciding component"
//	 message: string,            // "The rejection message returned to the
//	                             //  model in the tool_result"
//	 uuid, session_id}
//
// `decision_reason_type` is the `PermissionDecisionReason` discriminator.
// The full union in 2.1.237 is
// `["rule","mode","subcommandResults","permissionPromptTool","hook",
// "asyncAgent","sandboxOverride","workingDir","safetyCheck","classifier",
// "other"]`, and it is an OPEN SET — an unrecognised value composes the
// generic sentence rather than being dropped.
//
// The `Czs` gate is the reason AO sees this at all AND the reason it is
// narrow: only a PRE-ASK decision emits. A denial the user makes in AO's
// own approval card is a post-ask decision and already has a row.
//
// **This envelope is live-wire only.** Both persistence paths drop it —
// the SDK message→transcript converter answers
// `if(e.subtype==="permission_denied")return{type:"ignored"}` and the
// REPL's append loop does `if(a.type==="system"&&
// a.subtype==="permission_denied")continue`. So it is absent from
// `~/.claude/projects/**.jsonl` and cannot be recovered on resume,
// import, or fork: whatever AO persists at receive time is the only
// record that will ever exist.
//
// Workspace-boundary vs rule denial. `decision_reason_type:"workingDir"`
// is the boundary case, and it is a genuinely different remedy from a
// rule denial, which is why the copy separates them. The CLI raises it
// as `{type:"workingDir",reason:"Path is outside allowed working
// directories"}`, and the SUGGESTIONS it pairs with that reason on the
// interactive path are `{type:"addDirectories",directories:[dir],
// destination:"session"}` (write/create) or an `addRules` entry for
// `Read` on `<dir>/**` (read) — never a `Bash(...)` rule. A user who
// answers a boundary denial by adding a tool rule has fixed nothing.
// Note that `blocked_path` itself rides `control_request/can_use_tool`,
// NOT this envelope: on a denial the reason TYPE is the only boundary
// signal, so that is what the flag is derived from.
func parsePermissionDeniedEvent(
	threadID string,
	raw map[string]json.RawMessage,
	now time.Time,
	line []byte,
) ([]provider.ProviderEvent, error) {
	toolName := boundedClaudeFallbackField(
		readRawStringAny(raw, "tool_name", "toolName"), maxClaudePermissionToolNameRunes)
	toolUseID := boundedClaudeFallbackField(
		readRawStringAny(raw, "tool_use_id", "toolUseId"), maxClaudePermissionIDRunes)
	agentID := boundedClaudeFallbackField(
		readRawStringAny(raw, "agent_id", "agentId"), maxClaudePermissionIDRunes)
	reasonType := boundedClaudeFallbackField(
		readRawStringAny(raw, "decision_reason_type", "decisionReasonType"), maxClaudeFallbackLabelRunes)
	reason := stringsx.TruncateRunes(
		readRawStringAny(raw, "decision_reason", "decisionReason"), maxClaudePermissionReasonRunes, "...")

	message := stringsx.TruncateRunes(readRawStringAny(raw, "message"), maxClaudePermissionReasonRunes, "...")

	// The detail line prefers `decision_reason` (the deciding component's
	// own words) over `message` (the sentence handed to the MODEL, which
	// is written to steer it rather than to inform the user). The CLI's
	// own debug renderer picks the same order:
	// `v1(r,"decision_reason",500)??v1(r,"message",500)`.
	detail := stringsx.FirstNonEmpty(reason, message)
	boundary := isClaudeWorkspaceBoundaryDenial(reasonType)

	fields := map[string]any{
		"kind":               permissionDeniedNoticeKind,
		"toolName":           toolName,
		"toolUseId":          toolUseID,
		"decisionReasonType": reasonType,
		"decisionReason":     detail,
	}
	if agentID != "" {
		fields["agentId"] = agentID
	}
	if boundary {
		// Recorded only when TRUE, like persistedAsDefault on the consent
		// fallback: false would claim "this is a rule denial", which an
		// unknown reason type does not establish.
		fields["workspaceBoundary"] = true
	}
	meta, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("parse permission_denied: marshal meta: %w", err)
	}

	return []provider.ProviderEvent{{
		Kind:     provider.EventNotification,
		ThreadID: threadID,
		// Deterministic and namespaced: a re-delivered envelope upserts
		// the same row instead of minting a second notice, and the prefix
		// keeps it off the tool_call row, whose id IS the bare
		// tool_use_id. Empty tool_use_id falls back to triage's per-turn
		// notification counter.
		ItemID:    permissionDeniedItemID(toolUseID),
		Content:   claudePermissionDeniedSummary(toolName, reasonType, boundary),
		Meta:      meta,
		Timestamp: now,
		Raw:       line,
	}}, nil
}

// permissionDeniedItemID namespaces the notice row by the tool call it
// explains. Returns "" when the envelope carried no tool_use_id, which
// hands triage its counter-allocated id instead.
func permissionDeniedItemID(toolUseID string) string {
	if toolUseID == "" {
		return ""
	}
	return "permission-denied:" + toolUseID
}

// isClaudeWorkspaceBoundaryDenial reports whether the denial was a
// workspace-boundary refusal (the path is outside the session's allowed
// directories) rather than a rule / mode / classifier decision. The two
// have different remedies — see parsePermissionDeniedEvent.
func isClaudeWorkspaceBoundaryDenial(reasonType string) bool {
	return strings.EqualFold(strings.TrimSpace(reasonType), "workingDir")
}

// claudePermissionDeniedSummary composes the notice's one-line sentence.
// The wire has no display sentence of its own for this subtype (the CLI
// renders it only in its debug log), so the copy is ours; the deciding
// component's words go on the detail line instead.
func claudePermissionDeniedSummary(toolName, reasonType string, boundary bool) string {
	if toolName == "" {
		toolName = "A tool call"
	}
	if boundary {
		return toolName + " was denied — the path is outside this workspace's allowed directories"
	}
	return toolName + " was denied by " + claudeDenialDecider(reasonType)
}

// claudeDenialDecider names WHO refused, from the
// `PermissionDecisionReason` discriminator. Unknown values fall through
// to the generic phrase: the union is open, and a novel type must still
// produce a sentence.
func claudeDenialDecider(reasonType string) string {
	switch strings.TrimSpace(reasonType) {
	case "rule":
		return "a permission rule"
	case "mode":
		return "the current permission mode"
	case "classifier":
		return "the permission classifier"
	case "hook":
		return "a PreToolUse hook"
	case "safetyCheck":
		return "a safety check"
	case "subcommandResults":
		return "a safety check on one of its subcommands"
	case "sandboxOverride":
		return "the sandbox policy"
	case "permissionPromptTool":
		return "the permission-prompt tool"
	case "asyncAgent":
		return "the agent runtime — it needs interactive approval, which this session cannot offer"
	default:
		return "the permission system"
	}
}

// parsePermissionRetryEvent handles `system/permission_retry`.
//
// Wire shape (2.1.237). Producer:
//
//	function u$m(e){return{type:"system",subtype:"permission_retry",
//	 content:`Allowed ${e.join(", ")}`,commands:e,level:"info",
//	 isMeta:!1,timestamp:…,uuid:…}}
//
// and the schema (`hu1`): `{type, subtype, content, commands: string[]
// ("Display names of the commands that were allowed."), uuid,
// session_id}`, described as "@internal Emitted when tool execution
// retries after a permission-mode change allowed previously-denied
// commands."
//
// Two things it does NOT carry, both worth stating because they are the
// natural guesses: there is **no tool_use_id** and **no attempt count**.
// The retry is per-COMMAND-NAME, not per tool call, so this notice
// cannot be attached to a row the way permission_denied can, and it
// stays a plain timeline notice.
//
// Its only producer in 2.1.237 is the REPL's "retry denials" dialog
// (`onRetryDenials`), which appends the message to the local transcript
// — so a headless stream-json session is unlikely to ever see it. It is
// parsed anyway because it is cheap, wire-typed, and the alternative is
// a silent drop if a future build routes it through the SDK path.
func parsePermissionRetryEvent(
	threadID string,
	raw map[string]json.RawMessage,
	now time.Time,
	line []byte,
) ([]provider.ProviderEvent, error) {
	commands := normalizePermissionRetryCommands(raw["commands"])
	summary := stringsx.TruncateRunes(strings.TrimSpace(readRawString(raw["content"])), maxClaudePermissionReasonRunes, "...")
	if summary == "" {
		if len(commands) == 0 {
			summary = "Retrying — a permission-mode change allowed previously-denied commands"
		} else {
			summary = "Retrying — allowed " + strings.Join(commands, ", ")
		}
	}
	fields := map[string]any{
		"kind": permissionRetryNoticeKind,
	}
	if len(commands) > 0 {
		fields["commands"] = commands
	}
	meta, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("parse permission_retry: marshal meta: %w", err)
	}
	return []provider.ProviderEvent{{
		Kind:      provider.EventNotification,
		ThreadID:  threadID,
		Content:   summary,
		Meta:      meta,
		Timestamp: now,
		Raw:       line,
	}}, nil
}

// normalizePermissionRetryCommands trims, bounds and caps the display
// names. A malformed array yields nil — the notice still renders from
// `content`.
func normalizePermissionRetryCommands(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var names []string
	if json.Unmarshal(raw, &names) != nil {
		return nil
	}
	out := make([]string, 0, min(len(names), maxClaudePermissionCommands))
	for _, name := range names {
		if len(out) >= maxClaudePermissionCommands {
			break
		}
		name = boundedClaudeFallbackField(name, maxClaudePermissionCommandRunes)
		if name == "" {
			continue
		}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func apiRetryPayload(raw map[string]json.RawMessage) json.RawMessage {
	if len(raw["data"]) > 0 {
		return raw["data"]
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	return encoded
}

// parseTaskStartedEvent handles `system/task_started`: the CLI's statement
// that a tool call has become a TASK, which is what makes the task_id ↔
// tool_use_id mapping available. Fires for EVERY Bash and Task, not just
// backgrounded ones.
//
// A sibling of parseTaskLifecycleEvent / parseTaskNotificationEvent rather
// than an inline case, because it is the only member of the family that
// carries real logic — the async-agent RESUME rebind (claude-wire.md §E6)
// and the background-carrier marking that follows from it.
func (p *Parser) parseTaskStartedEvent(
	threadID string,
	raw map[string]json.RawMessage,
	now time.Time,
) ([]provider.ProviderEvent, error) {
	taskID := readRawString(raw["task_id"])
	if taskID == "" {
		return nil, nil
	}
	taskType := readRawString(raw["task_type"])
	toolUseID := stringsx.FirstNonEmpty(readRawString(raw["tool_use_id"]), readRawString(raw["toolUseId"]))
	if toolUseID == "" {
		// Two shapes name no tool_use: a parked agent's wake
		// (claude-wire.md §E6b), for a task already bound, and a typed
		// forked command's own task (§E9), whose launch the session
		// mirror names later. A wake's prompt is the `<task-notification>`
		// that woke it, so a wake whose binding is gone is not taken for
		// the fork.
		if taskType != "local_agent" {
			return nil, nil
		}
		if p.taskToolUseRef(taskID).ToolUseID == "" && len(ExtractAllTaskNotificationFields(readRawString(raw["prompt"]))) == 0 {
			p.noteCommandForkTask(taskID)
			return nil, nil
		}
		return p.parseTaskWakeEvent(threadID, taskID, raw, now), nil
	}

	// Resume-rebind detection (local_agent only). Claude's harness
	// lets the model resume an idle async agent via a follow-up
	// tool call (observed: SendMessage, `input.to: <agentId>`). On
	// resume the CLI re-fires task_started with the SAME task_id
	// but a DIFFERENT tool_use_id — the resuming tool's own call —
	// carrying the ORIGINAL agent's description/subagent_type. See
	// claude-wire.md §E6 and local_agent_async_resume.ndjson
	// (captured from AO thread 9941d40f, 2026-07-02).
	//
	// Three detection paths, all scoped to task_type=="local_agent"
	// (Bash's "local_bash" task_type never rebinds like this):
	//  1. The call was not observed yet. Only the session mirror
	//     delivers a call after its task_started (a typed fork's calls,
	//     §E9): a launch inside the fork, or a resume the fork sends.
	//     The classification and its meta wait for the mirror to project
	//     the call (observeProjectedToolCalls), so they follow the call's
	//     row as on stdout: triage keeps only a row's task correlation
	//     ahead of the row itself.
	//  2. In-memory: taskID is already bound to a DIFFERENT
	//     tool_use_id than this envelope carries.
	//  3. No binding, and toolUseID was observed as a call that starts
	//     no agent (isTaskResumeTool): an earlier process launched the
	//     agent and the model resumed it from its transcript
	//     (SendMessage to a dead agent replies "resumed from
	//     transcript", thread 9941d40f). A fresh launch cannot reach
	//     this: its call is an Agent, Task or Skill, and local_agent
	//     tasks die with their CLI process, so no pre-restart agent
	//     re-announces itself on the new one.
	var resumesToolUseID string
	var isResume, reannounced, unclassified bool
	if taskType == "local_agent" {
		existingRef := p.taskToolUseRef(taskID)
		switch {
		case existingRef.ToolUseID == toolUseID:
			// The task is already bound to this tool_use: no new
			// binding, so nothing here names a transcript root. The
			// bound call may be a carrier. With a `<task-notification>`
			// prompt this is a wake: 2.1.280 names the bound tool_use
			// where earlier CLIs named none (claude-wire.md §E6b).
			reannounced = true
		case p.toolUseName(toolUseID) == "":
			resumesToolUseID = existingRef.ToolUseID
			unclassified = true
		case existingRef.ToolUseID != "":
			resumesToolUseID = existingRef.ToolUseID
			isResume = true
		case p.isTaskResumeTool(toolUseID):
			isResume = true
		}
	}

	start := agentTaskStart{
		taskID:       taskID,
		resumes:      resumesToolUseID,
		description:  readRawString(raw["description"]),
		subagentType: stringsx.FirstNonEmpty(readRawString(raw["subagent_type"]), readRawString(raw["subagentType"])),
		prompt:       readRawString(raw["prompt"]),
	}
	p.rememberTaskToolUse(taskID, toolUseID)
	if taskType == "local_agent" {
		switch {
		case unclassified:
			p.unclassifiedTaskCalls.set(toolUseID, start)
		case !isResume && !reannounced:
			// Write-once: the FIRST tool_use a local_agent task binds to
			// is the agent's transcript root, and a resume rebind must
			// never move it.
			p.rememberTaskTranscriptRoot(taskID, toolUseID)
		}
		if !isResume {
			p.noteMirrorTaskScope(taskID, toolUseID, true)
		}
	} else if ownedBackgroundTaskStarted(raw) {
		p.rememberOwnedBackgroundTask(taskID, toolUseID)
	}
	taskRef := p.taskToolUseRef(taskID)

	// Liveness marking for background signal (5) — parse_user.go. Every
	// local_agent task_started marks its tool_use live, awaited launches
	// included: awaited agents resolve their terminal task_updated
	// BEFORE their real tool_result arrives, so the flag is already
	// cleared by the time an awaited result lands. An ack (async launch
	// or resume) is the only local_agent tool_result that can arrive
	// while the flag is still set. Bash's local_bash tasks stay out —
	// a foreground Bash result's ordering against its terminal is not
	// part of the verified contract.
	if taskType == "local_agent" {
		p.markLiveAgentTask(toolUseID)
	}

	// Re-emit an EventToolStart carrying task_id so triage can
	// persist the task_id ↔ tool_use_id mapping into items.meta.
	// On reconnect with a fresh in-memory parser, a later
	// task_updated carries only task_id; persisted meta lets triage
	// correlate back to the original tool_use item. The event is
	// minimal (no toolName/input) — triage merges task_id into the
	// existing item meta without clobbering the launch summary.
	metaFields := map[string]any{
		"task_id": taskID,
	}
	if taskType != "" {
		metaFields["task_type"] = taskType
	}
	if taskRef.ParentToolUseID != "" {
		metaFields["parent_tool_use_id"] = taskRef.ParentToolUseID
	}
	var events []provider.ProviderEvent
	var prompt *provider.ProviderEvent
	if isResume {
		var resumeFields map[string]any
		resumeFields, prompt, events = p.beginTaskResume(threadID, toolUseID, resumesToolUseID, start, now)
		maps.Copy(metaFields, resumeFields)
	}
	meta, _ := json.Marshal(metaFields)
	events = append(events, provider.ProviderEvent{
		Kind:            provider.EventToolStart,
		ThreadID:        threadID,
		ItemID:          toolUseID,
		Meta:            meta,
		ParentToolUseID: taskRef.ParentToolUseID,
		Timestamp:       now,
	})
	if prompt != nil {
		events = append(events, *prompt)
	}
	if reannounced && len(ExtractAllTaskNotificationFields(start.prompt)) > 0 {
		events = append(events, p.parseTaskWakeEvent(threadID, taskID, raw, now)...)
	}
	if taskType == "local_agent" {
		events = append(events, p.takePendingRunEffort(threadID, taskID, toolUseID, now)...)
	}
	return events, nil
}

// beginTaskResume records a §E6 resume of start.taskID onto carrier: the
// resuming call's own tool_use, which the task now runs under. It returns
// the meta fields that tie the carrier to the agent it resumes, the row
// for the message that resumed it, and any events from closing the
// agent's earlier mirror projection.
//
// The carrier is routed through the SAME is_background mechanism
// run_in_background launches use (markBackground/isBackground), with the
// wire-backed origin: unlike an input flag, which the result must
// confirm, the rebind IS the wire saying the task runs under this id, so
// the ack classifies on it alone. The ack's EventToolComplete then
// carries is_background:true, and triage's keep-running flip
// (tool_lifecycle.go) makes it the resumed round's background carrier:
// the row that keeps CountLiveRunningBackgroundToolCalls above zero (reaper
// protection) while the resumed agent runs quiet. The ack always follows
// this rebind: on stdout by wire order, and in the session mirror because
// the call's result is written when it returns (claude-wire.md §E6).
func (p *Parser) beginTaskResume(threadID, carrier, resumesToolUseID string, start agentTaskStart, now time.Time) (map[string]any, *provider.ProviderEvent, []provider.ProviderEvent) {
	p.markBackground(carrier, backgroundFromTaskStarted)
	// transcript_root_id names the row the resumed agent's rows are
	// STILL parented to. The lifecycle rebinds onto the carrier but the
	// conversation tree does not move (claude-wire.md §E6), so triage
	// stamps this on the carrier and treats the root as the only
	// transcript scope. Unknown when neither this parser nor the
	// thread's history saw the launch; triage then falls back to the
	// persisted items.meta.task_id.
	root := p.resolveTaskTranscriptRoot(start.taskID)
	if resumesToolUseID == "" {
		resumesToolUseID = root
	}
	closed := p.resumeMirrorTask(threadID, start.taskID, root)

	// resumes_tool_use_id + description + subagent_type tie the carrier
	// back to the agent it's resuming — triage's keep-running flip uses
	// them to rewrite the carrier's Summary to the agent-centric form
	// ("Agent: <description>") instead of "SendMessage: …", and the
	// frontend renders the carrier row with the ORIGINAL agent's
	// identity (type + description) instead of the resuming tool's raw
	// input. description and subagent_type come straight off the wire
	// envelope, so both survive when the launch is unknown. Only stamped
	// on a resume so a normal launch's meta-update never gains unrelated
	// identity fields.
	fields := map[string]any{}
	if resumesToolUseID != "" && resumesToolUseID != carrier {
		fields["resumes_tool_use_id"] = resumesToolUseID
	}
	if start.description != "" {
		fields["description"] = start.description
	}
	if start.subagentType != "" {
		fields["subagent_type"] = start.subagentType
	}
	if root != "" && root != carrier {
		fields["transcript_root_id"] = root
	}
	// The resumed round runs at its launch's named effort, else at the
	// effort resumeInheritedEffort can prove (claude-wire.md §Agent effort).
	if effort, alternatives := p.resumeInheritedEffort(p.toolUseParent(carrier), root); effort != "" {
		fields[inheritedEffortMetaKey] = effort
		if len(alternatives) > 0 {
			fields[inheritedEffortAlternativesMetaKey] = alternatives
		}
	}
	return fields, resumePromptEvent(threadID, carrier, root, start.prompt, now), closed
}

// parseTaskWakeEvent handles a parked async agent being WOKEN
// (claude-wire.md §E6b). An async agent that stops while one of its owned
// background shells is still running goes idle — its stop reports
// `task_updated{completed}` + `task_notification` exactly like a final
// stop — and when the shell reports, the CLI resumes the agent from its
// transcript with the shell's `<task-notification>` as the prompt. That
// resume is a `task_started` with the SAME task_id, `task_type:
// "local_agent"` and either NO tool_use_id (2.1.261) or the one the task
// is bound to (2.1.280): unlike a §E6 SendMessage resume, nothing
// rebinds, the lifecycle stays on the tool_use the task is bound to, and
// every sidechain row of the woken round keeps naming the transcript
// root.
//
// This envelope is the only record of what woke the agent and the only
// wire signal that it is live again, so it becomes ONE EventUserText: a
// user-role row under the transcript root, the way the §E6 resume message
// does, whose arrival tells triage to drop (not settle) the completed
// terminal it stashed at the stop. Dropping the envelope here — the
// pre-2026-09-08 behavior — left the launch settled at its first stop,
// with every later round's rows, bells and counters landing under a card
// the reader had been told was done.
//
// Row content is the notification's `<summary>` (the CLI wraps the block
// in a "[SYSTEM NOTIFICATION - NOT USER INPUT]" preamble on the sidechain;
// the summary is the line a reader wants), falling back to the raw prompt.
// A coalesced wake carrying several blocks lists every summary. Identity
// is the waking shell's tool_use_id (else its task_id): one terminal wakes
// the agent once, so a re-delivered envelope is a no-op. An unknown
// task_id (this parser never saw the binding) produces nothing: there is
// no row to place the wake under, and the round's terminal still resolves
// through items.meta.task_id in triage.
func (p *Parser) parseTaskWakeEvent(threadID, taskID string, raw map[string]json.RawMessage, now time.Time) []provider.ProviderEvent {
	bound := p.taskToolUseRef(taskID)
	if bound.ToolUseID == "" {
		return nil
	}
	// The wake re-arms the agent's liveness exactly as a launch or a
	// rebind does; the woken round's terminal clears it again.
	p.markLiveAgentTask(bound.ToolUseID)

	prompt := readRawString(raw["prompt"])
	content := strings.TrimSpace(prompt)
	shellRef := ""
	fields := map[string]any{
		"wire_only":                        true,
		provider.MetaSubagentWakePromptKey: true,
		"task_id":                          taskID,
	}
	if blocks := ExtractAllTaskNotificationFields(prompt); len(blocks) > 0 {
		first := blocks[0]
		shellRef = stringsx.FirstNonEmpty(first.ToolUseID, first.TaskID)
		if first.TaskID != "" {
			fields[provider.MetaWakeTaskIDKey] = first.TaskID
		}
		if first.ToolUseID != "" {
			fields[provider.MetaWakeToolUseIDKey] = first.ToolUseID
		}
		if first.Status != "" {
			fields[provider.MetaWakeStatusKey] = first.Status
		}
		summaries := make([]string, 0, len(blocks))
		for _, block := range blocks {
			if summary := strings.TrimSpace(block.Summary); summary != "" {
				summaries = append(summaries, summary)
			}
		}
		if len(summaries) > 0 {
			content = strings.Join(summaries, "\n")
		}
	}
	if shellRef == "" {
		shellRef = taskID + ":" + strconv.FormatInt(now.UnixMilli(), 10)
	}
	if root := p.taskTranscriptRoot(taskID); root != "" && root != bound.ToolUseID {
		fields[provider.MetaTranscriptRootIDKey] = root
	}
	meta, err := json.Marshal(fields)
	if err != nil {
		log.Printf("claude: encode wake prompt meta for %s: %v", taskID, err)
		return nil
	}
	return []provider.ProviderEvent{{
		Kind:            provider.EventUserText,
		ThreadID:        threadID,
		ItemID:          provider.SubagentWakePromptItemID(shellRef),
		Role:            "user",
		Content:         content,
		ContentPresent:  true,
		Meta:            meta,
		ParentToolUseID: bound.ToolUseID,
		Timestamp:       now,
	}}
}

// ownedBackgroundTaskStarted reports whether a task_started starts a
// background task a subagent owns: `owned_by_subagent`, and not stated to
// run in the foreground (older CLIs omit `is_backgrounded`).
func ownedBackgroundTaskStarted(raw map[string]json.RawMessage) bool {
	var owned bool
	if json.Unmarshal(raw["owned_by_subagent"], &owned) != nil || !owned {
		return false
	}
	backgrounded := true
	if value, ok := raw["is_backgrounded"]; ok {
		if json.Unmarshal(value, &backgrounded) != nil {
			backgrounded = true
		}
	}
	return backgrounded
}

// resumePromptEvent builds the row that says WHAT the model asked a
// resumed agent to do. The rebind `task_started` is the one envelope
// carrying it (`prompt` == the resuming tool's `message` text), and no
// later envelope repeats it — without this row the resumed round opens
// with the agent's answer and no question.
//
// The identity is the CARRIER's scope, so the round-2 prompt cannot
// collide with the round-1 opening prompt (which is the ORIGINAL
// launch's scope) and a re-delivered rebind is a no-op. The PARENT is
// the transcript root, carried on the meta because the parser is the
// one reader that knows it without a lookup: the rows of the round this
// prompt opens live under the root too. The envelope's
// `ParentToolUseID` stays the carrier, which is what the event means;
// triage resolves the placement. An empty prompt produces no row.
func resumePromptEvent(threadID, carrierToolUseID, transcriptRootID, prompt string, now time.Time) *provider.ProviderEvent {
	return provider.NewSubagentResumePromptEvent(threadID, "", carrierToolUseID, transcriptRootID, prompt, now)
}

// parseTaskProgressEvent handles `system/task_progress`: the CLI's
// per-round live-progress tick for a running `local_agent` task (never
// a forked skill — §E9 forks have no task at all). It is the one wire
// source of a running agent's tool count, token spend, elapsed time and
// current activity line, which is what a compact agent card renders
// while the agent works.
//
// Wire (2.1.237, captured 2026-08-22): `task_id`, optional
// `tool_use_id`, `description` (the agent's CURRENT activity, NOT the
// launch description), optional `subagent_type`, `usage{total_tokens,
// tool_uses, duration_ms}`, optional `last_tool_name`, optional
// `summary`. See claude-wire.md §`system/task_progress` and
// task_progress_20260822.ndjson.
//
// The tick is live UI state, never a timeline row: triage holds the
// latest per launch in memory and persists only the final numbers at
// the launch's terminal. A tick whose launch tool_use cannot be
// resolved (a parser that reconnected mid-agent and has no binding,
// with no inline echo) is DROPPED with a log line rather than emitted
// with an empty ItemID — triage routes progress by launch row id and an
// unattributable tick has nothing to update.
func (p *Parser) parseTaskProgressEvent(threadID string, raw map[string]json.RawMessage, now time.Time) ([]provider.ProviderEvent, error) {
	taskID := readRawString(raw["task_id"])
	if taskID == "" {
		return nil, nil
	}
	envelopeToolUseID := stringsx.FirstNonEmpty(readRawString(raw["tool_use_id"]), readRawString(raw["toolUseId"]))
	// Reconnect re-seed, same as task_started and the §E5 async ack: an
	// envelope carrying BOTH ids re-establishes a binding a restarted
	// parser lost, so the later terminal still resolves to this launch.
	// The CLI's own echo tracks its current binding (a resume rebinds
	// task_id onto the resuming tool_use and the echoes follow), so
	// re-remembering can never fight the rebind.
	if envelopeToolUseID != "" {
		p.rememberTaskToolUse(taskID, envelopeToolUseID)
	}
	taskRef := p.taskToolUseRef(taskID)
	toolUseID := stringsx.FirstNonEmpty(envelopeToolUseID, taskRef.ToolUseID)
	if toolUseID == "" {
		log.Printf("claude: task_progress for task %s has no resolvable tool_use_id; dropping tick", taskID)
		return nil, nil
	}
	parentToolUseID := stringsx.FirstNonEmpty(taskRef.ParentToolUseID, p.toolUseParent(toolUseID))

	progress, _ := readTaskUsage(raw["usage"])
	progress.TaskID = taskID
	progress.Activity = readRawString(raw["description"])
	progress.LastToolName = stringsx.FirstNonEmpty(readRawString(raw["last_tool_name"]), readRawString(raw["lastToolName"]))
	progress.AgentType = stringsx.FirstNonEmpty(readRawString(raw["subagent_type"]), readRawString(raw["subagentType"]))
	progress.Summary = readRawString(raw["summary"])

	meta, err := json.Marshal(progress)
	if err != nil {
		return nil, fmt.Errorf("parse task_progress: marshal meta: %w", err)
	}
	return []provider.ProviderEvent{{
		Kind:            provider.EventSubagentProgress,
		ThreadID:        threadID,
		ItemID:          toolUseID,
		Meta:            meta,
		ParentToolUseID: parentToolUseID,
		Timestamp:       now,
	}}, nil
}

// parseBackgroundTasksChangedEvent handles
// `system/background_tasks_changed`, the CLI's signal that the set of
// live background tasks moved (a start, a completion, a kill, a
// foreground task being backgrounded). AO keeps no copy of the set: the
// store's rows answer which tasks are live, so the event carries no
// payload and its consumers re-read. Whatever the `tasks` value holds,
// the envelope still says the set moved.
func (p *Parser) parseBackgroundTasksChangedEvent(threadID string, now time.Time) []provider.ProviderEvent {
	return []provider.ProviderEvent{{
		Kind:      provider.EventBackgroundTasksChanged,
		ThreadID:  threadID,
		Timestamp: now,
	}}
}

// parseTaskLifecycleEvent handles `system/task_updated`. A terminal
// `patch.status` (`completed`, `failed`, `killed`) emits
// `EventBackgroundTaskTerminal` for the backgrounded task — the
// authoritative basic-terminal signal for the task lifecycle. A later
// TaskOutput enrichment for the same task idempotently upserts through
// triage with richer payload. Non-terminal `patch.status` values
// (`pending`, `running`) are no-ops UNLESS the patch carries
// `is_backgrounded:true` — that shape routes to
// parseTaskBackgroundedPatch and emits `EventSubagentBackgrounded`.
// Dedup is triage's job.
// See docs/references/claude-wire.md §task_updated and
// docs/architecture/turn-lifecycle.md §Task lifecycle.
func (p *Parser) parseTaskLifecycleEvent(threadID string, raw map[string]json.RawMessage, now time.Time) ([]provider.ProviderEvent, error) {
	taskID := readRawString(raw["task_id"])
	if taskID == "" {
		return nil, nil
	}

	var patch map[string]json.RawMessage
	if json.Unmarshal(raw["patch"], &patch) != nil {
		return nil, nil
	}
	status := NormalizeTaskTerminalStatus(stringsx.FirstNonEmpty(
		readRawString(patch["status"]),
		readRawString(raw["status"]),
	))
	if status == "" {
		// Non-terminal patch. The one shape that carries meaning is
		// `is_backgrounded:true` — the CLI's reply to Ctrl+B / AO's
		// `background_tasks` control_request, and the ONLY typed
		// statement that a FOREGROUND agent moved to the background.
		// Everything else (a `running` progress patch) stays a no-op.
		//
		// Deliberately does NOT clear the liveness flag: signal (5) in
		// parse_user.go must stay armed so the §E5 async ack that
		// follows this patch classifies as an ack rather than the
		// agent's real result. Only the TERMINAL below disarms it —
		// pinned by TestAppendToolResultBlock_NonTerminalUpdateKeepsLiveAgentTask.
		return p.parseTaskBackgroundedPatch(threadID, taskID, raw, patch, now)
	}

	// An empty tool_use_id here means the in-memory map is empty (fresh
	// adapter session after reconnect) AND the event did not echo the
	// id inline. Emit a terminal keyed only by task_id so triage can
	// look the row up via items.meta.task_id. If triage finds no match
	// the event is dropped there.
	taskRef := p.taskToolUseRef(taskID)
	toolUseID := stringsx.FirstNonEmpty(taskRef.ToolUseID, readRawString(raw["tool_use_id"]), readRawString(raw["toolUseId"]))
	parentToolUseID := stringsx.FirstNonEmpty(taskRef.ParentToolUseID, readRawString(raw["parent_tool_use_id"]), readRawString(raw["parentToolUseId"]))

	// Terminal resolves the task: release the liveness flag so a
	// LATER tool_result for this tool_use (an awaited agent's real
	// result, which always follows its terminal) completes the row in
	// place instead of reading as a background ack.
	p.clearLiveAgentTask(toolUseID)
	p.releaseOwnedBackgroundTask(taskID)
	// Sidechain rows stay parented to the transcript root, not a resume's
	// carrier tool_use.
	p.releaseSubagentRecoveredBlocks(stringsx.FirstNonEmpty(p.taskTranscriptRoot(taskID), toolUseID))
	// A killed agent never wakes and gets no task_notification (§E6b),
	// so its mirror projection closes here, parked or not.
	var events []provider.ProviderEvent
	if status == "killed" {
		events = p.finishMirroredTask(threadID, taskID, true)
	}

	metaFields := map[string]any{
		"task_id": taskID,
		"status":  status,
		"source":  "task_updated",
	}
	if toolUseID != "" {
		metaFields["tool_use_id"] = toolUseID
	}
	if parentToolUseID != "" {
		metaFields["parent_tool_use_id"] = parentToolUseID
	}
	if status != "completed" {
		metaFields["is_error"] = true
	}
	if endTime, ok := readIntAtAnyKey(raw["patch"], "end_time", "endTime"); ok {
		metaFields["end_time"] = endTime
	}
	meta, _ := json.Marshal(metaFields)

	return append(events, provider.ProviderEvent{
		Kind:            provider.EventBackgroundTaskTerminal,
		ThreadID:        threadID,
		ItemID:          toolUseID,
		Content:         stringsx.FirstNonEmpty(readRawString(patch["description"]), readRawString(raw["summary"])),
		Meta:            meta,
		ParentToolUseID: parentToolUseID,
		Timestamp:       now,
	}), nil
}

// parseTaskBackgroundedPatch emits `EventSubagentBackgrounded` for a
// non-terminal `system/task_updated` whose patch carries
// `is_backgrounded: true` — a FOREGROUND task that was just moved to
// the background mid-flight (claude-wire.md §control_request
// `background_tasks`; captured 2026-08-22 in
// background_tasks_control_20260822.ndjson).
//
// It is the earliest typed statement that ordinary sidechain forwarding
// stopped here. The parser uses it to bind later transcript_mirror rows to
// this launch.
//
// An agent launched async (§E5) was never in the foreground and never
// produces this patch. A patch we cannot attribute to a launch tool_use
// is dropped with a log line — the event's whole payload is the launch
// it belongs to.
func (p *Parser) parseTaskBackgroundedPatch(
	threadID, taskID string,
	raw map[string]json.RawMessage,
	patch map[string]json.RawMessage,
	now time.Time,
) ([]provider.ProviderEvent, error) {
	var backgrounded bool
	if rawFlag, ok := patch["is_backgrounded"]; ok {
		if err := json.Unmarshal(rawFlag, &backgrounded); err != nil {
			backgrounded = false
		}
	}
	if !backgrounded {
		if rawFlag, ok := patch["isBackgrounded"]; ok {
			if err := json.Unmarshal(rawFlag, &backgrounded); err != nil {
				backgrounded = false
			}
		}
	}
	if !backgrounded {
		return nil, nil
	}

	taskRef := p.taskToolUseRef(taskID)
	toolUseID := stringsx.FirstNonEmpty(taskRef.ToolUseID, readRawString(raw["tool_use_id"]), readRawString(raw["toolUseId"]))
	if toolUseID == "" {
		log.Printf("claude: task_updated is_backgrounded for task %s has no resolvable tool_use_id; dropping", taskID)
		return nil, nil
	}
	parentToolUseID := stringsx.FirstNonEmpty(taskRef.ParentToolUseID, readRawString(raw["parent_tool_use_id"]), readRawString(raw["parentToolUseId"]))
	p.noteMirrorTaskScope(taskID, toolUseID, false)

	meta, err := json.Marshal(provider.SubagentBackgroundedMeta{TaskID: taskID})
	if err != nil {
		return nil, fmt.Errorf("parse task_updated is_backgrounded: marshal meta: %w", err)
	}
	return []provider.ProviderEvent{{
		Kind:            provider.EventSubagentBackgrounded,
		ThreadID:        threadID,
		ItemID:          toolUseID,
		Meta:            meta,
		ParentToolUseID: parentToolUseID,
		Timestamp:       now,
	}}, nil
}

// readTaskUsage decodes the `usage{total_tokens, tool_uses, duration_ms}`
// object both `system/task_progress` and a completing
// `system/task_notification` carry into the shared
// provider.SubagentProgressMeta counter shape. ok=false when the key is
// absent or holds no readable counter at all, which is what keeps a
// notification WITHOUT usage (every `local_bash` bookend) from stamping
// a zeroed meta over real numbers.
func readTaskUsage(usage json.RawMessage) (provider.SubagentProgressMeta, bool) {
	var counters provider.SubagentProgressMeta
	var any bool
	if toolUses, ok := readIntAtAnyKey(usage, "tool_uses", "toolUses"); ok {
		counters.ToolUses, any = toolUses, true
	}
	if totalTokens, ok := readIntAtAnyKey(usage, "total_tokens", "totalTokens"); ok {
		counters.TotalTokens, any = int64(totalTokens), true
	}
	if durationMs, ok := readIntAtAnyKey(usage, "duration_ms", "durationMs"); ok {
		counters.DurationMs, any = int64(durationMs), true
	}
	return counters, any
}

// parseTaskNotificationEvent surfaces Claude's non-lifecycle
// `system/task_notification` attention signal. This event must never be
// interpreted as task completion; triage persists it as a lightweight
// notification row and, for a command, reads the referenced output_file
// into SQLite for later expansion on an already-terminal sibling row.
func (p *Parser) parseTaskNotificationEvent(threadID string, raw map[string]json.RawMessage, now time.Time) ([]provider.ProviderEvent, error) {
	taskID := readRawString(raw["task_id"])
	if taskID == "" {
		return nil, nil
	}
	fields := backgroundTaskNotificationFields{
		TaskID:          taskID,
		ToolUseID:       stringsx.FirstNonEmpty(readRawString(raw["tool_use_id"]), readRawString(raw["toolUseId"])),
		ParentToolUseID: stringsx.FirstNonEmpty(readRawString(raw["parent_tool_use_id"]), readRawString(raw["parentToolUseId"])),
		Status:          strings.TrimSpace(stringsx.FirstNonEmpty(readRawString(raw["status"]), readRawString(raw["patch"]))),
		OutputFile:      stringsx.FirstNonEmpty(readRawString(raw["output_file"]), readRawString(raw["outputFile"])),
		Summary:         readRawString(raw["summary"]),
		UUID:            readRawString(raw["uuid"]),
	}
	fields.Usage, fields.UsageSet = readTaskUsage(raw["usage"])
	// A forked Skill's run ends with this notification alone, no
	// task_updated (claude-wire.md §E9), so a terminal status releases the
	// liveness flag as the task_updated terminal does: a depth-2 fork's
	// result carries no tool_use_result and would otherwise read as an ack.
	if terminal := NormalizeTaskTerminalStatus(fields.Status); terminal != "" {
		p.clearLiveAgentTask(stringsx.FirstNonEmpty(fields.ToolUseID, p.taskToolUseRef(taskID).ToolUseID))
		p.noteMirroredForkTerminal(taskID, terminal)
	}
	events := p.finishMirroredTask(threadID, taskID, false)
	return append(events, p.buildBackgroundTaskNotificationEvent(threadID, fields, now)), nil
}

// backgroundTaskNotificationFields is the shared input shape both the
// structured `system/task_notification` path and the synthetic
// `<task-notification>` XML path in `parseUserReplay` use to build an
// EventBackgroundTaskNotification. Keeping a single builder eliminates
// drift between the two paths.
//
// ParentToolUseID is the wire-provided hint; an empty value falls back
// to the parser's task_id ↔ tool_use_id map. The synthetic XML path
// always passes "" because the wrapper doesn't expose it; the
// structured path defensively reads `parent_tool_use_id` /
// `parentToolUseId` from the envelope.
//
// UUID is the envelope's own top-level `uuid`. It is what makes a
// notification EVENT identifiable rather than just its task: a
// persistent Monitor (claude-wire.md §E7) fires one
// `system/task_notification` per output event, all sharing one
// `task_id`, and the model sees each as a distinct message. Triage
// keys the notification row on it so those events stop overwriting
// one another while a replay of the same envelope stays idempotent.
// An older CLI that omits it leaves this empty and triage falls back
// to the legacy task-only row id.
type backgroundTaskNotificationFields struct {
	TaskID          string
	ToolUseID       string
	ParentToolUseID string
	Status          string
	OutputFile      string
	Summary         string
	UUID            string
	// Usage carries the agent's AUTHORITATIVE final counters when the
	// notification is a `local_agent` completion: `system/task_notification`
	// is the one envelope that reports `usage{total_tokens, tool_uses,
	// duration_ms}` for the whole agent run (captured 2.1.237,
	// 2026-08-22). It rides the event meta under `"usage"` as a
	// provider.SubagentProgressMeta so triage can fold it onto the launch
	// row's persisted final progress without depending on a live tick
	// having survived. UsageSet distinguishes "the envelope reported all
	// zeros" from "the envelope reported nothing". The synthetic
	// `<task-notification>` XML path sets it from the block's `<usage>`.
	Usage    provider.SubagentProgressMeta
	UsageSet bool
	// Consumed is true when the notification came from an isReplay user echo
	// carrying `<task-notification>` XML, proving the model already consumed
	// the notification inside the current turn (as opposed to the structured
	// `system/task_notification` frame emitted before the wake turn).
	Consumed bool
}

// buildBackgroundTaskNotificationEvent assembles the
// EventBackgroundTaskNotification. The parser's task_id ↔ tool_use_id
// map resolves the tool_use_id and parent_tool_use_id when the wire
// caller didn't carry them inline. Callers are responsible for
// guaranteeing a non-empty TaskID — without it triage can't route the
// event.
func (p *Parser) buildBackgroundTaskNotificationEvent(threadID string, fields backgroundTaskNotificationFields, now time.Time) provider.ProviderEvent {
	taskRef := p.taskToolUseRef(fields.TaskID)
	toolUseID := stringsx.FirstNonEmpty(fields.ToolUseID, taskRef.ToolUseID)
	parentToolUseID := stringsx.FirstNonEmpty(fields.ParentToolUseID, taskRef.ParentToolUseID)

	metaFields := map[string]any{
		"task_id": fields.TaskID,
		"source":  "task_notification",
	}
	if toolUseID != "" {
		metaFields["tool_use_id"] = toolUseID
	}
	if parentToolUseID != "" {
		metaFields["parent_tool_use_id"] = parentToolUseID
	}
	if fields.Status != "" {
		metaFields["status"] = fields.Status
	}
	if fields.OutputFile != "" {
		metaFields["output_file"] = fields.OutputFile
	}
	if uuid := boundedClaudeFallbackField(fields.UUID, maxTaskNotificationUUIDRunes); uuid != "" {
		metaFields["uuid"] = uuid
	}
	if fields.UsageSet {
		// Key and type are contract: triage decodes
		// `Usage provider.SubagentProgressMeta \`json:"usage"\`` off this
		// meta to persist the agent's final numbers on its launch row.
		metaFields["usage"] = fields.Usage
	}
	if fields.Consumed {
		metaFields["consumed"] = true
	}
	meta, _ := json.Marshal(metaFields)

	return provider.ProviderEvent{
		Kind:            provider.EventBackgroundTaskNotification,
		ThreadID:        threadID,
		ItemID:          toolUseID,
		Content:         fields.Summary,
		Meta:            meta,
		ParentToolUseID: parentToolUseID,
		Timestamp:       now,
	}
}

// NormalizeTaskTerminalStatus maps a raw task status to the canonical
// terminal value (completed / killed / failed) or "" when the status is
// non-terminal or absent. Exported so the claude-tui provider can gate
// its reconstructed task_updated synthesis on exactly what this parser
// will accept as a terminal: a statusless `<task-notification>` (a stall
// progress ping) normalises to "" and must not synthesise a completion.
func NormalizeTaskTerminalStatus(status string) string {
	switch status {
	case "completed":
		return "completed"
	case "killed":
		// Preserve `killed` distinctly so triage can render a gray "Stopped"
		// badge instead of the generic red "Failed" bucket. The CLI emits
		// this on the follow-up task_updated that fires after a successful
		// stop_task control_request.
		return "killed"
	case "failed", "error", "errored", "interrupted", "stopped":
		return "failed"
	default:
		return ""
	}
}

// buildClaudeAPIRetryMeta normalizes a `system.api_retry` OR
// `system.api_error` payload into the shared {attempt, max_retries,
// error} EventAPIRetry meta shape. The two are wire twins for the same
// retryable failure (2.1.237) and disagree on every counter's spelling,
// so each counter accepts the whole alias set.
//
// Claude has also emitted both a nested `data` object and top-level retry
// fields across versions. The SDK's nested `data.error` is an object
// whose `.message` field carries the human-readable copy (`api_error`
// adds `.formatted`, the display string the CLI's own retry banner
// renders); newer top-level payloads can carry `error` as a flat string.
// Missing fields stay zero-valued so the triage handler treats them as
// "unknown" rather than fabricating a label.
func buildClaudeAPIRetryMeta(rawData json.RawMessage) json.RawMessage {
	fields := map[string]any{}
	if len(rawData) == 0 {
		return nil
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(rawData, &data) != nil {
		return rawData
	}
	// `attempt` is the SDK `api_retry` spelling; `retry_attempt` /
	// `retryAttempt` are the `api_error` twin's (schema and internal
	// object respectively).
	if attempt, ok := readIntValue(data, "attempt", "retry_attempt", "retryAttempt"); ok {
		fields["attempt"] = attempt
	}
	if maxRetries, ok := readIntValue(data, "max_retries", "maxRetries"); ok {
		fields["max_retries"] = maxRetries
	}
	if errMsg := readNestedErrorMessage(data); errMsg != "" {
		fields["error"] = errMsg
	}
	// `retry_delay_ms` is the SDK `api_retry` key, `retry_in_ms` /
	// `retryInMs` the `api_error` twin's. All three name the same
	// backoff, so they normalize onto one field.
	if retryAfter, ok := readIntValue(data,
		"retry_after_ms", "retryAfterMs",
		"retry_delay_ms", "retryDelayMs",
		"retry_in_ms", "retryInMs",
	); ok {
		fields["retry_after_ms"] = retryAfter
	}
	fields["wire"] = rawData
	out, err := json.Marshal(fields)
	if err != nil {
		return rawData
	}
	return out
}

// claudeAPIRetryFailure classifies the retryable failure behind an
// `api_retry` / `api_error` payload. `error_status` is the flat SDK
// spelling; the `api_error` twin nests the same value as `error.status`,
// so both are read — otherwise an overloaded-upstream 529 arriving only
// as the richer twin would lose its transient classification.
func claudeAPIRetryFailure(rawData json.RawMessage) *provider.FailureMeta {
	var data struct {
		ErrorStatus int             `json:"error_status"`
		Error       json.RawMessage `json:"error"`
	}
	if json.Unmarshal(rawData, &data) != nil {
		return nil
	}
	var detail struct {
		Status     int `json:"status"`
		Connection struct {
			Code string `json:"code"`
		} `json:"connection"`
	}
	hasDetail := json.Unmarshal(data.Error, &detail) == nil
	if data.ErrorStatus == 529 || (hasDetail && detail.Status == 529) {
		return &provider.FailureMeta{Class: provider.FailureTransient}
	}
	if hasDetail && detail.Connection.Code == "ECONNRESET" {
		return &provider.FailureMeta{Class: provider.FailureTransient}
	}
	return nil
}

// readNestedErrorMessage pulls the human copy out of a Claude
// `system.api_retry` / `system.api_error` error field. Nested payloads
// use `error:{message:string,name?:string}` — `api_error` additionally
// carries `formatted`, described upstream as "human-readable display
// string for the error", which is what the CLI's own retry banner shows,
// so it is preferred over the raw `message`. Top-level payloads observed
// in Claude 2.1.139 use a flat `error` string.
func readNestedErrorMessage(data map[string]json.RawMessage) string {
	raw, ok := data["error"]
	if !ok {
		return ""
	}
	var asString string
	if json.Unmarshal(raw, &asString) == nil && asString != "" {
		return asString
	}
	var asObj map[string]json.RawMessage
	if json.Unmarshal(raw, &asObj) != nil {
		return ""
	}
	return stringsx.FirstNonEmpty(readRawString(asObj["formatted"]), readRawString(asObj["message"]))
}

// extractSessionInfo reads fields from the init message top level.
func extractSessionInfo(raw map[string]json.RawMessage) provider.SessionInfo {
	var info provider.SessionInfo

	// A field of the wrong type reads as absent; it never leaves a partial
	// value behind.
	info.SessionID = readRawString(raw["session_id"])
	info.Model = readRawString(raw["model"])
	info.CWD = readRawString(raw["cwd"])
	if v, ok := raw["tools"]; ok {
		var tools []string
		if json.Unmarshal(v, &tools) == nil {
			info.Tools = tools
		}
	}
	info.Version = readRawString(raw["claude_code_version"])
	if v, ok := raw["mcp_servers"]; ok {
		var list []provider.MCPServer
		if json.Unmarshal(v, &list) == nil {
			info.MCPServers = list
		}
	}
	// `system/init` restates the fast-mode report at every session /
	// resume boundary, which is the only place a thread learns it before
	// its first turn ends. Left nil when the binary said nothing — see
	// extractFastModeStatus.
	if status, ok := extractFastModeStatus(raw); ok {
		info.FastMode = status
	}
	// Command discovery. All three lists are optional and version-dependent:
	// absence is NO SIGNAL, never "this session has no commands". A decode
	// failure leaves the field nil for the same reason — the init envelope's
	// job is the session id and the model, and a malformed cosmetic array must
	// not take those down with it.
	if v, ok := raw["slash_commands"]; ok {
		var names []string
		if json.Unmarshal(v, &names) == nil {
			info.SlashCommands = normalizeCommandNames(names)
		}
	}
	if v, ok := raw["skills"]; ok {
		var names []string
		if json.Unmarshal(v, &names) == nil {
			info.Skills = normalizeCommandNames(names)
		}
	}
	if v, ok := raw["plugins"]; ok {
		var plugins []provider.PluginInfo
		if json.Unmarshal(v, &plugins) == nil {
			info.Plugins = normalizePlugins(plugins)
		}
	}
	// `output_style` is the CLI's echo of the style this session launched
	// with (`"default"` when none is selected). AO sends the style through
	// the `--settings` block, but a project or user settings file can carry
	// one too, so the echo is the only statement of what actually applied.
	info.OutputStyle = readRawString(raw["output_style"])
	// `mcp_server_errors` (2.1.237): servers whose `--mcp-config` entry
	// failed validation and were SKIPPED. They are absent from
	// `mcp_servers[]`, so without this the app can only infer "never
	// connected" for a name it can see in the config — this is the only
	// wire surface carrying the reason. Same absence rule as the arrays
	// above; a decode failure leaves the field nil rather than taking the
	// session id and model down with it.
	if v, ok := raw["mcp_server_errors"]; ok {
		var errs []provider.MCPServerError
		if json.Unmarshal(v, &errs) == nil {
			info.MCPServerErrors = normalizeMCPServerErrors(errs)
		}
	}
	// `capabilities` (2.1.237): the protocol feature tokens this CLI
	// advertises. The init literal spreads it conditionally
	// (`...e.capabilities&&{capabilities:[...e.capabilities]}`), so an
	// ABSENT key is the normal shape on a build that has none — same
	// absence rule as the discovery arrays above, and a decode failure
	// leaves the field nil rather than taking the session id and model
	// down with it. See normalizeInitCapabilities for the bounds and the
	// area guide for the known tokens.
	if v, ok := raw["capabilities"]; ok {
		var names []string
		if json.Unmarshal(v, &names) == nil {
			info.Capabilities = normalizeInitCapabilities(names)
		}
	}

	return info
}

// Bounds for `system/init.capabilities`. The set is provider-authored
// and open-ended, and every token is held for the process's life and
// re-sent on every init, so both axes are capped.
const (
	maxClaudeInitCapabilities    = 64
	maxClaudeInitCapabilityRunes = 64
)

// normalizeInitCapabilities trims, drops empties, DEDUPES (init is
// re-emitted before every turn, and nothing downstream should have to
// care whether a build ever repeats a token) and caps the list. Order is
// the wire's, first occurrence wins, so the debug log reads like the
// envelope.
func normalizeInitCapabilities(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(names), maxClaudeInitCapabilities))
	seen := make(map[string]struct{}, min(len(names), maxClaudeInitCapabilities))
	for _, name := range names {
		if len(out) >= maxClaudeInitCapabilities {
			break
		}
		name = boundedClaudeFallbackField(name, maxClaudeInitCapabilityRunes)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// maxClaudeMCPServerErrorMessageRunes bounds the CLI-authored explanation
// before it becomes user-facing state. It is boundary input rendered in a
// status popup, and the cache holds it for the process's life.
const maxClaudeMCPServerErrorMessageRunes = 500

// normalizeMCPServerErrors trims and bounds each entry and drops the
// nameless ones: the name is the cache key, so an entry without one
// cannot be attributed to a server and would only be a mystery row.
func normalizeMCPServerErrors(errs []provider.MCPServerError) []provider.MCPServerError {
	out := make([]provider.MCPServerError, 0, len(errs))
	for _, e := range errs {
		name := strings.TrimSpace(e.Name)
		if name == "" {
			continue
		}
		out = append(out, provider.MCPServerError{
			Name:    name,
			Type:    boundedClaudeFallbackField(e.Type, maxClaudeFallbackLabelRunes),
			Message: stringsx.TruncateRunes(strings.TrimSpace(e.Message), maxClaudeMCPServerErrorMessageRunes, "..."),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
