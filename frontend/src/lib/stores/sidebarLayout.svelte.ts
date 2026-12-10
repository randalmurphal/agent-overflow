// Sidebar width + collapsed state — persisted per client through
// appStorage (ui_state table) so the preferred reading width survives
// restarts, not just reloads: raw localStorage resets every launch
// because the transport's ephemeral port changes the webview origin.
// Kept separate from `sidebar.svelte.ts` (which owns project expansion
// + sort) because the two slice state has no meaningful overlap and
// lives on different update cadences.
//
// Width and collapsed are separate facts on purpose: `width` is always
// the preferred 100%-zoom EXPANDED width, whether or not the sidebar is
// currently showing it or temporarily clamped by a narrow window.
// Collapsing or shrinking the window never overwrites `width`, so
// expanding or widening the window restores the width the user chose.

import {
  appStorageAdoptLegacyKey,
  appStorageGet,
  appStorageSet,
} from './appStorage';
import { getAppShellWidth } from './layoutMetrics.svelte';
import { getSettings } from './settings.svelte';
import { BODY_TEXT_PX } from './zoom';
import { createStore } from '../utils/store.svelte';

const WIDTH_KEY = 'sidebar:width';
const COLLAPSED_KEY = 'sidebar:collapsed';
const LEGACY_STORAGE_KEY = 'agent-overflow:sidebar:width';
const DEFAULT_WIDTH = 280;
export const SIDEBAR_MIN_WIDTH = 200;
/** Main pane reserve — keeps the composer + chat legible no matter how
 *  the user drags. */
const MAIN_RESERVE = 560;

function zoomScale(): number {
  const size = getSettings().fontSize;
  return Number.isFinite(size) && size > 0 ? size / BODY_TEXT_PX : 1;
}

/** Validate a stored 100%-zoom width without coupling it to live viewport
 *  or live zoom (which may not be loaded/measured yet at boot). */
function sanitizeStoredWidth(px: number): number {
  return Math.max(SIDEBAR_MIN_WIDTH, Math.round(px));
}

function clampStoredForDrag(px: number): number {
  const maxStored = Math.max(SIDEBAR_MIN_WIDTH, Math.round(getSidebarMaxWidth() / zoomScale()));
  return Math.min(maxStored, sanitizeStoredWidth(px));
}

function parseWidth(raw: string): string | null {
  const parsed = Number.parseFloat(raw);
  return Number.isFinite(parsed) ? String(parsed) : null;
}

/**
 * Exported for direct unit testing of the "corrupt stored value falls
 * back to default" behaviour, which otherwise only runs at module
 * import and can't be re-driven from a test.
 */
export function readPersistedWidth(): number {
  const raw =
    appStorageGet(WIDTH_KEY) ?? appStorageAdoptLegacyKey(WIDTH_KEY, LEGACY_STORAGE_KEY, parseWidth);
  if (raw === null) return DEFAULT_WIDTH;
  const parsed = Number.parseFloat(raw);
  if (!Number.isFinite(parsed)) return DEFAULT_WIDTH;
  return sanitizeStoredWidth(parsed);
}

/**
 * Exported alongside `readPersistedWidth` for the same reason: the
 * module-init read cannot be re-driven from a test. Anything that is
 * not exactly the stored `'1'` reads as expanded, so a corrupt value
 * degrades to the visible state rather than a hidden sidebar the user
 * has no on-screen way to explain.
 */
export function readPersistedCollapsed(): boolean {
  return appStorageGet(COLLAPSED_KEY) === '1';
}

const store = createStore();
const width = store.state(readPersistedWidth);
const collapsed = store.state(readPersistedCollapsed);

/** Stored preferred width at 100% zoom. */
export function getSidebarWidth(): number {
  return width.current;
}

/** Minimum on-screen width: scales with zoom above 100% so sidebar chrome
 *  keeps its 12.5rem floor, capped to what the current window allows. */
export function getSidebarMinWidth(): number {
  const scaled = Math.round(SIDEBAR_MIN_WIDTH * Math.max(1, zoomScale()));
  return Math.min(getSidebarMaxWidth(), scaled);
}

/** Displayed width on screen: the stored 100%-zoom preference scaled by
 *  zoom and fitted non-destructively to the current window. */
export function getSidebarShownWidth(): number {
  return Math.round(
    Math.max(SIDEBAR_MIN_WIDTH, Math.min(getSidebarMaxWidth(), width.current * zoomScale())),
  );
}

export function isSidebarCollapsed(): boolean {
  return collapsed.current;
}

/**
 * Collapse to the rail or expand back to the fitted width.
 *
 * Collapsing flushes the current preferred width first: collapsing while a
 * resize drag is live tears the resizer down, and
 * `createResizeGesture.destroy()` deliberately does not call `onResizeEnd`.
 * Expanding never mutates `width.current` because `getSidebarShownWidth()`
 * already clamps the displayed width non-destructively to the window.
 */
export function setSidebarCollapsed(next: boolean): void {
  if (next) {
    persistSidebarWidth();
  }
  collapsed.current = next;
  appStorageSet(COLLAPSED_KEY, next ? '1' : '0');
}

export function toggleSidebarCollapsed(): void {
  setSidebarCollapsed(!collapsed.current);
}

/**
 * Live update for 100%-zoom width — writes in-memory state only.
 * Safe to call at pointer-event rate; no persistence traffic.
 * Pair with `persistSidebarWidth()` on pointer-up so the value survives
 * a reload without thrashing the write path during the drag.
 */
export function setSidebarWidthLive(next: number): void {
  const clamped = clampStoredForDrag(next);
  if (clamped === width.current) return;
  width.current = clamped;
}

/** Live drag update in on-screen pixels; stores the matching 100%-zoom width. */
export function setSidebarShownWidthLive(next: number): void {
  const shown = Math.max(getSidebarMinWidth(), Math.min(getSidebarMaxWidth(), next));
  if (Math.round(shown) === getSidebarShownWidth()) return;
  setSidebarWidthLive(shown / zoomScale());
}

/** Flush the current in-memory width to appStorage. Idempotent. */
export function persistSidebarWidth(): void {
  appStorageSet(WIDTH_KEY, String(width.current));
}

/**
 * Updates and persists in one call. Only tests call it; the
 * pointer-driven resizer uses the live/persist pair above.
 */
export function setSidebarWidth(next: number): void {
  setSidebarWidthLive(next);
  persistSidebarWidth();
}

/**
 * Re-read both slices after appStorage hydration lands the server-side
 * bucket. In-memory state seeded from the pre-hydration cache adopts
 * the durable value unless they already agree. Neither key is written
 * back here — hydration is an adoption, not a user action.
 */
export function syncSidebarLayoutFromAppStorage(): void {
  const raw = appStorageGet(WIDTH_KEY);
  if (raw !== null) {
    const parsed = Number.parseFloat(raw);
    if (Number.isFinite(parsed)) {
      const nextWidth = sanitizeStoredWidth(parsed);
      if (nextWidth !== width.current) width.current = nextWidth;
    }
  }
  const rawCollapsed = appStorageGet(COLLAPSED_KEY);
  if (rawCollapsed === null) return;
  const nextCollapsed = rawCollapsed === '1';
  if (nextCollapsed !== collapsed.current) collapsed.current = nextCollapsed;
}

/** Viewport-derived maximum — callers use this to render a resize-cap
 *  visual cue or to refuse a drag that would eat the main pane. */
export function getSidebarMaxWidth(): number {
  return Math.max(SIDEBAR_MIN_WIDTH, getAppShellWidth() - MAIN_RESERVE);
}
