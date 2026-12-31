// Sidebar, collapsed rail, scrollable sidebar sections, and pane strip fit
// across window widths and the full 8px-26px zoom range, non-destructive
// window shrink/restore + collapse/expand + zoomed pointer drag, custom
// pane min-width persistence across reload, and the narrow-window
// auto-collapse: exactly where one pane would start to scroll, per pane
// density, never persisted, pinned open by the toggle.
import type { Page } from '@playwright/test';
import { test, expect, type SeedResult } from './fixtures.js';

interface Fit {
  sidebarWidth: number;
  faults: string[];
}

// Check for horizontal overflow on the page, sidebar (expanded or collapsed
// rail), scrollable sidebar regions (including sidebar-sections, whose
// overflow-y-auto computes to overflow-x: auto), and optionally the pane strip.
// Only elements inside an intentionally clipping box (overflow-x: hidden/clip,
// such as .truncate) are skipped from descendant bounds checks.
async function fit(page: Page, options: { checkPaneStrip?: boolean } = {}): Promise<Fit> {
  const { checkPaneStrip = true } = options;
  return await page.evaluate((checkStrip) => {
    const faults: string[] = [];
    const doc = document.scrollingElement!;
    if (doc.scrollWidth > doc.clientWidth + 1) {
      faults.push(`page ${doc.scrollWidth}px in ${doc.clientWidth}px`);
    }

    const sidebar =
      document.querySelector<HTMLElement>('[data-testid="sidebar"]') ??
      document.querySelector<HTMLElement>('[data-testid="sidebar-rail"]');
    if (!sidebar) {
      return { sidebarWidth: 0, faults: [...faults, 'missing sidebar'] };
    }

    if (sidebar.scrollWidth > sidebar.clientWidth + 1) {
      faults.push(`${sidebar.dataset.testid} ${sidebar.scrollWidth}px in ${sidebar.clientWidth}px`);
    }

    const box = sidebar.getBoundingClientRect();
    const isHiddenClipped = (el: Element): boolean => {
      for (let up = el.parentElement; up && up !== sidebar; up = up.parentElement) {
        const ox = getComputedStyle(up).overflowX;
        if (ox === 'hidden' || ox === 'clip') return true;
      }
      return false;
    };

    for (const el of sidebar.querySelectorAll<HTMLElement>('*')) {
      if (el.closest('.sr-only, [data-testid="sidebar-resizer"]')) continue;
      const ox = getComputedStyle(el).overflowX;
      if ((ox === 'auto' || ox === 'scroll') && el.scrollWidth > el.clientWidth + 1) {
        const label = el.dataset.testid || el.tagName.toLowerCase();
        faults.push(`${label} scrolls horizontally ${el.scrollWidth}px in ${el.clientWidth}px`);
      }
      const rect = el.getBoundingClientRect();
      if (rect.width === 0 || isHiddenClipped(el)) continue;
      if (rect.left < box.left - 1 || rect.right > box.right + 1) {
        const label = el.dataset.testid || (el.textContent ?? '').trim().slice(0, 40) || el.tagName.toLowerCase();
        faults.push(`"${label}" spans ${Math.round(rect.left)}-${Math.round(rect.right)}px in ${Math.round(box.left)}-${Math.round(box.right)}px`);
      }
    }

    if (checkStrip) {
      const host = document.querySelector<HTMLElement>('[data-testid="pane-host"]');
      if (host && host.scrollWidth > host.clientWidth + 1) {
        faults.push(`pane strip ${host.scrollWidth}px in ${host.clientWidth}px`);
      }
    }

    return { sidebarWidth: Math.round(box.width), faults };
  }, checkPaneStrip);
}

// Step zoom via the keyboard chords from 13px baseline to target fontSize.
async function zoomTo(page: Page, fontSize: number): Promise<void> {
  await page.keyboard.press('ControlOrMeta+0');
  if (fontSize > 13) {
    for (let size = 13; size < fontSize; size++) await page.keyboard.press('ControlOrMeta+=');
  } else if (fontSize < 13) {
    for (let size = 13; size > fontSize; size--) await page.keyboard.press('ControlOrMeta+-');
  }
  const expectedRootPx = (fontSize * 16) / 13;
  await expect.poll(() => page.evaluate(() => Number.parseFloat(getComputedStyle(document.documentElement).fontSize)))
    .toBeCloseTo(expectedRootPx, 2);
}

function thread(title: string) {
  return {
    title,
    provider: 'claude',
    turns: [{
      userText: `About ${title}`,
      items: [{ kind: 'assistant_text', summary: `${title}. ${'A line of prose that wraps. '.repeat(20)}` }],
    }],
  };
}

