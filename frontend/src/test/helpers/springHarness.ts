import { afterEach, beforeEach, vi } from 'vitest';
import { createWriteChokepoint } from '../../lib/utils/scroll/chokepoint';
import { createScrollLedger } from '../../lib/utils/scroll/ledger';
import { ScrollGrid } from '../../lib/utils/scroll/position';
import {
  __resetSpringFrameBatcherForTest,
  createSpringChase,
} from '../../lib/utils/scroll/spring';
import type { SpringChaseDeps, SpringWriteRefusalEvent } from '../../lib/utils/scroll/springTypes';
import {
  clearUiRenderTrace,
  setUiRenderTraceEnabled,
} from '../../lib/utils/uiRenderTrace';
import { installFakeRafClock, type FakeRafClock } from './fakeRafClock';

export type Harness = ReturnType<typeof makeHarness>;

/** Omit the grid step for continuous motion tests. */
export function makeHarness(
  opts: {
    quantum?: number;
    floorGrid?: boolean;
    readbackPrecision?: number;
    float32?: boolean;
    clientHeight?: number;
    refuse?: boolean;
    /** Engine max-scroll clamp: stored scrollTop never exceeds this. */
    clampMax?: number;
  } = {},
) {
  let scrollTop = 0;
  let target = 0;
  let unobservedLiveTarget: number | null = null;
  let attached = true;
  let liveContentActive = true;
  let selectionActive = false;
  // A stuck scroller accepts writes but reports no motion.
  let refuseWrites = opts.refuse ?? false;
  const writes: { caller: string; value: number }[] = [];
  const refusalEvents: SpringWriteRefusalEvent[] = [];
  const store = (value: number): void => {
    if (!refuseWrites) {
      const q = opts.quantum;
      const snap = opts.floorGrid ? Math.floor : Math.round;
      let quantized = q ? snap(value / q) * q : value;
      if (opts.readbackPrecision) quantized = Math.round(quantized / opts.readbackPrecision) * opts.readbackPrecision;
      if (opts.float32) quantized = Math.fround(quantized);
      scrollTop = opts.clampMax === undefined ? quantized : Math.min(quantized, opts.clampMax);
    }
  };

  const el = {
    scrollBy({ top }: { top: number }) { store(scrollTop + top); },
    get scrollTop() {
      return scrollTop;
    },
    get scrollHeight() {
      return (unobservedLiveTarget ?? target) + (opts.clientHeight ?? 0);
    },
    get clientHeight() {
      return opts.clientHeight ?? 0;
    },
  } as unknown as HTMLElement;

  const getScrollEl = () => attached ? el : undefined;
  const grid = () => {
    const q = opts.quantum ?? 1e-8;
    return new ScrollGrid(q, (opts.readbackPrecision ?? 0) / 2, opts.floorGrid ? (q === 1 ? 'floor' : q / 2) : 0);
  };
  const writer = createWriteChokepoint({
    getScrollEl,
    ledger: createScrollLedger(grid),
    followBlock: () => null,
    noteProgrammaticWrite: () => {},
    waitForScroll: () => { throw new Error('Unexpected native travel in a spring test'); },
    traceState: () => ({ owner: 'following', pauseDepth: 0 }),
  });
  let forcedGeometryReadCount = 0;
  const deps: SpringChaseDeps = {
    getScrollEl,
    canFollow: () => true,
    selectionActive: () => selectionActive,
    targetScrollTop: () => target,
    currentScrollTop: () => scrollTop,
    currentClientHeight: () => opts.clientHeight ?? 0,
    readBottomGeometry: () => {
      forcedGeometryReadCount += 1;
      if (unobservedLiveTarget !== null) {
        target = unobservedLiveTarget;
        unobservedLiveTarget = null;
      }
      return { target, scrollTop };
    },
    arrival: {
      ...writer.arrivalReadback,
      writeExact(caller, value, tolerance) {
        writes.push({ caller, value });
        return writer.arrivalReadback.writeExact(caller, value, tolerance);
      },
    },
    pinBottom(caller, value) {
      writes.push({ caller, value });
      return writer.pinBottom(caller, value);
    },
    writeFrame(caller, value, target, scale) {
      writes.push({ caller, value });
      return writer.writeFrame(caller, value, target, scale);
    },
    liveContentActive: () => liveContentActive,
    prefersReducedMotion: () => false,
    scrollGrid: grid,
    forceNextSpringTickTrace: writer.forceNextSpringTickTrace,
    clampSeq: writer.clampSeq,
    reportWriteRefusal: (event) => {
      refusalEvents.push({ ...event });
    },
  };

  const spring = createSpringChase(deps);
  return {
    spring,
    writes,
    refusalEvents,
    forcedGeometryReads: () => forcedGeometryReadCount,
    getScrollTop: () => scrollTop,
    velocity: () => spring.velocityForTest(),
    setAttached: (value: boolean) => { attached = value; },
    setTarget: (value: number) => {
      target = value;
    },
    // DOM growth is visible to a live read before the controller receives it.
    setUnobservedLiveTarget: (value: number | null) => {
      unobservedLiveTarget = value;
    },
    getTarget: () => target,
    setLiveContentActive: (active: boolean) => {
      liveContentActive = active;
    },
    setSelectionActive: (active: boolean) => {
      selectionActive = active;
    },
    setRefuseWrites: (refuse: boolean) => {
      refuseWrites = refuse;
    },
  };
}

/** One clock per test. Shared workers evaluate this module once, so
 * each suite installs its own hooks and owns the clock they advance. */
export function installSpringHarness() {
  let clock: FakeRafClock;
  beforeEach(() => {
    clock = installFakeRafClock();
    __resetSpringFrameBatcherForTest();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    // Disabling flushes any pending lines to the file binding.
    clearUiRenderTrace();
    setUiRenderTraceEnabled(false);
  });

  function frame(ms?: number, animationTimestamp?: number): void {
    clock.tick(ms, animationTimestamp);
  }

  /** Per-frame scrollTop displacements over `frames` ticks. */
  function displacements(h: Harness, frames: number): number[] {
    const out: number[] = [];
    for (let i = 0; i < frames; i++) {
      const before = h.getScrollTop();
      frame();
      out.push(h.getScrollTop() - before);
    }
    return out;
  }

  /** Model velocities keep the fractional changes a snapped position loses. */
  function velocities(h: Harness, frames: number, ms = 16.67): number[] {
    const out: number[] = [];
    for (let i = 0; i < frames; i++) {
      frame(ms);
      out.push(h.velocity());
    }
    return out;
  }

  return {
    frame, velocities, displacements,
    now: () => clock.now(),
    advanceClock: (ms: number) => clock.advance(ms),
    pendingRafCount: () => clock.pendingCount(),
  };
}
