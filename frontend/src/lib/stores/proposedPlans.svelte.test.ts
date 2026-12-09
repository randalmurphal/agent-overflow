// Verifies that proposed_plan upserts populate the per-thread cache
// synchronously. Without this, getThreadCurrentProposedPlan returns stale
// data for ~100ms (the REFRESH_DEBOUNCE_MS window) after a new plan arrives,
// which forced PlanSidebar to read pane.items as a fallback and coupled it
// to chat streaming.

import { describe, expect, it, vi } from 'vitest';
import { flushSync } from 'svelte';
import {
  clearProposedPlansForThread,
  getCachedPlanMarkdown,
  getPlanComments,
  hasLoadedThreadProposedPlans,
  invalidateProposedPlansLoaded,
  refreshPlanComments,
  retainProposedPlanEventListener,
  setCachedPlanMarkdown,
  upsertProposedPlanForTests,
  getThreadCurrentProposedPlan,
  getThreadProposedPlans,
  refreshThreadProposedPlans,
} from './proposedPlans.svelte';
import { trimColdCaches } from './idleCacheTrim';
import { applyItemStreamEvent } from './eventsItemStream';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { stageBackend } from '../../test/helpers/backends';
import { noteThread } from '../transport/entityIndex';
import type { Item } from '../types/models';

function planItem(overrides: Partial<Item> = {}): Item {
  return {
    rev: 0,
    id: 'plan-1',
    threadId: 'thread-1',
    turnIndex: 0,
    itemIndex: 0,
    kind: 'tool_call',
    role: 'assistant',
    status: 'completed',
    summary: 'ExitPlanMode',
    payloadKind: 'proposed_plan',
    payloadId: 'payload-1',
    createdAt: 1,
    updatedAt: 1,
    ...overrides,
  };
}

describe('proposed-plan cache sync upsert', () => {
  it('exposes a freshly-upserted plan immediately via getThreadCurrentProposedPlan', () => {
    expect(getThreadCurrentProposedPlan('thread-1')).toBeNull();

    const incoming = planItem({ id: 'plan-1', turnIndex: 1, itemIndex: 0 });
    upsertProposedPlanForTests(incoming);

    // No timers, no awaits — the sync insert means the cache is current
    // the moment the upsert returns.
    expect(getThreadCurrentProposedPlan('thread-1')?.id).toBe('plan-1');
    expect(getThreadProposedPlans('thread-1')).toHaveLength(1);
  });

  it('replaces an existing plan in place when the same id is upserted again', () => {
    const original = planItem({
      id: 'plan-1',
      turnIndex: 1,
      itemIndex: 0,
      meta: '',
    });
    upsertProposedPlanForTests(original);

    const implemented = planItem({
      id: 'plan-1',
      turnIndex: 1,
      itemIndex: 0,
      meta: JSON.stringify({ planImplementedAt: 123 }),
      updatedAt: 2,
    });
    upsertProposedPlanForTests(implemented);

    const cached = getThreadProposedPlans('thread-1');
    expect(cached).toHaveLength(1);
    expect(cached[0]!.meta).toBe(JSON.stringify({ planImplementedAt: 123 }));
  });

  it('drops no-op upserts without replacing the cached item list', () => {
    const original = planItem({ id: 'plan-1', turnIndex: 1, itemIndex: 0 });
    upsertProposedPlanForTests(original);
    const before = getThreadProposedPlans('thread-1');

    upsertProposedPlanForTests({ ...original });

    expect(getThreadProposedPlans('thread-1')).toBe(before);
  });

  it('keeps the latest by (turnIndex, itemIndex) when multiple plans are upserted', () => {
    upsertProposedPlanForTests(planItem({ id: 'plan-1', turnIndex: 1, itemIndex: 0 }));
    upsertProposedPlanForTests(planItem({ id: 'plan-2', turnIndex: 3, itemIndex: 0 }));
    upsertProposedPlanForTests(planItem({ id: 'plan-3', turnIndex: 2, itemIndex: 0 }));

    expect(getThreadCurrentProposedPlan('thread-1')?.id).toBe('plan-2');
  });

  it('ignores items whose payloadKind is not proposed_plan', () => {
    upsertProposedPlanForTests(planItem({
      id: 'not-a-plan',
      payloadKind: undefined,
      payloadId: undefined,
    }));

    expect(getThreadCurrentProposedPlan('thread-1')).toBeNull();
  });

  it('ignores subagent-scoped proposed_plan items', () => {
    upsertProposedPlanForTests(planItem({
      id: 'subagent-plan',
      parentId: 'parent-tool-1',
    }));

    expect(getThreadCurrentProposedPlan('thread-1')).toBeNull();
  });
});

