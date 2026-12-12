// Chat width: the timeline rows, the cards above the composer (a running
// shell command's card) and the composer share one column at every preset
// and at a scaled interface. Rows and the card have the same content edges;
// the composer is the row's box plus 3rem a side; Standard is 920px at 100%
// and every width scales with the interface. Changing the width keeps the
// reader's place. Under mobile-webkit the column fills the phone with the
// same shared edges, and a custom width narrower than the phone caps it at
// exactly that width between the phone's two gutters.
import type { Page } from '@playwright/test';
import { test, expect, type SeedResult } from './fixtures.js';

const DEFAULT_FONT_PX = 13;

interface Box { left: number; right: number; width: number }
interface Columns { content: Box; shell: Box; card: Box; composer: Box; scroller: number }

function columns(page: Page): Promise<Columns> {
  return page.evaluate(() => {
    const box = (el: Element): Box => {
      const r = el.getBoundingClientRect();
      return { left: r.left, right: r.right, width: r.width };
    };
    const node = document.querySelector('[data-testid="message-timeline-node"]')!;
    const scroller = document.querySelector<HTMLElement>('[data-testid="message-timeline-scroll"]')!;
    return {
      content: box(node),
      shell: box(node.parentElement!),
      card: box(document.querySelector('[data-testid="shell-run-card"]')!),
      composer: box(document.querySelector('[data-testid="composer-root"]')!),
      scroller: scroller.clientWidth,
    };
  });
}

function expectShared(c: Columns, rootPx: number, label: string): void {
  expect(c.card.left, `${label}: card left`).toBeCloseTo(c.content.left, 0);
  expect(c.card.right, `${label}: card right`).toBeCloseTo(c.content.right, 0);
  expect(c.composer.left, `${label}: composer left`).toBeCloseTo(c.shell.left - 3 * rootPx, 0);
  expect(c.composer.right, `${label}: composer right`).toBeCloseTo(c.shell.right + 3 * rootPx, 0);
}

async function openSettings(page: Page, tab: string): Promise<void> {
  await page.getByTestId('sidebar-settings-button').click();
  await page.locator(`#settings-tab-${tab}`).click();
}

async function closeSettings(page: Page): Promise<void> {
  await page.getByRole('button', { name: 'Close Settings', exact: true }).click();
  await expect(page.locator('[data-testid="settings-chat-width"], #settings-tab-chat')).toHaveCount(0);
}

async function setChatWidth(page: Page, preset: string, customPx?: number): Promise<void> {
  await openSettings(page, 'chat');
  const section = page.getByTestId('settings-chat-width');
  await section.getByRole('radio', { name: preset, exact: true }).click();
  if (customPx !== undefined) {
    const input = section.getByTestId('chat-width-custom');
    await input.fill(String(customPx));
    await input.press('Enter');
    await expect(section.getByTestId('chat-width-readout')).toHaveText(`${customPx}px at 100% scale`);
  }
  await closeSettings(page);
}

async function setScale(page: Page, fontPx: number): Promise<number> {
  await openSettings(page, 'typography');
  await page.getByTestId('settings-font-size').selectOption(String(fontPx));
  const rootPx = (fontPx * 16) / DEFAULT_FONT_PX;
  await expect.poll(() => page.evaluate(() => Number.parseFloat(getComputedStyle(document.documentElement).fontSize)))
    .toBeCloseTo(rootPx, 2);
  await closeSettings(page);
  return rootPx;
}

async function seedAndRun(
  harness: Parameters<Parameters<typeof test>[2]>[0]['harness'],
  page: Page,
  title: string,
  beforeOpen?: () => Promise<void>,
): Promise<void> {
  const turns = Array.from({ length: 40 }, (_, i) => ({
    userText: `Question ${i}`,
    items: [{ kind: 'assistant_text', summary: `Answer ${i}. ${'A line of prose that wraps across the column. '.repeat(30)}` }],
  }));
  await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'chat-width', repo: { commits: [{ message: 'init', files: { 'README.md': '# fixture\n' } }] }, threads: [{ title, provider: 'claude', turns }] }],
  });
  await harness.open(page);
  await beforeOpen?.();
  await page.getByText(title, { exact: true }).click();
  const input = page.getByLabel('Message Input');
  await input.fill('!echo started; sleep 60');
  await page.getByRole('button', { name: 'Run command', exact: true }).click();
  await expect(page.getByTestId('shell-run-card').getByTestId('shell-run-output')).toContainText('started');
}

async function stopRun(page: Page): Promise<void> {
  const card = page.getByTestId('shell-run-card');
  await card.getByTestId('shell-run-stop').click();
  await expect(card).toHaveCount(0);
}

