import type { ProviderID } from './providers';

/**
 * ReasoningEffort mirrors provider.ReasoningEffort. The active model's
 * metadata controls which subset is selectable.
 */
export type ReasoningEffort =
  | "none"
  | "minimal"
  | "low"
  | "medium"
  | "high"
  | "xhigh"
  | "max"
  | "ultra";

export type RuntimeMode =
  | "read-only"
  | "approval-required"
  | "auto-accept-edits"
  | "auto"
  | "full-access";

export type ThreadEnvMode = "local" | "worktree";

export type SansFont = "geist" | "hack-nerd" | "system";
export type MonoFont = "geist" | "hack-nerd" | "system";
export type PaneDensityMode = "compact" | "comfortable" | "spacious";
export type ActivityRunDefaultMode = "expanded" | "collapsed";
export type ComposerMeterStyle = "rings" | "bars";
export type ComposerMeterLabel = "window" | "percent" | "icon-percent";
export type ProjectSortMode = "lastActivity" | "createdAt" | "manual";
export type CommitMessageStyle = "conventional" | "repo" | "custom";
/** Preferred order of the auto-switch pool; mirrors internal/settings AccountAutoSwitch*. */
export type AccountAutoSwitchStrategy = "soonest-reset" | "account-order";
/**
 * In which sessions the app turns a provider's own memory off; mirrors
 * internal/settings OwnMemoryOff*: those that receive Agent Overflow memory,
 * every one, or none.
 */
export type OwnMemoryOff = "agentOverflowMemory" | "always" | "never";
/** The four readings of "quiet when"; mirrors internal/settings NotifyQuiet*. */
export type NotifyQuietWhen = "never" | "focused" | "threadVisible" | "focusedAndThreadVisible";

/**
 * The built-in notification cues (settings.BuiltinNotifyCues). One list serves
 * every event. Each value but `system` names one asset under
 * `lib/assets/sounds`; `stores/notificationSound.ts` is the one place that
 * maps it to a URL. `system` names no asset: the OS banner plays its own
 * sound and no cue frame is sent.
 */
export type BuiltinNotifyCue = "swoosh" | "marimba" | "chord" | "knock" | "pop" | "hum" | "chime" | "system";

/**
 * What a `notifySoundCue*` key may carry: a built-in, or `custom:<id>` naming
 * a file in the backend host's sounds directory (internal/soundlib).
 *
 * The custom arm is `custom:${string}` rather than a union of the ids in the
 * listing: the legal set changes whenever the user adds or deletes a cue, so
 * no type could enumerate it. The exact rule — including the id grammar — is
 * `FRONTEND_SETTING_PATTERNS` in the generated defaults, which carries the
 * regular expression Go validates against.
 */
export type NotifyCue = BuiltinNotifyCue | `custom:${string}`;

/**
 * One breadcrumb hop in the agent companion's scope trail. The first entry
 * is always the thread itself (`itemId: ''`, label `main`); every later
 * entry is a launch row the reader descended into.
 */
export interface AgentPaneBreadcrumbEntry {
  itemId: string;
  label: string;
}

/**
 * The agent companion's persisted scope: the launch item its thread view is
 * filtered to, plus the trail that reached it. `scopeItemId` always equals
 * the LAST breadcrumb entry's `itemId`, so the two can never disagree about
 * where the pane is; a snapshot that breaks that is treated as malformed and
 * its pane is dropped on restore.
 *
 * Declared here rather than beside the store so `paneLayout.svelte.ts` can
 * carry it on a layout item without importing the agent store (which imports
 * the layout store — a runtime cycle a type import avoids).
 */
export interface AgentPaneScopeSnapshot {
  scopeItemId: string;
  breadcrumb: AgentPaneBreadcrumbEntry[];
}

/** The ticket a ticket pane shows, as the layout saves it
 * (stores/ticketPanes.svelte.ts). */
export interface PaneLayoutPersistedTicket {
  backend: string;
  connection: string;
  issue: string;
}

export interface PaneLayoutPersistedPane {
  paneId: string;
  /** Tool kinds (`pulls`, `workflows`, `issues`) carry only an id and a width. */
  kind: "thread" | "plan" | "review" | "agent" | "pulls" | "workflows" | "issues" | "ticket";
  threadId?: string;
  sourcePaneId?: string;
  widthPx: number;
  /**
   * Present on `agent` companions only, and REQUIRED there — an agent pane
   * with no scope has nothing to render, so the parser drops such an entry
   * instead of restoring a blank pane. Optional on the type because every
   * other kind omits it.
   */
  agentScope?: AgentPaneScopeSnapshot;
  /** Present on `ticket` panes only; absent on one whose ticket did not
   * read back. */
  ticket?: PaneLayoutPersistedTicket;
}

