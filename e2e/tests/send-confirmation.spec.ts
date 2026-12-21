// A sent message is drawn only from the backend's own evidence of it. This
// holds the send RPC before it reaches the host: the composer holds the read-only message, the
// Send button reads as pending, and the timeline has no row for the message.
// Once the host has the send, its row arrives and the button leaves pending.
//
// Also check both handoffs from a resting bottom. Clearing a tall draft
// and closing a phone's activity row must not move the timeline backwards
// before the incoming row takes up space.
import { expect, test, type SeedResult } from './fixtures.js';
import { holdNextSend } from './send-wire.js';
import { waitForBottomArrival, waitForScrollSettle, waitForWebFonts } from '../src/scroll.js';
import {
  RESULT_LINE,
  advance,
  claudeScenario,
  emit,
  emitBurst,
  startMock,
  textLines,
  waitForGate,
} from './agent-visibility-helpers.js';

interface Item {
  kind: string;
  summary: string;
}

for (const { reducedMotion, length } of [
  { reducedMotion: 'no-preference', length: 'short' },
  { reducedMotion: 'no-preference', length: 'long' },
  { reducedMotion: 'reduce', length: 'short' },
  { reducedMotion: 'reduce', length: 'long' },
] as const) {
  test(`the confirmed row replaces a tall draft without bouncing during a ${length} reply (motion: ${reducedMotion})`, async ({ harness, page, isMobile }) => {
    await page.emulateMedia({ reducedMotion });
    const send = await holdNextSend(page);
    const reply = length === 'short' ? 'Completed.' : 'Here is the answer. '.repeat(30).trim();
    await harness.rpc('HarnessSetScenario', {
      scenario: claudeScenario('send-confirmation', [
        emit(textLines('start', 'Working.')),
        { waitSignal: { name: 'finish' } },
        // Completion can overtake the last row's presentation.
        emitBurst([...textLines('finish', reply), RESULT_LINE]),
      ]),
    });
    const turns = Array.from({ length: 12 }, (_, i) => ({
      userText: `Check route ${i}`,
      items: [{ kind: 'assistant_text', summary: `Route ${i} is available.` }],
    }));
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{ name: 'send-confirmation', repo: {}, threads: [{ title: 'Send confirmation', provider: 'claude', turns }] }],
    });
    const threadId = seed.projects[0].threadIds[0];
    await harness.open(page);
    await page.getByTestId('thread-row').click();
    const mockId = await startMock(harness, threadId);

    // The draft is taller than the estimate for a newly mounted user row.
    const message = Array.from({ length: 11 }, (_, i) => `Check route ${i} and keep its logs.`).join('\n');
    const timeline = page.getByTestId('message-timeline-scroll');
    const input = page.getByLabel('Message Input');
    const bubble = page.getByTestId('user-message-bubble').filter({ hasText: message });
    const sent = async () =>
      (await harness.items<Item>(threadId, true)).filter(
        (item) => item.kind === 'user_text' && item.summary === message,
      ).length;
    await input.fill(message);
    await waitForWebFonts(page);
    await waitForBottomArrival(timeline);
    await waitForScrollSettle(timeline);
    const composerBottom = () => page.getByTestId('composer-root').evaluate(el => el.getBoundingClientRect().bottom);
    const bottom = await composerBottom();
    const before = await timeline.evaluate(el => el.scrollTop);
    expect(before).toBeGreaterThan(0);
    const button = page.getByTestId('composer-send');
    if (isMobile) await button.tap();
    else await input.press('Enter');
    await send.wait();

    // The host has not seen the send.
    await expect(button).toHaveAttribute('data-pending', 'true');
    await expect(button).toHaveAttribute('aria-busy', 'true');
    await expect(button).toHaveAccessibleName('Sending message');
    await expect(button).toBeDisabled();
    await expect(page.getByTestId('composer-interrupt')).toHaveCount(0);
    await expect(input).toHaveValue(message);
    await expect(input).not.toBeEditable();
    // A pending composer must not pull the old conversation down just
    // before the incoming message starts moving it in the other direction.
    await waitForScrollSettle(timeline);
    expect(await timeline.evaluate(el => el.scrollTop)).toBeCloseTo(before, 0);
    expect(await composerBottom()).toBeCloseTo(bottom, 0);
    await expect(bubble).toHaveCount(0);
    await expect(page.getByTestId('send-queue-preview-row')).toHaveCount(0);
    expect(await sent()).toBe(0);

    const track = await timeline.evaluateHandle((el) => {
      let last = el.scrollTop;
      let high = last;
      let backwards = 0;
      function record() {
        const top = el.scrollTop;
        backwards += Math.max(0, last - top);
        high = Math.max(high, top);
        last = top;
      }
      el.addEventListener('scroll', record);
      return () => {
        el.removeEventListener('scroll', record);
        record();
        return { landed: last, backwards, terminalDrop: high - last };
      };
    });
    send.release();
    await expect(bubble).toHaveCount(1);
    await expect(input).toHaveValue('');
    await expect(input).toBeEditable();
    await expect(page.locator('[data-testid="composer-send"][data-pending]')).toHaveCount(0);
    await waitForGate(harness, 'finish');
    await expect(page.getByRole('button', { name: 'Interrupt current turn', exact: true })).toBeVisible();
    expect(await sent()).toBe(1);

    await expect(page.getByText('Working.', { exact: true })).toBeVisible();
    await waitForBottomArrival(timeline);
    await waitForScrollSettle(timeline);
    const railHeight = await page.getByTestId('activity-rail').evaluate(el => el.getBoundingClientRect().height);
    const overlay = page.getByTestId('composer-overlay');
    const reserve = page.getByTestId('composer-activity-reserve');
    const holdThroughReveal = isMobile && reducedMotion === 'reduce' && length === 'long';
    const workingHeight = holdThroughReveal ? (await overlay.boundingBox())!.height : 0;
    const completion = harness.waitForEvent('provider:turn_completed', (ev: { threadId: string }) => ev.threadId === threadId);
    await advance(harness, mockId, 'finish');
    await completion;
    if (holdThroughReveal) {
      await expect(reserve).toBeVisible();
      expect((await reserve.boundingBox())!.height).toBeCloseTo(railHeight, 0);
      expect((await overlay.boundingBox())!.height).toBeCloseTo(workingHeight, 0);
    }
    await expect(page.getByText(reply, { exact: true })).toBeVisible();
    if (isMobile) await expect(reserve).toBeHidden();
    await waitForBottomArrival(timeline);
    await waitForScrollSettle(timeline);
    const { landed, backwards, terminalDrop } = await track.evaluate(finish => finish());
    await track.dispose();
    expect(landed).toBeGreaterThan(before);

    // Without a glide, a long reply can already be at rest when the phone
    // reclaims the rail. Only that final adjustment is allowed. A dip and
    // recovery, even one the size of the rail, fails.
    const reclaim = holdThroughReveal ? railHeight : 0;
    expect(backwards).toBeLessThanOrEqual(reclaim + 1);
    expect(backwards - terminalDrop).toBeLessThanOrEqual(1);
    await expect(bubble).toHaveCount(1);
    await expect(input).toHaveValue('');
    await expect(input).toBeEditable();
    await expect(page.getByRole('button', { name: 'Send message', exact: true })).toBeDisabled();
  });
}
