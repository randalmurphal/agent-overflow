// The collapsed desktop sidebar's rail and its peeks. Resting on non-tile
// rail controls opens nothing; hovering a project or Assistants tile opens
// its scoped peek beside the rail after a short dwell, and Search (or Mod+/)
// lays the whole sidebar over the panes with the field focused.
//
// Either peek stays up while the pointer is inside it (or on the tile that
// opened a scoped peek), while a focused search/rename field, a menu or a
// dialog it opened is up, and closes after a short grace once nothing holds
// it. Escape, opening a thread, outside presses, and dropping a dragged row
// on a pane close either; the drag hides it while the pointer is over the
// panes, and a drop on a group inside it leaves it free to close. Switching
// apps keeps a dialog it opened. Escape gives focus back, and the sidebar
// stays collapsed across a reload. Escape in a rename inside it cancels the
// rename and keeps it; it paints above a promoted pane and below Settings; a
// dialog the sidebar opened survives the window crossing the collapse width
// both ways, and chords pressed under one opened in a project's peek open
// nothing out of sight; and a drag that left it reaches what is under it,
// even over a pinned row's pin.
import type { Locator, Page } from '@playwright/test';
import { PEEK_LEAVE_GRACE_MS, PEEK_OPEN_DWELL_MS, PEEK_SWITCH_DWELL_MS } from '../../frontend/src/lib/pageTiming.ts';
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

/** Opens the full peek from the rail's Search, its field focused. */
async function openFullPeek(page: Page): Promise<Locator> {
  await page.getByTestId('sidebar-rail-search').click();
  const peek = page.getByTestId('sidebar-peek');
  await expect(searchField(peek)).toBeFocused();
  return peek;
}

/** Opens the full peek with the pointer in it and its search put away, so the pointer is what holds it. */
async function openHeldByPointer(page: Page): Promise<Locator> {
  const peek = await openFullPeek(page);
  await peek.getByRole('heading', { name: 'Projects' }).hover();
  await searchField(peek).evaluate((field: HTMLElement) => field.blur());
  await expect(searchField(peek)).toHaveCount(0);
  return peek;
}

function searchField(peek: Locator): Locator {
  return peek.getByRole('searchbox', { name: 'Search Projects and Threads' });
}

async function moveToPanes(page: Page): Promise<void> {
  const host = (await page.getByTestId('pane-host').boundingBox())!;
  await page.mouse.move(host.x + host.width - 100, host.y + host.height / 2);
}

test('resting on rail controls opens nothing; tile hover opens a project card and Search lays the sidebar over the panes', async ({ harness, page }) => {
  await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  const rects = await paneRects(page);
  await holdPageClock(page);
  for (const part of ['sidebar-collapse-toggle', 'sidebar-rail-search']) {
    await page.getByTestId('sidebar-rail').getByTestId(part).hover();
    await page.clock.runFor(2_000);
    await expect(peek, part).toHaveCount(0);
  }

  // Hovering a project tile opens its scoped card after the dwell and closes after leaving.
  await page.getByTestId('sidebar-rail').getByTestId('sidebar-rail-project').hover();
  await page.clock.runFor(PEEK_OPEN_DWELL_MS - 1);
  await expect(peek).toHaveCount(0);
  await page.clock.runFor(1);
  await expect(peek).toBeVisible();
  expect(await paneRects(page)).toBe(rects);
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS - 1);
  await expect(peek).toBeVisible();
  await page.clock.runFor(1);
  await expect(peek).toHaveCount(0);

  await openHeldByPointer(page);
  expect(await paneRects(page)).toBe(rects);
  const box = (await peek.boundingBox())!;
  const pane = (await page.locator('section[data-pane-kind="thread"]').boundingBox())!;
  expect(box.x + box.width).toBeGreaterThan(pane.x);

  // Leaving: open through the grace, closed after it.
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS - 1);
  await expect(peek).toBeVisible();
  await page.clock.runFor(1);
  await expect(peek).toHaveCount(0);
  expect(await paneRects(page)).toBe(rects);
  await page.clock.resume();
});