export interface PaneLayoutPersistedSettings {
  version: 3;
  panes: PaneLayoutPersistedPane[];
  focusedPaneId?: string | null;
}

/**
 * One user-defined environment variable for a provider. Mirrors
 * settings.ProviderEnvVar.
 *
 * `value` is empty for `sensitive` entries on every read path — the
 * backend redacts them before they cross the wire, and the UI masks the
 * row rather than revealing one. Changing a sensitive value means
 * entering a new one.
 */
export interface ProviderEnvVar {
  name: string;
  value: string;
  sensitive?: boolean;
}

/**
 * One system-prompt replacement entry, mirroring settings.PromptOverride.
 *
 * `models` holds normalized model slugs (no context-tier marker) the entry
 * applies to; the backend picks the FIRST enabled entry whose `models`
 * contains the session's model, so order is meaningful. `prompt` may embed
 * the `{{TOKEN}}` placeholders the backend renders at spawn — unknown text
 * inside braces stays literal.
 *
 * The text lives in `<configDir>/prompts/<id>.md` on the backend, so it can
 * be edited here or in that file. `id` names the file: `''` for an entry not
 * yet saved, and the backend mints it. `path` and `problem` are computed by
 * the backend on every read and ignored on a write: the file's absolute
 * path, and why its text is not applied (it is over a size limit).
 */
export interface PromptOverride {
  /** Names the entry's file; empty until the backend mints one on save. */
  id: string;
  enabled: boolean;
  models: string[];
  /** Absolute path of the prompt file on the computer; absent until saved. */
  path?: string;
  /** The file has no text to apply (empty, or unreadable: see `problem`). */
  blank?: boolean;
  /** Why the file's text is not applied (over a size limit). */
  problem?: string;
}

/** Claude Code's four built-in output styles. `''` means "no style selected". */
export type ClaudeOutputStyle = 'Concise' | 'Proactive' | 'Explanatory' | 'Learning';

/**
 * What a Claude session does with a message another Claude session on this
 * machine addresses to it.
 *
 * Claude Code's own schema has a third value, `hold`, which Agent Overflow
 * never writes: a held message waits for an approval a headless session has
 * no surface to give, so it is dropped after a timeout with nothing on the
 * wire to say so. See internal/settings/claudecrosssession.go.
 */
export type ClaudeCrossSessionInbound = 'accept' | 'refuse';

/**
 * Claude Code's machine-wide peer inbox: whether other Claude sessions on
 * this machine can discover and message a thread, and what an arriving
 * message does.
 *
 * Two mechanisms, one setting. `enabled` opens the CLI's experiment gate and
 * passes the peer-visible name, which is what binds the socket at all;
 * `inbound` is the delivery policy that only matters once it is bound. Off by
 * default — letting another process start a turn in your thread is opt-in.
 *
 * SPAWN-ONLY: a change converges by restarting the session, which the backend
 * queues as a deferred restart rather than doing under a running turn.
 */
export interface ClaudeCrossSession {
  enabled?: boolean;
  inbound?: ClaudeCrossSessionInbound | '';
}

/**
 * Caps on Claude's subagent fan-out. Zero means "unset" on both axes: the
 * CLI's schema is a positive integer, so 0 is unsendable and would be a
 * silent no-op rather than "no subagents".
 */
export interface ClaudeSubagentLimits {
  maxSpawnDepth?: number;
  maxConcurrent?: number;
}

/**
 * How much Claude thinks before it answers. `''` is Claude Code's own
 * per-model choice (adaptive where the model supports it, its built-in
 * budget otherwise). There is no off: current Claude models reject disabled
 * thinking.
 */
export type ClaudeThinkingMode = 'budget';

/**
 * Whether thinking text reaches the wire. `''` is Agent Overflow's default,
 * which is `summarized` — the spawn has always asked for it so newer models'
 * `omitted` default cannot silence the thinking pane.
 */
export type ClaudeThinkingDisplay = 'summarized' | 'omitted';

/**
 * Claude's extended-thinking preference. `budgetTokens` is meaningful only
 * with `mode: 'budget'`, and the backend drops it otherwise.
 */
