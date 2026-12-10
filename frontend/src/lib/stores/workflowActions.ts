// Resolution actions for one run (UI-SPEC §4.3). Each returns the receipt the
// overlay shows before the sweep advances — terse, past tense, `·`-separated
// (R4). Thread-opening actions live in workflowThreads.ts because they break
// out of the overlay (R3) and need the pane stores.
//
// Bindings are injected so the table stays unit-testable without a transport.

import type { WorkItem, WorkflowResolvedReceipt } from '../types/workflow';
import {
  WorkflowAnswerQuestion,
  WorkflowCancelItem,
  WorkflowCleanupItem,
  WorkflowCompleteTakeover,
  WorkflowCreateItemPR,
  WorkflowDiscardItem,
  WorkflowDropUnit,
  WorkflowMergeItem,
  WorkflowPauseItem,
  WorkflowPauseItemAndEndSessions,
  WorkflowResolveGate,
  WorkflowResumeItem,
  WorkflowRequestSoftStop,
  WorkflowRerunItem,
  WorkflowRetryFailedUnits,
  WorkflowRetryUnit,
} from './bindings';

export type WorkflowActionRequest =
  | { kind: 'approve' }
  | { kind: 'request-changes'; note: string }
  | { kind: 'answer'; answer: string }
  | { kind: 'rerun'; guidance: string }
  | { kind: 'resume' }
  | { kind: 'complete-takeover' }
  | { kind: 'retry-unit'; unitId: string; note: string }
  | { kind: 'retry-failed-units'; note: string }
  | { kind: 'drop-unit'; unitId: string; note: string }
  | { kind: 'merge' }
  | { kind: 'create-pr' }
  | { kind: 'discard' }
  | { kind: 'pause'; endSessions?: boolean }
  | { kind: 'soft-stop'; armed: boolean }
  | { kind: 'cancel' }
  | { kind: 'cleanup' };

/**
 * What an action produced. A `receipt` resolves the run: it is recorded and
 * the sweep moves past it. A `notice` leaves the run where it is, either
 * because the action parks it (whose own digest is what a person reads) or
 * because it changed something beside the run's state.
 */
export type WorkflowActionResult =
  | { kind: 'receipt'; receipt: WorkflowResolvedReceipt }
  | { kind: 'notice'; level: 'info' | 'success' | 'warning'; message: string };

export interface WorkflowCleanupAnswer {
  removed?: string[] | null;
  retained?: { path: string; reason: string }[] | null;
}

export interface WorkflowActionBindings {
  answerQuestion: (itemId: string, answer: string) => Promise<void>;
  cancelItem: (itemId: string) => Promise<void>;
  cleanupItem: (itemId: string) => Promise<WorkflowCleanupAnswer>;
  completeTakeover: (itemId: string) => Promise<void>;
  createPR: (itemId: string) => Promise<{ prRef?: string }>;
  discardItem: (itemId: string) => Promise<{ discarded?: { removedWorktrees?: string[] } | null }>;
  dropUnit: (itemId: string, unitId: string, note: string) => Promise<void>;
  mergeItem: (itemId: string) => Promise<{ base?: string; mode?: string; sha?: string; cleanupFailed?: boolean; worktreesRemoved?: number }>;
  pauseItem: (itemId: string) => Promise<void>;
  /** Pause, then end the provider session of every member it paused. */
  pauseItemAndEndSessions: (itemId: string) => Promise<void>;
  resolveGate: (itemId: string, decision: string, note: string) => Promise<void>;
  requestSoftStop: (itemId: string, armed: boolean) => Promise<void>;
  resumeItem: (itemId: string, targetPhase: string, refreshDefinition: boolean) => Promise<void>;
  rerunItem: (itemId: string, guidance: string, refreshDefinition: boolean) => Promise<void>;
  retryUnit: (itemId: string, unitId: string, note: string) => Promise<void>;
  retryFailedUnits: (itemId: string, note: string) => Promise<void>;
}

const liveBindings: WorkflowActionBindings = {
  answerQuestion: WorkflowAnswerQuestion,
  cancelItem: WorkflowCancelItem,
  cleanupItem: WorkflowCleanupItem,
  completeTakeover: WorkflowCompleteTakeover,
  createPR: WorkflowCreateItemPR,
  discardItem: WorkflowDiscardItem,
  dropUnit: WorkflowDropUnit,
  mergeItem: WorkflowMergeItem,
  pauseItem: WorkflowPauseItem,
  pauseItemAndEndSessions: WorkflowPauseItemAndEndSessions,
  resolveGate: WorkflowResolveGate,
  requestSoftStop: WorkflowRequestSoftStop,
  resumeItem: WorkflowResumeItem,
  rerunItem: WorkflowRerunItem,
  retryUnit: WorkflowRetryUnit,
  retryFailedUnits: WorkflowRetryFailedUnits,
};

export function workflowActionConfirmationKey(kind: string, item: WorkItem): string {
  return `${kind}:${item.id}:${item.state}:${item.reason || ''}`;
}

function quoted(value: string, limit = 60): string {
  const trimmed = value.trim();
  const clipped = trimmed.length > limit ? `${trimmed.slice(0, limit - 1)}…` : trimmed;
  return `“${clipped}”`;
}

