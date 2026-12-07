import { afterEach, describe, expect, it, vi } from 'vitest';
import { nowMs } from './clock';

afterEach(() => {
  vi.useRealTimers();
});

describe('nowMs', () => {
  it('does not go backwards', () => {
    const first = nowMs();
    expect(nowMs()).toBeGreaterThanOrEqual(first);
  });

  it('moves with fake timers installed after import', () => {
    vi.useFakeTimers();
    const start = nowMs();
    vi.advanceTimersByTime(250);
    expect(nowMs() - start).toBe(250);
  });

  it('ignores wall-clock jumps', () => {
    vi.useFakeTimers();
    const start = nowMs();
    vi.setSystemTime(Date.now() + 60 * 60_000);
    expect(nowMs()).toBe(start);
  });
});