test('expanded sidebar and collapsed rail fit across widths and the full zoom range (8px to 26px)', async ({ harness, page }) => {
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'layout-fit-project-with-a-very-long-name', repo: {}, threads: [thread('Only thread')] }],
  });
  await page.setViewportSize({ width: 1920, height: 1080 });
  await harness.open(page);
  await page.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[0]}"]`).click();
  await expect(page.locator('section[data-pane-kind="thread"]')).toHaveCount(1);
  await expect(page.getByTestId('system-stats-line')).toContainText('RAM');
  await expect(page.getByTestId('sidebar-assistants-section')).toBeVisible();

  const expectedByZoom: ReadonlyArray<[number, number]> = [
    [8, 200],
    [13, 280],
    [20, 431],
    [26, 560],
  ];
  for (const width of [1920, 1536, 1280]) {
    await page.setViewportSize({ width, height: 1080 });
    for (const [fontSize, expectedSidebarWidth] of expectedByZoom) {
      await zoomTo(page, fontSize);
      const expanded = await fit(page);
      expect(expanded.faults, `expanded ${width}px at ${fontSize}px text`).toEqual([]);
      expect(expanded.sidebarWidth, `${width}px at ${fontSize}px`).toBe(expectedSidebarWidth);
    }
  }

  // Narrow window at high zoom (800px -> 240px sidebar at 20px text): forces
  // SidebarDeviceFilter ("Projects"), SystemStatsFooter ("RAM") and
  // SettingsFooter to truncate/compact inside sidebar-sections with zero
  // overflow. The window is below the zoomed floor plus one pane, so the
  // sidebar shows its rail until the toggle pins it open.
  await page.setViewportSize({ width: 800, height: 900 });
  await zoomTo(page, 20);
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(page.getByTestId('sidebar')).toBeVisible();
  const tight = await fit(page, { checkPaneStrip: false });
  expect(tight.sidebarWidth).toBe(240);
  expect(tight.faults, 'tight 800px at 20px text').toEqual([]);
  const headerTruncation = await page.evaluate(() => {
    const projects = document.querySelector<HTMLElement>('[data-testid="sidebar-projects-section"] header h2 .truncate');
    const assistants = document.querySelector<HTMLElement>('[data-testid="sidebar-assistants-section"] header h2 .truncate');
    return {
      projectsTruncated: projects !== null && projects.scrollWidth > projects.clientWidth,
      assistantsMounted: assistants !== null,
    };
  });
  expect(headerTruncation).toEqual({ projectsTruncated: true, assistantsMounted: true });

  // The collapsed rail scales with zoom, so its tiles and buttons never
  // overflow it.
  await page.setViewportSize({ width: 1280, height: 1080 });
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  const expectedRailByZoom: ReadonlyArray<[number, number]> = [
    [8, 30],
    [13, 48],
    [20, 74],
    [26, 96],
  ];
  for (const [fontSize, expectedRailWidth] of expectedRailByZoom) {
    await zoomTo(page, fontSize);
    const collapsed = await fit(page);
    expect(collapsed.faults, `collapsed rail at ${fontSize}px text`).toEqual([]);
    expect(collapsed.sidebarWidth, `rail at ${fontSize}px`).toBe(expectedRailWidth);
  }
});

test('a short window keeps every part of the rail in reach, and a peek its height as the window shrinks', async ({ harness, page }) => {
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });
  await harness.rpc<SeedResult>('HarnessSeed', {
    projects: Array.from({ length: 12 }, (_, i) => ({ name: `short-${i}`, repo: {}, threads: Array.from({ length: 4 }, (_, n) => thread(`Thread ${i}-${n}`)) })),
  });
  await page.setViewportSize({ width: 1280, height: 900 });
  await harness.open(page);
  await page.getByTestId('sidebar-collapse-toggle').click();
  const rail = page.getByTestId('sidebar-rail');
  const tiles = rail.getByTestId('sidebar-rail-project');
  await expect(tiles).toHaveCount(12);
  for (const [height, fontSize] of [[900, 13], [480, 13], [480, 26], [320, 26]] as const) {
    await page.setViewportSize({ width: 1280, height });
    await zoomTo(page, fontSize);
    const at = `${height}px at ${fontSize}px text`;
    expect((await fit(page)).faults, at).toEqual([]);
    const tile = (await tiles.first().boundingBox())!;
    expect((await rail.getByTestId('sidebar-rail-projects').boundingBox())!.height, at).toBeGreaterThanOrEqual(tile.height * 2);
    // Reached by scrolling the rail where the window is too short for it all.
    for (const part of [
      rail.getByTestId('sidebar-rail-assistants'),
      rail.getByTestId('sidebar-rail-settings'),
      tiles.last(),
      rail.getByTestId('sidebar-collapse-toggle'),
    ]) {
      await part.scrollIntoViewIfNeeded();
      await expect(part, at).toBeInViewport({ ratio: 0.99 });
    }
  }

  // Opened in a tall window, low and high in its list, then made short.
  await zoomTo(page, 13);
  const peek = page.getByTestId('sidebar-peek');
  for (const tile of [tiles.nth(8), tiles.last()]) {
    await page.setViewportSize({ width: 1280, height: 900 });
    await tile.click();
    await expect(peek).toBeVisible();
    await page.setViewportSize({ width: 1280, height: 240 });
    await expect.poll(async () => (await peek.boundingBox())!.height).toBeGreaterThanOrEqual(100);
    const box = (await peek.boundingBox())!;
    expect(box.y).toBeGreaterThanOrEqual(0);
    expect(box.y + box.height).toBeLessThanOrEqual(240);
    await page.keyboard.press('Escape');
    await expect(peek).toHaveCount(0);
  }
});

