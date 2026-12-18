package main

import (
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"agent-overflow/internal/harness/control"
	"agent-overflow/internal/harness/scenario"
)

// codexApprovalIDBase starts mock-originated server-request ids far
// from the app's own request counter (which starts at 1) so wire logs
// stay unambiguous. Correlation doesn't need it — requests and
// responses travel in opposite directions — but readable captures do.
const codexApprovalIDBase = 1_000_000

// codexAdapter speaks the Codex app-server's line-delimited JSON-RPC
// 2.0: app requests are answered from scenario response templates
// (turn/start additionally triggers the matching scenario turn), app
// responses resolve the approval requests this mock originated, and
// app notifications are ignored.
type codexAdapter struct {
	e         *engine
	w         *lineWriter
	responses map[string]string // method → full response template

	mu          sync.Mutex
	waiters     map[int64]chan approvalAnswer // approval rpc id → decision
	approvalSeq atomic.Int64
	// forkSeq numbers `thread/fork` answers so two forks of the same
	// mock thread never claim the same id.
	forkSeq atomic.Int64
	// configReported is set once this process posted its session config.
	configReported atomic.Bool
	// queue backs the provider-owned user-message queue (`thread/queue/*`,
	// codex >= 0.148) that `list` and `delete` answer over. Guarded by mu.
	// Nothing fills it — `add` is a tripwire. See codex_queue.go.
	queue []codexQueueEntry
	// forkTurns backs metadata-only `thread/turns/list` reads for threads this
	// process forked. ForkAt excludes response turns and validates its anchor
	// through that read, so the harness must preserve the new thread's tail.
	// Guarded by mu.
	forkTurns map[string][]string
	// steerSeq numbers the `userMessage` echo each `turn/steer` produces, so
	// several steers inside one turn never share an item id.
	steerSeq atomic.Int64
	// endedTurn is the id of the turn whose turn/completed was last
	// written. Guarded by the writer's lock (noteTurnEnd).
	endedTurn string
	// terminals follows the background terminals this process announced,
	// for the background terminal RPCs. Guarded by the writer's lock
	// (codex_terminals.go).
	terminals codexTerminalLedger
	// historyMode is the thread's persisted history contract
	// ("legacy" / "paginated"), decided at thread/start and merely echoed
	// on thread/resume. It gates `thread/revert`. See codex_revert.go.
	historyMode string
	// resumedThread records that this connection joined an EXISTING
	// thread, so turns it never ran are history rather than nonsense.
	// See codex_revert.go#anchorIsCuttable.
	resumedThread bool
	// approvalsReviewer is the thread's reviewer ("user" / "auto_review"),
	// which thread/start and thread/resume answer with as upstream's
	// non-Option response field does. Guarded by mu.
	approvalsReviewer string
	// loadedThread records that this connection started or resumed a
	// thread at all. A connection that did neither is threadless: its
	// `thread/fork` reads the source out of the store, where every anchor
	// is history it can vouch for. See codex_writer_lock.go.
	loadedThread bool
	// writerLocks holds the cross-process writer locks this process took,
	// for its whole life, as upstream does. See codex_writer_lock.go.
	writerLocks []*os.File
	// mcpServers is `config.mcp_servers` as the app sent it on
	// thread/start or thread/resume: the endpoints an mcpCall step
	// calls. Guarded by mu; never reported or logged (the session_config
	// report carries names only).
	mcpServers map[string]json.RawMessage

	// keepHistory records each turn/start input in the thread store
	// (scenario.CodexOptions.KeepHistory, codex_revert.go).
	keepHistory           bool
	omitInterruptTerminal bool

	// sessionStart holds the trusted SessionStart hooks of the thread's
	// config, and pendingSessionStart the source a thread/start, a
	// thread/resume or a compaction queued them to run for at the next
	// opportunity (codex_session_start.go). Guarded by mu.
	sessionStart        []sessionStartHook
	pendingSessionStart string
	// promptHooks are the trusted UserPromptSubmit hooks of the same
	// config, run for each turn's input and each drained steer. Guarded by
	// mu.
	promptHooks []sessionStartHook
	// stopHooks are the trusted Stop hooks of the same config, run at each
	// end of a turn the model ended (codex_stop_hook.go). Guarded by mu.
	stopHooks []sessionStartHook

	// login is the account sign-in this connection is serving, if any. It
	// carries its own lock rather than sharing mu: its completion arrives on
	// the control-poll goroutine while account/login/* arrive on the stdin
	// one, and neither touches turn state. See codex_login.go.
	login codexLoginState
}

