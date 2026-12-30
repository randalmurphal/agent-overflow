import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { describe, expect, it, vi, beforeEach } from 'vitest';
import {
  getSettings,
  loadSettings,
  mirrorFrontendPreferences,
  resyncSettings,
  typographySignature,
  updateSetting,
  updateSettingsPatch,
} from './settings.svelte';
import { getPinnedBackend } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { setCarriedSessionScopes } from '../transport/scopes';
import { TransportError, type TransportHello } from '../transport/wsClient';
import { resetStagedBackends, stageBackend } from '../../test/helpers/backends';
import { readStorageValue, writeStorageValue } from '../utils/webStorage';
import { setFrontendDiagnosticObserverForTest } from '../utils/frontendErrorCapture';
import { __setFrontendPreferencesForTest, loadClientPreferences } from './frontendPreferences.svelte';
import type { Settings } from '../types/settings';
import { setBindingMock, getBindingMock } from '../../test/mocks/bindings-app';
import { makeSettings } from '../../test/helpers/settings';
import { resetRegistry } from '../../test/resetRegistry';

const FULL_SETTINGS: Settings = makeSettings({
  timestampFormat: 'locale',
  diffWordWrap: true,
  claudeBinaryPath: '/usr/local/bin/claude',
  codexBinaryPath: '/usr/local/bin/codex',
  codexEnabled: false,
});

