import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const seam = vi.hoisted(() => ({
  native: true,
  bridge: null as {
    isAvailable: ReturnType<typeof vi.fn>;
    hasKey: ReturnType<typeof vi.fn>;
    enrollKey: ReturnType<typeof vi.fn>;
    signChallenge: ReturnType<typeof vi.fn>;
    deleteKey: ReturnType<typeof vi.fn>;
  } | null,
  pinned: null as string | null,
  backends: [] as Array<{
    id: string;
    client: {
      onStatusChange: (cb: (snap: { status: string }) => void) => () => void;
      emitStatus: (status: string) => void;
    };
  }>,
  backendListeners: new Set<() => void>(),
  pairedSessions: new Set<string>(),
  statusByBackend: new Map<string, {
    enrolled: boolean;
    keyLevel?: string;
    enrolledAtMs?: number;
    canEnroll: boolean;
  }>(),
  beginEnrollError: null as Error | null,
  finishEnrollError: null as Error | null,
  removedBackends: [] as string[],
}));

vi.mock('./platform', () => ({
  isNativeShell: () => seam.native,
  nativePlatform: () => (seam.native ? 'android' : 'web'),
}));

vi.mock('./plugins', () => ({
  biometricKeyPlugin: async () => seam.bridge,
}));

vi.mock('../stores/bindings', () => ({
  DeviceStepUpStatus: async () => {
    const backend = seam.pinned ?? 'home';
    return (
      seam.statusByBackend.get(backend) ?? {
        enrolled: false,
        canEnroll: false,
      }
    );
  },
  BeginDeviceStepUpEnrollment: async () => {
    if (seam.beginEnrollError) throw seam.beginEnrollError;
    return {
      ceremonyId: 'cer-enroll-1',
      challenge: 'AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA',
      expiresAtMs: Date.now() + 300_000,
    };
  },
  FinishDeviceStepUpEnrollment: async (
    _ceremonyId: string,
    _jwk: string,
    _sig: string,
    keyLevel: string,
  ) => {
    if (seam.finishEnrollError) throw seam.finishEnrollError;
    const backend = seam.pinned ?? 'home';
    const next = {
      enrolled: true,
      keyLevel,
      enrolledAtMs: 1_700_000_000_000,
      canEnroll: false,
    };
    seam.statusByBackend.set(backend, next);
    return next;
  },
  RemoveDeviceStepUpKey: async () => {
    const backend = seam.pinned ?? 'home';
    seam.removedBackends.push(backend);
    seam.statusByBackend.set(backend, { enrolled: false, canEnroll: false });
    return true;
  },
}));

vi.mock('../transport/backends', () => ({
  attachedBackends: () => seam.backends,
  onBackendsChanged: (listener: () => void) => {
    seam.backendListeners.add(listener);
    return () => seam.backendListeners.delete(listener);
  },
  withBackendTarget: <T>(backendId: string, issue: () => T): T => {
    seam.pinned = backendId;
    try {
      return issue();
    } finally {
      seam.pinned = null;
    }
  },
}));

vi.mock('../transport/deviceSession', () => ({
  hasPairedSession: (backend: string) => seam.pairedSessions.has(backend),
}));

import {
  cleanupBiometricStepUpOnDetach,
  enrollBiometricStepUp,
  removeBiometricStepUp,
  startBiometricStepUpSync,
  syncBiometricStepUpStatus,
} from './biometricStepUp';
import {
  __resetBiometricStepUpStateForTest,
  biometricStepUpSnapshot,
  biometricStepUpUsable,
  getBiometricStepUpSigner,
} from '../transport/biometricStepUpState';
import { notifyPairedSessionChanged } from '../transport/pairedSessionEvents';
import { PasskeyAbandonedError } from '../transport/passkey';

function makeBridge() {
  return {
    isAvailable: vi.fn(async () => ({
      available: true,
      strongBoxSupported: true,
      reason: 'ok',
    })),
    hasKey: vi.fn(async () => ({ exists: true })),
    enrollKey: vi.fn(async () => ({
      publicKeyJwk: '{"crv":"P-256","kty":"EC","x":"x","y":"y"}',
      signature: 'sig-enroll',
      keyLevel: 'strongbox' as const,
    })),
    signChallenge: vi.fn(async () => ({ signature: 'sig-step-up' })),
    deleteKey: vi.fn(async () => ({ deleted: true })),
  };
}

function makeBackendEntry(id: string, initialStatus = 'disconnected') {
  let status = initialStatus;
  const listeners = new Set<(snap: { status: string }) => void>();
  return {
    id,
    client: {
      onStatusChange: (cb: (snap: { status: string }) => void) => {
        listeners.add(cb);
        cb({ status });
        return () => listeners.delete(cb);
      },
      emitStatus: (next: string) => {
        status = next;
        for (const cb of listeners) cb({ status });
      },
    },
  };
}

let stopSync: (() => void) | null = null;

beforeEach(() => {
  seam.native = true;
  seam.bridge = makeBridge();
  seam.pinned = null;
  seam.backends = [];
  seam.backendListeners.clear();
  seam.pairedSessions.clear();
  seam.statusByBackend.clear();
  seam.beginEnrollError = null;
  seam.finishEnrollError = null;
  seam.removedBackends = [];
  __resetBiometricStepUpStateForTest();
});

afterEach(() => {
  stopSync?.();
  stopSync = null;
  __resetBiometricStepUpStateForTest();
});

