// The programmatic-write chokepoint and its satellites, backed by the single
// position ledger (`ledger.ts`): every scroll write (absolute placement,
// spring follow tick, relative coordinate shift, overlay scrollbar move)
// flows through one site so `knownTop`, `unackedShift`, `clampSeq`, arrival
// readback, and trace attribution stay consistent by construction.

import { isUiRenderTraceEnabled } from '../uiRenderTrace';
import type { LedgerFollowWriteResult, LedgerShiftResult, LedgerWriteResult, ScrollLedger } from './ledger';
import type { ScrollGrid } from './grid';
import type { SampledPosition } from './position';
import { ARRIVAL_DISTANCE_PX } from './resolver';
import type { ArrivalReadback, SpringChaseDeps } from './springTypes';
import { trace } from './trace';
import { resolveScrollDestination } from './layout';
import type {
  ArrivalCaller, BottomClaimCaller, FollowBlock, FollowWriteCaller, FrameCaller, PinCaller, ScrollShiftMark,
  ScrollDestination, ScrollOwner, ScrollWriteCaller, ScrollWriteKind, ScrollWriteOutcome, ShiftWriteCaller,
} from './types';

// Spring-tick writes fire at display rate during a chase — sample 1 in 12
// (~5Hz at 60Hz) plus the first tick of each chase via `forceNextSpringTickTrace`.
const SPRING_TICK_TRACE_SAMPLE = 12;

export interface WriteChokepointDeps {
  getScrollEl(): HTMLElement | undefined;
  ledger: ScrollLedger;
  /** Notify intent + virtualizer after any authored write. */
  noteProgrammaticWrite(result: LedgerWriteResult, kind: ScrollWriteKind): void;
  followBlock(): FollowBlock | null;
  waitForScroll(): void;
  traceState(): { owner: ScrollOwner; pauseDepth: number };
}

export interface WriteChokepoint {
  /** Virtual end alignment also yields to pending reader movement. */
  followBlocked(caller: PinCaller): boolean;
  writeFrame: SpringChaseDeps['writeFrame'];
  pinBottom(caller: PinCaller, target: number): ScrollWriteOutcome;
  claimBottom(caller: BottomClaimCaller): void;
  moveScrollbar(top: number): void;
  writeVirtualTarget(to: ScrollDestination): void;
  /** Relative coordinate-frame shift via `scrollBy({ top: remaining, behavior: 'instant' })`. */
  writeShift(
    caller: ShiftWriteCaller,
    delta: number,
    mark: ScrollShiftMark | 'measured',
  ): LedgerShiftResult | undefined;
  /** Monotonic clamp counter from the position ledger. */
  clampSeq(): number;
  arrivalReadback: ArrivalReadback;
  /** Chase boundaries force the next tick write to record (spring dep). */
  forceNextSpringTickTrace(): void;
}

