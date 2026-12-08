// The open thread's bound workflow runs for the activity rail's Background
// tray: root runs the thread started with `run_start(..., notify: true)`
// that are running or parked on a human. The workflow run cache
// (stores/workflowRuns.svelte.ts) hydrates at boot and follows each
// `workflow:item-state` frame; nothing here reads or listens.
//
// The counts read only the run list, never the live phase map, so a
// collapsed rail does not re-render on `workflow:phase-state` frames. The
// tray row reads the live phase while the tray is open.

import type { ThreadPane } from '../../stores/thread.svelte';
import type { WorkItem } from '../../types/workflow';
import { getWorkflowRuns } from '../../stores/workflowRuns.svelte';
import { boundWorkflowRunsForThread } from '../../stores/workflowData';

export interface WorkflowController {
  /** Parked runs first, then running runs. */
  readonly rows: readonly WorkItem[];
  readonly count: number;
  readonly runningCount: number;
  /** Runs parked on a human (`needs-human`). */
  readonly attentionCount: number;
  readonly threadId: string | null;
}

export function createWorkflowController(
  getPane: () => Pick<ThreadPane, 'thread' | 'hasDraftPlaceholder'> | undefined,
): WorkflowController {
  // A draft pane's placeholder thread exists on no computer.
  const threadId = $derived.by(() => {
    const pane = getPane();
    return !pane || pane.hasDraftPlaceholder ? null : pane.thread?.id ?? null;
  });
  const rows = $derived(boundWorkflowRunsForThread(getWorkflowRuns(), threadId));
  const count = $derived(rows.length);
  const runningCount = $derived(rows.filter((row) => row.state === 'running').length);
  const attentionCount = $derived(count - runningCount);

  return {
    get rows() { return rows; },
    get count() { return count; },
    get runningCount() { return runningCount; },
    get attentionCount() { return attentionCount; },
    get threadId() { return threadId; },
  };
}
