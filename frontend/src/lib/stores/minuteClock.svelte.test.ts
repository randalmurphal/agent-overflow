import { flushSync } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { getMinuteNow, resetMinuteClockForTest } from './minuteClock.svelte';

describe('minuteClock', () => {
  afterEach(() => {
    resetMinuteClockForTest();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it('reads safely inside $derived on first arm and re-derives on minute tick', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-01T00:00:00Z'));
    resetMinuteClockForTest();

    const seen: number[] = [];
    const cleanup = $effect.root(() => {
      const now = $derived(getMinuteNow());
      $effect(() => {
        seen.push(now);
      });
    });
    try {
      flushSync();
      expect(seen).toEqual([Date.parse('2026-12-01T00:00:00Z')]);

      await vi.advanceTimersByTimeAsync(60_000);
      flushSync();
      expect(seen).toEqual([
        Date.parse('2026-12-01T00:00:00Z'),
        Date.parse('2026-12-01T00:01:00Z'),
      ]);
    } finally {
      cleanup();
    }
  });

  it('pauses interval ticks while hidden and refreshes immediately when visible again', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-01T00:00:00Z'));
    resetMinuteClockForTest();
    let hidden = false;
    vi.spyOn(document, 'hidden', 'get').mockImplementation(() => hidden);

    const t0 = getMinuteNow();
    expect(t0).toBe(Date.parse('2026-12-01T00:00:00Z'));

    await vi.advanceTimersByTimeAsync(60_000);
    expect(getMinuteNow()).toBe(t0 + 60_000);

    // Hiding stops the 60s timer: advancing time while hidden must not tick.
    hidden = true;
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(180_000);
    expect(getMinuteNow()).toBe(t0 + 60_000);

    // Returning to visible refreshes immediately and restarts the 60s cadence.
    hidden = false;
    document.dispatchEvent(new Event('visibilitychange'));
    expect(getMinuteNow()).toBe(t0 + 240_000);

    await vi.advanceTimersByTimeAsync(60_000);
    expect(getMinuteNow()).toBe(t0 + 300_000);
  });
});
