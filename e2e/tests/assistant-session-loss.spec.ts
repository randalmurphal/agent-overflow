// An assistant whose provider session the provider cleaned up
// (docs/specs/standing-agents.md, "Next thread"), end to end on both mock
// providers.
//
// Coverage: a resume of an assistant's current thread finds the session
// gone (Claude: the transcript file is missing; Codex: thread/resume finds
// no rollout); the app moves the assistant to a new thread on its own; the
// successor's opening block says the provider cleaned up the previous
// thread's session, reaches the provider, and is a member of the
// successor's first posts run, counted in its collapsed header and shown
// once the run is open; the person's message whose send found the session
// gone waits in the successor's composer, not the past thread's, and the
// opening says so; the pane follows to the successor and the previous
// thread is listed in Previous Threads. A plain thread whose
// session is gone is not moved anywhere.
import { existsSync, rmSync } from 'node:fs';
import { join } from 'node:path';

import { test, expect, type SeedResult } from './fixtures.js';
import { expandRunHolding } from './activity-run-helpers.js';
import { captureAgentMessage } from './wake-rows-helpers.js';
import { openPreviousThreads, previousThreadIds } from './sidebar-sections-helpers.js';
import { assistantHome, awaitMockInput, awaitTurnCompleted, plainScenario, postsScenario, setScenario, threadRows, type ProviderName } from './thread-tools-helpers.js';

const NO_ROLLOUT = '{"jsonrpc":"2.0","id":${REQUEST_ID},"error":{"code":-32600,"message":"no rollout found for thread id ${THREAD_ID}"}}';

test.beforeEach(async ({ harness }) => {
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });
});

for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: a session the provider cleaned up moves the assistant to a new thread that says so`, async ({ harness, page }) => {
    test.setTimeout(180_000);
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{ name: `assistant-session-loss-${provider}`, repo: {}, threads: [{ title: 'Ops', provider, assistant: true }] }],
    });
    const [first] = seed.projects[0].threadIds;
    const cwd = await assistantHome(harness, first);
    const scenario = postsScenario({ name: `assistant-session-loss-${provider}`, provider, posts: ['On it.'], afterTurns: 'repeatLast', echoUserMessage: true });
    await setScenario(harness, cwd, scenario);

    // A first turn gives the thread a provider session; the session ends.
    const firstTurn = awaitTurnCompleted(harness, first);
    await harness.send(first, 'Check the board.');
    await firstTurn;
    await harness.stopSession(first);
    const { sessionRef } = await harness.rpc<{ sessionRef: string }>('GetThread', first);
    expect(sessionRef).not.toBe('');

    // The provider cleans the session up.
    if (provider === 'claude') {
      const transcript = join(harness.bootstrap.homeDir!, '.claude', 'projects', 'mock', `${sessionRef}.jsonl`);
      expect(existsSync(transcript), transcript).toBe(true);
      rmSync(transcript);
    } else {
      // The successor starts a new Codex thread; only the resume is refused.
      await setScenario(harness, cwd, { ...scenario, codex: { responses: { 'thread/resume': NO_ROLLOUT } } });
    }

    await harness.open(page);
    await page.locator(`[data-sidebar-thread-id="${first}"]`).click();
    await expect(page.getByTestId('chat-header-title')).toHaveText('Ops');
    const moved = awaitMockInput(harness, { cwd, includes: `The provider cleaned up the session of your previous thread ${first}` });
    await page.getByLabel('Message Input').filter({ visible: true }).fill('Anything new?');
    await page.getByTestId('composer-send').filter({ visible: true }).click();

    const input = (await moved).report.input ?? '';
    expect(input).toContain('You are "Ops", a standing agent.');
    expect(input).toContain("Agent Overflow's history of the previous thread is intact.");
    expect(input).toContain('The message the user was sending when the session was found gone did not reach you; it waits, unsent, in their composer here.');
    expect(input).not.toContain('may not have reached you');

    let second = '';
    await expect
      .poll(async () => {
        second = (await threadRows(harness)).find((row) => row.title === 'Ops' && row.id !== first)?.id ?? '';
        return second;
      })
      .not.toBe('');
    expect((await harness.rpc<{ threadId: string }>('GetStandingAgent', second)).threadId).toBe(second);
    expect(await harness.rpc('GetStandingAgent', first)).toBeNull();

    // The message waits in the successor's composer, and only there.
    await expect(page.getByTestId('toast-message')).toContainText('your message is waiting in that thread');
    await expect(page.getByLabel('Message Input').filter({ visible: true })).toHaveValue('Anything new?');
    await expect.poll(async () => (await harness.rpc<{ content: string }>('GetDraft', second)).content).toBe('Anything new?');
    expect((await harness.rpc<{ content: string }>('GetDraft', first)).content).toBe('');

    // The pane follows; the opening row says why, as a member of the first
    // turn's posts run: counted in its collapsed header, and shown once the
    // run is open. The previous thread is done.
    const opening = page.locator('[data-testid="agent-message-row"][data-agent-message-kind="handoff"]');
    await expandRunHolding(page, opening, '1 Thread post, 1 agent message');
    await expect(opening.getByTestId('agent-message-sender')).toHaveText('Agent Overflow');
    await expect(opening.getByTestId('agent-message-first-line')).toContainText('You are "Ops", a standing agent.');
    await expect(page.locator(`[data-sidebar-agent][data-sidebar-thread-id="${second}"]`)).toBeVisible();
    await captureAgentMessage(page, `${provider}-assistant-session-lost.png`, opening);
    expect(await previousThreadIds(await openPreviousThreads(page, 'desktop', second))).toEqual([first]);
  });
}

test('a plain thread whose session is gone stays where it is', async ({ harness }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'plain-session-loss', repo: {}, threads: [{ title: 'Plain', provider: 'claude' }] }],
  });
  const { path: cwd, threadIds } = seed.projects[0];
  const [thread] = threadIds;
  await setScenario(harness, cwd, plainScenario({ name: 'plain-session-loss', provider: 'claude', texts: ['On it.'], afterTurns: 'repeatLast', echoUserMessage: true }));
  const firstTurn = awaitTurnCompleted(harness, thread);
  await harness.send(thread, 'Check the board.');
  await firstTurn;
  await harness.stopSession(thread);
  const { sessionRef } = await harness.rpc<{ sessionRef: string }>('GetThread', thread);
  rmSync(join(harness.bootstrap.homeDir!, '.claude', 'projects', 'mock', `${sessionRef}.jsonl`));

  const next = awaitTurnCompleted(harness, thread);
  await harness.send(thread, 'Anything new?');
  await next;
  expect((await threadRows(harness)).filter((row) => row.title === 'Plain').map((row) => row.id)).toEqual([thread]);
});
