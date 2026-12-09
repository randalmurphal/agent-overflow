// One resolution path (UI-SPEC §4.3 + §4.4). Acting on a run always does the
// same four things: dispatch, record the session receipt, toast it, then
// auto-advance the sweep after ~650ms so the receipt is readable first. Two
// surfaces perform actions (the action row and the discard preview), so the
// behaviour lives here rather than being written twice.
//
// The pending advance is cancellable: closing the overlay must not leave a
// pending step that moves the stack under a surface nobody is looking at.

import type { WorkItem, WorkflowResolvedReceipt } from '../types/workflow';
import {
  dispatchWorkflowAction,
  type WorkflowActionBindings,
  type WorkflowActionRequest,
} from './workflowActions';
import { loadWorkflowDetail, recordWorkflowReceipt } from './workflowRuns.svelte';
import { addErrorToast, addToast } from './toast.svelte';
import { userFacingError } from '../utils/userFacingError';
import { workflowActionRow, workflowReceiptActions, workflowRecordRowInput } from '../utils/workflowActionRows';
import { isWorkflowSweepActive, setWorkflowArmedAction } from './workflowsOverlay.svelte';
import { advanceWorkflowSweep } from './workflowSweep';
import { createStore } from '../utils/store.svelte';

export const WORKFLOW_AUTO_ADVANCE_MS = 650;

// A disposition can leave the tree's worktrees on disk, and then its receipt
// keeps `Remove worktree` beside it. Which one did is known only from the run
// as the computer holds it after the action.
const DISPOSITION_RECEIPTS: ReadonlySet<WorkflowResolvedReceipt['kind']> = new Set(['merged', 'pr', 'discarded']);

const store = createStore();
// The advance a resolution scheduled, from its timer through the read that
// decides it. A newer resolution or a cancel replaces it, so a decision that
// lands late belongs to no advance and does nothing.
const pendingAdvance = store.value<{ releaseTimer: () => void } | null>(() => null);

export function cancelWorkflowAutoAdvance(): void {
  pendingAdvance.current?.releaseTimer();
  pendingAdvance.current = null;
}

function scheduleWorkflowAutoAdvance(itemId: string, kind: WorkflowResolvedReceipt['kind']): void {
  cancelWorkflowAutoAdvance();
  const advance = { releaseTimer: () => {} };
  pendingAdvance.current = advance;
  advance.releaseTimer = store.lifetime.timeout(() => {
    void advancePastReceipt(advance, itemId, kind);
  }, WORKFLOW_AUTO_ADVANCE_MS);
}

/** Steps the sweep past a receipt, unless the receipt keeps an action. */
async function advancePastReceipt(advance: { releaseTimer: () => void }, itemId: string, kind: WorkflowResolvedReceipt['kind']): Promise<void> {
  // The person may have left the sweep since (a run opened outside it).
  const current = () => pendingAdvance.current === advance && isWorkflowSweepActive();
  if (!current()) return;
  if (DISPOSITION_RECEIPTS.has(kind)) {
    // A forced read that a newer one superseded answers null: join the newer.
    const detail = (await loadWorkflowDetail(itemId, true)) ?? (await loadWorkflowDetail(itemId));
    if (!current()) return;
    if (detail?.item && workflowReceiptActions(workflowActionRow(workflowRecordRowInput(detail.item, detail))).length > 0) {
      pendingAdvance.current = null;
      return;
    }
  }
  pendingAdvance.current = null;
  advanceWorkflowSweep(1, itemId);
}

/**
 * Run one resolution action. Returns true when the run moved, so a caller
 * (the discard dialog) can close itself only on success.
 */
export async function resolveWorkflowRun(
  item: WorkItem,
  request: WorkflowActionRequest,
  costUsd: number,
  bindings?: WorkflowActionBindings,
): Promise<boolean> {
  // An action on the run shown takes over from the advance an earlier
  // resolution scheduled: that advance would decide from the run as it was
  // before this action (a cleanup that empties the receipt would move the
  // sweep on from under the person who just used it).
  cancelWorkflowAutoAdvance();
  try {
    const result = await dispatchWorkflowAction(item, request, costUsd, bindings);
    setWorkflowArmedAction(null);
    if (result.kind === 'notice') {
      // The run was not resolved (a pause or stop parks it, a cleanup leaves
      // its state alone): no session receipt, and the sweep stays on it.
      addToast(result.level, result.message);
      return true;
    }
    const { receipt } = result;
    recordWorkflowReceipt({
      ...receipt,
      resolvedStop: {
        state: item.state,
        reason: item.reason ?? '',
        phaseId: item.currentPhaseId ?? '',
        endedAt: item.endedAt ?? 0,
      },
    });
    addToast('success', receipt.message);
    if (isWorkflowSweepActive()) scheduleWorkflowAutoAdvance(item.id, receipt.kind);
    return true;
  } catch (err) {
    addErrorToast(userFacingError(err, 'That action did not go through.'), err);
    return false;
  }
}
