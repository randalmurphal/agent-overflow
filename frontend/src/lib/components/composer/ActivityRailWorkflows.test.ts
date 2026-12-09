import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import { tick } from 'svelte';
import ActivityRailHost from '../../../test/mocks/ActivityRailTestHost.svelte';
import { buildPane, makeThread } from '../../../test/helpers/chat';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import {
  applyWorkflowItemState,
  applyWorkflowPhaseState,
  hydrateWorkflowAttention,
} from '../../stores/workflowRuns.svelte';
import { getWorkflowsOverlayRunId, isWorkflowSweepActive } from '../../stores/workflowsOverlay.svelte';
import { getPaneLayoutItems, setMainPaneLayoutForTest, setPaneLayoutItemsForTest } from '../../stores/paneLayout.svelte';
import { installToolPanes, isToolOpen, resetToolPanesForTest } from '../../stores/toolPanes.svelte';
import type { WorkItem } from '../../types/workflow';
import { __runningElapsedTickerActiveForTest } from '../chat/useRunningElapsed.svelte';

const THREAD = 'thread-wf';

function run(id: string, over: Partial<WorkItem> = {}): WorkItem {
  return {
    id, projectId: 'p1', workflowId: 'migrate', goal: `goal ${id}`, state: 'running', reason: '',
    createdAt: Date.now() - 5 * 60_000, originThreadId: THREAD, ...over,
  } as WorkItem;
}

async function mountRail(rows: WorkItem[]) {
  setBindingMock('WorkflowListUnresolvedItems', async () => rows);
  await hydrateWorkflowAttention();
  const pane = await buildPane(makeThread({ id: THREAD }));
  const view = render(ActivityRailHost, { props: { pane } });
  await tick();
  return { pane, view };
}

