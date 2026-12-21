// `/side-chat`: the person's own fork of the thread in front of them.
//
// Coverage: the composer command forks the focused pane's thread mid-turn
// into a hidden scratch thread (`ForkSideChat`) and opens it in a companion
// pane beside its source, without touching the running turn or the sidebar;
// Keep promotes the scratch thread into an ordinary sidebar thread
// (`PromoteScratchThread`) and swaps the companion for a normal pane;
// closing the side chat deletes the scratch thread; closing the source pane
// or switching it to another thread hides the side chat with its thread,
// and showing that thread again brings back the same conversation; a
// subagent run in the side chat opens in the side chat's own agent pane,
// which comes back with it; and a reload restores the source pane alone,
// because no side-chat pane is ever persisted. Creating a grouped draft
// from a focused side chat targets its source pane and preserves the
// group's collapse state. A Send click made while the pane strip's reveal
// glide is still moving toward the side chat sends: the glide yields to the
// scroll that brought Send into view instead of moving Send out from under
// the pointer.
// Spec: docs/specs/agent-thread-tools.md, docs/decisions.md (companions).
import { test, expect, type SeedResult } from './fixtures.js';
import type { Page } from '@playwright/test';
import type { HarnessApp } from '../src/harness.js';
import { plainScenario, setScenario, threadRows, threadToolsScenario } from './thread-tools-helpers.js';
import {
  RESULT_LINE,
  claudeScenario,
  emit,
  taskStartedLine,
  taskUpdatedLine,
  textLines,
  toolResultLine,
  toolUseLine,
} from './agent-visibility-helpers.js';

const SOURCE_TITLE = 'Main work';
const SIDE_CHAT_TITLE = `Side chat: ${SOURCE_TITLE}`;

function sourcePane(page: Page) {
  return page.locator('section[data-pane-kind="thread"]');
}

function sideChatPane(page: Page) {
  return page.locator('section[data-pane-kind="side-chat"]');
}

/** The side chat pane, found by the thread it shows. */
function sideChatShowing(page: Page, threadId: string) {
  return sideChatPane(page).locator(`[data-ui-surface="chat"][data-thread-id="${threadId}"]`);
}

/**
 * Seed one project with the thread a side chat is cut from, plus any other
 * thread a test switches to. Each carries a turn so the sidebar lists it.
 */
async function seedSource(
  harness: HarnessApp,
  otherTitles: string[] = [],
  provider: 'claude' | 'codex' = 'claude',
): Promise<{ threadId: string; projectId: string; path: string; otherIds: string[] }> {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'side-chat',
        repo: {},
        threads: [SOURCE_TITLE, ...otherTitles].map((title) => ({
          title,
          provider,
          turns: [
            {
              userText: 'start the migration',
              items: [{ kind: 'assistant_text', summary: 'The migration starts in schema.sql.' }],
            },
          ],
        })),
      },
    ],
  });
  const [threadId, ...otherIds] = seed.projects[0].threadIds;
  return { threadId, projectId: seed.projects[0].projectId, path: seed.projects[0].path, otherIds };
}

/** Run one turn in the source pane so the thread has a session to fork. */
async function runOneTurn(page: Page, harness: HarnessApp, text: string): Promise<void> {
  await sourcePane(page).getByLabel('Message Input').fill(text);
  await sourcePane(page).getByTestId('composer-send').click();
  await harness.waitForEvent('provider:turn_completed');
}

/** Type the command the user types, and wait for the pane it opens. */
async function runSideChat(page: Page): Promise<void> {
  await sourcePane(page).getByLabel('Message Input').fill('/side-chat');
  await sourcePane(page).getByTestId('composer-send').click();
  await expect(sideChatPane(page)).toHaveCount(1);
  await expect(sideChatPane(page).getByTestId('side-chat-preparing')).toHaveCount(0);
}

interface ScratchRow {
  id: string;
  title: string;
  mode: string;
  forkedFromThreadId?: string;
}

/** localStorage key this context's appStorage bucket lives under. */
const APP_STORAGE_BUCKET_KEY = 'agent-overflow:uistate:bucket';

/**
 * The pane layout this browser context persisted, as the raw JSON it holds.
 * That bucket is the durable copy a reload restores from.
 */
async function persistedPaneLayout(page: Page): Promise<string> {
  return await page.evaluate((key) => {
    const bucket = JSON.parse(localStorage.getItem(key) ?? '{}') as Record<string, string>;
    return bucket.paneLayout ?? '';
  }, APP_STORAGE_BUCKET_KEY);
}

