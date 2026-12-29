// Shared by the chat timeline, nested clips and review logs. Intent owns
// follow, the ledger owns position, and observers can only request motion.

import { tick, untrack } from 'svelte';
import { createSubscriber } from 'svelte/reactivity';
import { motionReduced } from '../reducedMotion';
import { isUiRenderTraceEnabled } from '../uiRenderTrace';
import { reportFrontendDiagnostic } from '../frontendErrorCapture';
import { createScrollIntent, isSelectingInside } from './intent';
import { createListBinding } from './list';
import { ScrollbarGeometry } from './overlayScrollbar';
import { createContentObserver } from './observers';
import { bottomClampTolerancePx, createScrollLedger } from './ledger';
import { documentScrollGrid } from './grid';
import type { ScrollShiftMark } from './ledgerMath';
import {
  ARRIVAL_DISTANCE_PX,
  AUTO_FOLLOW_BOTTOM_EPSILON_PX,
  SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX,
  resolveEngineCompensation,
  withinArrivalBand,
  type EngineCompensationObservation,
  type ResolverState,
} from './resolver';
import { createWriteChokepoint } from './chokepoint';
import { createStickStateDevHook } from './devHook';
import { createReconnectRecovery } from './reconnect';
import { createSpringChase } from './spring';
import type { SpringWriteRefusalEvent } from './springTypes';
import { nowMs } from '../clock';
import { isLiveContentActive } from '../liveContentActivity';
import { trace } from './trace';
import type {
  AttributedReaderInput,
  BottomGeometry,
  OverlayScrollbarControl,
  VirtualEnd,
  ReadingPosition,
  ScrollContent,
  ScrollDestination,
  ScrollObservationKind,
  ContentGeometryListener,
  ControlledVirtualizerScrollHost,
  ScrollCorrection,
  VirtualizerConnection,
  ShiftWriteCaller,
  ScrollWriteOutcome,
  UseStickToBottomController,
  UseStickToBottomOptions,
  WarmReason,
} from './types';

