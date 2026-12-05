// The programmatic-write chokepoint and its satellites, backed by the single
// position ledger (`ledger.ts`): every scroll write (absolute placement,
// spring follow tick, relative coordinate shift, overlay scrollbar move)
// flows through one site so `knownTop`, `unackedShift`, `clampSeq`, arrival
// readback, and trace attribution stay consistent by construction.

import { isUiRenderTraceEnabled } from '../uiRenderTrace';
import type { ScrollLedger } from './ledger';
import { ARRIVAL_DISTANCE_PX } from './resolver';
import type { ArrivalReadback } from './springTypes';
import { trace } from './trace';
import {
  SCROLL_WRITE_CALLER_META,
  type ScrollWriteCaller,
  type ScrollWriteKind,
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
  /** Controller flag snapshot for the write trace record and C3 dev assertion. */
  traceState(): {
    isAtBottomState: boolean;
    escapedFromLockState: boolean;
    pauseDepth: number;
    isNearBottomState: boolean;
  };
}

export interface WriteChokepoint {
  /** Absolute `scrollTop = value` write (placements, pins, forceStick, scrollToIndex). */
  writeScrollTop(
    caller: ScrollWriteCaller,
    value: number,
    bottomTarget?: number,
    kind?: ChokepointWriteKind,
  ): number | undefined;
  /** Relative coordinate-frame shift via `scrollBy({ top: remaining, behavior: 'instant' })`. */
  writeShift(
    caller: ScrollWriteCaller,
    delta: number,
    preTop?: number | null,
    opts?: { skipClampAdjustment?: boolean; clampMark?: number | null },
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
    writeExact(caller: ScrollWriteCaller, target: number, tolerancePx?: number): void {
      const landed = writeScrollTop(caller, target, target);
      arrivalReadback.record(target, landed, tolerancePx);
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

  function assertContractC3(caller: ScrollWriteCaller): void {
    if (!(import.meta.env.DEV || import.meta.env.MODE === 'test')) return;
    if (!SCROLL_WRITE_CALLER_META[caller].followOnly) return;
    const state = deps.traceState();
    if (state.escapedFromLockState) {
      throw new Error(`scroll C3 violation: follow caller "${caller}" wrote while escaped`);
    }
  }

  function defaultKindFor(caller: ScrollWriteCaller): ChokepointWriteKind {
    return SCROLL_WRITE_CALLER_META[caller].kind;
  }

  function writeScrollTop(
    caller: ScrollWriteCaller,
    value: number,
    bottomTarget?: number,
    kind: ChokepointWriteKind = defaultKindFor(caller),
  ): number | undefined {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return undefined;
    assertContractC3(caller);

    const shouldTrace = shouldTraceWrite(caller);
    let beforeTop = 0;
    let beforeHeight = 0;
    let beforeClient = 0;
    if (shouldTrace) {
      beforeTop = scrollEl.scrollTop;
      beforeHeight = scrollEl.scrollHeight;
      beforeClient = scrollEl.clientHeight;
    }

    const result = ledger.writeAbsolute(scrollEl, value, bottomTarget);
    const target = bottomTarget ?? ledger.targetScrollTop(scrollEl, false);
    deps.setIsNearBottomFromDistance(target - result.after);
    deps.noteProgrammaticWrite(result.after, kind, result.actualDelta);

    if (shouldTrace) {
      trace('scroll.write', () => ({
        caller,
        requested: Math.round(value),
        beforeTop: Math.round(beforeTop),
        afterTop: Math.round(scrollEl.scrollTop),
        scrollHeight: Math.round(beforeHeight),
        clientHeight: Math.round(beforeClient),
        maxTarget: Math.round(Math.max(0, beforeHeight - beforeClient)),
        taggedTop: result.after,
        quantizationError: Math.round((value - result.after) * 100) / 100,
        ...deps.traceState(),
      }));
    }
    return result.after;
  }

  function writeShift(
    caller: ScrollWriteCaller,
    delta: number,
    preTop?: number | null,
    opts?: { skipClampAdjustment?: boolean; clampMark?: number | null },
  ): { top: number; actualDelta: number; clampedByBrowser: number } | undefined {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return undefined;
    assertContractC3(caller);

    const shouldTrace = shouldTraceWrite(caller);
    let beforeTop = 0;
    let beforeHeight = 0;
    let beforeClient = 0;
    if (shouldTrace) {
      beforeTop = scrollEl.scrollTop;
      beforeHeight = scrollEl.scrollHeight;
      beforeClient = scrollEl.clientHeight;
    }

    const result = ledger.writeShift(scrollEl, delta, preTop, opts);
    const maxTarget = ledger.targetScrollTop(scrollEl, false);
    deps.setIsNearBottomFromDistance(maxTarget - result.after);
    deps.noteProgrammaticWrite(result.after, 'shift', result.actualDelta);

    if (shouldTrace) {
      trace('scroll.write', () => ({
        caller,
        requested: Math.round(beforeTop + delta),
        shiftDelta: Math.round(delta),
        clampedByBrowser: Math.round(result.clampedByBrowser),
        sentDelta: Math.round(result.sentDelta),
        beforeTop: Math.round(beforeTop),
        afterTop: Math.round(scrollEl.scrollTop),
        scrollHeight: Math.round(beforeHeight),
        clientHeight: Math.round(beforeClient),
        maxTarget: Math.round(Math.max(0, beforeHeight - beforeClient)),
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
    writeScrollTop,
    writeShift,
    clampSeq: () => ledger.clampSeq(),
    arrivalReadback,
    forceNextSpringTickTrace,
  };
}
