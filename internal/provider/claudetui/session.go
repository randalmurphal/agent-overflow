package claudetui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"strconv"
	"sync"
	"time"

	"agent-overflow/internal/logging"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/terminal"
	"agent-overflow/internal/workgroup"
)

// session.go is the centerpiece: it implements provider.Session for the
// interactive Claude TUI. It owns the PTY that runs the real `claude`, the
// per-session gateway (ANTHROPIC_BASE_URL loopback proxy) and hook relay, and a
// single claude.Parser fed reconstructed stream-json envelopes. The two live
// sources — wire (gateway → reconstructor) and hooks (relay) — both enqueue
// envelope bytes onto one feed channel; a single feedLoop goroutine drains it
// through the parser so event emission is serialized exactly like the headless
// read loop. See docs/architecture/claude-tui-provider.md.

// Compile-time guarantee that *Session satisfies the provider.Session contract
// the app layer calls into.
var _ provider.Session = (*Session)(nil)

// agentTurnDriver assertion: the gateway drives turn reconstruction through the
// session so begin/end happen under the cross-request lock.
var _ agentTurnDriver = (*Session)(nil)

const (
	// interruptKey is the raw byte the TUI reads as "abort this turn"; Interrupt
	// writes it on Esc. Its "send" twin, submitKey, and the rest of the
	// composer/send keystroke contract live with Send in session_send.go.
	interruptKey = "\x1b"
)

