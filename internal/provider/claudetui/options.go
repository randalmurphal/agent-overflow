package claudetui

import (
	"agent-overflow/internal/logging"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
)

// Config is the resolved launch configuration for an interactive Claude TUI
// session. The app fills Binary / HookCmd / Env / EventLogger (process-level
// facts the session-options abstraction doesn't carry); the rest derives from
// SessionOptions via ConfigFromOptions.
type Config struct {
	ContextEnv map[string]string
	// Binary is the resolved `claude` executable path (app-provided, same
	// source as the headless provider's binary).
	Binary string
	// Home is the provider home Agent Overflow reads and writes this
	// session's files under. The process still inherits its own home from
	// the environment (provider.Home). Required: NewSession refuses the zero
	// value (provider.ErrNoHome) and a home with no Claude directory
	// (provider.ErrNotInHome).
	Home provider.Home
	// HookCmd is the absolute path to the AO executable that hosts the
	// __claude-hook subcommand. Empty means "use the running executable".
	HookCmd string
	// EventLogger, when non-nil, enables the debug-only diagnostics in
	// debuglog.go: the reconstructed envelope feed and the per-request
	// /v1/messages classification. The app sets it to the same gated logger the
	// headless provider uses (NewProviderEventLogger, nil unless
	// AGENT_OVERFLOW_DEBUG opts in), so a production session pays nothing.
	EventLogger *logging.Logger
	// Reaper ends the interactive claude's process group if the backend dies
	// first. It is handed the group as the pty starts and released when the
	// process exits.
	Reaper procutil.Reaper
	// Model is the resolved model id (incl. the [1m] suffix when extended
	// context is requested), reusing the headless model resolution.
	Model string
	// WorkDir is the workspace the TUI operates in (must be set).
	WorkDir string
	// Resume, when set, is the provider session ref to resume (--resume).
	Resume string
	// AdditionalDirs are extra roots the session may read outside its
	// workspace, one `--add-dir <dir>` each — same flag, same reason as the
	// headless provider's field: the app stamps the attachments root so a
	// Read of an attached file never raises a permission prompt. One binary,
	// one answer; a take-control session must not be the surface that
	// prompts.
	AdditionalDirs []string
	// AccessDirs are folders outside the workspace the session may read and
	// write, granted as claude.Config.AccessDirs grants them: in the
	// session's `--settings` block (hookSettingsJSON).
	AccessDirs []string
	// ReadFiles are exact absolute file paths outside the workspace that the
	// session may Read without prompting, granted via `permissions.allow`
	// `Read(//<path>)` rules in the session's `--settings` block.
	ReadFiles []string
	// SystemPrompt REPLACES the CLI's default system prompt for this
	// session. It reaches the TUI as `--system-prompt-file <path>`, never as
	// an argv value — same MAX_ARG_STRLEN / /proc reasoning as the headless
	// provider, and the same writer (claude.WriteSystemPromptFile). The
	// interactive TUI honors the flag exactly as headless does: the
	// request's `system` array becomes [billing header, the TUI's fixed
	// identity line, this text] (spike-verified 2.1.234 via PTY + wire
	// capture). Empty means "the CLI keeps its own prompt".
	SystemPrompt string
	// AppendSystemPrompt follows the prompt the session otherwise runs with
	// (the CLI's default body, or SystemPrompt), joined by one blank line,
	// via `--append-system-prompt-file <path>`: a second file from the
	// same writer, removed with the first. The TUI composes it exactly as
	// headless does (spike-verified 2.1.284 via PTY + wire capture). The
	// app stamps its guide here (internal/app/app_agent_guide.go).
	AppendSystemPrompt string
	// SessionStartHook runs at a fresh start, after a compaction and after a
	// clear, and its PromptCommand at each prompt, registered beside the
	// relay in the `--settings` payload (claude.SessionStartHookGroup,
	// claude.UserPromptSubmitHookGroup). The gateway checks the first main
	// request after a start or a compaction for its context and reports a
	// warning when it is missing (Session.observeMainRequest). nil for
	// none.
	SessionStartHook *provider.SessionStartHook
	// SessionStartForget forgets what the thread's records say its model
	// was shown, so the next prompt delivers the whole memory: it runs when
	// a start or a compaction ended without the hook's output. nil for
	// nothing.
	SessionStartForget func() error
	// NativeMemoryOff turns Claude Code's auto memory off for the session,
	// as claude.Config.NativeMemoryOff does: `autoMemoryEnabled: false` in
	// the session's `--settings` block (hookSettingsJSON), with
	// claude.AutoMemoryOffEnv=1 in the block's env.
	NativeMemoryOff bool
	// SystemPromptDir is the directory both prompt files are created in;
	// required when either prompt is set. Same contract as
	// claude.Config.SystemPromptDir.
	SystemPromptDir string
	// InstalledCLIVersion is the binary's version as the app last read it,
	// empty when unknown; gates claude.SystemPromptSnapshotArgs, which the
	// TUI honors like headless (same 2.1.284 capture).
	InstalledCLIVersion string
	// MCPServers are the MCP servers registered for this session, passed as
	// one `--mcp-config <json>` in the shape the headless provider uses
	// (claude.MCPConfigJSON). The app registers only its workflow tools
	// here; empty omits the flag.
	MCPServers map[string]any
	// AllowedTools admits tools without a permission prompt, one
	// `--allowedTools <name>` each, through the same argv boundary as the
	// headless provider (claude.SanitizeAllowedTools).
	AllowedTools []string
	// DisallowedTools are the tool names removed from the session outright
	// via one `--disallowedTools <name>` flag each; their schemas never
	// reach the request (spike-verified 2.1.234, same capture).
	//
	// Unlike the headless provider's field this is EXACTLY the settings
	// list, with no runtime-mode strip unioned in: Capabilities.
	// EnforcesRuntimeMode is false for claude-tui because the real TUI owns
	// approvals, so every tier must stay inert here by construction.
	//
	// Contract: the names here have already been through
	// claude.SanitizeDisallowedTools, so the launch appends each one
	// verbatim. Build this through ConfigFromOptions rather than by hand.
	DisallowedTools []string
	// DisableTodoReminders exports CLAUDE_CODE_TODO_REMINDER_MODE=off
	// into the PTY environment (as a default a value already in Env
	// outranks — same posture as the todo-tools opt-in; see buildEnv).
	// Silences the CLI's periodic "track your work with the todo tools"
	// nudge while keeping the tools.
	DisableTodoReminders bool
	// TaskListID is exported as CLAUDE_CODE_TASK_LIST_ID, an OWNED key like
	// the gateway URL: buildEnv drops any inherited value and states this
	// one. Same value and same reason as the headless Config.TaskListID (one
	// binary, one task directory per live session).
	TaskListID string
	// ReasoningEffort is the resolved `--effort` value (low/medium/high/xhigh/
	// max), already mapped from SessionOptions by claude.ConfigFromOptions.
	// Empty means "omit the flag" so the CLI keeps its own default. The
	// interactive TUI honors the same global --effort flag headless does;
	// without passing it the session runs at the model's default tier (xhigh on
	// opus-4-8) regardless of the AO selection.
	ReasoningEffort string
	// ModelAliases is the CLI's own alias map (claude.ModelAliases over the
	// probe's model rows), which resolves an Agent launch's `model` alias.
	// Spawn-stamped by the app like claude.Config.ModelAliases; nil when no
	// probe has reported.
	ModelAliases map[string]string
	// AgentLaunchByTask is claude.Config.AgentLaunchByTask: the thread
	// history's record of an agent launch an earlier process ran, which a
	// §E6 resume of it needs. Spawn-stamped by the app; nil reads as not
	// found.
	AgentLaunchByTask func(taskID string) (claude.AgentLaunchRecord, bool, error)
	// Env is what the spawned claude's environment is built from: the
	// app's custom environment, pins and defaults. buildEnv adds the
	// session's own.
	Env provider.EnvInput
	// Rows / Cols seed the PTY winsize; the drawer resizes on attach. Zero
	// falls back to defaultRows / defaultCols.
	Rows uint16
	Cols uint16
	// CrossSessionEnabled / CrossSessionInbound are the peer-inbox axes
	// (claude/AGENTS.md §Cross-session messaging). They ride here for the
	// same reason they ride the headless Config: the registry is
	// machine-wide and keyed on the shared CLAUDE_CONFIG_DIR, so a TUI
	// session joins the SAME registry an AO headless thread does — "off
	// means off" cannot be a headless-only property.
	//
	// CrossSessionInbound is already resolved by claude.ConfigFromOptions
	// (it is "refuse" whenever the feature is off, never empty), and
	// launch.go states it in the `--settings` block beside the hooks. The
	// enabled half rides buildEnv, which removes the inherited
	// CLAUDE_CODE_HARBOR_KITE gate and sets it only when the setting asks.
	CrossSessionEnabled bool
	CrossSessionInbound string
	// Cleanup is the TUI's answer to the transcript sweep, carried in the
	// `--settings` block for a launch in Home. The TUI sweeps the same
	// config home a headless session does; see claude/retention.go. The
	// zero value refuses the launch.
	Cleanup claude.Cleanup
	// Upstream overrides the gateway's forward target. Empty means the real
	// Anthropic API; tests point it at a stub.
	Upstream string
}

