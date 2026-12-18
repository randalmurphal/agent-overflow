// Thumb geometry and drag math for an overlay scrollbar.
//
// Why an overlay bar exists at all: `app.css` styles `::-webkit-scrollbar`
// globally at 10px, so every native bar in this app is a classic,
// space-CONSUMING bar. On a surface whose overflow toggles often — an
// activity run crosses its cap, inflates on expansion, trims, prepends,
// collapses — that means the content re-wraps on every one of those
// transitions.
//
// `scrollbar-gutter` is the outer scroller's fix and does not transfer:
// WebKitGTK only reserves a single-edge gutter while the bar is present,
// so a non-shifting native bar needs `both-edges` — 20px, whose left half
// would push the run's rows off the rail the run itself draws. Native
// costs width AND alignment.
//
// So: suppress the native bar to zero width and draw the affordance out of
// flow, in padding the column already has. Absolute positioning cannot
// affect width in any state, which is the whole point.
//

import { clamp } from '../math';
import type { ScrollMetrics } from './types';

export type { ScrollMetrics };

export interface ThumbMetrics {
  topPx: number;
  heightPx: number;
  /** False when there is nothing to scroll — the caller hides the track. */
  visible: boolean;
}

/** Below this the thumb is too small to grab. */
export const MIN_THUMB_PX = 24;

/** Sub-pixel overflow is rounding noise, not a scrollable surface. */
const OVERFLOW_EPSILON_PX = 1;

// One surface has one bar. Only overflow has to survive a late mount.
// A hidden bar reads fresh positions on reveal, never on streaming frames.
interface GeometryListener {
  onGeometry(metrics: ScrollMetrics | null): void;
  onScroll(top: number): void;
}

export class ScrollbarGeometry {
  private listener?: GeometryListener;
  private overflow = false;

  get scrollable(): boolean {
    return this.overflow;
  }

  update(metrics: ScrollMetrics | null): void {
    this.overflow = metrics !== null && scrollableRange(metrics) > OVERFLOW_EPSILON_PX;
    this.listener?.onGeometry(this.overflow ? metrics : null);
  }

  handleScroll(top: number): void {
    this.listener?.onScroll(top);
  }

  subscribe(listener: GeometryListener): () => void {
    this.listener = listener;
    return () => { if (this.listener === listener) this.listener = undefined; };
  }
}

function scrollableRange(metrics: ScrollMetrics): number {
  return metrics.scrollHeight - metrics.clientHeight;
}

export function thumbMetrics(metrics: ScrollMetrics, trackPx: number): ThumbMetrics {
  const scrollable = scrollableRange(metrics);
  if (scrollable <= OVERFLOW_EPSILON_PX || trackPx <= 0) {
    return { topPx: 0, heightPx: 0, visible: false };
  }
  const proportional = (metrics.clientHeight / metrics.scrollHeight) * trackPx;
  const heightPx = clamp(proportional, Math.min(MIN_THUMB_PX, trackPx), trackPx);
  const travel = trackPx - heightPx;
  const topPx = travel <= 0 ? 0 : (metrics.scrollTop / scrollable) * travel;
  return { topPx: clamp(topPx, 0, travel), heightPx, visible: true };
}

export interface DragOrigin {
  scrollTop: number;
  pointerY: number;
}

/**
 * Where a drag puts `scrollTop`.
 *
 * Scaled by the exact inverse of the thumb mapping (`scrollable / travel`),
 * not by `scrollHeight / clientHeight`: with a thumb clamped up to
 * MIN_THUMB_PX the two differ, and only the inverse guarantees that
 * dragging the thumb to the end of the track lands exactly at the end of
 * the content.
 */
export function scrollTopForDrag(
  origin: DragOrigin,
  pointerY: number,
  metrics: ScrollMetrics,
  trackPx: number,
): number {
  const scrollable = scrollableRange(metrics);
  const { heightPx, visible } = thumbMetrics(metrics, trackPx);
  const travel = trackPx - heightPx;
  if (!visible || travel <= 0) return origin.scrollTop;
  const moved = ((pointerY - origin.pointerY) / travel) * scrollable;
  return clamp(origin.scrollTop + moved, 0, scrollable);
}

// A press on the painted thumb starts a drag. Otherwise page toward
// the press using the full scrollable range, including any new rows.
export function scrollTopForTrackClick(
  offsetY: number,
  metrics: ScrollMetrics,
  thumb: ThumbMetrics,
): number | null {
  const { topPx, heightPx, visible } = thumb;
  if (!visible) return metrics.scrollTop;
  const direction = offsetY < topPx ? -1 : offsetY > topPx + heightPx ? 1 : 0;
  if (direction === 0) return null;
  return clamp(
    metrics.scrollTop + direction * metrics.clientHeight,
    0,
    scrollableRange(metrics),
  );
}

/** A wheel notch's height in lines, for the rare `deltaMode: 'line'` device. */
const WHEEL_LINE_PX = 16;

/**
 * Where a wheel notch over the bar puts `scrollTop`.
 *
 * The bar sits outside the element it scrolls, so the browser never applies
 * the delta and never clamps the result — the bar does both. Reading the unit
 * is the first half: most devices report pixels, but a line-mode wheel reports
 * ~3 and a page-mode one reports 1, and applying either raw would move the
 * surface by almost nothing.
 */
export function scrollTopForWheel(
  metrics: ScrollMetrics,
  deltaY: number,
  deltaMode: number,
): number {
  const range = scrollableRange(metrics);
  return clamp(
    metrics.scrollTop + wheelDeltaPx(deltaY, deltaMode, metrics.clientHeight),
    Math.min(0, range),
    range,
  );
}

/** A wheel event's delta in pixels, whatever unit its device reports. */
export function wheelDeltaPx(deltaY: number, deltaMode: number, clientHeight: number): number {
  if (deltaMode === 1) return deltaY * WHEEL_LINE_PX;
  if (deltaMode === 2) return deltaY * Math.max(1, clientHeight);
  return deltaY;
}

// A position write leaves the range intact. Reuse the sample unless
// the scroller actually moved, without re-reading layout dimensions.
export function atScrollTop(metrics: ScrollMetrics, scrollTop: number): ScrollMetrics {
  return metrics.scrollTop === scrollTop ? metrics : { ...metrics, scrollTop };
}

export function readScrollMetrics(el: Element, scrollTop = el.scrollTop): ScrollMetrics {
  return {
    scrollTop,
    scrollHeight: el.scrollHeight,
    clientHeight: el.clientHeight,
  };
}
