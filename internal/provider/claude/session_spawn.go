package claude

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"agent-overflow/internal/claudeconfig"
	"agent-overflow/internal/logging"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
)

// Config for creating a Claude session.
type Config struct {
	Binary string // default: "claude"
	// Home is the provider home Agent Overflow reads and writes this
	// session's files under. The process still inherits its own home from
	// the environment (provider.Home). Required: NewSession refuses the zero
	// value (provider.ErrNoHome) and a home with no Claude directory
	// (provider.ErrNotInHome).
	Home    provider.Home
	Model   string
	WorkDir string
	// AdditionalDirs are extra roots the session may read outside its
	// workspace, one `--add-dir <dir>` each. The app stamps the attachments
	// root here so a Read of an attached file never raises a permission
	// prompt (docs/specs/file-attachments.md).
	//
	// Stamped at spawn rather than carried on provider.SessionOptions,
	// because the value is a process constant: letting the reconciler see
	// it would put a never-changing field in every restart diff.
	AdditionalDirs []string
	// AccessDirs are folders outside the workspace the session may read and
	// write as it may the workspace, granted through
	// `permissions.additionalDirectories` in the inline `--settings`.
	// Unlike `--add-dir`, that loads no `.claude/skills`, CLAUDE.md or
	// plugin settings from them, so a session writing one cannot add to
	// what later sessions load (docs/specs/memory.md, "Writable folders").
	// Stamped at spawn like AdditionalDirs.
	AccessDirs []string
	// ReadFiles are exact absolute file paths outside the workspace that the
	// session may Read without prompting, granted via `permissions.allow`
	// `Read(//<path>)` rules in the inline `--settings`. Used for legacy flat
	// inherited attachments stored directly under an ancestor thread directory
	// so the fork gains access to that file alone and never its siblings.
	// Omitted when `Read` is disallowed. Stamped at spawn like AdditionalDirs.
	ReadFiles   []string
	Resume      string // session ID to resume, empty for new
	ResumeAt    string // transcript UUID to resume at inside Resume
	ForkSession bool
	// SystemPrompt REPLACES the CLI's default system prompt. It reaches the
	// process as `--system-prompt-file <path>` (a 0600 file in
	// SystemPromptDir written at spawn and removed on Close) rather than as
	// an argv value — the two flags are wire-identical, and the file avoids
	// both MAX_ARG_STRLEN and /proc exposure. See WriteSystemPromptFile.
	SystemPrompt string
	// AppendSystemPrompt follows the system prompt the session otherwise
	// runs with: the CLI's default body, or SystemPrompt when that replaces
	// it, joined by one blank line. It reaches the process as
	// `--append-system-prompt-file <path>`, a second file written and
	// removed beside the replacement's. The app uses it for its guide
	// (internal/app/app_agent_guide.go). Stamped at spawn like
	// AdditionalDirs, so PlanLiveUpdate never sees it.
	AppendSystemPrompt string
	// SessionStartHook runs at a fresh start, after a compaction and after
	// a clear, and its PromptCommand at each prompt, registered in the
	// inline `--settings` payload (SessionStartHookGroup,
	// UserPromptSubmitHookGroup). A start or compaction that ends without
	// its output, and a failed prompt run, is reported as a warning
	// (Parser.sessionStart). Stamped at spawn like AppendSystemPrompt; nil
	// for none.
	SessionStartHook *provider.SessionStartHook
	// TurnEndHook is a posts session's turn-end check, registered as the
	// session's Stop hook in the inline `--settings` payload
	// (inlineSettingsHooksForCLI). The CLI emits nothing for a run this
	// parser keeps: a block's feedback frame and its stop-hook-error
	// notification produce no event (claude-wire.md, Stop hook). nil for
	// none.
	TurnEndHook *provider.TurnEndHook
	// SessionStartForget forgets what the thread's records say its model
	// was shown, so the next prompt delivers the whole memory: it runs when
	// a start or a compaction ended without the hook's output. nil for
	// nothing.
	SessionStartForget func() error
	// NativeMemoryOff turns Claude Code's auto memory off for the session:
	// `autoMemoryEnabled: false` in the inline `--settings`, the
	// flagSettings layer, which outranks the user's settings files without
	// touching them, and AutoMemoryOffEnv=1 in the same block's env, which
	// outranks the variable wherever else it is set. Stamped at spawn like
	// AppendSystemPrompt.
	NativeMemoryOff bool
	// SystemPromptDir is the existing directory the SystemPrompt and
	// AppendSystemPrompt files are created in. Required when either is set.
	// It must be a directory its owner sweeps, because a process that dies
	// without Close cannot remove its files; see WriteSystemPromptFile.
	SystemPromptDir string
	// InstalledCLIVersion is the version of the binary about to run, as the
	// app last read it from `claude --version`; empty when unknown. It gates
	// SystemPromptSnapshotArgs. Spawn-only, same reasoning as AdditionalDirs.
	InstalledCLIVersion string
	// OutputSchema is the inline JSON schema passed to --json-schema when
	// the session process starts. It is sticky for every turn in the session.
	OutputSchema    string
	ReasoningEffort string
	FastMode        bool
	// AllowedTools names tools admitted without a permission prompt via
	// `--allowedTools`, one argv value each. Spawn-time only, like
	// DisallowedTools, and compared by PlanLiveUpdate for the same
	// reason: no control request can widen a live session's grants.
	AllowedTools []string
	// PermissionFlags carries the full permission flag sequence. Nil / empty
	// means "don't pass any permission-related flag".
	PermissionFlags []string
	// DisallowedTools names built-in tools to remove from the session via
	// `--disallowedTools`. Spawn-time only: no control_request can add or
	// drop a tool on a live session, so a change here always requires a
	// restart (PlanLiveUpdate enforces that by comparing this field).
	DisallowedTools []string
	// DisableTodoReminders exports CLAUDE_CODE_TODO_REMINDER_MODE=off so
	// the CLI stops nudging the model to use the todo tools (see
	// withClaudeSessionEnvDefaults). Spawn-time only, like every session
	// env value; a change lands on the next session, and PlanLiveUpdate's
	// trailing DeepEqual reports it as a restart.
	DisableTodoReminders bool
	// CommandTimeoutHours exports BASH_MAX_TIMEOUT_MS (hours in ms) as the
	// ceiling on a Bash/PowerShell command's timeout, background commands
	// included (see WithCommandTimeoutEnv). Zero exports nothing.
	// Spawn-time only, like DisableTodoReminders.
	CommandTimeoutHours int
	// TaskListID keys the CLI's Task* list (`~/.claude/tasks/<id>/`) and is
	// exported as CLAUDE_CODE_TASK_LIST_ID (withClaudeTaskListEnv). Always
	// the live session's list via ConfigFromOptions (SessionOptions.TaskListID);
	// empty only for a Config built by hand, which leaves the CLI keying the
	// list by session id.
	TaskListID string
	// The Claude-only settings-block axes (see `cliInlineSettings`).
	//
	// All four are SPAWN-TIME ONLY and deliberately NOT part of
	// `provider.SessionOptions`: the App stamps them onto the Config in
	// `spawnProviderSession` from Settings, the same way Binary and Env
	// are stamped. Keeping them off SessionOptions is what makes them
	// "next sessions only" — `PlanLiveUpdate` diffs
	// `ConfigFromOptions(prev)` against `ConfigFromOptions(next)`, and
	// neither carries these fields, so editing one never queues a restart
	// on a running session. That matches the prompt-override / tool-list
	// contract in docs/specs/prompt-tool-overrides.md.
	//
	// Every one treats its ZERO VALUE as "say nothing", so the CLI's own
	// resolution stands unless the user asked otherwise.
	//
	// OutputStyle selects a built-in output style ("Concise",
	// "Proactive", "Explanatory", "Learning").
	OutputStyle string
	// CrossSessionEnabled opens Claude Code's machine-wide peer inbox:
	// the spawn exports CLAUDE_CODE_HARBOR_KITE=1 and passes `--name`, so
	// other Claude sessions on this host can find this one with
	// `ListAgents` and address it with `SendMessage`.
	//
	// UNLIKE the four axes above it, this one and CrossSessionInbound DO
	// come from provider.SessionOptions (via ConfigFromOptions), because
	// the inbox binds once during setup and nothing rebinds it live: they
	// have to be visible to PlanLiveUpdate's trailing DeepEqual so a
	// settings change converges by DEFERRED RESTART instead of never
	// converging at all.
	CrossSessionEnabled bool
	// CrossSessionInbound is the peer-message policy. Agent Overflow
	// emits "accept" or "refuse" only, and emits it ALWAYS — "refuse"
	// when CrossSessionEnabled is false, so a remotely gated inbox
	// cannot deliver into a thread the user never opted in. Empty
	// reaches the wire only for a caller that stamps Config by hand.
	CrossSessionInbound string
	// PeerSessionName is what peers see this session called in
	// `ListAgents`, rendered as `--name` when the inbox is on.
	//
	// Spawn-stamped like OutputStyle and deliberately NOT carried by
	// ConfigFromOptions — the opposite treatment from the two fields
	// above, for the opposite reason. A thread title changes after the
	// first turn, and the CLI renames a live session for free
	// (`/rename`, a local command with no model call), so a name change
	// must never reach the DeepEqual and queue a restart. See
	// session_peer.go for the live path.
	PeerSessionName string
	// ModelAliases is the CLI's own alias map (ModelAliases over the
	// probe's model rows), used to read a model alias the CLI reports back,
	// such as a project settings file naming `opus`. Spawn-stamped by the
	// app from the probe catalog and never carried by ConfigFromOptions:
	// it describes the binary, not the thread. Nil when no probe has
	// reported, and an alias it does not list is compared as written.
	ModelAliases map[string]string
	// MaxSubagentSpawnDepth / MaxConcurrentSubagents cap subagent
	// fan-out via CLAUDE_CODE_MAX_SUBAGENT_SPAWN_DEPTH /
	// CLAUDE_CODE_MAX_CONCURRENT_SUBAGENTS in the block's env map. Both
	// are `min: 1` on the CLI side, so zero is unsendable and means
	// "CLI default".
	MaxSubagentSpawnDepth  int
	MaxConcurrentSubagents int
	// ToolMemoryLimit caps the memory cgroup Claude installs for its tool
	// subprocesses (CLAUDE_CODE_TOOL_MEMORY_LIMIT). Effective only when
	// the CLI runs on Linux — including the WSL backend — because the
	// implementation reads /proc/self/cgroup.
	ToolMemoryLimit string
	// Cleanup is the session's answer to the transcript sweep, carried in
	// its `--settings` block for a launch in Home (retention.go). The zero
	// value refuses the spawn.
	Cleanup Cleanup
	// Thinking is the extended-thinking axis: leave it to the CLI, turn it
	// off, or pin a fixed token budget, plus whether thinking text reaches
	// the wire.
	//
	// Unlike the five spawn-only fields above it DOES come from
	// `provider.SessionOptions` (via ConfigFromOptions), and that is the
	// point: PlanLiveUpdate diffs it and ApplyLiveUpdate lands the change
	// on a running process with one `set_max_thinking_tokens`. Only the
	// return to ThinkingDefault has no wire form and falls through to the
	// restart path.
	Thinking           ThinkingConfig
	BasePermissionMode string
	InteractionMode    provider.InteractionMode
	MaxTurns           int
	// AutoCompactPercent is the autocompact threshold (1-90) the CLI
	// should use for this session, or 0 to inherit Claude's default.
	// Values >90 are clamped to 90 by `inlineSettingsForCLI` (matches
	// the upstream `normalizeAutoCompactPercent` contract and Claude's
	// own buffer-based cap). Threaded through `--settings '{"env":
	// {"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":...}}'` rather than the
	// subprocess env because Claude Code reapplies its own
	// `~/.claude/settings.json` `env` block over inherited values
	// during init (managedEnv.ts → applySafeConfigEnvironmentVariables);
	// the `flagSettings` source ranks above `userSettings` so the
	// inline env here wins. Verified against claude 2.1.118.
	AutoCompactPercent int
	// ContextWindow is the thread's resolved context window in tokens
	// (200000 or 1000000). When AutoCompactPercent is set, it is also
	// rendered into the `--settings` env block as
	// CLAUDE_CODE_AUTO_COMPACT_WINDOW — on claude ≥2.1.201 auto-compact
	// is gated on an explicitly resolved auto-compact window, and
	// without this var the pct override is silently ignored (see
	// inlineSettingsForCLI). Zero omits the var.
	ContextWindow int
	// Env carries per-session environment variables Claude Code does NOT
	// override at startup. NewSession fills in AO's defaults for names
	// the caller left unset (withClaudeSessionEnvDefaults: the
	// CLAUDE_CODE_ENTRYPOINT marker, the CLAUDE_CODE_ENABLE_TODO_TOOLS
	// opt-in, the MCP description cap (provider.ClaudeMCPDescriptionLengthEnv)
	// and — only when DisableTodoReminders is set —
	// CLAUDE_CODE_TODO_REMINDER_MODE=off) and pins the names it owns
	// (withClaudeTaskListEnv). Anything Claude exposes via `settings.env`
	// should go through AutoCompactPercent's inline settings path instead.
	Env         provider.EnvInput
	EventLogger *logging.Logger
	// Reaper ends the session's process group if the backend dies first
	// (provider.SpawnConfig.Reaper).
	Reaper procutil.Reaper
	// MCPServers carries optional MCP server configs to register for
	// this session. Threaded through `--mcp-config <json>` and merged with
	// native user/workspace discovery.
	// Shape matches Claude Code's --mcp-config schema:
	//   {"mcpServers": {"<name>": {"url": "..."}}} for HTTP servers
	//   or {"mcpServers": {"<name>": {"command": "...", "args": [...]}}}
	//   for stdio servers. The map provided here is wrapped under
	//   "mcpServers" before serialization.
	MCPServers map[string]any
	// MainHomeMirror is what a session in a dedicated home takes from the main home
	// (claudeconfig.Store.MirrorInto): one `--plugin-dir` per plugin the
	// main home loads, and the main home's user and local MCP servers in
	// the `--mcp-config` file beside MCPServers, whose names they must not
	// take. NewSession refuses a dedicated home's session without that
	// home's mirror, and a mirror in any other home. Stamped at spawn.
	MainHomeMirror claudeconfig.Mirror
	// DedicatedEmail is the email of the account a dedicated home holds.
	// NewSession requires it for a dedicated home and refuses it for any
	// other, and checks the login the CLI reports against it
	// (dedicated_login.go).
	DedicatedEmail string
	// loginWait replaces DedicatedLoginWait in this package's tests.
	loginWait time.Duration
	// AgentLaunchByTask returns the agent launch the thread's persisted
	// history holds for a local_agent task id: its tool_use id, the effort
	// it named and its model. The parser asks only for a §E6 resume whose
	// launch it never saw (an earlier process ran it), so the resumed rows
	// return to their root and the resumed round runs at the launch's
	// effort. Nil reads as "not found".
	AgentLaunchByTask func(taskID string) (launch AgentLaunchRecord, found bool, err error)
}

