// Exercise the compiled SPA with the window's capability and a recording
// bridge. Native frame and traffic-light geometry run in internal/uiwindow.
import type { Page } from '@playwright/test';
import { test, expect, type SeedResult } from './fixtures.js';

async function advertise(page: Page, fullscreen: boolean): Promise<void> {
  await page.evaluate(fullscreen => {
    Object.assign(window, { __aoMacWindowChrome: { fullscreen } });
    window.dispatchEvent(new Event('ao-mac-window-chrome'));
  }, fullscreen);
}

test('the corner covers scrolled headers, reserves leading and promoted controls and releases space in fullscreen', async ({ harness, page }) => {
  await page.setViewportSize({ width: 1900, height: 900 });
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'mac-chrome', repo: {}, threads: ['One', 'Two', 'Three'].map(title => ({
      title, turns: [{ userText: title, items: [{ kind: 'assistant_text', summary: title }] }],
    })) }],
  });
  await harness.open(page);
  const toolbar = page.locator('.sidebar-toolbar');
  await expect(toolbar).toBeVisible();
  await expect(page.locator('html')).toHaveCSS('--ao-mac-titlebar-h', '0px');
  await advertise(page, false);
  await expect(toolbar).toHaveCSS('height', '52px');
  await expect(toolbar).toHaveCSS('padding-left', '86px');
  const toggle = page.getByTestId('sidebar-collapse-toggle');
  const search = page.getByTestId('sidebar-search-button');
  expect((await search.boundingBox())!.x).toBeLessThan((await toggle.boundingBox())!.x);
  for (const [index, id] of seed.projects[0].threadIds.entries()) {
    await page.locator(`[data-sidebar-thread-id="${id}"]`).click({ modifiers: index ? ['ControlOrMeta'] : [] });
  }
  const headers = page.getByTestId('chat-header');
  await expect(headers).toHaveCount(3);
  await toggle.click();
  const corner = page.getByTestId('mac-sidebar-corner');
  await expect(corner).toBeVisible();
  const rail = page.getByTestId('sidebar-rail');
  for (const font of [8, 26, 13]) {
    await page.evaluate(size => { document.documentElement.style.fontSize = (size * 16 / 13) + 'px'; }, font);
    await expect(rail).toHaveCSS('width', '48px');
    expect((await rail.boundingBox())!.y).toBe(52);
    expect(await corner.boundingBox()).toEqual({ x: 0, y: 0, width: 120, height: 52 });
    const b = (await toggle.boundingBox())!;
    expect(b.x).toBeGreaterThanOrEqual(86);
    expect(b.y + b.height / 2).toBe(26);
    await expect(headers.first()).toHaveCSS('min-height', '52px');
    await expect(headers.first()).toHaveCSS('padding-left', '80px');
  }
  await page.setViewportSize({ width: 960, height: 800 });
  const host = page.getByTestId('pane-host');
  await expect.poll(() => host.evaluate(el => el.scrollWidth - el.clientWidth)).toBeGreaterThan(540);
  await expect(host).toHaveCSS('overflow-x', 'auto');
  // A leftward reveal must finish with the project control clear of
  // the corner even though the host itself starts at x=48.
  const panes = page.locator('section[data-pane-kind="thread"]');
  const second = headers.nth(1);
  const project = second.getByTestId('chat-header-project');
  await expect(panes.last()).toHaveAttribute('data-pane-focused', 'true');
  await host.evaluate(el => { el.scrollLeft = el.scrollWidth; });
  expect((await second.boundingBox())!.x).toBeLessThan(48);
  await page.keyboard.press('Alt+h');
  await expect(panes.nth(1)).toHaveAttribute('data-pane-focused', 'true');
  await expect.poll(async () => (await project.boundingBox())!.x).toBeGreaterThanOrEqual(120);
  await expect.poll(async () => (await second.boundingBox())!.x).toBe(120);

  // Manual scrolling can still put a header under the opaque corner.
  await second.evaluate(el => {
    const host = el.closest('[data-testid="pane-host"]')!;
    host.scrollLeft += el.getBoundingClientRect().left - 60;
  });
  await expect.poll(async () => Math.round((await second.boundingBox())!.x)).toBe(60);
  const covered = () => corner.evaluate(el => el.contains(document.elementFromPoint(78, 26)));
  expect(await covered()).toBe(true);
  await expect(corner).toHaveCSS('z-index', '32');
  const hairline = page.getByTestId('mac-corner-hairline');
  const hairlineBox = (await hairline.boundingBox())!;
  expect(Math.round(hairlineBox.x)).toBe(48);
  expect(Math.round(hairlineBox.x + hairlineBox.width)).toBe(120);
  expect(await corner.evaluate(el => getComputedStyle(el).backgroundColor)).toMatch(/^(?:oklch|rgb)\([^/]+\)$/);
  await second.getByTestId('pane-promote').click();
  await expect(second).toHaveCSS('padding-left', '80px');
  await expect.poll(async () => (await second.boundingBox())!.x).toBe(48);
  expect(await covered()).toBe(true);
  const promoted = panes.nth(1);
  await expect.poll(() => promoted.evaluate(el => el.style.clipPath)).toBe('');
  await second.getByTestId('pane-promote').click();
  await expect(promoted).toHaveAttribute('data-pane-promoted', 'false');
  expect((await project.boundingBox())!.x).toBeGreaterThanOrEqual(120);
  await second.getByTestId('pane-promote').click();
  await expect(promoted).toHaveAttribute('data-pane-promoted', 'true');
  await advertise(page, true);
  await expect(corner).toHaveCSS('width', '48px');
  expect(await hairline.evaluate(el => Math.round(el.getBoundingClientRect().width))).toBe(0);
  await expect(second).toHaveCSS('padding-left', '8px');
  const b = (await toggle.boundingBox())!;
  expect(b.x + b.width / 2).toBe(24);
  await toggle.click();
  await expect(toolbar).toHaveCSS('padding-left', '12px');
  await advertise(page, false);
  await expect(toolbar).toHaveCSS('padding-left', '86px');
});

test('only a primary press on free titlebar space routes to the native bridge', async ({ harness, page }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  await harness.open(page);
  await page.evaluate(() => {
    const messages: string[] = [];
    Object.assign(window, { recorded: messages });
    Object.defineProperty(window, 'chrome', { value: { webview: { postMessage: (m: string) => messages.push(m) } } });
  });
  const messages = () => page.evaluate(() => (window as Window & { recorded?: string[] }).recorded);
  const drag = async (y: number) => {
    await page.mouse.move(145, y);
    await page.mouse.down();
    await page.mouse.move(160, y + 6, { steps: 3 });
    await page.mouse.up();
  };
  await drag(26);
  await advertise(page, false);
  await expect(page.locator('.sidebar-toolbar')).toHaveCSS('height', '52px');
  await drag(3);
  await drag(52);
  await page.getByTestId('sidebar-collapse-toggle').locator('.lucide').evaluate(icon => {
    for (const type of ['mousedown', 'dblclick']) {
      icon.dispatchEvent(new MouseEvent(type, { bubbles: true, detail: 1, clientX: 103, clientY: 26 }));
      icon.dispatchEvent(new PointerEvent('pointermove', { bubbles: true, buttons: 1 }));
    }
  });
  expect(await messages()).toEqual([]);
  await advertise(page, true);
  await drag(26);
  await page.mouse.dblclick(180, 22);
  expect(await messages()).toEqual([]);
  await advertise(page, false);
  await drag(26);
  await page.mouse.dblclick(195, 22);
  expect(await messages()).toEqual(['wails:drag', 'wails:drag:doubleclick']);
});
