// The window fits whatever its width and zoom: at 1920, 1536 and 1280 wide
// (a 1920px window at 100%, 125% and 150% display scaling) and at the app
// zoom's 123% and 154% text, nothing in the sidebar reaches past its edge,
// the system stats line (CPU, RAM) stays inside it, the sidebar grows with
// the zoom, and the page and pane strip do not scroll sideways. Three panes
// in a 1920px window fit side by side because the sidebar gives way.
import type { Page } from '@playwright/test';
import { test, expect, type SeedResult } from './fixtures.js';

interface Fit {
  sidebarWidth: number;
  faults: string[];
}

// What reaches past its box: the page, the sidebar or a pane strip that
// scrolls sideways, or a sidebar element drawn past the sidebar's edge.
// An element inside a box that clips or scrolls is that box's business.
async function fit(page: Page): Promise<Fit> {
  return await page.evaluate(() => {
    const faults: string[] = [];
    const doc = document.scrollingElement!;
    if (doc.scrollWidth > doc.clientWidth + 1) faults.push(`page ${doc.scrollWidth}px in ${doc.clientWidth}px`);
    const sidebar = document.querySelector<HTMLElement>('[data-testid="sidebar"]')!;
    if (sidebar.scrollWidth > sidebar.clientWidth + 1) faults.push(`sidebar ${sidebar.scrollWidth}px in ${sidebar.clientWidth}px`);
    const box = sidebar.getBoundingClientRect();
    const clipped = (el: Element) => {
      for (let up = el.parentElement; up && up !== sidebar; up = up.parentElement) {
        if (getComputedStyle(up).overflowX !== 'visible') return true;
      }
      return false;
    };
    for (const el of sidebar.querySelectorAll('*')) {
      const rect = el.getBoundingClientRect();
      if (rect.width === 0 || clipped(el) || el.closest('.sr-only, [data-testid="sidebar-resizer"]')) continue;
      if (rect.left < box.left - 1 || rect.right > box.right + 1) {
        faults.push(`"${(el.textContent ?? '').trim().slice(0, 40)}" spans ${Math.round(rect.left)}-${Math.round(rect.right)}px in 0-${Math.round(box.right)}px`);
      }
    }
    const host = document.querySelector<HTMLElement>('[data-testid="pane-host"]');
    if (host && host.scrollWidth > host.clientWidth + 1) faults.push(`pane strip ${host.scrollWidth}px in ${host.clientWidth}px`);
    return { sidebarWidth: box.width, faults };
  });
}

// Ctrl +/- steps the text 1px from 13px; the root font size follows it.
async function zoomTo(page: Page, fontSize: number): Promise<void> {
  await page.keyboard.press('ControlOrMeta+0');
  for (let size = 13; size < fontSize; size++) await page.keyboard.press('ControlOrMeta+=');
  const rootPx = `${String(Math.round(((fontSize * 16) / 13) * 1e4) / 1e4)}px`;
  await expect.poll(() => page.evaluate(() => getComputedStyle(document.documentElement).fontSize)).toBe(rootPx);
}

function thread(title: string) {
  return { title, provider: 'claude', turns: [{ userText: `About ${title}`, items: [{ kind: 'assistant_text', summary: `${title}. ${'A line of prose that wraps. '.repeat(30)}` }] }] };
}

test('sidebar and pane fit at every width and zoom, and the system stats stay inside the sidebar', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'layout-fit', repo: {}, threads: [thread('Only thread')] }],
  });
  await page.setViewportSize({ width: 1920, height: 1080 });
  await harness.open(page);
  await page.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[0]}"]`).click();
  await expect(page.locator('section[data-pane-kind="thread"]')).toHaveCount(1);
  await expect(page.getByTestId('system-stats-line')).toContainText('RAM');

  for (const width of [1920, 1536, 1280]) {
    await page.setViewportSize({ width, height: 1080 });
    let lastSidebar = 0;
    for (const fontSize of [13, 16, 20]) {
      await zoomTo(page, fontSize);
      const result = await fit(page);
      expect(result.faults, `${width}px wide at ${fontSize}px text`).toEqual([]);
      // The sidebar grows with the zoom.
      expect(result.sidebarWidth).toBeGreaterThan(lastSidebar);
      lastSidebar = result.sidebarWidth;
    }
  }
});

test('three panes fit a 1920px window side by side: the sidebar gives way', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'layout-fit-three', repo: {}, threads: [thread('First'), thread('Second'), thread('Third')] }],
  });
  const [first, second, third] = seed.projects[0].threadIds;
  await page.setViewportSize({ width: 1920, height: 1080 });
  await harness.open(page);
  await page.locator(`[data-sidebar-thread-id="${first}"]`).click();
  await page.locator(`[data-sidebar-thread-id="${second}"]`).click({ modifiers: ['ControlOrMeta'] });
  await page.locator(`[data-sidebar-thread-id="${third}"]`).click({ modifiers: ['ControlOrMeta'] });
  const panes = page.locator('section[data-pane-kind="thread"]');
  await expect(panes).toHaveCount(3);

  await expect.poll(async () => (await fit(page)).faults).toEqual([]);
  const minWidth = Number(await panes.first().getAttribute('data-pane-min-width'));
  expect((await fit(page)).sidebarWidth).toBe(1920 - 3 * minWidth);
  for (const pane of await panes.all()) {
    const box = (await pane.boundingBox())!;
    expect(box.x).toBeGreaterThanOrEqual(1920 - 3 * minWidth - 1);
    expect(box.x + box.width).toBeLessThanOrEqual(1921);
  }
});
