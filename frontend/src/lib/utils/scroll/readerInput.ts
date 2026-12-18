// The reader's own scroll input on a scroller, by the input events the
// intent machine reads (intent.ts): a wheel, a scroll key, a touch drag, a
// press on the scrollbar or a middle-button press. A scroll the app writes
// sends none of them, so they tell the reader's scrolls from the app's
// without reading where scrollTop is. A gesture a nested scroller takes
// (wheelAttribution.ts) is not the scroller's. Sideways input counts: it
// moves what the reader sees as much as a vertical one. A scroll a
// surface makes on the reader's behalf (a jump to a file, a comment, a
// section) is theirs too: the surface reports it (`reportReaderNavigation`).

import { canConsumeDelta, findConsumingNestedScroller, scrollDeltaConsumedBelow, touchDragConsumedBelow, wheelConsumedBelow } from './wheelAttribution';
import { createStore } from '../store.svelte';
import { isMacPlatform } from '../platform';
import { createLifetime, type Lifetime } from '../lifetime';
import { nowMs } from '../clock';

// WebKit can report scroll before wheel. The same interval that pairs input
// to travel must also withhold a competing follow write.
export const GESTURE_SESSION_GAP_MS = 160;

type Travel = { delta: number; distFromBottom: number };

export class UnclaimedTravel {
  private movement: Travel | null = null;
  private until = 0;
  private retry: 'scroll' | (() => void) | undefined;

  constructor(private readonly life: () => Lifetime, private readonly reconcile: () => void) {}

  // The live position changed before its scroll event. Only that event
  // can start the input window, even when this was the last pin request.
  waitForScroll(): void {
    this.retry ??= 'scroll';
  }

  observe(movement: Travel, now: number): void {
    this.movement = movement;
    this.until = now + GESTURE_SESSION_GAP_MS;
    if (this.retry === 'scroll') {
      this.retry = undefined;
      this.deferFollow();
    }
  }

  matches(direction: -1 | 1, now: number): boolean {
    return this.movement !== null && Math.sign(this.movement.delta) === direction && now < this.until;
  }

  deferFollow(): boolean {
    // A coalesced shrink can leave upward travel exactly at the new end.
    if (!this.movement || this.movement.delta >= 0 || this.movement.distFromBottom <= 0) return false;
    const remaining = this.until - nowMs();
    if (remaining <= 0) return false;
    // Focus and find can move a surface without any gesture. Only a
    // contested write needs a retry, against the latest geometry.
    this.retry ??= this.life().timeout(() => {
      this.retry = undefined;
      this.reconcile();
    }, Math.ceil(remaining));
    return true;
  }

  clear(): void {
    this.movement = null;
    if (typeof this.retry === 'function') this.retry();
    this.retry = undefined;
  }
}

// A gesture that starts inside a nested scroller stays there across its
// elastic edge. Only matching travel of the parent can transfer it.
export class ScrollGesture {
  private child: Element | null = null;
  private direction: -1 | 1 = 1;
  private at = -Infinity;

  constructor(readonly source: 'wheel' | 'touch') {}

  reset(): void {
    this.child = null;
    this.at = -Infinity;
  }

  onSurface(now: number): boolean {
    return !this.child && now - this.at <= GESTURE_SESSION_GAP_MS;
  }

  nestedDirection(now: number, fingerDown = false): -1 | 0 | 1 {
    if (!this.child || (!fingerDown && now - this.at > GESTURE_SESSION_GAP_MS)) return 0;
    return this.direction;
  }

  routesToChild(target: EventTarget | null, surface: Element, delta: number, now: number): boolean {
    const dir = delta < 0 ? -1 : 1;
    if (this.nestedDirection(now, this.source === 'touch') !== dir
      || !this.child?.isConnected || !(target instanceof Node) || !this.child.contains(target)) {
      this.child = findConsumingNestedScroller(target, surface, delta);
    }
    this.direction = dir;
    this.at = now;
    return this.child !== null;
  }

  transfer(now: number): void {
    this.child = null;
    this.at = now;
  }

