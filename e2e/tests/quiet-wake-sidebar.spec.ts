// What a loop's turn does to the sidebar (docs/specs/standing-agents.md,
// "Attention" and "Wake supervisor"), on both providers. A loop turn of an
// ordinary thread, or one a one-shot reminder starts, ends like any turn:
// its wake message is not the thread's activity, and at the turn's end the
// thread's activity moves and its row is marked unread and Completed,
// above the read rows. An assistant's posts thread whose loop turn ends with
// thread_quiet leaves its row where it was, read, and with no status. A
// post with needs shows the flag's kind and the post's first line on the
// row; opening the thread clears it the way it clears a completion. A
// flagged assistant's row stacks the flag's line above its state and
// projects lines without overlap.
import type { Locator, Page } from '@playwright/test';
import { expect, test, type SeedResult } from './fixtures.js';
import { awaitSidebarSettled, wakeLoopNow } from './wake-rows-helpers.js';
import { countInputs } from './standing-agent-wake-helpers.js';
import { assistantRow, assistantShell, rowIn, rowStates } from './sidebar-sections-helpers.js';
import {
  advanceGate,
  awaitGate,
  awaitToolAnswer,
  awaitTurnCompleted,
  expectOutputTaken,
  setScenario,
  threadToolsScenario,
  type ProviderName,
} from './thread-tools-helpers.js';
import type { HarnessApp } from '../src/harness.js';
import { screenshot } from '../src/screenshot.js';

test.beforeEach(async ({ harness }) => {
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });
});

/**
 * Opens the page on `elsewhere`, a thread that is neither of the threads
 * under test, so neither is read by being on screen, and returns the
 * barrier: once it returns, the page has applied everything sent before it.
 */
async function watchFromElsewhere(harness: HarnessApp, page: Page, elsewhere: string): Promise<() => Promise<void>> {
  await harness.open(page);
  await rowIn(page, elsewhere).click();
  await expect(page.getByTestId('message-timeline-scroll')).toBeVisible();
  let renames = 0;
  return async () => {
    const title = `Elsewhere ${++renames}`;
    await harness.rpc('RenameThread', elsewhere, title);
    await expect(rowIn(page, elsewhere)).toContainText(title);
  };
}

const elsewhereProject = (provider: ProviderName) => ({
  name: `quiet-wake-elsewhere-${provider}`, repo: {},
  threads: [{ title: 'Elsewhere', provider: 'claude', turns: [{ userText: 'Hello', items: [{ kind: 'assistant_text', summary: 'Hi.' }] }] }],
});

/** How a thread schedules a wake for itself, and fires it now. */
const SCHEDULED = {
  loop: {
    args: { label: 'tick', note: 'look at the board', every_seconds: 3600 },
    fired: 'Loop "tick" fired.',
    fire: (harness: HarnessApp, thread: string) => wakeLoopNow(harness, thread, 'tick'),
  },
  'one-shot reminder': {
    args: { note: 'look at the board', after_seconds: 3600 },
    fired: 'look at the board',
    fire: async (harness: HarnessApp, thread: string) => {
      const rows = (await harness.rpc<{ rows: { id: string; kind: string }[] }>('ListThreadWakes', thread)).rows;
      const reminder = rows.find((row) => row.kind === 'reminder');
      expect(reminder, 'the reminder is armed').toBeDefined();
      await harness.rpc('WakeThreadWakeNow', thread, 'reminder', reminder!.id);
    },
  },
} as const;

