import { type Browser } from '@playwright/test';
import { test, expect } from './base-test.js';
import { startCompositorTrace, summarizeCompositorWindow } from '../src/compositorTrace.js';

const DPR_VALUES = [1, 1.25, 1.5, 2] as const;
const SCROLL_WRITES = [0, 1, 2, 3, 4] as const;

interface GeometrySample {
  readonly requested: number;
  readonly scrollTop: number;
  readonly featureTop: number;
  readonly viewportTop: number;
  readonly featureHeight: number;
  readonly featureWidth: number;
  readonly frames: number;
}

interface GeometryRun {
  readonly measured: readonly GeometrySample[];
  readonly compositor: ReturnType<typeof summarizeCompositorWindow>;
}

async function measureAtDpr(browser: Browser, dpr: number): Promise<GeometryRun> {
  const context = await browser.newContext({
    viewport: { width: 300, height: 200 },
    deviceScaleFactor: dpr,
  });
  try {
    const page = await context.newPage();
    await page.setContent(`
      <style>
        * { box-sizing: border-box; }
        html, body { margin: 0; background: #000; }
        #scroller {
          position: fixed;
          left: 20px;
          top: 20px;
          width: 200px;
          height: 100px;
          overflow: auto;
          scrollbar-width: none;
          background: #000;
        }
        #scroller::-webkit-scrollbar { display: none; }
        #content { position: relative; height: 500px; }
        #hairline {
          position: absolute;
          left: 10px;
          right: 10px;
          top: 60px;
          height: 1px;
          background: #fff;
        }
      </style>
      <div id="scroller"><div id="content"><div id="hairline"></div></div></div>
    `);

    const compositorTrace = await startCompositorTrace(page);
    const startMark = `ao-scroll-dpr-${String(dpr)}-start`;
    const endMark = `ao-scroll-dpr-${String(dpr)}-end`;
    await page.evaluate((mark) => performance.mark(mark), startMark);
    const measured: GeometrySample[] = [];
    for (const requested of SCROLL_WRITES) {
      const sample = await page.locator('#scroller').evaluate((element, top) => {
        element.scrollTop = top;
        const scroller = element.getBoundingClientRect();
        const feature = element.querySelector<HTMLElement>('#hairline');
        if (!feature) throw new Error('hairline fixture is missing');
        let frames = 0;
        return new Promise<GeometrySample>((resolve) => {
          const tick = () => {
            frames += 1;
            if (frames < 2) {
              requestAnimationFrame(tick);
              return;
            }
            const rect = feature.getBoundingClientRect();
            resolve({
              requested: top,
              scrollTop: element.scrollTop,
              featureTop: rect.top,
              viewportTop: scroller.top,
              featureHeight: rect.height,
              featureWidth: rect.width,
              frames,
            });
          };
          requestAnimationFrame(tick);
        });
      }, requested);
      measured.push(sample);
    }
    await page.evaluate((mark) => performance.mark(mark), endMark);
    const compositor = summarizeCompositorWindow(
      await compositorTrace.stop(),
      startMark,
      endMark,
    );
    return { measured, compositor };
  } finally {
    await context.close();
  }
}

test('integer scrollTop preserves thin-feature layout geometry at every DPR', { tag: '@chromium-lifecycle' }, async ({ browser }) => {
  for (const dpr of DPR_VALUES) {
    const { measured, compositor } = await measureAtDpr(browser, dpr);
    expect(compositor.eventCount, `trace events at DPR ${dpr}`).toBeGreaterThan(0);
    expect(compositor.renderPasses, `render passes at DPR ${dpr}`).toBeGreaterThan(0);
    expect(compositor.prepareDraws, `compositor draws at DPR ${dpr}`).toBeGreaterThan(0);
    expect(compositor.layerTreeSnapshots, `layer tree snapshots at DPR ${dpr}`).toBeGreaterThan(0);
    expect(compositor.missingTileSignals, `missing tiles at DPR ${dpr}`).toBe(0);
    expect(compositor.checkerboardSignals, `checkerboard signals at DPR ${dpr}`).toBe(0);
    expect(compositor.blankRenderPasses, `blank render passes at DPR ${dpr}`).toBe(0);
    expect(measured).toHaveLength(SCROLL_WRITES.length);
    for (const [index, frame] of measured.entries()) {
      expect(frame.scrollTop, `scrollTop ${frame.requested}px at DPR ${dpr}`).toBe(frame.requested);
      expect(frame.frames, `rAF continuity at DPR ${dpr}`).toBeGreaterThanOrEqual(2);
      expect(frame.featureHeight, `feature height at DPR ${dpr}`).toBe(1);
      expect(frame.featureWidth, `feature width at DPR ${dpr}`).toBe(180);
      expect(frame.featureTop, `feature position at DPR ${dpr}`).toBe(
        frame.viewportTop + 60 - frame.requested,
      );
      if (index > 0) {
        expect(frame.featureTop - measured[index - 1].featureTop).toBe(-1);
      }
    }
  }
});

