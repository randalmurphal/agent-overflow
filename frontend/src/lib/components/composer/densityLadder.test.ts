import { afterEach, describe, expect, it, vi } from 'vitest';

import { measureDensity, watchDensity } from './densityLadder';

/**
 * jsdom does no layout, so scrollWidth is scripted per rung: the getter
 * reads the attribute the measurer sets, the same coupling the real CSS
 * provides (a denser rung hides content and shrinks scrollWidth).
 */
function elementWithWidths(
  clientWidth: number,
  scrollWidthFor: (density: string | undefined) => number,
): HTMLElement {
  const el = document.createElement('div');
  Object.defineProperty(el, 'clientWidth', { configurable: true, get: () => clientWidth });
  Object.defineProperty(el, 'scrollWidth', {
    configurable: true,
    get: () => scrollWidthFor(el.dataset.density),
  });
  return el;
}

const RUNGS = ['roomy', 'mid', 'dense'] as const;

describe('measureDensity', () => {
  it('picks the roomiest rung that fits', () => {
    const el = elementWithWidths(400, (d) => (d === 'roomy' ? 600 : d === 'mid' ? 390 : 200));
    expect(measureDensity(el, RUNGS)).toBe('mid');
  });

  it('reads a child that ends inside the end padding as overflow', () => {
    // scrollWidth never passes clientWidth here (the overflow sits on the
    // padding), so only the box reading can see it.
    const el = elementWithWidths(400, () => 400);
    el.style.paddingRight = '10px';
    Object.defineProperty(el, 'getBoundingClientRect', {
      configurable: true,
      value: () => ({ left: 0, right: 400, width: 400 }),
    });
    const child = document.createElement('span');
    Object.defineProperty(child, 'getBoundingClientRect', {
      configurable: true,
      value: () => ({ left: 300, right: el.dataset.density === 'dense' ? 380 : 398 }),
    });
    el.append(child);
    document.body.append(el);
    try {
      expect(measureDensity(el, RUNGS)).toBe('dense');
    } finally {
      el.remove();
    }
  });

  it('falls to the densest rung when nothing fits, and restores the attribute', () => {
    const el = elementWithWidths(100, () => 600);
    el.dataset.density = 'mid';
    expect(measureDensity(el, RUNGS)).toBe('dense');
    expect(el.dataset.density).toBe('mid');
  });

  it('keeps a known rung when the element has no width, else the roomiest', () => {
    const known = elementWithWidths(0, () => 600);
    known.dataset.density = 'dense';
    expect(measureDensity(known, RUNGS)).toBe('dense');
    const unknown = elementWithWidths(0, () => 600);
    unknown.dataset.density = 'stale';
    expect(measureDensity(unknown, RUNGS)).toBe('roomy');
  });

  it('keeps the rung when the element is only as wide as its own padding', () => {
    // Nothing fits: every rung overflows the 20px the padding gives.
    const el = elementWithWidths(20, () => 150);
    el.style.paddingLeft = '10px';
    el.style.paddingRight = '10px';
    document.body.append(el);
    try {
      el.dataset.density = 'roomy';
      expect(measureDensity(el, RUNGS)).toBe('roomy');
      el.dataset.density = 'mid';
      expect(measureDensity(el, RUNGS)).toBe('mid');
      // One pixel of room is a width: the densest rung is the answer.
      el.style.paddingRight = '9px';
      expect(measureDensity(el, RUNGS)).toBe('dense');
      // clientWidth rounds a 19.6px box to 20: under a pixel is no room.
      el.style.paddingLeft = '9.8px';
      el.style.paddingRight = '9.8px';
      expect(measureDensity(el, RUNGS)).toBe('mid');
    } finally {
      el.remove();
    }
  });
});