test('window shrink, collapse/expand, and zoomed drag preserve 100%-zoom preferred width', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'shrink-restore', repo: {}, threads: [thread('Main')] }],
  });
  await page.setViewportSize({ width: 1600, height: 900 });
  await harness.open(page);
  await page.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[0]}"]`).click();

  // Drag sidebar wider to ~520px at 100% zoom.
  const resizer = page.getByTestId('sidebar-resizer');
  let box = (await resizer.boundingBox())!;
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.down();
  await page.mouse.move(520, box.y + box.height / 2);
  await page.mouse.up();
  await expect.poll(async () => (await fit(page)).sidebarWidth).toBeGreaterThanOrEqual(500);
  const preferredWidth = (await fit(page)).sidebarWidth;

  // Shrink window so the sidebar clamps (900 - 560 = 340px), then collapse & expand.
  await page.setViewportSize({ width: 900, height: 900 });
  await expect.poll(async () => (await fit(page)).sidebarWidth).toBe(340);
  expect((await fit(page)).faults).toEqual([]);

  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(page.getByTestId('sidebar')).toBeVisible();
  expect((await fit(page)).sidebarWidth).toBe(340);

  // Widening back restores the saved preferred width.
  await page.setViewportSize({ width: 1600, height: 900 });
  await expect.poll(async () => (await fit(page)).sidebarWidth).toBe(preferredWidth);

  // Real pointer drag at 20px zoom stores the matching 100%-zoom preferred width.
  await zoomTo(page, 20);
  box = (await resizer.boundingBox())!;
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.down();
  await page.mouse.move(400, box.y + box.height / 2);
  await page.mouse.up();
  await expect.poll(async () => (await fit(page)).sidebarWidth).toBeGreaterThanOrEqual(395);
  await expect.poll(async () => (await fit(page)).sidebarWidth).toBeLessThanOrEqual(405);
  const draggedZoomedWidth = (await fit(page)).sidebarWidth;
  await zoomTo(page, 13);
  await expect.poll(async () => (await fit(page)).sidebarWidth)
    .toBe(Math.round((draggedZoomedWidth * 13) / 20));
});

test('custom pane min-width in Settings fits three panes on 1920px and survives reload', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'custom-pane-width', repo: {}, threads: [thread('First'), thread('Second'), thread('Third')] }],
  });
  const [first, second, third] = seed.projects[0].threadIds;
  await page.setViewportSize({ width: 1920, height: 1080 });
  await harness.open(page);
  await page.locator(`[data-sidebar-thread-id="${first}"]`).click();
  await page.locator(`[data-sidebar-thread-id="${second}"]`).click({ modifiers: ['ControlOrMeta'] });
  await page.locator(`[data-sidebar-thread-id="${third}"]`).click({ modifiers: ['ControlOrMeta'] });
  const panes = page.locator('section[data-pane-kind="thread"]');
  await expect(panes).toHaveCount(3);

  // At default 280px sidebar and 560px compact min-width, 3 panes overflow 1640px.
  const before = await fit(page);
  expect(before.sidebarWidth).toBe(280);
  expect(before.faults.some((fault) => fault.startsWith('pane strip '))).toBe(true);

  // Open Settings -> Chat -> Pane density and set a non-default Custom min-width (520px).
  await page.getByTestId('sidebar-settings-button').click();
  await page.locator('#settings-tab-chat').click();
  await page.getByTestId('pane-density-option-custom').locator('input[type="radio"]').check();
  const widthInput = page.getByTestId('pane-density-custom-width');
  await widthInput.fill('520');
  await widthInput.press('Enter');
  await page.keyboard.press('Escape');

  await expect.poll(async () => Number(await panes.first().getAttribute('data-pane-min-width'))).toBe(520);
  await expect.poll(async () => (await fit(page)).faults).toEqual([]);
  // Sidebar stays at its user-controlled 280px width.
  expect((await fit(page)).sidebarWidth).toBe(280);

  // Reloading keeps the custom 520px minimum and the re-anchored three-pane fit.
  await page.reload();
  await expect(panes).toHaveCount(3);
  await expect.poll(async () => Number(await panes.first().getAttribute('data-pane-min-width'))).toBe(520);
  await expect.poll(async () => (await fit(page)).faults).toEqual([]);
  expect((await fit(page)).sidebarWidth).toBe(280);

  // Setting the 360px custom floor fits three 360px panes in a 1360px window
  // (280 + 3 * 360 = 1360) with no horizontal overflow inside any pane.
  await page.getByTestId('sidebar-settings-button').click();
  await page.locator('#settings-tab-chat').click();
  const reloadWidthInput = page.getByTestId('pane-density-custom-width');
  await reloadWidthInput.fill('360');
  await reloadWidthInput.press('Enter');
  await page.keyboard.press('Escape');
  await page.setViewportSize({ width: 1360, height: 900 });
  await expect.poll(async () => Number(await panes.first().getAttribute('data-pane-min-width'))).toBe(360);
  await expect.poll(async () => (await fit(page)).faults).toEqual([]);
  const paneOverflow = await page.evaluate(() =>
    Array.from(document.querySelectorAll<HTMLElement>('section[data-pane-kind="thread"]'))
      .filter((pane) => pane.scrollWidth > pane.clientWidth + 1)
      .map((pane) => `${pane.dataset.paneId}: ${pane.scrollWidth}px in ${pane.clientWidth}px`),
  );
  expect(paneOverflow).toEqual([]);
});

