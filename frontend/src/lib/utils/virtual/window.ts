// Keep the buffer symmetric. An automatic write can change direction
// during a correction without a reader leaving the current rows.

import { computeRange, getTotalSize, type SizeStore } from './sizes';
import type { ItemsRange } from './types';

export const EMPTY_WINDOW: ItemsRange = [0, -1];

export interface Viewport {
  /** Current scrollTop in content coordinates. */
  scrollOffset: number;
  /** Visible height px. */
  viewportSize: number;
  /** Symmetric overscan px on EACH side of the visible range. */
  bufferSize: number;
}

/** Rows overlapping the viewport ± buffer, clamped to the store. */
export function computeWindow(
  store: SizeStore,
  viewport: Viewport,
  prevStartIndex: number,
): ItemsRange {
  if (!store.length || viewport.viewportSize <= 0) return EMPTY_WINDOW;
  const startOffset = Math.max(0, viewport.scrollOffset - viewport.bufferSize);
  const endOffset = Math.max(
    0,
    viewport.scrollOffset + viewport.viewportSize + viewport.bufferSize,
  );
  const [start, end] = computeRange(
    store,
    startOffset,
    endOffset,
    Math.max(0, prevStartIndex),
  );
  return [Math.max(0, start), Math.min(end, store.length - 1)];
}

/** Measure the last viewport and its buffer first for a bottom landing. */
export function seedTailWindow(
  store: SizeStore,
  viewportSize: number,
  bufferSize: number,
): ItemsRange {
  if (!store.length || viewportSize <= 0) return EMPTY_WINDOW;
  const total = getTotalSize(store);
  const startOffset = Math.max(0, total - viewportSize - bufferSize);
  const [start] = computeRange(store, startOffset, total, store.length - 1);
  return [Math.max(0, start), store.length - 1];
}

/** renderAll mode (unit tests under happy-dom's zero geometry). */
export function fullWindow(store: SizeStore): ItemsRange {
  return store.length ? [0, store.length - 1] : EMPTY_WINDOW;
}

export function rangesEqual(a: ItemsRange, b: ItemsRange): boolean {
  return a[0] === b[0] && a[1] === b[1];
}