// mockCodexModelList is the default `model/list` answer. It is not optional
// detail: AO treats the app-server's live catalog as REPLACING its shipped one
// and a miss as authoritative (`CodexLiveModelCatalog`), so an empty answer
// means "this account has no codex models at all" — after which every
// explicit reasoning effort on a codex thread is refused and the model picker
// is blank. The list names the harness seed's own model
// (`app_harness_seed.go`) plus one current catalog slug, each with the effort
// menu the shipped catalog (internal/provider/models.go) gives it and the
// fast tier, so a harness session looks like an account that can actually
// run and a thread's effort is accepted the same way whether the live list
// has been fetched yet or not.
const mockCodexModelList = `{"data":[` +
	`{"model":"gpt-5.2-codex","displayName":"GPT 5.2 Codex (mock)","defaultReasoningEffort":"medium",` +
	`"supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"medium"},` +
	`{"reasoningEffort":"high"},{"reasoningEffort":"xhigh"}],` +
	`"serviceTiers":[{"id":"priority","name":"Fast","description":"mock fast tier"}]},` +
	`{"model":"gpt-5.6-sol","displayName":"GPT 5.6 Sol (mock)","defaultReasoningEffort":"low",` +
	`"supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"medium"},` +
	`{"reasoningEffort":"high"},{"reasoningEffort":"xhigh"},{"reasoningEffort":"max"},{"reasoningEffort":"ultra"}],` +
	`"serviceTiers":[{"id":"priority","name":"Fast","description":"mock fast tier"}]}],` +
	`"nextCursor":null}`

func newCodexAdapter(e *engine, w *lineWriter, opts *scenario.CodexOptions) *codexAdapter {
	// Built-in defaults cover the standard handshake; scenarios override
	// only what they need. Templates are full response lines with
	// ${REQUEST_ID} substituted verbatim (number or string id).
	responses := map[string]string{
		// The userAgent is what the app parses its VERSION off
		// (`app_server_version.go`), and several method gates fail closed
		// without it — thread/queue, thread/revert, thread-scoped usage, and
		// the >= 0.149 approval-policy remap. The mock answers `--version`
		// with 99.0.0 and says the same here, so a harness session behaves
		// like the newest supported app-server rather than an unknown one.
		// A scenario's `providerVersion` pins it LOWER, which is the only
		// way a spec can drive the fails-closed side of one of those gates
		// — the mock otherwise answers above every gate there is.
		"initialize": `{"jsonrpc":"2.0","id":${REQUEST_ID},"result":{"userAgent":"codex_cli_rs/` + e.providerVersion() + ` (mock; ao-mockprovider)"}}`,
		// ${HISTORY_MODE} is bound by respond(), not by a scenario: the
		// thread's history contract is decided by the thread/start params
		// (codex_revert.go), and it is what makes `thread/revert` available
		// or refused. ${APPROVALS_REVIEWER} is bound the same way, from the
		// reviewer the start or resume asked for (noteApprovalsReviewer).
		"thread/start":   `{"jsonrpc":"2.0","id":${REQUEST_ID},"result":{"thread":{"id":"${THREAD_ID}","historyMode":"${HISTORY_MODE}"},"approvalsReviewer":"${APPROVALS_REVIEWER}"}}`,
		"thread/resume":  `{"jsonrpc":"2.0","id":${REQUEST_ID},"result":{"thread":{"id":"${THREAD_ID}","historyMode":"${HISTORY_MODE}"},"approvalsReviewer":"${APPROVALS_REVIEWER}"}}`,
		"turn/start":     `{"jsonrpc":"2.0","id":${REQUEST_ID},"result":{"turn":{"id":"${TURN_ID}"}}}`,
		"turn/interrupt": `{"jsonrpc":"2.0","id":${REQUEST_ID},"result":{}}`,
		"model/list":     `{"jsonrpc":"2.0","id":${REQUEST_ID},"result":` + mockCodexModelList + `}`,
	}
	if opts != nil {
		for method, tmpl := range opts.Responses {
			responses[method] = tmpl
		}
	}
	a := &codexAdapter{
		e:         e,
		w:         w,
		responses: responses,
		waiters:   make(map[int64]chan approvalAnswer),
		forkTurns: make(map[string][]string),
	}
	a.keepHistory = opts != nil && opts.KeepHistory
	a.omitInterruptTerminal = opts != nil && opts.OmitInterruptTerminal
	a.approvalSeq.Store(codexApprovalIDBase)
	w.onLine(a.noteFrame)
	return a
}

func (a *codexAdapter) readStdin() {
	forEachStdinLine(a.handleLine)
	log.Printf("stdin closed; exiting")
	a.e.awaitExitDelay()
	a.e.terminate(0)
}

func (a *codexAdapter) handleLine(line []byte) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(line, &msg); err != nil {
		log.Printf("codex: malformed stdin line ignored: %v (line: %.200s)", err, line)
		return
	}
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case hasID && msg.Method != "":
		a.handleRequest(msg.ID, msg.Method, msg.Params)
	case hasID:
		a.handleResponse(msg.ID, msg.Result, msg.Error)
	case msg.Method != "":
		// Notifications ("initialized", ...) need no reply.
	default:
		log.Printf("codex: stdin line with neither id nor method (ignored): %.200s", line)
	}
}