export interface ClaudeThinking {
  mode?: ClaudeThinkingMode | '';
  budgetTokens?: number;
  display?: ClaudeThinkingDisplay | '';
}

export interface Settings {
  // NOTE: `theme` used to live here and is RETIRED (docs/architecture/theme-system.md
  // §6.2). The light/dark mode is a property of the client machine, not of a
  // backend, so it lives in `<configDir>/themes/appearance.json` and is read
  // through `stores/appearance.svelte.ts`. The Go field is retired the same
  // way (`retiredSettingsFieldNames`), so an old settings.json keeps its value
  // on disk without being republished.
  timestampFormat: "locale" | "12-hour" | "24-hour";
  /**
   * Sans typeface for the `--font-sans` CSS variable. Default `geist`
   * is eagerly bundled; `hack-nerd` lazy-loads its unicode-range woff2
   * slices on demand; `system` uses the OS fallback chain.
   */
  sansFont: SansFont;
  /**
   * Mono typeface for the `--font-mono` CSS variable. Same option set
   * and load behaviour as `sansFont`.
   */
  monoFont: MonoFont;
  fontSize: number;
  recentWorkspaces: string[];
  diffWordWrap: boolean;
  /**
   * Start chat-timeline file-edit diff cards collapsed (header row
   * only). Controls the default state, not capability — cards stay
   * individually expandable either way.
   */
  collapseDiffPreviews: boolean;
  /** Visual style for composer usage/context meters: mini rings or mini bars. */
  composerMeterStyle: ComposerMeterStyle;
  /** How rate-limit meters label each window: window name (5h/7d), window + percent, or icon + percent. */
  composerMeterLabel: ComposerMeterLabel;
  /** Whether the context-window meter shows a leading icon. */
  composerMeterContextIcon: boolean;
  /** Show the 5-hour rate-limit meter in the composer status strip / compact rail. */
  composerShowMeter5h: boolean;
  /** Show the 7-day rate-limit meter in the composer status strip / compact rail. */
  composerShowMeter7d: boolean;
  /** Show the context-window meter in the composer status strip / compact rail. */
  composerShowMeterContext: boolean;
  /** Show thread output token count in the composer usage chip. */
  composerShowUsageTokens: boolean;
  /** Show thread cost in the composer usage chip. */
  composerShowUsageCost: boolean;
  streamingEnabled: boolean;
  /**
   * Minimize rendering work for GPU-constrained environments (weak
   * machines, or a game running alongside): instant scroll placement
   * instead of spring glides, per-wire-chunk text reveal instead of
   * animated streaming, activity shimmer suppressed. Display-only.
   */
  lowPowerMode: boolean;
  /** Expose Agent Overflow's built-in browser tools to Claude and Codex. */
  browserEnabled: boolean;
  /** Persist encrypted cookies and local storage per workspace. */
  browserPersistSiteData: boolean;
  /** Permit browser_open_file outside the current workspace/project roots. */
  browserAllowOutsideWorkspace: boolean;
  /**
   * Absolute path to the Chromium the HEADLESS engine runs, on a backend
   * with no window to host a browser view in (serve mode). Empty means
   * "find one on PATH"; nothing is ever downloaded. It has no effect on a
   * windowed deployment, whose engine is the platform's own.
   */
  browserChromiumPath: string;
  /**
   * Expose Agent Overflow's built-in thread tools (ao-thread-tools) to
   * Claude and Codex sessions on this computer. It says nothing about who
   * may reach this computer's threads: a paired computer's agents reach it
   * whether this is on or off.
   */
  threadToolsEnabled: boolean;
  /**
   * Let composers dictate through this computer's Codex sign-in with
   * ChatGPT, which sends each recording to OpenAI. Off by default; with no
   * dictation source on, no composer shows a mic.
   */
  dictationSubscriptionEnabled: boolean;
  /**
   * Let composers dictate live through this computer's OpenAI API key file,
   * which streams the recording to OpenAI while it is spoken. Off by
   * default. The four settings after it tune that transcription.
   */
  dictationAPIEnabled: boolean;
  /** gpt-live-transcribe's latency; empty leaves OpenAI's default. */
  dictationAPIDelay: string;
  /** Language codes the speaker uses, such as "en"; empty detects them. */
  dictationAPILanguages: string[];
  /** Terms the transcription should spell as written. */
  dictationAPIKeywords: string[];
  /** Describes the speaker or setting to the model. */
  dictationAPIPrompt: string;
  /**
   * Let any client read replies aloud in OpenAI voices through this
   * computer's OpenAI API key file, which sends each sentence to OpenAI.
   * Off by default.
   */
  readAloudAPIEnabled: boolean;
  /**
   * Append Agent Overflow's guide to every interactive Claude, claude-tui
   * and Codex session's system prompt: what the chat pane renders and which
   * built-in tool servers are on. Read at spawn, so a change applies to
   * sessions started after it.
   */
  agentGuideEnabled: boolean;
  /**
   * Show this computer's assistants and let them run. Off hides every
   * assistant surface in this window, wherever the assistant lives, and
   * pauses this computer's assistants; nothing is deleted
   * (docs/specs/standing-agents.md, "Turning assistants off").
   */
  assistantsEnabled: boolean;
  /**
   * Enable Jira, Tempo and Linear issue tracker integrations on this computer.
   * Off hides every Issues surface and pauses background sync and agent tools;
   * nothing is deleted.
   */
  issueTrackersEnabled: boolean;
  /**
   * Deliver project and user memory to every thread's sessions, not only to
   * assistants' (docs/specs/memory.md). Read at spawn.
   */
  sharedMemoryEnabled: boolean;
  /**
   * The agents a thread chooses among when it opens a sub-thread
   * (internal/settings/agentroster.go). Seeded once; an edited list is the
   * person's and never replaced by later seeds.
   */
  agentProfiles: AgentProfile[];
  /** Advice on choosing among the profiles, each shown when its `when` holds. */
  agentNotes: AgentNote[];
  /** How many levels of sub-threads may open below a thread the person talks to (1 to 4). */
  subThreadLevels: number;
  /** In which of this app's Claude sessions Claude Code's own auto memory is off. */
  claudeOwnMemoryOff: OwnMemoryOff;
  /** In which of this app's Codex threads Codex's own memories are off. */
  codexOwnMemoryOff: OwnMemoryOff;
  /**
   * Keep-awake master switch (the sidebar moon/sun toggle): while on,
   * the app holds an OS sleep inhibitor so the machine never
   * idle-sleeps. Persisted, so it survives restarts. Mirrors
   * internal/settings.Settings.KeepAwakeEnabled's zero-value default
   * (off).
   */
  keepAwakeEnabled: boolean;
  /**
   * Scope of keep-awake when it is on: true also keeps the display
   * from sleeping (machine + screen), false lets the screen blank
   * while the machine stays awake. Default on.
   */
  keepAwakeScreen: boolean;
  /**
   * OS notifications master switch. Off means this screen raises none at
   * all, including workflow attention and the update notice. Default on:
   * notifications were unconditional before these keys existed, so an
   * absent key must read as the behaviour the user already had.
   */
  notificationsEnabled: boolean;
  /** OS notification when a top-level turn finishes. Default on. */
  notifyTurnComplete: boolean;
  /** OS notification when the agent is blocked on your approval. Default on. */
  notifyApprovalNeeded: boolean;
  /** OS notification when a turn fails or a provider stops. Default on. */
  notifyError: boolean;
  /** OS notification when a provider's login is gone. Default on. */
  notifyProviderSignedOut: boolean;
  /** OS notification when a workflow item waits on a person or fails. Default on. */
  notifyWorkflowAttention: boolean;
  /** OS notification when an app update did not apply. Default on. */
  notifyAppUpdate: boolean;
  /** OS notification when an agent raises its thread's attention flag. Default on. */
  notifyThreadAttention: boolean;
  /**
   * Let threads the sidebar does not list (workflow-owned modes, or a thread
   * with no row) raise the per-kind notifications above. Default off: a
   * thread you cannot click in the sidebar is not worth an interruption
   * until you say so.
   */
  notifyHiddenThreads: boolean;
  /**
   * When a notification about this screen is held back: never; while the
   * app window is focused (the default); while the thread it is about is
   * open in a visible pane, focused or not; or only when both hold, so a
   * thread you are not looking at still interrupts you inside the app.
   *
   * Read by the backend's own sender and nowhere in the renderer. It
   * decides whether an OS notification is RAISED, never what a client is
   * sent or what it draws.
   */
  notifyQuietWhen: NotifyQuietWhen;
  /**
   * Notification SOUNDS. A cue is a second presentation of a notification
   * the host already decided to raise: the per-kind toggles and
   * `notifyQuietWhen` above apply first, so a sound never fires where a
   * banner was suppressed. Master switch and all three events default ON.
   *
   * Three events, not seven kinds: the agent finished, the agent needs you,
   * something is wrong. Any cue may be chosen for any of them.
   */
  notificationSoundsEnabled: boolean;
  /** Cue when a top-level turn finishes. Default on. */
  notifySoundTurnComplete: boolean;
  /** Cue when the agent is blocked on your approval or flags a thread for you. Default on. */
  notifySoundInputNeeded: boolean;
  /** Cue for a failure, a signed-out provider, a workflow or an update. Default on. */
  notifySoundAttention: boolean;
  /** Which built-in cue the turn-complete event plays. */
  notifySoundCueTurnComplete: NotifyCue;
  /** Which built-in cue the input-needed event plays. */
  notifySoundCueInputNeeded: NotifyCue;
  /** Which built-in cue the attention event plays. */
  notifySoundCueAttention: NotifyCue;
  /**
   * Working-indicator rotating labels: replace the rail's "Working" label
   * with one label per turn, drawn from the built-in list plus
   * `spinnerCustomVerbs`. Wire JSON keys stay `spinner*` for persisted and
   * older-release compatibility.
   */
  spinnerVerbsEnabled: boolean;
  /**
   * Working-indicator sprite animations: replace the LED chase with a
   * per-turn random sprite from the pool. Opt-in (default false).
   */
  spinnerAnimationsEnabled: boolean;
  /** User-added working labels, appended to the built-in pool. */
  spinnerCustomVerbs?: string[];
  /** Draw working labels from `spinnerCustomVerbs` only. */
  spinnerBuiltinVerbsDisabled: boolean;
  /**
   * Animation ids unchecked from the random pool. Exclusion list so a newly
   * dropped custom sprite joins the pool without a settings write.
   */
  spinnerDisabledAnimations?: string[];
  /**
   * Sprite shown while compacting: "" = the built-in default (crt-bot-compact),
   * "none" = no override, else a sprite id.
   */
  spinnerCompactionAnimation: string;
  confirmArchive: boolean;
  confirmDelete: boolean;
  autoPinNewThreads: boolean;
  claudeBinaryPath: string;
  codexBinaryPath: string;
  agyBinaryPath: string;
  claudeEnabled: boolean;
  codexEnabled: boolean;
  agyEnabled: boolean;
  /**
   * Surfaces the `claude-tui` provider (the real interactive Claude TUI) in
   * the model/provider pickers. Unlike the two flags above this one defaults
   * to FALSE — the TUI surface is opt-in — and it is ANDed with
   * `claudeEnabled`, since claude-tui runs Claude's binary under Claude's
   * auth. Never read it directly: ask `providerIsEnabled` in
   * providers/catalog.ts, which owns that rule.
   */
  claudeTuiEnabled: boolean;
  /**
   * Model slugs hidden from model pickers (hide-list: absent slugs —
   * including newly added catalog models — stay visible). Display-only:
   * existing threads on a hidden model keep working. The Claude list
   * covers both `claude` and `claude-tui`. Go persists with
   * `omitempty`, so treat undefined as [].
   */
  claudeHiddenModels?: string[];
  codexHiddenModels?: string[];
  agyHiddenModels?: string[];
  /**
   * User-defined environment variables applied to the provider processes
   * the backend spawns (sessions, account probes, text generation).
   * Applied at spawn, so edits reach new sessions only. The Claude list
   * covers claude-tui too. Go persists with `omitempty`, so treat
   * undefined as [].
   *
   * Mutated through SetProviderCustomEnvVar / DeleteProviderCustomEnvVar,
   * never through UpdateSettings — the backend rejects these keys on the
   * patch path because `value` comes back redacted for sensitive entries
   * and a read-mutate-write round trip would persist the redaction.
   */
  claudeCustomEnv?: ProviderEnvVar[];
  codexCustomEnv?: ProviderEnvVar[];
  agyCustomEnv?: ProviderEnvVar[];
  /**
   * System-prompt replacements, in precedence order: the first enabled
   * entry whose `models` contains the session's model replaces the
   * provider's default prompt (Claude `--system-prompt-file`, Codex
   * `baseInstructions`). Read at spawn; a changed text also reaches running
   * headless Claude sessions, and Codex picks it up at its next start.
   * Like claudeHiddenModels, the Claude list covers claude-tui too: the
   * interactive TUI is the same binary and honors `--system-prompt-file`
   * exactly as headless does (spike-verified on 2.1.234 — full body
   * replacement, only the TUI's own fixed identity line differs). Go
   * persists with `omitempty`, so treat undefined as [].
   */
  claudePromptOverrides?: PromptOverride[];
  codexPromptOverrides?: PromptOverride[];
  agyPromptOverrides?: PromptOverride[];
  /**
   * Built-in tools kept out of the model's context, provider-wide (not
   * model-scoped). Claude holds raw CLI tool names — passed to
   * `--disallowedTools` verbatim, unknown names are harmless. Codex holds
   * curated toggle ids (see utils/promptOverrides.ts), each of which the
   * backend maps to per-thread config keys; Codex has no flat disallow
   * list. Spawn-only, and the Claude list covers claude-tui too, like the
   * prompt overrides above — the interactive TUI honors repeated
   * `--disallowedTools <name>` and the named tools' schemas are absent
   * from its requests (same 2.1.234 spike). Go persists with `omitempty`,
   * so treat undefined as [].
   */
  claudeDisabledTools?: string[];
  codexDisabledTools?: string[];
  /**
   * Turns off Claude Code's periodic "track your work with the todo
   * tools" nudges (CLAUDE_CODE_TODO_REMINDER_MODE=off at spawn; covers
   * claude-tui too). Only meaningful while at least one todo tool is
   * still exposed — with the whole group disabled the CLI has nothing
   * to nudge about. Go persists sparsely, so treat undefined as false.
   */
  claudeTodoRemindersDisabled?: boolean;
  /**
   * The longest a Bash or PowerShell command may run in a Claude session
   * (headless and claude-tui) when Claude asks for a long timeout,
   * background commands included. Exported at spawn as BASH_MAX_TIMEOUT_MS
   * unless the custom environment names it. Range in
   * FRONTEND_SETTING_RANGES; spawn-only.
   */
  claudeMaxCommandTimeoutHours: number;
  /**
   * Claude-only session axes delivered through the CLI's `--settings`
   * block. None of them has a CLI flag — the settings key IS the delivery
   * mechanism — and all three are read at spawn, so edits reach new
   * sessions only. claude-tui is deliberately excluded on the backend:
   * its PTY launch passes no `--settings` at all.
   *
   * Every one treats its empty/zero value as "say nothing, let Claude
   * Code decide", never as a value of its own. Go persists sparsely, so
   * treat undefined the same way.
   */
  claudeOutputStyle?: ClaudeOutputStyle | '';
  claudeSubagentLimits?: ClaudeSubagentLimits;
  claudeToolMemoryLimit?: string;
  /**
   * The peer inbox. Rides the same `--settings` block for its policy half
   * but is NOT one of the three above: it also needs an environment gate and
   * a `--name` at spawn, and unlike them the backend reconciles a change
   * onto running sessions as a deferred restart instead of leaving it for
   * whenever the next session happens to start.
   */
  claudeCrossSession?: ClaudeCrossSession;
  /**
   * Extended thinking. Unlike the four axes above this one is NOT
   * spawn-only: the backend applies a change to running headless Claude
   * sessions with a `set_max_thinking_tokens` control request. The one
   * exception is going BACK to Claude Code's own choice, which has no wire
   * form and lands on the deferred-restart path.
   */
  claudeThinking?: ClaudeThinking;
  /** Seeds whether new draft threads start on the current checkout or a new worktree. */
  defaultThreadEnvMode: ThreadEnvMode;
  /** Prefix used for auto-generated worktree branch names. */
  worktreeBranchPrefix: string;
  /** Minimum pane width preset used by the workspace pane host. */
  paneDensity: PaneDensityMode;
  activityRunLiveDefault: ActivityRunDefaultMode;
  activityRunWindowRows: number;
  /**
   * Text generation: which CLI writes commit messages / PR bodies /
   * thread titles. Independent of the chat provider so a user on Claude
   * can still use Codex for commit messages.
   */
  textGenerationProvider: ProviderID;
  /**
   * Text generation model id. Empty string = "use the per-provider
   * default": the newest gpt-luna (codex) or claude-haiku (claude) model
   * the computer lists.
   */
  textGenerationModel: string;
  /** Text generation reasoning-effort tier. Defaults to "low" — these
   * calls prioritise speed over depth. */
  textGenerationReasoningEffort: ReasoningEffort;
  /**
   * Writing style for generated commit messages: Conventional Commits
   * (default), match the repo's recent commit subjects, or follow the
   * user's custom instructions.
   */
  commitMessageStyle: CommitMessageStyle;
  /** Free-text style instructions used when commitMessageStyle === "custom". */
  commitMessageStyleCustom: string;
  /**
   * Per-provider auto-compact thresholds (percent of the active context
   * window). Each provider has a standard and extended tier; the slider
   * never produces 0, so the value is always 1..90. Per-thread overrides
   * (Thread.autoCompactStandardPercent / …Extended) win when set.
   */
  claudeAutoCompactStandardPercent: number;
  claudeAutoCompactExtendedPercent: number;
  codexAutoCompactStandardPercent: number;
  codexAutoCompactExtendedPercent: number;
  /**
   * Account auto-switch, for every provider
   * (docs/specs/account-auto-switch.md). The strategy is the preferred
   * order when switching; the thresholds are the usage percents at which an
   * account is past threshold for 5-hour/session and weekly windows (ranges in
   * FRONTEND_SETTING_RANGES).
   */
  accountAutoSwitchStrategy: AccountAutoSwitchStrategy;
  accountAutoSwitchThreshold: number;
  accountAutoSwitchWeeklyThreshold: number;
  /**
   * Continue a thread refused for a usage limit once an account can serve
   * it. Off by default.
   */
  accountAutoContinue: boolean;
  observabilityTracingEnabled: boolean;
  observabilityOtlpEndpoint: string;
  observabilityEventLogEnabled: boolean;
  /**
   * Phase E LAN-bind preferences. Persisted alongside the rest of the
   * settings so a re-launch reapplies the toggle. Mirrors the Go
   * settings.NetworkSettings shape.
   */
  network: NetworkPersistedSettings;

