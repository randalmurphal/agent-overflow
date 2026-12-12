package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/harness/control"
	"agent-overflow/internal/harness/scenario"
)

// claudeAccount is the account object served on the probe's system/init
// line and on initialize control_responses. Shape matches
// internal/provider/claude/probe.go extractAccountInfoFromInitResponse and
// internal/testutil/app.go WriteMockClaudeInit.
type claudeAccount struct {
	Email            string `json:"email"`
	SubscriptionType string `json:"subscriptionType"`
	APIProvider      string `json:"apiProvider"`
	TokenSource      string `json:"tokenSource"`
}

func claudeAccountFor(email string) claudeAccount {
	return claudeAccount{
		Email: email, SubscriptionType: "Claude Max", APIProvider: "firstParty", TokenSource: "claude.ai",
	}
}

// claudeAccountForHome is the account this process reports. The CLI reports
// the account its config's `oauthAccount` record names: the `.claude.json` in
// CLAUDE_CONFIG_DIR, or `~/.claude.json` without it. A harness test that needs
// a second identity writes that record (the sign-in mock writes it for the
// email its code names). Without one, mockLoginEmail.
func claudeAccountForHome() claudeAccount {
	path := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), ".claude.json")
	if os.Getenv("CLAUDE_CONFIG_DIR") == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return claudeAccountFor(mockLoginEmail)
		}
		path = filepath.Join(home, ".claude.json")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return claudeAccountFor(mockLoginEmail)
	}
	var config struct {
		OAuthAccount struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	if json.Unmarshal(data, &config) != nil || config.OAuthAccount.EmailAddress == "" {
		return claudeAccountFor(mockLoginEmail)
	}
	return claudeAccountFor(config.OAuthAccount.EmailAddress)
}

// claudeModelsJSON is the `models` array the initialize control_response
// carries. It is the ONLY input to internal/claudemodels' merge — the account
// probe hands it over through claude.ProbeConfig.OnModels — so without it a
// harness run exercises the un-enriched catalog and the merge policy never
// runs at all.
//
// Three rows, modelled on the real 2.1.219 capture in
// internal/provider/wirecaptures/claude/initialize_models_20260802.json:
//
//   - The `default` POINTER row, whose displayName names the pointer rather
//     than a model and whose `resolvedModel` carries the `[1m]` marker.
//     Exercises CanonicalSlug's alias/marker normalization and
//     IsDefaultPointer; its efforts match the catalog's claude-opus-5.
//   - A `claude-opus-4-7` row. The harness seeds
//     Claude threads on this model (internal/harnessrpc/seed.go), and pickers
//     offer only what the CLI lists, so the mock lists it as a real CLI that
//     runs it would. Its efforts match the catalog.
//   - A `claude-haiku-4-5` row claiming `supportsFastMode: true`. The
//     shipped catalog states no fast mode, so the merged Haiku carries
//     ModelCapabilityFastMode only because the wire said so: that is what
//     makes the merge OBSERVABLE under harness. Its effort fields stay at the
//     wire's real answer (no effort support), matching the catalog.
//
// Fast mode is wire-owned and every row's efforts match the catalog, so the
// merge reports no drift.
const claudeModelsJSON = `[` +
	`{"value":"default","resolvedModel":"claude-opus-5[1m]","displayName":"Default (recommended)",` +
	`"description":"Opus 5 with 1M context","supportsEffort":true,` +
	`"supportedEffortLevels":["low","medium","high","xhigh","max"],` +
	`"supportsAdaptiveThinking":true,"supportsFastMode":true,"supportsAutoMode":true},` +
	`{"value":"claude-opus-4-7","resolvedModel":"claude-opus-4-7","displayName":"Opus 4.7",` +
	`"description":"Opus 4.7","supportsEffort":true,` +
	`"supportedEffortLevels":["low","medium","high","xhigh","max"],` +
	`"supportsAdaptiveThinking":true,"supportsFastMode":true,"supportsAutoMode":true},` +
	`{"value":"claude-haiku-4-5","resolvedModel":"claude-haiku-4-5","displayName":"Haiku",` +
	`"description":"Haiku 4.5","supportsEffort":false,"supportedEffortLevels":[],` +
	`"supportsAdaptiveThinking":false,"supportsFastMode":true,"supportsAutoMode":true}]`

// claudeInitializeResponsePayload is the inner response payload for a
// control_request{subtype:"initialize"} ack — the probe reads
// `account` and `models` out of it.
func claudeInitializeResponsePayload() string {
	return mustJSON(struct {
		Commands []any           `json:"commands"`
		Agents   []any           `json:"agents"`
		Models   json.RawMessage `json:"models"`
		Account  claudeAccount   `json:"account"`
	}{Commands: []any{}, Agents: []any{}, Models: json.RawMessage(claudeModelsJSON), Account: claudeAccountForHome()})
}

// claudeContextUsageResponsePayload is the inner response payload for a
// control_request{subtype:"get_context_usage"} ack. Its categories are
// static: the mock has no conversation to tokenize, and the meter's
// breakdown popover only needs a well-formed answer to render. A session
// adds the conversation's `messageBreakdown` (contextUsagePayload); the
// account probe answers with this alone.
//
// Shaped after the real 2.1.219 capture in
// internal/provider/wirecaptures/claude/context_usage_control_20260803.summary.json,
// including the arithmetic the UI depends on: the deferred row is NOT part
// of totalTokens, and the non-deferred rows sum to rawMaxTokens.
const claudeContextUsageResponsePayload = `{"totalTokens":24028,"maxTokens":200000,"rawMaxTokens":200000,"percentage":12,"model":"claude-mock-1","isAutoCompactEnabled":true,"apiUsage":null,"categories":[` +
	`{"name":"System prompt","tokens":4027,"color":"promptBorder"},` +
	`{"name":"System tools","tokens":15397,"color":"inactive"},` +
	`{"name":"System tools (deferred)","tokens":13467,"color":"inactive","isDeferred":true},` +
	`{"name":"Memory files","tokens":1424,"color":"claude"},` +
	`{"name":"Skills","tokens":3067,"color":"warning"},` +
	`{"name":"Messages","tokens":113,"color":"purple_FOR_SUBAGENTS_ONLY"},` +
	`{"name":"Autocompact buffer","tokens":33000,"color":"inactive"},` +
	`{"name":"Free space","tokens":142972,"color":"promptBorder"}]}`

