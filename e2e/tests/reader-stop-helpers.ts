import type { Locator, Page } from '@playwright/test';
import type { HarnessApp } from '../src/harness.js';
import { waitForBottomArrival, waitForScrollSettle, waitForWebFonts } from '../src/scroll.js';
import { expect, type SeedResult } from './fixtures.js';
import {
  RESULT_LINE,
  advance,
  claudeScenario,
  emit,
  finishTextLines,
  openTextLines,
  startMock,
  waitForGate,
} from './agent-visibility-helpers.js';

const MESSAGE_ID = 'reader-stop-live';
const CHUNKS = 3;
const OPENING_TAIL = '\n\nStreamed paragraph 0.';

function paragraph(i: number): string {
  return `\n\nStreamed paragraph ${i}. ${'More output arrives while the reader looks back. '.repeat(6)}`;
}

/** The first delta of `finishTextLines`: one more piece of a block still streaming. */
function deltaLine(text: string): string {
  return finishTextLines(MESSAGE_ID, text, text)[0];
}

export interface StreamingReader {
  scroll: Locator;
  distance(): Promise<number>;
  /** Streams the remaining chunks and ends the turn, checking after each
   * that the reader's position holds. */
  streamRestAndExpectHeld(): Promise<void>;
}

/**
 * Opens a thread with scrollable history whose live turn holds a streaming
 * assistant message between gated chunks, and waits until the timeline
 * follows it at the bottom.
 */
export async function openStreamingThread(harness: HarnessApp, page: Page): Promise<StreamingReader> {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', { projects: [{
    name: 'reader-stop', repo: {}, threads: [{ title: 'Reader stop', provider: 'claude',
      turns: Array.from({ length: 12 }, (_, i) => ({ userText: `Earlier question ${i}`,
        items: [{ kind: 'assistant_text', summary: `Earlier answer ${i}.\n\nMore history to read.` }],
      })),
    }],
  }] });
  const thread = seed.projects[0].threadIds[0];
  // The opening is short: the reveal shows it at the page's frame rate, and
  // the check that it has all been shown waits in wall time.
  const steps = [emit(openTextLines(MESSAGE_ID, `Live answer.${OPENING_TAIL}`))];
  for (let i = 1; i <= CHUNKS; i++) steps.push({ waitSignal: { name: `chunk-${i}` } }, emit([deltaLine(paragraph(i))]));
  steps.push({ waitSignal: { name: 'finish' } }, emit([...finishTextLines(MESSAGE_ID, '', 'Live answer.').slice(1), RESULT_LINE]));
  await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('reader-stop', steps) });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const mock = await startMock(harness, thread);
  await harness.send(thread, 'Continue');
  await waitForGate(harness, 'chunk-1');
  const scroll = page.getByTestId('message-timeline-scroll');
  // The opening's last words: the reveal has shown all of it.
  await expect(page.getByText(OPENING_TAIL.trim())).toBeVisible();
  // A face that lands after the pin moves rows by less than the idle re-pin
  // deadband, so the bottom read below would not be the one the reader
  // starts from.
  await waitForWebFonts(page);
  const distance = () => scroll.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop);
  await waitForBottomArrival(scroll);
  await waitForScrollSettle(scroll);

  return {
    scroll,
    distance,
    async streamRestAndExpectHeld() {
      const readerTop = await scroll.evaluate((el) => el.scrollTop);
      for (let i = 1; i <= CHUNKS; i++) {
        const before = await scroll.evaluate((el) => el.scrollHeight);
        await advance(harness, mock, `chunk-${i}`);
        await expect.poll(() => scroll.evaluate((el) => el.scrollHeight), {
          message: `chunk ${i} grows the timeline`,
        }).toBeGreaterThan(before);
        await waitForScrollSettle(scroll);
        expect(await scroll.evaluate((el) => el.scrollTop), `chunk ${i} left the reader in place`)
          .toBeCloseTo(readerTop, 0);
      }
      const completed = harness.waitForEvent('provider:turn_completed');
      await advance(harness, mock, 'finish');
      await completed;
      await waitForScrollSettle(scroll);
      expect(await scroll.evaluate((el) => el.scrollTop), 'the settled turn left the reader in place')
        .toBeCloseTo(readerTop, 0);
      expect(await distance()).toBeGreaterThan(100);
    },
  };
}