export async function dispatchWorkflowAction(
  item: WorkItem,
  action: WorkflowActionRequest,
  costUsd: number,
  bindings: WorkflowActionBindings = liveBindings,
): Promise<WorkflowActionResult> {
  switch (action.kind) {
    case 'approve':
      await bindings.resolveGate(item.id, 'approve', '');
      return receipt({ itemId: item.id, kind: 'approved', message: 'Approved — routing to the next phase', costUsd });
    case 'request-changes':
      await bindings.resolveGate(item.id, 'reject', action.note);
      return receipt({ itemId: item.id, kind: 'restarted', message: 'Changes requested — feedback rides the next attempt', costUsd });
    case 'answer':
      await bindings.answerQuestion(item.id, action.answer);
      return receipt({ itemId: item.id, kind: 'answered', message: `Answered ${quoted(action.answer)} — the phase continues its session`, costUsd });
    case 'rerun':
      await bindings.rerunItem(item.id, action.guidance, false);
      return receipt({
        itemId: item.id,
        kind: 'restarted',
        message: action.guidance.trim()
          ? 'Rerunning — your guidance seeds the new attempt'
          : 'Rerunning — the diagnosis seeds the new attempt',
        costUsd,
      });
    case 'resume':
      await bindings.resumeItem(item.id, '', false);
      return receipt({ itemId: item.id, kind: 'restarted', message: 'Resumed — the phase continues its session', costUsd });
    case 'complete-takeover':
      await bindings.completeTakeover(item.id);
      return receipt({ itemId: item.id, kind: 'handed-off', message: 'Takeover finished — the run is back with the engine', costUsd });
    case 'retry-unit':
      await bindings.retryUnit(item.id, action.unitId, action.note);
      return receipt({ itemId: item.id, kind: 'restarted', message: `Retrying ${action.unitId} — its siblings keep their results`, costUsd });
    case 'retry-failed-units':
      await bindings.retryFailedUnits(item.id, action.note);
      return receipt({
        itemId: item.id,
        kind: 'restarted',
        message: 'Retrying every failed unit — finished units keep their results',
        costUsd,
      });
    case 'drop-unit':
      await bindings.dropUnit(item.id, action.unitId, action.note);
      return receipt({ itemId: item.id, kind: 'restarted', message: `Unit dropped — the join proceeds without ${action.unitId}`, costUsd });
    case 'merge': {
      const landed = await bindings.mergeItem(item.id);
      const mode = landed.mode === 'ff' ? 'fast-forward' : landed.mode === 'merge' ? 'merge commit' : 'merged';
      const suffix = landed.sha ? ` ${landed.sha.slice(0, 8)}` : '';
      // Only `cleanup: auto` removes checkouts, and a partial cleanup is
      // reported as a failure, not as a cleaned worktree.
      const cleanup = !landed.cleanupFailed && (landed.worktreesRemoved ?? 0) > 0 ? ' · worktree cleaned' : '';
      return receipt({
        itemId: item.id,
        kind: 'merged',
        message: `Merged to ${landed.base || item.baseBranch || 'base'} — ${mode}${suffix}${cleanup}`,
        costUsd,
      });
    }
    case 'create-pr': {
      const created = await bindings.createPR(item.id);
      return receipt({ itemId: item.id, kind: 'pr', message: `Created ${created.prRef ?? 'pull request'}`, costUsd });
    }
    case 'discard': {
      const discarded = await bindings.discardItem(item.id);
      // §4.5: the receipt accounts for what was destroyed. The preview the
      // human just confirmed listed worktrees, so the count they saw is the
      // count they get told about; a discard that removed none says so rather
      // than claiming a removal.
      const removed = discarded.discarded?.removedWorktrees?.length ?? 0;
      const worktrees = removed === 1 ? '1 worktree removed' : `${removed} worktrees removed`;
      return receipt({
        itemId: item.id,
        kind: 'discarded',
        message: removed > 0 ? `Discarded — ${worktrees}, record kept` : 'Discarded — record kept',
        costUsd,
      });
    }
    case 'pause':
      // Pause parks the run; the park's own digest is the receipt a human
      // reads, so the sweep must not treat this as resolved and skip past it.
      if (action.endSessions) {
        await bindings.pauseItemAndEndSessions(item.id);
        return notice('info', 'Paused and sessions ended, the worktree is kept');
      }
      await bindings.pauseItem(item.id);
      return notice('info', 'Paused — the in-flight turn was stopped, the worktree is kept');
    case 'soft-stop':
      await bindings.requestSoftStop(item.id, action.armed);
      // The run is still running either way, so there is nothing for the sweep
      // to advance past. The armed state shows on the row itself; a receipt
      // banner would claim a resolution that has not happened yet.
      return notice('info', action.armed
        ? 'The run stops after this wave'
        : 'The run continues past this wave');
    case 'cancel':
      await bindings.cancelItem(item.id);
      return notice('info', 'Stopping — locks released, worktree kept');
    case 'cleanup':
      return cleanupNotice(await bindings.cleanupItem(item.id));
  }
}

function receipt(value: WorkflowResolvedReceipt): WorkflowActionResult {
  return { kind: 'receipt', receipt: value };
}

function notice(level: 'info' | 'success' | 'warning', message: string): WorkflowActionResult {
  return { kind: 'notice', level, message };
}

/** A cleanup kept on disk what it could not remove; the notice says why. */
function cleanupNotice(answer: WorkflowCleanupAnswer): WorkflowActionResult {
  const removed = answer.removed?.length ?? 0;
  const retained = answer.retained ?? [];
  const count = (n: number) => (n === 1 ? '1 worktree' : `${n} worktrees`);
  if (retained.length > 0) {
    const first = retained[0];
    return notice('warning', `${count(retained.length)} kept — ${first.path}: ${first.reason}`
      + (removed > 0 ? ` · ${count(removed)} removed` : ''));
  }
  return notice('success', removed > 0
    ? `${count(removed)} removed — branches kept`
    : 'Nothing to remove — the worktrees are already gone');
}