  // A chained scroll can still be in the queue when the finger lifts.
  endTouch(now: number): void {
    this.at = now;
  }
}

// Vertical finger displacement, including slow motion made up of subpixel
// steps. Horizontal drags can cancel a find without changing bottom follow.
export class TouchDrag {
  private x = 0;
  private y: number | null = null;

  reset(point?: Touch): void {
    this.x = point?.clientX ?? 0;
    this.y = point?.clientY ?? null;
  }

  move(point: Touch | undefined): number | 'horizontal' {
    if (this.y === null || !point) return 0;
    const dx = point.clientX - this.x;
    const dy = point.clientY - this.y;
    if (Math.abs(dx) <= 1 && Math.abs(dy) <= 1) return 0;
    this.reset(point);
    return Math.abs(dx) > Math.abs(dy) ? 'horizontal' : dy;
  }
}

const UP_KEYS: ReadonlySet<string> = new Set(['PageUp', 'ArrowUp', 'Home']);
const DOWN_KEYS: ReadonlySet<string> = new Set(['PageDown', 'ArrowDown', 'End']);
// The navigation keys the macOS text system binds to scrolling instead of
// the caret. Typed unmodified into an editor, WebKit and Chromium on macOS
// scroll the editor when it can move that way and the scroller otherwise.
const MAC_EDITOR_SCROLL_KEYS: ReadonlySet<string> = new Set(['PageUp', 'PageDown', 'Home', 'End']);

// Interactive elements where Space activates or toggles the control instead of
// scrolling the viewport.
const SPACE_INTERACTIVE_SELECTOR =
  'button, a[href], summary, input, select, [role="button"], [role="checkbox"], [role="switch"], [role="radio"], [role="tab"], [role="menuitem"], [role="option"]';

const store = createStore();
const platformIsMacForTest = store.value<boolean | null>(() => null);

export function setScrollIntentPlatformForTest(isMac: boolean | null): void {
  platformIsMacForTest.current = isMac;
}

// Input types whose navigation keys move a caret or change a value.
const TEXT_INPUT_TYPES: ReadonlySet<string> = new Set([
  'text',
  'search',
  'url',
  'tel',
  'email',
  'password',
  'number',
]);

/**
 * The target takes navigation keys for its caret or value (a writable text
 * field, a select, editable content). A readonly or disabled text field, a
 * checkbox, or a button in a non-editable island of an editor leaves them
 * to scrolling.
 */
function isEditableTarget(target: EventTarget | null): boolean {
  if (target instanceof HTMLTextAreaElement) return !target.readOnly && !target.disabled;
  if (target instanceof HTMLInputElement) {
    return TEXT_INPUT_TYPES.has(target.type) && !target.readOnly && !target.disabled;
  }
  if (target instanceof HTMLSelectElement) return true;
  return target instanceof HTMLElement && target.isContentEditable;
}

function isSpaceInteractiveTarget(target: EventTarget | null): boolean {
  return target instanceof Element && target.closest(SPACE_INTERACTIVE_SELECTOR) !== null;
}

/**
 * Whether a navigation key typed with this target scrolls. An editor takes
 * every navigation key for its caret or value, except the keys macOS binds
 * to scrolling.
 */
function navigationKeyScrolls(e: KeyboardEvent): boolean {
  if (!isEditableTarget(e.target)) return true;
  if (e.shiftKey || e.altKey || e.ctrlKey || e.metaKey) return false;
  return MAC_EDITOR_SCROLL_KEYS.has(e.key) && (platformIsMacForTest.current ?? isMacPlatform());
}

/** The editor is a scroll container that can still move this way. */
function editorScrollsItself(editor: EventTarget | null, delta: number): boolean {
  if (!(editor instanceof HTMLElement)) return false;
  const overflow = getComputedStyle(editor).overflowY;
  return (overflow === 'auto' || overflow === 'scroll') && canConsumeDelta(editor, delta);
}

