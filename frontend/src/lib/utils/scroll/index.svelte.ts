// Sticky-bottom controller, shared by chat MessageTimeline, the activity-run
// and subagent clips, and the review pane's ReviewCILogView.
//
// Port of stackblitz-labs/use-stick-to-bottom adapted to Svelte 5. Owns
// the user's intent ("glued to bottom" or "free") and the content-
// geometry pipeline, fed by one of two sources: a single ResizeObserver
// on the content element (the default — ActivityRun's clip), or engine-sourced
// samples via `deliverContentGeometry` when the consumer sets
// `externalContentGeometry` (chat — see observers.ts).
//
// Autonomous content growth while pinned at the bottom has ONE
// behavior: a velocity-spring chase. The viewport interpolates toward
// the moving bottom across rAF ticks, so streaming chunks, the
// end-of-turn drain, a late-settling row and a background completion
// all flow in the same way. Both routes would end at the same
// scrollTop — the destination is the bottom whatever moved it — so the
// route is chosen once, and the glide is the readable one. The decision
// takes no guess at what produced the growth; the cases that must not
// animate carry their own signal and their own gate:
//
//   - quiescence-based warm state: growth stays sync-pinned until
//     contentRO has been quiet for QUIET_MS or the FAILSAFE_MS deadline
//     trips. This is what keeps a thread restore from chasing its mount
//     cascade (the 80LoC-spring-delete regression, commit e00723f).
//   - width reflow: a content-column width change makes every row
//     re-wrap; the paired height delta is layout correction for
//     already-rendered content, not the bottom advancing, so it
//     sync-pins (see observers.ts's settle window).
//   - reduced motion (OS preference or the app's low-power setting).
//   - the idle re-pin deadband, which suppresses the sub-pixel
//     content-box wobble entirely rather than choosing a route for it.
//
// Programmatic placements are a separate concern and stay instant by
// construction: they go through forceStick / applyScrollTarget, not the
// growth path.
//
// User-initiated snaps (the scroll-to-bottom chip) and thread restores
// go through `forceStick()` which writes scrollTop directly.
// Restore snaps also reset the warm gate so post-thread-switch
// measurement settling stays silent; user snaps keep already-settled
// content visible.
//
// Unlike the previous controller, this owns the scroll element directly.
// MessageTimeline pairs it with <TimelineVirtualizer scrollRef={scrollEl}>
// so the windowing engine does its measurement work without owning the
// scroll container. An activity run's nested controller has no
// virtualizer, and the same controller works because the algorithm is
// agnostic to what's inside contentEl.
//
// External consumers (sidebar resizers, ChatView composer-height
// publication, scrollLeaseDuringTransition helper) speak to this through
// the PaneScrollController interface — pauseAutoScroll() returns a
// depth-counted lease, observe(kind) reports geometry changes outside
// the content element. ChatView observes 'composer-geometry' from its
// composer ResizeObserver when out-of-content height changes.

import { tick, untrack } from 'svelte';
import { motionReduced } from '../reducedMotion';
import { isUiRenderTraceEnabled } from '../uiRenderTrace';
import { reportFrontendDiagnostic } from '../frontendErrorCapture';
import { createScrollIntent, isSelectingInside } from './intent';
import { createContentObserver } from './observers';
import { createScrollLedger } from './ledger';
import { documentScrollGrid } from './grid';
import { canConsumeDelta, canConsumeMetricsDelta } from './wheelAttribution';
import type { ControlledVirtualizerScrollHost, EngineCompensation } from '../virtual/types';
import {
  ARRIVAL_DISTANCE_PX,
  AUTO_FOLLOW_BOTTOM_EPSILON_PX,
  SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX,
  resolveEngineCompensation,
  resolveReconnectCatchup,
  withinArrivalBand,
  type EngineCompensationObservation,
  type ResolverState,
} from './resolver';
import { createWriteChokepoint } from './chokepoint';
import { createSpringChase } from './spring';
import type { SpringWriteRefusalEvent } from './springTypes';
import { nowMs } from './time';
import { trace } from './trace';
import type {
  AttributedReaderInput,
  FollowWriteCaller,
  OverlayScrollbarControl,
  RequestBottomOptions,
  ReconnectScrollRecovery,
  ScrollObservationKind,
  ScrollShiftMark,
  ScrollWriteOutcome,
  UseStickToBottomController,
  UseStickToBottomOptions,
  WarmReason,
} from './types';

// Public types re-exported so consumers import the controller and its
// contract from one place; the definitions live in ./types.
export type {
  RequestBottomOptions,
  RequestBottomTakeover,
  ScrollObservationKind,
  ScrollShiftMark,
  UseStickToBottomController,
  UseStickToBottomOptions,
} from './types';

// Three-band geometry — see docs/architecture/frontend-scroll.md for
// the full rationale. Tightening any one of these affects a
// different UX surface; the asymmetry is load-bearing.
//
// Visual near-bottom band: drives the scroll-to-bottom chip and the
// negative-delta repin's geometric branch. Loose so a user within 70px
// doesn't see the chip flicker.
const STICK_TO_BOTTOM_OFFSET_PX = 70;
// AUTO_FOLLOW_BOTTOM_EPSILON_PX (the down-scroll re-stick band) lives in
// scroll/resolver.ts — the engine compensation resolver shares it for the
// anchor-redirect "already pinned" tolerance.
// The idle re-pin deadband (IDLE_REPIN_DEADBAND_PX, scroll/resolver.ts)
// deliberately equals AUTO_FOLLOW_BOTTOM_EPSILON_PX — "close enough to
// count as at-bottom" and "close enough not to fight a fractional-DPR
// wobble" are the same tolerance.
// Intent-classification windows (down-intent, drag sessions, the
// programmatic token ring, RESIZE_CLEAR_PADDING_MS) live in
// scroll/intent.ts; the content-reflow and warm-up (quiescence) tuning
// lives in scroll/observers.ts.

// Spring kinematics, tuning constants, and the sentinel/structural-append
// windows live in scroll/spring.ts. The write chokepoint and its
// satellites (provenance ledger, arrival readback, spring-tick trace
// sampling) live in scroll/chokepoint.ts.

// Frontend-errors rate limit for the spring's write-refusal guard
// promotion: the first latch per window files a persisted diagnostic
// (plus that latch's matching bookend); later episodes inside the
// window still trace. Per controller, deliberately — the diagnostic
// question is "which SURFACE is wedged", and a second controller's
// first latch is new evidence, not a duplicate.
const WRITE_REFUSAL_DIAGNOSTIC_COOLDOWN_MS = 10_000;

