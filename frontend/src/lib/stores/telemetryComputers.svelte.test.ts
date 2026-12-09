import { beforeEach, describe, expect, it } from 'vitest';
import { flushSync } from 'svelte';
import { stageBackend, REMOTE_BACKEND_UUID } from '../../test/helpers/backends';
import { setSelectedBackend } from './selectedBackend.svelte';
import { resetTelemetryForTest, selectedTelemetryComputers, setTelemetrySelection, telemetrySelection, toggleTelemetryComputer } from './telemetryComputers.svelte';
import { detachBackend } from '../transport/backends';
import { __resetScopesForTest, setPageGrantsFromBootstrap } from '../transport/scopes';
import { setBackendIdentityFromBootstrap } from '../transport/backendIdentity';

beforeEach(resetTelemetryForTest);

describe('telemetry computer choices', () => {
  it('defaults usage to all computers and system stats to the local host, independent of thread selection', () => {
    stageBackend({ id: 'gpu', name: 'GPU' });
    setSelectedBackend('gpu');
    expect(selectedTelemetryComputers('usage').map((c) => c.key)).toEqual(['', 'gpu']);
    expect(selectedTelemetryComputers('system').map((c) => c.key)).toEqual(['']);
  });
  it('persists multiple choices per frontend, keeps offline choices and refuses an empty selection', () => {
    const gpu = stageBackend({ id: 'gpu', name: 'GPU' });
    toggleTelemetryComputer('system', 'gpu');
    expect(telemetrySelection('system')).toEqual(['@local', REMOTE_BACKEND_UUID]);
    expect(JSON.parse(localStorage.getItem('agent-overflow:frontend:system-stats-computers')!)).toEqual(['@local', REMOTE_BACKEND_UUID]);
    gpu.setStatus('reconnecting');
    expect(selectedTelemetryComputers('system').find((c) => c.key === 'gpu')?.connected).toBe(false);
    toggleTelemetryComputer('system', '');
    toggleTelemetryComputer('system', 'gpu');
    expect(telemetrySelection('system')).toEqual([REMOTE_BACKEND_UUID]);
    setTelemetrySelection('usage', ['gpu']);
    expect(selectedTelemetryComputers('usage').map((c) => c.key)).toEqual(['gpu']);
    detachBackend('gpu');
    expect(selectedTelemetryComputers('usage')).toEqual([]);
    expect(telemetrySelection('usage')).toEqual([REMOTE_BACKEND_UUID]);
    setTelemetrySelection('usage', null);
    expect(selectedTelemetryComputers('usage').map((c) => c.key)).toEqual(['']);
  });
  it('reads a system-stats choice with no computer left as the default, once the attached list is known', () => {
    stageBackend({ id: 'gpu', name: 'GPU' });
    setTelemetrySelection('system', ['gpu']);
    expect(selectedTelemetryComputers('system').map((c) => c.key)).toEqual(['gpu']);
    detachBackend('gpu');
    // Before the manifest answers, the missing computer may only be unlisted yet.
    __resetScopesForTest();
    expect(telemetrySelection('system')).toEqual([REMOTE_BACKEND_UUID]);
    expect(selectedTelemetryComputers('system')).toEqual([]);
    setPageGrantsFromBootstrap(false);
    expect(telemetrySelection('system')).toBeNull();
    expect(selectedTelemetryComputers('system').map((c) => c.key)).toEqual(['']);
    // The stored choice is untouched: the computer applies again if it returns.
    stageBackend({ id: 'gpu', name: 'GPU' });
    expect(selectedTelemetryComputers('system').map((c) => c.key)).toEqual(['gpu']);
  });
  it('applies a stored choice to a computer once its identity arrives, waking readers', () => {
    stageBackend({ id: 'gpu', name: 'GPU', backendId: '' });
    setPageGrantsFromBootstrap(false);
    setTelemetrySelection('system', ['gpu-uuid']);
    let chosen: readonly string[] | null = [];
    const stop = $effect.root(() => { $effect(() => { chosen = telemetrySelection('system'); }); });
    try {
      flushSync();
      expect(chosen).toBeNull();
      setBackendIdentityFromBootstrap('gpu-uuid', 'generation', 'GPU', 'gpu');
      flushSync();
      expect(chosen).toEqual(['gpu-uuid']);
      expect(selectedTelemetryComputers('system').map((c) => c.key)).toEqual(['gpu']);
    } finally { stop(); }
  });
  it('keeps a system-stats choice that still names one attached computer', () => {
    stageBackend({ id: 'gpu', name: 'GPU' });
    setPageGrantsFromBootstrap(false);
    setTelemetrySelection('system', ['', 'gpu']);
    detachBackend('gpu');
    expect(telemetrySelection('system')).toEqual(['@local', REMOTE_BACKEND_UUID]);
    expect(selectedTelemetryComputers('system').map((c) => c.key)).toEqual(['']);
  });
});
