// Only input, explicit navigation and thread restore change owner.
// A native scroll samples the position ledger synchronously, even if
// its matching wheel or touch is still in the event queue.

import { AUTO_FOLLOW_BOTTOM_EPSILON_PX } from './resolver';
import type { LedgerObservation } from './ledger';
import type { SpringChase } from './springTypes';
import { nowMs } from '../clock';
import { createLifetime, type Lifetime } from '../lifetime';
import { createStore } from '../store.svelte';
import { trace } from './trace';
import type { ScrollWriteKind, AttributedReaderInput, FollowBlock, ScrollOwner } from './types';
import {
  GESTURE_SESSION_GAP_MS, inScrollbarGutter, navigationKeyScrollDelta, ScrollGesture, TouchDrag, UnclaimedTravel,
} from './readerInput';
import { wheelDeltaPx } from './overlayScrollbar';

export const RECENT_DOWN_INTENT_WINDOW_MS = 250;
// Idle tail after the last attributed reader input or scroll event before
// quiet housekeeping resumes and any unacknowledged `scrollBy` epoch retires.
export const READER_SCROLL_IDLE_MS = 180;

const store = createStore();

// Whether the primary button is held, for selection tracking. READ from the
// browser's own button bitmask on every pointer event, never LATCHED from a
// mousedown/mouseup pair (a native drag-and-drop or release outside the window
// drops mouseup).
const primaryButtonHeld = store.value(() => false);
// The selection listeners, installed by the first intent, last the page.
const listenersInstalled = store.value(() => false);

function syncPrimaryButton(event: PointerEvent): void {
  if (event.pointerType === 'touch') return;
  primaryButtonHeld.current = (event.buttons & 1) !== 0;
}

function releasePrimaryButton(): void {
  primaryButtonHeld.current = false;
}

function installModuleSelectionListeners(): void {
  if (listenersInstalled.current || typeof document === 'undefined') return;
  listenersInstalled.current = true;
  const capture = { capture: true } as const;
  store.lifetime.listen(document, 'pointerdown', syncPrimaryButton, capture);
  store.lifetime.listen(document, 'pointermove', syncPrimaryButton, capture);
  store.lifetime.listen(document, 'pointerup', syncPrimaryButton, capture);
  store.lifetime.listen(document, 'pointercancel', syncPrimaryButton, capture);
  store.lifetime.listen(document, 'dragstart', releasePrimaryButton, capture);
  store.lifetime.listen(window, 'blur', releasePrimaryButton);
}

export function isSelectingInside(scrollEl: HTMLElement): boolean {
  if (!primaryButtonHeld.current) return false;
  if (typeof window === 'undefined') return false;
  const sel = window.getSelection?.();
  if (!sel || sel.rangeCount === 0) return false;
  const range = sel.getRangeAt(0);
  return (
    range.commonAncestorContainer.contains(scrollEl) ||
    scrollEl.contains(range.commonAncestorContainer)
  );
}

export interface ScrollIntentDeps {
  getScrollEl(): HTMLElement | undefined;
  ownershipChanged(): void;
  pauseDepth(): number;
  /** Whether the scroller currently has scrollable overflow. */
  isScrollable(): boolean;
  /** Feeds the down-scroll re-stick condition (and trace data). */
  readBottomGeometry(): { target: number; scrollTop: number; distFromBottom: number };
  /** Farthest from the bottom the scroller reads while clamped there, unable to move down. */
  bottomClampTolerancePx(): number;
  spring: Pick<SpringChase, 'cancel' | 'clearStructuralAppend'>;
  /** Classify a raw DOM scrollTop sample through the single position ledger and commit state (scroll event only). */
  observeScrollTop(rawTop: number): LedgerObservation;
  /** Publish every target event after intent is resolved, including clamps and write echoes. */
  onScroll(rawTop: number, boundedTop: number): void;
  /** Pure read-only classification against current ledger state without mutating `knownTop` or pending shifts. */
  peekScrollTop(rawTop: number): LedgerObservation;
  /** Lazily seed the ledger's knownTop when unset before a gesture moves the scroller. */
  seedKnownTopIfUnset(): void;
  /** Attributed outer-scroller reader input (never pinch-zoom, typing, or nested-only gestures). */
  onAttributedReaderInput(input: AttributedReaderInput): void;
  /** Native travel for paging and reconnect recovery. */
  onObservedScrollMove(top: number, delta: number): void;
  /** Fired once reader scrolling settles past the idle tail to retire any pending `unackedShift`. */
  onReaderQuiescent(): void;
  /** Re-evaluate current follow intent and geometry after input resolution. */
  reconcileFollow(): void;
}