export function createUseStickToBottomController(
  options: UseStickToBottomOptions = {},
): UseStickToBottomController {
  // ===== Reactive state (consumed by templates / $derived) =====
  // Intent flag: "we want to be glued to the bottom". Mirrors upstream's
  // state.isAtBottom — set true on initial mount, on forceStick, and when
  // a re-stick condition fires from the scroll handler. Set false on
  // explicit escape (outer wheel/key/touch scroll, select). Crucially
  // this is NOT geometry-derived; the contentRO sync-pin path relies on
  // it staying true even when content grew the bottom out from under us
  // — that's the gate that keeps the pin from running after the user
  // explicitly scrolled away.
  let isAtBottomState = $state(true);
  // Geometric ≤70px-from-bottom flag. Updated by refreshIsNearBottom on
  // every scroll event and after every programmatic write. The public
  // `isAtBottom` getter returns false while escaped even inside this
  // visual band so the ScrollToBottomButton reflects user intent.
  let isNearBottomState = $state(true);
  // Intent is current even inside a Svelte effect teardown, where rune
  // reads can expose the previous batch's value. Keep the imperative fact
  // here and use a revision only to notify reactive consumers of its change.
  let escapedFromLockState = false;
  let escapeRevision = $state(0);
  // The one-shot restore-snap consent (scroll/intent.ts § Restore-snap
  // consent). While it is armed, the escape flag is the defensive one
  // `armRestoreSnap` set on the thread switch, not reader intent, which
  // the public `restorePending` getter reports so the scroll-to-bottom
  // chip can hide over a thread whose restore has not landed. Same shape
  // as the escape flag: an imperative fact plus a revision that wakes the
  // reactive readers.
  let restoreConsentArmedState = false;
  let restoreConsentRevision = $state(0);
  let pauseDepth = $state(0);
  let scrollInputRevision = 0;

  // ===== Internal bookkeeping (non-reactive) =====
  // Intent state (down-intent windows, drag sessions, the programmatic
  // token ring, restore-snap consent) lives in the scroll/intent.ts
  // machine created below.
  let scrollEl: HTMLElement | undefined;
  let contentEl: HTMLElement | undefined;
  let stickStateDevHook: (() => Record<string, unknown>) | undefined;

  // ===== Warm-up (quiescence) state =====
  // `warm` flips true once the observer pipeline (scroll/observers.ts,
  // which owns the gate's timers and tuning) sees a quiet period of
  // QUIET_MS on contentRO, OR the FAILSAFE_MS deadline trips (whichever
  // comes first). Reset to false on attach, explicit armWarmup(), and
  // restore-reason forceStick. Backed by $state so consumers can
  // subscribe to the transition — chat's MessageTimeline hides contentEl
  // while warm is false, which is the canonical
  // "the measurement cascade has settled" signal. Without this,
  // an uncached thread's first paint renders rows at estimated
  // ESTIMATED_ROW_SIZE × N offsets; the RO-correction pass then shifts
  // every row by a fraction-of-a-page (the larger the thread, the
  // bigger the shift) producing the visible "lands wrong, then jumps"
  // regression.
  let warm = $state(false);
  // Reporting-only counterpart to `warm`: which path last opened the
  // gate (see `WarmReason`). Driven by the same observer pipeline via
  // `setWarmReason`; no decision in this controller reads it back.
  let warmReason: WarmReason = $state(null);
  // ===== Position ledger & geometry =====
  // Single authoritative owner of bounded position (`knownTop`), unacked
  // relative shifts, monotonic clamp sequence, and cached post-layout metrics.
  const ledger = createScrollLedger({
    cacheBottomTarget:
      options.externalContentGeometry === true || options.cacheObservedBottomTarget === true,
  });

  function targetScrollTop(): number {
    return ledger.targetScrollTop(scrollEl, true);
  }

  function scrollTopIsAtTarget(target: number): boolean {
    return !scrollEl || withinArrivalBand(springCurrentScrollTop(false), target);
  }

  function distanceFromBottom(): number {
    if (!scrollEl) return 0;
    const { distFromBottom } = ledger.readBottomGeometry(scrollEl);
    return distFromBottom;
  }

  function setIsNearBottomFromDistance(dist: number): void {
    const next = dist <= STICK_TO_BOTTOM_OFFSET_PX;
    if (next !== isNearBottomState) isNearBottomState = next;
  }

  function cacheExternalBottomTarget(height: number, viewportHeight: number): void {
    ledger.cacheExternalBottomTarget(height, viewportHeight);
  }

  function springCurrentClientHeight(forceLayoutRead = false): number {
    return ledger.currentClientHeight(scrollEl, forceLayoutRead);
  }

  function springTargetScrollTop(forceLayoutRead = false): number {
    return ledger.targetScrollTop(scrollEl, forceLayoutRead);
  }

  function springCurrentScrollTop(forceLayoutRead = false): number {
    return ledger.currentTop(scrollEl, forceLayoutRead);
  }

  function refreshIsNearBottom(): number {
    const { distFromBottom } = ledger.readBottomGeometry(scrollEl);
    setIsNearBottomFromDistance(distFromBottom);
    return distFromBottom;
  }

  function readBottomGeometry(): { target: number; scrollTop: number } {
    const { target, scrollTop, distFromBottom } = ledger.readBottomGeometry(scrollEl);
    setIsNearBottomFromDistance(distFromBottom);
    return { target, scrollTop };
  }

  function contentGeometryForSample(
    height: number,
    viewportHeight: number,
  ): { target: number; scrollTop: number } | null {
    const sample = ledger.contentGeometryForSample(scrollEl, height, viewportHeight);
    if (!sample) return null;
    setIsNearBottomFromDistance(sample.target - sample.scrollTop);
    return sample;
  }

  function currentScrollGrid() {
    return documentScrollGrid(scrollEl?.ownerDocument ?? document);
  }

  // ===== Write chokepoint =====
  const chokepoint = createWriteChokepoint({
    getScrollEl: () => scrollEl,
    ledger,
    scrollGrid: currentScrollGrid,
    scrollTopIsAtTarget,
    setIsNearBottomFromDistance,
    noteProgrammaticWrite: (top, kind) => {
      intent.noteProgrammaticWrite(top, kind);
      options.onScrollTopWritten?.(top, kind);
    },
    traceState: () => ({
      isAtBottomState,
      escapedFromLockState,
      pauseDepth,
      isNearBottomState,
    }),
  });
  const {
    writeFollow,
    writePlacement,
    writeShift,
    clampSeq,
    arrivalReadback,
    forceNextSpringTickTrace,
  } = chokepoint;
  // OS reduced-motion OR the app's low-power setting, both meaning
  // "place instantly, never spring-glide" — see utils/reducedMotion.ts,
  // the shared gate every JS motion site rides.

  // ===== Spring chase =====
  // Kinematics live in scroll/spring.ts. This wiring hands the spring its
  // geometry reads, the arrival-readback bookkeeping (controller-owned —
  // shared with notifyLiveContentMaybeGrew), and the single scrollTop
  // chokepoint. The controller keeps deciding WHEN a chase runs (resolver
  // decisions + intent handlers); the spring owns HOW it advances.

  // Normalized per-fire liveness read: the consumer's option is optional
  // and may return undefined; a surface that supplies none is treated as
  // never live (sentinel ends at arrival, nudges take the instant path).
  // This does NOT gate whether growth animates — see resolver.ts
  // springGateIsOpen.
  function liveContentActiveNow(): boolean {
    return options.liveContentActive?.() === true;
  }

  // Write-refusal promotion (spring.ts, "Write-refusal guard"). The
  // spring reports the kinematic facts; this handler owns the element
  // diagnostics — computed overflow and connectedness are exactly the
  // discriminating facts bug-report-20260818T003129Z could not answer,
  // so a recurrence of the wedge becomes its own root-cause capture.
  // The dev trace records every transition; the frontend-errors
  // diagnostic (which persists in production) is rate-limited per
  // controller so a hypothetical accept/refuse flapping element cannot
  // overwhelm the error log — episodes inside the cooldown still trace.
  let lastRefusalDiagnosticAt = -Infinity;
  let refusalLatchDiagnosed = false;
  function reportWriteRefusal(event: SpringWriteRefusalEvent): void {
    const el = scrollEl;
    const at = nowMs();
    // Which transitions file a persisted diagnostic: the first latch
    // per cooldown window, and that latch's matching bookend ('healed'
    // or 'abandoned'). A cooldown-suppressed latch leaves the pairing
    // flag ALONE — the flag pairs the DIAGNOSED latch with its
    // bookend, and clearing it here would swallow that bookend.
    const wantDiagnostic =
      event.phase === 'latched'
        ? at - lastRefusalDiagnosticAt >= WRITE_REFUSAL_DIAGNOSTIC_COOLDOWN_MS
        : refusalLatchDiagnosed;
    const traceEnabled = isUiRenderTraceEnabled();
    if (!traceEnabled && !wantDiagnostic) return;
    // DOM diagnostics (computed style is a forced style recompute) only
    // when something below will actually record them.
    const surface = el ? (el.dataset.testid || el.id || 'unknown') : 'detached';
    let overflowY = '';
    let scrollBehavior = '';
    let display = '';
    let position = '';
    let connected = false;
    if (el) {
      connected = el.isConnected;
      try {
        const cs = getComputedStyle(el);
        overflowY = cs.overflowY;
        scrollBehavior = cs.scrollBehavior;
        display = cs.display;
        position = cs.position;
      } catch {
        overflowY = 'unreadable';
      }
    }
    if (traceEnabled) trace('scroll.writeRefusal', () => ({
      phase: event.phase,
      consecutiveRefusals: event.consecutiveRefusals,
      requested: Math.round(event.requested),
      scrollTop: Math.round(event.scrollTop),
      target: Math.round(event.target),
      wedgeMs: event.wedgeMs,
      scrollHeight: el ? Math.round(el.scrollHeight) : null,
      clientHeight: el ? Math.round(el.clientHeight) : null,
      overflowY,
      scrollBehavior,
      display,
      position,
      connected,
      surface,
    }));
    if (!wantDiagnostic) return;
    // reportFrontendDiagnostic contract: the message is CONSTANT (it is
    // the dedupe key) and every variable rides in `detail`, paired
    // with a console.warn carrying the same facts — a non-loopback
    // session cannot persist the record, so the console line is then the
    // only surviving evidence (utils/frontendErrorCapture.ts).
    const detail =
      `surface ${surface}; refused ${event.consecutiveRefusals}; `
      + `wrote ${Math.round(event.requested)}; stayed ${Math.round(event.scrollTop)}; `
      + `target ${Math.round(event.target)}; overflow-y "${overflowY}"; `
      + `behavior "${scrollBehavior}"; display "${display}"; position "${position}"; `
      + `connected ${connected}; wedgeMs ${event.wedgeMs}`;
    let message: string;
    if (event.phase === 'latched') {
      lastRefusalDiagnosticAt = at;
      refusalLatchDiagnosed = true;
      message =
        'scroll: element is refusing scrollTop writes — spring re-anchored and backed off '
        + 'to retry cadence (utils/scroll/spring.ts write-refusal guard)';
    } else if (event.phase === 'healed') {
      refusalLatchDiagnosed = false;
      message =
        'scroll: write-refusing element healed — chase resumed as a bounded glide';
    } else {
      refusalLatchDiagnosed = false;
      message =
        'scroll: chase cancelled while element was still refusing writes — no heal observed';
    }
    console.warn(`[scroll] ${message} — ${detail}`);
    reportFrontendDiagnostic(message, detail);
  }

  const spring = createSpringChase({
    getScrollEl: () => scrollEl,
    isPaused: () => pauseDepth > 0,
    isAtBottom: () => isAtBottomState,
    isEscaped: () => escapedFromLockState,
    selectionActive: () => (scrollEl ? isSelectingInside(scrollEl) : false),
    targetScrollTop: springTargetScrollTop,
    currentScrollTop: springCurrentScrollTop,
    readBottomGeometry,
    currentClientHeight: springCurrentClientHeight,
    sentinelRequiresGeometryRead:
      options.externalContentGeometry !== true && options.cacheObservedBottomTarget !== true,
    arrival: arrivalReadback,
    writeFollow,
    liveContentActive: liveContentActiveNow,
    prefersReducedMotion: motionReduced,
    scrollGrid: currentScrollGrid,
    forceNextSpringTickTrace,
    clampSeq,
    reportWriteRefusal,
  });

  // ===== Content observation pipeline =====
  // The content-geometry deliveries (contentEl ResizeObserver by default,
  // engine-sourced samples under `externalContentGeometry`), warm-up
  // (quiescence) gate, and resize-classification state live in
  // scroll/observers.ts. Each delivery is gathered there, decided by the
  // pure resolver, and applied through this controller's write
  // chokepoint and spring.
  const observers = createContentObserver({
    getScrollEl: () => scrollEl,
    getContentEl: () => contentEl,
    hasExternalGeometrySource: () => options.externalContentGeometry === true,
    cacheObservedBottomTarget: () => options.cacheObservedBottomTarget === true,
    liveContentActive: liveContentActiveNow,
    getQuietContextSignal: () => options.quietContextSignal,
    onWarmupArmed: options.onWarmupArmed,
    warm: () => warm,
    setWarm: (next) => {
      warm = next;
    },
    setWarmReason: (next) => {
      warmReason = next;
    },
    isAtBottom: () => isAtBottomState,
    setIsAtBottom: (next) => {
      isAtBottomState = next;
    },
    escaped: () => escapedFromLockState,
    pauseDepth: () => pauseDepth,
    isNearBottom: () => isNearBottomState,
    targetScrollTop,
    refreshIsNearBottom,
    readBottomGeometry,
    viewportGeometryChanged: notifyLiveContentMaybeGrew,
    cacheExternalBottomTarget,
    contentGeometryForSample,
    writeFollow,
    resolverStateSnapshot,
    prefersReducedMotion: motionReduced,
    contentGeometryProcessed: (scrollable, metricsFresh = true) => {
      const metrics = metricsFresh ? ledger.cachedMetrics() : null;
      options.onContentGeometryProcessed?.(scrollable, metrics ?? undefined);
    },
    cachedScrollableHint: () => ledger.cachedScrollableHint(),
    spring,
  });

  // ===== Intent machine =====
  const intent = createScrollIntent({
    getScrollEl: () => scrollEl,
    isAtBottom: () => isAtBottomState,
    setIsAtBottom: (next) => {
      isAtBottomState = next;
    },
    escaped: () => escapedFromLockState,
    setEscaped: (next) => {
      escapedFromLockState = next;
      escapeRevision += 1;
    },
    restoreConsentArmed: () => restoreConsentArmedState,
    setRestoreConsentArmed: (next) => {
      if (restoreConsentArmedState === next) return;
      restoreConsentArmedState = next;
      restoreConsentRevision += 1;
    },
    isNearBottom: () => isNearBottomState,
    pauseDepth: () => pauseDepth,
    isScrollable: () => {
      if (!scrollEl) return false;
      if (options.externalContentGeometry === true) {
        const metrics = ledger.cachedMetrics();
        if (metrics && metrics.scrollHeight > metrics.clientHeight) return true;
      }
      return scrollEl.scrollHeight > scrollEl.clientHeight;
    },
    distanceFromBottom,
    spring,
    observeScrollTop: (rawTop) => {
      if (!scrollEl) return { kind: 'authored', top: 0, delta: 0 };
      const grid = documentScrollGrid(scrollEl.ownerDocument ?? document);
      const obs = ledger.observe(rawTop, scrollEl, grid);
      if (obs.distFromBottom !== undefined) {
        setIsNearBottomFromDistance(obs.distFromBottom);
      }
      return obs;
    },
    peekScrollTop: (rawTop) => {
      if (!scrollEl) return { kind: 'authored', top: 0, delta: 0 };
      const grid = documentScrollGrid(scrollEl.ownerDocument ?? document);
      return ledger.classify(rawTop, scrollEl, grid);
    },
    seedKnownTopIfUnset: (top) => ledger.seedIfUnset(top),
    onAttributedReaderInput: (input: AttributedReaderInput) => {
      scrollInputRevision += 1;
      options.onAttributedReaderInput?.(input);
    },
    onObservedScrollMove: () => {
      scrollInputRevision += 1;
    },
    onReaderQuiescent: () => ledger.retireUnacked(scrollEl),
    followBottom: notifyLiveContentMaybeGrew,
  });

  // Snapshot of the flags the pure delivery resolver decides over.
  function resolverStateSnapshot(): ResolverState {
    return {
      isAtBottom: isAtBottomState,
      isNearBottom: isNearBottomState,
      escaped: escapedFromLockState,
      paused: pauseDepth > 0,
      warm,
      springActive: spring.isActive(),
      springStopRequested: spring.stopRequested(),
      structuralAppendPending: spring.structuralAppendPending(),
      sentinelEntryTarget: spring.sentinelTarget(),
      sentinelClampWitnessed: spring.sentinelClampWitnessed(),
    };
  }

  // Engine compensation entry point (see the interface doc). The bespoke
  // timeline engine (utils/virtual/) reports above-viewport remeasures
  // and head splices as {kind, delta, target} observations instead of
  // writing scrollTop itself (TimelineVirtualizer `onCompensation`),
  // making the controller the single scrollTop writer during follow by
  // construction (the property-descriptor gate that used to arbitrate
  // virtua's direct writes died with the routing this seam grew out of;
  // its tier-by-tier regression history lives in the resolver's
  // provenance notes and scroll-contracts.md C10). Gathers the
  // observation, delegates the decision to the pure resolver, applies
  // the one write through the chokepoint. Detached (no scrollEl): drop —
  // an unapplied compensation cannot desync the engine (its offset
  // follows real scroll events).
  function applyEngineCompensation(
    compensation: EngineCompensation,
    preTop?: number | null,
    clampMark?: ScrollShiftMark | null,
  ): boolean {
    if (!scrollEl) return false;
    const observation: EngineCompensationObservation = {
      kind: compensation.kind,
      target: compensation.target,
      scrollTop: ledger.liveTopForMutation(scrollEl) ?? ledger.currentTop(scrollEl, false),
      bottomTarget: targetScrollTop(),
    };
    const decision = resolveEngineCompensation(resolverStateSnapshot(), observation);
    if (isUiRenderTraceEnabled()) trace('scroll.engineCompensation', () => ({
      kind: compensation.kind,
      target: Math.round(compensation.target),
      delta: Math.round(compensation.delta),
      scrollTop: Math.round(observation.scrollTop),
      bottomTarget: Math.round(observation.bottomTarget),
      writeCaller: decision.write.caller,
      writeValue: Math.round(decision.write.value),
      springToken: spring.token(),
      warm,
      isAtBottomState,
      escapedFromLockState,
      pauseDepth,
    }));
    const applyRelativeCompensation = (): boolean => {
      const shiftResult = writeShift('engine.compensation', compensation.delta, preTop, {
        clampMark,
      });
      // Always translate the reader's shown-end target by the full content shift
      // even when the browser's maxScroll clamp absorbed part of a shrink.
      intent.translateShownEnd(compensation.delta);
      if (shiftResult !== undefined && spring.isActive()) {
        spring.shiftPosition(shiftResult.top);
      }
      return shiftResult !== undefined;
    };
    if (decision.write.caller === 'engine.compensation') {
      return applyRelativeCompensation();
    }
    const outcome = writeFollow(decision.write.caller, decision.write.value, observation.bottomTarget);
    if (outcome.status !== 'applied') {
      // If an absolute bottom redirect yielded because the reader already
      // scrolled upward on the main thread, still apply the relative
      // above-viewport compensation so content does not jump under them.
      if (outcome.status === 'declined' && outcome.reason === 'unobserved-travel') {
        return applyRelativeCompensation();
      }
      return false;
    }
    if (
      decision.write.caller === 'engine.anchorRedirect'
      && observation.bottomTarget - observation.scrollTop > AUTO_FOLLOW_BOTTOM_EPSILON_PX
    ) {
      observers.openPinnedRemeasureSettleWindow();
    }
    return true;
  }

  function applyRelativeShift(
    delta: number,
    caller: 'activityRun.prepend' | 'preserveScrollAnchor',
    opts?: { skipClampAdjustment?: boolean },
  ): ScrollWriteOutcome {
    if (!scrollEl) return { status: 'declined', reason: 'detached' };
    const result = writeShift(caller, delta, null, opts);
    intent.translateShownEnd(delta);
    if (!result) return { status: 'declined', reason: 'detached' };
    if (spring.isActive()) {
      spring.shiftPosition(result.top);
    }
    return {
      status: 'applied',
      kind: 'shift',
      top: result.top,
      actualDelta: result.actualDelta,
    };
  }

  const overlayScrollbarControl: OverlayScrollbarControl = {
    begin(): void {
      intent.noteOverlayScrollbarStart();
    },
    scrollTo(top: number): void {
      if (!scrollEl) return;
      const before = ledger.currentTop(scrollEl, false);
      const delta = top - before;
      intent.noteOverlayScrollbarMove(delta);
      writePlacement('overlayScrollbar', top, undefined, 'reader');
    },
    end(atBottom: boolean): void {
      intent.noteOverlayScrollbarEnd(atBottom);
    },
  };

  function canConsumeWheelDelta(delta: number): boolean {
    if (!scrollEl) return false;
    const metrics = ledger.cachedMetrics();
    if (metrics && options.externalContentGeometry === true) {
      return canConsumeMetricsDelta(metrics, delta);
    }
    return canConsumeDelta(scrollEl, delta);
  }

  // Virtualizer-requested imperative scrolls (the scrollToIndex
  // convergence passes) — performed here so every write is
  // chokepoint-tagged; intent semantics (escape vs preserve) stay with
  // the navigation call sites.
  function applyScrollTarget(top: number): void {
    writePlacement('virtualizer.scrollTarget', top, undefined, 'place');
  }


  // ===== Public actions =====
  async function preserveScrollAnchor(
    anchor: HTMLElement,
    action: () => void | Promise<void>,
  ): Promise<void> {
    if (!scrollEl || !anchor.isConnected) {
      await action();
      return;
    }

    const targetScrollEl = scrollEl;
    const hadBottomFollowIntent = isAtBottomState && !escapedFromLockState;
    // Release uses `pauseAutoScroll`'s default `'yield'` repin: when idle it
    // pins to the bottom immediately, and when a spring chase is already in
    // flight it hands the trip to the chase instead of cancelling/teleporting
    // the glide before a virtual row's ResizeObserver has measured the toggle.
    const release = pauseAutoScroll();
    let actionError: unknown;
    let actionPromise: Promise<void> | undefined;
    try {
      const beforeTop = hadBottomFollowIntent ? null : anchor.getBoundingClientRect().top;
      actionPromise = (async () => {
        await action();
      })().catch((err: unknown) => {
        actionError = err;
      });
      await tick();
      if (
        !hadBottomFollowIntent &&
        beforeTop !== null &&
        scrollEl === targetScrollEl &&
        anchor.isConnected
      ) {
        const afterTop = anchor.getBoundingClientRect().top;
        const delta = afterTop - beforeTop;
        if (Number.isFinite(delta) && Math.abs(delta) >= 0.5) {
          applyRelativeShift(delta, 'preserveScrollAnchor', { skipClampAdjustment: true });
        }
      }
    } finally {
      release();
    }
    await actionPromise;
    if (actionError !== undefined) throw actionError;
  }

  function forceStick(opts: { reason?: 'user' | 'restore' } = {}): void {
    const reason = opts.reason ?? 'user';
    // Restore-reason consent gate: when called from a restore $effect
    // (thread switch, channel initial poll), only proceed if the
    // caller's entry point armed the consent first. This stops a
    // stale or duplicate restore from clobbering an existing user
    // escape with a snap-to-bottom they didn't ask for (the seq-509
    // trace bug — a `restoreToBottom()` firing 17s after the user
    // wheel-escaped, slamming them to the bottom and wiping escape).
    // User-reason calls always proceed (chip click / explicit
    // intent), and they ALSO consume any pending restore consent so
    // the next call doesn't see a stale arm.
    if (reason === 'restore' && !intent.restoreConsentArmed()) {
      if (isUiRenderTraceEnabled()) trace('scroll.forceStick.skipRestore', () => ({
        reason,
        restoreSnapArmed: intent.restoreConsentArmed(),
        isAtBottomState,
        escapedFromLockState,
        pauseDepth,
        scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
      }));
      return;
    }
    if (isUiRenderTraceEnabled()) trace('scroll.forceStick.entry', () => ({
      reason,
      isAtBottomState,
      escapedFromLockState,
      pauseDepth,
      scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
      scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
      clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
      target: scrollEl ? Math.round(targetScrollTop()) : null,
    }));
    // Only restore/thread-switch snaps should re-hide content for the
    // measurement warmup. A user click on the scroll-to-bottom chip is
    // an explicit visible action in an already-mounted thread; blanking
    // the transcript until the failsafe fires is worse than the small
    // chance of a post-snap measurement correction.
    if (reason === 'restore') observers.beginWarmup();
    // The cancel-and-place choreography (intent sweep, escape clear,
    // spring cancel + stop-flag reset, bottom write) exists once, on
    // the claim path. Pre-attach (no scrollEl) this still claims bottom
    // intent via markAtBottom's flag-only path, so a forceStick before
    // the surface mounts follows on attach instead of landing unstuck.
    requestBottom({ takeover: 'claim', caller: 'forceStick' });
  }

  // Bottom-edge arbitration (see the interface doc in ./types.ts). The
  // one rule every out-of-band bottom placement now shares: while the
  // bottom-follow program is engaged, a system-initiated request hands
  // the trip to it; user intent always may retarget. The program
  // predicate is exactly `autoScrollInFlight()` — a glide running, or a
  // structural-append arm holding one ready to start (the armed gap
  // before the spring's first frame is still the reader's animation).
  function requestBottom(opts: RequestBottomOptions): void {
    const programEngaged = spring.isActive() || spring.structuralAppendPending();
    if (isUiRenderTraceEnabled()) trace('scroll.requestBottom', () => ({
      takeover: opts.takeover,
      caller: opts.caller ?? null,
      customWrite: opts.write !== undefined,
      programEngaged,
      springActive: spring.isActive(),
      structuralAppendPending: spring.structuralAppendPending(),
      isAtBottomState,
      escapedFromLockState,
      pauseDepth,
      scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
      target: scrollEl ? Math.round(targetScrollTop()) : null,
    }));
    if (opts.takeover === 'yield') {
      // No system-initiated placement may move an escaped viewport —
      // the gate lives HERE, not in caller discipline, so a future
      // caller that forgets to check cannot yank an escaped reader (or
      // corrupt the intent pair by setting isAtBottomState under a
      // standing escape).
      if (escapedFromLockState) return;
      if (programEngaged) {
        // The program owns the trip. The live-content path re-reads the
        // moved bottom and lets the chase (or the armed spring) close
        // the remaining distance — and its own gates keep a paused
        // surface untouched.
        notifyLiveContentMaybeGrew();
        return;
      }
      if (opts.write) {
        if (scrollEl) {
          const unobserved = ledger.detectUnobservedUpwardTravel(scrollEl, currentScrollGrid());
          if (unobserved) {
            if (isUiRenderTraceEnabled()) {
              trace('scroll.follow.yield', () => ({
                caller: opts.caller ?? 'requestBottom.yield',
                requested: null,
                liveTop: Math.round(unobserved.liveTop),
                travel: Math.round(unobserved.travel),
                isAtBottomState,
                escapedFromLockState,
                pauseDepth,
                isNearBottomState,
              }));
            }
            return;
          }
        }
        opts.write();
        return;
      }
      if (!scrollEl) return;
      const target = targetScrollTop();
      const outcome = writeFollow(opts.caller ?? 'requestBottom.yield', target, target);
      if (outcome.status === 'applied') {
        isAtBottomState = true;
      }
      return;
    }
    // Reader-asked placement preempts any program and re-establishes
    // bottom-follow intent: an escape ends here, with the same
    // intent-state sweep forceStick and markAtBottom perform (consent
    // consumed, gesture windows cleared). Clear the stop flag after
    // cancel so the next streaming chunk can re-engage the spring.
    markAtBottom();
    spring.cancel();
    spring.clearStopRequest();
    if (opts.write) {
      opts.write();
      return;
    }
    if (!scrollEl) return;
    isAtBottomState = true;
    const target = targetScrollTop();
    writePlacement(opts.caller ?? 'requestBottom', target, target);
  }

  function markAtBottom(): void {
    // Flag-only counterpart to forceStick: caller already established
    // bottom geometry, or there is no geometry yet because the
    // timeline is empty. Used by chat's restoreToBottom empty-timeline
    // branch — so the restore-snap consent must be consumed here too,
    // otherwise the arm leaks past a completed empty-thread restore
    // and admits a later stale restore-stick.
    if (isUiRenderTraceEnabled()) trace('scroll.markAtBottom', () => ({
      isAtBottomState,
      escapedFromLockState,
      pauseDepth,
      scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
      scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
      clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
    }));
    intent.clearRestoreConsent();
    intent.clearRecentDownIntent();
    intent.clearScrollbarDragSession();
    intent.setEscapedFromLock(false);
    spring.clearStopRequest();
    isAtBottomState = true;
    refreshIsNearBottom();
  }

  function readNotifyContentGate(): {
    gateScrollEl: boolean;
    gateEscape: boolean;
    gatePause: boolean;
    gateNotAtBottom: boolean;
    canPin: boolean;
  } {
    const gateScrollEl = scrollEl !== undefined;
    const gateEscape = escapedFromLockState;
    const gatePause = pauseDepth > 0;
    const gateNotAtBottom = !isAtBottomState;
    const canPin = gateScrollEl
      && !gateEscape
      && !gatePause
      && !gateNotAtBottom;

    return {
      gateScrollEl,
      gateEscape,
      gatePause,
      gateNotAtBottom,
      canPin,
    };
  }

  function instantPinAfterExternalGeometryChange(
    caller: FollowWriteCaller,
    knownTarget?: number,
  ): void {
    const target = knownTarget ?? targetScrollTop();
    writeFollow(caller, target, target);
  }

  // Mid-flight, the bottom target belongs to the chase. Both notify
  // paths fall back to an instant pin for geometry the spring has no
  // business animating (idle composer growth, warm-up, reduced motion,
  // no-distance nudges) — but when a chase is ALREADY in flight that
  // fallback is an instant write over a running animation: the visible
  // "glide starts, then snaps to the bottom" defect. The gap it fired
  // in is structural: liveness (500ms) and the structural one-shot
  // (250ms) are short clocks that mid-chase retargets deliberately do
  // not refresh, so a glide extended by async row settling (content
  // previews, highlight spans) outlives both while still animating,
  // and a composer-rail resize in that window used to stomp it. Not
  // writing IS handling the observation — the tick re-reads
  // `targetScrollTop()` every frame, so the chase follows the moved
  // bottom on its own; `markTargetChanged` refreshes the retain window
  // for when liveness returns. A large overshoot keeps the instant
  // snap: content collapsed out from under the viewport, and animating
  // upward across it is the same artifact the resolver's mid-spring
  // threshold exists to prevent.
  function absorbedByActiveSpring(knownTarget?: number): boolean {
    if (!scrollEl || !spring.isActive()) return false;
    const target = knownTarget ?? targetScrollTop();
    const overshoot = ledger.currentTop(scrollEl, false) - target;
    if (overshoot > SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX) return false;
    spring.markTargetChanged();
    return true;
  }

  function notifyContentMaybeGrew(): void {
    const gate = readNotifyContentGate();
    if (isUiRenderTraceEnabled()) trace('scroll.notifyContentMaybeGrew', () => ({
      willPin: gate.canPin,
      springActive: spring.isActive(),
      gateScrollEl: gate.gateScrollEl,
      gateEscape: gate.gateEscape,
      gatePause: gate.gatePause,
      gateNotAtBottom: gate.gateNotAtBottom,
      pauseDepth,
      isNearBottomState,
      scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
      scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
      clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
      target: scrollEl ? Math.round(targetScrollTop()) : null,
    }));
    if (!gate.canPin) return;
    const target = targetScrollTop();
    if (absorbedByActiveSpring(target)) return;
    instantPinAfterExternalGeometryChange('notifyContentMaybeGrew', target);
  }

  function notifyLiveContentMaybeGrew(kind: 'live-content' | 'composer-geometry' = 'live-content'): void {
    if (kind === 'composer-geometry') {
      // Viewport/padding changed outside contentRO: force fresh DOM reads on
      // this observation and any subsequent spring frame even if gated out.
      ledger.invalidateBottomTarget();
    }
    const gate = readNotifyContentGate();
    // Liveness IS load-bearing here, unlike the growth-delta path. This
    // path also carries VIEWPORT changes ('composer-geometry'): the
    // composer grows the scroller's bottom padding, which shortens its
    // content-box viewport while DOM clientHeight stays fixed. That moves
    // the bottom target without any content arriving. While output is flowing that should
    // ride the in-flight glide rather than snap through it; while idle
    // (the user typing a multi-line draft) the transcript must stay
    // pinned as the box grows, not glide behind it. A structural-append
    // mark counts as live for the same reason the sentinel accepts it.
    const willSpring =
      gate.canPin
      && warm
      && spring.gateOpen()
      && (liveContentActiveNow() || spring.structuralAppendPending());
    if (isUiRenderTraceEnabled()) trace('scroll.notifyLiveContentMaybeGrew', () => ({
      canPin: gate.canPin,
      willSpring,
      springActive: spring.isActive(),
      gateScrollEl: gate.gateScrollEl,
      gateEscape: gate.gateEscape,
      gatePause: gate.gatePause,
      gateNotAtBottom: gate.gateNotAtBottom,
      pauseDepth,
      isNearBottomState,
      warm,
      structuralAppendSpringPending: spring.structuralAppendPending(),
      scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
      scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
      clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
      target: scrollEl ? Math.round(targetScrollTop()) : null,
    }));
    if (!gate.canPin) return;

    // External-geometry surfaces (MessageTimeline) already deliver exact
    // bottom targets post-flush. When a structural 'live-content' nudge lands
    // while a spring chase is already active and within overshoot tolerance,
    // refreshing the retain window needs no forced layout read.
    if (
      kind === 'live-content'
      && options.externalContentGeometry === true
      && spring.isActive()
      && !ledger.isFloored()
    ) {
      const knownTopNow = ledger.knownTop();
      if (
        knownTopNow !== null
        && knownTopNow - ledger.targetScrollTop(scrollEl, false) <= SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX
      ) {
        spring.markTargetChanged();
        return;
      }
    }

    const { target, scrollTop: current } = readBottomGeometry();
    if (scrollEl && withinArrivalBand(current, target)) {
      if (arrivalReadback.shouldWriteExact(target, current)) {
        arrivalReadback.writeExact('notifyLiveContentMaybeGrew.arrive', target);
      }
      return;
    }
    if (willSpring && scrollEl) {
      if (target - current > ARRIVAL_DISTANCE_PX) {
        spring.markTargetChanged();
        spring.start();
        return;
      }
      const overshootMagnitude = current - target;
      if (
        overshootMagnitude > 0
        && spring.isActive()
        && overshootMagnitude <= SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX
      ) {
        // Match contentRO's spring policy: a small corrected-target
        // overshoot while the spring is already chasing should damp
        // through the symmetric spring, not snap via the structural
        // nudge's instant fallback.
        spring.markTargetChanged();
        return;
      }
    }

    // Same instant fallback as notifyContentMaybeGrew for non-spring
    // modes, warm-up, reduced-motion users, and no-distance/overshoot
    // nudges where a spring has nothing useful to chase — but never
    // over a chase already in flight (absorbedByActiveSpring).
    if (absorbedByActiveSpring(target)) return;
    instantPinAfterExternalGeometryChange('notifyLiveContentMaybeGrew', target);
  }

  // Public observation entry point — maps the source hint onto the two
  // internal notify paths (see ScrollObservationKind). 'host-layout'
  // takes the instant path here; MessageTimeline's pane adapter
  // intercepts that kind before it reaches the controller. Exhaustive
  // switch so adding a kind forces a deliberate routing decision
  // instead of silently falling through to the instant path.
  function observe(kind: ScrollObservationKind): void {
    switch (kind) {
      case 'live-content':
      case 'composer-geometry':
        notifyLiveContentMaybeGrew(kind);
        return;
      case 'content':
      case 'host-layout':
        notifyContentMaybeGrew();
        return;
      default:
        kind satisfies never;
    }
  }

  function pauseAutoScroll(repin = true): () => void {
    pauseDepth += 1;
    if (isUiRenderTraceEnabled()) trace('scroll.pause.acquire', () => ({
      pauseDepth,
      isAtBottomState,
      escapedFromLockState,
    }));
    let released = false;
    return () => {
      if (released) return;
      released = true;
      pauseDepth = Math.max(0, pauseDepth - 1);
      const willRepin = repin && pauseDepth === 0
        && !escapedFromLockState
        && isAtBottomState;
      if (isUiRenderTraceEnabled()) trace('scroll.pause.release', () => ({
        pauseDepth,
        willRepin,
        isAtBottomState,
        escapedFromLockState,
        scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
        scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
        clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
        target: scrollEl ? Math.round(targetScrollTop()) : null,
      }));
      if (willRepin) {
        // Re-pin on lease release: layout-changing surfaces (sidebar
        // resize, terminal toggle) shrink/grow the chat column during
        // the lease; without this re-pin, sticky users drift. The
        // release acts unasked, so it yields: a structural append that
        // landed during the lease (e.g. inside an auto-collapse
        // transaction) or a spring still in flight across it owns the
        // remaining trip to the bottom, and a direct write here would
        // collapse that glide into an instant hop
        // (bug-report-20260801T214455Z — the recent-window prune's
        // sub-frame lease landing mid-chase). Reader-asked transactions
        // are unaffected either way: their restore claims the bottom
        // AND holds its pause across the measurement flush, so by the
        // time this repin runs the clicked delta is already placed and
        // only growth streamed during the hold is left to glide
        // (bug-report-20260802T011749Z — releasing at tick() let an
        // engaged spring own the toggle's height delta instead).
        requestBottom({ takeover: 'yield', caller: 'pauseAutoScroll.release' });
      }
    };
  }

  function readReconnectBounds(
    surface: HTMLElement | undefined,
    content: HTMLElement | undefined,
  ): { height: number; width: number } | undefined {
    if (!surface) return undefined;
    if (options.externalContentGeometry === true) {
      // Virtualized surfaces publish full document height + scroller width
      // through `deliverContentGeometry`; measuring a mounted row-plane rect
      // would cap growth at the overscan window height.
      return observers.lastGeometry() ?? { height: surface.scrollHeight, width: surface.clientWidth };
    }
    if (content) {
      const rect = content.getBoundingClientRect();
      return { height: rect.height, width: rect.width };
    }
    return { height: surface.scrollHeight, width: surface.clientWidth };
  }

  function beginReconnectRecovery(): ReconnectScrollRecovery {
    const surface = scrollEl;
    const content = contentEl;
    const followed = isAtBottomState && !escapedFromLockState && pauseDepth === 0;
    const inputRevision = scrollInputRevision;
    const initialEscapeRevision = escapeRevision;
    const before = readReconnectBounds(surface, content);
    const release = followed ? pauseAutoScroll(false) : () => {};
    if (followed) spring.cancel();
    let done = false;
    return {
      cancel() {
        if (done) return;
        done = true;
        release();
      },
      finish() {
        if (done) return;
        done = true;
        release();
        if (!surface || surface !== scrollEl || content !== contentEl || !before) return;
        const after = readReconnectBounds(surface, content);
        if (!after) return;
        const style = getComputedStyle(surface);
        const viewport = surface.clientHeight
          - (Number.parseFloat(style.paddingTop) || 0)
          - (Number.parseFloat(style.paddingBottom) || 0);
        const { target, scrollTop: currentTop } = readBottomGeometry();
        const decision = resolveReconnectCatchup({
          eligible: followed && isAtBottomState && !escapedFromLockState && pauseDepth === 0
            && scrollInputRevision === inputRevision && escapeRevision === initialEscapeRevision
            && Math.abs(after.width - before.width) <= 1,
          growth: after.height - before.height,
          distance: target - currentTop,
          viewport,
          reducedMotion: motionReduced(),
        });
        if (decision === 'none') return;
        spring.clearStopRequest();
        if (decision === 'snap') {
          spring.cancel();
          writeFollow('reconnect.catchup', target, target);
        } else {
          spring.start();
        }
      },
    };
  }

  // ===== Lifecycle =====
  // Consumers attach from an effect whose teardown detaches. Attaching
  // reads the controller's own state (the near-bottom refresh), which
  // would subscribe that effect: reaching the bottom would then re-run
  // it, and the detach would drop the reader's down intent before the
  // re-stick check it was waiting for.
  function attach(nextScrollEl: HTMLElement, nextContentEl?: HTMLElement): void {
    untrack(() => attachElements(nextScrollEl, nextContentEl));
  }

  function attachElements(nextScrollEl: HTMLElement, nextContentEl?: HTMLElement): void {
    if (scrollEl === nextScrollEl && contentEl === nextContentEl) return;
    detach();
    scrollEl = nextScrollEl;
    contentEl = nextContentEl;
    observers.beginWarmup();
    if (isUiRenderTraceEnabled()) trace('scroll.attach', () => ({
      surface: nextScrollEl.dataset?.testid ?? '',
      scrollTop: Math.round(nextScrollEl.scrollTop),
      scrollHeight: Math.round(nextScrollEl.scrollHeight),
      clientHeight: Math.round(nextScrollEl.clientHeight),
      contentHeight: nextContentEl ? Math.round(nextContentEl.getBoundingClientRect().height) : null,
      isAtBottomState,
      escapedFromLockState,
      pauseDepth,
    }));
    observers.attach();
    intent.attach(nextScrollEl);
    // Avoid forcing a synchronous document layout inside mount-time $effect
    // attach() when public isAtBottom is already decided by isAtBottomState or
    // escapedFromLockState; the post-layout firstFire delivery refreshes the
    // real geometry before first paint.
    if (!isAtBottomState && !escapedFromLockState) {
      refreshIsNearBottom();
    }
    installStickStateDevHook();
  }

  // Dev-only window hook so a user reproducing a sticky-scroll bug can
  // dump the controller's full internal state in one console call.
  // Active only when uiRenderTrace is enabled (DEBUG=1 build flag) so
  // production builds carry no surface. Each attach() reinstalls the
  // hook against the current closure so multiple panes don't fight; the
  // most recently attached controller wins, which matches the trace
  // semantics. Returns a structured snapshot — copy/paste-friendly for
  // pasting into bug reports.
  function installStickStateDevHook(): void {
    if (typeof window === 'undefined' || !isUiRenderTraceEnabled()) return;
    const hook = () => {
      const dist = scrollEl
        ? scrollEl.scrollHeight - scrollEl.scrollTop - scrollEl.clientHeight
        : null;
      return {
        // Core decision flags — these are the gates that determine whether
        // contentRO positive-delta will pin and whether the spring can start.
        isAtBottomState,
        escapedFromLockState,
        isNearBottomState,
        pauseDepth,
        warm,
        springStopRequested: spring.stopRequested(),
        springToken: spring.token(),
        springWriteRefusalLatched: spring.refusalLatched(),
        // Intent windows + restore-snap consent (consumed by
        // forceStick({reason:'restore'})).
        ...intent.debugState(),
        // Geometry snapshot for cross-referencing the trace.
        scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
        scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
        clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
        distanceFromBottom: dist === null ? null : Math.round(dist),
        target: scrollEl ? Math.round(targetScrollTop()) : null,
        // Public getters as the consumer would see them — so the dump
        // makes "isAtBottom returned the wrong value" diagnoses obvious.
        publicIsSticky:
          isAtBottomState && !escapedFromLockState && pauseDepth === 0,
        publicIsAtBottom: !escapedFromLockState && (isAtBottomState || isNearBottomState),
      };
    };
    stickStateDevHook = hook;
    window.__stickState = hook;
  }

  function uninstallStickStateDevHook(): void {
    if (typeof window === 'undefined' || !stickStateDevHook) return;
    if (window.__stickState === stickStateDevHook) {
      delete window.__stickState;
    }
    stickStateDevHook = undefined;
  }

  function detach(): void {
    uninstallStickStateDevHook();
    // Disconnects the RO and resets classification + warm-up state
    // (warm → false).
    observers.detach();
    // Removes the intent machine's listeners and resets its transient
    // state; restore-snap consent deliberately survives (see the comment
    // in intent.detach for the first-mount arm-then-attach ordering).
    intent.detach();
    // spring.cancel() also resets the target-change timestamp and
    // sentinel state; only the stop request needs a separate clear.
    spring.cancel();
    spring.clearStopRequest();
    ledger.reset();
    scrollEl = undefined;
    contentEl = undefined;
  }

  function isSticky(): boolean {
    void escapeRevision;
    return isAtBottomState && !escapedFromLockState && pauseDepth === 0;
  }

  const knownScrollTop = () => ledger.knownTop();
  const liveScrollTopForMutation = () => ledger.liveTopForMutation(scrollEl);
  const captureShiftMark = () => ledger.captureShiftMark();
  const virtualizerHost: ControlledVirtualizerScrollHost = {
    kind: 'controlled',
    applyScrollTarget,
    onCompensation: applyEngineCompensation,
    knownScrollTop,
    liveScrollTopForMutation,
    captureShiftMark,
    readerInputRevision: () => scrollInputRevision,
    trackReadingAnchor: () => !isSticky(),
  };

  return {
    get isSticky() {
      return isSticky();
    },
    get isAtBottom() {
      void escapeRevision;
      return !escapedFromLockState && (isAtBottomState || isNearBottomState);
    },
    get restorePending() {
      void restoreConsentRevision;
      return restoreConsentArmedState;
    },
    get escapedFromLock() {
      void escapeRevision;
      return escapedFromLockState;
    },
    // Scroll-event ATTRIBUTION, not follow gating — see the interface doc
    // for why this must not fold in pauseDepth the way isSticky does.
    get positionOwnerDriven() {
      void escapeRevision;
      return !escapedFromLockState;
    },
    get isWarm() {
      return warm;
    },
    get warmReason() {
      return warmReason;
    },
    get readerInputRevision() {
      return scrollInputRevision;
    },
    pauseAutoScroll,
    observe,
    markStructuralContentPending: () => {
      if (escapedFromLockState) return;
      spring.markStructuralAppend();
    },
    autoScrollInFlight: () =>
      spring.isActive() || (!escapedFromLockState && spring.structuralAppendPending()),
    readerScrollActive: intent.readerScrollActive,
    preserveScrollAnchor,
    attach,
    detach,
    forceStick,
    requestBottom,
    beginReconnectRecovery,
    beginContentReconciliation: observers.beginContentReconciliation,
    markAtBottom,
    markEscaped: () => intent.setEscapedFromLock(true),
    armWarmup: observers.beginWarmup,
    skipWarmup: observers.skipWarmup,
    notifyQuietContextSignalChanged: observers.notifyQuietContextSignalChanged,
    armRestoreSnap: () => {
      intent.armRestoreSnap();
      ledger.reset();
      observers.resetBaseline();
    },
    clearRestoreConsent: intent.clearRestoreConsent,
    applyEngineCompensation,
    applyRelativeShift,
    overlayScrollbarControl,
    knownScrollTop,
    liveScrollTopForMutation,
    captureShiftMark,
    canConsumeWheelDelta,
    applyScrollTarget,
    virtualizerHost,
    deliverContentGeometry: observers.deliverSample,
  };
}
