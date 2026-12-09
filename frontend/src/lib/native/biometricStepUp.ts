// Native shell lifecycle and ceremonies for hardware-backed biometric step-up
// keys (`BiometricKeyPlugin.java`).
//
// Separation of concerns:
// - `lock.ts` / `LockScreen.svelte` stays 100% local and offline.
// - `deviceKey.ts` keeps WebView IndexedDB keys for ordinary session proofs.
// - This module manages only per-backend Android Keystore EC P-256 step-up
//   keys gated by per-use `BiometricPrompt.CryptoObject` verification.

import {
  BeginDeviceStepUpEnrollment,
  DeviceStepUpStatus,
  FinishDeviceStepUpEnrollment,
  RemoveDeviceStepUpKey,
} from '../stores/bindings';
import {
  attachedBackends,
  onBackendsChanged,
  withBackendTarget,
  type BackendEntry,
} from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import {
  biometricStepUpDetachGeneration,
  biometricStepUpEpoch,
  biometricStepUpSnapshot,
  clearAllBiometricStepUpStates,
  forgetBiometricStepUpState,
  markBiometricStepUpInvalidated,
  registerBiometricStepUpSigner,
  setBiometricStepUpState,
  type BiometricKeyLevel,
  type BiometricStepUpSnapshot,
} from '../transport/biometricStepUpState';
import { hasPairedSession, pairedSessionId } from '../transport/deviceSession';
import { onPairedSessionChanged } from '../transport/pairedSessionEvents';
import { PasskeyAbandonedError } from '../transport/passkey';
import { TransportError } from '../transport/wsClient';
import { isNativeShell } from './platform';
import { createLifetime } from '../utils/lifetime';
import {
  biometricKeyPlugin,
  type BiometricKeyHasKeyResult,
  type BiometricKeyPlugin,
} from './plugins';

// Delay before re-checking status when a staged candidate's enrollment ceremony
// is still open on the server (bounded by the server's 5-minute ceremony TTL).
const PENDING_RECHECK_DELAY_MS = 3_000;
const MAX_DISCARD_RETRIES = 2;

// Reference count of active `enrollBiometricStepUp` calls per backend.
// Concurrent status syncs must not mutate pending candidates while any
// enrollment call is in flight for that backend.
const inFlightEnrollments = new Map<BackendKey, number>();

// Backends where a status sync saw pending candidates while an enrollment was
// in flight and deferred reconciliation until the final enrollment settles.
const deferredReconciliations = new Set<BackendKey>();

// Bounded per-candidate failure count for native discardEnrollment failures so
// a permanently broken Keystore alias stops retrying without blocking open
// ceremonies on the same backend.
const discardFailuresByCandidate = new Map<string, number>();

// Per-backend follow-up timers scheduled while an unresolved candidate's
// ceremony is still open on the server or a transient discard failure retries.
// `rechecks` owns them; the map holds each backend's release.
let rechecks = createLifetime();
const pendingRecheckTimers = new Map<BackendKey, () => void>();

function clearPendingRecheck(backend: BackendKey): void {
  pendingRecheckTimers.get(backend)?.();
  pendingRecheckTimers.delete(backend);
}

function clearBackendPendingTracking(backend: BackendKey): void {
  clearPendingRecheck(backend);
  deferredReconciliations.delete(backend);
  const prefix = `${backend}:`;
  for (const key of discardFailuresByCandidate.keys()) {
    if (key.startsWith(prefix)) discardFailuresByCandidate.delete(key);
  }
}

function clearAllPendingRechecks(): void {
  rechecks.dispose();
  rechecks = createLifetime();
  pendingRecheckTimers.clear();
  deferredReconciliations.clear();
  discardFailuresByCandidate.clear();
}

function schedulePendingRecheck(backend: BackendKey): void {
  if (pendingRecheckTimers.has(backend)) return;
  pendingRecheckTimers.set(backend, rechecks.timeout(() => {
    pendingRecheckTimers.delete(backend);
    void syncBiometricStepUpStatus(backend);
  }, PENDING_RECHECK_DELAY_MS));
}

function enterInFlightEnrollment(backend: BackendKey): void {
  inFlightEnrollments.set(backend, (inFlightEnrollments.get(backend) ?? 0) + 1);
}

