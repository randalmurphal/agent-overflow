// The shell, inside a real Android WebView: it boots under its fixed
// origin, redeems a pairing link, passes the platform's own lock, opens a
// thread, and answers the hardware back button.
//
// FIRST RUN 2026-09-03, on a Mac against an arm64 android-36 emulator
// (Pixel-class AVD, no biometric, a device PIN). It was written earlier
// from the Playwright Android docs and the app's own contracts on a box
// with no emulator, and the first run paid for that: it found three shell
// defects the unit suites could not (a Capacitor plugin proxy that is a
// thenable, the home endpoint read after the transport had already
// dialled the shell's own origin, and the backend's bundle carrying
// stubbed native seams), and then two more in the lock (a permission
// prompt raised on top of the credential prompt, and the prompt's own
// resume re-locking the app). Do not read a green `make e2e-android` on
// a laptop with no device as evidence for any of it: the script exits 0
// when nothing is attached, on purpose.
//
// WHAT ONLY THIS CAN ANSWER. `compact-shell-origin.spec.ts` proves the
// cross-origin transport in a real browser against the real Go server,
// which is the half of the shell a laptop can test. It cannot say whether
// the bundle BOOTS under `https://shell.agent-overflow.invalid`, whether
// the Capacitor plugins the APK was built with register, whether the app
// lock actually gates the app, or whether a hardware back press reaches
// `showCompactList`. Those are facts about a device.
//
// ---------------------------------------------------------------------
// WHY `adb reverse` AND `127.0.0.1`, NOT `10.0.2.2`
// ---------------------------------------------------------------------
// The emulator's documented alias for the host loopback is `10.0.2.2`,
// and it is the obvious address for the harness backend. It cannot be
// used here, for two independent reasons, and both of them are checks
// this repo's own code performs:
//
//  1. **Mixed content.** The page's origin is `https://`. Capacitor
//     leaves the WebView at the platform default
//     (`CapConfig.allowMixedContent` is false and `Bridge` only calls
//     `setMixedContentMode(ALWAYS_ALLOW)` when it is true), so
//     `MIXED_CONTENT_NEVER_ALLOW` stands and a fetch or a WebSocket to
//     `http://10.0.2.2:<port>` is blocked by Blink before it reaches the
//     network. `http://127.0.0.1:<port>` is not: Chromium treats
//     loopback as a potentially trustworthy origin, so it is not mixed
//     content at all. Turning mixed content on in `capacitor.config.ts`
//     would apply to the RELEASE build too, which is exactly the door
//     the phone's tailnet-TLS ruling closes.
//
//  2. **The loopback Host guard.** `transport.Server.loopbackHostGuard`
//     answers 404 to any non-loopback `Host` header while the listener is
//     bound to loopback, which is the DNS-rebinding defence. A request
//     addressed to `10.0.2.2:<port>` carries exactly such a Host, so the
//     manifest fetch would 404 unless the spec first flipped the whole
//     backend to a LAN bind — persisted settings, a rebind, and a wider
//     listener, for a test that needs none of it.
//
// `adb reverse tcp:<port> tcp:<port>` makes the DEVICE's own loopback
// forward to the host's, so the phone reaches the harness at
// `http://127.0.0.1:<port>` and both problems disappear. The happy
// consequence is that the pairing payload needs no surgery: the harness
// binds loopback, so `MintDevicePairing` already names
// `http://127.0.0.1:<port>` as its endpoint and this spec redeems the
// link exactly as it was minted.
//
// The one thing the emulator still needs is permission to speak cleartext
// to that address, which `mobile/android/app/src/debug/` grants for
// `127.0.0.1` and only there (see mobile/AGENTS.md).
//
// ---------------------------------------------------------------------
// WHY IT OWNS ITS BACKEND
// ---------------------------------------------------------------------
// There is no worker fixture here — this config has no `tests/fixtures.ts`
// — and there could not be one: the port has to exist before `adb reverse`
// can name it, and the reverse forward has to exist before the WebView
// can load anything. So the backend, the forward and the device are one
// fixture chain, torn down in the reverse order they were built.

import { execFile } from 'node:child_process';
import * as fs from 'node:fs';
import * as os from 'node:os';
import * as path from 'node:path';
import { promisify } from 'node:util';

import {
  _android,
  expect,
  test as base,
  type AndroidDevice,
  type Locator,
  type Page,
} from '@playwright/test';

import { prepareEmulatorScreen, tapNode } from './native-controls.js';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import { setScenario, threadToolsScenario } from '../tests/thread-tools-helpers.js';
import { waitForBottomArrival } from '../src/scroll.js';
import { screenshotsOn } from '../src/screenshot.js';
import { unusedPort } from '../src/ports.js';
import { compareBundleVersions } from '../../frontend/src/lib/native/bundleVersion.ts';
import {
  RESULT_LINE,
  advance,
  claudeScenario,
  emit,
  seedAgentThread,
  startMock,
  textLines,
  waitForGate,
} from '../tests/agent-visibility-helpers.js';

const run = promisify(execFile);

/** The shell's application id (`mobile/capacitor.config.ts`, `appId`). */
const SHELL_PACKAGE = 'dev.agentoverflow.app';

/** Its one activity (`mobile/android/app/src/main/AndroidManifest.xml`). */
const SHELL_ACTIVITY = `${SHELL_PACKAGE}/.MainActivity`;

/**
 * The origin `mobile/capacitor.config.ts` fixes and
 * `internal/transport/shellorigin.go` admits as `ShellOrigin`. Asserting
 * it here is the third leg of that agreement: the two constants name each
 * other in comments, and this is the run that catches them disagreeing.
 */
const SHELL_ORIGIN = 'https://shell.agent-overflow.invalid';

/**
 * The intent extras `AndroidTray` puts on a notification's content
 * intent, spelled here rather than imported because Java constants do not
 * cross into TypeScript. A rename on either side is what this pair is for.
 */
const EXTRA_TARGET = 'dev.agentoverflow.app.push.TARGET';
const EXTRA_ID = 'dev.agentoverflow.app.push.ID';
const EXTRA_TAP_SECRET = 'dev.agentoverflow.app.push.TAP_SECRET';

/**
 * The PIN `scripts/android-smoke.sh` sets before the run and clears after.
 * The emulator has no biometric, and `native/lock.ts` passes
 * `allowDeviceCredential: true` precisely so a device without one falls
 * back to the credential it is unlocked with — so the device PIN IS the
 * app lock here, and typing it is answering the real prompt.
 */
const LOCK_PIN = '1234';

/**
 * A real phone instead of the emulator. The credential prompt there is the
 * OWNER'S own lockscreen, and typing `LOCK_PIN` at it would be a wrong-PIN
 * attempt against a real credential — Android escalates repeated wrong
 * attempts into a lockout, so the suite must never type at a prompt it did
 * not provision. With `AO_ANDROID_HUMAN_LOCK=1` the run waits for the owner
 * to answer each prompt themselves (PIN or biometric), which is also the
 * one way the biometric fallback path ever gets exercised: an emulator has
 * no finger. `scripts/android-smoke.sh` skips its PIN provisioning under
 * the same variable.
 */
const HUMAN_LOCK = process.env.AO_ANDROID_HUMAN_LOCK === '1';

/**
 * A real phone can be asleep behind its owner's keyguard, and an activity
 * started there renders frozen: DOM assertions still answer over CDP, but
 * nothing is clickable, because actionability waits on animation frames a
 * dozing display never produces (learned on the first Pixel run, where
 * every case stalled at its first click). So each case first wakes the
 * device and waits for the owner to unlock it — the one thing only they
 * can do. `KEYCODE_WAKEUP` is a no-op on a device that is already awake.
 */
async function awaitOwnerUnlock(device: AndroidDevice): Promise<void> {
  await device.shell('input keyevent KEYCODE_WAKEUP');
  await expect
    .poll(
      async () => {
        const dump = (await device.shell('dumpsys activity activities')).toString();
        return /mKeyguardShowing=false/.test(dump);
      },
      {
        message: 'the owner must unlock the phone before the suite can drive it',
        intervals: [1_000],
        timeout: 180_000,
      },
    )
    .toBe(true);
}

/**
 * Answer the platform credential prompt: typed on the emulator whose PIN
 * the smoke script set, answered by the owner's own hand on a real phone.
 * The generous human timeout is prompt-to-fingers latency, not machinery.
 */
async function passCredentialPrompt(device: AndroidDevice, lock: Locator): Promise<void> {
  // The owner answers in their own time, possibly already: the lock coming
  // down is the evidence either way.
  if (!HUMAN_LOCK) await answerCredentialPrompt(device, lock);
  await expect(lock).toBeHidden({ timeout: HUMAN_LOCK ? 120_000 : 30_000 });
}

/**
 * The emulator's half of `passCredentialPrompt`, which needs no WebView: it
 * types the PIN the smoke script set into the platform prompt. A real phone
 * is never typed at (see HUMAN_LOCK). `lock` only feeds the diagnostics.
 */
async function answerCredentialPrompt(device: AndroidDevice, lock?: Locator): Promise<void> {
  expect(HUMAN_LOCK, "the suite never types at a real phone's prompt").toBe(false);
  // Window focus arrives before the native PIN field is ready on a
  // cold launch. Fill that field through Android's UI selector so no
  // prefix of the PIN is lost during the credential animation.
  try {
    await expect.poll(() => focusedWindow(device), {
      message: 'the platform credential prompt must receive focus',
      timeout: PAIRED_MOUNT_MS,
    })
      .toContain('BiometricPrompt');
    fs.writeFileSync(test.info().outputPath('native-lock-ime.txt'), await device.shell('dumpsys input_method'));
    // A WebView field may have owned the IME before the second pairing.
    // Focus the system field explicitly, as a tap on the prompt would.
    await device.tap({ res: 'com.android.systemui:id/lockPassword' });
    await device.fill({ res: 'com.android.systemui:id/lockPassword', focused: true }, LOCK_PIN);
  } catch (error) {
    await test.info().attach('native-lock-screen', { body: await device.screenshot({ path: test.info().outputPath('native-lock.png') }), contentType: 'image/png' });
    console.info('Native lock focus:', await focusedWindow(device));
    console.info('App lock text:', lock ? await lock.innerText().catch(() => '<not present>') : '<not attached>');
    // Use the driver's existing UiAutomation connection. Android allows
    // only one owner, so a second `uiautomator dump` cannot inspect it.
    // The tree can change under the dump; that must not replace the error.
    const tree = await device.info({ depth: 0 }).catch((dumpError: unknown) => ({ dumpError: String(dumpError) }));
    fs.writeFileSync(test.info().outputPath('native-lock.json'), JSON.stringify(tree, null, 2));
    throw error;
  }
  await device.shell('input keyevent 66');
}

// Playwright 1.62 resolves a WebView's package with `ps -A | grep <pid>`
// and keeps the last matching process, including substring/parent-PID
// matches. Select the documented socket identity from the app's exact PID
// instead, on every launch (including a bundle swap or notification).
async function shellWebView(device: AndroidDevice) {
  let pid = '';
  await expect.poll(async () => {
    pid = (await device.shell(`pidof ${SHELL_PACKAGE}`)).toString().trim();
    return pid;
  }, { message: 'the shell must have one running app process', timeout: WEBVIEW_MS }).toMatch(/^[1-9]\d*$/);
  return device.webView({ socketName: `webview_devtools_remote_${pid}` }, { timeout: WEBVIEW_MS });
}

/**
 * The shell WebView's page. `AndroidWebView.page()` takes no timeout, and an
 * attach that stalls would otherwise hold the case and then its teardown
 * for the whole test timeout each, so the attach gets the WebView's own
 * deadline.
 */
async function shellPage(device: AndroidDevice): Promise<Page> {
  const webView = await shellWebView(device);
  let timer: ReturnType<typeof setTimeout> | undefined;
  const deadline = new Promise<never>((_, reject) => {
    timer = setTimeout(
      () => reject(new Error(`the shell WebView did not attach within ${WEBVIEW_MS}ms`)),
      WEBVIEW_MS,
    );
  });
  try {
    return await Promise.race([webView.page(), deadline]);
  } finally {
    clearTimeout(timer);
  }
}

/** Long enough for a cold WebView on an emulator, short enough to fail. */
const WEBVIEW_MS = 120_000;
/** The pairing screen probes every 3s and awaits a bounded redial after. */
const PAIRED_MOUNT_MS = 60_000;
/**
 * How long the shell's own bundle sync gets to download the harness's
 * bundle and stage it: a few MB over `adb reverse`, then the archive
 * crossing the Capacitor bridge as base64, then the unzip-and-verify.
 */
const BUNDLE_SYNC_MS = 90_000;

// ---------------------------------------------------------------------
// Wire shapes, mirroring internal/app/app_access_types.go.
// ---------------------------------------------------------------------

interface PairingInvite {
  linkId: string;
  url: string;
}

interface PendingPairing {
  linkId: string;
  redeemed?: boolean;
  verificationNumber?: string;
}

interface AccessOverview {
  pendingPairings?: PendingPairing[];
}