func (a *codexAdapter) handleRequest(id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "initialize":
		// The handshake response is what proves the app-server is up, so
		// it is where a scenario's startupGate holds.
		a.e.awaitStartup()
		a.respond(id, method, a.e.currentVars())
	case "thread/start":
		// Codex carries its permission configuration in the thread/start
		// params rather than argv, so this is the earliest observable point.
		// Reported before the response so a test that waits on the config
		// cannot see the session make progress first.
		a.reportSessionConfig(params, false)
		a.noteMCPServers(params)
		// The history contract is settled here and nowhere else — a resume
		// can only report what the thread already is.
		a.noteThreadStart(params)
		a.noteApprovalsReviewer(params, false)
		a.noteSessionStartHooks(params, "startup")
		a.markThreadLoaded()
		a.respond(id, method, a.e.currentVars())
	case "thread/resume":
		// A resume carries the same config bag as a start, and its MCP
		// endpoints are freshly minted per session: take them here too.
		a.noteMCPServers(params)
		// Echo the requested thread id and rebind ${THREAD_ID} to it.
		if tid := readParamString(params, "threadId"); tid != "" {
			// The one refusal a resume has: the thread is loaded in
			// another live process. Raised before anything here changes,
			// as upstream refuses before the thread is loaded.
			if err := a.takeThreadWriter(tid, false); err != nil {
				a.writeRPCError(id, -32600, err.Error())
				return
			}
			a.e.setThreadID(tid)
		}
		a.noteThreadResume(a.e.currentVars()["THREAD_ID"])
		// A process that only resumes reports what the resume asked for;
		// one that started a thread first keeps that start's report.
		if !a.configReported.Load() {
			a.reportSessionConfig(params, true)
		}
		a.reportResumedHistory(a.e.currentVars()["THREAD_ID"])
		a.noteApprovalsReviewer(params, true)
		a.noteSessionStartHooks(params, "resume")
		a.markThreadLoaded()
		a.respond(id, method, a.e.currentVars())
	case "turn/start":
		// The app-server validates outputSchema per turn rather than at spawn,
		// so the check lands here; see rejectInvalidOutputSchema.
		if schema := readParamRaw(params, "outputSchema"); len(schema) > 0 {
			rejectInvalidOutputSchema("outputSchema", schema)
		}
		// Response first (real server order), then the turn's steps
		// stream as notifications from the engine goroutine.
		n, vars := a.e.beginTurn()
		input := codexInputText(params)
		// Bind the turn's own text AND the caller's correlation handle so a
		// scenario can echo the `userMessage` item a real app-server emits for
		// every turn. Without the echo an app's pending-send correlation never
		// resolves. Without the `clientId` on it, an app that registered the
		// send BY client id (which AO does for every codex turn) cannot
		// consume the entry at all — the echo is provably not that entry's, so
		// it skips it and the message persists as injected provider context.
		a.e.setTurnVars(n, scenario.Vars{
			"USER_INPUT": input,
			"CLIENT_ID":  readParamString(params, "clientUserMessageId"),
		})
		a.e.rep.report(control.Report{
			Kind: control.ReportUserInput, Turn: n,
			Input: input, SessionRef: vars["THREAD_ID"],
		})
		if a.keepHistory {
			recordHistoryInput(vars["THREAD_ID"], input)
		}
		a.respond(id, method, vars)
		a.e.enqueueTurn(n)
	case "turn/steer":
		// Upstream refuses a steer once the turn it would join has ended
		// (SteerInputError::NoActiveTurn, -32600), and the app answers that
		// race by opening a fresh turn. The turn has ended once its
		// turn/completed is on the wire, so the check and the lines it leads
		// to are written under the writer's lock: an accepted steer's echo
		// always precedes its turn's completion.
		turn, vars, live := a.e.currentTurn(), a.e.currentVars(), a.e.turnLive()
		expected := readParamString(params, "expectedTurnId")
		accepted := false
		a.w.locked(func(write func(string)) {
			if !live || expected == a.endedTurn {
				write(rpcErrorLine(id, -32600, "no active turn to steer"))
				return
			}
			write(a.responseLine(id, method, vars))
			if a.refuses(method) {
				// A scenario whose template answers the steer with an error
				// (a review or a compaction turn: activeTurnNotSteerable)
				// refuses it: the input reaches no turn, so nothing reports
				// or echoes it.
				return
			}
			write(steeredUserMessageLine(params, vars, a.steerSeq.Add(1)))
			accepted = true
		})
		if !accepted {
			return
		}
		// A steer is user text reaching the provider mid-turn. It reports on
		// the same surface as a turn/start's input — a test asserting what the
		// provider received must not have to know which path the app took —
		// and carries the already-running turn's number, because a steer
		// starts no scenario turn of its own. The response template stays the
		// generic empty result the default branch would have produced.
		a.e.rep.report(control.Report{
			Kind: control.ReportUserInput, Turn: turn,
			Input: codexInputText(params), SessionRef: vars["THREAD_ID"],
		})
		a.runPromptHooks(vars, codexInputText(params))
	case "thread/inject_items":
		a.injectItems(id, params)
	case "thread/fork":
		a.forkThread(id, params)
	case "thread/revert":
		a.revertThread(id, params)
	case "turn/interrupt":
		// The real app-server replies when TurnAborted arrives, immediately
		// before publishing turn/completed{status:interrupted}. Preserve that
		// observable order while the engine owns the shared abort behavior.
		a.respond(id, method, a.e.currentVars())
		if a.omitInterruptTerminal {
			return
		}
		a.e.interruptTurn(readParamString(params, "turnId"))
	case "thread/unsubscribe":
		tid := readParamString(params, "threadId")
		if tid == "" {
			tid = a.e.currentVars()["THREAD_ID"]
		}
		a.writeRPCResult(id, `{}`)
		a.w.writeLine(mustJSON(map[string]any{
			"jsonrpc": "2.0",
			"method":  "thread/closed",
			"params":  map[string]any{"threadId": tid},
		}), 0, 0)
	default:
		if a.handleQueueRequest(id, method, params) {
			return
		}
		if a.handleLoginRequest(id, method, params) {
			return
		}
		// A scenario's own response template is the most specific
		// statement there is and wins over everything below.
		if _, scripted := a.responses[method]; scripted {
			a.respond(id, method, a.e.currentVars())
			return
		}
		if a.handleReadRequest(id, method, params) {
			return
		}
		if a.handleResetRequest(id, method, params) {
			return
		}
		if a.handleTerminalRequest(id, method, params) {
			return
		}
		// -32601, not `{"result":{}}`. An empty success is a LIE that no
		// real app-server tells, and it defeated the app's own fallback
		// machinery: codex.IsMethodUnsupported keys on this code, so under
		// the old default it could never fire and every optional surface
		// (thread compaction, review, config writes, MCP OAuth) reported
		// success against a server that had done nothing. The honest answer
		// exercises those fallback branches.
		log.Printf("codex: request method %q is not implemented by this mock; answering -32601", method)
		a.writeRPCError(id, -32601, fmt.Sprintf("Method not found: %s", method))
	}
}