function leaveInFlightEnrollment(backend: BackendKey): void {
  const next = (inFlightEnrollments.get(backend) ?? 1) - 1;
  if (next <= 0) {
    inFlightEnrollments.delete(backend);
    if (deferredReconciliations.delete(backend)) {
      void syncBiometricStepUpStatus(backend);
    }
  } else {
    inFlightEnrollments.set(backend, next);
  }
}

function hasInFlightEnrollment(backend: BackendKey): boolean {
  return (inFlightEnrollments.get(backend) ?? 0) > 0;
}

function pluginErrorCode(err: unknown): string {
  if (err && typeof err === 'object' && 'code' in err && typeof err.code === 'string') {
    return err.code;
  }
  return '';
}

function normalizeKeyLevel(level: string | undefined): BiometricKeyLevel {
  if (level === 'strongbox' || level === 'tee') return level;
  return '';
}

/**
 * Whether an error from `FinishDeviceStepUpEnrollment` is a definitive
 * server-side refusal (meaning the backend processed the RPC and rejected it,
 * rather than a disconnect, timeout, or transport ambiguity where Finish may
 * still commit).
 */
function isDefinitiveFinishRefusal(err: unknown): boolean {
  if (!(err instanceof TransportError)) return false;
  return (
    err.code !== 'disconnected' &&
    err.code !== 'timeout' &&
    err.code !== 'client_overloaded'
  );
}

function mapSignError(backend: BackendKey, err: unknown): Error {
  const code = pluginErrorCode(err);
  if (code === 'cancelled') return new PasskeyAbandonedError();
  if (code === 'key_invalidated' || code === 'key_missing') {
    markBiometricStepUpInvalidated(backend);
  }
  if (err instanceof Error) return err;
  return new Error(typeof err === 'string' ? err : 'Biometric confirmation failed.');
}

async function signChallengeWithPlugin(
  plugin: BiometricKeyPlugin,
  backend: BackendKey,
  challenge: string,
): Promise<string> {
  try {
    const result = await plugin.signChallenge({
      alias: backend,
      challenge,
      title: 'Confirm sensitive action',
      subtitle: 'Verify with biometrics to continue',
    });
    return result.signature;
  } catch (err) {
    throw mapSignError(backend, err);
  }
}

/**
 * Inspect local Keystore availability/presence and fetch backend enrollment
 * status for `backend`, updating the reactive snapshot in `biometricStepUpState`.
 *
 * Captures the backend's state epoch and paired session ID before awaiting so
 * a slow response cannot undo a detach, session replacement, or invalidation.
 */
