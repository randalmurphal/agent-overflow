// Waking a phone that is not connected, end to end
// (docs/specs/remote-access.md §9, "Push").
//
// WHY THIS FILE EXISTS. The Go tests drive the fan-out with hand-built
// payloads and the Vitest tests drive the phone's half with a fake
// plugin. Neither can answer the question the feature is about: does a
// REAL turn on a REAL provider, through the production mapping, the
// production dispatch queues, the production per-device preference gate
// and the production message constructor, reach one registered phone
// with exactly what §9 allows and nothing else. Every layer in that
// sentence is live here.
//
// WHAT IS SUBSTITUTED, and it is exactly one thing: the hop that would
// have talked to Google. `InstallHarnessPushSender` puts a recorder in
// the `push.Sender` seam at harness boot
// (`internal/app/app_push_harness.go`), and `HarnessPushSent` reads it
// back. Everything ABOVE that seam is the shipping code, so the
// redaction assertions below are assertions about the real payload
// rather than about a re-description of it.
//
// WHAT ONLY A DEVICE CAN PROVE: that Firebase accepts the message, that
// the phone's service is handed it, and that `TrayNotifier` renders it.
// The first needs a Firebase project; the second and third need an APK
// carrying a `google-services.json` (mobile/AGENTS.md §
// `google-services.json`, and this box). `TrayNotifierTest` covers the
// decision half of the third on the JVM.
//
// WHY IT PAIRS OVER LOOPBACK rather than over a LAN address like the
// off-host specs. Nothing here is about WHERE the phone is: the push
// path keys everything off the calling session's DEVICE row, which a
// loopback pairing produces just as truthfully. Avoiding the LAN bind is
// what keeps this file on the shared worker backend, because that bind
// persists to the settings file and `harness.reset()` does not undo it.
//
// WHY IT IS SERIAL, and what each case re-stages. Devices, their push
// registrations and the settings file are ACCESS and PREFERENCE state,
// which `HarnessReset` deliberately does not sweep — it resets threads
// and projects, not who is allowed in or what they asked for. So the
// phone is paired ONCE and carried forward, while the thread, the
// scenario and the recorded ledger are per-case because the reset takes
// all three.

import { expect, test } from './fixtures.js';
import {
  RESULT_LINE,
  emit,
  seedAgentThread,
  startMock,
  textLines,
} from './agent-visibility-helpers.js';
import {
  WireClient,
  answered,
  mintLink,
  pairDeviceOverWire,
  wsTicket,
  type PairingInvite,
} from './offhost-helpers.js';
import type { HarnessApp } from '../src/harness.js';

/** One recorded wake (`internal/harnessrpc/push.go`). */
interface PushMessage {
  grantId: string;
  tag: string;
  priority: string;
  ttlSeconds: number;
  payload: string;
  data: Record<string, string>;
}

/** The `notify.Send` shape, as the wire spells it. */
interface NotificationSend {
  id: string;
  kind: string;
  retract?: boolean;
  title: string;
  body: string;
  target: { kind: string; threadId?: string };
}

const DEVICE_KEY = 'e2e-push-phone-device-key';
const DEVICE_LABEL = 'e2e push phone';
const GRANT_ID = 'e2e-push-grant-1';
const GRANT_SECRET = 'e2e-push-secret-1';
const ROTATED_GRANT_ID = 'e2e-push-grant-2';
const ROTATED_GRANT_SECRET = 'e2e-push-secret-2';
// 32-byte AES-256-GCM key, base64url encoded.
const ENC_KEY_B64 = Buffer.from('000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f', 'hex').toString('base64url');

/**
 * Four scripted turns on one thread, each answering with a line and a
 * result so every send completes rather than leaving a turn open at
 * teardown. Same shape `notifications.spec.ts` uses, for the same reason.
 */
function fourTurnScenario() {
  return {
    version: 1,
    name: 'push-turns',
    provider: 'claude',
    turns: [1, 2, 3, 4].map((n) => ({
      label: `turn-${n}`,
      steps: [emit([...textLines(`msg-${n}`, `Answer ${n}.`), RESULT_LINE])],
    })),
    afterTurns: 'silent',
  };
}

const turnComplete = (threadId: string) => (data: NotificationSend) =>
  !data.retract && data.kind === 'turn-complete' && data.target.threadId === threadId;

