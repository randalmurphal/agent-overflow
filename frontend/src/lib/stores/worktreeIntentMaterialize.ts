// Applying a staged branch/worktree intent.
//
// Every workspace mutation belongs to a persisted thread. Selecting a
// worktree materializes a draft before this module runs, and the defensive
// ensure below makes that invariant hold for non-UI callers too. The backend's
// thread-scoped operations then create and bind the checkout in one call, so
// workspace-keyed status, MR lookup, terminals, and setup state all observe
// the same owner immediately.

import {
  AttachThreadWorktree,
  GetThread,
  GitCreateBranchFrom,
  PrepareThreadWorktree,
} from './bindings';
import { workspaceKeyForThread, workspaceRefForThread } from '../utils/workspaceKey';
import { createStore } from '../utils/store.svelte';
import { checkoutRef, currentCheckout } from '../utils/checkout';
import { peekGitStatus, withCheckoutAnswer } from './gitStatusStore.svelte';
import { warnLeftBehind } from './gitLeftBehind';
import type { GitWorkspaceState } from '../types/git';
import { syncThreadReply } from './panes.svelte';
import { threadRowFrameMark } from './threadRowFrames';
import { recordBranchSelection } from './branchMru';
import type { Thread } from '../types/models';
import {
  clearWorktreeIntent,
  isStagedWorktreeIntent,
  markWorktreeIntentApplying,
  resolveBaseForWire,
  type WorktreeIntent,
  worktreeIntentForThread,
} from './worktreeIntent.svelte';

export interface AppliedWorkspace {
  worktreePath: string;
  branch: string;
}

export interface WorktreePrepareCallbacks {
  onWorktreePrepareStarted?: () => void;
  onWorktreePrepareFinished?: () => void;
}

export interface PaneForIntentApply {
  readonly thread: Thread | null;
  readonly hasDraftPlaceholder: boolean;
  ensureMaterializedThread(): Promise<string | null>;
}

interface PrepareThreadWorktreeIntentOptions extends WorktreePrepareCallbacks {
  pane: PaneForIntentApply;
}

interface MaterializeWorktreeIntentOnThreadOptions extends WorktreePrepareCallbacks {
  targetThread: Thread;
  intent: WorktreeIntent;
  clearIntentThreadId?: string;
  clearIntentOnSuccess?: boolean;
}

// One mutation per row. Confirm and send can race, and a double worktree cut
// is not idempotent. Every caller awaits the same promise while its own UI
// callback bracket remains balanced.
const store = createStore();
const inFlight = store.collection(new Map<string, Promise<Thread | null>>());

async function withCallbacks<T>(
  callbacks: WorktreePrepareCallbacks,
  run: () => Promise<T>,
): Promise<T> {
  callbacks.onWorktreePrepareStarted?.();
  try {
    return await run();
  } finally {
    callbacks.onWorktreePrepareFinished?.();
  }
}

/** Apply the pane's staged choice now and return its bound workspace. */
export function applyWorktreeIntentNow(
  pane: PaneForIntentApply,
): Promise<AppliedWorkspace | null> {
  return runPaneIntent(pane);
}

/** Send-path counterpart. The workspace is already bound when this returns. */
export async function prepareThreadWorktreeIntent(
  opts: PrepareThreadWorktreeIntentOptions,
): Promise<AppliedWorkspace | null> {
  return withCallbacks(opts, () => runPaneIntent(opts.pane));
}

function runPaneIntent(pane: PaneForIntentApply): Promise<AppliedWorkspace | null> {
  const apply = async (thread: Thread | null): Promise<AppliedWorkspace | null> => {
    if (!thread) return null;
    const updated = await applyIntentToThread({
      targetThread: thread,
      intent: worktreeIntentForThread(thread),
      clearIntentOnSuccess: true,
    });
    if (!updated) return null;
    return { worktreePath: updated.worktreePath ?? '', branch: updated.branch ?? '' };
  };

  if (!pane.thread) return Promise.resolve(null);
  if (!pane.hasDraftPlaceholder) return apply(pane.thread);
  return pane.ensureMaterializedThread().then((threadId) =>
    apply(threadId && pane.thread?.id === threadId ? pane.thread : null),
  );
}