export async function syncBiometricStepUpStatus(
  backend: BackendKey = HOME_BACKEND,
): Promise<BiometricStepUpSnapshot> {
  const startEpoch = biometricStepUpEpoch(backend);
  const startSession = pairedSessionId(backend);
  const isStale = (): boolean =>
    biometricStepUpEpoch(backend) !== startEpoch || pairedSessionId(backend) !== startSession;

  if (!isNativeShell()) {
    return setBiometricStepUpState(backend, {
      hardwareAvailable: false,
      strongBoxSupported: false,
      enrolledOnBackend: false,
      localKeyPresent: false,
      keyLevel: '',
      enrolledAtMs: 0,
      publicKeyThumbprint: '',
      canEnroll: false,
      invalidated: false,
      synced: true,
    });
  }
  const plugin = await biometricKeyPlugin();
  if (isStale()) return biometricStepUpSnapshot(backend);
  if (plugin === null) {
    return setBiometricStepUpState(backend, {
      hardwareAvailable: false,
      strongBoxSupported: false,
      enrolledOnBackend: false,
      localKeyPresent: false,
      keyLevel: '',
      enrolledAtMs: 0,
      publicKeyThumbprint: '',
      canEnroll: false,
      invalidated: false,
      synced: true,
    });
  }

  let availability = { available: false, strongBoxSupported: false, reason: 'unavailable' };
  try {
    availability = await plugin.isAvailable();
  } catch {
    if (isStale()) return biometricStepUpSnapshot(backend);
    clearPendingRecheck(backend);
    return setBiometricStepUpState(backend, {
      hardwareAvailable: false,
      strongBoxSupported: false,
      enrolledOnBackend: false,
      localKeyPresent: false,
      keyLevel: '',
      enrolledAtMs: 0,
      publicKeyThumbprint: '',
      canEnroll: false,
      invalidated: false,
      synced: true,
    });
  }
  if (isStale()) return biometricStepUpSnapshot(backend);

  let keyInfo: BiometricKeyHasKeyResult = { exists: false };
  try {
    keyInfo = await plugin.hasKey({ alias: backend });
  } catch {
    keyInfo = { exists: false };
  }
  if (isStale()) return biometricStepUpSnapshot(backend);

  try {
    const status = await withBackendTarget(backend, () => DeviceStepUpStatus());
    if (isStale()) return biometricStepUpSnapshot(backend);

    const enrolled = status.enrolled === true;
    const serverThumb = status.publicKeyThumbprint ?? '';
    const serverEnrolledAtMs = status.enrolledAtMs ?? 0;
    let localExists = keyInfo.exists === true;
    let localThumb = keyInfo.publicKeyThumbprint ?? '';

    // Reconcile staged candidates only when no enrollment is currently in flight.
    // Resolution is strictly server-authoritative (no wall-clock heuristics):
    // - exact server thumbprint match -> promote candidate;
    // - pendingEnrollmentCeremoniesAuthoritative === true AND ceremonyId is in
    //   pendingEnrollmentCeremonyIds -> retain and schedule a bounded follow-up
    //   sync while connected so a delayed Finish commit promotes automatically;
    // - pendingEnrollmentCeremoniesAuthoritative === true AND ceremonyId is
    //   absent -> discard (Finish refused, removed, expired, or restarted).
    // When the server omits pendingEnrollmentCeremoniesAuthoritative (non-phone
    // session or older backend where Wails coerces missing/null arrays to []),
    // never discard candidates.
    const pendingList = keyInfo.pendingCandidates ?? [];
    const authoritativeCeremonies = status.pendingEnrollmentCeremoniesAuthoritative === true;
    const openCeremonies =
      authoritativeCeremonies && Array.isArray(status.pendingEnrollmentCeremonyIds)
        ? new Set(status.pendingEnrollmentCeremonyIds)
        : null;
    let hasRetainedOpenCandidate = false;
    let shouldRetryDiscard = false;
    if (pendingList.length > 0) {
      if (hasInFlightEnrollment(backend)) {
        // Defer reconciliation until the active enrollment settles so a
        // cancelled retry cannot strand an already-committed earlier candidate.
        deferredReconciliations.add(backend);
      } else {
        for (const pending of pendingList) {
          const failKey = `${backend}:${pending.candidateId}`;
          if (enrolled && serverThumb !== '' && pending.publicKeyThumbprint === serverThumb) {
            try {
              await plugin.commitEnrollment({
                alias: backend,
                candidateId: pending.candidateId,
              });
              discardFailuresByCandidate.delete(failKey);
              localExists = true;
              localThumb = serverThumb;
            } catch (err) {
              console.warn('biometricStepUp: could not commit reconciled pending key', err);
            }
            continue;
          }
          if (openCeremonies !== null) {
            if (pending.ceremonyId && openCeremonies.has(pending.ceremonyId)) {
              hasRetainedOpenCandidate = true;
            } else {
              const priorFails = discardFailuresByCandidate.get(failKey) ?? 0;
              if (priorFails <= MAX_DISCARD_RETRIES) {
                try {
                  await plugin.discardEnrollment({
                    alias: backend,
                    candidateId: pending.candidateId,
                  });
                  discardFailuresByCandidate.delete(failKey);
                } catch (err) {
                  const nextFails = priorFails + 1;
                  discardFailuresByCandidate.set(failKey, nextFails);
                  if (nextFails <= MAX_DISCARD_RETRIES) {
                    shouldRetryDiscard = true;
                  }
                  console.warn('biometricStepUp: could not discard staged key', err);
                }
              }
            }
          }
        }
        if (discardFailuresByCandidate.size > 0) {
          const prefix = `${backend}:`;
          const liveKeys = new Set(pendingList.map((p) => `${prefix}${p.candidateId}`));
          for (const key of discardFailuresByCandidate.keys()) {
            if (key.startsWith(prefix) && !liveKeys.has(key)) {
              discardFailuresByCandidate.delete(key);
            }
          }
        }
        if (isStale()) return biometricStepUpSnapshot(backend);
      }
    }
    if (hasRetainedOpenCandidate || shouldRetryDiscard) {
      schedulePendingRecheck(backend);
    } else {
      clearPendingRecheck(backend);
    }

    const localKeyMatches =
      localExists &&
      (serverThumb === '' ? true : localThumb !== '' && localThumb === serverThumb);
    return setBiometricStepUpState(backend, {
      hardwareAvailable: availability.available === true,
      strongBoxSupported: availability.strongBoxSupported === true,
      enrolledOnBackend: enrolled,
      localKeyPresent: localKeyMatches,
      keyLevel: normalizeKeyLevel(status.keyLevel),
      enrolledAtMs: serverEnrolledAtMs,
      publicKeyThumbprint: serverThumb,
      canEnroll: status.canEnroll === true,
      invalidated: enrolled && !localKeyMatches,
      synced: true,
    });
  } catch {
    if (isStale()) return biometricStepUpSnapshot(backend);
    clearPendingRecheck(backend);
    // Never advertise a stale enrollment permit or unverified alias existence
    // across a failed status read. Setting synced: false disables automatic
    // step-up prompting until a fresh verified sync succeeds.
    return setBiometricStepUpState(backend, {
      hardwareAvailable: availability.available === true,
      strongBoxSupported: availability.strongBoxSupported === true,
      ...(keyInfo.exists ? {} : { localKeyPresent: false }),
      canEnroll: false,
      synced: false,
    });
  }
}

