import { describe, expect, it } from 'vitest';
import {
  clampBounded,
  ELASTIC_EDGE_TOLERANCE_PX,
  pendingEpochTravelBounds,
  resolvePendingEpoch,
  resolvePreShiftTravel,
  resolveShiftClamp,
  type PreShiftTravelInput,
  type ShiftClampInput,
} from './ledgerMath';

function sum(values: readonly number[]): number {
  return values.reduce((total, value) => total + value, 0);
}

function clampInput(overrides: Partial<ShiftClampInput>): ShiftClampInput {
  return {
    delta: -100,
    preTop: null,
    priorKnown: 1000,
    before: 1000,
    maxScroll: 2000,
    mark: null,
    totalClampDelta: 0,
    nonClampKnownTopSeq: 0,
    lastClampPreNonClampSeq: 0,
    skipClampAdjustment: false,
    ...overrides,
  };
}

function travelInput(overrides: Partial<PreShiftTravelInput>): PreShiftTravelInput {
  return {
    priorKnown: 1000,
    before: 1000,
    maxScroll: 2000,
    preTop: null,
    usedFreshPreTop: false,
    unwitnessedClamp: 0,
    unackedShifts: [],
    unackedShift: 0,
    pendingPreShiftTravel: 0,
    ...overrides,
  };
}

describe('clampBounded', () => {
  it('bounds to [0, maxScroll]', () => {
    expect(clampBounded(-5, 100)).toBe(0);
    expect(clampBounded(50, 100)).toBe(50);
    expect(clampBounded(150, 100)).toBe(100);
  });
});

describe('resolvePendingEpoch', () => {
  it('reports plain travel with no pending shifts', () => {
    expect(resolvePendingEpoch(130, 100, [], 0)).toEqual({
      committedCount: 0,
      committedDelta: 0,
      travel: 30,
      fullyCommitted: true,
    });
  });

  it('picks the commit boundary nearest the sample', () => {
    // knownTop already includes both shifts: 1000 = 900 + 40 + 60.
    const shifts = [40, 60];
    expect(resolvePendingEpoch(900, 1000, shifts, sum(shifts))).toMatchObject({
      committedCount: 0,
      travel: 0,
      fullyCommitted: false,
    });
    expect(resolvePendingEpoch(940, 1000, shifts, sum(shifts))).toEqual({
      committedCount: 1,
      committedDelta: 40,
      travel: 0,
      fullyCommitted: false,
    });
    expect(resolvePendingEpoch(1003, 1000, shifts, sum(shifts))).toEqual({
      committedCount: 2,
      committedDelta: 100,
      travel: 3,
      fullyCommitted: true,
    });
  });

  it('breaks ties toward the later boundary', () => {
    // Opposing shifts summing to zero: boundaries 0 and 2 both predict 1000.
    const shifts = [50, -50];
    expect(resolvePendingEpoch(1000, 1000, shifts, sum(shifts))).toMatchObject({
      committedCount: 2,
      fullyCommitted: true,
    });
  });
});

describe('pendingEpochTravelBounds', () => {
  it('spans travel across every commit boundary plus pre-shift travel', () => {
    const shifts = [40, 60];
    expect(pendingEpochTravelBounds(950, 1000, -5, shifts, sum(shifts))).toEqual({
      min: -55,
      max: 45,
    });
  });
});

