import { describe, expect, it } from 'vitest';
import {
  CLIENT_PREFERENCE_DEFAULTS,
  CLIENT_PREFERENCE_KEYS,
  CLIENT_PREFERENCE_RANGES,
  isClientPreference,
  validatedClientPreferences,
} from './clientPreferencesSchema';
import { BACKEND_SETTINGS_DEFAULTS, DEVICE_SETTINGS_KEYS } from '../generated/settingsDefaults';
import type { BackendSettings, ClientPreferences } from '../types/settings';

// Compile-time disjointness: any overlap between BackendSettings and
// ClientPreferences becomes `never` here and fails `pnpm run check`.
type _AssertDisjointKeys = Extract<keyof BackendSettings, keyof ClientPreferences> extends never ? true : never;
const _assertDisjoint: _AssertDisjointKeys = true;

describe('clientPreferencesSchema', () => {
  it('stays strictly disjoint from Go BackendSettings and DEVICE_SETTINGS_KEYS', () => {
    expect(_assertDisjoint).toBe(true);

    const backendKeys = new Set(Object.keys(BACKEND_SETTINGS_DEFAULTS));
    const deviceKeys = new Set<string>(DEVICE_SETTINGS_KEYS);
    const clientKeys = new Set<string>(CLIENT_PREFERENCE_KEYS);

    expect(clientKeys.size).toBe(Object.keys(CLIENT_PREFERENCE_DEFAULTS).length);
    for (const key of clientKeys) {
      expect(backendKeys.has(key), `ClientPreference key "${key}" must not exist on Go BackendSettings`).toBe(false);
      expect(deviceKeys.has(key), `ClientPreference key "${key}" must not exist in DEVICE_SETTINGS_KEYS`).toBe(false);
      expect(isClientPreference(key)).toBe(true);
    }
    for (const key of deviceKeys) {
      expect(backendKeys.has(key), `DEVICE_SETTINGS_KEYS entry "${key}" must exist on Go BackendSettings`).toBe(true);
      expect(isClientPreference(key)).toBe(false);
    }
  });

  it('validates ranges and enum options and drops invalid or unknown keys', () => {
    const valid = validatedClientPreferences({
      fontSize: 16,
      sansFont: 'hack-nerd',
      monoFont: 'system',
      paneDensity: 'compact',
      chatWidth: 'custom',
      chatWidthCustomPx: 1500,
      timestampFormat: '24-hour',
      usagePeriod: 'week',
      activityRunLiveDefault: 'collapsed',
      activityRunWindowRows: 55,
      defaultThreadEnvMode: 'worktree',
      projectSortMode: 'manual',
      streamingEnabled: false,
      diffWordWrap: true,
      collapseDiffPreviews: false,
      lowPowerMode: true,
      confirmArchive: false,
      confirmDelete: false,
      autoPinNewThreads: false,
      spinnerAnimationsEnabled: true,
      spinnerBuiltinVerbsDisabled: true,
    });
    expect(valid).toEqual({
      fontSize: 16,
      sansFont: 'hack-nerd',
      monoFont: 'system',
      paneDensity: 'compact',
      chatWidth: 'custom',
      chatWidthCustomPx: 1500,
      timestampFormat: '24-hour',
      usagePeriod: 'week',
      activityRunLiveDefault: 'collapsed',
      activityRunWindowRows: 55,
      defaultThreadEnvMode: 'worktree',
      projectSortMode: 'manual',
      streamingEnabled: false,
      diffWordWrap: true,
      collapseDiffPreviews: false,
      lowPowerMode: true,
      confirmArchive: false,
      confirmDelete: false,
      autoPinNewThreads: false,
      spinnerAnimationsEnabled: true,
      spinnerBuiltinVerbsDisabled: true,
    });

    const [minFontSize] = CLIENT_PREFERENCE_RANGES.fontSize!;
    const [, maxRunRows] = CLIENT_PREFERENCE_RANGES.activityRunWindowRows!;
    const invalid = validatedClientPreferences({
      fontSize: minFontSize - 1,
      activityRunWindowRows: maxRunRows + 1,
      sansFont: 'comicsans',
      monoFont: 'wingdings',
      paneDensity: 'wide',
      chatWidth: 'huge',
      chatWidthCustomPx: CLIENT_PREFERENCE_RANGES.chatWidthCustomPx![1] + 1,
      timestampFormat: 'iso8601',
      usagePeriod: '30d',
      activityRunLiveDefault: 'windowed',
      defaultThreadEnvMode: 'remote',
      projectSortMode: 'bogus',
      streamingEnabled: 'yes',
      unknownFutureKey: true,
      recentWorkspaces: ['/tmp/a'],
      notificationsEnabled: false,
    });
    expect(invalid).toEqual({});
  });

  it('normalizes working indicator animation and verb lists', () => {
    const result = validatedClientPreferences({
      spinnerDisabledAnimations: ['  pulse ', 'pulse', '', 'orbit', 'not_valid!!', 'BadUpper'],
      spinnerCustomVerbs: ['  Thinking ', 'Thinking', 'a\nb', 'Working'],
      spinnerVerbsEnabled: false,
      spinnerCompactionAnimation: '  orbit  ',
    });
    expect(result).toEqual({
      spinnerDisabledAnimations: ['pulse', 'orbit'],
      spinnerCustomVerbs: ['Thinking', 'Working'],
      spinnerVerbsEnabled: false,
      spinnerCompactionAnimation: 'orbit',
    });
  });
});