// Session runs one interactive Claude TUI and reconstructs AO's normalized
// event stream from outside the process.
type Session struct {
	threadID string
	onEvent  func(provider.ProviderEvent)

	// parser turns reconstructed stream-json envelopes into ProviderEvents.
	// Driven exclusively from feedLoop, so its state stays single-goroutine.
	parser *claude.Parser

	// feed carries reconstructed envelope bytes from the wire + hook sources to
	// the single parser goroutine. A sender holds feedMu for reading across
	// its send; teardown takes it to set feedClosed and close feed once the
	// gateway and relay have stopped, after which a send is refused and the
	// loop parses what was accepted and returns.
	feed       chan json.RawMessage
	feedMu     sync.RWMutex
	feedClosed bool
	// feedDone closes when the parser goroutine has returned; nil until
	// startFeedLoop. teardown waits on it before it releases parser state.
	feedDone chan struct{}

	// workers joins goroutines owned by this session (feedLoop and a
	// writePTYCtx abort). Closed at the end of teardown after watchContext
	// has exited (via completed). watchContext is not a worker: it calls
	// closeFrom which runs teardown -> workers.Close(), so making it a
	// worker would self-deadlock.
	workers workgroup.Group

	// teardownOnce runs teardown for whichever end of the session comes
	// first: Close, the context watcher, or the PTY process ending on its own
	// (onPTYExit). A later release waits for that run to finish.
	teardownOnce sync.Once
	teardownErr  error
	// completed closes once the session has ended: after onPTYExit emitted
	// the teardown pair when the terminal accepted the launch, else when the
	// first Close's teardown returns. Connection().Done is it, and every
	// Close returns after it with teardownErr.
	completed chan struct{}

	// recMu guards the reconstructor's cross-request state (turn-usage
	// accumulation, session identity, the subagent launch registry).
	// begin/end/interrupt/setSessionInfo take it; the per-request onSSE path is
	// lock-free (local assembler + feed send).
	recMu sync.Mutex
	rec   *reconstructor

	// sessionStart follows the delivery of Config.SessionStartHook
	// (observeMainRequest); nil when the session has none. sessionStartSince
	// is when its open expectation opened: a context stamped earlier came
	// from an earlier run. sessionStartMu orders a compaction's Expect
	// against a main request's check and settle, which run on the relay's
	// and the gateway's goroutines.
	sessionStartMu    sync.Mutex
	sessionStart      *provider.SessionStartDelivery
	sessionStartSince time.Time

	gateway *gateway
	relay   *hookRelay

	// term owns the PTY running `claude`. One terminal session per AO session.
	term       *terminal.Manager
	terminalID string

	// systemPromptPath and appendSystemPromptPath are the files
	// cfg.SystemPrompt and cfg.AppendSystemPrompt were written to for
	// `--system-prompt-file` and `--append-system-prompt-file`, or "" for
	// the one the session does not carry. Removed by teardown, which Close,
	// the NewSession failure path and the process's own exit all reach.
	// Each is recorded under mu the moment it is written, before the next
	// write, so a failure between the two still removes the first.
	systemPromptPath       string
	appendSystemPromptPath string
	mcpConfigPath          string

	// emitMu serializes every onEvent call so the parser goroutine, the proxy
	// error path, and the PTY-exit path can't interleave events into triage —
	// preserving the headless single-goroutine emission contract.
	emitMu sync.Mutex

	mu        sync.Mutex
	sessionID string
	pid       int
	// closing means the host asked for the end (Close, MarkClosing, or the
	// context watcher), so the teardown pair carries no "error". closeStarted
	// records that closeFrom has launched release() so MarkClosing() before
	// Close() does not prevent Close() from running teardown.
	closing      bool
	closeStarted bool
	// closeTerminalOnce serializes term.Close between a writePTYCtx abort
	// goroutine and teardown() so the terminal closes at most once and
	// teardown/onPTYExit always waits for and receives that single close error.
	closeTerminalOnce sync.Once
	termCloseErr      error
	testCloseTerminal func(terminalID string) error
	// awaited means a Close caller is waiting for the teardown's result. Set
	// only by Close, before it releases. A teardown error is posted on the
	// thread exactly when nobody awaits it once the teardown has run.
	awaited bool
	// launched is term.Open's success, set by NewSession before it returns
	// or starts the context watcher. A launched PTY ends with onPTYExit,
	// which signals completed; the exit path never reads launched, and every
	// Close-initiated teardown runs after NewSession returned or in its
	// failure path, so none reads it before its final value.
	launched bool
	// attachments is the set of live take-control claims, one per attaching
	// client (the app mints one per connection). Its size is the fan-out
	// refcount: the tee below is installed while it is non-empty and torn down
	// when the last claim goes. nil until the first attach. See attach.go.
	attachments map[*TerminalAttachment]struct{}
	// sink is the ONE live tee of raw PTY output for the take-control panes.
	// Every attachment hands in an equivalent sink, because the app answers a
	// chunk with one thread-keyed broadcast frame that every attached client
	// already receives; installing a tee per attachment would emit each chunk
	// once per client and every client would render the duplicates. The
	// terminal ring buffers output for replay regardless, so a session nobody
	// is attached to loses nothing.
	sink func(terminalID string, sequence uint64, data []byte)
	// controlHolder is the take-control input lease: the ONE attachment whose
	// human drives the PTY via WriteInput. While it is set, Send is refused so
	// AO's programmatic turns and the human's keystrokes never interleave into
	// the TUI composer, and another attachment's SetControl is refused rather
	// than silently taking the keyboard away. Cleared by the holder, or by the
	// holder's Release — which is what a dead WebSocket runs on its behalf.
	controlHolder *TerminalAttachment
	// Cold-start composer-ready gate (see composer_ready.go), all under mu.
	// onPTYOutput feeds raw output to noteComposerOutput until the composer bar
	// marker is seen (composerMarkerSeen); awaitComposerReady waits on that to
	// release the first Send. composerScanBuf is the bounded scratch tail the scan
	// matches against, released once the marker lands or the gate latches.
	// onPTYOutput already holds mu for the sink fan-out, so the gate adds no extra
	// lock on the output hot path.
	composerMarkerSeen bool
	composerReady      bool
	composerScanBuf    []byte

	// readyPoll / readyTimeout override the composer-ready poll cadence + bounded
	// fallback; zero means use the package defaults. Set once before first use
	// (a test shrinks them to exercise the timeout path fast) — read-only
	// thereafter, so they need no lock.
	readyPoll    time.Duration
	readyTimeout time.Duration

	logf func(format string, args ...any)

	// evlog, when non-nil, enables the debug-only diagnostics in debuglog.go:
	// the reconstructed envelope feed (the TUI analog of the headless provider's
	// raw stdio) and the per-request /v1/messages classification. nil unless
	// AGENT_OVERFLOW_DEBUG opts the shared provider-event logger in.
	evlog *logging.Logger
}

