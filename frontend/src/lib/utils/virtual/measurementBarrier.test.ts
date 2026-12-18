import { expect, it, vi } from 'vitest';
import { createMeasurementBarrier } from './measurementBarrier';

it('holds through retained and newly mounted measurements until geometry commits', async () => {
  const barrier = createMeasurementBarrier<string>();
  const done = vi.fn();
  const finished = barrier.request(new Set(['retained', 'removed']), new AbortController().signal).then(done);
  expect(barrier.measured('retained')).toBe(false);
  barrier.added('new');
  expect(barrier.ready).toBe(false);
  expect(barrier.removed('removed')).toBe(false);
  barrier.commit();
  await Promise.resolve();
  expect(done).not.toHaveBeenCalled();
  expect(barrier.measured('new')).toBe(true);
  expect(barrier.ready).toBe(true);
  await Promise.resolve();
  expect(done).not.toHaveBeenCalled();
  barrier.commit();
  await finished;
  expect(done).toHaveBeenCalledOnce();
  expect(barrier.ready).toBe(false);
});

it('cancels an obsolete request without releasing a newer request', async () => {
  const barrier = createMeasurementBarrier<string>();
  const first = new AbortController();
  const second = new AbortController();
  const old = barrier.request(new Set(['obsolete']), first.signal);
  const done = vi.fn();
  const next = barrier.request(new Set(['row']), second.signal).then(done);
  first.abort();
  await old;
  expect(barrier.measured('obsolete')).toBe(false);
  barrier.commit();
  await Promise.resolve();
  expect(done).not.toHaveBeenCalled();
  barrier.measured('row');
  barrier.commit();
  await next;
  expect(done).toHaveBeenCalledOnce();
  expect(barrier.ready).toBe(false);
});

it('drops cancelled state before reuse and releases requests on destruction', async () => {
  const barrier = createMeasurementBarrier<string>();
  const abort = new AbortController();
  const cancelled = barrier.request(new Set(['old']), abort.signal);
  abort.abort();
  await cancelled;
  const next = barrier.request(new Set(['new']), new AbortController().signal);
  expect(barrier.measured('new')).toBe(true);
  barrier.commit();
  await next;
  const live = new AbortController();
  const removed = vi.spyOn(live.signal, 'removeEventListener');
  const destroyed = barrier.request(new Set(['unmounted']), live.signal);
  barrier.cancel();
  await destroyed;
  expect(removed).toHaveBeenCalledWith('abort', expect.any(Function));
  expect(barrier.measured('unmounted')).toBe(false);
  expect(barrier.ready).toBe(false);
  barrier.cancel();
  const empty = barrier.request(new Set([]), new AbortController().signal);
  barrier.commit();
  await empty;
  await barrier.request(new Set(['ignored']), abort.signal);
});