describe('biometricStepUp native lifecycle', () => {
  it('syncs usable state only when hardware, backend enrollment, and local key all agree', async () => {
    seam.statusByBackend.set('mac-1', {
      enrolled: true,
      keyLevel: 'strongbox',
      enrolledAtMs: 1234,
      canEnroll: false,
    });

    const snap = await syncBiometricStepUpStatus('mac-1');
    expect(snap.hardwareAvailable).toBe(true);
    expect(snap.enrolledOnBackend).toBe(true);
    expect(snap.localKeyPresent).toBe(true);
    expect(snap.keyLevel).toBe('strongbox');
    expect(snap.invalidated).toBe(false);
    expect(biometricStepUpUsable('mac-1')).toBe(true);

    // Local key missing while backend still reports enrolled marks invalidated.
    seam.bridge!.hasKey.mockResolvedValueOnce({ exists: false });
    const stale = await syncBiometricStepUpStatus('mac-1');
    expect(stale.invalidated).toBe(true);
    expect(biometricStepUpUsable('mac-1')).toBe(false);
  });

  it('stays inert off the native shell or when the APK lacks the BiometricKey plugin', async () => {
    seam.native = false;
    await syncBiometricStepUpStatus('mac-1');
    expect(biometricStepUpUsable('mac-1')).toBe(false);

    seam.native = true;
    seam.bridge = null;
    await syncBiometricStepUpStatus('mac-1');
    expect(biometricStepUpUsable('mac-1')).toBe(false);
  });

  it('enrolls a hardware key and rolls back the local Keystore alias if backend finish fails', async () => {
    const snap = await enrollBiometricStepUp('mac-1');
    expect(snap.enrolledOnBackend).toBe(true);
    expect(snap.localKeyPresent).toBe(true);
    expect(snap.keyLevel).toBe('strongbox');
    expect(biometricStepUpUsable('mac-1')).toBe(true);
    expect(seam.bridge!.deleteKey).not.toHaveBeenCalled();

    // If FinishDeviceStepUpEnrollment rejects, the newly created Keystore alias must be deleted.
    seam.finishEnrollError = new Error('backend rejected enrollment');
    await expect(enrollBiometricStepUp('mac-2')).rejects.toThrow('backend rejected enrollment');
    expect(seam.bridge!.deleteKey).toHaveBeenCalledWith({ alias: 'mac-2' });
  });

  it('maps cancelled enrollment and sign prompts to PasskeyAbandonedError and invalidates on key_invalidated', async () => {
    seam.bridge!.enrollKey.mockRejectedValueOnce(
      Object.assign(new Error('cancelled'), { code: 'cancelled' }),
    );
    await expect(enrollBiometricStepUp('mac-1')).rejects.toBeInstanceOf(PasskeyAbandonedError);

    seam.statusByBackend.set('mac-1', {
      enrolled: true,
      keyLevel: 'tee',
      enrolledAtMs: 100,
      canEnroll: false,
    });
    await syncBiometricStepUpStatus('mac-1');
    expect(biometricStepUpUsable('mac-1')).toBe(true);

    stopSync = await startBiometricStepUpSync();
    const signer = getBiometricStepUpSigner();
    expect(signer).not.toBeNull();

    seam.bridge!.signChallenge.mockRejectedValueOnce(
      Object.assign(new Error('user cancelled'), { code: 'cancelled' }),
    );
    await expect(signer!('mac-1', 'challenge-1')).rejects.toBeInstanceOf(PasskeyAbandonedError);
    expect(biometricStepUpUsable('mac-1')).toBe(true);

    seam.bridge!.signChallenge.mockRejectedValueOnce(
      Object.assign(new Error('invalidated'), { code: 'key_invalidated' }),
    );
    await expect(signer!('mac-1', 'challenge-2')).rejects.toThrow('invalidated');
    expect(biometricStepUpUsable('mac-1')).toBe(false);
    expect(biometricStepUpSnapshot('mac-1').invalidated).toBe(true);
  });

  it('removes keys cleanly and deletes local Keystore alias on detach without throwing', async () => {
    await enrollBiometricStepUp('mac-1');
    expect(biometricStepUpUsable('mac-1')).toBe(true);

    await removeBiometricStepUp('mac-1');
    expect(seam.removedBackends).toEqual(['mac-1']);
    expect(seam.bridge!.deleteKey).toHaveBeenCalledWith({ alias: 'mac-1' });
    expect(biometricStepUpUsable('mac-1')).toBe(false);

    seam.bridge!.deleteKey.mockRejectedValueOnce(new Error('keystore busy'));
    await expect(cleanupBiometricStepUpOnDetach('mac-1')).resolves.toBeUndefined();
  });

  it('syncs on backend connect transitions and clears state when a paired session is removed', async () => {
    const entry = makeBackendEntry('mac-1', 'disconnected');
    seam.backends = [entry];
    seam.statusByBackend.set('mac-1', {
      enrolled: true,
      keyLevel: 'strongbox',
      enrolledAtMs: 500,
      canEnroll: false,
    });

    stopSync = await startBiometricStepUpSync();
    expect(biometricStepUpUsable('mac-1')).toBe(false);

    entry.client.emitStatus('connected');
    await vi.waitFor(() => expect(biometricStepUpUsable('mac-1')).toBe(true));

    // Clearing the paired session drops cached biometric usability immediately.
    notifyPairedSessionChanged('mac-1');
    expect(biometricStepUpUsable('mac-1')).toBe(false);
  });
});
