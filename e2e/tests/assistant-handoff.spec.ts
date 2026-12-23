// New Thread, Same Assistant (docs/specs/standing-agents.md, "Next thread"),
// end to end on both mock providers.
//
// Coverage: the header button opens the assistant's next thread in the same
// pane with an empty composer, and the assistant, its row and its loop stay
// where they are; the person picks the next thread's model and effort and
// sends its first message, which moves the assistant there: the provider
// receives the handoff block between the app's marks, naming the previous
// thread and what moved, then the person's text, and the timeline shows the
// person's text alone; the next message goes as typed; the assistant's row
// is the next thread and
// the previous thread is listed in its Previous Threads; the loop the old
// thread registered is the next thread's; the sidebar row's button does the
// same from the list; a second click on the row's button while the first
// call runs, with no pane showing the thread, opens one next thread and no
// error.
import type { Page } from '@playwright/test';

import { test, expect, type SeedResult } from './fixtures.js';
import type { HarnessApp } from '../src/harness.js';
import { captureAgentMessage, trayRow } from './wake-rows-helpers.js';
import { openPreviousThreads, previousThreadIds } from './sidebar-sections-helpers.js';
import { methodIdByName } from './offhost-helpers.js';
import {
  AO_MESSAGE_CLOSING,
  aoMessageOpening,
  assistantHome,
  awaitMockInput,
  awaitToolAnswer,
  awaitTurnCompleted,
  expectTurnAnswered,
  postTurn,
  postsScenario,
  setScenario,
  threadRows,
  threadToolsScenario,
  type ProviderName,
} from './thread-tools-helpers.js';

test.beforeEach(async ({ harness }) => {
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });
});

/** The separator the app joins a message's parts with (agentmeta.JoinSeparator). */
const JOIN_SEPARATOR = '\n\n---\n\n';

/** The model each provider's next thread is switched to in its composer. */
const PICKED = {
  claude: { menu: 'Claude', label: 'Opus 4.7', slug: 'claude-opus-4-7' },
  codex: { menu: 'Codex', label: 'GPT 5.6 Sol', slug: 'gpt-5.6-sol' },
} as const;

/** The next thread New Thread, Same Assistant opened: the row that names its assistant. */
async function nextThread(harness: HarnessApp): Promise<string> {
  let id = '';
  await expect
    .poll(async () => {
      id = (await threadRows(harness)).find((row) => row.nextOfAgentId && !row.archived)?.id ?? '';
      return id;
    })
    .not.toBe('');
  return id;
}

function row(page: Page, id: string) {
  return page.locator(`[data-sidebar-thread-id="${id}"]`);
}

