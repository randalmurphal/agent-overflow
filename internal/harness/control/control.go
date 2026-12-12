// Package control is the private wire between the harness backend and
// the ao-mockprovider processes it spawns (indirectly, via the app's
// normal provider spawn path). The backend runs a loopback HTTP server;
// each mock dials it at boot using the address + token inherited from
// the backend's environment, registers itself, receives its scenario,
// then long-polls for live commands (advance a wait gate, inject
// frames, kill the process) and reports progress back — which the
// backend re-emits as harness:mock events so tests can await scenario
// step boundaries instead of sleeping.
//
// The same listener answers the fake forge CLI (cmd/ao-mockforge): each
// gh or glab invocation an isolated boot makes is one POST /forge
// round trip (forge.go).
//
// Deliberately not the app transport: the transport boundary invariant
// keeps that wire for UI clients only, and a second tiny listener means
// mock traffic can never interleave with (or authenticate as) a UI
// connection.
package control

import (
	"encoding/json"
	"errors"
)

// ErrUnknownMock is what a request naming a mock the server has no
// registration for answers with. It is TERMINAL for the mock that hit
// it: the harness dropped the registration (reset, reap) and no later
// poll can ever succeed, so Poll stops instead of re-dialling forever.
var ErrUnknownMock = errors.New("control: unknown mock")

// Env variable names through which the backend hands mocks the control
// endpoint. Set by runHarness before App.Start so every provider spawn
// (os.Environ inheritance) carries them.
const (
	EnvAddr  = "AO_HARNESS_CONTROL"
	EnvToken = "AO_HARNESS_CONTROL_TOKEN"
	// EnvTranscriptHome is set only by a fully isolated harness boot. It is
	// the mock's stand-in for a provider home: the Claude adapter writes its
	// synthetic transcript there so a backend restart can exercise the real
	// cold-resume preflight, and the Codex adapter records each thread's
	// history mode there so a cold or fork-fallback throwaway resume still
	// knows whether the thread is revertible.
	// Neither ever touches a developer's provider home; without this
	// variable both behaviours are simply absent.
	EnvTranscriptHome = "AO_HARNESS_TRANSCRIPT_HOME"
	// EnvWorkspaceRoot is set only by a fully isolated harness boot, to the
	// instance data root. A mock refuses workspace mutations (writeFile)
	// when its cwd is outside that tree, so a harness booted on a store
	// that names a real repository cannot edit it. Absent means no
	// restriction, which is the standalone binary-test case.
	EnvWorkspaceRoot = "AO_HARNESS_WORKSPACE_ROOT"
)

// Registration is what a mock reports about itself at boot.
type Registration struct {
	// Protocol is scenario.ProviderClaude or scenario.ProviderCodex —
	// which stdio protocol the mock detected from its argv.
	Protocol string `json:"protocol"`
	// Cwd is the mock's working directory — the workspace the app
	// spawned it in. The only cross-process key that correlates a mock
	// to a thread.
	Cwd string `json:"cwd"`
	PID int    `json:"pid"`
	// ResumeRef carries Claude's `--resume` value when the app is
	// resuming, so scenario ${VAR} substitution and assignment logic
	// (harnessScenarioRule.SessionRef) can react.
	//
	// It is argv-derived and read once, at process start, which bounds
	// what it can say. It is EMPTY on a session's first spawn — there is
	// nothing to resume yet — and always empty for Codex, whose
	// app-server resumes a thread through the thread/resume JSON-RPC
	// method on an already-registered process rather than through a
	// launch flag. Anything keyed on it must treat empty as "no session
	// identity available", never as a match.
	ResumeRef string `json:"resumeRef,omitempty"`
}

// RegisterResponse hands the mock its identity and script.
type RegisterResponse struct {
	// MockID names this mock instance in commands, reports, and
	// harness:mock events ("mock-1", "mock-2", ... in spawn order).
	MockID string `json:"mockId"`
	// Scenario is the full scenario JSON the mock must execute.
	Scenario json.RawMessage `json:"scenario"`
	// FixtureRoot resolves relative FixtureStep paths.
	FixtureRoot string `json:"fixtureRoot"`
}

// Command is a live instruction to a running mock.
type Command struct {
	// Type: "advance" (release a waitSignal/stall gate), "emit" (write
	// the given wire lines immediately), "exit" (terminate with Code).
	Type string `json:"type"`
	// Name targets a named waitSignal gate; empty releases whichever
	// gate is open.
	Name string `json:"name,omitempty"`
	// Lines for "emit" — substituted against the mock's current Vars.
	Lines []string `json:"lines,omitempty"`
	// Code for "exit".
	Code int `json:"code,omitempty"`
	// Error is the failure text for "login_complete". Empty settles the
	// sign-in successfully, which is the only value that also writes a
	// credential into the isolated login home.
	Error string `json:"error,omitempty"`
}

