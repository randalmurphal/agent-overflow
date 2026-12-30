// The phone shell's half of push: enroll this installation with the push
// relay and hand each attached backend its own revocable grant + E2EE key.
//
// Each grant is keyed natively by the computer's durable backend UUID (never
// the empty legacy home key) so Android enforces backend isolation and cleans
// up tray entries cleanly on detach.

import { RegisterPushGrant, UnregisterPushGrant } from '../stores/bindings';
import { errString } from '../utils/errors';
import { getBackendIdentity, onBackendIdentity } from '../transport/backendIdentity';
import {
  attachedBackends,
  backendById,
  onBackendsChanged,
  withBackendTarget,
} from '../transport/backends';
import type { BackendKey } from '../transport/backendKey';
import { isNativeShell } from './platform';
import {
  pushCapabilities,
  pushPlugin,
  type PushNotificationPlugin,
  type PushTap,
} from './plugins';

let plugin: PushNotificationPlugin | null = null;
let enrolled = false;
let refusedThisBoot = false;
let enrollmentInFlight: Promise<boolean> | null = null;
let installed: (() => void)[] = [];
let removeListeners: (() => Promise<void>)[] = [];
const statusSubs = new Map<BackendKey, () => void>();
const detachedBackends = new Set<BackendKey>();

/**
 * Ask for notification permission, enroll this phone installation at the push
 * relay, and register a per-backend grant with every attached computer.
 */
export async function startPushRegistration(): Promise<() => void> {
  if (!isNativeShell()) return () => {};
  plugin = await pushPlugin();
  if (plugin === null) return () => {};

  const caps = await pushCapabilities(plugin);
  if (!caps.relayPush) {
    console.info('push: installed Android shell predates relay push; update the APK to enable phone notifications');
    plugin = null;
    return () => {};
  }

  if (!(await ensurePermission(plugin))) return () => {};

  // Install listeners BEFORE enrollment completes so rotations, late attaches,
  // and reconnects never miss registration. Suppress synchronous initial
  // callbacks from `onBackendIdentity` so startup issues ONE single-flight
  // enrollment instead of one per known backend.
  removeListeners = [];
  const enrollmentSub = await plugin.addListener('enrollmentChanged', () => {
    void refreshEnrollmentAndRegister();
  });
  removeListeners.push(enrollmentSub.remove);

  let initializing = true;
  installed = [
    onBackendsChanged(() => {
      syncStatusWatchers();
      void ensureAndRegisterAll();
    }),
    onBackendIdentity((_identity, backendKey) => {
      if (initializing) return;
      void ensureAndRegisterBackend(backendKey);
    }),
  ];
  initializing = false;
  syncStatusWatchers();

  await refreshEnrollmentAndRegister();
  return stopPushRegistration;
}