// handleReadRequest answers the READ-shaped methods the app calls as a
// matter of course — the ones a default harness session needs answered
// for the UI to render at all. Each answer is minimal but REAL: it
// decodes cleanly through the app's own decoder for that method, and an
// empty collection is a truthful answer rather than a placeholder.
//
// What is deliberately NOT here stays -32601: the optional and newer
// surfaces (thread/compact/start, review/start, config/batchWrite,
// config/mcpServer/reload, mcpServer/oauth/login). "This build does not
// have it" is a real thing for an app-server to say, and those are exactly
// the branches worth exercising in a harness. The background terminal
// list/terminate/clean set answers from the terminals this process
// announced, in the captured shapes (codex_terminals.go).
//
// Returns false when the method is not one of them.
func (a *codexAdapter) handleReadRequest(id json.RawMessage, method string, params json.RawMessage) bool {
	if method == "thread/turns/list" {
		threadID := readParamString(params, "threadId")
		a.mu.Lock()
		turnIDs := append([]string(nil), a.forkTurns[threadID]...)
		a.mu.Unlock()
		offset, _ := strconv.Atoi(readParamString(params, "cursor"))
		if offset < 0 || offset > len(turnIDs) {
			offset = 0
		}
		limit := readParamInt(params, "limit")
		if limit <= 0 || limit > len(turnIDs)-offset {
			limit = len(turnIDs) - offset
		}
		data := make([]map[string]any, 0, limit)
		for i := offset; i < offset+limit; i++ {
			data = append(data, map[string]any{"id": turnIDs[len(turnIDs)-1-i]})
		}
		var nextCursor any
		if next := offset + limit; next < len(turnIDs) {
			nextCursor = strconv.Itoa(next)
		}
		a.w.writeLine(mustJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  map[string]any{"data": data, "nextCursor": nextCursor},
		}), 0, 0)
		return true
	}
	var result string
	switch method {
	case "account/read":
		// provider.AccountInfo comes off
		// `account.{type,email,planType,workspaceName}` (no workspace here);
		// a response with no `account` decodes to a zero AccountInfo,
		// which is how "signed out" would read.
		result = `{"account":{"type":"chatgpt","email":"mock@agent-overflow.test","planType":"pro"}}`
	case "account/rateLimits/read":
		// The ACCOUNT PROBE's one call, so a -32601 here fails every
		// identity read the app makes — adoption after a sign-in, the
		// startup reconcile, the settings refresh. `rateLimits.planType`
		// is all `extractAccountInfoFromRateLimits` reads.
		//
		// No `primary`/`secondary` windows, deliberately: those carry an
		// absolute `resetsAt`, and a hardcoded one is either in the past
		// (a ring the app must then treat as expired) or a date this file
		// outlives. A plan with no window reported yet is a real state,
		// and it is the one that invents nothing.
		//
		// The harness may seed a 5-hour window and the earned resets for
		// the credential's account (codex_resets.go): the window resets five
		// hours after the read, and `rateLimitResetCredits` is null when no
		// resets are set, as the backend answers for an account without any.
		result = `{"rateLimits":` + mockRateLimits() + `,"rateLimitResetCredits":` + mockResetSummary() + `}`
	case "account/usage/read":
		// `summary` + `dailyUsageBuckets` are the two keys the decoder
		// reads; every summary field is a pointer, so an empty summary is
		// a legal "this build reports no lifetime numbers".
		result = `{"summary":{},"dailyUsageBuckets":[]}`
	case "thread/read":
		// `thread.status.type` is REQUIRED by decodeProbeResponse — it
		// errors on an absent one — so the reconcile probe needs a real
		// status here or every reopen reports a broken session.
		// agentNickname/agentRole stay absent: those name a COLLAB CHILD
		// thread, and claiming them for the root thread would make every
		// harness thread look like someone's subagent.
		result = `{"thread":{"id":"${THREAD_ID}","status":{"type":"idle","activeFlags":[]}}}`
	case "thread/settings/update", "thread/memoryMode/set":
		// Upstream answers a bare result; the app only checks for an error.
		result = `{}`
	case "skills/list":
		// One entry per requested cwd would be more faithful, but the
		// params carry the cwd list and an EMPTY data array is already a
		// complete answer ("no skills visible"), which is what a workspace
		// with no SKILL.md files really returns.
		result = `{"data":[]}`
	case "config/read":
		// `config.review_model` is the only key any caller reads, and an
		// absent one means "fall back to the turn's model" — a real
		// configuration, not a gap.
		result = `{"config":{}}`
	case "mcpServerStatus/list":
		result = `{"data":[],"nextCursor":null}`
	case "thread/list":
		// A resumed session lists its descendants (collab_discovery.go).
		// The mock spawns no collab children of its own, so the list is
		// empty, and a null cursor ends the walk on the first page.
		result = `{"data":[],"nextCursor":null}`
	default:
		return false
	}
	vars := a.e.currentVars()
	sub := make(scenario.Vars, len(vars)+1)
	for k, v := range vars {
		sub[k] = v
	}
	sub["REQUEST_ID"] = string(id)
	a.w.writeLine(sub.Substitute(`{"jsonrpc":"2.0","id":${REQUEST_ID},"result":`+result+`}`), 0, 0)
	return true
}

