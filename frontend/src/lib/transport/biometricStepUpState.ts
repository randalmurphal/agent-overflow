// Reactive per-backend state and native signer hook for hardware-backed
// biometric step-up keys.
//
// Kept as a pure leaf in `transport/` (no Capacitor or bindings imports) so
// `stepUp.ts`, `scopeRefusal.ts`, and `backends.ts` can read usability and
// drop detached entries without introducing a cycle with `stores/bindings.ts`
// or pulling native code into browser/desktop startup chunks.

import { createSubscriber } from 'svelte/reactivity';
import { HOME_BACKEND, type BackendKey } from './backendKey';

export type BiometricKeyLevel = 'strongbox' | 'tee' | '';

export interface BiometricStepUpSnapshot {
  readonly hardwareAvailable: boolean;
  readonly strongBoxSupported: boolean;
  readonly enrolledOnBackend: boolean;
  readonly localKeyPresent: boolean;
  readonly keyLevel: BiometricKeyLevel;
  readonly enrolledAtMs: number;
  readonly canEnroll: boolean;
  readonly invalidated: boolean;
  readonly synced: boolean;
}

export type BiometricStepUpSigner = (
  backend: BackendKey,
  challenge: string,
) => Promise<string>;

const EMPTY_SNAPSHOT: BiometricStepUpSnapshot = Object.freeze({
  hardwareAvailable: false,
  strongBoxSupported: false,
  enrolledOnBackend: false,
  localKeyPresent: false,
  keyLevel: '',
  enrolledAtMs: 0,
  canEnroll: false,
  invalidated: false,
  synced: false,
});

const states = new Map<BackendKey, BiometricStepUpSnapshot>();
let signer: BiometricStepUpSigner | null = null;
let notifyChanged: (() => void) | null = null;
const subscribeState = createSubscriber((update) => {
  notifyChanged = update;
  return () => {
    if (notifyChanged === update) notifyChanged = null;
  };
});

function sameSnapshot(a: BiometricStepUpSnapshot, b: BiometricStepUpSnapshot): boolean {
  return (
    a.hardwareAvailable === b.hardwareAvailable &&
    a.strongBoxSupported === b.strongBoxSupported &&
    a.enrolledOnBackend === b.enrolledOnBackend &&
    a.localKeyPresent === b.localKeyPresent &&
    a.keyLevel === b.keyLevel &&
    a.enrolledAtMs === b.enrolledAtMs &&
    a.canEnroll === b.canEnroll &&
    a.invalidated === b.invalidated &&
    a.synced === b.synced
  );
}

/** Reactive read of `backend`'s hardware biometric step-up state. */
export function biometricStepUpSnapshot(
  backend: BackendKey = HOME_BACKEND,
): BiometricStepUpSnapshot {
  subscribeState();
  return states.get(backend) ?? EMPTY_SNAPSHOT;
}

/**
 * Whether `backend` has a live hardware-backed biometric step-up key ready to
 * sign on this device right now.
 */
export function biometricStepUpUsable(backend: BackendKey = HOME_BACKEND): boolean {
  const snap = biometricStepUpSnapshot(backend);
  return snap.hardwareAvailable && snap.enrolledOnBackend && snap.localKeyPresent && !snap.invalidated;
}

/** Merge updated hardware/backend status for `backend`. */
export function setBiometricStepUpState(
  backend: BackendKey,
  patch: Partial<BiometricStepUpSnapshot>,
): BiometricStepUpSnapshot {
  const prev = states.get(backend) ?? EMPTY_SNAPSHOT;
  const next: BiometricStepUpSnapshot = {
    hardwareAvailable: patch.hardwareAvailable ?? prev.hardwareAvailable,
    strongBoxSupported: patch.strongBoxSupported ?? prev.strongBoxSupported,
    enrolledOnBackend: patch.enrolledOnBackend ?? prev.enrolledOnBackend,
    localKeyPresent: patch.localKeyPresent ?? prev.localKeyPresent,
    keyLevel: patch.keyLevel ?? prev.keyLevel,
    enrolledAtMs: patch.enrolledAtMs ?? prev.enrolledAtMs,
    canEnroll: patch.canEnroll ?? prev.canEnroll,
    invalidated: patch.invalidated ?? prev.invalidated,
    synced: patch.synced ?? prev.synced,
  };
  if (sameSnapshot(prev, next) && states.has(backend)) return prev;
  states.set(backend, next);
  notifyChanged?.();
  return next;
}

/**
 * Mark `backend`'s local hardware key as unusable after Android Keystore
 * reports `key_invalidated` or `key_missing`.
 */
export function markBiometricStepUpInvalidated(backend: BackendKey): void {
  const prev = states.get(backend);
  if (!prev) return;
  setBiometricStepUpState(backend, {
    localKeyPresent: false,
    invalidated: true,
  });
}

/** Drop cached state for a detached or cleared backend. */
export function forgetBiometricStepUpState(backend: BackendKey): void {
  if (!states.delete(backend)) return;
  notifyChanged?.();
}

/** Drop cached state for all backends (e.g. global session storage clear). */
export function clearAllBiometricStepUpStates(): void {
  if (states.size === 0) return;
  states.clear();
  notifyChanged?.();
}

/** Install or clear the native challenge signer (called by `native/biometricStepUp.ts`). */
export function registerBiometricStepUpSigner(next: BiometricStepUpSigner | null): void {
  if (signer === next) return;
  signer = next;
  notifyChanged?.();
}

/** Read the installed native challenge signer, or null off the shell. */
export function getBiometricStepUpSigner(): BiometricStepUpSigner | null {
  subscribeState();
  return signer;
}

/** Test seam: reset all state and signer between tests. */
export function __resetBiometricStepUpStateForTest(): void {
  const had = states.size > 0 || signer !== null;
  states.clear();
  signer = null;
  if (had) notifyChanged?.();
}
