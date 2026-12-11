// The collapsed desktop sidebar's peek: a dwell on the rail opens the whole
// sidebar over the panes without moving them; a pointer crossing the rail,
// or resting on its Expand button, does not. The peek stays up while the
// pointer, a focused search field, a menu or a dialog it opened is inside
// it, and a mouse-clicked button does not hold it. Escape, opening a
// thread, and dropping a dragged row on a pane close it; the drag hides it
// while the pointer is over the panes, and a drop on a group inside it
// leaves it free to close. Closed under a resting pointer, it waits for the
// pointer to leave the rail. Switching apps keeps a dialog it opened. The
// search chord (Mod+/) opens it with the field focused, Escape gives focus
// back, and the sidebar stays collapsed across a reload. Escape in a rename
// inside it cancels the rename and keeps it; it paints above a promoted
// pane and below Settings; a dialog the sidebar opened survives the window
// crossing the collapse width both ways; and a drag that left it drops on
// the panes even over a pinned row's pin.
import type { Page } from '@playwright/test';
import { PEEK_LEAVE_GRACE_MS, PEEK_OPEN_DWELL_MS } from '../../frontend/src/lib/pageTiming.ts';
import { holdPageClock } from '../src/page-clock.js';
import { test, expect, type SeedResult } from './fixtures.js';

function thread(title: string) {
  return {
    title,
    provider: 'claude',
    turns: [{ userText: `About ${title}`, items: [{ kind: 'assistant_text', summary: `${title}.` }] }],
  };
}

async function setUp(harness: Parameters<Parameters<typeof test>[2]>[0]['harness'], page: Page): Promise<SeedResult> {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'peek', repo: {}, threads: [thread('Peek one'), thread('Peek two')] }],
  });
  await page.setViewportSize({ width: 1600, height: 900 });
  await page.clock.install();
  await harness.open(page);
  await page.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[0]}"]`).click();
  await expect(page.locator('section[data-pane-kind="thread"]')).toHaveCount(1);
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  return seed;
}

function paneRects(page: Page): Promise<string> {
  return page.locator('section[data-pane-kind]').evaluateAll((panes) => JSON.stringify(
    panes.map((pane) => { const r = pane.getBoundingClientRect(); return [r.left, r.top, r.width, r.height]; }),
  ));
}

async function hoverRail(page: Page): Promise<void> {
  const rail = (await page.getByTestId('sidebar-rail').boundingBox())!;
  await page.mouse.move(rail.x + rail.width / 2, rail.y + rail.height / 2);
}

async function moveToPanes(page: Page): Promise<void> {
  const host = (await page.getByTestId('pane-host').boundingBox())!;
  await page.mouse.move(host.x + host.width - 100, host.y + host.height / 2);
}

test('a dwell on the rail opens the peek over the panes; a crossing does not', async ({ harness, page }) => {
  await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  const rects = await paneRects(page);
  await moveToPanes(page);
  await holdPageClock(page);

  // Crossing: in and out of the rail inside the dwell, then well past it.
  await hoverRail(page);
  await page.clock.runFor(PEEK_OPEN_DWELL_MS - 20);
  await moveToPanes(page);
  await page.clock.runFor(PEEK_OPEN_DWELL_MS * 4);
  await expect(peek).toHaveCount(0);

  // Dwell: just short of it nothing shows, at it the peek covers the panes.
  await hoverRail(page);
  await page.clock.runFor(PEEK_OPEN_DWELL_MS - 1);
  await expect(peek).toHaveCount(0);
  await page.clock.runFor(1);
  await expect(peek).toBeVisible();
  expect(await paneRects(page)).toBe(rects);
  const box = (await peek.boundingBox())!;
  const pane = (await page.locator('section[data-pane-kind="thread"]').boundingBox())!;
  expect(box.x + box.width).toBeGreaterThan(pane.x);
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();

  // Leaving: open through the grace, closed after it.
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS - 1);
  await expect(peek).toBeVisible();
  await page.clock.runFor(1);
  await expect(peek).toHaveCount(0);
  expect(await paneRects(page)).toBe(rects);
  await page.clock.resume();
});

