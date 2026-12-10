// This frontend owns its preferences; hosts supply only the one-time migration
// seed. Remote settings echoes never change this screen's appearance or choices.
import { FRONTEND_SETTINGS_KEYS, SETTINGS_DEFAULTS, FRONTEND_SETTING_OPTIONS, FRONTEND_SETTING_PATTERNS, FRONTEND_SETTING_RANGES } from '../generated/settingsDefaults';
import type { Settings } from '../types/settings';
import { readFrontendValue, writeFrontendValue, onFrontendValueChanged } from './frontendStorage';
import { createStore } from '../utils/store.svelte';

const KEY = 'preferences';
//ao:compat-expire v0.1.2
const LEGACY_HIDDEN_MODELS_KEY = 'legacyHiddenModels';
// Matches Go's settings.MaxHiddenModels (internal/settings/validate.go).
const MAX_LEGACY_HIDDEN_MODELS = 100;
const keys = new Set<string>(FRONTEND_SETTINGS_KEYS);

export const LEGACY_HIDDEN_MODELS_KEYS = [
  'claudeHiddenModels',
  'codexHiddenModels',
  'agyHiddenModels',
] as const;

export type LegacyHiddenModelsKey = (typeof LEGACY_HIDDEN_MODELS_KEYS)[number];

function parseLegacyHiddenModels(raw: unknown): Partial<Pick<Settings, LegacyHiddenModelsKey>> {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {};
  const source = raw as Record<string, unknown>;
  const out: Partial<Pick<Settings, LegacyHiddenModelsKey>> = {};
  for (const key of LEGACY_HIDDEN_MODELS_KEYS) {
    const entry = source[key];
    if (!Array.isArray(entry) || entry.length === 0) continue;
    const seen = new Set<string>();
    const cleaned: string[] = [];
    for (const item of entry) {
      if (typeof item !== 'string' || item.length > 4096) continue;
      const trimmed = item.trim();
      if (!trimmed || seen.has(trimmed)) continue;
      seen.add(trimmed);
      cleaned.push(trimmed);
      if (cleaned.length >= MAX_LEGACY_HIDDEN_MODELS) break;
    }
    if (cleaned.length > 0) out[key] = cleaned;
  }
  return out;
}

// Preserve legacy hidden-model lists into their own storage key before any
// seedFrontendPreferences or updateFrontendPreferences write strips them from
// the preferences blob.
//ao:compat-expire v0.1.2
function stashLegacyHiddenModels(raw: unknown): void {
  const extracted = parseLegacyHiddenModels(raw);
  const extractedKeys = Object.keys(extracted) as LegacyHiddenModelsKey[];
  if (extractedKeys.length === 0) return;
  const existing = parseLegacyHiddenModels(readFrontendValue(LEGACY_HIDDEN_MODELS_KEY));
  let changed = false;
  const merged: Partial<Pick<Settings, LegacyHiddenModelsKey>> = { ...existing };
  for (const key of extractedKeys) {
    if (!merged[key]) {
      merged[key] = extracted[key];
      changed = true;
    }
  }
  if (changed) writeFrontendValue(LEGACY_HIDDEN_MODELS_KEY, merged);
}

// A key whose legal values are not a closed list carries a PATTERN instead of
// an option list: a notification cue may name a sound the user added minutes
// ago, which no generated enum could hold. The source is Go's
// (settings.NotifyCuePatternSource), compiled once here rather than per
// validated entry — the key set is fixed at build time.
const patterns = new Map<string, RegExp>(
  Object.entries(FRONTEND_SETTING_PATTERNS)
    .filter((entry): entry is [string, string] => typeof entry[1] === 'string')
    .map(([key, source]) => [key, new RegExp(source)]),
);

function read(): Partial<Settings> {
  const value = readFrontendValue(KEY);
  if (!value || typeof value !== 'object' || Array.isArray(value)) return {};
  stashLegacyHiddenModels(value);
  return validatedFrontendPreferences(value);
}

// localStorage is untyped and may come from an interrupted/older write.
// Reject malformed shapes before they reach render-time array/number readers.
export function validatedFrontendPreferences(value: object): Partial<Settings> {
  return Object.fromEntries(Object.entries(value).filter(([key, entry]) => {
    if (!isFrontendPreference(key)) return false;
    const fallback = SETTINGS_DEFAULTS[key];
    const options = FRONTEND_SETTING_OPTIONS[key];
    if (options && (typeof entry !== 'string' || !options.includes(entry))) return false;
    const pattern = patterns.get(key);
    if (pattern && (typeof entry !== 'string' || !pattern.test(entry))) return false;
    const range = FRONTEND_SETTING_RANGES[key];
    if (range && (typeof entry !== 'number' || !Number.isInteger(entry) || entry < range[0] || entry > range[1])) return false;
    if (Array.isArray(fallback)) {
      return Array.isArray(entry) && entry.length <= 1024
        && entry.every((item) => typeof item === 'string' && item.length <= 4096);
    }
    if (typeof entry !== typeof fallback) return false;
    if (typeof entry === 'number') return Number.isFinite(entry) && entry > 0 && entry <= 4096;
    if (typeof entry === 'string') return entry.length <= 4096;
    return typeof entry === 'boolean';
  }));
}

const store = createStore();
// Re-read at reset, so a test starts from the storage the reset wiped.
const preferences = store.raw<Partial<Settings>>(read);

export function isFrontendPreference(key: string): key is typeof FRONTEND_SETTINGS_KEYS[number] {
  return keys.has(key);
}

export function frontendPreferences(): Partial<Settings> {
  return preferences.current;
}

export function seedFrontendPreferences(settings: Settings): void {
  const missing = Object.fromEntries(FRONTEND_SETTINGS_KEYS
    .filter((key) => !Object.hasOwn(preferences.current, key))
    .map((key) => [key, settings[key]]));
  if (Object.keys(missing).length === 0) return;
  preferences.current = { ...validatedFrontendPreferences(missing), ...preferences.current };
  writeFrontendValue(KEY, preferences.current);
}

export function updateFrontendPreferences(patch: Partial<Settings>): void {
  const local = validatedFrontendPreferences(patch);
  if (Object.keys(local).length === 0) return;
  preferences.current = { ...preferences.current, ...local };
  writeFrontendValue(KEY, preferences.current);
}

/**
 * Reads any hidden-model lists stashed from the legacy localStorage preferences
 * bucket before hidden models moved to backend TierUser settings.
 */
//ao:compat-expire v0.1.2
export function readLegacyHiddenModels(): Partial<Pick<Settings, LegacyHiddenModelsKey>> {
  stashLegacyHiddenModels(readFrontendValue(KEY));
  return parseLegacyHiddenModels(readFrontendValue(LEGACY_HIDDEN_MODELS_KEY));
}

/** Test seam: replace the preferences in memory, leaving storage as it is. */
export function __setFrontendPreferencesForTest(seed: Partial<Settings>): void {
  preferences.current = seed;
}

onFrontendValueChanged(KEY, () => { preferences.current = read(); });
