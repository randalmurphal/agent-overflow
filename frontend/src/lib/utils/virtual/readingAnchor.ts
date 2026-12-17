import { caretAt } from '../findReadingEdge';
import type { ReadingReference, VirtualEngine } from './engine';

// For the one row spanning the viewport top, measure movement relative to
// its own top. The engine already accounts for changes in preceding rows.
// Keep the sampled layout until ResizeObserver can compare it with the new
// one, including when a scroll event arrives between them.

// Pick the row and its block at the same inset across fractional row edges.
const READING_INSET = 1;
// Row wrappers have no padding or border. Allow subpixel rounding
// between the layout rectangle and the observer's content box.
const ROW_ROUNDING_PX = 0.5;

// The streaming tail can reuse a node for a different block.
export const READING_ANCHOR_UNSTABLE_ATTR = 'data-reading-anchor-unstable';
const READING_ANCHOR_UNSTABLE_SELECTOR = `[${READING_ANCHOR_UNSTABLE_ATTR}]`;
// A diagram or display formula replaces its contents as a unit. Its host
// survives the swap and can keep a reading point inside the placeholder.
const REFLOW_ATTR = 'data-reading-anchor-reflow';
const ANCHOR_SCOPE = `${READING_ANCHOR_UNSTABLE_SELECTOR},[${REFLOW_ATTR}]`;

interface ReadingBlock {
  el: HTMLElement;
  /** Distance from the row top in the sampled layout. */
  top: number;
  height: number;
}

interface ReadingRow {
  rowEl: HTMLElement;
  /** The engine's pre-resize position inside this row. */
  rowDepth: number;
}

interface ReadingAnchor extends ReadingRow {
  rowWidth: number;
  /** Height at the last hit test, used to invalidate the sample. */
  sampledHeight: number;
  /** Actual hit-test position inside the row, including the one pixel inset. */
  point: number;
  /** Visible distance below the reading point. */
  room: number;
  block: ReadingBlock;
  above: ReadingBlock | null;
}

export interface ReadingAnchorDeps {
  scroller: HTMLElement;
  row: HTMLElement;
  rowDepth: number;
  rowRect: DOMRectReadOnly;
}

/** Keep the last reading point until the engine has measured the layout
 * that a new hit test would see. The row alone still locates a reader
 * over padding or a block whose contents are being replaced. */
export function createReadingTracker(
  engine: VirtualEngine,
  rows: ReadonlyMap<number, HTMLElement>,
  indices: WeakMap<Element, number>,
) {
  let point: ReadingAnchor | (ReadingRow & { block: null }) | undefined;

  function clear(): void {
    point = undefined;
  }

  // Resolve after any prepend. A page jump can leave the old line
  // entirely outside the viewport, where it no longer needs protection.
  function referenceIndex(edge: number): number | undefined {
    if (!point) return;
    const index = indices.get(point.rowEl);
    if (index === undefined || engine.getItemOffset(index) + point.rowDepth >= edge + engine.getViewportSize()) return;
    return index;
  }

  function sample(scroller: HTMLElement, edge: number, layoutChanged: boolean): void {
    const index = engine.findItemIndex(edge + READING_INSET);
    const row = rows.get(index);
    if (!row || !engine.isMeasuredAt(index)) return clear();
    const depth = edge - engine.getItemOffset(index);
    const height = engine.sizeAt(index);
    if (depth + READING_INSET < 0 || depth + READING_INSET >= height) return clear();
    if (
      !layoutChanged && point?.block && point.rowEl === row && point.rowDepth === depth &&
      point.sampledHeight === height && point.block.el.isConnected
    ) return;

    // Wheel travel can cross a whole short row before its resize arrives.
    // Only inspect rows crossed within the visible part of this gesture.
    const until = referenceIndex(edge);
    if (until !== undefined) {
      for (let i = index + 1; i < until; i++) {
        const crossed = rows.get(i);
        if (crossed && engine.isMeasuredAt(i) &&
          Math.abs(crossed.getBoundingClientRect().height - engine.sizeAt(i)) > ROW_ROUNDING_PX) return;
      }
    }
    const rowRect = row.getBoundingClientRect();
    if (Math.abs(rowRect.height - height) > ROW_ROUNDING_PX) return;
    point = sampleReadingAnchor({ scroller, row, rowDepth: depth, rowRect })
      ?? { rowEl: row, rowDepth: depth, block: null };
  }

  function reference(edge: number): ReadingReference | undefined {
    const index = referenceIndex(edge);
    if (index === undefined) return;
    const anchor = point;
    return { index, measureShift: depth => anchor?.block ? measureReadingAnchorShift(anchor, depth) ?? 0 : 0 };
  }

  function nestedScroll(target: EventTarget | null): void {
    if (point?.block && target instanceof Node && target.contains(point.block.el)) clear();
  }

  return { sample, reference, clear, nestedScroll };
}

// Include the margin even when sampling on the first line. An upward
// scroll can enter it before the next scroll event reaches the page.
function blockBefore(block: HTMLElement, top: number) {
  let before = block.previousSibling;
  while (before && !(before instanceof Element)) {
    if (before instanceof Text && /\S/.test(before.data)) return null;
    before = before.previousSibling;
  }
  if (!(before instanceof HTMLElement)) return null;
  const box = before.getBoundingClientRect();
  if (box.height <= 0 || box.bottom > top) return null;
  return { el: before, box };
}

