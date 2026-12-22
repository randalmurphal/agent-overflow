import generatedAPI from '../../../bindings/agent-overflow/app.ts?raw';
import { beforeEach, expect, it } from 'vitest';
import { __resetEntityIndexForTest, captureThreadMetadataRead, currentThreadRow, forgetBackendEntities, forgetProject, forgetProjectWorkflowItems, forgetTerminal, noteProject, noteRowsFromCall, noteTerminal, noteThread, noteWorkflowItem, onThreadOwnershipChanged, resolveThreadBackend, projectBackend, terminalBackend, threadBackend, workflowItemBackend } from './entityIndex';

beforeEach(__resetEntityIndexForTest);

it.each([false, true])('keeps the new owner regardless of catalog order (reverse %s)', (reverse) => {
  const catalogs = [{ backend: 'old', epoch: 0 }, { backend: 'new', epoch: 1 }];
  if (reverse) catalogs.reverse();
  for (const { backend, epoch } of catalogs) noteRowsFromCall(1090132042, [{ id: 'thread', ownershipEpoch: epoch }], backend);
  expect(resolveThreadBackend('thread')).toBe('new');
  expect(currentThreadRow({ id: 'thread', ownershipEpoch: 0 }, 'old')).toBe(false);
  expect(currentThreadRow({ id: 'thread', ownershipEpoch: 1 }, 'new')).toBe(true);
  expect(noteThread('thread', 'old')).toBe(false);
  expect(noteThread('thread', 'old', 0)).toBe(false);
  expect(forgetBackendEntities('old').threadIds).toEqual([]);
  expect(threadBackend('thread')).toBe('new');
});

it('accepts a returning conversation and rejects late frames from each former owner', () => {
  noteThread('thread', 'mac', 0);
  noteThread('thread', 'gpu', 1);
  noteThread('thread', 'mac', 2);
  expect(noteThread('thread', 'gpu', 1)).toBe(false);
  expect(noteThread('thread', 'mac', 0)).toBe(false);
  expect(resolveThreadBackend('thread')).toBe('mac');
});

it('refuses conflicting claims instead of choosing an execution host by arrival order', () => {
  noteThread('thread', 'mac', 3);
  expect(noteThread('thread', 'gpu', 3)).toBe(false);
  expect(() => resolveThreadBackend('thread')).toThrow('Two computers claim');
  expect(currentThreadRow({ id: 'thread', ownershipEpoch: 3 }, 'mac')).toBe(false);
  expect(currentThreadRow({ id: 'thread', ownershipEpoch: 3 }, 'gpu')).toBe(false);
  noteThread('thread', 'mac', 3);
  expect(() => resolveThreadBackend('thread')).toThrow('Two computers claim');
  noteThread('thread', 'gpu', 4);
  expect(resolveThreadBackend('thread')).toBe('gpu');
});

// A computer attached twice (a legacy slot beside its paired entry) claims its
// own threads under both keys. Detaching one leaves the other the sole owner.
it('hands a contested conversation to the claimant that remains attached', () => {
  const handedOver: string[] = [];
  const stop = onThreadOwnershipChanged((id, previous) => handedOver.push(`${id}:${previous}:${threadBackend(id)}`));
  try {
    noteThread('rival-leaves', 'canonical', 0);
    noteThread('rival-leaves', 'slot', 0);
    noteThread('owner-leaves', 'slot', 0);
    noteThread('owner-leaves', 'canonical', 0);
    noteThread('slot-only', 'slot', 0);
    expect(() => resolveThreadBackend('rival-leaves')).toThrow('Two computers claim');
    expect(() => resolveThreadBackend('owner-leaves')).toThrow('Two computers claim');

    expect(forgetBackendEntities('slot').threadIds).toEqual(['slot-only']);

    expect(resolveThreadBackend('rival-leaves')).toBe('canonical');
    expect(resolveThreadBackend('owner-leaves')).toBe('canonical');
    expect(noteThread('owner-leaves', 'canonical', 0)).toBe(true);
    expect(currentThreadRow({ id: 'owner-leaves', ownershipEpoch: 0 }, 'canonical')).toBe(true);
    expect(handedOver).toEqual(['owner-leaves:slot:canonical']);
  } finally { stop(); }
});