/** Apply an explicit intent to an already-persisted target thread. */
export async function materializeWorktreeIntentOnThread(
  opts: MaterializeWorktreeIntentOnThreadOptions,
): Promise<Thread | null> {
  return withCallbacks(opts, () => applyIntentToThread(opts));
}

function applyIntentToThread(
  opts: MaterializeWorktreeIntentOnThreadOptions,
): Promise<Thread | null> {
  if (!isStagedWorktreeIntent(opts.intent)) return Promise.resolve(null);

  const threadId = opts.targetThread.id;
  const existing = inFlight.get(threadId);
  if (existing) return existing;

  markWorktreeIntentApplying(threadId, true);
  // Only the row's current mutation settles its slot: one a reset dropped
  // must not clear the mark or the slot of a mutation begun after it.
  const run = runThreadMutation(opts).finally(() => {
    if (inFlight.get(threadId) !== run) return;
    inFlight.delete(threadId);
    markWorktreeIntentApplying(threadId, false);
  });
  inFlight.set(threadId, run);
  return run;
}

// The thread's checkout as a wire ref, for the one binding that needs a ref
// named: AttachThreadWorktree with nothing staged attaches where the thread is.
function currentRefOf(thread: Thread): string {
  return checkoutRef(currentCheckout(thread.branch, peekGitStatus(workspaceKeyForThread(thread))));
}

async function runThreadMutation(
  opts: MaterializeWorktreeIntentOnThreadOptions,
): Promise<Thread | null> {
  const { targetThread, intent } = opts;
  const { signal } = store.lifetime;
  let updated: Thread | null = null;
  const mark = threadRowFrameMark();
  if (intent.mode === 'new-worktree' && intent.creatingBranch) {
    const wire = resolveBaseForWire(intent.newBranchBase);
    updated = (await PrepareThreadWorktree(
      targetThread.id,
      wire.baseBranch,
      intent.newBranchName,
      wire.carryLocalChanges,
    )) as Thread;
  } else if (intent.mode === 'new-worktree') {
    updated = (await AttachThreadWorktree(
      targetThread.id,
      intent.attachBranch || currentRefOf(targetThread),
    )) as Thread;
  } else if (intent.creatingBranch) {
    const workspace = workspaceRefForThread(targetThread);
    // A staged branch intent was applied to a thread that names no checkout.
    // Nothing upstream can produce that: the picker only stages against a
    // project-bound row. Returning null here would swallow the bug as a
    // click that quietly did nothing, so it throws and the caller's error
    // path reports it.
    if (!workspace) {
      throw new Error(
        `Cannot create a branch for thread ${targetThread.id}: it names no project workspace.`,
      );
    }
    const wire = resolveBaseForWire(intent.newBranchBase);
    // Workspace-keyed: the branch is created in a DIRECTORY, and the backend
    // re-branches every thread row in it. This caller wants its own row back,
    // so it re-reads it rather than guessing the fields locally — the returned
    // GitWorkspaceState describes the checkout, not the thread.
    const state = await withCheckoutAnswer(
      workspace,
      async () =>
        (await GitCreateBranchFrom(
          workspace,
          intent.newBranchName,
          wire.baseBranch,
          wire.carryLocalChanges,
        )) as GitWorkspaceState | null,
    );
    warnLeftBehind(state);
    updated = (await GetThread(targetThread.id)) as Thread | null;
  }
  // A reset since the call began ended this mutation: its answer must not
  // clear the intent a mutation begun after the reset staged.
  if (!updated || signal.aborted) return null;

  // The store may keep a row from a frame that arrived during the call, and
  // that frame can predate this write (a creation echo that trails its own
  // reply). The reply is what this operation bound, so that is the result.
  syncThreadReply(updated, mark);
  const selectedBranch = intent.creatingBranch ? intent.newBranchName : intent.attachBranch;
  if (updated.projectId && selectedBranch) {
    recordBranchSelection(updated.projectId, selectedBranch);
  }
  if (opts.clearIntentOnSuccess) {
    clearWorktreeIntent(opts.clearIntentThreadId ?? targetThread.id);
  }
  return updated;
}
