import { makeThread as makeBaseThread } from '../../test/helpers/chat';
import { describe, expect, it, vi } from 'vitest';
import {
  getThreads,
  getThreadLiveActivityAt,
  replaceAllThreads,
  prependThread,
  prependThreadReply,
  removeThread,
  updateThreadTitle,
  updateThreadModel,
  replaceThread,
  touchThreadActivity,
  clearThreadGroupMembership,
  dropThreadsForDetachedBackend,
} from './threads.svelte';
import { loadSidebarCatalogs } from './sidebarCatalogs';
import type { Thread } from '../types/models';
import { setBindingMock } from '../../test/mocks/bindings-app';
import {
  ensureAgentWakes,
  getAgentWakeRows,
} from './threadWakes.svelte';
import * as replicaSession from '../replica/session';
import { applyThreadDeleted } from './emptyDraftCleanup';
import { applyThreadUpdated } from './eventsThreadRows';
import { persistScope, readPersistedScope } from './reviewPaneScope';
import { threadRowFrameMark, threadRowFramedSince } from './threadRowFrames';

function makeFixtureThread(id: string, overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    projectId: undefined,
    id,
    title: `Thread ${id}`,
    workspacePath: '/tmp/ws',
    projectPath: '/tmp/ws',
    ...overrides,
  });
}

