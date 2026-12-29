import { beforeEach, describe, expect, it } from 'vitest';
import {
  SIDEBAR_MIN_WIDTH,
  closeSidebarPeek,
  getSidebarMaxWidth,
  getSidebarPeek,
  getSidebarPeekWidth,
  openSidebarPeek,
  getSidebarMinWidth,
  getSidebarShownWidth,
  getSidebarWidth,
  isSidebarNarrow,
  persistSidebarWidth,
  pruneSidebarTransientState,
  readPersistedCollapsed,
  readPersistedWidth,
  revealSidebar,
  setSidebarShownWidthLive,
  setSidebarWidth,
  setSidebarWidthLive,
  sidebarPresentation,
  syncSidebarLayoutFromAppStorage,
  toggleSidebarCollapsed,
} from './sidebarLayout.svelte';
import { setCompactLayoutForTest } from './layoutMode.svelte';
import { revealPane } from './panes.svelte';
import { setCustomMinPaneWidth, setPaneDensityMode } from './paneDensity.svelte';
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

  it.each([
    ['compact', 560],
    ['comfortable', 880],
    ['spacious', 1400],
  ] as const)('clamps so a %s pane keeps its minimum width', (density, minPane) => {
    setPaneDensityMode(density);
    setAppShellWidth(2000);
    expect(getSidebarMaxWidth()).toBe(2000 - minPane);
    setSidebarWidth(2000);
    expect(getSidebarWidth()).toBe(2000 - minPane);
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

  describe('presentation', () => {
    // Compact density: the floor (200px at 100%) beside a 560px pane.
    const NARROW_BELOW = SIDEBAR_MIN_WIDTH + 560;

    function arrange(opts: { collapsed?: boolean; narrow?: boolean; pinned?: boolean; peek?: boolean; compact?: boolean }): void {
      if (opts.collapsed) appStorageSet(COLLAPSED_KEY, '1');
      syncSidebarLayoutFromAppStorage();
      setAppShellWidth(opts.narrow || opts.pinned ? NARROW_BELOW - 1 : 1600);
      if (opts.pinned) revealSidebar();
      if (opts.peek) openSidebarPeek();
      if (opts.compact) setCompactLayoutForTest(true);
    }

    it.each([
      ['expanded in a wide window', {}, 'docked'],
      ['collapsed in a wide window', { collapsed: true }, 'rail'],
      ['expanded in a narrow window', { narrow: true }, 'rail'],
      ['collapsed in a narrow window', { collapsed: true, narrow: true }, 'rail'],
      ['pinned open in a narrow window', { pinned: true }, 'docked'],
      ['collapsed under compact', { collapsed: true, compact: true }, 'docked'],
      ['narrow under compact', { narrow: true, compact: true }, 'docked'],
      ['peeking while collapsed', { collapsed: true, peek: true }, 'peek'],
      ['peeking while narrow', { narrow: true, peek: true }, 'peek'],
      ['asked to peek while docked', { peek: true }, 'docked'],
      ['asked to peek while pinned', { pinned: true, peek: true }, 'docked'],
      ['peeking, then compact', { collapsed: true, peek: true, compact: true }, 'docked'],
    ] as const)('%s is %s', (_title, opts, expected) => {
      arrange(opts);
      expect(sidebarPresentation()).toBe(expected);
    });

    it('is never narrow before the shell is measured', () => {
      setPaneDensityMode('spacious');
      expect(isSidebarNarrow()).toBe(false);
      setAppShellWidth(SIDEBAR_MIN_WIDTH + 1400 - 1);
      expect(isSidebarNarrow()).toBe(true);
    });

    it.each([
      ['compact', 560],
      ['comfortable', 880],
      ['spacious', 1400],
    ] as const)('collapses exactly where a %s pane would start to scroll', (density, minPane) => {
      setPaneDensityMode(density);
      setAppShellWidth(SIDEBAR_MIN_WIDTH + minPane);
      expect(sidebarPresentation()).toBe('docked');
      // The sidebar squeezes to its floor first: one pane keeps its minimum.
      expect(getSidebarShownWidth()).toBe(SIDEBAR_MIN_WIDTH);
      setAppShellWidth(SIDEBAR_MIN_WIDTH + minPane - 1);
      expect(sidebarPresentation()).toBe('rail');
    });

    it('uses the custom pane width and the zoom-scaled floor', () => {
      void setCustomMinPaneWidth(400);
      setAppShellWidth(SIDEBAR_MIN_WIDTH + 400 - 1);
      expect(isSidebarNarrow()).toBe(true);
      setAppShellWidth(SIDEBAR_MIN_WIDTH + 400);
      expect(isSidebarNarrow()).toBe(false);
      applySettingsSnapshot(makeSettings({ fontSize: 20, paneDensity: 'custom', paneDensityCustomPx: 400 }));
      const floor = Math.round((SIDEBAR_MIN_WIDTH * 20) / BODY_TEXT_PX);
      setAppShellWidth(floor + 400 - 1);
      expect(isSidebarNarrow()).toBe(true);
      setAppShellWidth(floor + 400);
      expect(isSidebarNarrow()).toBe(false);
    });

    it('auto-collapse never writes the stored flag, and widening restores the sidebar', () => {
      arrange({ narrow: true });
      expect(sidebarPresentation()).toBe('rail');
      setAppShellWidth(1600);
      expect(sidebarPresentation()).toBe('docked');
      expect(appStorageGet(COLLAPSED_KEY)).toBeNull();
    });

    it('expanding while narrow pins and persists expanded; collapsing while narrow only unpins', () => {
      arrange({ collapsed: true, narrow: true });
      toggleSidebarCollapsed();
      expect(sidebarPresentation()).toBe('docked');
      expect(appStorageGet(COLLAPSED_KEY)).toBe('0');
      toggleSidebarCollapsed();
      expect(sidebarPresentation()).toBe('rail');
      expect(appStorageGet(COLLAPSED_KEY)).toBe('0');
      setAppShellWidth(1600);
      expect(sidebarPresentation()).toBe('docked');
    });

    it('collapsing while wide persists, and expanding persists back', () => {
      arrange({});
      toggleSidebarCollapsed();
      expect(sidebarPresentation()).toBe('rail');
      expect(appStorageGet(COLLAPSED_KEY)).toBe('1');
      toggleSidebarCollapsed();
      expect(sidebarPresentation()).toBe('docked');
      expect(appStorageGet(COLLAPSED_KEY)).toBe('0');
    });

    it('toggles the stored flag under compact, where a phone-width window is not narrow', () => {
      arrange({ narrow: true, compact: true });
      expect(isSidebarNarrow()).toBe(false);
      toggleSidebarCollapsed();
      expect(appStorageGet(COLLAPSED_KEY)).toBe('1');
    });

    it('a pin lasts until the window is wide again', () => {
      arrange({ pinned: true });
      pruneSidebarTransientState();
      expect(sidebarPresentation()).toBe('docked');
      setAppShellWidth(1600);
      pruneSidebarTransientState();
      setAppShellWidth(NARROW_BELOW - 1);
      expect(sidebarPresentation()).toBe('rail');
    });

    it('revealSidebar shows the rail-hidden sidebar wherever it was hidden', () => {
      for (const opts of [{ collapsed: true }, { narrow: true }]) {
        arrange(opts);
        revealSidebar();
        expect(sidebarPresentation()).toBe('docked');
        appStorageSet(COLLAPSED_KEY, '0');
      }
    });

    it('a peek never writes the stored flag and closes when the rail goes', () => {
      arrange({ narrow: true, peek: true });
      expect(sidebarPresentation()).toBe('peek');
      expect(appStorageGet(COLLAPSED_KEY)).toBeNull();
      closeSidebarPeek();
      expect(sidebarPresentation()).toBe('rail');

      openSidebarPeek();
      setAppShellWidth(1600);
      pruneSidebarTransientState();
      setAppShellWidth(NARROW_BELOW - 1);
      expect(sidebarPresentation()).toBe('rail');
    });

    it('peeks at one project, another, the assistants or everything, one at a time', () => {
      arrange({ collapsed: true });
      expect(getSidebarPeek()).toBeNull();
      const one = { kind: 'project', rowKey: 'one' } as const;
      openSidebarPeek(one);
      expect(sidebarPresentation()).toBe('peek');
      expect(getSidebarPeek()).toBe(one);
      // Asked for what it already shows, it stays the same peek.
      openSidebarPeek({ kind: 'project', rowKey: 'one' });
      expect(getSidebarPeek()).toBe(one);
      for (const target of [{ kind: 'project', rowKey: 'two' }, { kind: 'assistants' }, { kind: 'all' }] as const) {
        openSidebarPeek(target);
        expect(getSidebarPeek()).toEqual(target);
      }
      closeSidebarPeek();
      expect(getSidebarPeek()).toBeNull();
      expect(sidebarPresentation()).toBe('rail');
    });

    it('a docked sidebar takes no peek at a project', () => {
      arrange({});
      openSidebarPeek({ kind: 'project', rowKey: 'one' });
      expect(getSidebarPeek()).toBeNull();
      toggleSidebarCollapsed();
      expect(sidebarPresentation()).toBe('rail');
    });

    it.each([{ kind: 'all' }, { kind: 'project', rowKey: 'one' }] as const)('revealing a pane (opening a thread) closes the $kind peek', (target) => {
      arrange({ collapsed: true });
      openSidebarPeek(target);
      revealPane('pane-1');
      expect(sidebarPresentation()).toBe('rail');
    });

    it('expanding from a peek docks the sidebar', () => {
      arrange({ collapsed: true, peek: true });
      toggleSidebarCollapsed();
      expect(sidebarPresentation()).toBe('docked');
      expect(appStorageGet(COLLAPSED_KEY)).toBe('0');
      toggleSidebarCollapsed();
      expect(sidebarPresentation()).toBe('rail');
    });

    it('sizes the peek from the preferred width at zoom, never the narrow clamp', () => {
      setSidebarWidth(320);
      arrange({ narrow: true, peek: true });
      expect(getSidebarShownWidth()).toBe(SIDEBAR_MIN_WIDTH);
      expect(getSidebarPeekWidth()).toBe(320);
      applySettingsSnapshot(makeSettings({ fontSize: 26 }));
      expect(getSidebarPeekWidth()).toBe(640);
      setAppShellWidth(500);
      expect(getSidebarPeekWidth()).toBe(500);
    });

    it('collapsing flushes an unpersisted drag width and keeps the preferred width', () => {
      arrange({});
      // The live setter is what a drag calls; collapsing mid-drag tears
      // the resizer down before its pointerup flush ever runs.
      setSidebarWidthLive(410);
      expect(appStorageGet(WIDTH_KEY)).toBeNull();
      toggleSidebarCollapsed();
      expect(appStorageGet(WIDTH_KEY)).toBe('410');
      toggleSidebarCollapsed();
      expect(getSidebarWidth()).toBe(410);
    });

    it('expanding in a shrunk window clamps the shown width without overwriting the preferred width', () => {
      setAppShellWidth(1600);
      setSidebarWidth(600);
      toggleSidebarCollapsed();
      setAppShellWidth(900);
      toggleSidebarCollapsed();
      expect(getSidebarShownWidth()).toBe(getSidebarMaxWidth());
      expect(getSidebarWidth()).toBe(600);
      setAppShellWidth(1600);
      expect(getSidebarShownWidth()).toBe(600);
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
      expect(sidebarPresentation()).toBe('rail');
    });

    it('adopts a durable expanded flag over a collapsed in-memory state', () => {
      toggleSidebarCollapsed();
      appStorageSet(COLLAPSED_KEY, '0');
      syncSidebarLayoutFromAppStorage();
      expect(sidebarPresentation()).toBe('docked');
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
      expect(sidebarPresentation()).toBe('docked');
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
