import { expect, it } from 'vitest';
import '../../../app.css';
import { raf, waitFor } from '../../../test/helpers/browserFrames';
import { makeItem } from '../../../test/helpers/chat';
import {
  mountTimeline,
  seedTimelineItems,
  setupTimelineHarness,
  userScrollTo,
  waitForQuietBottom,
} from '../../../test/helpers/timelineBrowserHarness';

setupTimelineHarness();

async function readReply(summary: string, streaming = true) {
  const threadId = 'reading-reflow';
  const history = seedTimelineItems(threadId, {
    question: i => `Question ${i}`,
    replyLead: i => `Reply ${i}. ` + 'An earlier message in the thread. '.repeat(8),
    replyList: '- First\n- Second',
  });
  const quiet = { epsilonPx: 2, stableFrames: 8, frameBudget: 480 };
  const { pane, scrollEl, host } = await mountTimeline(threadId, history, quiet);
  host.style.width = '520px';
  const item = makeItem({
    threadId, id: 'report', turnIndex: history.length, itemIndex: 0,
    kind: 'assistant_text', status: streaming ? 'streaming' : 'completed',
  });
  function send(text: string) {
    pane.applyProviderItemUpserts([{ ...item, summary: text, updatedAt: Date.now() }]);
  }
  send(summary);
  const reply = () => scrollEl.querySelector<HTMLElement>('[data-item-id="report"]');
  await waitFor(() => !!reply()?.textContent?.includes('Last entry'), 'reply to render');
  await waitForQuietBottom(scrollEl, 'initial reply', quiet);

  // Track the original text independently of the virtualizer's hit test.
  async function readAt(el: Element) {
    const depth = el.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top;
    await userScrollTo(scrollEl, scrollEl.scrollTop + Math.ceil(depth), 2);
    const text = el.firstChild!;
    const range = document.createRange();
    range.selectNodeContents(text);
    expect(range.toString().trim()).not.toBe('');
    expect(range.getBoundingClientRect().height).toBeGreaterThan(0);
    const y = () => range.getBoundingClientRect().top;
    const start = y();
    expect(Math.abs(el.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top)).toBeLessThan(1);
    return () => {
      expect(text.isConnected).toBe(true);
      expect(Math.abs(y() - start)).toBeLessThanOrEqual(1);
    };
  }
  return { reply: reply()!, readAt, send };
}

it.each([false, true])('keeps a finished table row through a wider late key (opposing wraps: %s)', async opposing => {
  const rows = Array.from({ length: 32 }, (_, i) => opposing && i < 12
    ? `Workspace user configuration ${i} | ok`
    : `r${i} | A line about the details in this setup.`);
  rows.push('end | Last entry');
  const initial = 'Key | Notes\n---|---\n' + rows.join('\n');
  const { reply, readAt, send } = await readReply(initial);
  const first = reply.querySelector('tbody td')!;
  const width = first.getBoundingClientRect().width;
  const check = await readAt(reply.querySelector('tbody tr:nth-child(15) td')!);
  send(initial + '\nvalidateProviderSessionConfiguration | More\nother | Extra');
  await waitFor(() => !!reply.textContent?.includes('Extra'), 'wide key and following row');
  expect(first.getBoundingClientRect().width).toBeGreaterThan(width + 20);
  await raf();
  check();
  await raf();
  check();
});

it.each([60, 100, 140])('keeps a paragraph when content grows 100px above and shrinks %ipx below', async shrink => {
  const summary = Array.from({ length: 65 }, (_, i) => 'Line ' + i).join('\n\n') + '\n\nLast entry';
  const { reply, readAt } = await readReply(summary, false);
  const lines = reply.querySelectorAll('p');
  lines[55].style.paddingTop = '160px';
  await raf();
  await raf();
  const check = await readAt(lines[32]);
  lines[4].style.paddingTop = '100px';
  lines[55].style.paddingTop = (160 - shrink) + 'px';
  await raf();
  await raf();
  check();
});

it('keeps a finished list item while the next items stream', async () => {
  const initial = Array.from({ length: 58 }, (_, i) => `${i + 1}. Item ${i}`).join('\n') + '\n59. Last entry';
  const { reply, readAt, send } = await readReply(initial);
  const entries = reply.querySelectorAll('li');
  const check = await readAt(entries[22]);
  entries[2].style.paddingTop = '75px';
  send(initial + '\n60. New item');
  await waitFor(() => reply.querySelectorAll('li').length === 60, 'additional list item');
  await raf();
  check();
});

it('retires the old reading point when a streamed cell gets new text in place', async () => {
  const initial = 'Key | Notes\n---|---\n' + Array.from({ length: 40 }, (_, i) =>
    `r${i} | Reading number ${i}.`).join('\n') + '\nend | Last entry';
  const { reply, readAt, send } = await readReply(initial);
  const cell = reply.querySelector('tbody tr:nth-child(16) td:nth-child(2)')!;
  await readAt(cell);
  const start = cell.getBoundingClientRect().top;
  const old = cell.firstChild;
  send(initial.replace('Reading number 15.', 'A different sentence.').replace('Reading number 2.', 'Extra words. '.repeat(14)));
  await waitFor(() => cell.textContent === 'A different sentence.', 'same cell to change');
  await raf();
  await raf();
  expect(cell.isConnected).toBe(true);
  expect(cell.firstChild).not.toBe(old);
  expect(cell.getBoundingClientRect().top - start).toBeGreaterThan(30);
});

it('holds the new text through later reflow after a same-height edit', async () => {
  const initial = 'Key | Notes\n---|---\n' + Array.from({ length: 40 }, (_, i) =>
    i === 15 ? 'r15 | Old title' : `r${i} | A line about the details in this setup.`).join('\n') + '\nend | Last entry';
  const { reply, readAt, send } = await readReply(initial);
  const cell = reply.querySelector('tbody tr:nth-child(16) td:nth-child(2)')!;
  await readAt(cell);
  const start = cell.getBoundingClientRect().top;
  const next = initial.replace('Old title', 'New title');
  send(next);
  await waitFor(() => cell.textContent === 'New title', 'same cell to change');
  await raf();
  await raf();
  expect(Math.abs(cell.getBoundingClientRect().top - start)).toBeLessThan(1);
  const text = cell.firstChild;
  send(next + '\nvalidateProviderSessionConfiguration | More\nother | Extra');
  await waitFor(() => !!reply.textContent?.includes('Extra'), 'wide key and following row');
  await raf();
  await raf();
  expect(cell.firstChild).toBe(text);
  expect(Math.abs(cell.getBoundingClientRect().top - start)).toBeLessThanOrEqual(1);
});