test('a project tile lays its project beside the rail on hover or click and closes when left or dismissed', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      { name: 'peek', repo: {}, threads: [thread('Peek one'), thread('Peek two')] },
      { name: 'other-repo', repo: {}, threads: [thread('Other one')] },
    ],
  });
  await page.setViewportSize({ width: 1600, height: 900 });
  await page.clock.install();
  await harness.open(page);
  const [mine, other] = seed.projects;
  await page.locator(`[data-sidebar-thread-id="${mine.threadIds[0]}"]`).click();
  // Folded in the sidebar, and still folded there after its peek.
  const row = page.locator(`[data-testid="project-item"][data-project-id="${other.projectId}"]`);
  await row.getByRole('button', { name: 'Collapse Project', exact: true }).click();
  await page.getByTestId('sidebar-collapse-toggle').click();
  const rail = page.getByTestId('sidebar-rail');
  const tile = (id: string) => rail.locator(`[data-testid="sidebar-rail-project"][data-project-id="${id}"]`);
  await expect(tile(mine.projectId)).toHaveAttribute('aria-current', 'true');
  await expect(tile(other.projectId)).toHaveText('OR');
  const rects = await paneRects(page);

  await holdPageClock(page);
  await tile(other.projectId).hover();
  await page.clock.runFor(PEEK_OPEN_DWELL_MS);
  const peek = page.getByTestId('sidebar-peek');
  await expect(peek.locator(`[data-sidebar-thread-id="${other.threadIds[0]}"]`)).toBeVisible();
  await expect(peek.getByTestId('project-item')).toHaveCount(1);
  await expect(searchField(peek)).toHaveCount(0);
  // Detached 8px off the rail, with New Thread visible without hovering the header.
  await expect(peek).toHaveCSS('transform', 'none');
  const railBox = (await rail.boundingBox())!;
  const peekBox = (await peek.boundingBox())!;
  expect(Math.round(peekBox.x - (railBox.x + railBox.width))).toBe(8);
  await expect(peek.getByTestId('project-item-new-thread')).toHaveCSS('opacity', '1');
  // Crossing the 8px gap into the card keeps it open.
  await page.mouse.move(railBox.x + railBox.width + 4, peekBox.y + 16);
  await page.clock.runFor(40);
  await page.mouse.move(peekBox.x + 20, peekBox.y + 16);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS * 2);
  await expect(peek).toBeVisible();
  expect(await paneRects(page)).toBe(rects);

  // Moving to another tile switches after the shorter dwell; moving into the card keeps it open.
  await tile(mine.projectId).hover();
  await page.clock.runFor(PEEK_SWITCH_DWELL_MS);
  await expect(peek.locator(`[data-sidebar-thread-id="${mine.threadIds[1]}"]`)).toBeVisible();
  await expect(peek.getByTestId('project-item')).toHaveCount(1);

  // Its own menu and rename input hold it open even after the pointer leaves for the panes.
  await peek.locator(`[data-sidebar-thread-id="${mine.threadIds[1]}"]`).click({ button: 'right' });
  await page.getByRole('menuitem', { name: 'Rename Thread' }).click();
  await page.clock.runFor(20);
  await expect(peek.getByRole('textbox', { name: 'Rename Thread' })).toBeFocused();
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS * 4);
  await expect(peek).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(peek).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);
  await expect(tile(mine.projectId)).toBeFocused();

  // Clicking a hover-opened tile promotes and pins it (staying open after the
  // pointer moves away); clicking again closes it.
  await tile(mine.projectId).hover();
  await page.clock.runFor(PEEK_OPEN_DWELL_MS);
  await expect(peek).toBeVisible();
  await tile(mine.projectId).click();
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS * 2);
  await expect(peek).toBeVisible();
  await tile(mine.projectId).click();
  await expect(peek).toHaveCount(0);

  // An outside press closes a pinned card immediately.
  await moveToPanes(page);
  await tile(other.projectId).click();
  await expect(peek).toBeVisible();
  await page.getByLabel('Message Input').click();
  await expect(peek).toHaveCount(0);

  // Opening a thread from it closes it too, and the fold was never touched.
  await page.clock.resume();
  await tile(other.projectId).click();
  await peek.locator(`[data-sidebar-thread-id="${other.threadIds[0]}"]`).click();
  await expect(peek).toHaveCount(0);
  await expect(page.locator('section[data-pane-kind="thread"]').getByText('About Other one', { exact: true })).toBeVisible();
  await expect(tile(other.projectId)).toHaveAttribute('aria-current', 'true');
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(row.getByRole('button', { name: 'Expand Project', exact: true })).toHaveCount(1);
});