describe('threads store', () => {
  // A group delete leaves its members standalone on the backend; the
  // client's rows say the same, so a spawned member keeps its row as a
  // plain one.
  it('leaves the members of a deleted group standalone', async () => {
    setBindingMock('ListThreads', async () => [
      makeFixtureThread('member', { groupId: 'g1', placement: 'grouped', pinnedAt: 5 }),
      makeFixtureThread('other', { groupId: 'g2', placement: 'grouped' }),
    ]);
    await loadSidebarCatalogs();
    clearThreadGroupMembership('g1');
    expect(getThreads().map((t) => [t.id, t.groupId, t.placement, t.pinnedAt])).toEqual([
      ['member', undefined, 'standalone', undefined],
      ['other', 'g2', 'grouped', undefined],
    ]);
  });

  describe('loadSidebarCatalogs()', () => {
    it('replaces the store with the RPC result', async () => {
      const loaded = [makeFixtureThread('t1'), makeFixtureThread('t2')];
      setBindingMock('ListThreads', async () => loaded);
      await loadSidebarCatalogs();
      expect(getThreads().map((t) => t.id)).toEqual(['t1', 't2']);
    });

    it('leaves the store alone on failure', async () => {
      // Seed known state.
      setBindingMock('ListThreads', async () => [makeFixtureThread('keep')]);
      await loadSidebarCatalogs();
      expect(getThreads().map((t) => t.id)).toEqual(['keep']);

      // Failing RPC.
      setBindingMock('ListThreads', async () => { throw new Error('rpc down'); });
      const consoleErr = vi.spyOn(console, 'error').mockImplementation(() => {});
      await loadSidebarCatalogs();
      // Prior value preserved.
      expect(getThreads().map((t) => t.id)).toEqual(['keep']);
      consoleErr.mockRestore();
    });
  });

  describe('rows as values', () => {
    it('rejects a write into a stored row or into the list', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('t1'), makeFixtureThread('t2')]);
      await loadSidebarCatalogs();
      updateThreadTitle('t2', 'Renamed');
      const rows = getThreads() as Thread[];
      // Both a row a read committed and a row a mutation replaced.
      expect(() => { rows[0].title = 'written in place'; }).toThrow(TypeError);
      expect(() => { rows[1].title = 'written in place'; }).toThrow(TypeError);
      expect(() => { rows.push(makeFixtureThread('t3')); }).toThrow(TypeError);
      expect(getThreads().map((t) => t.title)).toEqual([makeFixtureThread('t1').title, 'Renamed']);
    });

    it('stores its own copy of a reactive row a pane hands over', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('t1')]);
      await loadSidebarCatalogs();
      const paneRow = $state(makeFixtureThread('draft'));

      prependThread(paneRow);
      expect(getThreads().map((t) => t.id)).toEqual(['draft', 't1']);
      expect(getThreads()[0]).not.toBe(paneRow);
      expect(getThreads()[0]).toEqual(makeFixtureThread('draft'));

      // The pane writing to its row does not reach the catalog's copy.
      paneRow.title = 'typed in the pane';
      expect(getThreads()[0].title).toBe(makeFixtureThread('draft').title);

      replaceThread(paneRow);
      expect(getThreads()[0]).not.toBe(paneRow);
      expect(getThreads()[0].title).toBe('typed in the pane');

      // Rows the store already holds keep their identity across a change.
      const kept = getThreads()[1];
      updateThreadTitle('draft', 'renamed');
      expect(getThreads()[1]).toBe(kept);
    });

    it('writes its catalog with a row cache, since its rows are values', async () => {
      const write = vi.spyOn(replicaSession, 'putReplicaTree').mockResolvedValue('written');
      setBindingMock('ListProjects', async () => []);
      setBindingMock('ListThreadGroups', async () => []);
      setBindingMock('ListThreads', async () => [makeFixtureThread('t1')]);
      await loadSidebarCatalogs();
      // The round answered all three catalogs, so the tree is written, with
      // the rows the thread store holds and its cache.
      await vi.waitFor(() => expect(write).toHaveBeenCalled());
      const threads = write.mock.calls[0][1].threads;
      expect(threads.rows).toEqual([makeFixtureThread('t1')]);
      expect(threads.cache).toBeInstanceOf(WeakMap);
      write.mockRestore();
    });

    it('keeps its own list when a caller hands over an array', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('t1'), makeFixtureThread('t2')]);
      await loadSidebarCatalogs();
      // Rows the store already holds, in the caller's array.
      const rows = [...getThreads()];
      replaceAllThreads(rows);
      expect(getThreads()).not.toBe(rows);
      expect(getThreads()[0]).toBe(rows[0]);

      // The caller's array stays the caller's: writable, and not the list.
      rows.pop();
      expect(getThreads().map((t) => t.id)).toEqual(['t1', 't2']);

      const empty: Thread[] = [];
      replaceAllThreads(empty);
      empty.push(makeFixtureThread('late'));
      expect(getThreads()).toEqual([]);
    });
  });

  describe('mutations', () => {
    it('prependThread puts new thread at the head', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('b'), makeFixtureThread('c')]);
      await loadSidebarCatalogs();
      prependThread(makeFixtureThread('a'));
      expect(getThreads().map((t) => t.id)).toEqual(['a', 'b', 'c']);
    });

    // A create's reply is read before its `listed` echo leaves, and a
    // later write's frame can land before the reply too.
    it('prependThreadReply keeps a frame that arrived during the call', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('b')]);
      await loadSidebarCatalogs();
      const mark = threadRowFrameMark();
      applyThreadUpdated({ action: 'listed', thread: makeFixtureThread('fresh', { title: 'Named meanwhile' }) });
      const held = prependThreadReply(makeFixtureThread('fresh'), mark);
      expect(held.title).toBe('Named meanwhile');
      expect(getThreads().map((t) => [t.id, t.title])).toEqual([['fresh', 'Named meanwhile'], ['b', 'Thread b']]);
      const later = threadRowFrameMark();
      expect(prependThreadReply(makeFixtureThread('fresh', { title: 'Reply' }), later).title).toBe('Reply');
    });

    it('prependThreadReply applies a ready fork answer over the preparing row a frame set', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('b')]);
      await loadSidebarCatalogs();
      const mark = threadRowFrameMark();
      applyThreadUpdated({ action: 'listed', thread: makeFixtureThread('fork', { forkPreparing: true }) });
      const applied = prependThreadReply(makeFixtureThread('fork', { sessionRef: 'ready-session' }), mark);
      expect(applied.forkPreparing ?? false).toBe(false);
      expect(applied.sessionRef).toBe('ready-session');
      expect(getThreads().map((t) => [t.id, t.forkPreparing ?? false])).toEqual([['fork', false], ['b', false]]);
    });

    it('removeThread drops the matching id and leaves others', async () => {
      setBindingMock('ListThreads', async () => [
        makeFixtureThread('a'),
        makeFixtureThread('b'),
        makeFixtureThread('c'),
      ]);
      await loadSidebarCatalogs();
      removeThread('b');
      expect(getThreads().map((t) => t.id)).toEqual(['a', 'c']);
    });

    it('removeThread on missing id is a no-op', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('a')]);
      await loadSidebarCatalogs();
      removeThread('missing');
      expect(getThreads().map((t) => t.id)).toEqual(['a']);
    });

    it('updateThreadModel replaces only the matching thread model', async () => {
      setBindingMock('ListThreads', async () => [
        makeFixtureThread('a', { model: 'sonnet' }),
        makeFixtureThread('b', { model: 'sonnet' }),
      ]);
      await loadSidebarCatalogs();
      updateThreadModel('b', 'opus');

      expect(getThreads().find((t) => t.id === 'a')?.model).toBe('sonnet');
      expect(getThreads().find((t) => t.id === 'b')?.model).toBe('opus');
    });

    it('replaceThread swaps the thread object wholesale', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('a', { title: 'old' })]);
      await loadSidebarCatalogs();
      replaceThread(makeFixtureThread('a', { title: 'new', model: 'gpt-5' }));

      const found = getThreads().find((t) => t.id === 'a');
      expect(found?.title).toBe('new');
      expect(found?.model).toBe('gpt-5');
    });

    it('replaceThread is a no-op when id does not exist', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('a')]);
      await loadSidebarCatalogs();
      replaceThread(makeFixtureThread('missing', { title: 'x' }));
      expect(getThreads()).toHaveLength(1);
      expect(getThreads()[0].id).toBe('a');
    });

    it('touchThreadActivity bumps the live box and leaves the array signal silent', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('a', { updatedAt: 100 })]);
      await loadSidebarCatalogs();
      const before = getThreads();
      const rowBefore = before[0];

      const touched = touchThreadActivity('a', 500);

      expect(touched?.id).toBe('a');
      // Tripwire for the per-beat sidebar re-render class (2026-08-26):
      // an activity bump is a field patch and must NOT mint a new
      // threads array or row object — that identity churn is what made
      // every streaming flush reconcile the sidebar's animated
      // each-blocks (FLIP measure = forced layout per beat).
      expect(getThreads()).toBe(before);
      expect(getThreads()[0]).toBe(rowBefore);
      expect(getThreads()[0].updatedAt).toBe(100);
      expect(getThreadLiveActivityAt(rowBefore)).toBe(500);
    });

    it('touchThreadActivity ignores stale timestamps and missing threads', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('a', { updatedAt: 500 })]);
      await loadSidebarCatalogs();

      const stale = touchThreadActivity('a', 100);
      const missing = touchThreadActivity('missing', 900);
      const invalid = touchThreadActivity('a', Number.NaN);

      expect(stale?.updatedAt).toBe(500);
      expect(missing).toBeUndefined();
      expect(invalid).toBeUndefined();
      expect(getThreadLiveActivityAt(getThreads()[0])).toBe(500);
    });

    it('removeThread drops the live-activity box so a recycled id starts clean', async () => {
      setBindingMock('ListThreads', async () => [makeFixtureThread('a', { updatedAt: 100 })]);
      await loadSidebarCatalogs();
      touchThreadActivity('a', 900);
      removeThread('a');

      prependThread(makeFixtureThread('a', { updatedAt: 200 }));
      expect(getThreadLiveActivityAt(getThreads()[0])).toBe(200);
    });
  });
});