// Public types re-exported so consumers import the controller and its
// contract from one place; the definitions live in ./types.
export type {
  ScrollOwner,
  ScrollObservationKind,
  UseStickToBottomController,
  UseStickToBottomOptions,
} from './types';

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
  // Teardown needs the live owner even when Svelte reads the outgoing
  // render's state. Subscribe only public views, never the decision paths.
  let ownershipRevision = 0;
  let publishOwner: (() => void) | undefined;
  const subscribeOwner = createSubscriber((update) => {
    publishOwner = update;
    return () => { publishOwner = undefined; };
  });
  let pauseDepth = $state(0);
  let scrollInputRevision = 0;

  let scrollEl: HTMLElement | undefined;
  let content: ScrollContent | undefined;
  const contentElement = () => content === 'virtualizer' ? undefined : content;

  let warmReason: WarmReason = $state(null);
  const isWarm = () => warmReason !== null;
  // ===== Position ledger & geometry =====
  // Single authoritative owner of bounded position (`knownTop`), unacked
  // relative shifts, monotonic clamp sequence, and cached post-layout metrics.
  const ledger = createScrollLedger(currentScrollGrid);

  function measureTarget(): number {
    return scrollEl ? ledger.measureTarget(scrollEl) : 0;
  }

  function readBottomGeometry() {
    return ledger.readBottomGeometry(scrollEl);
  }

  function currentScrollGrid() {
    return documentScrollGrid(scrollEl?.ownerDocument ?? document);
  }

  // ===== Write chokepoint =====
  const list = createListBinding<VirtualizerConnection>(() => {
    resetContentGeometry();
    options.onVirtualGeometry?.(undefined);
  });
  const chokepoint = createWriteChokepoint({
    getScrollEl: () => scrollEl,
    ledger,
    noteProgrammaticWrite: ({ after, actualDelta }, kind) => {
      intent.noteProgrammaticWrite(kind);
      list.current?.noteScrollTopWritten(after, kind);
      options.onScrollTopWritten?.(after, kind);
      if (kind === 'reader' && actualDelta !== 0) options.onViewportTravel?.(after, actualDelta);
    },
    followBlock: () => intent.followBlock(),
    waitForScroll: () => intent.waitForScroll(),
    traceState: () => ({ owner: intent.owner, pauseDepth }),
  });
  const {
    followBlocked,
    pinBottom,
    claimBottom,
    moveScrollbar,
    writeVirtualTarget,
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

  // Without a recent stamp the chase can end at arrival. Later growth
  // can still start a new chase through resolveContentDelivery.
  function liveContentActiveNow(): boolean {
    const stamp = options.lastLiveContentAt?.();
    return stamp !== undefined && isLiveContentActive(nowMs(), stamp);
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
    const traceEnabled = trace && isUiRenderTraceEnabled();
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
    if (trace) trace('scroll.writeRefusal', () => ({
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
    canFollow: following,
    selectionActive: () => (scrollEl ? isSelectingInside(scrollEl) : false),
    targetScrollTop: () => ledger.targetScrollTop(scrollEl),
    currentScrollTop: () => ledger.currentTop(scrollEl),
    readBottomGeometry,
    currentClientHeight: () => ledger.currentClientHeight(scrollEl),
    arrival: arrivalReadback,
    writeFrame: chokepoint.writeFrame,
    pinBottom,
    liveContentActive: liveContentActiveNow,
    prefersReducedMotion: motionReduced,
    scrollGrid: currentScrollGrid,
    forceNextSpringTickTrace,
    clampSeq,
    reportWriteRefusal,
  });

  // ===== Content observation pipeline =====
  // The content-geometry deliveries (contentEl ResizeObserver by default,
  // engine-sourced samples for virtualized content), warm-up
  // (quiescence) gate, and resize-classification state live in
  // scroll/observers.ts. Each delivery is gathered there, decided by the
  // pure resolver, and applied through this controller's write
  // chokepoint and spring.
  const subscribeFlight = createSubscriber(spring.subscribeFlight);
  const scrollbar = new ScrollbarGeometry();
  const observers = createContentObserver({
    getScrollEl: () => scrollEl,
    getContentEl: contentElement,
    liveContentActive: liveContentActiveNow,
    quietContextSettled: () => options.quietContextSignal?.(),
    onWarmupArmed: options.onWarmupArmed,
    warm: isWarm,
    setWarmReason: (next) => {
      warmReason = next;
    },
    pauseDepth: () => pauseDepth,
    readBottomGeometry: (metrics) => ledger.readBottomGeometry(metrics ?? scrollEl),
    viewportGeometryChanged: notifyLiveContentMaybeGrew,
    acceptVirtualRange: ledger.acceptVirtualRange,
    pinBottom,
    resolverStateSnapshot,
    prefersReducedMotion: motionReduced,
    elementResized(metrics) {
      options.onElementGeometry?.(metrics);
      scrollbar.update(metrics);
    },
    spring,
  });

  // ===== Intent machine =====
  const intent = createScrollIntent({
    getScrollEl: () => scrollEl,
    ownershipChanged: () => {
      ownershipRevision += 1;
      if (intent.owner === 'reading') list.current?.beginReading();
      publishOwner?.();
    },
    pauseDepth: () => pauseDepth,
    isScrollable: () => {
      if (!scrollEl) return false;
      if (content === 'virtualizer') {
        const metrics = ledger.cachedMetrics();
        if (metrics && metrics.scrollHeight > metrics.clientHeight) return true;
      }
      return scrollEl.scrollHeight > scrollEl.clientHeight;
    },
    readBottomGeometry,
    bottomClampTolerancePx: () => bottomClampTolerancePx(currentScrollGrid()),
    spring,
    observeScrollTop: (rawTop) => {
      if (!scrollEl) return { kind: 'authored', top: 0, delta: 0 };
      return ledger.observe(rawTop, scrollEl, currentScrollGrid());
    },
    onScroll(rawTop, boundedTop) {
      scrollbar.handleScroll(rawTop);
      if (content === 'virtualizer') {
        // A pending shift can put the accepted position ahead of this
        // event. An elastic event before the first write has no such mark.
        list.current?.handleScroll(ledger.knownTop() ?? boundedTop);
      } else {
        options.onElementScroll?.(rawTop);
      }
    },
    peekScrollTop: (rawTop) => {
      if (!scrollEl) return { kind: 'authored', top: 0, delta: 0 };
      return ledger.classify(rawTop, scrollEl, currentScrollGrid());
    },
    seedKnownTopIfUnset: () => {
      if (scrollEl && !ledger.hasKnownTop()) {
        ledger.seedIfUnset(scrollEl.scrollTop);
      }
    },
    onAttributedReaderInput: (input: AttributedReaderInput) => {
      scrollInputRevision += 1;
      options.onAttributedReaderInput?.(input);
    },
    onObservedScrollMove: (top, delta) => {
      scrollInputRevision += 1;
      options.onViewportTravel?.(top, delta);
    },
    onReaderQuiescent: () => ledger.retireUnacked(scrollEl),
    reconcileFollow: notifyLiveContentMaybeGrew,
  });

  // Snapshot of the flags the pure delivery resolver decides over.
  function resolverStateSnapshot(): ResolverState {
    return {
      following: intent.owner === 'following',
      paused: pauseDepth > 0,
      warm: isWarm(),
      springActive: spring.isActive(),
      structuralAppendPending: spring.structuralAppendPending(),
      sentinelEntryTarget: spring.sentinelTarget(),
      sentinelClampWitnessed: spring.sentinelClampWitnessed(),
    };
  }

  // Above-viewport shifts move the content coordinate system. The resolver
  // can redirect one to the bottom while following. If native travel wins
  // that race, the shift still belongs to the reader.
  function applyEngineCompensation(
    compensation: ScrollCorrection,
    mark: ScrollShiftMark,
  ): ScrollWriteOutcome {
    if (!scrollEl) return { status: 'declined', reason: 'detached' };
    const observation: EngineCompensationObservation = {
      kind: compensation.kind,
      target: compensation.target,
      scrollTop: ledger.liveTopForMutation(scrollEl),
      bottomTarget: measureTarget(),
    };
    const caller = resolveEngineCompensation(resolverStateSnapshot(), observation);
    if (trace) trace('scroll.engineCompensation', () => ({
      kind: compensation.kind,
      target: Math.round(compensation.target),
      delta: Math.round(compensation.delta),
      scrollTop: Math.round(observation.scrollTop),
      bottomTarget: Math.round(observation.bottomTarget),
      writeCaller: caller,
      writeValue: Math.round(caller === 'engine.anchorRedirect' ? observation.bottomTarget : observation.target),
      springToken: spring.token(),
      warm: isWarm(),
      owner: intent.owner,
      pauseDepth,
    }));
    if (caller === 'engine.anchorRedirect') {
      const outcome = pinBottom(caller, observation.bottomTarget);
      if (outcome.status === 'applied') {
        if (observation.bottomTarget - observation.scrollTop > AUTO_FOLLOW_BOTTOM_EPSILON_PX) {
          observers.openPinnedRemeasureSettleWindow();
        }
        return outcome;
      }
      if (outcome.reason !== 'pending-travel') return outcome;
    }
    return applyShift(compensation.delta, 'engine.compensation', mark);
  }

  function applyShift(
    delta: number,
    caller: ShiftWriteCaller,
    mark: ScrollShiftMark | 'measured',
  ): ScrollWriteOutcome {
    const result = writeShift(caller, delta, mark);
    if (!result) return { status: 'declined', reason: 'detached' };
    // The shown end lives in content coordinates. The motion integrator
    // lives in viewport coordinates and must use the bounded readback.
    intent.translateShownEnd(delta);
    if (spring.isActive()) spring.shiftPosition(result.after);
    return { status: 'applied', kind: 'shift', top: result.after, actualDelta: result.actualDelta };
  }

  const overlayScrollbarControl: OverlayScrollbarControl = {
    geometry: scrollbar,
    restoreRange: list.restoreRange,
    get following() { return intent.owner === 'following'; },
    begin(): void {
      intent.noteOverlayScrollbarStart();
    },
    scrollTo(top: number): void {
      if (!scrollEl) return;
      const before = ledger.currentTop(scrollEl);
      const delta = top - before;
      intent.noteOverlayScrollbarMove(delta);
      moveScrollbar(top);
    },
    end(atBottom: boolean): void {
      intent.noteOverlayScrollbarEnd(atBottom);
    },
  };

  function applyScrollTarget(to: ScrollDestination): void {
    if (scrollEl) writeVirtualTarget(list.resolve(to));
  }

  // Reading here also supersedes a jump that is still converging on
  // its row, even when the viewport has not moved yet.
  function stopFollowing(): void {
    scrollInputRevision += 1;
    intent.escape();
  }

  function readAt(position: ReadingPosition): void {
    stopFollowing();
    if (typeof position !== 'object') {
      applyScrollTarget(position);
    } else {
      const { list, index, ...options } = position;
      list.scrollToIndex(index, options);
    }
  }

  async function preserveScrollAnchor(
    anchor: HTMLElement,
    action: () => void | Promise<void>,
  ): Promise<void> {
    if (!scrollEl || !anchor.isConnected) {
      await action();
      return;
    }

    const surface = scrollEl;
    // The screen coordinate includes movement that has not delivered a
    // scroll event yet. Read the same classification on both sides of the
    // flush so previously applied shifts and clamps stay accounted for.
    function anchorTop(): number {
      const sample = ledger.classify(surface.scrollTop, surface, currentScrollGrid());
      return anchor.getBoundingClientRect().top + (sample.kind === 'moved' ? sample.delta : 0);
    }
    const before = intent.owner === 'following' ? null : anchorTop();
    // A reader opening a disclosure has chosen a new anchor. Let the
    // row grow without steering back to an earlier jump's destination.
    if (before !== null) scrollInputRevision += 1;
    const release = pauseAutoScroll();
    try {
      // Only the synchronous change owns this layout flush. A later payload
      // uses the normal geometry path, even if the action is still pending.
      return action();
    } finally {
      try {
        await tick();
        if (before !== null && scrollEl === surface && anchor.isConnected) {
          const delta = anchorTop() - before;
          if (Math.abs(delta) >= 0.5) {
            applyShift(delta, 'preserveScrollAnchor', 'measured');
          }
        }
      } finally {
        release();
      }
    }
  }

  // Explicit navigation takes over the whole range. A native gesture
  // can rejoin follow a few pixels before its last frame. Leave that
  // correction to scrollend so a write cannot cut the gesture short.
  function resumeFollowing(): void {
    if (scrollEl) list.restoreRange();
    intent.resumeFollowing();
  }

  function jumpToBottom(end?: VirtualEnd): void {
    spring.cancel();
    resumeFollowing();
    if (end) {
      end.list.scrollToIndex(end.lastIndex, { align: 'end' });
    } else {
      claimBottom('jumpToBottom');
    }
  }

  function finishRestore(destination: 'empty' | 'bottom'): void {
    if (intent.owner !== 'restoring') return;
    resumeFollowing();
    if (destination === 'empty') return;
    observers.beginWarmup();
    claimBottom('restoreBottom');
  }

  function repinBottom(end?: VirtualEnd & { source: 'reader' | 'automatic' }): void {
    if (intent.owner !== 'following') return;
    if (end?.source !== 'reader' && (spring.isActive() || spring.structuralAppendPending())) {
      notifyLiveContentMaybeGrew();
    } else if (end) {
      if (followBlocked('repinBottom')) return;
      if (end.source === 'reader') spring.cancel();
      end.list.scrollToIndex(end.lastIndex, { align: 'end' });
    } else if (scrollEl) {
      pinBottom('repinBottom', measureTarget());
    }
  }

  function followGeometry(
    caller: 'notifyContentMaybeGrew' | 'notifyLiveContentMaybeGrew', target: number, current?: number,
  ): void {
    if (spring.isActive()
      && (current ?? ledger.currentTop(scrollEl)) - target <= SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX) {
      spring.markTargetChanged();
      return;
    }
    pinBottom(caller, target);
  }

  function notifyContentMaybeGrew(): void {
    const canPin = scrollEl !== undefined && following();
    if (trace) trace('scroll.notifyContentMaybeGrew', () => ({
      willPin: canPin,
      springActive: spring.isActive(),
      owner: intent.owner,
      pauseDepth,
      scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
      scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
      clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
    }));
    if (!canPin) return;
    followGeometry('notifyContentMaybeGrew', measureTarget());
  }

  function notifyLiveContentMaybeGrew(
    source: 'live-content' | 'composer-geometry' | BottomGeometry = 'live-content',
  ): void {
    if (source === 'composer-geometry') {
      // Viewport/padding changed outside contentRO: force fresh DOM reads on
      // this observation and any subsequent spring frame even if gated out.
      ledger.invalidateBottomTarget();
    }
    const canPin = scrollEl !== undefined && following();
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
      canPin
      && isWarm()
      && !motionReduced()
      && (liveContentActiveNow() || spring.structuralAppendPending());
    if (trace) trace('scroll.notifyLiveContentMaybeGrew', () => ({
      canPin,
      willSpring,
      springActive: spring.isActive(),
      owner: intent.owner,
      pauseDepth,
      warm: isWarm(),
      structuralAppendSpringPending: spring.structuralAppendPending(),
      ...ledger.cachedMetrics(),
    }));
    if (!canPin) return;

    // A virtual list already delivered the target. A repin during
    // a glide can refresh that chase without forcing another layout.
    if (
      source === 'live-content'
      && content === 'virtualizer'
      && spring.isActive()
      && !ledger.isFloored()
    ) {
      const knownTopNow = ledger.knownTop();
      if (
        knownTopNow !== null
        && knownTopNow - ledger.targetScrollTop(scrollEl) <= SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX
      ) {
        spring.markTargetChanged();
        return;
      }
    }

    const { target, scrollTop: current } = typeof source === 'string' ? readBottomGeometry() : source;
    if (scrollEl && withinArrivalBand(current, target)) {
      if (arrivalReadback.shouldWriteExact(target, current)) {
        arrivalReadback.writeExact('notifyLiveContentMaybeGrew.arrive', target);
      }
      return;
    }
    if (willSpring && target - current > ARRIVAL_DISTANCE_PX) {
      spring.markTargetChanged();
      spring.start();
      return;
    }
    followGeometry('notifyLiveContentMaybeGrew', target, current);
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
    if (trace) trace('scroll.pause.acquire', () => ({
      pauseDepth,
      owner: intent.owner,
    }));
    let released = false;
    return () => {
      if (released) return;
      released = true;
      pauseDepth -= 1;
      // A pause can include a browser clamp followed by a layout shift.
      // Return the full scroll range before sampling a new bottom target.
      const resumed = following();
      if (resumed && scrollEl) list.restoreRange();
      const willRepin = repin && resumed;
      if (trace) trace('scroll.pause.release', () => ({
        pauseDepth,
        willRepin,
        owner: intent.owner,
        scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
        scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
        clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
      }));
      if (willRepin) repinBottom();
    };
  }

  const beginReconnectRecovery = createReconnectRecovery({
    scrollEl: () => scrollEl,
    contentEl: contentElement,
    get externalGeometry() { return content === 'virtualizer' ? observers.lastGeometry : undefined; },
    following,
    inputRevision: () => scrollInputRevision,
    escapeRevision: () => ownershipRevision,
    pauseFollow: () => pauseAutoScroll(false),
    readBottomGeometry,
    spring,
    snapToBottom: (target) => {
      pinBottom('reconnect.catchup', target);
    },
  });

  // ===== Lifecycle =====
  // Installation never subscribes the caller's effect to controller state.
  // Reattaching during a gesture would lose the pending input.
  function attach(nextScrollEl: HTMLElement, nextContent: ScrollContent): void {
    untrack(() => attachElements(nextScrollEl, nextContent));
  }

  function attachElements(nextScrollEl: HTMLElement, nextContent: ScrollContent): void {
    if (scrollEl === nextScrollEl && content === nextContent) return;
    detach();
    scrollEl = nextScrollEl;
    content = nextContent;
    observers.beginWarmup();
    if (trace) trace('scroll.attach', () => ({
      surface: nextScrollEl.dataset?.testid ?? '',
      scrollTop: Math.round(nextScrollEl.scrollTop),
      scrollHeight: Math.round(nextScrollEl.scrollHeight),
      clientHeight: Math.round(nextScrollEl.clientHeight),
      contentHeight: nextContent === 'virtualizer' ? null : Math.round(nextContent.getBoundingClientRect().height),
      owner: intent.owner,
      pauseDepth,
    }));
    observers.attach();
    intent.attach(nextScrollEl);
    stickStateDevHook.install();
    if (content === 'virtualizer') {
      unsubscribeGeometry = list.attachViewport(receiveGeometry);
    }
  }

  const stickStateDevHook = createStickStateDevHook({
    flags: () => ({
      owner: intent.owner,
      pauseDepth,
      warm: isWarm(),
    }),
    spring,
    intent,
    scrollEl: () => scrollEl,
  });

  function detach(): void {
    unsubscribeGeometry?.();
    unsubscribeGeometry = undefined;
    stickStateDevHook.uninstall();
    observers.detach();
    intent.detach();
    spring.cancel();
    ledger.reset();
    scrollbar.update(null);
    scrollEl = undefined;
    content = undefined;
  }

  function following(): boolean {
    return intent.owner === 'following' && pauseDepth === 0;
  }

  function isSticky(): boolean {
    subscribeOwner();
    return following();
  }

  const liveScrollTopForMutation = () => scrollEl ? ledger.liveTopForMutation(scrollEl) : null;
  let unsubscribeGeometry: (() => void) | undefined;

  const receiveGeometry: ContentGeometryListener = (sample, shift) => {
    observers.deliverSample(sample, shift !== undefined);
    if (shift === 'only') return;
    scrollbar.update(ledger.cachedMetrics());
    options.onVirtualGeometry?.(sample);
  };

  function resetContentGeometry(): void {
    ledger.reset();
    scrollbar.update(null);
    observers.resetBaseline();
  }

  const virtualizerHost: ControlledVirtualizerScrollHost = {
    kind: 'controlled',
    connect: list.connect,
    applyScrollTarget,
    onCompensation: applyEngineCompensation,
    knownScrollTop: ledger.knownTop,
    positionRevision: ledger.positionRevision,
    liveScrollTopForMutation,
    captureShiftMark: ledger.captureShiftMark,
    readerInputRevision: () => scrollInputRevision,
    followsBottom: () => intent.owner === 'following',
  };

  return {
    get isSticky() {
      return isSticky();
    },
    get owner() {
      subscribeOwner();
      return intent.owner;
    },
    get isWarm() {
      return isWarm();
    },
    get warmReason() {
      return warmReason;
    },
    get readerInputRevision() {
      return scrollInputRevision;
    },
    pauseAutoScroll,
    beginReaderLayout: intent.beginReaderLayout,
    observe,
    markStructuralContentPending: () => {
      if (intent.owner !== 'following') return;
      observers.endColdLoadSettle();
      spring.markStructuralAppend();
    },
    autoScrollInFlight() {
      subscribeOwner();
      subscribeFlight();
      return spring.isActive() || (intent.owner === 'following' && spring.structuralAppendPending());
    },
    readerScrollActive: intent.readerScrollActive,
    preserveScrollAnchor,
    attach,
    detach,
    jumpToBottom,
    repinBottom,
    finishRestore,
    beginReconnectRecovery,
    beginContentReconciliation: observers.beginContentReconciliation,
    followReplacement: resumeFollowing,
    resetContentGeometry,
    readAt,
    stopFollowing,
    armWarmup: observers.beginWarmup,
    skipWarmup: observers.skipWarmup,
    notifyQuietContextSignalChanged: observers.notifyQuietContextSignalChanged,
    beginRestore: () => {
      intent.beginRestore();
      resetContentGeometry();
      observers.beginWarmup();
    },
    cancelRestore: intent.cancelRestore,
    applyMeasuredShift: (delta) => applyShift(delta, 'activityRun.prepend', 'measured'),
    overlayScrollbarControl,
    liveScrollTopForMutation,
    virtualizerHost,
  };
}