// claudeAdapter speaks Claude Code's stream-json NDJSON protocol:
// inbound user envelopes trigger turns, inbound control_requests are
// success-acked out-of-band, and inbound control_responses resolve the
// approval requests this mock originated.
//
// Two protocol behaviours are adapter-owned rather than scenario-
// authored, because AO's turn machinery depends on them for EVERY turn
// and a scenario author forgetting either breaks the turn lifecycle
// silently:
//
//   - system/init per user turn. The real CLI emits one init per user
//     message (verified: wirecaptures/claude/multiturn_cost_cumulative_
//     20260703.ndjson carries 3 inits for 3 turns). Triage opens the
//     logical turn when init arrives with a pending send registered
//     (triage.handleInit case 1) — without it no `turns` row is
//     written and provider:turn_started/turn_completed never fire.
//   - user-envelope replay echo. AO launches the CLI with
//     --replay-user-messages; the echo (isReplay:true, same uuid)
//     resolves triage's pending-send, stamps provider_item_id onto the
//     user row, and is the persistence trigger for queued sends.
//
// A user envelope that arrives while a turn is running is acked `queued`
// on arrival and, by default, picked up into its own turn at once. With
// scenario.ClaudeOptions.HoldQueuedInput it is held: a drainQueuedInput
// step consumes it into the running turn (the CLI's mid-loop
// consumption), or the pickup waits for the running turn to end, however
// it ends, so the echo lands after every frame that turn still wrote (the
// CLI's turn-pickup consumption).
type claudeAdapter struct {
	e *engine
	w *lineWriter

	// mcpServers is the `--mcp-config` payload, kept for mcpCall steps.
	// Read-only after construction.
	mcpServers map[string]json.RawMessage
	// pushedMu guards pushed: the servers mcp_set_servers pushed, which
	// win over a spawn entry of the same name, as the CLI's do.
	pushedMu sync.Mutex
	pushed   map[string]json.RawMessage
	// sessionMirror is `--session-mirror`: each turn-opening prompt's
	// transcript entry is mirrored on stdout. Read-only after construction.
	sessionMirror bool

	mu      sync.Mutex
	waiters map[string]chan approvalAnswer // approval request_id → decision
	seq     int

	// leafMu guards leafUUID, which the stdin goroutine reads when it
	// echoes a user message and the write observer updates from step
	// goroutines.
	leafMu sync.Mutex
	// leafUUID is the last uuid-carrying main-chain message this process
	// wrote: the CLI's transcript leaf. The next user echo hangs off it,
	// which is the linkage AO verifies a user message against, so a turn
	// that wrote tool frames must not chain the echo past them.
	leafUUID string
	// userRows counts the user envelopes this process recorded, under
	// leafMu: the conversation's user messages when no transcript home
	// keeps them (claudeUserMessageRows).
	userRows int

	// tasks follows the background tasks this process announced, for the
	// terminals an interrupt owes them (claude_tasks.go).
	tasks *claudeTaskLedger

	// heldMu guards held: user envelopes that arrived while a turn was
	// running under scenario.ClaudeOptions.HoldQueuedInput, or after its
	// model ended, drained into that turn or picked up when it ends
	// (holdQueuedInput / drainHeldInput / releaseHeldInput). It guards
	// turnEnded too: the running turn's model ended (a main-agent message
	// the model ended).
	heldMu    sync.Mutex
	held      [][]byte
	turnEnded bool

	// permission follows the permission mode and model the process runs
	// (claude_permission_mode.go).
	permission *claudePermissionMode

	// sessionStart holds the SessionStart hooks of the --settings the app
	// spawned this process with, and startSource the source the process
	// runs them for before its first init (claude_session_start.go). Both
	// are read-only after construction; startHooks runs them once.
	sessionStart []sessionStartHook
	startSource  string
	startHooks   sync.Once
	// promptHooks are the UserPromptSubmit hooks of the same --settings,
	// run for each prompt the process takes.
	promptHooks []sessionStartHook
	// stopHooks are the Stop hooks of the same --settings, run at each end
	// of a turn the model ended (claude_stop_hook.go). Read-only after
	// construction.
	stopHooks []sessionStartHook
	// modelEnded is set by a main-agent message the model ended and taken
	// by the `result` that follows it, before which the Stop hooks run
	// (beforeScenarioFrame), or dropped when the turn ends without one
	// (releaseHeldInput).
	modelEnded atomic.Bool
}

func newClaudeAdapter(e *engine, w *lineWriter, args []string) *claudeAdapter {
	a := &claudeAdapter{
		e:             e,
		w:             w,
		waiters:       make(map[string]chan approvalAnswer),
		mcpServers:    claudeMCPServerSpecs(flagValue(args, "--mcp-config")),
		sessionMirror: slices.Contains(args, "--session-mirror"),
		tasks:         newClaudeTaskLedger(),
		permission:    newClaudePermissionMode(args),
		startSource:   claudeStartSource(args),
	}
	sessionStart, promptHooks, stopHooks := claudeSettingsHooks(args)
	if !e.sc.SessionStartHooksOff {
		a.sessionStart, a.promptHooks = sessionStart, promptHooks
	}
	a.stopHooks = stopHooks
	w.onLine(a.noteEnvelope)
	return a
}

// noteEnvelope follows the transcript leaf across every frame the
// process writes, scenario emits included. A sidechain row (a subagent's
// own tool traffic) and control/status envelopes do not advance the
// conversation's resumable message leaf.
func (a *claudeAdapter) noteEnvelope(line string) {
	a.tasks.observe(line)
	if !strings.Contains(line, `"uuid"`) {
		return
	}
	var env struct {
		Type            string `json:"type"`
		UUID            string `json:"uuid"`
		ParentToolUseID string `json:"parent_tool_use_id"`
		IsSidechain     bool   `json:"isSidechain"`
	}
	if json.Unmarshal([]byte(line), &env) != nil {
		return
	}
	if (env.Type != "assistant" && env.Type != "user") || env.IsSidechain || strings.TrimSpace(env.UUID) == "" || strings.TrimSpace(env.ParentToolUseID) != "" {
		return
	}
	a.leafMu.Lock()
	defer a.leafMu.Unlock()
	a.leafUUID = env.UUID
}

