// Single source of truth for the Settings panel's pages. SettingsView
// renders this list, `pages.ts` maps each id to its component, `fields.ts`
// anchors every searchable control to one of these ids, and
// `stores/settingsOverlay.svelte.ts` types its open target against
// SettingsSection, so a page is added in exactly one place and the nav, the
// router, the search index and the navigation type can't drift apart.
//
// Pages are clustered under a group label in the nav rail. `group` is part of
// the section shape rather than a parallel table so a new page cannot be
// added without placing it, and settingsSectionGroups / settingsSectionIds
// are both derived from that one array: visual order and keyboard-nav order
// are the same list by construction, not by convention.
//
// One topic per page. `description` is the page's one-line subtitle, rendered
// above the page by SettingsView so a page component never repeats its own
// name; a page that needs a longer explanation puts it under a section
// header inside the page.

import { getProviderDefinition, isProviderSettingsPage, type ProviderSettingsPage } from '../providers/catalog';
import { anyTrackersOn } from './trackers.svelte';
import { remoteAccessAvailable } from '../transport/buildVariant';
import { isNativeShell } from '../native/platform';
import type { ProviderID } from '../types/providers';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';

export const SETTINGS_GROUPS = ['Appearance', 'App', 'Devices', 'Agents', 'Workspace', 'Issues', 'Data'] as const;

export type SettingsGroup = (typeof SETTINGS_GROUPS)[number];

