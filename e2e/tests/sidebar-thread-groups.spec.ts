// Sidebar thread groups across the real SQLite -> App RPC -> transport ->
// Svelte path. The first case proves the two drag gestures the spec names
// (onto a group row = move in, onto the list outside any group = ungroup),
// the collapsed member count, and that a member pins inside its group and
// loses the pin on leaving it. A drag that starts on a row's worktree
// sublabel moves the thread instead of selecting the label's text. The
// menu case proves the menu path: New Group…
// from a thread row opens inline rename, the rename persists, a member pins
// from its menu while the group offers no pin, the group section sits above
// the pin blocks behind a divider, and deleting the group returns its
// members to the list unpinned.
// Spec: docs/specs/sidebar-thread-groups.md.
// A group longer than the preview shows its first members and reveals the
// rest like a project list, and the reveal persists through reload.
// Collapse keeps only the focused member visible across pane switches,
// backend updates and reload. Hold-Mod + G group jumping numbers the current
// group's threads or visible groups, hops between groups while Mod stays held,
// shows the transient overlay for collapsed groups and a collapsed sidebar,
// works from a focused composer without inserting text, dismisses on Esc or
// Mod release, and leaves plain Mod+1..9 on top-level front-burner pins. With either catalog's answer held, a
// project's threads and groups are not listed until both have answered,
// then appear in their final arrangement and do not move, at open and
// after reload. A listed project's refresh whose group answer comes past
// the read deadline keeps its rows still until that answer lands, then
// changes arrangement once. A refresh whose thread read fails, and whose
// retry's fails again, keeps its rows as they were beside the failure, the
// new group's answer never shown alone, until a complete pair changes the
// arrangement once. The project headers are held by the same gate: with the
// project reply or the thread reply held, a project has no header and no
// rows, and header and rows appear together in one arrangement.
import type { Page } from '@playwright/test';
import { COMPUTER_READ_DEADLINE_MS } from '../../frontend/src/lib/pageTiming.ts';
import { test, expect, type SeedResult } from './fixtures.js';
import { attachWorktree, seedWorktreeProject } from './worktree-removal-helpers.js';

interface ThreadRow {
  id: string;
  title: string;
  groupId?: string;
  pinnedAt?: number;
  isDraft?: boolean;
}

interface ThreadGroup {
  id: string;
  name: string;
}

function seedProject(name: string, titles: string[]) {
  return {
    projects: [
      {
        name,
        repo: {},
        threads: titles.map((title) => ({
          title,
          turns: [{ userText: title, items: [{ kind: 'assistant_text', summary: 'done' }] }],
        })),
      },
    ],
  };
}

test('drag onto a group moves in, drag onto the list outside it moves out', async ({
  harness,
  page,
}) => {
  const seed = await harness.rpc<SeedResult>(
    'HarnessSeed',
    seedProject('groups-drag-app', ['Alpha', 'Beta', 'Gamma']),
  );
  const { projectId, threadIds } = seed.projects[0];
  const [alphaId, betaId] = threadIds;
  const group = await harness.rpc<ThreadGroup>('CreateThreadGroup', projectId, 'Port work');
  await harness.rpc('PinThread', alphaId);
  await harness.rpc('SetThreadGroup', [alphaId], group.id);

  await harness.open(page);
  const groupRow = page.getByTestId('thread-group-row');
  await expect(groupRow).toHaveCount(1);
  // Groups are not pinnable, and grouping stripped Alpha's pin: a thread
  // starts unpinned in its group and pins there on its own.
  await expect(groupRow.getByTestId('thread-row-pin')).toHaveCount(0);
  const alphaRow = page.getByTestId('thread-row').filter({ hasText: 'Alpha' });
  const alphaPin = alphaRow.getByTestId('thread-row-pin');
  await expect(alphaPin).toHaveAttribute('aria-label', 'Pin Thread');
  await alphaRow.hover();
  await alphaPin.click();
  await expect(alphaPin).toHaveAttribute('data-pin-group', 'front');
  await alphaPin.click({ button: 'right' });
  await expect(alphaPin).toHaveAttribute('data-pin-group', 'back');
  await expect.poll(async () => {
    const rows = await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
    const alpha = rows.find((row) => row.id === alphaId);
    return [alpha?.groupId, alpha?.pinnedAt != null];
  }).toEqual([group.id, true]);

  // Drag Beta onto the group row.
  const betaRow = page.getByTestId('thread-row').filter({ hasText: 'Beta' });
  await betaRow.dragTo(groupRow);
  await expect.poll(async () => {
    const rows = await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
    return rows.find((row) => row.id === betaId)?.groupId;
  }).toBe(group.id);

  // Collapse: the count is the member total, and members leave the DOM.
  await groupRow.getByTestId('thread-group-row-expand').click();
  await expect(groupRow.getByTestId('thread-group-row-count')).toHaveText('2');
  await expect(page.getByTestId('thread-row')).toHaveCount(1);
  await groupRow.getByTestId('thread-group-row-expand').click();
  await expect(page.getByTestId('thread-row')).toHaveCount(3);

  // Drag Alpha out: onto a top-level row that is not in any group.
  const gammaRow = page.getByTestId('thread-row').filter({ hasText: 'Gamma' });
  await alphaRow.dragTo(gammaRow);
  await expect.poll(async () => {
    const rows = await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
    return rows.find((row) => row.id === alphaId)?.groupId ?? null;
  }).toBeNull();
  // Leaving a group clears the pin it held there.
  await expect(alphaPin).toHaveAttribute('aria-label', 'Pin Thread');
  await expect.poll(async () => {
    const rows = await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
    return rows.find((row) => row.id === alphaId)?.pinnedAt ?? null;
  }).toBeNull();
});

