// Single authoritative position ledger for
// controller-owned and virtualized scroll surfaces.
//
// Owns:
// - `knownTop`: last accepted bounded position in current content coordinates
//   (`[0, maxScroll]`), separating macOS elastic rubber-band overscroll from
//   real content travel.
// - `unackedShift`: authored relative `scrollBy` delta not yet observed in
//   post-commit scroll events (WebKit's ScrollingTree drains queued pre-commit
//   events before committing a `scrollBy` delta after a main-thread stall).
// - `clampSeq`: monotonic sequence incremented whenever real DOM range
//   (`scrollHeight - clientHeight`) shrinks beneath `knownTop`. Never
//   laundered by later writes or reads.
// - Cached post-layout scroll metrics so streaming frames stay read-free.
//
// Pending-epoch decoding and shift-clamp arithmetic are pure functions in
// ledgerMath.ts; this module passes them a snapshot of its state.

import { applyRelativePosition, applyScrollDelta, claimScrollPosition, documentScrollGrid } from './grid';
import type { SampledPosition, ScrollGrid } from './position';
import {
  clampBounded,
  type ScrollShiftMark,
  ELASTIC_EDGE_TOLERANCE_PX,
  LEDGER_CLAMP_TOLERANCE_PX,
  pendingEpochTravelBounds,
  resolvePendingEpoch,
  resolvePreShiftTravel,
  resolveShiftClamp,
} from './ledgerMath';
import type { BottomGeometry, ScrollMetrics } from './types';

// A shrinking document can pull the viewport up to its new end. The
// anchor has already absorbed that displacement. Keep only native travel.
export function travelSinceLayout(el: ScrollMetrics, before: number, top: number): number {
  if (top < before) {
    const end = Math.max(0, el.scrollHeight - el.clientHeight);
    if (before > end && top >= end - LEDGER_CLAMP_TOLERANCE_PX) return 0;
  }
  return top - before;
}

// A measured displacement excludes the part of a shrink that the browser
// already applied by clamping to the new end of the scroll range.
export function remainingShift(el: ScrollMetrics, before: number, delta: number): number {
  if (delta >= 0) return delta;
  const top = el.scrollTop;
  return delta + before + travelSinceLayout(el, before, top) - top;
}

// A surface without a controller can take over on placement or a thumb drag.
export function placeScrollTop(el: HTMLElement, top: number): number {
  return claimScrollPosition(el, documentScrollGrid(el.ownerDocument), top, el.scrollHeight - el.clientHeight);
}

// A surface without a controller has no pending writes to reconcile.
// Its layout corrections still have to compose with native travel.
export function shiftWithContent(el: HTMLElement, delta: number): void {
  if (delta !== 0) applyScrollDelta(el, documentScrollGrid(el.ownerDocument), delta);
}

/**
 * Classification of an observed raw DOM `scrollTop` sample against the ledger.
 *
 * The ledger never declares "reader" — attribution belongs to the intent
 * machine, so focus-scroll, native find-in-page, and browser navigation stay
 * unattributed unless paired with an active gesture session.
 */
export type LedgerObservation =
  | {
      readonly kind: 'authored';
      /** Current bounded content position (`knownTop`). */
      readonly top: number;
      readonly delta: 0;
      /** Real distance from bottom when geometry was read, or undefined on the read-free fast path. */
      readonly distFromBottom?: number;
      /** True only when this observation seeded `knownTop` from `null`. */
      readonly initialized?: boolean;
    }
  | {
      readonly kind: 'elastic';
      /** Clamped edge position (`0` or `maxScroll`). */
      readonly top: number;
      /** Raw DOM `scrollTop` outside `[0, maxScroll]` (macOS rubber-band bounce). */
      readonly rawTop: number;
      readonly distFromBottom: number;
    }
  | {
      readonly kind: 'clamp';
      readonly from: number;
      readonly top: number;
      readonly delta: number;
      readonly distFromBottom: number;
    }
  | {
      readonly kind: 'moved';
      readonly from: number;
      readonly top: number;
      readonly delta: number;
      readonly distFromBottom: number;
      /** True when pending `scrollBy` epochs leave the direction of this travel unproven. */
      readonly ambiguousShift: boolean;
    };

