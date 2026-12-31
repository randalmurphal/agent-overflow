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
//
// What the desktop sidebar shows is one derived value,
// `sidebarPresentation()`, from the persisted `collapsed` choice and two
// in-memory facts: `narrow` (the window cannot fit the sidebar's floor
// beside one pane at the minimum pane width, where the strip would start
// to scroll) and `narrowPinned` (the person expanded it while narrow).
// A narrow window shows the rail without writing `collapsed`, so widening
// it back restores the sidebar. While the rail shows, `peek` lays the whole
// sidebar, one project or the assistants over the panes without moving them.

import {
  appStorageAdoptLegacyKey,
  appStorageGet,
  appStorageSet,
} from './appStorage';
import { getAppShellWidth, isAppShellWidthMeasured } from './layoutMetrics.svelte';
import { isCompactLayout } from './layoutMode.svelte';
import { getMinPaneWidth } from './paneDensity.svelte';
import { getSettings } from './settings.svelte';
import { BODY_TEXT_PX } from './zoom';
import { createStore } from '../utils/store.svelte';

const WIDTH_KEY = 'sidebar:width';
const COLLAPSED_KEY = 'sidebar:collapsed';
const LEGACY_STORAGE_KEY = 'agent-overflow:sidebar:width';
const DEFAULT_WIDTH = 280;
export const SIDEBAR_MIN_WIDTH = 200;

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

/** What is laid over the panes while the rail shows; null for nothing. */
export type SidebarPeekState =
  | null
  | { readonly kind: 'all' }
  | { readonly kind: 'project'; readonly rowKey: string }
  | { readonly kind: 'assistants' };
export type SidebarPeekTarget = NonNullable<SidebarPeekState>;

const PEEK_ALL: SidebarPeekTarget = { kind: 'all' };

const store = createStore();
const width = store.state(readPersistedWidth);
const collapsed = store.state(readPersistedCollapsed);
const narrowPinned = store.state(() => false);
const peek = store.raw<SidebarPeekState>(() => null);
const keptPeek = store.raw<SidebarPeekState>(() => null);
const peekHolds = store.raw<ReadonlySet<symbol>>(() => new Set());

export interface SidebarRailNavigator {
  stepTile(delta: -1 | 1): void;
  jumpTile(index: number): void;
  stepCursor(delta: -1 | 1, fallbackThreadId: string | null): void;
}

const railNavigator = store.registryCell<SidebarRailNavigator | null>(() => null);

export function registerSidebarRailNavigator(nav: SidebarRailNavigator): () => void {
  railNavigator.current = nav;
  return () => {
    if (railNavigator.current === nav) railNavigator.current = null;
  };
}

export function stepSidebarRailTile(delta: -1 | 1): void {
  railNavigator.current?.stepTile(delta);
}

export function jumpSidebarRailTile(index: number): void {
  railNavigator.current?.jumpTile(index);
}

export function stepSidebarRailCursor(delta: -1 | 1, fallbackThreadId: string | null): boolean {
  if (!railNavigator.current) return false;
  railNavigator.current.stepCursor(delta, fallbackThreadId);
  return true;
}

function clearPeekHolds(): void {
  if (peekHolds.current.size > 0) peekHolds.current = new Set();
}

/** Stored preferred width at 100% zoom. */
export function getSidebarWidth(): number {
  return width.current;
}

/** The sidebar's on-screen floor before the window caps it: 12.5rem
 *  above 100% zoom so its chrome keeps fitting, 200px below. */
function sidebarUncappedFloor(): number {
  return Math.round(SIDEBAR_MIN_WIDTH * Math.max(1, zoomScale()));
}

/** Minimum on-screen width: the floor, capped to what the window allows. */
export function getSidebarMinWidth(): number {
  return Math.min(getSidebarMaxWidth(), sidebarUncappedFloor());
}

/**
 * The desktop window cannot hold the sidebar at its floor beside a pane at
 * the minimum pane width: the point where the pane strip would start to
 * scroll. False until the shell is measured and under compact.
 */
export function isSidebarNarrow(): boolean {
  return !isCompactLayout()
    && isAppShellWidthMeasured()
    && getAppShellWidth() < sidebarUncappedFloor() + getMinPaneWidth();
}

/** Hidden to the rail on desktop: collapsed by choice, or narrow and not pinned. */
function hiddenToRail(): boolean {
  return collapsed.current || (isSidebarNarrow() && !narrowPinned.current);
}

export type SidebarPresentation = 'docked' | 'rail' | 'peek';

/**
 * What the sidebar shows. Compact always shows the list (it is a screen
 * there, never a rail), whatever the desktop choice. A kept peek comes
 * before either.
 */
export function sidebarPresentation(): SidebarPresentation {
  if (keptPeek.current) return 'peek';
  if (isCompactLayout() || !hiddenToRail()) return 'docked';
  return peek.current ? 'peek' : 'rail';
}

/** What the peek shows; null while the sidebar is docked or only its rail shows. */
export function getSidebarPeek(): SidebarPeekState {
  return keptPeek.current ?? (sidebarPresentation() === 'peek' ? peek.current : null);
}