// Command types.
const (
	CommandAdvance = "advance"
	CommandEmit    = "emit"
	CommandExit    = "exit"
	// CommandLoginComplete settles the account sign-in a mock started.
	//
	// It exists because the Codex device-code flow has no client-driven
	// finish: the person types the code on another screen and the
	// app-server announces `account/login/completed` on its own. Nothing a
	// test can write to the mock's stdin reaches that moment, and a plain
	// "emit" cannot serve either — the completion has to be paired with the
	// credential the adoption epilogue then reads out of the login home, and
	// only the mock knows where that home is.
	//
	// Claude's remote sign-in needs no counterpart: it finishes on the code
	// the person pastes back, which travels the ordinary control channel.
	CommandLoginComplete = "login_complete"
)

// Report is a progress event from mock to backend. The backend wraps
// it (with MockID, Cwd) into a harness:mock bus event.
type Report struct {
	// Kind: "registered", "user_input", "turn_started",
	// "turn_interrupted", "step_started", "step_completed",
	// "waiting_signal", "approval_pending", "approval_decided",
	// "history_cut", "mcp_result", "mcp_tools", "scenario_done",
	// "exiting".
	Kind string `json:"kind"`
	// Turn is the 1-based user-turn index (0 for lifecycle reports).
	Turn int `json:"turn,omitempty"`
	// Step is the 1-based step index within the turn.
	Step int `json:"step,omitempty"`
	// Detail is kind-specific: step action name, wait-gate name,
	// approval decision, exit code.
	Detail string `json:"detail,omitempty"`
	// Input is the user text the mock received on the wire, set on
	// ReportUserInput. It is the ONLY surface that answers "what did the
	// app actually send the provider" — the transcript stores what the
	// user typed, which is deliberately not the same string once the send
	// path expands a composer command. ReportHistoryCut reuses it for the
	// anchor turn id, which is the same question about a different frame.
	Input string `json:"input,omitempty"`
	// SessionRef is the provider session that received Input: Claude's
	// session id or Codex's thread id. A process id cannot answer this for
	// Codex because one app-server process may host multiple threads.
	SessionRef string `json:"sessionRef,omitempty"`
	// SessionConfig is set only on ReportSessionConfig reports.
	SessionConfig *SessionConfig `json:"sessionConfig,omitempty"`
	// InjectedItems is set only on ReportInjectedItems reports.
	InjectedItems []InjectedItem `json:"injectedItems,omitempty"`
	// SessionStartRun is set only on ReportSessionStartContext reports.
	SessionStartRun *SessionStartRun `json:"sessionStartRun,omitempty"`
	// Gate names the waitSignal gate an advance report concerns: the gate
	// that was RELEASED (ReportAdvanceReleased) or the name the buffered
	// advance carried (ReportAdvanceBuffered). Empty is a real value on
	// both — an unnamed advance releases whichever gate is open, and an
	// unnamed gate (an indefinite `stall`) is released by any advance.
	Gate string `json:"gate,omitempty"`
	// Result is the text an mcpCall step's tool returned, or the error
	// text of a call that could not be made; on ReportMcpTools it is the
	// listing JSON; on ReportApprovalDecided it is the response body the
	// app answered the approval with. Set only on those three. It is the server's own answer,
	// never the endpoint, headers or token the mock called it through.
	Result string `json:"result,omitempty"`
	// IsError marks a ReportMcpResult or ReportMcpTools whose call failed: a missing
	// server, a transport error, a timeout, a JSON-RPC error, or a tool
	// result with `isError: true`. Result then carries the failure text
	// the provider wire also reports.
	IsError bool `json:"isError,omitempty"`
	// OpenGate is the gate that was open at the moment an advance was
	// BUFFERED, i.e. the gate the advance did not match. Empty when no
	// gate was open at all, which is the ordinary racing-ahead case.
	// Set only on ReportAdvanceBuffered.
	OpenGate string `json:"openGate,omitempty"`
	// Startup marks a waiting_signal, advance_released or advance_buffered
	// report about the scenario's startupGate rather than a step gate. The
	// startup gate is held once per process, beside any step gate, so it
	// is projected on its own (MockInfo.StartupGate).
	Startup bool `json:"startup,omitempty"`
}

