// User-intent state machine for the sticky-bottom controller
// (useStickToBottom): escape / re-stick / restore-snap consent, the
// recent-down-intent window, scrollbar-drag sessions, selection
// tracking, and the classification machinery that separates user
// scrolls from programmatic ones (the token ring for controller writes —
// the chokepoint the controller performs EVERY programmatic scroll
// through, including the virtualizer's routed scrollToIndex targets).
//
// Intent is event-sourced, never geometry-inferred: every transition
// here is driven by a wheel/key/touch/pointer/scroll event, not by
// observing where scrollTop happens to be. The reactive intent flags
// (isAtBottom / escapedFromLock) live in the controller — templates
// subscribe to them — and the machine reads and flips them through
// accessor deps. The machine owns everything else: its DOM listeners
// (attach/detach), the down-intent and drag-session windows, and the
// one-shot restore consent.

import { ARRIVAL_DISTANCE_PX, AUTO_FOLLOW_BOTTOM_EPSILON_PX, withinArrivalBand } from './resolver';
import type { SpringChase } from './springTypes';
import { nowMs } from './time';
import { trace } from './trace';
import { isUiRenderTraceEnabled } from '../uiRenderTrace';
import { canConsumeDelta, scrollDeltaConsumedBelow, touchDragConsumedBelow, wheelConsumedBelow } from './wheelAttribution';
import { observedScrollTopFromEvent, recordScrollEventObservation } from './eventObservation';
import { wheelDeltaPx } from './overlayScrollbar';
import { isMacPlatform } from '../platform';

const RECENT_DOWN_INTENT_WINDOW_MS = 250;
const SCROLLBAR_DRAG_SESSION_FAILSAFE_MS = 30_000;
const PROGRAMMATIC_SCROLL_EVENT_TOKEN_TTL_MS = 500;
const MAX_PROGRAMMATIC_SCROLL_EVENT_TOKENS = 128;
const PROGRAMMATIC_SCROLL_EVENT_DUPLICATE_BUDGET = 4;
// The 1ms deferral before scroll-intent interpretation, so a concurrent
// ResizeObserver callback can stamp its resize classification first.
// Exported because the observer side schedules its resizeDifference
// clears to land strictly AFTER this window.
export const RESIZE_CLEAR_PADDING_MS = 1;

export const UP_KEYS: ReadonlySet<string> = new Set(['PageUp', 'ArrowUp', 'Home']);
export const DOWN_KEYS: ReadonlySet<string> = new Set(['PageDown', 'ArrowDown', 'End']);
// The navigation keys the macOS text system binds to scrolling instead of
// the caret. Typed unmodified into an editor, WebKit and Chromium on macOS
// scroll the editor when it can move that way and the scroller otherwise.
const MAC_EDITOR_SCROLL_KEYS: ReadonlySet<string> = new Set(['PageUp', 'PageDown', 'Home', 'End']);

// Whether the primary button is held, for selection tracking. READ from the
// browser's own button bitmask on every pointer event, never LATCHED from a
// mousedown/mouseup pair. The pair is not guaranteed: a native drag-and-drop
// (a pane title handle, a sidebar row, a browser tab) fires mousedown and
// then no mouseup or click at all, a release outside the window or one
// swallowed by a capture listener does the same, and a latched "held" then
// outlived the gesture until the next click. For that whole stretch
// `isSelectingInside` was true for any caret near a timeline, so every
// spring re-armed without moving and no pane followed, with `isAtBottom`
// still true and therefore no jump button (bug-report-20260903T221457Z).
// `dragstart` clears synchronously because a native drag takes the pointer
// away (no pointer events arrive until the drop); `pointermove` resyncs on
// the next movement for anything else that lost its release. Touch is
// excluded: a finger on the timeline is a scroll or a tap, and touch
// text selection is the platform's long-press, outside this stream.
//
// A drag that starts INSIDE the scroller from anything but an explicit
// `draggable="true"` element is vetoed (`handleDragStart`). Pressing on
// already-selected timeline text and moving would otherwise pick the
// selection up as a native drag session owned by the browser process, and
// the app has no drop target for it. The veto keeps the pointer with the
// page, so the held state is re-read from the event's own button bitmask
// after the document-level clear above ran.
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
const TEXT_INPUT_TYPES: ReadonlySet<string> = new Set(['text', 'search', 'url', 'tel', 'email', 'password', 'number']);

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

/** Which way a navigation key scrolls `scrollEl`: -1 up, 1 down, 0 when it
 * does not. A key typed into an editor inside the scroller (a message being
 * edited, a review comment) moves its caret unless macOS binds it to
 * scrolling, and a key that scrolls moves the first box from its target up
 * that can move its way: the editor it was typed into, then a nested
 * scroller. */