/**
 * Enroll a new hardware-backed biometric step-up EC P-256 key on `backend`.
 *
 * Stages the candidate key in Android Keystore without touching any active key.
 * Promotes the candidate only after the backend confirms persistence. On a
 * Finish failure, reconciles against `DeviceStepUpStatus()`: commits if the
 * server persisted the candidate, discards ONLY on a definitive server RPC
 * refusal (never on a transport drop where a delayed Finish may still commit),
 * and guards state publication against detach or paired-session replacement.
 */
export async function enrollBiometricStepUp(
  backend: BackendKey = HOME_BACKEND,
): Promise<BiometricStepUpSnapshot> {
  if (!isNativeShell()) {
    throw new Error('Hardware biometric step-up is only available in the mobile app.');
  }
  const plugin = await biometricKeyPlugin();
  if (plugin === null) {
    throw new Error('This app build does not support hardware biometric confirmation.');
  }

  const startDetachGen = biometricStepUpDetachGeneration(backend);
  const startSession = pairedSessionId(backend);
  const isSameLifecycle = (): boolean =>
    biometricStepUpDetachGeneration(backend) === startDetachGen &&
    pairedSessionId(backend) === startSession;

  const availability = await plugin.isAvailable();
  if (!availability.available) {
    throw new Error('Set up a screen lock or biometric on this device before enabling biometric confirmation.');
  }

  enterInFlightEnrollment(backend);
  try {
    const challenge = await withBackendTarget(backend, () => BeginDeviceStepUpEnrollment());
    if (!isSameLifecycle()) {
      throw new Error('Computer session changed during biometric enrollment.');
    }
    let signed: Awaited<ReturnType<BiometricKeyPlugin['enrollKey']>>;
    try {
      signed = await plugin.enrollKey({
        alias: backend,
        challenge: challenge.challenge,
        ceremonyId: challenge.ceremonyId,
        title: 'Enable biometric confirmation',
        subtitle: 'Verify to bind a hardware step-up key for this computer',
      });
    } catch (err) {
      if (pluginErrorCode(err) === 'cancelled') {
        throw new PasskeyAbandonedError();
      }
      throw err;
    }

    if (!isSameLifecycle()) {
      try {
        await plugin.discardEnrollment({ alias: backend, candidateId: signed.candidateId });
      } catch (discardErr) {
        console.warn('biometricStepUp: could not discard staged key after session change', discardErr);
      }
      throw new Error('Computer session changed during biometric enrollment.');
    }

    try {
      const status = await withBackendTarget(backend, () =>
        FinishDeviceStepUpEnrollment(
          challenge.ceremonyId,
          signed.publicKeyJwk,
          signed.signature,
          signed.keyLevel,
        ),
      );
      if (!isSameLifecycle()) {
        throw new Error('Computer session changed during biometric enrollment.');
      }
      await plugin.commitEnrollment({ alias: backend, candidateId: signed.candidateId });
      if (!isSameLifecycle()) {
        throw new Error('Computer session changed during biometric enrollment.');
      }
      return setBiometricStepUpState(backend, {
        hardwareAvailable: true,
        strongBoxSupported: availability.strongBoxSupported === true,
        enrolledOnBackend: status.enrolled === true,
        localKeyPresent: true,
        keyLevel: normalizeKeyLevel(status.keyLevel ?? signed.keyLevel),
        enrolledAtMs: status.enrolledAtMs ?? Date.now(),
        publicKeyThumbprint: status.publicKeyThumbprint ?? signed.publicKeyThumbprint,
        canEnroll: status.canEnroll === true,
        invalidated: false,
        synced: true,
      });
    } catch (err) {
      if (!isSameLifecycle()) {
        throw err;
      }
      const definitiveRefusal = isDefinitiveFinishRefusal(err);
      try {
        const reconciled = await withBackendTarget(backend, () => DeviceStepUpStatus());
        if (!isSameLifecycle()) {
          throw err;
        }
        if (
          reconciled.enrolled === true &&
          reconciled.publicKeyThumbprint &&
          reconciled.publicKeyThumbprint === signed.publicKeyThumbprint
        ) {
          await plugin.commitEnrollment({ alias: backend, candidateId: signed.candidateId });
          if (!isSameLifecycle()) {
            throw new Error('Computer session changed during biometric enrollment.', { cause: err });
          }
          return setBiometricStepUpState(backend, {
            hardwareAvailable: true,
            strongBoxSupported: availability.strongBoxSupported === true,
            enrolledOnBackend: true,
            localKeyPresent: true,
            keyLevel: normalizeKeyLevel(reconciled.keyLevel ?? signed.keyLevel),
            enrolledAtMs: reconciled.enrolledAtMs ?? Date.now(),
            publicKeyThumbprint: reconciled.publicKeyThumbprint,
            canEnroll: reconciled.canEnroll === true,
            invalidated: false,
            synced: true,
          });
        }
        // Discard only when Finish returned a definitive server refusal OR the
        // server authoritatively reports that this ceremony is no longer open.
        // If the ceremony is still listed as open on the server, retain it and
        // schedule a bounded follow-up sync so a delayed Finish commit promotes
        // automatically while the backend stays connected.
        const authoritative =
          reconciled.pendingEnrollmentCeremoniesAuthoritative === true &&
          Array.isArray(reconciled.pendingEnrollmentCeremonyIds);
        const ceremonyStillOpen =
          authoritative && reconciled.pendingEnrollmentCeremonyIds.includes(challenge.ceremonyId);
        const ceremonyClosed = authoritative && !ceremonyStillOpen;
        if (definitiveRefusal || ceremonyClosed) {
          try {
            await plugin.discardEnrollment({ alias: backend, candidateId: signed.candidateId });
          } catch (discardErr) {
            console.warn('biometricStepUp: could not discard staged key after failed enrollment', discardErr);
            if (isSameLifecycle()) deferredReconciliations.add(backend);
          }
        } else if (ceremonyStillOpen) {
          schedulePendingRecheck(backend);
        }
      } catch {
        if (isSameLifecycle()) deferredReconciliations.add(backend);
      }
      throw err;
    }
  } finally {
    leaveInFlightEnrollment(backend);
  }
}

