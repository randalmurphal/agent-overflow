// Attributes a scroll gesture to the scroller that actually consumes it.
//
// The intent machine binds its listeners on its own scroll element, but
// wheel and touch events bubble, so a gesture originating inside a nested
// overflow box (command output, subagent children, an activity run's clip)
// arrives at the outer machine indistinguishable from one aimed at the
// outer pane. Treating that as "the user left the bottom" is wrong twice
// over: the outer pane never moved, and the user is reading something
// inside the row, not leaving the conversation.
//
// A nested box opts in through the `nestedScroll` action. On each gesture
// the machine walks target -> its own boundary, and the FIRST registered
// scroller that can still move in the gesture's direction owns the event.
// Nothing registered can consume it -> the event belongs to the boundary,
// and native scroll chaining takes it there.
//
// Deliberately a registry rather than a computed-style measurement: wheel
// handling runs while layout is dirty mid-stream, and `getComputedStyle`
// on every ancestor of every wheel event would force reflows at gesture
// rate. Geometry reads stay confined to explicitly marked elements —
// usually zero or one per gesture.

import type { ScrollMetrics } from './types';

// Sub-pixel slack. A scroller resting at its exact top can report a
// scrollTop of 0.4 after a fractional-DPI layout pass; treating that as
// "can still scroll up" would trap the gesture in a box that looks pinned
// to the user.
const CONSUME_EPSILON_PX = 0.5;

interface NestedScrollerRegistration {
  count: number;
  canConsume?: (delta: number) => boolean;
}

// Refcounted: see `registerNestedScroller`. Weakly keyed so a removed
// element cannot pin itself here through a leaked release fn.
const nestedScrollers = new WeakMap<Element, NestedScrollerRegistration>();

/**
 * Can `el` still move in this direction (or is it actively elastic-bouncing
 * past that edge on macOS WKWebView)? `delta` uses wheel sign conventions:
 * negative scrolls toward earlier content (up), positive toward later content
 * (down).
 *
 * Exported for the one surface that answers this question about an element
 * that is NOT its ancestor: an overlay scrollbar sits beside the scroller it
 * drives (`components/shared/OverlayScrollbar.svelte`), so the walk below can
 * never find it, and both places must agree on where an edge is — that is
 * what decides whether a gesture chains out.
 */
export function canConsumeMetricsDelta(metrics: ScrollMetrics, delta: number): boolean {
  if (delta < 0) {
    return metrics.scrollTop > CONSUME_EPSILON_PX || metrics.scrollTop < -CONSUME_EPSILON_PX;
  }
  const max = metrics.scrollHeight - metrics.clientHeight;
  if (max <= CONSUME_EPSILON_PX) return false;
  return max - metrics.scrollTop > CONSUME_EPSILON_PX || metrics.scrollTop > max + CONSUME_EPSILON_PX;
}

export function canConsumeDelta(el: Element, delta: number): boolean {
  if (delta < 0) {
    const top = el.scrollTop;
    return top > CONSUME_EPSILON_PX || top < -CONSUME_EPSILON_PX;
  }
  const max = el.scrollHeight - el.clientHeight;
  if (max <= CONSUME_EPSILON_PX) return false;
  const top = el.scrollTop;
  return max - top > CONSUME_EPSILON_PX || top > max + CONSUME_EPSILON_PX;
}

/**
 * First registered nested scroller strictly between `target` and `boundary`
 * that can absorb `delta`, or null when the gesture chains to `boundary`.
 */
export function findConsumingNestedScroller(
  target: EventTarget | null,
  boundary: Element,
  delta: number,
): Element | null {
  if (delta === 0) return null;
  let cur: Element | null = target instanceof Element ? target : null;
  while (cur && cur !== boundary) {
    const entry = nestedScrollers.get(cur);
    if (entry && entry.count > 0) {
      const consumes = entry.canConsume ? entry.canConsume(delta) : canConsumeDelta(cur, delta);
      if (consumes) return cur;
    }
    cur = cur.parentElement;
  }
  return null;
}

/**
 * True when a registered scroller strictly between `target` and `boundary`
 * can absorb this gesture — meaning `boundary` will not move and its intent
 * machine should ignore the event.
 *
 * Returns false once the walk reaches `boundary` (or leaves the tree without
 * finding it), so a gesture at a nested scroller's own edge chains outward
 * and the outer machine reacts normally. That chaining is load-bearing:
 * browsing up out of a nested box has to reach the pane.
 */
export function scrollDeltaConsumedBelow(
  target: EventTarget | null,
  boundary: Element,
  delta: number,
): boolean {
  return findConsumingNestedScroller(target, boundary, delta) !== null;
}

/** `scrollDeltaConsumedBelow` for a wheel event. */
export function wheelConsumedBelow(e: WheelEvent, boundary: Element): boolean {
  return scrollDeltaConsumedBelow(e.target, boundary, e.deltaY);
}

/**
 * `scrollDeltaConsumedBelow` for a touch drag. `dy` is the finger's own
 * movement, which runs opposite to the content: a finger moving DOWN pulls
 * earlier content into view, the same direction as a negative wheel delta.
 */
export function touchDragConsumedBelow(
  target: EventTarget | null,
  boundary: Element,
  dy: number,
): boolean {
  return scrollDeltaConsumedBelow(target, boundary, -dy);
}

/**
 * Register an element as a nested scroller. Returns its unregister fn.
 *
 * Refcounted, and each lease releases only itself. One element can be
 * registered more than once — two actions on the same node, or an action plus
 * a direct registration — and an unconditional delete would let the first
 * release unregister a scroller the second still needs, silently handing its
 * wheel events to the outer surface. Releasing twice is a no-op for the same
 * reason: it must not drop someone else's count.
 */
export function registerNestedScroller(
  el: Element,
  canConsume?: (delta: number) => boolean,
): () => void {
  const existing = nestedScrollers.get(el);
  if (existing) {
    existing.count += 1;
    if (canConsume) existing.canConsume = canConsume;
  } else {
    nestedScrollers.set(el, { count: 1, canConsume });
  }
  let released = false;
  return () => {
    if (released) return;
    released = true;
    const current = nestedScrollers.get(el);
    if (!current) return;
    current.count -= 1;
    if (current.count <= 0) {
      nestedScrollers.delete(el);
    } else if (canConsume && current.canConsume === canConsume) {
      current.canConsume = undefined;
    }
  };
}

/**
 * Svelte action marking a scrollable box as a nested scroller. Apply to any
 * element with its own `overflow-y: auto|scroll` that sits inside a
 * controller-owned scroll surface.
 */
export function nestedScroll(node: HTMLElement) {
  const release = registerNestedScroller(node);
  return { destroy: release };
}