test('New Group from a tile names it in the project\'s peek', async ({ harness, page }) => {
  await setUp(harness, page);
  await page.clock.resume();
  await page.getByTestId('sidebar-rail-project').click({ button: 'right' });
  await page.getByRole('menuitem', { name: 'New Group…' }).click();
  const field = page.getByTestId('sidebar-peek').getByRole('textbox', { name: 'Rename Group' });
  await expect(field).toBeFocused();
  await field.fill('From the rail');
  await field.press('Enter');
  await expect(page.getByTestId('sidebar-peek').getByTestId('thread-group-row')).toContainText('From the rail');
});

test('the peek stays up for its menu and its focused search, and Escape closes it', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await openHeldByPointer(page);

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
  await openFullPeek(page);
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
  await openHeldByPointer(page);
  await peek.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[1]}"]`).click();
  await expect(peek).toHaveCount(0);
  await expect(page.locator('section[data-pane-kind="thread"]').getByText('About Peek two', { exact: true })).toBeVisible();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
});

test('a row dragged out of the peek hides it over the panes and the drop closes it', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await openHeldByPointer(page);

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
  await expect(searchField(peek)).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);
  await page.clock.resume();
  await page.reload();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  await expect(page.getByTestId('sidebar')).toHaveCount(0);
});

test('a clicked button inside does not hold the peek; a focused search field does', async ({ harness, page }) => {
  await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await holdPageClock(page);
  await openHeldByPointer(page);

  const chevron = peek.getByRole('button', { name: 'Collapse Project', exact: true });
  await chevron.click();
  await expect(peek.getByRole('button', { name: 'Expand Project', exact: true })).toBeFocused();
  await moveToPanes(page);
  await page.clock.runFor(PEEK_LEAVE_GRACE_MS);
  await expect(peek).toHaveCount(0);

  await openFullPeek(page);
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
  await expect(searchField(peek)).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);
  await expect(composer).toBeFocused();
  await page.keyboard.type('still typing');
  await expect(composer).toHaveValue('still typing');

  // Hovering a rail tile through its dwell before Mod+/ must still return focus to the composer on Escape.
  await holdPageClock(page);
  await page.getByTestId('sidebar-rail-project').hover();
  await page.clock.runFor(PEEK_OPEN_DWELL_MS);
  await expect(peek).toBeVisible();
  await expect(composer).toBeFocused();
  await page.keyboard.press('ControlOrMeta+/');
  await expect(searchField(peek)).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);
  await expect(composer).toBeFocused();
  await page.clock.resume();
});

test('switching apps keeps a dialog the peek opened, and its close lets the peek go', async ({ harness, page }) => {
  await setUp(harness, page);
  const peek = page.getByTestId('sidebar-peek');
  await openHeldByPointer(page);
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
  await openHeldByPointer(page);
  await page.evaluate(() => window.dispatchEvent(new Event('blur')));
  await expect(peek).toHaveCount(0);
});

