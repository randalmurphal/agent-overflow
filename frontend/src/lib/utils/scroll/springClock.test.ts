import { expect, it } from 'vitest';
import { makeHarness, installSpringHarness } from '../../../test/helpers/springHarness';
import { __resetSpringFrameBatcherForTest } from './spring';
import { getObservedDisplayFramePeriodMs } from './cadence';

const { frame, now } = installSpringHarness();

it.each([[144, 165], [165, 144]])(
  'keeps cruise steps even at %iHz when animation timestamps follow a %iHz clock',
  (displayHz, timestampHz) => {
    const h = makeHarness({ quantize: true });
    h.setTarget(100_000);
    h.spring.start();
    const interval = 1000 / displayHz;
    const timestampInterval = 1000 / timestampHz;
    const steps: number[] = [];
    for (let tick = 0; tick < displayHz * 3; tick++) {
      const before = h.getScrollTop();
      frame(interval, Math.floor((now() + interval) / timestampInterval) * timestampInterval);
      if (tick >= displayHz * 2) steps.push(h.getScrollTop() - before);
    }
    // The steady 1620 px/s trajectory needs only the two adjacent grid steps.
    // A clock from the other output introduces short, long or repeated steps.
    const distancePerRefresh = 1620 / displayHz;
    expect(h.velocity()).toBeCloseTo(27);
    expect(Math.min(...steps)).toBe(Math.floor(distancePerRefresh));
    expect(Math.max(...steps)).toBe(Math.ceil(distancePerRefresh));
    expect(steps.reduce((sum, step) => sum + step, 0)).toBeCloseTo(1620, 0);
    // Shared cadence must learn the delivered panel rate, not the foreign timestamp clock.
    expect(getObservedDisplayFramePeriodMs()).toBeCloseTo(interval, 1);
    h.spring.cancel();

    // Restarting a fresh chase after parking must step frame 1 at the delivered
    // display rate rather than jumping at the foreign timestamp clock's period.
    const restarted = makeHarness();
    restarted.setTarget(40);
    restarted.spring.markTargetChanged();
    restarted.spring.start();
    const beforeRestart = restarted.getScrollTop();
    frame(interval, Math.floor((now() + interval) / timestampInterval) * timestampInterval);
    const restartedFrame1 = restarted.getScrollTop() - beforeRestart;
    restarted.spring.cancel();

    // Reference: frame 1 on a matching displayHz/displayHz clock.
    __resetSpringFrameBatcherForTest();
    const native = makeHarness();
    native.setTarget(40);
    native.spring.markTargetChanged();
    native.spring.start();
    const beforeNative = native.getScrollTop();
    frame(interval, now() + interval);
    const nativeFrame1 = native.getScrollTop() - beforeNative;
    native.spring.cancel();

    expect(restartedFrame1).toBeCloseTo(nativeFrame1, 3);
  },
);

it('learns 240Hz cadence under a 60Hz foreign timestamp clock for cold frames and restarted springs', () => {
  const interval = 1000 / 240;
  const timestampInterval = 1000 / 60;
  const nextForeignTs = () => Math.floor((now() + interval) / timestampInterval) * timestampInterval;

  // Cold start (frames 1..8) must NOT double-count elapsed time when the
  // foreign 60Hz presentation timestamp jumps after repeated frames.
  const runCold8 = (foreign: boolean): number[] => {
    const h = makeHarness({ quantize: true });
    h.setTarget(40);
    h.spring.markTargetChanged();
    h.spring.start();
    const positions: number[] = [];
    for (let tick = 0; tick < 8; tick++) {
      const ts = foreign ? nextForeignTs() : now() + interval;
      frame(interval, ts);
      positions.push(h.getScrollTop());
    }
    h.spring.cancel();
    return positions;
  };
  const coldForeign = runCold8(true);
  __resetSpringFrameBatcherForTest();
  const coldNative = runCold8(false);
  expect(coldForeign).toEqual(coldNative);
  expect(getObservedDisplayFramePeriodMs()).toBeCloseTo(interval, 1);

  // Reset and train under 240Hz delivery with 60Hz timestamps, then park.
  __resetSpringFrameBatcherForTest();
  const trainer = makeHarness({ quantize: true });
  trainer.setTarget(100_000);
  trainer.spring.start();
  for (let tick = 0; tick < 240; tick++) {
    frame(interval, nextForeignTs());
  }
  expect(getObservedDisplayFramePeriodMs()).toBeCloseTo(interval, 1);
  trainer.spring.cancel();

  // Restarted 40px chase must step at 240Hz (~0.196px), not 60Hz (~1.10px).
  const restarted = makeHarness();
  restarted.setTarget(40);
  restarted.spring.markTargetChanged();
  restarted.spring.start();
  const beforeRestart = restarted.getScrollTop();
  frame(interval, nextForeignTs());
  const frame1Move = restarted.getScrollTop() - beforeRestart;
  expect(frame1Move).toBeGreaterThan(0.15);
  expect(frame1Move).toBeLessThan(0.3);
  restarted.spring.cancel();
});

it.each([60, 120, 165])(
  'steps identically at %iHz whether or not callback time jitters around vsync-aligned timestamps',
  (displayHz) => {
    const interval = 1000 / displayHz;
    const run = (jitter: boolean): number[] => {
      const h = makeHarness({ quantize: true, dpr: 2.625 });
      h.setTarget(1000);
      h.spring.markTargetChanged();
      h.spring.start();
      let seed = 7;
      let timestamp = now();
      let target = 1000;
      const steps: number[] = [];
      for (let tick = 0; tick < displayHz * 3; tick++) {
        if (tick % Math.round(displayHz / 8) === 0) {
          target += 20;
          h.setTarget(target);
          h.spring.markTargetChanged();
        }
        seed = (seed * 1103515245 + 12345) % 2147483648;
        // Callback time lands up to 30% of a frame late or early; the
        // timestamp stays on the display clock.
        const skew = jitter ? (seed / 2147483648 - 0.5) * 0.6 * interval : 0;
        timestamp += interval;
        const before = h.getScrollTop();
        frame(timestamp + skew - now(), timestamp);
        steps.push(Math.round((h.getScrollTop() - before) * 2.625));
      }
      h.spring.cancel();
      __resetSpringFrameBatcherForTest();
      return steps;
    };
    const steady = run(false);
    const jittered = run(true);
    expect(jittered).toEqual(steady);
  },
);