/**
 * Which way a navigation key scrolls `scrollEl`: -1 up, 1 down, 0 when it
 * does not. Handles PageUp/PageDown/ArrowUp/ArrowDown/Home/End as well as
 * Space / Shift+Space when not handled by an editable or interactive target.
 */
export function navigationKeyScrollDelta(
  e: KeyboardEvent,
  scrollEl: HTMLElement | null | undefined,
): -1 | 0 | 1 {
  if (e.defaultPrevented) return 0;

  let delta: -1 | 1;
  if (UP_KEYS.has(e.key)) {
    if (!navigationKeyScrolls(e)) return 0;
    delta = -1;
  } else if (DOWN_KEYS.has(e.key)) {
    if (!navigationKeyScrolls(e)) return 0;
    delta = 1;
  } else if (e.key === ' ') {
    if (e.altKey || e.ctrlKey || e.metaKey) return 0;
    if (isEditableTarget(e.target) || isSpaceInteractiveTarget(e.target)) return 0;
    delta = e.shiftKey ? -1 : 1;
  } else {
    return 0;
  }

  if (isEditableTarget(e.target) && editorScrollsItself(e.target, delta)) return 0;
  if (scrollEl && scrollDeltaConsumedBelow(e.target, scrollEl, delta)) return 0;
  return delta;
}

/** Whether a pointer press lands on the scroller's own vertical scrollbar. */
export function inScrollbarGutter(scrollEl: HTMLElement, e: PointerEvent): boolean {
  const scrollbarWidth = scrollEl.offsetWidth - scrollEl.clientWidth;
  if (scrollbarWidth <= 0) return false;
  const rect = scrollEl.getBoundingClientRect();
  if (e.clientX >= rect.right - scrollbarWidth) return true;
  return window.getComputedStyle(scrollEl).direction === 'rtl' && e.clientX <= rect.left + scrollbarWidth;
}

const SIDE_KEYS: ReadonlySet<string> = new Set(['ArrowLeft', 'ArrowRight']);
const NAVIGATION_EVENT = 'reader-navigation';

/** Reports a scroll a surface makes on the reader's behalf, from its
 * scroller, to whoever watches it. */
export function reportReaderNavigation(scroller: HTMLElement | null | undefined): void {
  scroller?.dispatchEvent(new Event(NAVIGATION_EVENT, { bubbles: true }));
}

const JUMP_EVENT = 'reader-jump';
interface ReaderJump {
  target: HTMLElement;
  align: 'start' | 'nearest';
}

/** Report navigation to the pane. Only the addressed scroller may
 * accept the jump and restore its range before measuring. */
export function requestReaderJump(scroller: HTMLElement, target: HTMLElement, align: ReaderJump['align'] = 'start'): boolean {
  reportReaderNavigation(scroller);
  return !scroller.dispatchEvent(new CustomEvent<ReaderJump>(JUMP_EVENT, { detail: { target, align }, cancelable: true }));
}

export function watchReaderJumps(scroller: HTMLElement, jump: (request: ReaderJump) => void): () => void {
  const life = createLifetime();
  life.listen(scroller, JUMP_EVENT, (event) => {
    event.preventDefault();
    jump((event as CustomEvent<ReaderJump>).detail);
  });
  return life.dispose;
}

/** Calls `onInput` at each scroll input of the reader, and each navigation
 * reported for them, inside the scroller
 * `scroller()` names, read from events that reach `host`, which holds it
 * (the scroller can be replaced while `host` stays). Returns the function
 * that stops watching. */
export function watchReaderScrollInput(host: HTMLElement, scroller: () => HTMLElement | null, onInput: () => void): () => void {
  const touch = new TouchDrag();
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
  const touchStart = (e: TouchEvent) => touch.reset(inside(e) ? e.touches[0] : undefined);
  const touchMove = (e: TouchEvent) => {
    const el = inside(e);
    if (!el) return;
    const dy = touch.move(e.touches[0]);
    if (dy === 0 || (dy !== 'horizontal' && touchDragConsumedBelow(e.target, el, dy))) return;
    onInput();
  };
  const touchEnd = () => touch.reset();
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