it('accepts the remaining claimant\'s in-flight list once the contest ends', () => {
  const read = captureThreadMetadataRead(1090132042, 'canonical')!;
  try {
    noteThread('thread', 'canonical', 0);
    noteThread('thread', 'slot', 0);
    forgetBackendEntities('slot');
    expect(() => read.verify([{ id: 'thread', ownershipEpoch: 0 }])).not.toThrow();
  } finally { read.release(); }
});

it('keeps a conversation contested while two claimants remain', () => {
  noteThread('thread', 'mac', 1);
  noteThread('thread', 'gpu', 1);
  noteThread('thread', 'nas', 1);
  forgetBackendEntities('mac');
  expect(() => resolveThreadBackend('thread')).toThrow('Two computers claim');
  forgetBackendEntities('nas');
  expect(resolveThreadBackend('thread')).toBe('gpu');
});

it('publishes the former computer before callers replace a moved row', () => {
  const origins: string[] = [];
  const stop = onThreadOwnershipChanged((id, previous) => origins.push(`${id}:${previous}:${threadBackend(id)}`));
  try {
    noteThread('thread', 'mac', 0);
    noteThread('thread', 'gpu', 1);
    noteThread('thread', 'mac', 0);
    noteThread('thread', 'mac', 2);
    expect(origins).toEqual(['thread:mac:gpu', 'thread:gpu:mac']);
  } finally { stop(); }
});

it.each([-1, 0.5, NaN, Infinity, Number.MAX_SAFE_INTEGER + 1, '2', null])('ignores invalid ownership epoch %s', (epoch) => {
  expect(noteThread('thread', 'gpu', epoch)).toBe(false);
  expect(threadBackend('thread')).toBeUndefined();
});

it('a search hint cannot undo a move; a stamped search result can teach its new owner', () => {
  noteThread('thread', 'mac', 0);
  noteRowsFromCall(3644945077, [{ threadId: 'thread', ownershipEpoch: 1 }], 'gpu');
  noteRowsFromCall(3644945077, [{ threadId: 'thread' }], 'mac');
  expect(resolveThreadBackend('thread')).toBe('gpu');
});

it('learns hidden workflow threads only from declared metadata, preserving a newer move', () => {
  noteThread('moved', 'gpu', 1);
  noteRowsFromCall(70120675, {
    item: { id: 'run', projectId: 'project', triageThreadId: 'triage' },
    phases: [{ threadId: 'phase' }], units: [{ threadId: 'moved' }],
    outputs: { threadId: 'output-is-not-an-owner' },
  }, 'mac');
  expect(threadBackend('triage')).toBe('mac');
  expect(threadBackend('phase')).toBe('mac');
  expect(threadBackend('moved')).toBe('gpu');
  expect(threadBackend('output-is-not-an-owner')).toBeUndefined();
  expect(forgetBackendEntities('mac').workflowItemIds).toEqual(['run']);
});

it.each([1090132042, 3307904322, 2451527188, 3644945077, 1098302047])('guards pending metadata %s including an unindexed archived conversation after forgetting its new owner', (method) => {
  const old = captureThreadMetadataRead(method, 'mac')!;
  const fresh = captureThreadMetadataRead(method, 'gpu')!;
  const shape = (epoch: number) => {
    const row = { id: 'thread', threadId: 'thread', ownershipEpoch: epoch };
    if (method === 1098302047) return row;
    if (method === 3307904322) return { status: 'delta', threads: [row] };
    return [row];
  };
  try {
    noteThread('thread', 'gpu', 1);
    forgetBackendEntities('gpu');
    expect(() => old.verify(shape(0))).toThrow('ownership changed');
    expect(() => old.verify(shape(2))).not.toThrow();
    expect(() => old.verify(method === 1098302047 ? null : method === 3307904322 ? { status: 'fresh', threads: [] } : [])).not.toThrow();
    expect(() => fresh.verify(shape(1))).toThrow('removed');
    expect(captureThreadMetadataRead(42, 'mac')).toBeUndefined();
  } finally { old.release(); fresh.release(); }
});

it('indexes SyncThreadsCatalog responses without waiting for events', () => {
  noteRowsFromCall(3307904322, { status: 'full', threads: [{ id: 'synced-thread', ownershipEpoch: 2 }] }, 'remote');
  expect(threadBackend('synced-thread')).toBe('remote');
});

