// Synthetic `scrollend` for lists, clips and review threads. The callback
// fires once scroll events have been idle for SCROLL_END_IDLE_MS and no
// wheel gesture or touch is still holding the scroll open.

import { nowMs } from '../clock';
import { createLifetime } from '../lifetime';

// Matches upstream virtua's scrollend timing, which the app's snapshot
// persistence and the browser harness quiet-waits already assume.
export const SCROLL_END_IDLE_MS = 150;
// Wheel events landing 50–150ms after the last scroll event mean the
// gesture is still alive even though scroll events paused (dropped
// frames); hold the synthetic scrollend until it drains.
export const WHEEL_CONTINUATION_MIN_MS = 50;
export const WHEEL_CONTINUATION_MAX_MS = 150;

export interface ScrollEndSynthesis {
  readonly touching: boolean;
  /** A scroll event landed on the scroller. Call first in the handler:
   * the wheel continuation window measures from this time. */
  noteScroll(): void;
  /** Arm the idle timer if it is not already standing. */
  arm(): void;
  noteWheel(event: Pick<WheelEvent, 'ctrlKey' | 'deltaY'>): void;
  noteTouchStart(): void;
  /** Also handles touchcancel: a system gesture or context menu can end a
   * touch without touchend, and a stuck touch would hold the timer open
   * forever. */
  noteTouchEnd(): void;
  /** Clear the standing timer and the gesture flags. Called when the
   * scroller's listeners detach: a touchend or wheel landing while they are
   * off cannot be seen, so a flag kept across that gap could hold the next
   * scroller's scrollend open. A later scroll re-arms. */
  cancel(): void;
}

export function createScrollEndSynthesis(onScrollEnd: () => void): ScrollEndSynthesis {
  // Owns the idle timer; `cancel` releases it and a later scroll re-arms.
  const life = createLifetime();
  let timer: (() => void) | undefined;
  let wheeling = false;
  let touching = false;
  let lastScrollTime = 0;

  // Deadline pattern, not clear+set per event: scroll events arrive once
  // per frame per pane while the spring glides (165/s on a 165Hz panel),
  // and re-arming the timeout on each one churned Blink's timer heap with
  // a clearTimeout+setTimeout pair per event. One standing timer checks
  // how long ago the last scroll event landed and re-arms only for the
  // remainder, so a glide costs one timer per idle window while the
  // callback still fires the same ~150ms after the last event.
  function fire(): void {
    const remaining = SCROLL_END_IDLE_MS - (nowMs() - lastScrollTime);
    if (remaining > 0) {
      timer = life.timeout(fire, remaining);
      return;
    }
    if (wheeling || touching) {
      wheeling = false;
      timer = life.timeout(fire, SCROLL_END_IDLE_MS);
      return;
    }
    timer = undefined;
    onScrollEnd();
  }

  return {
    get touching() { return touching; },
    noteScroll() {
      lastScrollTime = nowMs();
    },
    arm() {
      timer ??= life.timeout(fire, SCROLL_END_IDLE_MS);
    },
    noteWheel(event) {
      // ctrlKey wheel is pinch-to-zoom, not scrolling.
      if (wheeling || event.ctrlKey || !event.deltaY) return;
      const sinceLastScroll = nowMs() - lastScrollTime;
      if (
        sinceLastScroll > WHEEL_CONTINUATION_MIN_MS &&
        sinceLastScroll < WHEEL_CONTINUATION_MAX_MS
      ) {
        wheeling = true;
      }
    },
    noteTouchStart() {
      touching = true;
    },
    noteTouchEnd() {
      touching = false;
    },
    cancel() {
      timer?.();
      timer = undefined;
      wheeling = false;
      touching = false;
    },
  };
}