export function isSamePeek(a: SidebarPeekState, b: SidebarPeekState): boolean {
  if (a?.kind === 'project' && b?.kind === 'project') return a.rowKey === b.rowKey;
  return a?.kind === b?.kind;
}

/** Lays the sidebar, or the part of it `target` names, over the panes while
 *  the rail shows, in place of what the peek showed. */
export function openSidebarPeek(target: SidebarPeekTarget = PEEK_ALL): void {
  if (sidebarPresentation() === 'docked' || isSamePeek(peek.current, target)) return;
  peek.current = target;
  clearPeekHolds();
}

export function closeSidebarPeek(): void {
  if (peek.current === null) return;
  peek.current = null;
  clearPeekHolds();
}

/**
 * Keeps `shown` on screen, whatever else is asked for or the window's width
 * calls for, until released with null: the sidebar then shows what it was
 * last asked to. `Sidebar.svelte` keeps a peek at a part of the sidebar for
 * the dialog opened in it.
 */
export function keepSidebarPeek(shown: SidebarPeekState): void {
  keptPeek.current = shown;
}

export function isSidebarPeekKept(): boolean {
  return keptPeek.current !== null;
}

export interface SidebarPeekHold {
  /** Whether the initiating peek is still the active peek (or the action started docked). */
  stillOpen(): boolean;
  release(): void;
}

/**
 * Holds the currently open peek across an async action (e.g. creating a thread
 * group whose row will take inline-rename focus once the RPC answers), scoped
 * to that peek's lifetime. Dismissing or replacing the peek immediately clears
 * active holds so `stillOpen()` becomes false and stale renames are skipped.
 */
export function holdSidebarPeek(): SidebarPeekHold {
  if (sidebarPresentation() !== 'peek') {
    return { stillOpen: () => true, release: () => {} };
  }
  const token = Symbol('peek-hold');
  const next = new Set(peekHolds.current);
  next.add(token);
  peekHolds.current = next;
  return {
    stillOpen: () => sidebarPresentation() === 'peek' && peekHolds.current.has(token),
    release: () => {
      if (!peekHolds.current.has(token)) return;
      const pruned = new Set(peekHolds.current);
      pruned.delete(token);
      peekHolds.current = pruned;
    },
  };
}

export function isSidebarPeekHeld(): boolean {
  return sidebarPresentation() === 'peek' && peekHolds.current.size > 0;
}

/** The peek's width: the preferred width at the current zoom, never below
 *  the sidebar's floor, never wider than the window. */
export function getSidebarPeekWidth(): number {
  const preferred = Math.max(sidebarUncappedFloor(), Math.round(width.current * zoomScale()));
  return Math.min(getAppShellWidth(), preferred);
}

/** Displayed width on screen: the stored 100%-zoom preference scaled by
 *  zoom and fitted non-destructively to the current window. */
export function getSidebarShownWidth(): number {
  return Math.round(
    Math.max(SIDEBAR_MIN_WIDTH, Math.min(getSidebarMaxWidth(), width.current * zoomScale())),
  );
}

function setPersistedCollapsed(next: boolean): void {
  if (collapsed.current === next) return;
  collapsed.current = next;
  appStorageSet(COLLAPSED_KEY, next ? '1' : '0');
}

/**
 * Expand from the rail to the fitted width. While narrow the sidebar is
 * pinned open, and the expanded choice is persisted too, so it stays
 * open once the window widens. Never mutates `width.current`:
 * `getSidebarShownWidth()` already fits the shown width to the window.
 */
export function revealSidebar(): void {
  if (isSidebarNarrow()) narrowPinned.current = true;
  if (peek.current !== null) {
    peek.current = null;
    clearPeekHolds();
  }
  setPersistedCollapsed(false);
}

/**
 * Collapse to the rail. While narrow this only drops the pin: the window
 * is what hides the sidebar, and widening it back restores the sidebar.
 *
 * Flushes the current preferred width first: collapsing while a resize
 * drag is live tears the resizer down, and `createResizeGesture.destroy()`
 * deliberately does not call `onResizeEnd`.
 */
function collapseSidebar(): void {
  persistSidebarWidth();
  if (isSidebarNarrow()) {
    narrowPinned.current = false;
    return;
  }
  setPersistedCollapsed(true);
}

/** Mod+B and the rail button: collapse what is shown, reveal what is not. */
export function toggleSidebarCollapsed(): void {
  if (hiddenToRail()) revealSidebar();
  else collapseSidebar();
}

/**
 * Drops the narrow pin once the window is no longer narrow, so the next
 * narrowing collapses again, and an open peek once the rail is gone. A
 * pruning effect in `Sidebar.svelte` calls it.
 */
export function pruneSidebarTransientState(): void {
  if (narrowPinned.current && !isSidebarNarrow()) narrowPinned.current = false;
  if (peek.current && sidebarPresentation() === 'docked') {
    peek.current = null;
    clearPeekHolds();
  }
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

/** Viewport-derived maximum: the width that leaves one pane its minimum
 *  width, so the sidebar squeezes before the pane strip scrolls. */
export function getSidebarMaxWidth(): number {
  return Math.max(SIDEBAR_MIN_WIDTH, getAppShellWidth() - getMinPaneWidth());
}