test('relative scrollBy steps land on the engine scroll grid across zoom levels', async ({ page }) => {
  await page.setContent(`
    <style>
      html, body { margin: 0; }
      #scroller { position: fixed; top: 0; left: 0; width: 240px; height: 240px; overflow: auto; }
      #content { position: relative; height: 4000px; }
      #pin { position: absolute; top: 1000px; left: 0; width: 40px; height: 20px; background: #fff; }
    </style>
    <div id="scroller"><div id="content"><div id="pin"></div></div></div>
  `);

  for (const zoom of [1, 1.25, 1.5, 2, 0.8]) {
    const result = await page.evaluate(
      async (z) => {
        document.documentElement.style.zoom = String(z);
        const scroller = document.getElementById('scroller')!;
        const pin = document.getElementById('pin')!;
        // Independent engine probe verifying relative `scrollBy({ behavior: 'instant' })`
        // step fidelity across CSS zoom levels on both Chromium and Playwright WebKit.
        const writeRelative = (el: HTMLElement, target: number) => {
          const before = el.scrollTop;
          const delta = target - before;
          if (delta !== 0) {
            el.scrollBy({ top: delta, behavior: 'instant' });
            return el.scrollTop;
          }
          return before;
        };
        const probeRelative = (el: HTMLElement, requested: number, from: number) => {
          if (el.scrollTop !== from) el.scrollTop = from;
          return writeRelative(el, requested);
        };

        // Estimate this engine's accepted step quantum and acceptance threshold
        // for relative `scrollBy` at the current zoom.
        const measureGrid = () => {
          const probeSteps = 20;
          const boundaryIterations = 12;
          let previous = probeRelative(scroller, 0, 0);
          const steps: number[] = [];
          const boundaries: number[] = [];
          for (let index = 0; index < probeSteps; index += 1) {
            let low = previous;
            let high = previous + 0.01;
            let accepted = previous;
            while (high - previous <= 4) {
              accepted = probeRelative(scroller, high, previous);
              if (accepted > previous + 1e-4) break;
              low = high;
              high = previous + (high - previous) * 2;
            }
            if (accepted <= previous + 1e-4) break;
            let stepValue = accepted;
            for (let iter = 0; iter < boundaryIterations; iter += 1) {
              const middle = (low + high) / 2;
              const readback = probeRelative(scroller, middle, previous);
              if (readback > previous + 1e-4) {
                high = middle;
                stepValue = readback;
              } else {
                low = middle;
              }
            }
            steps.push(stepValue - previous);
            boundaries.push((low + high) / 2 - previous);
            previous = stepValue;
          }
          const quantum = steps.reduce((a, b) => a + b, 0) / steps.length;
          const medianBoundary = [...boundaries].sort((a, b) => a - b)[Math.floor(boundaries.length / 2)];
          const writeOffset = medianBoundary > quantum * 0.75 ? quantum / 2 : 0;
          const readbackError = Math.max(...steps.map((s) => Math.abs(s - quantum)));
          return { quantum, writeOffset, readbackError };
        };

        scroller.scrollTop = 0;
        const grid = measureGrid();

        scroller.scrollTop = 400;
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));

        const baseTop = scroller.scrollTop;
        const basePinY = pin.getBoundingClientRect().top;
        const stepErrors: Array<{ k: number; expected: number; actual: number }> = [];
        for (const k of [1, 1, 3, -3, 7, -7, 10]) {
          const before = scroller.scrollTop;
          const after = writeRelative(scroller, before + k * grid.quantum + grid.writeOffset);
          const expected = k * grid.quantum;
          const actual = after - before;
          if (Math.abs(actual - expected) > Math.max(0.05, grid.readbackError * 2)) {
            stepErrors.push({ k, expected, actual });
          }
        }
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
        const endTop = scroller.scrollTop;
        const totalPinShift = basePinY - pin.getBoundingClientRect().top;
        return {
          quantum: grid.quantum,
          writeOffset: grid.writeOffset,
          readbackError: grid.readbackError,
          baseTop,
          endTop,
          totalPinShift,
          stepErrors,
        };
      },
      zoom,
    );

    expect(result.quantum, `grid quantum at zoom ${zoom}`).toBeGreaterThan(0);
    expect(result.stepErrors, `calibrated step errors at zoom ${zoom}`).toEqual([]);
    // Rendered pin displacement matches scrollTop change (scaled by CSS zoom into viewport px).
    expect(Math.abs(result.totalPinShift - (result.endTop - result.baseTop) * zoom)).toBeLessThanOrEqual(1);
  }
});