// newSessionParser is the parser a session feeds. Its replay echoes are
// synthesized from AO's sends (takeUserEcho) and nothing else, so each one is
// this app's own send whatever its text quotes.
func newSessionParser() *claude.Parser {
	p := claude.NewParser()
	p.SetReplaysAreOwnSends()
	return p
}

// NewSession spawns the interactive Claude TUI under a fresh gateway + hook
// relay and starts the parser feed. The session is live on return: the PTY is
// running and the proxy/relay are serving. ctx cancellation tears the session
// down (the app passes a background context and relies on Close).
func NewSession(ctx context.Context, threadID string, cfg Config, onEvent func(provider.ProviderEvent)) (s *Session, retErr error) {
	if onEvent == nil {
		return nil, fmt.Errorf("claudetui: onEvent callback is required")
	}
	if _, err := cfg.Home.ClaudeConfigDir(); err != nil {
		return nil, fmt.Errorf("claudetui: %w", err)
	}
	sessionStart, err := claude.NewSessionStartDelivery(cfg.SessionStartHook, cfg.SessionStartForget, cfg.Resume)
	if err != nil {
		return nil, fmt.Errorf("claudetui: %w", err)
	}

	s = &Session{
		threadID:  threadID,
		onEvent:   onEvent,
		parser:    newSessionParser(),
		feed:      make(chan json.RawMessage, 256),
		completed: make(chan struct{}),
		logf:      log.Printf,
		evlog:     cfg.EventLogger,
	}
	// Seed the parser with the resolved model so result usage can be priced
	// before the reconstructed init lands (mirrors the headless seed).
	s.parser.SetModel(cfg.Model)
	s.parser.SetSessionEffort(cfg.ReasoningEffort)
	s.parser.SetCLIVersion(cfg.InstalledCLIVersion)
	s.parser.SetModelAliases(maps.Clone(cfg.ModelAliases))
	s.parser.SetAgentLaunchLookup(cfg.AgentLaunchByTask)
	s.rec = newReconstructor(s.feedEnvelope)
	s.sessionStart = sessionStart
	s.sessionStartSince = time.Now()
	// Debug-gated: record per-request routing/reconstruction decisions to the
	// "decision" event stream only when the logger is live, so a production
	// session never builds a decisionLog (the hook stays nil). See debuglog.go.
	if s.evlog != nil {
		s.rec.debug = s.logDecision
	}

	// Anything started below is torn down by Close if a later step fails.
	// Captured now: the failure returns below write nil into the named
	// result, and Close must run on the session that was being built.
	building := s
	defer func() {
		if retErr != nil {
			_ = building.Close()
		}
	}()

	relay, err := newHookRelay(ctx, s.feedEnvelope, s.onSessionInfo, compactionHooks{
		arm:      s.armCompaction,
		finalize: s.finalizeCompaction,
	}, s.onProxyError)
	if err != nil {
		return nil, err
	}
	s.relay = relay
	relay.start()

	// Classify logging is debug-gated: attach the callback only when the event
	// logger is live so a production session does no extra per-request work.
	var onClassify func(requestClass, int, []byte)
	if s.evlog != nil {
		onClassify = s.logClassify
	}
	gw, err := newGateway(ctx, cfg.Upstream, s, s.onProxyError, onClassify)
	if err != nil {
		return nil, err
	}
	s.gateway = gw
	gw.start()

	s.startFeedLoop()

	// Materialize the system-prompt override before the launch and record the
	// path on the session in the same breath, so the deferred Close above
	// removes it on every remaining failure path — a launch that never
	// happened must not leave a 0600 prompt behind.
	systemPromptPath, err := claude.WriteSystemPromptFile(cfg.SystemPromptDir, cfg.SystemPrompt)
	if err != nil {
		return nil, fmt.Errorf("claudetui: %w", err)
	}
	s.mu.Lock()
	s.systemPromptPath = systemPromptPath
	s.mu.Unlock()
	appendSystemPromptPath, err := claude.WriteSystemPromptFile(cfg.SystemPromptDir, cfg.AppendSystemPrompt)
	if err != nil {
		return nil, fmt.Errorf("claudetui: %w", err)
	}
	s.mu.Lock()
	s.appendSystemPromptPath = appendSystemPromptPath
	s.mu.Unlock()
	mcpConfigPath, err := claude.WriteMCPConfigFile(cfg.SystemPromptDir, cfg.MCPServers)
	if err != nil {
		return nil, fmt.Errorf("claudetui: %w", err)
	}
	s.mu.Lock()
	s.mcpConfigPath = mcpConfigPath
	s.mu.Unlock()

	launchOpts, err := buildLaunchOptions(cfg, systemPromptPath, appendSystemPromptPath, mcpConfigPath, gw.baseURL(), relay.url(), relay.authToken())
	if err != nil {
		return nil, err
	}

	s.term = terminal.NewManager(s.onPTYOutput, s.onPTYExit)
	summary, err := s.term.Open(threadID, launchOpts)
	if err != nil {
		return nil, fmt.Errorf("claudetui: launch interactive claude: %w", err)
	}
	s.mu.Lock()
	s.launched = true
	s.terminalID = summary.TerminalID
	s.pid = summary.PID
	s.mu.Unlock()

	// Honor context cancellation as a teardown trigger for callers that pass a
	// real context; with the app's background context this parks until Close.
	go s.watchContext(ctx)

	return s, nil
}

