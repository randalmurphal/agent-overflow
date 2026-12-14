package main

import (
	"context"
	"log"
	"os"
	"strconv"
	"sync"

	"agent-overflow/internal/harness/control"
	"agent-overflow/internal/harness/scenario"
)

// turnQueueCap bounds queued turn triggers. The app paces turns at
// human/agent speed; a full queue means the engine is wedged and
// dropping (loudly) beats blocking the stdin reader, which must stay
// live to route approval responses and detect EOF.
const turnQueueCap = 128

// protocolAdapter is the per-protocol seam the step engine calls for
// the one step whose wire shape differs between Claude and Codex.
type protocolAdapter interface {
	// sendApproval writes the protocol-native approval request. The
	// returned channel yields the decision (true = allow) exactly once
	// when the app responds; cancel unregisters the waiter so a late
	// response is dropped instead of leaking. abandoned is true when an
	// interrupt ended the turn while the request was outstanding, and the
	// adapter then tells the app the way its CLI does: Claude Code writes a
	// control_cancel_request for the abandoned can_use_tool callback, Codex
	// writes nothing and lets turn/interrupt settle the request.
	sendApproval(step *scenario.ApprovalStep, vars scenario.Vars) (decision <-chan approvalAnswer, cancel func(abandoned bool), err error)
	// sendInterruptedTurn writes the protocol-native terminal frame for an
	// interrupted turn. The adapter has already acknowledged the inbound
	// interrupt before this is called.
	sendInterruptedTurn(vars scenario.Vars)
	// mcpTarget resolves a server name in the MCP configuration the app
	// handed this process at spawn. Where that configuration arrives is
	// provider-specific: Claude's `--mcp-config` argv, Codex's
	// thread/start params. ok is false for a server the app did not
	// configure, which an mcpCall step frames as a failed call.
	mcpTarget(name string) (target mcpTarget, ok bool)
	// writeMcpToolUse frames the call itself (Claude's tool_use block,
	// Codex's item/started), before the HTTP round trip runs.
	writeMcpToolUse(vars scenario.Vars, call mcpCall)
	// writeMcpToolResult frames the answer (Claude's tool_result, Codex's
	// item/completed). Not called for a call the turn's interrupt aborted.
	writeMcpToolResult(vars scenario.Vars, call mcpCall)
	// mcpCallMeta is the tools/call `params._meta` the provider's own MCP
	// client sends with call: what says which agent made it (each
	// provider's MCPToolCaller in internal/provider).
	mcpCallMeta(vars scenario.Vars, call mcpCall) map[string]any
}

// maxPendingAdvances bounds the per-turn buffered-advance backlog. The
// buffer exists only to tolerate an advance command that RACES the gate
// it targets by a few milliseconds; a dozen of them queued behind one
// gate is a driving mistake, not a race, and an unbounded slice on a
// soak-length process is a leak. Past the cap an advance is discarded
// with a report rather than parked where nothing will ever read it.
const maxPendingAdvances = 16

// gate is one open waitSignal/stall block. An unnamed gate matches any
// advance; a named gate matches advances with the same name or none.
type gate struct {
	turn int
	name string
	ch   chan struct{}
}

// pendingAdvance is one buffered advance command, stamped with the turn
// it arrived during.
//
// The stamp is what keeps the race tolerance from becoming a leak. An
// advance that matched nothing is parked so a gate opening microseconds
// later still sees it — but only within the turn it was issued in.
// Without the stamp, an unnamed advance stranded in turn 1 silently
// released the FIRST gate of turn 4, three turns and minutes later,
// which reads as a mock that skipped a step for no reason.
type pendingAdvance struct {
	turn int
	name string
}

type scenarioTurn struct {
	abort   chan struct{}
	done    chan struct{}
	aborted bool
	// continuation is the steps the model takes after a Stop hook blocks
	// the turn's end (scenario.Turn.Continuation), until they run.
	continuation []scenario.Step
}

