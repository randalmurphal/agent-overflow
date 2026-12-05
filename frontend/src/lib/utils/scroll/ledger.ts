// Single authoritative position ledger and DOM scroll-write primitive for
// controller-owned and virtualized scroll surfaces.
//
// Owns:
// - The sole `.scrollTop =` and `.scrollBy(...)` write sites in the scroll
//   slice (enforced by lint).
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

import type { ScrollGrid } from './grid';
import type { ScrollMetrics, ScrollShiftMark } from './types';

// Ledger-owned geometric tolerances (decoupled from resolver UX bands):
// - `LEDGER_CLAMP_TOLERANCE_PX`: proximity to the new `maxScroll` required to
//   attribute a shrink-below-`knownTop` drop to a browser clamp.
// - `ELASTIC_EDGE_TOLERANCE_PX`: slack past `[0, maxScroll]` before a raw DOM
//   read is classified as macOS elastic rubber-band overscroll.
const LEDGER_CLAMP_TOLERANCE_PX = 1;
const ELASTIC_EDGE_TOLERANCE_PX = 0.5;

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
      /** True when an unacknowledged `scrollBy` epoch overlapped this observation. */
      readonly ambiguousShift: boolean;
    };

export interface LedgerWriteResult {
  readonly before: number;
  readonly after: number;
  /** Actual DOM scrollTop change observed synchronously (or net coordinate shift). */
  readonly actualDelta: number;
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
export interface ScrollLedgerOptions {
  /** Whether the surface publishes authoritative bottom targets (virtualizer or cached RO). */
  cacheBottomTarget?: boolean;
}

export interface ScrollLedger {
  /** Current accepted bounded position, or null before the first write/observation after attach. */
  knownTop(): number | null;
  /** Current position for hot-path consumers (cached when valid, else live read). */
  currentTop(scrollEl: HTMLElement | undefined, forceLayoutRead?: boolean): number;
  /** Monotonic clamp counter; sentinel checks `clampSeq() !== seqAtEntry`. */
  clampSeq(): number;
  /** Opaque shrink-clamp mark for scoping negative `writeShift` calls. */
  captureShiftMark(): ScrollShiftMark;
  /** Unacknowledged relative `scrollBy` delta awaiting ScrollingTree commit. */
  unackedShift(): number;
  /** Whether a bounded cached `knownTop` is currently valid. */
  hasKnownTop(): boolean;
  /** True when the last real geometry read saw non-scrollable content (`scrollHeight <= clientHeight`). */
  isFloored(): boolean;
  /** Cached metrics snapshot if both metrics and `knownTop` are valid. */
  cachedMetrics(): ScrollMetrics | null;
  /** Cached scrollability hint (`scrollHeight - clientHeight > 1`), or null if unknown. */
  cachedScrollableHint(): boolean | null;
  /** Cached clientHeight (reads DOM only when forced or uncached). */
  currentClientHeight(scrollEl: HTMLElement | undefined, forceLayoutRead?: boolean): number;
  /** Cached bottom target when valid and `cacheBottomTarget` is enabled, else live DOM read. */
  targetScrollTop(scrollEl: HTMLElement | undefined, forceLayoutRead?: boolean): number;
  /** Live DOM geometry read (updates all caches and witnesses any clamp against `knownTop`). */
  readBottomGeometry(scrollEl: HTMLElement | undefined, grid?: ScrollGrid): {
    target: number;
    scrollTop: number;
    distFromBottom: number;
    clamped: boolean;
  };
  /** Read-free sample inputs from an authoritative virtualizer geometry delivery, or null if cache invalid. */
  contentGeometryForSample(
    scrollEl: HTMLElement | undefined,
    height: number,
    viewportHeight: number,
  ): { target: number; scrollTop: number } | null;
  /** Publish an authoritative external bottom target (`height - viewportHeight`). */
  cacheExternalBottomTarget(height: number, viewportHeight: number): void;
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
  detectUnobservedUpwardTravel(
    scrollEl: HTMLElement,
    grid: ScrollGrid,
  ): { liveTop: number; travel: number } | null;