// ConfigFromOptions translates a provider-agnostic SessionOptions bundle into
// the TUI launch Config, reusing the headless provider's model / workdir /
// resume resolution so the two Claude transports never drift on those.
// Full-access is implied — the TUI provider is full-access only.
//
// The two settings-owned axes (docs/specs/prompt-tool-overrides.md) ride
// along, because the interactive TUI honors both flags:
//
//   - SystemPrompt passes through unchanged; launch.go writes it to the
//     file `--system-prompt-file` names.
//   - DisabledTools is taken RAW from the options rather than off
//     base.DisallowedTools, which unions in the read-only mode strip that
//     must never reach this provider. It still goes through the headless
//     provider's argv-safety pass so a name that is not one safe CLI
//     argument cannot reach argv here either, however Config was built.
func ConfigFromOptions(opts provider.SessionOptions) Config {
	base := claude.ConfigFromOptions(opts)
	return Config{
		Model:           base.Model,
		ContextEnv:      claude.ContextEnv(base),
		WorkDir:         base.WorkDir,
		Resume:          base.Resume,
		ReasoningEffort: base.ReasoningEffort,
		SystemPrompt:    base.SystemPrompt,
		DisallowedTools: claude.SanitizeDisallowedTools(opts.DisabledTools),
		// Settings-owned like the two axes above; claude-tui shares the
		// Claude answer (one binary, one nudge producer).
		DisableTodoReminders: opts.DisableTodoReminders,
		TaskListID:           base.TaskListID,
		// Same shared-registry reasoning: one binary, one peer registry, so
		// the TUI surface takes the headless resolution verbatim rather
		// than re-deriving a second answer from the same options.
		CrossSessionEnabled: base.CrossSessionEnabled,
		CrossSessionInbound: base.CrossSessionInbound,
	}
}

const (
	defaultRows uint16 = 40
	defaultCols uint16 = 120
)

func (c Config) rows() uint16 {
	if c.Rows == 0 {
		return defaultRows
	}
	return c.Rows
}

func (c Config) cols() uint16 {
	if c.Cols == 0 {
		return defaultCols
	}
	return c.Cols
}