// Report kinds. Tests await these via harness:mock events; renaming any
// is a breaking change to e2e helpers.
const (
	ReportRegistered = "registered"
	// ReportUserInput carries the text of one inbound user message, posted
	// by the protocol adapter the moment the app writes it — before the
	// turn's steps run, so a test can await the input and the turn's
	// completion independently.
	ReportUserInput       = "user_input"
	ReportTurnStarted     = "turn_started"
	ReportTurnInterrupted = "turn_interrupted"
	ReportStepStarted     = "step_started"
	ReportStepCompleted   = "step_completed"
	ReportWaitingSignal   = "waiting_signal"
	ReportApprovalPending = "approval_pending"
	ReportApprovalDecided = "approval_decided"
	ReportScenarioDone    = "scenario_done"
	ReportExiting         = "exiting"
	// ReportHistoryCut names the provider-history truncation the app just
	// asked for on a Codex thread: Detail is the method ("thread/revert"
	// or "thread/fork"), SessionRef the thread it named, Input the anchor
	// turn id. Posted BEFORE the answer, so a test can assert WHICH of
	// the two cuts the app chose without racing the response — the
	// choice is version- and history-mode-gated, and its only other
	// symptom (a thread id that did or did not change) cannot say
	// whether a refused revert was even attempted.
	ReportHistoryCut = "history_cut"
	// ReportHistoryResumed names one input a Codex thread/resume found in
	// the thread's history (scenario.CodexOptions.KeepHistory): Input is
	// the text, SessionRef the thread.
	ReportHistoryResumed = "history_resumed"
	// ReportAdvanceReleased is posted when an advance command actually
	// opens a gate — either because the gate was already open when the
	// advance arrived, or because a buffered advance was consumed the
	// moment the gate opened. Gate carries the gate's name.
	ReportAdvanceReleased = "advance_released"
	// ReportAdvanceBuffered is posted when an advance matched nothing and
	// was parked for the gate that has not opened yet (the documented
	// race tolerance). Gate carries the advance's name, OpenGate the gate
	// that was open and did not match (empty when none was).
	//
	// Detail is empty for a real buffering and AdvanceDroppedDetail when
	// the advance was DISCARDED instead — the per-turn buffer was already
	// at maxPendingAdvances. Both are visible on the same kind because
	// both answer the same question ("my advance did nothing, why?");
	// only the discard is a mistake in the driving test.
	ReportAdvanceBuffered = "advance_buffered"
	// ReportFixtureError names a step that could not do its job: a
	// fixture file that would not read, a writeFile that was rejected or
	// failed. Detail is the reason. Without it such a turn emits nothing
	// and the app sees a silent provider with no signal anywhere but the
	// mock's stderr.
	ReportFixtureError = "fixture_error"
	// ReportMcpResult carries the outcome of an mcpCall step: Detail is
	// "<server>/<tool>", Result the joined text the tool returned (or the
	// failure text), IsError whether the call failed. Posted after the
	// result frame reaches the provider wire, so a spec that awaits it
	// can then assert on what the app did with the call.
	//
	// A call the turn's interrupt aborted reports here too, with IsError
	// and no result frame on the wire: the interrupted turn's terminal
	// sequence settles the row instead.
	ReportMcpResult = "mcp_result"
	// ReportMcpTools carries an mcpList step's answer: Detail is the
	// server name, Result a JSON object with the server's `instructions`
	// and its `tools` in the order it listed them, IsError whether the
	// listing failed. It is the only surface that says which tools a
	// live session can actually see, which is what a spec asserts a
	// capability switch on: the flip removes them from a session that was
	// never restarted, and nothing on the provider wire says so.
	ReportMcpTools = "mcp_tools"
	// ReportSessionConfig carries the permission/sandbox configuration the
	// app actually launched this session with. Posted once per mock as soon
	// as it is observable — for Claude that is argv at boot, for Codex the
	// thread/start params, or the thread/resume params of a process that
	// only resumed.
	ReportSessionConfig = "session_config"
	// ReportInjectedItems carries the messages a Codex mock received
	// through `thread/inject_items`: SessionRef is the thread, and
	// InjectedItems the messages in request order. Posted before the
	// answer. It is how a spec sees the developer instructions the app
	// injects into a resumed thread, which no turn input carries.
	ReportInjectedItems = "injected_items"
	// ReportSessionStartContext carries one run of the SessionStart hooks
	// a mock's session configuration declares, or of its UserPromptSubmit
	// hooks for one prompt: SessionRef is the session, SessionStartRun the
	// source the hooks ran for and the context each delivered. Posted
	// after the run's start frames and before the frames of its outcome
	// (Claude's hook_response, Codex's hook/completed). It is how a spec
	// sees what a standing agent's home hooks gave the model, which no
	// turn input or launch argument carries.
	ReportSessionStartContext = "session_start_context"
	// ReportStopHook carries one run of a Stop hook a Claude mock's
	// session configuration declares, at the end of a turn the model
	// ended: SessionRef is the session, Detail "block" when the run kept
	// the turn going and "allow" when it let the turn end, and Input the
	// reason a block gives the model as its next input. Posted before the
	// frames of its outcome. It is how a spec sees a posts session's
	// turn-end reminder, which the CLI writes no visible frame for.
	ReportStopHook = "stop_hook"
)

