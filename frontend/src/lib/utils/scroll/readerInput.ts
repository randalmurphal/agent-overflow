// The reader's own scroll input on a scroller, by the input events the
// intent machine reads (intent.ts): a wheel, a scroll key, a touch drag, a
// press on the scrollbar or a middle-button press. A scroll the app writes
// sends none of them, so they tell the reader's scrolls from the app's
// without reading where scrollTop is. A gesture a nested scroller takes
// (wheelAttribution.ts) is not the scroller's. Sideways input counts: it
// moves what the reader sees as much as a vertical one. A scroll a
// surface makes on the reader's behalf (a jump to a file, a comment, a
// section) is theirs too: the surface reports it (`reportReaderNavigation`).

import { inScrollbarGutter, navigationKeyScrollDelta, navigationKeyScrolls } from './intent';
import { touchDragConsumedBelow, wheelConsumedBelow } from './wheelAttribution';
import { createLifetime } from '../lifetime';

const SIDE_KEYS: ReadonlySet<string> = new Set(['ArrowLeft', 'ArrowRight']);
const NAVIGATION_EVENT = 'reader-navigation';

/** Reports a scroll a surface makes on the reader's behalf, from its
 * scroller, to whoever watches it. */
export function reportReaderNavigation(scroller: HTMLElement | null | undefined): void {
  scroller?.dispatchEvent(new Event(NAVIGATION_EVENT, { bubbles: true }));
}

/** Calls `onInput` at each scroll input of the reader, and each navigation
 * reported for them, inside the scroller
 * `scroller()` names, read from events that reach `host`, which holds it
 * (the scroller can be replaced while `host` stays). Returns the function
 * that stops watching. */
export function watchReaderScrollInput(host: HTMLElement, scroller: () => HTMLElement | null, onInput: () => void): () => void {
  let touch: { x: number; y: number } | null = null;
  const inside = (e: Event): HTMLElement | null => {
    const el = scroller();
    return el && e.target instanceof Node && el.contains(e.target) ? el : null;
  };
  const wheel = (e: WheelEvent) => {
    const el = inside(e);
    if (!el || e.ctrlKey || (e.deltaX === 0 && e.deltaY === 0)) return;
    if (e.deltaX === 0 && wheelConsumedBelow(e, el)) return;
    onInput();
  };
  const key = (e: KeyboardEvent) => {
    const el = inside(e);
    if (!el) return;
    if (SIDE_KEYS.has(e.key)) {
      if (!e.defaultPrevented && navigationKeyScrolls(e)) onInput();
    } else if (navigationKeyScrollDelta(e, el) !== 0) {
      onInput();
    }
  };
  const touchStart = (e: TouchEvent) => {
    const at = e.touches[0];
    touch = at && inside(e) ? { x: at.clientX, y: at.clientY } : null;
  };
  const touchMove = (e: TouchEvent) => {
    const el = inside(e);
    const at = e.touches[0];
    if (!el || !touch || !at) return;
    const dx = at.clientX - touch.x;
    const dy = at.clientY - touch.y;
    if (Math.abs(dx) <= 1 && Math.abs(dy) <= 1) return;
    touch = { x: at.clientX, y: at.clientY };
    if (Math.abs(dy) >= Math.abs(dx) && touchDragConsumedBelow(e.target, el, dy)) return;
    onInput();
  };
  const touchEnd = () => {
    touch = null;
  };
  const press = (e: PointerEvent) => {
    const el = inside(e);
    if (el && (e.button === 1 || (e.isPrimary !== false && inScrollbarGutter(el, e)))) onInput();
  };
  const navigation = (e: Event) => {
    if (inside(e)) onInput();
  };
  const life = createLifetime();
  life.listen(host, NAVIGATION_EVENT, navigation);
  life.listen(host, 'wheel', wheel, { passive: true });
  life.listen(host, 'keydown', key);
  life.listen(host, 'touchstart', touchStart, { passive: true });
  life.listen(host, 'touchmove', touchMove, { passive: true });
  life.listen(host, 'touchend', touchEnd, { passive: true });
  life.listen(host, 'touchcancel', touchEnd, { passive: true });
  life.listen(host, 'pointerdown', press, { passive: true });
  return life.dispose;
}
