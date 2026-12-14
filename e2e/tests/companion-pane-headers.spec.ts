// A thread companion beside its source pane on a 1280px screen, on both mock
// providers
// (docs/specs/standing-agents.md, "Agents segment"; docs/specs/side-chat.md):
// an agent thread companion and a side chat each open as a pane like any
// other, with the same minimum width as their source, and both pane headers
// keep their titles readable: a long title truncates with an ellipsis at an
// 8rem floor, and nothing in the header overflows the pane.
import type { Locator } from '@playwright/test';
import { test, expect, type SeedResult } from './fixtures.js';
import { captureAgentMessage } from './wake-rows-helpers.js';
import { agentRow, openAgents, seedLeadWithWorker } from './agents-tray-helpers.js';
import { awaitTurnCompleted, plainScenario, setScenario, type ProviderName } from './thread-tools-helpers.js';
import { LEAD, WORKER, expectHeadersShareTheWidth, expectPanesShareTheMinimum, pane } from './companion-pane-headers-helpers.js';

const CRUMB_CAP_PX = 224; // 14rem

async function expectProject(pane: Locator, name: string) {
  const crumb = pane.getByTestId('chat-header-project');
  await expect(crumb).toHaveText(name);
  await expect(crumb).toBeVisible();
  const shown = await crumb.evaluate((el) => {
    const label = el.querySelector('span')!;
    return {
      labelWidth: label.clientWidth,
      whole: label.scrollWidth <= label.clientWidth,
      ellipsis: getComputedStyle(label).textOverflow === 'ellipsis',
      width: el.getBoundingClientRect().width,
      density: el.closest('[data-density]')?.getAttribute('data-density'),
    };
  });
  expect(shown.labelWidth, 'the project keeps a readable prefix').toBeGreaterThanOrEqual(40);
  if (!shown.whole) {
    expect(shown.ellipsis).toBe(true);
    if (shown.width < CRUMB_CAP_PX - 1) {
      expect(shown.density, 'only the tightest layout can shorten the project below its cap').toBe('icon');
    }
  }
}

for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: an agent thread companion is as wide as any pane at 1280 with both titles readable`, async ({ harness, page }) => {
    test.setTimeout(120_000);
    const { token } = await seedLeadWithWorker(harness, { tag: `companion-headers-${provider}`, provider, lead: LEAD, worker: WORKER });
    await page.setViewportSize({ width: 1280, height: 720 });
    await harness.open(page);
    await openAgents(page, LEAD);
    await agentRow(page, token).getByTestId('agent-tray-row-open').click();
    await expect(pane(page, 'agent-thread').getByTestId('chat-header-title')).toHaveText(WORKER);

    await expectPanesShareTheMinimum(page);
    const assistant = pane(page, 'thread');
    const worker = pane(page, 'agent-thread');
    await expect(assistant.getByTestId('chat-header-project')).toHaveCount(0);
    await expectProject(worker, `companion-headers-${provider}-worker`);
    await expectHeadersShareTheWidth([assistant, worker]);
    // Two panes at the minimum are wider than the strip here: the companion is
    // the one revealed.
    await captureAgentMessage(page, `${provider}-companion-headers-1280.png`, pane(page, 'agent-thread'));
  });

  test(`${provider}: a side chat is as wide as any pane at 1280 with both titles readable`, async ({ harness, page }) => {
    test.setTimeout(120_000);
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{ name: `side-chat-headers-${provider}`, repo: {}, threads: [{ title: LEAD, provider, turns: [{ userText: 'start the migration', items: [{ kind: 'assistant_text', summary: 'Started.' }] }] }] }],
    });
    const { path: cwd, threadIds } = seed.projects[0];
    await setScenario(harness, cwd, plainScenario({ name: `side-chat-headers-${provider}`, provider, texts: ['Noted.'], afterTurns: 'repeatLast', echoUserMessage: true }));
    await page.setViewportSize({ width: 1280, height: 720 });
    await harness.open(page);
    await page.locator(`[data-sidebar-thread-id="${threadIds[0]}"]`).click();
    const source = pane(page, 'thread');
    const turn = awaitTurnCompleted(harness, threadIds[0]);
    await source.getByLabel('Message Input').fill('What is next?');
    await source.getByTestId('composer-send').click();
    await turn;
    await source.getByLabel('Message Input').fill('/side-chat');
    await source.getByTestId('composer-send').click();
    await expect(pane(page, 'side-chat')).toHaveCount(1);
    await expect(pane(page, 'side-chat').getByTestId('side-chat-preparing')).toHaveCount(0);
    await expect(pane(page, 'side-chat').getByTestId('chat-header-title')).toContainText('Side chat');

    await expectPanesShareTheMinimum(page);
    const side = pane(page, 'side-chat');
    await expectProject(source, `side-chat-headers-${provider}`);
    await expectProject(side, `side-chat-headers-${provider}`);
    await expectHeadersShareTheWidth([source, side]);
    await captureAgentMessage(page, `${provider}-side-chat-headers-1280.png`, pane(page, 'side-chat'));
  });
}