  /** Author an explicit absolute `scrollTop = value` placement (restores, scrollToIndex, scrollbar drag, forceStick). */
  writePlacement(
    scrollEl: HTMLElement,
    value: number,
    bottomTarget?: number,
  ): LedgerWriteResult;
  /**
   * Author an autonomous bottom-follow `scrollTop = value` write (spring ticks,
   * contentRO sync-pins, anchor redirect, reconnect catchup). Refuses without
   * mutating DOM or ledger state if main-thread `scrollTop` already shows
   * unobserved non-clamp upward travel since `knownTop`.
   */
  writeFollow(
    scrollEl: HTMLElement,
    value: number,
    bottomTarget: number | undefined,
    grid: ScrollGrid,
  ): LedgerFollowWriteResult;
  /**
   * Author a relative coordinate-frame shift via `scrollBy({ top: remaining, behavior: 'instant' })`.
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
    preTop?: number | null,
    opts?: { skipClampAdjustment?: boolean; clampMark?: ScrollShiftMark | null },
  ): LedgerWriteResult;

  /** Live DOM scrollTop resolved against any pending unacked relative shift,
   * for pre-mutation virtualizer anchoring (ResizeObserver / keyed splice). */
  liveTopForMutation(scrollEl: HTMLElement | undefined): number | null;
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
  const quantum = Number.isFinite(grid.quantum) && grid.quantum > 0 ? grid.quantum : 1;
  return Math.min(0.75, Math.max(0.5, quantum / 2 + 0.05));
}

function clampBounded(value: number, maxScroll: number): number {
  if (value <= 0) return 0;
  if (value >= maxScroll) return maxScroll;
  return value;
}

function withInstantScrollBehavior<T>(scrollEl: HTMLElement, fn: () => T): T {
  const original = scrollEl.style.scrollBehavior;
  const suppress = original !== '' && original !== 'auto';
  if (suppress) scrollEl.style.scrollBehavior = 'auto';
  try {
    return fn();
  } finally {
    if (suppress) scrollEl.style.scrollBehavior = original;
  }
}

/**
 * Single calibrated absolute `scrollTop` write primitive shared by
 * `ledger.writePlacement` / `ledger.writeFollow` (including every spring tick)
 * and `grid.ts` calibration probes so lattice calibration and runtime writes
 * cannot diverge onto different DOM scroll APIs.
 */
export function writeCalibratedScrollTop(scrollEl: HTMLElement, value: number): number {
  return withInstantScrollBehavior(scrollEl, () => {
    scrollEl.scrollTop = value;
    return scrollEl.scrollTop;
  });
}

function applyInstantScrollBy(scrollEl: HTMLElement, delta: number): void {
  if (typeof scrollEl.scrollBy === 'function') {
    scrollEl.scrollBy({ top: delta, behavior: 'instant' });
    return;
  }
  withInstantScrollBehavior(scrollEl, () => {
    scrollEl.scrollTop += delta;
  });
}

export function createScrollLedger(options: ScrollLedgerOptions = {}): ScrollLedger {
  const cacheBottomTarget = options.cacheBottomTarget === true;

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

  /**
   * Decode a raw DOM `scrollTop` against the pending FIFO `scrollBy` shifts
   * without mutating ledger state. Evaluates every commit boundary
   * `c = 0..k` (first `c` shifts committed, remaining `k - c` still pending)
   * and picks the epoch minimizing `|travel|` (breaking ties toward larger `c`).
   */
  function resolvePendingEpoch(raw: number, baseKnownTop: number): {
    committedCount: number;
    committedDelta: number;
    travel: number;
    fullyCommitted: boolean;
  } {
    const count = unackedShifts.length;
    if (count === 0) {
      return {
        committedCount: 0,
        committedDelta: 0,
        travel: raw - baseKnownTop,
        fullyCommitted: true,
      };
    }
    let bestCount = 0;
    let bestCommittedDelta = 0;
    let remaining = unackedShift;
    let bestTravel = raw - (baseKnownTop - remaining);
    let bestAbs = Math.abs(bestTravel);
    let committedSum = 0;
    for (let i = 0; i < count; i++) {
      committedSum += unackedShifts[i];
      remaining -= unackedShifts[i];
      const travel = raw - (baseKnownTop - remaining);
      const abs = Math.abs(travel);
      if (abs <= bestAbs) {
        bestAbs = abs;
        bestCount = i + 1;
        bestCommittedDelta = committedSum;
        bestTravel = travel;
      }
    }
    return {
      committedCount: bestCount,
      committedDelta: bestCommittedDelta,
      travel: bestTravel,
      fullyCommitted: bestCount === count,
    };
  }

  /**
   * Min and max total travel across every possible commit boundary `c = 0..k`
   * of `unackedShifts`. When both bounds share a strict sign (`max < -eps` or
   * `min > eps`), the movement direction is proven even if the exact magnitude
   * across epochs is ambiguous.
   */
  function pendingEpochTravelBounds(
    v: number,
    baseKnownTop: number,
    preShiftTravel: number,
  ): { min: number; max: number } {
    let remaining = unackedShift;
    let min = v - (baseKnownTop - remaining) + preShiftTravel;
    let max = min;
    for (let i = 0; i < unackedShifts.length; i++) {
      remaining -= unackedShifts[i];
      const candidate = v - (baseKnownTop - remaining) + preShiftTravel;
      if (candidate < min) min = candidate;
      if (candidate > max) max = candidate;
    }
    return { min, max };
  }

  function recordWitnessedClamp(clampDelta: number): void {
    totalClampDelta += clampDelta;
    clampSeq += 1;
  }

  let cachedScrollHeight = 0;
  let cachedClientHeight = 0;
  let cachedMetricsValid = false;
  let cachedGeometryFloored = false;
  let cachedBottomTarget = 0;
  let cachedBottomTargetValid = false;

  function readMaxScroll(scrollEl: HTMLElement): {
    scrollHeight: number;
    clientHeight: number;
    maxScroll: number;
  } {
    const scrollHeight = scrollEl.scrollHeight;
    const clientHeight = scrollEl.clientHeight;
    const maxScroll = Math.max(0, scrollHeight - clientHeight);
    cachedScrollHeight = scrollHeight;
    cachedClientHeight = clientHeight;
    cachedMetricsValid = true;
    cachedGeometryFloored = scrollHeight <= clientHeight;
    if (cacheBottomTarget) {
      cachedBottomTarget = maxScroll;
      cachedBottomTargetValid = true;
    }
    return { scrollHeight, clientHeight, maxScroll };
  }

  function targetScrollTop(scrollEl: HTMLElement | undefined, forceLayoutRead = false): number {
    if (!scrollEl) return 0;
    if (!forceLayoutRead && cacheBottomTarget && cachedBottomTargetValid) {
      return cachedBottomTarget;
    }
    return readMaxScroll(scrollEl).maxScroll;
  }

  function currentClientHeight(scrollEl: HTMLElement | undefined, forceLayoutRead = false): number {
    if (!scrollEl) return 0;
    if (!forceLayoutRead && cachedClientHeight > 0) {
      return cachedClientHeight;
    }
    const clientHeight = scrollEl.clientHeight;
    cachedClientHeight = clientHeight;
    return clientHeight;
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

  function currentTop(scrollEl: HTMLElement | undefined, forceLayoutRead = false): number {
    if (!scrollEl) return 0;
    if (!forceLayoutRead && cacheBottomTarget && knownTop !== null) {
      return knownTop;
    }
    const raw = scrollEl.scrollTop;
    const maxScroll = cachedMetricsValid
      ? Math.max(0, cachedScrollHeight - cachedClientHeight)
      : Number.POSITIVE_INFINITY;
    if (knownTop === null) {
      setKnownTop(Number.isFinite(maxScroll) ? clampBounded(raw, maxScroll) : Math.max(0, raw));
    } else if (forceLayoutRead && cachedMetricsValid && Number.isFinite(maxScroll)) {
      reconcileClamp(raw, maxScroll, true);
    }
    return boundedForDecision(raw, maxScroll);
  }

  function readBottomGeometry(scrollEl: HTMLElement | undefined): {
    target: number;
    scrollTop: number;
    distFromBottom: number;
    clamped: boolean;
  } {
    if (!scrollEl) {
      return { target: 0, scrollTop: 0, distFromBottom: 0, clamped: false };
    }
    const rawTop = scrollEl.scrollTop;
    const { maxScroll } = readMaxScroll(scrollEl);
    const { clamped } = reconcileClamp(rawTop, maxScroll, true);
    const decisionTop = boundedForDecision(rawTop, maxScroll);
    return {
      target: maxScroll,
      scrollTop: decisionTop,
      distFromBottom: maxScroll - decisionTop,
      clamped,
    };
  }

  function syncAfterWrite(
    scrollEl: HTMLElement | undefined,
    scrollTop: number,
    bottomTarget?: number,
  ): number {
    let target = bottomTarget;
    if (target === undefined) {
      target = scrollEl ? readMaxScroll(scrollEl).maxScroll : 0;
    } else if (target > 0) {
      cachedGeometryFloored = false;
    }
    setKnownTop(clampBounded(scrollTop, Math.max(target, scrollTop)));
    return target - (knownTop ?? scrollTop);
  }

  function contentGeometryForSample(
    scrollEl: HTMLElement | undefined,
    height: number,
    viewportHeight: number,
  ): { target: number; scrollTop: number } | null {
    if (!scrollEl || knownTop === null || cachedGeometryFloored) return null;
    // Match CSSOM integer rounding of `scrollHeight` and `clientHeight` so
    // WebKit's floor-on-write never turns fractional layout into a 1px bottom gap.
    const target = Math.max(0, Math.round(height) - Math.round(viewportHeight));
    return { target, scrollTop: knownTop };
  }

  function cacheExternalBottomTarget(height: number, viewportHeight: number): void {
    const target = Math.round(height) - Math.round(viewportHeight);
    if (!Number.isFinite(target)) {
      cachedBottomTargetValid = false;
      return;
    }
    cachedBottomTarget = Math.max(0, target);
    cachedBottomTargetValid = true;
    if (cachedMetricsValid && Number.isFinite(height) && Number.isFinite(viewportHeight)) {
      const padding = Math.max(0, cachedClientHeight - viewportHeight);
      cachedScrollHeight = Math.max(cachedClientHeight, height + padding);
    }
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
      const dist = cachedMetricsValid
        ? Math.max(0, cachedScrollHeight - cachedClientHeight)
        : Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
      return { kind: 'elastic', top: 0, rawTop, distFromBottom: dist };
    }

    const maxScroll = commit
      ? readMaxScroll(scrollEl).maxScroll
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
      ? resolvePendingEpoch(v, knownTop)
      : { committedCount: 0, committedDelta: 0, travel: v - knownTop, fullyCommitted: true };
    const { travel, fullyCommitted } = epoch;

    const preShiftTravel = pendingPreShiftTravel;
    // Combine any post-shift epoch travel with main-thread pre-shift reader
    // travel. Resolve `nextTop` from `epochTravel` before testing `totalTravel`
    // so opposing pre/post-shift reader deltas that cancel to zero still
    // advance `knownTop` to the viewport's real position.
    const epochTravel = Math.abs(travel) <= eps ? 0 : travel;
    const totalTravel = epochTravel + preShiftTravel;

    let ambiguousShift = !fullyCommitted;
    if (fullyCommitted) {
      if (
        hasUnacked
        && travel * prevUnackedSum < 0
        && Math.abs(travel) <= Math.abs(prevUnackedSum) + eps
      ) {
        const bounds = pendingEpochTravelBounds(v, knownTop, preShiftTravel);
        const provenDirection =
          (totalTravel < -eps && bounds.max < -eps) || (totalTravel > eps && bounds.min > eps);
        if (!provenDirection) {
          ambiguousShift = true;
        }
      }
      if (commit) clearUnackedShifts();
    } else {
      if (hasUnacked && preShiftTravel !== 0) {
        const bounds = pendingEpochTravelBounds(v, knownTop, preShiftTravel);
        if ((totalTravel < -eps && bounds.max < -eps) || (totalTravel > eps && bounds.min > eps)) {
          ambiguousShift = false;
        }
      }
      if (commit && epoch.committedCount > 0) {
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

  function detectUnobservedUpwardTravel(
    scrollEl: HTMLElement,
    grid: ScrollGrid,
  ): { liveTop: number; travel: number } | null {
    if (knownTop === null) return null;
    const raw = scrollEl.scrollTop;
    if (raw === knownTop && pendingPreShiftTravel === 0) return null;
    const obs = evaluateObservation(raw, scrollEl, grid, false);
    if (obs.kind === 'moved' && obs.delta < 0) {
      if (!obs.ambiguousShift) {
        return { liveTop: obs.top, travel: obs.delta };
      }
      if (unackedShifts.length > 0) {
        const eps = readbackEpsilon(grid);
        const maxScroll = Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
        const bounds = pendingEpochTravelBounds(
          clampBounded(raw, maxScroll),
          knownTop,
          pendingPreShiftTravel,
        );
        if (bounds.max < -eps) {
          return { liveTop: obs.top, travel: obs.delta };
        }
      }
    }
    return null;
  }

  function writePlacement(
    scrollEl: HTMLElement,
    value: number,
    bottomTarget?: number,
  ): LedgerWriteResult {
    const before = knownTop ?? scrollEl.scrollTop;
    const after = writeCalibratedScrollTop(scrollEl, value);
    // An absolute placement establishes a fresh authoritative baseline; end any
    // pending relative-shift epoch so subsequent reader travel is measured
    // directly from `after` without offset-collision false suppression.
    clearUnackedShifts();
    pendingPreShiftTravel = 0;
    subpixelShiftResidual = 0;
    syncAfterWrite(scrollEl, after, bottomTarget);
    return {
      before,
      after,
      actualDelta: after - before,
      clampedByBrowser: 0,
      sentDelta: after - before,
    };
  }

  function writeFollow(
    scrollEl: HTMLElement,
    value: number,
    bottomTarget: number | undefined,
    grid: ScrollGrid,
  ): LedgerFollowWriteResult {
    const unobserved = detectUnobservedUpwardTravel(scrollEl, grid);
    if (unobserved) {
      return { written: false, liveTop: unobserved.liveTop, travel: unobserved.travel };
    }
    const result = writePlacement(scrollEl, value, bottomTarget);
    return { written: true, ...result };
  }

  function writeShift(
    scrollEl: HTMLElement,
    delta: number,
    preTop?: number | null,
    opts?: { skipClampAdjustment?: boolean; clampMark?: ScrollShiftMark | null },
  ): LedgerWriteResult {
    if (!Number.isFinite(delta) || delta === 0) {
      const pos = knownTop ?? scrollEl.scrollTop;
      return { before: pos, after: pos, actualDelta: 0, clampedByBrowser: 0, sentDelta: 0 };
    }

    const { maxScroll } = readMaxScroll(scrollEl);
    const liveRaw = scrollEl.scrollTop;
    const before = clampBounded(liveRaw, maxScroll);
    const priorKnown = knownTop;
    const mark = opts?.clampMark ?? null;

    // For negative shifts (above-viewport shrink or head prune), subtract any
    // browser maxScroll clamp already applied for THIS shift:
    // - Marked callers (`clampMark` captured before the shrink) deduct
    //   `totalClampDelta - mark.clampDelta` (strictly scoped, zero stale leakage).
    // - `preTop` is the live pre-mutation read captured at queue time; prefer
    //   `priorKnown` over `preTop` ONLY when `knownTop` advanced strictly after
    //   the mark was captured, so stale pre-scroll `knownTop` never overwrites
    //   a fresh `preTop` and erases unobserved upward travel.
    // - If no clamp was witnessed yet, check whether the live position sits at
    //   the clamped boundary (`before >= maxScroll - LEDGER_CLAMP_TOLERANCE_PX`).
    let clampedByBrowser = 0;
    let witnessedClamp = 0;
    let staleWitnessedGap = 0;
    let usedFreshPreTop = false;
    if (delta < 0 && !opts?.skipClampAdjustment) {
      witnessedClamp = mark !== null ? totalClampDelta - mark.clampDelta : 0;
      const knownAdvancedSinceMark =
        mark !== null && nonClampKnownTopSeq > mark.knownTopSeq;
      if (witnessedClamp < 0) {
        // When an intervening `reconcileClamp` measured from stale
        // `mark.knownAtMark` (no non-clamp commit happened before the clamp,
        // even if a reader move was observed afterwards), adjust the witnessed
        // clamp by `mark.knownAtMark - preTop` rather than capping against
        // post-regrowth `maxScroll - preTop`.
        if (
          mark !== null
          && mark.knownAtMark !== null
          && lastClampPreNonClampSeq === mark.knownTopSeq
          && preTop !== undefined
          && preTop !== null
          && Math.abs(mark.knownAtMark - preTop) > ELASTIC_EDGE_TOLERANCE_PX
        ) {
          staleWitnessedGap = mark.knownAtMark - preTop;
        }
        const effectiveWitnessedClamp = Math.min(0, witnessedClamp + staleWitnessedGap);
        clampedByBrowser = Math.max(delta, effectiveWitnessedClamp);
      } else {
        let clampBase: number;
        if (preTop !== undefined && preTop !== null) {
          if (knownAdvancedSinceMark && priorKnown !== null) {
            clampBase = priorKnown;
          } else {
            clampBase = preTop;
            usedFreshPreTop = mark !== null || (priorKnown !== null && preTop < priorKnown);
          }
        } else {
          clampBase = priorKnown ?? before;
        }
        const maxPossibleClamp = Math.min(0, maxScroll - clampBase);
        if (before >= maxScroll - LEDGER_CLAMP_TOLERANCE_PX) {
          clampedByBrowser = Math.max(delta, maxPossibleClamp);
        }
      }
    }
    const remaining = delta - clampedByBrowser;
    // When no shift is already pending, any gap between `before` and
    // `expectedBefore` is real unobserved reader travel that happened before
    // this shift. When fresh `preTop` owns the pre-shrink baseline while
    // `priorKnown` was stale (with or without a browser clamp), compute
    // `expectedBefore` from `preTop` and include `preTop - priorKnown` so
    // intent and `writeFollow` still see the full upward movement.
    const unwitnessedClamp = witnessedClamp < 0 ? 0 : clampedByBrowser;
    const preTopHandled =
      usedFreshPreTop && preTop !== undefined && preTop !== null;
    const expectedBefore = preTopHandled
      ? clampBounded(preTop + unwitnessedClamp, maxScroll)
      : priorKnown !== null
        ? clampBounded(priorKnown + unwitnessedClamp, maxScroll)
        : before;
    if (priorKnown !== null) {
      if (unackedShifts.length === 0) {
        const preClampTravel = preTopHandled ? preTop - priorKnown : 0;
        const preShiftTravel = (before - expectedBefore) + preClampTravel;
        if (Math.abs(preShiftTravel) > ELASTIC_EDGE_TOLERANCE_PX) {
          pendingPreShiftTravel += preShiftTravel;
        }
      } else {
        // Resolve `before` against pending shifts: fold unambiguous movement
        // from the latest epoch into `pendingPreShiftTravel`; when ambiguous,
        // preserve the conservative guaranteed bound if every commit boundary
        // proves the same strict travel sign.
        const preClampTravel = preTopHandled ? preTop - priorKnown : 0;
        const preClampAmbiguous =
          preClampTravel * unackedShift < 0
          && Math.abs(preClampTravel) <= Math.abs(unackedShift) + ELASTIC_EDGE_TOLERANCE_PX;
        const preEpoch = resolvePendingEpoch(before, expectedBefore);
        const ambiguousOpposite =
          preEpoch.travel * unackedShift < 0
          && Math.abs(preEpoch.travel) <= Math.abs(unackedShift) + ELASTIC_EDGE_TOLERANCE_PX;
        if (preEpoch.fullyCommitted && !ambiguousOpposite && !preClampAmbiguous) {
          const combined = preEpoch.travel + preClampTravel;
          if (Math.abs(combined) > ELASTIC_EDGE_TOLERANCE_PX) {
            pendingPreShiftTravel += combined;
          }
        } else {
          const bounds = pendingEpochTravelBounds(
            before,
            expectedBefore,
            pendingPreShiftTravel + preClampTravel,
          );
          if (bounds.max < -ELASTIC_EDGE_TOLERANCE_PX) {
            pendingPreShiftTravel = bounds.max;
          } else if (bounds.min > ELASTIC_EDGE_TOLERANCE_PX) {
            pendingPreShiftTravel = bounds.min;
          } else {
            pendingPreShiftTravel = 0;
          }
        }
      }
    }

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
    applyInstantScrollBy(scrollEl, requested);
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
      sentDelta: requested,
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
    const { maxScroll } = readMaxScroll(scrollEl);
    setKnownTop(clampBounded(scrollEl.scrollTop, maxScroll));
  }

  function seedIfUnset(top: number): void {
    if (knownTop === null && Number.isFinite(top)) {
      setKnownTop(Math.max(0, top));
    }
  }

  function liveTopForMutation(scrollEl: HTMLElement | undefined): number | null {
    if (!scrollEl) return knownTop;
    const maxScroll = cachedMetricsValid
      ? Math.max(0, cachedScrollHeight - cachedClientHeight)
      : Number.POSITIVE_INFINITY;
    const raw = boundedForDecision(scrollEl.scrollTop, maxScroll);
    if (knownTop === null) return raw;
    if (unackedShifts.length === 0) return raw;
    // Reuse the exact multi-epoch prefix resolver without mutating ledger state
    // so pre-mutation anchoring and `observe()` agree on intermediate samples.
    const epoch = resolvePendingEpoch(raw, knownTop);
    return Math.max(0, knownTop + epoch.travel);
  }

  function reset(): void {
    knownTop = null;
    nonClampKnownTopSeq = 0;
    clearUnackedShifts();
    pendingPreShiftTravel = 0;
    subpixelShiftResidual = 0;
    clampSeq = 0;
    lastClampPreNonClampSeq = 0;
    totalClampDelta = 0;
    cachedScrollHeight = 0;
    cachedClientHeight = 0;
    cachedMetricsValid = false;
    cachedGeometryFloored = false;
    cachedBottomTarget = 0;
    cachedBottomTargetValid = false;
  }

  return {
    knownTop: () => knownTop,
    currentTop,
    clampSeq: () => clampSeq,
    captureShiftMark: () => ({
      clampDelta: totalClampDelta,
      knownTopSeq: nonClampKnownTopSeq,
      knownAtMark: knownTop,
    }),
    unackedShift: () => unackedShift,
    hasKnownTop: () => knownTop !== null,
    isFloored: () => cachedGeometryFloored,
    cachedMetrics: () =>
      cachedMetricsValid && knownTop !== null
        ? {
            scrollTop: knownTop,
            scrollHeight: cachedScrollHeight,
            clientHeight: cachedClientHeight,
          }
        : null,
    cachedScrollableHint: () =>
      cachedMetricsValid ? cachedScrollHeight - cachedClientHeight > 1 : null,
    currentClientHeight,
    targetScrollTop,
    readBottomGeometry,
    contentGeometryForSample,
    cacheExternalBottomTarget,
    invalidateBottomTarget: () => {
      cachedBottomTargetValid = false;
    },
    observe,
    classify,
    seedIfUnset,
    retireUnacked,
    detectUnobservedUpwardTravel,
    writePlacement,
    writeFollow,
    writeShift,
    liveTopForMutation,
    reset,
  };
}
