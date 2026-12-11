import { SETTINGS_DEFAULTS } from '../../lib/stores/settingsDefaults';
import type { Settings } from '../../lib/types/settings';

/**
 * A full Settings object holding the SHIPPED defaults (backend defaults
 * generated from internal/settings.DefaultSettings + TS client preference
 * defaults). A test that wants a non-default value says so in `overrides`.
 *
 * No `theme` field: the light/dark mode moved out of settings into
 * `stores/appearance.svelte.ts` (docs/architecture/theme-system.md §6.2).
 */
export function makeSettings(overrides: Partial<Settings> = {}): Settings {
  return {
    ...SETTINGS_DEFAULTS,
    // Deep-copied: a test that pushes onto one of these lists must not
    // mutate the shared generated object for every case after it.
    network: { ...SETTINGS_DEFAULTS.network },
    retention: { ...SETTINGS_DEFAULTS.retention },
    claudeHiddenModels: [...SETTINGS_DEFAULTS.claudeHiddenModels],
    codexHiddenModels: [...SETTINGS_DEFAULTS.codexHiddenModels],
    agyHiddenModels: [...SETTINGS_DEFAULTS.agyHiddenModels],
    claudeCustomEnv: [...SETTINGS_DEFAULTS.claudeCustomEnv],
    codexCustomEnv: [...SETTINGS_DEFAULTS.codexCustomEnv],
    agyCustomEnv: [...SETTINGS_DEFAULTS.agyCustomEnv],
    spinnerCustomVerbs: [...SETTINGS_DEFAULTS.spinnerCustomVerbs],
    spinnerDisabledAnimations: [...SETTINGS_DEFAULTS.spinnerDisabledAnimations],
    // A computer's roster is its own settings answer; none is assumed.
    agentProfiles: [],
    agentNotes: [],
    ...overrides,
  };
}
