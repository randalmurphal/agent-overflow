import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { WorkItem } from '../types/workflow';
import type { WorkflowActionBindings } from './workflowActions';
import { WORKFLOW_AUTO_ADVANCE_MS, cancelWorkflowAutoAdvance, resolveWorkflowRun } from './workflowResolve';
import {
  getWorkflowReceipt,
  hydrateWorkflowAttention,
} from './workflowRuns.svelte';
import {
  getWorkflowArmedAction,
  getWorkflowsOverlayRunId,
  getWorkflowsOverlayTop,
  isWorkflowSweepActive,
  pushWorkflowRunDetail,
  setWorkflowArmedAction,
} from './workflowsOverlay.svelte';
import { getToasts, removeToast } from './toast.svelte';
import { getBindingMock, setBindingMock } from '../../test/mocks/bindings-app';
import { answerAsV0019, methodNotFound } from '../../test/helpers/olderComputer';

function item(id: string, endedAt: number): WorkItem {
  return { id, projectId: 'p', state: 'needs-human', reason: 'gate', endedAt, createdAt: endedAt } as WorkItem;
}

function bindings(over: Partial<WorkflowActionBindings> = {}): WorkflowActionBindings {
  return {
    answerQuestion: vi.fn(async () => undefined),
    cancelItem: vi.fn(async () => undefined),
    cleanupItem: vi.fn(async () => ({ removed: [], retained: [] })),
    completeTakeover: vi.fn(async () => undefined),
    createPR: vi.fn(async () => ({ prRef: '#1' })),
    discardItem: vi.fn(async () => ({ discarded: { removedWorktrees: [] } })),
    dropUnit: vi.fn(async () => undefined),
    mergeItem: vi.fn(async () => ({ base: 'main', mode: 'ff', sha: 'abc' })),
    pauseItem: vi.fn(async () => undefined),
    pauseItemAndEndSessions: vi.fn(async () => undefined),
    requestSoftStop: vi.fn(async () => undefined),
    resolveGate: vi.fn(async () => undefined),
    resumeItem: vi.fn(async () => undefined),
    rerunItem: vi.fn(async () => undefined),
    retryUnit: vi.fn(async () => undefined),
    retryFailedUnits: vi.fn(async () => undefined),
    ...over,
  };
}

function clearToasts(): void {
  for (const toast of getToasts().slice()) removeToast(toast.id);
}

