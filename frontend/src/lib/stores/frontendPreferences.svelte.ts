// This frontend owns its preferences:
// - The 23 UI preferences (`CLIENT_PREFERENCE_KEYS`) are owned purely by TS,
//   stored in localStorage for instant boot and backed up as an opaque JSON
//   document on the home backend (`GetClientPreferences` / `SetClientPreferences`).
// - The 17 notification/sound device settings (`DEVICE_SETTINGS_KEYS`) are stored
//   in localStorage too and mirrored to every attached backend via SyncDeviceSettings.
// Remote settings echoes never change this screen's appearance or choices.
import {
  BACKEND_SETTINGS_DEFAULTS,
  BACKEND_SETTING_OPTIONS,
  BACKEND_SETTING_PATTERNS,
  BACKEND_SETTING_RANGES,
  DEVICE_SETTINGS_KEYS,
} from '../generated/settingsDefaults';
import {
  CLIENT_PREFERENCE_KEYS,
  isClientPreference,
  validatedClientPreferences,
} from '../utils/clientPreferencesSchema';
import type { BackendSettings, ClientPreferences, Settings } from '../types/settings';
import { GetClientPreferences, SetClientPreferences } from './bindings';
import { HOME_BACKEND } from '../transport/backendKey';
import { backendById, withBackendTarget } from '../transport/backends';
import { isPassiveConnectionFailure } from '../transport/passiveReadFailure';
import { errString } from '../utils/errors';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { readFrontendValue, writeFrontendValue, onFrontendValueChanged } from './frontendStorage';
import { createStore } from '../utils/store.svelte';

const KEY = 'preferences';
//ao:compat-expire v0.1.2
const LEGACY_HIDDEN_MODELS_KEY = 'legacyHiddenModels';
// Matches Go's settings.MaxHiddenModels (internal/settings/validate.go).
const MAX_LEGACY_HIDDEN_MODELS = 100;

export const FRONTEND_SETTINGS_KEYS = [
  ...CLIENT_PREFERENCE_KEYS,
  ...DEVICE_SETTINGS_KEYS,
] as const satisfies readonly (keyof Settings)[];

const deviceKeys = new Set<string>(DEVICE_SETTINGS_KEYS);
const allFrontendKeys = new Set<string>(FRONTEND_SETTINGS_KEYS);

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
  Object.entries(BACKEND_SETTING_PATTERNS)
    .filter((entry): entry is [string, string] => typeof entry[1] === 'string')
    .map(([key, source]) => [key, new RegExp(source)]),
);

function isDeviceSettingKey(key: string): key is (typeof DEVICE_SETTINGS_KEYS)[number] {
  return deviceKeys.has(key);
}

function validatedDeviceSettings(value: object): Partial<BackendSettings> {
  const out = Object.fromEntries(Object.entries(value).filter(([key, entry]) => {
    if (!isDeviceSettingKey(key)) return false;
    const fallback = BACKEND_SETTINGS_DEFAULTS[key];
    const options = BACKEND_SETTING_OPTIONS[key];
    if (options && (typeof entry !== 'string' || !options.includes(entry))) return false;
    const pattern = patterns.get(key);
    if (pattern && (typeof entry !== 'string' || !pattern.test(entry))) return false;
    const range = BACKEND_SETTING_RANGES[key];
    if (range && (typeof entry !== 'number' || !Number.isInteger(entry) || entry < range[0] || entry > range[1])) return false;
    if (typeof entry !== typeof fallback) return false;
    if (typeof entry === 'number') return Number.isFinite(entry) && entry > 0 && entry <= 4096;
    if (typeof entry === 'string') return entry.length <= 4096;
    return typeof entry === 'boolean';
  })) as Partial<BackendSettings>;
  // Preserve pre-collapse mutes from the 7 retired per-kind keys until the
  // user writes under the 3 category keys. Multi-kind categories are muted
  // only when EVERY legacy kind in that category was off so partial mutes
  // (e.g. app-update notices) never silently drop approvals or errors.
  //ao:compat-expire v0.1.3
  const raw = value as Record<string, unknown>;
  if (out.notifyFinished === undefined && raw.notifyTurnComplete === false) {
    out.notifyFinished = false;
  }
  if (
    out.notifyNeedsYou === undefined
    && raw.notifyApprovalNeeded === false
    && raw.notifyThreadAttention === false
    && raw.notifyWorkflowAttention === false
  ) {
    out.notifyNeedsYou = false;
  }
  if (
    out.notifyProblems === undefined
    && raw.notifyError === false
    && raw.notifyProviderSignedOut === false
    && raw.notifyAppUpdate === false
  ) {
    out.notifyProblems = false;
  }
  return out;
}