// SessionStartRun is one run of a session's SessionStart hooks, or of its
// UserPromptSubmit hooks for one prompt: the source they ran for
// ("startup", "compact", ..., "prompt" for a prompt) and, in configuration
// order, the context each hook that succeeded delivered to the model.
// Contexts is empty, never nil, when no hook delivered.
type SessionStartRun struct {
	Source   string   `json:"source"`
	Contexts []string `json:"contexts"`
}

// InjectedItem is one message item of a `thread/inject_items` request:
// its role and the text of its content parts, joined.
type InjectedItem struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// AdvanceDroppedDetail is the ReportAdvanceBuffered Detail marking an
// advance that was thrown away rather than parked, because the turn's
// buffer was full. The control server keys on it too: a dropped advance
// must not join MockInfo.PendingAdvances.
const AdvanceDroppedDetail = "dropped: advance buffer full"

// SessionConfig is the provider launch configuration a mock observed the app
// request. It exists so a test can assert what the app ASKED the provider for,
// which is the only part of runtime-mode and MCP wiring AO owns — whether the
// real CLI then honours it is a provider-behaviour question answered by
// spikes, not by the harness.
//
// The fields are deliberately per-provider rather than a normalized mode: the
// point of the assertion is to catch a wrong mapping, and a normalized shape
// would launder exactly the mistake under test.
type SessionConfig struct {
	// PermissionMode is Claude's --permission-mode value ("" when the flag
	// was omitted, which is the supervised default).
	PermissionMode string `json:"permissionMode,omitempty"`
	// DisallowedTools lists Claude's --disallowedTools values in argv order.
	DisallowedTools []string `json:"disallowedTools,omitempty"`
	// Sandbox is Codex's thread/start `sandbox`.
	Sandbox string `json:"sandbox,omitempty"`
	// ApprovalPolicy is Codex's thread/start `approvalPolicy`.
	ApprovalPolicy string `json:"approvalPolicy,omitempty"`
	// MCPServers lists only server names observed in Claude's --mcp-config or
	// Codex's thread/start config.mcp_servers. URLs, headers and credentials
	// stay out of harness reports and evidence logs.
	MCPServers []string `json:"mcpServers,omitempty"`
	// SystemPrompt is the content of the file Claude's --system-prompt-file
	// named, read at launch ("" when the flag was omitted). This is the
	// rendered system prompt override as the model would see it.
	SystemPrompt string `json:"systemPrompt,omitempty"`
	// AppendSystemPrompt is the content of the file Claude's
	// --append-system-prompt-file named, read the way the CLI reads it ("" when
	// the flag was omitted). This is the app guide as the model would see it.
	AppendSystemPrompt string `json:"appendSystemPrompt,omitempty"`
	// SystemPromptSnapshot is Claude's --system-prompt-snapshot value ("" when
	// the flag was omitted, which is what an unknown or old CLI version gets).
	SystemPromptSnapshot string `json:"systemPromptSnapshot,omitempty"`
	// DeveloperInstructions is Codex's thread/start or thread/resume
	// `developerInstructions`: the app guide, a standing agent's home block
	// and the on servers' guides, composed by the app.
	DeveloperInstructions string `json:"developerInstructions,omitempty"`
	// Resumed marks a Codex report taken from thread/resume, which a mock
	// posts only when no thread/start came first. Claude reports argv, so
	// its resume is an ordinary report of a process started with --resume.
	Resumed bool `json:"resumed,omitempty"`
	// BashMaxTimeoutMs is the BASH_MAX_TIMEOUT_MS a Claude mock was spawned
	// with ("" when the variable was absent).
	BashMaxTimeoutMs string `json:"bashMaxTimeoutMs,omitempty"`
	// CleanupPeriodDays is the `cleanupPeriodDays` in Claude's --settings
	// block (0 when the flag or the key was absent).
	CleanupPeriodDays int `json:"cleanupPeriodDays,omitempty"`
}