func (s *Session) watchContext(ctx context.Context) {
	select {
	case <-ctx.Done():
		_ = s.closeFrom(false)
	case <-s.completed:
	}
}

// feedEnvelope enqueues one reconstructed envelope for the parser goroutine.
// Once teardown has closed admission the envelope is dropped: the gateway
// and relay have stopped by then, so only a call into the ended session
// (Interrupt) can still produce one.
func (s *Session) feedEnvelope(line json.RawMessage) {
	s.feedMu.RLock()
	defer s.feedMu.RUnlock()
	if s.feedClosed {
		return
	}
	s.feed <- line
}

// closeFeed closes admission and waits for the feed loop to parse what was
// accepted. A sender blocked on a full feed holds feedMu for reading, and
// the loop keeps draining, so the lock is reached.
func (s *Session) closeFeed() {
	s.feedMu.Lock()
	if !s.feedClosed && s.feed != nil {
		close(s.feed)
	}
	s.feedClosed = true
	s.feedMu.Unlock()
	if s.feedDone != nil {
		<-s.feedDone
	}
}

// startFeedLoop starts the parser goroutine.
func (s *Session) startFeedLoop() {
	s.feedDone = make(chan struct{})
	s.workers.Go(func() { s.feedLoop() })
}

// feedLoop is the single parser goroutine. It mirrors the headless read loop:
// one ParseLine call at a time, each resulting event emitted in order. A parse
// error is logged and skipped — one bad envelope must not wedge the stream.
//
// The reorder buffer restores the headless "tool start before completion"
// ordering that the wire+hook split can invert (see reorder.go). It is a
// feedLoop local: this goroutine is its only driver, so it stays lock-free and
// is torn down with the loop. Live streaming deltas — by far the highest
// frequency envelope and never part of tool ordering — skip it via a byte-prefix
// check so they pay neither the classification nor a full parse. When teardown
// closes the feed, the loop parses what is left in it, then the completions
// the buffer still holds, and returns.
func (s *Session) feedLoop() {
	defer close(s.feedDone)
	reorder := newFeedReorder()
	for line := range s.feed {
		if bytes.HasPrefix(line, streamEventPrefix) {
			s.parseAndEmit(line)
			continue
		}
		for _, env := range reorder.admit(line) {
			s.parseAndEmit(env)
		}
	}
	for _, env := range reorder.flush() {
		s.parseAndEmit(env)
	}
}

// parseAndEmit logs, parses, and serially emits one reconstructed envelope.
// Split out of feedLoop so the reorder buffer can replay several envelopes (a
// held completion released right after its tool_use start) through the identical
// path. A parse error is logged and skipped — one bad envelope must not wedge
// the stream.
func (s *Session) parseAndEmit(line json.RawMessage) {
	s.logEnvelope(line)
	events, err := s.parser.ParseLine(s.threadID, line)
	if err != nil {
		s.logf("claudetui: parse error: %v (line: %s)", err, truncate(line, 200))
		return
	}
	for _, evt := range events {
		if evt.Kind == provider.EventInit && evt.Meta != nil {
			var info provider.SessionInfo
			if json.Unmarshal(evt.Meta, &info) == nil && info.SessionID != "" {
				s.setSessionID(info.SessionID)
			}
		}
		s.emit(evt)
	}
}