for (const provider of ['claude', 'codex'] as const) {
  for (const kind of ['loop', 'one-shot reminder'] as const) {
    test(`${provider}: an ordinary thread's ${kind} turn is its activity and marks its row only at its end`, async ({ harness, page }) => {
      test.setTimeout(120_000);
      const scheduled = SCHEDULED[kind];
      const tag = `${kind === 'loop' ? 'loop' : 'reminder'}-turn-${provider}`;
      const seed = await harness.rpc<SeedResult>('HarnessSeed', {
        projects: [
          { name: tag, repo: {}, threads: [{ title: 'Ticker', provider }, { title: 'Neighbor', provider }] },
          elsewhereProject(provider),
        ],
      });
      const [tickerP, elsewhereP] = seed.projects;
      const [ticker, neighbor] = tickerP.threadIds;
      // Both threads run in the project's directory, so both run this
      // scenario from its first turn; only the ticker goes past it.
      await setScenario(harness, tickerP.path, threadToolsScenario({
        name: tag,
        provider,
        echoUserMessage: true,
        turns: [
          { text: 'Hello.' },
          {
            steps: [{ call: { tool: 'thread_remind', args: scheduled.args } }],
            text: 'Watching.',
          },
          { steps: [{ gate: 'wake' }], text: 'Two new cards on the board.' },
        ],
        afterTurns: 'silent',
      }));

      // The ticker registers its loop, then the neighbor talks last, so it
      // lists above the ticker. The user has read both.
      await harness.send(ticker, 'hi');
      await awaitTurnCompleted(harness, ticker);
      await harness.send(ticker, 'watch the board');
      const loop = await awaitToolAnswer(harness, { tool: 'thread_remind', cwd: tickerP.path, timeoutMs: 60_000 });
      expect(loop.isError, loop.text).toBe(false);
      await awaitTurnCompleted(harness, ticker);
      await harness.send(neighbor, 'hi');
      await awaitTurnCompleted(harness, neighbor);
      await harness.rpc('MarkThreadsRead', [ticker, neighbor]);

      const caughtUp = await watchFromElsewhere(harness, page, elsewhereP.threadIds[0]);
      const before = await rowStates(page, [ticker, neighbor]);
      expect(before[neighbor].index).toBeLessThan(before[ticker].index);
      expect(before[ticker]).toMatchObject({ bold: false, status: null, attention: null });

      // ---- The wake's message is not the thread's activity. (A running row
      // lists above the idle ones whatever its activity.)
      const activity = async () => (await harness.rpc<{ updatedAt: number }>('GetThread', ticker)).updatedAt;
      const restedAt = await activity();
      await scheduled.fire(harness, ticker);
      const { mockId } = await awaitGate(harness, 'wake', tickerP.path);
      expect(countInputs(harness, tickerP.path, scheduled.fired)).toBe(1);
      await caughtUp();
      expect((await rowStates(page, [ticker]))[ticker]).toMatchObject({ bold: false, status: 'Working', attention: null });
      expect(await activity()).toBe(restedAt);

      // ---- Its end is the thread's activity, unread and Completed.
      const ended = harness.waitForEvent<{ threadId?: string; quiet?: boolean }>(
        'provider:turn_completed', (data) => data.threadId === ticker, 60_000);
      await advanceGate(harness, mockId, 'wake');
      expect((await ended).quiet ?? false).toBe(false);
      expect(await activity()).toBeGreaterThan(restedAt);
      await caughtUp();
      const after = await rowStates(page, [ticker, neighbor]);
      expect(after[ticker]).toMatchObject({ bold: true, status: 'Completed', attention: null });
      expect(after[ticker].index).toBeLessThan(after[neighbor].index);
      expect(after[neighbor]).toMatchObject({ bold: false, status: null, attention: null });
    });
  }

  test(`${provider}: an assistant's quiet loop turn leaves the sidebar as it was, and a post's needs shows its kind and reason`, async ({ harness, page }) => {
    test.setTimeout(120_000);
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [
        { name: `quiet-wake-${provider}`, repo: {}, threads: [{ title: 'Ticker', provider }, { title: 'Neighbor', provider }] },
        elsewhereProject(provider),
      ],
    });
    const [agentsP, elsewhereP] = seed.projects;
    const [ticker, neighbor] = agentsP.threadIds;
    const tickerHome = (await harness.rpc<{ home: string }>('HarnessMakeAssistant', ticker)).home;
    const neighborHome = (await harness.rpc<{ home: string }>('HarnessMakeAssistant', neighbor)).home;
    const reason = 'The release notes are ready for you';
    await setScenario(harness, tickerHome, threadToolsScenario({
      name: `quiet-wake-${provider}`,
      provider,
      echoUserMessage: true,
      turns: [
        {
          steps: [
            { call: { tool: 'thread_remind', args: { label: 'tick', note: 'look at the board', every_seconds: 3600 } } },
            { call: { tool: 'thread_post', args: { text: 'Watching the board.' } } },
          ],
        },
        { steps: [{ call: { tool: 'thread_quiet' } }], text: 'Nothing new on the board.' },
        { steps: [{ call: { tool: 'thread_post', args: { text: `${reason}\nThey cover the last two weeks.`, needs: 'review' } } }] },
      ],
      afterTurns: 'silent',
    }));
    await setScenario(harness, neighborHome, threadToolsScenario({
      name: `quiet-wake-neighbor-${provider}`,
      provider,
      echoUserMessage: true,
      turns: [{ steps: [{ call: { tool: 'thread_post', args: { text: 'Hi.' } } }] }],
      afterTurns: 'silent',
    }));

    // The ticker registers its loop, then the neighbor talks last, so it
    // lists above the ticker. The user has read both.
    await harness.send(ticker, 'watch the board');
    const loop = await awaitToolAnswer(harness, { tool: 'thread_remind', cwd: tickerHome, timeoutMs: 60_000 });
    expect(loop.isError, loop.text).toBe(false);
    await expectOutputTaken(harness, { cwd: tickerHome });
    await awaitTurnCompleted(harness, ticker);
    await harness.send(neighbor, 'hi');
    await expectOutputTaken(harness, { cwd: neighborHome });
    await awaitTurnCompleted(harness, neighbor);
    await harness.rpc('MarkThreadsRead', [ticker, neighbor]);

    const caughtUp = await watchFromElsewhere(harness, page, elsewhereP.threadIds[0]);
    const before = await rowStates(page, [ticker, neighbor]);
    expect(before[neighbor].index).toBeLessThan(before[ticker].index);
    expect(before[ticker]).toMatchObject({ bold: false, status: null, attention: null });

    // ---- A loop turn that ends quiet changes nothing the sidebar shows.
    await wakeLoopNow(harness, ticker, 'tick');
    await expectOutputTaken(harness, { cwd: tickerHome, tool: 'thread_quiet' });
    await harness.waitForEvent<{ threadId?: string; quiet?: boolean }>(
      'provider:turn_completed', (data) => data.threadId === ticker && data.quiet === true, 60_000);
    await caughtUp();
    expect(await rowStates(page, [ticker, neighbor])).toEqual(before);

    // ---- A loop turn that posts with needs review lifts the row and marks it.
    await wakeLoopNow(harness, ticker, 'tick');
    await expectOutputTaken(harness, { cwd: tickerHome });
    await awaitTurnCompleted(harness, ticker);
    await caughtUp();
    const row = assistantShell(page, ticker);
    await expect(row.getByTestId('thread-row-attention')).toHaveAttribute('data-kind', 'review');
    await expect(row.getByTestId('thread-row-attention-reason')).toHaveText(reason);
    const flagged = await rowStates(page, [ticker, neighbor]);
    expect(flagged[ticker]).toEqual({
      index: flagged[ticker].index,
      bold: true,
      status: `Ready for your review: ${reason}`,
      attention: { kind: 'review', reason },
    });
    expect(flagged[ticker].index).toBeLessThan(flagged[neighbor].index);
    expect(flagged[neighbor]).toMatchObject({ bold: false, status: null, attention: null });
    await screenshot(row, { path: test.info().outputPath(`${provider}-attention-row.png`) });

    // ---- Opening the thread reads the flag.
    await assistantRow(page, ticker).click();
    await expect(row.getByTestId('thread-row-attention')).toHaveCount(0);
    await expect.poll(async () => (await rowStates(page, [ticker]))[ticker]).toMatchObject({ bold: false, status: null, attention: null });
    // The read reaches the backend after the row clears.
    await expect.poll(async () => {
      const read = await harness.rpc<{ attention?: { at: number } | null; lastReadAt?: number | null }>('GetThread', ticker);
      return read.attention != null && (read.lastReadAt ?? 0) >= read.attention.at;
    }, { message: 'the read covers the flag, which stays on the row' }).toBe(true);
  });
}