test('a drag started on the worktree sublabel moves the thread', async ({ harness, page }) => {
  const project = await seedWorktreeProject(harness, 'groups-sublabel-drag', ['Base row', 'Worktree row'], ['sublabel-drag']);
  const [, worktreeId] = project.threadIds;
  await attachWorktree(harness, worktreeId, 'sublabel-drag');
  const group = await harness.rpc<ThreadGroup>('CreateThreadGroup', project.projectId, 'Sublabel drop');

  await harness.open(page);
  const groupRow = page.getByTestId('thread-group-row');
  const label = page.getByTestId('thread-row-worktree-name');
  await expect(label).toHaveText('sublabel-drag');
  await label.dragTo(groupRow);

  await expect.poll(async () => {
    const rows = await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
    return rows.find((row) => row.id === worktreeId)?.groupId;
  }).toBe(group.id);
  expect(await page.evaluate(() => window.getSelection()?.toString() ?? '')).toBe('');
});

test('New Group… from a thread row renames inline, pins a member, and deletes back to the list', async ({
  harness,
  page,
}) => {
  const seed = await harness.rpc<SeedResult>(
    'HarnessSeed',
    seedProject('groups-menu-app', ['One', 'Two']),
  );
  const [oneId] = seed.projects[0].threadIds;

  await harness.open(page);
  const oneRow = page.getByTestId('thread-row').filter({ hasText: 'One' });
  await oneRow.click({ button: 'right' });
  await page.getByRole('menuitem', { name: 'Move to Group' }).hover();
  await page.getByRole('menuitem', { name: 'New Group…' }).click();

  const groupRow = page.getByTestId('thread-group-row');
  await expect(groupRow).toHaveCount(1);
  const renameInput = groupRow.getByLabel('Rename Group');
  await expect(renameInput).toBeFocused();
  await renameInput.fill('Release prep');
  await renameInput.press('Enter');
  await expect(groupRow.getByTestId('thread-group-row-name')).toHaveText('Release prep');
  await expect.poll(async () => {
    const groups = await harness.rpc<ThreadGroup[]>('ListThreadGroups');
    return groups.map((g) => g.name);
  }).toEqual(['Release prep']);
  await expect.poll(async () => {
    const rows = await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
    return Boolean(rows.find((row) => row.id === oneId)?.groupId);
  }).toBe(true);

  // A grouped row keeps its own pin items; the group has none.
  await oneRow.click({ button: 'right' });
  await expect(page.getByRole('menuitem', { name: 'Remove from Group' })).toHaveCount(1);
  await page.getByRole('menuitem', { name: 'Pin Thread' }).click();
  await expect(oneRow.getByTestId('thread-row-pin')).toHaveAttribute('data-pin-group', 'front');
  await groupRow.click({ button: 'right' });
  await expect(page.getByRole('menuitem', { name: 'Pin Group' })).toHaveCount(0);
  await page.keyboard.press('Escape');

  // The group section sits above a pinned top-level thread, a divider
  // between them, and a front-burner member is not a numbered jump target.
  const twoRow = page.getByTestId('thread-row').filter({ hasText: 'Two' });
  await twoRow.hover();
  await twoRow.getByTestId('thread-row-pin').click();
  await expect(twoRow.getByTestId('thread-row-pin')).toHaveAttribute('data-pin-group', 'front');
  const list = page.getByTestId('project-thread-list');
  await expect.poll(async () => list.locator('[data-sidebar-group-id], [data-sidebar-thread-id]').evaluateAll(
    (rows) => rows.map((row) => row.textContent?.includes('Release prep') ? 'group' : row.textContent?.includes('Two') ? 'two' : 'one'),
  )).toEqual(['group', 'one', 'two']);
  await expect(list.getByTestId('thread-section-divider')).toHaveCount(1);
  await expect(oneRow).not.toHaveAttribute('data-sidebar-jump-target');
  await expect(twoRow).toHaveAttribute('data-sidebar-jump-target', '');

  // Delete returns the member to the top level and keeps the thread.
  await groupRow.click({ button: 'right' });
  await page.getByRole('menuitem', { name: 'Delete Group' }).click();
  const confirm = page.getByRole('dialog');
  if (await confirm.count()) {
    await confirm.getByRole('button', { name: 'Delete' }).click();
  }
  await expect(page.getByTestId('thread-group-row')).toHaveCount(0);
  await expect(page.getByTestId('thread-row')).toHaveCount(2);
  await expect.poll(async () => {
    const rows = await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
    return rows.find((row) => row.id === oneId)?.groupId ?? null;
  }).toBeNull();
  // The member's in-group pin left with the group; Two keeps its own.
  await expect.poll(async () => {
    const rows = await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
    return rows.find((row) => row.id === oneId)?.pinnedAt ?? null;
  }).toBeNull();
  await expect(oneRow.getByTestId('thread-row-pin')).toHaveAttribute('aria-label', 'Pin Thread');
  await expect(twoRow.getByTestId('thread-row-pin')).toHaveAttribute('data-pin-group', 'front');
});