// transcriptLeaf reads the current leaf for an outgoing echo.
func (a *claudeAdapter) transcriptLeaf() string {
	a.leafMu.Lock()
	defer a.leafMu.Unlock()
	return a.leafUUID
}

// claudeMCPServerSpecs decodes the `--mcp-config` payload the app spawned
// this mock with (either inline JSON or a path to a JSON file, matching the
// real Claude Code CLI). The entries carry the per-thread endpoint and token
// an mcpCall step calls, so they stay in this process: the session_config
// report derives NAMES from the same argv separately (claudeSessionConfig).
func claudeMCPServerSpecs(raw string) map[string]json.RawMessage {
	if raw == "" {
		return nil
	}
	var payload struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal([]byte(raw), &payload) != nil {
		fileData, err := os.ReadFile(raw)
		if err != nil {
			return nil
		}
		if json.Unmarshal(fileData, &payload) != nil {
			return nil
		}
	}
	return payload.MCPServers
}

// mcpTarget resolves a configured server. Claude's configuration is
// entirely argv, so it is known from process start.
func (a *claudeAdapter) mcpTarget(name string) (mcpTarget, bool) {
	a.pushedMu.Lock()
	spec, ok := a.pushed[name]
	a.pushedMu.Unlock()
	if !ok {
		spec, ok = a.mcpServers[name]
	}
	if !ok {
		return mcpTarget{}, false
	}
	return mcpTargetFromSpec(spec)
}

// setMCPServers applies an mcp_set_servers request the way the CLI does
// (claude-wire.md, mcp_set_servers): the pushed set is reconciled against
// the previous push, and spawn servers not named stay. It answers the
// CLI's {added, removed, errors} body.
func (a *claudeAdapter) setMCPServers(request json.RawMessage) (string, error) {
	var body struct {
		Servers map[string]json.RawMessage `json:"servers"`
	}
	if err := json.Unmarshal(request, &body); err != nil || body.Servers == nil {
		return "", fmt.Errorf("mcp_set_servers: servers must be an object of config objects")
	}
	a.pushedMu.Lock()
	defer a.pushedMu.Unlock()
	added, removed := []string{}, []string{}
	for name, spec := range body.Servers {
		if previous, ok := a.pushed[name]; !ok || !bytes.Equal(previous, spec) {
			added = append(added, name)
		}
	}
	for name := range a.pushed {
		if _, ok := body.Servers[name]; !ok {
			removed = append(removed, name)
		}
	}
	slices.Sort(added)
	slices.Sort(removed)
	a.pushed = body.Servers
	return mustJSON(map[string]any{"added": added, "removed": removed, "errors": map[string]string{}}), nil
}

// writeMcpToolUse emits the assistant envelope carrying the MCP tool_use
// block. The CLI spells an MCP tool `mcp__<server>__<tool>`, which is
// what internal/provider/claude's parser splits back into meta.mcp.
func (a *claudeAdapter) writeMcpToolUse(vars scenario.Vars, call mcpCall) {
	a.w.writeLine(mustJSON(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"id":    "msg-" + call.toolUseID,
			"type":  "message",
			"role":  "assistant",
			"model": "claude-opus-4-7",
			"content": []any{map[string]any{
				"type":  "tool_use",
				"id":    call.toolUseID,
				"name":  "mcp__" + call.server + "__" + call.tool,
				"input": call.args,
			}},
		},
		"parent_tool_use_id": nil,
		"session_id":         vars["SESSION_ID"],
		"uuid":               "mock-mcp-use-" + call.toolUseID,
	}), 0, 0)
}

// writeMcpToolResult emits the user envelope carrying the tool_result.
// `is_error` is present only on a failure, matching the CLI: the parser
// reads its absence as success.
// mcpCallMeta names the tool_use the call answers, as Claude Code does
// (wirecaptures/claude/mcp_tool_call_meta_20261211.ndjson).
func (a *claudeAdapter) mcpCallMeta(_ scenario.Vars, call mcpCall) map[string]any {
	return map[string]any{"claudecode/toolUseId": call.toolUseID}
}

func (a *claudeAdapter) writeMcpToolResult(vars scenario.Vars, call mcpCall) {
	block := map[string]any{
		"type":        "tool_result",
		"tool_use_id": call.toolUseID,
		"content":     call.text,
	}
	if call.isError {
		block["is_error"] = true
	}
	a.w.writeLine(mustJSON(map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": []any{block},
		},
		"parent_tool_use_id": nil,
		"session_id":         vars["SESSION_ID"],
		"uuid":               "mock-mcp-result-" + call.toolUseID,
	}), 0, 0)
}

// readStdin drives the session until the app closes stdin, then exits
// 0 — the app owns process lifetime.
func (a *claudeAdapter) readStdin() {
	forEachStdinLine(a.handleLine)
	log.Printf("stdin closed; exiting")
	a.e.awaitExitDelay()
	a.e.terminate(0)
}

// claudeStdinEnvelope covers every stdin shape the app writes: user
// messages, control_requests (interrupt, set_permission_mode,
// set_model, mcp_*, initialize), and control_responses to OUR
// can_use_tool requests.
type claudeStdinEnvelope struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	// Request stays RAW so the ack path can check the request's KEYS
	// against the real wire shape, not just its subtype — see
	// writeClaudeControlAck.
	Request  json.RawMessage `json:"request"`
	Response struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Response  struct {
			Behavior string `json:"behavior"`
		} `json:"response"`
	} `json:"response"`
}