test.describe('desktop', () => {
  test.skip(({ isMobile }) => isMobile, 'the cap binds only in a pane wider than a phone');

  test('rows, the card above the composer and the composer share one column at every preset and scale', async ({ harness, page }) => {
    test.setTimeout(90_000);
    await page.setViewportSize({ width: 1920, height: 1000 });
    await seedAndRun(harness, page, 'Column presets');

    const standard = await columns(page);
    expect(standard.content.width).toBeCloseTo(920, 0);
    expectShared(standard, 16, 'standard');

    for (const [preset, px] of [['Narrow', 740], ['Wide', 1200]] as const) {
      await setChatWidth(page, preset);
      await expect.poll(async () => (await columns(page)).content.width, preset).toBeCloseTo(px, 0);
      expectShared(await columns(page), 16, preset);
    }

    await setChatWidth(page, 'Custom', 1300);
    await expect.poll(async () => (await columns(page)).content.width).toBeCloseTo(1300, 0);
    expectShared(await columns(page), 16, 'custom');

    // Full: no cap, the rail gutter stays, and the card still matches the rows.
    await setChatWidth(page, 'Full');
    const full = await columns(page);
    expect(full.content.width).toBeCloseTo(full.scroller - 72, 0);
    expect(full.card.left).toBeCloseTo(full.content.left, 0);
    expect(full.card.right).toBeCloseTo(full.content.right, 0);

    // The width is px at 100% and scales with the interface.
    await setChatWidth(page, 'Standard');
    const rootPx = await setScale(page, 15);
    await expect.poll(async () => (await columns(page)).content.width).toBeCloseTo((920 * rootPx) / 16, 0);
    expectShared(await columns(page), rootPx, 'standard at 15px');

    await stopRun(page);
  });

  test('changing the width keeps the reader in place', async ({ harness, page }) => {
    test.setTimeout(90_000);
    await page.setViewportSize({ width: 1920, height: 1000 });
    await seedAndRun(harness, page, 'Column anchor');
    const scroller = page.getByTestId('message-timeline-scroll');
    // Up the history, at whichever question is then on screen. A wheel, not a scrollTop write: the timeline follows the bottom until
    // the reader moves away from it.
    const box = (await scroller.boundingBox())!;
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    for (let i = 0; i < 4; i++) await page.mouse.wheel(0, -1000);
    await expect.poll(() => scroller.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop)).toBeGreaterThan(3000);
    const question = await expect.poll(() => scroller.evaluate((el) => {
      const top = el.getBoundingClientRect().top;
      const bubbles = [...el.querySelectorAll('[data-testid="user-message-bubble"]')];
      const seen = bubbles.find((b) => b.getBoundingClientRect().top >= top);
      return seen?.textContent?.trim() ?? '';
    })).toMatch(/^Question \d+$/).then(() => scroller.evaluate((el) => {
      const top = el.getBoundingClientRect().top;
      return [...el.querySelectorAll('[data-testid="user-message-bubble"]')]
        .find((b) => b.getBoundingClientRect().top >= top)!.textContent!.trim();
    }));
    const anchor = scroller.getByText(question, { exact: true });
    await expect(anchor).toBeInViewport();

    const offset = () => anchor.evaluate((el) => (
      el.getBoundingClientRect().top - el.closest('[data-testid="message-timeline-scroll"]')!.getBoundingClientRect().top
    ));
    const before = await offset();
    for (const preset of ['Narrow', 'Full', 'Standard']) {
      await setChatWidth(page, preset);
      await expect(anchor, preset).toBeInViewport();
      // The row under the viewport top holds its place; the question below
      // it moves only by that row's own reflow (under 100px here), where an
      // unanchored reflow of everything above moves it over 300px.
      expect(Math.abs((await offset()) - before), preset).toBeLessThan(150);
    }
    await stopRun(page);
  });
});

test.describe('compact', () => {
  test.skip(({ isMobile }) => !isMobile, 'phone layout');

  test('the column fills the phone with the rows, card and composer on shared edges', async ({ harness, page }) => {
    test.setTimeout(90_000);
    await seedAndRun(harness, page, 'Column phone');
    const c = await columns(page);
    // Compact has no rail: a 32px gutter on both sides.
    expect(c.content.left - c.shell.left).toBeCloseTo(32, 0);
    expect(c.shell.right - c.content.right).toBeCloseTo(32, 0);
    expect(c.card.left).toBeCloseTo(c.content.left, 0);
    expect(c.card.right).toBeCloseTo(c.content.right, 0);
    await stopRun(page);
  });

  test('a custom width narrower than the phone caps the column at exactly that width', async ({ harness, page }) => {
    test.setTimeout(90_000);
    // The widest compact screen (640px), the narrowest custom width and a
    // small scale: the row's cap and the composer's both bind, and the row
    // holds the content between its two 32px gutters.
    await page.setViewportSize({ width: 640, height: 900 });
    let rootPx = 0;
    await seedAndRun(harness, page, 'Column custom phone', async () => {
      await setChatWidth(page, 'Custom', 480);
      rootPx = await setScale(page, 11);
    });
    const c = await columns(page);
    const content = (480 * rootPx) / 16;
    expect(c.content.width).toBeCloseTo(content, 0);
    expect(c.shell.width).toBeCloseTo(content + 64, 0);
    expectShared(c, rootPx, 'custom 480 on a phone');
    await stopRun(page);
  });
});
