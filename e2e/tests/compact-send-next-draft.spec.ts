// The phone holds the message through dispatch, then accepts the next draft.
// The real wire/host must consume the captured draft, never this newer one.
import { expect, test } from './base-test.js';
import { holdNextSend } from './send-wire.js';
import { launchHarness } from '../src/harness.js';
import { RESULT_LINE, advance, claudeScenario, emit, seedAgentThread, startMock, textLines, waitForGate } from './agent-visibility-helpers.js';
import { confirmOnHost, mintInvite, nonLoopbackIPv4, redeemOnScreen } from './offhost-helpers.js';
import { COMPACT_SURFACE } from './preview-gateway-helpers.js';

test('the next draft survives earlier send acceptance and reopening the paired phone', async ({ page }) => {
  test.skip(nonLoopbackIPv4() === null, 'requires a LAN interface for a paired browser');
  const harness = await launchHarness();
  try {
    const send = await holdNextSend(page);
    await harness.rpc('SetNetworkSettings', { bindAll: true });
    const thread = await seedAgentThread(harness, 'next-draft', 'Next draft');
    await harness.rpc('SaveDraft', thread, 'Old saved draft.', [], [], null);
    await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('next-draft', [
      emit(textLines('start', 'Working.')),
      { waitSignal: { name: 'finish' } },
      emit([...textLines('finish', 'Completed.'), RESULT_LINE]),
    ]) });
    await confirmOnHost(harness, await redeemOnScreen(page, await mintInvite(harness, 'full'), 'Next draft phone'));
    await expect(page.getByTestId('thread-row')).toHaveCount(1);
    await COMPACT_SURFACE.openThread(page, 'Next draft');
    const mock = await startMock(harness, thread);
    const input = page.getByLabel('Message Input');
    await input.fill('First message.');
    await page.getByRole('button', { name: 'Send message', exact: true }).click();
    await send.wait();
    const saved = () => harness.rpc<{ content: string }>('GetDraft', thread);
    expect((await saved()).content).toBe('First message.');
    await expect(input).toHaveValue('First message.');
    await expect(input).not.toBeEditable();
    send.release();
    await waitForGate(harness, 'finish');
    await expect(input).toBeEditable();
    // Reserving the first draft's space must still let the next draft shrink.
    const overlayHeight = () => page.getByTestId('composer-overlay').evaluate(el => el.clientHeight);
    const initial = await overlayHeight();
    await input.fill('Keep\nthis\nnext\ndraft.');
    await expect.poll(overlayHeight).toBeGreaterThan(initial);
    await input.fill('Keep this next draft.');
    await expect.poll(async () => (await saved()).content).toBe('Keep this next draft.');
    await expect.poll(overlayHeight).toBe(initial);
    expect((await saved()).content).toBe('Keep this next draft.');
    await advance(harness, mock, 'finish');
    await harness.waitForEvent('provider:turn_completed');
    await page.reload();
    await COMPACT_SURFACE.openThread(page, 'Next draft');
    await expect(page.getByLabel('Message Input')).toHaveValue('Keep this next draft.');
  } finally {
    await page.goto('about:blank');
    await harness.close();
  }
});