/** The scratch fork of `source`, or undefined once it is deleted. */
async function scratchFork(harness: HarnessApp, source: string): Promise<ScratchRow | undefined> {
  const rows = await threadRows(harness);
  return rows.find((row) => row.forkedFromThreadId === source && row.mode === 'scratch');
}

test('/side-chat forks a running thread into a pane beside it and leaves the turn alone', async ({
  harness,
  page,
}) => {
  const source = await seedSource(harness);
  // The turn parks, so the fork is taken while the source is mid-turn.
  await setScenario(
    harness,
    source.path,
    threadToolsScenario({
      name: 'side-chat-source',
      provider: 'claude',
      turns: [{ steps: [{ gate: 'hold-turn' }], text: 'Migration finished.' }],
    }),
  );

  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await sourcePane(page).getByLabel('Message Input').fill('run the migration');
  await sourcePane(page).getByTestId('composer-send').click();
  const parked = await harness.waitForEvent<{ mockId: string; report: { kind: string } }>(
    'harness:mock',
    (ev) => ev.report.kind === 'waiting_signal',
  );

  await runSideChat(page);

  // The fork is a hidden thread that carries the source's history, and it
  // is nowhere in the sidebar.
  const fork = await scratchFork(harness, source.threadId);
  expect(fork).toBeDefined();
  expect(fork!.title).toBe(SIDE_CHAT_TITLE);
  await expect(page.getByTestId('thread-row').filter({ hasText: 'Side chat' })).toHaveCount(0);
  await expect(sideChatPane(page).getByTestId('assistant-message-body')).toContainText(
    'The migration starts in schema.sql.',
  );

  // The source pane keeps its own turn: the fork neither interrupted it nor
  // took its stream.
  await harness.rpc('HarnessMockCommand', parked.mockId, { type: 'advance', name: 'hold-turn' });
  await harness.waitForEvent('provider:turn_completed');
  await expect(sourcePane(page).getByTestId('assistant-message-body').last()).toContainText(
    'Migration finished.',
  );
});

test('Keep turns the side chat into an ordinary thread in the same slot', async ({
  harness,
  page,
}) => {
  const source = await seedSource(harness);
  await setScenario(
    harness,
    source.path,
    plainScenario({
      name: 'side-chat-keep',
      provider: 'claude',
      texts: ['Looking at it now.'],
    }),
  );

  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await runOneTurn(page, harness, 'check the migration');
  await runSideChat(page);
  const fork = await scratchFork(harness, source.threadId);
  expect(fork).toBeDefined();

  await sideChatPane(page).getByTestId('side-chat-keep').click();

  // The companion becomes an ordinary thread pane, and the thread it held
  // is now in the sidebar with the mode it was forked from.
  await expect(sideChatPane(page)).toHaveCount(0);
  await expect(sourcePane(page)).toHaveCount(2);
  await expect(page.getByTestId('thread-row').filter({ hasText: SIDE_CHAT_TITLE })).toBeVisible();
  await expect
    .poll(async () => (await threadRows(harness)).find((row) => row.id === fork!.id)?.mode)
    .toBe('chat');
});

test('closing the side chat deletes the thread it held', async ({ harness, page }) => {
  const source = await seedSource(harness);
  await setScenario(
    harness,
    source.path,
    plainScenario({ name: 'side-chat-close', provider: 'claude', texts: ['On it.'] }),
  );

  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await runOneTurn(page, harness, 'look at the migration');
  await runSideChat(page);
  const fork = await scratchFork(harness, source.threadId);
  expect(fork).toBeDefined();

  await sideChatPane(page).getByTestId('pane-close').click();
  await expect(sideChatPane(page)).toHaveCount(0);
  await expect
    .poll(async () => (await threadRows(harness)).some((row) => row.id === fork!.id))
    .toBe(false);
});

test('closing the source pane hides its side chat until the thread is opened again', async ({
  harness,
  page,
}) => {
  const source = await seedSource(harness);
  await setScenario(
    harness,
    source.path,
    plainScenario({ name: 'side-chat-source-close', provider: 'claude', texts: ['On it.'] }),
  );

  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await runOneTurn(page, harness, 'read the migration');
  await runSideChat(page);
  const fork = await scratchFork(harness, source.threadId);
  expect(fork).toBeDefined();

  await sourcePane(page).getByTestId('pane-close').click();
  await expect(sideChatPane(page)).toHaveCount(0);
  expect(await scratchFork(harness, source.threadId)).toBeDefined();

  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await expect(sideChatShowing(page, fork!.id)).toBeVisible();
  await expect(sideChatPane(page).getByTestId('assistant-message-body').first()).toContainText(
    'The migration starts in schema.sql.',
  );
});