test('the peek stays up for its menu and its focused search, and Escape closes it', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await hoverRail(page);
  await expect(peek).toBeVisible();

  // A row's context menu holds the peek after the pointer leaves for it.
  const row = peek.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[1]}"]`);
  await row.click({ button: 'right' });
  const menu = page.getByRole('menu');
  await expect(menu).toBeVisible();
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS * 4);
  await expect(peek).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(menu).toHaveCount(0);
  // Escape went to the menu, not the peek; with the menu gone and the
  // pointer outside, the grace closes it.
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS);
  await expect(peek).toHaveCount(0);

  // A focused search field holds it the same way; Escape closes it.
  await hoverRail(page);
  await expect(peek).toBeVisible();
  await peek.getByRole('searchbox', { name: 'Search Projects and Threads' }).click();
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS * 4);
  await expect(peek).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
});

test('opening a thread from the peek closes it and shows the thread', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await hoverRail(page);
  await expect(peek).toBeVisible();
  await peek.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[1]}"]`).click();
  await expect(peek).toHaveCount(0);
  await expect(page.locator('section[data-pane-kind="thread"]').getByText('About Peek two', { exact: true })).toBeVisible();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
});

test('a row dragged out of the peek hides it over the panes and the drop closes it', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await hoverRail(page);
  await expect(peek).toBeVisible();

  const row = peek.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[1]}"]`);
  const from = (await row.boundingBox())!;
  await page.mouse.move(from.x + 20, from.y + from.height / 2);
  await page.mouse.down();
  await page.mouse.move(from.x + 40, from.y + from.height / 2, { steps: 4 });
  const host = (await page.getByTestId('pane-host').boundingBox())!;
  await page.mouse.move(host.x + host.width - 100, host.y + host.height / 2, { steps: 8 });
  // Hidden while over the panes, so the drop targets beneath it are reachable.
  await expect(peek).toHaveCSS('opacity', '0');
  await expect(peek).toHaveCSS('pointer-events', 'none');
  await page.mouse.up();
  await expect(peek).toHaveCount(0);
  await expect(page.locator('section[data-pane-kind="thread"]').getByText('About Peek two', { exact: true })).toBeVisible();
});

test('search opens the peek with the field focused and the sidebar stays collapsed', async ({ harness, page }) => {
  await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await moveToPanes(page);
  await page.keyboard.press('ControlOrMeta+/');
  await expect(peek).toBeVisible();
  await expect(peek.getByRole('searchbox', { name: 'Search Projects and Threads' })).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);
  await page.clock.resume();
  await page.reload();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  await expect(page.getByTestId('sidebar')).toHaveCount(0);
});

test('the rail Expand button keeps its tooltip and click: resting on it never opens the peek', async ({ harness, page }) => {
  await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  const toggle = page.getByTestId('sidebar-rail').getByTestId('sidebar-collapse-toggle');
  await moveToPanes(page);
  await holdPageClock(page);
  await toggle.hover();
  await page.clock.runFor(PEEK_OPEN_DWELL_MS * 4);
  await expect(peek).toHaveCount(0);
  // Off the button onto the rest of the rail: the dwell starts there.
  await hoverRail(page);
  await page.clock.runFor(PEEK_OPEN_DWELL_MS);
  await expect(peek).toBeVisible();
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS);
  await expect(peek).toHaveCount(0);
  // Back on the button, a click expands the sidebar for good.
  await toggle.hover();
  await page.clock.runFor(PEEK_OPEN_DWELL_MS * 4);
  await expect(peek).toHaveCount(0);
  await toggle.click();
  await expect(page.getByTestId('sidebar')).toBeVisible();
  await expect(page.getByTestId('sidebar-rail')).toHaveCount(0);
  await page.clock.resume();
  await page.reload();
  await expect(page.getByTestId('sidebar')).toBeVisible();
});