// claudeSpawnEnv and launchClears are the two halves of a Claude
// child's environment, named so a test can assert what the child actually
// receives without spawning one. The pair is what makes "off means off"
// true: the overrides SET the gate when the feature is on, and the unset
// list REMOVES an inherited gate in both states — a variable AO never set
// but the host exported would otherwise bind the peer inbox behind the
// setting's back (see crossSessionClears).
func claudeSpawnEnv(cfg Config) provider.EnvInput {
	env := withClaudeTaskListEnv(withClaudeCrossSessionEnv(cfg.Env, cfg), cfg.TaskListID)
	env = WithCommandTimeoutEnv(env, cfg.CommandTimeoutHours)
	return withClaudeSessionEnvDefaults(env, cfg.DisableTodoReminders)
}

// AutoMemoryOffEnv is claudeconfig.AutoMemoryOffEnv. The CLI copies each
// settings layer's `env` over its environment at startup, the inline
// `--settings` last but policy, so a value there outranks one the process
// inherits or the user's settings files set
// (docs/references/claude-wire.md, "Auto memory switch").
const AutoMemoryOffEnv = claudeconfig.AutoMemoryOffEnv

// NativeMemoryOffEnv is the inline settings' env entry NativeMemoryOff
// states, nil when it is off.
func NativeMemoryOffEnv(off bool) map[string]string {
	if !off {
		return nil
	}
	return map[string]string{AutoMemoryOffEnv: "1"}
}

