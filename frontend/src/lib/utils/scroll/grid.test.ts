import { describe, expect, it, vi } from 'vitest';
vi.unmock('./grid');
import { sampleScrollPosition } from './position';
import { documentScrollGrid, measureScrollGrid, ScrollGrid } from './grid';
import { trackLiveListeners } from '../../../test/helpers/liveListeners';

describe('scroll grid measurement', () => {
  it.each([1, 0.8, 2/3, 0.5, 1/2.625, 1.25, 2])('measures quantum %s under rounding, flooring, and limited readback precision', (quantum) => {
    for (const floor of [false, true]) {
      for (const precision of [0, 32]) {
        const read = (v: number) => {
          const pixels = floor ? Math.floor(v / quantum) : Math.round(v / quantum);
          const position = pixels * quantum;
          return precision ? Math.round(position * precision) / precision : position;
        };
        const grid = measureScrollGrid(read);
        const el = document.createElement('div');
        el.scrollBy = (options?: ScrollToOptions | number, y?: number) => {
          const step = typeof options === 'number' ? y : options?.top;
          el.scrollTop = read(el.scrollTop + (step ?? 0));
        };
        expect(grid.quantum).toBeCloseTo(quantum, precision ? 2 : 6);
        for (const initial of [300, 1000, 10000]) {
          let current = read(initial);
          for (const direction of [1, -1, 1]) {
            for (let event = 0; event < 100; event++) {
              el.scrollTop = current;
              const target = direction > 0 ? 20000 : -20000;
              const sample = sampleScrollPosition(current + direction * grid.quantum, current, target, grid);
              const next = grid.applyRelativePosition(el, current, target, sample);
              expect((next - current) * direction).toBeGreaterThan(0);
              expect(Math.abs(next - current) - quantum).toBeCloseTo(0, precision ? 1 : 6);
              current = next;
            }
          }
        }
      }
    }
  });
  it('keeps the measured bias if backward writes round differently', () => {
    const grid = measureScrollGrid((request, from) =>
      request < from ? Math.round(request) : Math.floor(request));
    const el = document.createElement('div');
    const send = vi.spyOn(el, 'scrollBy');
    grid.applyRelativePosition(el, 1, 3, sampleScrollPosition(2, 1, 3, grid));
    expect(send).toHaveBeenCalledWith({ top: 1.5, behavior: 'instant' });
  });

  it('rejects invalid measurements before any motion starts', () => {
    expect(() => new ScrollGrid(0)).toThrow(RangeError);
    expect(() => new ScrollGrid(1, -1)).toThrow(RangeError);
    expect(() => new ScrollGrid(1, 0, NaN)).toThrow(RangeError);
  });

  it('fails clearly on an unscrollable calibration surface', () => {
    expect(() => measureScrollGrid(() => 0)).toThrow('could not advance');
  });

  it('recalibrates documentScrollGrid on visualViewport resize and inline zoom changes without window resize', () => {
    let quantum = 1;
    let visualScale = 1;
    const vvListeners: Array<() => void> = [];
    const origScrollTopDesc = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollTop');
    const origScrollByDesc = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollBy');
    let probeTop = 0;
    Object.defineProperty(HTMLElement.prototype, 'scrollTop', {
      configurable: true,
      get: () => probeTop,
      set: (v: number) => {
        probeTop = Math.round(v / quantum) * quantum;
      },
    });
    Object.defineProperty(HTMLElement.prototype, 'scrollBy', {
      configurable: true,
      value: (arg: ScrollToOptions | number, y?: number) => {
        const top = typeof arg === 'number' ? (y ?? 0) : (arg?.top ?? 0);
        probeTop = Math.round((probeTop + top) / quantum) * quantum;
      },
    });
    const fakeVisualViewport = {
      get scale() {
        return visualScale;
      },
      addEventListener: (_type: string, cb: () => void) => {
        vvListeners.push(cb);
      },
      removeEventListener: (_type: string, cb: () => void) => {
        vvListeners.splice(vvListeners.indexOf(cb), 1);
      },
    };
    const origVV = Object.getOwnPropertyDescriptor(window, 'visualViewport');
    Object.defineProperty(window, 'visualViewport', {
      configurable: true,
      get: () => fakeVisualViewport,
    });
    try {
      const g1 = documentScrollGrid(document);
      expect(g1.quantum).toBeCloseTo(1, 5);

      // Pinch-zoom changes visualViewport.scale and fires visualViewport resize (no window resize).
      quantum = 0.5;
      visualScale = 2;
      for (const cb of vvListeners) cb();
      const g2 = documentScrollGrid(document);
      expect(g2.quantum).toBeCloseTo(0.5, 5);

      // Inline CSS zoom change without any resize event invalidates cache immediately.
      quantum = 0.8;
      document.documentElement.style.zoom = '1.25';
      const g3 = documentScrollGrid(document);
      expect(g3.quantum).toBeCloseTo(0.8, 5);
    } finally {
      document.documentElement.style.zoom = '';
      if (origScrollTopDesc) Object.defineProperty(HTMLElement.prototype, 'scrollTop', origScrollTopDesc);
      else delete (HTMLElement.prototype as unknown as Record<string, unknown>).scrollTop;
      if (origScrollByDesc) Object.defineProperty(HTMLElement.prototype, 'scrollBy', origScrollByDesc);
      else delete (HTMLElement.prototype as unknown as Record<string, unknown>).scrollBy;
      if (origVV) Object.defineProperty(window, 'visualViewport', origVV);
      else delete (window as unknown as Record<string, unknown>).visualViewport;
    }
  });

  // Each test starts from the store's reset, so this also proves it runs.
  it('measures a document once and listens for its resizes once', () => {
    const tracker = trackLiveListeners(window, window.visualViewport);

    documentScrollGrid(document);
    documentScrollGrid(document);

    expect(tracker.live()).toBe(window.visualViewport ? 2 : 1);
    tracker.restore();
  });

  // Run twice: the second run starts from whatever the first left behind.
  it.each(['first', 'second'])('a window resize rechecks the computed zoom of a cached grid (%s run)', () => {
    let quantum = 1;
    let zoom = '1';
    const origScrollTopDesc = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollTop');
    const origScrollByDesc = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollBy');
    let probeTop = 0;
    Object.defineProperty(HTMLElement.prototype, 'scrollTop', {
      configurable: true,
      get: () => probeTop,
      set: (v: number) => {
        probeTop = Math.round(v / quantum) * quantum;
      },
    });
    Object.defineProperty(HTMLElement.prototype, 'scrollBy', {
      configurable: true,
      value: (arg: ScrollToOptions | number, y?: number) => {
        const top = typeof arg === 'number' ? (y ?? 0) : (arg?.top ?? 0);
        probeTop = Math.round((probeTop + top) / quantum) * quantum;
      },
    });
    const computed = vi.spyOn(window, 'getComputedStyle').mockImplementation(() => ({ zoom }) as CSSStyleDeclaration);
    try {
      window.dispatchEvent(new Event('resize'));
      expect(documentScrollGrid(document).quantum).toBeCloseTo(1, 5);
      quantum = 0.5;
      zoom = '2';
      expect(documentScrollGrid(document).quantum, 'cached until a resize').toBeCloseTo(1, 5);

      window.dispatchEvent(new Event('resize'));

      expect(documentScrollGrid(document).quantum).toBeCloseTo(0.5, 5);
    } finally {
      computed.mockRestore();
      if (origScrollTopDesc) Object.defineProperty(HTMLElement.prototype, 'scrollTop', origScrollTopDesc);
      else delete (HTMLElement.prototype as unknown as Record<string, unknown>).scrollTop;
      if (origScrollByDesc) Object.defineProperty(HTMLElement.prototype, 'scrollBy', origScrollByDesc);
      else delete (HTMLElement.prototype as unknown as Record<string, unknown>).scrollBy;
    }
  });
});