interface SeedResult {
  projects: Array<{ projectId: string; path: string; threadIds: string[] }>;
}

/** The `adb` the smoke script found, by the same rule the script uses. */
function adbPath(): string {
  const home = process.env.ANDROID_HOME ?? path.join(os.homedir(), 'Android', 'Sdk');
  return path.join(home, 'platform-tools', 'adb');
}

/** Whether the soft keyboard is on screen, as `dumpsys` reports it. */
async function keyboardShown(device: AndroidDevice): Promise<boolean> {
  const dump = (await device.shell('dumpsys input_method')).toString();
  return /mInputShown=true/.test(dump);
}

/**
 * The hardware back button, pressed for the APP.
 *
 * Opening a thread focuses the composer, and a focused field raises the
 * soft keyboard; a back press with the keyboard up closes the keyboard
 * and reaches nothing else, which is what every phone does. So the
 * keyboard is closed first, by the same key, and the press an assertion
 * is about is the one after it.
 */
async function pressBack(device: AndroidDevice): Promise<void> {
  if (await keyboardShown(device)) {
    await device.shell('input keyevent 4');
    await expect
      .poll(() => keyboardShown(device), { message: 'the first back press must close the keyboard' })
      .toBe(false);
  }
  await device.shell('input keyevent 4');
}

/** The `#pair=` fragment off a minted link, which is all a device needs. */
function fragmentOf(invite: PairingInvite): string {
  const at = invite.url.indexOf('#pair=');
  expect(at, 'a pairing link must carry its payload in the fragment').toBeGreaterThan(-1);
  return invite.url.slice(at);
}

/**
 * Navigate the shell to a `#pair=` fragment and wait for the reload `main.ts`
 * starts on `hashchange`. Issuing a second `page.reload()` right after `goto`
 * races that in-flight navigation and aborts with `net::ERR_ABORTED`.
 */
async function openPairingFragment(page: Page, fragment: string): Promise<void> {
  await Promise.all([
    page.waitForEvent('load'),
    page.goto(`${SHELL_ORIGIN}/${fragment}`),
  ]);
}

/**
 * The window Android currently gives focus to, as `dumpsys` names it.
 *
 * Used to know when the platform's credential prompt is actually up. The
 * prompt is drawn OVER the WebView by the OS, so nothing in the page can
 * see it — but the app's own window losing focus is what a system modal
 * over it means, and that is true of every credential UI regardless of
 * what a given system image calls its activity. Matching on the app's
 * package rather than on the prompt's name is what keeps this from being
 * a guess about one Android build.
 */
async function focusedWindow(device: AndroidDevice): Promise<string> {
  const dump = (await device.shell('dumpsys window')).toString();
  return /mCurrentFocus=(.*)/.exec(dump)?.[1]?.trim() ?? '';
}

/** The owner's half: find the redeemed link, compare the number, confirm. */
async function confirmOnHost(harness: HarnessApp, shownOnDevice: string): Promise<void> {
  let redeemed: PendingPairing | undefined;
  await expect
    .poll(async () => {
      const overview = await harness.rpc<AccessOverview>('GetAccessOverview');
      redeemed = (overview.pendingPairings ?? []).find((p) => p.redeemed);
      return redeemed?.verificationNumber ?? '';
    }, { message: 'the redemption must reach the backend as a pairing awaiting confirmation' })
    // The comparison IS the gate: the number is an HMAC over the key the
    // device actually presented, so a redemption that never crossed the
    // reverse forward could not produce one this side matches.
    .toBe(shownOnDevice);
  await harness.rpc('ConfirmDevicePairing', redeemed!.linkId);
}

/**
 * Pair a device from HERE rather than through the screen, and answer its
 * session credential.
 *
 * The bundle case needs a paired session to read the two routes with, and
 * the screen it would otherwise drive is already proved by the case
 * above. `keyThumbprint` is the device IDENTITY: a fresh string enrols a
 * new device row, which is what this is.
 *
 * The same three lines appear in `tests/compact-shell-origin.spec.ts` and
 * `tests/offhost-helpers.ts`; they are inlined rather than shared because
 * this config has no fixtures file and importing one spec directory's
 * helpers into another's would tie two suites together for a POST.
 */
async function pairOverWire(
  harness: HarnessApp,
  endpoint: string,
  invite: PairingInvite,
  deviceKey: string,
): Promise<string> {
  const payload = JSON.parse(
    Buffer.from(fragmentOf(invite).slice('#pair='.length), 'base64url').toString('utf8'),
  ) as { token: string };
  const redeemed = await fetch(endpoint + '/auth/pair', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      token: payload.token,
      keyThumbprint: deviceKey,
      label: 'Emulator bundle reader',
      platform: 'playwright',
    }),
  });
  expect(redeemed.ok, '/auth/pair must answer a redemption naming a live link').toBe(true);
  const grant = (await redeemed.json()) as { credential: string; pairingId: string };
  await harness.rpc('ConfirmDevicePairing', grant.pairingId);
  return grant.credential;
}

interface ShellFixtures {
  device: AndroidDevice;
  harness: HarnessApp;
  page: Page;
}

const test = base.extend<ShellFixtures>({
  // The emulator or phone the smoke script chose. It passes the serial
  // because `adb devices` may list several and `_android.devices()` has no
  // filter of its own; with none set, the sole device is taken and more
  // than one is an error rather than a coin flip.
  device: async ({}, use) => {
    const wanted = process.env.AO_ANDROID_SERIAL ?? '';
    const devices = await _android.devices();
    expect(devices, 'make e2e-android runs only with a device attached').not.toHaveLength(0);
    const device =
      wanted === ''
        ? devices[0]
        : devices.find((candidate) => candidate.serial() === wanted);
    expect(device, `no attached device answers to serial ${wanted}`).toBeDefined();
    expect(
      wanted !== '' || devices.length === 1,
      'several devices are attached and none was named: set AO_ANDROID_SERIAL',
    ).toBe(true);
    await use(device!);
    await device!.close();
  },

  // The backend, plus the reverse forward that is the only reason the
  // phone can reach it. Torn down in the order it was built up, so a
  // failed run does not leave a forward pointing at a dead port.
  harness: async ({ device }, use) => {
    const liveRelay = process.env.AO_LIVE_PUSH_RELAY_URL ?? '';
    const harness = await launchHarness(
      liveRelay !== '' ? { env: { AO_LIVE_PUSH_RELAY_URL: liveRelay } } : undefined,
    );
    const port = String(harness.bootstrap.port);
    const serial = device.serial();
    await run(adbPath(), ['-s', serial, 'reverse', `tcp:${port}`, `tcp:${port}`]);
    try {
      await use(harness);
    } finally {
      await run(adbPath(), ['-s', serial, 'reverse', '--remove', `tcp:${port}`]).catch(
        () => undefined,
      );
      await harness.close();
    }
  },

  // The shell's own WebView, as an ordinary Playwright Page. Everything
  // after this line is the same API every other spec in this repo uses,
  // which is the point: the app under test is the app that ships, in the
  // container that ships it.
  //
  // Every case starts from a phone that has never paired, on a process
  // that just started: the data is cleared and the app relaunched HERE,
  // so a case that failed with the credential prompt still up (which
  // pauses the WebView, and its timers with it) cannot strand the next
  // one at "Waiting for confirmation". The permission is granted again
  // after the clear, because the prompt it would otherwise raise is a
  // dialog no assertion here is about.
  page: async ({ device, harness: _harness }, use, testInfo) => {
    if (HUMAN_LOCK) await awaitOwnerUnlock(device);
    else await prepareEmulatorScreen(device);
    await device.shell(`pm clear ${SHELL_PACKAGE}`);
    // The emulator retains this app-op across pm clear and APK replacements.
    if (!HUMAN_LOCK) await device.shell(`appops set ${SHELL_PACKAGE} REQUEST_INSTALL_PACKAGES default`);
    await device.shell(`pm grant ${SHELL_PACKAGE} android.permission.POST_NOTIFICATIONS`);
    await device.shell(`am start -n ${SHELL_ACTIVITY}`);
    const shell = await shellPage(device);
    try {
      await use(shell);
    } finally {
      if (testInfo.status !== testInfo.expectedStatus) {
        try {
          const screenshot = testInfo.outputPath('failed-device-screen.png');
          await device.screenshot({ path: screenshot });
          await testInfo.attach('failed-device-screen', { path: screenshot, contentType: 'image/png' });
          const page = await shellPage(device);
          const state = await page.evaluate(() => ({
            selected: localStorage.getItem('agent-overflow:frontend:selected-computer'),
            endpoints: localStorage.getItem('agent-overflow:backendEndpoints'),
            routes: Object.fromEntries(Object.keys(localStorage).filter((key) => key.startsWith('agent-overflow:computerRoutes:')).map((key) => [key, localStorage.getItem(key)])),
          }));
          console.info('Connection diagnostic:', JSON.stringify(state));
          await testInfo.attach('connection-selection', { body: JSON.stringify(state, null, 2), contentType: 'application/json' });
          await testInfo.attach('failed-shell-screen', { body: await page.locator('body').ariaSnapshot(), contentType: 'text/plain' });
        } catch (error) {
          await testInfo.attach('connection-diagnostic-error', { body: String(error), contentType: 'text/plain' });
        }
      }
      // Stop native retries before the harness removes its reverse listener.
      // Otherwise they outlive this case and can hit another test's port.
      await device.shell(`am force-stop ${SHELL_PACKAGE}`);
    }
  },
});

