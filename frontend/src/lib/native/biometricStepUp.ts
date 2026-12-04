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
  clearAllBiometricStepUpStates,
  forgetBiometricStepUpState,
  markBiometricStepUpInvalidated,
  registerBiometricStepUpSigner,
  setBiometricStepUpState,
  type BiometricKeyLevel,
  type BiometricStepUpSnapshot,
} from '../transport/biometricStepUpState';
import { hasPairedSession } from '../transport/deviceSession';
import { onPairedSessionChanged } from '../transport/pairedSessionEvents';
import { PasskeyAbandonedError } from '../transport/passkey';
import { isNativeShell } from './platform';
import { biometricKeyPlugin, type BiometricKeyPlugin } from './plugins';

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
 */
export async function syncBiometricStepUpStatus(
  backend: BackendKey = HOME_BACKEND,
): Promise<BiometricStepUpSnapshot> {
  if (!isNativeShell()) {
    return setBiometricStepUpState(backend, {
      hardwareAvailable: false,
      strongBoxSupported: false,
      enrolledOnBackend: false,
      localKeyPresent: false,
      keyLevel: '',
      enrolledAtMs: 0,
      canEnroll: false,
      invalidated: false,
      synced: true,
    });
  }
  const plugin = await biometricKeyPlugin();
  if (plugin === null) {
    return setBiometricStepUpState(backend, {
      hardwareAvailable: false,
      strongBoxSupported: false,
      enrolledOnBackend: false,
      localKeyPresent: false,
      keyLevel: '',
      enrolledAtMs: 0,
      canEnroll: false,
      invalidated: false,
      synced: true,
    });
  }

  let availability = { available: false, strongBoxSupported: false, reason: 'unavailable' };
  try {
    availability = await plugin.isAvailable();
  } catch {
    return setBiometricStepUpState(backend, {
      hardwareAvailable: false,
      strongBoxSupported: false,
      enrolledOnBackend: false,
      localKeyPresent: false,
      keyLevel: '',
      enrolledAtMs: 0,
      canEnroll: false,
      invalidated: false,
      synced: true,
    });
  }

  let localKeyPresent = false;
  try {
    const keyInfo = await plugin.hasKey({ alias: backend });
    localKeyPresent = keyInfo.exists === true;
  } catch {
    localKeyPresent = false;
  }

  try {
    const status = await withBackendTarget(backend, () => DeviceStepUpStatus());
    const enrolled = status.enrolled === true;
    return setBiometricStepUpState(backend, {
      hardwareAvailable: availability.available === true,
      strongBoxSupported: availability.strongBoxSupported === true,
      enrolledOnBackend: enrolled,
      localKeyPresent,
      keyLevel: normalizeKeyLevel(status.keyLevel),
      enrolledAtMs: status.enrolledAtMs ?? 0,
      canEnroll: status.canEnroll === true,
      invalidated: enrolled && !localKeyPresent,
      synced: true,
    });
  } catch {
    return setBiometricStepUpState(backend, {
      hardwareAvailable: availability.available === true,
      strongBoxSupported: availability.strongBoxSupported === true,
      localKeyPresent,
    });
  }
}

/**
 * Enroll a new hardware-backed biometric step-up EC P-256 key on `backend`.
 *
 * Cleans up the freshly generated Android Keystore alias if the backend
 * refuses `FinishDeviceStepUpEnrollment` so local and server state stay aligned.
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

  const availability = await plugin.isAvailable();
  if (!availability.available) {
    throw new Error('Set up a screen lock or biometric on this device before enabling biometric confirmation.');
  }

  const challenge = await withBackendTarget(backend, () => BeginDeviceStepUpEnrollment());
  let enrolledLocally = false;
  try {
    const signed = await plugin.enrollKey({
      alias: backend,
      challenge: challenge.challenge,
      title: 'Enable biometric confirmation',
      subtitle: 'Verify to bind a hardware step-up key for this computer',
    });
    enrolledLocally = true;
    const status = await withBackendTarget(backend, () =>
      FinishDeviceStepUpEnrollment(
        challenge.ceremonyId,
        signed.publicKeyJwk,
        signed.signature,
        signed.keyLevel,
      ),
    );
    return setBiometricStepUpState(backend, {
      hardwareAvailable: true,
      strongBoxSupported: availability.strongBoxSupported === true,
      enrolledOnBackend: status.enrolled === true,
      localKeyPresent: true,
      keyLevel: normalizeKeyLevel(status.keyLevel ?? signed.keyLevel),
      enrolledAtMs: status.enrolledAtMs ?? Date.now(),
      canEnroll: status.canEnroll === true,
      invalidated: false,
      synced: true,
    });
  } catch (err) {
    if (enrolledLocally) {
      await plugin.deleteKey({ alias: backend }).catch(() => {});
    }
    if (pluginErrorCode(err) === 'cancelled') {
      throw new PasskeyAbandonedError();
    }
    throw err;
  }
}

/**
 * Remove the hardware biometric step-up key from `backend` and Android Keystore.
 * Removing is subtractive and requires no step-up proof.
 */
export async function removeBiometricStepUp(backend: BackendKey = HOME_BACKEND): Promise<void> {
  await withBackendTarget(backend, () => RemoveDeviceStepUpKey());
  const plugin = await biometricKeyPlugin();
  if (plugin !== null) {
    await plugin.deleteKey({ alias: backend }).catch(() => {});
  }
  setBiometricStepUpState(backend, {
    enrolledOnBackend: false,
    localKeyPresent: false,
    keyLevel: '',
    enrolledAtMs: 0,
    invalidated: false,
    synced: true,
  });
}

/**
 * Best-effort local Keystore cleanup when a computer is detached or unpaired.
 * Never throws so detaching an unreachable computer always completes.
 */
export async function cleanupBiometricStepUpOnDetach(backend: BackendKey): Promise<void> {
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
        statusCancels.delete(id);
        lastState.delete(id);
      }
    }
  };

  reconcile();
  const stopBackends = onBackendsChanged(reconcile);
  const stopSessions = onPairedSessionChanged((backend) => {
    if (backend === null) {
      clearAllBiometricStepUpStates();
      return;
    }
    if (!hasPairedSession(backend)) {
      forgetBiometricStepUpState(backend);
      return;
    }
    void syncBiometricStepUpStatus(backend);
  });

  const stop = (): void => {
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
