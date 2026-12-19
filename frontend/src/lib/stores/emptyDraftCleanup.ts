// The initiating composer owns the return to a placeholder, including text
// typed while deletion was in flight. Its broadcast still evicts the sidebar
// row, but must not destroy that composer before the RPC result is applied.
//
// Anything else that writes to the thread row while the delete is in flight
// (a picker, a command, a sidebar action) waits for the cleanup to settle and
// then acts on what the pane shows: the kept thread, or the placeholder.
import { followDeletedThread } from './deletedDraftThread';
import { removeDeletedThread } from './threads.svelte';
import { forgetThread } from '../transport/entityIndex';
import { createStore } from '../utils/store.svelte';

interface Claim {
  count: number;
  deleted: boolean;
  settled: Promise<boolean>;
  settle: (deleted: boolean) => void;
}
const store = createStore();
const pending = store.collection(new Map<string, Claim>());

// A deletion frame, a draft save answering not_found or a successful delete
// can arrive first. Evict once during cleanup and let the composer restage
// before the remaining panes follow the deletion.
export function applyThreadDeleted(threadId: string): void {
  const claim = pending.get(threadId);
  if (claim?.deleted) return;
  if (claim) claim.deleted = true;
  removeDeletedThread(threadId);
  if (!claim) followDeletedThread(threadId);
  // Removal needs the owning computer's catalog.
  forgetThread(threadId);
}

export function isEmptyDraftCleanupPending(threadId: string | null | undefined): boolean {
  return Boolean(threadId && pending.has(threadId));
}

/**
 * Resolves once no empty-draft cleanup of `threadId` is in flight, and the
 * pane has moved to the kept thread or the placeholder: true when it
 * deleted the thread.
 */
export async function settleEmptyDraftCleanup(threadId: string | null | undefined): Promise<boolean> {
  const cleanup = threadId ? pending.get(threadId) : undefined;
  return cleanup ? cleanup.settled : false;
}

/**
 * `remove`'s answer for a thread whose cleanup is in flight; true when it
 * failed after the deletion broadcast proved the row gone (the reply was
 * lost, or the delete committed and then reported a cleanup error).
 */
export async function removedOrDeletionObserved(threadId: string, remove: () => Promise<boolean>): Promise<boolean> {
  try {
    return await remove() || pending.get(threadId)?.deleted === true;
  } catch (error) {
    if (!pending.get(threadId)?.deleted) throw error;
    return true;
  }
}

export async function withEmptyDraftCleanup(
  threadId: string,
  remove: () => Promise<boolean>,
  restore: (deleted: boolean) => Promise<void>,
): Promise<void> {
  let claim = pending.get(threadId);
  if (!claim) {
    let settle!: (deleted: boolean) => void;
    const settled = new Promise<boolean>((resolve) => { settle = resolve; });
    claim = { count: 0, deleted: false, settled, settle };
    pending.set(threadId, claim);
  }
  claim.count++;
  try {
    // Use the ordinary restoration path to retain newly typed text.
    const deleted = await removedOrDeletionObserved(threadId, remove);
    if (deleted) applyThreadDeleted(threadId);
    await restore(deleted);
  } finally {
    if (--claim.count === 0) {
      pending.delete(threadId);
      // Usually restoration has already moved the pane off the deleted ID.
      // A lost RPC reply must not strand it on a row proven gone by the event.
      if (claim.deleted) followDeletedThread(threadId);
      claim.settle(claim.deleted);
    }
  }
}