test('a peek closed under a resting pointer waits for the pointer to leave the rail', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await moveToPanes(page);
  await holdPageClock(page);
  await hoverRail(page);
  await page.clock.runFor(PEEK_OPEN_DWELL_MS);
  await expect(peek).toBeVisible();

  // Escape from the search field, with the pointer left over the rail's
  // strip of the peek.
  const search = peek.getByRole('searchbox', { name: 'Search Projects and Threads' });
  const searchBox = (await search.boundingBox())!;
  const railBox = (await page.getByTestId('sidebar-rail').boundingBox())!;
  expect(searchBox.x + 4).toBeLessThan(railBox.x + railBox.width);
  await search.click({ position: { x: 4, y: searchBox.height / 2 } });
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);
  await page.mouse.move(searchBox.x + 4, searchBox.y + searchBox.height / 2 + 2);
  await page.clock.runFor(PEEK_OPEN_DWELL_MS * 4);
  await expect(peek).toHaveCount(0);
  // Out and back: it opens again.
  await moveToPanes(page);
  await hoverRail(page);
  await page.clock.runFor(PEEK_OPEN_DWELL_MS);
  await expect(peek).toBeVisible();

  // A thread opened from its title closes the peek with the pointer over
  // the panes: the wait lifts on the next move, so the rail opens it again.
  // (Inside the rail's strip a row holds only its pin button.) The clock
  // runs while the pane loads the thread.
  await page.clock.resume();
  await peek.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[1]}"]`).click();
  await expect(peek).toHaveCount(0);
  await expect(page.locator('section[data-pane-kind="thread"]').getByText('About Peek two', { exact: true })).toBeVisible();
  await moveToPanes(page);
  await holdPageClock(page);
  await hoverRail(page);
  await page.clock.runFor(PEEK_OPEN_DWELL_MS);
  await expect(peek).toBeVisible();
  await page.clock.resume();
});

test('a clicked button inside does not hold the peek; a focused search field does', async ({ harness, page }) => {
  await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await moveToPanes(page);
  await holdPageClock(page);
  await hoverRail(page);
  await page.clock.runFor(PEEK_OPEN_DWELL_MS);
  await expect(peek).toBeVisible();

  const chevron = peek.getByRole('button', { name: 'Collapse Project', exact: true });
  await chevron.click();
  await expect(peek.getByRole('button', { name: 'Expand Project', exact: true })).toBeFocused();
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS);
  await expect(peek).toHaveCount(0);

  await hoverRail(page);
  await page.clock.runFor(PEEK_OPEN_DWELL_MS);
  await expect(peek).toBeVisible();
  await peek.getByRole('searchbox', { name: 'Search Projects and Threads' }).click();
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS * 4);
  await expect(peek).toBeVisible();
  await page.clock.resume();
});

test('Escape gives focus back to the composer that search took it from', async ({ harness, page }) => {
  await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  const composer = page.getByLabel('Message Input');
  await composer.click();
  await expect(composer).toBeFocused();
  await page.keyboard.press('ControlOrMeta+/');
  await expect(peek.getByRole('searchbox', { name: 'Search Projects and Threads' })).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);
  await expect(composer).toBeFocused();
  await page.keyboard.type('still typing');
  await expect(composer).toHaveValue('still typing');
});

