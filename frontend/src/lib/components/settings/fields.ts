// The settings search index: every control a user might look for, anchored
// to the page it lives on.
//
// Every `SettingsField` takes a `SettingsFieldId` from this list and stamps it
// on its root as `data-settings-field`; blocks that are not a plain labelled
// row (radio groups, the accounts list, the context controls) stamp the
// same attribute themselves. Search matches against this list and reveals
// the match by that attribute, so a control is findable exactly when it is
// registered here.
//
// Labels here are canonical. `fields.test.ts` mounts every page and fails
// when a registered id does not render, when a rendered anchor is not
// registered, or when a rendered label differs from the one listed, so the
// index cannot silently drift from the pages. A `conditional` entry is one
// the default fixture cannot show (a platform-gated block, a control behind
// another setting); the test tolerates its absence but still checks the
// label when it is present.
//
// `hint` is the rendered hint where it is static (it carries the words a
// user actually searches for, "sleep", "dark") and `keywords` covers what
// neither label nor hint says, or replaces the hint where the rendered one
// is computed from state.

import { remoteAccessAvailable } from '../../transport/buildVariant';
import { anyAssistantsOn, assistantsOn } from '../../stores/assistants.svelte';
import { HOME_BACKEND, type BackendKey } from '../../transport/backendKey';
import { PROVIDER_DEFINITIONS, PROVIDER_SETTINGS_ORDER, type ProviderSettingsPage } from '../../providers/catalog';
import { BUILTIN_WORKING_LABELS } from '../../workingIndicator/builtinLabels';
import { settingsSectionAvailable, type SettingsSection } from '../../stores/settingsSections';

export interface SettingsFieldDef {
  readonly id: string;
  readonly section: SettingsSection;
  /** The in-page section header the control sits under, for the breadcrumb. */
  readonly heading?: string;
  readonly label: string;
  readonly hint?: string;
  readonly keywords?: readonly string[];
  readonly conditional?: boolean;
  /** Exists only in a build with remote access. */
  readonly remote?: boolean;
  /** The hint a build without remote access renders, where `hint` names a remote feature. */
  readonly localHint?: string;
  /** The hint while assistants are turned off, where `hint` names assistants. */
  readonly assistantsOffHint?: string;
}

/** The providers that get a settings page each. */
export const SETTINGS_PROVIDERS = PROVIDER_SETTINGS_ORDER;

export type SettingsProvider = ProviderSettingsPage;

const PROVIDER_LABELS: Record<SettingsProvider, string> = {
  claude: 'Claude',
  codex: 'Codex',
  agy: 'Antigravity',
};

/**
 * Controls that every provider page renders from the same shared component,
 * so their ids are `<provider>.<slug>` and typed as such. Provider-specific
 * controls (Claude's session axes, the two differently-worded tool editors)
 * are ordinary static entries below.
 */
const PROVIDER_FIELDS = [
  {
    slug: 'enabled',
    heading: 'Setup',
    label: 'Enabled',
    keywords: ['allow', 'new threads', 'provider', 'turn on', 'turn off'],
  },
  {
    slug: 'binary-path',
    heading: 'Setup',
    label: 'Binary path',
    hint: 'Override the auto-detected CLI binary.',
    keywords: ['cli', 'executable', 'install'],
  },
  {
    slug: 'models',
    heading: 'Setup',
    label: 'Available models',
    hint: 'Click a model to show or hide it in model pickers.',
    keywords: ['hide', 'picker', 'catalog'],
  },
  {
    slug: 'env',
    heading: 'Environment',
    label: 'Environment variables',
    keywords: ['env', 'process', 'secret', 'api key'],
  },
  {
    slug: 'accounts',
    heading: 'Accounts',
    label: 'Accounts',
    keywords: ['login', 'sign in', 'switch', 'usage', 'limits', 'rate limit'],
    feature: 'accounts',
  },
  {
    slug: 'auto-switch-strategy',
    heading: 'Accounts',
    label: 'When switching, prefer',
    keywords: ['auto-switch', 'auto switch', 'soonest weekly reset', 'card order', 'account order', 'strategy', 'usage limit', 'rate limit', 'quota'],
    feature: 'multiAccount',
  },
  {
    slug: 'auto-switch-threshold',
    heading: 'Accounts',
    label: 'Switch at (5-hour limit)',
    hint: 'Leave an account once a 5-hour or session limit that applies to a running model reaches this. When every account is past it, the current one is used until the provider refuses it.',
    keywords: ['auto-switch', 'auto switch', 'threshold', '5-hour', '5h', 'session', 'percent', 'usage limit', 'rate limit', 'quota'],
    feature: 'multiAccount',
  },
  {
    slug: 'auto-switch-weekly-threshold',
    heading: 'Accounts',
    label: 'Switch at (weekly limit)',
    hint: 'Leave an account once a weekly limit that applies to a running model reaches this. Set to 100% to wait until it is exhausted.',
    keywords: ['auto-switch', 'auto switch', 'threshold', 'weekly', '7-day', '7d', 'percent', 'usage limit', 'rate limit', 'quota'],
    feature: 'multiAccount',
  },
  {
    slug: 'auto-continue',
    heading: 'Accounts',
    label: 'Continue threads after a usage limit',
    hint: 'Applies to every provider. When a usage limit stops a thread, send it "Continue" once another account takes over or the limit resets.',
    keywords: ['auto-continue', 'resume', 'restart', 'rate limit', 'spawned', 'agents', 'auto-switch'],
    feature: 'accounts',
  },
  {
    slug: 'auto-compact',
    heading: 'Context management',
    label: 'Context management',
    hint: 'Choose a context window and when to compact by provider or model.',
    keywords: ['context', 'compaction', 'threshold', 'standard window', 'extended window'],
    feature: 'autoCompact',
  },
  {
    slug: 'system-prompt',
    heading: 'System prompt',
    label: 'System prompt overrides',
    hint: "Each override is a Markdown file in the computer's prompts folder; its text replaces the provider's default system prompt for the models you pick. Edit the file in your editor or hand it to an agent. The first enabled entry whose models include the session's model wins; a .md file in the folder without an entry is ignored.",
    keywords: ['instructions', 'prompt override', 'prompt file', 'placeholder', 'agent'],
    feature: 'promptOverrides',
  },
] as const;

type ProviderFieldSlug = (typeof PROVIDER_FIELDS)[number]['slug'];

export type ProviderFieldId = `${SettingsProvider}.${ProviderFieldSlug}`;