test('a collapsed group keeps only its focused member through focus changes and reload', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', seedProject('group-collapse', ['Alpha', 'Beta', 'Outside']));
  const { projectId, threadIds } = seed.projects[0];
  const group = await harness.rpc<ThreadGroup>('CreateThreadGroup', projectId, 'Focused work');
  await harness.rpc('SetThreadGroup', threadIds.slice(0, 2), group.id);
  await harness.open(page);
  const groupRow = page.getByTestId('thread-group-row');
  const alpha = page.locator(`[data-sidebar-thread-id="${threadIds[0]}"]`);
  const beta = page.locator(`[data-sidebar-thread-id="${threadIds[1]}"]`);
  const members = page.locator('[data-group-member] [data-sidebar-thread-id]');
  await alpha.click();
  await beta.click({ modifiers: ['ControlOrMeta'] });
  const panes = page.locator('section[data-pane-kind="thread"]');
  await expect(panes).toHaveCount(2);
  const alphaPane = panes.filter({ has: page.getByTestId('user-message-summary').filter({ hasText: 'Alpha' }) });
  const betaPane = panes.filter({ has: page.getByTestId('user-message-summary').filter({ hasText: 'Beta' }) });

  await groupRow.getByTestId('thread-group-row-expand').click();
  await expect(groupRow).toHaveAttribute('data-expanded', 'false');
  await expect(groupRow.getByTestId('thread-group-row-count')).toHaveText('2');
  await expect(members).toHaveCount(1);
  await expect(beta).toBeVisible();
  await expect(alpha).toHaveCount(0);

  await alphaPane.getByLabel('Message Input').click();
  await expect(alpha).toBeVisible();
  await expect(beta).toHaveCount(0);
  await expect(groupRow).toHaveAttribute('data-expanded', 'false');
  await betaPane.getByLabel('Message Input').click();
  await expect(beta).toBeVisible();
  await expect(alpha).toHaveCount(0);

  await harness.rpc('RenameThreadGroup', group.id, 'Renamed work');
  await expect(groupRow.getByTestId('thread-group-row-name')).toHaveText('Renamed work');
  await expect(groupRow).toHaveAttribute('data-expanded', 'false');
  await expect(members).toHaveCount(1);
  await page.reload();
  await expect(groupRow).toHaveAttribute('data-expanded', 'false');
  await expect(beta).toBeVisible();
  await expect(alpha).toHaveCount(0);

  for (let repeat = 0; repeat < 2; repeat++) {
    await groupRow.getByTestId('thread-group-row-expand').click();
    await expect(members).toHaveCount(2);
    await groupRow.getByTestId('thread-group-row-expand').click();
    await expect(groupRow).toHaveAttribute('data-expanded', 'false');
    await expect(members).toHaveCount(1);
    await expect(beta).toBeVisible();
  }

  await page.locator(`[data-sidebar-thread-id="${threadIds[2]}"]`).click();
  await expect(members).toHaveCount(0);
  await expect(groupRow).toHaveAttribute('data-expanded', 'false');
});

test('a large group shows its first members, reveals the rest, and keeps the reveal through reload', async ({ harness, page }) => {
  const titles = Array.from({ length: 11 }, (_, i) => `Member ${i}`);
  const seed = await harness.rpc<SeedResult>('HarnessSeed', seedProject('group-cut', [...titles, 'Outside']));
  const { projectId, threadIds } = seed.projects[0];
  const group = await harness.rpc<ThreadGroup>('CreateThreadGroup', projectId, 'Big group');
  await harness.rpc('SetThreadGroup', threadIds.slice(0, 11), group.id);
  await harness.open(page);
  const members = page.locator('[data-group-member] [data-sidebar-thread-id]');
  const showMore = page.getByTestId('thread-group-show-more');
  const showLess = page.getByTestId('thread-group-show-less');

  await expect(members).toHaveCount(8);
  await expect(showMore).toHaveText('Show 3 More');
  await expect(showLess).toHaveCount(0);
  // The group takes one project slot: the outside thread is not cut.
  await expect(page.locator(`[data-sidebar-thread-id="${threadIds[11]}"]`)).toBeVisible();
  await expect(page.getByTestId('project-thread-list-show-more')).toHaveCount(0);

  await showMore.click();
  await expect(members).toHaveCount(11);
  await expect(showMore).toHaveCount(0);
  await expect(showLess).toBeVisible();

  await page.reload();
  await expect(members).toHaveCount(11);
  await showLess.click();
  await expect(members).toHaveCount(8);
  await expect(showMore).toHaveText('Show 3 More');
});

const LIST_THREADS = 1090132042;
const SYNC_THREADS_CATALOG = 3307904322;
const LIST_THREAD_GROUPS = 2176447381;
const LIST_PROJECTS = 2721360259;
const isThreadsCatalogRead = (method?: number) => method === LIST_THREADS || method === SYNC_THREADS_CATALOG;

interface SidebarFrame { order: string; tops: number[] }

// Every animation frame, the sidebar's rows in order with where each one is
// drawn, and the RPC replies the page's socket has received. With
// `withProjects`, the project headers join the recorded rows, for a case
// about when a header itself appears.
function recordSidebar(withProjects?: boolean): void {
  const state = { frames: [] as SidebarFrame[], replies: [] as string[] };
  (window as unknown as { __sidebar: typeof state }).__sidebar = state;
  const Native = window.WebSocket;
  window.WebSocket = class extends Native {
    constructor(...args: ConstructorParameters<typeof WebSocket>) {
      super(...args);
      this.addEventListener('message', (event) => {
        if (typeof event.data !== 'string') return;
        const frame = JSON.parse(event.data) as { type?: string; id?: string };
        if (frame.type === 'rpc' && frame.id) state.replies.push(frame.id);
      });
    }
  };
  const rows = '[data-sidebar-group-id], [data-sidebar-thread-id], [data-testid="thread-group-show-more"], [data-testid="thread-group-show-less"]'
    + (withProjects ? ', [data-project-id]' : '');
  const sample = () => {
    const els = Array.from(document.querySelectorAll(rows));
    state.frames.push({
      order: els.map((el) => el.getAttribute('data-sidebar-group-id') ?? el.getAttribute('data-sidebar-thread-id')
        ?? el.getAttribute('data-project-id') ?? el.getAttribute('data-testid')).join(' '),
      tops: els.map((el) => el.getBoundingClientRect().top),
    });
    requestAnimationFrame(sample);
  };
  requestAnimationFrame(sample);
}

