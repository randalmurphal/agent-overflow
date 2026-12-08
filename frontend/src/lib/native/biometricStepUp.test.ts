import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { DeviceStepUpStatusResult } from '../../../bindings/agent-overflow/internal/app/models';

type MockBridge = {
  isAvailable: ReturnType<typeof vi.fn>;
  hasKey: ReturnType<typeof vi.fn>;
  enrollKey: ReturnType<typeof vi.fn>;
  commitEnrollment: ReturnType<typeof vi.fn>;
  discardEnrollment: ReturnType<typeof vi.fn>;
  signChallenge: ReturnType<typeof vi.fn>;
  deleteKey: ReturnType<typeof vi.fn>;
};

const seam = vi.hoisted(() => ({
  native: true,
  bridge: null as MockBridge | null,
  pinned: null as string | null,
  backends: [] as Array<{
    id: string;
    client: {
      onStatusChange: (cb: (snap: { status: string }) => void) => () => void;
      emitStatus: (status: string) => void;
    };
  }>,
  backendListeners: new Set<() => void>(),
  pairedSessions: new Map<string, string>(),
  statusByBackend: new Map<string, {
    enrolled: boolean;
    keyLevel?: string;
    enrolledAtMs?: number;
    publicKeyThumbprint?: string;
    canEnroll: boolean;
    pendingEnrollmentCeremonyIds?: string[] | null;
    pendingEnrollmentCeremoniesAuthoritative?: boolean;
  }>(),
  statusHook: null as ((backend: string) => Promise<{
    enrolled: boolean;
    keyLevel?: string;
    enrolledAtMs?: number;
    publicKeyThumbprint?: string;
    canEnroll: boolean;
    pendingEnrollmentCeremonyIds?: string[] | null;
    pendingEnrollmentCeremoniesAuthoritative?: boolean;
  }>) | null,
  finishHook: null as ((backend: string, keyLevel: string) => Promise<{
    enrolled: boolean;
    keyLevel: string;
    enrolledAtMs: number;
    publicKeyThumbprint: string;
    canEnroll: boolean;
    pendingEnrollmentCeremonyIds?: string[] | null;
    pendingEnrollmentCeremoniesAuthoritative?: boolean;
  }>) | null,
  pluginHook: null as (() => Promise<MockBridge | null>) | null,
  removeHook: null as ((backend: string) => Promise<boolean>) | null,
  beginEnrollError: null as Error | null,
  finishEnrollError: null as Error | null,
  removedBackends: [] as string[],
}));


vi.mock('./plugins', () => ({
  biometricKeyPlugin: async () => (seam.pluginHook ? seam.pluginHook() : seam.bridge),
}));

