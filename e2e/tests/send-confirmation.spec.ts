// A sent message is drawn only from the backend's own evidence of it. This
// holds the send RPC before it reaches the host: the composer is empty, the
// Send button reads as pending, and the timeline has no row for the message.
// Once the host has the send, its row arrives and the button leaves pending.
//
// Only a browser can show this: the pending state lives between a click and
// a wire event, and what replaces it is a mounted timeline row.
import { expect, test, type SeedResult } from './fixtures.js';
import { waitForBottomArrival, waitForScrollSettle, waitForWebFonts } from '../src/scroll.js';
import {
  RESULT_LINE,
  advance,
  claudeScenario,
  emit,
  startMock,
  textLines,
  waitForGate,
} from './agent-visibility-helpers.js';

const SEND_WITH_OPTIONS = 3632185196;

interface Item {
  kind: string;
  summary: string;
}

for (const reducedMotion of ['no-preference', 'reduce'] as const) {
  test(`the confirmed row replaces a tall draft without reversing the timeline (motion: ${reducedMotion})`, async ({ harness, page }) => {
    await page.emulateMedia({ reducedMotion });
    let release: (() => void) | undefined;
    await page.routeWebSocket(/\/ws(?:\?|$)/, (socket) => {
      const server = socket.connectToServer();
      socket.onMessage((message) => {
        const frame = JSON.parse(String(message));
        if (frame.type === 'rpc' && frame.methodId === SEND_WITH_OPTIONS) release = () => server.send(message);
        else server.send(message);
      });
      server.onMessage((message) => socket.send(message));
    });
    await harness.rpc('HarnessSetScenario', {
      scenario: claudeScenario('send-confirmation', [
        emit(textLines('start', 'Working.')),
        { waitSignal: { name: 'finish' } },
        emit([...textLines('finish', 'Completed.'), RESULT_LINE]),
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
    await page.getByText('Send confirmation', { exact: true }).click();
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
    await input.press('Enter');
    await expect.poll(() => release !== undefined).toBe(true);

    // The host has not seen the send.
    const button = page.getByTestId('composer-send');
    await expect(button).toHaveAttribute('data-pending', 'true');
    await expect(button).toHaveAttribute('aria-busy', 'true');
    await expect(button).toHaveAccessibleName('Sending message');
    await expect(button).toBeDisabled();
    await expect(page.getByTestId('composer-interrupt')).toHaveCount(0);
    await expect(input).toHaveValue('');
    // The emptied composer must not pull the old conversation down just
    // before the incoming message starts moving it in the other direction.
    await waitForScrollSettle(timeline);
    expect(await timeline.evaluate(el => el.scrollTop)).toBeCloseTo(before, 0);
    expect(await composerBottom()).toBeCloseTo(bottom, 0);
    await expect(bubble).toHaveCount(0);
    await expect(page.getByTestId('send-queue-preview-row')).toHaveCount(0);
    expect(await sent()).toBe(0);

    const track = await timeline.evaluateHandle((el) => {
      let high = el.scrollTop;
      let reversal = 0;
      function record() {
        high = Math.max(high, el.scrollTop);
        reversal = Math.max(reversal, high - el.scrollTop);
      }
      el.addEventListener('scroll', record);
      return () => {
        el.removeEventListener('scroll', record);
        record();
        return reversal;
      };
    });
    release!();
    await expect(bubble).toHaveCount(1);
    await expect(page.locator('[data-testid="composer-send"][data-pending]')).toHaveCount(0);
    await waitForGate(harness, 'finish');
    await expect(page.getByRole('button', { name: 'Interrupt current turn', exact: true })).toBeVisible();
    expect(await sent()).toBe(1);

    await advance(harness, mockId, 'finish');
    await harness.waitForEvent('provider:turn_completed', (ev: any) => ev.threadId === threadId);
    await expect(page.getByText('Completed.', { exact: true })).toBeVisible();
    await waitForBottomArrival(timeline);
    expect(await timeline.evaluate(el => el.scrollTop)).toBeGreaterThan(before);
    expect(await track.evaluate(finish => finish())).toBeLessThanOrEqual(1);
    await track.dispose();
    await expect(bubble).toHaveCount(1);
    await expect(page.getByRole('button', { name: 'Send message', exact: true })).toBeDisabled();
  });
}