async function sidebarRecord(page: Page): Promise<{ frames: SidebarFrame[]; replies: string[] }> {
  return await page.evaluate(() => {
    const { frames, replies } = (window as unknown as { __sidebar: { frames: SidebarFrame[]; replies: string[] } }).__sidebar;
    return { frames: [...frames], replies: [...replies] };
  });
}

async function nextFrames(page: Page, count: number): Promise<void> {
  await page.evaluate(async (frames) => {
    for (let i = 0; i < frames; i++) await new Promise((resolve) => requestAnimationFrame(resolve));
  }, count);
}

// The arrangements the sidebar showed, each once, in order, without the
// frames it listed nothing.
function arrangements(frames: SidebarFrame[]): string[] {
  const shown: string[] = [];
  for (const { order } of frames) if (order !== '' && order !== shown.at(-1)) shown.push(order);
  return shown;
}

// Frames in which a row is drawn more than a pixel from where the frame
// before drew it, whether it slid or was pushed by a row above it.
function movedFrames(frames: SidebarFrame[]): number {
  const { slid, shifted } = movement(frames);
  return slid + shifted;
}

// The moved frames by kind. `shifted`: every row moved by the same distance,
// which is the whole list pushed by something entering or leaving above it,
// such as the catalog status row. `slid`: rows moved by different distances,
// which is rows changing places.
function movement(frames: SidebarFrame[]): { slid: number; shifted: number } {
  let slid = 0;
  let shifted = 0;
  let previous = new Map<string, number>();
  for (const { order, tops } of frames) {
    const current = new Map(order === '' ? [] : order.split(' ').map((id, i) => [id, tops[i]] as const));
    const deltas = [...current].filter(([id]) => previous.has(id)).map(([id, top]) => top - previous.get(id)!);
    if (deltas.some((delta) => Math.abs(delta) > 1)) {
      if (deltas.every((delta) => Math.abs(delta - deltas[0]) <= 1)) shifted++;
      else slid++;
    }
    previous = current;
  }
  return { slid, shifted };
}

// Whichever of the two catalogs answers last, a project's thread rows and
// group rows first appear together and in their final arrangement, at open
// and after reload. Shown one catalog ahead of the other, the threads list
// ungrouped (or the group alone) and then slide into place, under the
// pointer of whoever is clicking.
for (const held of ['groups', 'threads'] as const) {
  test(`threads and their groups first appear together when the ${held} answer last`, async ({ harness, page }) => {
    const titles = Array.from({ length: 11 }, (_, i) => `Member ${i}`);
    const seed = await harness.rpc<SeedResult>('HarnessSeed', seedProject(`group-together-${held}`, [...titles, 'Outside']));
    const { projectId, threadIds } = seed.projects[0];
    const group = await harness.rpc<ThreadGroup>('CreateThreadGroup', projectId, 'Big group');
    await harness.rpc('SetThreadGroup', threadIds.slice(0, 11), group.id);

    const isHeld = held === 'groups' ? (m?: number) => m === LIST_THREAD_GROUPS : isThreadsCatalogRead;
    const isOther = held === 'groups' ? isThreadsCatalogRead : (m?: number) => m === LIST_THREAD_GROUPS;
    const requests = new Map<string, number>();
    const otherAnswers: string[] = [];
    let holding = true;
    let heldReplies: Array<() => void> = [];
    await page.routeWebSocket(/\/ws(?:\?|$)/, (socket) => {
      const server = socket.connectToServer();
      socket.onMessage((message) => {
        const frame = JSON.parse(String(message)) as { type?: string; id?: string; methodId?: number };
        if (frame.type === 'rpc' && frame.id && frame.methodId !== undefined) requests.set(frame.id, frame.methodId);
        server.send(message);
      });
      server.onMessage((message) => {
        const frame = JSON.parse(String(message)) as { type?: string; id?: string };
        const method = frame.type === 'rpc' && frame.id ? requests.get(frame.id) : undefined;
        if (isHeld(method) && holding) {
          heldReplies.push(() => socket.send(message));
          return;
        }
        if (isOther(method)) otherAnswers.push(frame.id!);
        socket.send(message);
      });
    });
    await page.addInitScript(recordSidebar);
    const release = () => {
      holding = false;
      for (const send of heldReplies) send();
      heldReplies = [];
    };
    const members = page.locator('[data-group-member] [data-sidebar-thread-id]');

    // Held: the other catalog has answered and the page has received it,
    // two frames have painted since, and nothing of the project's threads
    // or groups is listed, only the loading row.
    async function expectHeldThenTogether(final: { members: number; footer: string }): Promise<void> {
      await expect.poll(() => heldReplies.length).toBeGreaterThan(0);
      await expect.poll(async () => (await sidebarRecord(page)).replies.some((id) => otherAnswers.includes(id))).toBe(true);
      await nextFrames(page, 2);
      expect(arrangements((await sidebarRecord(page)).frames)).toEqual([]);
      await expect(page.getByTestId('sidebar-catalog-loading')).toBeVisible();

      release();
      await expect(members).toHaveCount(final.members);
      await expect(page.getByTestId(final.footer)).toBeVisible();
      await expect(page.locator(`[data-sidebar-thread-id="${threadIds[11]}"]`)).toBeVisible();
      await expect(page.getByTestId('sidebar-catalog-status')).toHaveCount(0);
      // Anything else that rearranged the list after it first appeared
      // would show as a second arrangement here.
      await nextFrames(page, 30);
      const { frames } = await sidebarRecord(page);
      const shown = arrangements(frames);
      expect(shown).toHaveLength(1);
      expect(movedFrames(frames)).toBe(0);
      const order = shown[0].split(' ');
      expect(order[0]).toBe(group.id);
      expect(order.at(-1)).toBe(threadIds[11]);
      expect(order.at(-2)).toBe(final.footer);
    }

    await harness.open(page);
    await expectHeldThenTogether({ members: 8, footer: 'thread-group-show-more' });

    await page.getByTestId('thread-group-show-more').click();
    await expect(members).toHaveCount(11);

    holding = true;
    await page.reload();
    await expectHeldThenTogether({ members: 11, footer: 'thread-group-show-less' });
  });
}