// withClaudeTaskListEnv pins CLAUDE_CODE_TASK_LIST_ID to taskListID,
// overriding any caller value: the id is the thread's identity, not a
// preference, and a reserved name (internal/provider/envtable.go). An
// empty id leaves env alone.
//
// CLAUDE_CODE_TASK_LIST_ID names the directory the CLI keeps a session's
// Task* list in (`~/.claude/tasks/<id>/`, sanitized to [A-Za-z0-9_-]).
// Unset, the CLI keys the list by session id, so any path that mints a
// new session id for the same thread (AO's rollback slice, a provider
// round-trip) would orphan the list while the thread's activity rail and
// threads.live_todo still described it. Pinned to the live session's list
// on both Claude spawn paths, the list follows the thread's live session. The CLI reads the
// variable ahead of its team-name and session-id fallbacks (2.1.257
// binary analysis; honored end to end since the 2.1.233 spike).
func withClaudeTaskListEnv(env provider.EnvInput, taskListID string) provider.EnvInput {
	if taskListID == "" {
		return env
	}
	return env.Pin(provider.ClaudeTaskListIDEnv, taskListID)
}

// WithCommandTimeoutEnv returns env with BASH_MAX_TIMEOUT_MS defaulted to
// hours in ms, unless hours is not positive. As a default the setting
// outranks an inherited host value and a custom value outranks the setting.
// Exported for the claude-tui spawn, which the app configures.
//
// BASH_MAX_TIMEOUT_MS is the CLI's ceiling on a Bash/PowerShell command's
// timeout in ms (2.1.300). Unset, a foreground command may ask for at most
// 10 min, and a headless session (2.1.285+) stops a background command at
// its timeout: 30 min by default, at most 2 h. Set, the foreground ceiling
// becomes the value and the background ceiling max(2 h, value), clamped at
// 2147483647 ms, and the Bash tool description tells the model the new
// maximum. claude-tui is interactive, so there it is the foreground ceiling
// only.
//
// A default, not a pin, like CLAUDE_CODE_TODO_REMINDER_MODE: a user value in
// the provider's custom environment wins over the setting.
func WithCommandTimeoutEnv(env provider.EnvInput, hours int) provider.EnvInput {
	if hours <= 0 {
		return env
	}
	return env.Default(provider.ClaudeBashMaxTimeoutEnv, strconv.FormatInt(int64(hours)*3_600_000, 10))
}