// forkThread answers `thread/fork` with a new thread id and records the turn
// tail for `thread/turns/list`. It includes turns in the response only when
// the caller did not set `excludeTurns`. `lastTurnId` is inclusive; ABSENT
// copies every turn, which is exactly what a mid-turn tail fork sends. A
// `lastTurnId` naming the IN-PROGRESS turn is refused
// with a JSON-RPC error, matching codex 0.147.0 — that refusal is the
// whole reason AO normalises such an anchor to a tail fork, so the mock
// has to be able to produce it rather than quietly full-forking.
//
// A scenario that declares its own `thread/fork` response template still
// wins; this synthesis only fills the default.
func (a *codexAdapter) forkThread(id json.RawMessage, params json.RawMessage) {
	anchor := readParamString(params, "lastTurnId")
	// The source is the one the request names. A threadless process (the
	// app cuts every fork on one) has no thread of its own to fall back to,
	// so ${THREAD_ID} there is only the scenario's seed.
	source := readParamString(params, "threadId")
	if source == "" {
		source = a.e.currentVars()["THREAD_ID"]
	}
	// Reported before the answer, like thread/revert's, and before the
	// scripted-response branch: the two cuts are alternatives chosen by a
	// version + history-mode gate, so a test asserting the choice must be
	// able to see the one that WAS taken.
	a.e.rep.report(control.Report{
		Kind:       control.ReportHistoryCut,
		Detail:     "thread/fork",
		Input:      anchor,
		SessionRef: source,
	})
	if _, scripted := a.responses["thread/fork"]; scripted {
		a.respond(id, "thread/fork", a.e.currentVars())
		return
	}
	turnIDs, ok := a.e.forkedTurnIDs(anchor)
	if !ok {
		if !a.forkAnchorIsCuttable(anchor) {
			a.writeRPCError(id, -32602, fmt.Sprintf(
				"thread/fork: lastTurnId %q is unknown or names the in-progress turn", anchor))
			return
		}
		// An anchor from before this process resumed the thread. A real
		// app-server reads those turns out of the rollout; the mock has
		// none, so it answers with the only turn it can name — the anchor
		// itself, as the last surviving turn, which is the one property
		// ForkAt validates.
		turnIDs = []string{anchor}
	}
	turns := make([]map[string]any, 0, len(turnIDs))
	for _, turnID := range turnIDs {
		turns = append(turns, map[string]any{"id": turnID})
	}
	// Unique across processes, as upstream's fresh thread ids are: two
	// mock processes fork the same seed id, and the child's writer lock
	// below is keyed by the id.
	forked := fmt.Sprintf("%s-fork-%d-%s", source, a.forkSeq.Add(1), randomHex(2))
	// The child is loaded HERE, in the process that answered, and stays
	// this process's for its life: another process resuming it is refused
	// until this one exits. This is what makes cutting a fork on a live
	// source session a bug the harness can see.
	if err := a.takeThreadWriter(forked, true); err != nil {
		a.writeRPCError(id, -32600, err.Error())
		return
	}
	a.mu.Lock()
	a.forkTurns[forked] = append([]string(nil), turnIDs...)
	a.mu.Unlock()
	if readParamBool(params, "excludeTurns") {
		turns = turns[:0]
	}
	a.w.writeLine(mustJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  map[string]any{"thread": map[string]any{"id": forked, "turns": turns}},
	}), 0, 0)
}

// writeRPCResult answers one request with a result body written verbatim.
// The scenario-template path (respond) is for methods a scenario may override;
// this is for the ones the adapter answers from its own state.
func (a *codexAdapter) writeRPCResult(id json.RawMessage, result string) {
	a.w.writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, id, result), 0, 0)
}

func (a *codexAdapter) writeRPCError(id json.RawMessage, code int, message string) {
	a.w.writeLine(rpcErrorLine(id, code, message), 0, 0)
}