// A project's header is one unit with the threads under it: whichever of the
// three catalogs answers last, the header and its rows first appear together
// and in their final arrangement, at open and after reload. Shown a header
// ahead of its threads, the project lists its empty "New Thread" button and
// then grows a thread list, pushing every row below it down, under the
// pointer of whoever is clicking.
for (const held of ['projects', 'threads'] as const) {
  test(`a project header and its rows first appear together when the ${held} answer last`, async ({ harness, page }) => {
    const seed = await harness.rpc<SeedResult>('HarnessSeed', seedProject(`project-together-${held}`, ['Member A', 'Member B', 'Outside']));
    const { projectId, threadIds } = seed.projects[0];
    const group = await harness.rpc<ThreadGroup>('CreateThreadGroup', projectId, 'A group');
    await harness.rpc('SetThreadGroup', threadIds.slice(0, 2), group.id);

    const isHeld = held === 'projects' ? (m?: number) => m === LIST_PROJECTS : isThreadsCatalogRead;
    const isOther = held === 'projects' ? isThreadsCatalogRead : (m?: number) => m === LIST_PROJECTS;
    const requests = new Map<string, number>();
    const otherAnswers: string[] = [];
    let holding = true;
    let heldReplies: Array<() => void> = [];
    await page.routeWebSocket(/\/ws(?:\?|$)/, (socket) => {
      const server = socket.connectToServer();
      socket.onMessage((message) => {
        const frame = JSON.parse(String(message)) as { type?: string; id?: string; methodId?: number };
        if (frame.type === 'rpc' && frame.id && frame.methodId !== undefined) requests.set(frame.id, frame.methodId);
        server.send(message);
      });
      server.onMessage((message) => {
        const frame = JSON.parse(String(message)) as { type?: string; id?: string };
        const method = frame.type === 'rpc' && frame.id ? requests.get(frame.id) : undefined;
        if (isHeld(method) && holding) {
          heldReplies.push(() => socket.send(message));
          return;
        }
        if (isOther(method)) otherAnswers.push(frame.id!);
        socket.send(message);
      });
    });
    await page.addInitScript(recordSidebar, true);
    const release = () => {
      holding = false;
      for (const send of heldReplies) send();
      heldReplies = [];
    };

    // Held: the other catalog has answered and the page has received it,
    // two frames have painted since, and the project has no header and no
    // row of any kind, only the loading row.
    async function expectHeldThenTogether(): Promise<void> {
      await expect.poll(() => heldReplies.length).toBeGreaterThan(0);
      await expect.poll(async () => (await sidebarRecord(page)).replies.some((id) => otherAnswers.includes(id))).toBe(true);
      await nextFrames(page, 2);
      expect(arrangements((await sidebarRecord(page)).frames)).toEqual([]);
      await expect(page.locator(`[data-project-id="${projectId}"]`)).toHaveCount(0);
      await expect(page.getByTestId('project-thread-list-empty')).toHaveCount(0);
      await expect(page.getByTestId('sidebar-catalog-loading')).toBeVisible();

      release();
      await expect(page.locator(`[data-project-id="${projectId}"]`)).toHaveCount(1);
      await expect(page.locator('[data-group-member] [data-sidebar-thread-id]')).toHaveCount(2);
      await expect(page.locator(`[data-sidebar-thread-id="${threadIds[2]}"]`)).toBeVisible();
      await expect(page.getByTestId('sidebar-catalog-status')).toHaveCount(0);
      // Anything else that rearranged the list after it first appeared
      // would show as a second arrangement here.
      await nextFrames(page, 30);
      const { frames } = await sidebarRecord(page);
      const shown = arrangements(frames);
      expect(shown).toHaveLength(1);
      expect(movedFrames(frames)).toBe(0);
      const order = shown[0].split(' ');
      expect(order[0]).toBe(projectId);
      expect(order[1]).toBe(group.id);
      expect(order.at(-1)).toBe(threadIds[2]);
    }

    await harness.open(page);
    await expectHeldThenTogether();

    holding = true;
    await page.reload();
    await expectHeldThenTogether();
  });
}