describe('watchDensity', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('reads once on attach and again when a child mounts, then disposes cleanly', async () => {
    const el = document.createElement('div');
    document.body.append(el);
    const read = vi.fn(() => 'roomy');
    const apply = vi.fn();
    const stop = watchDensity(el, read, apply);
    await new Promise((resolve) => requestAnimationFrame(() => resolve(undefined)));
    expect(read).toHaveBeenCalledTimes(1);
    expect(apply).toHaveBeenCalledTimes(1);

    el.append(document.createElement('span'));
    await new Promise((resolve) => setTimeout(resolve, 0));
    await new Promise((resolve) => requestAnimationFrame(() => resolve(undefined)));
    expect(read).toHaveBeenCalledTimes(2);
    expect(apply).toHaveBeenCalledTimes(2);

    stop();
    el.append(document.createElement('span'));
    await new Promise((resolve) => setTimeout(resolve, 0));
    await new Promise((resolve) => requestAnimationFrame(() => resolve(undefined)));
    expect(read).toHaveBeenCalledTimes(2);
    expect(apply).toHaveBeenCalledTimes(2);
    el.remove();
  });

  // happy-dom's ResizeObserver never delivers and its frames run on a
  // timer, so both are captured and driven by hand.
  function captureObserverAndFrames() {
    const frames: FrameRequestCallback[] = [];
    vi.stubGlobal('requestAnimationFrame', (callback: FrameRequestCallback) => frames.push(callback));
    vi.stubGlobal('cancelAnimationFrame', () => {});
    const observed: Element[] = [];
    const unobserved: Element[] = [];
    let deliver: () => void = () => {
      throw new Error('no ResizeObserver was created');
    };
    vi.stubGlobal('ResizeObserver', class {
      constructor(callback: ResizeObserverCallback) {
        deliver = () => callback([], this as unknown as ResizeObserver);
      }
      observe(target: Element): void {
        observed.push(target);
      }
      unobserve(target: Element): void {
        unobserved.push(target);
      }
      disconnect(): void {}
    });
    return {
      observed,
      unobserved,
      deliver: () => deliver(),
      runFrame: () => {
        const callbacks = frames.splice(0);
        if (callbacks.length === 0) throw new Error('expected a queued frame');
        for (const callback of callbacks) callback(0);
      },
    };
  }

  it('reads the rung in the delivery and applies that rung in the next frame', () => {
    const env = captureObserverAndFrames();
    const el = document.createElement('div');
    let rung = 'roomy';
    const read = vi.fn(() => rung);
    const applied: string[] = [];
    const stop = watchDensity(el, read, (value) => applied.push(value));
    env.runFrame();
    expect(applied).toEqual(['roomy']);

    // The delivery sees the painted layout; nothing is written inside it.
    rung = 'mid';
    env.deliver();
    expect(read).toHaveBeenCalledTimes(2);
    expect(applied).toEqual(['roomy']);

    // The layout between the two frames reads denser. The frame applies
    // what the delivery read and does not read again.
    rung = 'dense';
    env.runFrame();
    expect(read).toHaveBeenCalledTimes(2);
    expect(applied).toEqual(['roomy', 'mid']);
    stop();
  });

  it('applies the newest delivery when two arrive before the frame', () => {
    const env = captureObserverAndFrames();
    const el = document.createElement('div');
    let rung = 'roomy';
    const applied: string[] = [];
    const stop = watchDensity(el, () => rung, (value) => applied.push(value));
    env.runFrame();
    rung = 'dense';
    env.deliver();
    rung = 'mid';
    env.deliver();
    env.runFrame();
    expect(applied).toEqual(['roomy', 'mid']);
    stop();
  });

  it('reads the new children in the frame after a child list change and asks for a delivery', async () => {
    const env = captureObserverAndFrames();
    const el = document.createElement('div');
    const first = document.createElement('span');
    el.append(first);
    document.body.append(el);
    let rung = 'roomy';
    const read = vi.fn(() => rung);
    const applied: string[] = [];
    const stop = watchDensity(el, read, (value) => applied.push(value));
    env.runFrame();
    expect(env.observed).toEqual([el, first]);

    // A rung delivered for the old children is not applied to the new ones.
    rung = 'mid';
    env.deliver();
    first.remove();
    await Promise.resolve();
    expect(env.unobserved).toEqual([el]);
    expect(env.observed).toEqual([el, first, el]);
    rung = 'dense';
    env.runFrame();
    expect(applied).toEqual(['roomy', 'dense']);

    // The delivery that observation produces corrects a frame-time read.
    rung = 'roomy';
    env.deliver();
    env.runFrame();
    expect(applied).toEqual(['roomy', 'dense', 'roomy']);
    stop();
    el.remove();
  });
});