test('the shell boots at its own origin, pairs, unlocks, and navigates', async ({
  device,
  harness,
  page,
}) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'shell-boot',
        repo: {
          commits: [{ message: 'init', files: { 'README.md': '# Seeded\n', 'sample.ts': 'const greeting = "before";\n' } }],
          dirty: { 'sample.ts': 'const greeting = "after";\n' },
        },
        threads: [
          {
            // A thread with a real turn: a draft row is hidden from the
            // sidebar, so a seed without one would assert on nothing.
            title: 'Shell boot thread',
            provider: 'claude',
            turns: [{ userText: 'hello', items: [{ kind: 'assistant_text',
              summary: 'hi\n\n```sh\necho "hello"\n```\n\n```toml\nname = "hello"\n```',
            }] }],
          },
        ],
      },
    ],
  });
  expect(seed.projects[0].threadIds, 'the fixture must seed one visible thread').toHaveLength(1);

  // --- The door: a `#pair=` hash on the shell's own origin -------------
  // `main.ts` checks the hash BEFORE the first-run screen for every
  // client, and on a shell it adopts the payload's endpoint through
  // `native/boot.adoptPairingEndpoint` before the pairing screen issues
  // its first request. That contract is what makes this navigation the
  // whole setup: no QR camera, no typed link, and no test-only door.
  //
  // The goto changes the hash on the shell's own origin, and `main.ts`'s
  // `hashchange` listener reloads the document so `mountApp` runs fresh with
  // the `#pair=` fragment present.
  const invite = await harness.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full');
  const privatePairing = JSON.parse(Buffer.from(fragmentOf(invite).slice(6), 'base64url').toString('utf8')) as { certFingerprint?: string; backendId: string };
  expect(privatePairing.certFingerprint, 'the native path must verify the real private certificate').toMatch(/^sha256:[0-9a-f]{64}$/);
  await openPairingFragment(page, fragmentOf(invite));

  // --- 1. The bundle booted under the fixed origin ---------------------
  // The agreement `mobile/capacitor.config.ts` and
  // `internal/transport/shellorigin.go` make with each other, checked
  // from inside the running WebView rather than from either constant.
  expect(await page.evaluate(() => window.location.origin)).toBe(SHELL_ORIGIN);

  // --- 2. Pairing completes across the reverse forward -----------------
  await expect(page.getByRole('heading', { name: 'Pair this device' })).toBeVisible();
  await page.getByLabel('Device name').fill('Emulator shell');
  await page.getByRole('button', { name: 'Pair' }).click();
  const shown = page.getByLabel('Verification number');
  await expect(shown).toBeVisible();
  await confirmOnHost(harness, ((await shown.textContent()) ?? '').trim());

  expect(await page.evaluate((id) => JSON.parse(localStorage.getItem('agent-overflow:backendEndpoints') ?? '{}')[id], privatePairing.backendId))
    .toBe(`https://127.0.0.1:${harness.bootstrap.port}`);

  // --- 3. The lock gates the app, and the device credential passes it --
  // The lock screen is mounted BEFORE the app so a phone never flashes a
  // transcript on its way to being locked, so this assertion also proves
  // the gate is in front rather than behind.
  let lock = page.getByTestId('app-lock');
  await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await expect
    .poll(
      async () => {
        const focus = await focusedWindow(device);
        return focus !== '' && !focus.includes(SHELL_PACKAGE);
      },
      { message: "the platform's own credential prompt must take focus off the app" },
    )
    .toBe(true);
  await passCredentialPrompt(device, lock);
  if (!HUMAN_LOCK) {
    // Verified after pairing + lock so PairingScreen itself exercised the cold
    // uncached hardware-keystore availability probe during pairing.
    const bioAvail = await page.evaluate(async () => {
      const cap = (window as unknown as {
        Capacitor?: {
          Plugins?: {
            BiometricKey?: { isAvailable(): Promise<{ available: boolean; reason: string }> };
          };
        };
      }).Capacitor;
      return cap?.Plugins?.BiometricKey?.isAvailable() ?? null;
    });
    expect(
      bioAvail,
      'software-only emulator must report no_hardware_keystore so PairingScreen skips the biometric enrollment offer',
    ).toMatchObject({ available: false, reason: 'no_hardware_keystore' });
  }

  // --- 4. The app is behind it, warm, with the seeded row --------------
  let row = page.getByTestId('thread-row').filter({ hasText: 'Shell boot thread' });
  await expect(row).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'list');

  // Age the real key-bound session and reload. Renewal must cross the
  // native private-TLS HTTP adapter and preserve this computer's pairing.
  const oldSession = await page.evaluate((id) => {
    const key = `agent-overflow:deviceSession:${id}`;
    const held = JSON.parse(localStorage.getItem(key)!);
    if (held.proofKind !== 'key' || held.refreshRecovery !== true) throw new Error('native renewal prerequisites missing');
    held.expiresAtMs = 1;
    delete held.refreshRecovery; // A pairing saved before recovery negotiation.
    localStorage.setItem(key, JSON.stringify(held));
    return { id: held.sessionId as string, secret: held.refreshSecret as string };
  }, privatePairing.backendId);
  await page.reload();
  await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await passCredentialPrompt(device, lock);
  await expect(row).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await expect.poll(() => page.evaluate(({ backend, before }) => {
    const held = JSON.parse(localStorage.getItem(`agent-overflow:deviceSession:${backend}`)!);
    return held.sessionId === before.id && held.refreshSecret !== before.secret && !held.pendingNextSecret && held.expiresAtMs > Date.now();
  }, { backend: privatePairing.backendId, before: oldSession }), {
    message: 'native renewal must preserve the pairing and finish its saved operation',
    timeout: PAIRED_MOUNT_MS,
  }).toBe(true);

  // The paired origin now disappears while the same computer is available
  // through its advertised LAN listener. This goes through the actual native
  // TLS bridge (Playwright request routing cannot intercept those requests).
  const network = await harness.rpc<Record<string, unknown>>('GetNetworkSettings');
  await harness.rpc('SetNetworkSettings', { ...network, bindAll: true });
  await page.reload();
  await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await passCredentialPrompt(device, lock);
  await expect(row).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await expect.poll(() => page.evaluate((id) => {
    const profile = JSON.parse(localStorage.getItem(`agent-overflow:computerRoutes:${id}`) ?? '{}');
    return (profile.routes ?? []).some((route: { endpoint: string }) => !route.endpoint.includes('127.0.0.1'));
  }, privatePairing.backendId), { message: 'the authenticated manifest advertises a reachable LAN route' }).toBe(true);
  await page.evaluate((id) => {
    const key = `agent-overflow:deviceSession:${id}`;
    const held = JSON.parse(localStorage.getItem(key)!);
    held.expiresAtMs = 1;
    localStorage.setItem(key, JSON.stringify(held));
  }, privatePairing.backendId);
  // Removing an adb reverse listener leaves established TCP streams alive
  // (verified with an isolated socket exchange). A WebView reload also keeps
  // the native HTTP client's connection pool. Cold-start to actually remove
  // the old route, while preserving all pairing and renewal state. Stop the
  // app before removing the listener: ADB 37 aborts its server if a reconnect
  // races removal ("handle_packet disallowed connect").
  await device.shell(`am force-stop ${SHELL_PACKAGE}`);
  await run(adbPath(), ['-s', device.serial(), 'reverse', '--remove', `tcp:${harness.bootstrap.port}`]);
  await device.shell(`am start -n ${SHELL_ACTIVITY}`);
  page = await shellPage(device);
  lock = page.getByTestId('app-lock');
  row = page.getByTestId('thread-row').filter({ hasText: 'Shell boot thread' });
  await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await passCredentialPrompt(device, lock);
  await expect(row).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await expect.poll(() => page.evaluate(({ id, sessionId }) => {
    const held = JSON.parse(localStorage.getItem(`agent-overflow:deviceSession:${id}`)!);
    const profile = JSON.parse(localStorage.getItem(`agent-overflow:computerRoutes:${id}`) ?? '{}');
    return {
      sessionMatches: held.sessionId === sessionId,
      renewed: held.expiresAtMs > Date.now(),
      noPending: !held.pendingNextSecret,
      lastEndpoint: profile.lastEndpoint ?? '',
    };
  }, { id: privatePairing.backendId, sessionId: oldSession.id }), { message: 'LAN selection and renewal preserve the original pairing' }).toMatchObject({
    sessionMatches: true, renewed: true, noPending: true,
    lastEndpoint: expect.stringMatching(/^https:\/\/(?!127\.0\.0\.1[:/])/),
  });

  // --- 5. A tap opens the thread ---------------------------------------
  await row.click();
  await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'thread');
  await expect(page.getByTestId('chat-header-title')).toHaveText('Shell boot thread');

  // This shell has only a UUID pairing, no HOME transport. Both reported
  // languages must receive real spans through the native rendering service.
  for (const lang of ['sh', 'toml']) {
    await expect(page.locator(`[data-code-lang="${lang}"] .syntax-string`).first()).toBeAttached();
  }
  await expect(page.getByText(/Syntax highlighting unavailable/)).toHaveCount(0);

  // Review highlighting uses the owning workspace for contextual spans,
  // with the same UUID-only native transport and schema gate.
  await page.getByTestId('review-toggle').click();
  const review = page.locator('section[data-pane-kind="review"]');
  await expect(review).toBeVisible();
  await expect(review.locator('.syntax-string').first()).toBeAttached();
  await expect(page.getByText(/Syntax highlighting unavailable/)).toHaveCount(0);
  await page.getByTestId('review-close').click();
  await expect(page.getByTestId('chat-header-title')).toBeVisible();

  // The first capture must work through the runtime permission prompt too.
  if (HUMAN_LOCK) await device.shell(`pm grant ${SHELL_PACKAGE} android.permission.CAMERA`);
  const camera = (await device.shell('cmd package resolve-activity --brief -a android.media.action.IMAGE_CAPTURE'))
    .toString().trim().split('\n').at(-1)?.split('/')[0];
  expect(camera, 'the test device needs a camera app').toMatch(/^[a-z][\w.]+$/);
  if (!HUMAN_LOCK) {
    // The stock emulator camera has its own first-launch location prompt.
    // Leave our app's camera permission unset to exercise its real prompt.
    await device.shell(`pm grant ${camera} android.permission.ACCESS_COARSE_LOCATION`);
    await device.shell(`pm grant ${camera} android.permission.ACCESS_FINE_LOCATION`);
    await device.shell(`am force-stop ${camera}`);
  }
  for (const choice of ['Take photo', 'Photos', 'Files']) {
    const input = page.getByLabel('Choose attachments');
    await input.evaluate((element) => {
      element.removeAttribute('data-picker-canceled');
      element.addEventListener('cancel', () => element.setAttribute('data-picker-canceled', 'true'), { once: true });
    });
    await page.getByTestId('composer-attach').click();
    await page.getByRole('menuitem', { name: choice, exact: true }).click();
    if (choice === 'Take photo' && !HUMAN_LOCK) {
      await tapNode(device, { res: /.*:id\/permission_allow_foreground_only_button/ });
    }
    await expect.poll(async () => {
      const focus = await focusedWindow(device);
      return focus !== '' && !focus.includes(SHELL_PACKAGE);
    }, { message: `${choice} must open the platform file picker` }).toBe(true);
    if (choice === 'Take photo') await expect.poll(() => focusedWindow(device)).toContain(camera!);
    // Dismiss the picker with one Back. pressBack is for APP navigation:
    // its keyboard preflight can count the paused composer's stale IME and
    // send a second Back after the picker has already returned to the app.
    await device.shell('input keyevent 4');
    await expect.poll(() => focusedWindow(device), { message: `${choice} cancellation must return to the app` })
      .toContain(SHELL_PACKAGE);
    await expect(input).toHaveAttribute('data-picker-canceled', 'true');
    await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'thread');
  }

  // The stock emulator camera must return a real JPEG through Capacitor's
  // content URI and the same private-TLS upload as selected files.
  async function capturePhoto(): Promise<void> {
    await page.getByTestId('composer-attach').click();
    await page.getByRole('menuitem', { name: 'Take photo', exact: true }).click();
    await expect.poll(() => focusedWindow(device)).toContain(camera!);
    await tapNode(device, { desc: 'Shutter', enabled: true });
    try {
      await tapNode(device, { res: `${camera}:id/done_button` });
    } catch (error) {
      const screenshot = test.info().outputPath('camera-confirmation-failure.png');
      await device.screenshot({ path: screenshot });
      await test.info().attach('camera-confirmation-failure', { path: screenshot, contentType: 'image/png' });
      // The stock camera can stall in a capture; its own log says where.
      const cameraLog = test.info().outputPath('camera-confirmation-logcat.txt');
      fs.writeFileSync(cameraLog, await device.shell(`logcat -d -v time -t 2000 --pid=$(pidof ${camera})`).catch((logError) => `logcat failed: ${logError}`));
      await test.info().attach('camera-confirmation-logcat', { path: cameraLog, contentType: 'text/plain' });
      throw error;
    }
    const captured = page.getByRole('button', { name: /^Remove JPEG_.*\.jpg$/ });
    await expect(captured).toBeVisible();
    await expect(page.getByRole('textbox', { name: 'Message Input', exact: true })).toHaveValue(/\[Image #1\]/);
    await captured.click();
  }
  if (!HUMAN_LOCK) {
    await capturePhoto();
    await capturePhoto();
  }

  // Bytes must cross the native private-TLS bridge, not just open a chooser.
  await page.getByLabel('Choose attachments').setInputFiles({
    name: 'lan-transfer.txt', mimeType: 'text/plain', buffer: Buffer.alloc(256 * 1024, 'x'),
  });
  await expect(page.getByLabel('Remove lan-transfer.txt')).toBeVisible();
  await page.getByLabel('Remove lan-transfer.txt').click();

  // Back during a live turn must navigate, never execute Escape's interrupt.
  const threadId = seed.projects[0].threadIds[0];
  await harness.rpc('HarnessSetScenario', {
    scenario: claudeScenario('back-keeps-working', [
      emit(textLines('msg-working', 'Keep working while I navigate.')),
      { waitSignal: { name: 'finish-after-back' } },
      emit(textLines('msg-background', 'Progress while the app was backgrounded.')),
      { waitSignal: { name: 'finish-while-offline' } },
      emit([...textLines('msg-offline', 'Finished while the phone was offline.'), RESULT_LINE]),
    ]),
  });
  const mockId = await startMock(harness, threadId);
  await harness.send(threadId, 'keep working');
  await waitForGate(harness, 'finish-after-back');
  await expect(page.getByRole('button', { name: 'Interrupt current turn', exact: true })).toBeVisible();
  await page.getByLabel('Message Input').focus();

  // --- 6. The hardware back button reaches showCompactList -------------
  // KEYCODE_BACK. It arrives as the Capacitor App plugin's `backButton`
  // event, which `native/lifecycle.ts` turns into `showCompactList` — and
  // that path exists ONLY on a device, which is the whole reason this
  // file is not a `compact-*.spec.ts`.
  await pressBack(device);
  await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'list');
  expect((await harness.rpc<{ activeTurn?: unknown }>('GetThreadLiveState', threadId)).activeTurn).toBeTruthy();
  // Reuse the live turn to exercise Android pause/resume through the real
  // bridge. A connected banner alone cannot prove that its watch recovered.
  await row.click();
  const stop = page.getByRole('button', { name: 'Interrupt current turn', exact: true });
  const pidBeforePause = (await device.shell(`pidof ${SHELL_PACKAGE}`)).toString().trim();
  await device.shell('input keyevent KEYCODE_HOME');
  await expect(lock).toBeAttached(); // The native pause event covered the app.
  await advance(harness, mockId, 'finish-after-back');
  await waitForGate(harness, 'finish-while-offline');
  await device.shell(`am start -n ${SHELL_ACTIVITY}`);
  await expect(lock).toBeHidden(); // A short trip does not require another PIN.
  await expect(page.getByText('Progress while the app was backgrounded.', { exact: true })).toBeVisible();
  await expect(stop).toBeVisible();

  // Only the disposable emulator's radios are ours to change. Unlike browser
  // route interception, this disconnects the native pinned OkHttp socket too.
  // The old reverse listener was removed above, so no loopback route survives.
  if (!HUMAN_LOCK) {
    const wifi = (await device.shell('settings get global wifi_on')).toString().trim() === '1';
    const data = (await device.shell('settings get global mobile_data')).toString().trim() === '1';
    const banner = page.getByTestId('transport-status-banner');
    try {
      await device.shell('svc wifi disable');
      await device.shell('svc data disable');
      await expect(banner).toHaveAttribute('data-status', 'reconnecting', { timeout: PAIRED_MOUNT_MS });
      await device.shell('input keyevent KEYCODE_HOME');
      await expect(lock).toBeAttached();
      await advance(harness, mockId, 'finish-while-offline');
      await harness.waitForEvent('provider:turn_completed');
      expect((await harness.rpc<{ activeTurn?: unknown }>('GetThreadLiveState', threadId)).activeTurn).toBeFalsy();
      await device.shell(`am start -n ${SHELL_ACTIVITY}`);
      await expect(lock).toBeHidden();
      await expect(banner).toHaveAttribute('data-status', 'reconnecting');
      await expect(page.getByText('Finished while the phone was offline.', { exact: true })).toHaveCount(0);
    } finally {
      if (wifi) await device.shell('svc wifi enable');
      if (data) await device.shell('svc data enable');
    }
  } else {
    await advance(harness, mockId, 'finish-while-offline');
    await harness.waitForEvent('provider:turn_completed');
  }
  await expect(page.getByText('Finished while the phone was offline.', { exact: true })).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await expect(page.getByText('Progress while the app was backgrounded.', { exact: true })).toHaveCount(1);
  await expect(stop).toHaveCount(0);
  await expect(page.getByLabel('Message Input')).toBeEnabled();
  expect((await device.shell(`pidof ${SHELL_PACKAGE}`)).toString().trim(), 'recovery must not require restarting the app').toBe(pidBeforePause);
  if (!HUMAN_LOCK) await capturePhoto();
  await pressBack(device);
  await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'list');

  // Retire every saved route by changing the host's port. The offline
  // computer's address repair must retain its native pairing and thread.
  const repairedPort = await unusedPort();
  const repairedOrigin = await page.evaluate(({ id, port }) => {
    const profile = JSON.parse(localStorage.getItem(`agent-overflow:computerRoutes:${id}`)!);
    const endpoint = new URL(profile.lastEndpoint);
    endpoint.port = String(port);
    return endpoint.origin;
  }, { id: privatePairing.backendId, port: repairedPort });
  const currentNetwork = await harness.rpc<Record<string, unknown>>('GetNetworkSettings');
  await harness.rpc('SetNetworkSettings', { ...currentNetwork, listenPort: repairedPort });
  await page.reload();
  await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await passCredentialPrompt(device, lock);
  await expect(row).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await page.getByRole('button', { name: 'Settings', exact: true }).click();
  await page.getByRole('tab', { name: 'Computers', exact: true }).click();
  const computer = page.getByTestId('attached-machine');
  await computer.getByTestId('computer-row-toggle').click();
  await computer.getByRole('button', { name: 'Change address' }).click();
  await computer.getByLabel('New computer address').fill(repairedOrigin);
  await computer.getByRole('button', { name: 'Verify & reconnect' }).click();
  await expect(computer).toContainText('Connected', { timeout: PAIRED_MOUNT_MS });
  expect(await page.evaluate((id) => JSON.parse(localStorage.getItem(`agent-overflow:deviceSession:${id}`)!).sessionId, privatePairing.backendId)).toBe(oldSession.id);
  await page.getByRole('button', { name: 'Close Settings', exact: true }).click();
  await row.click();
  await expect(page.getByTestId('chat-header-title')).toHaveText('Shell boot thread');

  // --- 7. The Capacitor bridge is really in the page -------------------
  // `isNativeShell()` branches every seam in `frontend/src/lib/native/` on
  // this, and every unit test for those seams stubs it. This is the one
  // place the real bridge answers.
  expect(
    await page.evaluate(
      () =>
        (window as Window & { Capacitor?: { isNativePlatform?: () => boolean } }).Capacitor
          ?.isNativePlatform?.() === true,
    ),
  ).toBe(true);
});

