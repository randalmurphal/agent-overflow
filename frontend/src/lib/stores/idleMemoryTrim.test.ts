import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { setBindingMock, getBindingMock } from '../../test/mocks/bindings-app';
import { __resetScopesForTest, setPageGrantsFromBootstrap } from '../transport/scopes';
import {
  startIdleMemoryTrim,
  IDLE_TRIM_THRESHOLD_MS,
  IDLE_TRIM_REATTEMPT_MS,
  IDLE_TRIM_ACTIVE_TURN_RETRY_MS,
  IDLE_TRIM_CHECK_MS,
} from './idleMemoryTrim';
import { methodNotFound } from '../../test/helpers/olderComputer';
import { __resetRunModeForTest } from '../transport/runMode';
import { registerIdleCacheTrimmer } from './idleCacheTrim';

// The drain gate reads the pane registry through revealDrainProbe; tests
// drive it with a knob instead of mounting panes.
let drainingPanes = 0;
let drainAnswered: Promise<void> = Promise.resolve();
vi.mock('./revealDrainProbe', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./revealDrainProbe')>()),
  revealDrainStats: () =>
    drainAnswered.then(() => ({ v: 1 as const, panes: 1, draining: drainingPanes, smoothers: 0, boundaries: 0 })),
}));

// Drives the detector through fake time. The mocked Date.now advances with
// the timers, so "idle" is simply not dispatching input events while time
// passes.
describe('idleMemoryTrim', () => {
  let stop: (() => void) | null = null;

  beforeEach(() => {
    vi.useFakeTimers();
    drainingPanes = 0;
    drainAnswered = Promise.resolve();
    setBindingMock('RequestWebviewMemoryTrim', () => Promise.resolve('requested'));
  });

  afterEach(() => {
    stop?.();
    stop = null;
    vi.useRealTimers();
  });

  const trimCalls = () => getBindingMock('RequestWebviewMemoryTrim')!.mock.calls.length;

  it('requests a trim past the threshold, holds the reattempt floor, and reports input since the last accepted trim', async () => {
    stop = startIdleMemoryTrim();
    const mock = getBindingMock('RequestWebviewMemoryTrim')!;
    await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS - IDLE_TRIM_CHECK_MS);
    expect(trimCalls()).toBe(0);
    await vi.advanceTimersByTimeAsync(2 * IDLE_TRIM_CHECK_MS);
    expect(trimCalls()).toBe(1);
    // First ask since page load: the boot render was work.
    expect(mock.mock.calls[0]).toEqual([true]);

    // Stay idle: the next request waits for the floor, not the next check.
    await vi.advanceTimersByTimeAsync(IDLE_TRIM_REATTEMPT_MS - 2 * IDLE_TRIM_CHECK_MS);
    expect(trimCalls()).toBe(1);
    await vi.advanceTimersByTimeAsync(2 * IDLE_TRIM_CHECK_MS);
    expect(trimCalls()).toBe(2);
    // Idle straight through the floor: nothing new for a GC to reclaim,
    // and the backend's no-activity gate keys on this false.
    expect(mock.mock.calls[1]).toEqual([false]);

    // Fresh input reopens the caller's half of the gate.
    window.dispatchEvent(new Event('keydown'));
    await vi.advanceTimersByTimeAsync(IDLE_TRIM_REATTEMPT_MS + IDLE_TRIM_THRESHOLD_MS);
    expect(mock.mock.calls.at(-1)).toEqual([true]);
  });

  it('input resets the idle clock', async () => {
    stop = startIdleMemoryTrim();
    // Keep touching the keyboard just before every check would fire.
    for (let i = 0; i < 10; i++) {
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS - IDLE_TRIM_CHECK_MS);
      window.dispatchEvent(new Event('keydown'));
    }
    expect(trimCalls()).toBe(0);
  });

  it('a draining pane holds the trim, and it fires on the next check, not a floor later', async () => {
    drainingPanes = 1;
    stop = startIdleMemoryTrim();
    // Idle well past the threshold: the drain alone is what holds it.
    await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + 4 * IDLE_TRIM_CHECK_MS);
    expect(trimCalls()).toBe(0);
    // Drain empties: the very next 5s check fires — a drain skip must not
    // stamp the reattempt floor.
    drainingPanes = 0;
    await vi.advanceTimersByTimeAsync(IDLE_TRIM_CHECK_MS);
    expect(trimCalls()).toBe(1);
  });

  it('retries promptly after skipped-active-turn without thrashing local cache trimmers', async () => {
    let activeTurn = true;
    const order: string[] = [];
    setBindingMock('RequestWebviewMemoryTrim', () => {
      order.push('rpc');
      return Promise.resolve(activeTurn ? 'skipped-active-turn' : 'requested');
    });
    const cacheTrimmer = vi.fn(() => {
      order.push('trim');
    });
    const unregister = registerIdleCacheTrimmer(cacheTrimmer);
    try {
      stop = startIdleMemoryTrim();
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
      expect(trimCalls()).toBe(1);
      // Local cache trim ran strictly BEFORE the RPC so freed objects are
      // already unreachable when the backend emits HeapProfiler.collectGarbage.
      expect(order).toEqual(['trim', 'rpc']);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);

      // A long active turn spanning past the 5-minute floor keeps retrying the
      // RPC without new input, and must NOT repeat local cache trimmers.
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_REATTEMPT_MS + IDLE_TRIM_ACTIVE_TURN_RETRY_MS);
      expect(trimCalls()).toBeGreaterThan(2);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);

      // Turn finishes; the next retry succeeds and stamps the full floor.
      const callsBeforeFinish = trimCalls();
      activeTurn = false;
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_ACTIVE_TURN_RETRY_MS);
      expect(trimCalls()).toBe(callsBeforeFinish + 1);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_REATTEMPT_MS - 2 * IDLE_TRIM_CHECK_MS);
      expect(trimCalls()).toBe(callsBeforeFinish + 1);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);
    } finally {
      unregister();
    }
  });

  it('does not run cache trimmers on a late RPC reply after input resumes or stop', async () => {
    let resolveRpc!: (outcome: string) => void;
    setBindingMock('RequestWebviewMemoryTrim', () => new Promise<string>((resolve) => {
      resolveRpc = resolve;
    }));
    const cacheTrimmer = vi.fn();
    const unregister = registerIdleCacheTrimmer(cacheTrimmer);
    try {
      stop = startIdleMemoryTrim();
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
      expect(trimCalls()).toBe(1);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);

      // User resumes input and controller stops before the RPC settles;
      // resolving the late RPC must not run trimmers or leave timers active.
      window.dispatchEvent(new Event('keydown'));
      stop();
      stop = null;
      resolveRpc('requested');
      await Promise.resolve();
      await Promise.resolve();

      expect(cacheTrimmer).toHaveBeenCalledTimes(1);
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      unregister();
    }
  });

  it('a stop while the drain probe is pending sends nothing', async () => {
    let answer!: () => void;
    drainAnswered = new Promise<void>((resolve) => {
      answer = resolve;
    });
    const cacheTrimmer = vi.fn();
    const unregister = registerIdleCacheTrimmer(cacheTrimmer);
    try {
      stop = startIdleMemoryTrim();
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
      stop();
      stop = null;
      answer();
      await vi.advanceTimersByTimeAsync(0);
      expect(trimCalls()).toBe(0);
      expect(cacheTrimmer).not.toHaveBeenCalled();
    } finally {
      unregister();
    }
  });

  it('skips repeated local cache trimming during sustained idle without new input', async () => {
    let first = true;
    setBindingMock('RequestWebviewMemoryTrim', () => {
      if (first) {
        first = false;
        return Promise.resolve('requested');
      }
      return Promise.resolve('skipped-no-activity');
    });
    const cacheTrimmer = vi.fn();
    const unregister = registerIdleCacheTrimmer(cacheTrimmer);
    try {
      stop = startIdleMemoryTrim();
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
      expect(trimCalls()).toBe(1);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);

      // Five minutes pass with zero user input: RPC re-checks backend activity,
      // but local cache trimmers do not redundantly run again.
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_REATTEMPT_MS + IDLE_TRIM_CHECK_MS);
      expect(trimCalls()).toBe(2);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);
    } finally {
      unregister();
    }
  });

  it('a transient RPC failure stays armed and retries after the floor', async () => {
    let calls = 0;
    setBindingMock('RequestWebviewMemoryTrim', () => {
      calls++;
      return calls === 1
        ? Promise.reject(Object.assign(new Error('rpc timeout'), { code: 'timeout' }))
        : Promise.resolve('requested');
    });
    stop = startIdleMemoryTrim();
    await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_REATTEMPT_MS + 2 * IDLE_TRIM_CHECK_MS);
    expect(trimCalls()).toBe(2);
  });

  it.each(['unsupported', 'method_not_found'])(
    '%s stops the GC request and keeps the passive cache trim armed',
    async (outcome) => {
      setBindingMock('RequestWebviewMemoryTrim', () => outcome === 'unsupported'
        ? Promise.resolve(outcome)
        : Promise.reject(methodNotFound()),
      );
      const cacheTrimmer = vi.fn();
      const unregister = registerIdleCacheTrimmer(cacheTrimmer);
      try {
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        expect(trimCalls()).toBe(1);
        expect(cacheTrimmer).toHaveBeenCalledTimes(1);

        // Idle with no new input: nothing more to release, nothing sent.
        await vi.advanceTimersByTimeAsync(2 * IDLE_TRIM_REATTEMPT_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(1);

        // Each later idle window after new input releases caches again,
        // and the refused RPC is never sent again.
        for (let round = 2; round <= 3; round++) {
          window.dispatchEvent(new Event('keydown'));
          await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
          expect(cacheTrimmer).toHaveBeenCalledTimes(round);
          await vi.advanceTimersByTimeAsync(IDLE_TRIM_REATTEMPT_MS);
        }
        expect(trimCalls()).toBe(1);

        stop();
        stop = null;
        expect(vi.getTimerCount()).toBe(0);
      } finally {
        unregister();
      }
    },
  );

  it('holds the local trim to the reattempt floor when input keeps resuming', async () => {
    setBindingMock('RequestWebviewMemoryTrim', () => Promise.resolve('unsupported'));
    const cacheTrimmer = vi.fn();
    const unregister = registerIdleCacheTrimmer(cacheTrimmer);
    try {
      stop = startIdleMemoryTrim();
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);
      // Short quiet windows inside the floor do not trim again.
      window.dispatchEvent(new Event('keydown'));
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_REATTEMPT_MS);
      expect(cacheTrimmer).toHaveBeenCalledTimes(2);
    } finally {
      unregister();
    }
  });

  describe('a page that does not own the desktop renderer', () => {
    function setPageMode(mode: string | undefined): void {
      const search = mode === undefined ? '' : `?mode=${mode}`;
      window.history.replaceState(null, '', window.location.pathname + search);
      __resetRunModeForTest();
    }
    afterEach(() => {
      setPageMode(undefined);
      setPageGrantsFromBootstrap(false);
    });

    async function expectPassiveOnly(): Promise<void> {
      const cacheTrimmer = vi.fn();
      const unregister = registerIdleCacheTrimmer(cacheTrimmer);
      try {
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(1);
        window.dispatchEvent(new Event('keydown'));
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_REATTEMPT_MS + IDLE_TRIM_THRESHOLD_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(2);
        expect(trimCalls()).toBe(0);
      } finally {
        unregister();
      }
    }

    it.each(['frontend', 'client'])('a %s-mode page trims caches and never asks for a GC', async (mode) => {
      setPageMode(mode);
      // Before the manifest answers too: the mode alone rules the GC out.
      __resetScopesForTest();
      await expectPassiveOnly();
    });

    it('a networked browser trims caches and never asks for a GC', async () => {
      __resetScopesForTest();
      setPageGrantsFromBootstrap(true);
      await expectPassiveOnly();
    });
  });

  describe('host presence arrives after mount', () => {
    // The real page: App mounts, THEN the WS client fetches the manifest
    // that answers locality. The detector is installed from onMount.
    afterEach(() => {
      setPageGrantsFromBootstrap(false);
    });

    it('installs once the manifest resolves to the host page', async () => {
      const order: string[] = [];
      setBindingMock('RequestWebviewMemoryTrim', () => {
        order.push('rpc');
        return Promise.resolve('requested');
      });
      const unregister = registerIdleCacheTrimmer(() => {
        order.push('trim');
      });
      try {
        __resetScopesForTest();
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + 2 * IDLE_TRIM_CHECK_MS);
        // Neither leg runs until the manifest says whether the GC leg is on:
        // a cache trim now would leave the first GC without one before it.
        expect(order).toEqual([]);

        setPageGrantsFromBootstrap(false);
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + 2 * IDLE_TRIM_CHECK_MS);
        expect(order).toEqual(['trim', 'rpc']);
      } finally {
        unregister();
      }
    });

    it('never asks for a GC on a networked page', async () => {
      __resetScopesForTest();
      stop = startIdleMemoryTrim();
      setPageGrantsFromBootstrap(true);
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + 2 * IDLE_TRIM_CHECK_MS);
      expect(trimCalls()).toBe(0);
    });

    it('a stop before the manifest resolves leaves nothing armed', async () => {
      __resetScopesForTest();
      stop = startIdleMemoryTrim();
      stop();
      stop = null;
      setPageGrantsFromBootstrap(false);
      await vi.advanceTimersByTimeAsync(0);
      expect(vi.getTimerCount()).toBe(0);
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + 2 * IDLE_TRIM_CHECK_MS);
      expect(trimCalls()).toBe(0);
    });
  });
});
