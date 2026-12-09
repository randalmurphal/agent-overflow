import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  SETTINGS_GROUPS,
  settingsBreadcrumb,
  settingsSectionAvailable,
  settingsSectionGroups,
  settingsPageComputer,
  settingsUsesComputer,
} from './settingsSections';
import { HOME_BACKEND } from '../transport/backendKey';
import { ACCESS_SETTINGS_PATH } from '../transport/accessSettingsPath';
afterEach(() => vi.unstubAllGlobals());

describe('settingsUsesComputer', () => {
  // Each computer has its own Assistants switch: the page follows the
  // computer picked at the top of Settings.
  it('gives the Experimental page the computer picker', () => {
    expect(settingsUsesComputer('experimental')).toBe(true);
  });
});

describe('settingsBreadcrumb', () => {
  it('names a page by its group and label', () => {
    expect(settingsBreadcrumb('remote')).toBe('Settings → Devices → Access & network');
    expect(settingsBreadcrumb('systems')).toBe('Settings → Devices → Computers');
  });

  // Transport cannot import this registry, so its refusals carry the path
  // as a string. A renamed page or group fails here instead of leaving a
  // stale path in every refusal.
  it('is the path transport refusals name', () => {
    expect(ACCESS_SETTINGS_PATH).toBe(settingsBreadcrumb('remote'));
  });
});

describe('settings groups', () => {
  it('places Devices right after App', () => {
    expect(SETTINGS_GROUPS.indexOf('Devices')).toBe(SETTINGS_GROUPS.indexOf('App') + 1);
    expect(settingsSectionGroups().find((g) => g.label === 'Devices')?.sections.map((s) => s.id)).toEqual(['systems', 'remote']);
  });

  // A phone has no keyboard chords to rebind and no editor to open a file in.
  it('hides the desktop-only pages in the phone app', () => {
    expect(settingsSectionAvailable('keybindings')).toBe(true);
    expect(settingsSectionAvailable('editor')).toBe(true);
    vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
    expect(settingsSectionAvailable('keybindings')).toBe(false);
    expect(settingsSectionAvailable('editor')).toBe(false);
    expect(settingsSectionGroups().flatMap((g) => g.sections.map((s) => s.id))).not.toContain('keybindings');
  });
});

describe('settingsPageComputer', () => {
  const desktop = { nativeShell: false, homeAttached: true };
  it('edits this computer on Access & network from the rail on a desktop', () => {
    expect(settingsPageComputer('remote', 'laptop', null, desktop)).toBe(HOME_BACKEND);
  });
  it('keeps the computer a deep link or the picker chose', () => {
    expect(settingsPageComputer('remote', 'laptop', 'laptop', desktop)).toBe('laptop');
  });
  it('keeps the selected computer in the phone app, which has none of its own', () => {
    expect(settingsPageComputer('remote', 'laptop', null, { nativeShell: true, homeAttached: true })).toBe('laptop');
  });
  it('keeps the selected computer when this window has no HOME attached', () => {
    expect(settingsPageComputer('remote', 'laptop', null, { nativeShell: false, homeAttached: false })).toBe('laptop');
  });
  it('leaves every other page on the selected computer', () => {
    expect(settingsPageComputer('git', 'laptop', null, desktop)).toBe('laptop');
  });
});
