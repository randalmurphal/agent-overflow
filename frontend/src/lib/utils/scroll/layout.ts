// A relative scrollBy composes with a trackpad's in-flight travel, but on
// WebKit it also ends a native wheel or key animation. During that motion,
// keep the reading point by moving the start of the content in layout.
// Return it through the surface writer on native scrollend or when the
// full range is needed. Time without events says nothing about travel
// still in the browser's queue.
import { createLifetime } from '../lifetime';
import { remainingShift, travelSinceLayout } from './ledger';
import { inScrollbarGutter, navigationKeyScrollDelta } from './readerInput';
import { wheelConsumedBelow } from './wheelAttribution';

export function createScrollLayout(
  applyShift: (delta: number, el: HTMLElement, before: number) => void,
  readbackTolerance = 0,
) {
  let viewport: HTMLElement | undefined;
  // A measurement can see native travel before the scroll event. Count
  // changes from the last observation, independently of input attribution.
  let observedTop: number | null = null;
  let motion: 'relative' | 'home' | undefined;
  let awaitingTravel = false;
  let touching = false;
  // Outstanding upward pixel input is a distance. An app write can
  // change every absolute offset before its scroll event arrives.
  let upwardRemaining: number | undefined;
  let origin = 0;
  let content: HTMLElement | undefined;

  // One margin-free content box. The scroll range and the visible rows
  // move together. A transform would leave the old range scrollable.
  function reset(): number {
    const delta = -origin;
    if (content) content.style.marginTop = '';
    content = undefined;
    origin = 0;
    upwardRemaining = undefined;
    return delta;
  }

  function settle(): void {
    motion = undefined;
    awaitingTravel = false;
    upwardRemaining = undefined;
    if (viewport && origin) {
      const before = viewport.scrollTop;
      applyShift(reset(), viewport, before);
    }
  }

  // A prepend can put the real start above scrollTop 0. A shrink can
  // leave space before it. Restore the range within one viewport, after
  // a complete wheel step. The next step can land before its wheel event.
  function needsRange(top: number, nextOrigin: number): boolean {
    const room = top - Math.max(0, nextOrigin);
    // A trackpad can request fractional pixels on a scroller that reads
    // back whole pixels. Require movement and every whole pixel requested.
    const landed = !awaitingTravel && upwardRemaining !== undefined && upwardRemaining < 1;
    return room <= 0 || (landed && viewport !== undefined && room < viewport.clientHeight);
  }

  function endTouch(): void {
    touching = false;
  }

  function attach(scroller: HTMLElement, onTouchStart?: () => void): () => void {
    viewport = scroller;
    const life = createLifetime();
    const passive = { passive: true } as const;
    life.listen(scroller, 'scrollend', () => {
      // A previous write can finish after a new wheel or key arrived.
      // That end belongs to the write until the reader has moved.
      if (!awaitingTravel) settle();
    }, passive);
    life.listen(scroller, 'wheel', (event) => {
      if (event.defaultPrevented || event.ctrlKey || !event.deltaY || wheelConsumedBelow(event, scroller)) return;
      // A resize can precede the first scroll event. Even a wheel at
      // the edge that produces no scrollend can safely stay in this frame.
      motion = 'relative';
      awaitingTravel = true;
      // A second notch can arrive before the first finishes.
      upwardRemaining = event.deltaMode === 0 && event.deltaY < 0
        ? (upwardRemaining ?? 0) - event.deltaY
        : undefined;
    }, passive);
    life.listen(scroller, 'keydown', (event) => {
      if (!navigationKeyScrollDelta(event, scroller)) return;
      if (event.key === 'Home' || event.key === 'End') settle();
      upwardRemaining = undefined;
      if (event.key === 'Home') {
        if (scroller.scrollTop > 0) motion = 'home';
      } else {
        motion = 'relative';
      }
      awaitingTravel = motion !== undefined;
    });
    life.listen(scroller, 'pointerdown', (event) => {
      if (motion && inScrollbarGutter(scroller, event)) settle();
    }, passive);
    life.listen(scroller, 'touchstart', () => {
      settle();
      touching = true;
      onTouchStart?.();
    }, passive);
    life.listen(scroller, 'touchend', endTouch, passive);
    life.listen(scroller, 'touchcancel', endTouch, passive);
    return () => {
      life.dispose();
      touching = false;
      settle();
      viewport = undefined;
    };
  }

  // Placements and their trusted scroll echoes never pay down a wheel step.
  function place(top: number | null): void {
    observedTop = top;
  }

  // A resize can shorten the range before either the measurement or the
  // scroll event runs. Only a change toward the start can be a shrink clamp.
  function observe(top: number): number {
    const before = observedTop;
    observedTop = top;
    if (before === null || Math.abs(top - before) <= readbackTolerance) return 0;
    const delta = viewport ? travelSinceLayout(viewport, before, top) : top - before;
    if (!delta) return 0;
    awaitingTravel = false;
    if (upwardRemaining !== undefined) upwardRemaining = Math.max(0, upwardRemaining + delta);
    return delta;
  }

  function handleScroll(top: number, publish?: (top: number, moved: boolean) => void): void {
    // A measurement alone can also see a clamp. Only input and
    // delivered scroll events start motion.
    const travel = observe(top);
    if (travel) motion ??= 'relative';
    // Save anchors while the event and the content still share a frame.
    publish?.(top, travel !== 0);
    if (motion === 'home' && top <= 0) motion = undefined;
    if (origin && needsRange(top, origin)) settle();
  }

  // null means layout already applied the displacement. Otherwise the
  // writer takes the entire shift, including any earlier held distance.
  // A missing box means this placement belongs to the surface owner.
  function shift(box: HTMLElement | undefined, top: number, delta: number): number | null {
    // Home targets the start of the loaded content. A correction here
    // cancels the key animation or hides the destination above DOM zero.
    if (box && motion === 'home') return 0;
    if (!box || !motion || !viewport || needsRange(top, origin - delta)) {
      return delta + reset();
    }
    origin -= delta;
    content = box;
    box.style.marginTop = origin ? `${origin}px` : '';
    return null;
  }

  return {
    attach, place, observe, handleScroll, shift, settle,
    get top() { return observedTop; },
    get origin() { return origin; },
    get touching() { return touching; },
  };
}

// A virtual list passes the pre-layout mark to its scroll ledger. These
// surfaces measure displacement after any clamp, including at release.
export function createMeasuredScrollLayout(write: (el: HTMLElement, delta: number, before: number) => void) {
  return createScrollLayout((delta, el, before) => write(el, remainingShift(el, before, delta), before));
}
