// New Thread, Same Assistant under the compact layout, on both mock providers
// (docs/specs/standing-agents.md, "Next thread"): the sidebar row's button
// shows at rest and fits the phone, a tap opens the assistant's next thread
// on the thread screen, whose first send moves the assistant there with the handoff block naming
// the previous thread, and the thread header's button opens one on the
// thread screen, where the person writes the first message.
import { test, expect, type SeedResult } from './fixtures.js';
import type { HarnessApp } from '../src/harness.js';
import { captureAgentMessage } from './wake-rows-helpers.js';
import { openPreviousThreads, previousThreadIds } from './sidebar-sections-helpers.js';
import { assistantHome, awaitMockInput, plainScenario, setScenario, threadRows, type ProviderName } from './thread-tools-helpers.js';

test.beforeEach(async ({ harness }) => {
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });
});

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

for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: compact: the row and header buttons move the assistant to a new thread`, async ({ harness, page }) => {
    test.setTimeout(120_000);
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{ name: `compact-assistant-handoff-${provider}`, repo: {}, threads: [{ title: 'Ops', provider, assistant: true, turns: [{ userText: 'hi', items: [{ kind: 'assistant_text', summary: 'ready' }] }] }] }],
    });
    const [first] = seed.projects[0].threadIds;
    const cwd = await assistantHome(harness, first);
    await setScenario(harness, cwd, plainScenario({ name: `compact-assistant-handoff-${provider}`, provider, texts: ['Picked up.'], afterTurns: 'repeatLast', echoUserMessage: true }));

    await harness.open(page);
    const width = page.viewportSize()!.width;
    const firstRow = page.locator(`[data-sidebar-thread-id="${first}"]`);
    const button = firstRow.getByTestId('thread-row-next-thread');
    await expect(button).toBeVisible();
    const box = (await button.boundingBox())!;
    expect(box.x + box.width).toBeLessThanOrEqual(width);
    expect(box.width).toBeGreaterThanOrEqual(32);
    await captureAgentMessage(page, `${provider}-compact-assistant-row-next-thread.png`, firstRow);

    // ---- From the row: the tap opens the next thread on the thread
    // screen, and its first send makes it the assistant's row and the old
    // thread a previous one.
    await button.tap();
    const second = await nextThread(harness);
    await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'thread');
    await expect(page.locator('[data-ui-surface="chat"]').filter({ visible: true })).toHaveAttribute('data-thread-id', second);
    const fromRow = awaitMockInput(harness, { cwd, includes: `The user replaced your previous thread ${first} with this one` });
    await harness.send(second, 'Carry on.');
    await fromRow;
    await page.getByTestId('compact-back').filter({ visible: true }).tap();
    await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'list');
    await expect(page.locator(`[data-sidebar-agent][data-sidebar-thread-id="${second}"]`)).toBeVisible();
    await expect(firstRow).toHaveCount(0);
    const previous = await openPreviousThreads(page, 'compact', second);
    expect(await previousThreadIds(previous)).toEqual([first]);
    await captureAgentMessage(page, `${provider}-compact-assistant-previous-threads.png`, previous);
    await page.getByTestId('previous-threads-close').tap();
    await expect(previous).toHaveCount(0);

    // ---- From the thread header.
    await page.locator(`[data-sidebar-thread-id="${second}"]`).click();
    await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'thread');
    await expect(page.getByTestId('chat-header-title')).toHaveText('Ops');
    const header = page.getByTestId('chat-header-next-thread').filter({ visible: true });
    await expect(header).toBeInViewport({ ratio: 1 });
    await captureAgentMessage(page, `${provider}-compact-assistant-header-next-thread.png`, page.getByTestId('chat-header-title-row'));
    await header.tap();
    // The thread screen shows the next thread with an empty composer.
    const third = await nextThread(harness);
    expect(third).not.toBe(first);
    const input = page.getByRole('textbox', { name: 'Message Input', exact: true }).filter({ visible: true });
    await expect(input).toHaveValue('');
    const typed = 'What changed?';
    const fromHeader = awaitMockInput(harness, { cwd, includes: `The user replaced your previous thread ${second} with this one` });
    await input.fill(typed);
    await page.getByTestId('composer-send').filter({ visible: true }).tap();
    expect(((await fromHeader).report.input ?? '').endsWith(`\n\n---\n\n${typed}`), 'the block leads, then the person\'s text').toBe(true);
    // The timeline shows the person's text, not the block.
    await expect(page.getByText(typed, { exact: true })).toBeVisible();
    await expect(page.locator('[data-testid="agent-message-row"][data-agent-message-kind="handoff"]')).toHaveCount(0);
    await captureAgentMessage(page, `${provider}-compact-assistant-handoff.png`, page.getByTestId('composer-root').filter({ visible: true }).first());
    expect((await harness.rpc<{ threadId: string }>('GetStandingAgent', third)).threadId).toBe(third);
  });
}