// A listed project whose frames were lost re-reads its threads and groups.
// With the group reply held past the read deadline, the rows stay as they
// were, without moving, until it lands, and then change arrangement once:
// the thread answer never shows ahead of the groups it belongs to.
test('a refresh whose group answer is late moves the rows once, when it lands', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', seedProject('group-refresh-late', ['Member A', 'Member B', 'Outside']));
  const { projectId, threadIds } = seed.projects[0];

  const requests = new Map<string, number>();
  let losing = false;
  let holding = false;
  let heldReplies: Array<() => void> = [];
  await page.routeWebSocket(/\/ws(?:\?|$)/, (socket) => {
    const server = socket.connectToServer();
    socket.onMessage((message) => {
      const frame = JSON.parse(String(message)) as { type?: string; id?: string; methodId?: number };
      if (frame.type === 'rpc' && frame.id && frame.methodId !== undefined) requests.set(frame.id, frame.methodId);
      server.send(message);
    });
    server.onMessage((message) => {
      const frame = JSON.parse(String(message)) as { type?: string; id?: string; events?: Array<{ channel?: string; seq?: number }>; channel?: string; seq?: number };
      if (frame.type === 'rpc' && frame.id && requests.get(frame.id) === LIST_THREAD_GROUPS && holding) {
        heldReplies.push(() => socket.send(message));
        return;
      }
      // While losing, the thread frames arrive as a gap and the group frames
      // not at all: the page learns of the change only by re-reading.
      const lose = (event: { channel?: string; seq?: number }) => {
        if (!losing) return event;
        if (event.channel === 'thread-group:updated') return null;
        if (event.channel === 'thread:updated') return { type: 'event', channel: event.channel, seq: event.seq, gap: true };
        return event;
      };
      if (frame.type === 'event') {
        const kept = lose(frame);
        if (kept) socket.send(kept === frame ? message : JSON.stringify(kept));
      } else if (frame.type === 'batch' && frame.events) {
        socket.send(JSON.stringify({ ...frame, events: frame.events.map(lose).filter((event) => event !== null) }));
      } else {
        socket.send(message);
      }
    });
  });
  await page.addInitScript(recordSidebar);
  // The page clock runs as the real one does; the read deadline below is
  // crossed by moving it on.
  await page.clock.install();
  await harness.open(page);
  await expect(page.locator('[data-sidebar-thread-id]')).toHaveCount(3);
  await nextFrames(page, 2);
  const listedAt = (await sidebarRecord(page)).frames.length;
  const initial = arrangements((await sidebarRecord(page)).frames.slice(listedAt - 1));
  expect(initial).toHaveLength(1);

  losing = true;
  holding = true;
  const group = await harness.rpc<ThreadGroup>('CreateThreadGroup', projectId, 'Made while lost');
  await harness.rpc('SetThreadGroup', threadIds.slice(0, 2), group.id);
  await expect.poll(() => heldReplies.length).toBeGreaterThan(0);
  // The deadline passing is what this case is about: the thread answer is
  // in, the group answer is not, and the page has given up waiting on time.
  await page.clock.fastForward(COMPUTER_READ_DEADLINE_MS);
  await nextFrames(page, 2);
  const held = (await sidebarRecord(page)).frames.slice(listedAt);
  expect(arrangements(held)).toEqual(initial);
  expect(movedFrames(held)).toBe(0);
  await expect(page.locator(`[data-sidebar-group-id="${group.id}"]`)).toHaveCount(0);

  losing = false;
  holding = false;
  for (const send of heldReplies.splice(0)) send();
  await expect(page.locator(`[data-sidebar-group-id="${group.id}"]`)).toHaveCount(1);
  await expect(page.locator('[data-group-member] [data-sidebar-thread-id]')).toHaveCount(2);
  await nextFrames(page, 30);
  const shown = arrangements((await sidebarRecord(page)).frames.slice(listedAt - 1));
  expect(shown).toHaveLength(2);
  expect(shown[0]).toBe(initial[0]);
  expect(shown[1].split(' ')[0]).toBe(group.id);
});

// A listed project's refresh whose thread read fails: the group answer does
// not show alone while the failure retries, on any attempt. The first two
// thread replies after the frames are lost are replaced with a method error;
// every thread reply after them is held, so no later round can commit, until
// released.
test('a refresh whose thread read fails, and then its retry\'s, keeps the rows still beside the failure, then the next retry moves them once', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', seedProject('group-refresh-failed', ['Member A', 'Member B', 'Outside']));
  const { projectId, threadIds } = seed.projects[0];

  const requests = new Map<string, number>();
  let losing = false;
  let failing = 0;
  const failed: string[] = [];
  let holding = false;
  let heldReplies: Array<() => void> = [];
  await page.routeWebSocket(/\/ws(?:\?|$)/, (socket) => {
    const server = socket.connectToServer();
    socket.onMessage((message) => {
      const frame = JSON.parse(String(message)) as { type?: string; id?: string; methodId?: number };
      if (frame.type === 'rpc' && frame.id && frame.methodId !== undefined) requests.set(frame.id, frame.methodId);
      server.send(message);
    });
    server.onMessage((message) => {
      const frame = JSON.parse(String(message)) as { type?: string; id?: string; events?: Array<{ channel?: string; seq?: number }>; channel?: string; seq?: number };
      if (frame.type === 'rpc' && frame.id && isThreadsCatalogRead(requests.get(frame.id))) {
        if (failing > 0) {
          failing--;
          if (failing === 0) holding = true;
          failed.push(frame.id);
          socket.send(JSON.stringify({ type: 'rpc', id: frame.id, error: { code: 'method_error', message: 'list threads: disk I/O error' } }));
          return;
        }
        if (holding) {
          heldReplies.push(() => socket.send(message));
          return;
        }
      }
      const lose = (event: { channel?: string; seq?: number }) => {
        if (!losing) return event;
        if (event.channel === 'thread-group:updated') return null;
        if (event.channel === 'thread:updated') return { type: 'event', channel: event.channel, seq: event.seq, gap: true };
        return event;
      };
      if (frame.type === 'event') {
        const kept = lose(frame);
        if (kept) socket.send(kept === frame ? message : JSON.stringify(kept));
      } else if (frame.type === 'batch' && frame.events) {
        socket.send(JSON.stringify({ ...frame, events: frame.events.map(lose).filter((event) => event !== null) }));
      } else {
        socket.send(message);
      }
    });
  });
  await page.addInitScript(recordSidebar);
  await harness.open(page);
  await expect(page.locator('[data-sidebar-thread-id]')).toHaveCount(3);
  await nextFrames(page, 2);
  const listedAt = (await sidebarRecord(page)).frames.length;
  const initial = arrangements((await sidebarRecord(page)).frames.slice(listedAt - 1));
  expect(initial).toHaveLength(1);

  // The refresh's thread reply and the next one, the retry's, fail; every
  // thread reply after them is held.
  losing = true;
  failing = 2;
  const group = await harness.rpc<ThreadGroup>('CreateThreadGroup', projectId, 'Made while failing');
  await harness.rpc('SetThreadGroup', threadIds.slice(0, 2), group.id);
  await expect(page.getByTestId('sidebar-catalog-failed')).toContainText(/disk I\/O error/i);
  await expect.poll(async () => {
    const { replies } = await sidebarRecord(page);
    return failed.length === 2 && failed.every((id) => replies.includes(id));
  }).toBe(true);
  // The next retry's thread reply is held; its group answer is in.
  await expect.poll(() => heldReplies.length).toBeGreaterThan(0);
  await expect(page.getByTestId('sidebar-catalog-failed')).toContainText(/disk I\/O error/i);
  await nextFrames(page, 2);
  const held = (await sidebarRecord(page)).frames.slice(listedAt);
  expect(arrangements(held)).toEqual(initial);
  // The failure row enters above the list at the first failure and pushes
  // every row down by its height, in one frame; at the second it is already
  // there, and no row changes place.
  expect(movement(held)).toEqual({ slid: 0, shifted: 1 });
  await expect(page.locator(`[data-sidebar-group-id="${group.id}"]`)).toHaveCount(0);

  losing = false;
  holding = false;
  for (const send of heldReplies.splice(0)) send();
  await expect(page.locator(`[data-sidebar-group-id="${group.id}"]`)).toHaveCount(1);
  await expect(page.locator('[data-group-member] [data-sidebar-thread-id]')).toHaveCount(2);
  await expect(page.getByTestId('sidebar-catalog-status')).toHaveCount(0);
  await nextFrames(page, 30);
  const shown = arrangements((await sidebarRecord(page)).frames.slice(listedAt - 1));
  expect(shown).toHaveLength(2);
  expect(shown[0]).toBe(initial[0]);
  expect(shown[1].split(' ')[0]).toBe(group.id);
});

