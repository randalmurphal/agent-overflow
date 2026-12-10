import { createStore } from '../utils/store.svelte';

function initialViewportWidth(): number {
  return typeof window === 'undefined' ? 1200 : window.innerWidth;
}

const store = createStore();
const appShellWidth = store.state(initialViewportWidth);
const paneHostWidth = store.state(() => Number.POSITIVE_INFINITY);
const paneStripMinWidth = store.state(() => 0);
// Deliberately NOT reactive: every consumer reads it imperatively (a
// divider's drag-start snapshot), and ResizeObserver writes
// land every frame during a resize drag — a clone-on-write $state Map
// here would be pure GC churn.
const paneWidthById = store.collection(new Map<string, number>());
const appShellMeasured = store.state(() => false);

export function getAppShellWidth(): number {
  return appShellMeasured.current ? appShellWidth.current : initialViewportWidth();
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

/** The width every open pane needs at its minimum, side by side. */
export function getPaneStripMinWidth(): number {
  return paneStripMinWidth.current;
}

export function setPaneStripMinWidth(width: number): void {
  paneStripMinWidth.current = Number.isFinite(width) && width > 0 ? Math.round(width) : 0;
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