// engine executes scenario steps. One goroutine (run) owns step
// execution; protocol adapters feed it turn triggers and the control
// poller feeds it live commands.
type engine struct {
	// ctx is the process lifetime: MCP calls and hook runs derive from it.
	ctx         context.Context
	sc          *scenario.Scenario
	fixtureRoot string
	cwd         string
	w           *lineWriter
	rep         *reporter
	adapter     protocolAdapter
	// exitFn is os.Exit in production; tests substitute a recorder.
	exitFn func(code int)
	// hooks is the hook commands in flight, stopped before an exit.
	hooks *hookRuns

	mu   sync.Mutex
	base scenario.Vars // SESSION_ID / THREAD_ID / CWD
	// turnVars holds extra ${VAR} bindings scoped to one turn, set by an
	// adapter that knows something about the turn the scenario file cannot —
	// the text of a provider-queued message, which only exists at dispatch
	// time. Merged over base in varsForTurn and dropped with the turn.
	turnVars   map[int]scenario.Vars
	turnSeq    int // last begun user-turn number (1-based)
	activeTurn int // turn currently executing scenario steps
	turns      map[int]*scenarioTurn
	// doneTurns records which turn numbers already reported scenario_done.
	// Per TURN, not per process: under afterTurns:repeatLast every turn
	// past the last scripted one runs the same steps and finishes just as
	// completely, so a once-per-process latch left turns 2..N reporting
	// nothing and a per-turn await hanging forever.
	doneTurns map[int]bool
	// gate is the open waitSignal/stall block of the step goroutine (run).
	gate            *gate
	pendingAdvances []pendingAdvance
	// hold is the scenario's startupGate, nil when it sets none. It is not
	// a step gate and shares neither gate nor pendingAdvances.
	hold *startupHold

	turnCh chan int
}

// startupHold is the scenario's startupGate (scenario.Scenario.StartupGate):
// one hold per process, in front of the first frame that proves the
// provider is up. An advance naming it is taken here and nowhere else,
// whenever it arrives: before the adapter reaches the hold, before the
// first turn, or while a step gate is open. Its state is the process's,
// not a turn's, so no turn boundary drops it.
type startupHold struct {
	name string
	// released is closed by the first advance naming the hold; every
	// adapter call after that passes at once.
	released chan struct{}
	// mu orders the hold's reports, so a waiting report is never posted
	// after the release that ended it.
	mu sync.Mutex
	// reached: an adapter call has come to the hold. done: released is closed.
	reached, done bool
}

func newStartupHold(name string) *startupHold {
	if name == "" {
		return nil
	}
	return &startupHold{name: name, released: make(chan struct{})}
}

// awaitStartup holds the adapter's first announcement behind the
// startupGate until an advance names it, and returns at once without one.
// Adapters call it from their stdin goroutine while run may be blocked in
// an onStart step's gate; the two are separate, so either can open first.
func (e *engine) awaitStartup() {
	h := e.hold
	if h == nil {
		return
	}
	h.mu.Lock()
	first := !h.reached
	h.reached = true
	if first && !h.done {
		log.Printf("startupGate: holding the first provider frame behind %q", h.name)
		e.rep.report(control.Report{Kind: control.ReportWaitingSignal, Turn: e.currentTurn(), Detail: h.name, Startup: true})
	}
	h.mu.Unlock()
	<-h.released
}

// releaseStartup takes an advance naming the startupGate. The first one
// releases the hold; a later one has nothing to release and is reported
// as discarded, never passed on to a step gate.
func (e *engine) releaseStartup() {
	h := e.hold
	h.mu.Lock()
	defer h.mu.Unlock()
	turn := e.currentTurn()
	if h.done {
		log.Printf("advance %q DISCARDED: the startup gate it names was already released", h.name)
		e.rep.report(control.Report{Kind: control.ReportAdvanceBuffered, Turn: turn, Gate: h.name, Detail: control.AdvanceDroppedDetail, Startup: true})
		return
	}
	h.done = true
	close(h.released)
	e.rep.report(control.Report{Kind: control.ReportAdvanceReleased, Turn: turn, Gate: h.name, Startup: true})
}

// awaitExitDelay blocks for the scenario's exitDelayMs once the app has
// closed stdin. See scenario.Scenario.ExitDelayMs.
func (e *engine) awaitExitDelay() {
	if e.sc.ExitDelayMs > 0 {
		log.Printf("exitDelayMs: exiting in %dms", e.sc.ExitDelayMs)
		sleepMs(e.sc.ExitDelayMs)
	}
}

// providerVersion is the version the mock claims to be: the scenario's
// override when it declares one, otherwise the mock's own (which sits
// above every version gate the app applies).
func (e *engine) providerVersion() string {
	if v := e.sc.ProviderVersion; v != "" {
		return v
	}
	return mockVersionNumber
}