test('switching the source pane away hides its side chat, and switching back restores it', async ({
  harness,
  page,
}) => {
  const source = await seedSource(harness, ['Other work']);
  const other = source.otherIds[0];
  await setScenario(
    harness,
    source.path,
    plainScenario({ name: 'side-chat-switch', provider: 'claude', texts: ['On it.', 'Side answer.'] }),
  );

  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await runOneTurn(page, harness, 'read the migration');
  await runSideChat(page);
  const fork = await scratchFork(harness, source.threadId);
  expect(fork).toBeDefined();
  await sideChatPane(page).getByLabel('Message Input').fill('a side question');
  await sideChatPane(page).getByTestId('composer-send').click();
  await harness.waitForEvent('provider:turn_completed');
  await expect(sideChatPane(page).getByTestId('user-message-bubble').filter({ hasText: 'a side question' })).toBeVisible();

  await page.getByTestId('thread-row').filter({ hasText: 'Other work' }).click();
  await expect(sideChatPane(page)).toHaveCount(0);
  await expect(sourcePane(page)).toHaveCount(1);
  await expect(sourcePane(page).locator(`[data-ui-surface="chat"][data-thread-id="${other}"]`)).toBeVisible();
  expect(await scratchFork(harness, source.threadId)).toBeDefined();

  // The same conversation comes back, not a fresh fork, and focus stays on
  // the thread that was opened.
  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await expect(sideChatShowing(page, fork!.id)).toBeVisible();
  await expect(sideChatPane(page).getByTestId('user-message-bubble').filter({ hasText: 'a side question' })).toBeVisible();
  await expect(sourcePane(page)).toHaveAttribute('data-pane-focused', 'true');
  expect((await threadRows(harness)).filter((row) => row.mode === 'scratch')).toHaveLength(1);
});

test('a subagent the side chat runs opens in the side chat\'s own agent pane, which returns with it', async ({
  harness,
  page,
}) => {
  const source = await seedSource(harness, ['Other work']);
  await setScenario(
    harness,
    source.path,
    plainScenario({ name: 'side-chat-agent-source', provider: 'claude', texts: ['On it.'] }),
  );

  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await runOneTurn(page, harness, 'read the migration');
  await runSideChat(page);
  const fork = await scratchFork(harness, source.threadId);
  expect(fork).toBeDefined();

  // The side chat's own session starts on its first send, under this
  // scenario: one awaited agent.
  await harness.rpc('HarnessSetScenario', { cwd: source.path, scenario: claudeScenario('side-chat-agent', [
    emit([
      ...textLines('msg-lead', 'Delegating the survey.'),
      toolUseLine('msg-survey', 'tu-survey', 'Agent', {
        description: 'survey the parser',
        subagent_type: 'surveyor',
      }),
      taskStartedLine('task-survey', 'tu-survey', 'survey the parser'),
      ...textLines('msg-survey-mid', 'Surveying the parser now.', 'tu-survey'),
      taskUpdatedLine('task-survey', { status: 'completed', end_time: 1787415964725 }),
      toolResultLine('tu-survey', 'Survey complete.'),
      RESULT_LINE,
    ]),
  ]) });
  await sideChatPane(page).getByLabel('Message Input').fill('survey the parser');
  await sideChatPane(page).getByTestId('composer-send').click();
  await harness.waitForEvent('provider:turn_completed');

  await sideChatPane(page).getByTestId('subagent-group').first()
    .getByTestId('subagent-group-open-pane').first().click();
  const agentPane = page.locator('section[data-pane-kind="agent"]');
  await expect(agentPane.getByTestId('agent-pane-breadcrumb-current')).toHaveText('Surveyor');
  await expect(agentPane.getByText('Surveying the parser now.')).toBeVisible();
  // It sits with the side chat it belongs to.
  await expect(page.locator('section[data-pane-kind]')).toHaveCount(3);
  expect(await page.locator('section[data-pane-kind]').evaluateAll(
    (sections) => sections.map((section) => section.getAttribute('data-pane-kind')),
  )).toEqual(['thread', 'side-chat', 'agent']);

  await page.getByTestId('thread-row').filter({ hasText: 'Other work' }).click();
  await expect(sideChatPane(page)).toHaveCount(0);
  await expect(agentPane).toHaveCount(0);

  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await expect(sideChatShowing(page, fork!.id)).toBeVisible();
  await expect(agentPane.getByTestId('agent-pane-breadcrumb-current')).toHaveText('Surveyor');
  await expect(agentPane.getByText('Surveying the parser now.')).toBeVisible();
});

