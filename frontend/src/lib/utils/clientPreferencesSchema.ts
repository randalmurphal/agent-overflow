// Single TypeScript authority for purely frontend UI preferences.
//
// None of these keys live on Go's settings.Settings struct; Go stores them
// only as an opaque, size-bounded JSON document per screen via
// GetClientPreferences / SetClientPreferences so adding or evolving a purely
// UI preference requires zero Go or wire schema changes.
import type { ClientPreferences } from '../types/settings';
import {
  ACTIVITY_RUN_WINDOW_ROWS_DEFAULT,
  ACTIVITY_RUN_WINDOW_ROWS_MAX,
  ACTIVITY_RUN_WINDOW_ROWS_MIN,
} from './activityRunWindow';
import {
  CUSTOM_MIN_PANE_WIDTH_MAX_PX,
  CUSTOM_MIN_PANE_WIDTH_MIN_PX,
  DEFAULT_CUSTOM_MIN_PANE_WIDTH_PX,
} from './paneWidths';
import {
  CHAT_WIDTH_CUSTOM_MAX_PX,
  CHAT_WIDTH_CUSTOM_MIN_PX,
  DEFAULT_CHAT_WIDTH_CUSTOM_PX,
} from './chatWidth';

export const MIN_FONT_SIZE = 8;
export const MAX_FONT_SIZE = 26;

export const MAX_WORKING_CUSTOM_LABELS = 500;
export const MAX_WORKING_LABEL_RUNES = 80;
export const MAX_WORKING_DISABLED_ANIMATIONS = 256;
export const WORKING_COMPACTION_ANIMATION_NONE = 'none';
const WORKING_ANIMATION_ID_PATTERN = /^[a-z0-9][a-z0-9-]{0,63}$/;

export const CLIENT_PREFERENCE_DEFAULTS = {
  timestampFormat: 'locale',
  sansFont: 'geist',
  monoFont: 'geist',
  fontSize: 13,
  diffWordWrap: true,
  collapseDiffPreviews: true,
  composerMeterStyle: 'rings',
  composerMeterLabel: 'window',
  composerMeterContextIcon: false,
  composerShowMeter5h: true,
  composerShowMeter7d: true,
  composerShowMeterContext: true,
  composerShowUsageTokens: true,
  composerShowUsageCost: true,
  composerShowTodos: true,
  composerShowAgents: true,
  composerShowJobs: true,
  streamingEnabled: true,
  lowPowerMode: false,
  paneDensity: 'compact',
  paneDensityCustomPx: DEFAULT_CUSTOM_MIN_PANE_WIDTH_PX,
  chatWidth: 'standard',
  chatWidthCustomPx: DEFAULT_CHAT_WIDTH_CUSTOM_PX,
  activityRunLiveDefault: 'expanded',
  activityRunWindowRows: ACTIVITY_RUN_WINDOW_ROWS_DEFAULT,
  usagePeriod: 'month',
  spinnerVerbsEnabled: true,
  spinnerAnimationsEnabled: false,
  spinnerCustomVerbs: [],
  spinnerBuiltinVerbsDisabled: false,
  spinnerDisabledAnimations: [],
  spinnerCompactionAnimation: '',
  confirmArchive: true,
  confirmDelete: true,
  autoPinNewThreads: true,
  defaultThreadEnvMode: 'local',
  projectHeader: 'name',
  projectSortMode: 'lastActivity',
} satisfies ClientPreferences;

export const CLIENT_PREFERENCE_KEYS = [
  'activityRunLiveDefault',
  'activityRunWindowRows',
  'autoPinNewThreads',
  'chatWidth',
  'chatWidthCustomPx',
  'collapseDiffPreviews',
  'composerMeterContextIcon',
  'composerMeterLabel',
  'composerMeterStyle',
  'composerShowAgents',
  'composerShowJobs',
  'composerShowMeter5h',
  'composerShowMeter7d',
  'composerShowMeterContext',
  'composerShowTodos',
  'composerShowUsageCost',
  'composerShowUsageTokens',
  'confirmArchive',
  'confirmDelete',
  'defaultThreadEnvMode',
  'diffWordWrap',
  'fontSize',
  'lowPowerMode',
  'monoFont',
  'paneDensity',
  'paneDensityCustomPx',
  'projectHeader',
  'projectSortMode',
  'sansFont',
  'spinnerAnimationsEnabled',
  'spinnerBuiltinVerbsDisabled',
  'spinnerCompactionAnimation',
  'spinnerCustomVerbs',
  'spinnerDisabledAnimations',
  'spinnerVerbsEnabled',
  'streamingEnabled',
  'timestampFormat',
  'usagePeriod',
] as const satisfies readonly (keyof ClientPreferences)[];

const clientPreferenceKeySet = new Set<string>(CLIENT_PREFERENCE_KEYS);

export function isClientPreference(key: string): key is (typeof CLIENT_PREFERENCE_KEYS)[number] {
  return clientPreferenceKeySet.has(key);
}

