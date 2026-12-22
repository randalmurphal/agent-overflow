// A native wheel or Page Up can still be moving when layout shifts. Measure
// a line on screen, since a correct change in scrollTop includes both.
import type { Locator, Page } from '@playwright/test';
import type { HarnessApp } from '../src/harness.js';
import { waitForBottomArrival, waitForScrollSettle, waitForWebFonts } from '../src/scroll.js';
import { expect, test } from './fixtures.js';
import { openScrollableConversation } from './review-conversation-live-flow.js';

// Use desktop geometry and native mouse and keyboard input on both engines.
test.use({ viewport: { width: 1280, height: 800 }, deviceScaleFactor: 1, isMobile: false, hasTouch: false });

const replyParagraph = '[data-testid="assistant-message-body"] p';

async function openHistory(page: Page, harness: HarnessApp, replies: string[][]): Promise<Locator> {
  const turns = replies.map((lines, i) => ({
    userText: `Prompt ${i}.`,
    items: [{ kind: 'assistant_text', summary: lines.join('\n\n') }],
  }));
  await harness.rpc('HarnessSeed', {
    projects: [{ name: 'Travel', repo: {}, threads: [{ title: 'History', provider: 'claude', turns }] }],
  });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const list = page.getByTestId('message-timeline-scroll');
  await expect(list.getByText(replies.at(-1)!.at(-1)!, { exact: true })).toBeAttached();
  await waitForWebFonts(page);
  await waitForBottomArrival(list);
  return list;
}

async function leaveFollow(page: Page, list: Locator): Promise<void> {
  await page.getByTestId('message-timeline-viewport').hover();
  await page.mouse.wheel(0, -98);
  await expect.poll(() => list.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop)).toBeGreaterThan(20);
  await waitForScrollSettle(list);
}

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
    await openHistory(page, harness, [Array.from({ length: 90 }, (_, i) => `Reading ${i}.`)]);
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

  test('overlapping wheel steps keep their full distance near the start', async ({ page }) => {
    const list = page.getByTestId('message-timeline-scroll');
    await leaveFollow(page, list);
    const input = async () => {
      // On WebKit each wheel animates. Send the next one as soon as
      // the first starts to move, before it reaches its destination.
      const first = await list.evaluateHandle((el) => ({
        moved: new Promise<void>((resolve) => el.addEventListener('scroll', () => resolve(), { once: true })),
      }));
      try {
        await page.mouse.wheel(0, -230);
        await first.evaluate(({ moved }) => moved);
        await page.mouse.wheel(0, -230);
      } finally {
        await first.dispose();
      }
    };
    await travelDuringResize(list, replyParagraph, input, 'wheel', async () => {
      await list.evaluate((el) => { el.scrollTop = 800; });
    });
  });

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

test.describe('scrolling across replies', () => {
  test.use({ deviceScaleFactor: 1.25 });

  test('measuring older replies preserves every wheel step in an idle thread', async ({ page, harness }) => {
    const replies = Array.from({ length: 55 }, (_, i) =>
      Array.from({ length: 3 + i % 11 }, (_, j) => `Turn ${i} line ${j}.`));
    const list = await openHistory(page, harness, replies);
    await leaveFollow(page, list);
    // Move beyond the initially measured tail. The replies coming into
    // view grow naturally from their estimated sizes.
    await list.evaluate((el) => { el.scrollTop /= 2; });
    await waitForScrollSettle(list);
    const initialHeight = await list.evaluate((el) => el.scrollHeight);
    const step = 490;
    // Cross the 1200px overscan buffer already measured around scrollTop / 2
    // so later steps enter unmeasured older replies in the initial page.
    for (let i = 0; i < 5; i++) {
      const before = await list.evaluate((el, selector) => {
        const box = el.getBoundingClientRect();
        const line = [...el.querySelectorAll(selector)].find((p) => p.getBoundingClientRect().top >= box.top + 50);
        if (!line?.textContent || line.getBoundingClientRect().bottom > box.bottom) {
          throw new Error('Expected a visible reply line');
        }
        return { text: line.textContent, top: line.getBoundingClientRect().top };
      }, replyParagraph);
      await page.mouse.wheel(0, -step);
      await waitForScrollSettle(list);
      const top = await list.getByText(before.text, { exact: true }).evaluate((p) => p.getBoundingClientRect().top);
      expect(Math.abs(top - before.top - step), before.text).toBeLessThanOrEqual(1);
    }
    expect(await list.evaluate((el) => el.scrollHeight)).toBeGreaterThan(initialHeight);
  });

  test('a wheel entering a resizing reply keeps the next line at its expected position', async ({ page, harness }) => {
    // Use fractional row boxes as well as fractional physical pixels.
    await page.addInitScript(() => {
      localStorage.setItem('agent-overflow:frontend:preferences', JSON.stringify({ fontSize: 15 }));
    });
    const replies = ['First', 'Second'].map((name) => Array.from({ length: 45 }, (_, i) => `${name} ${i}.`));
    const list = await openHistory(page, harness, replies);
    expect(await page.evaluate(() => parseFloat(getComputedStyle(document.documentElement).fontSize)))
      .toBeCloseTo(15 * 16 / 13, 2);
    await leaveFollow(page, list);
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
  // The step ended. All earlier rows are reachable in the clip's own range.
  expect(await clip.evaluate((el) => el.firstElementChild!.getBoundingClientRect().top
    - el.getBoundingClientRect().top + el.scrollTop)).toBeCloseTo(0, 0);
  const percent = await clip.evaluate((el) => Math.round(100 * el.scrollTop / (el.scrollHeight - el.clientHeight)));
  await expect(run.getByTestId('overlay-scrollbar')).toHaveAttribute('aria-valuenow', String(percent));
  expect(await outer.evaluate((el) => el.scrollTop)).toBe(outerTop);
});

test('a review conversation keeps the wheel gesture through growth and shrink above the reader', async ({ page, harness }) => {
  const feed = await openScrollableConversation(harness, page);
  await waitForWebFonts(page);
  await feed.hover();
  await travelDuringResize(feed, '[data-feed-id]', () => page.mouse.wheel(0, -240));
});