/**
 * Remove the hardware biometric step-up key from `backend` and Android Keystore.
 * Removing is subtractive and requires no step-up proof. Native deletion errors
 * are surfaced so cleanup failures remain observable, and state publication is
 * fenced against detach or paired-session replacement.
 */
export async function removeBiometricStepUp(backend: BackendKey = HOME_BACKEND): Promise<void> {
  clearBackendPendingTracking(backend);
  const startDetachGen = biometricStepUpDetachGeneration(backend);
  const startSession = pairedSessionId(backend);
  const expectedThumbprint = biometricStepUpSnapshot(backend).publicKeyThumbprint;
  const isSameLifecycle = (): boolean =>
    biometricStepUpDetachGeneration(backend) === startDetachGen &&
    pairedSessionId(backend) === startSession;

  await withBackendTarget(backend, () => RemoveDeviceStepUpKey());
  if (!isSameLifecycle()) return;

  setBiometricStepUpState(backend, {
    enrolledOnBackend: false,
    keyLevel: '',
    enrolledAtMs: 0,
    publicKeyThumbprint: '',
    invalidated: false,
    synced: true,
  });
  const plugin = await biometricKeyPlugin();
  if (!isSameLifecycle()) return;
  if (plugin !== null) {
    await plugin.deleteKey({
      alias: backend,
      ...(expectedThumbprint ? { expectedThumbprint } : {}),
    });
  }
  if (!isSameLifecycle()) return;

  setBiometricStepUpState(backend, {
    localKeyPresent: false,
  });
}

