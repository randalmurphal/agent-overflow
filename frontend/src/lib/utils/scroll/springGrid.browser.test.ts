import { afterEach, expect, it, vi } from 'vitest';
import { createSpringChase, __resetSpringFrameBatcherForTest } from './spring';
import { documentScrollGrid } from './grid';
import { createScrollLedger } from './ledger';
import { SpringMotion } from './motion';

const originalZoom = document.documentElement.style.zoom;
afterEach(() => {
  vi.restoreAllMocks();
  document.documentElement.style.zoom = originalZoom;
  window.dispatchEvent(new Event('resize'));
});

it.each([1, 1.25, 1.5, 2, 0.8].flatMap((zoom) =>
  [30, 60, 90, 120, 144, 165, 220, 240, 360, 480].flatMap((hz) =>
    [false, true].map((streaming) => ({ zoom, hz, streaming }))),
))('a real scroller at $zoom scale / $hz Hz samples the continuous path through the real relative follow ledger (streaming=$streaming)', ({ zoom, hz, streaming }) => {
  document.documentElement.style.zoom = String(zoom);
  window.dispatchEvent(new Event('resize'));
  const scroller = document.createElement('div');
  scroller.style.cssText = 'width:100px;height:100px;overflow:auto;overflow-anchor:none';
  const content = document.createElement('div');
  content.style.height = '260px';
  scroller.appendChild(content);
  document.body.appendChild(scroller);
  let now = 0;
  let frameIndex = 0;
  const frames = new Map<number, FrameRequestCallback>();
  let nextFrameId = 0;
  vi.spyOn(performance, 'now').mockImplementation(() => now);
  vi.spyOn(window, 'requestAnimationFrame').mockImplementation((cb) => { frames.set(++nextFrameId, cb); return nextFrameId; });
  vi.spyOn(window, 'cancelAnimationFrame').mockImplementation((id) => { frames.delete(id); });
  __resetSpringFrameBatcherForTest();
  const reference = new SpringMotion();
  let referenceTop = 96;
  const continuousGrid = { quantum: 1e-8, writeOffset: 0, readbackError: 0 };
  const accept = (_: number, position: number) => position;
  const grid = documentScrollGrid(document);
  const ledger = createScrollLedger();
  let target = 160;
  let nextGrowth = 1000 / 7.5;
  ledger.writePlacement(scroller, 96, target);
  referenceTop = scroller.scrollTop;
  const spring = createSpringChase({
    getScrollEl: () => scroller, isPaused: () => false, isAtBottom: () => true,
    isEscaped: () => false, selectionActive: () => false,
    targetScrollTop: () => target, currentScrollTop: () => scroller.scrollTop,
    arrival: {
      matches: () => false, record: () => {}, shouldWriteExact: (top) => scroller.scrollTop !== top,
      writeExact: (_, top) => {
        const res = ledger.writeFollow(scroller, top, target, grid);
        if (!res.written) return { status: 'declined', reason: 'unobserved-travel' };
        return { status: 'applied', kind: 'follow', top: res.after, actualDelta: res.actualDelta };
      },
      clear: () => {}, invalidateStale: () => {},
    },
    writeFollow: (_, top, bottomTarget) => {
      const res = ledger.writeFollow(scroller, top, bottomTarget, grid);
      if (!res.written) return { status: 'declined', reason: 'unobserved-travel' };
      return { status: 'applied', kind: 'follow', top: res.after, actualDelta: res.actualDelta };
    },
    liveContentActive: () => true, prefersReducedMotion: () => false,
    scrollGrid: () => grid, forceNextSpringTickTrace: () => {},
    clampSeq: () => ledger.clampSeq(),
    reportWriteRefusal: () => { throw new Error('A calibrated scrollable element refused motion'); },
  });
  try {
    spring.start();
    for (; frameIndex < hz * 5 && (scroller.scrollTop !== target || (streaming && now < 3000)); frameIndex++) {
      now += 1000 / hz;
      if (streaming && now < 3000 && now >= nextGrowth) {
        target += 20;
        nextGrowth += 1000 / 7.5;
        content.style.height = `${target + 100}px`;
        spring.markTargetChanged();
      }
      const callbacks = [...frames.values()];
      frames.clear();
      for (const callback of callbacks) callback(now);
      referenceTop = reference.step(referenceTop, target, 60 / hz, continuousGrid, accept);
      expect(Math.abs(scroller.scrollTop - referenceTop), `frame ${frameIndex}`).toBeLessThanOrEqual(grid.quantum / 2 + grid.readbackError + 1e-3);
    }
    expect(scroller.scrollTop).toBe(target);
    expect(ledger.unackedShift()).toBe(0);
  } finally {
    spring.cancel();
    scroller.remove();
  }
});
