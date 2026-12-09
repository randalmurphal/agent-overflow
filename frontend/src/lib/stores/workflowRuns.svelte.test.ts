import { afterAll, afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { WorkItem, WorkflowItemDetail } from '../types/workflow';
import {
  applyWorkflowDefinitionsChanged,
  applyWorkflowEngineState,
  applyWorkflowItemState,
  applyWorkflowPhaseState,
  clearWorkflowReceipts,
  getWorkflowAttentionCount,
  getWorkflowCatalog,
  getWorkflowCosts,
  getWorkflowDetail,
  getWorkflowLivePhase,
  getWorkflowReceipt,
  getWorkflowRun,
  getWorkflowRuns,
  getWorkflowLoadError,
  hydrateWorkflowAttention,
  isWorkflowEnginePaused,
  isWorkflowLoading,
  isWorkflowOverlayLoaded,
  loadWorkflowDetail,
  loadWorkflowsOverlayData,
  recordWorkflowReceipt,
  refreshWorkflowRunsSoon,
  retainWorkflowDetails,
  retainWorkflowOverlay,
} from './workflowRuns.svelte';
import {
  getWorkflowsHomeGroups,
  isWorkflowRecentOpen,
  resetWorkflowsHomeForTest,
  toggleWorkflowRecent,
} from './workflowsHome.svelte';
import {
  getWorkflowProjectFilter,
  resetWorkflowsOverlayForTest,
  setWorkflowProjectFilter,
} from './workflowsOverlay.svelte';
import { getToasts, removeToast } from './toast.svelte';
import { getBindingMock, resetBindingMocks, setBindingMock } from '../../test/mocks/bindings-app';
import { trimColdCaches } from './idleCacheTrim';
import { addProjectLocal, deleteProjectLocal, resetProjectsForTest } from './projects.svelte';
import { resolveWorkflowRun } from './workflowResolve';
import { advanceWorkflowSweep } from './workflowSweep';
import { getWorkflowsOverlayTop } from './workflowsOverlay.svelte';
import { captureThreadMetadataRead, forgetProject, noteFamilyRowsFromCall, noteProject, noteRowsFromCall, projectBackend, workflowItemBackend } from '../transport/entityIndex';
import { COMPUTER_READ_DEADLINE_MS } from './computerRows';
import { HOME_BACKEND } from '../transport/backendKey';
import { takePinnedBackend } from '../transport/backends';
import { stageBackend } from '../../test/helpers/backends';
import type { Project } from '../types/models';

function item(id: string, over: Partial<WorkItem> = {}): WorkItem {
  return { id, projectId: 'p1', state: 'needs-human', reason: 'gate', createdAt: 1, ...over } as WorkItem;
}

function detail(id: string, children: string[] = []): WorkflowItemDetail {
  return {
    item: { id },
    checkPhaseIds: [],
    phases: [],
    units: [],
    children: children.map((childId) => ({ itemId: childId })),
    outputs: {},
    artifacts: [],
    usage: { costUsd: 0 },
  } as unknown as WorkflowItemDetail;
}

function overlayBindings(items: WorkItem[]): void {
  setBindingMock('WorkflowListItems', async () => items);
  setBindingMock('WorkflowGetEngineState', async () => ({ paused: true }));
  setBindingMock('WorkflowListDefinitions', async (projectId: string) => ({
    baseBranch: 'main',
    workflows: [{ id: `${projectId}-flow`, scope: 'project' }],
  }));
  setBindingMock('WorkflowListItemCosts', async (projectId: string) =>
    projectId === 'p1' ? { 'run-1': 2.5, 'run-bad': 'nope' } : {});
}

function clearToasts(): void {
  for (const toast of Array.from(getToasts())) removeToast(toast.id);
}

describe('workflowRuns store', () => {
  beforeEach(() => {
    clearToasts();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
  });

  afterEach(() => {
    vi.restoreAllMocks();
    clearToasts();
  });

  describe('attention hydration (§6)', () => {
    it('fills the badge from the unresolved listing', async () => {
      setBindingMock('WorkflowListUnresolvedItems', async () => [
        item('run-1'),
        item('run-2', { state: 'done', reason: '' }),
      ]);
      await hydrateWorkflowAttention();
      expect(getWorkflowRuns()).toHaveLength(2);
      // done-awaiting-disposition is neutral, never amber (R1).
      expect(getWorkflowAttentionCount()).toBe(1);
    });

    it('stays quiet when the backend has no workflow engine — no toast on every launch', async () => {
      setBindingMock('WorkflowListUnresolvedItems', async () => { throw new Error('unavailable'); });
      await hydrateWorkflowAttention();
      expect(getWorkflowRuns()).toEqual([]);
      expect(getToasts()).toHaveLength(0);
      expect(console.warn).toHaveBeenCalled();
    });
  });

  describe('overlay hydration', () => {
    it('loads runs, engine state, and per-project catalogs for every project carrying a run', async () => {
      overlayBindings([item('run-1'), item('run-9', { projectId: 'p2' })]);
      await loadWorkflowsOverlayData(['p1']);

      expect(isWorkflowOverlayLoaded()).toBe(true);
      expect(isWorkflowEnginePaused()).toBe(true);
      expect(getWorkflowCatalog('p1')?.workflows[0].id).toBe('p1-flow');
      // p2 was never in the sidebar list; its run is what pulls its catalog in.
      expect(getWorkflowCatalog('p2')?.workflows[0].id).toBe('p2-flow');
      // A non-numeric cost is dropped rather than rendered as NaN.
      expect(getWorkflowCosts()).toEqual({ 'run-1': 2.5 });
    });

    it('surfaces a listing failure as user-facing state, not a silent empty overlay', async () => {
      overlayBindings([]);
      setBindingMock('WorkflowListItems', async () => { throw new Error('engine is down'); });
      await loadWorkflowsOverlayData(['p1']);
      expect(isWorkflowOverlayLoaded()).toBe(false);
      expect(getWorkflowLoadError()).toBe('Engine is down.');
      expect(getToasts().at(-1)).toMatchObject({ type: 'error' });
    });

    it('coalesces concurrent opens into one listing', async () => {
      overlayBindings([item('run-1')]);
      await Promise.all([loadWorkflowsOverlayData(['p1']), loadWorkflowsOverlayData(['p1'])]);
      expect(getBindingMock('WorkflowListItems')).toHaveBeenCalledTimes(1);
    });
  });

  describe('run detail', () => {
    beforeEach(() => {
      setBindingMock('WorkflowGetItem', async (itemId: string) => detail(itemId));
    });

    it('is single-flight per run and cached afterwards', async () => {
      await Promise.all([loadWorkflowDetail('run-1'), loadWorkflowDetail('run-1')]);
      expect(getBindingMock('WorkflowGetItem')).toHaveBeenCalledTimes(1);
      await loadWorkflowDetail('run-1');
      expect(getBindingMock('WorkflowGetItem')).toHaveBeenCalledTimes(1);
      await loadWorkflowDetail('run-1', true);
      expect(getBindingMock('WorkflowGetItem')).toHaveBeenCalledTimes(2);
      expect(getWorkflowDetail('run-1')).toBeDefined();
    });

    it('reports a load failure instead of leaving the surface on "Loading run…" forever', async () => {
      setBindingMock('WorkflowGetItem', async () => { throw new Error('no such run'); });
      expect(await loadWorkflowDetail('run-1')).toBeNull();
      expect(getToasts().at(-1)).toMatchObject({ type: 'error' });
    });
  });

  describe('retainWorkflowDetails — the memory bound (principle 4)', () => {
    beforeEach(() => {
      setBindingMock('WorkflowGetItem', async (itemId: string) =>
        itemId === 'root' ? detail('root', ['child']) : detail(itemId));
    });

    it('keeps the focused root alone — a called run is the run map\'s job, not this cache\'s', async () => {
      await loadWorkflowDetail('root');
      await loadWorkflowDetail('child');
      await loadWorkflowDetail('stranger');

      retainWorkflowDetails('root');
      expect(getWorkflowDetail('root')).toBeDefined();
      expect(getWorkflowDetail('child')).toBeUndefined();
      expect(getWorkflowDetail('stranger')).toBeUndefined();
    });

    it('drops everything when the focused root has no detail of its own', async () => {
      await loadWorkflowDetail('stranger');
      retainWorkflowDetails('root');
      expect(getWorkflowDetail('stranger')).toBeUndefined();
    });

    it('drops everything when the detail level is left', async () => {
      await loadWorkflowDetail('root');
      retainWorkflowDetails(null);
      expect(getWorkflowDetail('root')).toBeUndefined();
    });

    it('writes nothing when there is nothing to drop — including before the root has landed', async () => {
      // Regression: the guard used to compare `keep.size` against the cache
      // size, so a root whose detail had not loaded yet looked like a cache
      // that needed rewriting on EVERY call. Inside the overlay's $effect —
      // which reads the same cache — that is an infinite effect loop, and the
      // run detail never leaves "Loading run…".
      const empty = getWorkflowDetail('root');
      retainWorkflowDetails('root');
      expect(getWorkflowDetail('root')).toBe(empty);

      await loadWorkflowDetail('root');
      const loaded = getWorkflowDetail('root');
      retainWorkflowDetails('root');
      retainWorkflowDetails('root');
      expect(getWorkflowDetail('root')).toBe(loaded);
    });
  });

  describe('event application', () => {
    it('patches a run the cache already knows', async () => {
      setBindingMock('WorkflowListUnresolvedItems', async () => [item('run-1')]);
      await hydrateWorkflowAttention();
      applyWorkflowItemState({ itemId: 'run-1', projectId: 'p1', from: 'needs-human', to: 'done' });
      expect(getWorkflowRun('run-1')?.state).toBe('done');
      expect(getWorkflowAttentionCount()).toBe(0);
    });

    it('refreshes a cached detail in place and forgets the live phase once the run rests', async () => {
      setBindingMock('WorkflowGetItem', async (itemId: string) => detail(itemId));
      await loadWorkflowDetail('run-1');
      applyWorkflowPhaseState({
        itemId: 'run-1', phaseId: 'plan', attempt: 1, status: 'running', unitId: '', occurredAt: 1_000,
      });
      expect(getWorkflowLivePhase('run-1')).toMatchObject({ phaseId: 'plan', status: 'running' });
      expect(getBindingMock('WorkflowGetItem')).toHaveBeenCalledTimes(2);

      applyWorkflowItemState({ itemId: 'run-1', projectId: 'p1', from: 'running', to: 'done' });
      expect(getWorkflowLivePhase('run-1')).toBeUndefined();
      expect(getBindingMock('WorkflowGetItem')).toHaveBeenCalledTimes(3);
    });

    it('ignores a malformed event rather than writing a phantom run', () => {
      applyWorkflowItemState({ itemId: '', projectId: 'p1', from: '', to: 'done' } as never);
      applyWorkflowPhaseState({ itemId: '' } as never);
      applyWorkflowEngineState({ paused: 'yes' } as never);
      expect(getWorkflowRuns()).toEqual([]);
      expect(isWorkflowEnginePaused()).toBe(false);
    });
  });

  it('holds session receipts until the overlay session ends', () => {
    recordWorkflowReceipt({ itemId: 'run-1', kind: 'approved', message: 'Approved', costUsd: 1 });
    expect(getWorkflowReceipt('run-1')).toMatchObject({ kind: 'approved' });
    clearWorkflowReceipts();
    expect(getWorkflowReceipt('run-1')).toBeUndefined();
  });

  it('trims workflow overlay catalogs, details, and costs on idle trim when overlay is unmounted while keeping runs for the badge', async () => {
    overlayBindings([item('run-1')]);
    setBindingMock('WorkflowGetItem', async (itemId: string) => detail(itemId));
    await loadWorkflowsOverlayData(['p1']);
    await loadWorkflowDetail('run-1');

    expect(isWorkflowOverlayLoaded()).toBe(true);
    expect(getWorkflowCatalog('p1')).toBeDefined();
    expect(getWorkflowDetail('run-1')).toBeDefined();
    expect(getWorkflowCosts()).toEqual({ 'run-1': 2.5 });

    trimColdCaches();

    expect(isWorkflowOverlayLoaded()).toBe(false);
    expect(getWorkflowCatalog('p1')).toBeUndefined();
    expect(getWorkflowDetail('run-1')).toBeUndefined();
    expect(getWorkflowCosts()).toEqual({});
    expect(getWorkflowRun('run-1')).toBeDefined();
    expect(getWorkflowAttentionCount()).toBe(1);
  });

  it('drops resolved runs with their live phases, receipts and costs on idle trim once the overlay is closed, and keeps unresolved ones', async () => {
    overlayBindings([item('run-open'), item('run-done', { state: 'cancelled' })]);
    const release = retainWorkflowOverlay();
    await loadWorkflowsOverlayData(['p1']);
    applyWorkflowPhaseState({ itemId: 'run-done', phaseId: 'plan', attempt: 1, status: 'running', unitId: '', occurredAt: 1 });
    recordWorkflowReceipt({ itemId: 'run-done', kind: 'approved', message: 'Approved', costUsd: 1 });
    expect(getWorkflowRun('run-done')).toBeDefined();

    // Open overlay: nothing goes.
    trimColdCaches();
    expect(getWorkflowRun('run-done')).toBeDefined();
    expect(getWorkflowReceipt('run-done')).toBeDefined();

    release();
    trimColdCaches();
    expect(getWorkflowRuns().map((run) => run.id)).toEqual(['run-open']);
    expect(getWorkflowLivePhase('run-done')).toBeUndefined();
    expect(getWorkflowReceipt('run-done')).toBeUndefined();
    expect(getWorkflowAttentionCount()).toBe(1);
  });

  it('invalidates in-flight workflow definition reloads when idle trim retires the overlay cache', async () => {
    overlayBindings([item('run-1')]);
    await loadWorkflowsOverlayData(['p1']);
    expect(getWorkflowCatalog('p1')).toBeDefined();

    let resolveDefs!: (catalog: unknown) => void;
    let resolveCosts!: (costs: Record<string, number>) => void;
    setBindingMock('WorkflowListDefinitions', () => new Promise((resolve) => {
      resolveDefs = resolve;
    }));
    setBindingMock('WorkflowListItemCosts', () => new Promise<Record<string, number>>((resolve) => {
      resolveCosts = resolve;
    }));

    applyWorkflowDefinitionsChanged();
    trimColdCaches();

    expect(isWorkflowOverlayLoaded()).toBe(false);
    expect(getWorkflowCatalog('p1')).toBeUndefined();
    expect(getWorkflowCosts()).toEqual({});

    // Settling the pre-trim reload must not repopulate retired catalogs or costs.
    resolveDefs({ workflows: [{ id: 'w1', name: 'Workflow 1' }] });
    resolveCosts({ 'run-1': 9.99 });
    await Promise.resolve();
    await Promise.resolve();

    expect(getWorkflowCatalog('p1')).toBeUndefined();
    expect(getWorkflowCosts()).toEqual({});
  });

  it('refreshes open run detail within maxWait during sustained phase bursts and cancels on navigation', async () => {
    vi.useFakeTimers();
    try {
      setBindingMock('WorkflowGetItem', async (itemId: string) => detail(itemId));
      await loadWorkflowDetail('run-1');
      getBindingMock('WorkflowGetItem')?.mockClear();

      // Leading edge fires immediately.
      applyWorkflowPhaseState({
        itemId: 'run-1', phaseId: 'p1', attempt: 1, status: 'running', unitId: 'u0', occurredAt: 1,
      });
      await Promise.resolve();
      expect(getBindingMock('WorkflowGetItem')).toHaveBeenCalledTimes(1);

      // Continuous 50ms events (< 150ms delay) must still refresh within 1000ms maxWait.
      for (let i = 1; i <= 25; i++) {
        await vi.advanceTimersByTimeAsync(50);
        applyWorkflowPhaseState({
          itemId: 'run-1', phaseId: 'p1', attempt: 1, status: 'running', unitId: `u${i}`, occurredAt: i + 1,
        });
      }
      expect(getBindingMock('WorkflowGetItem')?.mock.calls.length).toBeGreaterThanOrEqual(2);

      // After a quiet period, the next isolated phase event fires immediately on the leading edge.
      await vi.advanceTimersByTimeAsync(500);
      const callsAfterQuiet = getBindingMock('WorkflowGetItem')?.mock.calls.length ?? 0;
      applyWorkflowPhaseState({
        itemId: 'run-1', phaseId: 'p2', attempt: 1, status: 'running', unitId: 'u-quiet', occurredAt: 99,
      });
      expect(getBindingMock('WorkflowGetItem')).toHaveBeenCalledTimes(callsAfterQuiet + 1);

      // Navigating away disposes pending detail timers so no post-navigation RPC fires.
      const callsBeforeNav = getBindingMock('WorkflowGetItem')?.mock.calls.length ?? 0;
      retainWorkflowDetails(null);
      await vi.advanceTimersByTimeAsync(2_000);
      expect(getBindingMock('WorkflowGetItem')).toHaveBeenCalledTimes(callsBeforeNav);
    } finally {
      vi.useRealTimers();
    }
  });

  it('reconciles a terminal transition arriving while initial detail load is still in flight', async () => {
    let resolveInitial!: (d: WorkflowItemDetail) => void;
    let calls = 0;
    setBindingMock('WorkflowGetItem', (itemId: string) => {
      calls += 1;
      if (calls === 1) {
        return new Promise<WorkflowItemDetail>((resolve) => {
          resolveInitial = resolve;
        });
      }
      return Promise.resolve({
        ...detail(itemId),
        outputs: { reconciled: true },
      } as unknown as WorkflowItemDetail);
    });

    const initialLoad = loadWorkflowDetail('run-1');
    expect(calls).toBe(1);

    applyWorkflowItemState({ itemId: 'run-1', projectId: 'p1', from: 'running', to: 'done' });
    expect(calls).toBe(2);

    // Resolving the superseded initial load must not overwrite the reconciled detail.
    await Promise.resolve();
    await Promise.resolve();
    resolveInitial(detail('run-1'));
    await initialLoad;
    expect(getWorkflowDetail('run-1')?.outputs).toEqual({ reconciled: true });
  });

  it('coalesces run-list refreshes and fires within maxWait under sustained bursts', async () => {
    vi.useFakeTimers();
    try {
      setBindingMock('WorkflowListUnresolvedItems', async () => [item('run-1')]);
      await hydrateWorkflowAttention();
      getBindingMock('WorkflowListUnresolvedItems')?.mockClear();

      for (let i = 0; i < 15; i++) {
        refreshWorkflowRunsSoon();
        await vi.advanceTimersByTimeAsync(100);
      }
      expect(getBindingMock('WorkflowListUnresolvedItems')?.mock.calls.length).toBeGreaterThanOrEqual(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('a refresh during the overlay\'s first load lists every run, so a resolved run keeps its Recent row', async () => {
    vi.useFakeTimers();
    try {
      // Boot: a cancelled run is resolved, so the attention listing omits it.
      const cancelled = item('run-cancelled', { state: 'cancelled', reason: '' });
      setBindingMock('WorkflowListUnresolvedItems', async () => []);
      await hydrateWorkflowAttention();

      let answerFirstListing!: (items: WorkItem[]) => void;
      const listItems = setBindingMock('WorkflowListItems', () => new Promise<WorkItem[]>((resolve) => {
        answerFirstListing = resolve;
      }));
      setBindingMock('WorkflowGetEngineState', async () => ({ paused: false }));
      setBindingMock('WorkflowListDefinitions', async () => ({ baseBranch: 'main', workflows: [] }));
      setBindingMock('WorkflowListItemCosts', async () => ({}));
      const release = retainWorkflowOverlay();
      const load = loadWorkflowsOverlayData(['p1']);
      expect(isWorkflowOverlayLoaded()).toBe(false);

      // A refresh (a connection edge, a run event) lands while the first
      // listing is still out. It must not narrow the listing to attention rows.
      listItems.mockImplementation(async () => [cancelled]);
      refreshWorkflowRunsSoon();
      await vi.advanceTimersByTimeAsync(1_000);
      answerFirstListing([cancelled]);
      await load;

      expect(isWorkflowOverlayLoaded()).toBe(true);
      expect(getWorkflowRun('run-cancelled')?.state).toBe('cancelled');
      expect(getWorkflowsHomeGroups()[0]?.recent.map((run) => run.id)).toEqual(['run-cancelled']);
      release();
    } finally {
      vi.useRealTimers();
    }
  });

  it('resets workflowsHome derived cache on idle trim only when the overlay is unmounted', async () => {
    resetWorkflowsHomeForTest();
    overlayBindings([item('run-1')]);
    const release = retainWorkflowOverlay();
    await loadWorkflowsOverlayData(['p1']);
    expect(getWorkflowsHomeGroups()).toHaveLength(1);

    // While mounted, idle trim must not drop cached catalogs or home groups.
    trimColdCaches();
    expect(getWorkflowCatalog('p1')).toBeDefined();
    expect(getWorkflowsHomeGroups()).toHaveLength(1);

    release();
    trimColdCaches();
    expect(getWorkflowCatalog('p1')).toBeUndefined();
    expect(getWorkflowsHomeGroups()[0]?.definitions ?? []).toEqual([]);
    resetWorkflowsHomeForTest();
  });

  it('drops workflow runs, caches, orphan costs, filter state, and entityIndex hints for a deleted project without touching sibling projects or other computers', async () => {
    resetProjectsForTest();
    resetWorkflowsOverlayForTest();
    resetWorkflowsHomeForTest();
    const projectRow = (id: string): Project => ({
      id,
      name: id,
      path: `/${id}`,
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    });
    const remoteId = 'remote-1';
    stageBackend({ id: remoteId });
    noteProject('p1', HOME_BACKEND);
    noteProject('p2', HOME_BACKEND);
    noteProject('p-remote', remoteId);
    addProjectLocal(projectRow('p1'));
    addProjectLocal(projectRow('p2'));
    addProjectLocal(projectRow('p-remote'));

    const run1 = item('run-p1', { projectId: 'p1' });
    const run2 = item('run-p2', { projectId: 'p2' });
    const runRemote = item('run-remote', { projectId: 'p-remote' });
    setBindingMock('WorkflowListItems', async () => (takePinnedBackend() === remoteId ? [runRemote] : [run1, run2]));
    setBindingMock('WorkflowListDefinitions', async (projectId: string) => ({ projectId, definitions: [], skipped: [] }));
    setBindingMock('WorkflowListItemCosts', async (projectId: string) =>
      projectId === 'p1'
        ? { 'run-p1': 1.25, 'run-p1-pruned': 0.75 }
        : projectId === 'p2'
          ? { 'run-p2': 2.5 }
          : { 'run-remote': 3.0 });
    setBindingMock('WorkflowGetEngineState', async () => ({ paused: false }));
    setBindingMock('WorkflowGetItem', async (itemId: string) => ({
      ...detail(itemId, itemId === 'run-p1' ? ['run-p1-child'] : []),
      item: { id: itemId, projectId: itemId === 'run-p1' ? 'p1' : itemId === 'run-p2' ? 'p2' : 'p-remote' },
    }) as unknown as WorkflowItemDetail);

    await loadWorkflowsOverlayData(['p1', 'p2', 'p-remote']);
    await loadWorkflowDetail('run-p1');
    await loadWorkflowDetail('run-p2');
    await loadWorkflowDetail('run-remote');
    // Simulate transport indexing of a newly started run and a WorkflowGetRunMap child.
    noteFamilyRowsFromCall(1009082601, { id: 'run-p1-started', projectId: 'p1' }, HOME_BACKEND);
    noteFamilyRowsFromCall(4156752389, {
      rootItemId: 'run-p1',
      runs: [{ itemId: 'run-p1' }, { itemId: 'run-p1-child' }],
    }, HOME_BACKEND);
    setWorkflowProjectFilter('p1');
    toggleWorkflowRecent('p1');
    toggleWorkflowRecent('p2');
    applyWorkflowPhaseState({ itemId: 'run-p1', phaseId: 'build', attempt: 1, status: 'running', unitId: '', occurredAt: 1 });
    applyWorkflowPhaseState({ itemId: 'run-p2', phaseId: 'build', attempt: 1, status: 'running', unitId: '', occurredAt: 2 });
    applyWorkflowPhaseState({ itemId: 'run-remote', phaseId: 'build', attempt: 1, status: 'running', unitId: '', occurredAt: 3 });
    recordWorkflowReceipt({ itemId: 'run-p1', kind: 'approved', message: 'Approved 1', costUsd: 1 });
    recordWorkflowReceipt({ itemId: 'run-p2', kind: 'approved', message: 'Approved 2', costUsd: 2 });
    recordWorkflowReceipt({ itemId: 'run-remote', kind: 'approved', message: 'Approved remote', costUsd: 3 });

    expect(workflowItemBackend('run-p1')).toBe(HOME_BACKEND);
    expect(workflowItemBackend('run-p1-started')).toBe(HOME_BACKEND);
    expect(workflowItemBackend('run-p1-child')).toBe(HOME_BACKEND);
    expect(workflowItemBackend('run-p2')).toBe(HOME_BACKEND);
    expect(workflowItemBackend('run-remote')).toBe(remoteId);
    expect(getWorkflowCosts()['run-p1-pruned']).toBe(0.75);

    deleteProjectLocal('p1');

    expect(workflowItemBackend('run-p1')).toBeUndefined();
    expect(workflowItemBackend('run-p1-started')).toBeUndefined();
    expect(workflowItemBackend('run-p1-child')).toBeUndefined();
    expect(workflowItemBackend('run-p2')).toBe(HOME_BACKEND);
    expect(workflowItemBackend('run-remote')).toBe(remoteId);
    expect(getWorkflowRuns().map((r) => r.id)).toEqual(['run-p2', 'run-remote']);
    expect(getWorkflowCatalog('p1')).toBeUndefined();
    expect(getWorkflowCatalog('p2')).toBeDefined();
    expect(getWorkflowCatalog('p-remote')).toBeDefined();
    expect(getWorkflowDetail('run-p1')).toBeUndefined();
    expect(getWorkflowDetail('run-p2')).toBeDefined();
    expect(getWorkflowDetail('run-remote')).toBeDefined();
    expect(getWorkflowCosts()).toEqual({ 'run-p2': 2.5, 'run-remote': 3.0 });
    expect(getWorkflowLivePhase('run-p1')).toBeUndefined();
    expect(getWorkflowLivePhase('run-p2')).toBeDefined();
    expect(getWorkflowLivePhase('run-remote')).toBeDefined();
    expect(getWorkflowReceipt('run-p1')).toBeUndefined();
    expect(getWorkflowReceipt('run-p2')).toBeDefined();
    expect(getWorkflowReceipt('run-remote')).toBeDefined();
    expect(getWorkflowProjectFilter()).toBe('');
    expect(isWorkflowRecentOpen('p1')).toBe(false);
    expect(isWorkflowRecentOpen('p2')).toBe(true);
    resetWorkflowsOverlayForTest();
    resetWorkflowsHomeForTest();
  });

  it('drops an in-flight unindexed workflow detail and keeps routing cleared when its project is deleted mid-flight', async () => {
    resetProjectsForTest();
    noteProject('p1', HOME_BACKEND);
    noteProject('p2', HOME_BACKEND);
    const projectRow = (id: string): Project => ({
      id,
      name: id,
      path: `/${id}`,
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    });
    addProjectLocal(projectRow('p1'));
    addProjectLocal(projectRow('p2'));

    let resolveP1!: (value: WorkflowItemDetail) => void;
    let resolveP2!: (value: WorkflowItemDetail) => void;
    setBindingMock('WorkflowGetItem', (itemId: string) => new Promise<WorkflowItemDetail>((resolve) => {
      if (itemId === 'run-unindexed-p1') resolveP1 = resolve;
      else resolveP2 = resolve;
    }));

    const p1Read = captureThreadMetadataRead(70120675, HOME_BACKEND)!;
    const p2Read = captureThreadMetadataRead(70120675, HOME_BACKEND)!;
    const p1Load = loadWorkflowDetail('run-unindexed-p1');
    const p2Load = loadWorkflowDetail('run-unindexed-p2');

    deleteProjectLocal('p1');

    const p1Detail = { ...detail('run-unindexed-p1'), item: { id: 'run-unindexed-p1', projectId: 'p1' } } as unknown as WorkflowItemDetail;
    const p2Detail = { ...detail('run-unindexed-p2'), item: { id: 'run-unindexed-p2', projectId: 'p2' } } as unknown as WorkflowItemDetail;
    // Simulate real runtime.ts indexing with the active read fence before resolving.
    try {
      noteRowsFromCall(70120675, p1Detail, HOME_BACKEND, p1Read.deletedProjects);
      noteRowsFromCall(70120675, p2Detail, HOME_BACKEND, p2Read.deletedProjects);
    } finally {
      p1Read.release();
      p2Read.release();
    }
    resolveP1(p1Detail);
    resolveP2(p2Detail);

    expect(await p1Load).toBeNull();
    expect(getWorkflowDetail('run-unindexed-p1')).toBeUndefined();
    expect(projectBackend('p1')).toBeUndefined();
    expect(workflowItemBackend('run-unindexed-p1')).toBeUndefined();
    expect(await p2Load).toEqual(p2Detail);
    expect(getWorkflowDetail('run-unindexed-p2')).toEqual(p2Detail);
  });

  it('reconciles surviving runs without reviving deleted project runs when a post-deadline unresolved list reply arrives after runsReadsInFlight returns to 0', async () => {
    vi.useFakeTimers();
    resetProjectsForTest();
    const remoteId = 'remote-late';
    stageBackend({ id: remoteId });
    noteProject('p-remote', remoteId);
    noteProject('p-remote-live', remoteId);
    addProjectLocal({
      id: 'p-remote',
      name: 'p-remote',
      path: '/p-remote',
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    });
    addProjectLocal({
      id: 'p-remote-live',
      name: 'p-remote-live',
      path: '/p-remote-live',
      sortPosition: 1,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    });

    let resolveFirstRemote!: (rows: WorkItem[]) => void;
    let remoteCalls = 0;
    setBindingMock('WorkflowListUnresolvedItems', () => {
      if (takePinnedBackend() === remoteId) {
        remoteCalls += 1;
        if (remoteCalls === 1) {
          return new Promise<WorkItem[]>((resolve) => { resolveFirstRemote = resolve; });
        }
        return Promise.resolve([item('run-remote-live', { projectId: 'p-remote-live' })]);
      }
      return Promise.resolve([]);
    });

    try {
      const hydration = hydrateWorkflowAttention();
      await vi.advanceTimersByTimeAsync(COMPUTER_READ_DEADLINE_MS + 10);
      await hydration;

      // Project is deleted AFTER the read deadline (runsReadsInFlight === 0),
      // while the slow remote share is still pending.
      deleteProjectLocal('p-remote');

      resolveFirstRemote([
        item('run-remote-late', { projectId: 'p-remote' }),
        item('run-remote-live', { projectId: 'p-remote-live' }),
      ]);
      await vi.advanceTimersByTimeAsync(0);

      // The superseded late share never revives the deleted project's row.
      expect(projectBackend('p-remote')).toBeUndefined();
      expect(workflowItemBackend('run-remote-late')).toBeUndefined();

      // Reconcile refresh restores the surviving project's row and attention badge.
      await vi.advanceTimersByTimeAsync(250);
      expect(getWorkflowRuns().map((r) => r.id)).toEqual(['run-remote-live']);
      expect(getWorkflowAttentionCount()).toBe(1);
      expect(projectBackend('p-remote')).toBeUndefined();
      expect(workflowItemBackend('run-remote-late')).toBeUndefined();
    } finally {
      vi.useRealTimers();
    }
  });
});

describe('session receipts on re-parked runs', () => {
  it('clears the receipt when a rejected run re-parks so controls and sweep include the revision', async () => {
    const parked = item('run-self-loop', {
      state: 'needs-human',
      reason: 'gate',
      currentPhaseId: 'design',
      endedAt: 1000,
    });
    overlayBindings([parked]);
    await loadWorkflowsOverlayData(['p1']);
    setBindingMock('WorkflowResolveGate', async () => undefined);

    const ok = await resolveWorkflowRun(parked, { kind: 'request-changes', note: 'revise' }, 1.25);
    expect(ok).toBe(true);
    expect(getWorkflowReceipt('run-self-loop')?.kind).toBe('restarted');

    // Moving to running keeps the receipt visible while the revision executes.
    applyWorkflowItemState({ itemId: 'run-self-loop', projectId: 'p1', from: 'needs-human', to: 'running' });
    expect(getWorkflowReceipt('run-self-loop')?.kind).toBe('restarted');

    // Re-parking on the next revision clears the receipt so the new gate is actionable and swept.
    applyWorkflowItemState({ itemId: 'run-self-loop', projectId: 'p1', from: 'running', to: 'needs-human', reason: 'gate' });
    expect(getWorkflowReceipt('run-self-loop')).toBeUndefined();

    advanceWorkflowSweep(1);
    expect(getWorkflowsOverlayTop()).toEqual({ level: 'run', itemId: 'run-self-loop' });
  });

  it('prunes a stale receipt on list refresh after a missed re-park event, but keeps it for the same stop', async () => {
    const firstStop = item('run-refresh', {
      state: 'needs-human',
      reason: 'gate',
      currentPhaseId: 'design',
      endedAt: 1000,
    });
    setBindingMock('WorkflowListUnresolvedItems', async () => [firstStop]);
    await hydrateWorkflowAttention();
    setBindingMock('WorkflowResolveGate', async () => undefined);

    await resolveWorkflowRun(firstStop, { kind: 'request-changes', note: 'revise' }, 0.5);
    expect(getWorkflowReceipt('run-refresh')?.kind).toBe('restarted');

    // A refresh returning the exact same stop preserves the receipt.
    await hydrateWorkflowAttention();
    expect(getWorkflowReceipt('run-refresh')?.kind).toBe('restarted');

    // A refresh returning a newer stop on the same run drops the stale receipt.
    setBindingMock('WorkflowListUnresolvedItems', async () => [{
      ...firstStop,
      endedAt: 2500,
    }]);
    await hydrateWorkflowAttention();
    expect(getWorkflowReceipt('run-refresh')).toBeUndefined();
  });

  it('keeps the approval receipt when approving a final gate routes the run straight to done', async () => {
    const parked = item('run-approve-done', {
      state: 'needs-human',
      reason: 'gate',
      currentPhaseId: 'review',
      endedAt: 1000,
    });
    overlayBindings([parked]);
    await loadWorkflowsOverlayData(['p1']);
    setBindingMock('WorkflowResolveGate', async () => undefined);

    await resolveWorkflowRun(parked, { kind: 'approve' }, 1.0);
    expect(getWorkflowReceipt('run-approve-done')?.kind).toBe('approved');

    // Final gate approval immediately completes the run; receipt stays for all-clear.
    applyWorkflowItemState({ itemId: 'run-approve-done', projectId: 'p1', from: 'needs-human', to: 'running' });
    applyWorkflowItemState({ itemId: 'run-approve-done', projectId: 'p1', from: 'running', to: 'done' });
    setBindingMock('WorkflowListUnresolvedItems', async () => [{
      ...parked,
      state: 'done',
      reason: '',
      endedAt: 2000,
    }]);
    await hydrateWorkflowAttention();
    expect(getWorkflowReceipt('run-approve-done')?.kind).toBe('approved');

    advanceWorkflowSweep(1, 'run-approve-done');
    expect(getWorkflowsOverlayTop()).toEqual({ level: 'all-clear' });
  });
});

describe('reads a reset superseded', () => {
  type Pending<T> = { promise: Promise<T>; resolve: (value: T) => void; reject: (error: Error) => void };
  function pending<T>(): Pending<T> {
    let resolve!: (value: T) => void;
    let reject!: (error: Error) => void;
    const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej; });
    return { promise, resolve, reject };
  }
  type Leftover<T> = { answer: Pending<T>; load: Promise<void> };
  // What each test leaves in flight; null when the test did not run.
  let attention: Leftover<WorkItem[]> | null = null;
  let failing: Leftover<WorkItem[]> | null = null;
  let answering: Leftover<WorkItem[]> | null = null;
  let waitingOnCatalog: Leftover<unknown> | null = null;

  // Runs after the reset that follows the last test, and nothing resets
  // after it, so it undoes what it starts.
  afterAll(async () => {
    if (attention) {
      attention.answer.resolve([item('run-stale')]);
      await attention.load;
      expect(getWorkflowRuns()).toEqual([]);
    }
    if (waitingOnCatalog) {
      waitingOnCatalog.answer.resolve({ baseBranch: 'main', workflows: [{ id: 'p1-flow', scope: 'project' }] });
      await waitingOnCatalog.load;
      expect(isWorkflowOverlayLoaded()).toBe(false);
      expect(getWorkflowCatalog('p1')).toBeUndefined();
    }

    // A load started after the reset owns the overlay state.
    noteProject('p-fresh', HOME_BACKEND);
    const catalog = pending<unknown>();
    setBindingMock('WorkflowListItems', async () => []);
    setBindingMock('WorkflowGetEngineState', async () => null);
    const listDefinitions = setBindingMock('WorkflowListDefinitions', () => catalog.promise);
    setBindingMock('WorkflowListItemCosts', async () => ({}));
    const fresh = loadWorkflowsOverlayData(['p-fresh']);
    try {
      await vi.waitFor(() => expect(listDefinitions).toHaveBeenCalledTimes(1));
      // An older failure neither reports nor ends the newer load.
      if (failing) {
        failing.answer.reject(new Error('engine is down'));
        await failing.load;
        expect(getWorkflowLoadError()).toBeNull();
        expect(getToasts()).toHaveLength(0);
        expect(isWorkflowLoading()).toBe(true);
      }
      // An older listing that answers now starts no project reads of its own,
      // which would supersede the newer load's.
      answering?.answer.resolve([item('run-stale')]);
      catalog.resolve({ baseBranch: 'main', workflows: [{ id: 'fresh-flow', scope: 'project' }] });
      await Promise.all([fresh, answering?.load]);
      expect(listDefinitions).toHaveBeenCalledTimes(1);
      expect(isWorkflowLoading()).toBe(false);
      expect(isWorkflowOverlayLoaded()).toBe(true);
      expect(getWorkflowCatalog('p-fresh')?.workflows[0].id).toBe('fresh-flow');
    } finally {
      trimColdCaches();
      forgetProject('p-fresh');
      resetBindingMocks();
    }
    expect(isWorkflowOverlayLoaded()).toBe(false);
    expect(getWorkflowCatalog('p-fresh')).toBeUndefined();
  });

  it('leaves an attention read and a failing overlay listing in flight at the end of the test', () => {
    const attentionAnswer = pending<WorkItem[]>();
    const failingAnswer = pending<WorkItem[]>();
    setBindingMock('WorkflowListUnresolvedItems', () => attentionAnswer.promise);
    setBindingMock('WorkflowListItems', () => failingAnswer.promise);
    setBindingMock('WorkflowGetEngineState', async () => ({ paused: true }));
    attention = { answer: attentionAnswer, load: hydrateWorkflowAttention() };
    failing = { answer: failingAnswer, load: loadWorkflowsOverlayData(['p1']) };
    expect(isWorkflowLoading()).toBe(true);
  });

  it('leaves an overlay listing that answers after the reset in flight at the end of the test', () => {
    const answer = pending<WorkItem[]>();
    setBindingMock('WorkflowListItems', () => answer.promise);
    setBindingMock('WorkflowGetEngineState', async () => ({ paused: true }));
    answering = { answer, load: loadWorkflowsOverlayData(['p1']) };
    expect(isWorkflowLoading()).toBe(true);
  });

  it('leaves an overlay load waiting on a project catalog at the end of the test', async () => {
    overlayBindings([item('run-1')]);
    const answer = pending<unknown>();
    const listDefinitions = setBindingMock('WorkflowListDefinitions', () => answer.promise);
    waitingOnCatalog = { answer, load: loadWorkflowsOverlayData(['p1']) };
    await vi.waitFor(() => expect(listDefinitions).toHaveBeenCalledWith('p1'));
    expect(isWorkflowOverlayLoaded()).toBe(false);
  });
});