// Every typed producer must publish ownership before its promise can resolve.
// Reading the generated API makes newly added create/fork paths join this test.
it('indexes every generated Thread and Project result without waiting for events', () => {
  const methods = [...generatedAPI.matchAll(/export function (\w+)\([^\n]*\): \$CancellablePromise<[^\n]*\.(Thread|Project)(\[\])?> \{\n[^}]*?ByID\((\d+)/g)];
  expect(methods.length).toBeGreaterThan(30);
  for (const [, name, kind, list, id] of methods) {
    const row = { id: name, ownershipEpoch: 0 };
    noteRowsFromCall(Number(id), list ? [row] : row, 'remote');
    expect(kind === 'Thread' ? threadBackend(name) : projectBackend(name), name).toBe('remote');
  }
  noteRowsFromCall(0, { id: 'unrelated', ownershipEpoch: 0 }, 'remote');
  expect(threadBackend('unrelated')).toBeUndefined();
});

it('fences pending workflow, run-map, and project list reads against mid-flight project deletion without keeping tombstones', () => {
  noteProject('p-deleted', 'mac');
  noteWorkflowItem('run-map-root', 'mac', 'p-deleted');
  const detailRead = captureThreadMetadataRead(70120675, 'mac')!;
  const runMapRead = captureThreadMetadataRead(4156752389, 'mac')!;
  const listRead = captureThreadMetadataRead(3037887964, 'mac')!;
  const projectsRead = captureThreadMetadataRead(2721360259, 'mac')!; // ListProjects
  try {
    forgetProjectWorkflowItems('p-deleted');
    forgetProject('p-deleted');
    noteRowsFromCall(70120675, {
      item: { id: 'run-deleted', projectId: 'p-deleted', triageThreadId: 't-triage' },
      phases: [{ threadId: 't-phase' }],
      units: [{ threadId: 't-unit' }],
    }, 'mac', detailRead.deletedProjects, detailRead.deletedWorkflowItems);
    noteRowsFromCall(4156752389, {
      rootItemId: 'run-map-root',
      runs: [
        { itemId: 'run-map-root', phases: [{ threadId: 't-map-root' }] },
        { itemId: 'run-map-child', units: [{ threadId: 't-map-child' }] },
      ],
    }, 'mac', runMapRead.deletedProjects, runMapRead.deletedWorkflowItems);
    noteRowsFromCall(3037887964, [
      { id: 'run-deleted-2', projectId: 'p-deleted' },
      { id: 'run-live', projectId: 'p-live' },
    ], 'mac', listRead.deletedProjects, listRead.deletedWorkflowItems);
    noteRowsFromCall(2721360259, [
      { id: 'p-deleted' },
      { id: 'p-live' },
    ], 'mac', projectsRead.deletedProjects, projectsRead.deletedWorkflowItems);
    expect(projectBackend('p-deleted')).toBeUndefined();
    expect(projectBackend('p-live')).toBe('mac');
    expect(workflowItemBackend('run-deleted')).toBeUndefined();
    expect(workflowItemBackend('run-map-root')).toBeUndefined();
    expect(workflowItemBackend('run-map-child')).toBeUndefined();
    expect(workflowItemBackend('run-deleted-2')).toBeUndefined();
    expect(threadBackend('t-triage')).toBeUndefined();
    expect(threadBackend('t-phase')).toBeUndefined();
    expect(threadBackend('t-unit')).toBeUndefined();
    expect(threadBackend('t-map-root')).toBeUndefined();
    expect(threadBackend('t-map-child')).toBeUndefined();
    expect(workflowItemBackend('run-live')).toBe('mac');
  } finally {
    detailRead.release();
    runMapRead.release();
    listRead.release();
    projectsRead.release();
  }
});

it('does not let a late mutation response reclaim a transferred conversation', () => {
  noteThread('thread', 'destination', 2);
  noteRowsFromCall(3140398729, { id: 'thread', ownershipEpoch: 1 }, 'source');
  expect(resolveThreadBackend('thread')).toBe('destination');
});

it('forgets a terminal only on its own computer\'s exit report', () => {
  noteTerminal('mac-terminal', 'mac');
  forgetTerminal('mac-terminal', 'gpu');
  expect(terminalBackend('mac-terminal')).toBe('mac');
  forgetTerminal('mac-terminal', 'mac');
  expect(terminalBackend('mac-terminal')).toBeUndefined();
});