export function navigationKeyScrollDelta(e: KeyboardEvent, scrollEl: HTMLElement | null | undefined): -1 | 0 | 1 {
  const up = UP_KEYS.has(e.key);
  if (!up && !DOWN_KEYS.has(e.key)) return 0;
  if (!navigationKeyScrolls(e)) return 0;
  const delta = up ? -1 : 1;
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
  // Match upstream: a selection counts if it crosses the scroll element
  // in either direction. Drag-select inside the timeline OR a selection
  // whose anchor sits in the timeline both pause auto-scroll.
  return (
    range.commonAncestorContainer.contains(scrollEl) ||
    scrollEl.contains(range.commonAncestorContainer)
  );
}

// Everything the machine needs from the controller. The reactive flags
// are accessor pairs because they are runes ($state) owned by the
// controller closure; the rest is geometry and the spring instance
// (escape bails the chase, re-stick clears the stop request).
export interface ScrollIntentDeps {
  getScrollEl(): HTMLElement | undefined;
  /** Intent flag: "we want to be glued to the bottom" (isAtBottomState). */
  isAtBottom(): boolean;
  setIsAtBottom(next: boolean): void;
  escaped(): boolean;
  setEscaped(next: boolean): void;
  /**
   * Restore-snap consent (see the section comment in createScrollIntent).
   * Owned by the controller like the escape flag so its public
   * `restorePending` can tell the defensive escape from a reader's.
   */
  restoreConsentArmed(): boolean;
  setRestoreConsentArmed(next: boolean): void;
  /** Trace-data reads only. */
  isNearBottom(): boolean;
  pauseDepth(): number;
  /** Feeds the down-scroll re-stick condition (and trace data). */
  distanceFromBottom(): number;
  /** Behavioral refresh of the geometric near-bottom flag; returns the distance. */
  refreshIsNearBottom(): number;
  /** Narrowed to what intent may drive: escape bails the chase, re-stick clears the stop request. */
  spring: Pick<SpringChase, 'requestStop' | 'cancel' | 'clearStopRequest' | 'clearStructuralAppend'>;
  /**
   * One-shot sample of "this scroll event is correlated with a content
   * resize" (observer-owned resizeDifference plus the one-event untagged
   * budget). Returns the correlation flag and consumes one budget unit.
   */
  sampleResizeCorrelation(): boolean;
  /**
   * Raw resizeDifference: the content height delta a correlated scroll
   * event moved with. Tells an anchoring shift from the reader's own
   * movement on the arrival path, and feeds trace data.
   */
  resizeDifferenceNow(): number;
  /**
   * A scroll event classified as USER-driven landed at `top`: untagged
   * (no programmatic token matched) and not resize-correlated. Updates
   * the controller's provenance ledger — the ledger's invariant is
   * that every EXPLAINED mover records its position, leaving the
   * browser's max-scroll clamp as the only mover the ledger cannot
   * account for. Resize-correlated events are deliberately excluded:
   * a clamp's scroll event is exactly one of those, and recording it
   * would launder the very evidence the sentinel's snap recovery
   * requires.
   */
  noteUserScroll(top: number): void;
  /** The provenance ledger's last explained scrollTop (chokepoint). */
  lastExplainedScrollTop(): number | null;
  /** Accepted outer-scroll intent, before the browser moves. */
  onScrollInput?(): void;
  /**
   * A re-stick landed short of a bottom that moved after the gesture
   * aimed at it: bring the view to the bottom the way growth under a
   * pinned reader is followed.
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
  /**
   * Record a controller scrollTop write: tags the resulting scroll event
   * via the token ring and updates the re-stick direction baseline.
   */
  noteProgrammaticWrite(top: number): void;
  /**
   * Seed the re-stick direction baseline from a post-layout read when attach
   * skipped the mount-time DOM read.
   */
  seedObservedScrollTopIfUnset(top: number): void;
  /** Snapshot of the machine's windows/consent for the dev-hook dump. */
  debugState(): {
    recentDownIntentActive: boolean;
    recentDownIntentUntil: number;
    scrollbarDragSessionActive: boolean;
    scrollbarDragSessionVersion: number;
    restoreSnapArmed: boolean;
  };
}

// A scroll range shrinking beneath scrollTop (a banner row growing the
// viewport, a spacer remeasure) makes the browser clamp scrollTop to the
// new maximum and report it as one untagged scroll event. The observers
// classify that clamp through resizeDifference when their geometry sample
// precedes the event; a sample delivered after it would leave the clamp
// read as reader input, which cancels a pending reconnect catch-up. The
// event's shape is exclusive either way: it lands at the maximum from an
// explained position beyond it, which no gesture reaches because a gesture
// ends at or short of the maximum that already held.
export function isNativeClampEvent(
  top: number,
  distanceFromBottom: number,
  explained: number | null,
): boolean {
  return explained !== null
    && withinArrivalBand(distanceFromBottom, 0)
    && explained - (top + distanceFromBottom) > ARRIVAL_DISTANCE_PX;
}