describe('resolveWorkflowRun', () => {
  const parked = [item('run-1', 10), item('run-2', 20)];

  beforeEach(async () => {
    vi.useFakeTimers();
    clearToasts();
    setBindingMock('WorkflowListUnresolvedItems', async () => parked);
    await hydrateWorkflowAttention();
  });

  afterEach(() => {
    cancelWorkflowAutoAdvance();
    vi.useRealTimers();
    clearToasts();
  });

  it('records the session receipt and toasts it', async () => {
    expect(await resolveWorkflowRun(parked[0], { kind: 'approve' }, 1.5, bindings())).toBe(true);
    expect(getWorkflowReceipt('run-1')).toMatchObject({ kind: 'approved', costUsd: 1.5 });
    expect(getToasts().at(-1)).toMatchObject({ type: 'success' });
  });

  // The whole-attempt repair is not a second path: it goes through the same
  // dispatch → receipt → toast → sweep steps every other action does.
  it('runs the whole-attempt unit repair through the one resolution path', async () => {
    const deps = bindings();
    expect(await resolveWorkflowRun(parked[0], { kind: 'retry-failed-units', note: '' }, 4, deps)).toBe(true);
    expect(deps.retryFailedUnits).toHaveBeenCalledWith('run-1', '');
    expect(getWorkflowReceipt('run-1')).toMatchObject({ kind: 'restarted', costUsd: 4 });
    expect(getToasts().at(-1)).toMatchObject({ type: 'success' });
  });

  it('disarms whatever confirm was armed', async () => {
    setWorkflowArmedAction('discard:run-1');
    await resolveWorkflowRun(parked[0], { kind: 'approve' }, 0, bindings());
    expect(getWorkflowArmedAction()).toBeNull();
  });

  it('records no receipt for pause and stop — the park is the receipt', async () => {
    expect(await resolveWorkflowRun(parked[0], { kind: 'pause' }, 0, bindings())).toBe(true);
    expect(getWorkflowReceipt('run-1')).toBeUndefined();
    expect(getToasts().at(-1)).toMatchObject({ type: 'info', message: expect.stringContaining('Paused') });

    clearToasts();
    expect(await resolveWorkflowRun(parked[0], { kind: 'cancel' }, 0, bindings())).toBe(true);
    expect(getToasts().at(-1)).toMatchObject({ type: 'info', message: expect.stringContaining('Stopping') });
  });

  // A cleanup leaves the run's state alone: no receipt, the sweep stays put,
  // and a checkout it kept reads as a warning rather than a success.
  it('toasts a cleanup at its own level and records no receipt', async () => {
    pushWorkflowRunDetail('run-1', { sweep: true, sweepIndex: 0 });
    const deps = bindings({
      cleanupItem: vi.fn(async () => ({ removed: [], retained: [{ path: '/wt/run-1', reason: '1 uncommitted or untracked file' }] })),
    });
    expect(await resolveWorkflowRun(parked[0], { kind: 'cleanup' }, 0, deps)).toBe(true);
    expect(deps.cleanupItem).toHaveBeenCalledWith('run-1');
    expect(getWorkflowReceipt('run-1')).toBeUndefined();
    expect(getToasts().at(-1)).toMatchObject({ type: 'warning', message: expect.stringContaining('/wt/run-1') });
    vi.advanceTimersByTime(WORKFLOW_AUTO_ADVANCE_MS * 2);
    expect(getWorkflowsOverlayRunId()).toBe('run-1');
  });

  // A computer on v0.0.19 cannot end sessions: the person reads its
  // refusal, not that they ended, and nothing is paused in their place.
  it('says a computer on v0.0.19 cannot end sessions when asked to pause and end them', async () => {
    answerAsV0019();
    expect(await resolveWorkflowRun(parked[0], { kind: 'pause', endSessions: true }, 0)).toBe(false);
    expect(getToasts().at(-1)).toMatchObject({
      type: 'error',
      message: `${methodNotFound().message} Pause still pauses the run.`,
    });
    expect(getBindingMock('WorkflowPauseItem')).not.toHaveBeenCalled();
  });

  it('auto-advances the sweep after the receipt has had time to read', async () => {
    pushWorkflowRunDetail('run-1', { sweep: true, sweepIndex: 0 });
    await resolveWorkflowRun(parked[0], { kind: 'approve' }, 0, bindings());
    expect(getWorkflowsOverlayRunId()).toBe('run-1');
    await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS);
    expect(getWorkflowsOverlayRunId()).toBe('run-2');
  });

  it('lands on all-clear once the last parked run is resolved', async () => {
    pushWorkflowRunDetail('run-1', { sweep: true, sweepIndex: 0 });
    await resolveWorkflowRun(parked[0], { kind: 'approve' }, 0, bindings());
    await resolveWorkflowRun(parked[1], { kind: 'approve' }, 0, bindings());
    await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS);
    expect(getWorkflowsOverlayTop()).toEqual({ level: 'all-clear' });
  });

  // `cleanup: manual`: a merge lands the branch and leaves the worktree, so
  // the receipt keeps `Remove worktree` beside it. Moving on would take that
  // button away 650ms after it appeared.
  describe('a disposition from the sweep', () => {
    const landed = { id: 'run-1', projectId: 'p', state: 'done', reason: '', endedAt: 10, createdAt: 10 } as WorkItem;
    const disposed = { ...landed, disposition: JSON.stringify({ action: 'merged', policy: 'manual', at: 20 }) };
    const answer = (treeCheckout: boolean) => ({ item: disposed, treeCheckout, phases: [], units: [], children: [] });

    beforeEach(async () => {
      setBindingMock('WorkflowListUnresolvedItems', async () => [landed, parked[1]]);
      await hydrateWorkflowAttention();
      pushWorkflowRunDetail('run-1', { sweep: true, sweepIndex: 0 });
    });

    it('stays on a receipt that keeps the worktree cleanup', async () => {
      const read = setBindingMock('WorkflowGetItem', async () => answer(true));
      await resolveWorkflowRun(landed, { kind: 'merge' }, 0, bindings());
      await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS * 4);
      expect(read).toHaveBeenCalledWith('run-1');
      expect(getWorkflowsOverlayRunId()).toBe('run-1');
      expect(getWorkflowReceipt('run-1')?.kind).toBe('merged');
    });

    it('moves on when the landing left nothing on disk', async () => {
      setBindingMock('WorkflowGetItem', async () => answer(false));
      await resolveWorkflowRun(landed, { kind: 'merge' }, 0, bindings());
      await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS);
      expect(getWorkflowsOverlayRunId()).toBe('run-2');
    });

    it('stays on the receipt when its cleanup runs before the advance reads the run', async () => {
      let removed = false;
      setBindingMock('WorkflowGetItem', async () => answer(!removed));
      await resolveWorkflowRun(landed, { kind: 'merge' }, 0, bindings());
      // The person removes the worktree before the advance timer fires.
      const cleanupItem = vi.fn(async () => {
        removed = true;
        return { removed: ['/wt/run-1'], retained: [] };
      });
      await resolveWorkflowRun(disposed, { kind: 'cleanup' }, 0, bindings({ cleanupItem }));
      await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS * 4);
      expect(cleanupItem).toHaveBeenCalledWith('run-1');
      expect(getWorkflowsOverlayRunId()).toBe('run-1');
      expect(getWorkflowReceipt('run-1')?.kind).toBe('merged');
    });

    it('drops the advance when the pane session ends while the run is read', async () => {
      let answerRead!: (value: ReturnType<typeof answer>) => void;
      setBindingMock('WorkflowGetItem', () => new Promise((resolve) => { answerRead = resolve; }));
      await resolveWorkflowRun(landed, { kind: 'merge' }, 0, bindings());
      await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS);
      cancelWorkflowAutoAdvance();
      answerRead(answer(false));
      await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS * 4);
      expect(getWorkflowsOverlayRunId()).toBe('run-1');
    });
  });

  it('stays put when the human is not sweeping', async () => {
    pushWorkflowRunDetail('run-1', { sweep: false, sweepIndex: -1 });
    await resolveWorkflowRun(parked[0], { kind: 'approve' }, 0, bindings());
    await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS * 4);
    expect(getWorkflowsOverlayRunId()).toBe('run-1');
  });

  // A run opened outside the sweep (the composer's tray) while an advance
  // is pending stays on screen.
  it('drops a pending advance once the person leaves the sweep', async () => {
    pushWorkflowRunDetail('run-1', { sweep: true, sweepIndex: 0 });
    await resolveWorkflowRun(parked[0], { kind: 'approve' }, 0, bindings());
    pushWorkflowRunDetail('run-9', { sweep: false, sweepIndex: -1 });
    await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS * 4);
    expect(getWorkflowsOverlayRunId()).toBe('run-9');
    expect(isWorkflowSweepActive()).toBe(false);
  });

  it('drops a pending advance when the pane session ends', async () => {
    pushWorkflowRunDetail('run-1', { sweep: true, sweepIndex: 0 });
    await resolveWorkflowRun(parked[0], { kind: 'approve' }, 0, bindings());
    cancelWorkflowAutoAdvance();
    await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS * 4);
    expect(getWorkflowsOverlayRunId()).toBe('run-1');
  });

  it('reports a failure and leaves the run where it was', async () => {
    pushWorkflowRunDetail('run-1', { sweep: true, sweepIndex: 0 });
    const failing = bindings({ resolveGate: vi.fn(async () => { throw new Error('engine is down'); }) });
    expect(await resolveWorkflowRun(parked[0], { kind: 'approve' }, 0, failing)).toBe(false);
    expect(getWorkflowReceipt('run-1')).toBeUndefined();
    expect(getToasts().at(-1)).toMatchObject({ type: 'error' });
    await vi.advanceTimersByTimeAsync(WORKFLOW_AUTO_ADVANCE_MS * 4);
    expect(getWorkflowsOverlayRunId()).toBe('run-1');
  });
});
