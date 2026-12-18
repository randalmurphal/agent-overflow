import { onTestFinished, vi } from 'vitest';
import { FrameClock } from './frameClock';

export interface FakeRafClock {
  /** Current monotonic clock value in ms (backed by performance.now()). */
  now(): number;
  /** Advance performance.now() without firing queued rAF callbacks. */
  advance(ms: number): void;
  /** Advance performance.now() by `ms` and fire all currently queued rAF callbacks. */
  tick(ms?: number, frameTimestamp?: number): void;
  /** Number of pending rAF callbacks currently queued. */
  pendingCount(): number;
}

/** Install a clock for the current test, including its teardown. */
export function installFakeRafClock(): FakeRafClock {
  const clock = new FrameClock<number>();
  const request = vi.spyOn(globalThis, 'requestAnimationFrame').mockImplementation(cb => clock.schedule(cb));
  const cancel = vi.spyOn(globalThis, 'cancelAnimationFrame').mockImplementation(handle => clock.cancel(handle));
  const perf = vi.spyOn(performance, 'now').mockImplementation(() => clock.now());
  onTestFinished(() => {
    clock.clearPending();
    perf.mockRestore();
    cancel.mockRestore();
    request.mockRestore();
  });
  return {
    now: () => clock.now(),
    advance: (ms) => clock.advance(ms),
    tick(ms = 16.67, frameTimestamp?: number): void {
      const time = clock.now() + ms;
      clock.tickAt(time, frameTimestamp ?? time);
    },
    pendingCount: () => clock.pendingCount(),
  };
}
