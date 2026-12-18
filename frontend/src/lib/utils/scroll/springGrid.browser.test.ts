import { afterEach, expect, it } from 'vitest';
import { installFakeRafClock } from '../../../test/helpers/fakeRafClock';
import { createSpringChase, __resetSpringFrameBatcherForTest } from './spring';
import { documentScrollGrid } from './grid';
import { ScrollGrid } from './position';
import { createWriteChokepoint } from './chokepoint';
import { createScrollLedger } from './ledger';
import { SpringMotion } from './motion';

const originalZoom = document.documentElement.style.zoom;
afterEach(() => {
  document.documentElement.style.zoom = originalZoom;
  window.dispatchEvent(new Event('resize'));
});

it.each([1, 1.25, 1.5, 2, 0.95, 0.9, 0.8, 0.75].flatMap((zoom) =>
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
  const clock = installFakeRafClock();
  let frameIndex = 0;
  __resetSpringFrameBatcherForTest();
  const reference = new SpringMotion();
  let referenceTop = 96;
  const continuousGrid = new ScrollGrid(1e-8);
  const accept = (_: number, position: number) => position;
  const grid = documentScrollGrid(document);
  const ledger = createScrollLedger(() => grid);
  let target = 160;
  let nextGrowth = 1000 / 7.5;
  ledger.claimPosition(scroller, 96);
  referenceTop = scroller.scrollTop;
  const writes = createWriteChokepoint({
    getScrollEl: () => scroller,
    ledger,
    followBlock: () => null,
    waitForScroll: () => {},
    noteProgrammaticWrite: () => {},
    traceState: () => ({ owner: 'following', pauseDepth: 0 }),
  });
  const spring = createSpringChase({
    getScrollEl: () => scroller, canFollow: () => true,
    selectionActive: () => false,
    targetScrollTop: () => target, currentScrollTop: () => scroller.scrollTop,
    readBottomGeometry: () => ledger.readBottomGeometry(scroller),
    currentClientHeight: () => scroller.clientHeight,
    arrival: writes.arrivalReadback,
    pinBottom: writes.pinBottom,
    writeFrame: writes.writeFrame,
    liveContentActive: () => true, prefersReducedMotion: () => false,
    scrollGrid: () => grid, forceNextSpringTickTrace: () => {},
    clampSeq: () => ledger.clampSeq(),
    reportWriteRefusal: () => { throw new Error('A calibrated scrollable element refused motion'); },
  });
  try {
    spring.start();
    for (; frameIndex < hz * 5 && (scroller.scrollTop !== target || (streaming && clock.now() < 3000)); frameIndex++) {
      clock.advance(1000 / hz);
      const now = clock.now();
      if (streaming && now < 3000 && now >= nextGrowth) {
        target += 20;
        nextGrowth += 1000 / 7.5;
        content.style.height = `${target + 100}px`;
        spring.markTargetChanged();
      }
      clock.tick(0);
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
