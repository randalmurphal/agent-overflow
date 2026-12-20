// Composer send flow.
//
// Owns nothing reactive: each call captures the current
// thread id / draft snapshot and delegates back to the pane + draft
// store for state changes. Keeping this pure functional makes the send
// path easy to trace from the click handler all the way to SendMessageWithOptions.

import { SendMessageWithOptions } from '../../stores/bindings';
import { getFlushedForThread } from '../../stores/sendQueue.svelte';
import { trackDirectSend } from '../../stores/threadInterrupt.svelte';
import type { Attachment } from '../../types/attachment';
import type { TerminalChip } from '../../types/draft';
import { addErrorToast, addToast } from '../../stores/toast.svelte';
import { isAssistantDraftMoved, isAssistantSessionGone } from '../../stores/assistants.svelte';
import { isSendUnconfirmed, isTransportClassError, isUndeliveredSendError } from '../../stores/transportStatus.svelte';
import { confirmUnsentMessageRestore } from '../../stores/unsentMessageConfirmation.svelte';
import { userFacingError } from '../../utils/userFacingError';
import { syncThreadReply } from '../../stores/panes.svelte';
import { threadRowFrameMark } from '../../stores/threadRowFrames';
import {
  projectSendResolved,
  projectSendStarted,
} from '../../stores/threadStatuses.svelte';
import type { SourceProposedPlan, Thread } from '../../types/models';
import type { OutgoingSendOptions } from '../../utils/sendOptions';
import { getThreadById } from '../../stores/threads.svelte';
import { autoPinNewThread, shouldAutoPinFirstSend } from '../../stores/threadAutoPin';

export interface SendOptions {
  threadId: string;
  message: string;
  /** Captured draft persistence must succeed before any send is issued. */
  draftReady?: Promise<void>;
  /** Built once per send; a retry reaches the wire with the same sendId. */
  options: OutgoingSendOptions;
  /** Draft snapshot used to restore the composer on send failure. */
  snapshot: {
    content: string;
    attachments: Attachment[];
    terminalChips: TerminalChip[];
    sourceProposedPlan?: SourceProposedPlan | null;
  };
  restoreDraft: (threadId: string, snapshot: SendOptions['snapshot']) => Promise<void>;
  draftThreadId: () => string | null;
  reportError: (message: string, err?: unknown) => void;
}

/**
 * Return whether the composer should relinquish its submitted snapshot.
 * A handoff, an accepted send and an explicit discard all consume it.
 * Callers are expected to set the pane's local `sending` flag around this
 * call so the UI reflects in-flight state — this function intentionally
 * knows nothing about it.
 *
 * The staged branch/worktree intent is NOT applied here. The host first
 * materializes the draft, then binds its workspace through the thread-scoped
 * operation, and only then calls this function.
 */
export async function dispatchSend(opts: SendOptions): Promise<boolean> {
  let sendStarted = false;
  // How the send ended, told as soon as it is known: a Stop pressed
  // meanwhile waits for it.
  const settleSend = trackDirectSend(opts.threadId);
  try {
    if (opts.draftReady) await opts.draftReady;
    const autoPinAfterSend = shouldAutoPinFirstSend(getThreadById(opts.threadId));
    // Flip the sidebar pill to Working the moment the user clicks Send.
    // Provider sessions for brand-new threads take seconds to cold-start
    // before the backend emits `turn_started`; without this, the row
    // would sit idle for that whole window while
    // the agent is clearly "working" from the user's POV. Cleared by
    // applyTurnStarted (takeover on real backend signal) or by the
    // catch branch below if SendMessageWithOptions itself rejects.
    projectSendStarted(opts.threadId);
    sendStarted = true;

    const mark = threadRowFrameMark();
    let updated = (await SendMessageWithOptions(opts.threadId, opts.message, opts.options)) as Thread;
    settleSend('accepted');
    if (autoPinAfterSend) {
      try { updated = await autoPinNewThread(updated); }
      catch (err) { opts.reportError(`Message sent, but pinning the thread failed: ${userFacingError(err)}`, err); }
    }
    syncThreadReply(updated, mark);
    return true;
  } catch (err) {
    const unconfirmed = sendStarted && isSendUnconfirmed(err);
    settleSend(unconfirmed || (sendStarted && isTransportClassError(err)) ? 'unknown' : 'refused');
    if (!unconfirmed) console.error('Failed to send message:', err);
    // The text is in the assistant's new thread's composer, put there by the
    // session-loss handoff or moved by a handoff; restoring it here as well
    // would leave it in two.
    if (isAssistantSessionGone(err) || isAssistantDraftMoved(err)) {
      if (sendStarted) projectSendResolved(opts.threadId);
      addToast('info', err.message);
      return true;
    }
    if (sendStarted) projectSendResolved(opts.threadId, { error: !unconfirmed });
    // A timeout leaves the registered write waiting for a late echo.
    // Keep the one submitted copy until the provider or a restore settles it.
    if (unconfirmed && getFlushedForThread(opts.threadId).some(item => item.sendId === opts.options.sendId)) {
      if (opts.draftThreadId() === opts.threadId) opts.reportError(userFacingError(err), err);
      else addErrorToast('Previous thread. ' + userFacingError(err), err);
      return true;
    }
    // A send whose socket broke is UNDECIDABLE here, and the transport has
    // already spent its one retry by the time this runs
    // (RETRY_ON_TRANSIENT_CLOSE). The message may be with the agent. Putting
    // it back silently is a guess whose wrong answer sends it twice, so ask —
    // and only for this class. A provider warning restores with its own
    // explicit duplicate risk below.
    //
    // "Leave it" discards the snapshot AND reports nothing further: the
    // person was shown the ambiguity and decided it, and a banner restating
    // the failure they just adjudicated would contradict their answer.
    if (sendStarted && isUndeliveredSendError(err) && !(await confirmUnsentMessageRestore())) {
      return true;
    }

    // restoreDraft always persists to the captured thread; it only touches
    // the local draft store if it's still on that thread. If the user has
    // moved on, surface a toast so the failed send is visible rather than
    // silent.
    //
    // Its own failure is a SECOND failure, not a replacement for the first:
    // it must neither swallow the send error's reporting below nor let the
    // "draft preserved" wording claim something that did not happen.
    let draftPreserved = true;
    try {
      await opts.restoreDraft(opts.threadId, opts.snapshot);
    } catch (restoreErr) {
      draftPreserved = false;
      console.error('Failed to restore the draft after a failed send:', restoreErr);
    }
    const readableError = userFacingError(err);
    const switched = opts.draftThreadId() !== opts.threadId;
    if (unconfirmed) {
      const warning = draftPreserved ? readableError : readableError + ' The draft could not be restored.';
      if (switched) addErrorToast('Previous thread. ' + warning, err);
      else opts.reportError(warning, err);
    } else if (switched) {
      addErrorToast(
        draftPreserved
          ? `Message to the previous thread failed to send; draft preserved: ${readableError}`
          : `Message to the previous thread failed to send, and its draft could not be saved: ${readableError}`,
        err,
      );
    } else {
      opts.reportError(
        draftPreserved
          ? `Failed to send message: ${readableError}`
          : `Failed to send message, and the draft could not be restored: ${readableError}`,
        err,
      );
    }
    return false;
  }
}
