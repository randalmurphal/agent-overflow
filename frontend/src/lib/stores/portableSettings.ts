// The preferences one computer may copy to another, as this window knows
// them: the reviewed allowlist in internal/settings/portable.go, each with
// the label and value wording the setup preview shows. A key outside this
// list is never written by a copy, on any computer
// (bindings.ts#ApplyPortableSettings). portableSettings.test.ts pins the
// list to internal/settings/testdata/portable_keys.json.

import { PROVIDER_DEFINITIONS, type ProviderID } from '../providers/catalog';
import { CLAUDE_OUTPUT_STYLE_OPTIONS, CLAUDE_THINKING_DISPLAY_OPTIONS } from '../utils/claudeSessionAxes';
import { effortLabel } from '../utils/effortLabels';

const OWN_MEMORY: Record<string, string> = {
  agentOverflowMemory: 'Where Agent Overflow memory is used',
  always: 'In every conversation',
  never: 'Never',
};

const COMMIT_STYLES: Record<string, string> = {
  conventional: 'Conventional Commits',
  repo: 'Match repo history',
  custom: 'Custom instructions',
};

const SWITCH_ORDER: Record<string, string> = {
  'soonest-reset': 'Soonest weekly reset',
  'account-order': 'Card order',
};

function percent(value: unknown): string {
  return typeof value === 'number' ? `${value}%` : String(value);
}

function onOff(value: unknown): string {
  return value ? 'On' : 'Off';
}

function named(names: Record<string, string>) {
  return (value: unknown) => names[String(value)] ?? String(value);
}

function thinking(value: unknown): string {
  const axis = (value ?? {}) as { mode?: string; budgetTokens?: number; display?: string };
  const mode = axis.mode === 'budget'
    ? `Fixed budget, ${(axis.budgetTokens ?? 0).toLocaleString('en-US')} tokens`
    : 'Claude’s default';
  const display = axis.display
    ? CLAUDE_THINKING_DISPLAY_OPTIONS.find((option) => option.value === axis.display)?.label ?? axis.display
    : '';
  return display ? `${mode}, ${display.toLowerCase()} thinking` : mode;
}

interface PortableSetting {
  label: string;
  text: (value: unknown) => string;
}

export const PORTABLE_SETTINGS: Readonly<Record<string, PortableSetting>> = {
  commitMessageStyle: { label: 'Commit message style', text: named(COMMIT_STYLES) },
  textGenerationProvider: {
    label: 'Title and commit message provider',
    text: (value) => PROVIDER_DEFINITIONS[value as ProviderID]?.label ?? String(value),
  },
  textGenerationModel: {
    label: 'Title and commit message model',
    text: (value) => (value ? String(value) : 'Provider default'),
  },
  textGenerationReasoningEffort: {
    label: 'Title and commit message effort',
    text: (value) => effortLabel(String(value)),
  },
  issueKeyThreadTitles: { label: 'Issue keys in thread titles', text: onOff },
  worktreeBranchPrefix: { label: 'Worktree branch prefix', text: (value) => (value ? String(value) : 'None') },
  claudeAutoCompactStandardPercent: { label: 'Claude auto-compact, standard context', text: percent },
  claudeAutoCompactExtendedPercent: { label: 'Claude auto-compact, extended context', text: percent },
  codexAutoCompactStandardPercent: { label: 'Codex auto-compact, standard context', text: percent },
  codexAutoCompactExtendedPercent: { label: 'Codex auto-compact, extended context', text: percent },
  claudeThinking: { label: 'Claude thinking', text: thinking },
  claudeOutputStyle: {
    label: 'Claude output style',
    text: (value) => CLAUDE_OUTPUT_STYLE_OPTIONS.find((option) => option.value === (value ?? ''))?.label ?? String(value),
  },
  claudeTodoRemindersDisabled: { label: 'Claude todo reminders', text: (value) => onOff(!value) },
  agentGuideEnabled: { label: 'Agent Overflow guide in prompts', text: onOff },
  claudeOwnMemoryOff: { label: 'Turn off Claude’s own memory', text: named(OWN_MEMORY) },
  codexOwnMemoryOff: { label: 'Turn off Codex’s own memory', text: named(OWN_MEMORY) },
  accountAutoSwitchStrategy: { label: 'Account auto-switch order', text: named(SWITCH_ORDER) },
  accountAutoSwitchThreshold: { label: 'Account auto-switch 5-hour threshold', text: percent },
  accountAutoSwitchWeeklyThreshold: { label: 'Account auto-switch weekly threshold', text: percent },
};

/** Whether this window copies `key` between computers. */
export function isPortableSetting(key: string): boolean {
  return Object.hasOwn(PORTABLE_SETTINGS, key);
}

export function portableSettingLabel(key: string): string {
  return PORTABLE_SETTINGS[key]?.label ?? key;
}

/** `value` of `key` as the setup preview words it. */
export function portableSettingText(key: string, value: unknown): string {
  return PORTABLE_SETTINGS[key]?.text(value) ?? String(value);
}