func rpcErrorLine(id json.RawMessage, code int, message string) string {
	return mustJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
}

// noteFrame is the writer's observer, so it runs under the write lock in
// wire order.
func (a *codexAdapter) noteFrame(line string) {
	a.noteTurnEnd(line)
	a.terminals.observe(line)
}

// noteTurnEnd records the turn whose turn/completed was last written.
func (a *codexAdapter) noteTurnEnd(line string) {
	if !strings.Contains(line, `"method":"turn/completed"`) {
		return
	}
	var frame struct {
		Params struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		} `json:"params"`
	}
	if json.Unmarshal([]byte(line), &frame) == nil {
		a.endedTurn = frame.Params.Turn.ID
	}
}

func (a *codexAdapter) sendInterruptedTurn(vars scenario.Vars) {
	a.w.writeLine(mustJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  "turn/completed",
		"params": map[string]any{
			"threadId": vars["THREAD_ID"],
			"turn": map[string]any{
				"id": vars["TURN_ID"], "items": []any{}, "status": "interrupted", "error": nil,
			},
		},
	}), 0, 0)
}

func (a *codexAdapter) respond(id json.RawMessage, method string, vars scenario.Vars) {
	a.w.writeLine(a.responseLine(id, method, vars), 0, 0)
}

// responseLine is the response respond writes.
func (a *codexAdapter) responseLine(id json.RawMessage, method string, vars scenario.Vars) string {
	tmpl, ok := a.responses[method]
	if !ok {
		tmpl = `{"jsonrpc":"2.0","id":${REQUEST_ID},"result":{}}`
	}
	sub := make(scenario.Vars, len(vars)+1)
	for k, v := range vars {
		sub[k] = v
	}
	sub["REQUEST_ID"] = string(id)
	sub["HISTORY_MODE"] = a.currentHistoryMode()
	sub["APPROVALS_REVIEWER"] = a.currentApprovalsReviewer()
	return sub.Substitute(tmpl)
}

// noteApprovalsReviewer takes the reviewer a thread/start or thread/resume
// asks for. An omitted one is the config default, "user", except on a
// resume of the thread this connection already loaded, which keeps its
// reviewer (docs/references/codex-wire.md, approvalsReviewer).
func (a *codexAdapter) noteApprovalsReviewer(params json.RawMessage, resume bool) {
	requested := readParamString(params, "approvalsReviewer")
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case requested != "":
		a.approvalsReviewer = requested
	case !resume || !a.loadedThread:
		a.approvalsReviewer = ""
	}
}

// currentApprovalsReviewer is the reviewer the thread runs with.
func (a *codexAdapter) currentApprovalsReviewer() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.approvalsReviewer == "" {
		return "user"
	}
	return a.approvalsReviewer
}

// refuses reports whether the scenario's response template for method is a
// JSON-RPC error.
func (a *codexAdapter) refuses(method string) bool {
	tmpl, ok := a.responses[method]
	if !ok {
		return false
	}
	var reply struct {
		Error json.RawMessage `json:"error"`
	}
	line := scenario.Vars{"REQUEST_ID": "0"}.Substitute(tmpl)
	return json.Unmarshal([]byte(line), &reply) == nil && len(reply.Error) > 0
}

// handleResponse routes an app response (to one of OUR approval
// requests) to the waiting approval step.
func (a *codexAdapter) handleResponse(id json.RawMessage, result, errRaw json.RawMessage) {
	var rpcID int64
	if err := json.Unmarshal(id, &rpcID); err != nil {
		log.Printf("codex: response with non-integer id %s (ignored)", id)
		return
	}
	a.mu.Lock()
	ch, ok := a.waiters[rpcID]
	if ok {
		delete(a.waiters, rpcID)
	}
	a.mu.Unlock()
	if !ok {
		log.Printf("codex: response for unknown id %d (ignored)", rpcID)
		return
	}
	ch <- approvalAnswer{allow: codexDecisionAllows(result, errRaw), response: string(result)}
}

// codexDecisionAllows interprets the app's approval answer. The normal
// shape is {"decision":"accept"|"acceptForSession"|"decline"|"cancel"}
// (internal/provider/codex/approval.go); permission grants use
// {scope, permissions}; MCP elicitation uses {action}; a requestUserInput
// answer is {answers}, an allow when it answers anything; drains arrive
// as a JSON-RPC error with data.reason "turnTransition" — a deny.
func codexDecisionAllows(result, errRaw json.RawMessage) bool {
	if len(errRaw) > 0 && string(errRaw) != "null" {
		return false
	}
	var body struct {
		Decision string          `json:"decision"`
		Action   string          `json:"action"`
		Scope    string          `json:"scope"`
		Answers  json.RawMessage `json:"answers"`
	}
	if len(result) > 0 {
		if err := json.Unmarshal(result, &body); err != nil {
			slog.Warn("cmd/ao-mockprovider: decode codex JSON", "error", err)
		}
	}
	switch {
	case strings.HasPrefix(body.Decision, "accept"):
		return true
	case len(body.Answers) > 0 && string(body.Answers) != "null" && string(body.Answers) != "{}":
		// A requestUserInput answer: the question was answered.
		return true
	case body.Decision != "":
		return false
	case body.Action == "accept":
		return true
	case body.Scope != "":
		return true
	}
	return false
}

