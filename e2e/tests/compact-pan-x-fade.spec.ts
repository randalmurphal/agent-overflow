// The pan-x edge fade (frontend/src/lib/utils/panXFade.ts) on a streamed
// table wider than the phone: the far edge fades at rest, panning to the
// end moves the fade to the near edge, and the mask shows it on the
// engines that have the fade (and nothing is written where the mask is
// not applied). Runs under the compact (Chromium) and
// mobile-webkit projects, the touch layouts the fade is the affordance for.
import { test, expect } from './fixtures.js';
import {
  RESULT_LINE,
  claudeScenario,
  emit,
  seedAgentThread,
  startMock,
} from './agent-visibility-helpers.js';

const j = (value: unknown): string => JSON.stringify(value);

const COLUMNS = 12;
const header = `| ${Array.from({ length: COLUMNS }, (_, i) => `column heading ${i + 1}`).join(' | ')} |`;
const divider = `| ${Array.from({ length: COLUMNS }, () => '---').join(' | ')} |`;
const row = `| ${Array.from({ length: COLUMNS }, (_, i) => `cell value ${i + 1}`).join(' | ')} |`;
const CHUNKS = [
  'A narrow table:\n\n| A | B |\n| --- | --- |\n| 1 | 2 |\n\nA wide table:\n\n',
  `${header}\n${divider}\n`,
  `${row}\n`,
  `${row}\n\nAfter the table.\n`,
];

function textLines(messageId: string, chunks: string[]): string[] {
  return [
    j({ type: 'stream_event', event: 'message_start', data: { type: 'message_start', message: { id: messageId, role: 'assistant' } } }),
    j({ type: 'stream_event', event: 'content_block_start', data: { type: 'content_block_start', index: 0, content_block: { type: 'text', text: '' } } }),
    ...chunks.map((text) =>
      j({ type: 'stream_event', event: 'content_block_delta', data: { type: 'content_block_delta', delta: { type: 'text_delta', text } } }),
    ),
    j({ type: 'stream_event', event: 'content_block_stop', data: { type: 'content_block_stop', index: 0 } }),
    j({ type: 'stream_event', event: 'message_stop', data: { type: 'message_stop' } }),
    j({ type: 'assistant', message: { id: messageId, role: 'assistant', model: 'claude-mock-1', content: [{ type: 'text', text: chunks.join('') }] } }),
  ];
}

test('a wide streamed table fades the edge that has more to reveal', async ({ harness, page }) => {
  await harness.rpc('HarnessSetScenario', {
    scenario: claudeScenario('pan-x-fade', [emit([...textLines('msg-wide', CHUNKS), RESULT_LINE])]),
  });
  const threadId = await seedAgentThread(
    harness,
    'pan-x-fade-app',
    'Wide table with an intentionally very long compact header title that overflows',
  );
  await harness.open(page);
  await page.getByText('Wide table with an intentionally very long compact header title that overflows').click();
  await startMock(harness, threadId);
  await harness.send(threadId, 'show a wide table');
  await harness.waitForEvent('provider:turn_completed');

  // Verify fade-mode compact header title detects overflow under `overflow: clip`,
  // flips on `data-title-fade`, and scrolls horizontally on both Chromium and WebKit.
  const titleScroller = page.locator('.pane-title-fade').first();
  await expect(titleScroller).toHaveAttribute('data-title-fade', '');
  const titlePan = await titleScroller.evaluate((el) => {
    const style = getComputedStyle(el);
    el.scrollLeft = 40;
    return { overflowX: style.overflowX, scrollLeft: el.scrollLeft, max: el.scrollWidth - el.clientWidth };
  });
  expect(titlePan.overflowX).toBe('auto');
  expect(titlePan.max).toBeGreaterThan(0);
  expect(titlePan.scrollLeft).toBeGreaterThan(0);

  const timeline = page.getByTestId('message-timeline-scroll');
  await expect(timeline.getByText('After the table.')).toBeVisible({ timeout: 30_000 });
  const narrow = timeline.locator('[data-streamdown-table]').nth(0);
  const table = timeline.locator('[data-streamdown-table]').nth(1);
  await expect(table.getByRole('cell', { name: `cell value ${COLUMNS}` }).first()).toBeAttached();

  const fade = () =>
    table.evaluate((el) => {
      const frame = el.parentElement;
      return {
        start: frame?.style.getPropertyValue('--pan-x-fade-start') ?? '',
        end: frame?.style.getPropertyValue('--pan-x-fade-end') ?? '',
        attr: el.hasAttribute('data-pan-x-fade'),
      };
    });
  const engineFades = await table.evaluate(() =>
    // The app.css @supports condition of the mask (utils/panXFade.ts).
    CSS.supports('animation-timeline: scroll(self x)'),
  );
  const atRest = engineFades ? { start: '', end: '1', attr: true } : { start: '', end: '', attr: false };
  const atEnd = engineFades ? { start: '1', end: '', attr: true } : { start: '', end: '', attr: false };
  test.info().annotations.push({ type: 'pan-x fade', description: engineFades ? 'engine fades' : 'engine has no fade' });
  await expect.poll(fade).toEqual(atRest);

  const overlayOf = (loc: typeof table) =>
    loc.evaluate((el) => {
      const frame = el.parentElement;
      const before = frame ? getComputedStyle(frame, '::before') : null;
      const after = frame ? getComputedStyle(frame, '::after') : null;
      return {
        mask: getComputedStyle(el).maskImage || getComputedStyle(el).getPropertyValue('-webkit-mask-image'),
        attr: el.hasAttribute('data-pan-x-fade'),
        frameStart: frame?.hasAttribute('data-pan-x-fade-start') ?? false,
        frameEnd: frame?.hasAttribute('data-pan-x-fade-end') ?? false,
        beforeBg: before?.backgroundImage ?? 'none',
        afterBg: after?.backgroundImage ?? 'none',
        beforeWidth: before?.width ?? '0px',
        afterWidth: after?.width ?? '0px',
      };
    });
  const wideState = await overlayOf(table);
  expect(wideState.mask === '' || wideState.mask === 'none').toBe(true);
  if (engineFades) {
    expect(wideState.frameStart).toBe(false);
    expect(wideState.frameEnd).toBe(true);
    expect(wideState.afterBg).toContain('linear-gradient');
    expect(wideState.afterWidth).toBe('24px');
  } else {
    expect(wideState.frameStart).toBe(false);
    expect(wideState.frameEnd).toBe(false);
    expect(wideState.afterBg).toBe('none');
  }

  const narrowState = await overlayOf(narrow);
  expect(narrowState.attr).toBe(false);
  expect(narrowState.frameStart).toBe(false);
  expect(narrowState.frameEnd).toBe(false);
  expect(narrowState.mask === '' || narrowState.mask === 'none').toBe(true);
  expect(narrowState.beforeBg).toBe('none');
  expect(narrowState.afterBg).toBe('none');

  await table.evaluate((el) => {
    el.scrollLeft = el.scrollWidth;
  });
  await expect.poll(fade).toEqual(atEnd);
  if (engineFades) {
    const endState = await overlayOf(table);
    expect(endState.frameStart).toBe(true);
    expect(endState.frameEnd).toBe(false);
    expect(endState.beforeBg).toContain('linear-gradient');
    expect(endState.beforeWidth).toBe('24px');
  }
});
