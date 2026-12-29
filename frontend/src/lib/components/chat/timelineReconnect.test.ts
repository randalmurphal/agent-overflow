import { afterEach, expect, it, vi } from 'vitest';
import type { ThreadPane } from '../../stores/thread.svelte';
import type { UseStickToBottomController } from '../../utils/scroll/types';
import type { TimelineVirtualizerHandle } from '../../utils/virtual/types';

const state = vi.hoisted(() => ({
  events: new Set<(backend: string, phase: 'start' | 'settle' | 'cancel') => void>(),
  catchingUp: new Set<string>(),
}));
vi.mock('../../stores/timelineCatchup', () => ({
  isBackendCatchingUp(backend: string) { return state.catchingUp.has(backend); },
  onBackendCatchup(fn: (backend: string, phase: 'start' | 'settle' | 'cancel') => void) {
    state.events.add(fn); return () => state.events.delete(fn);
  },
}));
vi.mock('../../stores/attachedBackends.svelte', () => ({ threadMachine: () => 'remote' }));

import { installTimelineReconnect } from './timelineReconnect';

const cleanups: Array<() => void> = [];
afterEach(() => {
  for (const cleanup of cleanups.splice(0)) cleanup();
  state.catchingUp.clear();
  vi.unstubAllGlobals();
});

function setup(opts: {
  decision?: 'none' | 'glide' | 'snap';
  holdForRowMeasurements?: (signal: AbortSignal) => Promise<void>;
} = {}) {
  const frames = new Map<number, FrameRequestCallback>();
  let nextFrame = 0;
  vi.stubGlobal('requestAnimationFrame', (fn: FrameRequestCallback) => {
    frames.set(++nextFrame, fn); return nextFrame;
  });
  vi.stubGlobal('cancelAnimationFrame', (id: number) => { frames.delete(id); });
  const recovery = { finish: vi.fn(() => opts.decision ?? 'glide'), cancel: vi.fn() };
  const beginReconnectRecovery = vi.fn(() => recovery);
  const reconcileRelease = vi.fn();
  const beginContentReconciliation = vi.fn(() => reconcileRelease);
  const snap = vi.fn();
  const revalidate = vi.fn();
  const onActiveChange = vi.fn();
  const onSnapMaskChange = vi.fn();
  const onSettled = vi.fn();
  const pane = { threadId: 'thread', timelineRevision: 1, snapSmoothersToReceived: snap };
  const cleanup = installTimelineReconnect({
    pane: pane as unknown as ThreadPane,
    threadId: 'thread',
    stick: { beginReconnectRecovery, beginContentReconciliation } as unknown as UseStickToBottomController,
    getList: () => ({
      revalidate,
      ...(opts.holdForRowMeasurements ? { holdForRowMeasurements: opts.holdForRowMeasurements } : {}),
    }) as unknown as TimelineVirtualizerHandle,
    onActiveChange,
    onSnapMaskChange,
    onSettled,
  });
  cleanups.push(cleanup);
  return {
    pane,
    frames,
    recovery,
    beginReconnectRecovery,
    beginContentReconciliation,
    reconcileRelease,
    snap,
    revalidate,
    onActiveChange,
    onSnapMaskChange,
    onSettled,
    cleanup,
  };
}
function emit(phase: 'start' | 'settle' | 'cancel', backend = 'remote') {
  if (phase === 'start') state.catchingUp.add(backend);
  else state.catchingUp.delete(backend);
  for (const fn of state.events) fn(backend, phase);
}
async function flush() {
  for (let i = 0; i < 6; i++) await Promise.resolve();
}

it('drains received text and measures after layout only for the owning backend', async () => {
  const f = setup();
  emit('start', 'other');
  expect(f.beginReconnectRecovery).not.toHaveBeenCalled();
  emit('start');
  expect(f.onActiveChange).toHaveBeenCalledWith(true);
  f.pane.timelineRevision = 2;
  emit('settle');
  expect(f.snap).toHaveBeenCalledOnce();
  expect(f.recovery.finish).not.toHaveBeenCalled();
  await flush();
  for (const fn of f.frames.values()) fn(0);
  expect(f.revalidate).toHaveBeenCalledOnce();
  await flush();
  expect(f.recovery.finish).toHaveBeenCalledOnce();
  expect(f.recovery.finish).toHaveBeenCalledWith({ hadChange: true });
  expect(f.onSnapMaskChange).not.toHaveBeenCalled();
  expect(f.reconcileRelease).toHaveBeenCalledOnce();
  expect(f.onActiveChange).toHaveBeenLastCalledWith(false);
  expect(f.onSettled).toHaveBeenCalledOnce();
});

