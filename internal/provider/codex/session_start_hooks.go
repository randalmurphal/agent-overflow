package codex

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"maps"
	"strconv"
	"strings"

	"agent-overflow/internal/provider"
)

// A thread's SessionStart hook (Config.SessionStartHook) rides the
// thread/start|resume `config` map, which Codex reads as the thread's
// session-flags config layer: a matcher group of its own holding one
// command handler per part, and a UserPromptSubmit group holding each
// part's PromptCommand. Codex runs a hook from a non-managed layer only
// when the config's `hooks.state` holds its trust hash, so the map carries
// each handler's hash: the trust covers exactly these commands and nothing
// else the user configured (docs/references/codex-wire.md, SessionStart
// hooks). Where the running Codex reads it, each handler turns off the
// spill of its output to a file (additionalContextLimit 0), so a part over
// the default limit still reaches the model whole. The runs are followed by
// observeSessionStartHooks.
//
// Codex keeps the hooks a load queued only in the loaded thread, so a
// rehydrate registers the hook for `resume` too while the open expectation
// still waits for it.

// sessionFlagsHookKeySource is the key source Codex gives the session-flags
// layer's hooks (codex-rs/hooks/src/engine/discovery.rs, 0.153 to 0.162).
const sessionFlagsHookKeySource = "/<session-flags>/config.toml"

// additionalContextLimitMinimumCodexVersion is the first Codex whose
// command handlers take additionalContextLimit (rust-v0.145.0). An older
// one has the fixed limit, and a handler carrying the key there would
// hash, and so be trusted, differently from the one it reads.
const additionalContextLimitMinimumCodexVersion = "0.145.0"

// sessionStartHandler is a command handler of the hook: what the thread
// config registers and what its trust hash covers.
type sessionStartHandler struct {
	command string
	timeout int
	// noSpill sets additionalContextLimit to 0, which turns off the spill
	// of the handler's output to a file.
	noSpill bool
}

// newSessionStartHandler is the handler running command for a Codex of
// codexVersion: with the spill off where that Codex reads the key.
func newSessionStartHandler(command, codexVersion string) sessionStartHandler {
	return sessionStartHandler{
		command: command,
		timeout: provider.SessionStartHookTimeoutSeconds,
		noSpill: provider.CodexCLIVersionAtLeast(codexVersion, additionalContextLimitMinimumCodexVersion),
	}
}

func (h sessionStartHandler) config() map[string]any {
	config := map[string]any{"type": "command", "command": h.command, "timeout": h.timeout}
	if h.noSpill {
		config["additionalContextLimit"] = 0
	}
	return config
}