  /**
   * Retention TTL window for the background cleanup sweep. Threads
   * whose updated_at is older than retention.days days are removed
   * along with their on-disk side effects (attachments and replay logs).
   * Dated provider-event log files and bug-report bookmark files are
   * pruned on the same cutoff. 0 disables the sweep entirely.
   */
  retention: RetentionPersistedSettings;

  /**
   * Periodic background `git fetch` for the repositories behind the
   * sidebar's projects, so ahead/behind counts track the remote instead
   * of freezing at the last manual fetch. Default true; one fetch per
   * repository per ~5 minutes, origin only, never --prune.
   */
  backgroundGitFetch: boolean;

  /** Sidebar project sort order. Persisted in Go settings for cross-restart durability. */
  projectSortMode: ProjectSortMode;

  /**
   * Usage-surface time period (sidebar usage footer + usage modal):
   * 'day' | 'week' | 'month' | 'all'. Persisted in Go settings because
   * webview localStorage is not durable (the transport's ephemeral
   * port changes the origin every launch).
   *
   * Per-client view state (pane layout, collapsed projects, sidebar
   * width, …) deliberately does NOT live in Settings — it persists
   * through stores/appStorage.ts (the ui_state table) keyed per
   * client, so two clients of the same backend keep independent view
   * state.
   */
  usagePeriod: string;