it('detects content that arrived while hidden before the wake epoch opened', async () => {
  const f = setup();
  // Revision advances while the page is hidden, before visibilitychange opens the epoch.
  f.pane.timelineRevision = 5;
  emit('start');
  emit('settle');
  await flush();
  for (const fn of f.frames.values()) fn(0);
  await flush();
  expect(f.recovery.finish).toHaveBeenCalledWith({ hadChange: true });
});

it('joins an already-open catch-up epoch on mount', () => {
  state.catchingUp.add('remote');
  const f = setup();
  expect(f.beginReconnectRecovery).toHaveBeenCalledOnce();
  expect(f.onActiveChange).toHaveBeenCalledWith(true);
});

it('holds content reconciliation across post-snap row measurements', async () => {
  let resolveMeasure!: () => void;
  const holdForRowMeasurements = vi.fn(
    () => new Promise<void>((resolve) => { resolveMeasure = resolve; }),
  );
  const f = setup({ decision: 'snap', holdForRowMeasurements });
  emit('start');
  emit('settle');
  await flush();
  for (const fn of f.frames.values()) fn(0);
  await flush();
  expect(f.beginContentReconciliation).toHaveBeenCalledOnce();
  expect(f.recovery.finish).toHaveBeenCalledOnce();
  expect(f.onSnapMaskChange).toHaveBeenLastCalledWith(true);
  expect(holdForRowMeasurements).toHaveBeenCalledOnce();
  expect(f.reconcileRelease).not.toHaveBeenCalled();

  resolveMeasure();
  await flush();
  expect(f.onSnapMaskChange).toHaveBeenLastCalledWith(false);
  expect(f.reconcileRelease).toHaveBeenCalledOnce();
  expect(f.onSettled).toHaveBeenCalledOnce();
});

it.each(['disconnect', 'unmount'] as const)('cancels queued layout on %s', async (cause) => {
  const f = setup();
  emit('start');
  emit('settle');
  await flush();
  expect(f.frames.size).toBe(1);
  if (cause === 'disconnect') emit('cancel');
  else f.cleanup();
  expect(f.frames.size).toBe(0);
  await flush();
  expect(f.recovery.cancel).toHaveBeenCalledOnce();
  expect(f.recovery.finish).not.toHaveBeenCalled();
});

it('does not let a superseded post-snap measurement wait deactivate the next wake', async () => {
  let resolveFirstMeasure!: () => void;
  const holdForRowMeasurements = vi.fn(
    () => new Promise<void>((resolve) => { resolveFirstMeasure = resolve; }),
  );
  const f = setup({ decision: 'snap', holdForRowMeasurements });
  emit('start');
  emit('settle');
  await flush();
  for (const fn of f.frames.values()) fn(0);
  await flush();
  expect(holdForRowMeasurements).toHaveBeenCalledOnce();
  expect(f.reconcileRelease).not.toHaveBeenCalled();

  // A second wake starts while the first settle is awaiting post-snap RO measurements.
  const secondRecovery = { finish: vi.fn(() => 'none' as const), cancel: vi.fn() };
  const secondReconcileRelease = vi.fn();
  f.beginReconnectRecovery.mockReturnValue(secondRecovery);
  f.beginContentReconciliation.mockReturnValue(secondReconcileRelease);
  emit('start');
  expect(f.reconcileRelease).toHaveBeenCalledOnce();
  expect(f.onActiveChange).toHaveBeenLastCalledWith(true);

  // First measurement resolves late: must NOT clear active or call onSettled for the second wake.
  resolveFirstMeasure();
  await flush();
  expect(f.onActiveChange).toHaveBeenLastCalledWith(true);
  expect(secondReconcileRelease).not.toHaveBeenCalled();
  expect(f.onSettled).not.toHaveBeenCalled();
});
