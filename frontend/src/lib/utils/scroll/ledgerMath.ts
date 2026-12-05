// Pure position arithmetic for the scroll ledger (ledger.ts). Every function
// here reads only its arguments and returns a value: no DOM reads or writes
// and no ledger state. ledger.ts owns the state and every DOM access, and
// passes an explicit snapshot in.

import type { ScrollShiftMark } from './types';

// Ledger-owned geometric tolerances (decoupled from resolver UX bands):
// - `LEDGER_CLAMP_TOLERANCE_PX`: proximity to the new `maxScroll` required to
//   attribute a shrink-below-`knownTop` drop to a browser clamp.
// - `ELASTIC_EDGE_TOLERANCE_PX`: slack past `[0, maxScroll]` before a raw DOM
//   read is classified as macOS elastic rubber-band overscroll.
export const LEDGER_CLAMP_TOLERANCE_PX = 1;
export const ELASTIC_EDGE_TOLERANCE_PX = 0.5;

export function clampBounded(value: number, maxScroll: number): number {
  if (value <= 0) return 0;
  if (value >= maxScroll) return maxScroll;
  return value;
}

export interface PendingEpoch {
  /** Leading pending shifts this sample shows committed. */
  committedCount: number;
  /** Sum of those committed shifts. */
  committedDelta: number;
  /** Travel of the sample from the position that commit boundary predicts. */
  travel: number;
  fullyCommitted: boolean;
}

/**
 * Decode a raw DOM `scrollTop` against the pending FIFO `scrollBy` shifts
 * (`shifts`, summing to `shiftSum`). Evaluates every commit boundary
 * `c = 0..k` (first `c` shifts committed, remaining `k - c` still pending)
 * and picks the epoch minimizing `|travel|` (breaking ties toward larger `c`).
 */