func newEngine(ctx context.Context, sc *scenario.Scenario, fixtureRoot, cwd string, w *lineWriter, rep *reporter, base scenario.Vars) *engine {
	return &engine{
		ctx:         ctx,
		hooks:       newHookRuns(ctx),
		sc:          sc,
		fixtureRoot: fixtureRoot,
		cwd:         cwd,
		w:           w,
		rep:         rep,
		exitFn:      os.Exit,
		base:        base,
		turnVars:    make(map[int]scenario.Vars),
		turns:       make(map[int]*scenarioTurn),
		doneTurns:   make(map[int]bool),
		turnCh:      make(chan int, turnQueueCap),
		hold:        newStartupHold(sc.StartupGate),
	}
}

// beginTurn allocates the next 1-based user-turn number and returns it
// with a vars snapshot for that turn. Called by the protocol adapter
// the moment a turn trigger arrives so codex response templates see
// the new ${TURN}/${TURN_ID} before the turn's steps run.
func (e *engine) beginTurn() (int, scenario.Vars) {
	e.mu.Lock()
	e.turnSeq++
	n := e.turnSeq
	e.turns[n] = &scenarioTurn{abort: make(chan struct{}), done: make(chan struct{})}
	e.mu.Unlock()
	return n, e.varsForTurn(n)
}

// varsForTurn snapshots base vars plus the per-turn TURN / TURN_ID.
func (e *engine) varsForTurn(n int) scenario.Vars {
	e.mu.Lock()
	defer e.mu.Unlock()
	vars := make(scenario.Vars, len(e.base)+2+len(e.turnVars[n]))
	for k, v := range e.base {
		vars[k] = v
	}
	for k, v := range e.turnVars[n] {
		vars[k] = v
	}
	vars["TURN"] = strconv.Itoa(n)
	vars["TURN_ID"] = turnIDForNumber(n)
	return vars
}

// setTurnVars binds extra ${VAR} values for one turn. Called before
// enqueueTurn so the turn's very first step already sees them.
func (e *engine) setTurnVars(n int, extra scenario.Vars) {
	if len(extra) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	bound := e.turnVars[n]
	if bound == nil {
		bound = make(scenario.Vars, len(extra))
		e.turnVars[n] = bound
	}
	for k, v := range extra {
		bound[k] = v
	}
}

// bindVar binds a ${VAR} for the rest of the process, across turns. A
// capture step is the only caller: what it reads out of one turn's
// message is what a later turn has to name.
func (e *engine) bindVar(name, value string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.base[name] = value
}

// turnIDForNumber is the one place the ${TURN_ID} spelling lives, shared
// by the vars snapshot, the interrupt's turn-id match, and the
// thread/fork cut.
func turnIDForNumber(n int) string { return "turn-" + strconv.Itoa(n) }

// forkedTurnIDs resolves a `thread/fork` cut over the turns this mock has
// run, in wire order, and reports whether the anchor is forkable at all.
//
// An empty lastTurnID keeps every turn that has BEGUN — mid-turn that
// includes the in-flight one, which is what codex's own interrupted fork
// snapshot copies. A named anchor must be a turn that has already
// FINISHED: codex refuses a lastTurnId naming an in-progress turn, and
// ok=false is how that refusal reaches the adapter.
func (e *engine) forkedTurnIDs(lastTurnID string) ([]string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	through := e.turnSeq
	if lastTurnID != "" {
		through = 0
		for n := 1; n <= e.turnSeq; n++ {
			if lastTurnID != turnIDForNumber(n) {
				continue
			}
			if e.turns[n] != nil {
				// Begun and not yet finished — the refused anchor.
				return nil, false
			}
			through = n
			break
		}
		if through == 0 {
			return nil, false
		}
	}
	ids := make([]string, 0, through)
	for n := 1; n <= through; n++ {
		ids = append(ids, turnIDForNumber(n))
	}
	return ids, true
}