test('new pairings preserve a legacy first computer and removing it preserves the other computer', async ({ device, harness, page }) => {
  const second = await launchHarness();
  const port = String(second.bootstrap.port);
  await run(adbPath(), ['-s', device.serial(), 'reverse', `tcp:${port}`, `tcp:${port}`]);
  async function pair(computer: HarnessApp): Promise<string> {
    const invite = await computer.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full');
    const payload = JSON.parse(Buffer.from(fragmentOf(invite).slice(6), 'base64url').toString('utf8')) as { backendId: string };
    await openPairingFragment(page, fragmentOf(invite));
    await expect(page.getByRole('heading', { name: 'Pair this device' })).toBeVisible();
    await page.getByRole('button', { name: 'Pair', exact: true }).click();
    const verification = page.getByLabel('Verification number');
    await expect(verification).toBeVisible();
    await confirmOnHost(computer, (await verification.textContent())!.trim());
    const lock = page.getByTestId('app-lock');
    await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
    await passCredentialPrompt(device, lock);
    return payload.backendId;
  }
  async function settings(name: string): Promise<void> {
    await page.getByRole('button', { name: 'Settings', exact: true }).click();
    await page.getByRole('tab', { name, exact: true }).click();
  }
  try {
    for (const [computer, title] of [[harness, 'First computer thread'], [second, 'Second computer thread']] as const) {
      await computer.rpc('HarnessSeed', { projects: [{ name: title, repo: { commits: [{ files: { 'README.md': title } }] }, threads: [{ title, turns: [{ userText: 'Hello', items: [{ kind: 'assistant_text', summary: 'Ready' }] }] }] }] });
    }
    const firstId = await pair(harness);
    await expect(page.getByTestId('thread-row').filter({ hasText: 'First computer thread' })).toBeVisible();
    // An older install can retain both legacy HOME and UUID slots for this
    // same computer. The real native boot must expose one catalog owner,
    // including when restoring a draft through the thread-scoped RPC.
    const [firstThread] = await harness.rpc<Array<{ id: string }>>('ListThreads');
    const draftText = 'Draft survives duplicate connection repair';
    await harness.rpc('SaveDraft', firstThread.id, draftText, [], [], null);
    await page.evaluate((id) => {
      localStorage.setItem('agent-overflow:deviceSession', localStorage.getItem(`agent-overflow:deviceSession:${id}`)!);
      const endpoints = JSON.parse(localStorage.getItem('agent-overflow:backendEndpoints')!);
      endpoints[''] = endpoints[id];
      localStorage.setItem('agent-overflow:backendEndpoints', JSON.stringify(endpoints));
    }, firstId);
    await page.reload();
    const restoredLock = page.getByTestId('app-lock');
    await expect(restoredLock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
    await passCredentialPrompt(device, restoredLock);
    const restoredThread = page.getByTestId('thread-row').filter({ hasText: 'First computer thread' });
    await expect(restoredThread).toHaveCount(1);
    await restoredThread.click();
    await expect(page.locator('textarea')).toHaveValue(draftText);
    await expect(page.getByText(/Two computers claim this conversation/)).toHaveCount(0);
    await page.getByTestId('compact-back').click();
    await settings('Typography');
    const font = page.getByTestId('settings-font-size');
    await font.selectOption('17');
    const size = await page.evaluate(() => getComputedStyle(document.documentElement).fontSize);
    // Fixture for an already-installed phone: older builds stored their
    // first pairing under the empty key. The signing key is per frontend;
    // the credential and exact-origin pin are unchanged by this fixture.
    const credential = await page.evaluate((id) => {
      const key = `agent-overflow:deviceSession:${id}`;
      const session = localStorage.getItem(key)!;
      localStorage.setItem('agent-overflow:deviceSession', session);
      localStorage.removeItem(key);
      // Legacy installs selected their first computer through HOME as well.
      // Do not leave a modern UUID selection after moving its pairing slot.
      localStorage.setItem('agent-overflow:frontend:selected-computer', JSON.stringify(''));
      const endpoints = JSON.parse(localStorage.getItem('agent-overflow:backendEndpoints')!);
      endpoints[''] = endpoints[id];
      delete endpoints[id];
      localStorage.setItem('agent-overflow:backendEndpoints', JSON.stringify(endpoints));
      return session;
    }, firstId);
    const secondId = await pair(second);
    expect(await page.evaluate(() => localStorage.getItem('agent-overflow:deviceSession'))).toBe(credential);
    await expect(page.getByTestId('thread-row').filter({ hasText: 'Second computer thread' })).toBeVisible();
    try {
      await expect(page.getByTestId('thread-row').filter({ hasText: 'First computer thread' })).toBeVisible();
    } catch (error) {
      // Addresses and UI state only: never attach paired credentials.
      console.info('Paired computer addresses:', await page.evaluate(() => localStorage.getItem('agent-overflow:backendEndpoints')));
      await settings('Computers');
      await test.info().attach('computers-state', { body: await page.locator('body').ariaSnapshot(), contentType: 'text/plain' });
      throw error;
    }
    await harness.stop();
    await settings('Computers');
    const first = page.getByTestId('home-computer');
    // Remove is under the expanded row's More options.
    await first.getByTestId('computer-row-toggle').click();
    await first.getByText('More options', { exact: true }).click();
    await first.getByRole('button', { name: 'Remove', exact: true }).click();
    await first.getByRole('button', { name: 'Confirm remove', exact: true }).click();
    const lock = page.getByTestId('app-lock');
    await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
    await passCredentialPrompt(device, lock);
    await expect(page.getByTestId('thread-row').filter({ hasText: 'Second computer thread' })).toBeVisible();
    await expect(page.getByTestId('thread-row').filter({ hasText: 'First computer thread' })).toHaveCount(0);
    expect(await page.evaluate(() => Object.keys(JSON.parse(localStorage.getItem('agent-overflow:backendEndpoints')!)))).toEqual([secondId]);
    expect(await page.evaluate(() => getComputedStyle(document.documentElement).fontSize)).toBe(size);
    await expect(page.getByTestId('transport-status-banner')).toBeHidden();
    // Desktop-only sections stay hidden on the phone shell, and editing a
    // phone-local setting after the old HOME slot is gone must persist
    // locally without touching the remaining paired computer.
    await page.getByRole('button', { name: 'Settings', exact: true }).click();
    await expect(page.getByRole('tab', { name: 'Keybindings', exact: true })).toHaveCount(0);
    await expect(page.getByRole('tab', { name: 'Editor', exact: true })).toHaveCount(0);
    await page.getByRole('tab', { name: 'Typography', exact: true }).click();
    const fontAfterRemove = page.getByTestId('settings-font-size');
    await expect(fontAfterRemove).toBeVisible();
    await fontAfterRemove.selectOption('19');
    const updatedSize = await page.evaluate(() => getComputedStyle(document.documentElement).fontSize);
    expect(updatedSize).not.toBe(size);
    await page.reload();
    await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
    await passCredentialPrompt(device, lock);
    expect(await page.evaluate(() => getComputedStyle(document.documentElement).fontSize)).toBe(updatedSize);
    const hostPrefs = await second.rpc<string>('GetClientPreferences');
    expect(hostPrefs).toBe('');
  } finally {
    await run(adbPath(), ['-s', device.serial(), 'reverse', '--remove', `tcp:${port}`]).catch(() => undefined);
    await second.close();
  }
});

async function pairAndUnlock(harness: HarnessApp, page: Page, device: AndroidDevice): Promise<void> {
  const invite = await harness.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full');
  await openPairingFragment(page, fragmentOf(invite));
  await expect(page.getByRole('heading', { name: 'Pair this device' })).toBeVisible();
  await page.getByRole('button', { name: 'Pair', exact: true }).click();
  const shown = page.getByLabel('Verification number');
  await expect(shown).toBeVisible();
  await confirmOnHost(harness, ((await shown.textContent()) ?? '').trim());
  const lock = page.getByTestId('app-lock');
  await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await passCredentialPrompt(device, lock);
}

test('a timeline pull and a successful Send dismiss the system keyboard', async ({ device, harness, page }) => {
  const { projects: [project] } = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: 'keyboard',
      repo: { commits: [{ files: { 'README.md': 'ok' } }] },
      threads: [{ title: 'Keyboard thread', provider: 'claude',
        turns: Array.from({ length: 18 }, (_, i) => ({
          userText: `Question ${i}`, items: [{ kind: 'assistant_text', summary: `Answer ${i}` }],
        })),
      }],
    }],
  });
  const threadId = project.threadIds[0];
  await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('keyboard', [emit([RESULT_LINE])]) });
  await pairAndUnlock(harness, page, device);
  await page.getByTestId('thread-row').filter({ hasText: 'Keyboard thread' }).click();
  await startMock(harness, threadId);
  const input = page.getByLabel('Message Input');
  const bottom = () => page.getByTestId('composer-overlay').evaluate(el => el.getBoundingClientRect().bottom);
  const closed = await bottom();
  await input.click();
  const draft = 'Check that the draft keeps its height through a pull, including when the gesture is cancelled. '.repeat(3).trim();
  await input.fill(draft);
  await expect.poll(() => keyboardShown(device)).toBe(true);
  await expect.poll(bottom).toBeLessThan(closed - 100);
  const shown = await bottom();
  const viewport = () => page.evaluate(() => window.innerHeight);
  const shownViewport = await viewport();
  const scroll = page.getByTestId('message-timeline-scroll');
  await waitForBottomArrival(scroll);
  const position = () => scroll.evaluate(el => el.scrollTop);
  const initial = await position();
  expect(initial).toBeGreaterThan(closed);
  const draftHeight = () => input.evaluate(el => el.clientHeight);
  const typingHeight = await draftHeight();
  // Hold midway. A blur on release alone leaves the draft stationary,
  // and an unadjusted overlay jumps behind the still-visible keyboard.
  const cdp = await page.context().newCDPSession(page);
  const move = (y: number) => cdp.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: [{ x: 130, y }] });
  try {
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x: 130, y: 130 }] });
    await move(160);
    await move(200);
    await expect.poll(bottom).toBeGreaterThan(shown + 25);
    expect(await bottom()).toBeLessThan(closed - 25);
    // The keyboard is taller than this drag. A premature full-height
    // viewport clamps the scroll position by the entire keyboard height.
    expect(initial - await position()).toBeLessThan(120);
    if (screenshotsOn) await device.screenshot({ path: test.info().outputPath('keyboard-pull.png') });
    expect(await draftHeight()).toBe(typingHeight);
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchCancel', touchPoints: [] });
    await expect.poll(viewport).toBe(shownViewport);
    await expect.poll(() => input.evaluate(el => el.closest<HTMLElement>('[data-chat-column]')?.style.marginBottom)).toBe('');
    await expect.poll(bottom).toBeCloseTo(shown, 0);
    await expect(input).toBeFocused();
    expect(initial - await position()).toBeLessThan(120);
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x: 130, y: 130 }] });
    await move(170);
    await move(270);
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
  } finally {
    await cdp.detach();
  }
  await expect.poll(bottom).toBeCloseTo(closed, 0);
  await expect.poll(() => keyboardShown(device)).toBe(false);
  await expect.poll(draftHeight).toBeGreaterThan(typingHeight);
  await expect(input).toHaveValue(draft);
  await input.click();
  await expect.poll(() => keyboardShown(device)).toBe(true);
  await page.getByTestId('composer-send').click();
  await expect(page.getByText(draft, { exact: true })).toHaveCount(1);
  await expect.poll(() => keyboardShown(device)).toBe(false);
});