// emit serializes a single normalized event to the app. Held across onEvent so
// the parser, proxy-error, and PTY-exit paths never interleave.
func (s *Session) emit(evt provider.ProviderEvent) {
	s.emitMu.Lock()
	s.onEvent(evt)
	s.emitMu.Unlock()
}

// --- agentTurnDriver (called from the gateway handler goroutine) ----------

// beginAgentTurn opens reconstruction for one classAgent /v1/messages request.
// Guarded so a parallel-subagent request can't race the shared init/turn state.
func (s *Session) beginAgentTurn(req *messagesRequest) *agentRequest {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	return s.rec.beginAgentRequest(req)
}

// beginSubagentTurn opens nesting reconstruction for one subagent request.
// Resolves the launching Agent tool_call from the request (cached by agentID, or
// content-matched on the subagent's task prompt) under the same lock as the
// launch registry. Returns nil when no launch matches, so the gateway forwards
// the request without reconstructing it rather than mis-attributing the
// subagent's work to the main thread.
func (s *Session) beginSubagentTurn(req *messagesRequest, agentID string) *agentRequest {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	parent := s.rec.resolveSubagentParent(agentID, firstUserText(req.Messages))
	if parent == "" {
		s.logf("claudetui: subagent request agent_id=%s has no matching Agent launch; not reconstructed", agentID)
		return nil
	}
	return s.rec.beginSubagentRequest(parent, req)
}

// beginCompactionCapture claims a classAgent request as the compaction
// summarizer when a compaction is armed (PreCompact seen), returning nil
// otherwise so the gateway falls through to normal routing. Under recMu like the
// other reconstructor mutators (it reads + clears the armed flag).
func (s *Session) beginCompactionCapture(req *messagesRequest) *agentRequest {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	return s.rec.beginCompactionCapture()
}

// endAgentTurn closes one request's reconstruction: emits the assembled
// assistant envelope, folds usage, and synthesizes the turn-closing result when
// the model is done.
func (s *Session) endAgentTurn(ar *agentRequest) {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	ar.end()
}

// armCompaction arms the compaction-summarizer capture (PreCompact hook). Under
// recMu like the other reconstructor mutators.
func (s *Session) armCompaction() {
	s.recMu.Lock()
	s.rec.armCompaction()
	s.recMu.Unlock()
}

// finalizeCompaction emits the Compacted boundary enriched with the captured
// summarizer thinking + the committed summary (PostCompact hook). Under recMu;
// the emit runs through the same feed channel the wire path uses, so it
// serializes with the parser goroutine.
func (s *Session) finalizeCompaction(trigger, summary string) {
	s.recMu.Lock()
	s.rec.finalizeCompaction(trigger, summary)
	s.recMu.Unlock()
	// The compaction's SessionStart hooks run after PostCompact; the next
	// main request carries the context.
	s.sessionStartMu.Lock()
	s.sessionStartSince = time.Now()
	s.sessionStart.Expect(provider.SessionStartAfterCompaction)
	s.sessionStartMu.Unlock()
}

// queueUserEcho records an AO Send on the reconstructor's pending-echo FIFO so
// the next main request confirms it with a user{isReplay} echo. Under recMu like
// the other reconstructor mutators. Called by Send after the submit write lands.
func (s *Session) queueUserEcho(content, uuid string) {
	s.recMu.Lock()
	s.rec.pushUserEcho(content, uuid)
	s.recMu.Unlock()
}

// onSessionInfo records identity from the SessionStart hook for both the
// SessionID() accessor and the reconstructed init envelope.
func (s *Session) onSessionInfo(sessionID, cwd, version string) {
	if sessionID != "" {
		s.setSessionID(sessionID)
	}
	s.recMu.Lock()
	s.rec.setSessionInfo(sessionID, cwd, version)
	s.recMu.Unlock()
}