// turnStatus reports what this process knows about turnID out of its own
// turn ledger: whether it began that turn at all, and whether the turn has
// finished.
//
// The began=false answer is IGNORANCE, not evidence, and the adapters have
// to treat it that way: the mock keeps no rollout, so a thread it resumed
// has history it cannot see. Cold and fork-fallback rollbacks land there via
// a throwaway resume whose ledger starts empty. See
// codex_revert.go#revertAnchorState.
func (e *engine) turnStatus(turnID string) (began, finished bool) {
	if turnID == "" {
		return false, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for n := 1; n <= e.turnSeq; n++ {
		if turnID == turnIDForNumber(n) {
			return true, e.turns[n] == nil
		}
	}
	return false, false
}

// currentTurn returns the most recently begun user-turn number (0 before the
// first). Used by reports that belong to a turn already under way rather than
// to one they begin, such as a mid-turn steer.
func (e *engine) currentTurn() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.turnSeq
}

// currentVars snapshots vars for the most recently begun turn — used
// by control "emit" commands and non-turn codex responses.
func (e *engine) currentVars() scenario.Vars {
	e.mu.Lock()
	n := e.turnSeq
	e.mu.Unlock()
	return e.varsForTurn(n)
}

// setThreadID rebinds ${THREAD_ID}/${SESSION_ID} when the app resumes
// a Codex thread (thread/resume echoes the requested id).
func (e *engine) setThreadID(id string) {
	e.mu.Lock()
	e.base["THREAD_ID"] = id
	e.base["SESSION_ID"] = id
	e.mu.Unlock()
}

// enqueueTurn hands a begun turn to the engine goroutine.
func (e *engine) enqueueTurn(n int) {
	select {
	case e.turnCh <- n:
	default:
		e.mu.Lock()
		delete(e.turns, n)
		e.mu.Unlock()
		log.Printf("turn queue full; dropping turn %d — scenario and app are out of sync", n)
	}
}

// turnDoneChan returns the channel closed when turn n finishes running.
func (e *engine) turnDoneChan(n int) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t := e.turns[n]; t != nil {
		return t.done
	}
	ch := make(chan struct{})
	close(ch)
	return ch
}

// run is the engine goroutine: onStart steps, then queued turns forever
// (process lifetime is owned by stdin EOF / exit steps / signals).
func (e *engine) run() {
	e.runSteps(e.varsForTurn(0), 0, e.sc.OnStart, true)
	if len(e.sc.Turns) == 0 {
		e.reportScenarioDone(0)
	}
	for n := range e.turnCh {
		e.runTurn(n)
	}
}

func (e *engine) runTurn(n int) {
	e.startTurn(n)
	defer e.finishTurn(n)

	turns := e.sc.Turns
	var turn scenario.Turn
	switch {
	case n <= len(turns):
		turn = turns[n-1]
	default:
		switch e.sc.AfterTurns {
		case "silent":
			e.rep.report(control.Report{Kind: control.ReportTurnStarted, Turn: n, Detail: "afterTurns:silent"})
			// Silent is an intentionally hung provider turn, not a completed
			// empty scenario. Keep ownership until interrupt so the adapter can
			// emit the same terminal sequence as any other in-flight turn.
			<-e.turnAbortSignal(n)
			e.adapter.sendInterruptedTurn(e.varsForTurn(n))
			return
		case "exit":
			e.rep.report(control.Report{Kind: control.ReportTurnStarted, Turn: n, Detail: "afterTurns:exit"})
			e.terminate(0)
			return
		default: // "" and "repeatLast"
			if len(turns) == 0 {
				log.Printf("turn %d arrived but scenario %q has no turns; ignoring", n, e.sc.Name)
				return
			}
			turn = turns[len(turns)-1]
		}
	}
	e.mu.Lock()
	e.turns[n].continuation = turn.Continuation
	e.mu.Unlock()
	e.rep.report(control.Report{Kind: control.ReportTurnStarted, Turn: n, Detail: turn.Label})
	vars := e.varsForTurn(n)
	if e.runSteps(vars, n, turn.Steps, true) {
		e.adapter.sendInterruptedTurn(vars)
		return
	}
	if n >= len(turns) {
		e.reportScenarioDone(n)
	}
}

// runStopContinuation runs what the active turn's scenario says the model
// does after a Stop hook blocked the turn's end (scenario.Turn.Continuation),
// on the goroutine writing the frame the hooks run before. It runs once per
// turn: a later block continues with nothing of the model's. It reports
// whether an interrupt ended the turn.
func (e *engine) runStopContinuation(vars scenario.Vars) (interrupted bool) {
	e.mu.Lock()
	n := e.activeTurn
	var steps []scenario.Step
	if t := e.turns[n]; t != nil {
		steps, t.continuation = t.continuation, nil
	}
	e.mu.Unlock()
	if n == 0 {
		return false
	}
	return e.runSteps(vars, n, steps, false) || e.turnAborted(n)
}