export interface LedgerWriteResult {
  readonly before: number;
  readonly after: number;
  /** Actual DOM scrollTop change observed synchronously (or net coordinate shift). */
  readonly actualDelta: number;
}

export interface LedgerShiftResult extends LedgerWriteResult {
  /** Amount of a negative shift already absorbed by a browser shrink clamp. */
  readonly clampedByBrowser: number;
  /** Remaining delta sent to the DOM (for relative writes). */
  readonly sentDelta: number;
}

export type LedgerFollowWriteResult =
  | ({ readonly written: true } & LedgerWriteResult)
  | {
      readonly written: false;
      readonly liveTop: number;
      readonly travel: number;
    };

export interface ScrollLedger {
  /** Current accepted bounded position, or null before the first write/observation after attach. */
  knownTop(): number | null;
  /** Current position for hot-path consumers (cached when valid, else live read). */
  currentTop(scrollEl: HTMLElement | undefined): number;
  /** Advances at every accepted position, including a clamp or a repeated value. */
  positionRevision(): number;
  /** Monotonic clamp counter; sentinel checks `clampSeq() !== seqAtEntry`. */
  clampSeq(): number;
  /** Opaque shrink-clamp mark for scoping negative `writeShift` calls. */
  captureShiftMark(preTop: number): ScrollShiftMark;
  /** Unacknowledged relative `scrollBy` delta awaiting ScrollingTree commit. */
  unackedShift(): number;
  /** Whether a bounded cached `knownTop` is currently valid. */
  hasKnownTop(): boolean;
  /** True when the last real geometry read saw non-scrollable content (`scrollHeight <= clientHeight`). */
  isFloored(): boolean;
  /** Cached metrics snapshot if both metrics and `knownTop` are valid. */
  cachedMetrics(): ScrollMetrics | null;
  /** Last observed viewport, or a live measurement before the first observation. */
  currentClientHeight(scrollEl: HTMLElement | undefined): number;
  /** Both dimensions are observed for the lifetime of an attached scroller. */
  targetScrollTop(scrollEl: HTMLElement | undefined): number;
  /** Refresh the range without accepting a new position. */
  measureTarget(scrollEl: ScrollMetrics): number;
  /** Live DOM geometry read (updates all caches and witnesses any clamp against `knownTop`). */
  readBottomGeometry(scrollEl: ScrollMetrics | undefined): {
    target: number;
    scrollTop: number;
    distFromBottom: number;
    clamped: boolean;
  };
  /** Use the list range when the viewport is stable and content did not shrink. */
  acceptVirtualRange(height: number, viewportHeight: number): BottomGeometry | null;
  /** Force the next bottom-target read to query the DOM (e.g. composer padding change). */
  invalidateBottomTarget(): void;

  /** Classify a raw DOM `scrollTop` observation and commit ledger state (called only by `handleScroll`). */
  observe(rawTop: number, scrollEl: HTMLElement, grid: ScrollGrid): LedgerObservation;
  /** Pure read-only classification against current ledger state without mutating `knownTop` or pending shifts. */
  classify(rawTop: number, scrollEl: HTMLElement, grid: ScrollGrid): LedgerObservation;
  /** Seed `knownTop` from a post-layout read when unset (never overwrites an existing position). */
  seedIfUnset(top: number): void;
  /** Retire any outstanding `unackedShift` at reader quiescence without emitting movement. */
  retireUnacked(scrollEl: HTMLElement | undefined): void;

  /** Read-only check for unobserved main-thread upward non-clamp travel before a follow write. */
  detectUnobservedUpwardTravel(scrollEl: HTMLElement): { liveTop: number; travel: number } | null;