  /**
   * Global workflow kill switch. While paused no phase starts anywhere; live
   * turns finish and their runs rest at the next phase boundary.
   */
  workflowPaused: boolean;
}

export interface NetworkPersistedSettings {
  /** When true, the transport server binds to 0.0.0.0 instead of 127.0.0.1. */
  bindAll: boolean;

  /**
   * The port the transport binds, or 0 for automatic — which is an
   * ephemeral port on first launch, reused from a cache after that. A
   * non-zero value is the operator naming the port this install owns.
   */
  listenPort: number;

  /**
   * The one HTTPS name this backend answers to: a bare hostname, no
   * scheme, no port, no path. Empty means the backend is reached by
   * address only.
   */
  canonicalDomain: string;

  /**
   * argv of the command that publishes and removes the DNS-01 challenge
   * record. Run as `<argv...> set|clear <fqdn> <value>`. Empty means the
   * backend never orders a certificate.
   */
  acmeDnsHook: string[];

  /**
   * Absolute paths to a certificate this backend did not obtain. Both or
   * neither; the pair is served for the canonical domain and stops the
   * backend ordering one of its own.
   */
  externalCertFile: string;
  externalKeyFile: string;

  /**
   * The owner's hand-named half of this machine's preview set: dev-server
   * ports the scan did not attribute to a thread but that should still be
   * reachable from their other devices. Sorted and deduplicated by the
   * backend. The attributed half is discovered per tick and never stored.
   */
  previewPorts: number[];