vi.mock('../stores/bindings', () => ({
  DeviceStepUpStatus: async () => {
    const backend = seam.pinned ?? 'home';
    const raw = seam.statusHook
      ? await seam.statusHook(backend)
      : seam.statusByBackend.get(backend) ?? {
          enrolled: false,
          canEnroll: false,
        };
    // Exercise the real Wails-generated model converter (which turns omitted
    // or null pendingEnrollmentCeremonyIds into []).
    return DeviceStepUpStatusResult.createFrom(raw);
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
    const backend = seam.pinned ?? 'home';
    if (seam.finishHook) return seam.finishHook(backend, keyLevel);
    if (seam.finishEnrollError) throw seam.finishEnrollError;
    const next = {
      enrolled: true,
      keyLevel,
      enrolledAtMs: 1_700_000_000_000,
      publicKeyThumbprint: 'thumb-new',
      canEnroll: false,
    };
    seam.statusByBackend.set(backend, next);
    return next;
  },
  RemoveDeviceStepUpKey: async () => {
    const backend = seam.pinned ?? 'home';
    if (seam.removeHook) return seam.removeHook(backend);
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

vi.mock('../transport/deviceSession', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../transport/deviceSession')>();
  return {
    ...actual,
    hasPairedSession: (backend: string) => seam.pairedSessions.has(backend),
    pairedSessionId: (backend: string) => seam.pairedSessions.get(backend) ?? '',
  };
});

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
  forgetBiometricStepUpState,
  getBiometricStepUpSigner,
} from '../transport/biometricStepUpState';
import { notifyPairedSessionChanged } from '../transport/pairedSessionEvents';
import { PasskeyAbandonedError } from '../transport/passkey';
import { TransportError } from '../transport/wsClient';

function makeBridge() {
  return {
    isAvailable: vi.fn(async () => ({
      available: true,
      strongBoxSupported: true,
      reason: 'ok',
    })),
    hasKey: vi.fn(async () => ({
      exists: true,
      publicKeyThumbprint: 'thumb-1',
    })),
    enrollKey: vi.fn(async () => ({
      candidateId: '0123456789abcdef0123456789abcdef',
      publicKeyJwk: '{"crv":"P-256","kty":"EC","x":"x","y":"y"}',
      publicKeyThumbprint: 'thumb-new',
      signature: 'sig-enroll',
      keyLevel: 'strongbox' as const,
    })),
    commitEnrollment: vi.fn(async () => ({ committed: true })),
    discardEnrollment: vi.fn(async () => ({ discarded: true })),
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
  seam.statusHook = null;
  seam.finishHook = null;
  seam.pluginHook = null;
  seam.removeHook = null;
  seam.beginEnrollError = null;
  seam.finishEnrollError = null;
  seam.removedBackends = [];
  __resetBiometricStepUpStateForTest();
});

afterEach(() => {
  stopSync?.();
  stopSync = null;
  vi.useRealTimers();
  __resetBiometricStepUpStateForTest();
});

describe('biometricStepUp native lifecycle', () => {
  it('syncs usable state only when hardware, backend enrollment, and local key thumbprint all match', async () => {
    seam.pairedSessions.set('mac-1', 'sess-1');
    seam.statusByBackend.set('mac-1', {
      enrolled: true,
      keyLevel: 'strongbox',
      enrolledAtMs: 1234,
      publicKeyThumbprint: 'thumb-1',
      canEnroll: false,
    });

    const snap = await syncBiometricStepUpStatus('mac-1');
    expect(snap.hardwareAvailable).toBe(true);
    expect(snap.enrolledOnBackend).toBe(true);
    expect(snap.localKeyPresent).toBe(true);
    expect(snap.keyLevel).toBe('strongbox');
    expect(snap.invalidated).toBe(false);
    expect(biometricStepUpUsable('mac-1')).toBe(true);

    // Different local key thumbprint marks invalidated and unusable.
    seam.bridge!.hasKey.mockResolvedValueOnce({
      exists: true,
      publicKeyThumbprint: 'thumb-different',
    });
    const mismatched = await syncBiometricStepUpStatus('mac-1');
    expect(mismatched.invalidated).toBe(true);
    expect(mismatched.localKeyPresent).toBe(false);
    expect(biometricStepUpUsable('mac-1')).toBe(false);

    // Failed status read clears synced so unverified alias existence never reads as usable.
    seam.statusHook = async () => {
      throw new Error('offline');
    };
    const failed = await syncBiometricStepUpStatus('mac-1');
    expect(failed.synced).toBe(false);
    expect(failed.canEnroll).toBe(false);
    expect(biometricStepUpUsable('mac-1')).toBe(false);
  });

  it('drops slow status replies that race a detach or paired-session replacement', async () => {
    seam.pairedSessions.set('mac-1', 'sess-1');
    let resolveStatus!: (val: {
      enrolled: boolean;
      keyLevel: string;
      publicKeyThumbprint: string;
      canEnroll: boolean;
    }) => void;
    seam.statusHook = () =>
      new Promise((resolve) => {
        resolveStatus = resolve;
      });

    const inFlight = syncBiometricStepUpStatus('mac-1');
    await vi.waitFor(() => expect(resolveStatus).toBeDefined());

    forgetBiometricStepUpState('mac-1');
    seam.pairedSessions.set('mac-1', 'sess-2');

    resolveStatus({
      enrolled: true,
      keyLevel: 'strongbox',
      publicKeyThumbprint: 'thumb-1',
      canEnroll: true,
    });
    await inFlight;

    expect(biometricStepUpUsable('mac-1')).toBe(false);
    expect(biometricStepUpSnapshot('mac-1').enrolledOnBackend).toBe(false);
    expect(biometricStepUpSnapshot('mac-1').canEnroll).toBe(false);
  });

  it('keeps staged candidate across transport drops until a delayed Finish commits, and discards only on definitive refusal', async () => {
    seam.pairedSessions.set('mac-1', 'sess-1');

    // 1. Happy path commits candidateId.
    const snap = await enrollBiometricStepUp('mac-1');
    expect(snap.enrolledOnBackend).toBe(true);
    expect(biometricStepUpUsable('mac-1')).toBe(true);
    expect(seam.bridge!.commitEnrollment).toHaveBeenCalledWith({
      alias: 'mac-1',
      candidateId: '0123456789abcdef0123456789abcdef',
    });
    expect(seam.bridge!.discardEnrollment).not.toHaveBeenCalled();

    // 2. Transport disconnect where status still returns the OLD key AND the
    // server authoritatively reports cer-enroll-1 is still open: MUST NOT discard!
    seam.pairedSessions.set('mac-2', 'sess-2');
    seam.finishEnrollError = new Error('socket closed mid-reply');
    seam.statusByBackend.set('mac-2', {
      enrolled: true,
      keyLevel: 'tee',
      enrolledAtMs: Date.now() + 60_000,
      publicKeyThumbprint: 'thumb-old-active',
      canEnroll: false,
      pendingEnrollmentCeremonyIds: ['cer-enroll-1'],
      pendingEnrollmentCeremoniesAuthoritative: true,
    });
    await expect(enrollBiometricStepUp('mac-2')).rejects.toThrow('socket closed mid-reply');
    expect(seam.bridge!.discardEnrollment).not.toHaveBeenCalled();

    // 2a. Wire responses where pendingEnrollmentCeremonyIds is omitted (older
    // backend) or null (non-phone session) get converted to [] by Wails
    // DeviceStepUpStatusResult.createFrom, but pendingEnrollmentCeremoniesAuthoritative
    // is false: MUST NOT discard!
    for (const nonAuthoritative of [
      { enrolled: false, canEnroll: false },
      { enrolled: false, canEnroll: false, pendingEnrollmentCeremonyIds: null },
    ]) {
      seam.statusByBackend.set('mac-2', nonAuthoritative);
      seam.bridge!.hasKey.mockResolvedValueOnce({
        exists: true,
        publicKeyThumbprint: 'thumb-old-active',
        pendingCandidates: [
          {
            candidateId: '0123456789abcdef0123456789abcdef',
            publicKeyThumbprint: 'thumb-new',
            createdAtMs: 1,
            ceremonyId: 'cer-enroll-1',
          },
        ],
      });
      await syncBiometricStepUpStatus('mac-2');
      expect(seam.bridge!.discardEnrollment).not.toHaveBeenCalled();
    }

    // 2b. Reconnect beats delayed Finish while connected: first connect sync
    // sees cer-enroll-1 open, retains candidate, and AUTOMATICALLY schedules a
    // follow-up sync that promotes the key once delayed Finish lands!
    vi.useFakeTimers();
    const entry = makeBackendEntry('mac-2', 'disconnected');
    seam.backends = [entry];
    stopSync = await startBiometricStepUpSync();
    seam.statusByBackend.set('mac-2', {
      enrolled: true,
      keyLevel: 'tee',
      enrolledAtMs: Date.now(),
      publicKeyThumbprint: 'thumb-old-active',
      canEnroll: false,
      pendingEnrollmentCeremonyIds: ['cer-enroll-1'],
      pendingEnrollmentCeremoniesAuthoritative: true,
    });
    seam.bridge!.hasKey.mockResolvedValue({
      exists: true,
      publicKeyThumbprint: 'thumb-old-active',
      pendingCandidates: [
        {
          candidateId: '0123456789abcdef0123456789abcdef',
          publicKeyThumbprint: 'thumb-new',
          createdAtMs: 1,
          ceremonyId: 'cer-enroll-1',
        },
      ],
    });
    entry.client.emitStatus('connected');
    await vi.waitFor(() =>
      expect(biometricStepUpSnapshot('mac-2').publicKeyThumbprint).toBe('thumb-old-active'),
    );
    expect(seam.bridge!.discardEnrollment).not.toHaveBeenCalled();

    // Delayed Finish now commits on the server while the backend stays connected;
    // advancing timers fires the automatic follow-up sync without any manual call!
    seam.statusByBackend.set('mac-2', {
      enrolled: true,
      keyLevel: 'strongbox',
      enrolledAtMs: Date.now(),
      publicKeyThumbprint: 'thumb-new',
      canEnroll: false,
      pendingEnrollmentCeremonyIds: [],
      pendingEnrollmentCeremoniesAuthoritative: true,
    });
    await vi.advanceTimersByTimeAsync(3_100);
    await vi.waitFor(() => expect(biometricStepUpUsable('mac-2')).toBe(true));
    expect(seam.bridge!.commitEnrollment).toHaveBeenCalledWith({
      alias: 'mac-2',
      candidateId: '0123456789abcdef0123456789abcdef',
    });
    stopSync();
    stopSync = null;
    vi.useRealTimers();

    // 2c. Abandoned attempt whose ceremony is authoritatively absent from
    // pendingEnrollmentCeremonyIds (server TTL expired, removed, or restarted)
    // is discarded on sync so Keystore candidates never accumulate indefinitely.
    seam.bridge!.hasKey.mockResolvedValueOnce({
      exists: true,
      publicKeyThumbprint: 'thumb-new',
      pendingCandidates: [
        {
          candidateId: 'fedcba9876543210fedcba9876543210',
          publicKeyThumbprint: 'thumb-abandoned',
          createdAtMs: Date.now(),
          ceremonyId: 'cer-expired-or-removed',
        },
      ],
    });
    await syncBiometricStepUpStatus('mac-2');
    expect(seam.bridge!.discardEnrollment).toHaveBeenCalledWith({
      alias: 'mac-2',
      candidateId: 'fedcba9876543210fedcba9876543210',
    });

    // 3. Definitive server RPC refusal discards ONLY the candidate without deleting active.
    seam.bridge!.discardEnrollment.mockClear();
    seam.pairedSessions.set('mac-3', 'sess-3');
    seam.finishEnrollError = new TransportError('auth_failed', 'enrollment refused');
    seam.statusByBackend.set('mac-3', {
      enrolled: true,
      keyLevel: 'tee',
      publicKeyThumbprint: 'thumb-old-active',
      canEnroll: false,
      pendingEnrollmentCeremonyIds: [],
      pendingEnrollmentCeremoniesAuthoritative: true,
    });
    await expect(enrollBiometricStepUp('mac-3')).rejects.toBeInstanceOf(TransportError);
    expect(seam.bridge!.discardEnrollment).toHaveBeenCalledWith({
      alias: 'mac-3',
      candidateId: '0123456789abcdef0123456789abcdef',
    });
    expect(seam.bridge!.deleteKey).not.toHaveBeenCalled();
  });

  it('never discards a pending candidate during an in-flight enrollment and drops late mutation state after detach/session change', async () => {
    seam.pairedSessions.set('mac-1', 'sess-1');
    let resolveFinish!: (val: {
      enrolled: boolean;
      keyLevel: string;
      enrolledAtMs: number;
      publicKeyThumbprint: string;
      canEnroll: boolean;
    }) => void;
    seam.finishHook = () =>
      new Promise((resolve) => {
        resolveFinish = resolve;
      });
    seam.statusByBackend.set('mac-1', {
      enrolled: true,
      keyLevel: 'tee',
      enrolledAtMs: 500,
      publicKeyThumbprint: 'thumb-old',
      canEnroll: false,
    });

    const enrolling = enrollBiometricStepUp('mac-1');
    await vi.waitFor(() => expect(resolveFinish).toBeDefined());

    // Concurrent sync while Finish is in flight sees pending candidate + old server thumb;
    // must NOT discard it.
    seam.bridge!.hasKey.mockResolvedValueOnce({
      exists: true,
      publicKeyThumbprint: 'thumb-old',
      pendingCandidates: [
        {
          candidateId: '0123456789abcdef0123456789abcdef',
          publicKeyThumbprint: 'thumb-new',
          createdAtMs: 1, // even if old timestamp, in-flight lock protects it
        },
      ],
    });
    await syncBiometricStepUpStatus('mac-1');
    expect(seam.bridge!.discardEnrollment).not.toHaveBeenCalled();

    // Detach / replace session before Finish settles: late enrollment must
    // REJECT (never falsely resolve), and must NOT commit or paint state.
    forgetBiometricStepUpState('mac-1');
    seam.pairedSessions.set('mac-1', 'sess-2');
    resolveFinish({
      enrolled: true,
      keyLevel: 'strongbox',
      enrolledAtMs: Date.now(),
      publicKeyThumbprint: 'thumb-new',
      canEnroll: false,
    });
    await expect(enrolling).rejects.toThrow('Computer session changed during biometric enrollment.');
    expect(seam.bridge!.commitEnrollment).not.toHaveBeenCalled();
    expect(biometricStepUpUsable('mac-1')).toBe(false);

    // Late removeBiometricStepUp after session replacement during RPC must not delete new key.
    seam.pairedSessions.set('mac-4', 'sess-a');
    let resolveRemove!: (val: boolean) => void;
    seam.removeHook = () =>
      new Promise((resolve) => {
        resolveRemove = resolve;
      });
    const removing = removeBiometricStepUp('mac-4');
    await vi.waitFor(() => expect(resolveRemove).toBeDefined());
    forgetBiometricStepUpState('mac-4');
    seam.pairedSessions.set('mac-4', 'sess-b');
    resolveRemove(true);
    await removing;
    expect(seam.bridge!.deleteKey).not.toHaveBeenCalled();

    // Session replacement while awaiting biometricKeyPlugin() must ALSO abort
    // before plugin.deleteKey is invoked.
    seam.removeHook = null;
    seam.pairedSessions.set('mac-5', 'sess-c');
    let resolvePlugin!: (val: MockBridge | null) => void;
    seam.pluginHook = () =>
      new Promise((resolve) => {
        resolvePlugin = resolve;
      });
    const removingMidPlugin = removeBiometricStepUp('mac-5');
    await vi.waitFor(() => expect(resolvePlugin).toBeDefined());
    forgetBiometricStepUpState('mac-5');
    seam.pairedSessions.set('mac-5', 'sess-d');
    resolvePlugin(seam.bridge);
    await removingMidPlugin;
    expect(seam.bridge!.deleteKey).not.toHaveBeenCalled();
  });

  it('maps cancelled enrollment and sign prompts to PasskeyAbandonedError and invalidates on key_invalidated', async () => {
    seam.pairedSessions.set('mac-1', 'sess-1');
    seam.bridge!.enrollKey.mockRejectedValueOnce(
      Object.assign(new Error('cancelled'), { code: 'cancelled' }),
    );
    await expect(enrollBiometricStepUp('mac-1')).rejects.toBeInstanceOf(PasskeyAbandonedError);

    seam.statusByBackend.set('mac-1', {
      enrolled: true,
      keyLevel: 'tee',
      enrolledAtMs: 100,
      publicKeyThumbprint: 'thumb-1',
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

  it('surfaces native deleteKey failure on explicit remove while keeping detach cleanup non-throwing', async () => {
    seam.pairedSessions.set('mac-1', 'sess-1');
    await enrollBiometricStepUp('mac-1');
    expect(biometricStepUpUsable('mac-1')).toBe(true);

    seam.bridge!.deleteKey.mockRejectedValueOnce(new Error('keystore delete failed'));
    await expect(removeBiometricStepUp('mac-1')).rejects.toThrow('keystore delete failed');
    expect(seam.bridge!.deleteKey).toHaveBeenCalledWith({
      alias: 'mac-1',
      expectedThumbprint: 'thumb-new',
    });
    expect(seam.removedBackends).toEqual(['mac-1']);
    expect(biometricStepUpSnapshot('mac-1').enrolledOnBackend).toBe(false);

    seam.bridge!.deleteKey.mockRejectedValueOnce(new Error('keystore busy'));
    await expect(cleanupBiometricStepUpOnDetach('mac-1')).resolves.toBeUndefined();
  });

  it('syncs on backend connect transitions and clears state when a paired session is removed', async () => {
    const entry = makeBackendEntry('mac-1', 'disconnected');
    seam.backends = [entry];
    seam.pairedSessions.set('mac-1', 'sess-1');
    seam.statusByBackend.set('mac-1', {
      enrolled: true,
      keyLevel: 'strongbox',
      enrolledAtMs: 500,
      publicKeyThumbprint: 'thumb-1',
      canEnroll: false,
    });

    stopSync = await startBiometricStepUpSync();
    expect(biometricStepUpUsable('mac-1')).toBe(false);

    entry.client.emitStatus('connected');
    await vi.waitFor(() => expect(biometricStepUpUsable('mac-1')).toBe(true));

    seam.pairedSessions.delete('mac-1');
    notifyPairedSessionChanged('mac-1');
    expect(biometricStepUpUsable('mac-1')).toBe(false);
  });

  it('promotes a committed first attempt after a concurrent retry prompt is cancelled', async () => {
    vi.useFakeTimers();
    seam.pairedSessions.set('mac-retry', 'sess-retry');

    // Attempt 1 loses Finish reply while server still holds cer-enroll-1 open.
    seam.finishEnrollError = new Error('network drop');
    seam.statusByBackend.set('mac-retry', {
      enrolled: false,
      canEnroll: true,
      pendingEnrollmentCeremonyIds: ['cer-enroll-1'],
      pendingEnrollmentCeremoniesAuthoritative: true,
    });
    await expect(enrollBiometricStepUp('mac-retry')).rejects.toThrow('network drop');

    // User retries Enable (Attempt 2 prompt stays open while delayed Finish #1 commits).
    let rejectRetryPrompt!: (err: Error) => void;
    seam.bridge!.enrollKey.mockImplementationOnce(
      () =>
        new Promise((_, reject) => {
          rejectRetryPrompt = reject;
        }),
    );
    seam.bridge!.hasKey.mockResolvedValue({
      exists: false,
      pendingCandidates: [
        {
          candidateId: '0123456789abcdef0123456789abcdef',
          publicKeyThumbprint: 'thumb-new',
          createdAtMs: 1,
          ceremonyId: 'cer-enroll-1',
        },
      ],
    });
    const retryPromise = enrollBiometricStepUp('mac-retry');
    await vi.waitFor(() => expect(rejectRetryPrompt).toBeDefined());

    // Delayed Finish #1 commits on the server while Attempt 2 prompt is still open.
    seam.statusByBackend.set('mac-retry', {
      enrolled: true,
      keyLevel: 'strongbox',
      enrolledAtMs: Date.now(),
      publicKeyThumbprint: 'thumb-new',
      canEnroll: false,
      pendingEnrollmentCeremonyIds: [],
      pendingEnrollmentCeremoniesAuthoritative: true,
    });

    // Attempt 1's follow-up timer fires during Attempt 2: skips promotion while
    // in flight, but records deferred reconciliation.
    await vi.advanceTimersByTimeAsync(3_100);
    expect(seam.bridge!.commitEnrollment).not.toHaveBeenCalled();

    // User cancels Attempt 2: deferred reconciliation immediately runs and promotes Attempt 1!
    rejectRetryPrompt(Object.assign(new Error('cancelled'), { code: 'cancelled' }));
    await expect(retryPromise).rejects.toBeInstanceOf(PasskeyAbandonedError);
    await vi.waitFor(() =>
      expect(seam.bridge!.commitEnrollment).toHaveBeenCalledWith({
        alias: 'mac-retry',
        candidateId: '0123456789abcdef0123456789abcdef',
      }),
    );
    expect(biometricStepUpUsable('mac-retry')).toBe(true);
  });

  it('does not fire deferred reconciliation when a session change races the enrollment error catch', async () => {
    seam.pairedSessions.set('mac-detach', 'sess-orig');
    seam.finishEnrollError = new TransportError('method_error', 'enrollment lost');

    let statusCalls = 0;
    seam.statusHook = async (backend) => {
      statusCalls++;
      // The reconciliation DeviceStepUpStatus call: change the session
      // before throwing so isSameLifecycle() returns false in the catch.
      seam.pairedSessions.set(backend, 'sess-replaced');
      throw new Error('connection lost during reconciliation');
    };

    await expect(enrollBiometricStepUp('mac-detach')).rejects.toThrow('enrollment lost');
    // Wait for any fire-and-forget sync that leaveInFlightEnrollment
    // would have started. Without the isSameLifecycle guard,
    // syncBiometricStepUpStatus fires and calls DeviceStepUpStatus again.
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(statusCalls).toBe(1);
  });

  it('does not defer reconciliation from inner discard failure after session change', async () => {
    seam.pairedSessions.set('mac-inner', 'sess-inner');
    // method_error is a definitive refusal that enters the discard path.
    seam.finishEnrollError = new TransportError('method_error', 'enrollment refused');
    seam.statusByBackend.set('mac-inner', {
      enrolled: false,
      canEnroll: false,
      pendingEnrollmentCeremonyIds: [],
      pendingEnrollmentCeremoniesAuthoritative: true,
    });
    // discardEnrollment changes the session before rejecting so
    // isSameLifecycle() returns false in the inner discard catch.
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    seam.bridge!.discardEnrollment.mockImplementation(async () => {
      seam.pairedSessions.set('mac-inner', 'sess-replaced-inner');
      throw new Error('keystore gone');
    });

    let statusCalls = 0;
    seam.statusHook = async (backend) => {
      statusCalls++;
      return seam.statusByBackend.get(backend) ?? { enrolled: false, canEnroll: false };
    };

    await expect(enrollBiometricStepUp('mac-inner')).rejects.toThrow('enrollment refused');
    await new Promise((resolve) => setTimeout(resolve, 0));
    // The reconciliation DeviceStepUpStatus is 1 call. Without the
    // isSameLifecycle guard on the inner discard catch,
    // leaveInFlightEnrollment fires a second syncBiometricStepUpStatus.
    expect(statusCalls).toBe(1);
    warn.mockRestore();
  });

  it('stale status failure does not clear a newer pairing pending recheck', async () => {
    vi.useFakeTimers();
    seam.pairedSessions.set('mac-stale', 'sess-old');
    let statusResolvers: Array<{
      resolve: (val: { enrolled: boolean; canEnroll: boolean; pendingEnrollmentCeremonyIds?: string[]; pendingEnrollmentCeremoniesAuthoritative?: boolean }) => void;
      reject: (err: unknown) => void;
    }> = [];
    seam.statusHook = () =>
      new Promise((resolve, reject) => {
        statusResolvers.push({ resolve, reject });
      });
    seam.bridge!.hasKey.mockResolvedValue({
      exists: false,
      pendingCandidates: [{
        candidateId: 'aaaa',
        publicKeyThumbprint: 'thumb-a',
        createdAtMs: 1,
        ceremonyId: 'cer-open',
      }],
    });

    // Start a sync under session A.
    const staleSync = syncBiometricStepUpStatus('mac-stale');
    await vi.waitFor(() => expect(statusResolvers.length).toBe(1));

    // Session changes to B; a new sync starts and schedules a recheck.
    seam.pairedSessions.set('mac-stale', 'sess-new');
    const freshSync = syncBiometricStepUpStatus('mac-stale');
    await vi.waitFor(() => expect(statusResolvers.length).toBe(2));

    // Fresh sync succeeds with an open ceremony → schedules recheck.
    statusResolvers[1].resolve({
      enrolled: false,
      canEnroll: true,
      pendingEnrollmentCeremonyIds: ['cer-open'],
      pendingEnrollmentCeremoniesAuthoritative: true,
    });
    await freshSync;

    // Now the stale sync from session A fails. Without the fix,
    // clearPendingRecheck runs before isStale and clears the recheck
    // from session B.
    let recheckStatusCalls = 0;
    seam.statusHook = async () => {
      recheckStatusCalls++;
      return { enrolled: false, canEnroll: false };
    };
    statusResolvers[0].reject(new Error('old connection dropped'));
    await staleSync;

    // Advance timers to fire the recheck. With the fix, the recheck
    // timer survives the stale failure and fires a new status sync.
    await vi.advanceTimersByTimeAsync(3_100);
    expect(recheckStatusCalls).toBeGreaterThan(0);
  });

  it('stale isAvailable failure does not clear a newer pairing pending recheck', async () => {
    vi.useFakeTimers();
    seam.pairedSessions.set('mac-avail', 'sess-old');
    // isAvailable blocks for the first sync, returns normally for the second.
    let rejectAvail!: (err: unknown) => void;
    const availCalls: number[] = [];
    seam.bridge!.isAvailable.mockImplementation(() => {
      const n = availCalls.push(availCalls.length);
      if (n === 1) return new Promise((_resolve, reject) => { rejectAvail = reject; });
      return Promise.resolve({ available: true, strongBoxSupported: true, reason: 'ok' });
    });
    seam.bridge!.hasKey.mockResolvedValue({
      exists: false,
      pendingCandidates: [{
        candidateId: 'bbbb',
        publicKeyThumbprint: 'thumb-b',
        createdAtMs: 1,
        ceremonyId: 'cer-avail',
      }],
    });
    let statusResolvers: Array<{
      resolve: (val: { enrolled: boolean; canEnroll: boolean; pendingEnrollmentCeremonyIds?: string[]; pendingEnrollmentCeremoniesAuthoritative?: boolean }) => void;
      reject: (err: unknown) => void;
    }> = [];
    seam.statusHook = () =>
      new Promise((resolve, reject) => { statusResolvers.push({ resolve, reject }); });

    // Start sync under session A — blocks on isAvailable.
    const staleSync = syncBiometricStepUpStatus('mac-avail');
    // Let the first sync reach its isAvailable call.
    await vi.advanceTimersByTimeAsync(0);
    expect(availCalls.length).toBe(1);

    // Session changes to B; a new sync starts.
    seam.pairedSessions.set('mac-avail', 'sess-new');
    const freshSync = syncBiometricStepUpStatus('mac-avail');
    // Let the second sync advance through isAvailable + hasKey to DeviceStepUpStatus.
    await vi.advanceTimersByTimeAsync(0);
    await vi.waitFor(() => expect(statusResolvers.length).toBe(1));

    // Fresh sync succeeds with an open ceremony → schedules recheck.
    statusResolvers[0].resolve({
      enrolled: false,
      canEnroll: true,
      pendingEnrollmentCeremonyIds: ['cer-avail'],
      pendingEnrollmentCeremoniesAuthoritative: true,
    });
    await freshSync;

    // Session A's isAvailable fails. Without the fix,
    // clearPendingRecheck runs before isStale and erases session B's timer.
    let recheckStatusCalls = 0;
    seam.statusHook = async () => {
      recheckStatusCalls++;
      return { enrolled: false, canEnroll: false };
    };
    rejectAvail(new Error('old bridge failure'));
    await staleSync;

    // Advance timers to fire the recheck.
    await vi.advanceTimersByTimeAsync(3_100);
    expect(recheckStatusCalls).toBeGreaterThan(0);
  });

  it('logs and retries transient discardEnrollment failures with a bounded limit', async () => {
    vi.useFakeTimers();
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    try {
      seam.pairedSessions.set('mac-discard', 'sess-discard');
      seam.statusByBackend.set('mac-discard', {
        enrolled: false,
        canEnroll: false,
        pendingEnrollmentCeremonyIds: [],
        pendingEnrollmentCeremoniesAuthoritative: true,
      });
      seam.bridge!.hasKey.mockResolvedValue({
        exists: false,
        pendingCandidates: [
          {
            candidateId: 'fedcba9876543210fedcba9876543210',
            publicKeyThumbprint: 'thumb-abandoned',
            createdAtMs: 1,
            ceremonyId: 'cer-closed',
          },
        ],
      });
      seam.bridge!.discardEnrollment.mockRejectedValue(new Error('keystore busy'));

      await syncBiometricStepUpStatus('mac-discard');
      expect(warn).toHaveBeenCalledWith(
        'biometricStepUp: could not discard staged key',
        expect.any(Error),
      );
      expect(seam.bridge!.discardEnrollment).toHaveBeenCalledTimes(1);

      // Retries up to MAX_DISCARD_RETRIES (2) times and then stops (no infinite polling).
      await vi.advanceTimersByTimeAsync(3_100);
      await vi.waitFor(() => expect(seam.bridge!.discardEnrollment).toHaveBeenCalledTimes(2));
      await vi.advanceTimersByTimeAsync(3_100);
      await vi.waitFor(() => expect(seam.bridge!.discardEnrollment).toHaveBeenCalledTimes(3));
      await vi.advanceTimersByTimeAsync(15_000);
      expect(seam.bridge!.discardEnrollment).toHaveBeenCalledTimes(3);

      // Exhausting one closed candidate's discard budget must NOT stop
      // follow-up reconciliation for another candidate whose ceremony is still open.
      seam.bridge!.discardEnrollment.mockClear();
      seam.pairedSessions.set('mac-mixed', 'sess-mixed');
      seam.statusByBackend.set('mac-mixed', {
        enrolled: false,
        canEnroll: true,
        pendingEnrollmentCeremonyIds: ['cer-still-open'],
        pendingEnrollmentCeremoniesAuthoritative: true,
      });
      seam.bridge!.hasKey.mockResolvedValue({
        exists: false,
        pendingCandidates: [
          {
            candidateId: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
            publicKeyThumbprint: 'thumb-closed',
            createdAtMs: 1,
            ceremonyId: 'cer-closed-2',
          },
          {
            candidateId: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
            publicKeyThumbprint: 'thumb-open',
            createdAtMs: 2,
            ceremonyId: 'cer-still-open',
          },
        ],
      });
      await syncBiometricStepUpStatus('mac-mixed');
      await vi.advanceTimersByTimeAsync(3_100);
      await vi.advanceTimersByTimeAsync(3_100);
      // Closed candidate exhausted 3 attempts and stops retrying.
      expect(seam.bridge!.discardEnrollment).toHaveBeenCalledTimes(3);

      // Open candidate's delayed Finish now commits; its follow-up timer is
      // still active, suppresses further exhausted discards, and promotes it!
      seam.statusByBackend.set('mac-mixed', {
        enrolled: true,
        keyLevel: 'strongbox',
        enrolledAtMs: Date.now(),
        publicKeyThumbprint: 'thumb-open',
        canEnroll: false,
        pendingEnrollmentCeremonyIds: [],
        pendingEnrollmentCeremoniesAuthoritative: true,
      });
      await vi.advanceTimersByTimeAsync(3_100);
      await vi.waitFor(() =>
        expect(seam.bridge!.commitEnrollment).toHaveBeenCalledWith({
          alias: 'mac-mixed',
          candidateId: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
        }),
      );
      expect(seam.bridge!.discardEnrollment).toHaveBeenCalledTimes(3);
      expect(biometricStepUpUsable('mac-mixed')).toBe(true);
    } finally {
      warn.mockRestore();
    }
  });
});

let capacitorDescriptor: PropertyDescriptor | undefined;
beforeEach(() => {
  capacitorDescriptor = Object.getOwnPropertyDescriptor(window, 'Capacitor');
  (window as Window & { Capacitor?: { isNativePlatform: () => boolean; getPlatform: () => string } }).Capacitor = {
    isNativePlatform: () => seam.native,
    getPlatform: () => (seam.native ? 'android' : 'web'),
  };
});
afterEach(() => {
  if (capacitorDescriptor) Object.defineProperty(window, 'Capacitor', capacitorDescriptor);
  else delete (window as Window & { Capacitor?: unknown }).Capacitor;
});