/**
 * Best-effort local Keystore cleanup when a computer is detached or unpaired.
 * Never throws so detaching an unreachable computer always completes.
 */
export async function cleanupBiometricStepUpOnDetach(backend: BackendKey): Promise<void> {
  clearBackendPendingTracking(backend);
  forgetBiometricStepUpState(backend);
  if (!isNativeShell()) return;
  try {
    const plugin = await biometricKeyPlugin();
    if (plugin !== null) {
      await plugin.deleteKey({ alias: backend });
    }
  } catch (err) {
    console.warn('biometricStepUp: could not delete keystore alias on detach', err);
  }
}

let activeStop: (() => void) | null = null;

/**
 * Install the native step-up signer and keep every attached backend's
 * hardware biometric step-up status in sync across connects and reconnects.
 *
 * Shows no prompt and never blocks app lock or startup.
 */
export async function startBiometricStepUpSync(): Promise<() => void> {
  if (!isNativeShell()) return () => {};
  activeStop?.();

  const plugin = await biometricKeyPlugin();
  if (plugin === null) {
    registerBiometricStepUpSigner(null);
    return () => {};
  }

  registerBiometricStepUpSigner((backend, challenge) =>
    signChallengeWithPlugin(plugin, backend, challenge),
  );

  const statusCancels = new Map<BackendKey, () => void>();
  const lastState = new Map<BackendKey, string>();

  const watchBackend = (entry: BackendEntry): void => {
    if (statusCancels.has(entry.id)) return;
    const cancel = entry.client.onStatusChange((snap) => {
      const prev = lastState.get(entry.id);
      lastState.set(entry.id, snap.status);
      if (snap.status === 'connected' && prev !== 'connected') {
        void syncBiometricStepUpStatus(entry.id);
      } else if (snap.status !== 'connected') {
        clearPendingRecheck(entry.id);
      }
    });
    statusCancels.set(entry.id, cancel);
  };

  const reconcile = (): void => {
    const current = attachedBackends();
    const alive = new Set<BackendKey>();
    for (const entry of current) {
      alive.add(entry.id);
      watchBackend(entry);
    }
    for (const [id, cancel] of statusCancels) {
      if (!alive.has(id)) {
        cancel();
        clearBackendPendingTracking(id);
        statusCancels.delete(id);
        lastState.delete(id);
      }
    }
  };

  reconcile();
  const stopBackends = onBackendsChanged(reconcile);
  const stopSessions = onPairedSessionChanged((backend) => {
    if (backend === null) {
      clearAllPendingRechecks();
      clearAllBiometricStepUpStates();
      return;
    }
    clearBackendPendingTracking(backend);
    if (!hasPairedSession(backend)) {
      forgetBiometricStepUpState(backend);
      return;
    }
    forgetBiometricStepUpState(backend);
    void syncBiometricStepUpStatus(backend);
  });

  const stop = (): void => {
    clearAllPendingRechecks();
    stopBackends();
    stopSessions();
    for (const cancel of statusCancels.values()) cancel();
    statusCancels.clear();
    lastState.clear();
    registerBiometricStepUpSigner(null);
    if (activeStop === stop) activeStop = null;
  };
  activeStop = stop;
  return stop;
}