export function resolvePendingEpoch(
  raw: number,
  baseKnownTop: number,
  shifts: readonly number[],
  shiftSum: number,
): PendingEpoch {
  const count = shifts.length;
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
  let remaining = shiftSum;
  let bestTravel = raw - (baseKnownTop - remaining);
  let bestAbs = Math.abs(bestTravel);
  let committedSum = 0;
  for (let i = 0; i < count; i++) {
    committedSum += shifts[i];
    remaining -= shifts[i];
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
 * of the pending shifts. When both bounds share a strict sign (`max < -eps`
 * or `min > eps`), the movement direction is proven even if the exact
 * magnitude across epochs is ambiguous.
 */
export function pendingEpochTravelBounds(
  v: number,
  baseKnownTop: number,
  preShiftTravel: number,
  shifts: readonly number[],
  shiftSum: number,
): { min: number; max: number } {
  let remaining = shiftSum;
  let min = v - (baseKnownTop - remaining) + preShiftTravel;
  let max = min;
  for (let i = 0; i < shifts.length; i++) {
    remaining -= shifts[i];
    const candidate = v - (baseKnownTop - remaining) + preShiftTravel;
    if (candidate < min) min = candidate;
    if (candidate > max) max = candidate;
  }
  return { min, max };
}

export interface ShiftClampInput {
  /** The requested relative shift. */
  readonly delta: number;
  /** Live pre-mutation position captured when the shift was queued. */
  readonly preTop: number | null | undefined;
  /** `knownTop` before this write. */
  readonly priorKnown: number | null;
  /** Live bounded position read just before this write. */
  readonly before: number;
  readonly maxScroll: number;
  /** Shrink-clamp mark captured when the shift was queued. */
  readonly mark: ScrollShiftMark | null;
  readonly totalClampDelta: number;
  readonly nonClampKnownTopSeq: number;
  readonly lastClampPreNonClampSeq: number;
  readonly skipClampAdjustment: boolean;
}

export interface ShiftClamp {
  /** Part of a negative `delta` the browser already applied by clamping. */
  readonly clampedByBrowser: number;
  /** Clamp displacement witnessed since the mark (negative or zero). */
  readonly witnessedClamp: number;
  /** Correction when the witnessed clamp was measured from a stale
   * `mark.knownAtMark` rather than `preTop`. */
  readonly staleWitnessedGap: number;
  /** Whether `preTop`, not `priorKnown`, is the pre-shrink baseline. */
  readonly usedFreshPreTop: boolean;
  /** The clamp deduction not already recorded as a witnessed clamp. */
  readonly unwitnessedClamp: number;
  /** What remains of `delta` for the DOM write. */
  readonly remaining: number;
}

/**
 * For negative shifts (above-viewport shrink or head prune), deduct any
 * browser maxScroll clamp already applied for THIS shift:
 * - Marked callers (`clampMark` captured before the shrink) deduct
 *   `totalClampDelta - mark.clampDelta` (strictly scoped, zero stale leakage).
 * - `preTop` is the live pre-mutation read captured at queue time; prefer
 *   `priorKnown` over `preTop` ONLY when `knownTop` advanced strictly after
 *   the mark was captured, so stale pre-scroll `knownTop` never overwrites
 *   a fresh `preTop` and erases unobserved upward travel.
 * - If no clamp was witnessed yet, check whether the live position sits at
 *   the clamped boundary (`before >= maxScroll - LEDGER_CLAMP_TOLERANCE_PX`).
 */
export function resolveShiftClamp(input: ShiftClampInput): ShiftClamp {
  const { delta, preTop, priorKnown, before, maxScroll, mark } = input;
  let clampedByBrowser = 0;
  let witnessedClamp = 0;
  let staleWitnessedGap = 0;
  let usedFreshPreTop = false;
  if (delta < 0 && !input.skipClampAdjustment) {
    witnessedClamp = mark !== null ? input.totalClampDelta - mark.clampDelta : 0;
    const knownAdvancedSinceMark =
      mark !== null && input.nonClampKnownTopSeq > mark.knownTopSeq;
    if (witnessedClamp < 0) {
      // When an intervening clamp reconcile measured from stale
      // `mark.knownAtMark` (no non-clamp commit happened before the clamp,
      // even if a reader move was observed afterwards), adjust the witnessed
      // clamp by `mark.knownAtMark - preTop` rather than capping against
      // post-regrowth `maxScroll - preTop`.
      if (
        mark !== null
        && mark.knownAtMark !== null
        && input.lastClampPreNonClampSeq === mark.knownTopSeq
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
  return {
    clampedByBrowser,
    witnessedClamp,
    staleWitnessedGap,
    usedFreshPreTop,
    unwitnessedClamp: witnessedClamp < 0 ? 0 : clampedByBrowser,
    remaining: delta - clampedByBrowser,
  };
}

export interface PreShiftTravelInput {
  readonly priorKnown: number | null;
  readonly before: number;
  readonly maxScroll: number;
  readonly preTop: number | null | undefined;
  /** `ShiftClamp.usedFreshPreTop`: fresh `preTop` owns the pre-shrink
   * baseline. */
  readonly usedFreshPreTop: boolean;
  /** `ShiftClamp.unwitnessedClamp`. */
  readonly unwitnessedClamp: number;
  readonly unackedShifts: readonly number[];
  readonly unackedShift: number;
  readonly pendingPreShiftTravel: number;
}

/**
 * Fold reader travel that happened before a shift into
 * `pendingPreShiftTravel`, returning its new value. With no shift pending,
 * any gap between `before` and `expectedBefore` is real unobserved travel.
 * When fresh `preTop` owns the pre-shrink baseline while `priorKnown` was
 * stale, `preTop - priorKnown` is included so intent and `writeFollow`
 * still see the full upward movement. With shifts pending, unambiguous
 * movement from the latest epoch is folded in; when ambiguous, the
 * conservative guaranteed bound is kept if every commit boundary proves
 * the same strict travel sign.
 */
export function resolvePreShiftTravel(input: PreShiftTravelInput): number {
  const { priorKnown, before, maxScroll, preTop, unwitnessedClamp, unackedShifts, unackedShift } =
    input;
  let pendingPreShiftTravel = input.pendingPreShiftTravel;
  if (priorKnown === null) return pendingPreShiftTravel;
  // Where `before` sits if no reader travel happened since the baseline:
  // `preTop` when it owns the pre-shrink baseline, else `priorKnown`.
  const preTopBaseline =
    input.usedFreshPreTop && preTop !== undefined && preTop !== null ? preTop : null;
  const expectedBefore = clampBounded(
    (preTopBaseline ?? priorKnown) + unwitnessedClamp,
    maxScroll,
  );
  const preClampTravel = preTopBaseline !== null ? preTopBaseline - priorKnown : 0;
  if (unackedShifts.length === 0) {
    const preShiftTravel = (before - expectedBefore) + preClampTravel;
    if (Math.abs(preShiftTravel) > ELASTIC_EDGE_TOLERANCE_PX) {
      pendingPreShiftTravel += preShiftTravel;
    }
    return pendingPreShiftTravel;
  }
  const preClampAmbiguous =
    preClampTravel * unackedShift < 0
    && Math.abs(preClampTravel) <= Math.abs(unackedShift) + ELASTIC_EDGE_TOLERANCE_PX;
  const preEpoch = resolvePendingEpoch(before, expectedBefore, unackedShifts, unackedShift);
  const ambiguousOpposite =
    preEpoch.travel * unackedShift < 0
    && Math.abs(preEpoch.travel) <= Math.abs(unackedShift) + ELASTIC_EDGE_TOLERANCE_PX;
  if (preEpoch.fullyCommitted && !ambiguousOpposite && !preClampAmbiguous) {
    const combined = preEpoch.travel + preClampTravel;
    if (Math.abs(combined) > ELASTIC_EDGE_TOLERANCE_PX) {
      pendingPreShiftTravel += combined;
    }
    return pendingPreShiftTravel;
  }
  const bounds = pendingEpochTravelBounds(
    before,
    expectedBefore,
    pendingPreShiftTravel + preClampTravel,
    unackedShifts,
    unackedShift,
  );
  if (bounds.max < -ELASTIC_EDGE_TOLERANCE_PX) return bounds.max;
  if (bounds.min > ELASTIC_EDGE_TOLERANCE_PX) return bounds.min;
  return 0;
}
