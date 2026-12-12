import { createStore } from '../utils/store.svelte';

function initialViewportWidth(): number {
  return typeof window === 'undefined' ? 1200 : window.innerWidth;
}

const store = createStore();
const appShellWidth = store.state(initialViewportWidth);
const paneHostWidth = store.state(() => Number.POSITIVE_INFINITY);
// Deliberately NOT reactive: every consumer reads it imperatively (a
// divider's drag-start snapshot), and ResizeObserver writes
// land every frame during a resize drag — a clone-on-write $state Map
// here would be pure GC churn.
const paneWidthById = store.collection(new Map<string, number>());
const appShellMeasured = store.state(() => false);

export function getAppShellWidth(): number {
  return appShellMeasured.current ? appShellWidth.current : initialViewportWidth();
}

/**
 * True once the shell's ResizeObserver has reported a width. Before that
 * `getAppShellWidth()` is the boot viewport, which can be zero or stale,
 * so nothing that changes layout on a threshold acts on it.
 */
export function isAppShellWidthMeasured(): boolean {
  return appShellMeasured.current;
}

export function setAppShellWidth(width: number): void {
  if (!Number.isFinite(width) || width <= 0) return;
  appShellWidth.current = Math.round(width);
  appShellMeasured.current = true;
}

export function getPaneHostWidth(): number {
  return paneHostWidth.current;
}

export function setPaneHostWidth(width: number): void {
  if (!Number.isFinite(width) || width <= 0) return;
  paneHostWidth.current = Math.round(width);
}

export function getPaneWidth(paneId: string): number {
  const measuredPaneWidth = paneWidthById.get(paneId);
  if (measuredPaneWidth !== undefined) return measuredPaneWidth;
  return 0;
}

export function setPaneWidth(paneId: string, width: number): void {
  if (!paneId || !Number.isFinite(width) || width <= 0) return;
  paneWidthById.set(paneId, Math.round(width));
}

export function clearPaneWidth(paneId: string): void {
  paneWidthById.delete(paneId);
}
