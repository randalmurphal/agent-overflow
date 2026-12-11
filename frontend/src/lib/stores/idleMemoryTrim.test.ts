import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { setBindingMock, getBindingMock } from '../../test/mocks/bindings-app';
import { __resetScopesForTest, setPageGrantsFromBootstrap } from '../transport/scopes';
import {
  startIdleMemoryTrim,
  IDLE_TRIM_THRESHOLD_MS,
  IDLE_TRIM_REATTEMPT_MS,
  IDLE_TRIM_ACTIVE_TURN_RETRY_MS,
  IDLE_TRIM_CHECK_MS,
  LOCAL_TRIM_COOLDOWN_MS,
  LOCAL_TRIM_ACTIVITY_QUIET_MS,
  LOCAL_TRIM_MAX_WAIT_MS,
} from './idleMemoryTrim';
import { noteCacheActivity } from '../utils/cacheActivity';
import { TransportError } from '../transport/wsClient';
import { __resetRunModeForTest } from '../transport/runMode';
import { registerIdleCacheTrimmer } from './idleCacheTrim';

// The drain gate reads the pane registry through revealDrainProbe; tests
// drive it with a knob instead of mounting panes.
let drainingPanes = 0;
let drainProbeCalls = 0;
let drainAnswered: Promise<void> = Promise.resolve();
vi.mock('./revealDrainProbe', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./revealDrainProbe')>()),
  revealDrainStats: () => {
    drainProbeCalls += 1;
    return drainAnswered.then(() => ({ v: 1 as const, panes: 1, draining: drainingPanes, smoothers: 0, boundaries: 0 }));
  },
}));