export interface ScrollIntent {
  /** Install the wheel/scroll/pointer/key/touch listeners on the element. */
  attach(el: HTMLElement): void;
  /** Reset input sessions while keeping ownership across attachment changes. */
  detach(): void;
  readonly owner: ScrollOwner;
  escape(): void;
  beginRestore(): void;
  cancelRestore(): void;
  resumeFollowing(): void;
  /** A reader action takes the current viewport as its starting point. */
  beginReaderLayout(): void;
  /** Check permission before any automatic bottom placement. */
  followBlock(): FollowBlock | null;
  waitForScroll(): void;
  /** Record a controller write so intent state stays aligned with the ledger. */
  noteProgrammaticWrite(kind: ScrollWriteKind): void;
  /** Translate `downIntentShownEnd` when the coordinate frame shifts by `delta`. */
  translateShownEnd(delta: number): void;
  /** OverlayScrollbar drag/click hooks so custom scrollbars share this intent machine. */
  noteOverlayScrollbarStart(): void;
  noteOverlayScrollbarMove(delta: number): void;
  noteOverlayScrollbarEnd(atBottom: boolean): void;
  /** True while the reader is actively scrolling, dragging, touching, or coasting. */
  readerScrollActive(): boolean;
  /** Input sessions for the dev hook. */
  debugState(): {
    recentDownIntentActive: boolean;
    recentDownIntentUntil: number;
    scrollbarDragSessionActive: boolean;
    readerScrollActive: boolean;
  };
}

/**
 * What proved a re-stick, written to the `scroll.restick.input` trace.
 * - `clamped`: a down input while the scroller already sits at the bottom clamp.
 * - `landed`: a down gesture's scroll landed within its landing tolerance.
 * - `aimed-end`: a down gesture's scroll landed on the end it aimed at.
 * - `scrollbar-release`: a custom scrollbar drag released at the bottom.
 */
type ArrivalProof = 'clamped' | 'landed' | 'aimed-end' | 'scrollbar-release';

// A wheel or page has a distance. An arrow or touch has one unknown
// step. End may take several steps with no distance limit.
type DownLanding = number | 'next' | 'end';

