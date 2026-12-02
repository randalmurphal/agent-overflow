// Verifies that proposed_plan upserts populate the per-thread cache
// synchronously. Without this, getThreadCurrentProposedPlan returns stale
// data for ~100ms (the REFRESH_DEBOUNCE_MS window) after a new plan arrives,
// which forced PlanSidebar to read pane.items as a fallback and coupled it
// to chat streaming.

import { afterEach, describe, expect, it, vi } from 'vitest';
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
  resetProposedPlanCacheForTests,
} from './proposedPlans.svelte';
import { trimColdCaches } from '../utils/idleCacheTrim';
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

afterEach(() => {
  resetProposedPlanCacheForTests();
});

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
});
