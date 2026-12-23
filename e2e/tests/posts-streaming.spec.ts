// A post read while the model writes it, on both mock providers. The app
// reads the tags, so the page is sent only text and which rows are posts:
// a post's words show before its closing tag arrives, no part of a tag is
// ever in the page, and text after a post folds into a run only once there
// is some. The turn holds two posts in one message and a third after a tool
// call, in the order written. A dropped connection, and a reload, both while
// a post is open, keep what was read and take in the rest of the same post.
import type { Page, WebSocketRoute } from '@playwright/test';

import { expect, test, type SeedResult } from './fixtures.js';
import { assistantRow } from './sidebar-sections-helpers.js';
import { advanceGate, awaitGate, setScenario, threadToolsScenario } from './thread-tools-helpers.js';
import type { HarnessApp } from '../src/harness.js';

const SCRATCH = 'Reading the board first.';
const OPENING = 'The board is clear.';
const MIDDLE = 'Two cards moved to Done.';
const CLOSING = 'Nothing is blocked.';
const BETWEEN = 'Checking the backlog as well.';
const SECOND = 'The backlog has one new card.';
const THIRD = 'I put that card in Doing.';

/** Any part of a post tag in the page's text; the prose here has no `<` and no "ao:". */
const TAG_PART = String.raw`<|ao:|needs=`;

/** Records every timeline text that ever holds part of a tag, across reloads. */
async function watchForTags(page: Page): Promise<() => Promise<string[]>> {
  const seen: string[] = [];
  await page.exposeFunction('recordTagText', (text: string) => { seen.push(text); });
  await page.addInitScript((pattern) => {
    const tag = new RegExp(pattern);
    const record = (window as unknown as { recordTagText: (text: string) => void }).recordTagText;
    new MutationObserver(() => {
      const text = document.querySelector('[data-testid="message-timeline-scroll"]')?.textContent ?? '';
      if (tag.test(text)) record(text);
    }).observe(document, { childList: true, subtree: true, characterData: true });
  }, TAG_PART);
  return async () => {
    // Barrier: observer callbacks run before a later task's evaluate returns.
    await page.evaluate(() => new Promise((resolve) => { requestAnimationFrame(() => resolve(undefined)); }));
    return seen;
  };
}

/** Closes the page's connection on demand; the page opens the next one itself. */
async function cuttableConnection(page: Page): Promise<{ cut: () => Promise<void>; opened: () => number }> {
  const sockets: WebSocketRoute[] = [];
  await page.routeWebSocket(/\/ws(?:\?|$)/, (socket) => {
    socket.connectToServer();
    sockets.push(socket);
  });
  return {
    cut: async () => { await sockets[sockets.length - 1].close({ code: 1012, reason: 'cut by the test' }); },
    opened: () => sockets.length,
  };
}

async function assistantIn(harness: HarnessApp, provider: 'claude' | 'codex'): Promise<{ agent: string; home: string }> {
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: `posts-streaming-${provider}`, repo: {},
      threads: [{ title: 'Board assistant', provider, turns: [{ userText: 'Hello', items: [{ kind: 'assistant_text', summary: 'Hi.' }] }] }],
    }],
  });
  const agent = seed.projects[0].threadIds[0];
  const { home } = await harness.rpc<{ home: string }>('HarnessMakeAssistant', agent);
  return { agent, home };
}

