// Sub-row attribution for the ONE row that can span the viewport top.
//
// The engine compensates rows lying entirely above the viewport top: their
// growth moves the reading position by exactly the size delta, so an equal
// scroll shift makes it invisible. Rows at or below the top need no
// compensation — growth there pushes content down, which is what the eye
// expects.
//
// A row STRADDLING the top is neither. Part of it is above the reading
// position and part below, and the two halves need opposite responses:
// growth in the off-screen-above part shifts everything visible down by
// that amount; growth in the visible part is ordinary reflow. The engine
// only ever sees whole-row `[index, height]` pairs from the adapter's
// ResizeObserver, so it cannot tell the two apart and has historically
// compensated neither — leaving up to one row's worth of uncompensated
// shift whenever a tall row's off-screen head grows (late KaTeX, mermaid,
// a decoding image, or a width reflow re-wrapping the whole window).
//
// This module supplies the missing information by measuring the DOM, and
// it measures ROW-RELATIVE on purpose: the offset of an anchor element
// from the top of its OWN row. Rows are absolutely positioned at engine
// offsets, so a row's own position is a pure function of the engine's
// above-rows arithmetic — which is already exact. Anything that moves the
// anchor relative to its row top is, by construction, intra-row growth
// above the reading position and nothing else. That makes the two
// corrections independent and impossible to double-count.
//
// Failure is always safe. No hit, an anchor that is the row itself, or a
// detached anchor all yield "no information", and the engine falls back to
// the historical behavior of compensating nothing for that row.

/**
 * Marker attribute for containers whose descendant DOM nodes are reused across
 * distinct content items (such as Streamdown's index-keyed streaming tail).
 * `sampleReadingAnchor` rejects hits inside such containers instead of mistaking
 * node reassignment for intra-row growth above the reading point.
 */
export const READING_ANCHOR_UNSTABLE_ATTR = 'data-reading-anchor-unstable';
const READING_ANCHOR_UNSTABLE_SELECTOR = `[${READING_ANCHOR_UNSTABLE_ATTR}]`;

export interface ReadingAnchor {
  /** Scroll position in the same layout as the sampled element. */
  scrollTop: number;
  /** The mounted row element the anchor lives inside. */
  rowEl: HTMLElement;
  /** Size of the row when the anchor was sampled. */
  rowWidth: number;
  rowHeight: number;
  /** Deepest element painted at the viewport top. Always a strict
   *  descendant of `rowEl` — an anchor equal to the row carries no
   *  sub-row information, so sampling rejects it. */
  anchorEl: HTMLElement;
  /** `anchorEl` top minus `rowEl` top, in px, at sample time. */
  intraRowOffset: number;
  /** Distance from `anchorEl`'s top to the sampled reading point, in px. */
  offsetWithinAnchor: number;
  /** `anchorEl` height in px at sample time. */
  anchorHeight: number;
}

export interface ReadingAnchorDeps {
  /** The scroll container. */
  scroller: HTMLElement;
  /** The mounted row spanning the viewport top in the measured layout. */
  row: HTMLElement;
  scrollTop: number;
  previous: ReadingAnchor | null;
}

/** Keep a reading point in one coordinate system until its resize is measured. */
export function sampleReadingAnchor(deps: ReadingAnchorDeps): ReadingAnchor | null {
  const { scroller, row, scrollTop, previous } = deps;
  const rowRect = row.getBoundingClientRect();
  // A scroll or a new reply can expose changed layout before ResizeObserver.
  // Use the old bounds to decide whether the reader left the element.
  if (
    previous?.rowEl === row &&
    previous.rowHeight !== rowRect.height &&
    previous.anchorEl.isConnected &&
    readingAnchorContainsOffset(previous, scrollTop)
  ) return previous;

  const scrollerRect = scroller.getBoundingClientRect();
  if (scrollerRect.width <= 0 || scrollerRect.height <= 0) return null;

  // One px inside the content box: `clientTop` skips the border, and a hit
  // landing in the scroller's own padding resolves to no row, which
  // correctly yields null rather than a bogus anchor.
  const y = scrollerRect.top + scroller.clientTop + 1;
  // Horizontal center — row gutters and margins sit at the edges, where a
  // hit would resolve to the row wrapper instead of its content.
  const x = scrollerRect.left + scrollerRect.width / 2;

  const hit = document.elementFromPoint(x, y);
  if (!(hit instanceof HTMLElement)) return null;
  if (hit.closest(READING_ANCHOR_UNSTABLE_SELECTOR)) return null;

  if (hit === row || !row.contains(hit)) return null;

  const hitRect = hit.getBoundingClientRect();
  return {
    scrollTop,
    rowEl: row,
    rowWidth: rowRect.width,
    rowHeight: rowRect.height,
    anchorEl: hit,
    intraRowOffset: hitRect.top - rowRect.top,
    offsetWithinAnchor: y - hitRect.top,
    anchorHeight: hitRect.height,
  };
}

/** Would this scroll position still land in the element before the resize? */
export function readingAnchorContainsOffset(
  anchor: Pick<ReadingAnchor, 'scrollTop' | 'offsetWithinAnchor' | 'anchorHeight'>,
  scrollTop: number,
): boolean {
  const next = anchor.offsetWithinAnchor + (scrollTop - anchor.scrollTop);
  return next >= 0 && next < anchor.anchorHeight;
}

/**
 * How far the anchor moved within its own row since it was sampled — i.e.
 * how much of that row's growth landed above the reading position.
 *
 * Null when the anchor can no longer be measured (either element left the
 * DOM — a keyed re-render, a Streamdown block remount, the row scrolling
 * out of the mount window).
 */
export function measureReadingAnchorShift(
  anchor: ReadingAnchor,
): number | null {
  if (!anchor.anchorEl.isConnected || !anchor.rowEl.isConnected) return null;
  const row = anchor.rowEl.getBoundingClientRect();
  const hit = anchor.anchorEl.getBoundingClientRect();
  let shift = hit.top - row.top - anchor.intraRowOffset;
  // A narrower or wider pane can rewrap the paragraph under the reader.
  // Preserve progress through it so shortening it cannot hand the anchor
  // to the next element. At a fixed width, new text can grow below the reader.
  if (row.width !== anchor.rowWidth && anchor.anchorHeight > 0) {
    const progress = anchor.offsetWithinAnchor / anchor.anchorHeight;
    shift += progress * (hit.height - anchor.anchorHeight);
  }
  return Number.isFinite(shift) ? shift : null;
}
