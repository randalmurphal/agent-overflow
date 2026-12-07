/**
 * Monotonic milliseconds for measuring elapsed time and scheduling against a
 * deadline. Wall-clock reads (timestamps, sleep-gap detection) use
 * `Date.now()`; backend-relative time uses `transport/backendClock.ts`.
 *
 * Reads `performance.now()` on every call, so fake timers installed after
 * import (Vitest, Playwright's page clock) move it. A Vitest `toFake` list
 * must name `'performance'` for it to move.
 */
export function nowMs(): number {
  return performance.now();
}
