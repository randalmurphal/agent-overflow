import { describe, expect, it } from 'vitest';
import {
  activityRunDefaultCollapsed,
  activityRunDefaultHidden,
  getActivityRunDefaultMode,
  setActivityRunDefaultMode,
} from './activityRunPrefs.svelte';
import { validatedFrontendPreferences } from './frontendPreferences.svelte';
import { readFrontendValue } from './frontendStorage';
import { getSettings } from './settings.svelte';
import type { ActivityRunDefaultMode } from '../types/settings';

describe('activity run default mode', () => {
  it('defaults to collapsed, not hidden', () => {
    expect(getActivityRunDefaultMode()).toBe('collapsed');
    expect(activityRunDefaultCollapsed()).toBe(true);
    expect(activityRunDefaultHidden()).toBe(false);
  });

  it.each<[ActivityRunDefaultMode, boolean, boolean]>([
    ['expanded', false, false],
    ['collapsed', true, false],
    ['hidden', true, true],
  ])('%s reads as collapsed=%s hidden=%s', (mode, collapsed, hidden) => {
    getSettings().activityRunDefault = mode;

    expect(getActivityRunDefaultMode()).toBe(mode);
    expect(activityRunDefaultCollapsed()).toBe(collapsed);
    expect(activityRunDefaultHidden()).toBe(hidden);
  });

  it('falls back to the default for an unknown value', () => {
    (getSettings() as { activityRunDefault: string }).activityRunDefault = 'windowed';

    expect(getActivityRunDefaultMode()).toBe('collapsed');
  });

  it('persists hidden in this screen\'s stored preferences', async () => {
    getSettings().activityRunDefault = 'collapsed';
    await setActivityRunDefaultMode('hidden');

    expect(readFrontendValue('preferences')).toMatchObject({ activityRunDefault: 'hidden' });
    expect(getActivityRunDefaultMode()).toBe('hidden');
  });

  it('accepts hidden when stored preferences are read back', () => {
    expect(validatedFrontendPreferences({ activityRunDefault: 'hidden' }))
      .toEqual({ activityRunDefault: 'hidden' });
  });
});
