import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setClientLease } from '../transport/lease';
import { BANNER_STALL_MS } from '../pageTiming';
import { holdBackendRecovery } from './transportRecovery';
import { isBackendCatchingUp, onBackendCatchup } from './timelineCatchup';
import { resetStagedBackends, stageBackend } from '../../test/helpers/backends';

function setVisibility(state: DocumentVisibilityState): void {
  Object.defineProperty(document, 'visibilityState', {
    configurable: true,
    get: () => state,
  });
  document.dispatchEvent(new Event('visibilitychange'));
}

function restoreVisibility(): void {
  delete (document as { visibilityState?: unknown }).visibilityState;
}

describe('timelineCatchup', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    restoreVisibility();
    setClientLease('active');
    resetStagedBackends();
  });

  afterEach(() => {
    restoreVisibility();
    setClientLease('active');
    resetStagedBackends();
    vi.useRealTimers();
  });

  it('opens on foreground wake for a surviving socket and settles once the ordered ping boundary resolves', async () => {
    let resolveProbe!: () => void;
    const desk = stageBackend({
      id: 'desk',
      probe: () => new Promise<void>((resolve) => { resolveProbe = resolve; }),
    });
    const phases: string[] = [];
    const off = onBackendCatchup((backend, phase) => {
      if (backend === 'desk') phases.push(phase);
    });
    try {
      setVisibility('hidden');
      expect(isBackendCatchingUp('desk')).toBe(false);

      setVisibility('visible');
      expect(isBackendCatchingUp('desk')).toBe(true);
      expect(phases).toEqual(['start']);
      expect(desk.probeDeliveryBoundary).toHaveBeenCalledOnce();

      await Promise.resolve();
      expect(isBackendCatchingUp('desk')).toBe(true);

      resolveProbe();
      await vi.advanceTimersByTimeAsync(0);
      expect(isBackendCatchingUp('desk')).toBe(false);
      expect(phases).toEqual(['start', 'settle']);
    } finally {
      off();
    }
  });

  it('holds surviving-socket wake open until pre-echo live gap refreshes finish', async () => {
    let resolveProbe!: () => void;
    let resolveGapRead!: () => void;
    stageBackend({
      id: 'desk',
      probe: () => new Promise<void>((resolve) => { resolveProbe = resolve; }),
    });
    const phases: string[] = [];
    const off = onBackendCatchup((backend, phase) => {
      if (backend === 'desk') phases.push(phase);
    });
    try {
      setVisibility('hidden');
      setVisibility('visible');
      expect(phases).toEqual(['start']);

      // Live gap event arrives before the ping echo and launches an async pane read.
      holdBackendRecovery('desk', new Promise<void>((resolve) => { resolveGapRead = resolve; }));
      resolveProbe();
      await vi.advanceTimersByTimeAsync(0);
      expect(isBackendCatchingUp('desk')).toBe(true);
      expect(phases).toEqual(['start']);

      resolveGapRead();
      await vi.advanceTimersByTimeAsync(0);
      expect(isBackendCatchingUp('desk')).toBe(false);
      expect(phases).toEqual(['start', 'settle']);
    } finally {
      off();
    }
  });

  it('coalesces foreground wake and reconnect recovery into one epoch with one settle', async () => {
    let resolveProbe!: () => void;
    const desk = stageBackend({
      id: 'desk',
      probe: () => new Promise<void>((resolve) => { resolveProbe = resolve; }),
    });
    const phases: string[] = [];
    const off = onBackendCatchup((backend, phase) => {
      if (backend === 'desk') phases.push(phase);
    });
    try {
      setClientLease('background');
      setClientLease('active');
      expect(phases).toEqual(['start']);

      // Socket dies and starts reconnect recovery before the wake probe returns.
      desk.replay('start', true);
      resolveProbe();
      await vi.advanceTimersByTimeAsync(0);
      expect(isBackendCatchingUp('desk')).toBe(true);
      expect(phases).toEqual(['start']);

      desk.replay('complete', true);
      await vi.advanceTimersByTimeAsync(0);
      expect(isBackendCatchingUp('desk')).toBe(false);
      expect(phases).toEqual(['start', 'settle']);
    } finally {
      off();
    }
  });

  it('cancels a surviving-socket wake on background enter, while keeping reconnect recovery open', async () => {
    let resolveProbe!: () => void;
    const desk = stageBackend({
      id: 'desk',
      probe: () => new Promise<void>((resolve) => { resolveProbe = resolve; }),
    });
    const phases: string[] = [];
    const off = onBackendCatchup((backend, phase) => {
      if (backend === 'desk') phases.push(phase);
    });
    try {
      setVisibility('hidden');
      setVisibility('visible');
      expect(phases).toEqual(['start']);

      // Re-hiding before the probe completes cancels the wake epoch.
      setVisibility('hidden');
      expect(isBackendCatchingUp('desk')).toBe(false);
      expect(phases).toEqual(['start', 'cancel']);
      resolveProbe();
      await vi.advanceTimersByTimeAsync(0);
      expect(phases).toEqual(['start', 'cancel']);

      // Active transportRecovery stays open across backgrounding.
      setVisibility('visible');
      desk.replay('start', true);
      setVisibility('hidden');
      expect(isBackendCatchingUp('desk')).toBe(true);
      desk.replay('complete', true);
      await vi.advanceTimersByTimeAsync(0);
      expect(isBackendCatchingUp('desk')).toBe(false);
    } finally {
      off();
    }
  });

  it('keeps the epoch held up to BANNER_STALL_MS when replay cancels mid-outage, then settles once', async () => {
    const desk = stageBackend({ id: 'desk' });
    const phases: string[] = [];
    const off = onBackendCatchup((backend, phase) => {
      if (backend === 'desk') phases.push(phase);
    });
    try {
      desk.replay('start', true);
      expect(phases).toEqual(['start']);

      // Mid-replay disconnect: do not release partial replay frames immediately.
      desk.replay('cancel', true);
      expect(isBackendCatchingUp('desk')).toBe(true);
      expect(phases).toEqual(['start']);

      await vi.advanceTimersByTimeAsync(BANNER_STALL_MS - 1);
      expect(isBackendCatchingUp('desk')).toBe(true);

      await vi.advanceTimersByTimeAsync(1);
      expect(isBackendCatchingUp('desk')).toBe(false);
      expect(phases).toEqual(['start', 'settle']);
    } finally {
      off();
    }
  });

  it('releases an offline wake epoch after BANNER_STALL_MS so scrolling is never frozen', async () => {
    stageBackend({ status: 'reconnecting' });
    const phases: string[] = [];
    const off = onBackendCatchup((backend, phase) => {
      if (backend === 'laptop') phases.push(phase);
    });
    try {
      setVisibility('hidden');
      setVisibility('visible');
      expect(isBackendCatchingUp('laptop')).toBe(true);
      expect(phases).toEqual(['start']);

      await vi.advanceTimersByTimeAsync(BANNER_STALL_MS - 1);
      expect(isBackendCatchingUp('laptop')).toBe(true);

      await vi.advanceTimersByTimeAsync(1);
      expect(isBackendCatchingUp('laptop')).toBe(false);
      expect(phases).toEqual(['start', 'settle']);
    } finally {
      off();
    }
  });
});
