import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  BODY_TEXT_PX,
  MAX_FONT_SIZE,
  MIN_FONT_SIZE,
  applyFontScale,
  clampSectionZoom,
  getSectionZoom,
  installSectionZoomWheel,
  linkSidebarZoomToPanes,
  installZoomKeybindings,
  screenToSectionPx,
  sectionZoomStyle,
  setSectionZoom,
  syncSectionZoomFromAppStorage,
} from './zoom';
import { getSettings, updateSetting } from './settings.svelte';
import { appStorageGet, appStorageSet } from './appStorage';

vi.mock('./settings.svelte', () => ({
  getSettings: vi.fn(() => ({ fontSize: 13 })),
  updateSetting: vi.fn(async () => {}),
}));

function getRootFontSize(): string {
  return document.documentElement.style.getPropertyValue('font-size');
}

describe('applyFontScale', () => {
  beforeEach(() => {
    document.documentElement.style.removeProperty('font-size');
    // Reset module-level cache
    applyFontScale(999);
    document.documentElement.style.removeProperty('font-size');
  });

  it.each([
    ['larger', 16, /^19\.69\d*px$/],
    ['smaller', 10, /^12\.30\d*px$/],
  ])('sets root font-size for a %s value', (_size, fontSize, expected) => {
    applyFontScale(fontSize);
    expect(getRootFontSize()).toMatch(expected);
  });

  it('skips redundant DOM writes for the same value', () => {
    applyFontScale(16);
    const spy = vi.spyOn(document.documentElement.style, 'setProperty');
    applyFontScale(16);
    expect(spy).not.toHaveBeenCalled();
    spy.mockRestore();
  });

  it('removes the property when switching back to default', () => {
    applyFontScale(16);
    expect(getRootFontSize()).not.toBe('');
    applyFontScale(13);
    expect(getRootFontSize()).toBe('');
  });
});

describe('installZoomKeybindings', () => {
  let uninstall: (() => void) | null = null;

  beforeEach(() => {
    vi.mocked(getSettings).mockReturnValue({ fontSize: 13 } as ReturnType<typeof getSettings>);
    vi.mocked(updateSetting).mockClear();
    uninstall = installZoomKeybindings();
  });

  afterEach(() => {
    uninstall?.();
    uninstall = null;
  });

  it('ignores AltGr (Ctrl+Alt) chords so international keyboard characters are not hijacked', () => {
    for (const key of ['=', '+', '-', '0']) {
      const ev = new KeyboardEvent('keydown', { key, ctrlKey: true, altKey: true, cancelable: true });
      window.dispatchEvent(ev);
      expect(ev.defaultPrevented).toBe(false);
    }
    expect(updateSetting).not.toHaveBeenCalled();
  });

  it('adjusts and resets font size on Ctrl/Meta zoom chords without Alt', () => {
    const zoomIn = new KeyboardEvent('keydown', { key: '=', ctrlKey: true, cancelable: true });
    window.dispatchEvent(zoomIn);
    expect(zoomIn.defaultPrevented).toBe(true);
    expect(updateSetting).toHaveBeenNthCalledWith(1, 'fontSize', 14);

    vi.mocked(getSettings).mockReturnValue({ fontSize: 16 } as ReturnType<typeof getSettings>);
    const zoomOut = new KeyboardEvent('keydown', { key: '-', metaKey: true, cancelable: true });
    window.dispatchEvent(zoomOut);
    expect(zoomOut.defaultPrevented).toBe(true);
    expect(updateSetting).toHaveBeenNthCalledWith(2, 'fontSize', 15);

    const reset = new KeyboardEvent('keydown', { key: '0', ctrlKey: true, cancelable: true });
    window.dispatchEvent(reset);
    expect(reset.defaultPrevented).toBe(true);
    expect(updateSetting).toHaveBeenNthCalledWith(3, 'fontSize', BODY_TEXT_PX);
    expect(updateSetting).toHaveBeenCalledTimes(3);
  });

  it('steps down to MIN_FONT_SIZE and up to MAX_FONT_SIZE without crossing the bounds', () => {
    vi.mocked(getSettings).mockReturnValue({ fontSize: MIN_FONT_SIZE + 1 } as ReturnType<typeof getSettings>);
    window.dispatchEvent(new KeyboardEvent('keydown', { key: '-', ctrlKey: true, cancelable: true }));
    expect(updateSetting).toHaveBeenNthCalledWith(1, 'fontSize', MIN_FONT_SIZE);

    vi.mocked(getSettings).mockReturnValue({ fontSize: MIN_FONT_SIZE } as ReturnType<typeof getSettings>);
    window.dispatchEvent(new KeyboardEvent('keydown', { key: '-', ctrlKey: true, cancelable: true }));
    expect(updateSetting).toHaveBeenCalledTimes(1);

    vi.mocked(getSettings).mockReturnValue({ fontSize: MAX_FONT_SIZE - 1 } as ReturnType<typeof getSettings>);
    window.dispatchEvent(new KeyboardEvent('keydown', { key: '=', ctrlKey: true, cancelable: true }));
    expect(updateSetting).toHaveBeenNthCalledWith(2, 'fontSize', MAX_FONT_SIZE);

    vi.mocked(getSettings).mockReturnValue({ fontSize: MAX_FONT_SIZE } as ReturnType<typeof getSettings>);
    window.dispatchEvent(new KeyboardEvent('keydown', { key: '=', ctrlKey: true, cancelable: true }));
    expect(updateSetting).toHaveBeenCalledTimes(2);
  });
});