export const SETTINGS_SECTIONS = [
  {
    id: 'theme',
    label: 'Theme',
    group: 'Appearance',
    description:
      'Light or dark mode, interface colors, and code highlighting.',
  },
  {
    id: 'typography',
    label: 'Typography',
    group: 'Appearance',
    description: 'Typefaces and the base text size for the whole UI.',
  },
  {
    id: 'chat',
    label: 'Chat',
    group: 'Appearance',
    description: 'How messages, diffs, panes and activity render in a thread.',
  },
  {
    id: 'sidebar',
    label: 'Sidebar',
    group: 'Appearance',
    description: 'Provider icons, pinning new threads, number jumps, and project order.',
  },
  {
    id: 'working-indicator',
    label: 'Working indicator',
    group: 'Appearance',
    description: 'What a thread shows while a turn is running.',
  },
  {
    id: 'threads',
    label: 'Threads',
    group: 'App',
    description: 'Defaults for new threads, and which destructive actions ask first.',
  },
  {
    id: 'performance',
    label: 'Performance',
    group: 'App',
    description: 'Streaming, rendering work, and keeping the machine awake while agents run.',
  },
  {
    id: 'keybindings',
    label: 'Keybindings',
    group: 'App',
    desktop: true,
    description:
      'Click a chord to re-bind; press the desired key combination or Escape to cancel. Shortcuts use mod as ⌘ on macOS and Ctrl elsewhere.',
  },
  {
    id: 'notifications',
    label: 'Notifications',
    group: 'App',
    description:
      'Desktop alerts and phone push for turns that finish or need you, and which threads they cover.',
    localDescription: 'Desktop alerts for turns that finish or need you, and which threads they cover.',
  },
  {
    id: 'voice',
    label: 'Voice',
    group: 'App',
    description: 'Dictating messages, where a recording goes, and reading replies aloud.',
  },
  {
    id: 'updates',
    label: 'Updates',
    group: 'App',
    description:
      'Check for and install new versions of Agent Overflow. Nothing is downloaded or installed without your confirmation.',
  },
  {
    id: 'experimental',
    label: 'Experimental',
    group: 'App',
    description:
      'Early and unvetted features that are off by default. Turning one off hides and pauses it without deleting its data.',
  },
  {
    id: 'systems',
    remote: true,
    label: 'Computers',
    group: 'Devices',
    description:
      "Connect to another computer to open its projects and threads in this app, and choose where agents may run commands.",
  },
  {
    id: 'remote',
    remote: true,
    label: 'Access & network',
    group: 'Devices',
    description:
      'Which networks reach this computer, which devices may use it, and how changes are confirmed.',
  },
  {
    id: 'claude',
    label: 'Claude Code',
    group: 'Agents',
    description:
      'The Claude Code CLI: binary, accounts, models and environment, plus the context, prompt, tool and session settings applied to every Claude thread.',
  },
  {
    id: 'codex',
    label: 'Codex',
    group: 'Agents',
    description:
      'The Codex CLI: binary, accounts, models and environment, plus the context, prompt and tool settings applied to every Codex thread.',
  },
  {
    id: 'agy',
    label: 'Antigravity',
    group: 'Agents',
    description:
      'The Antigravity CLI (agy): binary, accounts, models, environment and prompt overrides applied to Antigravity threads.',
  },
  {
    id: 'commit-messages',
    label: 'Commit messages',
    group: 'Agents',
    description:
      'Which CLI writes commit messages, PR bodies and generated thread titles. Independent of the chat provider, so Claude users can still spend Codex cycles on short text.',
  },
  {
    id: 'browser',
    label: 'Browser',
    group: 'Agents',
    description: 'The built-in browser agents drive from a companion pane.',
  },
  {
    id: 'thread-tools',
    label: 'Thread tools',
    group: 'Agents',
    description: "The built-in thread tools agents use to read, start and answer this computer's other conversations.",
  },
  {
    id: 'agent-profiles',
    label: 'Agent profiles',
    group: 'Agents',
    description:
      'The agents a thread can open sub-threads with, advice on choosing among them, and how deep sub-threads may go.',
  },
  {
    id: 'agent-guide',
    label: 'App guide',
    group: 'Agents',
    description:
      "A short guide appended to each chat session's system prompt: what this app renders and which built-in tools are on. Workflow phases are left as their workflow wrote them.",
  },
  {
    id: 'memory',
    label: 'Memory',
    group: 'Agents',
    description:
      'What your providers keep across conversations: the memory this app shares between conversations, and each provider\'s own.',
  },
  {
    id: 'projects',
    label: 'Projects',
    group: 'Workspace',
    description:
      'Per-project configuration. Settings here apply to every thread and workflow run in the selected project.',
  },
  {
    id: 'git',
    label: 'Git',
    group: 'Workspace',
    description: 'Background fetching and generated worktree branches.',
  },
  {
    id: 'editor',
    label: 'Editor',
    group: 'Workspace',
    desktop: true,
    description: 'Which editor opens when you click a file path in the chat.',
  },
  {
    id: 'tracker-connections',
    requires: 'issueTrackersEnabled',
    label: 'Connections',
    group: 'Issues',
    description: 'The Jira, Tempo and Linear accounts this computer reads issues and logs time with.',
  },
  {
    id: 'tracker-boards',
    requires: 'issueTrackersEnabled',
    label: 'Boards',
    group: 'Issues',
    description: 'The boards a project lists in its Issues pane, in order, and which one opens first.',
  },
  {
    id: 'tracker-statuses',
    requires: 'issueTrackersEnabled',
    label: 'Status groups',
    group: 'Issues',
    description: 'Which group each status of a project\'s boards counts in, or whether it is left out of counts.',
  },
  {
    id: 'tracker-fields',
    requires: 'issueTrackersEnabled',
    label: 'Fields',
    group: 'Issues',
    description: 'What shows without being asked for. Everything else stays one click away on the ticket.',
  },
  {
    id: 'tracker-start-work',
    requires: 'issueTrackersEnabled',
    label: 'Starting work',
    group: 'Issues',
    description: 'What happens when you press Start work on a ticket.',
  },
  {
    id: 'tracker-points',
    requires: 'issueTrackersEnabled',
    label: 'Points and credit',
    group: 'Issues',
    description: 'How work is counted on this project\'s dashboards and in sprint planning.',
  },
  {
    id: 'tracker-time',
    requires: 'issueTrackersEnabled',
    label: 'Time',
    group: 'Issues',
    description: 'Where meetings and time off are logged, and whether your agent may log time to an epic.',
  },
  {
    id: 'tracker-agents',
    requires: 'issueTrackersEnabled',
    label: 'Agents',
    group: 'Issues',
    description: 'What a thread in this project may do to its tickets.',
  },
  {
    id: 'observability',
    label: 'Observability',
    group: 'Data',
    description: 'Tracing and event recording for diagnosing a bad turn after the fact.',
  },
  {
    id: 'storage',
    label: 'Storage',
    group: 'Data',
    description: 'Automatic cleanup and archived threads.',
  },
] as const satisfies ReadonlyArray<{
  id: string;
  label: string;
  group: SettingsGroup;
  description: string;
  /** Wording for a build without remote access, where `description` names a remote feature. */
  localDescription?: string;
  navigation?: boolean;
  /** Exists only in a build with remote access. */
  remote?: boolean;
  /** Configures a desktop: absent from the phone app (`isNativeShell`). */
  desktop?: boolean;
  /** Shown only while this experimental feature is turned on on some attached computer. */
  requires?: 'issueTrackersEnabled';
}>;

export type SettingsSection = (typeof SETTINGS_SECTIONS)[number]['id'];

