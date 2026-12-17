// A native wheel or Page Up can still be moving when layout shifts. Measure
// a line on screen, since a correct change in scrollTop includes both.
import type { Locator } from '@playwright/test';
import { waitForBottomArrival, waitForScrollSettle, waitForWebFonts } from '../src/scroll.js';
import { expect, test } from './fixtures.js';
import { openScrollableConversation } from './review-conversation-live-flow.js';

// Use desktop geometry and native mouse and keyboard input on both engines.
test.use({ viewport: { width: 1280, height: 800 }, deviceScaleFactor: 1, isMobile: false, hasTouch: false });

const replyParagraph = '[data-testid="assistant-message-body"] p';

async function travelDuringResize(
  list: Locator, selector: string, input: () => Promise<void>,
  resizeOn: 'scroll' | 'wheel' | 'keydown' = 'scroll',
  position?: () => Promise<void>,
): Promise<void> {
  // Compare to the engine's own distance. Page Up in particular depends on
  // the platform. A resize can land on the first input leaving follow or
  // partway through the gesture while already reading.
  let control = 0;
  for (const delta of [0, 160, -160]) {
    if (position) {
      await position();
    } else if (resizeOn === 'scroll') {
      await list.evaluate((el) => { el.scrollTop = el.scrollHeight - el.clientHeight - 300; });
    } else {
      await list.press('End');
      await waitForBottomArrival(list);
    }
    await waitForScrollSettle(list);
    const marker = await list.evaluateHandle((el, { selector, delta, resizeOn }) => {
      const blocks = [...el.querySelectorAll<HTMLElement>(selector)];
      const top = el.getBoundingClientRect().top;
      const line = blocks.find((node) => node.getBoundingClientRect().bottom > top);
      const first = blocks[0];
      if (!line || line === first || first.getBoundingClientRect().bottom >= top) {
        throw new Error('Expected a mounted block above the reading point');
      }
      el.addEventListener(resizeOn, () => {
        if (delta) first.style.paddingTop = delta > 0 ? '160px' : '';
      }, { once: true, passive: true });
      return { line, y: line.getBoundingClientRect().top, top: el.scrollTop, height: el.scrollHeight };
    }, { selector, delta, resizeOn });
    try {
      await input();
      await expect.poll(() => list.evaluate((el, m) => el.scrollTop !== m.top, marker)).toBe(true);
      await waitForScrollSettle(list);
      const moved = await list.evaluate((el, m) => {
        if (!m.line.isConnected) throw new Error('Reading point was unmounted');
        return { travel: m.line.getBoundingClientRect().top - m.y, growth: el.scrollHeight - m.height };
      }, marker);
      expect(moved.growth).toBe(delta);
      if (!delta) {
        expect(moved.travel).toBeGreaterThan(200);
        control = moved.travel;
      } else {
        expect(Math.abs(moved.travel - control), `change of ${delta}px`).toBeLessThanOrEqual(1);
      }
    } finally {
      await marker.dispose();
    }
  }
}

test.describe('native navigation in a long reply', () => {
  test.beforeEach(async ({ page, harness }) => {
    const summary = Array.from({ length: 90 }, (_, i) => `Reading ${i}.`).join('\n\n');
    await harness.rpc('HarnessSeed', {
      projects: [{ name: 'Travel', repo: {}, threads: [{
        title: 'Long reply', turns: [{ userText: 'Explain.', items: [{ kind: 'assistant_text', summary }] }],
      }] }],
    });
    await harness.open(page);
    await page.getByTestId('thread-row').click();
    const list = page.getByTestId('message-timeline-scroll');
    await expect(list.getByText('Reading 78.', { exact: true })).toBeAttached();
    await waitForWebFonts(page);
    await waitForBottomArrival(list);
  });

  for (const key of ['wheel', 'PageUp']) {
    test(`${key} keeps its full travel when a message above the reading line changes height`, async ({ page }) => {
      const list = page.getByTestId('message-timeline-scroll');
      if (key === 'wheel') await page.getByTestId('message-timeline-viewport').hover();
      else await list.focus();
      const input = () => key === 'wheel' ? page.mouse.wheel(0, -330) : page.keyboard.press(key);
      await travelDuringResize(list, replyParagraph, input, key === 'wheel' ? 'wheel' : 'keydown');
      await travelDuringResize(list, replyParagraph, input);
    });
  }

  test('Home reaches the real top when a paragraph grows during navigation', async ({ page }) => {
    const list = page.getByTestId('message-timeline-scroll');
    await list.focus();
    await list.evaluate((el) => { el.scrollTop = 2000; });
    await waitForScrollSettle(list);
    const height = await list.evaluate((el, selector) => {
      const first = el.querySelector<HTMLElement>(selector)!;
      el.addEventListener('keydown', () => { first.style.paddingTop = '160px'; }, { once: true });
      return el.scrollHeight;
    }, replyParagraph);
    await page.keyboard.press('Home');
    await expect.poll(() => list.evaluate((el) => el.scrollTop)).toBeLessThan(1000);
    await waitForScrollSettle(list);
    expect(await list.evaluate((el) => el.scrollHeight)).toBe(height + 160);
    expect(await list.evaluate((el) => el.scrollTop)).toBe(0);
  });
});