export function createWriteChokepoint(deps: WriteChokepointDeps): WriteChokepoint {
  const { ledger } = deps;

  // ===== Arrival-readback acceptance =====
  let arrivalReadbackAcceptedTarget: number | null = null;

  function withinTolerance(a: number, b: number, tolerancePx = ARRIVAL_DISTANCE_PX): boolean {
    return Math.abs(a - b) <= tolerancePx;
  }

  const arrivalReadback: ArrivalReadback = {
    matches(target, currentTop, tolerancePx) {
      return arrivalReadbackAcceptedTarget !== null
        && withinTolerance(arrivalReadbackAcceptedTarget, target, tolerancePx)
        && withinTolerance(currentTop, target, tolerancePx);
    },
    record(target, currentTop, tolerancePx) {
      arrivalReadbackAcceptedTarget = currentTop !== target && withinTolerance(currentTop, target, tolerancePx)
        ? target : null;
    },
    shouldWriteExact(target, currentTop, tolerancePx) {
      return currentTop !== target && !arrivalReadback.matches(target, currentTop, tolerancePx);
    },
    writeExact(caller: ArrivalCaller, target: number, tolerancePx?: number): ScrollWriteOutcome {
      const outcome = pin(caller, 'follow', target);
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

  function yieldToTravel(caller: FollowWriteCaller, requested: number | null, liveTop: number, travel: number): void {
    deps.waitForScroll();
    if (trace) trace('scroll.follow.yield', () => ({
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
    yieldToTravel(caller, null, unobserved.liveTop, unobserved.travel);
    return true;
  }

  function traceBefore(el: HTMLElement, caller: ScrollWriteCaller) {
    if (!trace || !shouldTraceWrite(caller)) return;
    const beforeTop = el.scrollTop;
    const scrollHeight = el.scrollHeight;
    const clientHeight = el.clientHeight;
    return { caller, beforeTop, scrollHeight, clientHeight };
  }

  function publish(
    kind: ScrollWriteKind, result: LedgerWriteResult,
    requested: number, before: ReturnType<typeof traceBefore>,
  ): void {
    deps.noteProgrammaticWrite(result, kind);
    if (trace && before) {
      trace('scroll.write', () => ({
        caller: before.caller,
        requested: Math.round(requested),
        beforeTop: Math.round(before.beforeTop),
        afterTop: Math.round(result.after),
        scrollHeight: Math.round(before.scrollHeight),
        clientHeight: Math.round(before.clientHeight),
        maxTarget: Math.round(Math.max(0, before.scrollHeight - before.clientHeight)),
        taggedTop: result.after,
        quantizationError: Math.round((requested - result.after) * 100) / 100,
        ...deps.traceState(),
      }));
    }
  }

  function finishFollow(
    caller: FollowWriteCaller, kind: 'follow' | 'place', requested: number,
    result: LedgerFollowWriteResult, before: ReturnType<typeof traceBefore>,
  ): ScrollWriteOutcome {
    if (!result.written) {
      yieldToTravel(caller, requested, result.liveTop, result.travel);
      return { status: 'declined', reason: 'pending-travel' };
    }
    publish(kind, result, requested, before);
    return { status: 'applied', kind, top: result.after, actualDelta: result.actualDelta };
  }

  function followSurface(): HTMLElement | 'detached' | FollowBlock {
    const el = deps.getScrollEl();
    return el ? deps.followBlock() ?? el : 'detached';
  }

  function writeFrame(
    caller: FrameCaller, position: SampledPosition, target: number, grid: ScrollGrid,
  ): ScrollWriteOutcome {
    const el = followSurface();
    if (typeof el === 'string') return { status: 'declined', reason: el };
    const before = traceBefore(el, caller);
    return finishFollow(caller, 'follow', position, ledger.writeFrame(el, position, target, grid), before);
  }

  function pin(
    caller: PinCaller | ArrivalCaller, kind: 'place' | 'follow', target: number,
  ): ScrollWriteOutcome {
    const el = followSurface();
    if (typeof el === 'string') return { status: 'declined', reason: el };
    const before = traceBefore(el, caller);
    return finishFollow(caller, kind, target, ledger.pinBottom(el, target), before);
  }

  function claimBottom(caller: BottomClaimCaller): void {
    const el = deps.getScrollEl();
    if (!el) return;
    const before = traceBefore(el, caller);
    const result = ledger.claimPosition(el, 'bottom');
    publish('place', result, result.requested, before);
  }

  function moveScrollbar(top: number): void {
    const el = deps.getScrollEl();
    if (!el) return;
    const before = traceBefore(el, 'overlayScrollbar');
    publish('reader', ledger.claimPosition(el, top), top, before);
  }

  function writeVirtualTarget(to: ScrollDestination): void {
    const el = deps.getScrollEl();
    if (!el) return;
    const top = resolveScrollDestination(el, to);
    const before = traceBefore(el, 'virtualizer.scrollTarget');
    publish('place', ledger.writeVirtualTarget(el, top), top, before);
  }

  function writeShift(
    caller: ShiftWriteCaller,
    delta: number,
    mark: ScrollShiftMark | 'measured',
  ): LedgerShiftResult | undefined {
    const scrollEl = deps.getScrollEl();
    if (!scrollEl) return undefined;

    const before = traceBefore(scrollEl, caller);
    const result = ledger.writeShift(scrollEl, delta, mark);
    deps.noteProgrammaticWrite(result, 'shift');

    if (trace && before) {
      trace('scroll.write', () => ({
        caller,
        requested: Math.round(before.beforeTop + delta),
        shiftDelta: Math.round(delta),
        clampedByBrowser: Math.round(result.clampedByBrowser),
        sentDelta: Math.round(result.sentDelta),
        beforeTop: Math.round(before.beforeTop),
        afterTop: Math.round(result.after),
        scrollHeight: Math.round(before.scrollHeight),
        clientHeight: Math.round(before.clientHeight),
        maxTarget: Math.round(Math.max(0, before.scrollHeight - before.clientHeight)),
        taggedTop: result.after,
        quantizationError: Math.round((result.sentDelta - (result.after - result.before)) * 100) / 100,
        ...deps.traceState(),
      }));
    }
    return result;
  }

  return {
    followBlocked,
    writeFrame,
    pinBottom: (caller, target) => pin(caller, 'place', target),
    claimBottom,
    moveScrollbar,
    writeVirtualTarget,
    writeShift,
    clampSeq: () => ledger.clampSeq(),
    arrivalReadback,
    forceNextSpringTickTrace,
  };
}
