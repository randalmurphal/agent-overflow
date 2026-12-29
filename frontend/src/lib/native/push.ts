// The phone shell's half of push: enroll this installation with the push
// relay and hand each attached backend its own revocable grant + E2EE key.
//
// The phone never shares its FCM FID or APNs token with any backend. Instead,
// native code holds the installation's management secret, creates one opaque
// send-only grant per paired computer, wraps each grant's AES-256-GCM key in
// Android Keystore, and hands `(grantId, sendSecret, encKey)` to that backend
// over its authenticated session. On detach, native code wipes the local key,
// cancels matching tray entries, and revokes the grant unilaterally at the
// relay even if the computer is offline.

import { RegisterPushGrant, UnregisterPushGrant } from '../stores/bindings';
import { attachedBackends, onBackendsChanged, withBackendTarget } from '../transport/backends';
import type { BackendKey } from '../transport/backendKey';
import { isNativeShell } from './platform';
import { pushPlugin, type PushNotificationPlugin, type PushTap } from './plugins';

let plugin: PushNotificationPlugin | null = null;
let enrolled = false;
/** Set once a permission prompt is refused, for this launch only. */
let refusedThisBoot = false;
let installed: (() => void)[] = [];
let removeListeners: (() => Promise<void>)[] = [];

/**
 * Ask for notification permission, enroll this phone installation at the push
 * relay, and register a per-backend grant with every attached computer.
 */
export async function startPushRegistration(): Promise<() => void> {
  if (!isNativeShell()) return () => {};
  plugin = await pushPlugin();
  if (plugin === null) return () => {};

  if (!(await ensurePermission(plugin))) return () => {};

  // Install listeners BEFORE enrollment completes so a concurrent rotation or
  // backend attach is never missed.
  removeListeners = [];
  const enrollmentSub = await plugin.addListener('enrollmentChanged', () => {
    void refreshEnrollmentAndRegister();
  });
  removeListeners.push(enrollmentSub.remove);
  installed = [onBackendsChanged(() => void registerEverywhere())];

  await refreshEnrollmentAndRegister();
  return stopPushRegistration;
}

/** Drop every subscription and reset in-memory enrollment state. */
export function stopPushRegistration(): void {
  for (const cancel of installed) cancel();
  installed = [];
  for (const remove of removeListeners) void remove();
  removeListeners = [];
  plugin = null;
  enrolled = false;
  refusedThisBoot = false;
}

/**
 * Stop one backend waking this phone.
 *
 * Immediately revokes the grant locally + unilaterally at the relay (so even
 * an offline computer can never wake this phone again), and best-effort calls
 * `UnregisterPushGrant` while the session is still open.
 */
export async function unregisterPushFrom(backend: BackendKey): Promise<void> {
  if (!isNativeShell()) return;
  const bridge = plugin ?? (await pushPlugin());
  if (bridge !== null) {
    try {
      await bridge.revokeGrant({ backendId: backend });
    } catch (err) {
      console.warn('push: could not revoke local/relay grant on detach', err);
    }
  }
  try {
    await withBackendTarget(backend, () => UnregisterPushGrant());
  } catch (err) {
    console.warn('push: could not withdraw this phone from a backend being detached', err);
  }
}

/**
 * The tap route this launch started with, plus every later tap.
 */
export async function watchPushTaps(onTap: (target: unknown) => void): Promise<() => void> {
  if (!isNativeShell()) return () => {};
  const bridge = plugin ?? (await pushPlugin());
  if (bridge === null) return () => {};

  const deliver = (tap: Partial<PushTap>): void => {
    const raw = tap.target ?? '';
    if (raw === '') return;
    try {
      onTap(JSON.parse(raw));
    } catch (err) {
      console.warn('push: a tap carried a route this build could not read', err);
    }
  };

  const live = await bridge.addListener('tap', deliver);
  try {
    deliver(await bridge.takePendingTap());
  } catch (err) {
    console.warn('push: this launch could not say whether it started from a tap', err);
  }
  return () => {
    void live.remove();
  };
}

async function ensurePermission(bridge: PushNotificationPlugin): Promise<boolean> {
  if (refusedThisBoot) return false;
  try {
    const answer = await bridge.requestPermission();
    if (!answer.granted) {
      refusedThisBoot = true;
      return false;
    }
    return true;
  } catch (err) {
    console.warn('push: the notification permission could not be asked for', err);
    refusedThisBoot = true;
    return false;
  }
}

async function refreshEnrollmentAndRegister(): Promise<void> {
  const bridge = plugin;
  if (bridge === null) return;
  try {
    const status = await bridge.ensureEnrolled();
    if (!status.configured) {
      console.info('push: this build carries no push configuration; this phone will not be woken');
      enrolled = false;
      return;
    }
    enrolled = status.enrolled;
    if (!enrolled) return;
  } catch (err) {
    console.warn('push: this phone could not enroll with the push relay', err);
    enrolled = false;
    return;
  }
  await registerEverywhere();
}

async function registerEverywhere(): Promise<void> {
  const bridge = plugin;
  if (!enrolled || bridge === null) return;
  for (const entry of attachedBackends()) {
    try {
      const grant = await bridge.provisionGrant({ backendId: entry.id });
      await withBackendTarget(entry.id, () =>
        RegisterPushGrant(grant.platform, grant.grantId, grant.sendSecret, grant.encKey),
      );
    } catch (err) {
      console.warn(`push: ${entry.id} did not record this phone`, err);
    }
  }
}

/** Test seam: whether this launch has an active relay enrollment. */
export function __pushEnrolledForTest(): boolean {
  return enrolled;
}
