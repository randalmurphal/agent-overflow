import { type Browser } from '@playwright/test';
import { test, expect } from './fixtures.js';
import { waitForBottomArrival, waitForScrollSettle, waitForWebFonts } from '../src/scroll.js';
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

// Live follow shares the scroller with incoming gestures. Keep its
// writes relative across changes in zoom and screen density.
for (const deviceScaleFactor of [2, 3]) {
  test.describe(`timeline at DPR ${deviceScaleFactor}`, () => {
    test.use({ deviceScaleFactor });

    test('follows changes in a long response across zoom levels', async ({ harness, page }) => {
      const lines = Array.from({ length: 90 }, (_, i) => `Paragraph ${i}.`);
      await harness.rpc('HarnessSeed', { projects: [{ name: 'Zoom', repo: {}, threads: [{
        title: 'Follow', turns: [{ userText: 'Read', items: [{ kind: 'assistant_text', summary: lines.join('\n\n') }] }],
      }] }] });
      await harness.open(page);
      await page.getByTestId('thread-row').click();
      const list = page.getByTestId('message-timeline-scroll');
      const last = list.getByText('Paragraph 89.', { exact: true });
      await expect(last).toBeAttached();
      await waitForWebFonts(page);
      await waitForBottomArrival(list);
      expect(await page.evaluate(() => devicePixelRatio)).toBe(deviceScaleFactor);

      for (const zoom of [1, 1.25, 1.5, 2, 0.8, 1]) {
        await page.evaluate(z => { document.documentElement.style.zoom = String(z); }, zoom);
        await waitForScrollSettle(list);
        const y = await last.evaluate(p => p.getBoundingClientRect().top);
        const change = await list.evaluateHandle(el => {
          const writes = new Set<string>();
          for (const method of ['scrollBy', 'scrollTo'] as const) {
            el[method] = new Proxy(el[method], { apply(fn, self, args) {
              writes.add(method);
              return Reflect.apply(fn, self, args);
            } });
          }
          const top = el.scrollTop;
          const first = el.querySelector<HTMLElement>('[data-testid="assistant-message-body"] p')!;
          first.style.paddingTop = `${parseFloat(getComputedStyle(first).paddingTop) + 100}px`;
          return { writes, top };
        });
        try {
          const start = await change.evaluate(c => c.top);
          await expect.poll(() => list.evaluate(el => el.scrollTop)).toBeGreaterThan(start);
          await waitForBottomArrival(list);
          // Arrival allows one CSS pixel of travel. At 200% that last
          // step spans two viewport pixels. Compare settled positions.
          await waitForScrollSettle(list);
          const moved = y - await last.evaluate(p => p.getBoundingClientRect().top);
          const writes = await change.evaluate(c => [...c.writes]);
          expect(writes, `zoom ${zoom}`).toEqual(['scrollBy']);
          // Compare the last line in viewport pixels. One accepted
          // pixel at 80% can span 1.25 CSS pixels of scrollTop.
          expect(Math.abs(moved), `zoom ${zoom}`).toBeLessThanOrEqual(1);
        } finally {
          await change.dispose();
          await list.evaluate(el => {
            Reflect.deleteProperty(el, 'scrollBy');
            Reflect.deleteProperty(el, 'scrollTo');
          });
        }
      }
    });
  });
}