export type SettingsSectionDef = (typeof SETTINGS_SECTIONS)[number];

/** The page users land on when nothing deep-links to a specific one. */
export const DEFAULT_SETTINGS_SECTION: SettingsSection = 'theme';

/**
 * Whether this window offers a page right now: gated by build variant
 * (`remote`), the phone app (`desktop`) and experimental feature flags
 * (`requires`). Unavailable pages are absent from the rail, search and deep
 * links.
 */
export function settingsSectionAvailable(id: SettingsSection): boolean {
  const def = settingsSectionDef(id);
  if ('remote' in def && def.remote && !remoteAccessAvailable()) return false;
  if ('desktop' in def && def.desktop && isNativeShell()) return false;
  if ('requires' in def && def.requires === 'issueTrackersEnabled' && !anyTrackersOn()) return false;
  return true;
}

/** The page's subtitle in this build. */
export function settingsSectionDescription(def: SettingsSectionDef): string {
  return !remoteAccessAvailable() && 'localDescription' in def ? def.localDescription : def.description;
}

/**
 * Nav-rail clusters, in render order. A group whose pages have all been
 * removed is dropped rather than rendered as a bare label with nothing under
 * it.
 */
export function settingsSectionGroups(): { label: SettingsGroup; sections: SettingsSectionDef[] }[] {
  return SETTINGS_GROUPS.map((label) => ({
    label,
    sections: SETTINGS_SECTIONS.filter((s) => s.group === label && settingsSectionAvailable(s.id)
      && !('navigation' in s && s.navigation === false)),
  })).filter((group) => group.sections.length > 0);
}

/**
 * Every page id in visual order, derived from the groups, so arrow/Home/End
 * roving focus can never disagree with what the rail renders.
 */
export function settingsSectionIds(): SettingsSection[] {
  return settingsSectionGroups().flatMap((g) => g.sections.map((s) => s.id));
}

/**
 * Where a page lives, as prose names it: `Settings → Devices → Access &
 * network`. Copy that sends someone to a page reads it here, so a renamed
 * page or group cannot leave a stale path behind. Transport messages, which
 * cannot import stores, carry the string and `settingsSections.test.ts`
 * pins it to this.
 */
export function settingsBreadcrumb(id: SettingsSection): string {
  const def = settingsSectionDef(id);
  return `Settings → ${def.group} → ${def.label}`;
}

export function settingsSectionDef(id: SettingsSection): SettingsSectionDef {
  // The ids are a closed union derived from the array, so the lookup cannot
  // miss; the fallback only satisfies the type.
  return SETTINGS_SECTIONS.find((s) => s.id === id) ?? SETTINGS_SECTIONS[0];
}

/**
 * The page that configures a provider. A dependent provider (Claude TUI) has
 * no page of its own: its enable toggle rides on its parent's page, so a
 * deep link for it lands there. Throws on a provider with no page rather
 * than guessing, so a new provider cannot silently route to the wrong one.
 */
export function providerSettingsSection(provider: ProviderID): ProviderSettingsPage {
  const root = getProviderDefinition(provider).dependsOnProvider ?? provider;
  if (isProviderSettingsPage(root)) return root;
  throw new Error(`no settings page for provider ${provider}`);
}

/** Pages that configure execution on a computer, rather than this frontend. */
export function settingsUsesComputer(section: SettingsSection): boolean {
  return ['performance', 'notifications', 'experimental', 'claude', 'codex', 'agy', 'commit-messages',
    'browser', 'thread-tools', 'agent-guide', 'memory', 'projects', 'git', 'editor', 'remote',
    'observability', 'storage', 'voice', 'tracker-connections', 'tracker-boards', 'tracker-statuses', 'tracker-fields',
    'tracker-start-work', 'tracker-points', 'tracker-time', 'tracker-agents'].includes(section);
}

/**
 * The computer a page edits. Access & network changes how a computer is
 * reached, so opened from the rail on a desktop it edits this computer even
 * while a thread on another one is selected; a deep link or the picker
 * (`chosen`) names another explicitly. The phone app has no computer of its
 * own, and a window without HOME attached has none to fall back to: both
 * keep `current`.
 */
export function settingsPageComputer(
  section: SettingsSection,
  current: BackendKey,
  chosen: BackendKey | null,
  where: { readonly nativeShell: boolean; readonly homeAttached: boolean },
): BackendKey {
  if (section !== 'remote' || chosen !== null || where.nativeShell || !where.homeAttached) return current;
  return HOME_BACKEND;
}