func (a *claudeAdapter) handleLine(line []byte) {
	var env claudeStdinEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		log.Printf("claude: malformed stdin line ignored: %v (line: %.200s)", err, line)
		return
	}
	switch env.Type {
	case "control_request":
		// Answer every inbound control_request out of band, without
		// consuming a turn — matches the real CLI's handling of
		// interrupt / set_permission_mode / set_model / mcp_*. The answer
		// is subtype-aware and validates the request's keys; see
		// writeClaudeControlAck.
		subtype := claudeControlRequestSubtype(env.Request)
		switch subtype {
		case "interrupt":
			// The CLI kills its async agents before it acknowledges the
			// interrupt, and stops foreground commands after (claude_tasks.go).
			for _, frame := range a.tasks.killForInterrupt(time.Now()) {
				a.w.writeLine(frame, 0, 0)
			}
		case "mcp_set_servers":
			if missing := missingControlRequestKeys(env.Request, claudeControlRequestKeys[subtype]); missing != "" {
				writeClaudeControlAck(a.w, env.RequestID, subtype, env.Request)
				return
			}
			payload, err := a.setMCPServers(env.Request)
			if err != nil {
				writeClaudeControlError(a.w, env.RequestID, err.Error())
				return
			}
			writeClaudeControlSuccess(a.w, env.RequestID, payload)
			return
		case "get_context_usage":
			// The breakdown counts the conversation's user messages, which a
			// workflow resume reads to tell a loaded conversation from an
			// empty one (claude-wire.md §Start outcome before the first input).
			writeClaudeControlSuccess(a.w, env.RequestID, a.contextUsagePayload())
			return
		case "stop_task":
			// The named task's kill frames precede the ack; an awaited
			// agent's launch answers after it (claude_tasks.go).
			beforeAck, afterAck := a.tasks.killForStopTask(claudeStopTaskID(env.Request), time.Now())
			for _, frame := range beforeAck {
				a.w.writeLine(frame, 0, 0)
			}
			writeClaudeControlAck(a.w, env.RequestID, subtype, env.Request)
			for _, frame := range afterAck {
				a.w.writeLine(frame, 0, 0)
			}
			return
		}
		var beforeAck, afterAck []string
		var refusal, refusalCode string
		if required, known := claudeControlRequestKeys[subtype]; known && missingControlRequestKeys(env.Request, required) == "" {
			beforeAck, afterAck, refusal, refusalCode = a.permission.frames(subtype, env.Request)
		}
		if refusal != "" {
			writeClaudeControlErrorCode(a.w, env.RequestID, refusal, refusalCode)
			return
		}
		for _, frame := range beforeAck {
			a.w.writeLine(frame, 0, 0)
		}
		writeClaudeControlAck(a.w, env.RequestID, subtype, env.Request)
		for _, frame := range afterAck {
			a.w.writeLine(frame, 0, 0)
		}
		if subtype == "interrupt" {
			for _, frame := range a.tasks.stopForegroundCommands(time.Now()) {
				a.w.writeLine(frame, 0, 0)
			}
			a.e.interruptTurn("")
		}
	case "control_response":
		allow := env.Response.Subtype == "success" && env.Response.Response.Behavior == "allow"
		var raw struct {
			Response struct {
				Response json.RawMessage `json:"response"`
			} `json:"response"`
		}
		if err := json.Unmarshal(line, &raw); err != nil {
			slog.Warn("cmd/ao-mockprovider: decode claude JSON", "error", err)
		}
		a.deliverDecision(env.Response.RequestID, approvalAnswer{allow: allow, response: string(raw.Response.Response)})
	case "control_cancel_request":
		// The app never abandons its own responses this way; log and drop.
		log.Printf("claude: unexpected control_cancel_request from app (ignored)")
	default:
		// Anything else — normally {"type":"user",...} — is the next
		// user turn. The init + echo protocol frames (see the adapter
		// doc) are written synchronously here so they precede every
		// scenario step of the turn.
		if a.holdQueuedInput(line) {
			return
		}
		a.writeCommandLifecycle(claudeEnvelopeUUID(line), "queued")
		a.pickUpUserEnvelope(line)
	}
}

// holdQueuedInput keeps a mid-turn user envelope for a drain or the running
// turn's end when the scenario asks for it (scenario.ClaudeOptions
// HoldQueuedInput), and once the running turn's model ended, which the app
// may send into because it settles the turn at the model's end. A message
// that arrives with no tool iteration left runs as the next turn after the
// `result` (claude-wire.md §Reading the delivery flavour); a Stop hook
// block's continuation that runs tools can drain it inside the invocation
// instead, which a scenario holding input scripts with a drainQueuedInput
// step in the continuation.
// The decision and the append share heldMu with releaseHeldInput, and the
// engine clears its active turn before calling that release, so an envelope
// racing the turn's end is either held and drained by the release or picked
// up here directly; never both, never neither. A held envelope's `queued`
// frame is written under the same lock, so a reader that has seen it can
// count on the envelope being held: a drain or cancel that follows finds it.
func (a *claudeAdapter) holdQueuedInput(line []byte) bool {
	a.heldMu.Lock()
	defer a.heldMu.Unlock()
	if (!a.turnEnded && (a.e.sc.Claude == nil || !a.e.sc.Claude.HoldQueuedInput)) || !a.e.turnActive() {
		return false
	}
	a.writeCommandLifecycle(claudeEnvelopeUUID(line), "queued")
	a.held = append(a.held, append([]byte(nil), line...))
	return true
}

// releaseHeldInput picks up every envelope held for the turn that just
// ended, in arrival order. The engine calls it once that turn is no longer
// active, so each pickup begins a turn of its own. The turn's model end
// ends with it: one an interrupt cut off before its `result` runs no Stop
// hook at a later result.
func (a *claudeAdapter) releaseHeldInput() {
	a.heldMu.Lock()
	held := a.held
	a.held = nil
	a.turnEnded = false
	a.modelEnded.Store(false)
	a.heldMu.Unlock()
	for _, line := range held {
		a.pickUpUserEnvelope(line)
	}
}

// drainHeldInput consumes every held envelope into the running turn, the
// CLI's mid-loop drain: the replay echo, then `started`, with no init and
// no new scenario turn (claude-wire.md §Frame order per consumption path).
func (a *claudeAdapter) drainHeldInput(turn int) {
	a.heldMu.Lock()
	held := a.held
	a.held = nil
	a.heldMu.Unlock()
	for _, line := range held {
		a.e.rep.report(control.Report{
			Kind: control.ReportUserInput, Turn: turn,
			Input: claudeUserText(line), Detail: "midLoop",
		})
		a.runPromptHooks(a.e.currentVars(), claudeUserText(line))
		a.echoDrainedEnvelope(line)
		a.writeCommandLifecycle(claudeEnvelopeUUID(line), "started")
	}
}

// cancelHeldInput retires every held envelope unrun, the CLI's answer to a
// cancel of a queued message: `cancelled` with no `started`, no echo and no
// transcript entry.
func (a *claudeAdapter) cancelHeldInput() {
	a.heldMu.Lock()
	held := a.held
	a.held = nil
	a.heldMu.Unlock()
	for _, line := range held {
		a.writeCommandLifecycle(claudeEnvelopeUUID(line), "cancelled")
	}
}