// Margins hit the parent, whose top can stay fixed while every visible
// paragraph moves. Ask the browser for the nearby caret and check just the
// two adjacent blocks, even in a message with thousands of paragraphs.
function blockAfterGap(hit: HTMLElement, x: number, y: number, bottom: number) {
  if (!hit.firstElementChild?.nextElementSibling) return null;
  const caret = caretAt(x, y);
  if (!caret || !hit.contains(caret.node)) return null;
  let child: Node | null = caret.node === hit ? hit.childNodes.item(caret.offset) : caret.node;
  while (child && child.parentNode !== hit) child = child.parentNode;
  if (!(child instanceof HTMLElement)) return null;

  const rect = child.getBoundingClientRect();
  const next = rect.bottom <= y ? child.nextElementSibling : child;
  if (!(next instanceof HTMLElement) || next.hasAttribute(READING_ANCHOR_UNSTABLE_ATTR)) return null;
  const box = next === child ? rect : next.getBoundingClientRect();
  if (box.top <= y || box.top >= bottom || box.height <= 0 || x < box.left || x >= box.right) return null;
  const before = blockBefore(next, box.top);
  return before && before.box.bottom <= y ? { anchorEl: next, box, before } : null;
}

/** Hit test in the row box the adapter matched to the measured layout. */
export function sampleReadingAnchor(deps: ReadingAnchorDeps): ReadingAnchor | null {
  const { scroller, row, rowDepth, rowRect } = deps;
  const scrollerRect = scroller.getBoundingClientRect();
  if (scrollerRect.width <= 0 || scrollerRect.height <= 0) return null;

  // One px inside the content box: `clientTop` skips the border, and a hit
  // landing in the scroller's own padding resolves to no row, which
  // correctly yields null rather than a bogus anchor.
  const y = scrollerRect.top + scroller.clientTop + READING_INSET;
  // WebKit can use a wide, clipped scroller to tile a narrow timeline.
  // Sample the visible part of the row, clear of the gutters on either side.
  const left = Math.max(0, scrollerRect.left, rowRect.left);
  const right = Math.min(window.innerWidth, scrollerRect.right, rowRect.right);
  if (left >= right) return null;
  const x = (left + right) / 2;

  const target = document.elementFromPoint(x, y);
  if (!target) return null;
  const host = target.closest(ANCHOR_SCOPE);
  if (host?.closest(READING_ANCHOR_UNSTABLE_SELECTOR)) return null;
  const hit = host ?? target;
  if (!(hit instanceof HTMLElement) || !row.contains(hit)) return null;

  const bottom = Math.min(scrollerRect.bottom, window.innerHeight);
  const gap = host ? null : blockAfterGap(hit, x, y, bottom);
  const anchorEl = gap?.anchorEl ?? hit;
  if (anchorEl === row) return null;
  const hitRect = gap?.box ?? anchorEl.getBoundingClientRect();
  const before = gap?.before ?? blockBefore(anchorEl, hitRect.top);
  // We already checked this sibling to find the gap. Its top separates
  // growth inside it from movement of both blocks due to an earlier resize.
  const above = before && x >= before.box.left && x < before.box.right
    && !before.el.hasAttribute(READING_ANCHOR_UNSTABLE_ATTR)
    ? { el: before.el, top: before.box.top - rowRect.top, height: before.box.height }
    : null;
  return {
    rowEl: row,
    rowWidth: rowRect.width,
    sampledHeight: rowRect.height,
    rowDepth,
    point: y - rowRect.top,
    room: bottom - y,
    block: { el: anchorEl, top: hitRect.top - rowRect.top, height: hitRect.height },
    above,
  };
}

/** Consume movement within the row. The engine accounts for earlier rows. */
export function measureReadingAnchorShift(
  anchor: ReadingAnchor,
  rowDepth = anchor.rowDepth,
): number | null {
  // Work in the old row's frame. Releasing a held margin can change
  // scrollTop by a whole page without changing the reader's position.
  const point = anchor.point + (rowDepth - anchor.rowDepth);
  const { rowEl, above } = anchor;
  const block = above && point < above.top + above.height ? above : anchor.block;
  if (!rowEl.isConnected || !rowEl.contains(block.el)) return null;

  const row = rowEl.getBoundingClientRect();
  const hit = block.el.getBoundingClientRect();
  const within = point - block.top;
  const replaced = block.el.hasAttribute(REFLOW_ATTR);
  let shift = hit.top - row.top - block.top;
  // Use the bottom of a block the reader has passed or a placeholder
  // with visible text below it. Inside a rewrap or a taller placeholder
  // keep proportional progress. Ordinary appends can grow below the point.
  if (within >= block.height || (within >= 0 && replaced && block.height - within <= anchor.room)) {
    shift += hit.height - block.height;
  } else if (within > 0 && (row.width !== anchor.rowWidth || replaced)) {
    shift += within / block.height * (hit.height - block.height);
  }
  if (!Number.isFinite(shift)) return null;

  // Another change can land before the next hit test. Count only movement
  // since this measurement, even if the next sample has to wait.
  anchor.rowWidth = row.width;
  anchor.rowDepth = rowDepth + shift;
  anchor.point = point + shift;
  anchor.block = { el: block.el, top: hit.top - row.top, height: hit.height };
  anchor.above = null;
  return shift;
}
