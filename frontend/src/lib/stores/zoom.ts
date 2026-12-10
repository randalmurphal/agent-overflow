// Scales all rem-based text by adjusting the root font-size on <html>.
// The browser default is 16px; the app's body text (--text-sm) is
// 0.8125rem = 13px at that default. All text-[Npx] classes have been
// converted to rem equivalents so they respond to this.

import { SETTINGS_DEFAULTS } from '../generated/settingsDefaults';
import { settingRange } from '../utils/settingRange';
import { getSettings, updateSetting } from './settings.svelte';
import { createStore } from '../utils/store.svelte';
import { createLifetime } from '../utils/lifetime';

// Mirrors internal/settings.DefaultSettings.FontSize and
// internal/settings.{Min,Max}FontSize through the generated settings defaults.
export const BODY_TEXT_PX = SETTINGS_DEFAULTS.fontSize;
export const [MIN_FONT_SIZE, MAX_FONT_SIZE] = settingRange('fontSize');
const BROWSER_DEFAULT_ROOT_PX = 16;

const store = createStore();
const lastFontSize = store.value<number | null>(() => null);

export function applyFontScale(fontSize: number): void {
  if (fontSize === lastFontSize.current) return;
  lastFontSize.current = fontSize;

  if (fontSize === BODY_TEXT_PX) {
    document.documentElement.style.removeProperty('font-size');
  } else {
    const rootPx = (fontSize * BROWSER_DEFAULT_ROOT_PX) / BODY_TEXT_PX;
    document.documentElement.style.setProperty('font-size', `${rootPx}px`);
  }
}

function adjustFontSize(delta: number): void {
  const current = getSettings().fontSize;
  const next = Math.max(MIN_FONT_SIZE, Math.min(MAX_FONT_SIZE, current + delta));
  if (next !== current) {
    void updateSetting('fontSize', next);
  }
}

function handleZoomKeydown(e: KeyboardEvent): void {
  const mod = (e.metaKey || e.ctrlKey) && !e.altKey;
  if (!mod) return;

  if (e.key === '+' || e.key === '=') {
    e.preventDefault();
    adjustFontSize(1);
  } else if (e.key === '-') {
    e.preventDefault();
    adjustFontSize(-1);
  } else if (e.key === '0') {
    e.preventDefault();
    const current = getSettings().fontSize;
    if (current !== BODY_TEXT_PX) {
      void updateSetting('fontSize', BODY_TEXT_PX);
    }
  }
}

export function installZoomKeybindings(): () => void {
  const life = createLifetime();
  life.listen(window, 'keydown', handleZoomKeydown);
  return life.dispose;
}