  /** Explicit takeover. Only this operation replaces outstanding native movement. */
  claimPosition(scrollEl: HTMLElement, top: number | 'bottom'): LedgerWriteResult & { requested: number };
  writeVirtualTarget(scrollEl: HTMLElement, top: number): LedgerWriteResult;
  /** Both follow operations yield to upward travel already visible on the main thread. */
  pinBottom(scrollEl: HTMLElement, target: number): LedgerFollowWriteResult;
  writeFrame(scrollEl: HTMLElement, position: SampledPosition, target: number, grid: ScrollGrid): LedgerFollowWriteResult;
  /**
   * Author a relative coordinate-frame shift, carrying any fractional remainder.
   *
   * On macOS WKWebView, `scrollBy` composes relatively onto WebKit's
   * ScrollingTree during momentum instead of overwriting un-synced travel.
   * For shrinks (`delta < 0`), any portion already absorbed by the browser's
   * `maxScroll` clamp since `preTop` is subtracted so a shrink at the bottom
   * edge never double-subtracts.
   */
  writeShift(
    scrollEl: HTMLElement,
    delta: number,
    mark: ScrollShiftMark | 'measured',
  ): LedgerShiftResult;

  /** Live DOM scrollTop resolved against any pending unacked relative shift,
   * for pre-mutation virtualizer anchoring (ResizeObserver / keyed splice). */
  liveTopForMutation(scrollEl: HTMLElement): number;
  /** Reset all position, unacked, clamp, and metric caches (called on detach). */
  reset(): void;
}

/**
 * Fixed readback-equality tolerance. Deliberately NOT scaled by scroll offset
 * magnitude so a genuine 1 px scroll at an 8,000,000 px LongListVirtualizer
 * offset always crosses the threshold, while sub-quantum fractional-DPR
 * readback jitter stays absorbed.
 */
export function readbackEpsilon(grid: ScrollGrid): number {
  return Math.min(0.75, Math.max(0.5, grid.quantum / 2 + 0.05));
}

/**
 * How far from the bottom a scroller may read and still count as clamped: the
 * ledger's clamp band (a floor-on-write engine can leave a clamped scroller a
 * pixel short) plus this engine's readback jitter.
 */
export function bottomClampTolerancePx(grid: ScrollGrid): number {
  return LEDGER_CLAMP_TOLERANCE_PX + readbackEpsilon(grid);
}

