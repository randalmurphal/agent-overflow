import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { applyFontScale, installZoomKeybindings } from './zoom';
import { getSettings, updateSetting } from '../stores/settings.svelte';

vi.mock('../stores/settings.svelte', () => ({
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
    expect(updateSetting).toHaveBeenNthCalledWith(3, 'fontSize', 13);
    expect(updateSetting).toHaveBeenCalledTimes(3);
  });
});
