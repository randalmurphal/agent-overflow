import { beforeEach, describe, expect, it } from 'vitest';
import {
  SIDEBAR_MIN_WIDTH,
  getSidebarMaxWidth,
  getSidebarMinWidth,
  getSidebarShownWidth,
  getSidebarWidth,
  isSidebarCollapsed,
  persistSidebarWidth,
  readPersistedCollapsed,
  readPersistedWidth,
  setSidebarCollapsed,
  setSidebarShownWidthLive,
  setSidebarWidth,
  setSidebarWidthLive,
  syncSidebarLayoutFromAppStorage,
  toggleSidebarCollapsed,
} from './sidebarLayout.svelte';
import { appStorageGet, appStorageSet, reinitAppStorageForTest } from './appStorage';
import { setAppShellWidth } from './layoutMetrics.svelte';
import { applySettingsSnapshot } from './settings.svelte';
import { BODY_TEXT_PX, MAX_FONT_SIZE, MIN_FONT_SIZE } from './zoom';
import { makeSettings } from '../../test/helpers/settings';

const WIDTH_KEY = 'sidebar:width';
const COLLAPSED_KEY = 'sidebar:collapsed';
const LEGACY_STORAGE_KEY = 'agent-overflow:sidebar:width';

describe('sidebar layout store', () => {
  beforeEach(() => {
    localStorage.removeItem(LEGACY_STORAGE_KEY);
  });

  it('defaults to 280 when nothing is persisted', () => {
    expect(getSidebarWidth()).toBe(280);
  });

  it('setSidebarWidth updates state and persists', () => {
    setSidebarWidth(320);
    expect(getSidebarWidth()).toBe(320);
    expect(appStorageGet(WIDTH_KEY)).toBe('320');
  });

  it('clamps below the minimum', () => {
    setSidebarWidth(10);
    expect(getSidebarWidth()).toBe(SIDEBAR_MIN_WIDTH);
  });

  it('clamps above the main-content reserve', () => {
    const max = getSidebarMaxWidth();
    setSidebarWidth(max + 500);
    expect(getSidebarWidth()).toBe(max);
  });

  it('rounds fractional input to a whole pixel', () => {
    setSidebarWidth(301.7);
    expect(getSidebarWidth()).toBe(302);
  });

  describe('live / persist split', () => {
    it('setSidebarWidthLive updates state without touching storage', () => {
      setSidebarWidthLive(340);
      expect(getSidebarWidth()).toBe(340);
      expect(appStorageGet(WIDTH_KEY)).toBeNull();
    });

    it('persistSidebarWidth flushes the current in-memory width', () => {
      setSidebarWidthLive(340);
      expect(appStorageGet(WIDTH_KEY)).toBeNull();
      persistSidebarWidth();
      expect(appStorageGet(WIDTH_KEY)).toBe('340');
    });

    it('repeated live updates do not write even while dragging', () => {
      for (let px = 201; px < 220; px++) setSidebarWidthLive(px);
      expect(appStorageGet(WIDTH_KEY)).toBeNull();
      expect(getSidebarWidth()).toBe(219);
    });
  });

  describe('readPersistedWidth', () => {
    it('returns default when no value is stored', () => {
      expect(readPersistedWidth()).toBe(280);
    });

    it('returns default when the stored value is garbage', () => {
      appStorageSet(WIDTH_KEY, 'garbage');
      expect(readPersistedWidth()).toBe(280);
    });

    it('clamps a stored value below the minimum', () => {
      appStorageSet(WIDTH_KEY, '10');
      expect(readPersistedWidth()).toBe(SIDEBAR_MIN_WIDTH);
    });

    it('round-trips a valid stored value', () => {
      appStorageSet(WIDTH_KEY, '310');
      expect(readPersistedWidth()).toBe(310);
    });

    it('adopts a legacy localStorage width when the bucket is empty', () => {
      localStorage.setItem(LEGACY_STORAGE_KEY, '310');
      expect(readPersistedWidth()).toBe(310);
      // Adoption moves the value into the bucket and drops the legacy key.
      expect(appStorageGet(WIDTH_KEY)).toBe('310');
      expect(localStorage.getItem(LEGACY_STORAGE_KEY)).toBeNull();
    });

    it('rejects a corrupt legacy value and falls back to default', () => {
      localStorage.setItem(LEGACY_STORAGE_KEY, 'garbage');
      expect(readPersistedWidth()).toBe(280);
      expect(appStorageGet(WIDTH_KEY)).toBeNull();
    });
  });

  describe('collapse / expand', () => {
    it('starts expanded', () => {
      expect(isSidebarCollapsed()).toBe(false);
    });

    it('collapsing hides the sidebar without touching the stored width', () => {
      setSidebarWidth(340);
      setSidebarCollapsed(true);
      expect(isSidebarCollapsed()).toBe(true);
      expect(getSidebarWidth()).toBe(340);
    });

    it('expanding restores the previous width, not the minimum', () => {
      setSidebarWidth(340);
      setSidebarCollapsed(true);
      setSidebarCollapsed(false);
      expect(isSidebarCollapsed()).toBe(false);
      expect(getSidebarWidth()).toBe(340);
    });

    it('survives a collapse → expand → collapse round trip', () => {
      setSidebarWidth(320);
      toggleSidebarCollapsed();
      expect(isSidebarCollapsed()).toBe(true);
      toggleSidebarCollapsed();
      expect(isSidebarCollapsed()).toBe(false);
      toggleSidebarCollapsed();
      expect(isSidebarCollapsed()).toBe(true);
      expect(getSidebarWidth()).toBe(320);
    });

    it('persists both directions', () => {
      setSidebarCollapsed(true);
      expect(appStorageGet(COLLAPSED_KEY)).toBe('1');
      setSidebarCollapsed(false);
      expect(appStorageGet(COLLAPSED_KEY)).toBe('0');
    });

    it('collapsing flushes an unpersisted drag width so expanding restores it', () => {
      // The live setter is what a drag calls; collapsing mid-drag tears
      // the resizer down before its pointerup flush ever runs.
      setSidebarWidthLive(410);
      expect(appStorageGet(WIDTH_KEY)).toBeNull();
      setSidebarCollapsed(true);
      expect(appStorageGet(WIDTH_KEY)).toBe('410');
      setSidebarCollapsed(false);
      expect(getSidebarWidth()).toBe(410);
    });

    it('re-collapsing an already-collapsed sidebar still flushes the width', () => {
      setSidebarCollapsed(true);
      setSidebarWidthLive(360);
      setSidebarCollapsed(true);
      expect(appStorageGet(WIDTH_KEY)).toBe('360');
    });

    it('expanding in a shrunk window clamps displayed width without overwriting preferred width', () => {
      setAppShellWidth(1600);
      setSidebarWidth(600);
      expect(getSidebarWidth()).toBe(600);
      setSidebarCollapsed(true);
      setAppShellWidth(900);
      setSidebarCollapsed(false);
      expect(getSidebarShownWidth()).toBe(getSidebarMaxWidth());
      expect(getSidebarWidth()).toBe(600);
      expect(appStorageGet(WIDTH_KEY)).toBe('600');
      setAppShellWidth(1600);
      expect(getSidebarShownWidth()).toBe(600);
    });

    it('expanding leaves a still-valid width alone', () => {
      setAppShellWidth(1600);
      setSidebarWidth(400);
      setSidebarCollapsed(true);
      setSidebarCollapsed(false);
      expect(getSidebarWidth()).toBe(400);
    });
  });

  describe('readPersistedCollapsed', () => {
    it('defaults to expanded when nothing is stored', () => {
      expect(readPersistedCollapsed()).toBe(false);
    });

    it('reads the collapsed marker', () => {
      appStorageSet(COLLAPSED_KEY, '1');
      expect(readPersistedCollapsed()).toBe(true);
    });

    it('treats any other stored value as expanded', () => {
      appStorageSet(COLLAPSED_KEY, 'garbage');
      expect(readPersistedCollapsed()).toBe(false);
    });
  });

  describe('syncSidebarLayoutFromAppStorage', () => {
    it('adopts the durable collapsed flag', () => {
      appStorageSet(COLLAPSED_KEY, '1');
      syncSidebarLayoutFromAppStorage();
      expect(isSidebarCollapsed()).toBe(true);
    });

    it('adopts a durable expanded flag over a collapsed in-memory state', () => {
      setSidebarCollapsed(true);
      appStorageSet(COLLAPSED_KEY, '0');
      syncSidebarLayoutFromAppStorage();
      expect(isSidebarCollapsed()).toBe(false);
    });

    it('still adopts the durable width', () => {
      appStorageSet(WIDTH_KEY, '312');
      syncSidebarLayoutFromAppStorage();
      expect(getSidebarWidth()).toBe(312);
    });

    it('leaves state alone when the bucket holds neither key', () => {
      setSidebarWidth(330);
      localStorage.clear();
      reinitAppStorageForTest();
      syncSidebarLayoutFromAppStorage();
      expect(getSidebarWidth()).toBe(330);
      expect(isSidebarCollapsed()).toBe(false);
    });

    it('preserves a wide stored width when reading or hydrating in a narrow window or before zoom loads', () => {
      setAppShellWidth(900);
      appStorageSet(WIDTH_KEY, '600');
      expect(readPersistedWidth()).toBe(600);
      syncSidebarLayoutFromAppStorage();
      expect(getSidebarWidth()).toBe(600);
      expect(getSidebarShownWidth()).toBe(340);
      setAppShellWidth(1600);
      expect(getSidebarShownWidth()).toBe(600);
    });
  });

  describe('shown width and zoom scaling', () => {
    it('clamps displayed width non-destructively when the window shrinks and never drops below the minimum', () => {
      setAppShellWidth(1600);
      setSidebarWidth(600);
      setAppShellWidth(1000);
      expect(getSidebarShownWidth()).toBe(440);
      expect(getSidebarWidth()).toBe(600);
      setAppShellWidth(600);
      expect(getSidebarShownWidth()).toBe(SIDEBAR_MIN_WIDTH);
      setAppShellWidth(1600);
      expect(getSidebarShownWidth()).toBe(600);
    });

    it('scales displayed width with zoom without altering stored preference', () => {
      setAppShellWidth(1920);
      setSidebarWidth(280);

      applySettingsSnapshot(makeSettings({ fontSize: 20 }));
      expect(getSidebarShownWidth()).toBe(Math.round((280 * 20) / BODY_TEXT_PX));
      expect(getSidebarWidth()).toBe(280);

      applySettingsSnapshot(makeSettings({ fontSize: MAX_FONT_SIZE }));
      expect(getSidebarShownWidth()).toBe(Math.round((280 * MAX_FONT_SIZE) / BODY_TEXT_PX));
      expect(getSidebarWidth()).toBe(280);

      applySettingsSnapshot(makeSettings({ fontSize: MIN_FONT_SIZE }));
      expect(getSidebarShownWidth()).toBe(SIDEBAR_MIN_WIDTH);
      expect(getSidebarWidth()).toBe(280);
    });

    it('maps on-screen drags at zoom to 100%-zoom stored width and respects zoomed floor', () => {
      setAppShellWidth(1920);
      applySettingsSnapshot(makeSettings({ fontSize: 20 }));
      setSidebarShownWidthLive(400);
      expect(getSidebarWidth()).toBe(260);
      expect(getSidebarShownWidth()).toBe(400);

      // Dragging below the zoomed floor clamps to the 12.5rem scaled floor.
      const scaledMin = getSidebarMinWidth();
      expect(scaledMin).toBe(Math.round((SIDEBAR_MIN_WIDTH * 20) / BODY_TEXT_PX));
      setSidebarShownWidthLive(SIDEBAR_MIN_WIDTH);
      expect(getSidebarShownWidth()).toBe(scaledMin);
      expect(getSidebarWidth()).toBe(SIDEBAR_MIN_WIDTH);
    });

    it('does not overwrite stored preference when a drag hits a narrow-window clamp', () => {
      setAppShellWidth(1920);
      setSidebarWidth(280);
      applySettingsSnapshot(makeSettings({ fontSize: MAX_FONT_SIZE }));
      setAppShellWidth(800);
      expect(getSidebarShownWidth()).toBe(240);
      setSidebarShownWidthLive(240);
      expect(getSidebarWidth()).toBe(280);
    });
  });
});
