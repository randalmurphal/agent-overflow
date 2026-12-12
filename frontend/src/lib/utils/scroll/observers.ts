// Element resize and post-flush list measurements share the same follow
// decisions. Only the list knows the extent of its unmounted rows.

import {
  resolveContentDelivery,
  type ContentDeltaObservation,
  type ContentWriteCaller,
  type ResolverState,
} from './resolver';
import type { SpringChase } from './springTypes';
import { nowMs } from '../clock';
import { createLifetime, type Lifetime } from '../lifetime';
import { trace } from './trace';
import type { BottomGeometry, ScrollMetrics, ScrollWriteOutcome, WarmReason } from './types';
import { atScrollTop, readScrollMetrics } from './overlayScrollbar';
import { isUiRenderTraceEnabled } from '../uiRenderTrace';
import type { ContentGeometrySample } from '../virtual/types';

// Ignore fractional layout jitter. Width and height may arrive separately.
const CONTENT_REFLOW_WIDTH_EPSILON_PX = 2;
const CONTENT_REFLOW_SETTLE_WINDOW_MS = 250;
// Trailing corrections after a displaced bottom anchor belong to that
// remeasurement. Only another displaced anchor starts a new window.
const PINNED_REMEASURE_SETTLE_WINDOW_MS = 250;
// A slow initial slice can keep correcting after reveal. The first live
// update or structural append ends this classification immediately.
const COLD_LOAD_SETTLE_MAX_MS = 8000;

// Initial measurement and typesetting can both move the end. A settled
// renderer can shorten the wait once the size corrections are small.
// Continuous output still has to reveal even if there is no quiet period.
const QUIET_MS = 100;
const FAILSAFE_MS = 2500;
const SETTLED_QUIET_MS = 16;
const WARMUP_SETTLE_EPSILON_PX = 8;

function roundCssPx(value: number): number {
  return Math.round(value * 100) / 100;
}

export interface ContentObserverDeps {
  getScrollEl(): HTMLElement | undefined;
  getContentEl(): HTMLElement | undefined;
  /** Live content still arriving — liveness only, never physics. */
  liveContentActive(): boolean;
  quietContextSettled(): boolean | undefined;
  onWarmupArmed?: () => void;
  warm(): boolean;
  setWarmReason(reason: WarmReason): void;
  pauseDepth(): number;
  readBottomGeometry(metrics?: ScrollMetrics): BottomGeometry;
  /** A viewport-only sample uses the controller's shared geometry policy. */
  viewportGeometryChanged(geometry: BottomGeometry): void;
  acceptVirtualGrowth(height: number, viewportHeight: number): BottomGeometry | null;
  pinBottom(caller: ContentWriteCaller, target: number): ScrollWriteOutcome;
  resolverStateSnapshot(): ResolverState;
  /** OS prefers-reduced-motion OR the app's low-power setting. */
  prefersReducedMotion(): boolean;
  /** Element and viewport resize entries yield one snapshot after follow. */
  elementResized(metrics: ScrollMetrics): void;
  /** Narrowed to what a delivery decision may drive on the spring. */
  spring: Pick<SpringChase, 'structuralAppendPending' | 'snapOscillationToBottom' | 'markTargetChanged' | 'start'>;
}

export interface ContentObserver {
  beginContentReconciliation(): () => void;
  /** A virtualizer supplies its own measurements. */
  attach(): void;
  /** Disconnect the RO and reset all classification + warm-up state (warm → false). */
  detach(): void;
  /** One post-flush virtualizer sample, from the attached source. */
  deliverSample(sample: ContentGeometrySample): void;
  /** Reset the warm-up gate: sync-pin mode until quiet/failsafe fires again. */
  beginWarmup(): void;
  /** Clear content-geometry correlation baselines for a fresh thread/document swap without detaching listeners. */
  resetBaseline(): void;
  /** Most recent authoritative geometry delivered to this observer (height + width), if any. */
  lastGeometry(): { height: number; width: number } | undefined;
  /** Force warm without waiting for quiescence (already-settled surfaces). */
  skipWarmup(): void;
  /** Re-evaluate the quiet window when the consumer's settle signal flips. */
  notifyQuietContextSignalChanged(): void;
  openPinnedRemeasureSettleWindow(): void;
}