export function createScrollLedger(scrollGrid: () => ScrollGrid): ScrollLedger {
  let knownTop: number | null = null;
  // Monotonic sequence bumped on every non-clamp `knownTop` commit so
  // `captureShiftMark()` knows whether `knownTop` advanced via observation or
  // authored write strictly after a pre-mutation `preTop` was captured.
  let nonClampKnownTopSeq = 0;

  function setKnownTop(next: number, fromClamp = false): void {
    knownTop = next;
    if (!fromClamp) nonClampKnownTopSeq += 1;
  }
  let unackedShift = 0;
  // Individual pending `scrollBy` deltas in FIFO order so partial multi-shift
  // commits acknowledge their committed prefix without rewinding `knownTop` or
  // clearing the still-pending tail. Reused in place and capped to O(1) size.
  const unackedShifts: number[] = [];
  const MAX_UNACKED_SHIFTS = 16;
  // Unobserved reader travel detected on the main thread when `writeShift` runs
  // with an empty shift queue (`before !== expectedBefore`). Kept separate from
  // `knownTop` (which stays at the real landed DOM readback `after`) so neither
  // `liveTopForMutation` nor nearest-epoch decoding can invert the travel sign.
  let pendingPreShiftTravel = 0;
  let subpixelShiftResidual = 0;
  let clampSeq = 0;
  // `nonClampKnownTopSeq` snapshot at the most recent committed shrink clamp so
  // `writeShift` can distinguish clamps measured from stale `mark.knownAtMark`
  // even if a subsequent reader scroll advanced `nonClampKnownTopSeq` afterwards.
  let lastClampPreNonClampSeq = 0;
  // Monotonic cumulative negative displacement from browser shrink clamps.
  // Callers that queue a shift pre-mutation capture `captureShiftMark()` so
  // `writeShift` sees ONLY clamps witnessed strictly after that mark — making
  // stale clamp leakage across unrelated shrinks structurally impossible.
  let totalClampDelta = 0;

  function pushUnackedShift(appliedDom: number): void {
    unackedShift += appliedDom;
    if (unackedShifts.length >= MAX_UNACKED_SHIFTS) {
      const oldest = unackedShifts.shift()!;
      unackedShifts[0] += oldest;
    }
    unackedShifts.push(appliedDom);
  }

  function clearUnackedShifts(): void {
    unackedShift = 0;
    unackedShifts.length = 0;
  }

  function recordWitnessedClamp(clampDelta: number): void {
    totalClampDelta += clampDelta;
    clampSeq += 1;
  }

  // One range for spring frames, input and the scrollbar. Computing a
  // second range from fractional padding can disagree by a CSS pixel.
  let cachedClientHeight: number | undefined;
  let cachedBottomTarget: number | null = null;

  function measureTarget(metrics: ScrollMetrics): number {
    cachedClientHeight = metrics.clientHeight;
    cachedBottomTarget = Math.max(0, metrics.scrollHeight - cachedClientHeight);
    return cachedBottomTarget;
  }

  function targetScrollTop(scrollEl: HTMLElement | undefined): number {
    if (!scrollEl) return 0;
    return cachedBottomTarget ?? measureTarget(scrollEl);
  }

  function currentClientHeight(scrollEl: HTMLElement | undefined): number {
    if (!scrollEl) return 0;
    if (!cachedClientHeight) cachedClientHeight = scrollEl.clientHeight;
    return cachedClientHeight;
  }

  function boundedForDecision(rawTop: number, maxScroll: number): number {
    if (rawTop < 0) return 0;
    if (
      Number.isFinite(maxScroll)
      && rawTop > maxScroll
      && knownTop !== null
      && knownTop <= maxScroll + ELASTIC_EDGE_TOLERANCE_PX
    ) {
      return maxScroll;
    }
    return rawTop;
  }

  function reconcileClamp(
    rawTop: number,
    maxScroll: number,
    commit: boolean,
  ): { bounded: number; clamped: boolean; from: number } {
    const bounded = clampBounded(rawTop, maxScroll);
    const from = knownTop ?? bounded;
    if (rawTop < 0 || rawTop > maxScroll + ELASTIC_EDGE_TOLERANCE_PX) {
      return { bounded, clamped: false, from };
    }
    if (knownTop === null) {
      if (commit) setKnownTop(bounded);
      return { bounded, clamped: false, from: bounded };
    }
    const atNewMax = Math.abs(bounded - maxScroll) <= LEDGER_CLAMP_TOLERANCE_PX;
    const wasAboveNewMax = knownTop > maxScroll + LEDGER_CLAMP_TOLERANCE_PX;
    if (atNewMax && wasAboveNewMax) {
      if (commit) {
        lastClampPreNonClampSeq = nonClampKnownTopSeq;
        recordWitnessedClamp(bounded - from);
        setKnownTop(bounded, true);
        clearUnackedShifts();
        // A shrink clamp dropping `maxScroll` onto the reader must never let
        // prior downward travel re-stick an escaped viewport at dist=0.
        if (pendingPreShiftTravel > 0) pendingPreShiftTravel = 0;
      }
      return { bounded, clamped: true, from };
    }
    return { bounded, clamped: false, from };
  }

  function currentTop(scrollEl: HTMLElement | undefined): number {
    if (!scrollEl) return 0;
    if (knownTop !== null) {
      return knownTop;
    }
    const raw = scrollEl.scrollTop;
    const maxScroll = cachedBottomTarget ?? Number.POSITIVE_INFINITY;
    return boundedForDecision(raw, maxScroll);
  }

  function readBottomGeometry(scrollEl: ScrollMetrics | undefined): {
    target: number;
    scrollTop: number;
    distFromBottom: number;
    clamped: boolean;
  } {
    if (!scrollEl) {
      return { target: 0, scrollTop: 0, distFromBottom: 0, clamped: false };
    }
    const rawTop = scrollEl.scrollTop;
    const maxScroll = measureTarget(scrollEl);
    const { clamped } = reconcileClamp(rawTop, maxScroll, true);
    const decisionTop = boundedForDecision(rawTop, maxScroll);
    return {
      target: maxScroll,
      scrollTop: decisionTop,
      distFromBottom: maxScroll - decisionTop,
      clamped,
    };
  }

  function acceptVirtualRange(height: number, viewportHeight: number): BottomGeometry | null {
    if (knownTop === null || cachedBottomTarget === 0) return null;
    // CSSOM rounds each dimension before subtraction.
    cachedBottomTarget = Math.max(0, Math.round(height) - Math.round(viewportHeight));
    return { target: cachedBottomTarget, scrollTop: knownTop };
  }

  function evaluateObservation(
    rawTop: number,
    scrollEl: HTMLElement,
    grid: ScrollGrid,
    commit: boolean,
  ): LedgerObservation {
    const eps = readbackEpsilon(grid);

    // Hot path: exact match against `knownTop` classifies as authored with zero
    // DOM layout reads (critical for 60–165Hz spring frames). Skip when
    // `pendingPreShiftTravel` still owes a `moved` report to intent.
    if (knownTop !== null && rawTop >= 0 && rawTop === knownTop && pendingPreShiftTravel === 0) {
      if (commit) {
        if (unackedShifts.length <= 1) {
          clearUnackedShifts();
        } else {
          let remaining = unackedShift;
          let matched = Math.abs(remaining) <= eps;
          if (!matched) {
            let committed = 0;
            for (let i = 0; i < unackedShifts.length - 1; i++) {
              committed += unackedShifts[i];
              remaining -= unackedShifts[i];
              if (Math.abs(remaining) <= eps) {
                unackedShifts.splice(0, i + 1);
                unackedShift -= committed;
                matched = true;
                break;
              }
            }
          }
          if (!matched) clearUnackedShifts();
        }
      }
      return { kind: 'authored', top: knownTop, delta: 0 };
    }

    // Top elastic rubber-band (rawTop < 0): never reader content travel or a shrink clamp.
    if (rawTop < 0) {
      const dist = cachedBottomTarget ?? Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
      return { kind: 'elastic', top: 0, rawTop, distFromBottom: dist };
    }

    const maxScroll = commit
      ? measureTarget(scrollEl)
      : Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);

    // Bottom elastic rubber-band (rawTop > maxScroll): macOS WKWebView emits
    // scrollTop past maxScroll even under `overscroll-behavior-y: contain`.
    if (rawTop > maxScroll + ELASTIC_EDGE_TOLERANCE_PX) {
      return { kind: 'elastic', top: maxScroll, rawTop, distFromBottom: 0 };
    }

    const v = clampBounded(rawTop, maxScroll);
    if (knownTop === null) {
      if (commit) setKnownTop(v);
      return { kind: 'authored', top: v, delta: 0, distFromBottom: maxScroll - v, initialized: true };
    }

    // True browser shrink clamp: `knownTop` is always kept in [0, maxScroll_prev],
    // so `knownTop > maxScroll + 1` proves the live DOM range shrank beneath it.
    // Reconcile this before pending-shift decoding so a shrink clamp arriving
    // while a relative step is unacknowledged never erases `clampSeq` or `totalClampDelta`.
    // When upward `pendingPreShiftTravel` is already pending, consume and report
    // it on this coalesced scroll event so intent processes it once and follow
    // writes are never wedged waiting for a scroll event that will not arrive.
    const preShiftBeforeClamp = pendingPreShiftTravel;
    const clampCheck = reconcileClamp(rawTop, maxScroll, commit);
    if (clampCheck.clamped) {
      if (commit) pendingPreShiftTravel = 0;
      if (preShiftBeforeClamp < -eps) {
        return {
          kind: 'moved',
          from: clampBounded(clampCheck.bounded - preShiftBeforeClamp, maxScroll),
          top: clampCheck.bounded,
          delta: preShiftBeforeClamp,
          distFromBottom: maxScroll - clampCheck.bounded,
          ambiguousShift: false,
        };
      }
      return {
        kind: 'clamp',
        from: clampCheck.from,
        top: clampCheck.bounded,
        delta: clampCheck.bounded - clampCheck.from,
        distFromBottom: maxScroll - clampCheck.bounded,
      };
    }

    // Multi-epoch commit resolver across all pending FIFO shifts:
    // enters whenever any pending write exists (even when opposing signs sum to 0)
    // and handles pre-commit, partial prefix (with or without coalesced motion),
    // and full post-commit samples consistently.
    const hasUnacked = unackedShifts.length > 0;
    const prevUnackedSum = unackedShift;
    const epoch = hasUnacked
      ? resolvePendingEpoch(v, knownTop, unackedShifts, unackedShift)
      : { committedCount: 0, committedDelta: 0, travel: v - knownTop, fullyCommitted: true };
    const { travel, fullyCommitted } = epoch;

    const preShiftTravel = pendingPreShiftTravel;
    // Combine any post-shift epoch travel with main-thread pre-shift reader
    // travel. Resolve `nextTop` from `epochTravel` before testing `totalTravel`
    // so opposing pre/post-shift reader deltas that cancel to zero still
    // advance `knownTop` to the viewport's real position.
    const epochTravel = Math.abs(travel) <= eps ? 0 : travel;
    const totalTravel = epochTravel + preShiftTravel;

    // An observation is ambiguous only when its direction is unproven: some
    // commit boundary of the pending shifts explains it as zero travel or the
    // opposite way. When every boundary agrees on the sign (the bounds share
    // it), the travel is real in that direction even if its exact magnitude
    // depends on which shifts the browser has applied. the follow yield
    // and intent read this one classification, so a move the spring refuses
    // to overwrite is a move intent can attribute.
    let ambiguousShift = false;
    if (
      hasUnacked
      && (!fullyCommitted || (travel * prevUnackedSum < 0 && Math.abs(travel) <= Math.abs(prevUnackedSum) + eps))
    ) {
      const bounds = pendingEpochTravelBounds(v, knownTop, preShiftTravel, unackedShifts, unackedShift);
      ambiguousShift = !((totalTravel < -eps && bounds.max < -eps) || (totalTravel > eps && bounds.min > eps));
    }
    if (commit) {
      if (fullyCommitted) {
        clearUnackedShifts();
      } else if (epoch.committedCount > 0) {
        unackedShifts.splice(0, epoch.committedCount);
        unackedShift -= epoch.committedDelta;
      }
    }
    if (commit) pendingPreShiftTravel = 0;

    const nextTop = clampBounded(knownTop + epochTravel, maxScroll);

    if (Math.abs(totalTravel) <= eps) {
      if (commit && (epochTravel !== 0 || (travel === 0 && fullyCommitted))) {
        setKnownTop(nextTop);
      }
      return { kind: 'authored', top: nextTop, delta: 0, distFromBottom: maxScroll - nextTop };
    }

    const from = clampBounded(nextTop - totalTravel, maxScroll);
    if (commit) setKnownTop(nextTop);
    return {
      kind: 'moved',
      from,
      top: nextTop,
      delta: totalTravel,
      distFromBottom: maxScroll - nextTop,
      ambiguousShift: epochTravel === 0 ? false : ambiguousShift,
    };
  }

  function observe(rawTop: number, scrollEl: HTMLElement, grid: ScrollGrid): LedgerObservation {
    return evaluateObservation(rawTop, scrollEl, grid, true);
  }

  function classify(rawTop: number, scrollEl: HTMLElement, grid: ScrollGrid): LedgerObservation {
    return evaluateObservation(rawTop, scrollEl, grid, false);
  }

  function detectUnobservedUpwardTravelFrom(
    rawTop: number,
    scrollEl: HTMLElement,
    grid: ScrollGrid,
  ): { liveTop: number; travel: number } | null {
    const obs = evaluateObservation(rawTop, scrollEl, grid, false);
    if (obs.kind === 'moved' && obs.delta < 0 && !obs.ambiguousShift) {
      return { liveTop: obs.top, travel: obs.delta };
    }
    return null;
  }

  function detectUnobservedUpwardTravel(scrollEl: HTMLElement): { liveTop: number; travel: number } | null {
    if (knownTop === null) return null;
    return detectUnobservedUpwardTravelFrom(scrollEl.scrollTop, scrollEl, scrollGrid());
  }

  // A placement establishes a new baseline. A content shift instead carries
  // fractional displacement and waits for its scroll events in writeShift.
  function commitPosition(after: number): void {
    clearUnackedShifts();
    pendingPreShiftTravel = 0;
    subpixelShiftResidual = 0;
    setKnownTop(Math.max(0, after));
  }

  function claimPosition(el: HTMLElement, top: number | 'bottom'): LedgerWriteResult & { requested: number } {
    const target = measureTarget(el);
    const requested = top === 'bottom' ? target : top;
    const before = knownTop ?? el.scrollTop;
    const after = claimScrollPosition(el, scrollGrid(), requested, target);
    commitPosition(after);
    return { before, after, requested, actualDelta: after - before };
  }

  function writeVirtualTarget(el: HTMLElement, top: number): LedgerWriteResult {
    measureTarget(el);
    const live = el.scrollTop;
    const before = knownTop ?? live;
    const after = applyRelativePosition(el, scrollGrid(), live, top);
    commitPosition(after);
    return { before, after, actualDelta: after - before };
  }

  function follow(el: HTMLElement, target: number, grid: ScrollGrid, sample?: SampledPosition): LedgerFollowWriteResult {
    const live = el.scrollTop;
    const unobserved = knownTop === null ? null : detectUnobservedUpwardTravelFrom(live, el, grid);
    if (unobserved) return { written: false, liveTop: unobserved.liveTop, travel: unobserved.travel };
    const before = knownTop ?? live;
    const after = applyRelativePosition(el, grid, live, target, sample);
    cachedBottomTarget = target;
    commitPosition(after);
    return { written: true, before, after, actualDelta: after - before };
  }

  function writeShift(
    scrollEl: HTMLElement,
    delta: number,
    mark: ScrollShiftMark | 'measured',
  ): LedgerShiftResult {
    if (!Number.isFinite(delta) || delta === 0) {
      const pos = knownTop ?? scrollEl.scrollTop;
      return { before: pos, after: pos, actualDelta: 0, clampedByBrowser: 0, sentDelta: 0 };
    }

    const maxScroll = measureTarget(scrollEl);
    const liveRaw = scrollEl.scrollTop;
    const before = clampBounded(liveRaw, maxScroll);
    const priorKnown = knownTop;
    const { clampedByBrowser, staleWitnessedGap, freshPreTop, unwitnessedClamp, remaining } =
      resolveShiftClamp({
        delta,
        priorKnown,
        before,
        maxScroll,
        mark,
        totalClampDelta,
        nonClampKnownTopSeq,
        lastClampPreNonClampSeq,
      });
    pendingPreShiftTravel = resolvePreShiftTravel({
      priorKnown,
      before,
      maxScroll,
      freshPreTop,
      unwitnessedClamp,
      unackedShifts,
      unackedShift,
      pendingPreShiftTravel,
    });

    if (Math.abs(remaining) <= 1e-6) {
      if (unwitnessedClamp < 0 && pendingPreShiftTravel > 0) {
        pendingPreShiftTravel = 0;
      }
      setKnownTop(before);
      return {
        before,
        after: before,
        actualDelta: clampedByBrowser,
        clampedByBrowser,
        sentDelta: 0,
      };
    }

    const requested = remaining + subpixelShiftResidual;
    const sentDelta = applyScrollDelta(scrollEl, scrollGrid(), requested, liveRaw);
    const afterRaw = scrollEl.scrollTop;
    const after = clampBounded(afterRaw, maxScroll);
    const appliedDom = after - before;

    // Carry sub-pixel truncation only when the write did not clamp against either edge.
    const hitEdge =
      (requested < 0 && after <= ELASTIC_EDGE_TOLERANCE_PX)
      || (requested > 0 && after >= maxScroll - ELASTIC_EDGE_TOLERANCE_PX);
    subpixelShiftResidual = hitEdge ? 0 : requested - appliedDom;
    if (Math.abs(subpixelShiftResidual) < 1e-4) subpixelShiftResidual = 0;

    setKnownTop(after);
    if (Math.abs(appliedDom) > 1e-4) {
      // Only fold a stale witnessed-clamp baseline gap into `pendingPreShiftTravel`
      // when the DOM actually moved (`appliedDom !== 0`) so a follow-up scroll
      // event is guaranteed to drain it (1px quantization or subpixel residual
      // cancellation can leave `appliedDom === 0` even when `remaining !== 0`).
      if (priorKnown !== null && Math.abs(staleWitnessedGap) > ELASTIC_EDGE_TOLERANCE_PX) {
        pendingPreShiftTravel -= staleWitnessedGap;
      }
      pushUnackedShift(appliedDom);
    }

    return {
      before,
      after,
      actualDelta: clampedByBrowser + appliedDom,
      clampedByBrowser,
      sentDelta,
    };
  }

  function retireUnacked(scrollEl: HTMLElement | undefined): void {
    pendingPreShiftTravel = 0;
    if (Math.abs(unackedShift) <= 1e-6 && unackedShifts.length === 0) {
      clearUnackedShifts();
      return;
    }
    clearUnackedShifts();
    if (!scrollEl) return;
    const maxScroll = measureTarget(scrollEl);
    setKnownTop(clampBounded(scrollEl.scrollTop, maxScroll));
  }

  function seedIfUnset(top: number): void {
    if (knownTop === null && Number.isFinite(top)) {
      setKnownTop(Math.max(0, top));
    }
  }

  function liveTopForMutation(scrollEl: HTMLElement): number {
    const maxScroll = cachedBottomTarget ?? Number.POSITIVE_INFINITY;
    const raw = boundedForDecision(scrollEl.scrollTop, maxScroll);
    if (knownTop === null) return raw;
    if (unackedShifts.length === 0) return raw;
    // Reuse the exact multi-epoch prefix resolver without mutating ledger state
    // so pre-mutation anchoring and `observe()` agree on intermediate samples.
    const epoch = resolvePendingEpoch(raw, knownTop, unackedShifts, unackedShift);
    return Math.max(0, knownTop + epoch.travel);
  }

  function reset(): void {
    // Keep both revision counters monotonic across reattachment. A list
    // can outlive this controller's connection to its scroll element.
    knownTop = null;
    clearUnackedShifts();
    pendingPreShiftTravel = 0;
    subpixelShiftResidual = 0;
    lastClampPreNonClampSeq = 0;
    totalClampDelta = 0;
    cachedClientHeight = undefined;
    cachedBottomTarget = null;
  }

  return {
    knownTop: () => knownTop,
    currentTop,
    positionRevision: () => nonClampKnownTopSeq + clampSeq,
    clampSeq: () => clampSeq,
    captureShiftMark: (preTop) => ({
      preTop,
      clampDelta: totalClampDelta,
      knownTopSeq: nonClampKnownTopSeq,
      knownAtMark: knownTop,
    }),
    unackedShift: () => unackedShift,
    hasKnownTop: () => knownTop !== null,
    isFloored: () => cachedBottomTarget === 0,
    cachedMetrics: () =>
      cachedClientHeight !== undefined && cachedBottomTarget !== null && knownTop !== null
        ? {
            scrollTop: knownTop,
            scrollHeight: cachedClientHeight + cachedBottomTarget,
            clientHeight: cachedClientHeight,
          }
        : null,
    currentClientHeight,
    targetScrollTop,
    measureTarget,
    readBottomGeometry,
    acceptVirtualRange,
    invalidateBottomTarget: () => {
      cachedBottomTarget = null;
    },
    observe,
    classify,
    seedIfUnset,
    retireUnacked,
    detectUnobservedUpwardTravel,
    claimPosition,
    writeVirtualTarget,
    pinBottom: (el, target) => follow(el, target, scrollGrid()),
    writeFrame: (el, position, target, grid) => follow(el, target, grid, position),
    writeShift,
    liveTopForMutation,
    reset,
  };
}
