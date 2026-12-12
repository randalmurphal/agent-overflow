// Interface scale: icons scale with the root font size like the text around
// them, and Ctrl + wheel steps the scale one notch per gesture step without
// scrolling the page, leaving plain wheels and surfaces that zoom their own
// content (the diagram viewer) alone. The icon case also runs under
// mobile-webkit; Ctrl + wheel is desktop only.
import type { Page } from '@playwright/test';
import { WHEEL_ZOOM_MIN_INTERVAL_MS } from '../../frontend/src/lib/pageTiming.ts';
import { test, expect, type SeedResult } from './fixtures.js';
import { holdPageClock } from '../src/page-clock.js';
import { drawer, openDrawerThread, replayOf, runInShell } from './terminal-find-flow.js';

const DEFAULT_FONT_PX = 13;
const MAX_FONT_PX = 26;

function rootPx(page: Page): Promise<number> {
  return page.evaluate(() => Number.parseFloat(getComputedStyle(document.documentElement).fontSize));
}

/** Records the last wheel. Its outcome reads once every listener of the page
 *  has run (the dispatch is over) and is consumed by the read, so a later
 *  poll waits for the next wheel. Capture phase, so a wheel xterm stops
 *  still reaches it, and no timer, so it reads under a held clock. */
async function watchWheels(page: Page): Promise<void> {
  await page.evaluate(() => {
    const w = window as unknown as { lastWheel?: WheelEvent };
    window.addEventListener('wheel', (e) => { w.lastWheel = e; }, true);
  });
}

interface WheelOutcome { prevented: boolean; ctrlKey: boolean }

function lastWheelOf(page: Page): () => Promise<WheelOutcome | undefined> {
  return () => page.evaluate(() => {
    const w = window as unknown as { lastWheel?: WheelEvent };
    const e = w.lastWheel;
    if (e === undefined || e.eventPhase !== Event.NONE) return undefined;
    delete w.lastWheel;
    return { prevented: e.defaultPrevented, ctrlKey: e.ctrlKey };
  });
}

function lastWheelPreventedOf(page: Page): () => Promise<boolean | undefined> {
  const last = lastWheelOf(page);
  return async () => (await last())?.prevented;
}

async function pickScale(page: Page, fontPx: number): Promise<void> {
  await page.getByTestId('sidebar-settings-button').click();
  await page.locator('#settings-tab-typography').click();
  await page.getByTestId('settings-font-size').selectOption(String(fontPx));
  await expect.poll(() => rootPx(page)).toBeCloseTo((fontPx * 16) / DEFAULT_FONT_PX, 2);
  await page.getByRole('button', { name: 'Close Settings', exact: true }).click();
  await expect(page.locator('#settings-tab-typography')).toHaveCount(0);
}

test('icons scale with the interface like the text beside them', async ({ harness, page }) => {
  await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'icon-scale', repo: {}, threads: [{ title: 'Icons', turns: [{ userText: 'Hi', items: [{ kind: 'assistant_text', summary: 'Hello.' }] }] }] }],
  });
  await harness.open(page);
  const icon = page.getByRole('button', { name: 'Add Project', exact: true }).locator('.lucide').first();
  await expect(icon).toBeVisible();
  const before = (await icon.boundingBox())!;

  await pickScale(page, 26);
  await expect.poll(async () => (await icon.boundingBox())!.width).toBeCloseTo(before.width * 2, 0);
  expect((await icon.boundingBox())!.height).toBeCloseTo(before.height * 2, 0);

  await pickScale(page, DEFAULT_FONT_PX);
  await expect.poll(async () => (await icon.boundingBox())!.width).toBeCloseTo(before.width, 0);
});

