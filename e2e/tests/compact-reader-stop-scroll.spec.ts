// A reader who drags the timeline down slowly while output streams, in
// sub-pixel finger steps, leaves bottom-follow once the drag adds up: later
// chunks and the end of the turn do not pull the timeline back. Runs under
// the compact (Chromium) and mobile-webkit projects.
//
// The touch events are dispatched in the page, each with the scroll it
// drives: neither engine's automation can deliver sub-pixel touch moves
// (Chromium's CDP rounds them, WebKit has no touch-move driver).
import { waitForBottomArrival, waitForWebFonts, waitForScrollSettle } from '../src/scroll.js';
import { emit, emitBurst, startMock, textLines, waitForGate, advance, RESULT_LINE } from './agent-visibility-helpers.js';
import { test, expect, type SeedResult } from './fixtures.js';
import { openStreamingThread } from './reader-stop-helpers.js';

test('a slow touch drag in sub-pixel steps escapes follow while output streams', async ({ harness, page }) => {
  const reader = await openStreamingThread(harness, page);
  await reader.scroll.evaluate(async (el) => {
    const startTop = el.scrollTop;
    const box = el.getBoundingClientRect();
    const x = box.left + box.width / 2;
    const startY = box.top + box.height / 2;
    const touch = (type: string, y: number) => {
      const event = new Event(type, { bubbles: true });
      Object.defineProperty(event, 'touches', { value: type === 'touchend' ? [] : [{ clientX: x, clientY: y }] });
      el.dispatchEvent(event);
    };
    touch('touchstart', startY);
    for (let i = 1; i <= 16; i++) {
      touch('touchmove', startY + i * 0.5);
      // Absolute, as the drag's own scroll: the engine may snap each
      // write to its scroll grid, so a relative half pixel would never move.
      el.scrollTop = startTop - i * 0.5;
      await new Promise(requestAnimationFrame);
    }
    touch('touchend', startY + 8);
  });
  await waitForScrollSettle(reader.scroll);
  expect(await reader.distance(), 'the drag moved the timeline off the bottom').toBeGreaterThan(1);
  await reader.streamRestAndExpectHeld();
});

for (const reducedMotion of ['no-preference', 'reduce'] as const) {
  test(`the compact activity row preserves follow and a detached reader across turns (motion: ${reducedMotion})`, async ({ harness, page }) => {
    await page.emulateMedia({ reducedMotion });
    const seed = await harness.rpc<SeedResult>('HarnessSeed', { projects: [{
      name: 'reader', repo: {}, threads: [{ title: 'Reading', provider: 'claude',
        turns: Array.from({ length: 18 }, (_, i) => ({ userText: `Question ${i}`,
          items: [{ kind: 'assistant_text', summary: `Answer ${i}` }],
        })),
      }],
    }] });
    const id = seed.projects[0].threadIds[0];
    const modes = ['following', 'reading', 'reading-reply'];
    const reply = 'A final answer for the reader. '.repeat(12).trim();
    await harness.rpc('HarnessSetScenario', { scenario: {
      version: 1, name: 'row-visibility', provider: 'claude',
      turns: modes.map(label => ({ label, steps: [
        { waitSignal: { name: label } },
        label === 'reading-reply' ? emitBurst([...textLines('answer', reply), RESULT_LINE]) : emit([RESULT_LINE]),
      ] })),
    } });
    await harness.open(page);
    await page.getByTestId('thread-row').click();
    const mock = await startMock(harness, id);
    const scroll = page.getByTestId('message-timeline-scroll');
    await waitForWebFonts(page);
    await waitForBottomArrival(scroll);
    const rail = page.getByTestId('activity-rail');
    const composer = page.getByTestId('composer-overlay');
    await expect(rail).toBeHidden();
    const idleHeight = (await composer.boundingBox())!.height;
    for (const mode of modes) {
      if (mode === 'reading') {
        await scroll.evaluate(el => {
          el.dispatchEvent(new WheelEvent('wheel', { deltaY: -320, bubbles: true }));
          el.scrollTop -= 320;
        });
      }
      await waitForScrollSettle(scroll);
      const top = await scroll.evaluate(el => el.scrollTop);
      const checkPosition = async () => {
        if (mode === 'following') await waitForBottomArrival(scroll);
        await waitForScrollSettle(scroll);
        if (mode !== 'following') expect(await scroll.evaluate(el => el.scrollTop)).toBeCloseTo(top, 0);
        else expect(await scroll.evaluate(el => el.scrollHeight - el.clientHeight - el.scrollTop)).toBeLessThanOrEqual(2);
      };
      await harness.send(id, mode);
      await waitForGate(harness, mode);
      await expect(rail).toBeVisible();
      expect((await composer.boundingBox())!.height).toBeGreaterThan(idleHeight + 20);
      await checkPosition();
      await advance(harness, mock, mode);
      await expect(rail).toBeHidden();
      if (mode === 'reading-reply') await expect(page.getByText(reply, { exact: true })).toBeAttached();
      await expect(page.getByTestId('composer-activity-reserve')).toBeHidden();
      await checkPosition();
      expect((await composer.boundingBox())!.height).toBeCloseTo(idleHeight, 0);
    }
  });
}
