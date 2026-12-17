// A relative scrollBy composes with a trackpad's in-flight travel, but on
// WebKit it also ends a native wheel or key animation. During that motion,
// keep the reading point by moving the start of the content in layout.
// At rest return the same distance to scrollTop through the surface owner.
import { createLifetime } from '../lifetime';
import { remainingShift } from './ledger';
import { inScrollbarGutter, navigationKeyScrollDelta } from './readerInput';
import { createScrollEndSynthesis } from './scrollEndSynthesis';
import type { ScrollDestination } from './types';
import { wheelConsumedBelow } from './wheelAttribution';

// An overlay scrollbar or a controller taking over a list must see the
// full range before it measures a destination in that list.
const layouts = new WeakMap<HTMLElement, () => void>();

export function settleScrollLayout(scroller: HTMLElement): void {
  layouts.get(scroller)?.();
}

export function resolveScrollDestination(scroller: HTMLElement, to: ScrollDestination): number {
  settleScrollLayout(scroller);
  return typeof to === 'number' ? to : to();
}

export function createScrollLayout(
  applyShift: (delta: number, el: HTMLElement, before: number) => void,
  onIdle?: () => void,
) {
  let viewport: HTMLElement | undefined;
  let motion: 'relative' | 'home' | undefined;
  let sawScroll = false;
  let lastTop = 0;
  let wheelTarget: number | undefined;
  let origin = 0;
  let content: HTMLElement | undefined;

  // One margin-free content box. The scroll range and the visible rows
  // move together. A transform would leave the old range scrollable.
  function reset(): number {
    const delta = -origin;
    if (content) content.style.marginTop = '';
    content = undefined;
    origin = 0;
    wheelTarget = undefined;
    return delta;
  }

  function settle(): void {
    motion = undefined;
    wheelTarget = undefined;
    if (viewport && origin) {
      const before = viewport.scrollTop;
      applyShift(reset(), viewport, before);
    }
  }

  const idle = createScrollEndSynthesis(() => {
    settle();
    if (sawScroll) onIdle?.();
    sawScroll = false;
  });

  // WebKit can deliver resize before the first step of a wheel or key
  // animation. Protect that step too. A gesture at an edge may produce
  // no scroll event. Arm the fallback without restarting the interval
  // measured from the last real scroll.
  function startMotion(kind: 'relative' | 'home' = 'relative'): void {
    motion = kind;
    idle.arm();
  }

  function attach(scroller: HTMLElement, onTouchStart?: () => void): () => void {
    viewport = scroller;
    layouts.set(scroller, settle);
    const life = createLifetime();
    const passive = { passive: true } as const;
    life.listen(scroller, 'scrollend', settle, passive);
    life.listen(scroller, 'wheel', (event) => {
      if (event.defaultPrevented || event.ctrlKey || !event.deltaY) return;
      const towardHeldStart = origin < 0 && event.deltaY < 0 && event.deltaMode === 0;
      if ((motion !== 'relative' || towardHeldStart) && wheelConsumedBelow(event, scroller)) return;
      if (sawScroll) idle.noteWheel(event);
      // Continuous input can reach physical zero after a prepend. Restore
      // the range before the next step, only when the last one has landed.
      // A second wheel notch may arrive halfway through the first animation.
      if (towardHeldStart && wheelTarget !== undefined && lastTop <= wheelTarget && lastTop < scroller.clientHeight) {
        settle();
      } else {
        wheelTarget = towardHeldStart ? lastTop + event.deltaY : undefined;
      }
      startMotion();
    }, passive);
    life.listen(scroller, 'keydown', (event) => {
      if (!navigationKeyScrollDelta(event, scroller)) return;
      if (event.key === 'Home' || event.key === 'End') settle();
      startMotion(event.key === 'Home' ? 'home' : 'relative');
    });
    life.listen(scroller, 'pointerdown', (event) => {
      if (origin && inScrollbarGutter(scroller, event)) settle();
    }, passive);
    life.listen(scroller, 'touchstart', () => {
      settle();
      idle.noteTouchStart();
      onTouchStart?.();
    }, passive);
    life.listen(scroller, 'touchend', idle.noteTouchEnd, passive);
    life.listen(scroller, 'touchcancel', idle.noteTouchEnd, passive);
    return () => {
      life.dispose();
      idle.cancel();
      sawScroll = false;
      settle();
      if (layouts.get(scroller) === settle) layouts.delete(scroller);
      viewport = undefined;
    };
  }

  // Programmatic scroll events can be trusted events too. The caller
  // compares against its write mirror, when it has one.
  function noteScroll(top: number, traveled: boolean): void {
    lastTop = top;
    sawScroll = true;
    idle.noteScroll();
    idle.arm();
    if (traveled) motion ??= 'relative';
    if (origin && top <= Math.max(0, origin)) settle();
  }

  // null means layout already applied the displacement. Otherwise the
  // writer takes the entire shift, including any earlier held distance.
  // A missing box means this placement belongs to the surface owner.
  function shift(box: HTMLElement | undefined, top: number, delta: number): number | null {
    // Home targets the start of the loaded content. A correction here
    // cancels the key animation or hides the destination above DOM zero.
    if (box && motion === 'home') return 0;
    if (!box || !motion || !viewport || top <= Math.max(0, origin - delta)) {
      return delta + reset();
    }
    origin -= delta;
    content = box;
    box.style.marginTop = origin ? `${origin}px` : '';
    return null;
  }

  return {
    attach, noteScroll, shift, settle,
    get origin() { return origin; },
    get touching() { return idle.touching; },
  };
}

// A virtual list passes the pre-layout mark to its scroll ledger. These
// surfaces measure displacement after any clamp, including at release.
export function createMeasuredScrollLayout(write: (el: HTMLElement, delta: number, before: number) => void) {
  return createScrollLayout((delta, el, before) => write(el, remainingShift(el, before, delta), before));
}
