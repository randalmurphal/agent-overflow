import { afterEach, describe, expect, it } from 'vitest';
import { flushSync } from 'svelte';
import { createWorkflowController, type WorkflowController } from './activityRailWorkflows.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import {
  applyWorkflowItemState,
  applyWorkflowPhaseState,
  hydrateWorkflowAttention,
} from '../../stores/workflowRuns.svelte';
import type { WorkItem } from '../../types/workflow';

function run(id: string, over: Partial<WorkItem> = {}): WorkItem {
  return {
    id, projectId: 'p1', state: 'running', reason: '', createdAt: 1, originThreadId: 'thread-a', ...over,
  } as WorkItem;
}

type PaneView = { thread: { id: string } | null; hasDraftPlaceholder: boolean };

describe('workflow controller', () => {
  let release = () => {};
  afterEach(() => {
    release();
    release = () => {};
  });

  async function mountWorkflows(rows: WorkItem[], threadId = 'thread-a') {
    setBindingMock('WorkflowListUnresolvedItems', async () => rows);
    await hydrateWorkflowAttention();
    const pane = $state<PaneView>({ thread: { id: threadId }, hasDraftPlaceholder: false });
    let controller!: WorkflowController;
    release = $effect.root(() => {
      controller = createWorkflowController(() => pane as never);
    });
    return { pane, controller };
  }

  it('lists the thread\'s live bound root runs and splits running from parked', async () => {
    const { controller } = await mountWorkflows([
      run('running-1', { startedAt: 2 }),
      run('parked-1', { state: 'needs-human', reason: 'gate' }),
      run('child', { parentItemId: 'running-1' }),
      run('done', { state: 'done' }),
      run('elsewhere', { originThreadId: 'thread-b' }),
    ]);
    expect(controller.threadId).toBe('thread-a');
    expect(controller.rows.map((row) => row.id)).toEqual(['parked-1', 'running-1']);
    expect(controller.count).toBe(2);
    expect(controller.runningCount).toBe(1);
    expect(controller.attentionCount).toBe(1);
  });

  it('follows a run parking, resuming and finishing', async () => {
    const { controller } = await mountWorkflows([run('run-1')]);
    expect([controller.runningCount, controller.attentionCount]).toEqual([1, 0]);
    applyWorkflowItemState({ itemId: 'run-1', projectId: 'p1', from: 'running', to: 'needs-human', reason: 'question' });
    expect([controller.runningCount, controller.attentionCount]).toEqual([0, 1]);
    applyWorkflowItemState({ itemId: 'run-1', projectId: 'p1', from: 'needs-human', to: 'running' });
    expect([controller.runningCount, controller.attentionCount]).toEqual([1, 0]);
    applyWorkflowItemState({ itemId: 'run-1', projectId: 'p1', from: 'running', to: 'done' });
    expect(controller.count).toBe(0);
    expect(controller.rows).toEqual([]);
  });

  it('switches with the pane\'s thread and lists nothing for a draft placeholder', async () => {
    const { pane, controller } = await mountWorkflows([
      run('a-1'),
      run('b-1', { originThreadId: 'thread-b' }),
      run('b-2', { originThreadId: 'thread-b', state: 'needs-human', reason: 'gate' }),
    ]);
    expect(controller.rows.map((row) => row.id)).toEqual(['a-1']);
    pane.thread = { id: 'thread-b' };
    expect(controller.rows.map((row) => row.id)).toEqual(['b-2', 'b-1']);
    expect(controller.attentionCount).toBe(1);
    pane.thread = { id: 'thread-a' };
    expect(controller.rows.map((row) => row.id)).toEqual(['a-1']);
    expect(controller.attentionCount).toBe(0);
    pane.hasDraftPlaceholder = true;
    expect(controller.threadId).toBeNull();
    expect(controller.count).toBe(0);
  });

  // The collapsed toggle reads only the counts. Phase frames and frames
  // for other threads' runs must not re-render it.
  it('does not invalidate its counts on phase frames or on other threads\' runs', async () => {
    const { controller } = await mountWorkflows([
      run('mine'),
      run('theirs', { originThreadId: 'thread-b' }),
    ]);
    let reads = 0;
    const stop = $effect.root(() => {
      $effect(() => {
        void controller.count;
        void controller.runningCount;
        void controller.attentionCount;
        reads += 1;
      });
    });
    try {
      flushSync();
      expect(reads).toBe(1);
      applyWorkflowPhaseState({ itemId: 'mine', phaseId: 'plan', attempt: 1, status: 'running', unitId: '' } as never);
      flushSync();
      applyWorkflowItemState({ itemId: 'theirs', projectId: 'p1', from: 'running', to: 'needs-human', reason: 'gate' });
      flushSync();
      expect(reads).toBe(1);
      applyWorkflowItemState({ itemId: 'mine', projectId: 'p1', from: 'running', to: 'needs-human', reason: 'gate' });
      flushSync();
      expect(reads).toBe(2);
    } finally {
      stop();
    }
  });
});