const LEGACY_NOTIFY_WIRE_KEYS = [
  'notifyTurnComplete',
  'notifyApprovalNeeded',
  'notifyThreadAttention',
  'notifyWorkflowAttention',
  'notifyError',
  'notifyProviderSignedOut',
  'notifyAppUpdate',
] as const;

/**
 * Normalizes a `GetSettings()` wire object before projection and seeding.
 *
 * Wails' generated `Settings.createFrom` initializes absent boolean fields
 * (`notifyNeedsYou`, `notifyFinished`, `notifyProblems`) to `false` when
 * talking to an older backend that only sends the 7 retired per-kind keys,
 * while preserving those 7 legacy keys via `Object.assign(this, $$source)`.
 * Translating them here keeps older hosts from projecting all categories as
 * muted while preserving intentional all-off on new hosts (which omit all 7
 * retired keys).
 */
//ao:compat-expire v0.1.3
export function normalizeLegacyWireSettings(
  wire: Partial<Settings>,
): Partial<Settings> {
  const raw = wire as Record<string, unknown>;
  const fromLegacyHost = LEGACY_NOTIFY_WIRE_KEYS.some((key) => typeof raw[key] === 'boolean');
  if (!fromLegacyHost) return wire;
  return {
    ...wire,
    notifyFinished: raw.notifyTurnComplete !== false,
    notifyNeedsYou: !(
      raw.notifyApprovalNeeded === false
      && raw.notifyThreadAttention === false
      && raw.notifyWorkflowAttention === false
    ),
    notifyProblems: !(
      raw.notifyError === false
      && raw.notifyProviderSignedOut === false
      && raw.notifyAppUpdate === false
    ),
  };
}

function read(): Partial<Settings> {
  const value = readFrontendValue(KEY);
  if (!value || typeof value !== 'object' || Array.isArray(value)) return {};
  stashLegacyHiddenModels(value);
  return validatedFrontendPreferences(value);
}

// localStorage is untyped and may come from an interrupted/older write.
// Reject malformed shapes before they reach render-time array/number readers.
export function validatedFrontendPreferences(value: object): Partial<Settings> {
  return {
    ...validatedClientPreferences(value),
    ...validatedDeviceSettings(value),
  };
}

interface PersistState {
  hydratedTarget: unknown;
  inFlightLoad: { target: unknown; token: symbol; promise: Promise<boolean> } | null;
  running: boolean;
  dirty: boolean;
  retryOnReconnect: boolean;
}

const store = createStore();
// Re-read at reset, so a test starts from the storage the reset wiped.
const preferences = store.raw<Partial<Settings>>(read);
const persistState = store.value<PersistState>(() => ({
  hydratedTarget: null,
  inFlightLoad: null,
  running: false,
  dirty: false,
  retryOnReconnect: false,
}));

export function isClientPreferencesHydrated(): boolean {
  const target = backendById(HOME_BACKEND);
  return target !== null && persistState.current.hydratedTarget === target;
}

export function isFrontendPreference(key: string): key is (typeof FRONTEND_SETTINGS_KEYS)[number] {
  return allFrontendKeys.has(key);
}

export function frontendPreferences(): Partial<Settings> {
  return preferences.current;
}

function clientPreferencesSnapshot(source: Partial<Settings> = preferences.current): Partial<ClientPreferences> {
  const out: Record<string, unknown> = {};
  for (const key of CLIENT_PREFERENCE_KEYS) {
    if (Object.hasOwn(source, key) && source[key] !== undefined) {
      out[key] = source[key];
    }
  }
  return out as Partial<ClientPreferences>;
}

function canonicalClientPreferencesJSON(prefs: Partial<ClientPreferences>): string {
  return JSON.stringify(clientPreferencesSnapshot(prefs));
}

/**
 * Queues a coalesced, non-blocking write of this screen's TS-owned UI
 * preferences to the home backend's opaque `client:preferences` blob so
 * preferences survive webview origin/port moves. Never writes before the first
 * successful hydrate on the current home backend, so an early edit on a fresh
 * origin cannot clobber the rest of the durable blob.
 */
function persistClientPreferencesToHome(): void {
  const target = backendById(HOME_BACKEND);
  const state = persistState.current;
  if (!target || state.hydratedTarget !== target) {
    state.retryOnReconnect = true;
    return;
  }
  if (target.status.status !== 'connected' && target.client.getHello?.()) {
    state.retryOnReconnect = true;
    return;
  }
  state.dirty = true;
  if (state.running) return;
  state.running = true;
  const signal = store.lifetime.signal;
  void (async () => {
    try {
      while (!signal.aborted && persistState.current === state && state.dirty) {
        state.dirty = false;
        const snapshot = clientPreferencesSnapshot();
        if (Object.keys(snapshot).length === 0) continue;
        try {
          await withBackendTarget(HOME_BACKEND, () => SetClientPreferences(JSON.stringify(snapshot)));
          state.retryOnReconnect = false;
        } catch (err) {
          state.retryOnReconnect = true;
          if (!isPassiveConnectionFailure(err)) {
            console.warn('Failed to persist client preferences to home backend:', err);
            reportFrontendDiagnostic('Failed to persist client preferences to home backend', errString(err));
          }
          return;
        }
      }
    } finally {
      state.running = false;
    }
  })();
}