// --- provider.Session -----------------------------------------------------

// Interrupt aborts the current turn. The TUI cancels on Esc, which also aborts
// the in-flight /v1/messages request (so the wire delivers no result). Because
// the TUI path has no control-ack channel, we additionally synthesize the
// interrupt result envelope the parser classifies as a user abort so the turn
// closes. See turndriver.interruptTurn for the ordering caveat when an Esc
// lands mid-stream.
func (s *Session) Interrupt(ctx context.Context) error {
	if err := s.writePTYCtx(ctx, []byte(interruptKey)); err != nil {
		return err
	}
	s.recMu.Lock()
	s.rec.interruptTurn()
	s.recMu.Unlock()
	return nil
}

// RespondToApproval has no work on the interactive provider: full-access
// auto-allows every tool at the relay, so no approval is ever pending. Returning
// an error surfaces a miswired call instead of silently succeeding.
func (s *Session) RespondToApproval(ctx context.Context, resp provider.ApprovalResponse) error {
	return fmt.Errorf("claudetui: tool approvals are auto-allowed in full-access; no approval pending for %q", resp.RequestID)
}

// RespondToUserInput delivers the human's AskUserQuestion answer to the blocked
// hook. The app emits EventUserInputResolved itself after this returns, so the
// session must not also emit it.
func (s *Session) RespondToUserInput(ctx context.Context, resp provider.UserInputResponse) error {
	return s.relay.respond(resp.RequestID, resp.Answers)
}

// PID returns the interactive claude's process id, which is also its
// process-group id (the PTY child is a session leader via Setsid) so the orphan
// reaper can group-kill the whole tree.
func (s *Session) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pid
}

// Connection returns the single-PTY connection backing this claude-tui session.
func (s *Session) Connection() provider.Connection {
	if s == nil {
		return nil
	}
	// completed follows the PTY process's exit (onPTYExit) or a launch the
	// terminal never accepted, so it is also Exited.
	return provider.FuncConnection{
		PIDFn:    s.PID,
		DoneCh:   s.completed,
		ExitedCh: s.completed,
		CloseFn:  s.Close,
	}
}

// OwnedProcesses returns this PTY session's process root for dev-server attribution.
func (s *Session) OwnedProcesses() []provider.OwnedProcess {
	pid := s.PID()
	if pid <= 0 {
		return nil
	}
	return []provider.OwnedProcess{{PID: pid, PGID: pid}}
}

// SessionID returns the provider session ref, learned from the SessionStart
// hook or the reconstructed init. Empty until one of those arrives.
func (s *Session) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// Close ends the PTY and releases the session, and returns once the session
// has ended (completed): after the teardown pair is emitted when the
// terminal accepted the launch. Every call, first or later, returns the
// teardown's error. Nil-safe for the parts a failed NewSession never built,
// which reuses it.
//
// The wait is bounded by the terminal: its Close returns once the process
// has exited, and its output goroutine then drains at most a bounded tail
// and runs onPTYExit whether or not the process group could be emptied. A
// failed Open starts no output goroutine, so there is no onPTYExit to wait
// for; launched is false and the teardown's return completes the session.
func (s *Session) Close() error {
	return s.closeFrom(true)
}

// MarkClosing records that an intentional teardown of this session has begun
// so aborting a stalled PTY write during StopSession emits an intentional
// disconnect with no unexpected crash or auto-reconnect. Idempotent.
func (s *Session) MarkClosing() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
}

// closeFrom is the host's end of the session; awaited says the caller
// receives the teardown's result.
func (s *Session) closeFrom(awaited bool) error {
	s.mu.Lock()
	first := !s.closeStarted
	s.closeStarted = true
	s.closing = true
	if awaited {
		s.awaited = true
	}
	launched := s.launched
	s.mu.Unlock()
	if first {
		s.release()
		if !launched {
			close(s.completed)
		}
	}
	<-s.completed
	return s.teardownErr
}

