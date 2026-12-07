// Chase lifecycle, geometry arbitration and recovery. Continuous motion lives in motion.ts.
import { ARRIVAL_DISTANCE_PX, springGateIsOpen, withinArrivalBand } from './resolver';
import { installDocumentResumeTracking, msSinceDocumentResume } from './documentResume';
import { nowMs } from '../clock';
import { trace } from './trace';
import { SpringMotion, SPRING_MAX_CATCHUP_STEPS } from './motion';
import { isUiRenderTraceEnabled } from '../uiRenderTrace';
import {
  createAnimationFrameBatcher,
  getCurrentFrameStepMs,
  __resetAnimationFrameCoordinatorForTest,
} from '../animationFrameBatcher';
import type { FollowWriteCaller } from './types';
import type { SpringChase, SpringChaseDeps } from './springTypes';
import {
  createFrameStep,
  getObservedDisplayFramePeriodMs,
  isObservedDisplayClockFallbackActive,
} from './cadence';
import { ChaseCadence, foldGlideChase } from './glideMeter';
import { scrollReadbackTolerance } from './position';

const SIXTY_FPS_INTERVAL_MS = 1000 / 60;
const SPRING_STALL_TICK_FRAMES = 3;
export const RETAIN_ANIMATION_DURATION_MS = 350;
const ARRIVAL_VELOCITY_THRESHOLD = 0.5;
const SPRING_MAX_CHASE_DISTANCE_VIEWPORTS = 1;
const STALL_RESUME_GAP_MS = 1000;
const RESUME_CLAMP_WINDOW_MS = 2000;

export const SPRING_WRITE_REFUSAL_LATCH_TICKS = 5;
export const SPRING_WRITE_REFUSAL_RETRY_INTERVAL_MS = 250;

const STRUCTURAL_APPEND_SPRING_WINDOW_MS = 250;

const CHASE_GAP_BUCKET_BOUNDS_MS = [9, 13, 18, 26, 42] as const;
// Per-tick trace arrays flush in chunks well under the trace line cap.
const CHASE_TICK_CHUNK = 512;
const TICK_FLAG_TARGET_CHANGED = 1;
const TICK_FLAG_WROTE = 2;
const TICK_FLAG_FALLBACK = 4;
const TICK_FLAG_PARKED = 8;

let nextChaseId = 0;

interface ChaseTelemetry {
  chaseId: number;
  startedAt: number;
  ticks: number;
  writeTicks: number;
  zeroStepTicks: number;
  sentinelTicks: number;
  maxGapMs: number;
  gapBuckets: number[];
  catchupClamps: number;
  distanceJumps: number;
  targetChanges: number;
  sentinelEntries: number;
  longTasks: number;
  longTaskMs: number;
  refusedWrites: number;
  selectionPausedTicks: number;
  chunk: number;
  tickFrame: number[];
  tickLate: number[];
  tickStep: number[];
  tickFlags: number[];
}

let springFrameBatcher = createAnimationFrameBatcher(
  'scroll-spring',
  'before-dom-update',
);

export function __resetSpringFrameBatcherForTest(): void {
  __resetAnimationFrameCoordinatorForTest();
  springFrameBatcher = createAnimationFrameBatcher(
    'scroll-spring',
    'before-dom-update',
  );
}

function requestFrame(callback: FrameRequestCallback): number {
  return typeof requestAnimationFrame === 'function' && typeof cancelAnimationFrame === 'function'
    ? springFrameBatcher.request(callback)
    : window.setTimeout(() => callback(nowMs()), 0);
}

function cancelFrame(handle: number): void {
  if (typeof requestAnimationFrame === 'function' && typeof cancelAnimationFrame === 'function') {
    springFrameBatcher.cancel(handle);
  } else {
    window.clearTimeout(handle);
  }
}