// The lines under a row each tuck under the one above by the same small
// overlap, whichever of them are present, so none covers another's text.
test('a flagged assistant row stacks its lines without covering one another', async ({ harness, page }) => {
  test.setTimeout(120_000);
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: 'flagged-card', repo: {},
      threads: [{ title: 'Board agent', turns: [{ userText: 'hi', items: [{ kind: 'assistant_text', summary: 'ready' }] }] }],
    }],
  });
  const agent = seed.projects[0].threadIds[0];
  const { home } = await harness.rpc<{ home: string }>('HarnessMakeAssistant', agent);
  await setScenario(harness, home, threadToolsScenario({
    name: 'flagged-card',
    provider: 'claude',
    turns: [{
      steps: [
        { call: { tool: 'thread_remind', args: { label: 'board', note: 'look at the board', every_seconds: 3600 } } },
        { call: { tool: 'thread_post', args: { text: 'The board API keeps timing out', needs: 'problem' } } },
      ],
    }],
    afterTurns: 'silent',
  }));
  await harness.send(agent, 'watch the board');
  const flagged = await awaitToolAnswer(harness, { tool: 'thread_post', cwd: home, timeoutMs: 60_000 });
  expect(flagged.isError, flagged.text).toBe(false);
  await awaitTurnCompleted(harness, agent);

  await harness.open(page);
  await awaitSidebarSettled(page);
  const card = assistantShell(page, agent);
  const lines = ['thread-row-attention', 'thread-row-agent-state', 'thread-row-agent-projects'].map((id) => card.getByTestId(id));
  for (const line of lines) await expect(line).toBeVisible();
  const box = async (target: Locator) => (await target.boundingBox())!;
  let above = await box(assistantRow(page, agent));
  // The first line tucks 6px under the row's own padding; each later one
  // 2px under the line above it.
  let tuck = 6;
  for (const line of lines) {
    const next = await box(line);
    expect(next.y, await line.getAttribute('data-testid') ?? '').toBeGreaterThanOrEqual(above.y + above.height - tuck - 0.5);
    above = next;
    tuck = 2;
  }
  await screenshot(card, { path: test.info().outputPath('flagged-card.png') });
});