// activeTurnNumber is the turn executing scenario steps, 0 when none is.
func (e *engine) activeTurnNumber() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeTurn
}

func (e *engine) startTurn(n int) {
	e.mu.Lock()
	if e.turns[n] == nil {
		// Unit tests may execute runTurn directly instead of going through
		// beginTurn. Production turns always arrive through beginTurn.
		e.turns[n] = &scenarioTurn{abort: make(chan struct{}), done: make(chan struct{})}
	}
	e.activeTurn = n
	e.mu.Unlock()
}

func (e *engine) finishTurn(n int) {
	e.mu.Lock()
	if e.activeTurn == n {
		e.activeTurn = 0
	}
	turn := e.turns[n]
	delete(e.turns, n)
	delete(e.turnVars, n)
	// The dedupe is within-turn only, so the entry dies with the turn —
	// a soak runs unboundedly many of them.
	delete(e.doneTurns, n)
	dropped := e.dropTurnAdvancesLocked(n)
	if turn != nil {
		close(turn.done)
	}
	e.mu.Unlock()
	e.reportDroppedAdvances(n, dropped)
	// After the active turn is cleared, so a pickup here begins the next
	// turn and an envelope arriving now is picked up directly instead.
	if holder, ok := e.adapter.(heldInputHolder); ok {
		holder.releaseHeldInput()
	}
}

// turnLive reports whether a user turn has begun and not finished: from
// turn/start's answer, through its wait for pickup, until its steps end.
// Turn 0 is the onStart steps, which are no turn a steer can join.
func (e *engine) turnLive() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for n := range e.turns {
		if n > 0 {
			return true
		}
	}
	return false
}

// turnActive reports whether a scenario turn is running.
func (e *engine) turnActive() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeTurn != 0
}

// heldInputHolder is the adapter half of holding mid-turn user input
// (scenario.ClaudeOptions.HoldQueuedInput). Optional: only the Claude
// adapter's CLI consumes queued input that way.
type heldInputHolder interface {
	// releaseHeldInput picks the held input up once the running turn ended,
	// and drops what the adapter kept about that turn's end.
	releaseHeldInput()
	// drainHeldInput consumes the held input into the running turn.
	drainHeldInput(turn int)
	// cancelHeldInput retires the held input without running it.
	cancelHeldInput()
}

// shutdownTurn interrupts a matching live turn and waits until its adapter has
// emitted the terminal frame. thread/revert uses this stronger boundary;
// unlike turn/interrupt, its response is sent only after shutdown and history
// persistence are complete upstream.
func (e *engine) shutdownTurn(turnID string) bool {
	e.mu.Lock()
	var turn *scenarioTurn
	for n := 1; n <= e.turnSeq; n++ {
		if turnID == turnIDForNumber(n) {
			turn = e.turns[n]
			break
		}
	}
	e.mu.Unlock()
	if turn == nil {
		return false
	}
	e.interruptTurn(turnID)
	<-turn.done
	return true
}

// reportDroppedAdvances says on the control channel what a turn boundary
// threw away. An advance that outlived its turn is a command a test
// issued and nothing consumed; leaving that silent is how a scenario
// appears to skip a gate for no reason.
func (e *engine) reportDroppedAdvances(turn int, dropped []pendingAdvance) {
	for _, pending := range dropped {
		log.Printf("advance %q discarded at the end of turn %d (its gate never opened)", pending.name, pending.turn)
		e.rep.report(control.Report{
			Kind:   control.ReportAdvanceBuffered,
			Turn:   turn,
			Gate:   pending.name,
			Detail: control.AdvanceDroppedDetail,
		})
	}
}