describe('resolveShiftClamp', () => {
  it('passes positive shifts and opted-out shifts through untouched', () => {
    for (const input of [
      clampInput({ delta: 80, before: 2000 }),
      clampInput({ before: 2000, skipClampAdjustment: true }),
    ]) {
      const result = resolveShiftClamp(input);
      expect(result.clampedByBrowser).toBe(0);
      expect(result.remaining).toBe(input.delta);
    }
  });

  it('deducts only clamps witnessed after the mark', () => {
    const mark = { clampDelta: -30, knownTopSeq: 4, knownAtMark: 1000 };
    const result = resolveShiftClamp(
      clampInput({ mark, totalClampDelta: -70, preTop: 1000, lastClampPreNonClampSeq: 3 }),
    );
    expect(result.witnessedClamp).toBe(-40);
    expect(result.clampedByBrowser).toBe(-40);
    expect(result.unwitnessedClamp).toBe(0);
    expect(result.remaining).toBe(-60);
  });

  it('corrects a witnessed clamp measured from a stale mark position', () => {
    const mark = { clampDelta: 0, knownTopSeq: 4, knownAtMark: 1000 };
    const result = resolveShiftClamp(
      clampInput({ mark, totalClampDelta: -50, preTop: 980, lastClampPreNonClampSeq: 4 }),
    );
    expect(result.staleWitnessedGap).toBe(20);
    expect(result.clampedByBrowser).toBe(-30);
  });

  it('infers an unwitnessed clamp at the new bottom from the fresh preTop', () => {
    const mark = { clampDelta: 0, knownTopSeq: 4, knownAtMark: 1000 };
    const result = resolveShiftClamp(
      clampInput({ mark, maxScroll: 960, before: 960, preTop: 1000, nonClampKnownTopSeq: 4 }),
    );
    expect(result.usedFreshPreTop).toBe(true);
    expect(result.clampedByBrowser).toBe(-40);
    expect(result.unwitnessedClamp).toBe(-40);
    expect(result.remaining).toBe(-60);
  });

  it('measures from priorKnown when knownTop advanced after the mark', () => {
    const mark = { clampDelta: 0, knownTopSeq: 4, knownAtMark: 900 };
    const result = resolveShiftClamp(
      clampInput({
        mark,
        priorKnown: 990,
        maxScroll: 960,
        before: 960,
        preTop: 900,
        nonClampKnownTopSeq: 5,
      }),
    );
    expect(result.usedFreshPreTop).toBe(false);
    expect(result.clampedByBrowser).toBe(-30);
  });

  it('infers no clamp away from the bottom', () => {
    const result = resolveShiftClamp(clampInput({ preTop: 1000 }));
    expect(result.clampedByBrowser).toBe(0);
  });
});

describe('resolvePreShiftTravel', () => {
  it('leaves travel unchanged without a known position', () => {
    expect(
      resolvePreShiftTravel(travelInput({ priorKnown: null, before: 500, pendingPreShiftTravel: 7 })),
    ).toBe(7);
  });

  it('accumulates unobserved travel beyond the elastic tolerance with no shift pending', () => {
    expect(resolvePreShiftTravel(travelInput({ before: 970, pendingPreShiftTravel: -5 }))).toBe(-35);
    expect(
      resolvePreShiftTravel(travelInput({ before: 1000 + ELASTIC_EDGE_TOLERANCE_PX })),
    ).toBe(0);
  });

  it('includes preTop - priorKnown when preTop owns the baseline', () => {
    expect(
      resolvePreShiftTravel(
        travelInput({ preTop: 980, usedFreshPreTop: true, before: 980 }),
      ),
    ).toBe(-20);
    // A null preTop cannot own the baseline, whatever the clamp reported.
    expect(
      resolvePreShiftTravel(travelInput({ preTop: null, usedFreshPreTop: true, before: 980 })),
    ).toBe(-20);
  });

  it('measures from the baseline moved by the unwitnessed clamp and bounded by maxScroll', () => {
    expect(resolvePreShiftTravel(travelInput({ unwitnessedClamp: -40, before: 960 }))).toBe(0);
    expect(resolvePreShiftTravel(travelInput({ maxScroll: 900, before: 900 }))).toBe(0);
    expect(
      resolvePreShiftTravel(
        travelInput({ preTop: 980, usedFreshPreTop: true, unwitnessedClamp: -30, before: 950 }),
      ),
    ).toBe(-20);
  });

  it('folds unambiguous travel past pending shifts', () => {
    const shifts = [40];
    expect(
      resolvePreShiftTravel(
        travelInput({ before: 1050, unackedShifts: shifts, unackedShift: sum(shifts) }),
      ),
    ).toBe(50);
  });

  it('keeps only a proven bound when the epoch is ambiguous', () => {
    const shifts = [40];
    // 990 is -10 past the committed boundary and +30 past the pending one.
    expect(
      resolvePreShiftTravel(
        travelInput({ before: 990, unackedShifts: shifts, unackedShift: sum(shifts) }),
      ),
    ).toBe(0);
    expect(
      resolvePreShiftTravel(
        travelInput({ before: 950, unackedShifts: shifts, unackedShift: sum(shifts) }),
      ),
    ).toBe(-10);
  });
});