for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: New Thread, Same Assistant opens a next thread, and its first send moves the assistant, its loop and its row`, async ({ harness, page }) => {
    test.setTimeout(180_000);
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{ name: `assistant-handoff-${provider}`, repo: {}, threads: [{ title: 'Ops', provider, assistant: true }] }],
    });
    const [first] = seed.projects[0].threadIds;
    // Every thread of the assistant runs in its home.
    const cwd = await assistantHome(harness, first);

    // The first thread registers a loop.
    await setScenario(harness, cwd, threadToolsScenario({
      name: `assistant-handoff-loop-${provider}`,
      provider,
      echoUserMessage: true,
      turns: [postTurn('Scheduled.', [{ call: { tool: 'thread_remind', args: { label: 'board check', note: 'look at the board', every_seconds: 3600 } } }])],
      afterTurns: 'silent',
    }));
    await harness.send(first, 'Look at the board every hour.');
    const loop = await awaitToolAnswer(harness, { tool: 'thread_remind', cwd });
    expect(loop.isError, loop.text).toBe(false);
    await expectTurnAnswered(harness, { cwd });
    await awaitTurnCompleted(harness, first);
    await setScenario(harness, cwd, postsScenario({ name: `assistant-handoff-${provider}`, provider, posts: ['Picked up the board check.'], afterTurns: 'repeatLast', echoUserMessage: true }));
    const wakes = async (id: string) => (await harness.rpc<{ rows: { label: string }[] }>('ListThreadWakes', id)).rows.map((r) => r.label);

    await harness.open(page);
    await row(page, first).click();
    await expect(page.getByTestId('chat-header-title')).toHaveText('Ops');
    await page.getByTestId('chat-header-next-thread').filter({ visible: true }).click();

    // The next thread opens in the same pane, empty; the assistant has not moved.
    const second = await nextThread(harness);
    await expect(page.locator('section[data-pane-id]')).toHaveCount(1);
    await expect(page.locator('[data-ui-surface="chat"]')).toHaveAttribute('data-thread-id', second);
    await expect(page.getByTestId('chat-header-title')).toHaveText('Ops');
    const input = page.getByRole('textbox', { name: 'Message Input', exact: true });
    await expect(input).toHaveValue('');
    expect((await harness.rpc<{ threadId: string }>('GetStandingAgent', first)).threadId).toBe(first);
    expect(await wakes(first)).toEqual(['board check']);
    await expect(page.locator(`[data-sidebar-agent][data-sidebar-thread-id="${first}"]`)).toBeVisible();

    // The person picks the model and effort, as on any new thread.
    const picked = PICKED[provider];
    await page.getByTestId('composer-model-menu-trigger').click();
    await page.getByRole('menu', { name: 'Model and Effort' }).getByRole('menuitem', { name: picked.menu, exact: true }).hover();
    await page.locator('[data-popover]').getByRole('menuitem').filter({ hasText: picked.label }).first().click();
    await expect.poll(async () => (await threadRows(harness)).find((r) => r.id === second)?.model).toBe(picked.slug);
    await page.getByTestId('composer-model-menu-trigger').click();
    await page.getByTestId('composer-effort-option-low').click();
    await expect.poll(async () => (await threadRows(harness)).find((r) => r.id === second)?.reasoningEffort).toBe('low');
    await captureAgentMessage(page, `${provider}-assistant-next-thread.png`, page.getByTestId('composer-root').first());

    // The first send carries the handoff block to the provider, unseen.
    const typed = 'What did you pick up?';
    const handedOff = awaitMockInput(harness, { cwd, includes: `The user replaced your previous thread ${first} with this one` });
    await input.fill(typed);
    await page.getByTestId('composer-send').click();
    const sent = (await handedOff).report.input ?? '';
    expect(sent.startsWith(`${aoMessageOpening()}You are "Ops", a standing agent.`), sent).toBe(true);
    expect(sent.endsWith(`${AO_MESSAGE_CLOSING}${JOIN_SEPARATOR}${typed}`), sent).toBe(true);
    expect(sent).toContain('your 1 loop or watch');
    expect(sent).toContain(`Read your previous thread with thread_show (thread_id ${first})`);
    await expectTurnAnswered(harness, { cwd });
    await expect(page.getByText('Picked up the board check.')).toBeVisible();
    await expect(page.getByText(typed, { exact: true })).toBeVisible();
    await expect(page.getByText('a standing agent.', { exact: false })).toHaveCount(0);
    await expect(page.locator('[data-testid="agent-message-row"][data-agent-message-kind="handoff"]')).toHaveCount(0);
    // The provider took the block in with that message: the next one goes
    // as the person typed it.
    const later = 'And tomorrow?';
    const laterSent = awaitMockInput(harness, { cwd, includes: later });
    await input.fill(later);
    await page.getByTestId('composer-send').click();
    expect((await laterSent).report.input).toBe(later);
    const moved = (await threadRows(harness)).find((r) => r.id === second);
    expect([moved?.model, moved?.reasoningEffort, moved?.nextOfAgentId ?? '']).toEqual([picked.slug, 'low', '']);

    // The assistant's row is the next thread; the previous thread has no
    // row and is listed in its Previous Threads.
    await expect(page.locator(`[data-sidebar-agent][data-sidebar-thread-id="${second}"]`)).toBeVisible();
    await expect(row(page, first)).toHaveCount(0);
    const previous = await openPreviousThreads(page, 'desktop', second);
    expect(await previousThreadIds(previous)).toEqual([first]);
    await expect(previous.getByTestId('previous-threads-superseded')).toHaveText(/^Superseded /);
    await captureAgentMessage(page, `${provider}-assistant-handoff-previous-threads.png`, previous);
    await page.getByTestId('previous-threads-close').click();
    await expect(previous).toHaveCount(0);
    expect(await harness.rpc('GetStandingAgent', first)).toBeNull();
    expect((await harness.rpc<{ threadId: string }>('GetStandingAgent', second)).threadId).toBe(second);

    // The loop is the next thread's.
    expect(await wakes(first)).toEqual([]);
    expect(await wakes(second)).toEqual(['board check']);
    await row(page, second).click();
    const toggle = page.getByTestId('activity-rail-background-toggle').filter({ visible: true });
    if ((await toggle.getAttribute('aria-expanded')) !== 'true') await toggle.click();
    await expect(trayRow(page, 'loop', 'board check')).toBeVisible();

    // ---- The sidebar row's button does the same from the list.
    await row(page, second).hover();
    await row(page, second).getByTestId('thread-row-next-thread').click();
    const third = await nextThread(harness);
    expect(third).not.toBe(first);
    const fromRow = awaitMockInput(harness, { cwd, includes: `The user replaced your previous thread ${second} with this one` });
    await harness.send(third, 'Carry on.');
    await fromRow;
    await expect(page.locator(`[data-sidebar-agent][data-sidebar-thread-id="${third}"]`)).toBeVisible();
    // Newest superseded first.
    expect(await previousThreadIds(await openPreviousThreads(page, 'desktop', third))).toEqual([second, first]);
  });

  test(`${provider}: a second click on the row's New Thread, Same Assistant while the first runs opens one next thread`, async ({ harness, page }) => {
    test.setTimeout(120_000);
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{ name: `assistant-handoff-twice-${provider}`, repo: {}, threads: [{ title: 'Ops', provider, assistant: true }] }],
    });
    const [first] = seed.projects[0].threadIds;
    const cwd = await assistantHome(harness, first);
    await setScenario(harness, cwd, postsScenario({ name: `assistant-handoff-twice-${provider}`, provider, posts: ['Picked up.'], afterTurns: 'repeatLast', echoUserMessage: true }));
    const turn = awaitTurnCompleted(harness, first);
    await harness.send(first, 'hello');
    await turn;
    // The calls the page makes, read off its socket: the second click's
    // would be answered with the same thread, and the wire is the record
    // that it never went.
    const startNext = methodIdByName('StartNextAssistantThread');
    let calls = 0;
    page.on('websocket', (ws) => {
      ws.on('framesent', (frame) => {
        const sent = JSON.parse(String(frame.payload)) as { type?: string; methodId?: number };
        if (sent.type === 'rpc' && sent.methodId === startNext) calls++;
      });
    });
    await harness.open(page);
    // Both clicks in one task, so the second lands while the first call is
    // in flight.
    await row(page, first).hover();
    await row(page, first).getByTestId('thread-row-next-thread').evaluate((button: HTMLElement) => {
      button.click();
      button.click();
    });
    const second = await nextThread(harness);
    expect((await threadRows(harness)).filter((r) => r.title === 'Ops').map((r) => r.id).sort()).toEqual([first, second].sort());
    expect((await harness.rpc<{ threadId: string }>('GetStandingAgent', first)).threadId).toBe(first);
    expect(calls).toBe(1);
    expect(await page.getByTestId('toast').count()).toBe(0);
  });
}