// sendApproval emits a command-approval server request (Codex approvals
// are requests FROM the server carrying a JSON-RPC id; the app answers
// with a response we correlate by that id).
func (a *codexAdapter) sendApproval(step *scenario.ApprovalStep, vars scenario.Vars) (<-chan approvalAnswer, func(bool), error) {
	rpcID := a.approvalSeq.Add(1)
	ch := make(chan approvalAnswer, 1)
	a.mu.Lock()
	a.waiters[rpcID] = ch
	a.mu.Unlock()

	// The app-server answers an abandoned request through turn/interrupt,
	// so an abandoned approval writes nothing here.
	cancel := func(bool) {
		a.mu.Lock()
		delete(a.waiters, rpcID)
		a.mu.Unlock()
	}

	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      rpcID,
		"method":  "item/commandExecution/requestApproval",
		"params": map[string]any{
			"threadId": vars["THREAD_ID"],
			"turnId":   vars["TURN_ID"],
			"itemId":   fmt.Sprintf("approval-%d", rpcID),
			"command":  approvalCommandString(step, vars),
		},
	}
	// AskUserQuestion is Claude's question tool; on Codex the same step asks
	// through requestUserInput with the step's questions, so one scenario
	// raises a question on either provider.
	if step.ToolName == "AskUserQuestion" {
		var input struct {
			Questions json.RawMessage `json:"questions"`
		}
		if err := json.Unmarshal([]byte(vars.Substitute(string(step.Input))), &input); err != nil || len(input.Questions) == 0 {
			cancel(false)
			return nil, nil, fmt.Errorf("AskUserQuestion step needs input.questions: %v", err)
		}
		msg["method"] = "item/tool/requestUserInput"
		msg["params"] = map[string]any{
			"threadId":  vars["THREAD_ID"],
			"turnId":    vars["TURN_ID"],
			"itemId":    fmt.Sprintf("question-%d", rpcID),
			"questions": input.Questions,
		}
	}
	data, err := json.Marshal(msg)
	if err != nil {
		cancel(false)
		return nil, nil, fmt.Errorf("marshal approval request: %w", err)
	}
	a.w.writeLine(string(data), 0, 0)
	return ch, cancel, nil
}

// approvalCommandString derives the `command` param the app surfaces:
// Input's "command" field, a bare JSON string Input, or the tool name.
func approvalCommandString(step *scenario.ApprovalStep, vars scenario.Vars) string {
	if len(step.Input) > 0 {
		raw := []byte(vars.Substitute(string(step.Input)))
		var obj struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(raw, &obj) == nil && obj.Command != "" {
			return obj.Command
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return s
		}
	}
	return step.ToolName
}

// steeredUserMessageLine is the `userMessage` item a real app-server emits
// when a steer lands in the running turn; seq numbers its item id.
//
// The ADAPTER owns this one, not a scenario step, for the same reason the
// queue's dispatched echo used to be adapter-owned: the text and the
// `clientId` exist only at steer time, so no scenario file could name them. It
// is also the half of the steer contract the app cannot work without — a steer
// registers its pending send BY client id, so an echo that never arrives (or
// arrives without the id) leaves the message rendering as injected provider
// context instead of the user's own.
//
// The item id counts steers rather than reusing the turn's, because several
// steers can land in one turn and two items sharing an id is a shape no
// app-server produces.
func steeredUserMessageLine(params json.RawMessage, vars scenario.Vars, seq int64) string {
	item := map[string]any{
		"type":    "userMessage",
		"id":      fmt.Sprintf("umsg-steer-%d", seq),
		"status":  "completed",
		"content": []any{map[string]any{"type": "text", "text": codexInputText(params)}},
	}
	if clientID := readParamString(params, "clientUserMessageId"); clientID != "" {
		item["clientId"] = clientID
	}
	return mustJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  "item/completed",
		"params": map[string]any{
			"threadId": vars["THREAD_ID"],
			"turnId":   vars["TURN_ID"],
			"item":     item,
		},
	})
}

// codexInputText joins the text of a turn/start or turn/steer `input` vec in
// wire order (localImage entries contribute nothing), which is the text the
// app actually sent. An unrecognised shape reports empty rather than guessing.
func codexInputText(params json.RawMessage) string {
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(readParamRaw(params, "input"), &items) != nil {
		return ""
	}
	var parts []string
	for _, item := range items {
		if item.Type == "text" {
			parts = append(parts, item.Text)
		}
	}
	return strings.Join(parts, "")
}

func readParamString(params json.RawMessage, key string) string {
	var s string
	if json.Unmarshal(readParamRaw(params, key), &s) != nil {
		return ""
	}
	return s
}

func readParamBool(params json.RawMessage, key string) bool {
	var value bool
	if err := json.Unmarshal(readParamRaw(params, key), &value); err != nil {
		return false
	}
	return value
}

func readParamInt(params json.RawMessage, key string) int {
	var value int
	if err := json.Unmarshal(readParamRaw(params, key), &value); err != nil {
		return 0
	}
	return value
}