describe('bound workflow runs in the background tray', () => {
  beforeEach(() => {
    resetToolPanesForTest();
    setMainPaneLayoutForTest();
    setPaneLayoutItemsForTest([{ id: 'main', paneId: 'main', kind: 'thread', widthPx: 640 }]);
    installToolPanes();
    setBindingMock('ListLiveBackgroundTasks', async () => []);
  });
  afterEach(() => {
    resetToolPanesForTest();
    setMainPaneLayoutForTest();
  });

  it('hides the rail for a thread with no live bound runs', async () => {
    const { view } = await mountRail([
      run('done', { state: 'done' }),
      run('child', { parentItemId: 'root' }),
      run('elsewhere', { originThreadId: 'other' }),
    ]);
    expect(view.queryByTestId('activity-rail')).toBeNull();
  });

  it('counts a running run in Background and lists what it is doing', async () => {
    const { view } = await mountRail([run('run-1', { phaseCount: 3, currentPhaseOrdinal: 2 })]);
    const toggle = await view.findByTestId('activity-rail-background-toggle');
    expect(view.getByTestId('activity-rail-background-count').textContent?.trim()).toBe('1');
    expect(view.getByTestId('activity-rail-background-pulse')).toBeTruthy();
    expect(toggle.dataset.attention).toBeUndefined();
    expect(toggle.getAttribute('aria-label')).toBe('Background 1');

    await fireEvent.click(toggle);
    expect(view.getByTestId('activity-rail-background-running-label').textContent?.trim()).toBe('1 running');
    const row = view.getByTestId('workflow-run-tray-row');
    expect(row.dataset.runState).toBe('running');
    expect(row.getAttribute('aria-label')).toBe('Running: Open goal run-1 in workflows');
    expect(row.querySelector('[data-testid="workflow-run-tray-row-state"]')?.textContent).toBe('Running');
    expect(row.querySelector('[data-testid="workflow-run-tray-row-meta"]')?.textContent).toBe('phase 2/3 · 5m');
    expect(row.querySelector('[data-testid="workflow-run-tray-row-signal"]')).toBeNull();

    applyWorkflowPhaseState({ itemId: 'run-1', phaseId: 'port', attempt: 1, status: 'running', unitId: 'unit-a' } as never);
    await tick();
    expect(row.querySelector('[data-testid="workflow-run-tray-row-meta"]')?.textContent).toBe('unit-a · running');
  });

  it('tints the toggle amber and names the reason while a bound run needs a human', async () => {
    const { view } = await mountRail([
      run('run-1'),
      run('parked', { state: 'needs-human', reason: 'gate', currentPhaseId: 'review', startedAt: Date.now() - 2 * 3_600_000 }),
    ]);
    const toggle = await view.findByTestId('activity-rail-background-toggle');
    const count = view.getByTestId('activity-rail-background-count');
    expect(count.textContent?.trim()).toBe('2');
    expect(count.className).toContain('text-warning');
    expect(view.getByTestId('activity-rail-background-pulse').className).toContain('bg-warning');
    expect(toggle.dataset.attention).toBe('true');
    expect(toggle.getAttribute('aria-label')).toBe('Background 2, needs attention');

    await fireEvent.click(toggle);
    expect(view.getByTestId('activity-rail-background-running-label').textContent?.trim()).toBe('1 running · 1 needs attention');
    const rows = view.getAllByTestId('workflow-run-tray-row');
    expect(rows.map((row) => row.dataset.itemId)).toEqual(['parked', 'run-1']);
    expect(rows[0].querySelector('[data-testid="workflow-run-tray-row-state"]')?.textContent).toBe('Review gate');
    expect(rows[0].getAttribute('aria-label')).toBe('Review gate: Open goal parked in workflows');
    expect(rows[0].querySelector('[data-testid="workflow-run-tray-row-signal"]')).not.toBeNull();
    expect(rows[0].querySelector('[data-testid="workflow-run-tray-row-meta"]')?.textContent).toBe('review · parked 2h');

    // Resolving the parked run drops the tint; finishing the other hides the rail.
    applyWorkflowItemState({ itemId: 'parked', projectId: 'p1', from: 'needs-human', to: 'done' });
    await tick();
    expect(toggle.dataset.attention).toBeUndefined();
    expect(view.getByTestId('activity-rail-background-running-label').textContent?.trim()).toBe('1 running');
    applyWorkflowItemState({ itemId: 'run-1', projectId: 'p1', from: 'running', to: 'done' });
    await tick();
    expect(view.queryByTestId('activity-rail')).toBeNull();
  });

  // The tray stays open in the thread's prefs after its last row leaves and
  // the rail hides; nothing on screen reads the clock then.
  it('releases the shared clock when the open tray loses its last row', async () => {
    const { view } = await mountRail([run('run-1')]);
    await fireEvent.click(await view.findByTestId('activity-rail-background-toggle'));
    expect(__runningElapsedTickerActiveForTest()).toBe(true);
    applyWorkflowItemState({ itemId: 'run-1', projectId: 'p1', from: 'running', to: 'done' });
    await tick();
    expect(view.queryByTestId('activity-rail')).toBeNull();
    expect(__runningElapsedTickerActiveForTest()).toBe(false);
  });

  it('reads "needs attention", not idle, when the only rows are parked', async () => {
    const { view } = await mountRail([run('parked', { state: 'needs-human', reason: 'question' })]);
    await fireEvent.click(await view.findByTestId('activity-rail-background-toggle'));
    expect(view.getByTestId('activity-rail-background-running-label').textContent?.trim()).toBe('1 needs attention');
    expect(view.queryByTestId('activity-rail-background-stop-all')).toBeNull();
  });

  it('opens the run in the Workflows pane beside the thread, outside the sweep', async () => {
    const { view } = await mountRail([run('parked', { state: 'needs-human', reason: 'gate' })]);
    await fireEvent.click(await view.findByTestId('activity-rail-background-toggle'));
    await fireEvent.click(view.getByTestId('workflow-run-tray-row'));
    expect(isToolOpen('workflows')).toBe(true);
    expect(getWorkflowsOverlayRunId()).toBe('parked');
    expect(isWorkflowSweepActive()).toBe(false);
    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['main', 'tool-workflows']);
  });
});