describe('section zoom', () => {
  let uninstall: (() => void) | null = null;
  let sidebar: HTMLElement;
  let main: HTMLElement;
  let outside: HTMLElement;

  function section(name: string | null): HTMLElement {
    const host = document.createElement('div');
    if (name) host.setAttribute('data-zoom-section', name);
    const child = document.createElement('span');
    host.append(child);
    document.body.append(host);
    return child;
  }

  function wheel(target: HTMLElement, init: WheelEventInit): WheelEvent {
    const ev = new WheelEvent('wheel', { bubbles: true, cancelable: true, ...init });
    // happy-dom's WheelEvent drops the modifier flags from its init.
    Object.defineProperty(ev, 'ctrlKey', { value: init.ctrlKey ?? false });
    Object.defineProperty(ev, 'altKey', { value: init.altKey ?? false });
    target.dispatchEvent(ev);
    return ev;
  }

  function holdCtrl(): void {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Control', ctrlKey: true }));
  }

  function separateMode(on: boolean): void {
    vi.mocked(getSettings).mockReturnValue(
      { fontSize: 13, separateSidebarZoom: on } as ReturnType<typeof getSettings>,
    );
  }

  function ctrlZero(): void {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: '0', ctrlKey: true, cancelable: true }));
  }

  function pointerOver(target: HTMLElement): void {
    target.dispatchEvent(new PointerEvent('pointerover', { bubbles: true }));
  }

  let uninstallKeys: (() => void) | null = null;

  beforeEach(() => {
    separateMode(true);
    setSectionZoom('sidebar', 1);
    setSectionZoom('main', 1);
    sidebar = section('sidebar');
    main = section('main');
    outside = section(null);
    uninstall = installSectionZoomWheel();
    uninstallKeys = installZoomKeybindings();
  });

  afterEach(() => {
    window.dispatchEvent(new KeyboardEvent('keyup', { key: 'Control' }));
    uninstall?.();
    uninstall = null;
    uninstallKeys?.();
    uninstallKeys = null;
    document.body.replaceChildren();
  });

  describe('linked (default)', () => {
    beforeEach(() => separateMode(false));

    it('zooms the sidebar and the panes together from anywhere, as one value', () => {
      holdCtrl();
      wheel(sidebar, { deltaY: -100, ctrlKey: true });
      expect(getSectionZoom('sidebar')).toBe(1.1);
      expect(getSectionZoom('main')).toBe(1.1);
      wheel(main, { deltaY: -100, ctrlKey: true });
      expect(wheel(outside, { deltaY: -100, ctrlKey: true }).defaultPrevented).toBe(true);
      expect(getSectionZoom('sidebar')).toBe(1.3);
      expect(getSectionZoom('main')).toBe(1.3);
      expect(appStorageGet('zoom:main')).toBe('1.3');
    });

    it('resets both on Ctrl+0, wherever the pointer is', () => {
      setSectionZoom('sidebar', 1.6);
      pointerOver(sidebar);
      ctrlZero();
      expect(getSectionZoom('sidebar')).toBe(1);
      expect(getSectionZoom('main')).toBe(1);
    });
  });

  describe('separate sidebar zoom', () => {
    it('resets only the zone under the pointer on Ctrl+0', () => {
      setSectionZoom('sidebar', 1.5);
      setSectionZoom('main', 1.4);
      pointerOver(sidebar);
      ctrlZero();
      expect(getSectionZoom('sidebar')).toBe(1);
      expect(getSectionZoom('main')).toBe(1.4);
      setSectionZoom('sidebar', 1.5);
      pointerOver(main);
      ctrlZero();
      expect(getSectionZoom('main')).toBe(1);
      expect(getSectionZoom('sidebar')).toBe(1.5);
    });

    it('resets both on Ctrl+0 when the pointer is over neither zone', () => {
      setSectionZoom('sidebar', 1.5);
      setSectionZoom('main', 1.4);
      pointerOver(outside);
      ctrlZero();
      expect(getSectionZoom('sidebar')).toBe(1);
      expect(getSectionZoom('main')).toBe(1);
    });

    it('turning it off gives both zones the panes zoom, and back on starts there', () => {
      setSectionZoom('sidebar', 0.7);
      setSectionZoom('main', 1.3);
      linkSidebarZoomToPanes();
      separateMode(false);
      expect(getSectionZoom('sidebar')).toBe(1.3);
      separateMode(true);
      expect(getSectionZoom('sidebar')).toBe(1.3);
      expect(appStorageGet('zoom:sidebar')).toBe('1.3');
    });
  });

  it('clamps to the font-size range (62%..200%) in 10% steps and treats garbage as 100%', () => {
    expect(clampSectionZoom(0.1)).toBe(0.62);
    expect(clampSectionZoom(5)).toBe(2);
    expect(clampSectionZoom(1.23)).toBe(1.2);
    expect(clampSectionZoom(0.7 + 0.1 + 0.1)).toBe(0.9);
    expect(clampSectionZoom(Number.NaN)).toBe(1);
  });

  it('zooms only the section under the pointer in separate mode', () => {
    holdCtrl();
    const ev = wheel(sidebar, { deltaY: -100, ctrlKey: true });
    expect(ev.defaultPrevented).toBe(true);
    expect(getSectionZoom('sidebar')).toBe(1.1);
    expect(getSectionZoom('main')).toBe(1);

    wheel(main, { deltaY: 200, ctrlKey: true });
    expect(getSectionZoom('main')).toBe(0.8);
    expect(getSectionZoom('sidebar')).toBe(1.1);
  });

  it('adds trackpad-sized deltas up to one notch before stepping', () => {
    holdCtrl();
    for (let i = 0; i < 4; i++) wheel(main, { deltaY: -30, ctrlKey: true });
    expect(getSectionZoom('main')).toBe(1.1);
  });

  it('counts each line-mode event as one notch', () => {
    holdCtrl();
    wheel(main, { deltaY: -3, deltaMode: 1, ctrlKey: true });
    expect(getSectionZoom('main')).toBe(1.1);
  });

  it('stops at the clamp edges', () => {
    holdCtrl();
    for (let i = 0; i < 30; i++) wheel(sidebar, { deltaY: -100, ctrlKey: true });
    expect(getSectionZoom('sidebar')).toBe(2);
    for (let i = 0; i < 30; i++) wheel(sidebar, { deltaY: 100, ctrlKey: true });
    expect(getSectionZoom('sidebar')).toBe(0.62);
  });

  it('leaves plain scrolls, AltGr, claimed wheels and other areas alone', () => {
    holdCtrl();
    expect(wheel(main, { deltaY: -100 }).defaultPrevented).toBe(false);
    expect(wheel(main, { deltaY: -100, ctrlKey: true, altKey: true }).defaultPrevented).toBe(false);
    expect(wheel(outside, { deltaY: -100, ctrlKey: true }).defaultPrevented).toBe(false);
    main.addEventListener('wheel', (e) => e.preventDefault(), { once: true });
    wheel(main, { deltaY: -100, ctrlKey: true });
    expect(getSectionZoom('main')).toBe(1);
  });

  it('binds the blocking wheel listener only while Ctrl is held', () => {
    expect(wheel(main, { deltaY: -100, ctrlKey: true }).defaultPrevented).toBe(false);
    holdCtrl();
    window.dispatchEvent(new KeyboardEvent('keyup', { key: 'Control' }));
    expect(wheel(main, { deltaY: -100, ctrlKey: true }).defaultPrevented).toBe(false);
    expect(getSectionZoom('main')).toBe(1);
  });

  it('converts pointer travel to the zoomed section px for divider drags', () => {
    expect(screenToSectionPx(100, 1)).toBe(100);
    expect(screenToSectionPx(100, 1.25)).toBe(80);
    expect(screenToSectionPx(-60, 0.5)).toBe(-120);
  });

  it('persists each section and adopts the hydrated values', () => {
    setSectionZoom('main', 1.5);
    expect(appStorageGet('zoom:main')).toBe('1.5');
    expect(sectionZoomStyle('main')).toBe('zoom: 1.5');
    expect(sectionZoomStyle('sidebar')).toBeUndefined();

    appStorageSet('zoom:sidebar', '0.7');
    appStorageSet('zoom:main', 'garbage');
    syncSectionZoomFromAppStorage();
    expect(getSectionZoom('sidebar')).toBe(0.7);
    expect(getSectionZoom('main')).toBe(1);
  });
});