test('Save Image writes the original from a paired computer to an Android document', async ({ device, harness, page }) => {
  test.skip(HUMAN_LOCK, 'this case drives the emulator document picker and checks its Downloads directory');
  const name = `ao-${Date.now()}.svg`;
  const svg = '<svg xmlns="http://www.w3.org/2000/svg" width="80" height="80"><rect width="80" height="80" fill="green"/></svg>';
  await harness.rpc('HarnessSeed', {
    projects: [{
      name: 'shell-download',
      repo: { commits: [{ message: 'chart', files: { [name]: svg } }] },
      threads: [{ title: 'Save chart', provider: 'claude', turns: [{
        userText: 'hi', items: [{ kind: 'assistant_text', summary: `![Chart](${name})` }],
      }] }],
    }],
  });
  await pairAndUnlock(harness, page, device);
  await page.getByTestId('thread-row').filter({ hasText: 'Save chart' }).click();
  const image = page.locator('img[data-markdown-image-src]');
  await expect(image).toBeVisible();
  await image.dispatchEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 64, clientY: 128 });
  await page.getByRole('menuitem', { name: 'Save Image' }).click({ noWaitAfter: true });
  const path = `/sdcard/Download/${name}`;
  try {
    await tapNode(device, { text: /^(SAVE|Save)$/, enabled: true });
    await expect.poll(async () => (await device.shell(`cat ${path}`)).toString()).toBe(svg);
  } finally {
    await device.shell(`rm -f ${path}`);
  }
});

test('a remote website waits for confirmation and opens outside the Android shell', async ({ device, harness, page }) => {
  const { projects: [project] } = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: 'shell-preview',
      repo: { commits: [{ files: { 'README.md': 'ok' } }] },
      threads: [{ title: 'Website preview', provider: 'claude', turns: [{ userText: 'hi', items: [{ kind: 'assistant_text', summary: 'ok' }] }] }],
    }],
  });
  await pairAndUnlock(harness, page, device);
  await page.getByTestId('thread-row').filter({ hasText: 'Website preview' }).click();
  await expect(page.getByTestId('chat-header-title')).toHaveText('Website preview');
  const server = 'ao-browser-tools';
  await setScenario(harness, project.path, threadToolsScenario({
    name: 'shell-website', provider: 'claude',
    turns: [{ steps: [
      { call: { server, tool: 'browser_open', args: { url: 'https://example.org/docs' } } },
      { call: { server, tool: 'browser_pane', args: { action: 'visibility', visible: true } } },
    ], text: 'Website offered.' }],
  }));
  await harness.send(project.threadIds[0], 'Show the website');
  const globe = page.getByRole('button', { name: 'Open example.org' });
  await globe.click();
  const dialog = page.getByRole('dialog', { name: 'Open in browser' });
  await expect(dialog.getByText('example.org')).toBeVisible();
  await pressBack(device);
  await expect(dialog).toHaveCount(0);
  await expect(globe).toBeVisible();
  expect(await focusedWindow(device)).toContain(SHELL_PACKAGE);
  await globe.click();
  const handler = (await device.shell('cmd package resolve-activity --brief -a android.intent.action.VIEW -d https://example.org/docs'))
    .toString().trim().split('\n').at(-1)!.split('/')[0];
  expect(handler).not.toBe(SHELL_PACKAGE);
  // Chrome can open its first-run screen. Android owns this navigation,
  // so there is no navigation completion in the original WebView.
  await dialog.getByRole('button', { name: 'Open' }).click({ noWaitAfter: true });
  await expect.poll(() => focusedWindow(device)).toContain(handler + '/');
});

test('ApkUpdate plugin registers, opens install settings, and renders unified phone Updates and Computers', async ({
  device,
  harness,
  page,
}) => {
  await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: 'apk-update-smoke',
      repo: { commits: [{ files: { 'README.md': 'ok' } }] },
      threads: [{ title: 'ApkUpdate thread', turns: [{ userText: 'hi', items: [{ kind: 'assistant_text', summary: 'ok' }] }] }],
    }],
  });
  await pairAndUnlock(harness, page, device);
  await expect(page.getByTestId('thread-row').filter({ hasText: 'ApkUpdate thread' })).toBeVisible({ timeout: PAIRED_MOUNT_MS });

  // 1. ApkUpdate plugin is registered and reports real package metadata.
  const before = await page.evaluate(async () => {
    const plugin = (window as Window & {
      Capacitor?: {
        Plugins?: {
          ApkUpdate?: {
            state: () => Promise<{ phase: string; versionCode: number; versionName: string; canRequestInstalls: boolean; canPrepare: boolean }>;
          };
        };
      };
    }).Capacitor?.Plugins?.ApkUpdate;
    return plugin ? await plugin.state() : null;
  });
  expect(before, 'ApkUpdate plugin must register in Capacitor').not.toBeNull();
  expect(before!.phase).toBe('idle');
  expect(before!.versionCode).toBeGreaterThan(0);
  expect(before!.versionName).not.toBe('');
  expect(before!.canRequestInstalls).toBe(false);
  expect(before!.canPrepare).toBe(true);
  // Both checks fail before any network access or installer interaction.
  const refusals = await page.evaluate(async (versionCode) => {
    const plugin = (window as Window & {
      Capacitor?: { Plugins: { ApkUpdate: {
        prepare(options: { version: string; versionCode: number }): Promise<void>;
      } } };
    }).Capacitor!.Plugins.ApkUpdate;
    const version = `main.${versionCode}`;
    return Promise.all([versionCode, versionCode + 1].map(async (code) =>
      plugin.prepare({ version, versionCode: code }).then(() => 'accepted', (err: { code: string }) => err.code)));
  }, before!.versionCode);
  expect(refusals).toEqual(['invalid-version', 'invalid-version']);

  // 2. openInstallSettings launches Android's "Install unknown apps" screen
  //    and resolves cleanly when the user returns.
  const settingsReturn = page.evaluate(async () => {
    const plugin = (window as Window & {
      Capacitor?: {
        Plugins?: {
          ApkUpdate?: { openInstallSettings: () => Promise<{ canRequestInstalls: boolean }> };
        };
      };
    }).Capacitor!.Plugins!.ApkUpdate!;
    return await plugin.openInstallSettings();
  });
  await expect.poll(async () => focusedWindow(device), {
    message: 'openInstallSettings must open Android Settings over the app',
    timeout: 15_000,
  }).not.toContain(SHELL_PACKAGE);
  await pressBack(device);
  const returned = await settingsReturn;
  expect(returned.canRequestInstalls).toBe(false);

  // 3. Unified Settings -> Updates shows PhoneUpdateCard ("This phone")
  //    without the pre-plugin fallback, and Devices -> Computers renders
  //    the expandable ComputerRow with Connection details & Change address.
  await page.getByRole('button', { name: 'Settings', exact: true }).click();
  await page.getByRole('tab', { name: 'Updates', exact: true }).click();
  await expect(page.getByText('This phone', { exact: true })).toBeVisible();
  await expect(page.getByText('This app cannot update itself.')).toHaveCount(0);
  await page.getByTestId('settings-page-back').click();
  await page.getByRole('tab', { name: 'Computers', exact: true }).click();
  const row = page.getByTestId('attached-machine');
  await row.getByTestId('computer-row-toggle').click();
  await expect(row.getByRole('button', { name: 'Access & network →' })).toBeVisible();
  await row.getByText('Connection details', { exact: true }).click();
  await expect(row.getByRole('button', { name: 'Check now' })).toBeVisible();
  await row.getByRole('button', { name: 'Check now' }).click();
  await expect(row).toContainText('In use');
  await row.getByText('More options', { exact: true }).click();
  await expect(row.getByRole('button', { name: 'Remove', exact: true })).toBeVisible();

  // 4. Granting REQUEST_INSTALL_PACKAGES flips canRequestInstalls to true.
  //    Done last because revoking it in `finally` makes Android kill the app.
  await device.shell(`appops set ${SHELL_PACKAGE} REQUEST_INSTALL_PACKAGES allow`);
  try {
    const granted = await page.evaluate(async () => {
      const plugin = (window as Window & {
        Capacitor?: { Plugins?: { ApkUpdate?: { state: () => Promise<{ canRequestInstalls: boolean }> } } };
      }).Capacitor!.Plugins!.ApkUpdate!;
      return await plugin.state();
    });
    expect(granted.canRequestInstalls).toBe(true);
  } finally {
    await device.shell(`appops set ${SHELL_PACKAGE} REQUEST_INSTALL_PACKAGES default`);
  }
});

test('a private certificate mismatch refuses pairing before credentials cross', async ({ harness, page }) => {
  const invite = await harness.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full');
  const payload = JSON.parse(Buffer.from(fragmentOf(invite).slice(6), 'base64url').toString('utf8'));
  payload.certFingerprint = `sha256:${'0'.repeat(64)}`;
  await openPairingFragment(page, `#pair=${Buffer.from(JSON.stringify(payload)).toString('base64url')}`);
  await expect(page.getByRole('heading', { name: 'Pair this device' })).toBeVisible();
  await page.getByRole('button', { name: 'Pair', exact: true }).click();
  await expect(page.getByText(/certificate could not be verified/)).toBeVisible();
  await expect(page.getByLabel('Verification number')).toHaveCount(0);
  const overview = await harness.rpc<AccessOverview>('GetAccessOverview');
  expect((overview.pendingPairings ?? []).some((pairing) => pairing.redeemed)).toBe(false);
});

