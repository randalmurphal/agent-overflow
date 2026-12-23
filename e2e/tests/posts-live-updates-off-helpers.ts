// Shared by the desktop and compact runs of one behavior
// (posts-live-updates-off.spec.ts, compact-posts-live-updates-off.spec.ts):
// with live updates off, a post that closed shows whole while its message
// goes on, and the paragraphs of the next post never show before it, live
// and on a page loaded meanwhile.
import type { Page } from '@playwright/test';

import { setClientPreferences } from './client-preferences-helpers.js';
import { expect, type SeedResult } from './fixtures.js';
import { advanceGate, awaitGate, setScenario, threadToolsScenario } from './thread-tools-helpers.js';
import type { HarnessApp } from '../src/harness.js';

const FIRST = 'The board is clear.';
const PARAGRAPH = 'The backlog has one new card.';
const HALF = 'I will put it';
const REST = 'in Doing.';

/** `openThread` opens the assistant's thread on screen, as its layout does. */
export async function readPostsWithLiveUpdatesOff(
  harness: HarnessApp,
  page: Page,
  openThread: (agent: string) => Promise<void>,
): Promise<void> {
  await setClientPreferences(harness, { streamingEnabled: false });
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: 'posts-live-updates-off', repo: {},
      threads: [{ title: 'Board assistant', provider: 'claude', turns: [{ userText: 'Hello', items: [{ kind: 'assistant_text', summary: 'Hi.' }] }] }],
    }],
  });
  const agent = seed.projects[0].threadIds[0];
  const { home } = await harness.rpc<{ home: string }>('HarnessMakeAssistant', agent);
  await setScenario(harness, home, threadToolsScenario({
    name: 'posts-live-updates-off',
    provider: 'claude',
    echoUserMessage: true,
    turns: [{
      steps: [],
      text: [
        `<ao:post>\n${FIRST}`, { gate: 'first-open' },
        `\n</ao:post>\n<ao:post>\n${PARAGRAPH}\n\n${HALF}`, { gate: 'second-open' },
        ` ${REST}\n</ao:post>`,
      ],
    }],
    afterTurns: 'silent',
  }));
  await harness.open(page);
  await openThread(agent);
  const timeline = page.getByTestId('message-timeline-scroll');
  await expect(timeline.getByText('Hi.')).toBeVisible();

  await harness.send(agent, 'how is the board?');
  const { mockId } = await awaitGate(harness, 'first-open', home);
  // The barrier: the open post's row is on the page, its one line is not.
  await expect(timeline.getByTestId('assistant-message-body')).toHaveCount(2);
  await expect(timeline.getByText(FIRST)).toHaveCount(0);

  await advanceGate(harness, mockId, 'first-open');
  await awaitGate(harness, 'second-open', home);
  const expectFirstPostWhole = async () => {
    await expect(timeline.getByText(PARAGRAPH)).toBeVisible();
    // One read of the page: the paragraph never stands without the post before it.
    const text = await timeline.evaluate((root) => root.textContent ?? '');
    expect(text.indexOf(FIRST)).toBeGreaterThanOrEqual(0);
    expect(text.indexOf(FIRST)).toBeLessThan(text.indexOf(PARAGRAPH));
    expect(text).not.toContain(HALF);
  };
  await expectFirstPostWhole();
  // A page that loads while the message streams shows the same.
  await page.reload();
  await openThread(agent);
  await expectFirstPostWhole();

  await advanceGate(harness, mockId, 'second-open');
  await expect(timeline.getByText(`${HALF} ${REST}`)).toBeVisible();
  await expect(timeline.getByText(FIRST)).toHaveCount(1);
}