async function setPaneDensity(page: Page, density: 'compact' | 'comfortable' | 'spacious'): Promise<void> {
  await page.getByTestId('sidebar-settings-button').click();
  await page.locator('#settings-tab-chat').click();
  await page.getByTestId(`pane-density-option-${density}`).locator('input[type="radio"]').check();
  await page.keyboard.press('Escape');
}

test('the sidebar collapses exactly where one pane would start to scroll, per pane density', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'auto-collapse', repo: {}, threads: [thread('Only')] }],
  });
  await page.setViewportSize({ width: 1920, height: 900 });
  await harness.open(page);
  await page.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[0]}"]`).click();
  await expect(page.locator('section[data-pane-kind="thread"]')).toHaveCount(1);

  // The sidebar's floor (200px at 100%) beside one pane at the minimum width.
  for (const [density, minPane] of [['comfortable', 880], ['spacious', 1400], ['compact', 560]] as const) {
    await page.setViewportSize({ width: 1920, height: 900 });
    await setPaneDensity(page, density);
    const threshold = 200 + minPane;
    await page.setViewportSize({ width: threshold, height: 900 });
    await expect(page.getByTestId('sidebar')).toBeVisible();
    await expect.poll(async () => (await fit(page)).sidebarWidth, `${density} at ${threshold}px`).toBe(200);
    expect((await fit(page)).faults, `${density} at ${threshold}px`).toEqual([]);
    await page.setViewportSize({ width: threshold - 1, height: 900 });
    await expect(page.getByTestId('sidebar-rail'), `${density} at ${threshold - 1}px`).toBeVisible();
    expect((await fit(page, { checkPaneStrip: false })).faults).toEqual([]);
  }

  // Auto-collapse is not a choice: a reload in the narrow window shows the
  // rail, and widening restores the sidebar.
  await page.setViewportSize({ width: 700, height: 900 });
  await page.reload();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  await page.setViewportSize({ width: 1600, height: 900 });
  await expect(page.getByTestId('sidebar')).toBeVisible();

  // Pinned open while narrow, then collapsed while narrow: widening restores it.
  await page.setViewportSize({ width: 700, height: 900 });
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(page.getByTestId('sidebar')).toBeVisible();
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  await page.setViewportSize({ width: 1600, height: 900 });
  await expect(page.getByTestId('sidebar')).toBeVisible();

  // A pin lasts only while narrow: after widening, narrowing collapses again.
  await page.setViewportSize({ width: 700, height: 900 });
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(page.getByTestId('sidebar')).toBeVisible();
  await page.setViewportSize({ width: 1600, height: 900 });
  // The shell has seen the wide window: the pinned 200px floor gave way to
  // the preferred width, so the pin is spent before narrowing again.
  await expect.poll(async () => (await fit(page)).sidebarWidth).toBeGreaterThan(200);
  await page.setViewportSize({ width: 700, height: 900 });
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();

  // A collapse made while wide is a choice and survives a reload.
  await page.setViewportSize({ width: 1600, height: 900 });
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  await page.reload();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  await page.getByTestId('sidebar-collapse-toggle').click();
  await page.reload();
  await expect(page.getByTestId('sidebar')).toBeVisible();
});