/** A thread on the mock provider, ready to be asked a question. */
async function stagedThread(harness: HarnessApp, project: string, title: string): Promise<string> {
  await harness.rpc('HarnessSetScenario', { scenario: fourTurnScenario() });
  const threadId = await seedAgentThread(harness, project, title);
  await startMock(harness, threadId);
  return threadId;
}

/**
 * Ask a question and wait for the completion to reach the wire.
 *
 * The `notification:send` event is the BARRIER, not the assertion: it
 * says the mapping ran and dispatched, which is what puts the push job on
 * its own queue behind it. Absence assertions need a barrier rather than
 * a timeout, and this is the one every case here uses.
 */
async function askAndSettle(harness: HarnessApp, threadId: string, text: string): Promise<void> {
  const completed = harness.waitForEvent<NotificationSend>(
    'notification:send',
    turnComplete(threadId),
  );
  await harness.send(threadId, text);
  await completed;
}

/** Ask a question and wait for the retraction its START withdraws. */
async function askAndWithdraw(harness: HarnessApp, threadId: string, text: string): Promise<void> {
  const withdrawn = harness.waitForEvent<NotificationSend>(
    'notification:send',
    (data) => Boolean(data.retract) && data.id === `thread:${threadId}`,
  );
  await harness.send(threadId, text);
  await withdrawn;
}

/**
 * Everything recorded so far, once at least `atLeast` messages exist.
 *
 * Polled rather than awaited on an event, because the push fan-out runs
 * on its OWN serial queue behind the notification queue: the wire event
 * says the mapping ran, not that the wake did.
 */
async function wakes(harness: HarnessApp, atLeast: number): Promise<PushMessage[]> {
  let sent: PushMessage[] = [];
  await expect
    .poll(
      async () => {
        sent = await harness.rpc<PushMessage[]>('HarnessPushSent');
        return sent.length;
      },
      { message: `the push fan-out must record at least ${atLeast} message(s)` },
    )
    .toBeGreaterThanOrEqual(atLeast);
  return sent;
}

