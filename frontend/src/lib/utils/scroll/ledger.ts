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
import type { ScrollMetrics } from './overlayScrollbar';
import { ARRIVAL_DISTANCE_PX } from './resolver';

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
  /** Monotonic cumulative shrink-clamp mark for scoping negative `writeShift` calls. */
  captureShiftMark(): number;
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
  /** Update cached scrollHeight/clientHeight/knownTop after an authored write readback. */
  syncAfterWrite(scrollEl: HTMLElement | undefined, scrollTop: number, bottomTarget?: number): number;

  /** Classify a raw DOM `scrollTop` observation (e.g. inside a `scroll` or pre-write check). */
  observe(rawTop: number, scrollEl: HTMLElement, grid: ScrollGrid): LedgerObservation;
  /** Seed `knownTop` from a post-layout read when unset (never overwrites an existing position). */
  seedIfUnset(top: number): void;
  /** Retire any outstanding `unackedShift` at reader quiescence without emitting movement. */
  retireUnacked(scrollEl: HTMLElement | undefined): void;

  /** Author an absolute `scrollTop = value` placement (restores, scrollToIndex, scrollbar drag, forceStick). */
  writeAbsolute(
    scrollEl: HTMLElement,
    value: number,
    bottomTarget?: number,
  ): LedgerWriteResult;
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
    opts?: { skipClampAdjustment?: boolean; clampMark?: number | null },
  ): LedgerWriteResult;
  /**
   * Author an incremental relative step via `scrollBy({ top: delta, behavior: 'instant' })`
   * (used for incremental spring follow steps so a stalled frame preserves simultaneous
   * trackpad momentum on WebKit).
   */
  writeRelativeStep(
    scrollEl: HTMLElement,
    delta: number,
    bottomTarget?: number,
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
  let unackedShift = 0;
  // Individual pending `scrollBy` deltas in FIFO order so partial multi-shift
  // commits acknowledge their committed prefix without rewinding `knownTop` or
  // clearing the still-pending tail. Reused in place and capped to O(1) size.
  const unackedShifts: number[] = [];
  const MAX_UNACKED_SHIFTS = 16;
  let subpixelShiftResidual = 0;
  let clampSeq = 0;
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

  function currentTop(scrollEl: HTMLElement | undefined, forceLayoutRead = false): number {
    if (!scrollEl) return 0;
    if (!forceLayoutRead && cacheBottomTarget && knownTop !== null) {
      return knownTop;
    }
    const raw = scrollEl.scrollTop;
    const maxScroll = cachedMetricsValid
      ? Math.max(0, cachedScrollHeight - cachedClientHeight)
      : Number.POSITIVE_INFINITY;
    const bounded = Number.isFinite(maxScroll) ? clampBounded(raw, maxScroll) : Math.max(0, raw);
    if (knownTop === null) {
      knownTop = bounded;
    } else if (forceLayoutRead && cachedMetricsValid && Number.isFinite(maxScroll)) {
      const atNewMax = Math.abs(bounded - maxScroll) <= ARRIVAL_DISTANCE_PX;
      const wasAboveNewMax = knownTop > maxScroll + ARRIVAL_DISTANCE_PX;
      if (atNewMax && wasAboveNewMax && raw >= 0 && raw <= maxScroll + 0.5) {
        recordWitnessedClamp(bounded - knownTop);
        knownTop = bounded;
        clearUnackedShifts();
      }
    }
    return raw;
  }

  function witnessClampFromRead(rawTop: number, maxScroll: number): {
    bounded: number;
    clamped: boolean;
  } {
    // Raw values outside [0, maxScroll] are macOS elastic rubber-band overscroll
    // (or un-clamped DOM overshoot before a write); keep `knownTop` in bounded
    // content coordinates so elastic return can never satisfy
    // `knownTop > maxScroll + ARRIVAL_DISTANCE_PX`.
    const bounded = clampBounded(rawTop, maxScroll);
    if (rawTop < 0 || rawTop > maxScroll + 0.5) {
      return { bounded, clamped: false };
    }
    if (knownTop === null) {
      knownTop = bounded;
      return { bounded, clamped: false };
    }
    const atNewMax = Math.abs(bounded - maxScroll) <= ARRIVAL_DISTANCE_PX;
    const wasAboveNewMax = knownTop > maxScroll + ARRIVAL_DISTANCE_PX;
    if (atNewMax && wasAboveNewMax) {
      recordWitnessedClamp(bounded - knownTop);
      knownTop = bounded;
      clearUnackedShifts();
      return { bounded, clamped: true };
    }
    // Do not overwrite `knownTop` on an ordinary non-clamp read so a pending
    // `scroll` event from an in-flight user scroll is never laundered.
    return { bounded, clamped: false };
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
    const { clamped } = witnessClampFromRead(rawTop, maxScroll);
    return {
      target: maxScroll,
      scrollTop: rawTop,
      distFromBottom: maxScroll - rawTop,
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
    knownTop = clampBounded(scrollTop, Math.max(target, scrollTop));
    return target - knownTop;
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

  function observe(rawTop: number, scrollEl: HTMLElement, grid: ScrollGrid): LedgerObservation {
    const eps = readbackEpsilon(grid);

    // Hot path: exact match against `knownTop` classifies as authored with zero
    // DOM layout reads (critical for 60–165Hz spring frames). When multiple
    // shifts have opposing signs (e.g. -120 then +120), an earlier epoch can
    // share `knownTop`, so retire only up to the earliest matching epoch.
    if (knownTop !== null && rawTop >= 0 && rawTop === knownTop) {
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
      return { kind: 'authored', top: knownTop, delta: 0 };
    }

    // Top elastic rubber-band (rawTop < 0): never reader content travel or a shrink clamp.
    if (rawTop < 0) {
      const dist = cachedMetricsValid
        ? Math.max(0, cachedScrollHeight - cachedClientHeight)
        : Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
      return { kind: 'elastic', top: 0, rawTop, distFromBottom: dist };
    }

    const { maxScroll } = readMaxScroll(scrollEl);

    // Bottom elastic rubber-band (rawTop > maxScroll): macOS WKWebView emits
    // scrollTop past maxScroll even under `overscroll-behavior-y: contain`.
    if (rawTop > maxScroll + 0.5) {
      return { kind: 'elastic', top: maxScroll, rawTop, distFromBottom: 0 };
    }

    const v = clampBounded(rawTop, maxScroll);
    if (knownTop === null) {
      knownTop = v;
      return { kind: 'authored', top: v, delta: 0, distFromBottom: maxScroll - v, initialized: true };
    }

    // True browser shrink clamp: `knownTop` is always kept in [0, maxScroll_prev],
    // so `knownTop > maxScroll + 1` proves the live DOM range shrank beneath it.
    // Reconcile this before pending-shift decoding so a shrink clamp arriving
    // while a relative step is unacknowledged never erases `clampSeq` or `totalClampDelta`.
    const atNewMax = Math.abs(v - maxScroll) <= ARRIVAL_DISTANCE_PX;
    const wasAboveNewMax = knownTop > maxScroll + ARRIVAL_DISTANCE_PX;
    if (atNewMax && wasAboveNewMax) {
      const from = knownTop;
      recordWitnessedClamp(v - from);
      knownTop = v;
      clearUnackedShifts();
      return { kind: 'clamp', from, top: v, delta: v - from, distFromBottom: maxScroll - v };
    }

    // Multi-epoch commit resolver across all pending FIFO `scrollBy` prefixes:
    // enters whenever any pending write exists (even when opposing signs sum to 0)
    // and handles pre-commit, partial prefix (with or without coalesced motion),
    // and full post-commit samples consistently.
    const hasUnacked = unackedShifts.length > 0;
    const prevUnackedSum = unackedShift;
    const epoch = hasUnacked
      ? resolvePendingEpoch(v, knownTop)
      : { committedCount: 0, committedDelta: 0, travel: v - knownTop, fullyCommitted: true };
    const { travel, fullyCommitted } = epoch;

    let ambiguousShift = !fullyCommitted;
    if (fullyCommitted) {
      if (
        hasUnacked
        && travel * prevUnackedSum < 0
        && Math.abs(travel) <= Math.abs(prevUnackedSum) + eps
      ) {
        ambiguousShift = true;
      }
      clearUnackedShifts();
    } else if (epoch.committedCount > 0) {
      unackedShifts.splice(0, epoch.committedCount);
      unackedShift -= epoch.committedDelta;
    }

    if (Math.abs(travel) <= eps) {
      // Only snap `knownTop = v` when all pending shifts are committed; a
      // zero-travel pre-commit or intermediate prefix sample sits in an earlier
      // coordinate frame and must keep the committed `knownTop`.
      if (travel === 0 && fullyCommitted) knownTop = v;
      return { kind: 'authored', top: knownTop, delta: 0, distFromBottom: maxScroll - knownTop };
    }

    const from = knownTop;
    knownTop = clampBounded(knownTop + travel, maxScroll);
    return {
      kind: 'moved',
      from,
      top: knownTop,
      delta: travel,
      distFromBottom: maxScroll - knownTop,
      ambiguousShift,
    };
  }

  function writeAbsolute(
    scrollEl: HTMLElement,
    value: number,
    bottomTarget?: number,
  ): LedgerWriteResult {
    const before = knownTop ?? scrollEl.scrollTop;
    let after = before;
    withInstantScrollBehavior(scrollEl, () => {
      scrollEl.scrollTop = value;
      after = scrollEl.scrollTop;
    });
    clearUnackedShifts();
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

  function writeShift(
    scrollEl: HTMLElement,
    delta: number,
    preTop?: number | null,
    opts?: { skipClampAdjustment?: boolean; clampMark?: number | null },
  ): LedgerWriteResult {
    if (!Number.isFinite(delta) || delta === 0) {
      const pos = knownTop ?? scrollEl.scrollTop;
      return { before: pos, after: pos, actualDelta: 0, clampedByBrowser: 0, sentDelta: 0 };
    }

    const { maxScroll } = readMaxScroll(scrollEl);
    const liveRaw = scrollEl.scrollTop;
    const before = clampBounded(liveRaw, maxScroll);

    // For negative shifts (above-viewport shrink or head prune), subtract any
    // browser maxScroll clamp already applied for THIS shift:
    // - Marked callers (`clampMark` captured before the shrink) deduct
    //   `totalClampDelta - clampMark` (strictly scoped, zero stale leakage).
    // - If no clamp was witnessed yet, check whether the live position sits at
    //   the clamped boundary (`before >= maxScroll - ARRIVAL_DISTANCE_PX`).
    let clampedByBrowser = 0;
    if (delta < 0 && !opts?.skipClampAdjustment) {
      const clampBase =
        preTop !== undefined && preTop !== null
          ? (knownTop !== null && knownTop > maxScroll + ARRIVAL_DISTANCE_PX ? knownTop : preTop)
          : (knownTop ?? before);
      const maxPossibleClamp = Math.min(0, maxScroll - clampBase);
      const witnessedClamp =
        opts?.clampMark !== undefined && opts.clampMark !== null
          ? totalClampDelta - opts.clampMark
          : 0;
      if (witnessedClamp < 0) {
        clampedByBrowser = Math.max(delta, Math.max(witnessedClamp, maxPossibleClamp));
      } else if (before >= maxScroll - ARRIVAL_DISTANCE_PX) {
        clampedByBrowser = Math.max(delta, maxPossibleClamp);
      }
    }
    const remaining = delta - clampedByBrowser;

    if (Math.abs(remaining) <= 1e-6) {
      knownTop = before;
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
      (requested < 0 && after <= 0.5) || (requested > 0 && after >= maxScroll - 0.5);
    subpixelShiftResidual = hitEdge ? 0 : requested - appliedDom;
    if (Math.abs(subpixelShiftResidual) < 1e-4) subpixelShiftResidual = 0;

    knownTop = after;
    if (Math.abs(appliedDom) > 1e-4) {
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

  function writeRelativeStep(
    scrollEl: HTMLElement,
    delta: number,
    bottomTarget?: number,
  ): LedgerWriteResult {
    const before = knownTop ?? scrollEl.scrollTop;
    if (!Number.isFinite(delta) || delta === 0) {
      return { before, after: before, actualDelta: 0, clampedByBrowser: 0, sentDelta: 0 };
    }
    applyInstantScrollBy(scrollEl, delta);
    const after = scrollEl.scrollTop;
    const appliedDom = after - before;
    syncAfterWrite(scrollEl, after, bottomTarget);
    if (Math.abs(appliedDom) > 1e-4) {
      pushUnackedShift(appliedDom);
    }
    return {
      before,
      after,
      actualDelta: appliedDom,
      clampedByBrowser: 0,
      sentDelta: delta,
    };
  }

  function retireUnacked(scrollEl: HTMLElement | undefined): void {
    if (Math.abs(unackedShift) <= 1e-6 && unackedShifts.length === 0) {
      clearUnackedShifts();
      return;
    }
    clearUnackedShifts();
    if (!scrollEl) return;
    const { maxScroll } = readMaxScroll(scrollEl);
    knownTop = clampBounded(scrollEl.scrollTop, maxScroll);
  }

  function seedIfUnset(top: number): void {
    if (knownTop === null && Number.isFinite(top)) {
      knownTop = Math.max(0, top);
    }
  }

  function liveTopForMutation(scrollEl: HTMLElement | undefined): number | null {
    if (!scrollEl) return knownTop;
    const raw = scrollEl.scrollTop;
    if (knownTop === null) return raw;
    if (unackedShifts.length === 0) return raw;
    // Reuse the exact multi-epoch prefix resolver without mutating ledger state
    // so pre-mutation anchoring and `observe()` agree on intermediate samples.
    const epoch = resolvePendingEpoch(raw, knownTop);
    return Math.max(0, knownTop + epoch.travel);
  }

  function reset(): void {
    knownTop = null;
    clearUnackedShifts();
    subpixelShiftResidual = 0;
    clampSeq = 0;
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
    captureShiftMark: () => totalClampDelta,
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
    syncAfterWrite,
    observe,
    seedIfUnset,
    retireUnacked,
    writeAbsolute,
    writeShift,
    writeRelativeStep,
    liveTopForMutation,
    reset,
  };
}