  /**
   * When true, this backend joins the owner's tailnet as its own node, so
   * it is reachable from their other devices with no public listener.
   */
  tailnetEnabled: boolean;

  /**
   * The coordination server the node registers with. Empty means the
   * Tailscale service; a self-hosted control plane is why it is settable.
   */
  tailnetControlUrl: string;
}

export interface RetentionPersistedSettings {
  /** Age threshold in days. 0 disables the sweep. */
  days: number;
}

/**
 * One agent a thread can spawn by name (settings.AgentProfile). An empty
 * provider, model, effort or runtime mode inherits the spawning thread's.
 */
export interface AgentProfile {
  name: string;
  useFor: string;
  provider: "" | "claude" | "codex" | "agy";
  model: string;
  effort: "" | ReasoningEffort;
  runtimeMode: "" | RuntimeMode;
  instructions: string;
}

/**
 * When a note on choosing profiles is shown (settings.AgentNote): always,
 * when profiles of both providers can run, or when they all run on one.
 */
export type AgentNoteWhen = "" | "both_providers" | "one_provider";

export interface AgentNote {
  text: string;
  when: AgentNoteWhen;
}

export interface ProviderStatus {
  provider: string;
  installed: boolean;
  version: string;
  binaryPath: string;
  /** The npm wrapper on PATH that binaryPath was resolved from, when the
   *  backend runs the native binary the wrapper would spawn. */
  wrapperPath?: string;
  status: "ready" | "not_found" | "error";
  message: string;
}

