import { afterEach, expect, it, vi } from 'vitest';
import { resetRegistry } from '../../test/resetRegistry';

vi.hoisted(() => { vi.resetModules(); });

const fixture = vi.hoisted(() => {
  function client() {
    const replay = new Set<(phase: 'start' | 'complete' | 'cancel', resumed: boolean) => void>();
    const status = new Set<(state: { status: string }) => void>();
    return {
      replay, status,
      onReplay(fn: (phase: 'start' | 'complete' | 'cancel', resumed: boolean) => void) {
        replay.add(fn); return () => replay.delete(fn);
      },
      onStatusChange(fn: (state: { status: string }) => void) {
        status.add(fn); fn({ status: 'connected' }); return () => status.delete(fn);
      },
    };
  }
  return { home: client(), remote: client() };
});
vi.mock('../transport/backends', () => ({
  attachedBackends: () => [{ id: '', client: fixture.home }, { id: 'remote', client: fixture.remote }],
  onBackendsChanged: () => () => {},
}));

import { awaitBackendReplay, holdBackendRecovery, isBackendRecovering, isBackendResyncing, onBackendRecovery, pendingBackendReplay } from './transportRecovery';
import { itemEventQueued, itemEventsSettled, resetItemEventSettlement } from './itemEventSettlement';

const offs: Array<() => void> = [];
afterEach(() => {
  resetItemEventSettlement();
  for (const off of offs.splice(0)) off();
  for (const client of [fixture.home, fixture.remote]) for (const fn of client.replay) fn('cancel', true);
});

it('finishes replay presentation after queued item mutations reach the panes', async () => {
  const events: string[] = [];
  offs.push(onBackendRecovery((id, phase) => events.push(`${id}:${phase}`)));
  replay(fixture.home, 'start');
  expect(isBackendRecovering('')).toBe(true);
  itemEventQueued();
  itemEventQueued();
  replay(fixture.home, 'complete');
  itemEventsSettled(1);
  await Promise.resolve();
  expect(events).toEqual([':start']);
  itemEventQueued(); // New live work must not extend the captured replay fence.
  itemEventsSettled(1);
  await Promise.resolve();
  expect(events).toEqual([':start', ':complete']);
  expect(isBackendRecovering('')).toBe(false);
});
function deferred() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => { resolve = done; });
  return { promise, resolve };
}
function replay(client: typeof fixture.home, phase: 'start' | 'complete' | 'cancel', resumed = true) {
  for (const fn of client.replay) fn(phase, resumed);
}

it('reports a resync only for a connection that replaced an earlier one', async () => {
  const events: string[] = [];
  offs.push(onBackendRecovery((id, phase) => events.push(`${id}:${phase}:${isBackendResyncing(id)}`)));
  replay(fixture.home, 'start', false);
  expect(isBackendRecovering('')).toBe(true);
  expect(isBackendResyncing('')).toBe(false);
  replay(fixture.home, 'complete', false);
  await vi.waitFor(() => expect(isBackendRecovering('')).toBe(false));
  replay(fixture.home, 'start', true);
  expect(isBackendResyncing('')).toBe(true);
  replay(fixture.home, 'complete', true);
  await vi.waitFor(() => expect(isBackendRecovering('')).toBe(false));
  expect(isBackendResyncing('')).toBe(false);
  expect(events).toEqual([':start:false', ':complete:false', ':start:true', ':complete:false']);
});

it('waits for gap snapshots and keeps unrelated backends independent', async () => {
  const events: string[] = [];
  offs.push(onBackendRecovery((id, phase) => events.push(`${id}:${phase}`)));
  const first = deferred();
  const second = deferred();
  replay(fixture.home, 'start');
  holdBackendRecovery('', first.promise);
  replay(fixture.home, 'complete');
  // A trailing resync arriving during the first read is part of recovery.
  holdBackendRecovery('', second.promise);
  replay(fixture.remote, 'start');
  replay(fixture.remote, 'complete');
  expect(events).toEqual([':start', 'remote:start', 'remote:complete']);
  first.resolve();
  await first.promise;
  expect(events).not.toContain(':complete');
  second.resolve();
  await vi.waitFor(() => expect(events.at(-1)).toBe(':complete'));
});

it('cancels pending snapshots on disconnect without completing a later recovery', async () => {
  const events: string[] = [];
  offs.push(onBackendRecovery((id, phase) => events.push(`${id}:${phase}`)));
  const pending = deferred();
  replay(fixture.home, 'start');
  holdBackendRecovery('', pending.promise);
  replay(fixture.home, 'complete');
  for (const fn of fixture.home.status) fn({ status: 'reconnecting' });
  replay(fixture.home, 'start');
  pending.resolve();
  await pending.promise;
  await Promise.resolve();
  expect(events).toEqual([':start', ':cancel', ':start']);
  replay(fixture.home, 'complete');
  expect(events.at(-1)).toBe(':complete');
});

it('releases the replay fence before waiting for the snapshots that joined it', async () => {
  replay(fixture.home, 'start');
  itemEventQueued();
  const snapshot = vi.fn();
  const read = pendingBackendReplay('')!.then(snapshot);
  holdBackendRecovery('', read);
  replay(fixture.home, 'complete');
  expect(snapshot).not.toHaveBeenCalled();
  itemEventsSettled(1);
  await read;
  await vi.waitFor(() => expect(isBackendRecovering('')).toBe(false));
  expect(snapshot).toHaveBeenCalledTimes(1);
});

it('rejects a cancelled replay fence without releasing a newer connection', async () => {
  replay(fixture.home, 'start');
  const old = pendingBackendReplay('')!;
  const rejected = expect(old).rejects.toThrow('connection changed');
  replay(fixture.home, 'start');
  await rejected;
  expect(pendingBackendReplay('')).not.toBe(old);
  expect(isBackendRecovering('')).toBe(true);
  replay(fixture.home, 'complete');
  expect(pendingBackendReplay('')).toBeUndefined();
});

it('awaitBackendReplay follows a superseding connection instead of failing', async () => {
  replay(fixture.home, 'start');
  let settled = false;
  const wait = awaitBackendReplay('')!.then(() => { settled = true; });
  // The old fence rejects; the read must now wait for the new connection's replay.
  replay(fixture.home, 'start');
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(settled).toBe(false);
  replay(fixture.home, 'complete');
  await wait;
  expect(settled).toBe(true);
});

it('awaitBackendReplay resolves after a disconnect so the read fails on its own transport', async () => {
  replay(fixture.home, 'start');
  const wait = awaitBackendReplay('');
  for (const fn of fixture.home.status) fn({ status: 'reconnecting' });
  await expect(wait).resolves.toBeUndefined();
  expect(pendingBackendReplay('')).toBeUndefined();
});

it('awaitBackendReplay is undefined while no replay is pending so idle reads leave synchronously', () => {
  expect(awaitBackendReplay('')).toBeUndefined();
  replay(fixture.home, 'start');
  expect(awaitBackendReplay('')).toBeInstanceOf(Promise);
  replay(fixture.home, 'complete');
  expect(awaitBackendReplay('')).toBeUndefined();
});

it('awaitBackendReplay settles when a reset ends the recovery it waits on', async () => {
  replay(fixture.home, 'start');
  let settled = false;
  void awaitBackendReplay('')!.then(() => { settled = true; });
  expect(await resetRegistry.reset()).toEqual([]); // as between two tests
  await vi.waitFor(() => expect(settled).toBe(true));
  expect(isBackendRecovering('')).toBe(false);
});