/** Builds the typed id for a shared provider control. */
export function providerFieldId(provider: SettingsProvider, slug: ProviderFieldSlug): ProviderFieldId {
  return `${provider}.${slug}`;
}

const STATIC_FIELDS = [
  // --- Theme --------------------------------------------------------------
  {
    id: 'theme.mode',
    section: 'theme',
    label: 'Mode',
    hint: 'Choose your preferred color scheme.',
    keywords: ['dark', 'light', 'system', 'color scheme'],
  },
  {
    id: 'theme.interface',
    section: 'theme',
    label: 'Interface theme',
    hint: 'Surfaces, text, borders, accent and status colors.',
    keywords: ['ui theme', 'colors', 'palette'],
  },
  {
    id: 'theme.code',
    section: 'theme',
    label: 'Code theme',
    hint: 'Syntax highlighting, ANSI output and the grounds behind code blocks and the terminal.',
    keywords: ['syntax', 'highlight', 'terminal colors'],
  },

  {
    id: 'theme.copy-files', section: 'theme', label: 'Copy themes',
    hint: 'Replace this device’s custom files with a copy from a computer. Your selections stay the same.',
    keywords: ['import', 'custom', 'offline', 'phone', 'files'], conditional: true, remote: true,
  },

  // --- Typography ---------------------------------------------------------
  {
    id: 'typography.ui-font',
    section: 'typography',
    label: 'UI font',
    hint: 'Typeface for general UI text. Hack Nerd Font lazy-loads on first use.',
    keywords: ['sans', 'typeface', 'font family'],
  },
  {
    id: 'typography.code-font',
    section: 'typography',
    label: 'Code font',
    hint: 'Typeface for code, diffs, and command output.',
    keywords: ['mono', 'monospace', 'typeface', 'font family'],
  },
  {
    id: 'typography.font-size',
    section: 'typography',
    label: 'Interface scale',
    hint: 'Scales the entire interface, text and controls alike. Ctrl/Cmd + and − step it; Ctrl/Cmd 0 resets.',
    keywords: ['zoom', 'scale', 'font size', 'text size', 'bigger', 'smaller'],
  },

  // --- Chat ---------------------------------------------------------------
  {
    id: 'chat.timestamp-format',
    section: 'chat',
    heading: 'Messages',
    label: 'Timestamp format',
    hint: 'How timestamps appear in the chat.',
    keywords: ['time', 'clock', '12-hour', '24-hour', 'locale'],
  },
  {
    id: 'chat.diff-word-wrap',
    section: 'chat',
    heading: 'Messages',
    label: 'Diff word wrap',
    hint: 'Wrap long lines in diff views.',
    keywords: ['wrapping', 'long lines', 'horizontal scroll'],
  },
  {
    id: 'chat.collapse-diff-previews',
    section: 'chat',
    heading: 'Messages',
    label: 'Collapse diff previews',
    hint: 'Show file edits collapsed by default; expand a row to reveal the diff preview.',
    keywords: ['file edits', 'expand', 'fold'],
  },
  {
    id: 'chat.project-header',
    section: 'chat',
    heading: 'Thread header',
    label: 'Project in desktop headers',
    hint: 'Choose an icon from the project menu in the sidebar. Projects without one show their name.',
    keywords: ['logo', 'icon', 'project name'],
  },
  {
    id: 'chat.chat-width',
    section: 'chat',
    heading: 'Chat width',
    label: 'Chat width',
    hint: 'The widest the conversation column grows in a wide pane. Narrower panes always fill.',
    keywords: ['column', 'max width', 'reading width', 'narrow', 'wide', 'full width', 'custom', 'layout'],
  },
  {
    id: 'chat.pane-density',
    section: 'chat',
    heading: 'Pane density',
    label: 'Pane density',
    hint: 'Choose the minimum width each workspace pane keeps before horizontal scrolling starts.',
    keywords: ['pane width', 'min width', 'custom', 'compact', 'comfortable', 'columns', 'layout'],
  },
  {
    id: 'chat.activity-run-default',
    section: 'chat',
    heading: 'Activity runs',
    label: 'Activity runs',
    hint: "Consecutive tool calls and thinking are grouped into one run so a long stretch of activity can't push the conversation off screen.",
    keywords: ['tool calls', 'thinking', 'collapsed', 'expanded', 'grouping'],
  },
  {
    id: 'chat.activity-run-window-rows',
    section: 'chat',
    heading: 'Activity runs',
    label: 'Rows kept mounted',
    hint: "How many of a run's newest rows stay rendered. Scrolling to the top of a run loads the next chunk of older rows.",
    keywords: ['window', 'virtualization', 'memory'],
  },
  {
    id: 'chat.composer-meter-style',
    section: 'chat',
    heading: 'Usage meters',
    label: 'Meter style',
    hint: 'Render rate-limit and context meters as mini rings or mini progress bars.',
    keywords: ['rings', 'bars', 'usage', 'rate limit', 'context', 'telemetry', 'composer'],
  },
  {
    id: 'chat.composer-meter-label',
    section: 'chat',
    heading: 'Usage meters',
    label: 'Rate-limit labels',
    hint: 'Show window names (5h / 7d), window names with percent, or icons with percent.',
    keywords: ['5h', '7d', 'percent', 'icons', 'clock', 'calendar', 'rate limit'],
  },
  {
    id: 'chat.composer-meter-context-icon',
    section: 'chat',
    heading: 'Usage meters',
    label: 'Context meter icon',
    hint: 'Show an icon beside the context-window meter.',
    keywords: ['context', 'brain', 'icon', 'meter'],
  },
  {
    id: 'chat.composer-show-meter-5h',
    section: 'chat',
    heading: 'Usage meters',
    label: '5-hour limit meter',
    hint: 'Show the 5-hour rate-limit meter when reported by the provider.',
    keywords: ['5h', 'rate limit', 'quota', 'meter'],
  },
  {
    id: 'chat.composer-show-meter-7d',
    section: 'chat',
    heading: 'Usage meters',
    label: '7-day limit meter',
    hint: 'Show the 7-day rate-limit meter when reported by the provider.',
    keywords: ['7d', 'weekly', 'rate limit', 'quota', 'meter'],
  },
  {
    id: 'chat.composer-show-meter-context',
    section: 'chat',
    heading: 'Usage meters',
    label: 'Context window meter',
    hint: "Show the current thread's context-window fill meter.",
    keywords: ['context', 'tokens', 'window', 'meter'],
  },
  {
    id: 'chat.composer-show-usage-tokens',
    section: 'chat',
    heading: 'Usage meters',
    label: 'Output tokens',
    hint: "Show the thread's output token count in the usage chip.",
    keywords: ['tokens', 'usage', 'spend', 'telemetry'],
  },
  {
    id: 'chat.composer-show-usage-cost',
    section: 'chat',
    heading: 'Usage meters',
    label: 'Thread cost',
    hint: "Show the thread's cost in the usage chip.",
    keywords: ['cost', 'price', 'dollars', 'spend', 'usage'],
  },

  // --- Sidebar ------------------------------------------------------------
  {
    id: 'sidebar.provider-icons',
    section: 'sidebar',
    label: 'Show provider icons',
    hint: 'Show the provider beside each thread title.',
    keywords: ['claude', 'codex', 'agy', 'antigravity', 'logo'],
  },
  {
    id: 'sidebar.auto-pin',
    section: 'sidebar',
    label: 'Auto-pin new threads',
    hint: 'Put a new thread on the front burner after its first message is sent.',
    keywords: ['pin', 'front burner'],
  },
  {
    id: 'sidebar.project-order',
    section: 'sidebar',
    label: 'Project order',
    hint: 'Order projects by activity, creation time, or manual drag order.',
    keywords: ['sort', 'latest', 'created'],
  },

  // --- Working indicator --------------------------------------------------
  {
    id: 'working-indicator.labels',
    section: 'working-indicator',
    label: 'Working labels',
    hint: 'One label per turn in place of "Working", from the built-in list plus yours.',
    keywords: ['working', 'status text', 'thinking words', 'verbs', 'spinner'],
  },
  {
    id: 'working-indicator.builtin-labels',
    section: 'working-indicator',
    label: 'Built-in labels',
    hint: `Draw from the ${BUILTIN_WORKING_LABELS.length} built-in labels. Off uses only your own.`,
    keywords: ['verbs', 'spinner'],
  },
  {
    id: 'working-indicator.custom-labels',
    section: 'working-indicator',
    label: 'Custom labels',
    hint: 'One per line. Added to the draw.',
    keywords: ['own words', 'verbs'],
  },
  {
    id: 'working-indicator.animated',
    section: 'working-indicator',
    label: 'Animated sprite',
    hint: 'A sprite in place of the LED chase, random per turn from the pool below.',
    keywords: ['emoji', 'animation', 'sprite', 'led', 'spinner'],
  },
  {
    id: 'working-indicator.pool',
    section: 'working-indicator',
    label: 'Pool',
    hint: 'Checked animations are in the per-turn draw.',
    keywords: ['sprites', 'animations'],
    conditional: true,
  },
  {
    id: 'working-indicator.compaction-animation',
    section: 'working-indicator',
    label: 'Compaction animation',
    hint: "Shown while the provider compacts the thread's context.",
    keywords: ['compact', 'context'],
    conditional: true,
  },

  {
    id: 'working-indicator.copy-files', section: 'working-indicator', label: 'Copy animations',
    hint: 'Replace this device’s custom files with a copy from a computer. Your selections stay the same.',
    keywords: ['import', 'custom', 'offline', 'phone', 'files'], conditional: true, remote: true,
  },

  // --- Threads ------------------------------------------------------------
  {
    id: 'threads.default-environment',
    section: 'threads',
    heading: 'New threads',
    label: 'Default environment',
    hint: 'Workspace mode seeded on new draft threads.',
    keywords: ['worktree', 'checkout', 'workspace', 'draft'],
  },
  {
    id: 'threads.confirm-archive',
    section: 'threads',
    heading: 'Safety checks',
    label: 'Confirm before archive',
    hint: 'Show a confirmation dialog when archiving threads.',
    keywords: ['dialog', 'prompt', 'archive'],
  },
  {
    id: 'threads.confirm-delete',
    section: 'threads',
    heading: 'Safety checks',
    label: 'Confirm before delete',
    hint: 'Show a confirmation dialog when deleting threads.',
    keywords: ['dialog', 'prompt', 'delete'],
  },

  // --- Performance --------------------------------------------------------
  {
    id: 'performance.streaming',
    section: 'performance',
    label: 'Streaming enabled',
    hint: "Show text live as it arrives. When off, each block appears only once it's complete.",
    keywords: ['live', 'typing', 'incremental'],
  },
  {
    id: 'performance.low-power-mode',
    section: 'performance',
    label: 'Low power mode',
    hint: 'Minimize rendering work: instant scroll placement, chunked text reveal, static working indicator. For weaker machines or when running GPU-heavy apps alongside.',
    keywords: ['gpu', 'battery', 'lag', 'slow machine', 'reduce motion'],
  },
  {
    id: 'performance.disable-gpu-vsync',
    section: 'performance',
    label: 'Disable GPU vsync',
    hint: "Pace frames from a timer instead of the display's vblank signal. Fixes a periodic hitch in scrolling and streaming text on Windows when monitors run at different refresh rates. Applies on next launch.",
    keywords: ['stutter', 'jitter', 'hitch', 'choppy', 'smooth', 'frame pacing', 'vblank', 'windows', 'launcher'],
    // Rendered only on a WSL backend started by the Windows launcher.
    conditional: true,
  },
  {
    id: 'performance.keep-awake-screen',
    section: 'performance',
    label: 'Keep-awake includes screen',
    hint: 'When keep-awake is on (the sun toggle in the sidebar), also keep the display from sleeping. Off: the machine stays awake but the screen may turn off.',
    keywords: ['sleep', 'display', 'caffeine', 'monitor', 'idle'],
  },
  {
    id: 'performance.wsl-distro',
    section: 'performance',
    heading: 'WSL distro',
    label: 'WSL distro',
    keywords: ['windows', 'ubuntu', 'distribution', 'launcher'],
    // Rendered only on this computer when it runs under WSL.
    conditional: true,
  },

  // --- Claude Code (Claude-only controls) ---------------------------------
  {
    id: 'claude.tui',
    section: 'claude',
    heading: 'Setup',
    label: 'Claude TUI',
    keywords: ['terminal', 'interactive', 'pty'],
  },
  {
    id: 'claude.disabled-tools',
    section: 'claude',
    heading: 'Tools',
    label: 'Disabled tools',
    hint: "Their schemas never reach the model. Names are passed to the Claude CLI verbatim, so a name it doesn't recognise is harmless.",
    keywords: ['turn off tools', 'schema', 'context'],
  },
  {
    id: 'claude.todo-tools',
    section: 'claude',
    heading: 'Tools',
    label: 'Todo tools',
    keywords: ['task list', 'nudges', 'reminders', 'todo'],
  },
  {
    id: 'claude.command-timeout',
    section: 'claude',
    heading: 'Tools',
    label: 'Command timeout',
    hint: 'The longest a command may run when Claude asks for a long timeout, including background commands, which otherwise stop after 30 minutes.',
    keywords: ['bash', 'background', 'BASH_MAX_TIMEOUT_MS', 'hours', 'long running', 'killed'],
  },
  {
    id: 'claude.output-style',
    section: 'claude',
    heading: 'Session',
    label: 'Output style',
    hint: "Replaces Claude Code's response style for every session.",
    keywords: ['concise', 'explanatory', 'learning', 'verbosity'],
  },
  {
    id: 'claude.subagent-limits',
    section: 'claude',
    heading: 'Session',
    label: 'Subagent limits',
    hint: 'How deep subagents may spawn further subagents, and how many may run at once. 0 leaves each to Claude Code.',
    keywords: ['depth', 'concurrency', 'agents', 'parallel'],
  },
  {
    id: 'claude.thinking',
    section: 'claude',
    heading: 'Session',
    label: 'Thinking',
    hint: 'How much Claude thinks before answering. A fixed budget only binds on models that take an explicit budget — on models with adaptive thinking, Claude keeps deciding for itself.',
    keywords: ['reasoning', 'budget', 'effort', 'extended thinking'],
  },
  {
    id: 'claude.show-thinking',
    section: 'claude',
    heading: 'Session',
    label: 'Show thinking',
    hint: "Whether Claude's thinking text reaches the thread. Claude thinks either way — this only decides whether you see it.",
    keywords: ['reasoning', 'hide thinking', 'display'],
  },
  {
    id: 'claude.tool-memory-limit',
    section: 'claude',
    heading: 'Session',
    label: 'Tool memory limit',
    hint: "Caps memory for the processes Claude's tools spawn — a size like 4G, or none to lift it. Applies only when the backend runs on Linux (WSL included); it is a memory cgroup, which macOS and native Windows have no equivalent for.",
    keywords: ['cgroup', 'ram', 'oom', 'bash'],
  },
  {
    id: 'claude.cross-session',
    section: 'claude',
    heading: 'Cross-session messaging',
    label: 'Let Claude sessions message each other',
    hint: 'Claude Code can list the other Claude sessions running on this machine and send them messages. Turning this on lists these threads too, so any program running as you on this machine can start a turn in an idle thread.',
    keywords: ['inter-session', 'messaging', 'discover'],
  },
  {
    id: 'claude.cross-session-inbound',
    section: 'claude',
    heading: 'Cross-session messaging',
    label: 'Incoming messages',
    hint: 'What happens when another session sends one of these threads a message.',
    keywords: ['inbound', 'queue', 'start turn'],
    conditional: true,
  },

  // --- Codex (Codex-only controls) ----------------------------------------
  {
    id: 'codex.builtin-tools',
    section: 'codex',
    heading: 'Tools',
    label: 'Built-in tools',
    hint: "Turn one off to keep its schema out of the model's context. Shell and file editing are not offered — a session cannot work without them.",
    keywords: ['disable tools', 'web search', 'schema'],
  },

  // --- Commit messages ----------------------------------------------------
  {
    id: 'commit-messages.provider',
    section: 'commit-messages',
    label: 'Provider',
    hint: 'CLI that generates non-chat text.',
    keywords: ['text generation', 'titles', 'pr body'],
  },
  {
    id: 'commit-messages.model',
    section: 'commit-messages',
    label: 'Model',
    hint: "Leave empty to use the provider's default small-text model.",
  },
  {
    id: 'commit-messages.reasoning-effort',
    section: 'commit-messages',
    label: 'Reasoning effort',
    hint: 'Budget for commit/PR text generation.',
  },
  {
    id: 'commit-messages.style',
    section: 'commit-messages',
    label: 'Commit message style',
    hint: 'Phrasing guidance for generated commit messages.',
    keywords: ['conventional commits', 'repo history'],
  },
  {
    id: 'commit-messages.style-instructions',
    section: 'commit-messages',
    label: 'Style instructions',
    hint: 'Free-text rules the generated subject and body should follow.',
    conditional: true,
  },

  // --- Browser ------------------------------------------------------------
  {
    id: 'browser.enabled',
    section: 'browser',
    label: 'Built-in browser tools',
    hint: 'Give agents a browser in a companion pane.',
    keywords: ['web', 'playwright', 'companion pane'],
  },
  {
    id: 'browser.persist-site-data',
    section: 'browser',
    label: 'Remember site data',
    hint: 'Keep encrypted cookies and local storage separately for each workspace.',
    keywords: ['cookies', 'login', 'sessions'],
  },
  {
    id: 'browser.outside-workspace',
    section: 'browser',
    label: 'Files outside workspace',
    hint: 'Let agents open any regular file your OS account can read. Files you open yourself do not need it.',
    keywords: ['file://', 'local files', 'sandbox'],
  },
  {
    id: 'browser.chromium-path',
    section: 'browser',
    label: 'Chromium path',
    hint: 'Only used by a serve host, which launches its own browser. Must be an absolute path.',
    keywords: ['headless', 'chrome', 'binary', 'serve'],
  },
  {
    id: 'browser.clear-site-data',
    section: 'browser',
    heading: 'Site data',
    label: 'Clear site data',
    hint: 'Closes open browser pages and removes saved cookies and local storage.',
    keywords: ['cookies', 'reset', 'wipe'],
  },

  // --- Thread tools --------------------------------------------------------
  {
    id: 'thread-tools.enabled',
    section: 'thread-tools',
    label: 'Built-in thread tools',
    hint: "Let agents read, start and answer this computer's other conversations.",
    keywords: ['ao-thread-tools', 'threads', 'agents', 'mcp'],
  },

  // --- Experimental --------------------------------------------------------
  {
    id: 'experimental.assistants',
    section: 'experimental',
    label: 'Assistants',
    hint: "Show this computer's assistants and let them run. Off hides them in every window and pauses them; nothing is deleted.",
    keywords: ['standing agent', 'hide', 'pause', 'sidebar', 'loops', 'watches', 'experimental'],
  },
  {
    id: 'experimental.issue-trackers',
    section: 'experimental',
    label: 'Issue trackers (Jira and Linear)',
    hint: 'Show Jira, Tempo and Linear integrations on this computer: the Issues pane, Issues settings, ticket links and agent tracker tools.',
    keywords: ['jira', 'linear', 'tempo', 'issues', 'tickets', 'tracker', 'boards', 'worklog', 'experimental'],
  },

  // --- Agent profiles ------------------------------------------------------
  {
    id: 'agent-profiles.levels',
    section: 'agent-profiles',
    label: 'Sub-thread levels',
    hint: 'How many levels of sub-threads may open below a thread you talk to. A thread on the last level cannot open threads and has no subagents of its own. Applies to sessions started after a change.',
    keywords: ['depth', 'nesting', 'workers', 'subagents', 'thread_spawn'],
  },
  {
    id: 'agent-profiles.profiles',
    section: 'agent-profiles',
    heading: 'Profiles',
    label: 'Profiles',
    keywords: ['roster', 'models', 'agents', 'spawn', 'use for', 'instructions'],
  },
  {
    id: 'agent-profiles.notes',
    section: 'agent-profiles',
    heading: 'Choosing notes',
    label: 'Choosing notes',
    keywords: ['council', 'effort', 'advice', 'roster'],
  },
  {
    id: 'agent-profiles.restore',
    section: 'agent-profiles',
    label: 'Restore the starting roster',
    hint: 'Replace the profiles and notes with the ones the app ships with. Your edits to them are lost.',
    keywords: ['reset', 'defaults', 'roster'],
  },

  // --- App guide -----------------------------------------------------------
  {
    id: 'agent-guide.enabled',
    section: 'agent-guide',
    label: 'Append the app guide',
    hint: 'Tell agents what Agent Overflow renders and which built-in tools are on. Applies to sessions started after a change.',
    keywords: ['system prompt', 'append', 'guide', 'mcp'],
  },

  // --- Memory -------------------------------------------------------------
  {
    id: 'memory.shared',
    section: 'memory',
    label: 'Shared memory',
    hint: 'Give every conversation the memory of its project and the memory of you, which it reads when it starts and may add to. Assistants always have memory.',
    assistantsOffHint: 'Give every conversation the memory of its project and the memory of you, which it reads when it starts and may add to.',
    keywords: ['facts', 'remember', 'project memory', 'user memory'],
  },
  {
    id: 'memory.claude-own',
    section: 'memory',
    label: "Turn off Claude's own memory",
    hint: 'Where it is off, sessions this app starts send autoMemoryEnabled: false. Your Claude settings files are not changed.',
    keywords: ['auto memory', 'MEMORY.md', 'autoMemoryEnabled', 'native memory'],
  },
  {
    id: 'memory.codex-own',
    section: 'memory',
    label: "Turn off Codex's own memory",
    hint: 'Where it is off, threads this app starts neither use memories nor are mined for them. Your Codex config is not changed.',
    keywords: ['memories', 'generate_memories', 'native memory'],
  },

  // --- Projects -----------------------------------------------------------
  {
    id: 'projects.project',
    section: 'projects',
    label: 'Project',
    hint: 'Choose which project these settings apply to.',
  },
  {
    id: 'projects.worktree-setup',
    section: 'projects',
    label: 'Worktree setup',
    hint: 'Runs whenever this project creates a new worktree. Commands run from the worktree root with AO_PROJECT_ROOT and AO_WORKTREE_PATH set to the two checkouts.',
    keywords: ['copy', 'commands', 'bootstrap', 'node_modules', '.env'],
    conditional: true,
  },

  // --- Git ----------------------------------------------------------------
  {
    id: 'git.background-fetch',
    section: 'git',
    heading: 'Repository sync',
    label: 'Fetch remotes in the background',
    keywords: ['git fetch', 'ahead', 'behind', 'origin', 'remote'],
  },
  {
    id: 'git.worktree-branch-prefix',
    section: 'git',
    heading: 'Worktrees',
    label: 'Worktree branch prefix',
    hint: 'Prefix for generated worktree branches.',
    keywords: ['branch name', 'naming'],
  },

  // --- Issues -------------------------------------------------------------
  {
    id: 'tracker-connections.add',
    section: 'tracker-connections',
    label: 'Add a connection',
    keywords: ['jira', 'linear', 'tempo', 'atlassian', 'tracker', 'issues', 'tickets', 'api token', 'api key', 'key file', 'time logging', 'worklog'],
  },
  {
    id: 'tracker-boards.project',
    section: 'tracker-boards',
    label: 'Project',
    hint: 'Choose the project whose boards to list.',
  },
  {
    id: 'tracker-boards.boards',
    section: 'tracker-boards',
    label: 'Boards',
    keywords: ['jira', 'linear', 'board', 'issues', 'tickets', 'sprint', 'order', 'opens first'],
    conditional: true,
  },
  {
    id: 'tracker-statuses.project',
    section: 'tracker-statuses',
    label: 'Project',
    hint: 'Choose the project whose statuses to group.',
  },
  {
    id: 'tracker-statuses.groups',
    section: 'tracker-statuses',
    label: 'Status groups',
    keywords: ['jira', 'linear', 'status', 'statuses', 'group', 'done', 'in progress', 'backlog', 'left out', 'counts', 'totals'],
    conditional: true,
  },
  {
    id: 'tracker-fields.project',
    section: 'tracker-fields',
    label: 'Project',
    hint: 'Choose the project whose tickets to lay out.',
  },
  {
    id: 'tracker-fields.pins',
    section: 'tracker-fields',
    label: 'Fields and sections',
    keywords: ['jira', 'field', 'fields', 'section', 'sections', 'pin', 'pinned', 'ticket', 'layout', 'description'],
    conditional: true,
  },
  {
    id: 'tracker-start-work.project',
    section: 'tracker-start-work',
    label: 'Project',
    hint: 'Choose the project whose Start work to set.',
  },
  {
    id: 'tracker-start-work.defaults',
    section: 'tracker-start-work',
    label: 'Start work',
    keywords: ['jira', 'linear', 'start work', 'branch', 'worktree', 'assign', 'status', 'move', 'repository', 'defaults'],
    conditional: true,
  },
  {
    id: 'tracker-points.project',
    section: 'tracker-points',
    label: 'Project',
    hint: 'Choose the project whose counting to set.',
  },
  {
    id: 'tracker-points.estimates',
    section: 'tracker-points',
    label: 'Estimates',
    keywords: ['jira', 'points', 'story points', 'estimate', 'estimates', 'count tickets', 'pace', 'velocity', 'sprint planning', 'poker', 'planning poker', 'credit', 'review credit', 'support credit', 'forge accounts', 'github', 'gitlab', 'reviewer', 'bot'],
    conditional: true,
  },
  {
    id: 'tracker-time.project',
    section: 'tracker-time',
    label: 'Project',
    hint: 'Choose the project whose time to set.',
  },
  {
    id: 'tracker-time.logging',
    section: 'tracker-time',
    label: 'Logging',
    keywords: ['jira', 'time', 'worklog', 'timesheet', 'meetings', 'time off', 'holiday', 'leave', 'epic', 'draft'],
    conditional: true,
  },
  {
    id: 'tracker-agents.project',
    section: 'tracker-agents',
    label: 'Project',
    hint: 'Choose the project whose threads these apply to.',
  },
  {
    id: 'tracker-agents.rules',
    section: 'tracker-agents',
    label: 'What agents may do',
    keywords: ['jira', 'linear', 'agent', 'agents', 'tools', 'change tickets', 'approval', 'approve', 'several', 'read-only'],
    conditional: true,
  },

  // --- Voice --------------------------------------------------------------
  {
    id: 'voice.dictation',
    section: 'voice',
    label: 'Dictate with ChatGPT',
    keywords: ['microphone', 'mic', 'speech', 'transcribe', 'voice', 'dictation', 'codex', 'whisper'],
  },
  {
    id: 'voice.dictation-live',
    section: 'voice',
    label: 'Dictate live with an OpenAI API key',
    keywords: ['microphone', 'mic', 'speech', 'transcribe', 'voice', 'dictation', 'openai', 'api key', 'live', 'realtime', 'streaming'],
  },
  {
    id: 'voice.dictation-live-key',
    section: 'voice',
    label: 'API key file',
    keywords: ['openai', 'api key', 'credential', 'secret', 'token', 'path', 'edit', 'read aloud'],
  },
  {
    id: 'voice.dictation-live-delay',
    section: 'voice',
    label: 'Delay',
    hint: 'How long OpenAI waits for a sentence to settle before transcribing it.',
    keywords: ['latency', 'eagerness', 'dictation', 'live'],
    conditional: true,
  },
  {
    id: 'voice.dictation-live-languages',
    section: 'voice',
    label: 'Languages',
    hint: 'ISO 639 codes you speak, separated by commas; empty lets OpenAI detect.',
    keywords: ['language', 'locale', 'dictation', 'live'],
    conditional: true,
  },
  {
    id: 'voice.dictation-live-keywords',
    section: 'voice',
    label: 'Keywords',
    hint: 'Names and terms to spell as written, one per line.',
    keywords: ['vocabulary', 'spelling', 'terms', 'names', 'dictation', 'live'],
    conditional: true,
  },
  {
    id: 'voice.dictation-live-prompt',
    section: 'voice',
    label: 'Prompt',
    hint: 'Context for the transcription, such as what you dictate about.',
    keywords: ['context', 'instructions', 'dictation', 'live'],
    conditional: true,
  },
  {
    id: 'voice.read-aloud',
    section: 'voice',
    heading: 'Read aloud',
    label: 'Read replies aloud',
    keywords: ['read aloud', 'speak', 'speech', 'text to speech', 'tts', 'listen', 'voice', 'narrate'],
  },
  {
    id: 'voice.read-aloud-api',
    section: 'voice',
    heading: 'Read aloud',
    label: 'Read aloud with OpenAI voices',
    keywords: ['read aloud', 'speech', 'text to speech', 'tts', 'openai', 'api key', 'voice'],
  },
  {
    id: 'voice.read-aloud-voice',
    section: 'voice',
    heading: 'Read aloud',
    label: 'Voice',
    hint: 'This device’s voices speak here; OpenAI voices are made by the computer a reply runs on.',
    keywords: ['read aloud', 'speech', 'text to speech', 'language', 'accent', 'openai'],
  },
  {
    id: 'voice.read-aloud-rate',
    section: 'voice',
    heading: 'Read aloud',
    label: 'Speed',
    keywords: ['read aloud', 'rate', 'speech', 'faster', 'slower'],
  },
  {
    id: 'voice.read-aloud-volume',
    section: 'voice',
    heading: 'Read aloud',
    label: 'Volume',
    keywords: ['read aloud', 'speech', 'loudness', 'quiet', 'loud'],
  },

  // --- Editor -------------------------------------------------------------
  {
    id: 'editor.preferred',
    section: 'editor',
    label: 'Preferred editor',
    keywords: ['vs code', 'cursor', 'zed', 'open file', '$EDITOR'],
    conditional: true,
  },

  // --- Devices: Access & network ------------------------------------------
  {
    id: 'remote.browser-lock',
    section: 'remote',
    label: 'Require a passkey to open',
    heading: 'Security',
    keywords: ['security', 'lock', 'passkey', 'background', 'browser'],
    conditional: true,
  },
  {
    id: 'remote.device-name',
    section: 'remote',
    label: 'Device name',
    hint: 'The name this device shares with other computers and phones.',
    keywords: ['rename', 'hostname', 'identity'],
  },
  {
    id: 'systems.device-name',
    section: 'systems',
    label: 'Device name',
    hint: 'The name this device shares with other computers and phones.',
    keywords: ['rename', 'hostname', 'phone', 'identity'],
  },
  {
    id: 'remote.allow-remote-access',
    section: 'remote',
    heading: 'Networks',
    label: 'Local network (LAN)',
    hint: 'Paired devices on the same Wi-Fi or wired network. Tailscale is optional at home.',
    keywords: ['lan', 'bind', 'listen', 'phone', 'tablet', 'network'],
    conditional: true,
  },
  {
    id: 'remote.port',
    section: 'remote',
    heading: 'Advanced network',
    label: 'Port',
    hint: 'The port this backend listens on. Leave it blank to let Agent Overflow pick one and keep reusing it.',
    keywords: ['listen', 'tcp', 'firewall', 'fixed port'],
    conditional: true,
  },
  {
    id: 'remote.share-url',
    section: 'remote',
    heading: 'Advanced network',
    label: 'Share URL',
    keywords: ['link', 'token', 'qr', 'connect from another device'],
    conditional: true,
  },
  {
    id: 'remote.domain',
    section: 'remote',
    heading: 'Advanced network',
    label: 'Domain',
    hint: 'A bare hostname such as ao.example.com. No scheme, no port, no path. Leave it blank to reach this backend by address only.',
    keywords: ['hostname', 'https', 'tls', 'certificate', 'lets encrypt', 'dns'],
    conditional: true,
  },
  {
    id: 'remote.dns-hook',
    section: 'remote',
    heading: 'Advanced network',
    label: 'DNS update command',
    hint: "Publishes the record Let's Encrypt checks. Agent Overflow runs it with set or clear, the record name, and the value appended. There is no shell, so write sh -c '…' if you need one. Leave it blank if you are not using Let's Encrypt.",
    keywords: ['acme', 'dns-01', 'txt record', 'lets encrypt', 'hook', 'script'],
    conditional: true,
  },
  {
    id: 'remote.certificate-file',
    section: 'remote',
    heading: 'Advanced network',
    label: 'Certificate file',
    hint: 'Absolute path to a PEM certificate you already have. Fill this and the key to serve them instead of obtaining a certificate.',
    keywords: ['pem', 'tls', 'https', 'cert', 'fullchain'],
    conditional: true,
  },
  {
    id: 'remote.private-key-file',
    section: 'remote',
    heading: 'Advanced network',
    label: 'Private key file',
    hint: 'Absolute path to the matching PEM private key.',
    keywords: ['pem', 'tls', 'https', 'privkey'],
    conditional: true,
  },
  {
    id: 'remote.tailnet',
    section: 'remote',
    heading: 'Networks',
    label: 'Tailscale',
    hint: 'Reach this computer away from home. Use Tailscale on your phone or other device too. The first time you turn this on, you approve this machine in your browser.',
    keywords: ['tailnet', 'tailscale', 'headscale', 'vpn', 'wireguard', 'magicdns'],
    conditional: true,
  },
  {
    id: 'remote.tailnet-control-url',
    section: 'remote',
    heading: 'Advanced network',
    label: 'Coordination server',
    hint: 'Leave blank for Tailscale. Set it only if you run your own coordination server.',
    keywords: ['headscale', 'tailscale', 'control url', 'self-hosted'],
    conditional: true,
  },
  {
    id: 'remote.preview-port-add',
    section: 'remote',
    heading: 'Advanced network',
    label: 'Share a port',
    keywords: ['dev server', 'preview', 'localhost', 'vite', 'forward', 'phone'],
    conditional: true,
  },

  // --- Notifications ------------------------------------------------------
  {
    id: 'notifications.enabled',
    section: 'notifications',
    heading: 'Notifications',
    label: 'Notifications',
    hint: 'Off silences every kind on this screen, including workflow and update notices.',
    keywords: ['alerts', 'os notification', 'desktop', 'silence', 'mute', 'sound'],
  },
  {
    id: 'notifications.turn-complete',
    section: 'notifications',
    heading: 'Notifications',
    label: 'Turn complete',
    hint: 'When the agent finishes a turn and the thread is waiting on you.',
    keywords: ['finished', 'done', 'idle', 'waiting'],
    conditional: true,
  },
  {
    id: 'notifications.approval-needed',
    section: 'notifications',
    heading: 'Notifications',
    label: 'Approval needed',
    hint: 'When the agent is blocked asking permission to use a tool.',
    keywords: ['permission', 'tool', 'blocked', 'allow'],
    conditional: true,
  },
  {
    id: 'notifications.thread-attention',
    section: 'notifications',
    heading: 'Notifications',
    label: 'Thread needs attention',
    hint: 'When an agent flags its thread as needing you: a decision, something to review or a problem. Sent once, as the agent raises it. A loop or watch turn that ends cleanly reaches you only this way.',
    keywords: ['attention', 'flag', 'decision', 'review', 'problem', 'assistant', 'loop', 'watch', 'wake'],
    conditional: true,
  },
  {
    id: 'notifications.errors',
    section: 'notifications',
    heading: 'Notifications',
    label: 'Errors',
    hint: 'When a turn fails, or a provider stops while a thread is using it.',
    keywords: ['failed', 'crash', 'provider exited'],
    conditional: true,
  },
  {
    id: 'notifications.provider-signed-out',
    section: 'notifications',
    heading: 'Notifications',
    label: 'Provider signed out',
    hint: "When a provider's login is gone and nothing will run until you sign in again.",
    keywords: ['login', 'sign in', 'credentials', 'expired', 'logged out'],
    conditional: true,
  },
  {
    id: 'notifications.workflow-attention',
    section: 'notifications',
    heading: 'Notifications',
    label: 'Workflow needs attention',
    hint: 'When a workflow item is waiting on a person, or failed.',
    keywords: ['workflow', 'run', 'parked', 'gate', 'attention'],
    conditional: true,
  },
  {
    id: 'notifications.app-update',
    section: 'notifications',
    heading: 'Notifications',
    label: 'App update notices',
    hint: 'When a computer’s update finished or did not apply, or database maintenance could not finish and will retry.',
    keywords: ['update', 'upgrade', 'restart', 'version', 'database', 'maintenance', 'repair'],
    conditional: true,
  },
  {
    id: 'notifications.hidden-threads',
    section: 'notifications',
    heading: 'Notifications',
    label: 'Threads not in the sidebar',
    hint: 'Workflow threads and other threads the sidebar does not list. Off keeps them silent even when their kind is on.',
    keywords: ['hidden', 'invisible', 'workflow thread', 'ephemeral', 'sidebar', 'side chat'],
    conditional: true,
  },
  {
    id: 'notifications.quiet-when',
    section: 'notifications',
    heading: 'Quiet when',
    label: 'Quiet when',
    hint: 'Held back on this screen only. A paired phone is still woken.',
    localHint: 'Held back on this screen only.',
    keywords: ['quiet', 'focus', 'foreground', 'visible', 'pane', 'open thread', 'mute', 'while using'],
    conditional: true,
  },
  {
    id: 'notifications.sounds',
    section: 'notifications',
    heading: 'Sounds',
    label: 'Play sounds',
    hint: 'A short cue alongside the notification. It follows the toggles above, so a silenced kind stays silent.',
    keywords: ['sound', 'audio', 'chime', 'ding', 'beep', 'alert', 'mute', 'toggle', 'volume'],
    conditional: true,
  },
  {
    id: 'notifications.sound-turn-complete',
    section: 'notifications',
    heading: 'Sounds',
    label: 'Turn complete cue',
    hint: 'Plays when the agent finishes a turn.',
    keywords: ['sound', 'cue', 'finished', 'done', 'chime'],
    conditional: true,
  },
  {
    id: 'notifications.sound-input-needed',
    section: 'notifications',
    heading: 'Sounds',
    label: 'Approval needed cue',
    hint: 'Plays when the agent is blocked waiting on you, or flags a thread for you.',
    keywords: ['sound', 'cue', 'permission', 'approval', 'input', 'blocked', 'attention', 'flag', 'review', 'decision'],
    conditional: true,
  },
  {
    id: 'notifications.sound-attention',
    section: 'notifications',
    heading: 'Sounds',
    label: 'Attention cue',
    hint: 'Plays for errors, a signed-out provider, a workflow that needs you, and update notices.',
    keywords: ['sound', 'cue', 'error', 'failed', 'workflow', 'update', 'signed out'],
    conditional: true,
  },
  {
    id: 'notifications.custom-sounds',
    section: 'notifications',
    heading: 'Custom sounds',
    label: 'Custom sounds',
    hint: 'Your own cues, kept on this computer and offered to every screen attached to it.',
    keywords: ['custom', 'upload', 'import', 'wav', 'mp3', 'own sound', 'add', 'library', 'ringtone'],
    conditional: true,
  },
  {
    id: 'notifications.phone-push',
    section: 'notifications',
    heading: 'Phone push',
    label: 'Phone push',
    hint: 'Wakes a paired phone that is not connected. The message says what happened and which computer, never the thread.',
    keywords: ['fcm', 'firebase', 'mobile', 'android', 'wake'],
    conditional: true,
    remote: true,
  },
  {
    id: 'notifications.phone-push-credential',
    section: 'notifications',
    heading: 'Phone push',
    label: 'Firebase service account key',
    hint: 'Use a service-account JSON key from the Firebase project built into your Android APK. Other projects will not work. Saved only on this computer.',
    keywords: ['fcm', 'firebase', 'service account', 'json', 'credential'],
    conditional: true,
    remote: true,
  },

  // --- Observability ------------------------------------------------------
  {
    id: 'observability.tracing',
    section: 'observability',
    heading: 'OpenTelemetry OTLP',
    label: 'Enable tracing',
    hint: 'Turn on OTLP trace + metric export.',
    keywords: ['otel', 'jaeger', 'honeycomb', 'tempo', 'spans', 'metrics'],
  },
  {
    id: 'observability.otlp-endpoint',
    section: 'observability',
    heading: 'OpenTelemetry OTLP',
    label: 'OTLP endpoint',
    hint: 'gRPC host:port. Leave blank to use the OTel default (localhost:4317). Only used when tracing is enabled.',
    keywords: ['collector', 'grpc'],
  },
  {
    id: 'observability.event-log',
    section: 'observability',
    heading: 'Per-thread event recorder',
    label: 'Enable event replay log',
    hint: 'Takes effect immediately — no restart needed.',
    keywords: ['replay', 'jsonl', 'record', 'reproduce', 'debug'],
  },

  // --- Storage ------------------------------------------------------------
  {
    id: 'storage.retention-days',
    section: 'storage',
    heading: 'Automatic cleanup',
    label: 'Retention (days)',
    keywords: ['delete old threads', 'cleanup', 'disk', 'prune'],
  },
  {
    id: 'storage.archived-threads',
    section: 'storage',
    heading: 'Archived threads',
    label: 'Archived threads',
    keywords: ['unarchive', 'restore', 'delete permanently'],
  },
] as const satisfies ReadonlyArray<SettingsFieldDef>;

