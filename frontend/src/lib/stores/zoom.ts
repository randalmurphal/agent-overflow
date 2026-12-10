// Scales all rem-based text by adjusting the root font-size on <html>.
// The browser default is 16px; the app's body text (--text-sm) is
// 0.8125rem = 13px at that default. All text-[Npx] classes have been
// converted to rem equivalents so they respond to this.

import { getSettings, updateSetting } from './settings.svelte';
import { createStore } from '../utils/store.svelte';
import { createLifetime } from '../utils/lifetime';
import { appStorageGet, appStorageSet } from './appStorage';

// Must match internal/settings.DefaultSettings.FontSize and
// internal/settings.{Min,Max}FontSize.
const BODY_TEXT_PX = 13;
const MIN_FONT_SIZE = 10;
const MAX_FONT_SIZE = 20;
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

// Ctrl+wheel zooms only the section under the pointer (CSS `zoom` on the
// element marked `data-zoom-section`), on top of the global font size above.
// Per-client view state, so it persists through appStorage, not Settings.
export type ZoomSection = 'sidebar' | 'main';
export const SECTION_ZOOM_MIN = 0.5;
export const SECTION_ZOOM_MAX = 2;
export const SECTION_ZOOM_STEP = 0.1;
// Chromium reports one wheel notch as 100px; trackpad pinches send smaller deltas.
const WHEEL_NOTCH_PX = 100;
const sectionZoomKey = (section: ZoomSection) => `zoom:${section}`;

export function clampSectionZoom(value: number): number {
  if (!Number.isFinite(value)) return 1;
  const rounded = Math.round(value / SECTION_ZOOM_STEP) * SECTION_ZOOM_STEP;
  return Math.round(Math.max(SECTION_ZOOM_MIN, Math.min(SECTION_ZOOM_MAX, rounded)) * 100) / 100;
}

function readSectionZoom(section: ZoomSection): number {
  const raw = appStorageGet(sectionZoomKey(section));
  return raw === null ? 1 : clampSectionZoom(Number.parseFloat(raw));
}

const sidebarZoom = store.state(() => readSectionZoom('sidebar'));
const mainZoom = store.state(() => readSectionZoom('main'));
const wheelCarryPx = store.value(() => 0);
const zoomCell = (section: ZoomSection) => (section === 'sidebar' ? sidebarZoom : mainZoom);

export function getSectionZoom(section: ZoomSection): number {
  return zoomCell(section).current;
}

export function setSectionZoom(section: ZoomSection, value: number): void {
  const next = clampSectionZoom(value);
  const cell = zoomCell(section);
  if (next === cell.current) return;
  cell.current = next;
  appStorageSet(sectionZoomKey(section), String(next));
}

/** Adopts the durable values once appStorage hydration lands. */
export function syncSectionZoomFromAppStorage(): void {
  for (const section of ['sidebar', 'main'] as const) {
    const next = readSectionZoom(section);
    const cell = zoomCell(section);
    if (next !== cell.current) cell.current = next;
  }
}

function handleZoomWheel(e: WheelEvent): void {
  // A surface with its own ctrl+wheel (diagram and image pan-zoom) claims it first.
  if (!e.ctrlKey || e.altKey || e.defaultPrevented) return;
  const host = e.target instanceof Element ? e.target.closest('[data-zoom-section]') : null;
  const section = host?.getAttribute('data-zoom-section');
  if (section !== 'sidebar' && section !== 'main') return;
  e.preventDefault();
  wheelCarryPx.current += e.deltaMode === 0 ? e.deltaY : Math.sign(e.deltaY) * WHEEL_NOTCH_PX;
  const notches = Math.trunc(wheelCarryPx.current / WHEEL_NOTCH_PX);
  if (notches === 0) return;
  wheelCarryPx.current -= notches * WHEEL_NOTCH_PX;
  // Wheel up (negative deltaY) zooms in.
  setSectionZoom(section, getSectionZoom(section) - notches * SECTION_ZOOM_STEP);
}

// The blocking wheel listener is bound only while Ctrl is held, so ordinary
// scrolling everywhere stays passive.
export function installSectionZoomWheel(): () => void {
  const life = createLifetime();
  let releaseWheel: (() => void) | null = null;
  const disarm = () => {
    releaseWheel?.();
    releaseWheel = null;
    wheelCarryPx.current = 0;
  };
  life.listen(window, 'keydown', (e) => {
    if (e.key === 'Control' && !releaseWheel) {
      releaseWheel = life.listen(window, 'wheel', handleZoomWheel, { passive: false });
    }
  });
  life.listen(window, 'keyup', (e) => {
    if (e.key === 'Control') disarm();
  });
  life.listen(window, 'blur', disarm);
  return life.dispose;
}

/** Screen px (pointer clientX travel) to the section's own layout px. */
export function screenToSectionPx(px: number, zoom: number): number {
  return px / zoom;
}

/** Inline `zoom` for a section; none at 100%, so the default adds no style. */
export function sectionZoomStyle(section: ZoomSection): string | undefined {
  const zoom = getSectionZoom(section);
  return zoom === 1 ? undefined : `zoom: ${zoom}`;
}