test('a reload brings the source pane back without its side chat', async ({ harness, page }) => {
  const source = await seedSource(harness);
  await setScenario(
    harness,
    source.path,
    plainScenario({ name: 'side-chat-reload', provider: 'claude', texts: ['On it.'] }),
  );

  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await runOneTurn(page, harness, 'reread the migration');
  await runSideChat(page);
  const fork = await scratchFork(harness, source.threadId);
  expect(fork).toBeDefined();

  // The persisted layout is the source pane alone: a side chat is left out
  // of it deliberately, since its thread cannot outlive the pane. Waiting
  // for the source pane's own entry is what makes the reload below restore
  // a layout written while the side chat was open.
  await expect.poll(() => persistedPaneLayout(page)).toContain(source.threadId);
  expect(await persistedPaneLayout(page)).not.toContain(fork!.id);

  await page.reload();
  await expect(sourcePane(page)).toHaveCount(1);
  await expect(sourcePane(page).getByTestId('assistant-message-body').first()).toContainText(
    'The migration starts in schema.sql.',
  );
  await expect(sideChatPane(page)).toHaveCount(0);
  // Nor is the thread it held anywhere a person can reach it: the boot
  // sweep on the next restart is what finally deletes it.
  await expect(page.getByTestId('thread-row').filter({ hasText: 'Side chat' })).toHaveCount(0);
});

test('New Thread in a collapsed group replaces the side chat source and preserves collapse', async ({ harness, page }) => {
  const source = await seedSource(harness);
  const group = await harness.rpc<{ id: string }>('CreateThreadGroup', source.projectId, 'Grouped drafts');
  await setScenario(harness, source.path, plainScenario({ name: 'group-from-side-chat', provider: 'claude', texts: ['On it.'] }));
  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
  await runOneTurn(page, harness, 'prepare the source');
  await runSideChat(page);
  const fork = await scratchFork(harness, source.threadId);
  expect(fork).toBeDefined();

  const groupRow = page.getByTestId('thread-group-row');
  await groupRow.getByTestId('thread-group-row-expand').click();
  await sideChatPane(page).getByLabel('Message Input').click();
  await groupRow.hover();
  await groupRow.getByRole('button', { name: 'New Thread in Group' }).click();
  await expect(sideChatPane(page)).toHaveCount(0);
  await expect(sourcePane(page)).toHaveCount(1);
  await expect(groupRow).toHaveAttribute('data-expanded', 'false');
  await sourcePane(page).getByLabel('Message Input').fill('A new grouped task');
  await expect(page.locator('[data-group-member] [data-sidebar-thread-id]')).toHaveCount(1);
  await expect(groupRow).toHaveAttribute('data-expanded', 'false');
  await expect.poll(async () => {
    const rows = await harness.rpc<Array<{ id: string; groupId?: string; isDraft?: boolean }>>('HarnessListThreadRows');
    return rows.filter(row => row.groupId === group.id).map(row => row.isDraft);
  }).toEqual([true]);
  // Hidden with the source thread the pane left, not deleted.
  expect((await threadRows(harness)).some(row => row.id === fork!.id)).toBe(true);
});

for (const action of ['sidebar', 'side-chat'] as const) {
  test(`${action} shows preparation immediately and becomes usable only after the fork returns`, async ({ harness, page }) => {
    let release: (() => void) | undefined;
    await page.routeWebSocket(/\/ws(?:\?|$)/, socket => {
      const server = socket.connectToServer();
      socket.onMessage(message => {
        const frame = JSON.parse(String(message));
        const method = action === 'sidebar' ? 4063914461 : 2246569884;
        if (frame.type === 'rpc' && frame.methodId === method) release = () => server.send(message);
        else server.send(message);
      });
      server.onMessage(message => socket.send(message));
    });
    const source = await seedSource(harness);
    await setScenario(harness, source.path, plainScenario({ name: 'fork-preparation', provider: 'claude', texts: ['Ready to fork.'] }));
    await harness.open(page);
    const row = page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE });
    await row.click();
    await runOneTurn(page, harness, 'prepare the source');
    if (action === 'sidebar') {
      await row.click({ button: 'right' });
      await page.getByText('Fork Thread', { exact: true }).click();
    } else {
      await sourcePane(page).getByLabel('Message Input').fill('/side-chat');
      await sourcePane(page).getByTestId('composer-send').click();
    }
    await expect.poll(() => !!release).toBe(true);
    const pending = action === 'sidebar' ? page.getByTestId('fork-pending-row') : page.getByTestId('side-chat-preparing');
    await expect(pending).toBeVisible();
    await expect(pending).toHaveAttribute('aria-busy', 'true');
    if (action === 'sidebar') {
      await expect(pending.locator('button, a, [tabindex]')).toHaveCount(0);
      await pending.click();
      await expect(sourcePane(page).getByLabel('Message Input')).toBeEnabled();
    } else {
      await expect(sideChatPane(page).getByLabel('Message Input')).toHaveCount(0);
    }
    release!();
    await expect(pending).toHaveCount(0);
    const target = action === 'sidebar' ? sourcePane(page) : sideChatPane(page);
    await expect(target.getByLabel('Message Input')).toBeEnabled();
    await expect(target.getByTestId('assistant-message-body').last()).toContainText('Ready to fork.');
    await target.getByLabel('Message Input').fill('continue in the fork');
    await target.getByTestId('composer-send').click();
    await harness.waitForEvent('provider:turn_completed');
    await expect(target.getByTestId('assistant-message-body').last()).toContainText('Ready to fork.');
  });
}

