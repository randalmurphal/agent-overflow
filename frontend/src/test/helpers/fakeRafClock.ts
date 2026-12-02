import { vi } from 'vitest';

export interface FakeRafClock {
  /** Current monotonic clock value in ms (backed by performance.now()). */
  now(): number;
  /** Advance performance.now() without firing queued rAF callbacks. */
  advance(ms: number): void;
  /** Advance performance.now() by `ms` and fire all currently queued rAF callbacks. */
  tick(ms?: number, frameTimestamp?: number): void;
  /** Number of pending rAF callbacks currently queued. */
  pendingCount(): number;
  /** Drop all pending rAF callbacks without invoking them. */
  clearPending(): void;
  /** Reset clock to 0, clear pending callbacks, and reset ID counter. */
  reset(): void;
  /** Restore performance.now() and requestAnimationFrame/cancelAnimationFrame. */
  restore(): void;
}

/**
 * Deterministic Map-backed requestAnimationFrame + performance.now() test clock.
 * Callbacks scheduled during a tick are deferred to the next tick, matching
 * browser rAF semantics, and cancelAnimationFrame removes by ID without
 * desynchronizing parallel arrays.
 */
export function installFakeRafClock(): FakeRafClock {
  let current = 0;
  let nextId = 0;
  const pending = new Map<number, FrameRequestCallback>();

  const prevRaf = globalThis.requestAnimationFrame;
  const prevCaf = globalThis.cancelAnimationFrame;

  vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => {
    const id = ++nextId;
    pending.set(id, cb);
    return id;
  });
  vi.stubGlobal('cancelAnimationFrame', (id: number) => {
    pending.delete(id);
  });
  const perfSpy = vi.spyOn(performance, 'now').mockImplementation(() => current);

  return {
    now: () => current,
    advance(ms: number): void {
      current += ms;
    },
    tick(ms = 16.67, frameTimestamp?: number): void {
      current += ms;
      const batch = [...pending.values()];
      pending.clear();
      const ts = frameTimestamp ?? current;
      for (const cb of batch) cb(ts);
    },
    pendingCount: () => pending.size,
    clearPending(): void {
      pending.clear();
    },
    reset(): void {
      current = 0;
      nextId = 0;
      pending.clear();
    },
    restore(): void {
      pending.clear();
      perfSpy.mockRestore();
      vi.stubGlobal('requestAnimationFrame', prevRaf);
      vi.stubGlobal('cancelAnimationFrame', prevCaf);
    },
  };
}