// readParamRaw returns one request parameter undecoded, for values whose shape
// is not a scalar.
func readParamRaw(params json.RawMessage, key string) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(params, &m) != nil {
		return nil
	}
	return m[key]
}

// reportSessionConfig posts the configuration a thread/start or
// thread/resume asked for. Reported before the response so a test that waits
// on the config cannot see the session make progress first.
func (a *codexAdapter) reportSessionConfig(params json.RawMessage, resumed bool) {
	a.configReported.Store(true)
	a.e.rep.report(control.Report{
		Kind: control.ReportSessionConfig,
		SessionConfig: &control.SessionConfig{
			Sandbox:               readParamString(params, "sandbox"),
			ApprovalPolicy:        readParamString(params, "approvalPolicy"),
			MCPServers:            codexMCPServerNames(params),
			DeveloperInstructions: readParamString(params, "developerInstructions"),
			Resumed:               resumed,
		},
	})
}

func codexMCPServerNames(params json.RawMessage) []string {
	return slices.Sorted(maps.Keys(codexMCPServerSpecs(params)))
}

// codexMCPServerSpecs decodes `config.mcp_servers` out of thread/start or
// thread/resume params. Entries carry the per-thread endpoint and token,
// so they stay inside this process; only their names ever reach a report.
func codexMCPServerSpecs(params json.RawMessage) map[string]json.RawMessage {
	var config map[string]json.RawMessage
	if json.Unmarshal(readParamRaw(params, "config"), &config) != nil {
		return nil
	}
	var servers map[string]json.RawMessage
	if json.Unmarshal(config["mcp_servers"], &servers) != nil {
		return nil
	}
	return servers
}

// noteMCPServers records the session's MCP endpoints for mcpCall steps.
// A request carrying none leaves the previous set in place: the app sends
// the bag only when it has servers to wire, and a later call on this
// thread still has to reach the ones it started with.
func (a *codexAdapter) noteMCPServers(params json.RawMessage) {
	servers := codexMCPServerSpecs(params)
	if len(servers) == 0 {
		return
	}
	a.mu.Lock()
	a.mcpServers = servers
	a.mu.Unlock()
}

// mcpTarget resolves a configured server. Codex carries its MCP wiring in
// the thread/start params, so a call before the handshake finds nothing,
// which an mcpCall step frames as a failed call rather than a hang.
func (a *codexAdapter) mcpTarget(name string) (mcpTarget, bool) {
	a.mu.Lock()
	spec, ok := a.mcpServers[name]
	a.mu.Unlock()
	if !ok {
		return mcpTarget{}, false
	}
	return mcpTargetFromSpec(spec)
}

// writeMcpToolUse emits the item/started notification for an mcpToolCall
// item. The field spelling is what internal/provider/codex reads
// (protocol_meta.go#mcpToolCallMetaExtras).
func (a *codexAdapter) writeMcpToolUse(vars scenario.Vars, call mcpCall) {
	a.w.writeLine(mustJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  "item/started",
		"params": map[string]any{
			"threadId": vars["THREAD_ID"],
			"turnId":   vars["TURN_ID"],
			"item":     codexMcpItem(call, "inProgress"),
		},
	}), 0, 0)
}

// mcpCallMeta names the call's mcpToolCall item, the calling thread and its
// turn, as a root thread's call does
// (wirecaptures/codex/mcp_tool_call_meta_20261211.ndjson).
func (a *codexAdapter) mcpCallMeta(vars scenario.Vars, call mcpCall) map[string]any {
	thread := vars["THREAD_ID"]
	return map[string]any{
		"threadId":  thread,
		"sessionId": thread,
		"callId":    call.toolUseID,
		"x-codex-turn-metadata": map[string]any{
			"session_id": thread,
			"thread_id":  thread,
			"turn_id":    vars["TURN_ID"],
		},
	}
}

// writeMcpToolResult emits the item/completed notification. A failure is
// `status: failed`: a tool that answered isError keeps its text in
// `result.content` (which is where the app reads a tool's answer from),
// while a call that never reached the tool carries `error.message`
// instead, the shape protocol_item.go#mcpToolCallContent prefixes with
// "Error: ".
func (a *codexAdapter) writeMcpToolResult(vars scenario.Vars, call mcpCall) {
	status := "completed"
	if call.isError {
		status = "failed"
	}
	item := codexMcpItem(call, status)
	if call.isError && call.toolAnswered {
		item["result"] = map[string]any{
			"content": []any{map[string]any{"type": "text", "text": call.text}},
			"isError": true,
		}
	} else if call.isError {
		item["error"] = map[string]any{"message": call.text}
	} else {
		item["result"] = map[string]any{
			"content": []any{map[string]any{"type": "text", "text": call.text}},
		}
	}
	a.w.writeLine(mustJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  "item/completed",
		"params": map[string]any{
			"threadId": vars["THREAD_ID"],
			"turnId":   vars["TURN_ID"],
			"item":     item,
		},
	}), 0, 0)
}

func codexMcpItem(call mcpCall, status string) map[string]any {
	return map[string]any{
		"id":        call.toolUseID,
		"type":      "mcpToolCall",
		"server":    call.server,
		"tool":      call.tool,
		"arguments": call.args,
		"status":    status,
	}
}
