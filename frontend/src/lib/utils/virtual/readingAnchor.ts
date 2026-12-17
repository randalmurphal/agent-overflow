import { caretAt } from '../findReadingEdge';

// For the one row spanning the viewport top, measure movement relative to
// its own top. The engine already accounts for changes in preceding rows.
// Keep the sampled layout until ResizeObserver can compare it with the new
// one, including when a scroll event arrives between them.

// The streaming tail can reuse a node for a different block.
export const READING_ANCHOR_UNSTABLE_ATTR = 'data-reading-anchor-unstable';
const READING_ANCHOR_UNSTABLE_SELECTOR = `[${READING_ANCHOR_UNSTABLE_ATTR}]`;
// A diagram or display formula replaces its contents as a unit. Its host
// survives the swap and can keep a reading point inside the placeholder.
const REFLOW_ATTR = 'data-reading-anchor-reflow';
const ANCHOR_SCOPE = `${READING_ANCHOR_UNSTABLE_SELECTOR},[${REFLOW_ATTR}]`;

export interface ReadingAnchor {
  /** Scroll position in the same layout as the sampled element. */
  scrollTop: number;
  /** The mounted row element the anchor lives inside. */
  rowEl: HTMLElement;
  /** Size of the row when the anchor was sampled. */
  rowWidth: number;
  rowHeight: number;
  /** Element at the reading point or the block just below a gap. */
  anchorEl: HTMLElement;
  /** `anchorEl` top minus `rowEl` top, in px, at sample time. */
  intraRowOffset: number;
  /** Distance from the element top to the reading point. Negative in a leading gap. */
  offsetWithinAnchor: number;
  /** The gap above the block belongs to it while scrolling across its edge. */
  leadingGap: number;
  /** `anchorEl` height in px at sample time. */
  anchorHeight: number;
  /** A whole-block replacement can preserve the text below its visible end. */
  keepBottom: boolean;
}

export interface ReadingAnchorDeps {
  /** The scroll container. */
  scroller: HTMLElement;
  /** The mounted row spanning the viewport top in the measured layout. */
  row: HTMLElement;
  scrollTop: number;
  previous: ReadingAnchor | null;
}

// Include the margin even when sampling on the first line. An upward
// scroll can enter it before the next scroll event reaches the page.
function gapBefore(block: HTMLElement, top: number): number {
  let before = block.previousSibling;
  while (before && !(before instanceof Element)) {
    if (before instanceof Text && /\S/.test(before.data)) return 0;
    before = before.previousSibling;
  }
  const box = before?.getBoundingClientRect();
  return box && box.height > 0 ? Math.max(0, top - box.bottom) : 0;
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
  const leadingGap = gapBefore(next, box.top);
  return box.top - y <= leadingGap ? { anchorEl: next, box, leadingGap } : null;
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
  return {
    scrollTop,
    rowEl: row,
    rowWidth: rowRect.width,
    rowHeight: rowRect.height,
    anchorEl,
    intraRowOffset: hitRect.top - rowRect.top,
    offsetWithinAnchor: y - hitRect.top,
    leadingGap: gap?.leadingGap ?? gapBefore(anchorEl, hitRect.top),
    anchorHeight: hitRect.height,
    keepBottom: host !== null && hitRect.bottom <= bottom,
  };
}

/** Would this scroll position still land in the element before the resize? */
export function readingAnchorContainsOffset(
  anchor: Pick<ReadingAnchor, 'scrollTop' | 'offsetWithinAnchor' | 'anchorHeight' | 'leadingGap'>,
  scrollTop: number,
): boolean {
  const next = anchor.offsetWithinAnchor + (scrollTop - anchor.scrollTop);
  return next >= -anchor.leadingGap && next < anchor.anchorHeight;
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
  // Keep the first stable text under a replaced block in place. For a
  // viewport filled by that block, keep progress as for rewrapped prose.
  // Ordinary appends can grow below the reading point.
  if (anchor.keepBottom) {
    shift += hit.height - anchor.anchorHeight;
  } else if (
    anchor.offsetWithinAnchor > 0 && anchor.anchorHeight > 0 &&
    (row.width !== anchor.rowWidth || anchor.anchorEl.hasAttribute(REFLOW_ATTR))
  ) {
    const progress = anchor.offsetWithinAnchor / anchor.anchorHeight;
    shift += progress * (hit.height - anchor.anchorHeight);
  }
  return Number.isFinite(shift) ? shift : null;
}