// release runs teardown once; a caller that arrives while another runs it
// waits for that run. Whichever ending runs it, a teardown error that no
// Close caller awaits by then is posted on the thread before the run
// returns, so it precedes the teardown pair. Close reads the error after
// completed.
func (s *Session) release() {
	s.teardownOnce.Do(func() {
		s.teardownErr = s.teardown()
		if s.teardownErr == nil {
			return
		}
		s.mu.Lock()
		awaited := s.awaited
		s.mu.Unlock()
		if !awaited {
			s.emitNonFatalError(fmt.Sprintf("release the session: %v", s.teardownErr))
		}
	})
}

// teardown ends the session in one order for every ending. It runs on the
// goroutine of Close, of the context watcher, or of the terminal's output
// (onPTYExit), and waits on none of them: the terminal's Close waits for
// the process, not for its output goroutine.
//
//  1. End the PTY. After a self-exit the terminal has already dropped it
//     and this is a no-op; a process that exits before NewSession records
//     terminalID leaves it empty.
//  2. Stop the gateway and the relay and join their handlers, while the
//     feed loop still parses what they hand it.
//  3. Close feed admission and join the loop once it has parsed everything
//     accepted, in order.
//  4. Settle the SessionStart delivery: nothing can arm it any more.
//  5. Release parser state and remove the prompt files, the CLI being gone.
//
// Every source of events but onPTYExit has returned when it does.
func (s *Session) teardown() error {
	s.mu.Lock()
	systemPromptPath := s.systemPromptPath
	appendSystemPromptPath := s.appendSystemPromptPath
	mcpConfigPath := s.mcpConfigPath
	s.mu.Unlock()

	var errs []error
	if err := s.closeTerminal(); err != nil {
		errs = append(errs, err)
	}
	if s.gateway != nil {
		if err := s.gateway.close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.relay != nil {
		if err := s.relay.close(); err != nil {
			errs = append(errs, err)
		}
	}
	// The feed loop is the parser's only driver and may be inside ParseLine:
	// join it before releasing parser state.
	s.closeFeed()

	// A delivery no model request settled may not have arrived, and the
	// next session resumes without the hook: its prompts must deliver the
	// whole memory.
	s.sessionStartMu.Lock()
	if after := s.sessionStart.Expecting(); after != "" {
		s.logf("claudetui: session ended before a model request showed whether its SessionStart hooks delivered after its %s", after)
		if warning := s.sessionStart.ForgetWhilePending(); warning != "" {
			s.emitNonFatalError(warning)
		}
	}
	s.sessionStartMu.Unlock()

	if s.parser != nil {
		s.parser.Close()
	}
	// Best-effort with a log line, same as headless.
	claude.RemoveSystemPromptFile(systemPromptPath)
	claude.RemoveSystemPromptFile(appendSystemPromptPath)
	claude.RemoveMCPConfigFile(mcpConfigPath)
	s.workers.Close()
	return errors.Join(errs...)
}

// --- PTY callbacks --------------------------------------------------------

// onPTYOutput fans raw terminal output to the attach sink when one is wired.
// The terminal ring buffers output for replay independently, so a nil sink
// simply means "nobody is attached yet."
func (s *Session) onPTYOutput(threadID, terminalID string, sequence uint64, data []byte) {
	s.mu.Lock()
	// Feed the cold-start composer-ready gate until it latches: scan boot output
	// for the composer bar marker so the first Send waits until claude has mounted
	// its composer and is parked reading input. noteComposerOutput no-ops once the
	// marker is seen or the gate has latched, so a warm session pays nothing extra
	// here (this lock is already taken for the sink fan-out below).
	s.noteComposerOutput(data)
	sink := s.sink
	s.mu.Unlock()
	if sink != nil {
		sink(terminalID, sequence, data)
	}
}

// onPTYExit releases the session and surfaces interactive-claude death. A
// non-host-initiated exit (the process died or the user quit it in
// take-control) emits the "error" session-status triage promotes to
// session_died + a truncated turn-complete; the trailing "disconnected" clears
// live state. A host-initiated Close skips the error and just disconnects.
func (s *Session) onPTYExit(threadID, terminalID string, status terminal.ExitStatus) {
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()

	// The process is gone, so the session releases what it held for it
	// whether or not Close asked; while another ending runs the release this
	// waits for it. The release returns with every other source of events
	// joined, so nothing follows "disconnected".
	s.release()

	// Same two events, same order, same reason as both stdio read loops —
	// only the meta source differs (a PTY exit status, not a subprocess
	// exit). See provider.EmitTeardownStatus for why the pair is load-bearing.
	// The exit path signals completion whatever launched says: this callback
	// is the proof that the terminal accepted the launch.
	provider.EmitTeardownStatusWithMeta(s.emit, s.threadID, ptyExitMeta(status), closing)
	close(s.completed)
}

// onProxyError surfaces a gateway/relay infrastructure failure as a non-fatal
// error event and logs it. These are rare (serve failure, a mid-stream client
// write error) and never carry credential-bearing detail.
func (s *Session) onProxyError(err error) {
	if err == nil {
		return
	}
	s.emitNonFatalError(err.Error())
}

// emitNonFatalError logs message and puts it on the thread as an error the
// session continues after.
func (s *Session) emitNonFatalError(message string) {
	s.logf("claudetui: %s", message)
	s.emit(provider.ProviderEvent{
		Kind:      provider.EventError,
		ThreadID:  s.threadID,
		Content:   message,
		Meta:      mustMarshal(map[string]any{"fatal": false}),
		Timestamp: time.Now(),
	})
}

// --- helpers --------------------------------------------------------------

// writePTY writes raw bytes to the interactive claude's PTY.
func (s *Session) writePTY(data []byte) error {
	s.mu.Lock()
	term, terminalID := s.term, s.terminalID
	s.mu.Unlock()
	if term == nil || terminalID == "" {
		return fmt.Errorf("claudetui: no live terminal to write to")
	}
	return term.Write(terminalID, data)
}

// closeTerminal closes the underlying PTY at most once and returns that single
// close error to every caller (both a stalled-write abort goroutine and
// teardown/onPTYExit).
func (s *Session) closeTerminal() error {
	s.mu.Lock()
	term, terminalID := s.term, s.terminalID
	closeFn := s.testCloseTerminal
	s.mu.Unlock()
	if (term == nil && closeFn == nil) || terminalID == "" {
		return nil
	}
	s.closeTerminalOnce.Do(func() {
		if closeFn != nil {
			s.termCloseErr = closeFn(terminalID)
			return
		}
		s.termCloseErr = term.Close(terminalID)
	})
	return s.termCloseErr
}

// writePTYCtx writes raw bytes to the PTY while honoring ctx cancellation: if
// StopSession marked the session closing and cancelled ctx while Write is
// stalled on a full PTY buffer, closing the PTY wakes the blocked Write cleanly
// without triggering an unexpected crash or auto-reconnect.
func (s *Session) writePTYCtx(ctx context.Context, data []byte) error {
	if ctx == nil {
		return s.writePTY(data)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var stopAfter func() bool
	if ctx.Done() != nil {
		stopAfter = context.AfterFunc(ctx, func() {
			s.mu.Lock()
			closing := s.closing
			s.mu.Unlock()
			if closing {
				s.workers.Go(func() { _ = s.closeTerminal() })
			}
		})
	}
	err := s.writePTY(data)
	if stopAfter != nil {
		stopAfter()
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (s *Session) setSessionID(id string) {
	s.mu.Lock()
	s.sessionID = id
	s.mu.Unlock()
}

// ptyExitMeta renders a chat-safe ProcessExitInfo from a terminal exit. It
// synthesizes the reason from the controlled code/signal rather than passing
// terminal.ExitStatus.Reason (which can embed host text) into the chat-visible
// field — see provider.ProcessExitInfo's security note.
func ptyExitMeta(status terminal.ExitStatus) json.RawMessage {
	var info provider.ProcessExitInfo
	switch {
	case status.Signal != 0:
		info.Signal = status.Signal.String()
		info.Reason = "provider session terminated by signal " + info.Signal
	case status.Code != 0:
		info.ExitCode = status.Code
		info.Reason = "provider session exited with code " + strconv.Itoa(status.Code)
	default:
		info.Reason = "provider session ended"
	}
	return mustMarshal(info)
}

// truncate bounds a byte slice for log lines.
func truncate(b []byte, max int) string {
	if len(b) <= max {
		return string(b)
	}
	return string(b[:max])
}