// ---------------------------------------------------------------------
// The update channel, on the one machine where it is real.
// ---------------------------------------------------------------------
//
// Everything the bundle store DECIDES is proved on the JVM
// (`BundleStoreTest`), and the transport half is proved in a real browser
// (`tests/compact-shell-origin.spec.ts`). What is left, and what this
// case is for, is the part that is only true on a device: that the
// plugin registers under the name the shell calls, that a staged
// directory actually becomes the thing the WebView serves after a cold
// start, and that the shell's own launch clears the health flag before
// the 30-second watchdog rolls it back.
//
// The bundle staged here is the HARNESS BACKEND'S. It is a different
// release from the APK's: the runner builds a dedicated harness with a
// strictly newer version stamped into the real SPA. The test checks
// the content difference rather than assuming it, so this is a
// genuine swap onto a bundle this phone did not ship with, which is the
// case that has to work.
test('the shell stages a bundle, boots on it, and refuses a damaged one', async ({
  device,
  harness,
  page,
}) => {
  await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'shell-bundle',
        repo: { commits: [{ message: 'init', files: { 'README.md': '# Seeded\n' } }] },
        threads: [
          {
            title: 'Bundle thread',
            turns: [{ userText: 'hello', items: [{ kind: 'assistant_text', summary: 'hi' }] }],
          },
        ],
      },
    ],
  });
  const endpoint = `http://127.0.0.1:${harness.bootstrap.port}`;

  // The APP pairs through its own screen, the same door the case above
  // documents. It has to be genuinely paired: the health check runs from
  // the paired boot path (`native/boot.ts`), and an unpaired shell would
  // sit on the first-run screen until the watchdog rolled the bundle
  // back.
  const appInvite = await harness.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full');
  await openPairingFragment(page, fragmentOf(appInvite));
  await expect(page.getByRole('heading', { name: 'Pair this device' })).toBeVisible();
  await page.getByLabel('Device name').fill('Emulator shell');
  await page.getByRole('button', { name: 'Pair' }).click();
  const shown = page.getByLabel('Verification number');
  await expect(shown).toBeVisible();
  await confirmOnHost(harness, ((await shown.textContent()) ?? '').trim());
  await expect(page.getByTestId('app-lock')).toBeVisible({ timeout: PAIRED_MOUNT_MS });

  // The bytes are ALSO fetched from here, with a second, wire-paired
  // device: the refusals below need an archive and a manifest the test
  // can damage, and `stage` does not care who fetched them.
  const deviceKey = 'e2e-emulator-bundle-reader';
  const credential = await pairOverWire(
    harness,
    endpoint,
    await harness.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full'),
    deviceKey,
  );
  const headers = { 'X-AO-Session': credential, 'X-AO-Device-Key': deviceKey };
  const manifestRes = await fetch(endpoint + '/bundle/manifest.json', { headers });
  expect(manifestRes.ok, 'a paired session must be able to read the manifest').toBe(true);
  const manifest = (await manifestRes.json()) as {
    id: string;
    files: Array<{ path: string; sha256: string; size: number }>;
  };
  const archiveRes = await fetch(endpoint + '/bundle/archive.zip', { headers });
  expect(archiveRes.ok, 'a paired session must be able to read the archive').toBe(true);
  const archive = Buffer.from(await archiveRes.arrayBuffer());
  expect(manifest.id).toMatch(/^[0-9a-f]{64}$/);
  expect(archive.length).toBeGreaterThan(0);

  /** One `stage` call in the page, answering the plugin's rejection message. */
  const stage = (id: string, m: unknown, base64: string): Promise<string> =>
    page.evaluate(
      async (call) => {
        const plugins = (window as Window & {
          Capacitor?: { Plugins?: { Bundle?: { stage(o: unknown): Promise<void> } } };
        }).Capacitor?.Plugins;
        if (!plugins?.Bundle) return 'the Bundle plugin did not register';
        try {
          await plugins.Bundle.stage({
            id: call.id,
            manifest: call.manifest,
            archiveBase64: call.base64,
          });
          return '';
        } catch (err) {
          return err instanceof Error ? err.message : String(err);
        }
      },
      { id, manifest: m, base64 },
    );

  const readState = (): Promise<{
    current: string;
    next: string;
    pendingHealth: string;
    lastKnownGood: string;
    rolledBack: string[];
    versionCode: number;
    packagedVersion: string;
    nextVersion: string;
  }> =>
    page.evaluate(async () => {
      const plugins = (window as Window & {
        Capacitor?: { Plugins?: { Bundle?: { state(): Promise<never> } } };
      }).Capacitor?.Plugins;
      return await plugins!.Bundle!.state();
    });

  // --- The shell's own sync stages it first ----------------------------
  // The app paired, its backend's hello named a bundle that is not the
  // APK's, and `native/bundleSync.ts` downloads it over the paired
  // session and stages it without being asked. Waiting for that proves
  // the download path end to end, and it is what makes the state below
  // deterministic: the refusals run against a store that has settled
  // rather than racing the sync.
  //
  // The credential prompt is answered first. It pauses the activity, and
  // a paused app defers the download until it is in front again, so a
  // sync that first looked after the prompt rose would wait here forever.
  await passCredentialPrompt(device, page.getByTestId('app-lock'));
  expect(
    await page.evaluate(async () => (await (await fetch('/bundle-id.txt')).text()).trim()),
    'the APK must ship a different bundle than the harness serves, or the swap proves nothing',
  ).not.toBe(manifest.id);
  await expect
    .poll(async () => (await readState()).next, {
      message: 'the shell must stage the bundle its backend serves',
      timeout: BUNDLE_SYNC_MS,
    })
    .toBe(manifest.id);
  const before = await readState();
  expect(before.current, 'a phone that has never updated runs its own assets').toBe('');
  expect(before.versionCode, 'the plugin must be able to say what this APK is').toBeGreaterThan(0);
  expect(compareBundleVersions(before.nextVersion, before.packagedVersion)).toBe(1);

  // --- A damaged archive is refused ------------------------------------
  // Truncated: the zip's central directory is at the END, so half an
  // archive is not a zip at all. The plugin must say so and change
  // nothing.
  const truncated = archive.subarray(0, Math.floor(archive.length / 2));
  expect(await stage('truncated-fixture', manifest, truncated.toString('base64')))
    .not.toBe('');
  expect((await readState()).next, 'a refused stage must leave the state alone').toBe(manifest.id);

  // --- An intact archive with a lying manifest is refused --------------
  // The other half of the verification, and the one that matters: the
  // bytes arrive whole and the digest does not match what was promised.
  // The message names the file, because "the update failed" is not
  // something anybody can act on.
  const lying = {
    ...manifest,
    files: manifest.files.map((f, i) => (i === 0 ? { ...f, sha256: 'f'.repeat(64) } : f)),
  };
  expect(await stage('lying-fixture', lying, archive.toString('base64')))
    .toContain(manifest.files[0].path);
  expect((await readState()).next).toBe(manifest.id);

  // Selected bytes cannot be overwritten, and another id cannot make
  // the same release an upgrade. Both refusals preserve the pending update.
  expect(await stage(manifest.id, manifest, archive.toString('base64'))).toContain('already selected');
  expect(await stage('same-release', manifest, archive.toString('base64'))).toContain('newer');
  const staged = await readState();
  expect(staged.next, 'a verified bundle waits for the next cold start').toBe(manifest.id);
  expect(staged.current, 'nothing swaps under a running app').toBe('');

  // --- The cold start adopts it ----------------------------------------
  // Force-stop rather than a back press: the swap happens in
  // `MainActivity.onCreate` before `super.onCreate`, so it needs a
  // process that is actually starting. This launch's prompt was answered
  // above: one still up when the process dies animates out over the
  // relaunch, and would be taken for the new launch's prompt.
  await device.shell(`am force-stop ${SHELL_PACKAGE}`);
  await device.shell(`am start -n ${SHELL_ACTIVITY}`);
  // The app is paired, so the relaunch raises the lock's credential prompt
  // within seconds. On the emulator it is answered first and the page
  // attached after, on an activity that is running rather than paused
  // behind the prompt; a phone's owner answers whenever they do.
  if (!HUMAN_LOCK) await answerCredentialPrompt(device);
  const relaunched = await shellPage(device);
  await expect(relaunched.getByTestId('app-lock')).toBeHidden({ timeout: HUMAN_LOCK ? 120_000 : PAIRED_MOUNT_MS });

  // The origin is unchanged: a bundle swap changes which FILES the
  // WebView is served, never the origin it is served under — which is
  // what keeps the backend's CORS answer and the stored session valid
  // across an update.
  expect(await relaunched.evaluate(() => window.location.origin)).toBe(SHELL_ORIGIN);

  const after = await relaunched.evaluate(async () => {
    const plugins = (window as Window & {
      Capacitor?: { Plugins?: { Bundle?: { state(): Promise<never> } } };
    }).Capacitor?.Plugins;
    return (await plugins!.Bundle!.state()) as unknown as {
      current: string;
      next: string;
      pendingHealth: string;
      lastKnownGood: string;
    };
  });
  expect(after.current, 'the staged bundle is what this launch is serving').toBe(manifest.id);
  expect(after.next).toBe('');

  // --- And it proves itself before the watchdog fires -------------------
  // `ready()` clears `pendingHealth` and records the bundle as the last
  // known good; the shell calls it once the app has mounted and its boot
  // has run to the end. The watchdog's rollback clears `pendingHealth`
  // too, so the whole state is judged at once: a launch that rolled back
  // serves the APK's assets again and lists this bundle as failed. The
  // wait outlasts the watchdog's 30s, so a rollback is seen, not raced.
  await expect
    .poll(
      async () => {
        const state = await relaunched.evaluate(async () => {
          const plugins = (window as Window & {
            Capacitor?: { Plugins?: { Bundle?: { state(): Promise<never> } } };
          }).Capacitor?.Plugins;
          return (await plugins!.Bundle!.state()) as unknown as {
            current: string;
            pendingHealth: string;
            lastKnownGood: string;
            rolledBack: string[];
          };
        });
        return {
          current: state.current,
          pendingHealth: state.pendingHealth,
          lastKnownGood: state.lastKnownGood,
          rolledBack: state.rolledBack.includes(manifest.id),
        };
      },
      {
        message: 'the shell must confirm this launch healthy and keep serving the staged bundle',
        timeout: 45_000,
      },
    )
    .toEqual({ current: manifest.id, pendingHealth: '', lastKnownGood: manifest.id, rolledBack: false });
});

// ---------------------------------------------------------------------
// A notification tap, on the one machine where the intent is real.
// ---------------------------------------------------------------------
//
// WHAT ONLY THIS CAN ANSWER. `TrayNotifierTest` proves the decision (post
// or drop, cancel or build) on the JVM. `tests/push.spec.ts` proves what
// the backend composes and who it is sent to. `native/push.test.ts`
// proves the web seam's handling of a tap once it arrives. What none of
// them can reach is the seam BETWEEN them: that a launch intent carrying
// the extras `AndroidTray` writes is read by `PushPlugin.load()`, held
// until the page asks with `takePendingTap`, and routed by
// `applyNotificationActivated` to the right thread — through the app
// LOCK, which is up when the app comes back from a tap on a dead process.
//
// The tap is delivered with `am start` and the extras, not by posting a
// real notification and clicking it: the payload of a tap is exactly its
// extras, and driving the system tray adds a UI surface no assertion here
// is about. The extras are the contract, so the extras are what is sent.
//
// The cold-start door is the one under test, so the process is force-stopped
// first. `handleOnNewIntent` is the other door and is deliberately not
// exercised here: it is the easy half, and a running app would not have
// been woken by a push in the first place.
test('a notification tap opens its thread after the lock is answered', async ({
  device,
  harness,
  page,
}) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'shell-push-tap',
        repo: { commits: [{ message: 'init', files: { 'README.md': '# Seeded\n' } }] },
        threads: [
          {
            title: 'Ignored thread',
            turns: [{ userText: 'hello', items: [{ kind: 'assistant_text', summary: 'hi' }] }],
          },
          {
            title: 'Tapped thread',
            turns: [{ userText: 'hello', items: [{ kind: 'assistant_text', summary: 'hi' }] }],
          },
        ],
      },
    ],
  });
  const [, tappedThreadId] = seed.projects[0].threadIds;
  expect(tappedThreadId, 'the fixture must seed a second, distinct thread').toBeTruthy();

  const invite = await harness.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full');
  await openPairingFragment(page, fragmentOf(invite));
  await expect(page.getByRole('heading', { name: 'Pair this device' })).toBeVisible();
  await page.getByLabel('Device name').fill('Emulator shell');
  await page.getByRole('button', { name: 'Pair' }).click();
  const shown = page.getByLabel('Verification number');
  await expect(shown).toBeVisible();
  await confirmOnHost(harness, ((await shown.textContent()) ?? '').trim());
  await expect(page.getByTestId('app-lock')).toBeVisible({ timeout: PAIRED_MOUNT_MS });

  // The target document is exactly what `push.MessageFor` puts under its
  // `target` key and what `AndroidTray` copies onto the intent: one JSON
  // string, opaque to Java, parsed by the page's own
  // `parseNotificationTarget`.
  const target = JSON.stringify({ kind: 'thread', threadId: tappedThreadId });
  const tag = `thread:${tappedThreadId}`;

  // 1. An unauthenticated external intent (missing EXTRA_TAP_SECRET) must be
  //    rejected so other apps cannot spoof navigation into exported MainActivity.
  await device.shell(`am force-stop ${SHELL_PACKAGE}`);
  await device.shell(
    `am start -n ${SHELL_ACTIVITY} --es ${EXTRA_TARGET} '${target}' --es ${EXTRA_ID} '${tag}'`,
  );
  const spoofed = await shellPage(device);
  const spoofedLock = spoofed.getByTestId('app-lock');
  await expect(spoofedLock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await passCredentialPrompt(device, spoofedLock);
  await expect(spoofed.getByTestId('thread-row').filter({ hasText: 'Tapped thread' })).toBeVisible({
    timeout: PAIRED_MOUNT_MS,
  });
  await expect(spoofed.locator('html')).toHaveAttribute('data-compact-screen', 'list');

  // 2. Read the installation's private tap secret (debuggable build only) and
  //    deliver an authentic notification tap on a cold process.
  const prefsXml = (
    await device.shell(`run-as ${SHELL_PACKAGE} cat shared_prefs/dev.agentoverflow.app.push.tap.xml`)
  ).toString();
  const secretMatch = prefsXml.match(/name="secret">([^<]+)</);
  expect(secretMatch?.[1], 'PushPlugin must persist a per-install tap secret').toBeTruthy();
  const tapSecret = secretMatch![1];

  await device.shell(`am force-stop ${SHELL_PACKAGE}`);
  await device.shell(
    `am start -n ${SHELL_ACTIVITY} --es ${EXTRA_TARGET} '${target}' --es ${EXTRA_ID} '${tag}' --es ${EXTRA_TAP_SECRET} '${tapSecret}'`,
  );

  const tapped = await shellPage(device);

  // The lock is in front of it, and the tap survives being held there:
  // the activation queue waits for hydration and the app under the lock
  // is mounted and inert, not absent.
  const lock = tapped.getByTestId('app-lock');
  await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await expect
    .poll(
      async () => {
        const focus = await focusedWindow(device);
        return focus !== '' && !focus.includes(SHELL_PACKAGE);
      },
      { message: "the platform's own credential prompt must take focus off the app" },
    )
    .toBe(true);
  await passCredentialPrompt(device, lock);

  // And it lands on the thread the extras named, rather than on the list.
  await expect(tapped.locator('html')).toHaveAttribute('data-compact-screen', 'thread', {
    timeout: PAIRED_MOUNT_MS,
  });
  await expect(tapped.getByTestId('chat-header-title')).toHaveText('Tapped thread');
});