describe('settings store', () => {
  beforeEach(async () => {
    setBindingMock('GetSettings', async () => FULL_SETTINGS);
    setBindingMock('UpdateSettings', async () => FULL_SETTINGS);
    await loadSettings();
  });

  describe('loadSettings()', () => {
    it('an own-undefined wire key does not stomp its default (generated model class shape)', async () => {
      // The wails-generated Settings class declares every field, so a
      // wire-omitted optional key arrives as an OWN property holding
      // undefined — which a bare spread would copy over the default.
      // Field bug 2026-08-22: the untouched compaction slot ("" =
      // built-in default) reached the sprite resolver as undefined and
      // the compaction sprite fell through to the random pool pick.
      setBindingMock('GetSettings', async () => ({
        timestampFormat: 'locale',
        spinnerCompactionAnimation: undefined,
        spinnerVerbsEnabled: undefined,
        network: { bindAll: undefined },
      }));
      await loadSettings();
      expect(getSettings().spinnerCompactionAnimation).toBe('');
      expect(getSettings().spinnerVerbsEnabled).toBe(true);
      expect(getSettings().network.bindAll).toBe(false);
    });

    it('loads the projection a caller without access:admin receives', async () => {
      // Go's zero network block keeps only its non-omitempty field, and the
      // OTLP endpoint arrives empty (app_settings.go settingsForCaller).
      setBindingMock('GetSettings', async () => ({
        ...FULL_SETTINGS,
        network: { bindAll: false },
        observabilityOtlpEndpoint: '',
      } as Partial<Settings>));
      await loadSettings();
      expect(getSettings().network).toEqual(makeSettings().network);
      expect(getSettings().observabilityOtlpEndpoint).toBe('');
      expect(getSettings().codexEnabled).toBe(false);
    });

    it('merges the first GetSettings result over defaults for migration', async () => {
      localStorage.clear();
      __setFrontendPreferencesForTest({});
      setBindingMock('GetSettings', async () => ({
        timestampFormat: '24-hour',
        diffWordWrap: true,
      } as Partial<Settings>));
      await loadSettings();
      expect(getSettings().timestampFormat).toBe('24-hour');
      expect(getSettings().diffWordWrap).toBe(true);
      // Unspecified fields fall back to defaults.
      expect(getSettings().sansFont).toBe('geist');
      expect(getSettings().claudeEnabled).toBe(true);
    });

    it('drops retired activityRunDefault from pre-upgrade storage and seeds activityRunLiveDefault as expanded', async () => {
      localStorage.setItem(
        'agent-overflow:frontend:preferences',
        JSON.stringify({ activityRunDefault: 'collapsed', fontSize: 15 }),
      );
      window.dispatchEvent(
        new StorageEvent('storage', { key: 'agent-overflow:frontend:preferences', storageArea: localStorage }),
      );
      setBindingMock('GetSettings', async () => ({
        ...FULL_SETTINGS,
        activityRunDefault: 'collapsed',
      } as Partial<Settings>));
      await loadSettings();
      expect(getSettings().activityRunLiveDefault).toBe('expanded');
      expect(getSettings().fontSize).toBe(15);
      const stored = JSON.parse(localStorage.getItem('agent-overflow:frontend:preferences') ?? '{}');
      expect(stored).not.toHaveProperty('activityRunDefault');
      expect(stored.activityRunLiveDefault).toBe('expanded');
    });

    it('does nothing when GetSettings returns null', async () => {
      setBindingMock('GetSettings', async () => null);
      const before = getSettings();
      await loadSettings();
      expect(getSettings()).toBe(before);
    });

    it('toasts on failure but does not throw', async () => {
      setBindingMock('GetSettings', async () => { throw new Error('db down'); });
      const consoleErr = vi.spyOn(console, 'error').mockImplementation(() => {});
      await expect(loadSettings()).resolves.toBe(false);
      consoleErr.mockRestore();
    });
  });

  describe('says how a write ended', () => {
    it('answers saved with the computer settings it stored', async () => {
      const serverReturn: Settings = { ...FULL_SETTINGS, codexEnabled: true, claudeBinaryPath: '/opt/claude' };
      setBindingMock('UpdateSettings', async () => serverReturn);
      const result = await updateSetting('codexEnabled', true);
      expect(result.status).toBe('saved');
      if (result.status !== 'saved') return;
      expect(result.saved.codexEnabled).toBe(true);
      expect(result.saved.claudeBinaryPath).toBe('/opt/claude');
    });

    it('answers refused with the computer settings the write left unchanged', async () => {
      const failure = new Error('refused');
      setBindingMock('UpdateSettings', async () => { throw failure; });
      const consoleErr = vi.spyOn(console, 'error').mockImplementation(() => {});
      const result = await updateSetting('codexEnabled', true);
      consoleErr.mockRestore();
      expect(result.status).toBe('refused');
      if (result.status !== 'refused') return;
      expect(result.error).toBe(failure);
      expect(result.saved.codexEnabled).toBe(false);
      expect(getSettings().codexEnabled).toBe(false);
    });

    it('answers dropped when the store resets before the computer answers', async () => {
      let answer: ((value: Settings) => void) | undefined;
      setBindingMock('UpdateSettings', () => new Promise<Settings>((resolve) => { answer = resolve; }));
      const pending = updateSetting('codexEnabled', true);
      await vi.waitFor(() => expect(answer).toBeDefined());

      expect(await resetRegistry.reset()).toEqual([]); // as between two tests
      setBindingMock('GetSettings', async () => FULL_SETTINGS);
      await loadSettings();
      answer!({ ...FULL_SETTINGS, codexEnabled: true });

      expect((await pending).status).toBe('dropped');
      expect(getSettings().codexEnabled).toBe(false);
    });

    it('answers local for a frontend preference, which the computer does not store', async () => {
      const result = await updateSetting('timestampFormat', '24-hour');
      expect(result.status).toBe('local');
    });
  });

  describe('updateSetting() optimistic update', () => {
    it('applies the change immediately and persists', async () => {
      const synced: unknown[] = [];
      setBindingMock('SyncDeviceSettings', async (values: unknown) => {
        synced.push(values);
        return { skipped: [] };
      });

      const promise = updateSetting('notifyQuietWhen', 'never');
      // Optimistic: visible before RPC resolves.
      expect(getSettings().notifyQuietWhen).toBe('never');
      await promise;
      await vi.waitFor(() => expect(synced).toEqual([{ notifyQuietWhen: 'never' }]));
      expect(getSettings().notifyQuietWhen).toBe('never');
    });

    it('keeps frontend preferences when an offline host cannot mirror them', async () => {
      setBindingMock('SyncDeviceSettings', async () => { throw new Error('rpc fail'); });
      const consoleErr = vi.spyOn(console, 'error').mockImplementation(() => {});

      const original = getSettings().timestampFormat;
      const newValue: Settings['timestampFormat'] = original === '24-hour' ? 'locale' : '24-hour';

      await updateSetting('timestampFormat', newValue);

      // This frontend is authoritative, including over the computer's answer.
      expect(getSettings().timestampFormat).toBe(newValue);
      await resyncSettings();
      expect(getBindingMock('GetSettings')).toHaveBeenCalledTimes(2);
      expect(getSettings().timestampFormat).toBe(newValue);
      consoleErr.mockRestore();
    });

    it('leaves keys it never patched untouched when it rolls back', async () => {
      // Seed a baseline.
      setBindingMock('GetSettings', async () => ({
        ...FULL_SETTINGS,
        timestampFormat: 'locale',
        diffWordWrap: false,
      }));
      await loadSettings();
      const before = getSettings();

      setBindingMock('UpdateSettings', async () => { throw new Error('fail'); });
      const consoleErr = vi.spyOn(console, 'error').mockImplementation(() => {});

      await updateSetting('codexEnabled', true);

      expect(getSettings().timestampFormat).toBe(before.timestampFormat);
      expect(getSettings().codexEnabled).toBe(before.codexEnabled);
      expect(getSettings().claudeEnabled).toBe(before.claudeEnabled);
      consoleErr.mockRestore();
    });

    it('restores an absent optional key rather than keeping the failed value', async () => {
      setBindingMock('GetSettings', async () => {
        const seed: Partial<Settings> = { ...FULL_SETTINGS };
        delete seed.claudePromptOverrides;
        return seed;
      });
      await loadSettings();
      expect(getSettings().claudePromptOverrides).toBeUndefined();

      setBindingMock('UpdateSettings', async () => { throw new Error('fail'); });
      const consoleErr = vi.spyOn(console, 'error').mockImplementation(() => {});

      await updateSetting('claudePromptOverrides', [
        { id: '', enabled: true, models: ['m'] },
      ]);

      expect(getSettings().claudePromptOverrides).toBeUndefined();
      consoleErr.mockRestore();
    });

    it('adopts server echo when it differs from the optimistic value', async () => {
      // Server normalises: user asks for codexEnabled=true, server returns false
      // (e.g., because codex binary missing).
      setBindingMock('UpdateSettings', async () => ({
        ...FULL_SETTINGS,
        codexEnabled: false,
      }));

      await updateSetting('codexEnabled', true);
      expect(getSettings().codexEnabled).toBe(false);
    });
  });

  describe('updateSettingsPatch() ordering', () => {
    it('serialises the RPCs so a slow first answer cannot clobber the second', async () => {
      // The backend merges each patch into the persisted file and answers
      // with the whole thing, so a response is only correct if it was
      // produced after every earlier patch landed. Dispatched concurrently,
      // the first call's slow answer would arrive last and persist a
      // snapshot that predates the second write.
      const base: Settings = { ...FULL_SETTINGS, claudeBinaryPath: '/old/claude', codexEnabled: false };
      setBindingMock('GetSettings', async () => base);
      await loadSettings();

      let server: Record<string, unknown> = { ...base };
      let call = 0;
      let answerFirst!: () => void;
      const firstAnswered = new Promise<void>((resolve) => { answerFirst = resolve; });
      setBindingMock('UpdateSettings', async (patch: unknown) => {
        server = { ...server, ...(patch as Record<string, unknown>) };
        const snapshot = { ...server };
        if (call++ === 0) await firstAnswered;
        return snapshot as Partial<Settings>;
      });

      const first = updateSetting('claudeBinaryPath', '/new/claude');
      const second = updateSetting('codexEnabled', true);
      // Both gestures are visible immediately, before either RPC settles.
      expect(getSettings().claudeBinaryPath).toBe('/new/claude');
      expect(getSettings().codexEnabled).toBe(true);

      // The first answer arrives after a second RPC dispatched beside it
      // would have answered.
      await new Promise((resolve) => setTimeout(resolve));
      answerFirst();
      await Promise.all([first, second]);

      expect(getSettings().claudeBinaryPath).toBe('/new/claude');
      expect(getSettings().codexEnabled).toBe(true);
      expect(call).toBe(2);
    });

    it('does not start the second RPC until the first has answered', async () => {
      const trace: string[] = [];
      let answerOne!: () => void;
      const oneAnswered = new Promise<void>((resolve) => { answerOne = resolve; });
      setBindingMock('UpdateSettings', async (patch: unknown) => {
        const label = (patch as Settings).claudePromptOverrides?.[0].id ?? '?';
        trace.push(`start:${label}`);
        if (label === 'one') await oneAnswered;
        trace.push(`end:${label}`);
        return null;
      });

      const writes = Promise.all([
        updateSetting('claudePromptOverrides', [
          { id: 'one', enabled: true, models: ['m'] },
        ]),
        updateSetting('claudePromptOverrides', [
          { id: 'two', enabled: true, models: ['m'] },
        ]),
      ]);
      // 'one' answers after a second RPC started beside it would have ended.
      await new Promise((resolve) => setTimeout(resolve));
      answerOne();
      await writes;

      expect(trace).toEqual(['start:one', 'end:one', 'start:two', 'end:two']);
    });

    it('rolls back only its own keys, leaving a queued write alone', async () => {
      setBindingMock('UpdateSettings', async (patch: unknown) => {
        if ('claudeBinaryPath' in (patch as Record<string, unknown>)) {
          throw new Error('rpc fail');
        }
        // A real backend would echo the full snapshot; answering with nothing
        // keeps this about what the CLIENT does with the failure rather than
        // about an echo healing it afterwards.
        return null;
      });
      const consoleErr = vi.spyOn(console, 'error').mockImplementation(() => {});

      const before = getSettings();
      const nextFormat: Settings['claudeBinaryPath'] = before.claudeBinaryPath === '/new/claude' ? '/old/claude' : '/new/claude';

      const failing = updateSetting('claudeBinaryPath', nextFormat);
      // A second gesture writes a different key while the first is in flight.
      const queued = updateSetting('codexEnabled', !before.codexEnabled);
      await Promise.all([failing, queued]);

      expect(getSettings().claudeBinaryPath).toBe(before.claudeBinaryPath);
      expect(getSettings().codexEnabled).toBe(!before.codexEnabled);
      consoleErr.mockRestore();
    });
  });

  describe('resyncSettings() — settings:updated convergence', () => {
    it('re-reads the backend projection so a second client converges', async () => {
      setBindingMock('GetSettings', async () => ({ ...FULL_SETTINGS, claudeAutoCompactStandardPercent: 19 }));
      await resyncSettings();
      expect(getSettings().claudeAutoCompactStandardPercent).toBe(19);
    });

    it('queues behind an in-flight write instead of reverting it', async () => {
      // The echo of our own write arrives while the write is still in
      // flight. An unordered read would be issued against the pre-write
      // state and land after the optimistic apply, discarding the value
      // the user just chose.
      let releaseWrite: (() => void) | undefined;
      const writeLanded = new Promise<void>((resolve) => { releaseWrite = resolve; });
      let readsBeforeWriteSettled = 0;
      let writeSettled = false;
      setBindingMock('UpdateSettings', async () => {
        await writeLanded;
        writeSettled = true;
        return { ...FULL_SETTINGS, claudeAutoCompactStandardPercent: 21 };
      });
      setBindingMock('GetSettings', async () => {
        if (!writeSettled) readsBeforeWriteSettled += 1;
        return { ...FULL_SETTINGS, claudeAutoCompactStandardPercent: 21 };
      });

      const write = updateSetting('claudeAutoCompactStandardPercent', 21);
      const echo = resyncSettings();
      releaseWrite?.();
      await Promise.all([write, echo]);

      expect(readsBeforeWriteSettled).toBe(0);
      expect(getSettings().claudeAutoCompactStandardPercent).toBe(21);
    });

    it('a failed read leaves the store alone and does not poison the queue', async () => {
      const consoleErr = vi.spyOn(console, 'error').mockImplementation(() => {});
      const before = getSettings().claudeAutoCompactStandardPercent;
      setBindingMock('GetSettings', async () => { throw new Error('offline'); });
      await resyncSettings();
      expect(getSettings().claudeAutoCompactStandardPercent).toBe(before);

      setBindingMock('GetSettings', async () => ({ ...FULL_SETTINGS, claudeAutoCompactStandardPercent: 23 }));
      await resyncSettings();
      expect(getSettings().claudeAutoCompactStandardPercent).toBe(23);
      consoleErr.mockRestore();
    });
  });

  describe('typographySignature()', () => {
    // The timeline's row-height priors key their buckets on this string
    // (utils/virtual/priors.ts), so every setting that rescales a row has
    // to move it and every setting that does not must leave it alone —
    // a signature that moves on an unrelated toggle throws away a whole
    // thread's measured heights on every flip.
    it.each([
      ['fontSize', 18],
      ['sansFont', 'system'],
      ['monoFont', 'system'],
      ['collapseDiffPreviews', false],
      ['diffWordWrap', false],
      ['chatWidth', 'wide'],
    ] as const)('moves for the height-affecting display setting %s', async (key, value) => {
      const before = typographySignature();
      await updateSetting(key, value as never);
      expect(typographySignature()).not.toBe(before);
    });

    it('is stable across settings that cannot change a settled row height', async () => {
      const before = typographySignature();
      await updateSetting('lowPowerMode', true);
      await updateSetting('streamingEnabled', false);
      await updateSetting('paneDensity', 'spacious');
      await updateSetting('timestampFormat', '24-hour');
      // The custom width is kept for later but only shows while Custom is chosen.
      await updateSetting('chatWidthCustomPx', 1500);
      expect(typographySignature()).toBe(before);
    });

    it('moves when the custom chat width changes while Custom is chosen', async () => {
      await updateSetting('chatWidth', 'custom');
      const before = typographySignature();
      await updateSetting('chatWidthCustomPx', 1500);
      expect(typographySignature()).not.toBe(before);
    });
  });

  describe('SyncDeviceSettings mirror and hidden-models migration', () => {
    it('skips unknown keys and invalid values per hello without blocking sibling keys or wedging', async () => {
      const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
      const calls: Array<{ backend: BackendKey; values: Partial<Settings> }> = [];
      let currentHello: TransportHello = {
        protocolVersion: PROTOCOL_VERSION, capabilities: [], backendId: 'nexus-id', backendName: 'Nexus',
        serverTimeMs: 0, clockSkewMs: 0, bundleId: 'b1', bundleVersion: '0.1.0', minShellBuild: 0, shellBuild: 0,
      };
      stageBackend({
        id: 'nexus',
        backendId: 'nexus-id',
        hello: currentHello,
      });
      setBindingMock('GetSettings', async () => FULL_SETTINGS);
      setBindingMock('SyncDeviceSettings', async (values: unknown) => {
        const patch = values as Partial<Settings>;
        const backend = getPinnedBackend() ?? HOME_BACKEND;
        calls.push({ backend, values: patch });
        if (backend === 'nexus') {
          const skipped: Array<{ key: string; reason: string }> = [];
          if ('notifyNeedsYou' in patch) skipped.push({ key: 'notifyNeedsYou', reason: 'unknown' });
          if (patch.notifyQuietWhen === 'focusedAndThreadVisible') skipped.push({ key: 'notifyQuietWhen', reason: 'invalid' });
          return { skipped };
        }
        return { skipped: [] };
      });
      try {
        await loadSettings('nexus');
        calls.length = 0;

        await updateSettingsPatch({
          notifyNeedsYou: false,
          notifyQuietWhen: 'focusedAndThreadVisible',
          notificationsEnabled: false,
        });
        await vi.waitFor(() => {
          expect(calls.filter((c) => c.backend === 'nexus')).toEqual([
            {
              backend: 'nexus',
              values: {
                notifyNeedsYou: false,
                notifyQuietWhen: 'focusedAndThreadVisible',
                notificationsEnabled: false,
              },
            },
          ]);
        });

        // Re-mirroring with the same hello omits both the unknown key and the
        // rejected value, while a sibling key still lands cleanly.
        calls.length = 0;
        await updateSettingsPatch({
          notifyNeedsYou: true,
          notifyQuietWhen: 'focusedAndThreadVisible',
          notifyProblems: false,
        });
        await vi.waitFor(() => {
          expect(calls.filter((c) => c.backend === 'nexus')).toEqual([
            { backend: 'nexus', values: { notifyProblems: false } },
          ]);
        });

        // Changing the previously invalid key to a DIFFERENT valid value lands immediately.
        calls.length = 0;
        await updateSetting('notifyQuietWhen', 'focused');
        await vi.waitFor(() => {
          expect(calls.filter((c) => c.backend === 'nexus')).toEqual([
            { backend: 'nexus', values: { notifyQuietWhen: 'focused' } },
          ]);
        });

        // Once the peer upgrades (new hello), skipped unknown keys are retried.
        currentHello = { ...currentHello, bundleVersion: '0.1.1', launchId: 'l2' };
        stageBackend({ id: 'nexus', backendId: 'nexus-id', hello: currentHello });
        calls.length = 0;
        mirrorFrontendPreferences('nexus', { notifyNeedsYou: true });
        await vi.waitFor(() => {
          expect(calls.filter((c) => c.backend === 'nexus')).toEqual([
            { backend: 'nexus', values: { notifyNeedsYou: true } },
          ]);
        });
      } finally {
        resetStagedBackends();
        warn.mockRestore();
      }
    });

    it('retries only transient transport drops (including timeout and shutting_down) and drops deterministic refusals without wedging or blocking host edits', async () => {
      const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
      const diagnostics = vi.fn();
      setFrontendDiagnosticObserverForTest(diagnostics);
      stageBackend({ id: 'nexus', backendId: 'nexus-id' });
      let mode: 'transient' | 'timeout' | 'shutting_down' | 'auth' | 'stepup' | 'protocol_mismatch' | 'hang' | 'ok' = 'transient';
      const releaseHang: { current?: () => void } = {};
      const received: Partial<Settings>[] = [];
      setBindingMock('GetSettings', async () => FULL_SETTINGS);
      setBindingMock('UpdateSettings', async (patch: unknown) => ({ ...FULL_SETTINGS, ...(patch as Partial<Settings>) }));
      setBindingMock('SyncDeviceSettings', async (values: unknown) => {
        if (getPinnedBackend() !== 'nexus') return { skipped: [] };
        received.push(values as Partial<Settings>);
        if (mode === 'transient') throw new TransportError('temporarily_unavailable', 'socket closed');
        if (mode === 'timeout') throw new TransportError('timeout', 'rpc timed out');
        if (mode === 'shutting_down') throw new TransportError('shutting_down', 'backend restarting');
        if (mode === 'auth') throw new TransportError('auth_failed', 'session expired');
        if (mode === 'stepup') throw new TransportError('step_up_required', 'host presence needed');
        if (mode === 'protocol_mismatch') throw new TransportError('protocol_mismatch', 'peer outdated');
        if (mode === 'hang') {
          await new Promise<void>((resolve) => { releaseHang.current = resolve; });
          return { skipped: [] };
        }
        return { skipped: [] };
      });
      try {
        await loadSettings('nexus');
        received.length = 0;

        // Transient failures (temporarily_unavailable, timeout, shutting_down) preserve pending state for retry.
        for (const transientMode of ['transient', 'timeout', 'shutting_down'] as const) {
          mode = transientMode;
          received.length = 0;
          await updateSetting('notificationsEnabled', transientMode === 'timeout');
          await vi.waitFor(() => expect(received).toEqual([{ notificationsEnabled: transientMode === 'timeout' }]));

          mode = 'ok';
          mirrorFrontendPreferences('nexus', { notifyProblems: transientMode === 'timeout' });
          await vi.waitFor(() => expect(received.at(-1)).toEqual({
            notificationsEnabled: transientMode === 'timeout',
            notifyProblems: transientMode === 'timeout',
          }));
        }

        // Deterministic refusals (auth_failed, step_up_required) drop and report diagnostics without wedging.
        for (const refusalMode of ['auth', 'stepup'] as const) {
          mode = refusalMode;
          received.length = 0;
          diagnostics.mockClear();
          await updateSetting('notifyFinished', refusalMode === 'auth');
          await vi.waitFor(() => expect(diagnostics).toHaveBeenCalledWith('Device settings mirror refused', expect.any(String)));
          expect(received).toEqual([{ notifyFinished: refusalMode === 'auth' }]);

          mode = 'ok';
          received.length = 0;
          await updateSetting('notifyNeedsYou', refusalMode === 'auth');
          await vi.waitFor(() => expect(received).toEqual([{ notifyNeedsYou: refusalMode === 'auth' }]));
        }

        // Protocol mismatch is intentionally gated; drop silently with no warn or diagnostic noise.
        mode = 'protocol_mismatch';
        received.length = 0;
        warn.mockClear();
        diagnostics.mockClear();
        await updateSetting('notifyProblems', true);
        await vi.waitFor(() => expect(received).toEqual([{ notifyProblems: true }]));
        await Promise.resolve();
        expect(warn).not.toHaveBeenCalled();
        expect(diagnostics).not.toHaveBeenCalled();

        // An unresponsive mirror must never block UpdateSettings on the same backend.
        mode = 'hang';
        received.length = 0;
        await updateSetting('notifyHiddenThreads', true);
        await vi.waitFor(() => expect(received).toEqual([{ notifyHiddenThreads: true }]));
        expect(releaseHang.current).toBeDefined();
        const hostWrite = await updateSetting('claudeHiddenModels', ['claude-haiku-4-5'], 'nexus');
        expect(hostWrite.status).toBe('saved');
        releaseHang.current?.();
      } finally {
        releaseHang.current?.();
        setFrontendDiagnosticObserverForTest(() => {});
        resetStagedBackends();
        warn.mockRestore();
      }
    });

    it('migrates legacy hidden models from a v0.0.22 preferences blob even when seedFrontendPreferences rewrites missing keys and after intervening preference edits', async () => {
      // Simulate a real v0.0.22 upgrade: localStorage has legacy hidden models
      // and activityRunDefault, and is MISSING activityRunLiveDefault (so
      // seedFrontendPreferences rewrites the preferences blob before migration runs).
      localStorage.clear();
      writeStorageValue('agent-overflow:frontend:preferences', JSON.stringify({
        fontSize: 15,
        activityRunDefault: 'collapsed',
        claudeHiddenModels: ['claude-haiku-4-5', ' claude-haiku-4-5 ', ''],
        codexHiddenModels: ['gpt-5-mini'],
      }));
      // Restart both stores so frontendPreferences.read() runs fresh from storage.
      expect(await resetRegistry.resetModules([
        'src/lib/stores/frontendPreferences.svelte.ts',
        'src/lib/stores/settings.svelte.ts',
      ])).toEqual([]);

      const updates: Array<{ backend: BackendKey; patch: Partial<Settings> }> = [];
      setBindingMock('GetSettings', async () => {
        if (getPinnedBackend() === 'nexus') {
          return { ...FULL_SETTINGS, claudeHiddenModels: ['claude-opus-4-8'], codexHiddenModels: [] };
        }
        return { ...FULL_SETTINGS, claudeHiddenModels: [], codexHiddenModels: [] };
      });
      setBindingMock('UpdateSettings', async (patch: unknown) => {
        const backend = getPinnedBackend() ?? HOME_BACKEND;
        updates.push({ backend, patch: patch as Partial<Settings> });
        return { ...FULL_SETTINGS, ...(patch as Partial<Settings>) };
      });
      stageBackend({ id: 'nexus', backendId: 'nexus-id' });
      setCarriedSessionScopes('nexus', ['settings:read', 'settings:write']);
      try {
        await loadSettings(HOME_BACKEND);
        expect(updates.filter((u) => u.backend === HOME_BACKEND)).toEqual([
          { backend: HOME_BACKEND, patch: { claudeHiddenModels: ['claude-haiku-4-5'], codexHiddenModels: ['gpt-5-mini'] } },
        ]);
        expect(readStorageValue('agent-overflow:migrated:hiddenModels')).toBe('1');
        // seedFrontendPreferences wrote activityRunLiveDefault to the preferences blob.
        expect(JSON.parse(readStorageValue('agent-overflow:frontend:preferences') ?? '{}')).toHaveProperty('activityRunLiveDefault');

        // User edits a frontend preference before the second computer connects:
        // that rewrites the preferences blob, yet nexus must still migrate!
        await updateSetting('fontSize', 16);

        await loadSettings('nexus');
        expect(updates.filter((u) => u.backend === 'nexus')).toEqual([
          { backend: 'nexus', patch: { codexHiddenModels: ['gpt-5-mini'] } },
        ]);

        // Direct edit writes through UpdateSettings as a real TierUser setting.
        updates.length = 0;
        const write = await updateSetting('claudeHiddenModels', ['claude-sonnet-4-6']);
        expect(write.status).toBe('saved');
        expect(updates).toEqual([{ backend: HOME_BACKEND, patch: { claudeHiddenModels: ['claude-sonnet-4-6'] } }]);
      } finally {
        resetStagedBackends();
      }
    });

    it('clamps oversized legacy hidden-model lists to 100, retries timeout/shutting_down, and marks permanent refusals once', async () => {
      const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
      const diagnostics = vi.fn();
      setFrontendDiagnosticObserverForTest(diagnostics);
      localStorage.clear();
      const oversized = Array.from({ length: 120 }, (_, i) => `model-${i}`);
      writeStorageValue('agent-overflow:frontend:preferences', JSON.stringify({
        claudeHiddenModels: oversized,
      }));
      expect(await resetRegistry.resetModules([
        'src/lib/stores/frontendPreferences.svelte.ts',
        'src/lib/stores/settings.svelte.ts',
      ])).toEqual([]);

      let receivedLen = -1;
      let calls = 0;
      let failure: TransportError | null = new TransportError('timeout', 'rpc timed out');
      setBindingMock('GetSettings', async () => ({ ...FULL_SETTINGS, claudeHiddenModels: [] }));
      setBindingMock('UpdateSettings', async (patch: unknown) => {
        calls += 1;
        receivedLen = ((patch as Partial<Settings>).claudeHiddenModels ?? []).length;
        if (failure) throw failure;
        return { ...FULL_SETTINGS, ...(patch as Partial<Settings>) };
      });
      try {
        // Timeout and shutting_down must NOT set the marker so the next load retries.
        await loadSettings(HOME_BACKEND);
        expect(receivedLen).toBe(100);
        expect(readStorageValue('agent-overflow:migrated:hiddenModels')).toBeNull();

        failure = new TransportError('shutting_down', 'backend restarting');
        await loadSettings(HOME_BACKEND);
        expect(calls).toBe(2);
        expect(readStorageValue('agent-overflow:migrated:hiddenModels')).toBeNull();

        // A deterministic refusal (method_error) sets the marker and diagnoses once.
        failure = new TransportError('method_error', 'validation failed');
        await loadSettings(HOME_BACKEND);
        expect(calls).toBe(3);
        expect(readStorageValue('agent-overflow:migrated:hiddenModels')).toBe('1');
        expect(diagnostics).toHaveBeenCalledWith('Failed to migrate locally hidden models to backend', expect.any(String));

        // Subsequent load must not retry a permanently refused migration forever.
        await loadSettings(HOME_BACKEND);
        expect(calls).toBe(3);

        // Clearing the marker and recovering from timeout succeeds on retry.
        localStorage.removeItem('agent-overflow:migrated:hiddenModels');
        failure = new TransportError('timeout', 'rpc timed out');
        await loadSettings(HOME_BACKEND);
        expect(readStorageValue('agent-overflow:migrated:hiddenModels')).toBeNull();
        failure = null;
        await loadSettings(HOME_BACKEND);
        expect(readStorageValue('agent-overflow:migrated:hiddenModels')).toBe('1');
        expect(calls).toBe(5);
      } finally {
        setFrontendDiagnosticObserverForTest(() => {});
        warn.mockRestore();
      }
    });

    it('restores UI preferences from home GetClientPreferences when localStorage is empty (moved webview origin)', async () => {
      localStorage.clear();
      expect(await resetRegistry.resetModules([
        'src/lib/stores/frontendPreferences.svelte.ts',
        'src/lib/stores/settings.svelte.ts',
      ])).toEqual([]);

      setBindingMock('GetClientPreferences', async () => JSON.stringify({
        fontSize: 17,
        sansFont: 'hack-nerd',
        paneDensity: 'compact',
        confirmDelete: false,
        projectSortMode: 'manual',
        lowPowerMode: true,
      }));
      setBindingMock('GetSettings', async () => FULL_SETTINGS);

      await loadSettings(HOME_BACKEND);

      expect(getSettings().fontSize).toBe(17);
      expect(getSettings().sansFont).toBe('hack-nerd');
      expect(getSettings().paneDensity).toBe('compact');
      expect(getSettings().confirmDelete).toBe(false);
      expect(getSettings().projectSortMode).toBe('manual');
      expect(getSettings().lowPowerMode).toBe(true);
    });

    it('persists UI preference edits through SetClientPreferences and never mirrors them through SyncDeviceSettings', async () => {
      stageBackend({ id: 'nexus', backendId: 'nexus-id' });
      const savedBlobs: string[] = [];
      const mirrored: Array<{ backend: BackendKey | null; values: unknown }> = [];
      setBindingMock('GetSettings', async () => FULL_SETTINGS);
      setBindingMock('GetClientPreferences', async () => '');
      setBindingMock('SetClientPreferences', async (raw: unknown) => {
        savedBlobs.push(String(raw));
      });
      setBindingMock('SyncDeviceSettings', async (values: unknown) => {
        mirrored.push({ backend: getPinnedBackend(), values });
        return { skipped: [] };
      });
      try {
        await loadSettings(HOME_BACKEND);
        await loadSettings('nexus');
        savedBlobs.length = 0;
        mirrored.length = 0;

        await updateSetting('fontSize', 16);
        await updateSetting('confirmDelete', false);
        await vi.waitFor(() => expect(savedBlobs.length).toBeGreaterThan(0));
        const latest = JSON.parse(savedBlobs.at(-1) ?? '{}');
        expect(latest.fontSize).toBe(16);
        expect(latest.confirmDelete).toBe(false);
        expect(mirrored).toEqual([]);

        // Notification keys (TierDevice) still mirror via SyncDeviceSettings.
        await updateSetting('notificationsEnabled', false);
        await vi.waitFor(() => expect(mirrored).toEqual([
          { backend: HOME_BACKEND, values: { notificationsEnabled: false } },
          { backend: 'nexus', values: { notificationsEnabled: false } },
        ]));

        // A transient SetClientPreferences failure retries on the next loadSettings/reconnect.
        let failSave = true;
        savedBlobs.length = 0;
        setBindingMock('GetClientPreferences', async () => JSON.stringify({ fontSize: 16 }));
        setBindingMock('SetClientPreferences', async (raw: unknown) => {
          if (failSave) throw new TransportError('temporarily_unavailable', 'socket closed');
          savedBlobs.push(String(raw));
        });
        await updateSetting('fontSize', 18);
        await vi.waitFor(() => expect(getSettings().fontSize).toBe(18));
        expect(savedBlobs).toEqual([]);
        failSave = false;
        await loadClientPreferences();
        await vi.waitFor(() => expect(savedBlobs.length).toBeGreaterThan(0));
        expect(JSON.parse(savedBlobs.at(-1) ?? '{}').fontSize).toBe(18);
      } finally {
        resetStagedBackends();
      }
    });

    it('does not plant client defaults into localStorage when GetClientPreferences fails, so a later hydrate restores the durable blob', async () => {
      localStorage.clear();
      expect(await resetRegistry.resetModules([
        'src/lib/stores/frontendPreferences.svelte.ts',
        'src/lib/stores/settings.svelte.ts',
      ])).toEqual([]);

      let failRead = true;
      const savedBlobs: string[] = [];
      // A v0.1.0 backend returns only Go-owned keys (no client preference keys).
      setBindingMock('GetSettings', async () => ({ claudeEnabled: true, notificationsEnabled: true }));
      setBindingMock('GetClientPreferences', async () => {
        if (failRead) throw new TransportError('temporarily_unavailable', 'store busy');
        return JSON.stringify({ fontSize: 19, paneDensity: 'spacious', confirmDelete: false });
      });
      setBindingMock('SetClientPreferences', async (raw: unknown) => {
        savedBlobs.push(String(raw));
      });

      await loadSettings(HOME_BACKEND);
      // No client preference defaults may be planted in localStorage while unhydrated.
      const storedAfterFailure = JSON.parse(readStorageValue('agent-overflow:frontend:preferences') ?? '{}');
      expect(storedAfterFailure).not.toHaveProperty('fontSize');
      expect(storedAfterFailure).not.toHaveProperty('paneDensity');
      expect(storedAfterFailure).not.toHaveProperty('confirmDelete');
      expect(savedBlobs).toEqual([]);

      // When hydration subsequently succeeds, every durable preference is restored.
      failRead = false;
      await loadSettings(HOME_BACKEND);
      expect(getSettings().fontSize).toBe(19);
      expect(getSettings().paneDensity).toBe('spacious');
      expect(getSettings().confirmDelete).toBe(false);
    });

    it('reconciles a stale migrated backend blob when localStorage already holds newer preferences', async () => {
      localStorage.clear();
      writeStorageValue('agent-overflow:frontend:preferences', JSON.stringify({
        confirmDelete: true,
        projectSortMode: 'lastActivity',
        fontSize: 15,
      }));
      expect(await resetRegistry.resetModules([
        'src/lib/stores/frontendPreferences.svelte.ts',
        'src/lib/stores/settings.svelte.ts',
      ])).toEqual([]);

      const savedBlobs: string[] = [];
      setBindingMock('GetSettings', async () => ({ claudeEnabled: true }));
      // Boot migration folded stale v0.0.22 user:default rows into the blob.
      setBindingMock('GetClientPreferences', async () => JSON.stringify({
        confirmDelete: false,
        projectSortMode: 'manual',
        fontSize: 15,
      }));
      setBindingMock('SetClientPreferences', async (raw: unknown) => {
        savedBlobs.push(String(raw));
      });

      await loadSettings(HOME_BACKEND);
      expect(getSettings().confirmDelete).toBe(true);
      expect(getSettings().projectSortMode).toBe('lastActivity');
      await vi.waitFor(() => expect(savedBlobs.length).toBeGreaterThan(0));
      const reconciled = JSON.parse(savedBlobs.at(-1) ?? '{}');
      expect(reconciled).toMatchObject({
        confirmDelete: true,
        projectSortMode: 'lastActivity',
        fontSize: 15,
      });
    });

    it('defers SetClientPreferences until the first hydrate completes so an early edit cannot clobber the durable blob', async () => {
      localStorage.clear();
      expect(await resetRegistry.resetModules([
        'src/lib/stores/frontendPreferences.svelte.ts',
        'src/lib/stores/settings.svelte.ts',
      ])).toEqual([]);

      let resolveRead!: (value: string) => void;
      let readCalls = 0;
      const savedBlobs: string[] = [];
      setBindingMock('GetClientPreferences', () => {
        readCalls += 1;
        return new Promise<string>((resolve) => { resolveRead = resolve; });
      });
      setBindingMock('SetClientPreferences', async (raw: unknown) => {
        savedBlobs.push(String(raw));
      });

      // Concurrent loadClientPreferences calls single-flight into one RPC.
      const first = loadClientPreferences();
      const second = loadClientPreferences();
      expect(readCalls).toBe(1);

      // User edits fontSize before hydrate resolves: local state updates,
      // but SetClientPreferences must NOT fire yet with a truncated one-key blob.
      await updateSetting('fontSize', 18);
      expect(getSettings().fontSize).toBe(18);
      expect(savedBlobs).toEqual([]);

      // Once hydrate resolves with the rest of the durable blob, the merged
      // snapshot is persisted intact (keeping paneDensity and the new fontSize).
      resolveRead(JSON.stringify({ paneDensity: 'spacious', fontSize: 13, confirmDelete: false }));
      await Promise.all([first, second]);
      await vi.waitFor(() => expect(savedBlobs.length).toBeGreaterThan(0));
      expect(JSON.parse(savedBlobs.at(-1) ?? '{}')).toEqual({
        confirmDelete: false,
        fontSize: 18,
        paneDensity: 'spacious',
      });
    });

    it('normalizes legacy 7-key older host wire settings while preserving intentional all-off on new hosts', async () => {
      localStorage.clear();
      expect(await resetRegistry.resetModules([
        'src/lib/stores/frontendPreferences.svelte.ts',
        'src/lib/stores/settings.svelte.ts',
      ])).toEqual([]);

      // Simulate Wails Settings.createFrom on an OLDER host response: absent
      // new category booleans synthesized to false, while legacy keys are present.
      setBindingMock('GetSettings', async () => ({
        ...FULL_SETTINGS,
        notificationsEnabled: true,
        notifyNeedsYou: false,
        notifyFinished: false,
        notifyProblems: false,
        notifyTurnComplete: true,
        notifyApprovalNeeded: true,
        notifyThreadAttention: true,
        notifyWorkflowAttention: false,
        notifyError: false,
        notifyProviderSignedOut: false,
        notifyAppUpdate: false,
      }));
      await loadSettings(HOME_BACKEND);
      expect(getSettings().notifyFinished).toBe(true);
      expect(getSettings().notifyNeedsYou).toBe(true); // partial mute does not drop approvals
      expect(getSettings().notifyProblems).toBe(false); // all 3 legacy keys off -> muted

      // On a NEW host (no legacy keys), intentional all-off is preserved intact.
      localStorage.clear();
      expect(await resetRegistry.resetModules([
        'src/lib/stores/frontendPreferences.svelte.ts',
        'src/lib/stores/settings.svelte.ts',
      ])).toEqual([]);
      setBindingMock('GetSettings', async () => ({
        ...FULL_SETTINGS,
        notificationsEnabled: true,
        notifyNeedsYou: false,
        notifyFinished: false,
        notifyProblems: false,
      }));
      await loadSettings(HOME_BACKEND);
      expect(getSettings().notifyFinished).toBe(false);
      expect(getSettings().notifyNeedsYou).toBe(false);
      expect(getSettings().notifyProblems).toBe(false);
    });
  });
});
