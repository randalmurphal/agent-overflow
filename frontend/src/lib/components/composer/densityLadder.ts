// Measured density ladders for single-row control strips (the composer
// toolbar, the activity rail). A ladder is an ordered list of rungs from
// roomiest to densest; CSS keyed on the element's `data-density` hides
// what each rung gives up, and the cheapest rung whose content fits the
// element's width wins. Forcing each rung for its read lets a denser
// strip expand again the moment the roomier content fits.

import { createAnimationFrameBatcher } from '../../utils/animationFrameBatcher';
import { createLifetime } from '../../utils/lifetime';

const OVERFLOW_EPSILON_PX = 1;
const densityFrameBatcher = createAnimationFrameBatcher('density-ladder', 'before-dom-update');

export function measureDensity<T extends string>(el: HTMLElement, rungs: readonly T[]): T {
  const previous = el.dataset.density;
  const kept = (rungs as readonly string[]).includes(previous ?? '') ? (previous as T) : rungs[0];
  const availableWidth = el.clientWidth;
  // No layout: nothing to measure.
  if (availableWidth <= 0) return kept;
  // clientWidth includes the element's own padding, so a strip in a
  // container with no width still reads as wide as its padding. No rung
  // fits there and none is on screen. clientWidth is rounded and the
  // padding is not, so under a pixel of room is none.
  const style = getComputedStyle(el);
  const padding = (parseFloat(style.paddingLeft) || 0) + (parseFloat(style.paddingRight) || 0);
  if (availableWidth - padding < OVERFLOW_EPSILON_PX) return kept;
  // Outer box and trailing chrome padding/border are uniform across non-final
  // density rungs; compute them once, at the first rung probed.
  let boxMeasured = false;
  let hasLayout = false;
  let boxLeft = 0;
  let contentEnd = 0;

  const fits = (): boolean => {
    if (el.scrollWidth > availableWidth + OVERFLOW_EPSILON_PX) return false;
    if (!boxMeasured) {
      boxMeasured = true;
      const box = el.getBoundingClientRect();
      hasLayout = box.width > 0;
      if (hasLayout) {
        boxLeft = box.left;
        contentEnd = box.right
          - (parseFloat(style.paddingRight) || 0)
          - (parseFloat(style.borderRightWidth) || 0);
      }
    }
    // No layout (a DOM without one): scrollWidth was the whole read.
    if (!hasLayout) return true;
    // A row's children can run past its content box into its inline-end
    // padding without scrollWidth passing clientWidth, so the row read as
    // fitting while its last control sat on the padding (Send 9px off its
    // column at a 360px phone width). Measure the children's end against
    // the content box as well.
    return boxesEnd(el.children, boxLeft) <= contentEnd + OVERFLOW_EPSILON_PX;
  };

  // Fast path: when the element is already at the roomiest rung and fits,
  // avoid mutating `dataset.density` at all (zero style invalidation).
  if (previous === rungs[0] && fits()) {
    return rungs[0];
  }

  // Restore the attribute afterward; Svelte remains the final owner.
  const startIndex = previous === rungs[0] ? 1 : 0;
  let result: T = rungs[rungs.length - 1];
  for (let i = startIndex; i < rungs.length - 1; i += 1) {
    const rung = rungs[i];
    el.dataset.density = rung;
    if (fits()) {
      result = rung;
      break;
    }
  }
  if (el.dataset.density !== previous) {
    if (previous === undefined) delete el.dataset.density;
    else el.dataset.density = previous;
    // Probing forced layout at the last candidate. Restore the layout
    // too, before a later resize observer can sample that temporary box.
    void el.offsetHeight;
  }
  return result;
}

// The furthest right edge of the boxes that `elements` lay out in their
// row, starting from `end`. An element with no box (`display: none`,
// `hidden`) occupies no space; getBoundingClientRect reports it at the
// window's origin, which lies past every edge of a row scrolled wholly left
// of the window. A `display: contents` element has no box either, but its
// children are laid out in the row, so they are measured in its place.
function boxesEnd(elements: HTMLCollection, end: number): number {
  for (const element of elements) {
    if (element.getClientRects().length > 0) {
      end = Math.max(end, element.getBoundingClientRect().right);
    } else if (getComputedStyle(element).display === 'contents') {
      end = boxesEnd(element.children, end);
    }
  }
  return end;
}

/**
 * Keeps a strip's rung current. `read` picks the rung; `apply` hands it to
 * the owner that writes `data-density`.
 *
 * The read runs inside the ResizeObserver delivery, on the layout the
 * browser is about to paint. A frame callback reads the layout between two
 * frames, and a width that exists only there (a pane changing its place in
 * the strip inside the frame) is never reported as a resize, so a rung read
 * from it would stay. The element's own box covers container resizes; one
 * observed entry per direct child covers every control whose rendered
 * width moves (a meter growing a digit, a count ticking up). A text beat
 * that moves no width delivers nothing.
 *
 * The write is queued for the next frame. A write inside the delivery
 * changes the strip's height while ancestor observers are being delivered,
 * and WebView2 drops the remaining notifications as a ResizeObserver loop.
 *
 * The first read, and the read after a child mounts or unmounts, have no
 * delivery to run in. They run in the frame callback so the next paint has
 * their rung, and a delivery in the same frame reads again: the element's
 * first observation, or the one a child list change asks for by observing
 * the element again.
 *
 * With watchLabels, a label hidden by the current rung can also trigger
 * a new fit when its text changes without resizing a visible child.
 *
 * Returns the disposer.
 */
export function watchDensity<T extends string>(
  el: HTMLElement,
  read: () => T,
  apply: (value: T) => void,
  { watchLabels = false } = {},
): () => void {
  let frame = 0;
  // The rung of the last delivered layout, until its frame applies it.
  let delivered: T | undefined;
  const run = (): void => {
    const next = delivered ?? read();
    delivered = undefined;
    apply(next);
  };
  const schedule = (): void => {
    if (typeof requestAnimationFrame === 'undefined') {
      run();
      return;
    }
    if (frame) return;
    frame = densityFrameBatcher.request(() => {
      frame = 0;
      run();
    });
  };
  const life = createLifetime();
  life.add(() => {
    if (frame) densityFrameBatcher.cancel(frame);
  });
  schedule();
  const sizes = typeof ResizeObserver === 'undefined'
    ? undefined
    : life.observe(new ResizeObserver(() => {
        delivered = read();
        schedule();
      }), el);
  const observeChildren = (): void => {
    if (!sizes) return;
    for (const child of el.children) sizes.observe(child);
  };
  observeChildren();
  if (typeof MutationObserver !== 'undefined') {
    life.observe(new MutationObserver(() => {
      // The delivered rung was read with the old children. Observing an
      // element a second time delivers nothing in Chromium, so drop the
      // observation first: the frame that reads the new children then
      // ends with a delivery even when a removal resized nothing.
      delivered = undefined;
      sizes?.unobserve(el);
      sizes?.observe(el);
      observeChildren();
      schedule();
    }), el, { childList: true, subtree: watchLabels, characterData: watchLabels });
  }
  return life.dispose;
}
