// User-intent state machine for the sticky-bottom controller
// (useStickToBottom): escape / re-stick / restore-snap consent, gesture
// sessions with observed nested-scroller ownership, recent-down-intent and
// down-landing tracking, scrollbar-drag sessions, selection tracking, and
// transient reader-scroll activity for quiet-work deferral.
//
// Intent is event-sourced, never geometry-inferred: every transition here is
// driven by an attributed wheel/key/touch/pointer/scrollbar gesture paired
// with position observations from the single position ledger (`ledger.ts`).
// The reactive intent flags (`isAtBottom` / `escapedFromLock`) live in the
// controller; this machine reads and flips them through accessor deps.

import { AUTO_FOLLOW_BOTTOM_EPSILON_PX } from './resolver';
import type { ChokepointWriteKind } from './chokepoint';
import type { LedgerObservation } from './ledger';
import type { SpringChase } from './springTypes';
import { nowMs } from '../clock';
import { trace } from './trace';
import type { AttributedReaderInput } from './types';
import { isUiRenderTraceEnabled } from '../uiRenderTrace';
import {
  canConsumeDelta,
  findConsumingNestedScroller,
  scrollDeltaConsumedBelow,
} from './wheelAttribution';
import { observedScrollTopFromEvent, recordScrollEventObservation } from './eventObservation';
import { wheelDeltaPx } from './overlayScrollbar';
import { isMacPlatform } from '../platform';

export const RECENT_DOWN_INTENT_WINDOW_MS = 250;
export const SCROLLBAR_DRAG_SESSION_FAILSAFE_MS = 30_000;
// Gap between consecutive wheel events belonging to the same continuous
// trackpad or mouse gesture session.
const GESTURE_SESSION_GAP_MS = 160;
// Idle tail after the last attributed reader input or scroll event before
// quiet housekeeping resumes and any unacknowledged `scrollBy` epoch retires.
export const READER_SCROLL_IDLE_MS = 180;

export const UP_KEYS: ReadonlySet<string> = new Set(['PageUp', 'ArrowUp', 'Home']);
export const DOWN_KEYS: ReadonlySet<string> = new Set(['PageDown', 'ArrowDown', 'End']);
// The navigation keys the macOS text system binds to scrolling instead of
// the caret. Typed unmodified into an editor, WebKit and Chromium on macOS
// scroll the editor when it can move that way and the scroller otherwise.
const MAC_EDITOR_SCROLL_KEYS: ReadonlySet<string> = new Set(['PageUp', 'PageDown', 'Home', 'End']);

// Interactive elements where Space activates or toggles the control instead of
// scrolling the viewport.
const SPACE_INTERACTIVE_SELECTOR =
  'button, a[href], summary, input, select, [role="button"], [role="checkbox"], [role="switch"], [role="radio"], [role="tab"], [role="menuitem"], [role="option"]';

// Whether the primary button is held, for selection tracking. READ from the
// browser's own button bitmask on every pointer event, never LATCHED from a
// mousedown/mouseup pair (a native drag-and-drop or release outside the window
// drops mouseup).
let primaryButtonHeld = false;
let listenersInstalled = false;

function syncPrimaryButton(event: PointerEvent): void {
  if (event.pointerType === 'touch') return;
  primaryButtonHeld = (event.buttons & 1) !== 0;
}

function releasePrimaryButton(): void {
  primaryButtonHeld = false;
}

function installModuleSelectionListeners(): void {
  if (listenersInstalled) return;
  if (typeof document === 'undefined') return;
  listenersInstalled = true;
  const capture = { capture: true } as const;
  document.addEventListener('pointerdown', syncPrimaryButton, capture);
  document.addEventListener('pointermove', syncPrimaryButton, capture);
  document.addEventListener('pointerup', syncPrimaryButton, capture);
  document.addEventListener('pointercancel', syncPrimaryButton, capture);
  document.addEventListener('dragstart', releasePrimaryButton, capture);
  window.addEventListener('blur', releasePrimaryButton);
}

let platformIsMacForTest: boolean | null = null;

/** Test-only escape hatch to reset the module-global state. */
export function resetScrollIntentModuleStateForTest(): void {
  primaryButtonHeld = false;
  platformIsMacForTest = null;
}