test('a row dropped on a group inside the peek leaves it free to close', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const [, twoId] = seed.projects[0].threadIds;
  const group = await harness.rpc<{ id: string }>('CreateThreadGroup', seed.projects[0].projectId, 'Peek group');
  const peek = page.getByTestId('sidebar-peek');
  await openHeldByPointer(page);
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
  await openHeldByPointer(page);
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
  await openHeldByPointer(page);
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
  await openFullPeek(page);
  const search = searchField(peek);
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
  await openHeldByPointer(page);
  await peek.getByRole('button', { name: 'Add Project', exact: true }).click();
  await expect(dialog).toBeVisible();
  await page.setViewportSize({ width: 1600, height: 900 });
  await expect(sidebar).toBeVisible();
  await expect(dialog).toBeVisible();
  await dialog.getByRole('button', { name: 'Cancel', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect(sidebar).toBeVisible();
});

test('an icon draft opened in a project\'s peek survives the window widening and saves', async ({ harness, page }) => {
  await setUp(harness, page);
  await page.clock.resume();
  const sidebar = page.getByTestId('sidebar');
  await page.getByTestId('sidebar-collapse-toggle').click();
  // Folded in the sidebar the window widens to.
  await sidebar.getByRole('button', { name: 'Collapse Project', exact: true }).click();
  await page.setViewportSize({ width: 700, height: 900 });
  await page.getByTestId('sidebar-rail-project').click();
  const peek = page.getByTestId('sidebar-peek');
  await peek.getByTestId('project-item-label').click({ button: 'right' });
  await page.getByRole('menuitem', { name: 'Project Icon…' }).click();
  const dialog = page.getByRole('dialog', { name: 'Project Icon' });
  await dialog.getByRole('button', { name: 'Rocket' }).click();
  await page.setViewportSize({ width: 1600, height: 900 });
  await expect.poll(() => page.evaluate(() => window.innerWidth)).toBe(1600);
  await expect(dialog.getByRole('button', { name: 'Rocket' })).toHaveAttribute('aria-pressed', 'true');
  await dialog.getByRole('button', { name: 'Save' }).click();
  await expect(dialog).toHaveCount(0);
  await expect(sidebar).toBeVisible();
  await expect(peek).toHaveCount(0);
  await expect(sidebar.getByRole('button', { name: 'Expand Project', exact: true })).toHaveCount(1);
  await expect(sidebar.getByTestId('project-item').getByTestId('project-monogram')).toHaveCount(0);
});

for (const [name, dock] of [
  ['the window widening', (page: Page) => page.setViewportSize({ width: 1600, height: 900 })],
  ['Mod+B', (page: Page) => page.keyboard.press('ControlOrMeta+b')],
  ['nothing else', async () => {}],
] as const) {
  test(`chords under a dialog in a project\'s peek open no unseen thread, and search waits for it: ${name}`, async ({ harness, page }) => {
    const seed = await setUp(harness, page);
    await page.clock.resume();
    const [, twoId] = seed.projects[0].threadIds;
    const sidebar = page.getByTestId('sidebar');
    const peek = page.getByTestId('sidebar-peek');
    const shown = (text: string) => page.locator('section[data-pane-kind="thread"]').getByText(text, { exact: true });
    // The cursor on the thread the pane does not show, then the rail.
    // Dock explicitly first: Mod+J in rail mode now steps inside a peek instead of docking.
    await page.getByTestId('sidebar-collapse-toggle').click();
    await expect(sidebar).toBeVisible();
    await page.keyboard.press('ControlOrMeta+j');
    const cursor = page.locator('[data-cursor-target="true"] [data-sidebar-thread-id]');
    await expect(cursor).toHaveCount(1);
    if (await cursor.getAttribute('data-sidebar-thread-id') !== twoId) await page.keyboard.press('ControlOrMeta+j');
    await expect(cursor).toHaveAttribute('data-sidebar-thread-id', twoId);
    if (name === 'the window widening') await page.setViewportSize({ width: 700, height: 900 });
    else await page.keyboard.press('ControlOrMeta+b');
    await page.getByTestId('sidebar-rail-project').click();
    await peek.getByTestId('project-item-label').click({ button: 'right' });
    await page.getByRole('menuitem', { name: 'Project Icon…' }).click();
    const dialog = page.getByRole('dialog', { name: 'Project Icon' });
    const rocket = dialog.getByRole('button', { name: 'Rocket' });
    await rocket.click();
    await dock(page);
    // What the dialog opened from is still what shows, with no cursor in it.
    await expect.poll(() => page.evaluate(() => window.innerWidth)).toBe(1600);
    await expect(peek).toBeVisible();
    await expect(cursor).toHaveCount(0);
    await page.keyboard.press('ControlOrMeta+Enter');
    await page.keyboard.press('ControlOrMeta+Shift+Enter');
    await page.keyboard.press('ControlOrMeta+/');
    await expect(rocket).toHaveAttribute('aria-pressed', 'true');
    await expect(rocket).toBeFocused();
    await page.keyboard.press('Escape');
    await expect(dialog).toHaveCount(0);
    // The search asked for under the dialog has its field and the focus.
    const body = name === 'nothing else' ? peek : sidebar;
    await expect(searchField(body)).toBeFocused();
    await expect(shown('About Peek one')).toBeVisible();
    await expect(page.locator('section[data-pane-kind="thread"]')).toHaveCount(1);
    // The cursor is back with its list, and opens the thread now in sight.
    await expect(cursor).toHaveAttribute('data-sidebar-thread-id', twoId);
    await page.keyboard.press('ControlOrMeta+Enter');
    await expect(shown('About Peek two')).toBeVisible();
  });
}

test.describe('on a touch screen wider than a phone', () => {
  test.use({ hasTouch: true });

  test('a tap on a row beside the empty search field opens it', async ({ harness, page }) => {
    const seed = await setUp(harness, page);
    await page.clock.resume();
    await page.getByTestId('sidebar-collapse-toggle').click();
    const sidebar = page.getByTestId('sidebar');
    await sidebar.getByTestId('sidebar-search-button').click();
    await expect(searchField(sidebar)).toBeFocused();
    await sidebar.locator(`[data-sidebar-thread-id="${seed.projects[0].threadIds[1]}"]`).tap();
    await expect(page.locator('section[data-pane-kind="thread"]').getByText('About Peek two', { exact: true })).toBeVisible();
    await expect(searchField(sidebar)).toHaveCount(0);
  });
});

test('a row dragged out and back over a pinned row reaches what is under it, not the hidden pin', async ({ harness, page }) => {
  const seed = await setUp(harness, page);
  const [oneId, twoId] = seed.projects[0].threadIds;
  const peek = page.getByTestId('sidebar-peek');
  await openHeldByPointer(page);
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
  // Back over where the pin is, under the hidden peek: the rail is there.
  const at = [pinBox.x + pinBox.width / 2, pinBox.y + pinBox.height / 2] as const;
  await page.mouse.move(at[0], at[1], { steps: 8 });
  expect(await page.evaluate(([x, y]) => document.elementFromPoint(x, y)?.closest('aside')?.getAttribute('data-testid'), at))
    .toBe('sidebar-rail');
  // And off it, onto a pane the hidden peek still covers.
  await page.mouse.move(from.x + from.width / 2, at[1], { steps: 4 });
  await page.mouse.up();
  await expect(peek).toHaveCount(0);
  await expect(page.locator('section[data-pane-kind="thread"]').getByText('About Peek two', { exact: true })).toBeVisible();
});

test('rail keyboard navigation steps tiles with Alt+J/K, steps rows in peeks with Mod+J/K and arrows, and cycles attention with Alt+A', async ({ harness, page }) => {
  await page.setViewportSize({ width: 1600, height: 900 });
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'Alpha',
        repo: {},
        threads: [thread('Alpha one'), thread('Alpha two')],
      },
      {
        name: 'Beta',
        repo: {},
        threads: [thread('Beta one')],
      },
    ],
  });
  const [alphaOne, alphaTwo] = seed.projects[0].threadIds;
  const [betaOne] = seed.projects[1].threadIds;
  await harness.open(page);
  // Seeded second, so Alpha two sorts above Alpha one (newest first).
  await page.locator(`[data-sidebar-thread-id="${alphaTwo}"]`).click();
  const shown = (text: string) => page.locator('section[data-pane-kind="thread"]').getByText(text, { exact: true });
  await expect(shown('About Alpha two')).toBeVisible();
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();

  const peek = page.getByTestId('sidebar-peek');
  const composer = page.getByLabel('Message Input');
  await composer.click();
  await expect(composer).toBeFocused();

  // Alt+J from composer opens active tile (Alpha), another Alt+J moves to Beta,
  // and Escape returns focus to the composer.
  await page.keyboard.press('Alt+j');
  await expect(peek).toBeVisible();
  await expect(peek.locator(`[data-sidebar-thread-id="${alphaTwo}"]`)).toBeVisible();
  await page.keyboard.press('Alt+j');
  await expect(peek.locator(`[data-sidebar-thread-id="${betaOne}"]`)).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);
  await expect(composer).toBeFocused();

  // Direct Alt+1 / Alt+2 jump straight to the numbered rail projects in shown
  // order (Beta is newest → 1, Alpha → 2), preserve composer returnFocus across
  // hops, and toggle closed on repeat press.
  await page.keyboard.press('Alt+1');
  await expect(peek).toBeVisible();
  await expect(peek.locator(`[data-sidebar-thread-id="${betaOne}"]`)).toBeVisible();
  await page.keyboard.press('Alt+2');
  await expect(peek.locator(`[data-sidebar-thread-id="${alphaTwo}"]`)).toBeVisible();
  await page.keyboard.press('Alt+2');
  await expect(peek).toHaveCount(0);
  await expect(composer).toBeFocused();

  // Deliberately holding Alt reveals 1..2 jump hints on the rail tiles and
  // releasing Alt clears them.
  const railHints = page.getByTestId('sidebar-rail').getByTestId('sidebar-rail-jump-hint');
  await page.keyboard.down('Alt');
  await expect(railHints).toHaveText(['1', '2']);
  await page.keyboard.up('Alt');
  await expect(railHints).toHaveCount(0);

  // Mod+J from the rail steps inside a scoped peek without docking, crosses
  // to Beta at Alpha's bottom edge, and Enter opens Beta one.
  await page.keyboard.press('ControlOrMeta+j');
  await expect(peek).toBeVisible();
  await expect(page.getByTestId('sidebar')).toHaveCount(0);
  const cursor = peek.locator('[data-cursor-target="true"] [data-sidebar-thread-id]');
  await expect(cursor).toHaveAttribute('data-sidebar-thread-id', alphaTwo);
  await page.keyboard.press('ArrowDown');
  await expect(cursor).toHaveAttribute('data-sidebar-thread-id', alphaOne);
  await page.keyboard.press('ArrowDown');
  await expect(cursor).toHaveAttribute('data-sidebar-thread-id', betaOne);
  await page.keyboard.press('Enter');
  await expect(peek).toHaveCount(0);
  await expect(shown('About Beta one')).toBeVisible();
  // Sidebar stayed collapsed to the rail throughout.
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  await expect(page.getByTestId('sidebar')).toHaveCount(0);

  // Alt+A with nothing waiting or unread shows the quiet info toast.
  await page.keyboard.press('Alt+a');
  await expect(page.getByText('Nothing else needs you')).toBeVisible();

  // Complete a background turn on Alpha one so it becomes unread.
  const done = harness.waitForEvent('provider:turn_completed', (e) => (e as { threadId?: string })?.threadId === alphaOne);
  await harness.send(alphaOne, 'ping for unread');
  await done;
  const alphaTile = page.getByTestId('sidebar-rail').locator(`[data-project-id="${seed.projects[0].projectId}"]`);
  await expect(alphaTile.getByTestId('sidebar-rail-status-dot')).toBeVisible();

  // While a real Project Icon modal opened from a rail tile is up, Alt+J,
  // Mod+J, and Alt+A must not open a peek, steal focus, or switch panes.
  await alphaTile.click({ button: 'right' });
  await page.getByRole('menuitem', { name: 'Project Icon…' }).click();
  const dialog = page.getByRole('dialog', { name: 'Project Icon' });
  const rocket = dialog.getByRole('button', { name: 'Rocket' });
  await rocket.click();
  await expect(rocket).toBeFocused();
  await page.keyboard.press('Alt+j');
  await page.keyboard.press('ControlOrMeta+j');
  await page.keyboard.press('Alt+a');
  await expect(peek).toHaveCount(0);
  await expect(rocket).toBeFocused();
  await expect(shown('About Beta one')).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(dialog).toHaveCount(0);

  // Mid-IME composition Alt/Option+J and Alt/Option+A events (isComposing or
  // keyCode 229, both literal letters and macOS Option glyphs) must not open a
  // peek or switch threads.
  await composer.click();
  await expect(composer).toBeFocused();
  await page.evaluate(() => {
    const el = document.activeElement!;
    for (const [key, code] of [['j', 'KeyJ'], ['a', 'KeyA'], ['Process', 'KeyJ'], ['Process', 'KeyA']] as const) {
      el.dispatchEvent(new KeyboardEvent('keydown', { key, code, altKey: true, isComposing: true, bubbles: true, cancelable: true }));
    }
    for (const [key, code] of [['j', 'KeyJ'], ['a', 'KeyA'], ['∆', 'KeyJ'], ['å', 'KeyA']] as const) {
      const ev = new KeyboardEvent('keydown', { key, code, altKey: true, bubbles: true, cancelable: true });
      Object.defineProperty(ev, 'keyCode', { value: 229 });
      el.dispatchEvent(ev);
    }
  });
  await expect(peek).toHaveCount(0);
  await expect(shown('About Beta one')).toBeVisible();
  await expect(composer).toBeFocused();

  // Command Palette: direct chords stay blocked while the palette is open,
  // while picking "Sidebar: Next Rail Tile" or "Sidebar: Move Cursor Down"
  // succeeds during the Modal's closing outro.
  await page.keyboard.press('ControlOrMeta+Shift+K');
  const paletteInput = page.getByTestId('command-palette-input');
  await expect(paletteInput).toBeVisible();
  await paletteInput.fill('Next Rail Tile');
  await paletteInput.press('Alt+j');
  await paletteInput.press('ControlOrMeta+j');
  await expect(peek).toHaveCount(0);
  await expect(paletteInput).toBeVisible();
  await page.getByRole('option', { name: /Sidebar: Next Rail Tile/ }).click();
  await expect(paletteInput).toHaveCount(0);
  await expect(peek).toBeVisible();
  await expect(peek).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);

  await page.keyboard.press('ControlOrMeta+Shift+K');
  await expect(paletteInput).toBeVisible();
  await paletteInput.fill('Move Cursor Down');
  await page.getByRole('option', { name: /Sidebar: Move Cursor Down/ }).click();
  await expect(paletteInput).toHaveCount(0);
  await expect(peek).toBeVisible();
  await expect(cursor).toHaveAttribute('data-sidebar-thread-id', betaOne);
  await page.keyboard.press('Escape');
  await expect(peek).toHaveCount(0);

  // Ordinary Alt+A now jumps straight to unread Alpha one while leaving the rail collapsed.
  await page.keyboard.press('Alt+a');
  await expect(shown('About Alpha one')).toBeVisible();
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
});