export function createContentObserver(deps: ContentObserverDeps): ContentObserver {
  let roLife: Lifetime | null = null;
  let previousHeight: number | undefined;
  let previousWidth: number | undefined;
  let previousViewportHeight: number | undefined;
  let contentReflowSettleUntil = 0;
  let pinnedRemeasureSettleUntil = 0;
  const contentReconciliations = new Set<symbol>();
  let coldLoadSettleUntil = 0;

  // The deadline belongs to the warm-up. The quiet timer and measurement
  // evidence belong to the current list, which may be replaced meanwhile.
  let warmup: Lifetime | undefined;
  let cancelQuiet: (() => void) | undefined;
  let quietPeriod: number | undefined;
  let rowsSettled = false;

  function resetMeasurements(): void {
    cancelQuiet?.();
    cancelQuiet = undefined;
    quietPeriod = undefined;
    rowsSettled = false;
  }

  function closeWarmup(reason: WarmReason): void {
    warmup?.dispose();
    warmup = undefined;
    cancelQuiet = undefined;
    deps.setWarmReason(reason);
    if (reason && reason !== 'skip' && isUiRenderTraceEnabled()) {
      trace(`scroll.warmup.${reason}`, () => ({ pauseDepth: deps.pauseDepth() }));
    }
  }

  function beginWarmup(): void {
    closeWarmup(null);
    resetMeasurements();
    deps.onWarmupArmed?.();
    warmup = createLifetime();
    warmup.timeout(() => closeWarmup('failsafe'), FAILSAFE_MS);
    coldLoadSettleUntil = nowMs() + COLD_LOAD_SETTLE_MAX_MS;
  }

  function skipWarmup(): void {
    if (!deps.warm()) closeWarmup('skip');
    coldLoadSettleUntil = 0;
  }

  function updateWarmup(): void {
    if (!warmup || quietPeriod === undefined) return;
    cancelQuiet?.();
    cancelQuiet = undefined;
    const settled = deps.quietContextSettled();
    if (settled === false) return;
    if (rowsSettled) {
      closeWarmup('settled');
      return;
    }
    cancelQuiet = warmup.timeout(() => closeWarmup('quiet'), settled ? quietPeriod : QUIET_MS);
  }

  function notifyQuietContextSignalChanged(): void {
    if (isUiRenderTraceEnabled()) trace('scroll.warmup.signalChanged', () => ({
      settled: deps.quietContextSettled(),
      haveTimer: !!cancelQuiet,
      warm: deps.warm(),
    }));
    updateWarmup();
  }

  function processSample(
    nextHeight: number,
    nextWidth: number,
    source: ContentGeometrySample | BottomGeometry,
  ): void {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return;
    const measured = 'target' in source ? source : undefined;
    const settle = 'windowMeasured' in source ? source : undefined;
    const prev = previousHeight;
    const prevWidth = previousWidth;
    previousHeight = nextHeight;
    previousWidth = nextWidth;
    const viewportChanged = settle && settle.viewportHeight !== previousViewportHeight;
    previousViewportHeight = settle?.viewportHeight;
    const widthChanged = prevWidth !== undefined
      && Math.abs(nextWidth - prevWidth) > CONTENT_REFLOW_WIDTH_EPSILON_PX;
    if (widthChanged) {
      contentReflowSettleUntil = nowMs() + CONTENT_REFLOW_SETTLE_WINDOW_MS;
    }

    const measuredRows = settle?.windowMeasured === true
      && settle.maxFirstMeasureCorrectionPx <= WARMUP_SETTLE_EPSILON_PX;
    if (warmup) {
      // Width-only samples carry no new evidence about height stability.
      if (prev !== nextHeight || quietPeriod === undefined) {
        quietPeriod = prev !== undefined && prev !== nextHeight
          && Math.abs(nextHeight - prev) <= WARMUP_SETTLE_EPSILON_PX ? SETTLED_QUIET_MS : QUIET_MS;
      }
      rowsSettled = measuredRows;
      updateWarmup();
    }

    if (prev === undefined) {
      const first = measured ?? deps.readBottomGeometry();
      const decision = resolveContentDelivery(deps.resolverStateSnapshot(), {
        kind: 'first',
      });
      if (isUiRenderTraceEnabled()) trace('scroll.contentRO.firstFire', () => ({
        nextHeight: Math.round(nextHeight),
        willPin: decision.pin !== null,
        scrollTop: Math.round(scrollEl.scrollTop),
        scrollHeight: Math.round(scrollEl.scrollHeight),
        clientHeight: Math.round(scrollEl.clientHeight),
      }));
      if (decision.pin) deps.pinBottom(decision.pin, first.target);
      return;
    }

    const delta = nextHeight - prev;
    const widthReflowActive = widthChanged || contentReflowSettleUntil > nowMs();
    // Genuinely new content retires the cold-load window for good: from
    // the first live stamp or armed structural append onward, growth is
    // the bottom advancing and glides own the pane. Checked per delivery
    // (not via a timer) so the delivery that carries the new content is
    // itself classified as content, not correction.
    if (
      coldLoadSettleUntil !== 0
      && (deps.liveContentActive() || deps.spring.structuralAppendPending())
    ) {
      coldLoadSettleUntil = 0;
    }
    const coldLoadSettleActive = coldLoadSettleUntil > nowMs();
    // Explicit snapshot measurement cannot be retired by live activity.
    // The timed windows cover initial and displaced-anchor corrections.
    const pinnedRemeasureActive =
      pinnedRemeasureSettleUntil > nowMs() || coldLoadSettleActive
      || contentReconciliations.size > 0;
    // Common cases include a virtualizer remeasuring a same-height row,
    // padding-bottom changes, or a CSS variable resolves to the same value.
    // No virtual content change means there is nothing to chase, but a
    // viewport resize can still produce a native scroll clamp.
    if (delta === 0) {
      // A padding-only composer resize changes the content-box viewport
      // without changing virtual content height. Refresh cached scrollTop
      // now so the next stable read-free delivery cannot inherit a browser
      // clamp from the old viewport. The target itself is carried by the
      // next sample and needs no mutable offset to rebase.
      if (viewportChanged) {
        deps.viewportGeometryChanged(deps.readBottomGeometry());
      }
      if (widthChanged && isUiRenderTraceEnabled()) trace('scroll.contentRO.widthReflow', () => ({
        prevWidth: prevWidth === undefined ? null : roundCssPx(prevWidth),
        nextWidth: roundCssPx(nextWidth),
        widthDelta: prevWidth === undefined ? null : roundCssPx(nextWidth - prevWidth),
        widthReflowActive,
        settleWindowMs: CONTENT_REFLOW_SETTLE_WINDOW_MS,
        scrollTop: Math.round(scrollEl.scrollTop),
        scrollHeight: Math.round(scrollEl.scrollHeight),
        clientHeight: Math.round(scrollEl.clientHeight),
      }));
      return;
    }

    // Shrink can clamp the browser before its scroll event. Only growth
    // with the same viewport and wrap width can use the last position.
    const cachedGeometry = settle && !viewportChanged && !widthChanged && delta > 0
      ? deps.acceptVirtualGrowth(nextHeight, settle.viewportHeight)
      : null;
    const { target, scrollTop: scrollTopAtDelivery } = measured ?? cachedGeometry ?? deps.readBottomGeometry();
    const observation: ContentDeltaObservation = {
      kind: 'delta',
      delta,
      scrollTop: scrollTopAtDelivery,
      target,
      widthReflowActive,
      pinnedRemeasureActive,
      prefersReducedMotion: deps.prefersReducedMotion(),
    };
    const decision = resolveContentDelivery(deps.resolverStateSnapshot(), observation);
    if (isUiRenderTraceEnabled()) trace('scroll.contentRO', () => ({
      prev: Math.round(prev),
      next: Math.round(nextHeight),
      delta: Math.round(delta),
      overshootMagnitude: Math.round(Math.max(0, scrollTopAtDelivery - target)),
      distanceFromTarget: Math.round(Math.abs(scrollTopAtDelivery - target)),
      writeCaller: decision.pin,
      startSpring: decision.spring === 'start',
      bumpTargetChanged: decision.spring === 'retarget',
      oscillationRecovery: decision.pin === 'contentRO.oscillationSnap',
      pauseDepth: deps.pauseDepth(),
      prevWidth: prevWidth === undefined ? null : roundCssPx(prevWidth),
      nextWidth: roundCssPx(nextWidth),
      widthDelta: prevWidth === undefined ? null : roundCssPx(nextWidth - prevWidth),
      widthChanged,
      widthReflowActive,
      pinnedRemeasureActive,
      coldLoadSettleActive,
      contentReconciliationActive: contentReconciliations.size > 0,
      settleEvidence: settle ? measuredRows : null,
      liveContentActive: deps.liveContentActive(),
      structuralAppendSpringPending: deps.spring.structuralAppendPending(),
      scrollTop: Math.round(scrollTopAtDelivery),
      // Real DOM reads only on the read path: the cached path must stay
      // read-free even under UI_TRACE, or tracing re-adds the forced
      // layout it exists to diagnose. `target` carries the geometry.
      scrollHeight: cachedGeometry ? null : Math.round(scrollEl.scrollHeight),
      clientHeight: cachedGeometry ? null : Math.round(scrollEl.clientHeight),
      geometrySource: cachedGeometry ? 'cached' : 'read',
      target: Math.round(target),
    }));

    if (decision.pin === 'contentRO.oscillationSnap') {
      // Recover before paint and retire the same sentinel as the rAF path.
      deps.spring.snapOscillationToBottom(decision.pin, target);
    } else if (decision.pin) {
      deps.pinBottom(decision.pin, target);
    }
    if (decision.spring) {
      deps.spring.markTargetChanged();
      if (decision.spring === 'start') deps.spring.start();
    }
  }

  function attach(): void {
    roLife?.dispose();
    roLife = null;
    const content = deps.getContentEl();
    const viewport = deps.getScrollEl();
    if (!content || !viewport || typeof ResizeObserver === 'undefined') return;
    roLife = createLifetime();
    const ro = roLife.observe(new ResizeObserver((entries) => {
      let box: DOMRectReadOnly | undefined;
      let viewportResized = false;
      for (const entry of entries) {
        if (entry.target === content) box = entry.contentRect;
        if (entry.target === viewport) viewportResized = true;
      }

      // A joint resize is one range change. The content policy already
      // sees the new cap. Only a viewport-only change needs its own pin.
      const metrics = readScrollMetrics(viewport);
      const geometry = deps.readBottomGeometry(metrics);
      const heightChanged = box && box.height !== previousHeight;
      if (box) processSample(box.height, box.width, geometry);
      if (viewportResized && !heightChanged) deps.viewportGeometryChanged(geometry);
      deps.elementResized(atScrollTop(metrics, viewport.scrollTop));
    }), content);
    roLife.observe(ro, viewport);
  }

  function deliverSample(sample: ContentGeometrySample): void {
    processSample(sample.height, sample.width, sample);
  }

  function resetBaseline(): void {
    previousHeight = undefined;
    previousWidth = undefined;
    previousViewportHeight = undefined;
    contentReflowSettleUntil = 0;
    pinnedRemeasureSettleUntil = 0;
    contentReconciliations.clear();
    resetMeasurements();
  }

  function lastGeometry(): { height: number; width: number } | undefined {
    if (previousHeight === undefined || previousWidth === undefined) return undefined;
    return { height: previousHeight, width: previousWidth };
  }

  function detach(): void {
    roLife?.dispose();
    roLife = null;
    closeWarmup(null);
    coldLoadSettleUntil = 0;
    resetBaseline();
  }

  return {
    beginContentReconciliation(): () => void {
      const token = Symbol();
      contentReconciliations.add(token);
      return () => { contentReconciliations.delete(token); };
    },
    attach,
    detach,
    deliverSample,
    beginWarmup,
    resetBaseline,
    lastGeometry,
    skipWarmup,
    notifyQuietContextSignalChanged,
    openPinnedRemeasureSettleWindow: () => {
      pinnedRemeasureSettleUntil = nowMs() + PINNED_REMEASURE_SETTLE_WINDOW_MS;
    },
  };
}
