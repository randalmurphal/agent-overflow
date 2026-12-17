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
  let moving = false;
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
    moving = false;
    wheelTarget = undefined;
    if (viewport && origin) {
      const before = viewport.scrollTop;
      applyShift(reset(), viewport, before);
    }
  }

  const idle = createScrollEndSynthesis(() => {
    settle();
    onIdle?.();
  });

  function attach(scroller: HTMLElement): () => void {
    viewport = scroller;
    layouts.set(scroller, settle);
    const life = createLifetime();
    const passive = { passive: true } as const;
    life.listen(scroller, 'scrollend', settle, passive);
    life.listen(scroller, 'wheel', (event) => {
      idle.noteWheel(event);
      // Continuous input can reach physical zero after a prepend. Restore
      // the range before the next step, only when the last one has landed.
      // A second wheel notch may arrive halfway through the first animation.
      if (origin >= 0 || event.ctrlKey || event.deltaY >= 0 || event.deltaMode !== 0) {
        wheelTarget = undefined;
        return;
      }
      if (wheelTarget !== undefined && lastTop <= wheelTarget && lastTop < scroller.clientHeight
        && !wheelConsumedBelow(event, scroller)) {
        settle();
      } else {
        wheelTarget = lastTop + event.deltaY;
      }
    }, passive);
    life.listen(scroller, 'keydown', (event) => {
      if (origin && (event.key === 'Home' || event.key === 'End') && navigationKeyScrollDelta(event, scroller)) {
        settle();
      }
    });
    life.listen(scroller, 'pointerdown', (event) => {
      if (origin && inScrollbarGutter(scroller, event)) settle();
    }, passive);
    life.listen(scroller, 'touchstart', () => {
      settle();
      idle.noteTouchStart();
    }, passive);
    life.listen(scroller, 'touchend', idle.noteTouchEnd, passive);
    life.listen(scroller, 'touchcancel', idle.noteTouchEnd, passive);
    return () => {
      life.dispose();
      idle.cancel();
      settle();
      if (layouts.get(scroller) === settle) layouts.delete(scroller);
      viewport = undefined;
    };
  }

  // Programmatic scroll events can be trusted events too. The caller
  // compares against its write mirror, when it has one.
  function noteScroll(top: number, traveled: boolean): void {
    lastTop = top;
    idle.noteScroll();
    idle.arm();
    if (traveled) moving = true;
    if (origin && top <= Math.max(0, origin)) settle();
  }

  // null means layout already applied the displacement. Otherwise the
  // writer takes the entire shift, including any earlier held distance.
  // A missing box means this placement belongs to the surface owner.
  function shift(box: HTMLElement | undefined, top: number, delta: number): number | null {
    if (!box || !moving || !viewport || top <= Math.max(0, origin - delta)) {
      return delta + reset();
    }
    origin -= delta;
    content = box;
    box.style.marginTop = origin ? `${origin}px` : '';
    return null;
  }

  return { attach, noteScroll, shift, settle, get origin() { return origin; } };
}

// A virtual list passes the pre-layout mark to its scroll ledger. These
// surfaces measure displacement after any clamp, including at release.
export function createMeasuredScrollLayout(write: (el: HTMLElement, delta: number, before: number) => void) {
  return createScrollLayout((delta, el, before) => write(el, remainingShift(el, before, delta), before));
}
