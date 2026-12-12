package codex

import (
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/stringsx"
)

// classifyTurnNotification handles `turn/*` methods.
func classifyTurnNotification(threadID, method string, params json.RawMessage, now time.Time) ([]provider.ProviderEvent, bool) {
	switch method {
	case "turn/started":
		turnID := readNestedString(params, "turn", "id")
		return []provider.ProviderEvent{{
			Kind:      provider.EventTurnStart,
			ThreadID:  threadID,
			TurnID:    turnID,
			Timestamp: now,
		}}, true

	case "turn/completed":
		return classifyTurnCompleted(threadID, params, now), true

	case "turn/diff/updated":
		// Codex uses this as an aggregate turn-level diff snapshot. The
		// transcript edit row is the structured fileChange item; this snapshot is
		// only available to fill summary-only expanded diff content. The
		// snapshot is the whole turn's diff and arrives after every file
		// change, so the params decode once and the meta is only the marker.
		var p struct {
			Diff   string `json:"diff"`
			TurnID string `json:"turnId"`
			Turn   struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		// A field of the wrong type stays empty; the others still decode.
		if len(params) > 0 {
			if err := json.Unmarshal(params, &p); err != nil {
				slog.Warn("internal/provider/codex: decode protocol_turn JSON", "error", err)
			}
		}
		if strings.TrimSpace(p.Diff) == "" {
			return nil, true
		}
		return []provider.ProviderEvent{{
			Kind:      provider.EventDiff,
			ThreadID:  threadID,
			TurnID:    stringsx.FirstNonEmpty(p.TurnID, p.Turn.ID),
			Content:   p.Diff,
			Meta:      json.RawMessage(`{"source":"turn/diff/updated","upgrade_only":true}`),
			Timestamp: now,
			Replace:   true,
		}}, true

	case "turn/plan/updated":
		return []provider.ProviderEvent{{
			Kind:      provider.EventTodoUpdate,
			ThreadID:  threadID,
			TurnID:    readTopLevelString(params, "turnId"),
			Content:   "Updated Todos",
			Meta:      mergeMetaKeys(params, map[string]any{"kind": "todo_update", "title": "Updated Todos"}),
			Timestamp: now,
		}}, true
	}
	return nil, false
}

// classifyTurnCompleted breaks out the turn/completed shape. Codex's
// context-window signal is thread/tokenUsage/updated; turn/completed is only
// the lifecycle boundary plus any terminal error state.
func classifyTurnCompleted(threadID string, params json.RawMessage, now time.Time) []provider.ProviderEvent {
	wire := decodeTurnCompletedParams(params)
	turnID := wire.Turn.ID
	status := wire.Turn.Status
	errorMsg := wire.Turn.Error.Message
	stopReason := ""
	aborted := false
	switch status {
	case "completed":
		stopReason = "end_turn"
	case "failed":
		stopReason = "error"
	case "interrupted":
		stopReason = "interrupted"
		aborted = true
	}

	var events []provider.ProviderEvent

	if status == "failed" && errorMsg != "" {
		events = append(events, provider.ProviderEvent{
			Kind: provider.EventError, ThreadID: threadID, TurnID: turnID, Content: errorMsg,
			Failure: &provider.FailureMeta{Class: provider.FailureFatal, Boundary: provider.FailureBoundaryTurn}, Timestamp: now,
		})
	}
	var failure *provider.FailureMeta
	if status == "failed" {
		failure = &provider.FailureMeta{Class: provider.FailureFatal}
	}

	events = append(events, provider.ProviderEvent{
		Kind:     provider.EventTurnComplete,
		ThreadID: threadID,
		TurnID:   turnID,
		TurnComplete: &provider.WireTurnCompleteMeta{
			StopReason:   stopReason,
			Aborted:      aborted,
			ErrorMessage: errorMsg,
			// The session clears it for its own compaction and review
			// turns (takeCompactTurn, handleReviewOuterTurnCompleted).
			OrdinaryModelEnd: status == "completed" && errorMsg == "",
		},
		Failure:   failure,
		Timestamp: now,
	})
	return events
}

type turnCompletedParams struct {
	Turn struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"turn"`
}

func decodeTurnCompletedParams(params json.RawMessage) turnCompletedParams {
	var decoded turnCompletedParams
	if len(params) > 0 {
		if err := json.Unmarshal(params, &decoded); err != nil {
			slog.Warn("internal/provider/codex: decode protocol_turn JSON", "error", err)
		}
	}
	return decoded
}