test('switching apps keeps a dialog the peek opened, and its close lets the peek go', async ({ harness, page }) => {
  await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await moveToPanes(page);
  await hoverRail(page);
  await expect(peek).toBeVisible();
  await peek.getByRole('button', { name: 'Add Project', exact: true }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toBeVisible();
  // The window loses focus (another app in front) and comes back.
  await page.evaluate(() => window.dispatchEvent(new Event('blur')));
  await expect(dialog).toBeVisible();
  await expect(peek).toBeVisible();
  // Closed with the mouse, over the dialog: the peek goes after the grace.
  await dialog.getByRole('button', { name: 'Cancel', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect(peek).toHaveCount(0);

  // With nothing open, blur closes the peek at once.
  await hoverRail(page);
  await expect(peek).toBeVisible();
  await page.evaluate(() => window.dispatchEvent(new Event('blur')));
  await expect(peek).toHaveCount(0);
});

test('a row dropped on a group inside the peek leaves it free to close', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const [, twoId] = seed.projects[0].threadIds;
  const group = await harness.rpc<{ id: string }>('CreateThreadGroup', seed.projects[0].projectId, 'Peek group');
  const peek = page.getByTestId('sidebar-peek');
  await moveToPanes(page);
  await hoverRail(page);
  await expect(peek).toBeVisible();
  const groupRow = peek.getByTestId('thread-group-row');
  await expect(groupRow).toHaveCount(1);
  await peek.locator(`[data-sidebar-thread-id="${twoId}"]`).dragTo(groupRow);
  await expect.poll(async () => {
    const rows = await harness.rpc<Array<{ id: string; groupId?: string }>>('HarnessListThreadRows');
    return rows.find((row) => row.id === twoId)?.groupId;
  }).toBe(group.id);
  // The pointer rests where it dropped the row: the peek stays under it.
  await holdPageClock(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS * 4);
  await expect(peek).toBeVisible();
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS);
  await expect(peek).toHaveCount(0);
  await page.clock.resume();
});

test('Settings opened from the peek paints above it', async ({ harness, page }) => {
  await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await moveToPanes(page);
  await hoverRail(page);
  await expect(peek).toBeVisible();
  const box = (await peek.boundingBox())!;
  await peek.getByTestId('sidebar-settings-button').click();
  await expect(page.locator('#settings-tab-chat')).toBeVisible();
  // Over the peek's area, what is hit is the Settings surface or its scrim.
  const hit = await page.evaluate(([x, y]) => {
    const el = document.elementFromPoint(x, y);
    return el?.closest('[data-testid="settings-overlay"], [data-testid="settings-overlay-scrim"]')
      ?.getAttribute('data-testid') ?? el?.outerHTML.slice(0, 120) ?? null;
  }, [box.x + box.width / 2, box.y + box.height / 2]);
  expect(['settings-overlay', 'settings-overlay-scrim']).toContain(hit);
});

test('Escape in a rename inside the peek cancels the rename and keeps the peek', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const [, twoId] = seed.projects[0].threadIds;
  const peek = page.getByTestId('sidebar-peek');
  // Focus starts in the composer, the peek's return target for Escape.
  const composer = page.getByLabel('Message Input');
  await composer.click();
  await moveToPanes(page);
  await hoverRail(page);
  await expect(peek).toBeVisible();
  await peek.locator(`[data-sidebar-thread-id="${twoId}"]`).click({ button: 'right' });
  await page.getByRole('menuitem', { name: 'Rename Thread' }).click();
  const field = peek.getByRole('textbox', { name: 'Rename Thread' });
  await expect(field).toBeFocused();
  await field.fill('Renamed by mistake');
  await page.keyboard.press('Escape');
  // The field claimed the Escape: the rename is cancelled, nothing saved,
  // and the peek stays with the pointer in it.
  await expect(field).toHaveCount(0);
  await expect(peek.locator(`[data-sidebar-thread-id="${twoId}"]`)).toContainText('Peek two');
  await expect(peek).toBeVisible();
  await expect(composer).not.toBeFocused();
  const rows = await harness.rpc<Array<{ id: string; title: string }>>('HarnessListThreadRows');
  expect(rows.find((row) => row.id === twoId)?.title).toBe('Peek two');
});

test('the peek paints above a promoted pane', async ({ harness, page }) => {
  await setUp(harness, page);
  const pane = page.locator('section[data-pane-kind="thread"]');
  await pane.getByTestId('chat-header').getByTestId('pane-promote').click();
  await expect(pane).toHaveAttribute('data-pane-promoted', 'true');
  const peek = page.getByTestId('sidebar-peek');
  await moveToPanes(page);
  await hoverRail(page);
  await expect(peek).toBeVisible();
  const search = peek.getByRole('searchbox', { name: 'Search Projects and Threads' });
  const box = (await search.boundingBox())!;
  const hit = await page.evaluate(([x, y]) => {
    const el = document.elementFromPoint(x, y);
    return el?.getAttribute('aria-label') ?? el?.outerHTML.slice(0, 120) ?? null;
  }, [box.x + box.width / 2, box.y + box.height / 2]);
  expect(hit).toBe('Search Projects and Threads');
});

