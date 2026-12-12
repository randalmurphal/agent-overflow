// The programmatic-write chokepoint and its satellites, backed by the single
// position ledger (`ledger.ts`): every scroll write (absolute placement,
// spring follow tick, relative coordinate shift, overlay scrollbar move)
// flows through one site so `knownTop`, `unackedShift`, `clampSeq`, arrival
// readback, and trace attribution stay consistent by construction.

import { isUiRenderTraceEnabled } from '../uiRenderTrace';
import type { LedgerWriteResult, ScrollLedger } from './ledger';
import type { ScrollGrid } from './grid';
import type { SampledPosition } from './position';
import { ARRIVAL_DISTANCE_PX } from './resolver';
import type { ArrivalReadback, SpringChaseDeps } from './springTypes';
import { trace } from './trace';
import type {
  ArrivalCaller, ClaimCaller, FollowBlock, FollowWriteCaller, PinCaller, ScrollShiftMark,
  ScrollWriteCaller, ScrollWriteKind, ScrollWriteOutcome, ShiftWriteCaller,
} from './types';

// Spring-tick writes fire at display rate during a chase — sample 1 in 12
// (~5Hz at 60Hz) plus the first tick of each chase via `forceNextSpringTickTrace`.
const SPRING_TICK_TRACE_SAMPLE = 12;

export type ChokepointWriteKind = ScrollWriteKind;

export interface WriteChokepointDeps {
  getScrollEl(): HTMLElement | undefined;
  ledger: ScrollLedger;
  /** ≤1px arrival tolerance over the live/cached scrollTop. */
  scrollTopIsAtTarget(target: number): boolean;
  /** Update the controller's reactive `isNearBottomState` from distance-to-bottom. */
  setIsNearBottomFromDistance(dist: number): void;
  /** Notify intent + virtualizer after any authored write. */
  noteProgrammaticWrite(top: number, kind: ChokepointWriteKind, actualDelta: number): void;
  followBlock(): FollowBlock | null;
  traceState(): {
    isAtBottomState: boolean;
    escapedFromLockState: boolean;
    pauseDepth: number;
    isNearBottomState: boolean;
  };
}

export interface WriteChokepoint {
  /** Custom bottom callbacks also yield to pending reader movement. */
  followBlocked(caller: PinCaller): boolean;
  writeFrame: SpringChaseDeps['writeFrame'];
  pinBottom(caller: PinCaller, target: number): ScrollWriteOutcome;
  claimPosition(caller: ClaimCaller, top: number, bottomTarget?: number): void;
  writeVirtualTarget(top: number): void;
  /** Relative coordinate-frame shift via `scrollBy({ top: remaining, behavior: 'instant' })`. */
  writeShift(
    caller: ShiftWriteCaller,
    delta: number,
    preTop?: number | null,
    opts?: { skipClampAdjustment?: boolean; clampMark?: ScrollShiftMark | null },
  ): { top: number; actualDelta: number; clampedByBrowser: number } | undefined;
  /** Monotonic clamp counter from the position ledger. */
  clampSeq(): number;
  arrivalReadback: ArrivalReadback;
  /** Chase boundaries force the next tick write to record (spring dep). */
  forceNextSpringTickTrace(): void;
}