describe('proposed-plan refresh / sync upsert race', () => {
  it('keeps the existing item list reference when refresh returns identical items', async () => {
    const item = planItem({ id: 'plan-1', turnIndex: 1, itemIndex: 0 });
    setBindingMock('ListThreadProposedPlans', async () => [item]);
    await refreshThreadProposedPlans('thread-1');
    const before = getThreadProposedPlans('thread-1');

    setBindingMock('ListThreadProposedPlans', async () => [{ ...item }]);
    await refreshThreadProposedPlans('thread-1');

    expect(getThreadProposedPlans('thread-1')).toBe(before);
  });

  it('does not let a stale RPC response wipe items upserted during the fetch', async () => {
    // Setup: the RPC for ListThreadProposedPlans is in flight.
    let resolveFetch!: (items: Item[]) => void;
    const fetchPromise = new Promise<Item[]>((resolve) => { resolveFetch = resolve; });
    setBindingMock('ListThreadProposedPlans', () => fetchPromise);

    // Kick off the refresh (it will await fetchPromise).
    const refreshDone = refreshThreadProposedPlans('thread-1');

    // While the RPC is in flight, an upsert event arrives with a NEW plan
    // the server hasn't seen yet (eventual consistency). The sync insert
    // populates the cache.
    upsertProposedPlanForTests(planItem({ id: 'plan-fresh', turnIndex: 5 }));
    expect(getThreadCurrentProposedPlan('thread-1')?.id).toBe('plan-fresh');

    // The stale fetch resolves with NO knowledge of plan-fresh. Without
    // the upsert-seq guard, this would replace entry.items = [] and wipe it.
    resolveFetch([]);
    await refreshDone;

    // Locally-observed item must survive — the next refresh will reconcile.
    expect(getThreadCurrentProposedPlan('thread-1')?.id).toBe('plan-fresh');
  });

  it('does not blank the cache when the RPC fails AND an upsert landed during it', async () => {
    let rejectFetch!: (err: Error) => void;
    const fetchPromise = new Promise<Item[]>((_, reject) => { rejectFetch = reject; });
    setBindingMock('ListThreadProposedPlans', () => fetchPromise);

    const refreshDone = refreshThreadProposedPlans('thread-1');
    upsertProposedPlanForTests(planItem({ id: 'plan-fresh', turnIndex: 5 }));
    rejectFetch(new Error('network'));
    await refreshDone;

    expect(getThreadCurrentProposedPlan('thread-1')?.id).toBe('plan-fresh');
  });

  it('keeps loaded false after RPC failure and unfocused upserts, and clears loaded when all listeners detach', async () => {
    setBindingMock('ListThreadProposedPlans', async () => { throw new Error('offline'); });
    await refreshThreadProposedPlans('thread-err');
    expect(hasLoadedThreadProposedPlans('thread-err')).toBe(false);

    upsertProposedPlanForTests(planItem({ id: 'plan-u', threadId: 'thread-u' }));
    expect(hasLoadedThreadProposedPlans('thread-u')).toBe(false);

    const release = retainProposedPlanEventListener(() => 'thread-ok');
    setBindingMock('ListThreadProposedPlans', async () => [planItem({ id: 'plan-ok', threadId: 'thread-ok' })]);
    await refreshThreadProposedPlans('thread-ok');
    expect(hasLoadedThreadProposedPlans('thread-ok')).toBe(true);

    release();
    expect(hasLoadedThreadProposedPlans('thread-ok')).toBe(false);
  });

  it('re-runs readers when a thread entry is created, its plans or loaded flag change, its comments land, or it is dropped', async () => {
    const release = retainProposedPlanEventListener(() => 'thread-r');
    setBindingMock('ListThreadProposedPlans', async () => [planItem({ id: 'plan-a', threadId: 'thread-r' })]);
    setBindingMock('ListProposedPlanComments', async () => [{ id: 'c1' }]);
    let seen = { ids: '', loaded: false, comments: 0 };
    const stop = $effect.root(() => {
      $effect(() => {
        seen = {
          ids: getThreadProposedPlans('thread-r').map((item) => item.id).join(','),
          loaded: hasLoadedThreadProposedPlans('thread-r'),
          comments: getPlanComments('thread-r', 'plan-a').length,
        };
      });
    });
    flushSync();
    await refreshThreadProposedPlans('thread-r');
    flushSync();
    expect(seen).toEqual({ ids: 'plan-a', loaded: true, comments: 0 });
    upsertProposedPlanForTests(planItem({ id: 'plan-b', threadId: 'thread-r', turnIndex: 1 }));
    flushSync();
    expect(seen).toEqual({ ids: 'plan-a,plan-b', loaded: true, comments: 0 });
    await refreshPlanComments('thread-r', 'plan-a');
    flushSync();
    expect(seen).toEqual({ ids: 'plan-a,plan-b', loaded: true, comments: 1 });
    invalidateProposedPlansLoaded('thread-r');
    flushSync();
    expect(seen).toEqual({ ids: 'plan-a,plan-b', loaded: false, comments: 1 });
    clearProposedPlansForThread('thread-r');
    flushSync();
    expect(seen).toEqual({ ids: '', loaded: false, comments: 0 });
    stop();
    release();
  });

  it('invalidates cached plan markdown when the plan version changes', () => {
    setCachedPlanMarkdown('t1', 'p1', '# V1', '100\0{}');
    expect(getCachedPlanMarkdown('t1', 'p1', '100\0{}')).toBe('# V1');
    expect(getCachedPlanMarkdown('t1', 'p1', '200\0{}')).toBeNull();
    // Stale entry was evicted on mismatch.
    expect(getCachedPlanMarkdown('t1', 'p1', '100\0{}')).toBeNull();
  });

  it('does not mark loaded if the last retainer released while refresh was in flight, and supports explicit invalidation', async () => {
    let resolveRpc!: (items: Item[]) => void;
    setBindingMock('ListThreadProposedPlans', async () => new Promise<Item[]>((resolve) => {
      resolveRpc = resolve;
    }));

    const release = retainProposedPlanEventListener(() => 'thread-inflight');
    const pending = refreshThreadProposedPlans('thread-inflight');
    release();
    resolveRpc([planItem({ threadId: 'thread-inflight' })]);
    await pending;
    expect(hasLoadedThreadProposedPlans('thread-inflight')).toBe(false);

    // Explicit invalidation clears loaded state for one thread or all threads.
    const release2 = retainProposedPlanEventListener(() => 'thread-a');
    setBindingMock('ListThreadProposedPlans', async (tid: string) => [planItem({ threadId: tid })]);
    await refreshThreadProposedPlans('thread-a');
    await refreshThreadProposedPlans('thread-b');
    expect(hasLoadedThreadProposedPlans('thread-a')).toBe(true);
    expect(hasLoadedThreadProposedPlans('thread-b')).toBe(true);

    invalidateProposedPlansLoaded('thread-a');
    expect(hasLoadedThreadProposedPlans('thread-a')).toBe(false);
    expect(hasLoadedThreadProposedPlans('thread-b')).toBe(true);

    invalidateProposedPlansLoaded();
    expect(hasLoadedThreadProposedPlans('thread-b')).toBe(false);

    // History invalidation (e.g. thread ownership move) clears loaded state
    // and evicts markdown cache for matching threads only.
    stageBackend({ id: 'gpu' });
    noteThread('thread-a', '', 0);
    noteThread('thread-b', '', 0);
    await refreshThreadProposedPlans('thread-a');
    await refreshThreadProposedPlans('thread-b');
    setCachedPlanMarkdown('thread-a', 'plan-1', '# A', '1\0{}');
    setCachedPlanMarkdown('thread-b', 'plan-1', '# B', '1\0{}');
    noteThread('thread-a', 'gpu', 1);
    expect(hasLoadedThreadProposedPlans('thread-a')).toBe(false);
    expect(hasLoadedThreadProposedPlans('thread-b')).toBe(true);
    expect(getCachedPlanMarkdown('thread-a', 'plan-1', '1\0{}')).toBeNull();
    expect(getCachedPlanMarkdown('thread-b', 'plan-1', '1\0{}')).toBe('# B');
    release2();
  });

  it('drops inactive thread plans and markdown on idle trim while preserving the active thread', async () => {
    const release = retainProposedPlanEventListener(() => 'thread-active');
    setBindingMock('ListThreadProposedPlans', async (tid: string) => [planItem({ threadId: tid })]);
    await refreshThreadProposedPlans('thread-active');
    await refreshThreadProposedPlans('thread-cold');
    setCachedPlanMarkdown('thread-active', 'plan-1', '# Active', '1\0{}');
    setCachedPlanMarkdown('thread-cold', 'plan-1', '# Cold', '1\0{}');

    trimColdCaches();

    expect(hasLoadedThreadProposedPlans('thread-active')).toBe(true);
    expect(hasLoadedThreadProposedPlans('thread-cold')).toBe(false);
    expect(getThreadCurrentProposedPlan('thread-cold')).toBeNull();
    expect(getCachedPlanMarkdown('thread-active', 'plan-1', '1\0{}')).toBeNull();
    expect(getCachedPlanMarkdown('thread-cold', 'plan-1', '1\0{}')).toBeNull();

    clearProposedPlansForThread('thread-active');
    expect(hasLoadedThreadProposedPlans('thread-active')).toBe(false);
    expect(getThreadCurrentProposedPlan('thread-active')).toBeNull();
    release();
  });

  it('discards in-flight plan and comment responses and errors for entries evicted by idle trim', async () => {
    let resolvePlans!: (items: Item[]) => void;
    let rejectPlans!: (err: Error) => void;
    let resolveComments!: (comments: unknown[]) => void;
    let rejectComments!: (err: Error) => void;
    let planCall = 0;
    let commentCall = 0;
    setBindingMock('ListThreadProposedPlans', () => {
      planCall += 1;
      if (planCall === 1) {
        return new Promise<Item[]>((resolve, reject) => {
          resolvePlans = resolve;
          rejectPlans = reject;
        });
      }
      return Promise.resolve([planItem({ id: 'plan-fresh', threadId: 'thread-cold-race', summary: 'Fresh' })]);
    });
    setBindingMock('ListProposedPlanComments', () => {
      commentCall += 1;
      if (commentCall === 1) {
        return new Promise<unknown[]>((resolve, reject) => {
          resolveComments = resolve;
          rejectComments = reject;
        });
      }
      return Promise.resolve([{ id: 'c-fresh', body: 'fresh comment' }]);
    });

    // 1. Late rejection after idle trim must be ignored without logging errors
    // (fails immediately if the cache[key] !== entry identity guard is removed).
    const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      const plansPendingErr = refreshThreadProposedPlans('thread-cold-race');
      const commentsPendingErr = refreshPlanComments('thread-cold-race', 'plan-1');
      trimColdCaches();
      rejectPlans(new Error('stale plan failure'));
      rejectComments(new Error('stale comment failure'));
      await Promise.all([plansPendingErr, commentsPendingErr]);
      expect(errorSpy).not.toHaveBeenCalled();

      // 2. Late resolution after idle trim + re-open must not overwrite fresh
      // entries or mutate detached state.
      planCall = 0;
      commentCall = 0;
      const plansPending = refreshThreadProposedPlans('thread-cold-race');
      const commentsPending = refreshPlanComments('thread-cold-race', 'plan-1');
      trimColdCaches();

      // Thread re-opens and loads fresh data while the pre-trim RPCs are still open.
      await refreshThreadProposedPlans('thread-cold-race');
      await refreshPlanComments('thread-cold-race', 'plan-1');

      resolvePlans([planItem({ id: 'plan-stale', threadId: 'thread-cold-race', summary: 'Stale' })]);
      resolveComments([{ id: 'c-stale', body: 'stale comment' }]);
      await Promise.all([plansPending, commentsPending]);

      expect(getThreadProposedPlans('thread-cold-race').map((p) => p.id)).toEqual(['plan-fresh']);
      expect(getPlanComments('thread-cold-race', 'plan-1').map((c) => c.id)).toEqual(['c-fresh']);
    } finally {
      errorSpy.mockRestore();
    }
  });

  it('surfaces server-only plans during sustained 50ms upserts against a 100ms RPC without losing concurrent upserts', async () => {
    vi.useFakeTimers();
    const release = retainProposedPlanEventListener(() => 'thread-starve');
    try {
      const serverOnly = planItem({ id: 'plan-server', threadId: 'thread-starve', turnIndex: 1, itemIndex: 0 });
      setBindingMock('ListThreadProposedPlans', () => new Promise<Item[]>((resolve) => {
        setTimeout(() => resolve([serverOnly]), 100);
      }));

      // Drive real onItemUpsert traffic every 50ms (< 100ms debounce) while the
      // 100ms RPC is in flight. Even though a fresh upsert lands mid-RPC, the
      // server-only plan must appear and the latest upserted plan must survive.
      for (let i = 1; i <= 26; i += 1) {
        const next = planItem({
          id: 'plan-live',
          threadId: 'thread-starve',
          turnIndex: 2,
          itemIndex: 0,
          updatedAt: i,
          summary: `Rev ${i}`,
        });
        applyItemStreamEvent({ action: 'upsert', threadId: next.threadId, item: next });
        await vi.advanceTimersByTimeAsync(50);
      }

      const ids = getThreadProposedPlans('thread-starve').map((p) => p.id);
      expect(ids).toEqual(['plan-server', 'plan-live']);
      expect(getThreadCurrentProposedPlan('thread-starve')?.summary).toBe('Rev 26');
    } finally {
      release();
      vi.useRealTimers();
    }
  });

  it('disposes per-thread refresh schedulers on 64-thread LRU eviction and listener release without test resets', async () => {
    vi.useFakeTimers();
    const fetchedThreads: string[] = [];
    setBindingMock('ListThreadProposedPlans', async (threadId: string) => {
      fetchedThreads.push(threadId);
      return [];
    });

    const release = retainProposedPlanEventListener();
    try {
      // Push 80 distinct threads past the 64-thread LRU cap before their
      // 100ms refresh timers fire: evicted threads must have their schedulers
      // disposed rather than firing stale RPCs later.
      for (let i = 0; i < 80; i += 1) {
        vi.setSystemTime(10_000 + i);
        const next = planItem({ id: `p-${i}`, threadId: `t-${i}` });
        applyItemStreamEvent({ action: 'upsert', threadId: next.threadId, item: next });
      }
      await vi.advanceTimersByTimeAsync(150);

      expect(fetchedThreads).not.toContain('t-0');
      expect(fetchedThreads).not.toContain('t-15');
      expect(fetchedThreads).toContain('t-79');

      // Releasing the last listener disposes pending schedulers immediately.
      fetchedThreads.length = 0;
      const tail = planItem({ id: 'p-tail', threadId: 't-79', updatedAt: 99, summary: 'tail' });
      applyItemStreamEvent({ action: 'upsert', threadId: tail.threadId, item: tail });
      release();
      await vi.advanceTimersByTimeAsync(1_200);
      expect(fetchedThreads).toEqual([]);
    } finally {
      release();
      vi.useRealTimers();
    }
  });
});