// withClaudeSessionEnvDefaults returns a copy of env with the entrypoint
// marker pinned and AO's session-environment defaults added; a default
// applies only where the custom environment does not name it, so a user can
// opt out per variable.
//
// CLAUDE_CODE_ENTRYPOINT tags spawned `claude` processes so the
// resulting session JSONL header records `entrypoint: agent-overflow`
// instead of the auto-detected `sdk-cli` (which the CLI's resume
// picker filters out — see [docs/references/claude.md](../../../docs/references/claude.md)).
//
// The CLI's `initializeEntrypoint` only rewrites the env value when it
// equals the literal string `"cli"`; any other preset value (including
// custom strings) survives the early return. Setting `agent-overflow`
// keeps the session resumable from a normal `claude --resume` while
// cleanly identifying our client in telemetry.
//
// The value itself is `provider.ClaudeEntrypointOrigin`: the session
// importer reads it back out of transcripts, so writer and reader share
// one declaration rather than two literals that can drift apart.
func withClaudeSessionEnvDefaults(env provider.EnvInput, disableTodoReminders bool) provider.EnvInput {
	env = env.Pin(provider.ClaudeEntrypointEnv, provider.ClaudeEntrypointOrigin)
	env = env.Default(provider.ClaudeMCPDescriptionLengthEnv, provider.ClaudeMCPDescriptionLengthValue)
	return WithTodoDefaults(env, disableTodoReminders)
}