export function createScrollIntent(deps: ScrollIntentDeps): ScrollIntent {
  installModuleSelectionListeners();

  // Restoring withholds follow until this thread lands. Any reader gesture
  // consumes that permission, even if the viewport cannot move.
  let owner: ScrollOwner = 'following';

  // A down input can both authorize arrival for a short interval (including
  // acceleration) and have a specific scroll still in flight after it expires.
  let recentDownIntentUntil = 0;
  let downIntentShownEnd: number | null = null;
  let downGestureRequestedPx = 0;

  // Requested upward travel from an escape that started while the DOM still
  // read clamped at the bottom and has not yet committed a scroll event.
  // Prevents a same-frame trackpad micro-rebound (+1 after -3) from taking
  // the immediate `'clamped'` re-stick before the compositor moves `scrollTop`.
  let uncommittedUpwardPx = 0;

  let downLanding: DownLanding | null = null;

  // A native thumb can release before its final scroll reaches the DOM.
  let drag: { held: Lifetime } | { releasedAt: number } | null = null;

  const touch = new TouchDrag();
  let touchActive = false;
  const touchSession = new ScrollGesture('touch');
  const wheelSession = new ScrollGesture('wheel');
  let lastWheelPx = 0;
  let overlayScrollbarDragging = false;
  const unclaimed = new UnclaimedTravel(() => life, deps.reconcileFollow);

  // Transient reader-scroll activity window (gates quiet housekeeping and
  // schedules `onReaderQuiescent` once momentum settles).
  let readerScrollActiveUntil = 0;
  let cancelReaderScrollIdleTimer: (() => void) | null = null;

  // Owns the attached listeners, the drag session and every timer. detach()
  // releases it and starts a fresh one: the overlay scrollbar hooks arm
  // timers while detached.
  let life = createLifetime();

  function holdingScrollbar(): boolean {
    return drag !== null && 'held' in drag;
  }

  function readerHolding(): boolean {
    return touchActive || holdingScrollbar() || overlayScrollbarDragging;
  }

  // Movement owns the idle deadline. Holding a finger or thumb past it
  // postpones settlement until release, without polling during a drag.
  function settleReaderWhenIdle(): void {
    if (readerHolding() || readerScrollActiveUntil === 0) return;
    const remaining = readerScrollActiveUntil - nowMs();
    if (remaining <= 0) {
      clearReaderScrollActivity(true);
    } else if (!cancelReaderScrollIdleTimer) {
      cancelReaderScrollIdleTimer = life.timeout(() => {
        cancelReaderScrollIdleTimer = null;
        settleReaderWhenIdle();
      }, remaining);
    }
  }

  function touchReaderScrollActivity(): void {
    readerScrollActiveUntil = nowMs() + READER_SCROLL_IDLE_MS;
    settleReaderWhenIdle();
  }

  function clearReaderScrollActivity(notifyQuiescent = false): void {
    readerScrollActiveUntil = 0;
    uncommittedUpwardPx = 0;
    touchActive = false;
    overlayScrollbarDragging = false;
    cancelReaderScrollIdleTimer?.();
    cancelReaderScrollIdleTimer = null;
    if (notifyQuiescent) deps.onReaderQuiescent();
  }

  function readerScrollActive(): boolean {
    return readerHolding() || readerScrollActiveUntil > nowMs();
  }

  function isAttributedMovement(now: number): boolean {
    if (readerHolding()) return true;
    if (hasRecentDownIntent(now) || downLanding !== null) return true;
    return wheelSession.onSurface(now) || readerScrollActiveUntil > now;
  }

  function clearDownGesture(): void {
    recentDownIntentUntil = 0;
    downLanding = null;
    downIntentShownEnd = null;
    downGestureRequestedPx = 0;
  }

  /**
   * How close to the bottom the live down gesture must land to re-stick. A
   * gesture whose inputs asked for more travel than the band itself may land
   * within `AUTO_FOLLOW_BOTTOM_EPSILON_PX` of the bottom (rounding, OS
   * acceleration, a bottom that moved on). A smaller gesture must reach the
   * clamp: a reader who scrolled up a few pixels is not pulled back by a
   * rebound that lands nearby.
   */
  function downLandingTolerancePx(): number {
    return downGestureRequestedPx > AUTO_FOLLOW_BOTTOM_EPSILON_PX
      ? AUTO_FOLLOW_BOTTOM_EPSILON_PX
      : deps.bottomClampTolerancePx();
  }

  function spendDownLanding(moved: number): boolean {
    const landing = downLanding;
    if (landing === null || moved === 0) return false;
    if (moved < 0) {
      downLanding = null;
      return false;
    }
    if (landing === 'end') return true;
    downLanding = null;
    if (landing === 'next') return true;
    const remaining = landing - moved;
    if (remaining >= 1) downLanding = remaining;
    return moved <= landing + AUTO_FOLLOW_BOTTOM_EPSILON_PX;
  }

  function hasRecentDownIntent(now = nowMs()): boolean {
    return recentDownIntentUntil > now;
  }

  function extendRecentDownIntent(): void {
    recentDownIntentUntil = nowMs() + RECENT_DOWN_INTENT_WINDOW_MS;
  }

  function clearScrollbarDrag(): void {
    if (!drag) return;
    if ('held' in drag) drag.held.dispose();
    drag = null;
    settleReaderWhenIdle();
  }

  function startScrollbarDrag(pointerId: number): void {
    clearScrollbarDrag();
    const held = life.child();
    drag = { held };
    held.listen(document, 'pointerup', event => {
      if (event.pointerId !== pointerId) return;
      held.dispose();
      // A native thumb targets its scroller even when released outside
      // its bounds. A release elsewhere ends capture without a landing.
      drag = event.target === deps.getScrollEl() ? { releasedAt: nowMs() } : null;
      settleReaderWhenIdle();
    }, true);
    held.listen(document, 'pointercancel', event => {
      if (event.pointerId === pointerId) clearScrollbarDrag();
    }, true);
    held.listen(window, 'blur', clearScrollbarDrag);
  }

  function takeScrollbarMovement(now: number): boolean {
    if (!drag) return false;
    if ('held' in drag) return true;
    const { releasedAt } = drag;
    drag = null;
    return now - releasedAt <= GESTURE_SESSION_GAP_MS;
  }

  function restickFromUserInput(source: 'wheel' | 'key' | 'touch' | 'scroll' | 'scrollbar', proof: ArrivalProof): void {
    clearDownGesture();
    uncommittedUpwardPx = 0;
    unclaimed.clear();
    changeOwner('following');
    if (trace) trace('scroll.restick.input', () => {
      const el = deps.getScrollEl();
      return {
        source,
        proof,
        scrollTop: el ? Math.round(el.scrollTop) : null,
      };
    });
  }

  // A touch's finger displacement sets its tolerance independently
  // of the unknown distance the native fling will travel.
  function recordRecentDownIntent(
    source: 'wheel' | 'key' | 'touch',
    landing: DownLanding,
    requestedPx = typeof landing === 'number' ? landing : Infinity,
  ): void {
    cancelRestore();
    clearScrollbarDrag();
    deps.onAttributedReaderInput({ source, direction: 1 });
    if (owner === 'following') return;
    const startsGesture = downLanding === null && !hasRecentDownIntent();
    touchReaderScrollActivity();
    deps.spring.clearStructuralAppend();
    extendRecentDownIntent();
    if (typeof landing !== 'number' || downLanding === null || downLanding === 'next') {
      downLanding = landing;
    } else if (downLanding !== 'end') {
      downLanding += landing;
    }
    const { target, scrollTop, distFromBottom } = deps.readBottomGeometry();
    downIntentShownEnd = target;
    downGestureRequestedPx = startsGesture ? requestedPx : downGestureRequestedPx + requestedPx;
    if (trace) trace('scroll.intent.down', () => ({
      source,
      recentDownIntentUntil: Math.round(recentDownIntentUntil),
      scrollTop: Math.round(scrollTop),
      distFromBottom: Math.round(distFromBottom),
      shownEnd: Math.round(target),
      landingTolerancePx: downLandingTolerancePx(),
      owner,
    }));
    // Wheel-down while already clamped at the bottom produces no scroll
    // event, so arrival is proven here or never. Hold back if an upward input
    // from the clamp has not committed its scroll yet and this down input has
    // not offset its requested travel (same-frame trackpad micro-rebound).
    if (distFromBottom <= deps.bottomClampTolerancePx()) {
      if (uncommittedUpwardPx > 0) {
        uncommittedUpwardPx = Math.max(0, uncommittedUpwardPx - requestedPx);
      }
      if (uncommittedUpwardPx === 0) {
        restickFromUserInput(source, 'clamped');
      }
    }
  }

  function followBlock(): FollowBlock | null {
    if (owner !== 'following') return 'escaped';
    return unclaimed.deferFollow() ? 'pending-travel' : null;
  }

  function noteProgrammaticWrite(kind: ScrollWriteKind): void {
    if (kind === 'shift') return;
    unclaimed.clear();
    if (kind === 'place' || kind === 'follow') {
      // An End key's travel never runs out; a controller placement or follow
      // write ends it as spending would. Coordinate-frame shifts keep it live.
      if (downLanding === 'end') downLanding = null;
      if (kind === 'place') {
        downIntentShownEnd = null;
        uncommittedUpwardPx = 0;
      }
    }
  }

  function translateShownEnd(delta: number): void {
    if (downIntentShownEnd !== null && Number.isFinite(delta) && delta !== 0) {
      downIntentShownEnd = Math.max(0, downIntentShownEnd + delta);
    }
  }

  function changeOwner(next: ScrollOwner): void {
    if (owner === next) return;
    const previous = owner;
    owner = next;
    deps.ownershipChanged();
    if (trace) trace('scroll.escape.set', () => ({
      previous, owner, pauseDepth: deps.pauseDepth(),
    }));
  }

  function leaveBottom(next: 'reading' | 'restoring'): void {
    unclaimed.clear();
    clearDownGesture();
    changeOwner(next);
    deps.spring.cancel();
  }

  function cancelRestore(): void {
    if (owner === 'restoring') changeOwner('reading');
  }

  function resumeFollowing(): void {
    clearDownGesture();
    clearScrollbarDrag();
    wheelSession.reset();
    touchSession.reset();
    uncommittedUpwardPx = 0;
    unclaimed.clear();
    changeOwner('following');
  }

  // ===== DOM handlers =====
  function escapeFromUserInput(
    source: 'wheel' | 'key' | 'touch' | 'pointer' | 'scrollbar',
    direction: -1 | 0 = -1,
    requestedUpPx = 0,
  ): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    deps.seedKnownTopIfUnset();
    // Track uncommitted upward travel unconditionally (zero DOM reads): only
    // consulted by `recordRecentDownIntent` when clamped at the bottom, and
    // cleared on the next committed `scroll` event, clamp, place, or restick.
    if (direction < 0 && requestedUpPx > 0) {
      uncommittedUpwardPx += requestedUpPx;
    }
    touchReaderScrollActivity();
    deps.spring.clearStructuralAppend();
    if (source !== 'pointer') clearScrollbarDrag();
    if (owner === 'following' && trace) {
      trace('scroll.intent.escape', () => ({
        source,
        scrollTop: Math.round(scrollEl.scrollTop),
        owner,
      }));
    }
    publishEscape(source, direction);
  }

  // Paging and layout callbacks can synchronously request another pin.
  function publishEscape(source: AttributedReaderInput['source'], direction: -1 | 0 | 1): void {
    leaveBottom('reading');
    deps.onAttributedReaderInput({ source, direction });
  }

  function hasCorrelatedOuterMove(dir: -1 | 1, scrollEl: HTMLElement, now: number): boolean {
    if (unclaimed.matches(dir, now)) {
      unclaimed.clear();
      return true;
    }
    // Pure read-only check so wheel/touch handlers never mutate ledger state
    // or swallow the real `scroll` event that follows.
    const obs = deps.peekScrollTop(scrollEl.scrollTop);
    if (obs.kind === 'moved' && !obs.ambiguousShift) {
      const moveDir: -1 | 1 = obs.delta < 0 ? -1 : 1;
      if (moveDir === dir) {
        unclaimed.clear();
        return true;
      }
      unclaimed.observe(obs, now);
    }
    return false;
  }

  function applyWheelDirection(dir: -1 | 1, deltaPx: number): void {
    if (dir < 0) {
      escapeFromUserInput('wheel', -1, deltaPx);
      return;
    }
    recordRecentDownIntent('wheel', deltaPx);
  }

  /** `fingerPx`: how far the finger asked the content to move (magnitude for up, positive for down). */
  function applyTouchDirection(dir: -1 | 1, fingerPx: number, markActive = true): void {
    if (markActive) touchActive = true;
    if (dir < 0) {
      escapeFromUserInput('touch', -1, Math.abs(fingerPx));
      return;
    }
    // A fling's travel is unknown, so the landing budget is unbounded; the
    // finger's own travel sizes the landing tolerance.
    recordRecentDownIntent('touch', 'next', fingerPx);
  }

  function wheelDeltaMagnitudePx(e: WheelEvent, scrollEl: HTMLElement): number {
    if (e.deltaMode === 0) return Math.abs(e.deltaY);
    return Math.abs(wheelDeltaPx(
      e.deltaY,
      e.deltaMode,
      e.deltaMode === 2 ? scrollEl.clientHeight : 0,
    ));
  }

  function handleWheel(e: WheelEvent): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    if (e.ctrlKey) return;
    if (e.deltaY === 0) return;

    const scrollable = deps.isScrollable();
    const px = scrollable ? wheelDeltaMagnitudePx(e, scrollEl) : 0;
    routeGesture(wheelSession, scrollEl, e.target, e.deltaY, px, scrollable);
    lastWheelPx = px;
  }

  function routeGesture(
    gesture: ScrollGesture, surface: HTMLElement, target: EventTarget | null,
    delta: number, px: number, scrollable: boolean,
  ): void {
    const dir = delta < 0 ? -1 : 1;
    const now = nowMs();
    const wheel = gesture.source === 'wheel';
    // Resolve any chained travel before a rebound replaces its direction.
    const previous = gesture.nestedDirection(now, !wheel);
    if (previous && previous !== dir && scrollable && hasCorrelatedOuterMove(previous, surface, now)) {
      if (wheel) applyWheelDirection(previous, lastWheelPx);
      else applyTouchDirection(previous, 0);
    }
    if (gesture.routesToChild(target, surface, delta, now)) {
      if (!scrollable || !hasCorrelatedOuterMove(dir, surface, now)) return;
      gesture.transfer(now);
    }
    if (wheel) unclaimed.clear();
    if (!scrollable) deps.onAttributedReaderInput({ source: gesture.source, direction: dir });
    else if (wheel) applyWheelDirection(dir, px);
    else applyTouchDirection(dir, px);
  }

  function handlePointerDown(e: PointerEvent): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    if (!deps.isScrollable()) return;
    if (e.button === 1) {
      escapeFromUserInput('pointer', 0);
      return;
    }

    if (e.isPrimary === false) return;

    if (!inScrollbarGutter(scrollEl, e)) return;

    if (trace) trace('scroll.pointer.intent', () => ({
      clientX: Math.round(e.clientX),
      scrollbarWidth: Math.round(scrollEl.offsetWidth - scrollEl.clientWidth),
      scrollTop: Math.round(scrollEl.scrollTop),
      owner,
    }));
    escapeFromUserInput('pointer', 0);
    startScrollbarDrag(e.pointerId);
  }

  function handleScroll(event: Event): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    // Capture-phase registration also delivers descendant scroll events; ignore them.
    if (event.target !== scrollEl) return;
    // A write readback can be overtaken by find, focus or a clamp before
    // its scroll event. Read once here, then finish attribution before the
    // list can move the viewport again.
    const rawTop = scrollEl.scrollTop;
    const observation = deps.observeScrollTop(rawTop);
    classifyScroll(scrollEl, observation);
    deps.onScroll(rawTop, observation.top);
  }

  function classifyScroll(scrollEl: HTMLElement, obs: LedgerObservation): void {
    if (obs.kind === 'clamp') {
      uncommittedUpwardPx = 0;
      downLanding = null;
      return;
    }
    if (obs.kind === 'authored' || obs.kind === 'elastic') {
      // Even before any prior write seeds `knownTop` (e.g. during an async
      // anchor restore), an active drag-selection scroll must still escape
      // and advance the reader-gesture epoch. Gated strictly on `initialized`
      // so a zero-travel pre-commit duplicate from an authored shift never
      // falsely escapes a stationary selection.
      if (obs.kind === 'authored' && obs.initialized === true && isSelectingInside(scrollEl)) {
        touchReaderScrollActivity();
        publishEscape('pointer', 0);
      }
      return;
    }

    // `obs.kind === 'moved'`
    const now = nowMs();
    const moveDir: -1 | 1 = obs.delta < 0 ? -1 : 1;

    if (trace) trace('scroll.scrollEvent', () => ({
      scrollTop: Math.round(obs.top),
      delta: Math.round(obs.delta),
      distFromBottom: Math.round(obs.distFromBottom),
      ambiguousShift: obs.ambiguousShift,
      owner,
      pauseDepth: deps.pauseDepth(),
    }));

    // Travel whose direction pending `scrollBy` epochs leave unproven must
    // never infer reader movement, selection autoscroll, nested takeover, or
    // bottom re-stick.
    if (obs.ambiguousShift) return;

    uncommittedUpwardPx = 0;
    deps.onObservedScrollMove(obs.top, obs.delta);

    const fromScrollbar = takeScrollbarMovement(now);
    if (fromScrollbar) {
      if (moveDir < 0) escapeFromUserInput('pointer', -1);
      else touchReaderScrollActivity();
    } else if (wheelSession.nestedDirection(now) === moveDir) {
      wheelSession.transfer(now);
      unclaimed.clear();
      applyWheelDirection(moveDir, lastWheelPx);
    } else if (touchSession.nestedDirection(now, touchActive) === moveDir) {
      touchSession.transfer(now);
      unclaimed.clear();
      applyTouchDirection(moveDir, obs.delta, touchActive);
    } else if (!isAttributedMovement(now) || (owner === 'following' && moveDir < 0)) {
      unclaimed.observe(obs, now);
    }

    if (!fromScrollbar && isAttributedMovement(now)) touchReaderScrollActivity();

    if (isSelectingInside(scrollEl)) {
      if (trace) trace('scroll.scrollEvent.escapeSelection', () => ({
        scrollTop: Math.round(obs.top),
      }));
      touchReaderScrollActivity();
      publishEscape('pointer', moveDir);
      return;
    }

    // Keep this landing's budget before spending the final pixel.
    const shownEndAtEvent = downIntentShownEnd;
    const gestureTolerance = downLandingTolerancePx();
    const downLandingAtEvent = spendDownLanding(obs.delta);
    if (obs.delta > 0 && hasRecentDownIntent(now)) {
      extendRecentDownIntent();
    }

    if (owner === 'following' || obs.delta <= 0) return;

    // A native scrollbar drag records no down travel; dragging the thumb to
    // the end is the request, so it keeps the full landing band.
    const tolerance = fromScrollbar ? AUTO_FOLLOW_BOTTOM_EPSILON_PX : gestureTolerance;
    const landedAtBottom =
      obs.distFromBottom <= tolerance
      && (hasRecentDownIntent(now) || fromScrollbar || downLandingAtEvent);
    const reachedShownEnd =
      downLandingAtEvent
      && shownEndAtEvent !== null
      && Math.abs(obs.top - shownEndAtEvent) <= tolerance;

    if (landedAtBottom || reachedShownEnd) {
      restickFromUserInput('scroll', landedAtBottom ? 'landed' : 'aimed-end');
      if (obs.distFromBottom > tolerance) {
        deps.reconcileFollow();
      }
    }
  }

  // Keydown / touch handlers (intent signals).
  function handleKeydown(e: KeyboardEvent): void {
    const scrollEl = deps.getScrollEl();
    const delta = navigationKeyScrollDelta(e, scrollEl);
    if (delta === 0) return;
    if (!scrollEl || !deps.isScrollable()) {
      // Paging still needs upward gestures when the window is short.
      deps.onAttributedReaderInput({ source: 'key', direction: delta });
    } else if (delta < 0) {
      escapeFromUserInput('key', -1, Math.abs(delta));
    } else if (e.key === 'End') {
      recordRecentDownIntent('key', 'end');
    } else if (e.key === 'PageDown' || e.key === ' ') {
      recordRecentDownIntent('key', scrollEl.clientHeight);
    } else {
      // ArrowDown lands in one browser-selected step.
      recordRecentDownIntent('key', 'next');
    }
  }

  function handleTouchStart(e: TouchEvent): void {
    touchSession.reset();
    touchActive = false;
    touch.reset(e.touches[0]);
  }

  function handleTouchMove(e: TouchEvent): void {
    const dy = touch.move(e.touches[0]);
    if (dy === 0 || dy === 'horizontal') return;

    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    // Finger displacement is opposite to content travel.
    routeGesture(touchSession, scrollEl, e.target, dy > 0 ? -1 : 1, -dy, deps.isScrollable());
  }

  function handleTouchEnd(): void {
    const scrollEl = deps.getScrollEl();
    const now = nowMs();
    touchActive = false;
    touch.reset();
    touchSession.endTouch(now);
    const dir = touchSession.nestedDirection(now);
    if (dir && scrollEl && deps.isScrollable() && hasCorrelatedOuterMove(dir, scrollEl, now)) {
      touchSession.reset();
      applyTouchDirection(dir, 0, false);
    }
    settleReaderWhenIdle();
  }

  function handleDragStart(e: DragEvent): void {
    const target = e.target instanceof Element ? e.target : null;
    if (target?.closest('[draggable="true"]')) return;
    e.preventDefault();
    primaryButtonHeld.current = (e.buttons & 1) !== 0;
  }

  function handleVisibilityChange(): void {
    if (document.hidden) {
      clearReaderScrollActivity(true);
      clearScrollbarDrag();
    }
  }

  function noteOverlayScrollbarStart(): void {
    overlayScrollbarDragging = true;
    wheelSession.reset();
    touchSession.reset();
    uncommittedUpwardPx = 0;
    unclaimed.clear();
    escapeFromUserInput('scrollbar', 0);
  }

  function noteOverlayScrollbarMove(delta: number): void {
    unclaimed.clear();
    touchReaderScrollActivity();
    if (overlayScrollbarDragging) {
      if (delta < 0) leaveBottom('reading');
    } else if (delta < 0) {
      publishEscape('scrollbar', -1);
    } else {
      deps.onAttributedReaderInput({ source: 'scrollbar', direction: delta > 0 ? 1 : 0 });
    }
  }

  function noteOverlayScrollbarEnd(atBottom: boolean): void {
    overlayScrollbarDragging = false;
    if (atBottom && owner !== 'following') {
      restickFromUserInput('scrollbar', 'scrollbar-release');
    }
    settleReaderWhenIdle();
  }

  function attach(el: HTMLElement): void {
    life.listen(el, 'wheel', handleWheel, { passive: true });
    // Classify and deliver before an unrelated target listener can write.
    life.listen(el, 'scroll', handleScroll, { passive: true, capture: true });
    life.listen(el, 'pointerdown', handlePointerDown, { passive: true });
    life.listen(el, 'keydown', handleKeydown);
    life.listen(el, 'touchstart', handleTouchStart, { passive: true });
    life.listen(el, 'touchmove', handleTouchMove, { passive: true });
    life.listen(el, 'touchend', handleTouchEnd, { passive: true });
    life.listen(el, 'touchcancel', handleTouchEnd, { passive: true });
    life.listen(el, 'dragstart', handleDragStart, { capture: true });
    life.listen(document, 'visibilitychange', handleVisibilityChange);
  }

  function detach(): void {
    life.dispose();
    life = createLifetime();
    deps.spring.clearStructuralAppend();
    clearDownGesture();
    clearReaderScrollActivity(false);
    clearScrollbarDrag();
    wheelSession.reset();
    touchSession.reset();
    unclaimed.clear();
    touch.reset();
    // Ownership belongs to the thread and survives replacing its element.
  }

  return {
    attach,
    detach,
    get owner() { return owner; },
    escape: () => leaveBottom('reading'),
    beginRestore: () => leaveBottom('restoring'),
    cancelRestore,
    resumeFollowing,
    beginReaderLayout() {
      if (owner === 'following') unclaimed.clear();
    },
    followBlock,
    waitForScroll: () => unclaimed.waitForScroll(),
    noteProgrammaticWrite,
    translateShownEnd,
    noteOverlayScrollbarStart,
    noteOverlayScrollbarMove,
    noteOverlayScrollbarEnd,
    readerScrollActive,
    debugState: () => ({
      recentDownIntentActive: hasRecentDownIntent(),
      recentDownIntentUntil: Math.round(recentDownIntentUntil),
      scrollbarDragSessionActive: holdingScrollbar(),
      readerScrollActive: readerScrollActive(),
    }),
  };
}