// trustHash is the hash Codex trusts the handler by in a group of event,
// the event's key label, with matcher, "" for an event that reads none:
// sha256 of the canonical JSON of the handler's normalized identity, keys
// sorted and strings escaped as serde_json escapes them (hook_hash in
// codex-rs/hooks/src/engine/discovery.rs and version_for_toml in
// codex-rs/config/src/fingerprint.rs). Codex drops the matcher of an event
// that reads none (matcher_pattern_for_event), and its TOML form leaves the
// key out. A limit other than the default is part of the identity, and its
// key sorts first.
func (h sessionStartHandler) trustHash(event, matcher string) string {
	var identity strings.Builder
	identity.WriteString(`{"event_name":`)
	writeSerdeJSONString(&identity, event)
	identity.WriteString(`,"hooks":[{`)
	if h.noSpill {
		identity.WriteString(`"additionalContextLimit":0,`)
	}
	identity.WriteString(`"async":false,"command":`)
	writeSerdeJSONString(&identity, h.command)
	identity.WriteString(`,"timeout":`)
	identity.WriteString(strconv.Itoa(h.timeout))
	identity.WriteString(`,"type":"command"}]`)
	if matcher != "" {
		identity.WriteString(`,"matcher":`)
		writeSerdeJSONString(&identity, matcher)
	}
	identity.WriteString(`}`)
	sum := sha256.Sum256([]byte(identity.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// hookKey is the key Codex gives handler h of the hook's one group of event,
// its key label, in the session-flags layer, which the trust state is kept
// under.
func hookKey(event string, h int) string {
	return sessionFlagsHookKeySource + ":" + event + ":0:" + strconv.Itoa(h)
}

// sessionFlagsHookConfig is the `hooks` value of the thread config for a
// Codex of codexVersion, the session-flags layer's every hook with its
// trust state: for hook, one SessionStart matcher group holding a command
// handler per part, with the resume sources when resume is set, and one
// UserPromptSubmit group holding each part's PromptCommand; for turnEnd,
// one Stop group holding its command. nil with neither.
func sessionFlagsHookConfig(hook *provider.SessionStartHook, turnEnd *provider.TurnEndHook, resume bool, codexVersion string) map[string]any {
	if hook == nil && turnEnd == nil {
		return nil
	}
	state := map[string]any{}
	config := map[string]any{"state": state}
	if hook != nil {
		addSessionStartHook(config, state, hook, resume, codexVersion)
	}
	if turnEnd != nil {
		// A Stop handler takes no matcher and no context limit: its
		// identity is the captured one (codex-wire.md, Stop hook).
		handler := sessionStartHandler{command: turnEnd.Command, timeout: turnEnd.TimeoutSeconds}
		state[hookKey("stop", 0)] = map[string]any{"trusted_hash": handler.trustHash("stop", "")}
		config["Stop"] = []any{map[string]any{"hooks": []any{handler.config()}}}
	}
	return config
}

// addSessionStartHook adds hook's groups and their trust to config and
// state (sessionFlagsHookConfig).
func addSessionStartHook(config, state map[string]any, hook *provider.SessionStartHook, resume bool, codexVersion string) {
	matcher := provider.SessionStartMatcher(resume)
	var starts, prompts []any
	for _, part := range hook.Parts {
		handler := newSessionStartHandler(part.Command, codexVersion)
		state[hookKey("session_start", len(starts))] = map[string]any{"trusted_hash": handler.trustHash("session_start", matcher)}
		starts = append(starts, handler.config())
		if part.PromptCommand != "" {
			prompt := newSessionStartHandler(part.PromptCommand, codexVersion)
			state[hookKey("user_prompt_submit", len(prompts))] = map[string]any{"trusted_hash": prompt.trustHash("user_prompt_submit", "")}
			prompts = append(prompts, prompt.config())
		}
	}
	config["SessionStart"] = []any{map[string]any{"matcher": matcher, "hooks": starts}}
	if len(prompts) > 0 {
		config["UserPromptSubmit"] = []any{map[string]any{"hooks": prompts}}
	}
}

// withSessionFlagsHooks is a copy of a thread's params whose `config`
// registers hook and turnEnd for a Codex of codexVersion, hook for its
// resume as well when resume is set.
func withSessionFlagsHooks(params map[string]any, hook *provider.SessionStartHook, turnEnd *provider.TurnEndHook, resume bool, codexVersion string) map[string]any {
	if hook == nil && turnEnd == nil {
		return params
	}
	config, _ := params["config"].(map[string]any)
	config = maps.Clone(config)
	if config == nil {
		config = map[string]any{}
	}
	config["hooks"] = sessionFlagsHookConfig(hook, turnEnd, resume, codexVersion)
	params = maps.Clone(params)
	params["config"] = config
	return params
}

// writeSerdeJSONString writes text as serde_json writes a string: `"` and
// `\` escaped, the control characters below U+0020 as their short escapes or
// \u00xx in lower-case hex, everything else as it is. encoding/json differs
// (it escapes <, >, &, U+2028 and U+2029), and a different byte is a
// different hash.
func writeSerdeJSONString(b *strings.Builder, text string) {
	const hexDigits = "0123456789abcdef"
	b.WriteByte('"')
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte(hexDigits[c>>4])
				b.WriteByte(hexDigits[c&0xf])
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
}

// observeSessionStartHooks follows the delivery of the thread's
// SessionStart hooks through a root notification, before it is classified,
// and reports whether the notification is one of their runs, which renders
// no row.
//
// Codex runs the hooks a start or a compaction queued before the first model
// request of the next turn, or right after a compaction inside a turn
// (run_pending_session_start_hooks in codex-rs/core/src/session/turn.rs).
// Only a regular turn runs them: a compaction requested on its own and a
// review are turns of their own that run none. So the hooks had their
// chance once a turn that started after the expectation, or that ran them
// after it, completes; the warning for hooks that did not deliver is
// emitted then, before the turn's own events. An interrupted or failed turn
// may have stopped before the hooks ran, and Codex keeps them queued, so
// the expectation waits for the next turn; a turn that ends with the
// expectation still pending forgets the thread's records
// (SessionStartDelivery.ForgetWhilePending), and so does the end of the
// read loop (endSessionStartDeliveryAtTeardown).
func (s *Session) observeSessionStartHooks(method string, params json.RawMessage, frame *itemFrame) bool {
	if s.sessionStart == nil {
		return false
	}
	switch method {
	case "hook/started", "hook/completed":
		if bytes.Contains(params, []byte(`"userPromptSubmit"`)) {
			return s.observePromptHook(method, params)
		}
		// Every hook event reports here; only a SessionStart run is decoded.
		if !bytes.Contains(params, []byte(`"sessionStart"`)) {
			return false
		}
		var wire struct {
			TurnID string `json:"turnId"`
			Run    struct {
				EventName string `json:"eventName"`
				Source    string `json:"source"`
				Status    string `json:"status"`
				Entries   []struct {
					Kind string `json:"kind"`
					Text string `json:"text"`
				} `json:"entries"`
			} `json:"run"`
		}
		if err := json.Unmarshal(params, &wire); err != nil || wire.Run.EventName != "sessionStart" || wire.Run.Source != "sessionFlags" {
			return false
		}
		if method == "hook/started" {
			if wire.TurnID != "" && s.sessionStart.Expecting() != "" {
				s.setSessionStartDueTurn(wire.TurnID)
			}
			return true
		}
		var failures []string
		for _, entry := range wire.Run.Entries {
			switch entry.Kind {
			case "context":
				if wire.Run.Status == "completed" {
					s.sessionStart.Deliver(entry.Text)
				}
			case "error":
				failures = append(failures, entry.Text)
			}
		}
		if wire.Run.Status != "completed" {
			if len(failures) == 0 {
				failures = append(failures, "status "+wire.Run.Status)
			}
			s.sessionStart.Fail(strings.Join(failures, "; "))
		}
		return true
	case "thread/compacted":
		s.expectSessionStartAfterCompaction()
	case "item/completed":
		if frame != nil && frame.itemType == "contextCompaction" {
			s.expectSessionStartAfterCompaction()
		}
	case "turn/started":
		// A review's turns never get here: its projection consumes them,
		// and Codex runs no hooks for a review.
		turnID := readNestedString(params, "turn", "id")
		if s.sessionStart.Expecting() == "" {
			turnID = ""
		}
		s.setSessionStartDueTurn(turnID)
	case "turn/completed":
		turnID := readNestedString(params, "turn", "id")
		s.mu.Lock()
		due := turnID != "" && s.sessionStartDueTurn == turnID
		if due {
			s.sessionStartDueTurn = ""
		}
		s.mu.Unlock()
		if due && readNestedString(params, "turn", "status") == "completed" {
			if warning := s.sessionStart.Settle(); warning != "" {
				s.emitNonFatalError(warning)
			}
		}
		// Still pending, the hooks are queued for a later turn: a
		// compaction requested on its own, or a turn that stopped before
		// they ran. A session or app stop before then would resume
		// without them, so the records go now. A record the hook wrote
		// since goes too only when Codex started the next turn first,
		// which costs the next prompt a whole delivery.
		if warning := s.sessionStart.ForgetWhilePending(); warning != "" {
			s.emitNonFatalError(warning)
		}
	}
	return false
}

// endSessionStartDeliveryAtTeardown forgets the thread's records when the
// read loop ends with a delivery still pending, after its last notification:
// the app-server exited or the session closed after a start or a compaction
// and before the hook delivered. A later session resumes the thread without
// the hook, so its prompts must deliver the whole memory.
func (s *Session) endSessionStartDeliveryAtTeardown() {
	if !s.sessionStart.Pending() {
		return
	}
	log.Printf("codex: %s: the session ended before its SessionStart hooks delivered after its %s", s.threadID, s.sessionStart.Expecting())
	if warning := s.sessionStart.ForgetWhilePending(); warning != "" {
		s.emitNonFatalError(warning)
	}
}

// expectSessionStartAfterCompaction arms the hook for a compaction. Codex
// reports a compaction before it runs the compaction's hooks, so a delivery
// seen earlier came from before it and no longer counts, and the hook has
// not had its chance in this turn yet.
func (s *Session) expectSessionStartAfterCompaction() {
	s.sessionStart.ExpectAfresh(provider.SessionStartAfterCompaction)
	s.setSessionStartDueTurn("")
}

// observePromptHook takes a run of the hook's PromptCommand, which renders
// no row, and warns when one failed; a UserPromptSubmit run from another
// layer, the user's own hook, is not one and renders as every hook run does.
func (s *Session) observePromptHook(method string, params json.RawMessage) bool {
	var wire struct {
		Run struct {
			EventName string `json:"eventName"`
			Source    string `json:"source"`
			Status    string `json:"status"`
			Entries   []struct {
				Kind string `json:"kind"`
				Text string `json:"text"`
			} `json:"entries"`
		} `json:"run"`
	}
	if err := json.Unmarshal(params, &wire); err != nil || wire.Run.EventName != "userPromptSubmit" || wire.Run.Source != "sessionFlags" {
		return false
	}
	if method == "hook/completed" && wire.Run.Status != "completed" {
		failures := []string{}
		for _, entry := range wire.Run.Entries {
			if entry.Kind == "error" {
				failures = append(failures, entry.Text)
			}
		}
		if len(failures) == 0 {
			failures = append(failures, "status "+wire.Run.Status)
		}
		s.emitNonFatalError(provider.PromptHookFailure(*s.sessionStart.Hook(), strings.Join(failures, "; ")))
	}
	return true
}

// DropSessionStartDeliveries ends the open SessionStart expectation without
// a warning, after a revert cut the thread's history in place: a delivery
// in a cut turn is no longer the model's, Codex does not run the hook
// again, and the caller forgets the thread's records, so the next prompt
// delivers the whole memory.
func (s *Session) DropSessionStartDeliveries() {
	s.sessionStart.Drop()
}

// setSessionStartDueTurn records the turn that gives the hooks of the
// current expectation their chance to run, "" for none.
func (s *Session) setSessionStartDueTurn(turnID string) {
	s.mu.Lock()
	s.sessionStartDueTurn = turnID
	s.mu.Unlock()
}