export type StaticFieldId = (typeof STATIC_FIELDS)[number]['id'];

export type SettingsFieldId = StaticFieldId | ProviderFieldId;

/**
 * The full index, provider pages expanded. Provider entries sit under their
 * page in the same order as the static Claude/Codex extras so a search
 * listing reads top-to-bottom like the page does.
 */
export const SETTINGS_FIELDS: readonly SettingsFieldDef[] = [
  ...STATIC_FIELDS.filter((f) => !(SETTINGS_PROVIDERS as readonly string[]).includes(f.section)),
  ...SETTINGS_PROVIDERS.flatMap((provider) => {
    const multiAccount = PROVIDER_DEFINITIONS[provider].features.multiAccount;
    return [
      ...PROVIDER_FIELDS.filter(
        (f) => !('feature' in f) || PROVIDER_DEFINITIONS[provider].features[f.feature],
      ).map((f) => {
        const singleAccountBlock = f.slug === 'accounts' && !multiAccount;
        const keywords = singleAccountBlock
          ? ['accounts', ...f.keywords.filter((k) => k !== 'switch')]
          : f.keywords;
        return {
          id: providerFieldId(provider, f.slug),
          section: provider,
          heading: singleAccountBlock ? 'Account' : f.heading,
          label: singleAccountBlock ? 'Account' : f.label,
          hint: 'hint' in f ? f.hint : undefined,
          keywords: [...keywords, provider, PROVIDER_LABELS[provider]],
        };
      }),
      ...STATIC_FIELDS.filter((f) => f.section === provider),
    ];
  }),
];