for (const entry of ['button', 'menu'] as const) {
  test(`new thread from group ${entry} keeps membership through draft cleanup and first send`, async ({ harness, page }) => {
    const seed = await harness.rpc<SeedResult>('HarnessSeed', seedProject(`group-draft-${entry}`, []));
    const { projectId } = seed.projects[0];
    const group = await harness.rpc<ThreadGroup>('CreateThreadGroup', projectId, 'Draft work');
    await harness.open(page);
    const groupRow = page.getByTestId('thread-group-row');
    await groupRow.getByTestId('thread-group-row-expand').click();
    if (entry === 'button') {
      await groupRow.hover();
      await groupRow.getByRole('button', { name: 'New Thread in Group' }).click();
    } else {
      await groupRow.click({ button: 'right' });
      await page.getByRole('menuitem', { name: 'New Thread', exact: true }).click();
    }
    await expect(groupRow).toHaveAttribute('data-expanded', 'false');
    const input = page.getByLabel('Message Input');
    await expect(input).toBeVisible();
    expect(await harness.rpc<ThreadRow[]>('HarnessListThreadRows')).toHaveLength(0);
    await input.fill('Draft in this group');
    await expect.poll(async () => {
      const rows = await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
      return rows.map((row) => ({ groupId: row.groupId, isDraft: row.isDraft }));
    }).toEqual([{ groupId: group.id, isDraft: true }]);
    await expect(page.getByTestId('thread-row')).toHaveCount(1);
    await expect(groupRow).toHaveAttribute('data-expanded', 'false');
    await input.fill('');
    await expect.poll(() => harness.rpc<ThreadRow[]>('HarnessListThreadRows')).toHaveLength(0);
    await input.fill('Start the grouped thread');
    await page.getByTestId('composer-send').click();
    await expect(page.getByTestId('user-message-summary').filter({ hasText: 'Start the grouped thread' })).toBeVisible();
    await expect(page.getByTestId('assistant-message-body').first()).toBeVisible();
    await expect.poll(async () => {
      const rows = await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
      return rows.map((row) => ({ groupId: row.groupId, draft: !!row.isDraft, pinned: row.pinnedAt != null }));
    }).toEqual([{ groupId: group.id, draft: false, pinned: false }]);
  });
}

