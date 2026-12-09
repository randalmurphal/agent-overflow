// Acting on a paired computer that has been off the settle time fails at
// once, and says which computer: one toast, "<computer> is offline.",
// however often the action is repeated while it shows. A thread on that
// computer this window has open before still paints its cached rows at
// once, and moving to a thread on a connected computer brings no late,
// stacked or anonymous toast over it. Covers the transport's refusal of a
// call during a settled outage (wsClient.ts), the computer-named
// connection error (disconnectWording.ts), the error toast dedupe
// (toast.svelte.ts) and the thread switch's generation guard
// (threadSwitchLoad.svelte.ts) against the real backend proxy.
import { test, expect } from './base-test.js';
import { harnessTiming, launchHarness, type HarnessApp } from '../src/harness.js';
import { headlessPairing } from './headless-pairing-helpers.js';
import type { SeedResult } from './fixtures.js';

// The unreachable settle (UNREACHABLE_SETTLE_MS), shortened.
const SETTLE_MS = 2_000;

test('an action on an offline computer fails at once in one toast that names it', async ({ page }) => {
  test.setTimeout(180_000);
  page.setDefaultTimeout(15_000);
  let home: HarnessApp | undefined;
  let remote: HarnessApp | undefined;
  try {
    home = await launchHarness({ env: harnessTiming({ 'unreachable-settle': `${SETTLE_MS}ms` }) });
    remote = await launchHarness();
    const pairing = await headlessPairing(remote);
    try {
      const attachment = await home.rpc<{ id: string; verificationNumber: string }>('AddBackend', pairing.invite.url);
      await pairing.confirm(attachment.verificationNumber);
    } finally { pairing.close(); }
    await home.rpc<SeedResult>('HarnessSeed', { projects: [{
      name: 'local-project', repo: {}, threads: [{ title: 'Local conversation', provider: 'claude',
        turns: [{ userText: 'Hello', items: [{ kind: 'assistant_text', summary: 'Local reply.' }] }] }],
    }] });
    await remote.rpc<SeedResult>('HarnessSeed', { projects: [{
      name: 'laptop-project', repo: {}, threads: [{ title: 'Laptop conversation', provider: 'claude',
        turns: [{ userText: 'Remote hello', items: [{ kind: 'assistant_text', summary: 'Laptop reply.' }] }] }],
    }] });

    const localRow = page.getByTestId('thread-row').filter({ hasText: 'Local conversation' }).first();
    const laptopRow = page.getByTestId('thread-row').filter({ hasText: 'Laptop conversation' }).first();
    const timeline = page.getByTestId('message-timeline-scroll');
    const toasts = page.getByTestId('toast-message');

    await home.open(page);
    // Open the laptop's thread while it is up, so this window holds its rows.
    await laptopRow.click();
    await expect(timeline).toContainText('Laptop reply.');
    const input = page.getByLabel('Message Input');
    await expect(input).toBeEnabled();
    await localRow.click();
    await expect(timeline).toContainText('Local reply.');

    // The laptop goes away and stays away past the settle time.
    expect(await remote.stop()).toBe(true);
    await expect(laptopRow).toHaveAttribute('data-machine-unreachable', 'true', { timeout: SETTLE_MS + 15_000 });
    // The window's own name for the laptop, as the composer says it.
    await laptopRow.click();
    await expect(input).toHaveAttribute('placeholder', / is offline$/);
    const name = (await input.getAttribute('placeholder'))!.replace(/ is offline$/, '');
    // Its thread paints what this window held, without waiting on a dial.
    await expect(timeline).toContainText('Laptop reply.', { timeout: 3_000 });
    await localRow.click();
    await expect(timeline).toContainText('Local reply.');
    await expect(toasts).toHaveCount(0);

    // Pin the laptop's thread twice in a row: each refuses at once, and the
    // two failures read as one toast that names the laptop.
    const pin = laptopRow.getByTestId('thread-row-pin');
    const clicked = Date.now();
    await laptopRow.hover();
    await pin.click();
    await laptopRow.hover();
    await pin.click();
    await expect(toasts).toHaveText([`${name} is offline.`], { timeout: 3_000 });
    expect(Date.now() - clicked, 'the refusal waited on a connection attempt').toBeLessThan(5_000);

    // Back on the connected computer's thread: it stays the open thread and
    // nothing new, anonymous or stacked lands over it.
    await expect(timeline).toContainText('Local reply.');
    await expect(input).toBeEnabled();
    await expect(toasts).toHaveText([`${name} is offline.`]);
    for (const text of await toasts.allTextContents()) {
      expect(text).not.toMatch(/this computer|No verified address|transport|not notified/i);
    }
  } finally {
    await page.close();
    await remote?.close();
    await home?.close();
  }
});