test('a dialog the sidebar opened survives the window crossing the collapse width, both ways', async ({ harness, page }) => {
  await setUp(harness, page);
  // Docked in a wide window, Add Project open.
  await page.getByTestId('sidebar-collapse-toggle').click();
  const sidebar = page.getByTestId('sidebar');
  await expect(sidebar).toBeVisible();
  await sidebar.getByRole('button', { name: 'Add Project', exact: true }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toBeVisible();
  const path = dialog.getByRole('textbox').first();
  await path.fill('/tmp/kept-across-the-threshold');

  // Narrowed past the collapse width: the sidebar lays over the panes as a
  // peek, and the dialog (with what was typed) stays.
  await page.setViewportSize({ width: 700, height: 900 });
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  await expect(page.getByTestId('sidebar-peek')).toBeVisible();
  await expect(dialog).toBeVisible();
  await expect(path).toHaveValue('/tmp/kept-across-the-threshold');
  // Widened back: docked again, dialog still up.
  await page.setViewportSize({ width: 1600, height: 900 });
  await expect(sidebar).toBeVisible();
  await expect(page.getByTestId('sidebar-rail')).toHaveCount(0);
  await expect(dialog).toBeVisible();
  await expect(path).toHaveValue('/tmp/kept-across-the-threshold');

  // Opened from the peek in a narrow window, then widened: the same.
  await dialog.getByRole('button', { name: 'Cancel', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await page.setViewportSize({ width: 700, height: 900 });
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  const peek = page.getByTestId('sidebar-peek');
  await moveToPanes(page);
  await hoverRail(page);
  await expect(peek).toBeVisible();
  await peek.getByRole('button', { name: 'Add Project', exact: true }).click();
  await expect(dialog).toBeVisible();
  await page.setViewportSize({ width: 1600, height: 900 });
  await expect(sidebar).toBeVisible();
  await expect(dialog).toBeVisible();
  await dialog.getByRole('button', { name: 'Cancel', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect(sidebar).toBeVisible();
});

test('a row dragged out and back over a pinned row drops on the panes, not on the hidden pin', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const [oneId, twoId] = seed.projects[0].threadIds;
  const peek = page.getByTestId('sidebar-peek');
  await moveToPanes(page);
  await hoverRail(page);
  await expect(peek).toBeVisible();
  // A pinned row's pin takes pointer events of its own.
  const oneRow = peek.locator(`[data-sidebar-thread-id="${oneId}"]`);
  await oneRow.hover();
  await oneRow.getByTestId('thread-row-pin').click();
  const pin = peek.locator(`[data-sidebar-thread-id="${oneId}"]`).getByTestId('thread-row-pin');
  await expect(pin).toHaveAttribute('aria-pressed', 'true');
  const row = peek.locator(`[data-sidebar-thread-id="${twoId}"]`);
  // Pinning re-sorts the rows with a move animation: read them at rest.
  let last = '';
  await expect.poll(async () => {
    const now = JSON.stringify([await pin.boundingBox(), await row.boundingBox()]);
    const still = now === last;
    last = now;
    return still;
  }).toBe(true);
  const pinBox = (await pin.boundingBox())!;
  const from = (await row.boundingBox())!;
  await page.mouse.move(from.x + 40, from.y + from.height / 2);
  await page.mouse.down();
  await page.mouse.move(from.x + 60, from.y + from.height / 2, { steps: 4 });
  const host = (await page.getByTestId('pane-host').boundingBox())!;
  await page.mouse.move(host.x + host.width - 100, host.y + host.height / 2, { steps: 8 });
  await expect(peek).toHaveCSS('opacity', '0');
  // Back over where the pin is, under the hidden peek.
  await page.mouse.move(pinBox.x + pinBox.width / 2, pinBox.y + pinBox.height / 2, { steps: 8 });
  await page.mouse.up();
  await expect(peek).toHaveCount(0);
  await expect(page.locator('section[data-pane-kind="thread"]').getByText('About Peek two', { exact: true })).toBeVisible();
});