/**
 * The index as this build presents it: without remote access, the remote
 * pages' fields and remote-only controls are absent and local wording
 * replaces remote wording. While no computer this window shows has
 * assistants on, no hint names them.
 */
export function settingsFields(): readonly SettingsFieldDef[] {
  const remote = remoteAccessAvailable();
  const fields = SETTINGS_FIELDS.filter(
    (f) => (!f.remote || remote) && settingsSectionAvailable(f.section),
  );
  const assistants = anyAssistantsOn();
  if (remote && assistants) return fields;
  return fields.map((f) => {
    const hint = fieldHint(f, assistants);
    return hint === f.hint ? f : { ...f, hint };
  });
}

/**
 * The hint a field renders in this build, on the page of `backend`: no
 * hint names assistants while that computer has them off.
 */
export function settingsFieldHint(id: SettingsFieldId, backend: BackendKey = HOME_BACKEND): string | undefined {
  const field = SETTINGS_FIELDS.find((f) => f.id === id);
  return field && fieldHint(field, assistantsOn(backend));
}

function fieldHint(field: SettingsFieldDef, assistants: boolean): string | undefined {
  if (!assistants && field.assistantsOffHint !== undefined) return field.assistantsOffHint;
  return !remoteAccessAvailable() && field.localHint !== undefined ? field.localHint : field.hint;
}