// interruptTurn marks the current scenario turn aborted and releases a gate
// blocked by waitSignal or stall. An interrupt received while no turn exists is
// an out-of-band no-op and cannot poison the next turn. A non-empty turnID must
// match the selected Codex turn.
func (e *engine) interruptTurn(turnID string) bool {
	e.mu.Lock()
	n := e.activeTurn
	if n == 0 {
		for candidate := 1; candidate <= e.turnSeq; candidate++ {
			if e.turns[candidate] != nil {
				n = candidate
				break
			}
		}
	}
	if n == 0 || (turnID != "" && turnID != turnIDForNumber(n)) {
		e.mu.Unlock()
		return false
	}
	turn := e.turns[n]
	if turn == nil || turn.aborted {
		e.mu.Unlock()
		return false
	}
	turn.aborted = true
	close(turn.abort)
	if g := e.gate; g != nil && g.turn == n {
		e.gate = nil
		close(g.ch)
	}
	// An interrupt ends the turn, so its buffered advances end with it —
	// otherwise a stranded advance survives the abort and releases the
	// first gate of whatever turn comes next.
	dropped := e.dropTurnAdvancesLocked(n)
	e.mu.Unlock()
	e.rep.report(control.Report{Kind: control.ReportTurnInterrupted, Turn: n})
	e.reportDroppedAdvances(n, dropped)
	return true
}

func (e *engine) turnAborted(n int) bool {
	if n == 0 {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	turn := e.turns[n]
	return turn != nil && turn.aborted
}

func (e *engine) turnAbortSignal(n int) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	turn := e.turns[n]
	if turn == nil {
		turn = &scenarioTurn{abort: make(chan struct{}), done: make(chan struct{})}
		e.turns[n] = turn
	}
	return turn.abort
}

// reportScenarioDone posts scenario_done once per TURN.
//
// Once per PROCESS is what this used to be, and under the default
// afterTurns:repeatLast — where turns 2..N re-run the last scripted turn
// and finish exactly as turn 1 did — that latch meant every turn after
// the first reported nothing at all. A test awaiting the boundary for
// turn 2 waited forever on a mock that had already finished.
//
// The dedupe is still needed per turn: runTurn can reach the report from
// more than one path within one turn number.
func (e *engine) reportScenarioDone(turn int) {
	e.mu.Lock()
	already := e.doneTurns[turn]
	e.doneTurns[turn] = true
	e.mu.Unlock()
	if !already {
		e.rep.report(control.Report{Kind: control.ReportScenarioDone, Turn: turn})
	}
}

// handleCommand executes one live control-channel command. Runs on the
// poll goroutine.
func (e *engine) handleCommand(cmd control.Command) {
	switch cmd.Type {
	case control.CommandAdvance:
		e.advance(cmd.Name)
	case control.CommandEmit:
		vars := e.currentVars()
		lines := make([]string, len(cmd.Lines))
		for i, line := range cmd.Lines {
			lines[i] = vars.Substitute(line)
		}
		e.writeScenarioLines(vars, lines, false, 0, 0, 0)
	case control.CommandExit:
		e.terminate(cmd.Code)
	case control.CommandLoginComplete:
		// Only the Codex adapter has a sign-in to settle: Claude's runs in an
		// invocation mode of its own, with no engine and no control channel,
		// because it finishes on a code the person pastes back.
		completer, ok := e.adapter.(loginCompleter)
		if !ok {
			log.Printf("login_complete: this adapter serves no sign-in (ignored)")
			return
		}
		completer.completeLogin(cmd.Error == "", cmd.Error)
	default:
		log.Printf("unknown control command type %q (ignored)", cmd.Type)
	}
}

// loginCompleter is the adapter half of CommandLoginComplete. Declared here
// because handleCommand is the only caller and the engine must not depend on
// which adapter it is driving.
type loginCompleter interface {
	completeLogin(success bool, message string)
}