/**
 * Hydrates missing TS-owned UI preferences from the home backend's durable
 * `client:preferences` blob (for moved webview origins, fresh browsers, or
 * v0.0.x -> v0.1.0 boot-migrated installs). Single-flighted per home backend.
 * After a successful read, pushes the local snapshot up whenever it differs
 * from the backend blob (including empty blobs, stale boot-migrated user keys,
 * and edits made before hydrate or while offline).
 */
export async function loadClientPreferences(): Promise<boolean> {
  const signal = store.lifetime.signal;
  const target = backendById(HOME_BACKEND);
  if (!target) return false;
  const state = persistState.current;
  if (state.inFlightLoad && state.inFlightLoad.target === target) {
    return state.inFlightLoad.promise;
  }
  if (state.hydratedTarget === target && !state.retryOnReconnect) {
    return true;
  }
  const token = Symbol('client-prefs-load');
  const promise = (async (): Promise<boolean> => {
    try {
      const raw = await withBackendTarget(HOME_BACKEND, () => GetClientPreferences());
      if (signal.aborted || persistState.current !== state || backendById(HOME_BACKEND) !== target) {
        return false;
      }
      let fromBackend: Partial<ClientPreferences> = {};
      if (typeof raw === 'string' && raw.trim() !== '') {
        try {
          fromBackend = validatedClientPreferences(JSON.parse(raw));
        } catch (err) {
          console.warn('Ignored malformed client preferences blob from home backend:', err);
          reportFrontendDiagnostic('Ignored malformed client preferences blob from home backend', errString(err));
        }
      }
      const missing: Record<string, unknown> = {};
      for (const [key, value] of Object.entries(fromBackend)) {
        if (!Object.hasOwn(preferences.current, key)) {
          missing[key] = value;
        }
      }
      if (Object.keys(missing).length > 0) {
        preferences.current = { ...missing, ...preferences.current };
        writeFrontendValue(KEY, preferences.current);
      }
      state.hydratedTarget = target;
      const localSnapshot = clientPreferencesSnapshot();
      if (
        Object.keys(localSnapshot).length > 0
        && (state.retryOnReconnect || canonicalClientPreferencesJSON(localSnapshot) !== canonicalClientPreferencesJSON(fromBackend))
      ) {
        persistClientPreferencesToHome();
      }
      return true;
    } catch (err) {
      if (signal.aborted || persistState.current !== state || backendById(HOME_BACKEND) !== target) {
        return false;
      }
      if (!isPassiveConnectionFailure(err)) {
        console.warn('Failed to load client preferences from home backend:', err);
        reportFrontendDiagnostic('Failed to load client preferences from home backend', errString(err));
      }
      return false;
    } finally {
      if (state.inFlightLoad?.token === token) {
        state.inFlightLoad = null;
      }
    }
  })();
  state.inFlightLoad = { target, token, promise };
  return promise;
}

export function seedFrontendPreferences(
  rawWireSettings: Partial<Settings>,
  options: { includeClientPreferences?: boolean } = {},
): void {
  const normalized = normalizeLegacyWireSettings(rawWireSettings);
  const allowClient = options.includeClientPreferences === true;
  const keysToCheck = allowClient ? FRONTEND_SETTINGS_KEYS : DEVICE_SETTINGS_KEYS;
  const missing = Object.fromEntries(keysToCheck
    .filter((key) => !Object.hasOwn(preferences.current, key)
      && Object.hasOwn(normalized, key)
      && normalized[key] !== undefined)
    .map((key) => [key, normalized[key]]));
  if (Object.keys(missing).length === 0) return;
  const validated = validatedFrontendPreferences(missing);
  if (Object.keys(validated).length === 0) return;
  preferences.current = { ...validated, ...preferences.current };
  writeFrontendValue(KEY, preferences.current);
  if (allowClient && Object.keys(validated).some((key) => isClientPreference(key))) {
    persistClientPreferencesToHome();
  }
}

export function updateFrontendPreferences(patch: Partial<Settings>): void {
  const local = validatedFrontendPreferences(patch);
  const localKeys = Object.keys(local);
  if (localKeys.length === 0) return;
  preferences.current = { ...preferences.current, ...local };
  writeFrontendValue(KEY, preferences.current);
  if (localKeys.some((key) => isClientPreference(key))) {
    persistClientPreferencesToHome();
  }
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