export const CLIENT_PREFERENCE_OPTIONS: Partial<Record<keyof ClientPreferences, readonly string[]>> = {
  timestampFormat: ['12-hour', '24-hour', 'locale'],
  sansFont: ['geist', 'hack-nerd', 'system'],
  monoFont: ['geist', 'hack-nerd', 'system'],
  defaultThreadEnvMode: ['local', 'worktree'],
  paneDensity: ['comfortable', 'compact', 'spacious', 'custom'],
  chatWidth: ['narrow', 'standard', 'wide', 'full', 'custom'],
  composerMeterStyle: ['rings', 'bars'],
  composerMeterLabel: ['window', 'percent', 'icon-percent'],
  activityRunLiveDefault: ['collapsed', 'expanded'],
  projectHeader: ['name', 'icon'],
  projectSortMode: ['createdAt', 'lastActivity', 'manual'],
  usagePeriod: ['all', 'day', 'month', 'week'],
};

export const CLIENT_PREFERENCE_RANGES: Partial<Record<keyof ClientPreferences, readonly [number, number]>> = {
  fontSize: [MIN_FONT_SIZE, MAX_FONT_SIZE],
  activityRunWindowRows: [ACTIVITY_RUN_WINDOW_ROWS_MIN, ACTIVITY_RUN_WINDOW_ROWS_MAX],
  chatWidthCustomPx: [CHAT_WIDTH_CUSTOM_MIN_PX, CHAT_WIDTH_CUSTOM_MAX_PX],
  paneDensityCustomPx: [CUSTOM_MIN_PANE_WIDTH_MIN_PX, CUSTOM_MIN_PANE_WIDTH_MAX_PX],
};

function hasControlChar(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code < 0x20 || (code >= 0x7f && code <= 0x9f)) return true;
  }
  return false;
}

function sanitizeCustomVerbs(entry: unknown): string[] | null {
  if (!Array.isArray(entry)) return null;
  const seen = new Set<string>();
  const out: string[] = [];
  for (const item of entry) {
    if (typeof item !== 'string') return null;
    const trimmed = item.trim();
    if (!trimmed) continue;
    if ([...trimmed].length > MAX_WORKING_LABEL_RUNES || hasControlChar(trimmed)) continue;
    if (seen.has(trimmed)) continue;
    seen.add(trimmed);
    out.push(trimmed);
    if (out.length >= MAX_WORKING_CUSTOM_LABELS) break;
  }
  return out;
}

function sanitizeDisabledAnimations(entry: unknown): string[] | null {
  if (!Array.isArray(entry)) return null;
  const seen = new Set<string>();
  const out: string[] = [];
  for (const item of entry) {
    if (typeof item !== 'string') return null;
    const trimmed = item.trim();
    if (!WORKING_ANIMATION_ID_PATTERN.test(trimmed)) continue;
    if (seen.has(trimmed)) continue;
    seen.add(trimmed);
    out.push(trimmed);
    if (out.length >= MAX_WORKING_DISABLED_ANIMATIONS) break;
  }
  return out;
}

function isValidCompactionAnimation(entry: unknown): entry is string {
  if (typeof entry !== 'string') return false;
  const trimmed = entry.trim();
  return trimmed === ''
    || trimmed === WORKING_COMPACTION_ANIMATION_NONE
    || WORKING_ANIMATION_ID_PATTERN.test(trimmed);
}

/**
 * Validates untyped storage or backend-blob values against the TS-owned
 * ClientPreferences schema, rejecting malformed shapes before they reach
 * render-time readers.
 */
export function validatedClientPreferences(value: unknown): Partial<ClientPreferences> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return {};
  const out: Record<string, unknown> = {};
  for (const [key, entry] of Object.entries(value)) {
    if (!isClientPreference(key)) continue;
    if (key === 'spinnerCustomVerbs') {
      const sanitized = sanitizeCustomVerbs(entry);
      if (sanitized !== null) out[key] = sanitized;
      continue;
    }
    if (key === 'spinnerDisabledAnimations') {
      const sanitized = sanitizeDisabledAnimations(entry);
      if (sanitized !== null) out[key] = sanitized;
      continue;
    }
    if (key === 'spinnerCompactionAnimation') {
      if (isValidCompactionAnimation(entry)) out[key] = entry.trim();
      continue;
    }
    const fallback = CLIENT_PREFERENCE_DEFAULTS[key];
    const options = CLIENT_PREFERENCE_OPTIONS[key];
    if (options) {
      if (typeof entry === 'string' && options.includes(entry)) out[key] = entry;
      continue;
    }
    const range = CLIENT_PREFERENCE_RANGES[key];
    if (range) {
      if (typeof entry === 'number' && Number.isInteger(entry) && entry >= range[0] && entry <= range[1]) {
        out[key] = entry;
      }
      continue;
    }
    if (typeof entry !== typeof fallback) continue;
    if (typeof entry === 'boolean') {
      out[key] = entry;
    } else if (typeof entry === 'string' && entry.length <= 4096) {
      out[key] = entry;
    } else if (typeof entry === 'number' && Number.isFinite(entry) && entry > 0 && entry <= 4096) {
      out[key] = entry;
    }
  }
  return out as Partial<ClientPreferences>;
}