// advance releases the open gate when it matches, otherwise buffers the
// advance so a command racing the gate's opening is not lost.
//
// Both outcomes report, because "my advance did nothing" is otherwise
// unobservable from outside the process: the buffered case looks
// identical to a command that was never delivered.
func (e *engine) advance(name string) {
	// The startupGate's name is the hold's alone: an unnamed step gate or
	// the per-turn buffer would otherwise take it.
	if e.hold != nil && name == e.hold.name {
		e.releaseStartup()
		return
	}
	e.mu.Lock()
	if g := e.gate; g != nil && gateMatches(g.name, name) {
		e.gate = nil
		released := g.name
		e.mu.Unlock()
		close(g.ch)
		e.rep.report(control.Report{Kind: control.ReportAdvanceReleased, Turn: g.turn, Gate: released})
		return
	}
	turn := e.currentTurnLocked()
	openGate := ""
	if e.gate != nil {
		openGate = e.gate.name
	}
	dropped := len(e.pendingAdvances) >= maxPendingAdvances
	if !dropped {
		e.pendingAdvances = append(e.pendingAdvances, pendingAdvance{turn: turn, name: name})
	}
	e.mu.Unlock()

	rep := control.Report{Kind: control.ReportAdvanceBuffered, Turn: turn, Gate: name, OpenGate: openGate}
	if dropped {
		rep.Detail = control.AdvanceDroppedDetail
		log.Printf("advance %q DISCARDED: %d advances already buffered for turn %d", name, maxPendingAdvances, turn)
	} else {
		log.Printf("advance %q buffered for turn %d (no matching open gate yet)", name, turn)
	}
	e.rep.report(rep)
}

// currentTurnLocked is the turn an out-of-band command belongs to: the
// one executing steps, or — between enqueue and pickup — the last one
// begun. Callers hold mu.
func (e *engine) currentTurnLocked() int {
	if e.activeTurn != 0 {
		return e.activeTurn
	}
	return e.turnSeq
}

// dropTurnAdvancesLocked discards every buffered advance from turn n or
// earlier. Called at both ends a turn can finish through (completion and
// interrupt), which is what bounds the race tolerance to one turn.
// Callers hold mu.
func (e *engine) dropTurnAdvancesLocked(n int) []pendingAdvance {
	kept := e.pendingAdvances[:0]
	var dropped []pendingAdvance
	for _, pending := range e.pendingAdvances {
		if pending.turn <= n {
			dropped = append(dropped, pending)
			continue
		}
		kept = append(kept, pending)
	}
	e.pendingAdvances = kept
	return dropped
}

// openGate registers a gate for the engine goroutine to block on. A
// buffered matching advance from THIS turn is consumed instead (nil
// return = don't block).
func (e *engine) openGate(turn int, name, waitDetail string) <-chan struct{} {
	e.mu.Lock()
	if state := e.turns[turn]; state != nil && state.aborted {
		e.mu.Unlock()
		return nil
	}
	for i, pending := range e.pendingAdvances {
		if pending.turn != turn || !gateMatches(name, pending.name) {
			continue
		}
		e.pendingAdvances = append(e.pendingAdvances[:i], e.pendingAdvances[i+1:]...)
		e.mu.Unlock()
		e.rep.report(control.Report{Kind: control.ReportWaitingSignal, Turn: turn, Detail: waitDetail})
		e.rep.report(control.Report{Kind: control.ReportAdvanceReleased, Turn: turn, Gate: name})
		return nil
	}
	if e.gate != nil {
		// Steps run on one goroutine, so two open gates means a bug here.
		log.Printf("BUG: opening gate %q while gate %q is already open", name, e.gate.name)
	}
	g := &gate{turn: turn, name: name, ch: make(chan struct{})}
	e.gate = g
	// Report while holding e.mu (matching awaitStartup) so any caller that
	// observes ReportWaitingSignal sees e.gate already open.
	e.rep.report(control.Report{Kind: control.ReportWaitingSignal, Turn: turn, Detail: waitDetail})
	e.mu.Unlock()
	return g.ch
}

// gateMatches: an empty advance releases any gate, an unnamed gate is
// released by any advance, otherwise names must agree.
//
// The unnamed-advance tolerance is deliberate and stays SCOPED TO ONE
// TURN by the caller: "release whichever gate opens next" is a useful
// thing for a driving test to say about the turn it is watching, and a
// dangerous thing to let carry into the next one.
func gateMatches(gateName, advanceName string) bool {
	return advanceName == "" || gateName == "" || advanceName == gateName
}

// terminate stops the hook runs, reports and exits. The exiting report is
// synchronous so it lands before the process dies.
func (e *engine) terminate(code int) {
	e.hooks.stop()
	e.rep.report(control.Report{Kind: control.ReportExiting, Detail: strconv.Itoa(code)})
	e.exitFn(code)
}

// approvalAnswer is the app's answer to one approval request: whether it
// allows, and the response body as the app wrote it, which the
// approval_decided report carries so a spec can read what was answered.
type approvalAnswer struct {
	allow    bool
	response string
}