// WithTodoDefaults returns env with the todo tool surface defaulted on and,
// when disableReminders is set, the todo reminder defaulted off. As defaults
// they outrank an inherited host value, and a custom value outranks them.
// Exported for the claude-tui spawn, which applies the same defaults.
//
// CLAUDE_CODE_ENABLE_TODO_TOOLS opts the session into the TodoWrite / Task*
// tool surface. Claude ≥2.1.233 removes those tools for modern models
// (opus ≥4.8; sonnet/fable/mythos ≥5 — older families keep them
// unconditionally) unless the session opts back in: this variable
// (truthy: 1/true/yes/on), naming one of the five tools in
// --allowedTools, or a remote feature gate AO cannot depend on
// (spike-verified on 2.1.233: sonnet-5 init listed no
// TaskCreate/TaskUpdate/TaskGet/TaskList without the var, all four
// with it). AO's activity-rail todo list is built on the events those
// tools produce, so a session spawned without the opt-in silently
// loses the feature.
//
// A default, not a pin: internal/provider/envtable.go lists it with no
// refusal, so a user who wants the vendor's stock tool surface can set it
// to "false" in the provider's custom environment, which outranks the
// default WithTodoDefaults adds.
//
// CLAUDE_CODE_TODO_REMINDER_MODE controls the CLI's periodic "track your
// work with the todo tools" nudge. "off" silences it while keeping the
// tools; unset, the CLI defaults the mode from a remote feature gate
// (baseline = nudge every 10 turns without a task write, verified on
// 2.1.233 binary analysis). Exported into the session only when the
// user turned reminders off in Settings (Config.DisableTodoReminders),
// and like the opt-in above it is a default, not a pin: a user value in
// the provider's custom environment wins.
func WithTodoDefaults(env provider.EnvInput, disableReminders bool) provider.EnvInput {
	env = env.Default(provider.ClaudeTodoToolsEnv, "true")
	if disableReminders {
		env = env.Default(provider.ClaudeTodoReminderModeEnv, "off")
	}
	return env
}