// A thread that stops being an assistant's current thread in the list takes
// its own state with it, whichever way it left.
describe('standing agent state on removal', () => {
  const agent = (promoted: boolean) => makeFixtureThread('agent', promoted ? { agentId: 'agent', placement: 'standalone' } : {});

  async function settle(): Promise<void> {
    for (let i = 0; i < 6; i += 1) await Promise.resolve();
  }

  async function primeAgentState(): Promise<void> {
    setBindingMock('ListThreadWakes', async () => ({
      rows: [{ id: 'l1', kind: 'loop', label: 'beat', state: 'armed' }], moreReminders: false,
    }));
    prependThread(agent(true));
    ensureAgentWakes('agent');
    await settle();
    expect(getAgentWakeRows('agent').length).toBe(1);
  }

  function expectCleared(): void {
    expect(getAgentWakeRows('agent')).toEqual([]);
  }

  it('is cleared when the agent is archived (removed from the list)', async () => {
    await primeAgentState();
    removeThread('agent');
    expectCleared();
  });

  it('is cleared when the agent is deleted (a list without it)', async () => {
    await primeAgentState();
    setBindingMock('ListThreads', async () => [makeFixtureThread('other')]);
    await loadSidebarCatalogs();
    expectCleared();
  });

  it("drops the old thread's state across a handoff", async () => {
    await primeAgentState();
    prependThread(makeFixtureThread('agent-next', { agentId: 'agent' }));
    replaceThread(makeFixtureThread('agent', { pastAgentId: 'agent', archived: true }));
    removeThread('agent');
    expectCleared();
  });

  it('holds one current thread per assistant while a handoff lists the new thread before the old one leaves', async () => {
    await primeAgentState();
    prependThread(makeFixtureThread('agent-next', { agentId: 'agent', createdAt: 5 }));
    const current = getThreads().filter((t) => t.agentId === 'agent');
    expect(current.map((t) => t.id)).toEqual(['agent-next']);
    // The old thread keeps its placement, as the handoff does.
    expect(getThreads().find((t) => t.id === 'agent')).toMatchObject({ agentId: undefined, pastAgentId: 'agent', placement: 'standalone' });
    // Two new rows of one assistant in one write: the newest is current.
    setBindingMock('ListThreads', async () => [
      makeFixtureThread('a', { agentId: 'other', createdAt: 1 }),
      makeFixtureThread('b', { agentId: 'other', createdAt: 2 }),
    ]);
    await loadSidebarCatalogs();
    expect(getThreads().filter((t) => t.agentId === 'other').map((t) => t.id)).toEqual(['b']);
  });

  it('is cleared when the row comes back without the mark', async () => {
    await primeAgentState();
    replaceThread(agent(false));
    expectCleared();
  });

  it("keeps the assistant's state when its computer detaches", async () => {
    await primeAgentState();
    dropThreadsForDetachedBackend(['agent']);
    expect(getThreads().some((t) => t.id === 'agent')).toBe(false);
    expect(getAgentWakeRows('agent').length).toBe(1);
  });

  it('preserves review scope and row-frame tracking on archive (unlisted) and clears both on delete', () => {
    const thread = makeFixtureThread('t-archive-vs-delete');
    prependThread(thread);
    persistScope(thread.id, 'branch', 'main');
    const mark = threadRowFrameMark();

    applyThreadUpdated({ action: 'unlisted', id: thread.id, thread: { ...thread, archived: true } });

    expect(getThreads().some((t) => t.id === thread.id)).toBe(false);
    expect(readPersistedScope(thread.id)).toEqual({ scope: 'branch', baseBranch: 'main' });
    expect(threadRowFramedSince(thread.id, mark)).toBe(true);

    applyThreadDeleted(thread.id);

    expect(readPersistedScope(thread.id)).toBeNull();
    expect(threadRowFramedSince(thread.id, mark)).toBe(false);
  });

  it('uses single-RTT haveDigest + knownDigests for fresh and delta with orderedIds and falls back to full when an orderedId is missing', async () => {
    const { setBackendIdentityFromBootstrap } = await import('../transport/backendIdentity');
    setBackendIdentityFromBootstrap('backend-sync-test', 'gen-sync-1');
    const row1 = makeFixtureThread('t-fresh-1');
    const row2 = makeFixtureThread('t-fresh-2');
    const row3 = makeFixtureThread('t-fresh-3');
    const row2Renamed = { ...row2, title: 'Renamed', updatedAt: row2.updatedAt + 100 };
    setBindingMock('ListProjects', async () => []);
    setBindingMock('ListThreadGroups', async () => []);
    let mode: 'full' | 'fresh' | 'delta' | 'missing-id' = 'full';
    const sync = setBindingMock('SyncThreadsCatalog', async (req: { haveDigest?: string; knownDigests?: Record<string, string> }) => {
      if (mode === 'fresh' && req.haveDigest && req.knownDigests?.['t-fresh-1'] === 'h1') {
        return { status: 'fresh' };
      }
      if (mode === 'delta') {
        return {
          status: 'delta',
          threads: [row2Renamed],
          rowDigests: { 't-fresh-2': 'h2b' },
          // Server reordered row2 ahead of row1 and omitted deleted row3.
          orderedIds: ['t-fresh-2', 't-fresh-1'],
        };
      }
      if (mode === 'missing-id' && Object.keys(req.knownDigests ?? {}).length > 0) {
        return {
          status: 'delta',
          threads: [],
          rowDigests: {},
          orderedIds: ['t-fresh-2', 'never-held'],
        };
      }
      return {
        status: 'full',
        threads: [row1, row2, row3],
        rowDigests: { 't-fresh-1': 'h1', 't-fresh-2': 'h2', 't-fresh-3': 'h3' },
      };
    });

    await loadSidebarCatalogs();
    expect(sync).toHaveBeenLastCalledWith({ haveDigest: '', knownDigests: {} });
    expect(getThreads().map((t) => t.id)).toEqual(['t-fresh-1', 't-fresh-2', 't-fresh-3']);

    // Single-RTT fresh sends computed FNV-1a haveDigest alongside per-row knownDigests.
    // Pinned literal matches internal/app/app_wire_budget_test.go (`catalogOrderDigest`).
    mode = 'fresh';
    await loadSidebarCatalogs();
    const freshReq = sync.mock.calls.at(-1)![0] as { haveDigest: string; knownDigests: Record<string, string> };
    expect(freshReq.haveDigest).toBe('2f55d2251a27eaa7');
    expect(freshReq.knownDigests).toEqual({ 't-fresh-1': 'h1', 't-fresh-2': 'h2', 't-fresh-3': 'h3' });
    expect(getThreads().map((t) => t.id)).toEqual(['t-fresh-1', 't-fresh-2', 't-fresh-3']);

    // Single-RTT delta preserves exact server orderedIds and drops deleted row3 without a second round trip.
    const callsBeforeDelta = sync.mock.calls.length;
    mode = 'delta';
    await loadSidebarCatalogs();
    expect(sync.mock.calls.length).toBe(callsBeforeDelta + 1);
    expect(getThreads().map((t) => t.id)).toEqual(['t-fresh-2', 't-fresh-1']);
    expect(getThreads().find((t) => t.id === 't-fresh-2')?.title).toBe('Renamed');

    // Missing ID in delta orderedIds triggers one clean unconditional full fallback.
    const callsBeforeMissing = sync.mock.calls.length;
    mode = 'missing-id';
    await loadSidebarCatalogs();
    expect(sync.mock.calls.length).toBe(callsBeforeMissing + 2);
    expect(sync.mock.calls.at(-1)![0]).toEqual({ haveDigest: '', knownDigests: {} });
    expect(getThreads().map((t) => t.id)).toEqual(['t-fresh-1', 't-fresh-2', 't-fresh-3']);
  });

  it('handles 0 -> 35 growth without probing haveDigest and rejects unexpected status without wiping rows', async () => {
    const { setBackendIdentityFromBootstrap } = await import('../transport/backendIdentity');
    setBackendIdentityFromBootstrap('backend-empty-grow', 'gen-grow-1');
    setBindingMock('ListProjects', async () => []);
    setBindingMock('ListThreadGroups', async () => []);

    const many = Array.from({ length: 35 }, (_, i) => makeFixtureThread(`t-grow-${i}`));
    const manyDigests: Record<string, string> = {};
    for (const row of many) manyDigests[row.id] = `h-${row.id}`;

    let serverRows: Thread[] = [];
    let serverDigests: Record<string, string> = {};
    const calls: Array<{ haveDigest?: string; knownDigests?: Record<string, string> }> = [];
    setBindingMock('SyncThreadsCatalog', async (req: { haveDigest?: string; knownDigests?: Record<string, string> }) => {
      calls.push({ haveDigest: req.haveDigest, knownDigests: { ...req.knownDigests } });
      if (req.haveDigest && serverRows.length === 35 && Object.keys(req.knownDigests ?? {}).length === 35) {
        return { status: 'fresh' };
      }
      // Match Go json:",omitempty" serialization: empty slices/maps are omitted on the wire.
      return serverRows.length > 0
        ? { status: 'full', threads: serverRows, rowDigests: serverDigests }
        : { status: 'full' };
    });

    // Start with empty catalog.
    await loadSidebarCatalogs();
    expect(getThreads()).toEqual([]);

    // 35 threads added elsewhere -> empty cache sends empty haveDigest and receives full catalog.
    serverRows = many;
    serverDigests = manyDigests;
    await loadSidebarCatalogs();
    expect(getThreads().map((t) => t.id)).toEqual(many.map((t) => t.id));
    expect(calls.at(-1)).toEqual({ haveDigest: '', knownDigests: {} });

    // Next sync sends computed haveDigest + all 35 row digests and receives fresh.
    await loadSidebarCatalogs();
    expect(calls.at(-1)?.haveDigest).toMatch(/^[0-9a-f]{16}$/);
    expect(Object.keys(calls.at(-1)?.knownDigests ?? {})).toHaveLength(35);
    expect(getThreads()).toHaveLength(35);

    // Unexpected non-full status must throw instead of publishing [].
    setBindingMock('SyncThreadsCatalog', async () => ({ status: 'unexpected' }));
    await loadSidebarCatalogs();
    expect(getThreads()).toHaveLength(35);
  });

  it('isolates overlapping rounds via WeakMap row identity and filters actively migrated rows', async () => {
    const { setBackendIdentityFromBootstrap } = await import('../transport/backendIdentity');
    const { noteThread, threadBackend } = await import('../transport/entityIndex');
    setBackendIdentityFromBootstrap('backend-overlap', 'gen-ov-1');
    const rowA1 = makeFixtureThread('t-ov-1', { title: 'Round A1' });
    const rowA2 = makeFixtureThread('t-ov-2', { title: 'Round A2' });
    const rowB1 = makeFixtureThread('t-ov-1', { title: 'Round B1' });
    const rowB2 = makeFixtureThread('t-ov-2', { title: 'Round B2' });

    let releaseThreadsA!: () => void;
    let releaseGroupsB!: () => void;
    let syncCall = 0;
    let groupCall = 0;
    setBindingMock('ListProjects', async () => []);
    setBindingMock('ListThreadGroups', async () => {
      groupCall += 1;
      if (groupCall === 2) await new Promise<void>((r) => { releaseGroupsB = r; });
      return [];
    });
    const observedKnown: Record<string, string>[] = [];
    setBindingMock('SyncThreadsCatalog', async (req: { haveDigest?: string; knownDigests?: Record<string, string> }) => {
      syncCall += 1;
      if (syncCall === 1) {
        await new Promise<void>((r) => { releaseThreadsA = r; });
        return {
          status: 'full',
          threads: [rowA1, rowA2],
          rowDigests: { 't-ov-1': 'hA1', 't-ov-2': 'hA2' },
        };
      }
      if (syncCall === 2) {
        return {
          status: 'full',
          threads: [rowB2, rowB1],
          rowDigests: { 't-ov-2': 'hB2', 't-ov-1': 'hB1' },
        };
      }
      observedKnown.push({ ...req.knownDigests });
      return { status: 'fresh' };
    });

    // Start slow round A, then supersede with round B whose groups are held.
    const roundA = loadSidebarCatalogs();
    await Promise.resolve();
    const roundB = loadSidebarCatalogs();
    await vi.waitFor(() => expect(releaseGroupsB).toBeTypeOf('function'));
    // Release slow round A while round B's groups are STILL held.
    releaseThreadsA();
    await roundA;
    // Now release round B's groups.
    releaseGroupsB();
    await roundB;

    expect(getThreads().map((t) => `${t.id}:${t.title}`)).toEqual(['t-ov-2:Round B2', 't-ov-1:Round B1']);
    // Next sync MUST advertise round B's row digests (never overwritten by slow round A).
    await loadSidebarCatalogs();
    expect(observedKnown).toEqual([{ 't-ov-2': 'hB2', 't-ov-1': 'hB1' }]);
    expect(getThreads().map((t) => `${t.id}:${t.title}`)).toEqual(['t-ov-2:Round B2', 't-ov-1:Round B1']);

    // An active migration to a paired computer keeps HOME's older-epoch row out of the committed list.
    noteThread('t-ov-2', 'gpu-active', 1);
    await loadSidebarCatalogs();
    expect(threadBackend('t-ov-2')).toBe('gpu-active');
    expect(getThreads().map((t) => t.id)).toEqual(['t-ov-1']);
  });

  it('retains untouched per-row digests across local mutations and overrides so reload takes delta and restores server truth', async () => {
    const { installFakeIndexedDB } = await import('../../test/helpers/fakeIndexedDB');
    installFakeIndexedDB();
    const { setBackendIdentityFromBootstrap } = await import('../transport/backendIdentity');
    const { initReplica, getReplicaThreadsSync, __resetReplicaForTest, __replicaSweepForTest } = await import('../replica/session');
    const { updateThreadReadState } = await import('./threads.svelte');
    const { wireComputerCatalogWriter } = await import('./computerCatalogWriter');
    const { wireProjects } = await import('./projects.svelte');
    const { wireThreadGroups } = await import('./threadGroups.svelte');
    const { wireThreads } = await import('./threads.svelte');
    const { resetRegistry } = await import('../../test/resetRegistry');

    const identity = { backendId: 'backend-idb-n1', generation: 'gen-idb-n1', name: 'Mac' };
    await __replicaSweepForTest();
    setBackendIdentityFromBootstrap(identity.backendId, identity.generation);
    await initReplica(identity);
    const stopWriter = wireComputerCatalogWriter();
    const stopProjects = wireProjects();
    const stopGroups = wireThreadGroups();
    const stopThreads = wireThreads();
    const origVis = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    try {
      const t1 = makeFixtureThread('t-n1-1', { title: 'Keep Me', lastReadAt: 100 });
      const t2 = makeFixtureThread('t-n1-2', { title: 'Read Locally', lastReadAt: 100 });
      setBindingMock('ListProjects', async () => []);
      setBindingMock('ListThreadGroups', async () => []);
      setBindingMock('SyncThreadsCatalog', async () => ({
        status: 'full',
        threads: [t1, t2],
        rowDigests: { 't-n1-1': 'h-n1-1', 't-n1-2': 'h-n1-2' },
      }));

      await loadSidebarCatalogs();
      // Wait for initial tree write to land in IDB with both row digests.
      await vi.waitFor(async () => expect((await getReplicaThreadsSync(''))?.rowDigests).toEqual({ 't-n1-1': 'h-n1-1', 't-n1-2': 'h-n1-2' }));

      // Locally mark t2 read (simulating user opening a thread whose read write did not persist on server).
      updateThreadReadState('t-n1-2', { lastReadAt: 9999 });
      // Flush debounced catalog write via visibilitychange -> hidden.
      Object.defineProperty(document, 'visibilityState', { value: 'hidden', configurable: true });
      document.dispatchEvent(new Event('visibilitychange'));

      // Locally mutated t2 drops out of serverRowMeta while untouched t1 keeps its server rowDigest.
      await vi.waitFor(async () => {
        const persisted = await getReplicaThreadsSync('');
        expect(persisted?.rowDigests).toEqual({ 't-n1-1': 'h-n1-1' });
      });

      // Simulate full page reload: clear in-memory stores while keeping IndexedDB.
      await resetRegistry.resetModules(['src/lib/stores/threads.svelte.ts', 'src/lib/stores/sidebarCatalogs.ts']);
      __resetReplicaForTest();
      setBackendIdentityFromBootstrap(identity.backendId, identity.generation);
      await initReplica(identity);
      const stopReloadThreads = wireThreads();
      try {
        const reloadCalls: Array<{ haveDigest?: string; knownDigests?: Record<string, string> }> = [];
        setBindingMock('SyncThreadsCatalog', async (req: { haveDigest?: string; knownDigests?: Record<string, string> }) => {
          reloadCalls.push({ haveDigest: req.haveDigest, knownDigests: { ...req.knownDigests } });
          // Server sees t1 matches h-n1-1 and t2 was omitted -> ships ONLY authoritative server t2 (lastReadAt: 100)!
          return {
            status: 'delta',
            threads: [t2],
            rowDigests: { 't-n1-2': 'h-n1-2' },
            orderedIds: ['t-n1-1', 't-n1-2'],
          };
        });

        await loadSidebarCatalogs();
        expect(reloadCalls).toEqual([{ haveDigest: '', knownDigests: { 't-n1-1': 'h-n1-1' } }]);
        // Server truth restored for t2 (not stale local 9999!) and untouched t1 avoided re-download.
        expect(getThreads().find((t) => t.id === 't-n1-2')?.lastReadAt).toBe(100);
        expect(getThreads().find((t) => t.id === 't-n1-1')?.title).toBe('Keep Me');

        // Also verify partial delta succeeds without full fallback when a locally modified row
        // (omitted from knownDigests) was deleted server-side.
        replaceThread({ ...t2, lastReadAt: 8888 });
        document.dispatchEvent(new Event('visibilitychange'));
        await vi.waitFor(async () => {
          const persisted = await getReplicaThreadsSync('');
          expect(persisted?.rowDigests).toEqual({ 't-n1-1': 'h-n1-1' });
        });
        await resetRegistry.resetModules(['src/lib/stores/threads.svelte.ts', 'src/lib/stores/sidebarCatalogs.ts']);
        __resetReplicaForTest();
        setBackendIdentityFromBootstrap(identity.backendId, identity.generation);
        await initReplica(identity);
        const stopReload2 = wireThreads();
        try {
          const delCalls: Array<{ haveDigest?: string; knownDigests?: Record<string, string> }> = [];
          setBindingMock('SyncThreadsCatalog', async (req: { haveDigest?: string; knownDigests?: Record<string, string> }) => {
            delCalls.push({ haveDigest: req.haveDigest, knownDigests: { ...req.knownDigests } });
            return {
              status: 'delta',
              threads: [],
              rowDigests: {},
              orderedIds: ['t-n1-1'],
            };
          });
          await loadSidebarCatalogs();
          // Accepted delta directly without falling back to a second full RPC!
          expect(delCalls).toEqual([{ haveDigest: '', knownDigests: { 't-n1-1': 'h-n1-1' } }]);
          expect(getThreads().map((t) => t.id)).toEqual(['t-n1-1']);
        } finally {
          stopReload2();
        }
      } finally {
        stopReloadThreads();
      }
    } finally {
      if (origVis) Object.defineProperty(document, 'visibilityState', origVis);
      else delete (document as { visibilityState?: unknown }).visibilityState;
      stopWriter();
      stopProjects();
      stopGroups();
      stopThreads();
      await __replicaSweepForTest();
    }
  });

  it('does not resurrect a migrated thread after destination detach during either the RPC or held-groups phase for fresh and delta', async () => {
    const { setBackendIdentityFromBootstrap } = await import('../transport/backendIdentity');
    const { noteThread, forgetBackendEntities, threadBackend } = await import('../transport/entityIndex');
    const { wireThreads } = await import('./threads.svelte');
    setBackendIdentityFromBootstrap('backend-detach', 'gen-detach-1');
    const stopThreads = wireThreads();
    try {
      const keep = makeFixtureThread('t-stay', { title: 'Stay on home' });
      const moved = makeFixtureThread('t-move', { title: 'Will migrate' });

      const seedCatalog = async () => {
        setBindingMock('ListProjects', async () => []);
        setBindingMock('ListThreadGroups', async () => []);
        setBindingMock('SyncThreadsCatalog', async () => ({
          status: 'full',
          threads: [keep, moved],
          rowDigests: { 't-stay': 'h-stay', 't-move': 'h-move' },
        }));
        await loadSidebarCatalogs();
        expect(getThreads().map((t) => t.id)).toEqual(['t-stay', 't-move']);
      };

      for (const phase of ['rpc', 'groups'] as const) {
        for (const mode of ['fresh', 'delta'] as const) {
          await seedCatalog();
          let releaseSync!: (val: unknown) => void;
          let releaseGroups!: (val: unknown) => void;
          setBindingMock('SyncThreadsCatalog', () => new Promise((r) => { releaseSync = r; }));
          setBindingMock('ListThreadGroups', () => new Promise((r) => { releaseGroups = r; }));

          const round = loadSidebarCatalogs();
          await vi.waitFor(() => expect(releaseSync).toBeTypeOf('function'));
          await vi.waitFor(() => expect(releaseGroups).toBeTypeOf('function'));

          const reply = mode === 'fresh'
            ? { status: 'fresh' }
            : {
                status: 'delta',
                threads: [{ ...keep, title: `Updated ${phase}-${mode}` }],
                rowDigests: { 't-stay': `h-stay-${phase}-${mode}` },
                orderedIds: ['t-stay', 't-move'],
              };

          if (phase === 'rpc') {
            // Migrate t-move to GPU and detach GPU BEFORE SyncThreadsCatalog answers.
            noteThread('t-move', 'gpu-detach', 1);
            forgetBackendEntities('gpu-detach');
            expect(threadBackend('t-move')).toBeUndefined();
            releaseSync(reply);
            // Even while groups remain held (noteHeldOwners runs on the withheld thread
            // answer), journal replay must prevent t-move from being re-noted on HOME.
            await Promise.resolve();
            await Promise.resolve();
            expect(threadBackend('t-move')).toBeUndefined();
            releaseGroups([]);
          } else {
            // SyncThreadsCatalog answers first; migrate and detach GPU WHILE groups are still held.
            releaseSync(reply);
            await Promise.resolve();
            await Promise.resolve();
            noteThread('t-move', 'gpu-detach', 1);
            forgetBackendEntities('gpu-detach');
            expect(threadBackend('t-move')).toBeUndefined();
            releaseGroups([]);
          }

          await round;
          // Neither fresh nor delta may resurrect t-move on HOME after GPU detached
          // once the held groups settle and commit the round.
          await vi.waitFor(() => expect(getThreads().map((t) => t.id)).toEqual(['t-stay']));
          if (mode === 'delta') {
            expect(getThreads()[0]?.title).toBe(`Updated ${phase}-${mode}`);
          }
          expect(threadBackend('t-move')).toBeUndefined();
        }
      }
    } finally {
      stopThreads();
    }
  });

  it('syncs large complete catalogs in one round trip with haveDigest and knownDigests', async () => {
    const { setBackendIdentityFromBootstrap } = await import('../transport/backendIdentity');
    const { fnv1a64, formatFnv1a64 } = await import('../utils/fnv1a');
    setBackendIdentityFromBootstrap('backend-large-cat', 'gen-large-1');
    const rows = Array.from({ length: 70 }, (_, i) =>
      makeFixtureThread(`t-lg-${String(i).padStart(2, '0')}`, { title: `Large ${i}` }),
    );
    const digests: Record<string, string> = {};
    for (const row of rows) digests[row.id] = `d-${row.id}`;
    const expectedOrderDigest = formatFnv1a64(
      fnv1a64(rows.map((row) => `${row.id}:${digests[row.id]}\n`).join('')),
    );
    // Sanity-check parity with Go catalogOrderDigest literal (app_wire_budget_test.go).
    expect(fnv1a64('')).toEqual({ hi: 0xcbf29ce4, lo: 0x84222325 });
    expect(formatFnv1a64(fnv1a64('t1:d1\nt2:d2\n'))).toBe('9865131790c8fa4b');

    const calls: Array<{ haveDigest?: string; knownCount: number }> = [];
    let step = 0;
    setBindingMock('ListProjects', async () => []);
    setBindingMock('ListThreadGroups', async () => []);
    setBindingMock('SyncThreadsCatalog', async (req: { haveDigest?: string; knownDigests?: Record<string, string> }) => {
      calls.push({ haveDigest: req.haveDigest, knownCount: Object.keys(req.knownDigests ?? {}).length });
      step += 1;
      if (step === 1) {
        return { status: 'full', threads: rows, rowDigests: digests };
      }
      if (step === 2) {
        return { status: 'fresh' };
      }
      return {
        status: 'delta',
        threads: [{ ...rows[0], title: 'Changed 0' }],
        rowDigests: { [rows[0].id]: 'd-changed-0' },
        orderedIds: rows.map((r) => r.id),
      };
    });

    await loadSidebarCatalogs();
    expect(getThreads()).toHaveLength(70);

    // Warm unchanged sync hits fresh in 1 RTT.
    await loadSidebarCatalogs();
    expect(calls[1]).toEqual({ haveDigest: expectedOrderDigest, knownCount: 70 });

    // Changed sync receives delta directly in 1 RTT without a second probe round trip.
    await loadSidebarCatalogs();
    expect(calls[2]).toEqual({ haveDigest: expectedOrderDigest, knownCount: 70 });
    expect(calls).toHaveLength(3);
    expect(getThreads()[0]?.title).toBe('Changed 0');
  });

  it('admits same-backend higher-epoch catalog rows after an epoch-less hint or cached lower epoch through noteRowsFromCall', async () => {
    const { setBackendIdentityFromBootstrap } = await import('../transport/backendIdentity');
    const { noteThread, noteRowsFromCall, threadBackend } = await import('../transport/entityIndex');
    setBackendIdentityFromBootstrap('backend-same-ep', 'gen-ep-1');
    const SYNC_THREADS_CATALOG_ID = 3307904322;

    // Case 1: epoch-less hint (e.g. ListThreadLiveActivity) before SyncThreadsCatalog returns epoch 1.
    noteThread('t-same-ep', '');
    const rowEp1 = makeFixtureThread('t-same-ep', { title: 'Moved here once', ownershipEpoch: 1 });
    setBindingMock('ListProjects', async () => []);
    setBindingMock('ListThreadGroups', async () => []);
    setBindingMock('SyncThreadsCatalog', async () => {
      const reply = { status: 'full', threads: [rowEp1], rowDigests: { 't-same-ep': 'h-ep-1' } };
      // Mirror transport/runtime.ts calling noteRowsFromCall before resolving the RPC.
      noteRowsFromCall(SYNC_THREADS_CATALOG_ID, reply, '');
      return reply;
    });
    await loadSidebarCatalogs();
    expect(getThreads().map((t) => `${t.id}@${t.ownershipEpoch}`)).toEqual(['t-same-ep@1']);
    expect(threadBackend('t-same-ep')).toBe('');

    // Case 2: cached row at epoch 1 advances to epoch 3 on the same owner (moved away and back).
    const rowEp3 = makeFixtureThread('t-same-ep', { title: 'Moved back at 3', ownershipEpoch: 3 });
    setBindingMock('SyncThreadsCatalog', async () => {
      const reply = { status: 'full', threads: [rowEp3], rowDigests: { 't-same-ep': 'h-ep-3' } };
      noteRowsFromCall(SYNC_THREADS_CATALOG_ID, reply, '');
      return reply;
    });
    await loadSidebarCatalogs();
    expect(getThreads().map((t) => `${t.id}@${t.ownershipEpoch}:${t.title}`)).toEqual(['t-same-ep@3:Moved back at 3']);
    expect(threadBackend('t-same-ep')).toBe('');
  });

  it.each(['fresh', 'delta'] as const)('does not resurrect a cold IDB-only row after a first foreign claim and detach on %s', async (mode) => {
    const { installFakeIndexedDB } = await import('../../test/helpers/fakeIndexedDB');
    installFakeIndexedDB();
    const { setBackendIdentityFromBootstrap } = await import('../transport/backendIdentity');
    const { initReplica, getReplicaThreadsSync, __resetReplicaForTest, __replicaSweepForTest } = await import('../replica/session');
    const { wireComputerCatalogWriter } = await import('./computerCatalogWriter');
    const { wireProjects } = await import('./projects.svelte');
    const { wireThreadGroups } = await import('./threadGroups.svelte');
    const { wireThreads } = await import('./threads.svelte');
    const { resetRegistry } = await import('../../test/resetRegistry');

    const identity = { backendId: `backend-idb-cold-move-${mode}`, generation: `gen-idb-cm-${mode}`, name: 'Mac' };
    await __replicaSweepForTest();
    setBackendIdentityFromBootstrap(identity.backendId, identity.generation);
    await initReplica(identity);
    const stopWriter = wireComputerCatalogWriter();
    const stopProjects = wireProjects();
    const stopGroups = wireThreadGroups();
    const stopThreads = wireThreads();
    try {
      const stay = makeFixtureThread('t-cold-stay', { title: 'Stay' });
      const move = makeFixtureThread('t-cold-move', { title: 'Cold Moved' });
      const { noteThread, forgetBackendEntities, threadBackend } = await import('../transport/entityIndex');
      setBindingMock('ListProjects', async () => []);
      setBindingMock('ListThreadGroups', async () => []);
      setBindingMock('SyncThreadsCatalog', async () => ({
        status: 'full',
        threads: [stay, move],
        rowDigests: { 't-cold-stay': 'hc-stay', 't-cold-move': 'hc-move' },
      }));
      await loadSidebarCatalogs();
      await vi.waitFor(async () => expect((await getReplicaThreadsSync(''))?.rowDigests).toEqual({
        't-cold-stay': 'hc-stay', 't-cold-move': 'hc-move',
      }));

      // Cold reload: wipe in-memory stores AND entityIndex so t-cold-move has NO indexed source owner.
      await resetRegistry.resetModules([
        'src/lib/stores/threads.svelte.ts',
        'src/lib/stores/sidebarCatalogs.ts',
      ]);
      forgetBackendEntities('');
      __resetReplicaForTest();
      setBackendIdentityFromBootstrap(identity.backendId, identity.generation);
      await initReplica(identity);
      const reloadedThreads = await import('./threads.svelte');
      const reloadedCatalogs = await import('./sidebarCatalogs');

      expect(threadBackend('t-cold-move')).toBeUndefined();
      let releaseSync!: (val: unknown) => void;
      let releaseGroups!: (val: unknown) => void;
      setBindingMock('ListProjects', async () => []);
      setBindingMock('ListThreadGroups', () => new Promise((r) => { releaseGroups = r; }));
      setBindingMock('SyncThreadsCatalog', () => new Promise((r) => { releaseSync = r; }));

      const round = reloadedCatalogs.loadSidebarCatalogs();
      await vi.waitFor(() => expect(releaseSync).toBeTypeOf('function'));
      await vi.waitFor(() => expect(releaseGroups).toBeTypeOf('function'));

      // First-ever claim on gpu-cold (no prior source owner in entityIndex), then gpu-cold detaches.
      noteThread('t-cold-move', 'gpu-cold', 1);
      forgetBackendEntities('gpu-cold');
      expect(threadBackend('t-cold-move')).toBeUndefined();

      releaseSync(mode === 'fresh'
        ? { status: 'fresh' }
        : {
            status: 'delta',
            threads: [{ ...stay, title: `Updated-${mode}` }],
            rowDigests: { 't-cold-stay': `hc-stay-${mode}` },
            orderedIds: ['t-cold-stay', 't-cold-move'],
          });
      await Promise.resolve();
      await Promise.resolve();
      expect(threadBackend('t-cold-move')).toBeUndefined();
      releaseGroups([]);
      await round;

      await vi.waitFor(() => expect(reloadedThreads.getThreads().map((t) => t.id)).toEqual(['t-cold-stay']));
      expect(threadBackend('t-cold-move')).toBeUndefined();
    } finally {
      stopWriter();
      stopProjects();
      stopGroups();
      stopThreads();
      await __replicaSweepForTest();
    }
  });
});
