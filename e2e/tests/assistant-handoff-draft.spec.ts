// New Thread, Same Assistant with unsent text in the assistant's composer,
// on both mock providers (docs/specs/standing-agents.md, "Next thread"): the
// pane opens the next thread with an empty composer and the text stays in
// the assistant's thread until the first send there moves the assistant;
// then the next thread's composer shows the text, which its draft holds and
// the past thread's no longer does.
import { test, expect, type SeedResult } from './fixtures.js';
import { captureAgentMessage } from './wake-rows-helpers.js';
import { assistantHome, awaitMockInput, awaitTurnCompleted, plainScenario, setScenario, threadRows, type ProviderName } from './thread-tools-helpers.js';

test.beforeEach(async ({ harness }) => {
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });
});

for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: unsent text in the composer follows the assistant at the next thread's first send`, async ({ harness, page }) => {
    test.setTimeout(120_000);
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{ name: `assistant-handoff-draft-${provider}`, repo: {}, threads: [{ title: 'Ops', provider, assistant: true }] }],
    });
    const [first] = seed.projects[0].threadIds;
    const cwd = await assistantHome(harness, first);
    await setScenario(harness, cwd, plainScenario({ name: `assistant-handoff-draft-${provider}`, provider, texts: ['Picked up.'], afterTurns: 'repeatLast', echoUserMessage: true }));
    const turn = awaitTurnCompleted(harness, first);
    await harness.send(first, 'hello');
    await turn;
    await harness.open(page);
    await page.locator(`[data-sidebar-thread-id="${first}"]`).click();
    const input = page.getByRole('textbox', { name: 'Message Input', exact: true });
    await input.click();
    await page.keyboard.type('half-typed note');
    await page.getByTestId('chat-header-next-thread').filter({ visible: true }).click();

    let second = '';
    await expect.poll(async () => {
      second = (await threadRows(harness)).find((row) => row.nextOfAgentId && !row.archived)?.id ?? '';
      return second;
    }).not.toBe('');
    await expect(input).toHaveValue('');
    await expect.poll(async () => (await harness.rpc<{ content: string }>('GetDraft', first)).content).toBe('half-typed note');

    const handedOff = awaitMockInput(harness, { cwd, includes: `The user replaced your previous thread ${first} with this one` });
    await input.fill('First words here.');
    await page.getByTestId('composer-send').click();
    await handedOff;
    await expect(input).toHaveValue('half-typed note');
    await expect.poll(async () => (await harness.rpc<{ content: string }>('GetDraft', second)).content).toBe('half-typed note');
    expect((await harness.rpc<{ content: string }>('GetDraft', first)).content).toBe('');
    await captureAgentMessage(page, `${provider}-assistant-handoff-draft.png`, page.getByTestId('composer-root').first());
  });
}