// WriteSystemPromptFile materializes a prompt in dir for
// `--system-prompt-file` or `--append-system-prompt-file`, returning "" for
// an empty prompt. A non-empty prompt with no dir is an error.
//
// The two flags are wire-equivalent — `--system-prompt <text>` and
// `--system-prompt-file <path>` produce byte-identical API requests
// (verified on claude 2.1.234, docs/references/claude-wire.md
// §"System prompt assembly") — so this is purely about what argv can
// safely carry, and argv is the wrong channel for it twice over:
//
//   - Linux caps a single argv string at MAX_ARG_STRLEN (128KB, not
//     tunable). A rendered override that crosses it makes EVERY spawn fail
//     with E2BIG, which the user would see as a session that simply refuses
//     to start. The file has no such ceiling.
//   - argv is world-readable through /proc/<pid>/cmdline. A system prompt
//     carries workspace paths, git state, and whatever the user wrote into
//     it; the file is 0600 (os.CreateTemp's mode) and readable only by the
//     user running AO.
//
// The caller owns removal: Close for a live session, RemoveSystemPromptFile
// on every failed-spawn path. Neither runs when the owning process is
// killed, crashes or abandons a session at shutdown, so dir must not be the
// shared temp directory, where such a file would stay until the machine
// cleans it. The app passes a directory under its data root and empties it
// at boot (internal/app/app_claude_prompt_dir.go).
//
// Exported for internal/provider/claudetui, which passes the same flag on
// the PTY launch (the interactive TUI honors `--system-prompt-file`
// identically — spike-verified 2.1.234). One writer means one file name,
// one mode, and one removal contract for both Claude transports.
func WriteSystemPromptFile(dir, prompt string) (string, error) {
	if prompt == "" {
		return "", nil
	}
	if dir == "" {
		return "", errors.New("create system prompt file: no system prompt directory configured")
	}
	f, err := os.CreateTemp(dir, "ao-claude-system-prompt-*.txt")
	if err != nil {
		return "", fmt.Errorf("create system prompt file: %w", err)
	}
	path := f.Name()
	_, writeErr := f.WriteString(prompt)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		RemoveSystemPromptFile(path)
		return "", fmt.Errorf("write system prompt file %s: %w", path, err)
	}
	return path, nil
}

// RemoveSystemPromptFile drops the file a session spawned with.
// Best-effort: the CLI has already read it, so a failure costs a stray file
// until the directory's owner sweeps it, not correctness — but it is logged
// rather than swallowed, because a removal that keeps failing means the
// directory is accumulating prompts.
func RemoveSystemPromptFile(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Printf("claude: remove system prompt file %s: %v", path, err)
	}
}

// WriteMCPConfigFile materializes mcpServers as a 0600 JSON file in dir for
// `--mcp-config <path>`, returning "" when no servers are configured. A
// non-empty server map with no dir is an error.
//
// MCP server entries carry per-session loopback endpoints and capability
// tokens (such as `/mcp/<uuid>` or auth headers) that must not be exposed
// in argv / `/proc/<pid>/cmdline`. Claude Code's `--mcp-config` accepts a
// file path in both headless and interactive TUI modes.
//
// The caller owns removal: Close / teardown for a live session, and
// RemoveMCPConfigFile on every failed-spawn path.
func WriteMCPConfigFile(dir string, mcpServers map[string]any) (string, error) {
	mcpJSON, ok := MCPConfigJSON(mcpServers)
	if !ok {
		return "", nil
	}
	if dir == "" {
		return "", errors.New("create mcp config file: no session file directory configured")
	}
	f, err := os.CreateTemp(dir, "ao-claude-mcp-config-*.json")
	if err != nil {
		return "", fmt.Errorf("create mcp config file: %w", err)
	}
	path := f.Name()
	_, writeErr := f.WriteString(mcpJSON)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		RemoveMCPConfigFile(path)
		return "", fmt.Errorf("write mcp config file %s: %w", path, err)
	}
	return path, nil
}