export function stopPushRegistration(): void {
  for (const cancel of installed) cancel();
  installed = [];
  for (const cancel of statusSubs.values()) cancel();
  statusSubs.clear();
  for (const remove of removeListeners) void remove();
  removeListeners = [];
  detachedBackends.clear();
  plugin = null;
  enrolled = false;
  refusedThisBoot = false;
  enrollmentInFlight = null;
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
  detachedBackends.add(backend);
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
    if (bridge === null || backendUuid === '') return;
    const caps = await pushCapabilities(bridge);
    if (!caps.relayPush) return;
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
  // Legacy pre-relay APKs did not authenticate MainActivity tap extras with a
  // private tap secret; require the authenticated push capability before
  // subscribing or consuming pending taps.
  const caps = await pushCapabilities(bridge);
  if (!caps.relayPush) return () => {};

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

function syncStatusWatchers(): void {
  const activeKeys = new Set<BackendKey>();
  for (const entry of attachedBackends()) {
    activeKeys.add(entry.id);
    detachedBackends.delete(entry.id);
    if (statusSubs.has(entry.id)) continue;
    const client = entry.client;
    if (client && typeof client.onStatusChange === 'function') {
      let prevStatus = entry.status?.status;
      const unsub = client.onStatusChange((snap) => {
        const nextStatus = snap?.status;
        if (nextStatus === 'connected' && prevStatus !== 'connected') {
          void ensureAndRegisterBackend(entry.id);
        }
        prevStatus = nextStatus;
      });
      statusSubs.set(entry.id, unsub);
    }
  }
  for (const [key, unsub] of statusSubs) {
    if (!activeKeys.has(key)) {
      unsub();
      statusSubs.delete(key);
    }
  }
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

async function ensureEnrolledSingleFlight(): Promise<boolean> {
  if (enrollmentInFlight !== null) {
    return enrollmentInFlight;
  }
  const bridge = plugin;
  if (bridge === null) return false;
  let run!: Promise<boolean>;
  run = (async (): Promise<boolean> => {
    try {
      const status = await bridge.ensureEnrolled();
      if (!status.configured) {
        console.info('push: this build carries no push configuration; this phone will not be woken');
        enrolled = false;
        return false;
      }
      enrolled = status.enrolled;
      return enrolled;
    } catch (err) {
      console.warn('push: this phone could not enroll with the push relay', err);
      enrolled = false;
      return false;
    } finally {
      if (enrollmentInFlight === run) {
        enrollmentInFlight = null;
      }
    }
  })();
  enrollmentInFlight = run;
  return run;
}

async function ensureAndRegisterAll(): Promise<void> {
  if (!enrolled) {
    const ok = await ensureEnrolledSingleFlight();
    if (!ok) return;
  }
  await registerEverywhere();
}

async function ensureAndRegisterBackend(key: BackendKey): Promise<void> {
  if (!enrolled) {
    const ok = await ensureEnrolledSingleFlight();
    if (!ok) return;
  }
  await registerBackend(key);
}

async function refreshEnrollmentAndRegister(): Promise<void> {
  const ok = await ensureEnrolledSingleFlight();
  if (!ok) return;
  await registerEverywhere();
}

async function registerEverywhere(): Promise<void> {
  if (!enrolled || plugin === null) return;
  for (const entry of attachedBackends()) {
    await registerBackend(entry.id);
  }
}

async function registerBackend(key: BackendKey): Promise<void> {
  const bridge = plugin;
  if (!enrolled || bridge === null) return;
  if (!isBackendAttached(key)) return;
  const backendUuid = resolveBackendUuid(key);
  // Defer provisioning until a real backend UUID is known (never mint an
  // unbound grant keyed on empty HOME_BACKEND).
  if (backendUuid === '') return;

  try {
    const grant = await bridge.provisionGrant({ backendId: backendUuid });
    // Fence against detach racing await provisionGrant: if the backend was
    // removed while provisioning ran, revoke the grant instead of registering.
    if (detachedBackends.has(key) || !isBackendAttached(key) || resolveBackendUuid(key) !== backendUuid) {
      await bridge.revokeGrant({ backendId: backendUuid }).catch((err) => {
        console.warn(`push: could not revoke fenced grant for ${backendUuid}`, err);
      });
      return;
    }
    await withBackendTarget(key, () =>
      RegisterPushGrant(grant.platform, grant.grantId, grant.sendSecret, grant.encKey),
    );
    if (typeof bridge.confirmGrantRegistered === 'function') {
      await bridge.confirmGrantRegistered({ backendId: backendUuid, grantId: grant.grantId }).catch((err) => {
        console.warn(`push: could not retire superseded grant for ${backendUuid}`, err);
      });
    }
  } catch (err) {
    const msg = errString(err);
    if (msg.includes('REENROLL_REQUIRED') || msg.includes('not enrolled at relay')) {
      enrolled = false;
      void ensureEnrolledSingleFlight();
    }
    console.warn(`push: ${key} did not record this phone`, err);
  }
}

function isBackendAttached(key: BackendKey): boolean {
  return attachedBackends().some((entry) => entry.id === key);
}

function resolveBackendUuid(key: BackendKey): string {
  const live = getBackendIdentity(key)?.backendId;
  if (live && live !== '') return live;
  const entry = backendById(key);
  if (entry?.backendId && entry.backendId !== '') return entry.backendId;
  // Attached remote entries use their backend UUID as their BackendKey, while
  // HOME_BACKEND is "" and must wait for bootstrap/pairing identity.
  return key !== '' ? key : '';
}

export function __pushEnrolledForTest(): boolean {
  return enrolled;
}
