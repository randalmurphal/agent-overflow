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
  readonly publicKeyThumbprint: string;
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
  publicKeyThumbprint: '',
  canEnroll: false,
  invalidated: false,
  synced: false,
});

const states = new Map<BackendKey, BiometricStepUpSnapshot>();
const epochs = new Map<BackendKey, number>();
const detachGenerations = new Map<BackendKey, number>();
let globalEpoch = 0;
let globalDetachGeneration = 0;
let signer: BiometricStepUpSigner | null = null;
let notifyChanged: (() => void) | null = null;
const subscribeState = createSubscriber((update) => {
  notifyChanged = update;
  return () => {
    if (notifyChanged === update) notifyChanged = null;
  };
});

function bumpEpoch(backend: BackendKey): void {
  epochs.set(backend, (epochs.get(backend) ?? 0) + 1);
}

function bumpDetachGeneration(backend: BackendKey): void {
  detachGenerations.set(backend, (detachGenerations.get(backend) ?? 0) + 1);
}

/**
 * Monotonic generation token for `backend` (including global clears). Async
 * status sync reads capture this before awaiting and drop stale results if it
 * moves for any reason (including invalidation, enrollment, or detach).
 */
export function biometricStepUpEpoch(backend: BackendKey = HOME_BACKEND): string {
  return `${globalEpoch}:${epochs.get(backend) ?? 0}`;
}

/**
 * Monotonic detachment generation token for `backend` (bumped only on backend
 * detach, session-clear forget, or global clear). Async mutations capture this
 * alongside `pairedSessionId` so a late result cannot republish state after
 * detach or session replacement.
 */
export function biometricStepUpDetachGeneration(backend: BackendKey = HOME_BACKEND): string {
  return `${globalDetachGeneration}:${detachGenerations.get(backend) ?? 0}`;
}

function sameSnapshot(a: BiometricStepUpSnapshot, b: BiometricStepUpSnapshot): boolean {
  return (
    a.hardwareAvailable === b.hardwareAvailable &&
    a.strongBoxSupported === b.strongBoxSupported &&
    a.enrolledOnBackend === b.enrolledOnBackend &&
    a.localKeyPresent === b.localKeyPresent &&
    a.keyLevel === b.keyLevel &&
    a.enrolledAtMs === b.enrolledAtMs &&
    a.publicKeyThumbprint === b.publicKeyThumbprint &&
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
 * Whether `backend` has a verified, synced hardware-backed biometric step-up
 * key ready to sign on this device right now.
 */
export function biometricStepUpUsable(backend: BackendKey = HOME_BACKEND): boolean {
  const snap = biometricStepUpSnapshot(backend);
  return (
    snap.synced &&
    snap.hardwareAvailable &&
    snap.enrolledOnBackend &&
    snap.localKeyPresent &&
    !snap.invalidated
  );
}

/** Merge updated hardware/backend status for `backend`. */
export function setBiometricStepUpState(
  backend: BackendKey,
  patch: Partial<BiometricStepUpSnapshot>,
): BiometricStepUpSnapshot {
  bumpEpoch(backend);
  const prev = states.get(backend) ?? EMPTY_SNAPSHOT;
  const next: BiometricStepUpSnapshot = {
    hardwareAvailable: patch.hardwareAvailable ?? prev.hardwareAvailable,
    strongBoxSupported: patch.strongBoxSupported ?? prev.strongBoxSupported,
    enrolledOnBackend: patch.enrolledOnBackend ?? prev.enrolledOnBackend,
    localKeyPresent: patch.localKeyPresent ?? prev.localKeyPresent,
    keyLevel: patch.keyLevel ?? prev.keyLevel,
    enrolledAtMs: patch.enrolledAtMs ?? prev.enrolledAtMs,
    publicKeyThumbprint: patch.publicKeyThumbprint ?? prev.publicKeyThumbprint,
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
  bumpEpoch(backend);
  const prev = states.get(backend);
  if (!prev) return;
  setBiometricStepUpState(backend, {
    localKeyPresent: false,
    invalidated: true,
  });
}

/** Drop cached state for a detached or cleared backend. */
export function forgetBiometricStepUpState(backend: BackendKey): void {
  bumpEpoch(backend);
  bumpDetachGeneration(backend);
  if (!states.delete(backend)) return;
  notifyChanged?.();
}

/** Drop cached state for all backends (e.g. global session storage clear). */
export function clearAllBiometricStepUpStates(): void {
  globalEpoch += 1;
  globalDetachGeneration += 1;
  epochs.clear();
  detachGenerations.clear();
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
  epochs.clear();
  detachGenerations.clear();
  globalEpoch += 1;
  globalDetachGeneration += 1;
  signer = null;
  if (had) notifyChanged?.();
}