export function createScrollIntent(deps: ScrollIntentDeps): ScrollIntent {
  installModuleSelectionListeners();

  // Fixed-cap parallel storage avoids allocating one token object for every
  // spring frame. At 165 Hz across four panes that object churn was visible in
  // the allocation profile even though the ring itself stays below its 500 ms
  // lifetime bound. Compaction below preserves the prior FIFO semantics.
  const programmaticTokenTops = new Float64Array(MAX_PROGRAMMATIC_SCROLL_EVENT_TOKENS);
  const programmaticTokenExpirations = new Float64Array(MAX_PROGRAMMATIC_SCROLL_EVENT_TOKENS);
  const programmaticTokenRemaining = new Uint8Array(MAX_PROGRAMMATIC_SCROLL_EVENT_TOKENS);
  let programmaticTokenCount = 0;

  let recentDownIntentUntil = 0;
  // The bottom target when the latest down input arrived: the end that
  // input aims at. The browser clamps a gesture to the end that stood when
  // it computed the gesture, so the gesture lands there even when the
  // bottom moves while it is in flight (rows mounting at the tail measure
  // taller than their estimate; an End key's smooth scroll keeps the
  // target it started with). Landing on it counts as reaching the bottom.
  // A position past it is not arrival: content inserted above shifts
  // every position, and a step computed after the bottom moved passed it
  // without aiming there. -1 when no down input is live: neither the
  // recent window nor a pending landing (below), which can arrive late.
  let downIntentShownEnd = -1;
  let recentDownIntentVersion = 0;
  let recentDownIntentClearTimer: ReturnType<typeof setTimeout> | null = null;
  // A down gesture made while escaped, still waiting for its scroll to land.
  // Unlike the recent-down-intent window it has no clock: a loaded host can
  // deliver the landing scroll events long after the input. A gesture with
  // a known travel carries it: a wheel its delta, PageDown a viewport, End
  // no limit. A smooth scroll lands over several events, and each untagged
  // one spends what it moved; an anchoring shift is layout, not the
  // gesture, and spends nothing. One that lands at the bottom while travel
  // remains re-sticks; spending it all, moving up, or moving further than
  // remains ends the gesture, so a later scroll with no input of its own
  // (find-in-page, focus, an anchor) finds nothing pending. A controller
  // write ends an End, whose travel never runs out. An arrow key or touch
  // has no known travel, so its first untagged scroll is its landing. An
  // escape, a re-stick or a detach also ends it; the version fences a
  // deferred check against those.
  let downLandingPending = false;
  let downLandingVersion = 0;
  let downLandingTravelPx = 0;
  let downLandingOneEvent = false;
  let scrollbarDragSessionActive = false;
  let scrollbarDragSessionVersion = 0;
  let scrollbarDragSessionFailsafeTimer: ReturnType<typeof setTimeout> | null = null;
  let detachScrollbarDragEnd: (() => void) | undefined;
  let touchStartY: number | null = null;
  let touchStartX: number | null = null;
  // Baseline so `scrolledDown` can be computed for the re-stick path.
  // Re-stick requires both down input and a real downward scroll event
  // landing at the bottom (or at the end that input aimed at); this
  // baseline keeps layout clamps from masquerading as user-driven down
  // motion.
  let lastObservedScrollTopForRestick = -1;
  let detachListeners: (() => void) | undefined;
  interface DeferredScrollCheck {
    scrollTopAtEvent: number;
    previousObserved: number;
    distFromBottomAtEvent: number;
    resizeCorrelatedScroll: boolean;
    nativeClamp: boolean;
    layoutShift: boolean;
    downIntentVersionAtEvent: number;
    shownEndAtEvent: number;
    downLandingAtEvent: boolean;
    downLandingVersionAtEvent: number;
    scrollbarDragSessionAtEvent: boolean;
    scrollbarDragSessionVersionAtEvent: number;
    scrolledDown: boolean;
    scrolledUp: boolean;
  }
  const deferredScrollChecks: DeferredScrollCheck[] = [];
  let deferredScrollTimer: ReturnType<typeof setTimeout> | null = null;

  function isLandedAtShownEnd(scrollTop: number, shownEnd: number, layoutShift: boolean): boolean {
    return shownEnd >= 0
      && !layoutShift
      && Math.abs(scrollTop - shownEnd) <= AUTO_FOLLOW_BOTTOM_EPSILON_PX;
  }

  function runDeferredScrollCheck(check: DeferredScrollCheck): void {
    const el = deps.getScrollEl();
    if (!el) return;
    const eventCameFromCurrentScrollbarDrag =
      check.scrollbarDragSessionAtEvent
      && check.scrollbarDragSessionVersionAtEvent === scrollbarDragSessionVersion;
    if (eventCameFromCurrentScrollbarDrag && check.scrolledUp) {
      escapeFromUserInput('pointer');
    }

    // RO race: content just resized, so the scroll event reflects layout,
    // not user intent. A recent down-intent is proof the user is actively
    // trying to re-stick, so let that bottom-landing through even during a
    // measurement cascade. Without recent down intent, layout wins.
    const hasLiveRecentDownIntent =
      hasRecentDownIntent()
      && recentDownIntentVersion === check.downIntentVersionAtEvent;
    const hasLiveScrollbarDragRestickIntent =
      eventCameFromCurrentScrollbarDrag
      && check.scrolledDown;
    const landedAtShownEnd = isLandedAtShownEnd(
      check.scrollTopAtEvent,
      check.shownEndAtEvent,
      check.layoutShift,
    );
    const landedFromDownGesture = check.downLandingAtEvent
      && downLandingVersion === check.downLandingVersionAtEvent
      && check.scrolledDown
      && !check.nativeClamp
      && (check.distFromBottomAtEvent <= AUTO_FOLLOW_BOTTOM_EPSILON_PX || landedAtShownEnd);
    const hasLiveDownIntent = hasLiveRecentDownIntent || hasLiveScrollbarDragRestickIntent
      || landedFromDownGesture;
    if (check.resizeCorrelatedScroll && !hasLiveDownIntent) {
      if (isUiRenderTraceEnabled()) trace('scroll.scrollEvent.deferred.bailRO', () => ({
        resizeDifference: Math.round(deps.resizeDifferenceNow()),
        resizeCorrelatedScroll: check.resizeCorrelatedScroll,
        hasLiveDownIntent,
        scrollTop: Math.round(el.scrollTop),
      }));
      return;
    }

    if (isSelectingInside(el)) {
      if (isUiRenderTraceEnabled()) trace('scroll.scrollEvent.deferred.escapeSelection', () => ({
        scrollTop: Math.round(el.scrollTop),
      }));
      setEscapedFromLock(true);
      return;
    }

    const reachedShownEnd = (hasLiveRecentDownIntent || landedFromDownGesture) && landedAtShownEnd;
    const willRestick = hasLiveDownIntent
      && check.scrolledDown
      && deps.escaped()
      && (check.distFromBottomAtEvent <= AUTO_FOLLOW_BOTTOM_EPSILON_PX || reachedShownEnd);
    if (isUiRenderTraceEnabled()) trace('scroll.scrollEvent.deferred', () => ({
      scrollTop: Math.round(check.scrollTopAtEvent),
      previousObserved: Math.round(check.previousObserved),
      scrolledDown: check.scrolledDown,
      hasLiveRecentDownIntent,
      hasLiveScrollbarDragRestickIntent,
      hasLiveDownIntent,
      distFromBottomAtEvent: Math.round(check.distFromBottomAtEvent),
      distFromBottomNow: Math.round(deps.distanceFromBottom()),
      shownEnd: Math.round(check.shownEndAtEvent),
      layoutShift: check.layoutShift,
      reachedShownEnd,
      willRestick,
      isAtBottomState: deps.isAtBottom(),
      escapedFromLockState: deps.escaped(),
    }));
    if (willRestick) {
      restickFromUserInput('scroll');
      // The bottom moved after the gesture landed or aimed: the reader
      // is pinned now, so the growth they were short of is followed.
      if (deps.distanceFromBottom() > AUTO_FOLLOW_BOTTOM_EPSILON_PX) deps.followBottom();
    }
  }

  let detachGeneration = 0;

  function flushDeferredScrollChecks(): void {
    deferredScrollTimer = null;
    if (deferredScrollChecks.length === 0) return;
    const gen = detachGeneration;
    const batch = deferredScrollChecks.splice(0, deferredScrollChecks.length);
    for (const check of batch) {
      if (detachGeneration !== gen) break;
      runDeferredScrollCheck(check);
    }
  }

  // ===== Restore-snap consent =====
  // One-shot flag the thread-switch entry point arms (via
  // `armRestoreSnap()`, which sets the defensive escape and THEN arms)
  // immediately before the restore $effect runs.
  // `forceStick({reason: 'restore'})` consumes the flag and proceeds;
  // when the flag is unset, that call NO-OPs. Any outer-scroll escape
  // intent (wheel / key / touch / pointer that can reach the scroll element), plus
  // selection or explicit user-reason forceStick,
  // also clears the flag, so a stale restore $effect that fires after
  // a user escape cannot clobber it. This is
  // the load-bearing distinguisher between "the user has explicitly
  // escaped" and "armRestoreSnap just defensively set escape=true
  // while preparing the new thread for restore." The flag lives in the
  // controller (`deps.restoreConsentArmed`), which publishes it as
  // `restorePending` so the scroll-to-bottom chip cannot appear over a
  // thread that has no reader position yet.

  function clearRecentDownIntent(opts: { bumpVersion?: boolean } = {}): void {
    recentDownIntentUntil = 0;
    if (!downLandingPending) downIntentShownEnd = -1;
    if (opts.bumpVersion ?? true) recentDownIntentVersion += 1;
    if (recentDownIntentClearTimer) {
      clearTimeout(recentDownIntentClearTimer);
      recentDownIntentClearTimer = null;
    }
  }

  function clearDownLanding(): void {
    endDownLanding();
    downLandingTravelPx = 0;
    downLandingVersion += 1;
  }

  function endDownLanding(): void {
    downLandingPending = false;
    if (!hasRecentDownIntent()) downIntentShownEnd = -1;
  }

  // Spends one untagged scroll event's movement from the pending gesture.
  // True when the event is within what the gesture asked for, so it may
  // be the gesture's landing.
  function spendDownLanding(moved: number, unattributed: boolean, layoutShift: boolean): boolean {
    if (layoutShift || (moved === 0 && !unattributed)) return false;
    if (unattributed || moved < 0 || moved > downLandingTravelPx + AUTO_FOLLOW_BOTTOM_EPSILON_PX) {
      endDownLanding();
      return false;
    }
    downLandingTravelPx -= moved;
    // Under a pixel left is a fractional delta's rounding, not travel.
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
  }

  function handleScrollbarDragEnd(): void {
    clearScrollbarDragSession({ invalidateCapturedScrolls: false });
  }

  function armScrollbarDragSession(): void {
    clearScrollbarDragSession({ invalidateCapturedScrolls: false });
    if (lastObservedScrollTopForRestick < 0) {
      const el = deps.getScrollEl();
      if (el) lastObservedScrollTopForRestick = el.scrollTop;
    }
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

  function restickFromUserInput(source: 'wheel' | 'key' | 'touch' | 'scroll'): void {
    clearRecentDownIntent({ bumpVersion: false });
    clearDownLanding();
    deps.setEscaped(false);
    deps.setIsAtBottom(true);
    deps.spring.clearStopRequest();
    if (isUiRenderTraceEnabled()) trace('scroll.restick.input', () => {
      const el = deps.getScrollEl();
      return {
        source,
        scrollTop: el ? Math.round(el.scrollTop) : null,
        distFromBottom: el ? Math.round(deps.distanceFromBottom()) : null,
      };
    });
  }

  /**
   * `travelPx`: how far the gesture asked to move (unbounded for End);
   * `oneEvent`: no known travel, so its first scroll event is its landing.
   */
  function recordRecentDownIntent(source: 'wheel' | 'key' | 'touch', travelPx: number, oneEvent: boolean): void {
    deps.onScrollInput?.();
    if (!deps.escaped()) return;
    clearProgrammaticScrollState();
    deps.setRestoreConsentArmed(false);
    recentDownIntentVersion += 1;
    extendRecentDownIntent();
    downLandingTravelPx = downLandingPending && !downLandingOneEvent && !oneEvent
      ? downLandingTravelPx + travelPx
      : travelPx;
    downLandingOneEvent = oneEvent;
    downLandingPending = true;
    const el = deps.getScrollEl();
    const distFromBottom = el ? deps.distanceFromBottom() : 0;
    const scrollTopNow = el ? el.scrollTop : -1;
    if (el && lastObservedScrollTopForRestick < 0) {
      lastObservedScrollTopForRestick = scrollTopNow;
    }
    downIntentShownEnd = el ? scrollTopNow + distFromBottom : -1;
    if (isUiRenderTraceEnabled()) trace('scroll.intent.down', () => ({
      source,
      recentDownIntentUntil: Math.round(recentDownIntentUntil),
      scrollTop: el ? Math.round(el.scrollTop) : null,
      distFromBottom: el ? Math.round(distFromBottom) : null,
      shownEnd: Math.round(downIntentShownEnd),
      escapedFromLockState: deps.escaped(),
    }));
    if (el && distFromBottom <= AUTO_FOLLOW_BOTTOM_EPSILON_PX) {
      restickFromUserInput(source);
    }
  }

  function recordProgrammaticScrollEventToken(top: number): void {
    const now = nowMs();
    if (programmaticTokenCount === MAX_PROGRAMMATIC_SCROLL_EVENT_TOKENS) {
      programmaticTokenTops.copyWithin(0, 1);
      programmaticTokenExpirations.copyWithin(0, 1);
      programmaticTokenRemaining.copyWithin(0, 1);
      programmaticTokenCount -= 1;
    }
    programmaticTokenTops[programmaticTokenCount] = top;
    programmaticTokenExpirations[programmaticTokenCount] =
      now + PROGRAMMATIC_SCROLL_EVENT_TOKEN_TTL_MS;
    programmaticTokenRemaining[programmaticTokenCount] =
      PROGRAMMATIC_SCROLL_EVENT_DUPLICATE_BUDGET;
    programmaticTokenCount += 1;
  }

  function consumeProgrammaticScrollEventToken(top: number): boolean {
    if (programmaticTokenCount === 0) return false;
    const now = nowMs();
    let consumed = false;
    let writeIndex = 0;
    for (let readIndex = 0; readIndex < programmaticTokenCount; readIndex += 1) {
      const expiresAt = programmaticTokenExpirations[readIndex];
      if (expiresAt < now) continue;
      const tokenTop = programmaticTokenTops[readIndex];
      let remaining = programmaticTokenRemaining[readIndex];
      if (!consumed && tokenTop === top) {
        consumed = true;
        remaining -= 1;
        if (remaining === 0) continue;
      }
      programmaticTokenTops[writeIndex] = tokenTop;
      programmaticTokenExpirations[writeIndex] = expiresAt;
      programmaticTokenRemaining[writeIndex] = remaining;
      writeIndex += 1;
    }
    programmaticTokenCount = writeIndex;
    return consumed;
  }

  // Wipe the programmatic-write token ring and the structural-append
  // window. Internal-only: every caller is an intent transition (escape,
  // fresh down-intent, detach).
  function clearProgrammaticScrollState(): void {
    programmaticTokenCount = 0;
    deps.spring.clearStructuralAppend();
  }

  function noteProgrammaticWrite(top: number): void {
    recordProgrammaticScrollEventToken(top);
    lastObservedScrollTopForRestick = top;
  }

  function setEscapedFromLock(next: boolean): void {
    if (!next && !scrollbarDragSessionActive) clearScrollbarDragSession();
    clearDownLanding();
    if (next) {
      clearRecentDownIntent();
      // User explicitly broke from auto-follow — bail any in-flight
      // spring chase. The tick observes the stop request + new state
      // and clears the token on the next frame, but we also cancel
      // here for the "no rAF before next attach" edge case.
      deps.spring.requestStop();
      deps.spring.cancel();
      // Clear any pending restore-snap consent: a fresh user escape
      // invalidates a yet-to-be-consumed restore-snap. armRestoreSnap
      // runs its defensive escape through here BEFORE arming, so this
      // clear is the right default — a stale consent left over from an
      // earlier path can't slip through, and a legitimate arm survives
      // because it is written after this clear.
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
    // Defensive escape FIRST (it clears any prior arm), then arm. Folded
    // into one call so the two consumers (thread switch, channel initial
    // poll) cannot get the ordering wrong — see the interface doc for why
    // arm and consume must stay separate calls.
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

  function escapeFromUserInput(source: 'wheel' | 'key' | 'touch' | 'pointer'): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    deps.onScrollInput?.();
    clearProgrammaticScrollState();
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

  function handleWheel(e: WheelEvent): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    if (e.ctrlKey) return;
    if (e.deltaY === 0) return;
    if (!targetIsInsideScrollEl(e)) return;
    if (scrollEl.scrollHeight <= scrollEl.clientHeight) return;
    // A nested scroller that can absorb this delta owns the gesture: this
    // element will not move, so nothing about the user's relationship to
    // THIS scroller changed. At the nested box's own edge the event
    // attributes outward and lands here normally.
    if (wheelConsumedBelow(e, scrollEl)) return;
    if (e.deltaY < 0) {
      escapeFromUserInput('wheel');
      return;
    }

    recordRecentDownIntent('wheel', wheelDeltaPx(e.deltaY, e.deltaMode, scrollEl.clientHeight), false);
  }

  function handlePointerDown(e: PointerEvent): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    if (scrollEl.scrollHeight <= scrollEl.clientHeight) return;
    if (!targetIsInsideScrollEl(e)) return;
    if (e.button === 1) {
      escapeFromUserInput('pointer');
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
    escapeFromUserInput('pointer');
    armScrollbarDragSession();
  }

  function handleScroll(event: Event): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    // Capture-phase registration (see `attach`) also delivers every
    // descendant scroller's events here: scroll does not bubble, but the
    // capture phase still passes through ancestors. Those are not this
    // machine's scrolls. Handling them cost a forced geometry read per
    // nested-clip spring frame (bug-report-20260913T200555Z: 99.5% of the
    // pane's untagged scroll events had an unchanged scrollTop).
    if (event.target !== scrollEl) return;
    const observed = observedScrollTopFromEvent(event);
    const scrollTopAtEvent = observed ?? scrollEl.scrollTop;
    // Bug A fix (Change 1): capture distance-from-bottom synchronously
    // at scroll-event time. The deferred re-stick check (below) must
    // use THIS value, not re-read distanceFromBottom() from inside the
    // 1ms timer — by the time the deferred handler runs, a concurrent
    // contentRO fire from a streaming chunk may have grown scrollHeight
    // and pushed the user past the re-stick epsilon, producing a false
    // negative (the user reached the bottom but the bottom moved away
    // in the 1ms window). This was Bug A in long Opus threads.
    // Self-tag consumption: one write records one token; the token FIFO
    // is TTL-bounded, so a genuine user scroll landing at the same
    // scrollTop value long after our write is NOT swallowed, and the
    // per-token duplicate budget absorbs browser-coalesced event
    // duplicates for the same write.
    const tagged = consumeProgrammaticScrollEventToken(scrollTopAtEvent);
    if (observed === undefined) recordScrollEventObservation(event, scrollTopAtEvent);
    // Tagged programmatic write — bail synchronously without scheduling
    // the deferral timer. Steady-state streaming fires a sync-pin write
    // on every contentRO positive delta; allocating a closure + timer
    // registration for each one just to no-op inside the callback was
    // hundreds of throwaway allocs/sec on long assistant turns. The 1 ms
    // RO-race deferral below isn't needed for tagged writes — the token
    // is recorded synchronously at the write chokepoint, so we already
    // know this event reflects our own write, not user intent. The
    // refreshIsNearBottom call and trace allocation below are also
    // skipped on the tagged path — the spring fires at 60Hz during a
    // chase, and both are wasted work when we already know this is our
    // own write.
    if (tagged) {
      // An End's travel never runs out; the controller moving the view
      // ends it as spending would.
      if (downLandingPending && downLandingTravelPx === Number.POSITIVE_INFINITY && !downLandingOneEvent) endDownLanding();
      return;
    }
    const distFromBottomAtEvent = deps.refreshIsNearBottom();
    // No tagged field here: the tagged bail above means this record only
    // ever describes untagged (user-attributed) events.
    if (isUiRenderTraceEnabled()) trace('scroll.scrollEvent', () => ({
      scrollTop: Math.round(scrollTopAtEvent),
      scrollHeight: Math.round(scrollEl.scrollHeight),
      clientHeight: Math.round(scrollEl.clientHeight),
      resizeDifference: Math.round(deps.resizeDifferenceNow()),
      isAtBottomState: deps.isAtBottom(),
      escapedFromLockState: deps.escaped(),
      pauseDepth: deps.pauseDepth(),
      isNearBottomState: deps.isNearBottom(),
    }));
    const resizeCorrelatedScroll = deps.sampleResizeCorrelation();
    const nativeClamp = isNativeClampEvent(scrollTopAtEvent, distFromBottomAtEvent, deps.lastExplainedScrollTop());
    if (
      !resizeCorrelatedScroll
      && !nativeClamp
    ) deps.noteUserScroll(scrollTopAtEvent);
    const previousObserved = lastObservedScrollTopForRestick;
    const downIntentVersionAtEvent = recentDownIntentVersion;
    const shownEndAtEvent = downIntentShownEnd;
    const resizeDifferenceAtEvent = deps.resizeDifferenceNow();
    const downLandingVersionAtEvent = downLandingVersion;
    // A move the content resize accounts for whole is an anchoring shift,
    // not the reader's.
    const layoutShift = resizeCorrelatedScroll
      && previousObserved >= 0
      && Math.abs(scrollTopAtEvent - previousObserved - resizeDifferenceAtEvent) <= AUTO_FOLLOW_BOTTOM_EPSILON_PX;
    const downLandingAtEvent = downLandingPending
      && spendDownLanding(scrollTopAtEvent - previousObserved, previousObserved < 0 || nativeClamp, layoutShift);
    const scrollbarDragSessionAtEvent = scrollbarDragSessionActive;
    const scrollbarDragSessionVersionAtEvent = scrollbarDragSessionVersion;
    const scrolledDown = previousObserved < 0
      ? false
      : scrollTopAtEvent > previousObserved;
    const scrolledUp = previousObserved < 0
      ? false
      : scrollTopAtEvent < previousObserved;
    lastObservedScrollTopForRestick = scrollTopAtEvent;
    // Native wheel and touch motion can outlast the input event. Continued
    // user movement renews consent; layout and controller writes do not.
    if (scrolledDown && hasRecentDownIntent() && !resizeCorrelatedScroll && !nativeClamp) {
      extendRecentDownIntent();
    }
    const shouldRunDeferredScrollIntentCheck =
      deps.escaped()
      || primaryButtonHeld
      || scrollbarDragSessionActive;
    if (!shouldRunDeferredScrollIntentCheck) return;
    // Skip scheduling a timer when no deferred outcome (scrollbar-drag escape,
    // selection escape while not yet escaped, or bottom/shown-end re-stick) can
    // fire for this scroll event (e.g. ordinary reading scrolls through middle
    // of the thread at 60-165Hz). Keep running under UI trace for trace parity.
    if (!isUiRenderTraceEnabled()) {
      const canEscapeScrollbarDrag = scrollbarDragSessionAtEvent && scrolledUp;
      const canEscapeSelection = primaryButtonHeld;
      const landedAtShownEnd = isLandedAtShownEnd(scrollTopAtEvent, shownEndAtEvent, layoutShift);
      const canRestick = deps.escaped()
        && scrolledDown
        && (distFromBottomAtEvent <= AUTO_FOLLOW_BOTTOM_EPSILON_PX || landedAtShownEnd);
      if (!canEscapeScrollbarDrag && !canEscapeSelection && !canRestick) return;
    }
    // Defer 1ms so a concurrent RO callback can update resizeDifference
    // before we interpret direction. Coalesced onto one standing timer so
    // bursty scroll events don't allocate a timer per frame.
    deferredScrollChecks.push({
      scrollTopAtEvent,
      previousObserved,
      distFromBottomAtEvent,
      resizeCorrelatedScroll,
      nativeClamp,
      layoutShift,
      downIntentVersionAtEvent,
      shownEndAtEvent,
      downLandingAtEvent,
      downLandingVersionAtEvent,
      scrollbarDragSessionAtEvent,
      scrollbarDragSessionVersionAtEvent,
      scrolledDown,
      scrolledUp,
    });
    if (deferredScrollTimer === null) {
      deferredScrollTimer = setTimeout(flushDeferredScrollChecks, RESIZE_CLEAR_PADDING_MS);
    }
  }

  // Keydown / touch handlers (intent signals).
  function handleKeydown(e: KeyboardEvent): void {
    const scrollEl = deps.getScrollEl();
    const delta = navigationKeyScrollDelta(e, scrollEl);
    if (delta === 0) return;
    if (delta < 0) escapeFromUserInput('key');
    else if (e.key === 'End') recordRecentDownIntent('key', Number.POSITIVE_INFINITY, false);
    else if (e.key === 'PageDown') recordRecentDownIntent('key', scrollEl?.clientHeight ?? 0, false);
    else recordRecentDownIntent('key', Number.POSITIVE_INFINITY, true);
  }
  function handleTouchStart(e: TouchEvent): void {
    touchStartY = e.touches[0]?.clientY ?? null;
    touchStartX = e.touches[0]?.clientX ?? null;
  }
  function handleTouchMove(e: TouchEvent): void {
    if (touchStartY === null) return;
    const y = e.touches[0]?.clientY ?? touchStartY;
    const x = e.touches[0]?.clientX ?? touchStartX ?? 0;
    const dy = y - touchStartY;
    const dx = touchStartX === null ? 0 : x - touchStartX;
    touchStartY = y;
    touchStartX = x;
    // A sideways drag pans a nested horizontal box (a wide table, an
    // unwrapped code block); its vertical jitter is not an intent to leave
    // the bottom. Both baselines still advance so a gesture that turns
    // vertical is measured from where it turned.
    if (Math.abs(dx) > Math.abs(dy)) return;
    const scrollEl = deps.getScrollEl();
    // Same attribution as wheel — a drag inside a nested box moves that box,
    // not this one. The baseline above is still advanced so the gesture
    // stays continuous if it later chains out at the nested box's edge.
    if (scrollEl && touchDragConsumedBelow(e.target, scrollEl, dy)) return;
    // Finger moves DOWN visually → page scrolls UP (scrollTop decreases)
    // → user wants to see content above → escape (UP intent). Finger
    // moves UP while already escaped is the matching "scroll back toward
    // bottom" input signal (DOWN intent).
    if (dy > 1) escapeFromUserInput('touch');
    if (dy < -1) recordRecentDownIntent('touch', Number.POSITIVE_INFINITY, true);
  }
  function handleTouchEnd(): void {
    touchStartY = null;
    touchStartX = null;
  }

  // Only an element that asked to be dragged starts a drag from inside the
  // scroller. Everything else, a text selection above all, stays a
  // selection; canceling `dragstart` is the spec's veto and the browser
  // never opens a drag session. Runs after the document-level clear, so
  // the held state is re-read from this event: a vetoed drag leaves the
  // button down and the pointer stream continuing.
  function handleDragStart(e: DragEvent): void {
    const target = e.target instanceof Element ? e.target : null;
    if (target?.closest('[draggable="true"]')) return;
    e.preventDefault();
    primaryButtonHeld = (e.buttons & 1) !== 0;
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
    detachListeners = () => {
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
    // Defer the initial scrollTop baseline instead of forcing a synchronous
    // layout read inside mount-time $effect attach(); seeded lazily on first
    // user gesture, programmatic write, or post-layout geometry read.
    lastObservedScrollTopForRestick = -1;
  }

  function detach(): void {
    detachGeneration += 1;
    detachListeners?.();
    detachListeners = undefined;
    if (deferredScrollTimer !== null) {
      clearTimeout(deferredScrollTimer);
      deferredScrollTimer = null;
    }
    deferredScrollChecks.length = 0;
    clearProgrammaticScrollState();
    clearRecentDownIntent();
    clearDownLanding();
    clearScrollbarDragSession();
    touchStartY = null;
    lastObservedScrollTopForRestick = -1;
    // DELIBERATELY leave the restore consent untouched. attach() calls
    // detach() up-front when scrollEl / contentEl change, and on first
    // mount that wipe ran BETWEEN the consumer's $effect.pre arm and
    // the restore $effect's forceStick({reason:'restore'}), making
    // the consent effectively unusable for the initial-mount path.
    // The flag is invalidated by outer-scroll escape intent (wheel / key /
    // touch / pointer that can reach the scroll element), selection,
    // explicit user-reason forceStick, and the
    // consume-on-restore path itself — that's
    // enough to keep it from leaking stale consent across legitimate
    // lifecycles. True teardown also discards the entire controller
    // instance, so a residual `true` here has no observable effect.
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
    seedObservedScrollTopIfUnset: (top: number): void => {
      if (lastObservedScrollTopForRestick < 0) lastObservedScrollTopForRestick = top;
    },
    debugState: () => ({
      recentDownIntentActive: hasRecentDownIntent(),
      recentDownIntentUntil: Math.round(recentDownIntentUntil),
      scrollbarDragSessionActive,
      scrollbarDragSessionVersion,
      restoreSnapArmed: deps.restoreConsentArmed(),
    }),
  };
}