test.describe('crossing the boundary between replies', () => {
  test.use({ deviceScaleFactor: 1.25 });

  test('a wheel entering a resizing reply keeps the next line at its expected position', async ({ page, harness }) => {
    // Use fractional row boxes as well as fractional physical pixels.
    await page.addInitScript(() => {
      localStorage.setItem('agent-overflow:frontend:preferences', JSON.stringify({ fontSize: 15 }));
    });
    const turns = ['First', 'Second'].map((name) => ({
      userText: name,
      items: [{ kind: 'assistant_text', summary: Array.from({ length: 45 }, (_, i) => `${name} ${i}.`).join('\n\n') }],
    }));
    await harness.rpc('HarnessSeed', {
      projects: [{ name: 'Travel', repo: {}, threads: [{ title: 'Replies', turns }] }],
    });
    await harness.open(page);
    await page.getByTestId('thread-row').click();
    const list = page.getByTestId('message-timeline-scroll');
    await expect(list.getByText('Second 43.', { exact: true })).toBeAttached();
    expect(await page.evaluate(() => parseFloat(getComputedStyle(document.documentElement).fontSize)))
      .toBeCloseTo(15 * 16 / 13, 2);
    await waitForWebFonts(page);
    await waitForBottomArrival(list);
    await page.getByTestId('message-timeline-viewport').hover();
    await page.mouse.wheel(0, -98);
    await expect.poll(() => list.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop)).toBeGreaterThan(20);
    await waitForScrollSettle(list);
    await list.evaluate((el) => { el.scrollTop = 0; });
    await expect(list.getByText('First 0.', { exact: true })).toBeAttached();
    await waitForScrollSettle(list);
    await travelDuringResize(list, replyParagraph, () => page.mouse.wheel(0, -330), 'wheel', async () => {
      // Park at the boundary again after each growth or shrink. The first
      // wheel step can put the viewport inside the row before measurement.
      await list.evaluate((el, selector) => {
        const row = el.querySelector(selector)!.closest('[data-virtual-row]')!;
        el.scrollTop += row.getBoundingClientRect().bottom - el.getBoundingClientRect().top;
      }, replyParagraph);
    });
  });
});

test('scrolling into earlier activity keeps the rest of the wheel gesture inside the run', async ({ page, harness }) => {
  const tools = Array.from({ length: 140 }, (_, i) => ({ kind: 'tool_call', toolName: 'Bash', summary: `run call ${i}` }));
  await harness.rpc('HarnessSeed', {
    projects: [{ name: 'Travel', repo: {}, threads: [{
      title: 'Long activity', turns: [{ userText: 'Explain.', items: [...tools, { kind: 'assistant_text', summary: 'Done' }] }],
    }] }],
  });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const run = page.getByTestId('activity-run');
  await expect(run).toHaveCount(1);
  if (await run.getAttribute('data-collapsed') === 'true') await run.getByTestId('activity-run-header').click();
  const clip = run.getByTestId('activity-run-clip');
  const rows = run.getByTestId('command-output-row');
  const outer = page.getByTestId('message-timeline-scroll');
  await expect(rows).toHaveCount(30);
  await waitForWebFonts(page);
  await waitForScrollSettle(outer);
  await clip.hover();
  await clip.evaluate((el) => { el.scrollTop = 130; });
  await waitForScrollSettle(clip);
  const outerTop = await outer.evaluate((el) => el.scrollTop);
  const row = rows.filter({ hasText: 'run call 115' });
  const y = await row.evaluate((el) => el.getBoundingClientRect().top);
  await page.mouse.wheel(0, -120);
  await expect(rows).toHaveCount(55);
  await waitForScrollSettle(clip);
  const travel = await row.evaluate((el) => el.getBoundingClientRect().top) - y;
  expect(Math.abs(travel - 120)).toBeLessThanOrEqual(1);
  expect(await outer.evaluate((el) => el.scrollTop)).toBe(outerTop);
});

test('a review conversation keeps the wheel gesture through growth and shrink above the reader', async ({ page, harness }) => {
  const feed = await openScrollableConversation(harness, page);
  await waitForWebFonts(page);
  await feed.hover();
  await travelDuringResize(feed, '[data-feed-id]', () => page.mouse.wheel(0, -240));
});