// pickUpUserEnvelope opens a turn for a user envelope whose `queued` ack is
// already written, in the CLI's boundary and idle pickup order: `started`,
// init, replay echo, and the turn's steps (claude-wire.md §Frame order per
// consumption path).
func (a *claudeAdapter) pickUpUserEnvelope(line []byte) {
	commandUUID := claudeEnvelopeUUID(line)
	n, vars := a.e.beginTurn()
	input := claudeUserText(line)
	// The turn's own text, for the steps that run against it. A
	// scenario cannot name what the app is about to send (an agent's
	// message carries a request token minted after the scenario was
	// installed), so a capture step reads it out of here.
	a.e.setTurnVars(n, scenario.Vars{"USER_INPUT": input})
	vars["USER_INPUT"] = input
	a.e.rep.report(control.Report{
		Kind: control.ReportUserInput, Turn: n,
		Input: input, SessionRef: vars["SESSION_ID"],
	})
	a.writeCommandLifecycle(commandUUID, "started")
	a.writeInit(vars)
	a.runPromptHooks(vars, input)
	a.recordUserEnvelope(line)
	a.e.enqueueTurn(n)
}

// claudeControlRequestSubtype reads the routing key off a raw inbound
// control_request body.
func claudeControlRequestSubtype(request json.RawMessage) string {
	var body struct {
		Subtype string `json:"subtype"`
	}
	if json.Unmarshal(request, &body) != nil {
		return ""
	}
	return body.Subtype
}

// writeCommandLifecycle emits the CLI's per-message delivery ack. Skipped
// entirely when the app supplied no `uuid` — the frames key on it, and
// inventing one would fabricate a correlation the app cannot match.
// Older real CLIs emit no lifecycle frames at all, which is exactly what
// a uuid-less envelope reproduces here.
//
// `completed` is deliberately not emitted: turn termination is
// scenario-driven, so the adapter has no honest point to write it from,
// and no app state depends on it.
func (a *claudeAdapter) writeCommandLifecycle(commandUUID, state string) {
	if commandUUID == "" {
		return
	}
	a.w.writeLine(mustJSON(map[string]any{
		"type":         "command_lifecycle",
		"command_uuid": commandUUID,
		"state":        state,
	}), 0, 0)
}

