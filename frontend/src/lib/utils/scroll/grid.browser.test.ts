import { afterEach, expect, it, vi } from 'vitest';
import { documentScrollGrid } from './grid';
import { standaloneScrollHost } from './list';
import { sampleScrollPosition } from './position';
import { createScrollLedger, shiftWithContent } from './ledger';

const originalZoom = document.documentElement.style.zoom;
afterEach(() => {
  document.documentElement.style.zoom = originalZoom;
  window.dispatchEvent(new Event('resize'));
});

it('calibrates the real engine across scale changes without moving an existing scroller', () => {
  const scroller = document.createElement('div');
  scroller.style.cssText = 'position:fixed;width:100px;height:100px;overflow:auto';
  const content = document.createElement('div');
  content.style.height = '1000px';
  scroller.appendChild(content);
  document.body.appendChild(scroller);
  try {
    const send = vi.spyOn(scroller, 'scrollBy');
    const claim = vi.spyOn(scroller, 'scrollTo');
    // CSS zoom provides deterministic scaling within the browser test
    // document. The native WKWebView check exercises page zoom as well.
    for (const zoom of [1, 1.1, 1.15, 1.25, 1.5, 2, 0.95, 0.9, 0.875, 0.8, 0.75, 0.67, 0.5, 1]) {
      document.documentElement.style.zoom = String(zoom);
      window.dispatchEvent(new Event('resize'));
      scroller.scrollTop = 200;
      const before = scroller.scrollTop;
      const nodes = document.querySelectorAll('*').length;
      const grid = documentScrollGrid(document);
      expect(scroller.scrollTop).toBe(before);
      expect(document.querySelectorAll('*').length).toBe(nodes);
      expect(documentScrollGrid(document), 'unchanged scale reuses the measurement').toBe(grid);
      // Enumerate the engine's positions independently of the relative writer.
      // Both ends of this span lie on a step at each scale above. WebKit can
      // report whole pixels even when its steps are fractional.
      const accepted = new Set<number>();
      for (let top = 200; top <= 400; top += 0.25) {
        scroller.scrollTop = top;
        accepted.add(scroller.scrollTop);
      }
      const offsets = [...accepted];
      expect(grid.quantum).toBeCloseTo(200 / (offsets.length - 1), 5);
      scroller.scrollTop = before;

      // The spring carries the continuous position between writes. Accumulating
      // from rounded readbacks would lose the fraction of a step after each one.
      let index = 0;
      const ledger = createScrollLedger(() => grid);
      const checkStep = (k: number) => {
        const current = scroller.scrollTop;
        const target = k > 0 ? 900 : 0;
        index += k;
        const position = sampleScrollPosition(before + index * grid.quantum, current, target, grid);
        const result = ledger.writeFrame(scroller, position, target, grid);
        if (!result.written) throw new Error('unexpected yield');
        expect(result.after, `zoom ${zoom}, step ${index}`).toBeCloseTo(offsets[index], 3);
      };
      for (const direction of [1, -1, 1]) {
        for (let step = 0; step < 30; step++) checkStep(direction);
      }
      for (const k of [3, -3, 7, -7]) checkStep(k);

      // Even a single upward pixel that reached the DOM ahead of its
      // scroll event belongs to the reader. A shift still moves their row.
      const reader = createScrollLedger(() => grid);
      const live = scroller.scrollTop;
      reader.seedIfUnset(live + 1);
      expect(reader.pinBottom(scroller, 900)).toMatchObject({ written: false, travel: -1 });
      reader.observe(live, scroller, grid);
      const shift = reader.writeShift(scroller, 200, 'measured');
      expect(send).toHaveBeenLastCalledWith({ top: shift.sentDelta, behavior: 'instant' });
      expect(shift.actualDelta).toBeCloseTo(200, 3);
      expect(claim).not.toHaveBeenCalled();

      // A drag can deliver less than a step. Its readback can stand
      // still, but the content must never move the other way.
      for (const delta of [0.1, -0.1]) {
        scroller.scrollTop = 104;
        const top = content.getBoundingClientRect().top;
        shiftWithContent(scroller, delta);
        expect((top - content.getBoundingClientRect().top) * delta, `zoom ${zoom}`).toBeGreaterThanOrEqual(0);
      }
    }
  } finally {
    scroller.remove();
  }
});