export function setScrollIntentPlatformForTest(isMac: boolean | null): void {
  platformIsMacForTest = isMac;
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
export function isEditableTarget(target: EventTarget | null): boolean {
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
export function navigationKeyScrolls(e: KeyboardEvent): boolean {
  if (!isEditableTarget(e.target)) return true;
  if (e.shiftKey || e.altKey || e.ctrlKey || e.metaKey) return false;
  return MAC_EDITOR_SCROLL_KEYS.has(e.key) && (platformIsMacForTest ?? isMacPlatform());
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

export function isSelectingInside(scrollEl: HTMLElement): boolean {
  if (!primaryButtonHeld) return false;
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
  /** Intent flag: "we want to be glued to the bottom" (isAtBottomState). */
  isAtBottom(): boolean;
  setIsAtBottom(next: boolean): void;
  escaped(): boolean;
  setEscaped(next: boolean): void;
  /**
   * Restore-snap consent. Owned by the controller like the escape flag so
   * `restorePending` can distinguish defensive escape from reader escape.
   */
  restoreConsentArmed(): boolean;
  setRestoreConsentArmed(next: boolean): void;
  /** Trace-data reads only. */
  isNearBottom(): boolean;
  pauseDepth(): number;
  /** Whether the scroller currently has scrollable overflow. */
  isScrollable(): boolean;
  /** Feeds the down-scroll re-stick condition (and trace data). */
  distanceFromBottom(): number;
  /** Farthest from the bottom the scroller reads while clamped there, unable to move down. */
  bottomClampTolerancePx(): number;
  /** Narrowed to what intent may drive: escape bails the chase, re-stick clears the stop request. */
  spring: Pick<SpringChase, 'requestStop' | 'cancel' | 'clearStopRequest' | 'clearStructuralAppend'>;
  /** Classify a raw DOM scrollTop sample through the single position ledger and commit state (scroll event only). */
  observeScrollTop(rawTop: number): LedgerObservation;
  /** Pure read-only classification against current ledger state without mutating `knownTop` or pending shifts. */
  peekScrollTop?(rawTop: number): LedgerObservation;
  /** Lazily seed the ledger's knownTop when unset before a gesture moves the scroller. */
  seedKnownTopIfUnset(): void;
  /** Attributed outer-scroller reader input (never pinch-zoom, typing, or nested-only gestures). */
  onAttributedReaderInput(input: AttributedReaderInput): void;
  /** Any non-authored, non-clamp scroll movement observed on the scroller (for reconnect recovery). */
  onObservedScrollMove(): void;
  /** Fired once reader scrolling settles past the idle tail to retire any pending `unackedShift`. */
  onReaderQuiescent(): void;
  /**
   * A re-stick landed short of a bottom that moved after the gesture aimed
   * at it: bring the view to the bottom via the normal follow path.
   */
  followBottom(): void;
}

export interface ScrollIntent {
  /** Install the wheel/scroll/pointer/key/touch listeners on the element. */
  attach(el: HTMLElement): void;
  /** Remove listeners and reset all transient intent state (keeps restore consent). */
  detach(): void;
  setEscapedFromLock(next: boolean): void;
  /** Defensive escape + arm the one-shot restore-snap consent, in that order. */
  armRestoreSnap(): void;
  restoreConsentArmed(): boolean;
  clearRestoreConsent(): void;
  clearRecentDownIntent(): void;
  clearScrollbarDragSession(): void;
  /** Record a controller write so intent state stays aligned with the ledger. */
  noteProgrammaticWrite(top: number, kind: ChokepointWriteKind): void;
  /** Translate `downIntentShownEnd` when the coordinate frame shifts by `delta`. */
  translateShownEnd(delta: number): void;
  /** OverlayScrollbar drag/click hooks so custom scrollbars share this intent machine. */
  noteOverlayScrollbarStart(): void;
  noteOverlayScrollbarMove(delta: number): void;
  noteOverlayScrollbarEnd(atBottom: boolean): void;
  /** True while the reader is actively scrolling, dragging, touching, or coasting. */
  readerScrollActive(): boolean;
  /** Snapshot of the machine's windows/consent for the dev-hook dump. */
  debugState(): {
    recentDownIntentActive: boolean;
    recentDownIntentUntil: number;
    scrollbarDragSessionActive: boolean;
    scrollbarDragSessionVersion: number;
    restoreSnapArmed: boolean;
    readerScrollActive: boolean;
  };
}

/**
 * What proved a re-stick, written to the `scroll.restick.input` trace. The
 * three call sites, each beside the comparison that proves its value, are
 * pinned by scrollContracts.static.test.ts.
 * - `clamped`: a down input while the scroller already sits at the bottom clamp.
 * - `landed`: a down gesture's scroll landed within its landing tolerance.
 * - `aimed-end`: a down gesture's scroll landed on the end it aimed at.
 * - `scrollbar-release`: a custom scrollbar drag released at the bottom.
 */
type ArrivalProof = 'clamped' | 'landed' | 'aimed-end' | 'scrollbar-release';

interface WheelGestureSession {
  owner: 'self' | 'below';
  direction: -1 | 1;
  nestedEl: Element | null;
  lastInputAt: number;
  lastDeltaPx: number;
}

export function createScrollIntent(deps: ScrollIntentDeps): ScrollIntent {
  installModuleSelectionListeners();

  let recentDownIntentUntil = 0;
  // The bottom target when the latest down input arrived: the end that
  // input aims at. Translated by coordinate-frame shifts (`translateShownEnd`),
  // cleared on absolute placements (`place`), and `-1` when no down input is live.
  let downIntentShownEnd = -1;
  let recentDownIntentVersion = 0;
  let recentDownIntentClearTimer: ReturnType<typeof setTimeout> | null = null;

  // The travel the live down gesture's inputs have requested (cleared by
  // `endDownGestureAim` once both `downLandingPending` and `recentDownIntent`
  // end); see `downLandingTolerancePx`.
  let downGestureRequestedPx = 0;

  // Requested upward travel from an escape that started while the DOM still
  // read clamped at the bottom and has not yet committed a scroll event.
  // Prevents a same-frame trackpad micro-rebound (+1 after -3) from taking
  // the immediate `'clamped'` re-stick before the compositor moves `scrollTop`.
  let uncommittedUpwardPx = 0;

  // A down gesture made while escaped, still waiting for its scroll to land.
  let downLandingPending = false;
  let downLandingTravelPx = 0;
  let downLandingOneEvent = false;

  let scrollbarDragSessionActive = false;
  let scrollbarDragSessionVersion = 0;
  let scrollbarDragSessionFailsafeTimer: ReturnType<typeof setTimeout> | null = null;
  let detachScrollbarDragEnd: (() => void) | undefined;

  let touchStartY: number | null = null;
  let touchStartX: number | null = null;
  let touchActive = false;
  let touchSession: { owner: 'self' | 'below'; direction: -1 | 1; nestedEl: Element | null; lastInputAt: number } | null = null;
  let overlayScrollbarDragging = false;

  // Active wheel gesture session for nested-scroller ownership attribution.
  let wheelSession: WheelGestureSession | null = null;
  // Last unattributed outer scroll movement (direction + timestamp) so
  // nested-to-outer confirmation works regardless of whether WebKit fires
  // `scroll` before or after `wheel`.
  let lastUnattributedMoveDir: -1 | 0 | 1 = 0;
  let lastUnattributedMoveAt = Number.NEGATIVE_INFINITY;

  // Transient reader-scroll activity window (gates quiet housekeeping and
  // schedules `onReaderQuiescent` once momentum settles).
  let readerScrollActiveUntil = 0;
  let readerScrollIdleTimer: ReturnType<typeof setTimeout> | null = null;

  let detachListeners: (() => void) | undefined;

  function scheduleReaderScrollIdleCheck(): void {
    if (readerScrollIdleTimer !== null) return;
    const remaining = Math.max(0, readerScrollActiveUntil - nowMs());
    readerScrollIdleTimer = setTimeout(onReaderScrollIdleTimer, remaining);
  }

  function onReaderScrollIdleTimer(): void {
    readerScrollIdleTimer = null;
    if (touchActive || scrollbarDragSessionActive || overlayScrollbarDragging) return;
    const remaining = readerScrollActiveUntil - nowMs();
    if (remaining > 0) {
      readerScrollIdleTimer = setTimeout(onReaderScrollIdleTimer, remaining);
      return;
    }
    readerScrollActiveUntil = 0;
    uncommittedUpwardPx = 0;
    deps.onReaderQuiescent();
  }

  function touchReaderScrollActivity(): void {
    readerScrollActiveUntil = nowMs() + READER_SCROLL_IDLE_MS;
    scheduleReaderScrollIdleCheck();
  }

  function clearReaderScrollActivity(notifyQuiescent = false): void {
    readerScrollActiveUntil = 0;
    uncommittedUpwardPx = 0;
    touchActive = false;
    overlayScrollbarDragging = false;
    if (readerScrollIdleTimer !== null) {
      clearTimeout(readerScrollIdleTimer);
      readerScrollIdleTimer = null;
    }
    if (notifyQuiescent) deps.onReaderQuiescent();
  }

  function readerScrollActive(): boolean {
    return (
      touchActive
      || scrollbarDragSessionActive
      || overlayScrollbarDragging
      || readerScrollActiveUntil > nowMs()
    );
  }

  function isAttributedMovement(now: number): boolean {
    if (touchActive || scrollbarDragSessionActive || overlayScrollbarDragging) return true;
    if (hasRecentDownIntent() || downLandingPending) return true;
    if (wheelSession !== null && wheelSession.owner === 'self' && now - wheelSession.lastInputAt <= GESTURE_SESSION_GAP_MS) {
      return true;
    }
    return readerScrollActiveUntil > now;
  }

  function clearRecentDownIntent(opts: { bumpVersion?: boolean } = {}): void {
    recentDownIntentUntil = 0;
    if (!downLandingPending) endDownGestureAim();
    if (opts.bumpVersion ?? true) recentDownIntentVersion += 1;
    if (recentDownIntentClearTimer) {
      clearTimeout(recentDownIntentClearTimer);
      recentDownIntentClearTimer = null;
    }
  }

  function clearDownLanding(): void {
    endDownLanding();
    downLandingTravelPx = 0;
  }

  function endDownLanding(): void {
    downLandingPending = false;
    if (!hasRecentDownIntent()) endDownGestureAim();
  }

  function endDownGestureAim(): void {
    downIntentShownEnd = -1;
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
    if (moved === 0) return false;
    if (moved < 0 || moved > downLandingTravelPx + AUTO_FOLLOW_BOTTOM_EPSILON_PX) {
      endDownLanding();
      return false;
    }
    downLandingTravelPx -= moved;
    if (downLandingOneEvent || !(downLandingTravelPx >= 1)) endDownLanding();
    return true;
  }

  function hasRecentDownIntent(): boolean {
    return recentDownIntentUntil > nowMs();
  }

  function extendRecentDownIntent(): void {
    recentDownIntentUntil = nowMs() + RECENT_DOWN_INTENT_WINDOW_MS;
    if (recentDownIntentClearTimer) clearTimeout(recentDownIntentClearTimer);
    const expiresAt = recentDownIntentUntil;
    const version = recentDownIntentVersion;
    recentDownIntentClearTimer = setTimeout(() => {
      if (
        recentDownIntentVersion === version
        && recentDownIntentUntil === expiresAt
      ) clearRecentDownIntent();
    }, RECENT_DOWN_INTENT_WINDOW_MS);
  }

  function clearScrollbarDragSession(opts: { invalidateCapturedScrolls?: boolean } = {}): void {
    scrollbarDragSessionActive = false;
    if (opts.invalidateCapturedScrolls ?? true) scrollbarDragSessionVersion += 1;
    detachScrollbarDragEnd?.();
    detachScrollbarDragEnd = undefined;
    if (scrollbarDragSessionFailsafeTimer) {
      clearTimeout(scrollbarDragSessionFailsafeTimer);
      scrollbarDragSessionFailsafeTimer = null;
    }
    if (readerScrollActiveUntil > nowMs()) scheduleReaderScrollIdleCheck();
  }

  function handleScrollbarDragEnd(): void {
    clearScrollbarDragSession({ invalidateCapturedScrolls: false });
  }

  function armScrollbarDragSession(): void {
    clearScrollbarDragSession({ invalidateCapturedScrolls: false });
    const el = deps.getScrollEl();
    if (el) deps.seedKnownTopIfUnset();
    scrollbarDragSessionActive = true;
    scrollbarDragSessionVersion += 1;
    document.addEventListener('pointerup', handleScrollbarDragEnd, { capture: true });
    document.addEventListener('pointercancel', handleScrollbarDragEnd, { capture: true });
    window.addEventListener('blur', handleScrollbarDragEnd, { capture: true });
    detachScrollbarDragEnd = () => {
      document.removeEventListener('pointerup', handleScrollbarDragEnd, { capture: true });
      document.removeEventListener('pointercancel', handleScrollbarDragEnd, { capture: true });
      window.removeEventListener('blur', handleScrollbarDragEnd, { capture: true });
    };
    scrollbarDragSessionFailsafeTimer = setTimeout(
      handleScrollbarDragEnd,
      SCROLLBAR_DRAG_SESSION_FAILSAFE_MS,
    );
  }

  function restickFromUserInput(source: 'wheel' | 'key' | 'touch' | 'scroll' | 'scrollbar', proof: ArrivalProof): void {
    clearRecentDownIntent({ bumpVersion: false });
    clearDownLanding();
    uncommittedUpwardPx = 0;
    lastUnattributedMoveDir = 0;
    deps.setEscaped(false);
    deps.setIsAtBottom(true);
    deps.spring.clearStopRequest();
    if (isUiRenderTraceEnabled()) trace('scroll.restick.input', () => {
      const el = deps.getScrollEl();
      return {
        source,
        proof,
        scrollTop: el ? Math.round(el.scrollTop) : null,
        distFromBottom: el ? Math.round(deps.distanceFromBottom()) : null,
      };
    });
  }

  /**
   * `travelPx` is the landing budget the scroll may spend; `requestedPx` is the
   * travel the input itself asked for, which sizes the landing tolerance. They
   * differ for touch, whose fling travel is unknown but whose finger travel is.
   */
  function recordRecentDownIntent(
    source: 'wheel' | 'key' | 'touch',
    travelPx: number,
    oneEvent: boolean,
    requestedPx: number,
  ): void {
    deps.onAttributedReaderInput({ source, direction: 1 });
    if (!deps.escaped()) return;
    const startsGesture = !downLandingPending && !hasRecentDownIntent();
    touchReaderScrollActivity();
    deps.spring.clearStructuralAppend();
    deps.setRestoreConsentArmed(false);
    recentDownIntentVersion += 1;
    extendRecentDownIntent();
    downLandingTravelPx = downLandingPending && !downLandingOneEvent && !oneEvent
      ? downLandingTravelPx + travelPx
      : travelPx;
    downLandingOneEvent = oneEvent;
    downLandingPending = true;
    const el = deps.getScrollEl();
    if (el) deps.seedKnownTopIfUnset();
    const distFromBottom = el ? deps.distanceFromBottom() : 0;
    const scrollTopNow = el ? Math.max(0, el.scrollTop) : -1;
    downIntentShownEnd = el ? scrollTopNow + distFromBottom : -1;
    downGestureRequestedPx = startsGesture ? requestedPx : downGestureRequestedPx + requestedPx;
    if (isUiRenderTraceEnabled()) trace('scroll.intent.down', () => ({
      source,
      recentDownIntentUntil: Math.round(recentDownIntentUntil),
      scrollTop: el ? Math.round(el.scrollTop) : null,
      distFromBottom: el ? Math.round(distFromBottom) : null,
      shownEnd: Math.round(downIntentShownEnd),
      landingTolerancePx: downLandingTolerancePx(),
      escapedFromLockState: deps.escaped(),
    }));
    // Wheel-down while already clamped at the bottom produces no scroll
    // event, so arrival is proven here or never. Hold back if an upward input
    // from the clamp has not committed its scroll yet and this down input has
    // not offset its requested travel (same-frame trackpad micro-rebound).
    if (el && distFromBottom <= deps.bottomClampTolerancePx()) {
      if (uncommittedUpwardPx > 0) {
        uncommittedUpwardPx = Math.max(0, uncommittedUpwardPx - requestedPx);
      }
      if (uncommittedUpwardPx === 0) {
        restickFromUserInput(source, 'clamped');
      }
    }
  }

  function noteProgrammaticWrite(_top: number, kind: ChokepointWriteKind): void {
    lastUnattributedMoveDir = 0;
    if (kind === 'place' || kind === 'follow') {
      // An End key's travel never runs out; a controller placement or follow
      // write ends it as spending would. Coordinate-frame shifts keep it live.
      if (downLandingPending && downLandingTravelPx === Number.POSITIVE_INFINITY && !downLandingOneEvent) {
        endDownLanding();
      }
      if (kind === 'place') {
        downIntentShownEnd = -1;
        uncommittedUpwardPx = 0;
      }
    }
  }

  function translateShownEnd(delta: number): void {
    if (downIntentShownEnd >= 0 && Number.isFinite(delta) && delta !== 0) {
      downIntentShownEnd = Math.max(0, downIntentShownEnd + delta);
    }
  }

  function setEscapedFromLock(next: boolean): void {
    if (!next && !scrollbarDragSessionActive) clearScrollbarDragSession();
    if (!next) {
      wheelSession = null;
      touchSession = null;
      uncommittedUpwardPx = 0;
      lastUnattributedMoveDir = 0;
    }
    clearDownLanding();
    if (next) {
      clearRecentDownIntent();
      deps.spring.requestStop();
      deps.spring.cancel();
      deps.setRestoreConsentArmed(false);
    }
    if (deps.escaped() === next) return;
    const previousIsAtBottom = deps.isAtBottom();
    deps.setEscaped(next);
    if (next) {
      deps.setIsAtBottom(false);
    }
    if (isUiRenderTraceEnabled()) trace('scroll.escape.set', () => {
      const el = deps.getScrollEl();
      return {
        next,
        previousIsAtBottom,
        isAtBottomState: deps.isAtBottom(),
        pauseDepth: deps.pauseDepth(),
        isNearBottomState: deps.isNearBottom(),
        scrollTop: el ? Math.round(el.scrollTop) : null,
        scrollHeight: el ? Math.round(el.scrollHeight) : null,
        clientHeight: el ? Math.round(el.clientHeight) : null,
      };
    });
  }

  function armRestoreSnap(): void {
    setEscapedFromLock(true);
    deps.setRestoreConsentArmed(true);
    if (isUiRenderTraceEnabled()) trace('scroll.restoreSnap.arm', () => ({
      isAtBottomState: deps.isAtBottom(),
      escapedFromLockState: deps.escaped(),
      pauseDepth: deps.pauseDepth(),
    }));
  }

  // ===== DOM handlers =====
  function targetIsInsideScrollEl(e: Event): boolean {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return false;
    let cur: Element | null = e.target instanceof Element ? e.target : null;
    while (cur) {
      if (cur === scrollEl) return true;
      cur = cur.parentElement;
    }
    return false;
  }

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
    deps.onAttributedReaderInput({ source, direction });
    touchReaderScrollActivity();
    deps.spring.clearStructuralAppend();
    if (source !== 'pointer') clearScrollbarDragSession();
    if (!deps.escaped() && isUiRenderTraceEnabled()) {
      trace('scroll.intent.escape', () => ({
        source,
        scrollTop: Math.round(scrollEl.scrollTop),
        isAtBottomState: deps.isAtBottom(),
        escapedFromLockState: deps.escaped(),
      }));
    }
    setEscapedFromLock(true);
  }

  function hasCorrelatedOuterMove(dir: -1 | 1, scrollEl: HTMLElement, now: number): boolean {
    if (
      lastUnattributedMoveDir === dir
      && now - lastUnattributedMoveAt <= GESTURE_SESSION_GAP_MS
    ) {
      lastUnattributedMoveDir = 0;
      return true;
    }
    // Pure read-only check so wheel/touch handlers never mutate ledger state
    // or swallow the real `scroll` event that follows.
    const obs = (deps.peekScrollTop ?? deps.observeScrollTop)(scrollEl.scrollTop);
    if (obs.kind === 'moved' && !obs.ambiguousShift) {
      const moveDir: -1 | 1 = obs.delta < 0 ? -1 : 1;
      if (moveDir === dir) {
        lastUnattributedMoveDir = 0;
        return true;
      }
      lastUnattributedMoveDir = moveDir;
      lastUnattributedMoveAt = now;
    }
    return false;
  }

  function applyDirectedInput(
    source: 'wheel' | 'key' | 'touch',
    dir: -1 | 1,
    scrollable: boolean,
    onScrollable: () => void,
  ): void {
    if (!scrollable) {
      // Short non-scrollable viewports never escape bottom-follow, but still
      // notify attributed reader input so upward paging can probe.
      deps.onAttributedReaderInput({ source, direction: dir });
      return;
    }
    onScrollable();
  }

  function applyWheelDirection(dir: -1 | 1, deltaPx: number): void {
    if (dir < 0) {
      escapeFromUserInput('wheel', -1, deltaPx);
      return;
    }
    recordRecentDownIntent('wheel', deltaPx, false, deltaPx);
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
    recordRecentDownIntent('touch', Number.POSITIVE_INFINITY, true, fingerPx);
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
    if (!targetIsInsideScrollEl(e)) return;

    const dir: -1 | 1 = e.deltaY < 0 ? -1 : 1;
    const scrollable = deps.isScrollable();
    const deltaPx = scrollable ? wheelDeltaMagnitudePx(e, scrollEl) : 0;
    const now = nowMs();

    // Continuing a nested-owned gesture session over the same nested scroller:
    // keep ownership with the nested box (absorbing macOS elastic rubber-band
    // past its top/bottom edge) unless the outer scroller actually moves in
    // the same direction. Applies on short non-scrollable windows too so a
    // nested rubber-band never spuriously triggers upward outer paging.
    if (
      wheelSession !== null
      && wheelSession.owner === 'below'
      && wheelSession.direction === dir
      && now - wheelSession.lastInputAt <= GESTURE_SESSION_GAP_MS
      && wheelSession.nestedEl !== null
      && wheelSession.nestedEl.isConnected
      && e.target instanceof Node
      && wheelSession.nestedEl.contains(e.target)
    ) {
      wheelSession.lastInputAt = now;
      wheelSession.lastDeltaPx = deltaPx;
      if (scrollable && hasCorrelatedOuterMove(dir, scrollEl, now)) {
        wheelSession.owner = 'self';
        applyWheelDirection(dir, deltaPx);
      }
      return;
    }

    // A live nested-owned session in the other direction (the rebound as a
    // trackpad lifts) is settled before it is replaced: if the outer scroller
    // already moved its way, that chained travel is the reader's.
    if (
      wheelSession !== null
      && wheelSession.owner === 'below'
      && wheelSession.direction !== dir
      && now - wheelSession.lastInputAt <= GESTURE_SESSION_GAP_MS
      && scrollable
      && hasCorrelatedOuterMove(wheelSession.direction, scrollEl, now)
    ) {
      applyWheelDirection(wheelSession.direction, wheelSession.lastDeltaPx);
    }

    const consumingNested = findConsumingNestedScroller(e.target, scrollEl, e.deltaY);
    if (consumingNested !== null) {
      wheelSession = {
        owner: 'below',
        direction: dir,
        nestedEl: consumingNested,
        lastInputAt: now,
        lastDeltaPx: deltaPx,
      };
      if (scrollable && hasCorrelatedOuterMove(dir, scrollEl, now)) {
        wheelSession.owner = 'self';
        applyWheelDirection(dir, deltaPx);
      }
      return;
    }

    wheelSession = {
      owner: 'self',
      direction: dir,
      nestedEl: null,
      lastInputAt: now,
      lastDeltaPx: deltaPx,
    };
    lastUnattributedMoveDir = 0;
    applyDirectedInput('wheel', dir, scrollable, () => applyWheelDirection(dir, deltaPx));
  }

  function handlePointerDown(e: PointerEvent): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    if (!deps.isScrollable()) return;
    if (!targetIsInsideScrollEl(e)) return;
    if (e.button === 1) {
      escapeFromUserInput('pointer', 0);
      return;
    }

    if (e.isPrimary === false) return;

    if (!inScrollbarGutter(scrollEl, e)) return;

    if (isUiRenderTraceEnabled()) trace('scroll.pointer.intent', () => ({
      clientX: Math.round(e.clientX),
      scrollbarWidth: Math.round(scrollEl.offsetWidth - scrollEl.clientWidth),
      scrollTop: Math.round(scrollEl.scrollTop),
      isAtBottomState: deps.isAtBottom(),
      escapedFromLockState: deps.escaped(),
    }));
    escapeFromUserInput('pointer', 0);
    armScrollbarDragSession();
  }

  function handleScroll(event: Event): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    // Capture-phase registration also delivers descendant scroll events; ignore them.
    if (event.target !== scrollEl) return;
    const observed = observedScrollTopFromEvent(event);
    const rawTop = observed ?? scrollEl.scrollTop;
    if (observed === undefined) recordScrollEventObservation(event, rawTop);

    const obs = deps.observeScrollTop(rawTop);
    if (obs.kind === 'clamp') {
      uncommittedUpwardPx = 0;
      endDownLanding();
      return;
    }
    if (obs.kind === 'authored' || obs.kind === 'elastic') {
      // Even before any prior write seeds `knownTop` (e.g. during an async
      // anchor restore), an active drag-selection scroll must still escape
      // and advance the reader-gesture epoch. Gated strictly on `initialized`
      // so a zero-travel pre-commit duplicate from an authored shift never
      // falsely escapes a stationary selection.
      if (obs.kind === 'authored' && obs.initialized === true && isSelectingInside(scrollEl)) {
        deps.onAttributedReaderInput({ source: 'pointer', direction: 0 });
        touchReaderScrollActivity();
        setEscapedFromLock(true);
      }
      return;
    }

    // `obs.kind === 'moved'`
    const now = nowMs();
    const moveDir: -1 | 1 = obs.delta < 0 ? -1 : 1;

    if (isUiRenderTraceEnabled()) trace('scroll.scrollEvent', () => ({
      scrollTop: Math.round(obs.top),
      delta: Math.round(obs.delta),
      distFromBottom: Math.round(obs.distFromBottom),
      ambiguousShift: obs.ambiguousShift,
      isAtBottomState: deps.isAtBottom(),
      escapedFromLockState: deps.escaped(),
      pauseDepth: deps.pauseDepth(),
      isNearBottomState: deps.isNearBottom(),
    }));

    // Travel whose direction pending `scrollBy` epochs leave unproven must
    // never infer reader movement, selection autoscroll, nested takeover, or
    // bottom re-stick.
    if (obs.ambiguousShift) return;

    uncommittedUpwardPx = 0;
    deps.onObservedScrollMove();

    // Confirm nested-to-outer takeover if a `'below'` wheel or touch session
    // is live in the same direction (covers both Chromium chaining and WebKit
    // wheel-before-scroll misattribution).
    if (
      wheelSession !== null
      && wheelSession.owner === 'below'
      && wheelSession.direction === moveDir
      && now - wheelSession.lastInputAt <= GESTURE_SESSION_GAP_MS
    ) {
      wheelSession.owner = 'self';
      wheelSession.lastInputAt = now;
      lastUnattributedMoveDir = 0;
      applyWheelDirection(moveDir, wheelSession.lastDeltaPx);
    } else if (
      touchSession !== null
      && touchSession.owner === 'below'
      && touchSession.direction === moveDir
      && (touchActive || now - touchSession.lastInputAt <= GESTURE_SESSION_GAP_MS)
    ) {
      touchSession.owner = 'self';
      touchSession.lastInputAt = now;
      lastUnattributedMoveDir = 0;
      applyTouchDirection(moveDir, obs.delta, touchActive);
    } else if (!isAttributedMovement(now)) {
      lastUnattributedMoveDir = moveDir;
      lastUnattributedMoveAt = now;
    }

    if (isAttributedMovement(now)) {
      touchReaderScrollActivity();
    }

    if (scrollbarDragSessionActive && obs.delta < 0) {
      escapeFromUserInput('pointer', -1);
    }

    if (isSelectingInside(scrollEl)) {
      if (isUiRenderTraceEnabled()) trace('scroll.scrollEvent.escapeSelection', () => ({
        scrollTop: Math.round(obs.top),
      }));
      deps.onAttributedReaderInput({ source: 'pointer', direction: moveDir });
      touchReaderScrollActivity();
      setEscapedFromLock(true);
      return;
    }

    // Capture the aimed-at end and the gesture's landing tolerance BEFORE
    // `spendDownLanding`: spending the final pixel of travel ends the gesture's
    // aim before the landing comparison below runs.
    const shownEndAtEvent = downIntentShownEnd;
    const gestureTolerance = downLandingTolerancePx();
    const downLandingAtEvent = downLandingPending && spendDownLanding(obs.delta);
    if (obs.delta > 0 && hasRecentDownIntent()) {
      extendRecentDownIntent();
    }

    if (!deps.escaped() || obs.delta <= 0) return;

    // A native scrollbar drag records no down travel; dragging the thumb to
    // the end is the request, so it keeps the full landing band.
    const tolerance = scrollbarDragSessionActive ? AUTO_FOLLOW_BOTTOM_EPSILON_PX : gestureTolerance;
    const landedAtBottom =
      obs.distFromBottom <= tolerance
      && (hasRecentDownIntent() || scrollbarDragSessionActive || downLandingAtEvent);
    const reachedShownEnd =
      downLandingAtEvent
      && shownEndAtEvent >= 0
      && Math.abs(obs.top - shownEndAtEvent) <= tolerance;

    if (landedAtBottom || reachedShownEnd) {
      restickFromUserInput('scroll', landedAtBottom ? 'landed' : 'aimed-end');
      if (obs.distFromBottom > tolerance) {
        deps.followBottom();
      }
    }
  }

  // Keydown / touch handlers (intent signals).
  function handleKeydown(e: KeyboardEvent): void {
    const scrollEl = deps.getScrollEl();
    const delta = navigationKeyScrollDelta(e, scrollEl);
    if (delta === 0) return;
    const dir: -1 | 1 = delta < 0 ? -1 : 1;
    applyDirectedInput('key', dir, scrollEl !== undefined && deps.isScrollable(), () => {
      if (delta < 0) escapeFromUserInput('key', -1, Math.abs(delta));
      else if (e.key === 'End') {
        recordRecentDownIntent('key', Number.POSITIVE_INFINITY, false, Number.POSITIVE_INFINITY);
      } else if (e.key === 'PageDown' || e.key === ' ') {
        const pagePx = scrollEl?.clientHeight ?? 0;
        recordRecentDownIntent('key', pagePx, false, pagePx);
      } else {
        // ArrowDown: one line step, whose size the browser picks; it is always
        // wider than the landing band.
        recordRecentDownIntent('key', Number.POSITIVE_INFINITY, true, Number.POSITIVE_INFINITY);
      }
    });
  }

  function handleTouchStart(e: TouchEvent): void {
    touchSession = null;
    touchActive = false;
    touchStartY = e.touches[0]?.clientY ?? null;
    touchStartX = e.touches[0]?.clientX ?? null;
  }

  function handleTouchMove(e: TouchEvent): void {
    if (touchStartY === null) return;
    const y = e.touches[0]?.clientY ?? touchStartY;
    const x = e.touches[0]?.clientX ?? touchStartX ?? 0;
    const dy = y - touchStartY;
    const dx = touchStartX === null ? 0 : x - touchStartX;
    // Jitter below a pixel either way leaves the baseline in place, so a slow
    // drag accumulates until its travel counts instead of being dropped step
    // by step.
    if (Math.abs(dx) <= 1 && Math.abs(dy) <= 1) return;
    touchStartY = y;
    touchStartX = x;
    if (Math.abs(dx) > Math.abs(dy)) return;

    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    // Finger moving down (`dy > 0`) scrolls content up (`dir = -1`); finger
    // moving up (`dy < 0`) scrolls content down (`dir = +1`).
    const dir: -1 | 1 = dy > 0 ? -1 : 1;
    const scrollable = deps.isScrollable();
    const now = nowMs();

    // Continuing a nested-owned vertical touch drag over the same nested box:
    // keep ownership with the nested box when it reaches its edge unless the
    // outer scroller actually moves in `dir`.
    if (
      touchSession !== null
      && touchSession.owner === 'below'
      && touchSession.direction === dir
      && touchSession.nestedEl !== null
      && touchSession.nestedEl.isConnected
      && e.target instanceof Node
      && touchSession.nestedEl.contains(e.target)
    ) {
      touchSession.lastInputAt = now;
      if (scrollable && hasCorrelatedOuterMove(dir, scrollEl, now)) {
        touchSession.owner = 'self';
        applyTouchDirection(dir, -dy);
      }
      return;
    }

    // A live nested-owned drag in the other direction (the finger reversing
    // as it lifts) is settled before it is replaced: if the outer scroller
    // already moved its way, that chained travel is the reader's. Its finger
    // travel went to the nested box, so a settled down drag must reach the clamp.
    if (
      touchSession !== null
      && touchSession.owner === 'below'
      && touchSession.direction !== dir
      && scrollable
      && hasCorrelatedOuterMove(touchSession.direction, scrollEl, now)
    ) {
      applyTouchDirection(touchSession.direction, 0);
    }

    const consumingNested = findConsumingNestedScroller(e.target, scrollEl, dir);
    if (consumingNested !== null) {
      touchSession = { owner: 'below', direction: dir, nestedEl: consumingNested, lastInputAt: now };
      if (scrollable && hasCorrelatedOuterMove(dir, scrollEl, now)) {
        touchSession.owner = 'self';
        applyTouchDirection(dir, -dy);
      }
      return;
    }

    touchSession = { owner: 'self', direction: dir, nestedEl: null, lastInputAt: now };
    applyDirectedInput('touch', dir, scrollable, () => applyTouchDirection(dir, -dy));
  }

  function handleTouchEnd(): void {
    const scrollEl = deps.getScrollEl();
    const now = nowMs();
    touchActive = false;
    touchStartY = null;
    touchStartX = null;
    if (touchSession !== null && touchSession.owner === 'below') {
      if (scrollEl && deps.isScrollable() && hasCorrelatedOuterMove(touchSession.direction, scrollEl, now)) {
        const dir = touchSession.direction;
        touchSession = null;
        applyTouchDirection(dir, 0, false);
      } else {
        touchSession.lastInputAt = now;
      }
    } else {
      touchSession = null;
    }
    if (readerScrollActiveUntil > now) scheduleReaderScrollIdleCheck();
  }

  function handleDragStart(e: DragEvent): void {
    const target = e.target instanceof Element ? e.target : null;
    if (target?.closest('[draggable="true"]')) return;
    e.preventDefault();
    primaryButtonHeld = (e.buttons & 1) !== 0;
  }

  function handleVisibilityChange(): void {
    if (typeof document !== 'undefined' && document.hidden) {
      clearReaderScrollActivity(true);
    }
  }

  function noteOverlayScrollbarStart(): void {
    overlayScrollbarDragging = true;
    wheelSession = null;
    touchSession = null;
    uncommittedUpwardPx = 0;
    lastUnattributedMoveDir = 0;
    escapeFromUserInput('scrollbar', 0);
  }

  function noteOverlayScrollbarMove(delta: number): void {
    lastUnattributedMoveDir = 0;
    touchReaderScrollActivity();
    if (!overlayScrollbarDragging) {
      const dir: -1 | 0 | 1 = delta < 0 ? -1 : delta > 0 ? 1 : 0;
      deps.onAttributedReaderInput({ source: 'scrollbar', direction: dir });
      if (delta < 0) setEscapedFromLock(true);
    } else if (delta < 0) {
      setEscapedFromLock(true);
    }
  }

  function noteOverlayScrollbarEnd(atBottom: boolean): void {
    overlayScrollbarDragging = false;
    if (atBottom && deps.escaped()) {
      restickFromUserInput('scrollbar', 'scrollbar-release');
    }
    if (readerScrollActiveUntil > nowMs()) {
      scheduleReaderScrollIdleCheck();
    } else {
      deps.onReaderQuiescent();
    }
  }

  function attach(el: HTMLElement): void {
    el.addEventListener('wheel', handleWheel, { passive: true });
    // Capture on the target runs before the virtualizer's ordinary listener.
    // That lets both owners share this machine's one scrollTop observation.
    el.addEventListener('scroll', handleScroll, { passive: true, capture: true });
    el.addEventListener('pointerdown', handlePointerDown, { passive: true });
    el.addEventListener('keydown', handleKeydown);
    el.addEventListener('touchstart', handleTouchStart, { passive: true });
    el.addEventListener('touchmove', handleTouchMove, { passive: true });
    el.addEventListener('touchend', handleTouchEnd, { passive: true });
    el.addEventListener('touchcancel', handleTouchEnd, { passive: true });
    el.addEventListener('dragstart', handleDragStart, { capture: true });
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', handleVisibilityChange);
    }
    detachListeners = () => {
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', handleVisibilityChange);
      }
      el.removeEventListener('dragstart', handleDragStart, { capture: true });
      el.removeEventListener('wheel', handleWheel);
      el.removeEventListener('scroll', handleScroll, { capture: true });
      el.removeEventListener('pointerdown', handlePointerDown);
      el.removeEventListener('keydown', handleKeydown);
      el.removeEventListener('touchstart', handleTouchStart);
      el.removeEventListener('touchmove', handleTouchMove);
      el.removeEventListener('touchend', handleTouchEnd);
      el.removeEventListener('touchcancel', handleTouchEnd);
    };
  }

  function detach(): void {
    detachListeners?.();
    detachListeners = undefined;
    deps.spring.clearStructuralAppend();
    clearRecentDownIntent();
    clearDownLanding();
    clearScrollbarDragSession();
    clearReaderScrollActivity(false);
    wheelSession = null;
    touchSession = null;
    uncommittedUpwardPx = 0;
    lastUnattributedMoveDir = 0;
    lastUnattributedMoveAt = Number.NEGATIVE_INFINITY;
    touchStartY = null;
    touchStartX = null;
    // DELIBERATELY leave restore consent untouched across mount-time detach().
  }

  return {
    attach,
    detach,
    setEscapedFromLock,
    armRestoreSnap,
    restoreConsentArmed: () => deps.restoreConsentArmed(),
    clearRestoreConsent: () => {
      deps.setRestoreConsentArmed(false);
    },
    clearRecentDownIntent: () => {
      clearRecentDownIntent();
      clearDownLanding();
    },
    clearScrollbarDragSession: () => clearScrollbarDragSession(),
    noteProgrammaticWrite,
    translateShownEnd,
    noteOverlayScrollbarStart,
    noteOverlayScrollbarMove,
    noteOverlayScrollbarEnd,
    readerScrollActive,
    debugState: () => ({
      recentDownIntentActive: hasRecentDownIntent(),
      recentDownIntentUntil: Math.round(recentDownIntentUntil),
      scrollbarDragSessionActive,
      scrollbarDragSessionVersion,
      restoreSnapArmed: deps.restoreConsentArmed(),
      readerScrollActive: readerScrollActive(),
    }),
  };
}