// claudeEnvelopeUUID reads the client-minted top-level `uuid` the app
// stamps on outbound user envelopes.
func claudeEnvelopeUUID(line []byte) string {
	var env struct {
		UUID string `json:"uuid"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		return ""
	}
	return env.UUID
}

// sendInterruptedTurn emits the real Claude Code interrupted-result shape
// captured from 2.1.170. handleLine writes the interrupt control_response first
// so AO's parser can correlate that ack with this error_during_execution result.
func (a *claudeAdapter) sendInterruptedTurn(vars scenario.Vars) {
	result := map[string]any{
		"type":               "result",
		"subtype":            "error_during_execution",
		"duration_ms":        0,
		"duration_api_ms":    0,
		"is_error":           true,
		"num_turns":          1,
		"stop_reason":        nil,
		"session_id":         vars["SESSION_ID"],
		"total_cost_usd":     0,
		"usage":              map[string]any{"input_tokens": 0, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 0},
		"modelUsage":         map[string]any{},
		"permission_denials": []any{},
		"terminal_reason":    "aborted_streaming",
		"fast_mode_state":    "off",
		"uuid":               "mock-interrupt-" + vars["TURN"],
		"errors":             []string{"[ede_diagnostic] result_type=user last_content_type=n/a stop_reason=null"},
	}
	if killed := a.tasks.lastKilledAgents(); killed > 0 {
		// The turn's subagent_stats report the agents the interrupt killed
		// (capture A); the kills are the only counts this mock keeps.
		result["subagent_stats"] = map[string]any{
			"killed": map[string]any{"parent": 0, "user": 0, "system": killed},
		}
	}
	a.w.writeLine(mustJSON(result), 0, 0)
}

// writeInit emits the per-turn system/init line. Built with
// json.Marshal so cwd/session values survive any characters.
//
// This is the frame that tells AO the provider is up (triage opens the
// logical turn on it), so it is where a scenario's startupGate holds,
// once, before the first one. Print mode awaits the start's
// SessionStart hooks before its first init, so they run there too.
func (a *claudeAdapter) writeInit(vars scenario.Vars) {
	a.e.awaitStartup()
	a.startHooks.Do(func() { a.runSessionStartHooks(vars, a.startSource) })
	a.w.writeLine(mustJSON(map[string]any{
		"type":                "system",
		"subtype":             "init",
		"session_id":          vars["SESSION_ID"],
		"model":               "claude-opus-4-7",
		"cwd":                 vars["CWD"],
		"tools":               []string{"Task", "Bash", "Read", "Write", "Edit"},
		"permissionMode":      a.permission.current(),
		"claude_code_version": a.e.providerVersion(),
	}), 0, 0)
}

// claudeUserText extracts the text the app sent inside a user envelope:
// `message.content` is either a plain string or the block array
// buildUserMessageBlocks produces, in which case the text blocks are joined
// in wire order (image blocks contribute nothing). Reported verbatim so a
// test can assert on what the provider received rather than on what the app
// stored. A shape this doesn't recognise reports empty rather than guessing —
// an assertion failing on "" is honest; a fabricated string is not.
func claudeUserText(line []byte) string {
	var env struct {
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(line, &env); err != nil || len(env.Message.Content) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(env.Message.Content, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(env.Message.Content, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		if block.Type == "text" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "")
}

// recordUserEnvelope writes a turn-opening prompt the way the CLI does:
// the transcript entry first, its `transcript_mirror` frame, then the
// --replay-user-messages echo, which the CLI withholds for text its replay
// filter rejects (claudeReplayEchoFiltered). The entry hangs off the
// previous transcript leaf.
func (a *claudeAdapter) recordUserEnvelope(line []byte) {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(line, &env); err != nil {
		log.Printf("claude: user envelope unparseable for echo (skipped): %v", err)
		return
	}
	env["isReplay"] = json.RawMessage("true")
	leaf := a.transcriptLeaf()
	if leaf != "" {
		env["parentUuid"] = json.RawMessage(mustJSON(leaf))
	}
	transcriptLine := mustJSON(env)
	a.leafMu.Lock()
	a.userRows++
	a.leafMu.Unlock()
	// Durability precedes visibility, matching the invariant the real provider
	// transcript gives crash recovery: once AO can observe the prompt, a cold
	// restart must already be able to find its leaf.
	a.persistTranscript(transcriptLine)
	commandUUID := claudeEnvelopeUUID(line)
	if a.sessionMirror {
		entry := map[string]any{
			"parentUuid":   nil,
			"isSidechain":  false,
			"type":         "user",
			"message":      env["message"],
			"uuid":         commandUUID,
			"promptSource": "sdk",
			"timestamp":    time.Now().UTC().Format(time.RFC3339Nano),
		}
		if leaf != "" {
			entry["parentUuid"] = leaf
		}
		a.w.writeLine(mustJSON(map[string]any{
			"type":     "transcript_mirror",
			"filePath": a.transcriptPath(),
			"entries":  []any{entry},
		}), 0, 0)
	}
	if claudeReplayEchoFiltered(claudeUserText(line)) {
		// The prompt is still the transcript leaf; only stdout lacks it.
		if commandUUID != "" {
			a.leafMu.Lock()
			a.leafUUID = commandUUID
			a.leafMu.Unlock()
		}
		return
	}
	a.w.writeLine(transcriptLine, 0, 0)
}

// claudeReplayEchoFilteredTags are the tags whose presence anywhere in a
// turn-opening prompt makes the CLI withhold its replay echo (2.1.284
// `Pae`: local-command and bash output, task notifications, ticks).
var claudeReplayEchoFilteredTags = []string{
	"<local-command-stdout>", "<local-command-stderr>",
	"<bash-stdout>", "<bash-stderr>",
	"<task-notification>", "<tick>",
}

// claudeReplayEchoFiltered reports whether the CLI's replay filter rejects a
// turn-opening prompt with this text. A prompt drained into a running turn
// is echoed regardless (echoDrainedEnvelope).
func claudeReplayEchoFiltered(text string) bool {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "<teammate-message ") {
		return true
	}
	for _, tag := range claudeReplayEchoFilteredTags {
		if strings.Contains(text, tag) {
			return true
		}
	}
	return false
}

// echoDrainedEnvelope writes the replay echo of an envelope drained into the
// running turn. The CLI's transcript records that message as a
// `queued_command` attachment carrying the client uuid as `source_uuid`,
// not as a user entry, and the next entry parents to the attachment
// (claude-wire.md §Queued-message consumption).
func (a *claudeAdapter) echoDrainedEnvelope(line []byte) {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(line, &env); err != nil {
		log.Printf("claude: user envelope unparseable for echo (skipped): %v", err)
		return
	}
	env["isReplay"] = json.RawMessage("true")
	leaf := a.transcriptLeaf()
	if leaf != "" {
		env["parentUuid"] = json.RawMessage(mustJSON(leaf))
	}
	entry := map[string]any{
		"type":        "attachment",
		"uuid":        uuid.NewString(),
		"isSidechain": false,
		"attachment": map[string]any{
			"type":        "queued_command",
			"prompt":      []map[string]string{{"type": "text", "text": claudeUserText(line)}},
			"source_uuid": claudeEnvelopeUUID(line),
			"commandMode": "prompt",
			"timestamp":   time.Now().UTC().Format(time.RFC3339Nano),
		},
	}
	if leaf != "" {
		entry["parentUuid"] = leaf
	}
	a.persistTranscript(mustJSON(entry))
	a.w.writeLine(mustJSON(env), 0, 0)
	a.leafMu.Lock()
	a.leafUUID = entry["uuid"].(string)
	a.leafMu.Unlock()
}

// persistTranscript gives the mock the one durable behavior cold workflow
// resume depends on. The destination comes only from the isolated harness boot;
// standalone mock invocations and tests without that explicit path write
// nothing, so this helper can never discover or mutate a real provider home.
// transcriptPath names the session file this process records to. The file
// is written only under a harness transcript home (persistTranscript); the
// name also labels its `transcript_mirror` frames.
func (a *claudeAdapter) transcriptPath() string {
	home := strings.TrimSpace(os.Getenv(control.EnvTranscriptHome))
	return filepath.Join(home, ".claude", "projects", "mock", a.e.currentVars()["SESSION_ID"]+".jsonl")
}

// contextUsagePayload is claudeContextUsageResponsePayload with the
// `messageBreakdown` the CLI reports, its user-message tokens counted from
// the conversation's user rows (claudeUserTokensPerRow each).
func (a *claudeAdapter) contextUsagePayload() string {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(claudeContextUsageResponsePayload), &payload); err != nil {
		log.Fatalf("claude: decode the context usage payload: %v", err)
	}
	payload["messageBreakdown"] = json.RawMessage(mustJSON(map[string]any{
		"toolCallTokens": 0, "toolResultTokens": 0, "attachmentTokens": 0,
		"assistantMessageTokens":  0,
		"userMessageTokens":       a.claudeUserMessageRows() * claudeUserTokensPerRow,
		"redirectedContextTokens": 0, "unattributedTokens": 0,
		"toolCallsByType": []any{}, "attachmentsByType": []any{},
	}))
	return mustJSON(payload)
}

// claudeUserTokensPerRow is the mock's token count for one user message.
const claudeUserTokensPerRow = 4

// claudeUserMessageRows is how many user messages the conversation holds:
// the user rows of its session file under a harness transcript home, which a
// resumed process loads, or else the ones this process recorded. The file is
// looked up by session id in every project folder: the mock records under
// `mock`, and AO moves a session it resumes under the workspace's own folder
// before it starts the CLI there.
func (a *claudeAdapter) claudeUserMessageRows() int {
	home := strings.TrimSpace(os.Getenv(control.EnvTranscriptHome))
	if home == "" {
		a.leafMu.Lock()
		defer a.leafMu.Unlock()
		return a.userRows
	}
	sessionID := a.e.currentVars()["SESSION_ID"]
	if sessionID == "" || filepath.Base(sessionID) != sessionID || strings.ContainsAny(sessionID, "/\\*?[") || strings.ContainsRune(sessionID, '\x00') {
		log.Fatalf("claude: unsafe transcript session id %q", sessionID)
	}
	paths, err := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", sessionID+".jsonl"))
	if err != nil {
		log.Fatalf("claude: find mock transcript: %v", err)
	}
	rows := 0
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			log.Fatalf("claude: read mock transcript: %v", err)
		}
		fileRows := 0
		for line := range bytes.SplitSeq(data, []byte("\n")) {
			var row struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(line, &row) == nil && row.Type == "user" {
				fileRows++
			}
		}
		// Copies of one conversation: the fullest is what a resume loads.
		rows = max(rows, fileRows)
	}
	return rows
}

func (a *claudeAdapter) persistTranscript(line string) {
	home := strings.TrimSpace(os.Getenv(control.EnvTranscriptHome))
	if home == "" {
		return
	}
	sessionID := a.e.currentVars()["SESSION_ID"]
	if sessionID == "" || filepath.Base(sessionID) != sessionID || strings.ContainsAny(sessionID, "/\\") || strings.ContainsRune(sessionID, '\x00') {
		log.Fatalf("claude: unsafe transcript session id %q", sessionID)
	}
	path := a.transcriptPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		log.Fatalf("claude: create mock transcript directory: %v", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Fatalf("claude: open mock transcript: %v", err)
	}
	if _, err := f.Write(append([]byte(line), '\n')); err != nil {
		_ = f.Close()
		log.Fatalf("claude: append mock transcript: %v", err)
	}
	if err := f.Close(); err != nil {
		log.Fatalf("claude: close mock transcript: %v", err)
	}
}

// claudeBackgroundTasksResponsePayload is the inner response payload for a
// control_request{subtype:"background_tasks"} ack. The real CLI answers
// `{backgrounded:true}` when a foreground task matched the tool_use_id
// (verified 2.1.237 — internal/provider/wirecaptures/claude/
// background_tasks_control_20260822.ndjson), and Session.BackgroundTask
// FAILS on a response that reports no result at all, so an empty `{}` here
// would make every background-button click surface a provider error.
//
// Always true: the mock has no task table to consult, and the refusal path
// ("no matching foreground task") is unit-tested against the real parser.
// A scenario that wants the refusal shape emits the control_response itself.
const claudeBackgroundTasksResponsePayload = `{"backgrounded":true}`

// claudeMCPStatusResponsePayload is the inner response payload for a
// control_request{subtype:"mcp_status"} ack. `mcpServers` is the only key
// QueryMCPStatus decodes, and an EMPTY response object made the whole
// surface render blank while looking successful — so the mock names two
// servers whose statuses differ on purpose.
//
// Only the keys the app projects are here (`name`, `status`, `scope`,
// `error`, `tools[].name`); `config` is deliberately absent, matching the
// rule that says it must never be decoded because it can carry live
// tokens. The needs-auth row is what makes the sign-in affordance
// reachable at all under harness.
const claudeMCPStatusResponsePayload = `{"mcpServers":[` +
	`{"name":"mock-fs","status":"connected","scope":"user","tools":[{"name":"read_file"},{"name":"write_file"}]},` +
	`{"name":"plugin:mock:oauth","status":"needs-auth","scope":"user","error":"Server requires authentication","tools":[]}]}`

// claudeMCPAuthenticateResponsePayload is the inner response payload for
// a control_request{subtype:"mcp_authenticate"} ack — the BROWSER-HOP
// success body of the two the CLI produces (2.1.237), the one carrying an
// authUrl. AuthenticateMCP fails a success response with no payload at
// all ("success response carried no payload"), so the old empty ack made
// MCP sign-in fail in the harness no matter what the app did.
//
// The settled-without-a-hop body (`{"requiresUserAction":false}`) is the
// other legal answer; a scenario that wants it writes the
// control_response itself.
const claudeMCPAuthenticateResponsePayload = `{"authUrl":"https://mock.agent-overflow.test/oauth/authorize?state=mock","requiresUserAction":true}`

// claudeControlRequestKeys is the required-key set of every
// control_request subtype AO sends, matching the CLI's own destructures
// as pinned by internal/provider/claude's TestControlRequestWireKeys.
//
// The mock VALIDATES against it rather than blind-acking, because the
// real CLI's failure mode for a mis-spelled key is invisible: it
// destructures what it wants off `request`, never validates the object,
// and an unknown key is silently dropped so the field reads `undefined`.
// That is exactly how `server_name` shipped for months where the CLI
// reads `serverName`, answering "Server not found: undefined" for every
// server. A mock that acks anything cannot catch the next one; a mock
// that names the missing key catches it in the failing test's message.
//
// `subtype` itself is not listed — it is how the request was routed here.
var claudeControlRequestKeys = map[string][]string{
	"mcp_status":              nil,
	"mcp_authenticate":        {"serverName"},
	"mcp_toggle":              {"serverName", "enabled"},
	"mcp_reconnect":           {"serverName"},
	"mcp_set_servers":         {"servers"},
	"mcp_oauth_callback_url":  {"serverName", "callbackUrl"},
	"set_model":               {"model"},
	"set_permission_mode":     {"mode"},
	"stop_task":               {"task_id"},
	"background_tasks":        nil,
	"initialize":              nil,
	"get_context_usage":       nil,
	"get_settings":            nil,
	"interrupt":               nil,
	"set_max_thinking_tokens": nil,
}

// claudeControlAckPayloads is the success payload each subtype answers
// with. A subtype absent from this map (but present in
// claudeControlRequestKeys) answers a bare `{}`, which is what the CLI
// itself returns for the apply-style requests — set_model, mcp_toggle
// and friends all answer `{subtype:"success"}` with no body, and their
// callers only interpret success-vs-error. The interrupt ack carries the
// uuids of queued async user messages the interrupt cancelled
// (interrupt_receipt_v1, claude-wire.md); this mock queues none.
var claudeControlAckPayloads = map[string]string{
	"interrupt":         `{"still_queued":[]}`,
	"get_context_usage": claudeContextUsageResponsePayload,
	"background_tasks":  claudeBackgroundTasksResponsePayload,
	"mcp_status":        claudeMCPStatusResponsePayload,
	"mcp_authenticate":  claudeMCPAuthenticateResponsePayload,
}

// writeClaudeControlAck answers an inbound control_request, subtype-aware
// and strict: the request's required keys are checked against the real
// wire shape and a mismatch answers an ERROR control_response naming the
// offending key.
//
// The ack is the whole answer for background_tasks: the CLI's follow-up
// `system/task_updated {patch:{is_backgrounded:true}}` (and the level set
// that rides with it) is scenario-authored, because only the scenario
// knows which task_id it started.
//
// An UNKNOWN subtype keeps the permissive `{}` ack and logs — forward
// compatibility, since the app gaining a control_request the mock has
// never heard of must not turn into a harness failure with no diagnosis.
// The moment such a subtype gets a caller worth testing it earns a row in
// claudeControlRequestKeys.
func writeClaudeControlAck(w *lineWriter, requestID, subtype string, request json.RawMessage) {
	required, known := claudeControlRequestKeys[subtype]
	if !known {
		log.Printf("claude: control_request subtype %q is unknown to this mock; acking permissively", subtype)
		writeClaudeControlSuccess(w, requestID, "{}")
		return
	}
	if missing := missingControlRequestKeys(request, required); missing != "" {
		writeClaudeControlError(w, requestID, fmt.Sprintf(
			"control_request %s: %s — this mock validates the request against the CLI's own destructure "+
				"(see internal/provider/claude TestControlRequestWireKeys); a key the CLI does not read is "+
				"silently dropped by the real binary and reads as undefined", subtype, missing))
		return
	}
	payload, ok := claudeControlAckPayloads[subtype]
	switch {
	case subtype == "initialize":
		payload = claudeInitializeResponsePayload()
	case !ok:
		payload = "{}"
	}
	writeClaudeControlSuccess(w, requestID, payload)
}

// missingControlRequestKeys returns a human sentence naming the first
// required key the request does not carry, or "" when every one is
// present. An unparseable request object is itself the answer.
func missingControlRequestKeys(request json.RawMessage, required []string) string {
	if len(required) == 0 {
		return ""
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(request, &fields); err != nil {
		return fmt.Sprintf("request object is not readable (%v)", err)
	}
	for _, key := range required {
		if _, ok := fields[key]; !ok {
			return fmt.Sprintf("missing required key %q (request carried %s)", key, strings.Join(slices.Sorted(maps.Keys(fields)), ", "))
		}
	}
	return ""
}

// claudeStopTaskID is the task a stop_task request names, or "" for a
// request the ack's key check refuses.
func claudeStopTaskID(request json.RawMessage) string {
	var fields struct {
		TaskID string `json:"task_id"`
	}
	if json.Unmarshal(request, &fields) != nil {
		return ""
	}
	return fields.TaskID
}

func writeClaudeControlSuccess(w *lineWriter, requestID, payload string) {
	w.writeLine(fmt.Sprintf(
		`{"type":"control_response","response":{"subtype":"success","request_id":%s,"response":%s}}`,
		mustJSON(requestID), payload), 0, 0)
}

// writeClaudeControlError answers with the CLI's error control_response
// shape — `subtype:"error"` plus `error` — which is what
// session_control.go's reader turns into the caller's error message.
func writeClaudeControlError(w *lineWriter, requestID, message string) {
	writeClaudeControlErrorCode(w, requestID, message, "")
}

// writeClaudeControlErrorCode adds the `error_code` the CLI names beside
// some refusals (set_permission_mode's "auto_mode_model"); empty omits it.
// The line leads with `"type":"control_response"` as the CLI's does: AO
// routes control responses by that prefix.
func writeClaudeControlErrorCode(w *lineWriter, requestID, message, code string) {
	log.Printf("claude: refusing control_request: %s", message)
	// Struct fields marshal in declaration order, so "type" leads.
	type controlError struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Error     string `json:"error"`
		ErrorCode string `json:"error_code,omitempty"`
	}
	w.writeLine(mustJSON(struct {
		Type     string       `json:"type"`
		Response controlError `json:"response"`
	}{
		Type:     "control_response",
		Response: controlError{Subtype: "error", RequestID: requestID, Error: message, ErrorCode: code},
	}), 0, 0)
}

// sendApproval emits a CanUseTool control_request and registers a
// waiter for the app's control_response (routed by request_id in
// handleLine).
//
// An interrupt that lands while the request is outstanding abandons it the
// way the real CLI does (claude 2.1.261, structuredIO.ts): the abort writes
// a `control_cancel_request` naming the request id, and the CLI never waits
// for an answer to it. The app clears its pending prompt on that line, so
// a scenario that is interrupted mid-approval leaves no prompt behind.
func (a *claudeAdapter) sendApproval(step *scenario.ApprovalStep, vars scenario.Vars) (<-chan approvalAnswer, func(bool), error) {
	a.mu.Lock()
	a.seq++
	requestID := fmt.Sprintf("mock-req-%d", a.seq)
	ch := make(chan approvalAnswer, 1)
	a.waiters[requestID] = ch
	a.mu.Unlock()

	cancel := func(abandoned bool) {
		a.mu.Lock()
		delete(a.waiters, requestID)
		a.mu.Unlock()
		if abandoned {
			a.w.writeLine(fmt.Sprintf(`{"type":"control_cancel_request","request_id":%s}`, mustJSON(requestID)), 0, 0)
		}
	}

	input := json.RawMessage(vars.Substitute(string(step.Input)))
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage("{}")
	}
	request := map[string]any{
		"subtype":   "can_use_tool",
		"tool_name": step.ToolName,
		"input":     input,
	}
	// Correlation fields, emitted only when the scenario names them —
	// their ABSENCE is the real CLI's main-agent shape, so defaulting
	// them would make every scenario's prompt look like a subagent's.
	if id := strings.TrimSpace(vars.Substitute(step.ToolUseID)); id != "" {
		request["tool_use_id"] = id
	}
	if id := strings.TrimSpace(vars.Substitute(step.AgentID)); id != "" {
		request["agent_id"] = id
	}
	msg := map[string]any{
		"type":       "control_request",
		"request_id": requestID,
		"request":    request,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		cancel(false)
		return nil, nil, fmt.Errorf("marshal can_use_tool request: %w", err)
	}
	a.w.writeLine(string(data), 0, 0)
	return ch, cancel, nil
}

func (a *claudeAdapter) deliverDecision(requestID string, answer approvalAnswer) {
	a.mu.Lock()
	ch, ok := a.waiters[requestID]
	if ok {
		delete(a.waiters, requestID)
	}
	a.mu.Unlock()
	if !ok {
		log.Printf("claude: control_response for unknown request_id %q (ignored)", requestID)
		return
	}
	ch <- answer
}

// mustJSON marshals a plain value that cannot fail (strings, numbers).
func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		log.Fatalf("marshal %v: %v", v, err)
	}
	return string(data)
}