for (const provider of ['claude', 'codex'] as const) {
  test(`${provider}: a post shows while it is written, through a reconnect and a reload`, async ({ harness, page }) => {
    test.setTimeout(120_000);
    const { agent, home } = await assistantIn(harness, provider);
    await setScenario(harness, home, threadToolsScenario({
      name: `posts-streaming-${provider}`,
      provider,
      echoUserMessage: true,
      turns: [{
        steps: [
          {
            say: [
              `${SCRATCH}\n<ao:`, { gate: 'half-opened' },
              `post needs="review">\n${OPENING}`, { gate: 'first-words' },
              ` ${MIDDLE}`, { gate: 'reconnected' },
              ` ${CLOSING}\n</ao`, { gate: 'half-closed' },
              ':post>\n', { gate: 'closed' },
              `${BETWEEN}\n<ao:post>\n${SECOND}\n</ao:post>`,
            ],
          },
          { call: { tool: 'thread_status', args: {} } },
        ],
        text: [`<ao:post>\n${THIRD}`, { gate: 'last-open' }, '\n</ao:post>'],
      }],
      afterTurns: 'silent',
    }));
    const tagsSeen = await watchForTags(page);
    const connection = await cuttableConnection(page);
    await harness.open(page);
    await assistantRow(page, agent).click();
    const timeline = page.getByTestId('message-timeline-scroll');
    await expect(timeline.getByText('Hi.')).toBeVisible();
    const runs = timeline.getByTestId('activity-run');
    const attention = async () =>
      (await harness.rpc<{ attention?: { kind: string; reason: string } | null }>('GetThread', agent)).attention ?? null;

    await harness.send(agent, 'how is the board?');
    // The text before the post is a run; the half-written tag is not in it.
    const { mockId } = await awaitGate(harness, 'half-opened', home);
    await expect(runs).toHaveCount(1);

    // ---- The post's first words show with its tag still open, and its
    // needs waits for the closing tag.
    await advanceGate(harness, mockId, 'half-opened');
    await awaitGate(harness, 'first-words', home);
    await expect(timeline.getByText(OPENING)).toBeVisible();
    await expect(runs.getByText(OPENING)).toHaveCount(0);
    expect(await attention()).toBeNull();

    // ---- The connection drops with the post open: it stays, and what the
    // model wrote meanwhile joins the same post.
    const before = connection.opened();
    await connection.cut();
    await advanceGate(harness, mockId, 'first-words');
    await awaitGate(harness, 'reconnected', home);
    await expect.poll(connection.opened).toBeGreaterThan(before);
    await expect(timeline.getByText(`${OPENING} ${MIDDLE}`, { exact: true })).toHaveCount(1);

    // ---- A reload reads the open post from the backend, then follows it.
    await page.reload();
    await expect(timeline.getByText(`${OPENING} ${MIDDLE}`, { exact: true })).toBeVisible();
    await advanceGate(harness, mockId, 'reconnected');
    await awaitGate(harness, 'half-closed', home);
    const whole = `${OPENING} ${MIDDLE} ${CLOSING}`;
    await expect(timeline.getByText(whole, { exact: true })).toBeVisible();
    await expect(runs).toHaveCount(1);

    // ---- The closed post leaves no empty run after it.
    await advanceGate(harness, mockId, 'half-closed');
    await awaitGate(harness, 'closed', home);
    await expect(runs).toHaveCount(1);
    await expect(runs.getByTestId('activity-run-header-counts')).toHaveText('1 note');

    // ---- A second post in the message, a tool call, and a third post that
    // is still open.
    await advanceGate(harness, mockId, 'closed');
    await awaitGate(harness, 'last-open', home);
    await expect(timeline.getByText(SECOND)).toBeVisible();
    await expect(timeline.getByText(THIRD)).toBeVisible();
    await expect(runs).toHaveCount(3);
    // The message closed, so its post's needs is raised while the turn runs.
    await expect.poll(attention).toMatchObject({ kind: 'review' });

    const settled = harness.waitForEvent<{ threadId?: string; quiet?: boolean }>(
      'provider:turn_completed', (data) => data.threadId === agent, 60_000);
    await advanceGate(harness, mockId, 'last-open');
    expect((await settled).quiet ?? false).toBe(false);

    const order = async () => await timeline.evaluate((root, texts) => {
      const all = root.textContent ?? '';
      return texts.map((text) => all.indexOf(text)).every((at, i, list) => at >= 0 && (i === 0 || at > list[i - 1]));
    }, [whole, SECOND, THIRD]);
    await expect.poll(order).toBe(true);
    await expect(runs).toHaveCount(3);
    for (const text of [SCRATCH, BETWEEN]) await expect(timeline.getByText(text)).toHaveCount(0);
    expect(await tagsSeen()).toEqual([]);

    // ---- What a reload reads back is what the page showed.
    await page.reload();
    await expect(timeline.getByText(whole, { exact: true })).toBeVisible();
    await expect.poll(order).toBe(true);
    await expect(runs).toHaveCount(3);
    expect(await tagsSeen()).toEqual([]);
  });
}