test.describe.serial('phone push', () => {
  let phone: WireClient | null = null;

  test.afterAll(() => {
    phone?.close();
  });

  /** Pair once; every later case rides the same device row. */
  async function pairedPhone(harness: HarnessApp): Promise<WireClient> {
    if (phone !== null) return phone;
    const port = harness.bootstrap.port;
    const link = mintLink(await harness.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full'));
    const grant = await pairDeviceOverWire(harness, '127.0.0.1', port, link, DEVICE_KEY, DEVICE_LABEL);
    phone = await WireClient.connect(
      '127.0.0.1',
      port,
      await wsTicket('127.0.0.1', port, grant, DEVICE_KEY),
    );
    return phone;
  }

  test('a registered phone is woken by a completed turn with an E2EE envelope carrying the real title, and the wake is withdrawn under the same tag when the thread works again', async ({
    harness,
  }) => {
    const client = await pairedPhone(harness);
    answered(
      await client.call('RegisterPushGrant', 'android', GRANT_ID, GRANT_SECRET, ENC_KEY_B64),
      'a paired phone must be able to register its own push grant',
    );

    const status = (await harness.rpc('GetPushSenderStatus')) as {
      enabled: boolean;
      registeredDevices: number;
    };
    expect(status.enabled, 'the harness recorder must present as an enabled push sender').toBe(true);
    expect(status.registeredDevices).toBe(1);

    const threadId = await stagedThread(harness, 'push-mapping', 'Rewrite the parser');
    const completed = harness.waitForEvent<NotificationSend>(
      'notification:send',
      turnComplete(threadId),
    );
    await harness.send(threadId, 'first question');
    expect((await completed).title).toBe('Rewrite the parser');

    // A completed first turn wakes a registered phone exactly once.
    const [woken, ...extra] = await wakes(harness, 1);
    expect(extra, 'a completed first turn wakes a registered phone exactly once').toEqual([]);
    expect(woken.grantId).toBe(GRANT_ID);
    expect(woken.tag).toBe(`thread:${threadId}`);
    expect(woken.priority).toBe('high');
    expect(woken.ttlSeconds).toBe(3600);
    // The encrypted wire payload must never leak plaintext titles or IDs.
    expect(woken.payload.length).toBeGreaterThan(40);
    expect(woken.payload).not.toContain('Rewrite the parser');
    expect(woken.payload).not.toContain(threadId);
    // Decrypted envelope carries the real title, body, backend identity, and
    // positive monotonic revision — never assistant message prose.
    expect(woken.data.id).toBe(`thread:${threadId}`);
    expect(woken.data.backend, 'a wake names the backend it came from').toBeTruthy();
    expect(woken.data.kind).toBe('turn-complete');
    expect(woken.data.title).toBe('Rewrite the parser');
    expect(woken.data.body).toBe('Completed');
    expect(Number(woken.data.rev)).toBeGreaterThan(0);
    expect(woken.data.retract).toBeUndefined();
    expect(JSON.stringify(woken.data)).not.toContain('Answer 1');

    expect(JSON.parse(woken.data.target)).toMatchObject({ kind: 'thread', threadId });

    // Working the thread again withdraws the delivered wake under the same tag
    // at normal priority with a strictly higher revision.
    await askAndWithdraw(harness, threadId, 'second question');
    const recorded = await wakes(harness, 2);
    const retractions = recorded.filter((message) => message.data.retract === '1');
    expect(retractions.length, 'working the thread again withdraws the delivered wake').toBe(1);
    for (const retraction of retractions) {
      expect(retraction.tag).toBe(`thread:${threadId}`);
      expect(retraction.priority).toBe('normal');
      expect(Number(retraction.data.rev)).toBeGreaterThan(Number(woken.data.rev));
      expect(retraction.data.id).toBe(`thread:${threadId}`);
      expect(retraction.data.backend).toBe(woken.data.backend);
      expect(retraction.data.title).toBeUndefined();
      expect(retraction.data.body).toBeUndefined();
      expect(retraction.data.target).toBeUndefined();
    }
    expect(new Set(recorded.map((message) => message.tag)).size).toBe(1);
  });

  test("the phone's own toggle silences its wakes, and never its retractions", async ({
    harness,
  }) => {
    const client = await pairedPhone(harness);
    const threadId = await stagedThread(harness, 'push-prefs', 'Silenced thread');

    // First deliver a wake while the toggle is ON, then silence turn-complete
    // mid-flight so the retraction must still reach the phone while the next
    // completion is suppressed.
    await askAndSettle(harness, threadId, 'first question');
    await wakes(harness, 1);

    answered(
      await client.call('UpdateSettings', { notifyTurnComplete: false }),
      "a paired device must be able to set its own screen's preferences",
    );

    // Turn 2's start withdraws turn 1's wake; settling turn 2 and turn 3 while
    // turn-complete is disabled verifies no further completions wake the phone.
    await askAndSettle(harness, threadId, 'second question');
    await askAndSettle(harness, threadId, 'third question');

    const recorded = await wakes(harness, 2);
    expect(
      recorded.filter((message) => message.data.retract !== '1').length,
      'only the pre-toggle completion wakes the phone; the silenced completion must not',
    ).toBe(1);
    expect(
      recorded.filter((message) => message.data.retract === '1').length,
      'a retraction is never gated: a toggle flipped mid-flight must not strand a lock screen',
    ).toBe(1);
  });

  test('revoking the device stops every wake, whatever it registered', async ({ harness }) => {
    const client = await pairedPhone(harness);
    // A dead session cannot re-register, so the token is refreshed first:
    // what is under test is that a REVOKED row is not woken, not that a
    // revoked session cannot call.
    answered(
      await client.call('RegisterPushGrant', 'android', ROTATED_GRANT_ID, ROTATED_GRANT_SECRET, ENC_KEY_B64),
      'a rotated grant must replace the row rather than add one',
    );

    const overview = (await harness.rpc('GetAccessOverview')) as {
      devices: { id: string; label: string }[];
    };
    const deviceId = overview.devices.find((device) => device.label === DEVICE_LABEL)?.id ?? '';
    expect(deviceId, 'the paired phone must be on the access list').toBeTruthy();
    await harness.rpc('RevokeAccessDevice', deviceId);

    const status = (await harness.rpc('GetPushSenderStatus')) as { registeredDevices: number };
    expect(status.registeredDevices, 'a revoked device is not a live registration').toBe(0);

    const threadId = await stagedThread(harness, 'push-revoked', 'Revoked thread');
    await askAndSettle(harness, threadId, 'first question');
    // The retraction that rides the next turn's start is the barrier, and
    // a revoked device gets neither it nor the completion.
    await askAndWithdraw(harness, threadId, 'second question');

    expect(
      await harness.rpc<PushMessage[]>('HarnessPushSent'),
      'nothing at all is sent to a device the owner revoked',
    ).toEqual([]);
  });
});