test('phone notification channels, mobile Notifications settings, and Open system settings work on Android', async ({
  device,
  harness,
  page,
}) => {
  await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'shell-notif-settings',
        repo: { commits: [{ files: { 'README.md': 'ok' } }] },
        threads: [{ title: 'Notif settings thread', turns: [{ userText: 'hi', items: [{ kind: 'assistant_text', summary: 'ok' }] }] }],
      },
    ],
  });
  await pairAndUnlock(harness, page, device);
  await expect(page.getByTestId('thread-row').filter({ hasText: 'Notif settings thread' })).toBeVisible({
    timeout: PAIRED_MOUNT_MS,
  });

  // 1. All three notification channels are registered on boot with the right
  //    importance levels, and the legacy single channel is absent.
  const notifDump = (await device.shell('dumpsys notification --noredact')).toString();
  expect(notifDump).toContain("mId='ao-needs-you', mName=Needs you");
  expect(notifDump).toContain("mId='ao-finished', mName=Finished");
  expect(notifDump).toContain("mId='ao-problems', mName=Problems & updates");
  expect(notifDump).not.toContain("mId='agent-overflow'");

  // 2. Settings -> Notifications shows mobile controls (Master, 3 categories,
  //    hidden threads, Open system settings) and hides desktop-only controls.
  await page.getByRole('button', { name: 'Settings', exact: true }).click();
  await page.getByRole('tab', { name: 'Notifications', exact: true }).click();
  await expect(page.getByText('Needs you', { exact: true })).toBeVisible();
  await expect(page.getByText('Finished', { exact: true })).toBeVisible();
  await expect(page.getByText('Problems & updates', { exact: true })).toBeVisible();
  await expect(page.getByText('Threads not in the sidebar', { exact: true })).toBeVisible();
  await expect(page.getByTestId('open-phone-notification-settings')).toBeVisible();
  await expect(page.getByText('Quiet when', { exact: true })).toHaveCount(0);
  await expect(page.getByText('Sounds', { exact: true })).toHaveCount(0);

  // 3. Tapping Open system settings opens Android's OS notification settings
  //    activity over the app, and Back returns cleanly with no error.
  await page.getByTestId('open-phone-notification-settings').click();
  await expect
    .poll(async () => focusedWindow(device), {
      message: 'Open system settings must launch Android notification settings',
      timeout: 15_000,
    })
    .not.toContain(SHELL_PACKAGE);
  await pressBack(device);
  await expect
    .poll(async () => focusedWindow(device), {
      message: 'Back must return to the Agent Overflow shell',
      timeout: 15_000,
    })
    .toContain(SHELL_PACKAGE);
  await expect(page.getByTestId('phone-notification-settings-error')).toHaveCount(0);
});

/** One event the `Speech` plugin sent the page, in arrival order. */
type SpeechEvent = { kind: 'progress' | 'done'; session: string; index?: number; outcome?: string };

/** One `speak` call the page sent the `Speech` plugin. */
type SpeakCall = { session: string; from: number };

type SpeechWatch = Window & { __speechEvents?: SpeechEvent[]; __speakCalls?: SpeakCall[] };

/** Every event the `Speech` plugin has sent since `watchSpeech`. */
async function speechEvents(page: Page): Promise<SpeechEvent[]> {
  return page.evaluate(() => (window as SpeechWatch).__speechEvents ?? []);
}

/** Every `speak` call the page has made since `watchSpeech`. */
async function speakCalls(page: Page): Promise<SpeakCall[]> {
  return page.evaluate(() => (window as SpeechWatch).__speakCalls ?? []);
}

/** Records the plugin's own events beside the app's listener, so the case
 * judges what Android reported rather than the store's optimistic phase,
 * and the `speak` calls the page sends across the bridge, which every
 * registered plugin reaches through `Capacitor.nativePromise`. */
async function watchSpeech(page: Page): Promise<void> {
  await page.evaluate(async () => {
    type Listen = (event: string, handler: (payload: Record<string, unknown>) => void) => Promise<unknown>;
    type Bridge = {
      Plugins?: { Speech?: { addListener: Listen } };
      nativePromise: (plugin: string, method: string, options?: Record<string, unknown>) => Promise<unknown>;
    };
    const cap = (window as Window & { Capacitor?: Bridge }).Capacitor;
    const speech = cap?.Plugins?.Speech;
    if (!cap || !speech) throw new Error('the Speech plugin is not registered');
    const watch = window as SpeechWatch;
    const events: SpeechEvent[] = (watch.__speechEvents = []);
    const calls: SpeakCall[] = (watch.__speakCalls = []);
    for (const kind of ['progress', 'done'] as const) {
      await speech.addListener(kind, (payload) => events.push({ kind, ...(payload as { session: string }) }));
    }
    const send = cap.nativePromise.bind(cap);
    cap.nativePromise = (plugin, method, options) => {
      if (plugin === 'Speech' && method === 'speak') {
        calls.push({ session: String(options?.session), from: Number(options?.from) });
      }
      return send(plugin, method, options);
    };
  });
}

/** Presses the read-aloud button in the same task that reads the plugin's
 * progress. Capacitor calls each listener back separately and this one
 * first, so the player holds this sentence or an earlier one. */
async function pauseAtSnapshot(page: Page): Promise<number> {
  return page.evaluate(() => {
    const progress = ((window as SpeechWatch).__speechEvents ?? []).filter((e) => e.kind === 'progress');
    (document.querySelector('[data-testid="assistant-message-read-aloud"]') as HTMLElement).click();
    return progress.at(-1)?.index ?? -1;
  });
}

/** Whether the phone is playing synthesized speech right now, from the
 * audio service's own player list. */
async function speechAudible(device: AndroidDevice): Promise<boolean> {
  const audio = (await device.shell('dumpsys audio')).toString();
  return audio.split('\n').some((line) => line.includes('state:started') && line.includes('CONTENT_TYPE_SPEECH'));
}

// Read-aloud on the phone goes through Android's TextToSpeech, because the
// WebView has no speechSynthesis. This proves both halves on a device: the
// WebView really has none, and the Speech plugin lists the phone's voices
// and reads a reply to its end. Pausing silences the phone, and resuming
// restarts the sentence it paused on. Each claim is judged from the
// plugin's events and the audio service, not from the button's phase,
// which the page sets before Android answers.
test('read-aloud reads a reply through the phone’s text-to-speech', async ({ device, harness, page }) => {
  await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'shell-read-aloud',
        repo: { commits: [{ message: 'init', files: { 'README.md': '# Seeded\n' } }] },
        threads: [
          {
            title: 'Read aloud thread',
            turns: [{ userText: 'hello', items: [{ kind: 'assistant_text',
              summary: 'The first sentence is here. The second one follows it. '
                + 'A third keeps the reading going for a while longer, with enough words that a pause lands inside it. '
                + 'The fourth sentence is deliberately long so that a reading paused anywhere before it still has a great deal left to say, '
                + 'which is what lets this case tell a phone that really stopped from one that simply ran out of words.'
                + '\n\n```sh\necho skipped\n```\n\n'
                + 'The fifth sentence is just as long for the same reason, and together the two of them keep the phone talking '
                + 'for far longer than the few seconds this case allows for the silence that a real pause must produce. '
                + 'The last sentence ends the reply.',
            }] }],
          },
        ],
      },
    ],
  });

  const invite = await harness.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full');
  expect(await page.evaluate(() => 'speechSynthesis' in window), 'the WebView must still lack speechSynthesis').toBe(false);
  // Read-aloud is off until turned on; this device's preference lives in
  // frontend storage.
  await page.evaluate(() => localStorage.setItem('agent-overflow:frontend:readAloud', JSON.stringify({ enabled: true })));
  await openPairingFragment(page, fragmentOf(invite));
  await expect(page.getByRole('heading', { name: 'Pair this device' })).toBeVisible();
  await page.getByLabel('Device name').fill('Emulator shell');
  await page.getByRole('button', { name: 'Pair' }).click();
  const shown = page.getByLabel('Verification number');
  await expect(shown).toBeVisible();
  await confirmOnHost(harness, ((await shown.textContent()) ?? '').trim());
  const lock = page.getByTestId('app-lock');
  await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await passCredentialPrompt(device, lock);

  await page.getByTestId('thread-row').filter({ hasText: 'Read aloud thread' }).click({ timeout: PAIRED_MOUNT_MS });
  // The control mounts only once the plugin has listed a voice.
  const slot = page.getByTestId('assistant-message-read-aloud-slot');
  const play = page.getByTestId('assistant-message-read-aloud');
  await expect(play).toBeVisible({ timeout: PAIRED_MOUNT_MS });

  await watchSpeech(page);
  const last = 5; // Six sentences; the code block is not read.

  // Android reports its progress, and the phone is audibly speaking.
  const reached = (index: number) => async () =>
    (await speechEvents(page)).some((e) => e.kind === 'progress' && e.index! >= index);
  await play.click();
  await expect(slot).toHaveAttribute('data-phase', 'playing');
  await expect.poll(reached(1), { message: 'Android must report progress past the first sentence', timeout: 30_000 }).toBe(true);
  await expect.poll(() => speechAudible(device), { message: 'the phone must be playing speech' }).toBe(true);
  // Callbacks arrive in order and this listener's comes first, so once it
  // has the third sentence the player has consumed the second.
  await expect.poll(reached(2), { message: 'Android must report the third sentence', timeout: 30_000 }).toBe(true);

  // Pausing stops the native session and silences the phone. The pause
  // lands in the third sentence, so two long ones are still unread: a
  // phone that kept speaking could not fall silent on its own in time.
  const pausedClick = Date.now();
  const heardAt = await pauseAtSnapshot(page);
  expect(heardAt, 'the pause must leave the long sentences unread').toBeLessThanOrEqual(2);
  await expect(slot).toHaveAttribute('data-phase', 'paused');
  await expect(page.getByTestId('assistant-message-read-aloud-restart')).toBeVisible();
  const first = (await speakCalls(page))[0].session;
  await expect.poll(async () => (await speechEvents(page)).find((e) => e.kind === 'done' && e.session === first)?.outcome,
    { message: 'pausing must stop the native session' }).toBe('stopped');
  // Zero would mean no deadline to Playwright, so a spent budget fails.
  const silenceBudget = pausedClick + 3_000 - Date.now();
  expect(silenceBudget, 'the pause must be judged within three seconds of the click').toBeGreaterThan(0);
  await expect.poll(() => speechAudible(device), { message: 'the phone must fall silent on pause', timeout: silenceBudget })
    .toBe(false);
  // A gap between two queued sentences is brief; this outlasts it.
  let samples = 0;
  for (const held = pausedClick + 6_000; Date.now() < held; samples++) {
    expect(await speechAudible(device), 'the phone must stay silent while paused').toBe(false);
  }
  expect(samples, 'silence must be sampled while paused').toBeGreaterThan(0);

  // Resuming asks Android for a sentence the reading had reached, not the
  // first (the store tests pin which one); Android starts exactly there in
  // a new session and reads to an ended last piece.
  await play.click();
  await expect(slot).toHaveAttribute('data-phase', 'playing');
  await expect(slot).toHaveAttribute('data-phase', 'idle', { timeout: 120_000 });
  const calls = await speakCalls(page);
  expect(calls.length, 'one speak to start and one to resume').toBe(2);
  const resumedFrom = calls[1].from;
  expect(resumedFrom, 'resuming must not restart the reading').toBeGreaterThanOrEqual(1);
  expect(resumedFrom, 'resuming must not skip past the paused sentence').toBeLessThanOrEqual(heardAt);
  const resumed = (await speechEvents(page)).filter((e) => e.session === calls[1].session);
  const progress = resumed.filter((e) => e.kind === 'progress').map((e) => e.index);
  expect(progress[0], 'Android must start where it was asked').toBe(resumedFrom);
  expect(progress.at(-1)).toBe(last);
  expect(resumed.filter((e) => e.kind === 'done').map((e) => e.outcome)).toEqual(['ended']);
});