for (const provider of ['claude', 'codex'] as const) {
  test(`${provider}: a Send click while the strip glides to the side chat sends`, async ({ harness, page }) => {
    const source = await seedSource(harness, [], provider);
    await setScenario(harness, source.path, plainScenario({ name: `side-chat-glide-${provider}`, provider, texts: ['On it.'], echoUserMessage: true }));
    await harness.open(page);
    await page.getByTestId('thread-row').filter({ hasText: SOURCE_TITLE }).click();
    await runOneTurn(page, harness, 'read the migration');
    await runSideChat(page);
    await sideChatPane(page).getByLabel('Message Input').fill('a side question');

    // Reveal the side chat again from the strip's start, through the
    // keyboard's pane move (pane.focusRight), as a reader does. On a frame
    // where the glide is still on its way, Send is scrolled into view, as a
    // pointer tool or the reader does; then it is pressed and released a
    // couple of frames apart. Both land on Send only if the strip stays
    // where that scroll put it.
    const send = sideChatPane(page).getByTestId('composer-send');
    await sourcePane(page).getByLabel('Message Input').click();
    await expect(sourcePane(page)).toHaveAttribute('data-pane-focused', 'true');
    // The side chat's own opening glide, and any reveal the click asked
    // for, settle first, so the pane move below starts a glide of its own
    // from the strip's start.
    await page.evaluate(() => new Promise<void>((resolve) => {
      const strip = document.querySelector<HTMLElement>('[data-testid="pane-host"]')!;
      let last = strip.scrollLeft;
      let still = 0;
      const tick = () => {
        const now = strip.scrollLeft;
        still = now === last ? still + 1 : 0;
        last = now;
        if (still >= 10) resolve(); else requestAnimationFrame(tick);
      };
      requestAnimationFrame(tick);
    }));
    await page.evaluate(() => {
      document.querySelector<HTMLElement>('[data-testid="pane-host"]')!.scrollLeft = 0;
    });
    // Armed before the key press (the handle answers once the watch is
    // set): it acts on the glide's first step, whatever frame the press
    // lands on.
    const midGlide = await send.evaluateHandle((el) => ({ done: new Promise<{ gliding: number; left: number; next: number; x: number; y: number }>((resolve) => {
      const strip = document.querySelector<HTMLElement>('[data-testid="pane-host"]')!;
      const step = () => {
        const left = strip.scrollLeft;
        if (left === 0) { requestAnimationFrame(step); return; }
        el.scrollIntoView({ block: 'end', inline: 'end' });
        const box = el.getBoundingClientRect();
        const scrolled = strip.scrollLeft;
        // The next frame is the glide's next step: it must leave the strip
        // where the scroll into view put it.
        requestAnimationFrame(() => resolve({ gliding: left, left: scrolled, next: strip.scrollLeft, x: box.x + box.width / 2, y: box.y + box.height / 2 }));
      };
      requestAnimationFrame(step);
    }) }));
    await page.keyboard.press('Alt+l');
    const mid = await midGlide.evaluate((watch) => watch.done);
    await midGlide.dispose();
    await expect(sideChatPane(page)).toHaveAttribute('data-pane-focused', 'true');
    expect(mid.left, 'the scroll into view moved the strip mid-glide').not.toBe(mid.gliding);
    expect(mid.next, 'the glide left the strip where the scroll put it').toBe(mid.left);
    const box = { x: mid.x, y: mid.y, width: 0, height: 0 };
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    await page.mouse.down();
    await page.evaluate(() => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))));
    await page.mouse.up();

    await expect(sideChatPane(page).getByTestId('user-message-bubble').filter({ hasText: 'a side question' })).toBeVisible();
    await harness.waitForEvent('provider:turn_completed');
  });
}