export function createWriteChokepoint(deps: WriteChokepointDeps): WriteChokepoint {
  const { ledger } = deps;

  function readScrollTop(scrollEl: HTMLElement): number {
    return ledger.currentTop(scrollEl, false);
  }

  // ===== Arrival-readback acceptance =====
  let arrivalReadbackAcceptedTarget: number | null = null;

  function withinTolerance(a: number, b: number, tolerancePx = ARRIVAL_DISTANCE_PX): boolean {
    return Math.abs(a - b) <= tolerancePx;
  }

  function isAtTarget(target: number, currentTop?: number, tolerancePx?: number): boolean {
    if (currentTop !== undefined || tolerancePx !== undefined) {
      const scrollEl = deps.getScrollEl();
      if (!scrollEl) return true;
      const pos = currentTop ?? readScrollTop(scrollEl);
      return withinTolerance(pos, target, tolerancePx ?? ARRIVAL_DISTANCE_PX);
    }
    return deps.scrollTopIsAtTarget(target);
  }

  const arrivalReadback: ArrivalReadback = {
    matches(target: number, currentTop?: number, tolerancePx?: number): boolean {
      return (
        arrivalReadbackAcceptedTarget !== null
        && withinTolerance(arrivalReadbackAcceptedTarget, target, tolerancePx)
        && isAtTarget(target, currentTop, tolerancePx)
      );
    },
    record(target: number, currentTop?: number, tolerancePx?: number): void {
      const scrollEl = deps.getScrollEl();
      if (scrollEl) {
        const pos = currentTop ?? readScrollTop(scrollEl);
        if (pos !== target && isAtTarget(target, pos, tolerancePx)) {
          arrivalReadbackAcceptedTarget = target;
          return;
        }
      }
      arrivalReadbackAcceptedTarget = null;
    },
    shouldWriteExact(target: number, currentTop?: number, tolerancePx?: number): boolean {
      const scrollEl = deps.getScrollEl();
      if (!scrollEl) return false;
      const pos = currentTop ?? readScrollTop(scrollEl);
      if (pos === target) return false;
      if (!isAtTarget(target, pos, tolerancePx)) return true;
      return !arrivalReadback.matches(target, pos, tolerancePx);
    },
    writeExact(caller: ArrivalCaller, target: number, tolerancePx?: number): ScrollWriteOutcome {
      const outcome = follow(caller, 'follow', target);
      if (outcome.status === 'applied') {
        arrivalReadback.record(target, outcome.top, tolerancePx);
      }
      return outcome;
    },
    clear(): void {
      arrivalReadbackAcceptedTarget = null;
    },
    invalidateStale(target: number, tolerancePx?: number): void {
      if (
        arrivalReadbackAcceptedTarget !== null
        && !withinTolerance(arrivalReadbackAcceptedTarget, target, tolerancePx)
      ) {
        arrivalReadbackAcceptedTarget = null;
      }
    },
  };

  // ===== Spring-tick trace sampling =====
  let springTickSinceLastTrace = SPRING_TICK_TRACE_SAMPLE - 1;
  function forceNextSpringTickTrace(): void {
    springTickSinceLastTrace = SPRING_TICK_TRACE_SAMPLE - 1;
  }

  function shouldTraceWrite(caller: ScrollWriteCaller): boolean {
    let recordTrace = true;
    if (caller === 'spring.tick') {
      if (springTickSinceLastTrace < SPRING_TICK_TRACE_SAMPLE - 1) {
        springTickSinceLastTrace += 1;
        recordTrace = false;
      } else {
        springTickSinceLastTrace = 0;
      }
    }
    return recordTrace && isUiRenderTraceEnabled();
  }

  function traceFollowYield(caller: FollowWriteCaller, requested: number | null, liveTop: number, travel: number): void {
    if (!isUiRenderTraceEnabled()) return;
    trace('scroll.follow.yield', () => ({
      caller,
      requested: requested === null ? null : Math.round(requested),
      liveTop: Math.round(liveTop),
      travel: Math.round(travel),
      ...deps.traceState(),
    }));
  }

  function followBlocked(caller: PinCaller): boolean {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return false;
    if (deps.followBlock()) return true;
    const unobserved = ledger.detectUnobservedUpwardTravel(scrollEl);
    if (!unobserved) return false;
    traceFollowYield(caller, null, unobserved.liveTop, unobserved.travel);
    return true;
  }

  function traceBefore(el: HTMLElement, caller: ScrollWriteCaller) {
    if (!shouldTraceWrite(caller)) return;
    const beforeTop = el.scrollTop;
    const scrollHeight = el.scrollHeight;
    const clientHeight = el.clientHeight;
    return { caller, beforeTop, scrollHeight, clientHeight };
  }

  function publish(
    el: HTMLElement, kind: ScrollWriteKind, result: LedgerWriteResult,
    bottomTarget: number | undefined, requested: number, before: ReturnType<typeof traceBefore>,
  ): void {
    const target = bottomTarget ?? ledger.targetScrollTop(el, false);
    deps.setIsNearBottomFromDistance(target - result.after);
    deps.noteProgrammaticWrite(result.after, kind, result.actualDelta);
    if (before) {
      trace('scroll.write', () => ({
        caller: before.caller,
        requested: Math.round(requested),
        beforeTop: Math.round(before.beforeTop),
        afterTop: Math.round(el.scrollTop),
        scrollHeight: Math.round(before.scrollHeight),
        clientHeight: Math.round(before.clientHeight),
        maxTarget: Math.round(Math.max(0, before.scrollHeight - before.clientHeight)),
        taggedTop: result.after,
        quantizationError: Math.round((requested - result.after) * 100) / 100,
        ...deps.traceState(),
      }));
    }
  }

  function follow(
    caller: FollowWriteCaller, kind: 'follow' | 'place', target: number,
    position?: SampledPosition, grid?: ScrollGrid,
  ): ScrollWriteOutcome {
    const el = deps.getScrollEl();
    if (!el) return { status: 'declined', reason: 'detached' };
    const reason = deps.followBlock();
    if (reason) return { status: 'declined', reason };

    const before = traceBefore(el, caller);
    const result = position === undefined
      ? ledger.pinBottom(el, target)
      : ledger.writeFrame(el, position, target, grid!);
    if (!result.written) {
      traceFollowYield(caller, position ?? target, result.liveTop, result.travel);
      return { status: 'declined', reason: 'pending-travel' };
    }
    publish(el, kind, result, target, position ?? target, before);
    return { status: 'applied', kind, top: result.after, actualDelta: result.actualDelta };
  }

  function claimPosition(caller: ClaimCaller, top: number, bottomTarget?: number): void {
    const el = deps.getScrollEl();
    if (!el) return;
    const before = traceBefore(el, caller);
    const result = ledger.claimPosition(el, top, bottomTarget);
    publish(el, caller === 'overlayScrollbar' ? 'reader' : 'place', result, bottomTarget, top, before);
  }

  function writeVirtualTarget(top: number): void {
    const el = deps.getScrollEl();
    if (!el) return;
    const before = traceBefore(el, 'virtualizer.scrollTarget');
    publish(el, 'place', ledger.writeVirtualTarget(el, top), undefined, top, before);
  }

  function writeShift(
    caller: ShiftWriteCaller,
    delta: number,
    preTop?: number | null,
    opts?: { skipClampAdjustment?: boolean; clampMark?: ScrollShiftMark | null },
  ): { top: number; actualDelta: number; clampedByBrowser: number } | undefined {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return undefined;

    const before = traceBefore(scrollEl, caller);
    const result = ledger.writeShift(scrollEl, delta, preTop, opts);
    const maxTarget = ledger.targetScrollTop(scrollEl, false);
    deps.setIsNearBottomFromDistance(maxTarget - result.after);
    deps.noteProgrammaticWrite(result.after, 'shift', result.actualDelta);

    if (before) {
      trace('scroll.write', () => ({
        caller,
        requested: Math.round(before.beforeTop + delta),
        shiftDelta: Math.round(delta),
        clampedByBrowser: Math.round(result.clampedByBrowser),
        sentDelta: Math.round(result.sentDelta),
        beforeTop: Math.round(before.beforeTop),
        afterTop: Math.round(scrollEl.scrollTop),
        scrollHeight: Math.round(before.scrollHeight),
        clientHeight: Math.round(before.clientHeight),
        maxTarget: Math.round(Math.max(0, before.scrollHeight - before.clientHeight)),
        taggedTop: result.after,
        quantizationError: Math.round((result.sentDelta - (result.after - result.before)) * 100) / 100,
        ...deps.traceState(),
      }));
    }
    return {
      top: result.after,
      actualDelta: result.actualDelta,
      clampedByBrowser: result.clampedByBrowser,
    };
  }

  return {
    followBlocked,
    writeFrame: (caller, position, target, grid) => follow(caller, 'follow', target, position, grid),
    pinBottom: (caller, target) => follow(caller, 'place', target),
    claimPosition,
    writeVirtualTarget,
    writeShift,
    clampSeq: () => ledger.clampSeq(),
    arrivalReadback,
    forceNextSpringTickTrace,
  };
}
