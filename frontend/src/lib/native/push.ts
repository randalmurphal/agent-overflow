// The phone shell's half of push: enroll this installation with the push
// relay and hand each attached backend its own revocable grant + E2EE key.
//
// Each grant is keyed natively by the computer's real backend UUID (never the
// empty legacy home key) so Android enforces backend isolation and cleans up
// tray entries cleanly on detach.

import { RegisterPushGrant, UnregisterPushGrant } from '../stores/bindings';
import { getBackendIdentity, onBackendIdentity } from '../transport/backendIdentity';
import { attachedBackends, onBackendsChanged, withBackendTarget } from '../transport/backends';
import type { BackendKey } from '../transport/backendKey';
import { isNativeShell } from './platform';
import { pushPlugin, type PushNotificationPlugin, type PushTap } from './plugins';

let plugin: PushNotificationPlugin | null = null;
let enrolled = false;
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

  // Install listeners BEFORE enrollment completes so rotations, late attaches,
  // and re-pairings/reconnects (which publish hello/identity on a new session)
  // never miss registration.
  removeListeners = [];
  const enrollmentSub = await plugin.addListener('enrollmentChanged', () => {
    void refreshEnrollmentAndRegister();
  });
  removeListeners.push(enrollmentSub.remove);
  installed = [
    onBackendsChanged(() => void ensureAndRegister()),
    onBackendIdentity(() => void ensureAndRegister()),
  ];

  await refreshEnrollmentAndRegister();
  return stopPushRegistration;
}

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
 * `UnregisterPushGrant` MUST be dispatched BEFORE any await because the detach
 * step closes the WebSocket synchronously right after firing this callback.
 * Native key wipe + tray cancel + offline-resilient relay DELETE run alongside
 * it so even an offline computer can never wake this phone again.
 */
export async function unregisterPushFrom(backend: BackendKey): Promise<void> {
  if (!isNativeShell()) return;
  const backendUuid = resolveBackendUuid(backend);
  // Dispatch RPC synchronously BEFORE any await while the session's WebSocket
  // is still open (backendAttach closes synchronously after firing detach steps).
  let syncRpc: Promise<unknown>;
  try {
    syncRpc = withBackendTarget(backend, () => UnregisterPushGrant());
  } catch (err) {
    console.warn('push: could not withdraw this phone from a backend being detached', err);
    syncRpc = Promise.resolve();
  }

  const nativeRevoke = (async () => {
    const bridge = plugin ?? (await pushPlugin());
    if (bridge === null) return;
    try {
      await bridge.revokeGrant({ backendId: backendUuid });
    } catch (err) {
      console.warn('push: could not revoke local/relay grant on detach', err);
    }
  })();

  await Promise.all([
    syncRpc.catch((err) => {
      console.warn('push: could not withdraw this phone from a backend being detached', err);
    }),
    nativeRevoke,
  ]);
}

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

async function ensureAndRegister(): Promise<void> {
  if (!enrolled) {
    await refreshEnrollmentAndRegister();
    return;
  }
  await registerEverywhere();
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
    const backendUuid = resolveBackendUuid(entry.id);
    try {
      const grant = await bridge.provisionGrant({ backendId: backendUuid });
      await withBackendTarget(entry.id, () =>
        RegisterPushGrant(grant.platform, grant.grantId, grant.sendSecret, grant.encKey),
      );
    } catch (err) {
      console.warn(`push: ${entry.id} did not record this phone`, err);
    }
  }
}

function resolveBackendUuid(key: BackendKey): string {
  const id = getBackendIdentity(key)?.backendId;
  return id && id !== '' ? id : key;
}

export function __pushEnrolledForTest(): boolean {
  return enrolled;
}