export function createSpringChase(deps: SpringChaseDeps): SpringChase {
  installDocumentResumeTracking();
  const motion = new SpringMotion();
  let lastTickAt: number | null = null;
  let selectionPauseTraced = false;
  const frameStep = createFrameStep();
  let lastFrameTimestamp: number | null = null;
  let chaseStartedAt: number | null = null;
  let springToken = 0;
  let springGen = 0;
  let springFrameHandle: number | null = null;
  let lastTargetChangedAt = 0;
  let springStopRequested = false;
  let structuralAppendSpringUntil = 0;
  let springStartedFromStructuralAppend = false;
  let sentinelEntryTarget = -1;
  let sentinelEntryClientHeight = 0;
  let sentinelEntryClampSeq = -1;
  let consecutiveRefusedWrites = 0;
  let writeRefusalLatched = false;
  let refusalLatchedAt = 0;
  let lastRefusalRetryAt = 0;
  let tickYielded = false;

  function witnessClampIfUnexplained(): boolean {
    if (sentinelEntryTarget < 0 || sentinelEntryClampSeq < 0) return false;
    return deps.clampSeq() !== sentinelEntryClampSeq;
  }

  function rebasedSentinelEntryTarget(clientHeightNow: number): number {
    if (sentinelEntryTarget < 0) return -1;
    return sentinelEntryTarget + (sentinelEntryClientHeight - clientHeightNow);
  }
  let lastChaseTarget = -1;
  let lastTickTarget = -1;
  let chaseTelemetry: ChaseTelemetry | null = null;
  let chaseCadence: ChaseCadence | null = null;
  let longTaskObserver: PerformanceObserver | null = null;

  function beginChaseTelemetry(): void {
    if (!isUiRenderTraceEnabled()) return;
    chaseTelemetry = {
      chaseId: ++nextChaseId,
      startedAt: nowMs(),
      ticks: 0,
      writeTicks: 0,
      zeroStepTicks: 0,
      sentinelTicks: 0,
      maxGapMs: 0,
      gapBuckets: Array.from({ length: CHASE_GAP_BUCKET_BOUNDS_MS.length + 1 }, () => 0),
      catchupClamps: 0,
      distanceJumps: 0,
      targetChanges: 0,
      sentinelEntries: 0,
      longTasks: 0,
      longTaskMs: 0,
      refusedWrites: 0,
      selectionPausedTicks: 0,
      chunk: 0,
      tickFrame: [],
      tickLate: [],
      tickStep: [],
      tickFlags: [],
    };
    if (
      typeof PerformanceObserver !== 'undefined'
      && (PerformanceObserver.supportedEntryTypes ?? []).includes('longtask')
    ) {
      try {
        const observer = new PerformanceObserver((list) => {
          const stats = chaseTelemetry;
          if (!stats) return;
          for (const entry of list.getEntries()) {
            stats.longTasks += 1;
            stats.longTaskMs += entry.duration;
          }
        });
        observer.observe({ type: 'longtask' });
        longTaskObserver = observer;
      } catch (error) {
        console.error('Could not observe scroll chase long tasks', error);
        longTaskObserver = null;
      }
    }
  }

  function recordChaseFrame(now: number, previousTickAt: number | null, dtFrames: number): void {
    const stats = chaseTelemetry;
    if (!stats) return;
    stats.ticks += 1;
    if (dtFrames > SPRING_STALL_TICK_FRAMES) stats.catchupClamps += 1;
    if (previousTickAt === null) return;
    const gapMs = now - previousTickAt;
    if (gapMs > stats.maxGapMs) stats.maxGapMs = gapMs;
    let bucket: number = CHASE_GAP_BUCKET_BOUNDS_MS.length;
    for (let i = 0; i < CHASE_GAP_BUCKET_BOUNDS_MS.length; i++) {
      if (gapMs < CHASE_GAP_BUCKET_BOUNDS_MS[i]) {
        bucket = i;
        break;
      }
    }
    stats.gapBuckets[bucket] += 1;
  }

  function flushChaseTicks(stats: ChaseTelemetry, cadence: ChaseCadence | null): void {
    if (stats.tickFrame.length === 0) return;
    const chunk = stats.chunk;
    const frame = stats.tickFrame;
    const late = stats.tickLate;
    const step = stats.tickStep;
    const flags = stats.tickFlags;
    stats.chunk += 1;
    stats.tickFrame = [];
    stats.tickLate = [];
    stats.tickStep = [];
    stats.tickFlags = [];
    trace('scroll.spring.ticks', () => ({
      chaseId: stats.chaseId,
      chunk,
      periodMs: cadence ? Math.round(cadence.periodMs * 100) / 100 : 0,
      // Tenths of a millisecond per tick: frame timestamp delta, callback
      // lateness after that timestamp; grid quanta moved; flag bits
      // 1 target changed, 2 wrote, 4 foreign-clock fallback, 8 parked.
      frame,
      late,
      step,
      flags,
    }));
  }

  function recordChaseTick(
    frameGapMs: number | null, lateMs: number, stepQuanta: number, wrote: boolean,
    fallback: boolean, targetChanged: boolean, parked: boolean,
  ): void {
    const cadence = chaseCadence;
    if (cadence) cadence.tick(frameGapMs, lateMs, stepQuanta, wrote, fallback);
    const stats = chaseTelemetry;
    if (!stats) return;
    stats.tickFrame.push(frameGapMs === null ? 0 : Math.round(frameGapMs * 10));
    stats.tickLate.push(Math.round(lateMs * 10));
    stats.tickStep.push(stepQuanta);
    stats.tickFlags.push(
      (targetChanged ? TICK_FLAG_TARGET_CHANGED : 0)
      | (wrote ? TICK_FLAG_WROTE : 0)
      | (fallback ? TICK_FLAG_FALLBACK : 0)
      | (parked ? TICK_FLAG_PARKED : 0),
    );
    if (stats.tickFrame.length >= CHASE_TICK_CHUNK) flushChaseTicks(stats, cadence);
  }

  function endChaseTelemetry(): void {
    const stats = chaseTelemetry;
    chaseTelemetry = null;
    const cadence = chaseCadence;
    chaseCadence = null;
    lastTickTarget = -1;
    if (cadence) foldGlideChase(cadence);
    if (longTaskObserver) {
      longTaskObserver.disconnect();
      longTaskObserver = null;
    }
    if (!stats || !isUiRenderTraceEnabled()) return;
    if (stats.ticks < 3 && stats.selectionPausedTicks === 0) return;
    flushChaseTicks(stats, cadence);
    const observedCadenceMs = getObservedDisplayFramePeriodMs();
    trace('scroll.spring.chase', () => ({
      chaseId: stats.chaseId,
      durationMs: Math.round(nowMs() - stats.startedAt),
      periodMs: cadence ? Math.round(cadence.periodMs * 100) / 100 : 0,
      droppedFrames: cadence ? cadence.droppedFrames : 0,
      maxHoleFrames: cadence ? cadence.maxHoleFrames : 0,
      lateTicks: cadence ? cadence.lateTicks : 0,
      unevenWrites: cadence ? cadence.unevenWrites : 0,
      stepJumps: cadence ? cadence.stepJumps : 0,
      fallbackTicks: cadence ? cadence.fallbackTicks : 0,
      ticks: stats.ticks,
      writeTicks: stats.writeTicks,
      zeroStepTicks: stats.zeroStepTicks,
      sentinelTicks: stats.sentinelTicks,
      maxGapMs: Math.round(stats.maxGapMs * 10) / 10,
      gapBuckets: stats.gapBuckets,
      cadenceEmaMs:
        observedCadenceMs === null ? null : Math.round(observedCadenceMs * 100) / 100,
      catchupClamps: stats.catchupClamps,
      distanceJumps: stats.distanceJumps,
      targetChanges: stats.targetChanges,
      sentinelEntries: stats.sentinelEntries,
      longTasks: stats.longTasks,
      longTaskMs: Math.round(stats.longTaskMs),
      refusedWrites: stats.refusedWrites,
      selectionPausedTicks: stats.selectionPausedTicks,
    }));
  }

  function cancel(): void {
    if (springFrameHandle !== null) {
      cancelFrame(springFrameHandle);
      springFrameHandle = null;
    }
    springToken = 0;
    motion.reset();
    lastTickAt = null;
    lastFrameTimestamp = null;
    selectionPauseTraced = false;
    deps.arrival.clear();
    springStartedFromStructuralAppend = false;
    lastTargetChangedAt = 0;
    sentinelEntryTarget = -1;
    sentinelEntryClampSeq = -1;
    if (writeRefusalLatched) {
      const el = deps.getScrollEl();
      deps.reportWriteRefusal({
        phase: 'abandoned',
        consecutiveRefusals: consecutiveRefusedWrites,
        requested: -1,
        scrollTop: el ? el.scrollTop : -1,
        target: el ? deps.targetScrollTop() : -1,
        wedgeMs: Math.round(nowMs() - refusalLatchedAt),
      });
    }
    consecutiveRefusedWrites = 0;
    writeRefusalLatched = false;
    refusalLatchedAt = 0;
    lastRefusalRetryAt = 0;
    lastChaseTarget = -1;
    endChaseTelemetry();
  }

  function snapOscillationToBottom(caller: FollowWriteCaller, top: number): void {
    const outcome = deps.writeFollow(caller, top, top);
    motion.reset();
    if (outcome.status === 'applied') {
      sentinelEntryTarget = -1;
      sentinelEntryClampSeq = -1;
    }
  }

  function gateOpen(): boolean {
    return springGateIsOpen({
      springStopRequested,
      paused: deps.isPaused(),
      isAtBottom: deps.isAtBottom(),
      escaped: deps.isEscaped(),
      prefersReducedMotion: deps.prefersReducedMotion(),
    });
  }

  function writeMotion(current: number, position: number, request: number, target: number, overshot: boolean): number {
    const now = nowMs();
    const outcome = deps.writeFollow(
      overshot ? 'spring.overshoot' : 'spring.tick', request, target,
    );
    if (outcome.status !== 'applied') {
      tickYielded = true;
      return current;
    }
    if (chaseTelemetry) chaseTelemetry.zeroStepTicks -= 1;
    const postWriteTop = outcome.top;
    if (chaseTelemetry) chaseTelemetry.writeTicks += 1;
    if (position === target) deps.arrival.record(target);
    if (postWriteTop !== current) {
      if (writeRefusalLatched) {
        deps.reportWriteRefusal({
          phase: 'healed',
          consecutiveRefusals: consecutiveRefusedWrites,
          requested: request,
          scrollTop: postWriteTop,
          target,
          wedgeMs: Math.round(now - refusalLatchedAt),
        });
        writeRefusalLatched = false;
        refusalLatchedAt = 0;
        lastRefusalRetryAt = 0;
      }
      consecutiveRefusedWrites = 0;
    } else if (Math.abs(position - current) >= deps.scrollGrid().quantum * (1 - 1e-6) && Math.abs(target - current) > ARRIVAL_DISTANCE_PX) {
      consecutiveRefusedWrites += 1;
      if (chaseTelemetry) chaseTelemetry.refusedWrites += 1;
      if (
        !writeRefusalLatched
        && consecutiveRefusedWrites >= SPRING_WRITE_REFUSAL_LATCH_TICKS
      ) {
        writeRefusalLatched = true;
        refusalLatchedAt = now;
        lastRefusalRetryAt = now;
        deps.reportWriteRefusal({
          phase: 'latched',
          consecutiveRefusals: consecutiveRefusedWrites,
          requested: request,
          scrollTop: postWriteTop,
          target,
          wedgeMs: 0,
        });
      }
    }
    return postWriteTop;
  }

  function start(): void {
    if (springToken !== 0) return;
    if (!gateOpen()) return;
    springStartedFromStructuralAppend =
      !deps.liveContentActive()
      && structuralAppendSpringUntil > nowMs();
    const myToken = ++springGen;
    springToken = myToken;
    lastTickAt = null;
    lastFrameTimestamp = null;
    chaseStartedAt = nowMs();
    deps.forceNextSpringTickTrace();
    beginChaseTelemetry();
    chaseCadence = new ChaseCadence();
    lastTickTarget = -1;

    const tick = (rawFrameTimestamp: number): void => {
      if (springToken !== myToken) return;
      const now = nowMs();
      const frameTimestamp = Number.isFinite(rawFrameTimestamp) ? rawFrameTimestamp : now;
      springFrameHandle = null;
      const el = deps.getScrollEl();
      if (!el) {
        cancel();
        return;
      }
      if (springStopRequested || deps.isPaused() || !deps.isAtBottom() || deps.isEscaped()) {
        cancel();
        return;
      }
      if (deps.selectionActive()) {
        lastTickAt = now;
        lastFrameTimestamp = frameTimestamp;
        if (chaseTelemetry) chaseTelemetry.selectionPausedTicks += 1;
        if (!selectionPauseTraced) {
          selectionPauseTraced = true;
          if (isUiRenderTraceEnabled()) trace('scroll.spring.selectionPause', () => ({
            scrollTop: Math.round(el.scrollTop),
            target: Math.round(deps.targetScrollTop()),
          }));
        }
        springFrameHandle = requestFrame(tick);
        return;
      }
      selectionPauseTraced = false;

      const previousTickAt = lastTickAt;
      const previousFrameTimestamp = lastFrameTimestamp;
      lastTickAt = now;
      lastFrameTimestamp = frameTimestamp;
      let rawDtFrames: number;
      let usedCoordinatedStep = false;
      if (previousTickAt === null || previousFrameTimestamp === null) {
        const knownPeriodMs = getObservedDisplayFramePeriodMs();
        const seededPeriodMs =
          knownPeriodMs !== null ? Math.min(knownPeriodMs, SIXTY_FPS_INTERVAL_MS) : null;
        const frameElapsedMs =
          chaseStartedAt !== null
            && frameTimestamp > chaseStartedAt
            && frameTimestamp - chaseStartedAt <= SIXTY_FPS_INTERVAL_MS
            ? frameTimestamp - chaseStartedAt
            : null;
        // Keep the VSync-aligned frameTimestamp delta whenever valid (immune to
        // callback wall-clock jitter), and fall back to bounded wall elapsed time
        // if an engine delivers a presentation timestamp <= start time.
        const wallElapsedMs =
          frameElapsedMs === null
            && chaseStartedAt !== null
            && frameTimestamp <= chaseStartedAt
            && now > chaseStartedAt
            && now - chaseStartedAt <= SIXTY_FPS_INTERVAL_MS
            ? now - chaseStartedAt
            : null;
        const firstStepMs = seededPeriodMs ?? frameElapsedMs ?? wallElapsedMs ?? SIXTY_FPS_INTERVAL_MS;
        rawDtFrames = firstStepMs / SIXTY_FPS_INTERVAL_MS;
      } else {
        const coordinatedStepMs = getCurrentFrameStepMs();
        usedCoordinatedStep = coordinatedStepMs !== null;
        const stepMs =
          coordinatedStepMs
          ?? frameStep.step(now - previousTickAt, frameTimestamp - previousFrameTimestamp);
        rawDtFrames = stepMs / SIXTY_FPS_INTERVAL_MS;
      }
      const dtFrames = Number.isFinite(rawDtFrames) ? Math.max(rawDtFrames, 0) : 1;
      if (chaseTelemetry) recordChaseFrame(now, previousTickAt, dtFrames);
      const integrationFrames = Math.min(dtFrames, SPRING_MAX_CATCHUP_STEPS);

      if (writeRefusalLatched) {
        if (now - lastRefusalRetryAt < SPRING_WRITE_REFUSAL_RETRY_INTERVAL_MS) {
          motion.decay(dtFrames);
          springFrameHandle = requestFrame(tick);
          return;
        }
        lastRefusalRetryAt = now;
      }

      const grid = deps.scrollGrid();
      const forceGeometryRead =
        writeRefusalLatched || (sentinelEntryTarget >= 0 && deps.sentinelRequiresGeometryRead === true);
      let target: number;
      let current: number;
      if (forceGeometryRead && deps.readBottomGeometry) {
        const live = deps.readBottomGeometry();
        target = live.target;
        current = live.scrollTop;
      } else {
        target = deps.targetScrollTop(forceGeometryRead);
        current = deps.currentScrollTop(forceGeometryRead);
      }
      const tickStartTop = current;
      const tickTargetChanged = lastTickTarget >= 0 && target !== lastTickTarget;
      lastTickTarget = target;
      let tickParked = false;
      tickYielded = false;
      const tickArrivalTol = Math.max(ARRIVAL_DISTANCE_PX, scrollReadbackTolerance(grid, target));
      deps.arrival.invalidateStale(target, tickArrivalTol);
      witnessClampIfUnexplained();

      if (deps.prefersReducedMotion()) {
        if (deps.arrival.shouldWriteExact(target, current, tickArrivalTol)) {
          const outcome = deps.arrival.writeExact('spring.arrive', target, tickArrivalTol);
          if (outcome.status !== 'applied') {
            motion.reset();
            springFrameHandle = requestFrame(tick);
            return;
          }
        }
        cancel();
        return;
      }

      if (chaseTelemetry) {
        if (lastChaseTarget >= 0 && target !== lastChaseTarget) {
          chaseTelemetry.targetChanges += 1;
        }
        lastChaseTarget = target;
      }

      const wantsStreamingSpringNow = deps.liveContentActive();
      const wantsSpringNow = wantsStreamingSpringNow || springStartedFromStructuralAppend;
      const withinTargetChangeRetainWindow =
        wantsSpringNow && now - lastTargetChangedAt < RETAIN_ANIMATION_DURATION_MS;

      if (current !== target && !deps.arrival.matches(target)) {
        if (
          sentinelEntryTarget >= 0
          && withinArrivalBand(
            target,
            rebasedSentinelEntryTarget(deps.currentClientHeight ? deps.currentClientHeight(false) : el.clientHeight),
          )
          && witnessClampIfUnexplained()
        ) {
          snapOscillationToBottom('spring.oscillationSnap', target);
        } else {
          deps.arrival.clear();
          sentinelEntryTarget = -1;
          sentinelEntryClampSeq = -1;
          const tickGapMs = previousTickAt === null ? 0 : now - previousTickAt;
          const resumedFromDiscontinuity =
            tickGapMs >= STALL_RESUME_GAP_MS
            || msSinceDocumentResume() <= RESUME_CLAMP_WINDOW_MS;
          if (resumedFromDiscontinuity) {
            const chaseLimitPx = el.clientHeight * SPRING_MAX_CHASE_DISTANCE_VIEWPORTS;
            if (chaseLimitPx > 0 && Math.abs(target - current) > chaseLimitPx) {
              const catchupOutcome = deps.writeFollow('spring.catchupSnap', target, target);
              if (catchupOutcome.status === 'applied' && catchupOutcome.top !== current) {
                current = catchupOutcome.top;
                motion.reset();
                if (chaseTelemetry) chaseTelemetry.distanceJumps += 1;
              } else if (catchupOutcome.status !== 'applied') {
                tickYielded = true;
              }
            }
          }
          if (!tickYielded && integrationFrames > 0) {
            if (chaseTelemetry) chaseTelemetry.zeroStepTicks += 1;
            current = motion.step(current, target, integrationFrames, grid, writeMotion);
          }
        }
      } else {
        motion.park(dtFrames, withinTargetChangeRetainWindow);
        tickParked = true;
      }
      if (tickYielded) {
        motion.reset();
        springFrameHandle = requestFrame(tick);
        return;
      }
      recordChaseTick(
        previousFrameTimestamp === null ? null : frameTimestamp - previousFrameTimestamp,
        now - frameTimestamp,
        Math.round((current - tickStartTop) / grid.quantum),
        current !== tickStartTop,
        usedCoordinatedStep ? isObservedDisplayClockFallbackActive() : frameStep.fallbackActive(),
        tickTargetChanged,
        tickParked,
      );

      const arrived =
        (Math.abs(current - target) <= scrollReadbackTolerance(grid, target)
          || deps.arrival.matches(target, current, tickArrivalTol))
        && Math.abs(motion.velocity) < ARRIVAL_VELOCITY_THRESHOLD;
      if (arrived && !withinTargetChangeRetainWindow) {
        if (wantsStreamingSpringNow) {
          if (sentinelEntryTarget < 0) {
            // Verify once against the live DOM scroll range on sentinel entry so
            // fractional content/viewport estimates never strand a 1px bottom gap,
            // while never snapping across real un-observed growth (> arrivalTol).
            const live = deps.readBottomGeometry
              ? deps.readBottomGeometry()
              : { target: deps.targetScrollTop(true), scrollTop: current };
            const exactTarget = live.target;
            const liveCurrent = live.scrollTop;
            const arrivalTol = Math.max(ARRIVAL_DISTANCE_PX, scrollReadbackTolerance(grid, exactTarget));
            if (Math.abs(exactTarget - liveCurrent) > arrivalTol) {
              lastTargetChangedAt = now;
              springFrameHandle = requestFrame(tick);
              return;
            }
            if (deps.arrival.shouldWriteExact(exactTarget, liveCurrent, arrivalTol)) {
              const outcome = deps.arrival.writeExact('spring.arrive', exactTarget, arrivalTol);
              if (outcome.status !== 'applied') {
                motion.reset();
                springFrameHandle = requestFrame(tick);
                return;
              }
            }
            motion.reset();
            if (chaseTelemetry) chaseTelemetry.sentinelTicks += 1;
            sentinelEntryTarget = exactTarget;
            sentinelEntryClientHeight = deps.currentClientHeight ? deps.currentClientHeight(false) : el.clientHeight;
            sentinelEntryClampSeq = deps.clampSeq();
            if (chaseTelemetry) chaseTelemetry.sentinelEntries += 1;
          } else {
            if (deps.arrival.shouldWriteExact(target, current, tickArrivalTol)) {
              deps.arrival.writeExact('spring.arrive', target, tickArrivalTol);
            }
            motion.reset();
            if (chaseTelemetry) chaseTelemetry.sentinelTicks += 1;
          }
          springFrameHandle = requestFrame(tick);
          return;
        }
        const live = deps.readBottomGeometry
          ? deps.readBottomGeometry()
          : { target: deps.targetScrollTop(true), scrollTop: current };
        const exactTarget = live.target;
        const liveCurrent = live.scrollTop;
        const arrivalTol = Math.max(ARRIVAL_DISTANCE_PX, scrollReadbackTolerance(grid, exactTarget));
        if (Math.abs(exactTarget - liveCurrent) > arrivalTol) {
          lastTargetChangedAt = now;
          springFrameHandle = requestFrame(tick);
          return;
        }
        if (deps.arrival.shouldWriteExact(exactTarget, liveCurrent, arrivalTol)) {
          const outcome = deps.arrival.writeExact('spring.arrive', exactTarget, arrivalTol);
          if (outcome.status !== 'applied') {
            motion.reset();
            springFrameHandle = requestFrame(tick);
            return;
          }
        }
        cancel();
        return;
      }
      springFrameHandle = requestFrame(tick);
    };
    springFrameHandle = requestFrame(tick);
  }

  return {
    start,
    cancel,
    shiftPosition: (readback: number) => {
      motion.shiftReadback(readback);
    },
    snapOscillationToBottom,
    gateOpen,
    isActive: () => springToken !== 0,
    token: () => springToken,
    velocityForTest: () => motion.velocity,
    requestStop: () => {
      springStopRequested = true;
    },
    clearStopRequest: () => {
      springStopRequested = false;
    },
    stopRequested: () => springStopRequested,
    markTargetChanged: () => {
      lastTargetChangedAt = nowMs();
    },
    markStructuralAppend: () => {
      structuralAppendSpringUntil = nowMs() + STRUCTURAL_APPEND_SPRING_WINDOW_MS;
    },
    structuralAppendPending: () => structuralAppendSpringUntil > nowMs(),
    clearStructuralAppend: () => {
      structuralAppendSpringUntil = 0;
      springStartedFromStructuralAppend = false;
    },
    sentinelTarget: () => {
      if (sentinelEntryTarget < 0) return -1;
      const el = deps.getScrollEl();
      if (!el) return sentinelEntryTarget;
      const clientHeight = deps.currentClientHeight
        ? deps.currentClientHeight(false)
        : el.clientHeight;
      return rebasedSentinelEntryTarget(clientHeight);
    },
    sentinelClampWitnessed: () => witnessClampIfUnexplained(),
    refusalLatched: () => writeRefusalLatched,
  };
}
