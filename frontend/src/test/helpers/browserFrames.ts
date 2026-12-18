// Frame-stepping helpers for the real-Chromium `browser` vitest project.
// happy-dom suites fake time; these tests instead wait on the real engine —
// a frame at a time — for ResizeObserver deliveries, scroll events, and
// layout to settle.

import { onTestFinished, vi } from 'vitest';
import { cdp } from 'vitest/browser';

export function raf(): Promise<void> {
  return new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
}

/**
 * Holds the page clock through a gesture and advances it one frame's worth per
 * frame, so consecutive wheel events stay inside one gesture session however
 * long the runner takes to deliver them. `release` returns the real clock.
 */
export function holdGestureClock(): { frames(count: number): Promise<void>; release(): void } {
  let now = performance.now();
  const spy = vi.spyOn(performance, 'now').mockImplementation(() => now);
  let released = false;
  const release = () => {
    if (released) return;
    released = true;
    spy.mockRestore();
  };
  onTestFinished(release);
  return {
    async frames(count: number) {
      for (let i = 0; i < count; i++) {
        await raf();
        now += 16;
      }
    },
    release,
  };
}

/**
 * How long `waitFor`, and Testing Library's find queries and waitFor
 * (setup.browser.ts), wait by default: far above any settle on a loaded
 * runner, and below the suite's hang timeout so the label names the wait.
 */
export const SETTLE_TIMEOUT_MS = 20_000;

// Poll an observable predicate once a frame until it holds. The bound is
// wall-clock time, not a frame count: work that yields between frames (a
// chunked scan, a measurement pass) takes more frames on a slow runner, and
// a frame budget would fail it there.
export async function waitFor(
  predicate: () => boolean,
  label: string,
  timeoutMs = SETTLE_TIMEOUT_MS,
): Promise<void> {
  const deadline = performance.now() + timeoutMs;
  for (;;) {
    if (predicate()) return;
    if (performance.now() >= deadline) throw new Error(`timed out after ${timeoutMs} ms waiting for: ${label}`);
    await raf();
  }
}

// Wait until the virtual lists under `root` have placed their rows. A row
// mounts hidden until its first measurement, and a measurement can mount
// the next row, so a list goes on changing its rows' and its own styles
// for several frames after it mounts, more on a slow runner. A test that
// watches for changes under a list waits for this first.
export function virtualRowsPlaced(root: ParentNode): Promise<void> {
  return waitFor(
    () => root.querySelector('[data-virtual-row]') !== null && root.querySelector('[data-virtual-row][style*="visibility"]') === null,
    'the virtual rows placed',
  );
}

// Assert that a predicate holds within `frames` frames: for behavior whose
// claim is a frame count (an install inside a presentation ceiling), not
// for waiting on a settle.
export async function withinFrames(
  predicate: () => boolean,
  label: string,
  frames: number,
): Promise<void> {
  for (let i = 0; i < frames; i++) {
    if (predicate()) return;
    await raf();
  }
  if (predicate()) return;
  throw new Error(`not within ${frames} frames: ${label}`);
}

// These cases supply the travel themselves. WebKit scrolls even on a
// synthetic wheel, so cancel the default after the app has seen the input.
export function wheelIntent(target: Element, deltaY: number): void {
  target.addEventListener('wheel', (event) => event.preventDefault(), { once: true });
  target.dispatchEvent(new WheelEvent('wheel', { bubbles: true, cancelable: true, deltaY }));
}

/**
 * A real wheel at a point in this frame (CDP `Input.dispatchMouseEvent`), so
 * the compositor scrolls and events arrive in the browser's own order.
 * `userEvent.wheel` first scrolls its target into view, moving the scroller
 * by itself. The test runs in a scaled iframe: the point must lie inside it.
 */
export async function wheelAt(x: number, y: number, deltaY: number): Promise<void> {
  const frame = window.frameElement?.getBoundingClientRect();
  const scale = frame ? frame.width / window.innerWidth : 1;
  await cdp().send('Input.dispatchMouseEvent', {
    type: 'mouseWheel',
    x: (frame?.left ?? 0) + x * scale,
    y: (frame?.top ?? 0) + y * scale,
    deltaX: 0,
    deltaY: deltaY * scale,
  });
}

export function wait(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}