// Drives the detector through fake time. The mocked Date.now advances with
// the timers, so "idle" is simply not dispatching input events while time
// passes.
describe('idleMemoryTrim', () => {
  let stop: (() => void) | null = null;

  beforeEach(() => {
    vi.useFakeTimers();
    drainingPanes = 0;
    drainProbeCalls = 0;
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

  it.each(['unsupported', 'scope_required'])(
    '%s stops the GC request and keeps the passive cache trim armed',
    async (outcome) => {
      setBindingMock('RequestWebviewMemoryTrim', () => outcome === 'unsupported'
        ? Promise.resolve(outcome)
        : Promise.reject(new TransportError('scope_required', 'host required', { scope: 'host' })),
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

  it('holds the local trim to its cooldown when input keeps resuming', async () => {
    setBindingMock('RequestWebviewMemoryTrim', () => Promise.resolve('unsupported'));
    const cacheTrimmer = vi.fn();
    const unregister = registerIdleCacheTrimmer(cacheTrimmer);
    try {
      stop = startIdleMemoryTrim();
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);
      expect(cacheTrimmer).toHaveBeenLastCalledWith('idle');
      // Short quiet windows inside the cooldown do not trim again.
      window.dispatchEvent(new Event('keydown'));
      await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
      expect(cacheTrimmer).toHaveBeenCalledTimes(1);
      // The cooldown is a minute, not the GC request's five.
      await vi.advanceTimersByTimeAsync(LOCAL_TRIM_COOLDOWN_MS);
      expect(cacheTrimmer).toHaveBeenCalledTimes(2);
      expect(LOCAL_TRIM_COOLDOWN_MS).toBeLessThan(IDLE_TRIM_REATTEMPT_MS);
    } finally {
      unregister();
    }
  });

  describe('an unattended turn (streamed frames, no input)', () => {
    /** Streams a frame every check for `ms`, touching no input. */
    async function stream(ms: number): Promise<void> {
      for (let elapsed = 0; elapsed < ms; elapsed += IDLE_TRIM_CHECK_MS) {
        noteCacheActivity();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_CHECK_MS);
      }
    }

    it('releases caches once its frames go quiet, without any input', async () => {
      setBindingMock('RequestWebviewMemoryTrim', () => Promise.resolve('unsupported'));
      const cacheTrimmer = vi.fn();
      const unregister = registerIdleCacheTrimmer(cacheTrimmer);
      try {
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(1);

        // A turn shorter than the max-wait ceiling streams with hands off: no release mid-stream.
        await stream(LOCAL_TRIM_COOLDOWN_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(1);

        // Frames stop: the release lands after the quiet window.
        await vi.advanceTimersByTimeAsync(LOCAL_TRIM_ACTIVITY_QUIET_MS - 2 * IDLE_TRIM_CHECK_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(1);
        await vi.advanceTimersByTimeAsync(3 * IDLE_TRIM_CHECK_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(2);
        expect(cacheTrimmer).toHaveBeenLastCalledWith('idle');

        // Nothing new streamed: nothing more to release.
        await vi.advanceTimersByTimeAsync(2 * IDLE_TRIM_REATTEMPT_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(2);

        // The next unattended turn releases again once it settles.
        await stream(2 * IDLE_TRIM_CHECK_MS);
        await vi.advanceTimersByTimeAsync(LOCAL_TRIM_ACTIVITY_QUIET_MS + IDLE_TRIM_CHECK_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(3);
        expect(trimCalls()).toBe(1);
      } finally {
        unregister();
      }
    });

    it('enforces LOCAL_TRIM_MAX_WAIT_MS under sustained streaming without issuing the forced GC RPC', async () => {
      const modes: string[] = [];
      const unregister = registerIdleCacheTrimmer((mode) => {
        modes.push(mode);
      });
      try {
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        expect(modes).toEqual(['idle']);
        expect(trimCalls()).toBe(1);

        // Continuous background streaming past 2x max-wait: cold caches trim
        // periodically in 'idle' mode (no pane draining) while GC RPC stays quiet.
        await stream(2 * LOCAL_TRIM_MAX_WAIT_MS + 2 * IDLE_TRIM_CHECK_MS);
        expect(modes).toEqual(['idle', 'idle', 'idle']);
        expect(trimCalls()).toBe(1);
      } finally {
        unregister();
      }
    });

    it('does not trigger max-wait trim under continuous non-streaming pointermove input', async () => {
      const modes: string[] = [];
      const unregister = registerIdleCacheTrimmer((mode) => {
        modes.push(mode);
      });
      try {
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        expect(modes).toEqual(['idle']);
        expect(trimCalls()).toBe(1);

        // Continuous pointermove without any streamed frames waits for input quiet.
        for (let elapsed = 0; elapsed < LOCAL_TRIM_MAX_WAIT_MS + 2 * IDLE_TRIM_CHECK_MS; elapsed += IDLE_TRIM_CHECK_MS) {
          window.dispatchEvent(new Event('pointermove'));
          await vi.advanceTimersByTimeAsync(IDLE_TRIM_CHECK_MS);
        }
        expect(modes).toEqual(['idle']);
        expect(trimCalls()).toBe(1);

        // Once sustained streaming ALSO runs under continuous pointermove, max-wait trims.
        for (let elapsed = 0; elapsed < LOCAL_TRIM_MAX_WAIT_MS + 2 * IDLE_TRIM_CHECK_MS; elapsed += IDLE_TRIM_CHECK_MS) {
          noteCacheActivity();
          window.dispatchEvent(new Event('pointermove'));
          await vi.advanceTimersByTimeAsync(IDLE_TRIM_CHECK_MS);
        }
        expect(modes).toEqual(['idle', 'idle']);
        expect(trimCalls()).toBe(1);
      } finally {
        unregister();
      }
    });

    it('bypasses LOCAL_TRIM_COOLDOWN_MS so a GC request always releases caches right ahead of it', async () => {
      const order: string[] = [];
      setBindingMock('RequestWebviewMemoryTrim', () => {
        order.push('rpc');
        return Promise.resolve('requested');
      });
      const unregister = registerIdleCacheTrimmer(() => {
        order.push('trim');
      });
      try {
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        expect(order).toEqual(['trim', 'rpc']);

        // Stream 275s (t=15s -> 290s): max-wait trims land at t=140s and t=265s.
        await stream(275_000);
        expect(order).toEqual(['trim', 'rpc', 'trim', 'trim']);
        // Turn stops at t=290s; 25s later (t=315s), the 300s GC floor is reached
        // while only 50s (< LOCAL_TRIM_COOLDOWN_MS) have elapsed since the t=265s
        // max-wait trim. The GC leg still releases cold caches right before the RPC.
        await vi.advanceTimersByTimeAsync(25_000);
        expect(order).toEqual(['trim', 'rpc', 'trim', 'trim', 'trim', 'rpc']);
      } finally {
        unregister();
      }
    });

    it('uses busy mode on max-wait trim while a pane is actively draining its reveal', async () => {
      setBindingMock('RequestWebviewMemoryTrim', () => Promise.resolve('unsupported'));
      const modes: string[] = [];
      const unregister = registerIdleCacheTrimmer((mode) => {
        modes.push(mode);
      });
      try {
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        expect(modes).toEqual(['idle']);

        drainingPanes = 1;
        await stream(LOCAL_TRIM_MAX_WAIT_MS + 2 * IDLE_TRIM_CHECK_MS);
        expect(modes).toEqual(['idle', 'busy']);
        expect(trimCalls()).toBe(1);
      } finally {
        unregister();
      }
    });

    it('a short turn inside the cooldown releases when the cooldown ends', async () => {
      setBindingMock('RequestWebviewMemoryTrim', () => Promise.resolve('unsupported'));
      const cacheTrimmer = vi.fn();
      const unregister = registerIdleCacheTrimmer(cacheTrimmer);
      try {
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(1);
        noteCacheActivity();
        // Quiet comes before the cooldown ends; the release waits for it.
        await vi.advanceTimersByTimeAsync(LOCAL_TRIM_ACTIVITY_QUIET_MS + IDLE_TRIM_CHECK_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(1);
        await vi.advanceTimersByTimeAsync(LOCAL_TRIM_COOLDOWN_MS - LOCAL_TRIM_ACTIVITY_QUIET_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(2);
      } finally {
        unregister();
      }
    });

    it('a draining pane holds the release', async () => {
      setBindingMock('RequestWebviewMemoryTrim', () => Promise.resolve('unsupported'));
      const cacheTrimmer = vi.fn();
      const unregister = registerIdleCacheTrimmer(cacheTrimmer);
      try {
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        await stream(LOCAL_TRIM_COOLDOWN_MS);
        drainingPanes = 1;
        await vi.advanceTimersByTimeAsync(2 * LOCAL_TRIM_ACTIVITY_QUIET_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(1);
        drainingPanes = 0;
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_CHECK_MS);
        expect(cacheTrimmer).toHaveBeenCalledTimes(2);
      } finally {
        unregister();
      }
    });

    it('a hidden page does not trim while idle, and enforces LOCAL_TRIM_MAX_WAIT_MS in hidden mode while streaming without reveal probing or GC RPC', async () => {
      const modes: string[] = [];
      const unregister = registerIdleCacheTrimmer((mode) => {
        modes.push(mode);
      });
      const visibility = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
      try {
        stop = startIdleMemoryTrim();

        // Hidden with no streamed activity: nothing runs (visibilitychange already trimmed).
        await vi.advanceTimersByTimeAsync(2 * LOCAL_TRIM_MAX_WAIT_MS);
        expect(modes).toEqual([]);
        expect(drainProbeCalls).toBe(0);
        expect(trimCalls()).toBe(0);

        // Stream for less than max-wait: still no trim yet.
        await stream(LOCAL_TRIM_COOLDOWN_MS);
        expect(modes).toEqual([]);

        // Cross LOCAL_TRIM_MAX_WAIT_MS: local hidden trim fires once, resets
        // streamDirtySinceAt, and never calls revealDrainStats or the GC RPC.
        await vi.advanceTimersByTimeAsync(LOCAL_TRIM_MAX_WAIT_MS - LOCAL_TRIM_COOLDOWN_MS + IDLE_TRIM_CHECK_MS);
        expect(modes).toEqual(['hidden']);
        expect(drainProbeCalls).toBe(0);
        expect(trimCalls()).toBe(0);

        // Remaining idle while hidden does not re-trim once streamDirtySinceAt cleared.
        await vi.advanceTimersByTimeAsync(2 * LOCAL_TRIM_MAX_WAIT_MS);
        expect(modes).toEqual(['hidden']);
        expect(drainProbeCalls).toBe(0);
        expect(trimCalls()).toBe(0);

        // Sustained hidden streaming keeps trimming periodically at max-wait intervals.
        await stream(2 * LOCAL_TRIM_MAX_WAIT_MS + 2 * IDLE_TRIM_CHECK_MS);
        expect(modes).toEqual(['hidden', 'hidden', 'hidden']);
        expect(drainProbeCalls).toBe(0);
        expect(trimCalls()).toBe(0);
      } finally {
        visibility.mockRestore();
        unregister();
      }
    });

    it('with the GC leg on, requests ~10s after the last frame and releases right before it', async () => {
      const order: string[] = [];
      setBindingMock('RequestWebviewMemoryTrim', () => {
        order.push('rpc');
        return Promise.resolve('requested');
      });
      const unregister = registerIdleCacheTrimmer(() => {
        order.push('trim');
      });
      try {
        stop = startIdleMemoryTrim();
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        expect(order).toEqual(['trim', 'rpc']);

        // A turn streams past the request floor: no GC request mid-stream,
        // while the max-wait ceiling trims cold caches twice at 120s intervals.
        await stream(IDLE_TRIM_REATTEMPT_MS + IDLE_TRIM_CHECK_MS);
        expect(order).toEqual(['trim', 'rpc', 'trim', 'trim']);

        // The turn ends: the request lands in the first window the input
        // threshold calls quiet, well inside the half-minute release gate,
        // with a fresh cache release ahead of it.
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS);
        expect(order).toEqual(['trim', 'rpc', 'trim', 'trim', 'trim', 'rpc']);
        expect(IDLE_TRIM_THRESHOLD_MS + IDLE_TRIM_CHECK_MS).toBeLessThan(LOCAL_TRIM_ACTIVITY_QUIET_MS);

        // The request keeps its five-minute floor while the release, with
        // nothing new to release, stays put.
        await vi.advanceTimersByTimeAsync(IDLE_TRIM_REATTEMPT_MS - 2 * IDLE_TRIM_CHECK_MS);
        expect(order).toEqual(['trim', 'rpc', 'trim', 'trim', 'trim', 'rpc']);
        await vi.advanceTimersByTimeAsync(2 * IDLE_TRIM_CHECK_MS);
        expect(order).toEqual(['trim', 'rpc', 'trim', 'trim', 'trim', 'rpc', 'rpc']);
      } finally {
        unregister();
      }
    });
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