test('Hold Mod + G jumps within groups, across groups, and through collapsed groups and sidebar', async ({
  harness,
  page,
}) => {
  const seed = await harness.rpc<SeedResult>(
    'HarnessSeed',
    seedProject('groups-mod-g-app', [
      'Top Pin',
      'Ungrouped',
      'Alpha One',
      'Alpha Two',
      'Alpha Three',
      'Beta One',
      'Beta Two',
    ]),
  );
  const { projectId, threadIds } = seed.projects[0];
  const [topPinId, _ungroupedId, alpha1, alpha2, alpha3, beta1, beta2] = threadIds;
  await harness.rpc('PinThread', topPinId);
  const alphaGroup = await harness.rpc<ThreadGroup>('CreateThreadGroup', projectId, 'Alpha Group');
  const betaGroup = await harness.rpc<ThreadGroup>('CreateThreadGroup', projectId, 'Beta Group');
  await harness.rpc('SetThreadGroup', [alpha1, alpha2, alpha3], alphaGroup.id);
  await harness.rpc('SetThreadGroup', [beta1, beta2], betaGroup.id);

  await harness.open(page);
  await expect(page.locator('[data-sidebar-group-id]')).toHaveCount(2);

  // Read rendered sidebar group and member orders without coupling to wrapper
  // DOM structure or timestamp tie-breaking.
  const orderedGroups = await page.locator('[data-sidebar-group-id]').evaluateAll((els) =>
    els.map((el) => ({
      id: el.getAttribute('data-sidebar-group-id') ?? '',
      name: el.querySelector('[data-testid="thread-group-row-name"]')?.textContent?.trim() ?? '',
    })),
  );
  const allMemberTitles = await page
    .locator('[data-group-member] [data-testid="thread-row-title"]')
    .allTextContents();
  const membersFor = (groupName: string) => {
    const prefix = groupName.split(' ')[0];
    return allMemberTitles.map((t) => t.trim()).filter((t) => t.startsWith(prefix));
  };
  const firstGroupId = orderedGroups[0].id;
  const firstGroupMembers = membersFor(orderedGroups[0].name);
  const secondGroupMembers = membersFor(orderedGroups[1].name);
  expect(firstGroupMembers.length + secondGroupMembers.length).toBe(5);

  const expectFocusedThreadTitle = async (title: string) => {
    await expect(
      page.getByTestId('chat-header').getByRole('button', { name: title, exact: true }),
    ).toBeVisible();
  };

  // Start on the ungrouped thread. Plain Mod+1 jumps to top-level front-burner pin.
  await page.getByTestId('thread-row').filter({ hasText: 'Ungrouped' }).click();
  await expectFocusedThreadTitle('Ungrouped');
  await page.keyboard.press('ControlOrMeta+1');
  await expectFocusedThreadTitle('Top Pin');

  // From a top-level thread, Hold Mod + G numbers visible groups (inline pills, no overlay).
  await page.keyboard.down('ControlOrMeta');
  await page.keyboard.press('g');
  await expect(page.getByTestId('thread-group-row-jump-hint')).toHaveCount(2);
  await expect(page.getByTestId('thread-row-jump-hint')).toHaveCount(0);
  await expect(page.getByTestId('group-jump-overlay')).toHaveCount(0);

  // Pressing 2 while Mod stays held opens the 2nd group's top thread AND
  // flips active pills directly to the 2nd group's threads.
  await page.keyboard.press('2');
  await expectFocusedThreadTitle(secondGroupMembers[0]);
  await expect(page.getByTestId('thread-group-row-jump-hint')).toHaveCount(0);
  await expect(page.getByTestId('thread-row-jump-hint')).toHaveCount(secondGroupMembers.length);

  // Tapping 2 again while Mod stays held jumps to the 2nd member of that group.
  await page.keyboard.press('2');
  await expectFocusedThreadTitle(secondGroupMembers[1]);

  // Tapping G again flips back to all visible groups so we can hop directly to group 1.
  await page.keyboard.press('g');
  await expect(page.getByTestId('thread-group-row-jump-hint')).toHaveCount(2);
  await page.keyboard.press('1');
  await expectFocusedThreadTitle(firstGroupMembers[0]);
  await expect(page.getByTestId('thread-row-jump-hint')).toHaveCount(firstGroupMembers.length);

  // Release Mod: immediately resets to normal; next Mod+1 returns to Top Pin.
  await page.keyboard.up('ControlOrMeta');
  await expect(page.getByTestId('thread-row-jump-hint')).toHaveCount(0);
  await expect(page.getByTestId('thread-group-row-jump-hint')).toHaveCount(0);
  await page.keyboard.press('ControlOrMeta+1');
  await expectFocusedThreadTitle('Top Pin');

  // Composer focus (editableReachable): Mod+G + digit jumps directly while
  // the textarea holds focus.
  const composer = page.getByLabel('Message Input');
  await composer.click();
  await expect(composer).toBeFocused();
  await page.keyboard.down('ControlOrMeta');
  await page.keyboard.press('g');
  await expect(page.getByTestId('thread-group-row-jump-hint')).toHaveCount(2);
  await page.keyboard.press('1');
  await expectFocusedThreadTitle(firstGroupMembers[0]);
  await page.keyboard.up('ControlOrMeta');
  await expect(page.getByTestId('thread-row-jump-hint')).toHaveCount(0);

  // Collapsed group: Mod+G from a member shows the transient overlay with ALL
  // members (not stuck on the 1-row collapsed preview) and jumps without expanding.
  const firstGroupRow = page.locator(`[data-sidebar-group-id="${firstGroupId}"]`);
  await firstGroupRow.getByTestId('thread-group-row-expand').click();
  await expect(firstGroupRow).toHaveAttribute('data-expanded', 'false');

  await page.keyboard.down('ControlOrMeta');
  await page.keyboard.press('g');
  const overlay = page.getByTestId('group-jump-overlay');
  await expect(overlay).toBeVisible();
  await expect(overlay).toHaveAttribute('data-jump-mode', 'group-threads');
  await expect(overlay.getByTestId('group-jump-overlay-item')).toHaveCount(firstGroupMembers.length);

  await page.keyboard.press('2');
  await expectFocusedThreadTitle(firstGroupMembers[1]);
  await expect(firstGroupRow).toHaveAttribute('data-expanded', 'false');
  await page.keyboard.press('Escape');
  await expect(overlay).toHaveCount(0);
  await page.keyboard.up('ControlOrMeta');

  // Collapsed sidebar: Mod+G shows the transient overlay for group threads,
  // second G flips to groups, picking group 2 opens it while keeping the rail collapsed.
  await page.keyboard.press('ControlOrMeta+b');
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();

  await page.keyboard.down('ControlOrMeta');
  await page.keyboard.press('g');
  await expect(overlay).toBeVisible();
  await expect(overlay).toHaveAttribute('data-jump-mode', 'group-threads');

  await page.keyboard.press('g');
  await expect(overlay).toHaveAttribute('data-jump-mode', 'groups');
  await expect(overlay.getByTestId('group-jump-overlay-item')).toHaveCount(2);

  await page.keyboard.press('2');
  await expect(overlay).toHaveAttribute('data-jump-mode', 'group-threads');
  await expect(overlay.getByTestId('group-jump-overlay-item')).toHaveCount(secondGroupMembers.length);
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();

  await page.keyboard.up('ControlOrMeta');
  await expect(overlay).toHaveCount(0);
  await expect(page.getByTestId('sidebar-rail')).toBeVisible();
  // Expand sidebar back to verify we actually landed on secondGroupMembers[0].
  await page.keyboard.press('ControlOrMeta+b');
  await expectFocusedThreadTitle(secondGroupMembers[0]);
});