test.describe('Ctrl + wheel', () => {
  test.skip(({ isMobile }) => isMobile, 'a touch screen has no Ctrl + wheel');

  test('steps the scale, never scrolls, and leaves the diagram viewer its own zoom', async ({ harness, page }) => {
    const turns = Array.from({ length: 30 }, (_, i) => ({
      userText: `Question ${i}`,
      items: [{ kind: 'assistant_text', summary: `Answer ${i}. ${'A line of prose that wraps. '.repeat(30)}` }],
    }));
    turns.push({
      userText: 'Draw it',
      items: [{ kind: 'assistant_text', summary: 'The flow:\n\n```mermaid\ngraph TD\n  A[Start] --> B[Finish]\n```\n' }],
    });
    await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{ name: 'wheel-zoom', repo: {}, threads: [{ title: 'Wheel zoom', turns }] }],
    });
    await page.setViewportSize({ width: 1400, height: 900 });
    // Steps are at least WHEEL_ZOOM_MIN_INTERVAL_MS apart: the spec moves
    // the page clock across that interval between gestures.
    await page.clock.install();
    await harness.open(page);
    await page.getByText('Wheel zoom', { exact: true }).click();
    const scroller = page.getByTestId('message-timeline-scroll');
    const diagram = scroller.locator('.streamdown-mermaid-host');
    await expect(diagram.locator('svg').first()).toBeVisible({ timeout: 30_000 });

    await watchWheels(page);
    const lastWheelPrevented = lastWheelPreventedOf(page);
    const scrollTop = () => scroller.evaluate((el) => el.scrollTop);

    const box = (await scroller.boundingBox())!;
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    // Away from the bottom, so a wheel that leaked through would move it.
    await page.mouse.wheel(0, -1200);
    await expect.poll(scrollTop).toBeLessThan(await scroller.evaluate((el) => el.scrollHeight - el.clientHeight - 200));
    await expect.poll(lastWheelPrevented).toBe(false);
    await expect.poll(scrollTop).toBe(await scrollTop());
    const top = await scrollTop();
    const base = await rootPx(page);

    // Held, so the second gesture lands inside the interval however long the
    // checks between them take.
    await holdPageClock(page);
    await page.keyboard.down('Control');
    await page.mouse.wheel(0, -100);
    await expect.poll(() => rootPx(page)).toBeCloseTo((base * (DEFAULT_FONT_PX + 1)) / DEFAULT_FONT_PX, 2);
    await expect.poll(lastWheelPrevented).toBe(true);
    // Within the interval, a second gesture does not step yet; after it, it does.
    await page.mouse.wheel(0, 100);
    await expect.poll(lastWheelPrevented).toBe(true);
    expect(await rootPx(page)).toBeCloseTo((base * (DEFAULT_FONT_PX + 1)) / DEFAULT_FONT_PX, 2);
    await page.clock.runFor(WHEEL_ZOOM_MIN_INTERVAL_MS);
    await page.mouse.wheel(0, 1);
    await expect.poll(() => rootPx(page)).toBeCloseTo(base, 2);
    await expect.poll(lastWheelPrevented).toBe(true);
    await page.keyboard.up('Control');
    // The timeline re-anchors across the scale changes on page frames, which
    // the held clock stops: let it run, then the scroll is where it was.
    await page.clock.resume();
    await expect.poll(scrollTop).toBe(top);

    // Released: the same wheel scrolls again and the scale stays.
    await page.mouse.wheel(0, 300);
    await expect.poll(scrollTop).toBeGreaterThan(top);
    await expect.poll(lastWheelPrevented).toBe(false);
    expect(await rootPx(page)).toBeCloseTo(base, 2);

    // The diagram viewer zooms its own picture; the interface stays put.
    await diagram.scrollIntoViewIfNeeded();
    await diagram.hover();
    await diagram.getByLabel('Toggle expand').click();
    const viewer = page.getByRole('dialog', { name: 'Diagram Viewer' });
    await expect(viewer).toBeVisible();
    const view = (await viewer.boundingBox())!;
    await page.mouse.move(view.x + view.width / 2, view.y + view.height / 2);
    await page.keyboard.down('Control');
    await page.mouse.wheel(0, -100);
    await page.clock.runFor(WHEEL_ZOOM_MIN_INTERVAL_MS);
    await page.mouse.wheel(0, -100);
    await page.keyboard.up('Control');
    await expect.poll(lastWheelPrevented).toBe(true);
    expect(await rootPx(page)).toBeCloseTo(base, 2);
    await page.keyboard.press('Escape');
    await expect(viewer).toHaveCount(0);
  });
});

test.describe('Ctrl + wheel over a terminal', () => {
  test.skip(({ isMobile }) => isMobile, 'a touch screen has no Ctrl + wheel');

  test('steps the scale and leaves the scrollback where it was', async ({ page }) => {
    test.setTimeout(120_000);
    await page.clock.install();
    const setup = await openDrawerThread(page, 'Terminal zoom');
    await watchWheels(page);
    try {
      await runInShell(page, setup, 'seq 1 400', '\n400');
      const term = drawer(page).locator('.xterm');
      const slider = drawer(page).locator('.xterm-scrollable-element .scrollbar.vertical .slider');
      const sliderTop = () => slider.evaluate((el) => (el as HTMLElement).style.top);
      // At the top of the range a zoom-in step changes no size, so nothing
      // relays the terminal out: any slider move would be the wheel's.
      for (let size = DEFAULT_FONT_PX; size < MAX_FONT_PX; size++) await page.keyboard.press('ControlOrMeta+=');
      await expect.poll(() => rootPx(page)).toBeCloseTo((MAX_FONT_PX * 16) / DEFAULT_FONT_PX, 2);
      const box = (await term.boundingBox())!;
      await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
      const lastWheel = lastWheelOf(page);
      await expect.poll(sliderTop).not.toBe('');
      const atBottom = await sliderTop();
      // A plain wheel scrolls the scrollback (xterm takes it): the slider
      // moves, so a Ctrl + wheel that leaked through would move it too.
      await page.mouse.wheel(0, -400);
      await expect.poll(lastWheel).toEqual({ prevented: true, ctrlKey: false });
      await expect.poll(sliderTop).not.toBe(atBottom);
      await page.clock.runFor(100);
      const scrolled = await sliderTop();
      expect(await sliderTop()).toBe(scrolled);

      await page.keyboard.down('Control');
      await page.mouse.wheel(0, -300);
      await expect.poll(lastWheel).toEqual({ prevented: true, ctrlKey: true });
      // Frames for any scroll it caused to paint.
      await page.clock.runFor(100);
      expect(await sliderTop()).toBe(scrolled);
      // And over the terminal the wheel does step the scale.
      await page.clock.runFor(WHEEL_ZOOM_MIN_INTERVAL_MS);
      await page.mouse.wheel(0, 100);
      await page.keyboard.up('Control');
      await expect.poll(() => rootPx(page)).toBeCloseTo(((MAX_FONT_PX - 1) * 16) / DEFAULT_FONT_PX, 2);
    } finally {
      await setup.host.close();
    }
  });
});
