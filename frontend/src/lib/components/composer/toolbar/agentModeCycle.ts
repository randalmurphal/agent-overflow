// The one implementation of "flip this thread between build and plan",
// shared by the toolbar's mode button and the minimal rung's roll-up row
// so the two cannot drift on the draft-placeholder branch.
import type { ThreadPane } from '../../../stores/thread.svelte';
import type { Thread } from '../../../types/models';
import { UpdateThreadMode } from '../../../stores/bindings';
import { syncThreadReply } from '../../../stores/panes.svelte';
import { threadRowFrameMark } from '../../../stores/threadRowFrames';
import { addErrorToast } from '../../../stores/toast.svelte';
import { cycleMode, type CycleMode } from '../../../utils/modeCycle';
import { isScratchThreadMode, renderedThreadMode } from '../../../utils/threadModes';
import { errString } from '../../../utils/errors';
import { isEmptyDraftCleanupPending, settleEmptyDraftCleanup } from '../../../stores/emptyDraftCleanup';

/**
 * The thread's mode as the toggle presents it; an unset mode, and a side
 * chat's `scratch`, read as chat.
 */
export function currentAgentMode(pane: ThreadPane): CycleMode {
  return (renderedThreadMode(pane.thread?.mode) as CycleMode) || 'chat';
}

/**
 * Set the pane's thread to an explicit agent mode (`chat` or `plan`). A draft
 * placeholder changes locally; a persisted thread goes through the RPC and
 * syncs the row it answers with. Failures surface as a toast.
 */
export async function setAgentMode(pane: ThreadPane, next: CycleMode): Promise<void> {
  if (!pane.thread) return;
  // A side chat's mode is `scratch` until Keep restores the one recorded at
  // the fork; UpdateThreadMode refuses to move it, and the toolbar hides the
  // toggle. This is the same refusal for any other caller.
  if (isScratchThreadMode(pane.thread.mode)) return;
  if (currentAgentMode(pane) === next) return;
  // Applied wherever the emptied draft's in-flight delete leaves the pane.
  if (isEmptyDraftCleanupPending(pane.threadId)) await settleEmptyDraftCleanup(pane.threadId);
  if (!pane.thread) return;
  if (pane.hasDraftPlaceholder) {
    pane.setDraftPlaceholderMode(next);
    return;
  }
  const threadId = pane.threadId;
  if (!threadId) return;
  try {
    const mark = threadRowFrameMark();
    const updated = (await UpdateThreadMode(threadId, next)) as Thread;
    syncThreadReply(updated, mark);
  } catch (err) {
    console.error('agent mode toggle: UpdateThreadMode failed', err);
    addErrorToast(`Failed to switch mode: ${errString(err)}`, err);
  }
}

/**
 * Advance the pane's thread to the next agent mode.
 */
export async function cycleAgentMode(pane: ThreadPane): Promise<void> {
  if (!pane.thread) return;
  await setAgentMode(pane, cycleMode(currentAgentMode(pane)));
}
