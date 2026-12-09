import { fireEvent, render, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { WorkItem, WorkflowItemDetail } from '../../types/workflow';
import WorkflowActionRow from './WorkflowActionRow.svelte';
import { getWorkflowsActionTargetForTest } from '../../stores/workflowCommands.svelte';
import { recordWorkflowReceipt } from '../../stores/workflowRuns.svelte';
import {
  getWorkflowArmedAction,
  getWorkflowsOverlayDialog,
  pushWorkflowRunDetail,
} from '../../stores/workflowsOverlay.svelte';
import { cancelWorkflowAutoAdvance } from '../../stores/workflowResolve';
import { getBindingMock, setBindingMock } from '../../../test/mocks/bindings-app';
import { setPageGrantsFromBootstrap } from '../../transport/scopes';
import { attachWorkflowRunMap, peekWorkflowRunMap } from '../../stores/workflowRunMap.svelte';
import { getToasts } from '../../stores/toast.svelte';
import { mapRun, mapUnit, mapView, phaseAttempt, skeletonPhase } from '../../../test/fixtures/runMap';

function item(over: Partial<WorkItem> = {}): WorkItem {
  return {
    id: 'run-1', projectId: 'p', goal: 'ship it', workflowId: 'port',
    state: 'needs-human', reason: 'gate', createdAt: 1,
    ...over,
  } as WorkItem;
}

function detail(over: Partial<WorkflowItemDetail> = {}): WorkflowItemDetail {
  return {
    item: { id: 'run-1' },
    checkPhaseIds: [],
    phases: [{ itemId: 'run-1', phaseId: 'port', attempt: 1, status: 'parked', startedAt: 1, threadId: 'thread-port' }],
    units: [], outputs: {}, artifacts: [], usage: { costUsd: 2 },
    ...over,
  } as unknown as WorkflowItemDetail;
}

function mount(over: Partial<WorkItem> = {}, props: Record<string, unknown> = {}) {
  return render(WorkflowActionRow, {
    item: { ...item(), ...over },
    detail: detail(),
    costUsd: 2,
    nextPhaseId: 'docs',
    failedUnitId: '',
    failedUnitThreadId: '',
    onToggleFirstDiff: vi.fn(),
    ...props,
  });
}

function actionButton(view: ReturnType<typeof mount>, id: string): HTMLButtonElement {
  const button = view.container.querySelector(`[data-action-id="${id}"]`);
  if (!button) throw new Error(`no action ${id} on this row`);
  return button as HTMLButtonElement;
}

describe('WorkflowActionRow', () => {
  beforeEach(() => {
    setPageGrantsFromBootstrap(false);
    setBindingMock('WorkflowResolveGate', async () => undefined);
    setBindingMock('WorkflowCancelItem', async () => undefined);
    setBindingMock('WorkflowDropUnit', async () => undefined);
    setBindingMock('WorkflowRetryUnit', async () => undefined);
    setBindingMock('WorkflowRetryFailedUnits', async () => undefined);
    pushWorkflowRunDetail('run-1');
  });

  afterEach(() => {
    cancelWorkflowAutoAdvance();
    setPageGrantsFromBootstrap(false);
  });

  it('renders the gate row, primary first, with its §8 key hint', () => {
    const view = mount();
    const labels = [...view.container.querySelectorAll('[data-testid="workflow-action"]')]
      .map((node) => node.textContent?.trim());
    expect(labels[0]).toContain('Approve → docs');
    expect(labels[0]).toContain('a');
    expect(labels).toHaveLength(2);
  });

  // D32: no row spawns a thread any more. The unit row keeps `Take over unit`,
  // which detaches the unit and opens the thread it is already running in.
  it('offers no thread-spawning action on a parked run', () => {
    for (const over of [
      { reason: 'gate' }, { reason: 'question' }, { reason: 'stuck' },
      { reason: 'paused' }, { reason: 'taken-over' },
      { state: 'failed', reason: 'check-failed-genuine' }, { state: 'done', reason: '' },
    ]) {
      const view = mount(over);
      const ids = [...view.container.querySelectorAll('[data-testid="workflow-action"]')]
        .map((node) => node.getAttribute('data-action-id'));
      expect(ids).not.toContain('take-over');
      expect(ids).not.toContain('open-in-thread');
      view.unmount();
    }
  });

  it('takes over a failed unit through the engine edge before opening its thread', async () => {
    setBindingMock('WorkflowTakeOverUnit', async () => undefined);
    setBindingMock('GetThread', async () => ({ id: 'unit-thread', title: 'unit' }));
    // Then it opens the unit's thread in a pane.
    setBindingMock('SwitchThread', async () => ({ id: 'unit-thread', title: 'unit' }));
    const view = mount({ reason: 'unit-failed' }, { failedUnitId: 'port-3', failedUnitThreadId: 'unit-thread' });
    await fireEvent.click(actionButton(view, 'take-over-unit'));
    await waitFor(() => expect(getBindingMock('WorkflowTakeOverUnit')).toHaveBeenCalledWith('run-1', 'port-3'));
  });

  it('approves through the verified decision string', async () => {
    const view = mount();
    await fireEvent.click(actionButton(view, 'approve'));
    await waitFor(() => expect(getBindingMock('WorkflowResolveGate')).toHaveBeenCalledWith('run-1', 'approve', ''));
  });

  it('opens an inline note for Request changes and commits it as loop feedback', async () => {
    const view = mount();
    await fireEvent.click(actionButton(view, 'request-changes'));
    const note = await view.findByTestId('workflow-note-input');
    await fireEvent.input(note, { target: { value: 'use the shared helper' } });
    await fireEvent.submit(view.getByTestId('workflow-note-form'));
    await waitFor(() => expect(getBindingMock('WorkflowResolveGate'))
      .toHaveBeenCalledWith('run-1', 'reject', 'use the shared helper'));
  });

  it('sends a question answer from the footer input and disables Send until it has text', async () => {
    setBindingMock('WorkflowAnswerQuestion', async () => undefined);
    const view = mount({ reason: 'question' });
    expect(view.getByTestId('workflow-answer-send')).toBeDisabled();
    await fireEvent.input(view.getByTestId('workflow-answer-input'), { target: { value: 'use v2' } });
    await fireEvent.submit(view.getByTestId('workflow-answer-form'));
    await waitFor(() => expect(getBindingMock('WorkflowAnswerQuestion')).toHaveBeenCalledWith('run-1', 'use v2'));
  });

  it('routes discard to the loss preview instead of destroying anything', async () => {
    const view = mount({ state: 'done', reason: '' });
    await fireEvent.click(actionButton(view, 'discard'));
    expect(getWorkflowsOverlayDialog()).toBe('discard');
    expect(getBindingMock('WorkflowDiscardItem')).toBeUndefined();
  });

  // Once a run is disposed its merge, PR and discard are spent; what is left
  // is removing a worktree still on disk, armed like every destructive step.
  it('offers a disposed run only its cleanup, armed, and runs it on confirm', async () => {
    setBindingMock('WorkflowCleanupItem', async () => ({ removed: ['/wt/run-1'], retained: [] }));
    const view = mount({
      state: 'done', reason: '', worktreePath: '/wt/run-1',
      disposition: { action: 'pr', prRef: 'https://example.test/pr/1', policy: 'manual', at: 1 },
    } as Partial<WorkItem>, { detail: detail({ treeCheckout: true }) });
    const ids = [...view.container.querySelectorAll('[data-action-id]')].map((button) => button.getAttribute('data-action-id'));
    expect(ids).toEqual(['cleanup', 'back']);
    expect(actionButton(view, 'cleanup').textContent).toContain('Remove worktree');
    await fireEvent.click(actionButton(view, 'cleanup'));
    expect(getBindingMock('WorkflowCleanupItem')).not.toHaveBeenCalled();
    await waitFor(() => expect(actionButton(view, 'cleanup').textContent).toContain('confirm?'));
    await fireEvent.click(actionButton(view, 'cleanup'));
    await waitFor(() => expect(getBindingMock('WorkflowCleanupItem')).toHaveBeenCalledWith('run-1'));
  });

  it('offers a retry when an earlier cleanup kept a worktree, and nothing once all are gone', () => {
    const disposed = { state: 'done', reason: '', disposition: { action: 'merged', policy: 'manual', at: 1, cleanupFailed: true } };
    const retry = mount({ ...disposed, worktreePath: '' } as Partial<WorkItem>);
    expect(actionButton(retry, 'cleanup').textContent).toContain('Retry cleanup');
    retry.unmount();
    const clean = mount({ ...disposed, worktreePath: '', disposition: { action: 'merged', policy: 'manual', at: 1 } } as Partial<WorkItem>);
    expect(clean.container.querySelector('[data-action-id="cleanup"]')).toBeNull();
  });

  // A cancelled root with no checkout of its own can still hold its called
  // runs' checkouts; the tree-wide answer is what offers the cleanup.
  it("offers a cancelled root the cleanup of its tree's checkouts", () => {
    const view = mount({ state: 'cancelled', reason: '', worktreePath: '' }, { detail: detail({ treeCheckout: true }) });
    expect(actionButton(view, 'cleanup').textContent).toContain('Remove worktree');
    view.unmount();
    const empty = mount({ state: 'cancelled', reason: '', worktreePath: '' }, { detail: detail({ treeCheckout: false }) });
    expect(empty.container.querySelector('[data-action-id="cleanup"]')).toBeNull();
  });

  // A merge or PR from this row records a session receipt, which replaces the
  // row; under `cleanup: manual` the worktree is still there, and removing it
  // stays reachable beside the receipt.
  it('keeps the cleanup beside the receipt of a merge that left the worktree', async () => {
    setBindingMock('WorkflowCleanupItem', async () => ({ removed: ['/wt/run-1'], retained: [] }));
    recordWorkflowReceipt({ itemId: 'run-1', kind: 'merged', message: 'Merged to main', costUsd: 1 });
    const view = mount({
      state: 'done', reason: '', worktreePath: '/wt/run-1',
      disposition: { action: 'merged', policy: 'manual', at: 1 },
    } as Partial<WorkItem>, { detail: detail({ treeCheckout: true }) });
    expect(view.getByTestId('workflow-resolved-receipt')).toHaveTextContent('Merged to main');
    const ids = [...view.container.querySelectorAll('[data-action-id]')].map((button) => button.getAttribute('data-action-id'));
    expect(ids).toEqual(['cleanup']);
    await fireEvent.click(actionButton(view, 'cleanup'));
    await waitFor(() => expect(actionButton(view, 'cleanup').textContent).toContain('confirm?'));
    await fireEvent.click(actionButton(view, 'cleanup'));
    await waitFor(() => expect(getBindingMock('WorkflowCleanupItem')).toHaveBeenCalledWith('run-1'));
  });

  it('arms Stop this run before it fires, and the label says so', async () => {
    const view = mount({ state: 'running', reason: '' });
    const stop = actionButton(view, 'cancel');
    await fireEvent.click(stop);
    expect(getWorkflowArmedAction()).toContain('cancel:run-1');
    expect(getBindingMock('WorkflowCancelItem')).not.toHaveBeenCalled();
    await waitFor(() => expect(actionButton(view, 'cancel').textContent).toContain('confirm?'));
    await fireEvent.click(actionButton(view, 'cancel'));
    await waitFor(() => expect(getBindingMock('WorkflowCancelItem')).toHaveBeenCalledWith('run-1'));
  });

  it('arms Drop unit and names the unit it drops', async () => {
    const view = mount({ reason: 'unit-failed' }, { failedUnitId: 'port-3' });
    await fireEvent.click(actionButton(view, 'drop-unit'));
    expect(getBindingMock('WorkflowDropUnit')).not.toHaveBeenCalled();
    await fireEvent.click(actionButton(view, 'drop-unit'));
    await waitFor(() => expect(getBindingMock('WorkflowDropUnit')).toHaveBeenCalledWith('run-1', 'port-3', ''));
  });

  it('refuses a unit action with no failed unit rather than sending an empty id', async () => {
    const view = mount({ reason: 'unit-failed' }, { failedUnitId: '' });
    await fireEvent.click(actionButton(view, 'retry-unit'));
    expect(getBindingMock('WorkflowRetryUnit')).not.toHaveBeenCalled();
    await fireEvent.click(actionButton(view, 'retry-failed-units'));
    expect(getBindingMock('WorkflowRetryFailedUnits')).not.toHaveBeenCalled();
  });

  // The usage-limit recovery: one action for the whole attempt, no unit id, and
  // no confirm to arm — it re-runs work rather than destroying any.
  it('repairs every failed unit in one call, without arming', async () => {
    const view = mount({ reason: 'unit-failed' }, { failedUnitId: 'port-3' });
    await fireEvent.click(actionButton(view, 'retry-failed-units'));
    await waitFor(() => expect(getBindingMock('WorkflowRetryFailedUnits')).toHaveBeenCalledWith('run-1', ''));
    expect(getBindingMock('WorkflowRetryUnit')).not.toHaveBeenCalled();
  });

  describe('§8 key target', () => {
    it('binds `u` to the whole-attempt repair on the unit-failed row', async () => {
      mount({ reason: 'unit-failed' }, { failedUnitId: 'port-3' });
      getWorkflowsActionTargetForTest()?.action('u');
      await waitFor(() => expect(getBindingMock('WorkflowRetryFailedUnits')).toHaveBeenCalledWith('run-1', ''));
    });

    it('maps a / r / t onto this row and Enter onto the first diff file', async () => {
      const onToggleFirstDiff = vi.fn();
      mount({}, { onToggleFirstDiff });
      const target = getWorkflowsActionTargetForTest();
      expect(target).not.toBeNull();

      target?.action('a');
      await waitFor(() => expect(getBindingMock('WorkflowResolveGate')).toHaveBeenCalledWith('run-1', 'approve', ''));
      target?.enter();
      expect(onToggleFirstDiff).toHaveBeenCalledTimes(1);
    });

    it('focuses the answer input on `a` for a question — there is nothing to commit yet', async () => {
      const view = mount({ reason: 'question' });
      getWorkflowsActionTargetForTest()?.action('a');
      await waitFor(() => expect(document.activeElement).toBe(view.getByTestId('workflow-answer-input')));
    });

    it('commits the open note on Enter', async () => {
      const view = mount();
      await fireEvent.click(actionButton(view, 'request-changes'));
      await view.findByTestId('workflow-note-input');
      getWorkflowsActionTargetForTest()?.enter();
      await waitFor(() => expect(getBindingMock('WorkflowResolveGate')).toHaveBeenCalledWith('run-1', 'reject', ''));
    });

    it('ignores a key on a row the human has already resolved', () => {
      recordWorkflowReceipt({ itemId: 'run-1', kind: 'approved', message: 'Approved', costUsd: 1 });
      mount();
      getWorkflowsActionTargetForTest()?.action('a');
      expect(getBindingMock('WorkflowResolveGate')).not.toHaveBeenCalled();
    });
  });

  it('shows the session receipt with a way back instead of the action row', () => {
    recordWorkflowReceipt({ itemId: 'run-1', kind: 'approved', message: 'Approved — routing to docs', costUsd: 1 });
    const view = mount();
    expect(view.getByTestId('workflow-resolved-receipt')).toHaveTextContent('Approved — routing to docs');
    expect(view.getByTestId('workflow-receipt-back')).toBeInTheDocument();
    expect(view.container.querySelector('[data-testid="workflow-action"]')).toBeNull();
  });

  describe('remote posture (§10)', () => {
    it('disables every action with an ungranted tooltip', () => {
      setPageGrantsFromBootstrap(true);
      const view = mount();
      const buttons = [...view.container.querySelectorAll('[data-testid="workflow-action"]')] as HTMLButtonElement[];
      expect(buttons.length).toBeGreaterThan(0);
      for (const button of buttons) {
        expect(button.disabled).toBe(true);
        expect(button.title).toBe('Not granted to this device');
      }
    });

    it('ignores the §8 keys too — the guard is not just visual', () => {
      setPageGrantsFromBootstrap(true);
      mount();
      getWorkflowsActionTargetForTest()?.action('a');
      expect(getBindingMock('WorkflowResolveGate')).not.toHaveBeenCalled();
    });

    it('refuses the whole-attempt repair in a view-only session, by click and by key', async () => {
      setPageGrantsFromBootstrap(true);
      const view = mount({ reason: 'unit-failed' }, { failedUnitId: 'port-3' });
      await fireEvent.click(actionButton(view, 'retry-failed-units'));
      getWorkflowsActionTargetForTest()?.action('u');
      expect(getBindingMock('WorkflowRetryFailedUnits')).not.toHaveBeenCalled();
    });
  });

  describe('work placed on another computer', () => {
    const GPU = '6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f';
    const releases: Array<() => void> = [];

    afterEach(() => {
      for (const release of releases.splice(0)) release();
    });

    // The detail's map attaches the run map; the row reads placement from it.
    async function placeRun(placed: boolean): Promise<void> {
      const at = placed ? { computer: GPU, computerName: 'GPU box' } : {};
      setBindingMock('WorkflowGetRunMap', async () => mapView([mapRun('run-1', {
        skeleton: [skeletonPhase('port', { shape: 'fan-out', ...at })],
        phases: [phaseAttempt('port', { status: 'running', endedAt: 0, ...at })],
        units: [mapUnit('port-3', { status: 'failed', ...at })],
      })]));
      const attachment = attachWorkflowRunMap('run-1');
      releases.push(() => attachment.release());
      await waitFor(() => expect(peekWorkflowRunMap('run-1')).not.toBeNull());
    }

    it('disables Open phase thread on a placed attempt and says where to open it', async () => {
      setBindingMock('GetThread', async () => ({ id: 'thread-port', title: 'port' }));
      await placeRun(true);
      const view = mount({ state: 'running', reason: '' });
      const reason = 'Runs on GPU box; open it from that computer';
      await waitFor(() => expect(actionButton(view, 'open-phase-thread')).toBeDisabled());
      expect(actionButton(view, 'open-phase-thread').title).toBe(reason);
      expect(view.getByTestId('workflow-action-unavailable')).toHaveTextContent(`${reason}.`);
      await fireEvent.click(actionButton(view, 'open-phase-thread'));
      expect(getBindingMock('GetThread')).not.toHaveBeenCalled();
    });

    it('keeps Open phase thread for an attempt on the run’s own computer', async () => {
      setBindingMock('GetThread', async () => ({ id: 'thread-port', title: 'port' }));
      setBindingMock('SwitchThread', async () => ({ id: 'thread-port', title: 'port' }));
      await placeRun(false);
      const view = mount({ state: 'running', reason: '' });
      expect(actionButton(view, 'open-phase-thread')).toBeEnabled();
      expect(view.queryByTestId('workflow-action-unavailable')).toBeNull();
      await fireEvent.click(actionButton(view, 'open-phase-thread'));
      await waitFor(() => expect(getBindingMock('GetThread')).toHaveBeenCalledWith('thread-port'));
    });

    it('disables Take over unit on a placed unit, by click and by key, and says why', async () => {
      setBindingMock('WorkflowTakeOverUnit', async () => undefined);
      await placeRun(true);
      const view = mount({ reason: 'unit-failed' }, { failedUnitId: 'port-3', failedUnitThreadId: '' });
      const reason = 'Runs on GPU box; take over is not available for work on another computer';
      await waitFor(() => expect(actionButton(view, 'take-over-unit')).toBeDisabled());
      expect(actionButton(view, 'take-over-unit').title).toBe(reason);
      expect(view.getByTestId('workflow-action-unavailable')).toHaveTextContent(`${reason}.`);
      // The unit's other repairs still run from here.
      expect(actionButton(view, 'retry-unit')).toBeEnabled();
      getWorkflowsActionTargetForTest()?.action('t');
      expect(getBindingMock('WorkflowTakeOverUnit')).not.toHaveBeenCalled();
      expect(getToasts().map((toast) => toast.message)).toContain(`${reason}.`);
    });

    it('keeps Take over unit for a unit on the run’s own computer', async () => {
      await placeRun(false);
      const view = mount({ reason: 'unit-failed' }, { failedUnitId: 'port-3' });
      expect(actionButton(view, 'take-over-unit')).toBeEnabled();
    });
  });
});
