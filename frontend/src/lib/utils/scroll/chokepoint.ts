// The programmatic-write chokepoint and its satellites, backed by the single
// position ledger (`ledger.ts`): every scroll write (absolute placement,
// spring follow tick, relative coordinate shift, overlay scrollbar move)
// flows through one site so `knownTop`, `unackedShift`, `clampSeq`, arrival
// readback, and trace attribution stay consistent by construction.

import { isUiRenderTraceEnabled } from '../uiRenderTrace';
import type { ScrollGrid } from './grid';
import type { ScrollLedger } from './ledger';
import { ARRIVAL_DISTANCE_PX } from './resolver';
import type { ArrivalReadback } from './springTypes';
import { trace } from './trace';
import {
  SCROLL_WRITE_CALLER_META,
  type FollowWriteCaller,
  type PlacementWriteCaller,
  type ScrollShiftMark,
  type ScrollWriteCaller,
  type ScrollWriteKind,
  type ScrollWriteOutcome,
  type ShiftWriteCaller,
} from './types';

// Spring-tick writes fire at display rate during a chase — sample 1 in 12
// (~5Hz at 60Hz) plus the first tick of each chase via `forceNextSpringTickTrace`.
const SPRING_TICK_TRACE_SAMPLE = 12;

export type ChokepointWriteKind = ScrollWriteKind;

export interface WriteChokepointDeps {
  getScrollEl(): HTMLElement | undefined;
  ledger: ScrollLedger;
  scrollGrid(): ScrollGrid;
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
  /** Throw on C3 follow-while-escaped (defaults true in dev/test, false in production). */
  throwOnEscapedFollow?: boolean;
}

export interface WriteChokepoint {
  /**
   * Whether a follow write must yield because live `scrollTop` already shows
   * upward travel the ledger has not observed yet (the reader's scroll event is
   * still queued). `writeFollow` applies it; a follow placement made through
   * a caller's own write callback asks it directly.
   */
  followBlocked(caller: FollowWriteCaller): boolean;
  /** Autonomous bottom-follow relative `scrollBy` write (spring ticks, contentRO, anchorRedirect, reconnect). */
  writeFollow(
    caller: FollowWriteCaller,
    value: number,
    bottomTarget?: number,
  ): ScrollWriteOutcome;
  /**
   * Non-follow placement write: reads `SCROLL_WRITE_CALLER_META[caller].transport`
   * so explicit reader/restore callers (`forceStick`, `requestBottom`,
   * `overlayScrollbar`) use absolute `scrollTop = value` while
   * `virtualizer.scrollTarget` uses relative `scrollBy`.
   */
  writePlacement(
    caller: PlacementWriteCaller,
    value: number,
    bottomTarget?: number,
    kind?: ChokepointWriteKind,
  ): number | undefined;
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
    writeExact(caller: FollowWriteCaller, target: number, tolerancePx?: number): ScrollWriteOutcome {
      const outcome = writeFollow(caller, target, target);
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

  const throwOnEscapedFollow =
    deps.throwOnEscapedFollow ?? (import.meta.env.DEV || import.meta.env.MODE === 'test');

  function enforceFollowNotEscaped(caller: FollowWriteCaller): boolean {
    const state = deps.traceState();
    if (!state.escapedFromLockState) return true;
    if (throwOnEscapedFollow) {
      throw new Error(`scroll C3 violation: follow caller "${caller}" wrote while escaped`);
    }
    return false;
  }

  function defaultKindFor(caller: ScrollWriteCaller): ChokepointWriteKind {
    return SCROLL_WRITE_CALLER_META[caller].kind;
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

  function followBlocked(caller: FollowWriteCaller): boolean {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return false;
    const unobserved = ledger.detectUnobservedUpwardTravel(scrollEl, deps.scrollGrid());
    if (!unobserved) return false;
    traceFollowYield(caller, null, unobserved.liveTop, unobserved.travel);
    return true;
  }

  function writeFollow(
    caller: FollowWriteCaller,
    value: number,
    bottomTarget?: number,
  ): ScrollWriteOutcome {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return { status: 'declined', reason: 'detached' };
    if (!enforceFollowNotEscaped(caller)) {
      return { status: 'declined', reason: 'escaped' };
    }

    const kind = defaultKindFor(caller);
    const shouldTrace = shouldTraceWrite(caller);
    let beforeTop = 0;
    let beforeHeight = 0;
    let beforeClient = 0;
    if (shouldTrace) {
      beforeTop = scrollEl.scrollTop;
      beforeHeight = scrollEl.scrollHeight;
      beforeClient = scrollEl.clientHeight;
    }

    const result = ledger.writeFollow(scrollEl, value, bottomTarget, deps.scrollGrid());
    if (!result.written) {
      traceFollowYield(caller, value, result.liveTop, result.travel);
      return { status: 'declined', reason: 'unobserved-travel' };
    }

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
    return {
      status: 'applied',
      kind,
      top: result.after,
      actualDelta: result.actualDelta,
    };
  }

  function writePlacement(
    caller: PlacementWriteCaller,
    value: number,
    bottomTarget?: number,
    kind: ChokepointWriteKind = defaultKindFor(caller),
  ): number | undefined {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return undefined;

    const shouldTrace = shouldTraceWrite(caller);
    let beforeTop = 0;
    let beforeHeight = 0;
    let beforeClient = 0;
    if (shouldTrace) {
      beforeTop = scrollEl.scrollTop;
      beforeHeight = scrollEl.scrollHeight;
      beforeClient = scrollEl.clientHeight;
    }

    const transport = SCROLL_WRITE_CALLER_META[caller].transport;
    const result = ledger.writePlacement(scrollEl, value, bottomTarget, transport);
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
    caller: ShiftWriteCaller,
    delta: number,
    preTop?: number | null,
    opts?: { skipClampAdjustment?: boolean; clampMark?: ScrollShiftMark | null },
  ): { top: number; actualDelta: number; clampedByBrowser: number } | undefined {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return undefined;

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
    followBlocked,
    writeFollow,
    writePlacement,
    writeShift,
    clampSeq: () => ledger.clampSeq(),
    arrivalReadback,
    forceNextSpringTickTrace,
  };
}
