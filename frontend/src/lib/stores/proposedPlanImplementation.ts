import type { ThreadPane } from './thread.svelte';
import { withBackendTarget } from '../transport/backends';
import { threadMachine } from './attachedBackends.svelte';
import {
  CreateThread,
  DeleteThread,
  GetPayloadData,
  SaveDraft,
  SendMessageWithOptions,
} from './bindings';
import { mountThreadInPane, syncThreadReply } from './panes.svelte';
import { threadRowFrameMark } from './threadRowFrames';
import { prependThreadReply } from './threads.svelte';
import { revealProject } from './sidebarEntryContinuity.svelte';
import { projectSendResolved, projectSendStarted } from './threadStatuses.svelte';
import { addErrorToast, addToast } from './toast.svelte';
import type { SourceProposedPlan, Thread } from '../types/models';
import { isSendUnconfirmed } from './transportStatus.svelte';
import { errString } from '../utils/errors';
import { sameNormalizedPath } from '../utils/path';
import { buildSendOptions } from '../utils/sendOptions';
import {
  clearWorktreeIntent,
  worktreeIntentForThread,
} from './worktreeIntent.svelte';
import {
  buildPlanImplementationPrompt,
  buildPlanImplementationThreadTitle,
} from '../utils/proposedPlan';
import {
  materializeWorktreeIntentOnThread,
  prepareThreadWorktreeIntent,
  type WorktreePrepareCallbacks,
} from './worktreeIntentMaterialize';
import { removeWorktreeAt } from './worktreeRemoval.svelte';

const IMPLEMENT_PROMPT = 'Implement the plan.';

interface ImplementProposedPlanOptions extends WorktreePrepareCallbacks {
  failureLabel?: string;
}

export async function implementProposedPlan(
  pane: ThreadPane,
  source: SourceProposedPlan,
  options: ImplementProposedPlanOptions = {},
): Promise<boolean> {
  const failureLabel = options.failureLabel ?? 'Failed to implement plan';
  if (!pane.threadId || !pane.thread) return false;
  try {
    await prepareThreadWorktreeIntent({
      pane,
      onWorktreePrepareStarted: options.onWorktreePrepareStarted,
      onWorktreePrepareFinished: options.onWorktreePrepareFinished,
    });
    projectSendStarted(pane.threadId);
    // The backend flips mode plan→chat atomically with persisting the
    // implement message, so the frontend must not pre-call
    // UpdateThreadMode here. Splitting the two used to leave the thread
    // stuck in chat mode if the send half failed (e.g. session-start
    // error), and after restart the plan still showed "ready" because
    // proposed_plans.implemented_at never moved off zero.
    // Through the shared builder like every other send vector, so this one
    // carries an idempotency id too: Implement is a button a person can hit
    // twice while the socket is deciding whether it is alive.
    const mark = threadRowFrameMark();
    const updated = (await SendMessageWithOptions(pane.threadId, IMPLEMENT_PROMPT, buildSendOptions({
      attachmentIds: [],
      sourceProposedPlan: source,
    }))) as Thread;
    syncThreadReply(updated, mark);
    return true;
  } catch (err) {
    if (isSendUnconfirmed(err)) {
      projectSendResolved(pane.threadId);
      addToast('warning', err.message);
      return false;
    }
    console.error(`${failureLabel}:`, err);
    projectSendResolved(pane.threadId, { error: true });
    addErrorToast(`${failureLabel}: ${errString(err)}`, err);
    return false;
  }
}

/**
 * Spin up a fresh thread seeded with the plan markdown, ready for the user
 * to pick model / mode / access settings before sending. The new thread:
 *
 * - starts as a sibling of the source thread, inheriting its project,
 *   workspace, worktree, branch, and provider knobs. If the source composer
 *   has staged worktree intent, that intent is applied to the child thread
 *   before the draft is saved;
 * - has its draft pre-populated with the wrapped plan markdown
 *   ("PLEASE IMPLEMENT THIS PLAN:\n…") AND the source-plan reference,
 *   both persisted in `thread_drafts`. The persistence keeps the composer
 *   state and the Accepted-marker linkage intact across reloads;
 * - is prepended to the local sidebar list so it appears immediately.
 *   `ListThreadsWithItems` (extended in v31) keeps it visible after a
 *   refresh because the draft has a non-null source_proposed_plan.
 *
 * No turn is started. The user reviews settings and sends; the resulting
 * SendMessageWithOptions carries `sourceProposedPlan`, which marks the
 * original plan Accepted.
 */