// The provider-declared service tier a fast-mode turn runs on, mirroring
// provider.FastModeTier. Codex reports it per model; Claude has no tier concept
// and omits it. `capabilities` including "fast_mode" stays the support gate —
// this only names the tier, so a rename upstream moves the label instead of
// breaking the toggle. Absent on Claude models and on stale cached catalogs,
// where the UI falls back to its "Fast" literals.
export interface FastModeTier {
  id: string;
  name?: string;
  description?: string;
}

// Where a catalog answer came from, mirroring provider.CatalogProvenance.
// "shipped" is the static list the app carries and says nothing about the
// account; "probed" is Claude's list enriched by an account probe of the
// configured binary; "live" is Codex's app-server answer.
export type CatalogProvenance = 'shipped' | 'probed' | 'live';

export interface ModelCatalog {
  models: ModelInfo[];
  provenance: CatalogProvenance;
}

export interface ModelInfo {
  slug: string;
  name: string;
  provider: string;
  isCustom?: boolean;
  // Mirrors provider.ModelInfo.Unlisted: pickers leave this row out
  // (hiddenModels.pickerOffers). The provider does not list it and no
  // thread ran it this week; the row stays for threads already on it.
  unlisted?: boolean;
  // Mirrors provider.ModelInfo.ProviderUnlisted: the provider's latest list
  // does not offer this model, though pickers may keep it for recent use.
  // A computer that predates it states only unlisted.
  providerUnlisted?: boolean;
  // Mirrors provider.ModelInfo.IsDefault: the provider's own default model.
  isDefault?: boolean;
  capabilities?: string[];
  fastModeTier?: FastModeTier;
  contextWindows?: ContextWindowOption[];
  reasoningEfforts?: ReasoningEffortOption[];
  // Three-state, mirroring provider.ModelInfo.SupportsAutoMode: true/false
  // are the CLI's own answer, absent means nobody said. Consumers may
  // restrict the Auto tier ONLY on an explicit false — treating absence as
  // denial would disable a working mode for every model the wire doesn't
  // list. See internal/claudemodels/AGENTS.md.
  supportsAutoMode?: boolean | null;
}

export interface ContextWindowOption {
  tokens: number;
  label: string;
  tier: "standard" | "extended" | string;
  // Marks the tier a new thread starts on, mirroring provider.ContextWindowOption
  // (and the generated binding, which has carried it since the 1M-default
  // change). Optional because the wire omits it on non-default tiers.
  default?: boolean;
}

export interface ReasoningEffortOption {
  slug: ReasoningEffort;
  label: string;
  default?: boolean;
}
