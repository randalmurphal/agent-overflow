import { expect, it } from 'vitest';
import { ChaseCadence } from './glideMeter';

function warm(cadence: ChaseCadence, periodMs: number, ticks = 8): void {
  for (let i = 0; i < ticks; i++) cadence.tick(periodMs, 0.2, 0, false, false);
}

it('counts delivered-frame holes and late callbacks against the measured period', () => {
  const c = new ChaseCadence();
  warm(c, 6.06);
  expect(c.periodMs).toBeCloseTo(6.06);
  expect(c.tick(12.12, 0.3, 1, true, false)).toBe(2);
  expect(c.tick(30.3, 0.3, 1, true, false)).toBe(5);
  expect(c.tick(6.06, 4.1, 1, true, false)).toBe(1);
  expect(c.droppedFrames).toBe(5);
  expect(c.maxHoleFrames).toBe(5);
  expect(c.lateTicks).toBe(1);
});

it('flags uneven write intervals and multi-quantum step jumps, not steady cadences', () => {
  const even = new ChaseCadence();
  warm(even, 8.33);
  for (let i = 0; i < 12; i++) even.tick(8.33, 0.1, i % 2 ? 1 : 0, i % 2 === 1, false);
  expect(even.unevenWrites).toBe(0);
  expect(even.stepJumps).toBe(0);

  const uneven = new ChaseCadence();
  warm(uneven, 8.33);
  const steps = [1, 0, 1, 1, 0, 0, 1, 0, 1];
  for (const step of steps) uneven.tick(8.33, 0.1, step, step > 0, false);
  expect(uneven.writes).toBe(5);
  expect(uneven.unevenWrites).toBe(3);

  const jumpy = new ChaseCadence();
  warm(jumpy, 8.33);
  for (const step of [1, 1, 3, 1, 0, 2]) jumpy.tick(8.33, 0.1, step, step > 0, false);
  expect(jumpy.stepJumps).toBe(3);
});