export async function implementProposedPlanInNewThread(
  pane: ThreadPane,
  source: SourceProposedPlan,
  options: ImplementProposedPlanOptions = {},
): Promise<boolean> {
  const failureLabel = options.failureLabel ?? 'Failed to start implementation thread';
  const sourceThread = pane.thread;
  if (!sourceThread || !pane.threadId) return false;
  if (!sourceThread.projectId) {
    addToast('error', `${failureLabel}: source thread is missing a project`);
    return false;
  }
  if (!source.payloadId) {
    addToast('error', `${failureLabel}: missing plan payload reference`);
    return false;
  }
  const projectId = sourceThread.projectId;
  const backend = threadMachine(sourceThread.id, projectId);
  try {
    const planContent = await GetPayloadData(pane.threadId, source.payloadId);
    const planMarkdown = planContent.data ?? '';
    if (planMarkdown.trim().length === 0) {
      throw new Error('proposed plan is empty');
    }

    const title = buildPlanImplementationThreadTitle(planMarkdown);
    const draftContent = buildPlanImplementationPrompt(planMarkdown);
    const sourceIntent = worktreeIntentForThread(sourceThread);

    let mark = threadRowFrameMark();
    let created = (await withBackendTarget(backend, () => CreateThread({
      projectId,
      provider: sourceThread.provider,
      model: sourceThread.model,
      mode: 'chat',
      reasoningEffort: sourceThread.reasoningEffort ?? '',
      fastMode: sourceThread.fastMode ?? null,
      contextWindow: sourceThread.contextWindow ?? 0,
      contextOverride: sourceThread.contextOverride ?? {},
      runtimeMode: sourceThread.runtimeMode ?? '',
      title,
      // Start from the source workspace so LOCAL-base worktree intent can
      // carry the same local changes into the child worktree.
      workspaceOverride: sourceThread.workspacePath,
      worktreePath: sourceThread.worktreePath ?? '',
      branch: sourceThread.branch ?? '',
    }))) as Thread;

    // The worktree this operation cut, by the path the cut answered with. A
    // rollback removes exactly that path: the child's attachment can change
    // under another client before the rollback runs.
    let cutWorktreePath = '';
    try {
      // The child owns every mutation from the start. This preserves LOCAL
      // carry semantics because its workspace was seeded from the source.
      const materializeMark = threadRowFrameMark();
      const materialized = await materializeWorktreeIntentOnThread({
        targetThread: created,
        intent: sourceIntent,
        clearIntentOnSuccess: false,
        onWorktreePrepareStarted: options.onWorktreePrepareStarted,
        onWorktreePrepareFinished: options.onWorktreePrepareFinished,
      });
      if (materialized) {
        created = materialized;
        // The materialization's reply is newer than every frame that
        // arrived before it started, the creation echo included.
        mark = materializeMark;
        if (materialized.worktreePath
          && !sameNormalizedPath(materialized.worktreePath, sourceThread.worktreePath ?? '')) {
          cutWorktreePath = materialized.worktreePath;
        }
      }
    } catch (worktreeErr) {
      await DeleteThread(created.id).catch((cleanupErr) => {
        console.error('Failed to clean up orphan implementation thread:', cleanupErr);
      });
      throw worktreeErr;
    }

    // Spread `source` so a future field on SourceProposedPlan flows
    // through automatically; only override threadId so the link points
    // back at the source thread even when the caller passed an empty one.
    const sourceRef: SourceProposedPlan = {
      ...source,
      threadId: source.threadId ?? sourceThread.id,
    };

    try {
      await SaveDraft(created.id, draftContent, [], [], sourceRef);
    } catch (saveErr) {
      // Only the worktree cut for the new thread is its to remove. One it
      // inherited is the source thread's checkout.
      if (cutWorktreePath) {
        await removeWorktreeAt({ backend, projectId, worktreePath: cutWorktreePath })
          .catch((cleanupErr) => {
            console.error('Failed to clean up orphan implementation worktree:', cleanupErr);
          });
      }
      // Roll back the orphan thread row so it doesn't appear in the
      // sidebar after a failed seed (the visibility carve-out keys on
      // the source-plan column we just failed to write).
      await DeleteThread(created.id).catch((cleanupErr) => {
        console.error('Failed to clean up orphan implementation thread:', cleanupErr);
      });
      throw saveErr;
    }

    if (sourceIntent.mode === 'new-worktree' || sourceIntent.creatingBranch) {
      // The child consumed the staged branch/worktree choice.
      // Leaving the source intent in place would point the original pane at a
      // worktree the child now owns, and at a branch that is already checked
      // out elsewhere.
      clearWorktreeIntent(sourceThread.id);
    }
    created = prependThreadReply(created, mark);
    if (created.projectId) revealProject(created.projectId);
    await mountThreadInPane(created, pane);
    return true;
  } catch (err) {
    console.error(`${failureLabel}:`, err);
    addErrorToast(`${failureLabel}: ${errString(err)}`, err);
    return false;
  }
}
