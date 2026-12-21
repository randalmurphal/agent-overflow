// A Stop can be acknowledged without the terminal that normally follows.
// Reload while waiting so the action must survive hydration on every layout.
import { CODEX_STEER_NOT_STEERABLE } from './thread-tools-helpers.js';
import { test, expect } from './fixtures.js';
import { seedAgentThread, startMock, waitForGate } from './agent-visibility-helpers.js';

test('a missing Codex terminal offers session termination only after a grace period', async ({ harness, page, isMobile }) => {
  const started = JSON.stringify({
    jsonrpc: '2.0', method: 'turn/started', params: { threadId: '${THREAD_ID}', turn: { id: '${TURN_ID}' } },
  });
  const received = JSON.stringify({ jsonrpc: '2.0', method: 'item/completed', params: {
  threadId: '${THREAD_ID}', turnId: '${TURN_ID}',
  item: { type: 'userMessage', id: 'input-${TURN}', clientId: '${CLIENT_ID}', content: [{ type: 'text', text: '${USER_INPUT}' }] },
} });

  await harness.rpc('HarnessSetScenario', { scenario: {
    version: 1, name: 'missing-terminal', provider: 'codex',
    codex: { omitInterruptTerminal: true, responses: CODEX_STEER_NOT_STEERABLE },
    turns: [{ steps: [{ emit: { lines: [started, received] } }, { waitSignal: { name: 'answer' } }] }],
    afterTurns: 'silent',
  } });
  const thread = await seedAgentThread(harness, 'missing-terminal', 'Stop awaiting terminal', 'codex');
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  await startMock(harness, thread);
  const sent = 'Hold the terminal';
  await page.getByLabel('Message Input').fill(sent);
  await page.getByRole('button', { name: 'Send message', exact: true }).click();
  await waitForGate(harness, 'answer');
  await page.getByRole('button', { name: 'Interrupt current turn', exact: true }).click();
  const waiting = page.getByText('Stopping… Waiting for the provider to finish.');
  const terminate = page.getByRole('button', { name: 'Terminate session', exact: true });
  await expect(waiting).toBeVisible();
  await expect(terminate).toHaveCount(0);
  // This client optimistically cleared its active turn. A fresh send
  // must still reach the native steer path while the Stop waits.
  const queued = 'Send after the review';
  await page.getByLabel('Message Input').fill(queued);
  await page.getByRole('button', { name: 'Send message', exact: true }).click();
  await expect.poll(async () => (await harness.rpc<{ queueItems: unknown[] }>(
    'GetThreadLiveState', thread,
  )).queueItems.length).toBe(1);
  await page.reload();
  if (isMobile) await page.getByTestId('thread-row').click();
  await expect(waiting).toBeVisible();
  await expect(terminate).toBeVisible({ timeout: 10000 });
  const live = async () => (await harness.rpc<{ activeTurn?: { stopping?: boolean } }>('GetThreadLiveState', thread)).activeTurn;
  expect((await live())?.stopping).toBe(true);
  if (isMobile) await terminate.tap();
  else await terminate.click();
  await expect.poll(live).toBeFalsy();
  await expect(waiting).toHaveCount(0);
  const rows = await harness.items<{ kind: string; summary: string }>(thread, true);
  expect(rows.filter((row) => row.kind === 'user_text' && row.summary === sent)).toHaveLength(1);
  await expect(page.getByLabel('Message Input')).toHaveValue(queued);
  await expect(page.getByRole('button', { name: 'Send message', exact: true })).toBeEnabled();
});