// checkDedicatedHome refuses a session in a dedicated home that does not carry
// that home's mirror of the main home for the session's workspace or the
// email of the account it holds, and a mirror or an email in any other home.
func checkDedicatedHome(cfg Config) error {
	dir, err := cfg.Home.ClaudeConfigDir()
	if err != nil {
		return err
	}
	dedicated := cfg.Home.Dedicated()
	if dedicated && !cfg.MainHomeMirror.Of(dir, cfg.WorkDir) {
		return fmt.Errorf("a session in the dedicated home %s starts only with that home's mirror of the main home for its workspace", dir)
	}
	if !dedicated && !cfg.MainHomeMirror.IsZero() {
		return fmt.Errorf("the home %s is not a dedicated home, and only a dedicated home mirrors the main home", dir)
	}
	if dedicated && cfg.DedicatedEmail == "" {
		return fmt.Errorf("a session in the dedicated home %s starts only with the email of the account that home holds", dir)
	}
	if !dedicated && cfg.DedicatedEmail != "" {
		return fmt.Errorf("the home %s is not a dedicated home, and only a dedicated home's session names its account's email", dir)
	}
	return nil
}

// sessionMCPServers are cfg.MCPServers with the mirror's servers added. A
// mirrored name that is one of cfg.MCPServers is refused.
func sessionMCPServers(cfg Config) (map[string]any, error) {
	mirrored := cfg.MainHomeMirror.MCPServers()
	if len(mirrored) == 0 {
		return cfg.MCPServers, nil
	}
	for name, spec := range cfg.MCPServers {
		if _, taken := mirrored[name]; taken {
			return nil, fmt.Errorf("the main home's MCP server %q has the name of one of Agent Overflow's own servers: rename it in the main home", name)
		}
		mirrored[name] = spec
	}
	return mirrored, nil
}

// RemoveMCPConfigFile drops the MCP config file a session spawned with.
func RemoveMCPConfigFile(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Printf("claude: remove mcp config file %s: %v", path, err)
	}
}

// sessionCommandLine is the session's command line in cfg.Home: its
// `--settings` block with cfg.Cleanup's period, then sessionArgs. systemPromptPath,
// appendSystemPromptPath, and mcpConfigPath are the 0600 files materialized
// before spawn so prompts and MCP capability tokens never travel in argv.
func sessionCommandLine(cfg Config, systemPromptPath, appendSystemPromptPath, mcpConfigPath string) (CommandLine, error) {
	settings, _ := inlineSettingsForCLI(cfg)
	return NewCommandLine(cfg.Cleanup.In(cfg.Home), settings, sessionArgs(cfg, systemPromptPath, appendSystemPromptPath, mcpConfigPath)...)
}