// ---------------------------------------------------------------------
// The last hop: a real message through Google, by hand.
// ---------------------------------------------------------------------
//
// Everything up to Google is machine-testable and tested: what the
// backend composes (`tests/push.spec.ts`, against the harness recorder),
// what the tray does with a message (`TrayNotifierTest`), and what a tap
// does (the case above, extras delivered with `am start`). What none of
// them can prove is that a REAL Firebase project accepts the credential,
// that Google delivers the data message, and that `PushService` on a real
// phone renders it into the tray. That needs an APK built with
// `google-services.json` (mobile/AGENTS.md § google-services.json) and
// the matching service-account key — machine-specific facts, so this case
// skips itself unless `AO_ANDROID_PUSH_CREDENTIAL` names the key file.
// It is a manual gate in the same sense as `make provider-smoke`: run it
// when the Firebase project or the push path changes.
//
// The app is backgrounded with HOME, not force-stopped: Android bars a
// force-stopped app from receiving FCM until the user relaunches it, so
// a force-stop here would be testing Google's refusal, not our delivery.
test('a real push crosses the relay and Google and lands in the tray', async ({ device, harness, page }) => {
  const relayUrl = process.env.AO_LIVE_PUSH_RELAY_URL ?? '';
  test.skip(
    relayUrl === '',
    'needs AO_LIVE_PUSH_RELAY_URL (a live push relay) and an APK built with google-services.json',
  );

  // A thread on the mock provider, ready to complete a turn on demand —
  // the same staging `tests/push.spec.ts` uses against the recorder.
  await harness.rpc('HarnessSetScenario', {
    scenario: {
      version: 1,
      name: 'real-push',
      provider: 'claude',
      turns: [
        { label: 'turn-1', steps: [emit([...textLines('msg-1', 'Answer 1.'), RESULT_LINE])] },
      ],
      afterTurns: 'silent',
    },
  });
  const threadId = await seedAgentThread(harness, 'shell-push-real', 'Real push thread');
  await startMock(harness, threadId);

  // Paired through the shell's own screen, so the phone's REAL FCM token
  // is what registers: `PushPlugin.getToken()` only answers on a build
  // whose FirebaseApp initialised.
  const invite = await harness.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full');
  await openPairingFragment(page, fragmentOf(invite));
  await expect(page.getByRole('heading', { name: 'Pair this device' })).toBeVisible();
  await page.getByLabel('Device name').fill('Real push phone');
  await page.getByRole('button', { name: 'Pair' }).click();
  const shown = page.getByLabel('Verification number');
  await expect(shown).toBeVisible();
  await confirmOnHost(harness, ((await shown.textContent()) ?? '').trim());
  const lock = page.getByTestId('app-lock');
  await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await passCredentialPrompt(device, lock);

  // The registration is the boot's to make; the backend's status line is
  // where it lands, and where "my phone stopped buzzing" gets answered.
  await expect
    .poll(
      async () =>
        ((await harness.rpc('GetPushSenderStatus')) as { registeredDevices: number })
          .registeredDevices,
      { message: 'the shell must register its FCM token after pairing', timeout: 60_000 },
    )
    .toBeGreaterThan(0);

  // Background the app, complete a turn, and the wake must cross Google.
  await device.shell('input keyevent KEYCODE_HOME');
  await harness.send(threadId, 'real push question');
  await expect
    .poll(
      async () => (await device.shell('dumpsys notification --noredact')).toString(),
      {
        message: 'the tray must show the pushed notification, tagged with its thread',
        intervals: [2_000],
        timeout: 90_000,
      },
    )
    .toContain(`thread:${threadId}`);

  // E2EE decryption on the phone restores the real thread title and body.
  const dump = (await device.shell('dumpsys notification --noredact')).toString();
  expect(dump).toContain('Real push thread');
  expect(dump).toContain('Completed');
});

// ---------------------------------------------------------------------
// The phone's microphone.
// ---------------------------------------------------------------------

/** One recording piece the page sent its computer through the `Network`
 * plugin: its size, and the status the computer answered once it did. */
type DictationUpload = { id: string; bytes: number; status?: number };

type UploadWatch = Window & { __dictationUploads?: DictationUpload[] };

/** Records every recording piece the page uploads. The shell's requests go
 * through the `Network` plugin rather than the WebView's own stack, so
 * Playwright's request events never see them; the bridge call does. */
async function watchDictationUploads(page: Page): Promise<void> {
  await page.evaluate(() => {
    type Bridge = { nativePromise: (plugin: string, method: string, options?: Record<string, unknown>) => Promise<unknown> };
    const cap = (window as Window & { Capacitor?: Bridge }).Capacitor;
    if (!cap) throw new Error('the Capacitor bridge is not present');
    const uploads: DictationUpload[] = ((window as UploadWatch).__dictationUploads = []);
    const send = cap.nativePromise.bind(cap);
    cap.nativePromise = (plugin, method, options) => {
      const answer = send(plugin, method, options);
      if (plugin !== 'Network') return answer;
      const id = String(options?.id);
      if (method === 'httpStart' && options?.method === 'PUT'
        && new URL(String(options.url)).pathname === '/attachments/dictation') {
        uploads.push({ id, bytes: Number(options.length) });
      } else if (method === 'httpHeaders') {
        const upload = uploads.find((u) => u.id === id);
        if (upload) void answer.then((headers) => { upload.status = (headers as { status: number }).status; }, () => undefined);
      }
      return answer;
    };
  });
}

async function dictationUploads(page: Page): Promise<DictationUpload[]> {
  return page.evaluate(() => (window as UploadWatch).__dictationUploads ?? []);
}

type MeterWatch = Window & { __meterReads?: number };

/** Counts the loudness meter's reads of the microphone, leaving each read
 * as the engine answers it. */
async function watchMeter(page: Page): Promise<void> {
  await page.evaluate(() => {
    const watch = window as MeterWatch;
    watch.__meterReads = 0;
    const read = AnalyserNode.prototype.getFloatTimeDomainData;
    AnalyserNode.prototype.getFloatTimeDomainData = function (
      this: AnalyserNode,
      samples: Parameters<AnalyserNode['getFloatTimeDomainData']>[0],
    ): void {
      watch.__meterReads = (watch.__meterReads ?? 0) + 1;
      read.call(this, samples);
    };
  });
}

async function meterReads(page: Page): Promise<number> {
  return page.evaluate(() => (window as MeterWatch).__meterReads ?? 0);
}

/** Whether Android has granted the shell the microphone. */
async function microphoneGranted(device: AndroidDevice): Promise<boolean> {
  const dump = (await device.shell(`dumpsys package ${SHELL_PACKAGE}`)).toString();
  const line = dump.split('\n').find((l) => l.includes('android.permission.RECORD_AUDIO: granted='));
  expect(line, 'the APK must declare RECORD_AUDIO').toBeTruthy();
  return line!.includes('granted=true');
}

/** Whether the shell holds the microphone, from the last recording event
 * the audio service logged for it. A recording is first logged as `start`
 * or, when the service saw its configuration first, as `update`. */
async function microphoneState(device: AndroidDevice): Promise<'recording' | 'released' | 'never used'> {
  const dump = (await device.shell('dumpsys audio')).toString();
  const events = [...dump.matchAll(/\brec (start|update|stop|release)\b.*/g)]
    .filter((event) => event[0].includes(`pack:${SHELL_PACKAGE}`));
  const last = events.at(-1)?.[1];
  if (last === undefined) return 'never used';
  return last === 'start' || last === 'update' ? 'recording' : 'released';
}

// The composer's mic on the phone is the WebView's getUserMedia, which
// Capacitor's chrome client answers by asking Android for RECORD_AUDIO and
// MODIFY_AUDIO_SETTINGS; the manifest must declare both or the request is
// refused without a prompt. This presses the mic on a device and proves
// what only a device can: Android's own prompt appears, a refusal reaches
// the mic as its blocked message, an allowance starts a metered recording,
// the recording's pieces reach the computer through the shell's network
// plugin while it runs, and stopping releases the microphone.
//
// The emulator's microphone is silent, so the recording ends as "No speech
// heard." and nothing is inserted. What a transcript does once the
// computer returns one is not a fact about the device; `tests/dictation.spec.ts`
// and `tests/compact-live-dictation.spec.ts` cover it with a microphone
// that makes sound.
test('dictation records through the phone’s microphone once Android allows it', async ({ device, harness, page }) => {
  test.skip(HUMAN_LOCK, 'this case answers Android’s permission prompt itself and expects a silent microphone');
  await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'shell-dictation',
        repo: { commits: [{ message: 'init', files: { 'README.md': '# Seeded\n' } }] },
        threads: [{ title: 'Dictate thread', turns: [{ userText: 'hello', items: [{ kind: 'assistant_text', summary: 'Hi.' }] }] }],
      },
    ],
  });
  // A computer that dictates: Codex signed in with ChatGPT in the
  // harness's own provider home, and Settings > Voice's switch on.
  const home = harness.bootstrap.homeDir;
  expect(home, 'the harness must isolate a provider home').toBeTruthy();
  fs.mkdirSync(path.join(home!, '.codex'), { recursive: true });
  fs.writeFileSync(path.join(home!, '.codex', 'auth.json'), JSON.stringify({
    auth_mode: 'chatgpt',
    tokens: { access_token: 'e2e-access', refresh_token: 'e2e-refresh', account_id: 'e2e-workspace', id_token: '' },
    last_refresh: new Date().toISOString(),
  }), { mode: 0o600 });
  await harness.rpc('UpdateSettings', { dictationSubscriptionEnabled: true, dictationAPIEnabled: false });

  const invite = await harness.rpc<PairingInvite>('MintDevicePairing', 'phone', 'full');
  await openPairingFragment(page, fragmentOf(invite));
  await expect(page.getByRole('heading', { name: 'Pair this device' })).toBeVisible();
  await page.getByLabel('Device name').fill('Emulator shell');
  await page.getByRole('button', { name: 'Pair' }).click();
  const shown = page.getByLabel('Verification number');
  await expect(shown).toBeVisible();
  await confirmOnHost(harness, ((await shown.textContent()) ?? '').trim());
  const lock = page.getByTestId('app-lock');
  await expect(lock).toBeVisible({ timeout: PAIRED_MOUNT_MS });
  await passCredentialPrompt(device, lock);

  await page.getByTestId('thread-row').filter({ hasText: 'Dictate thread' }).click({ timeout: PAIRED_MOUNT_MS });
  const mic = page.getByTestId('composer-dictate');
  const input = page.getByLabel('Message Input');
  await expect(mic).toHaveAttribute('data-phase', 'idle', { timeout: PAIRED_MOUNT_MS });
  expect(await microphoneGranted(device), 'a fresh install has not been granted the microphone').toBe(false);
  await watchDictationUploads(page);
  await watchMeter(page);

  // Refused: Android asked, and the mic says where to undo the refusal.
  await mic.click();
  await tapNode(device, { res: /.*:id\/permission_deny_button/ });
  await expect(mic).toHaveAttribute('data-error', 'true');
  await expect(mic).toHaveAttribute('data-phase', 'idle');
  await expect(mic).toHaveAttribute('title', 'Microphone access is blocked. Allow it for Agent Overflow in Android settings.');
  expect(await microphoneGranted(device)).toBe(false);
  expect(await dictationUploads(page), 'a refused microphone uploads nothing').toEqual([]);

  // Allowed: Android asks a second time, and the recording starts.
  await mic.click();
  await tapNode(device, { res: /.*:id\/permission_allow_foreground_only_button/ });
  await expect(mic).toHaveAttribute('data-phase', 'recording', { timeout: 30_000 });
  expect(await microphoneGranted(device)).toBe(true);
  // The loudness meter samples the microphone while it records: without
  // it the silence check below would never apply.
  const readsAtStart = await meterReads(page);
  await expect.poll(() => meterReads(page), { message: 'the loudness meter must keep sampling while the phone records' })
    .toBeGreaterThanOrEqual(readsAtStart + 5);
  await expect(mic).toHaveAttribute('data-phase', 'recording');
  await expect.poll(() => microphoneState(device), { message: 'Android must have the shell recording' }).toBe('recording');

  // The recording streams to the computer while it runs, through the
  // shell's network plugin, and the computer accepts each piece.
  await expect.poll(async () => (await dictationUploads(page)).filter((u) => u.status === 204).length, {
    message: 'recording pieces must reach the computer while the phone records',
    timeout: 30_000,
  }).toBeGreaterThanOrEqual(2);
  for (const upload of await dictationUploads(page)) {
    expect(upload.bytes, 'a piece carries recorded audio').toBeGreaterThan(0);
  }

  // Stopping settles the attempt. The emulator's microphone is silent, so
  // nothing is transcribed and nothing lands in the message.
  await mic.click();
  await expect(mic).toHaveAttribute('data-phase', 'idle', { timeout: 60_000 });
  await expect(mic).toHaveAttribute('title', 'No speech heard.');
  await expect(input).toHaveValue('');
  await expect.poll(() => microphoneState(device), { message: 'the microphone must be released once the recording stops' })
    .toBe('released');
});
