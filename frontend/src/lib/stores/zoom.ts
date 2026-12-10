// Scales all rem-based text by adjusting the root font-size on <html>.
// The browser default is 16px; the app's body text (--text-sm) is
// 0.8125rem = 13px at that default. All text-[Npx] classes have been
// converted to rem equivalents so they respond to this.

import { SETTINGS_DEFAULTS } from '../generated/settingsDefaults';
import { settingRange } from '../utils/settingRange';
import { getSettings, updateSetting } from './settings.svelte';
import { createStore } from '../utils/store.svelte';
import { createLifetime } from '../utils/lifetime';
import { appStorageGet, appStorageSet } from './appStorage';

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
    resetSectionZoom(pointerSection.current);
  }
}

function trackPointerSection(e: PointerEvent): void {
  pointerSection.current = zoomSectionOf(e.target);
}

function clearPointerSection(e: PointerEvent): void {
  if (e.relatedTarget === null) pointerSection.current = null;
}

export function installZoomKeybindings(): () => void {
  const life = createLifetime();
  life.listen(window, 'keydown', handleZoomKeydown);
  life.listen(window, 'pointerover', trackPointerSection, { passive: true });
  life.listen(window, 'pointerout', clearPointerSection, { passive: true });
  return life.dispose;
}

// Ctrl+wheel zooms the sidebar and the panes (CSS `zoom` on the elements
// marked `data-zoom-section`), on top of the global font size above. One
// value drives both unless the separateSidebarZoom setting is on; then each
// zone under the pointer zooms alone. Per-client view state, so the values
// persist through appStorage, not Settings.
export type ZoomSection = 'sidebar' | 'main';
// Same range as the font-size zoom.
export const SECTION_ZOOM_MIN = MIN_FONT_SIZE / BODY_TEXT_PX;
export const SECTION_ZOOM_MAX = MAX_FONT_SIZE / BODY_TEXT_PX;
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

// The panes' value is also the linked value both zones share.
const sidebarZoom = store.state(() => readSectionZoom('sidebar'));
const mainZoom = store.state(() => readSectionZoom('main'));
const wheelCarryPx = store.value(() => 0);
// The zone under the pointer, for Ctrl+0 in separate mode.
const pointerSection = store.value<ZoomSection | null>(() => null);

const separateZoom = () => getSettings().separateSidebarZoom === true;
const zoomCell = (section: ZoomSection) =>
  section === 'sidebar' && separateZoom() ? sidebarZoom : mainZoom;

function zoomSectionOf(target: EventTarget | null): ZoomSection | null {
  const host = target instanceof Element ? target.closest('[data-zoom-section]') : null;
  const section = host?.getAttribute('data-zoom-section');
  return section === 'sidebar' || section === 'main' ? section : null;
}

function writeZoom(cell: typeof mainZoom, key: ZoomSection, value: number): void {
  const next = clampSectionZoom(value);
  if (next === cell.current) return;
  cell.current = next;
  appStorageSet(sectionZoomKey(key), String(next));
}

export function getSectionZoom(section: ZoomSection): number {
  return zoomCell(section).current;
}

/** Linked mode writes the shared value, so either section moves both. */
export function setSectionZoom(section: ZoomSection, value: number): void {
  const cell = zoomCell(section);
  writeZoom(cell, cell === sidebarZoom ? 'sidebar' : 'main', value);
}

/** Ctrl+0: the shared value when linked; in separate mode the given zone, or both for none. */
export function resetSectionZoom(section: ZoomSection | null): void {
  if (!separateZoom() || section !== 'sidebar') writeZoom(mainZoom, 'main', 1);
  if (separateZoom() && section !== 'main') writeZoom(sidebarZoom, 'sidebar', 1);
}

/** Leaving separate mode: the sidebar takes the panes' zoom. */
export function linkSidebarZoomToPanes(): void {
  writeZoom(sidebarZoom, 'sidebar', mainZoom.current);
}

/** Adopts the durable values once appStorage hydration lands. */
export function syncSectionZoomFromAppStorage(): void {
  for (const [cell, key] of [[sidebarZoom, 'sidebar'], [mainZoom, 'main']] as const) {
    const next = readSectionZoom(key);
    if (next !== cell.current) cell.current = next;
  }
}

function handleZoomWheel(e: WheelEvent): void {
  // A surface with its own ctrl+wheel (diagram and image pan-zoom) claims it first.
  if (!e.ctrlKey || e.altKey || e.defaultPrevented) return;
  // Linked: anywhere zooms both. Separate: only the zone under the pointer.
  const section = separateZoom() ? zoomSectionOf(e.target) : 'main';
  if (section === null) return;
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
