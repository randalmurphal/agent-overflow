import { describe, expect, it, vi } from 'vitest';
vi.unmock('./grid');
import { sampleScrollPosition, ScrollGrid } from './position';
import { applyRelativePosition, documentScrollGrid, measureScrollGrid } from './grid';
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
              const next = applyRelativePosition(el, grid, current, target, sample);
              expect((next - current) * direction).toBeGreaterThan(0);
              expect(Math.abs(next - current) - quantum).toBeCloseTo(0, precision ? 1 : 6);
              current = next;
            }
          }
        }
      }
    }
  });

  it('rejects invalid measurements before any motion starts', () => {
    expect(() => new ScrollGrid(0)).toThrow(RangeError);
    expect(() => new ScrollGrid(1, -1)).toThrow(RangeError);
    expect(() => new ScrollGrid(1, 0, NaN)).toThrow(RangeError);
  });

  it('fails clearly on an unscrollable calibration surface', () => {
    expect(() => measureScrollGrid(() => 0)).toThrow('could not advance');
  });

  it('reuses the measured grid until the visual scale, inline zoom or computed zoom changes', () => {
    const viewport = Object.assign(new EventTarget(), { scale: 1 });
    vi.stubGlobal('visualViewport', viewport);
    const tracker = trackLiveListeners(window, viewport);
    const root = document.documentElement;
    const previousZoom = root.style.zoom;
    let zoom = '1';
    let quantum = 1;
    // happy-dom has no layout. Give each probe the current rounding behavior.
    const computed = vi.spyOn(window, 'getComputedStyle').mockImplementation(() => ({ zoom }) as CSSStyleDeclaration);
    const scroll = vi.spyOn(HTMLElement.prototype, 'scrollBy').mockImplementation(function (
      this: HTMLElement, options?: ScrollToOptions | number, y?: number,
    ) {
      const delta = typeof options === 'number' ? y : options?.top;
      this.scrollTop = Math.round((this.scrollTop + (delta ?? 0)) / quantum) * quantum;
    });
    try {
      const first = documentScrollGrid(document);
      expect(first.quantum).toBeCloseTo(1, 5);
      expect(documentScrollGrid(document)).toBe(first);
      const listeners = tracker.live();
      expect(listeners).toBeGreaterThan(0);

      quantum = 0.5;
      viewport.scale = 2;
      expect(documentScrollGrid(document).quantum).toBeCloseTo(0.5, 5);

      quantum = 0.8;
      root.style.zoom = zoom = '1.25';
      const inline = documentScrollGrid(document);
      expect(inline.quantum).toBeCloseTo(0.8, 5);

      quantum = 0.625;
      zoom = '1.6';
      expect(documentScrollGrid(document)).toBe(inline);
      window.dispatchEvent(new Event('resize'));
      expect(documentScrollGrid(document).quantum).toBeCloseTo(0.625, 5);

      quantum = 0.5;
      zoom = '2';
      viewport.dispatchEvent(new Event('resize'));
      expect(documentScrollGrid(document).quantum).toBeCloseTo(0.5, 5);
      expect(tracker.live()).toBe(listeners);
    } finally {
      root.style.zoom = previousZoom;
      computed.mockRestore();
      scroll.mockRestore();
      tracker.restore();
      vi.unstubAllGlobals();
    }
  });
});