// sessionArgs constructs the session's CLI flags from Config, apart from
// the `--settings` block sessionCommandLine adds.
func sessionArgs(cfg Config, systemPromptPath, appendSystemPromptPath, mcpConfigPath string) []string {
	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		// Route tool-use approval through the CanUseTool control protocol on
		// stdin/stdout. Required for parseControlRequest to receive
		// can_use_tool events with permission_suggestions.
		"--permission-prompt-tool", "stdio",
		// Emit finer-grained content_block_delta envelopes (Gap 4: partial
		// messages). These already flow through parseStreamEvent, so no new
		// routing is needed; the flag simply increases stream fidelity.
		"--include-partial-messages",
		// Always-on. The CLI replay echo gives us a wire-confirmation point
		// that triage's pending-send correlation pairs with the AO-initiated
		// send. Without the flag, AO has no signal that the model actually
		// received the message; with the flag, the wire echoes user text
		// whose `isReplay:true` envelope we promote to `EventUserText`. The
		// flag is purely additive — non-replay user envelopes (tool_result
		// blocks) are unchanged.
		"--replay-user-messages",
		// Always-on. An agent launched with an explicit
		// `run_in_background: false` — an INLINE, awaited agent — runs the
		// CLI's synchronous Task path, whose progress emitter drops every
		// content block that is not a tool_use or tool_result before it
		// reaches the parent stream (2.1.237 bundle: `if(!forwardSubagentText
		// && block.type!=="tool_use" && block.type!=="tool_result") continue`).
		// Its prose, thinking, and final answer exist only in the agent's own
		// sidechain JSONL, so the agent pane showed a wall of tool rows and
		// nothing else. Agents that default to background take a different
		// emitter that forwards every message, which is why only the inline
		// ones looked starved. The flag lifts the filter; the CLI has carried
		// it since 2.1.211 (bisected against published linux-x64 builds) and
		// it requires the print + stream-json output this arg list already
		// establishes. Verified live 2026-08-23: same inline Explore agent
		// emits `assistant/thinking` + `assistant/text` parented to the launch
		// with the flag, nothing without it. See
		// docs/references/claude-wire.md §"Subagent stream forwarding".
		"--forward-subagent-text",
		// Always-on provider-pushed transcript writes. Claude's local slash
		// command runner consumes a forked skill's ordinary stdout stream, and
		// a foreground agent moved to the background stops forwarding its
		// sidechain after the transition. transcript_mirror is the only live
		// wire surface that still carries those rows. AO never reads the path
		// named by a frame; it consumes the bounded entries supplied on stdout.
		// The flag is SDK-internal but is the exact surface Claude's own
		// ProcessTransport enables for SessionStore.
		"--session-mirror",
	}
	// The thinking axis. With nothing configured this renders exactly the
	// `--thinking-display summarized` this list used to carry inline: opt
	// thinking text onto the wire for every model, because Opus 4.7
	// defaults the underlying API `thinking.display` to `omitted`, which
	// silences `thinking_delta` events even though the thinking block is
	// still emitted (with a populated signature for multi-turn replay).
	// Older models default to `summarized` so it is a no-op there. Hidden
	// from `claude --help`; see docs/references/claude-wire.md
	// §"Extended thinking" for the full investigation.
	args = append(args, thinkingArgs(cfg.Thinking)...)
	// The peer-visible name. Empty (or cross-session off) renders
	// nothing, and the CLI then falls back to the cwd basename — which
	// would give every thread of a project the same address.
	args = append(args, peerSessionNameArgs(cfg)...)

	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	if cfg.Resume != "" {
		args = append(args, "--resume", cfg.Resume)
	}
	if cfg.Resume != "" && cfg.ResumeAt != "" {
		args = append(args, "--resume-session-at", cfg.ResumeAt)
	}
	if cfg.ForkSession {
		args = append(args, "--fork-session")
	}
	// The prompt itself never reaches argv — see WriteSystemPromptFile.
	if systemPromptPath != "" {
		args = append(args, "--system-prompt-file", systemPromptPath)
	}
	if appendSystemPromptPath != "" {
		args = append(args, "--append-system-prompt-file", appendSystemPromptPath)
	}
	// Off whenever the binary is known to accept the flag, replacement or
	// not: a session started without it records a snapshot the next resume
	// would reuse ahead of any later prompt change.
	args = append(args, SystemPromptSnapshotArgs(cfg.InstalledCLIVersion)...)
	if cfg.OutputSchema != "" {
		args = append(args, "--json-schema", cfg.OutputSchema)
	}
	if cfg.ReasoningEffort != "" {
		args = append(args, "--effort", cfg.ReasoningEffort)
	}
	// MCP server configs (and their loopback capability tokens) never reach
	// argv — see WriteMCPConfigFile.
	if mcpConfigPath != "" {
		args = append(args, "--mcp-config", mcpConfigPath)
	}
	for _, dir := range cfg.MainHomeMirror.PluginDirs() {
		args = append(args, "--plugin-dir", dir)
	}
	// One `--add-dir <dir>` per entry. The CLI declares the option variadic
	// (`--add-dir <directories...>` in main.tsx), and commander CONCATENATES
	// a repeated variadic option's values (Option._concatValue), so repeating
	// the flag builds the same array a single space-separated occurrence
	// would — without any chance of a following argv token being swallowed
	// into the list.
	for _, dir := range cfg.AdditionalDirs {
		args = append(args, "--add-dir", dir)
	}
	// PermissionFlags is either nil (default CLI prompting) or a complete
	// permission-related CLI flag sequence for the selected runtime mode.
	args = append(args, cfg.PermissionFlags...)
	for _, tool := range cfg.DisallowedTools {
		args = append(args, "--disallowedTools", tool)
	}
	if cfg.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(cfg.MaxTurns))
	}
	// Sanitized for the same reason the disallowed list is: a name that
	// is not one safe argv argument turns a tool grant into an
	// unpredictable invocation.
	for _, tool := range SanitizeAllowedTools(cfg.AllowedTools) {
		args = append(args, "--allowedTools", tool)
	}

	return args
}