it.each([[0.8, 100], [0.97, 500_000], [0.9, 2_000_000]])(
  'moves one step each way at zoom %s starting at %s',
  (zoom, start) => {
    document.documentElement.style.zoom = String(zoom);
    const scroller = document.createElement('div');
    scroller.style.cssText = 'position:fixed;width:100px;height:100px;overflow:auto';
    const content = document.createElement('div');
    content.style.height = `${start + 1000}px`;
    scroller.appendChild(content);
    document.body.appendChild(scroller);
    try {
      const grid = documentScrollGrid(document);
      const ledger = createScrollLedger(() => grid);
      scroller.scrollTop = start;
      const y = content.getBoundingClientRect().top;
      const surface: { scrollBy(options: ScrollToOptions): void } = scroller;
      const send = vi.spyOn(surface, 'scrollBy');
      for (const direction of [1, -1]) {
        for (let i = 0; i < 30; i++) {
          const count = direction > 0 ? i + 1 : 29 - i;
          const target = direction > 0 ? start + 500 : 0;
          const sample = sampleScrollPosition(start + count * grid.quantum, scroller.scrollTop, target, grid);
          ledger.writeFrame(scroller, sample, target, grid);
          expect(y - content.getBoundingClientRect().top, `step ${count}`).toBeCloseTo(count * grid.quantum * zoom, 1);
          expect(send.mock.lastCall![0].top! * direction).toBeGreaterThan(0);
        }
      }
      // Model the unscaled layer by rounding each request. At 80%
      // the round trip should add at most one point per pair.
      if (zoom === 0.8) {
        const travel = send.mock.calls.reduce((sum, [o]) => sum + Math.round(o.top!), 0);
        expect(Math.abs(travel)).toBeLessThanOrEqual(30);
      }
    } finally {
      scroller.remove();
    }
  },
);

it('claims the last line for a jump and either scrollbar even with smooth scrolling enabled', () => {
  const scroller = document.createElement('div');
  scroller.style.cssText = 'position:fixed;width:100px;height:100px;overflow:auto';
  const content = document.createElement('div');
  scroller.appendChild(content);
  document.body.appendChild(scroller);
  try {
    for (const [zoom, height] of [
      [0.67, 251.5], [0.75, 262.5], [0.8, 253.25], [0.875, 265], [0.875, 266], [0.9, 260],
      [1, 260], [1.1, 255], [1.25, 250], [1.5, 251], [2, 250.25],
    ]) {
      document.documentElement.style.zoom = String(zoom);
      content.style.height = `${height}px`;
      const grid = documentScrollGrid(document);
      const ledger = createScrollLedger(() => grid);
      const bottom = scroller.scrollHeight - scroller.clientHeight;
      scroller.scrollTop = scroller.scrollHeight;
      const lastLine = content.getBoundingClientRect().bottom;
      scroller.scrollTop = 100;
      ledger.pinBottom(scroller, bottom);
      const pinned = content.getBoundingClientRect().bottom;
      // Above 100% the reported range can end one pixel before saturation.
      expect(Math.abs(pinned - lastLine), `zoom ${zoom}`).toBeLessThanOrEqual(1);
      const host = standaloneScrollHost(() => scroller, 'offset');
      for (const end of ['bottom', bottom, 'standalone'] as const) {
        scroller.scrollTop = 100;
        scroller.style.scrollBehavior = 'smooth';
        if (end === 'standalone') host.scrollbar.scrollTo(bottom);
        else ledger.claimPosition(scroller, end);
        expect(content.getBoundingClientRect().bottom, `claim ${end}, zoom ${zoom}`).toBe(lastLine);
        expect(scroller.style.scrollBehavior).toBe('smooth');
        scroller.style.scrollBehavior = 'auto';
      }
    }
  } finally {
    scroller.remove();
  }
});
