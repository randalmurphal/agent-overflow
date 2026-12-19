// `/side-chat`: fork the focused pane's thread into a hidden scratch thread
// and open it in a companion pane beside its source.
//
// The pane owns the fork's lifetime. Closing it deletes the thread through
// companionPanes.svelte#closeCompanion. When its source pane leaves the
// thread (switches or closes) the side chat is hidden with the thread's other
// companions and reopens with it (companionStash.ts). Keep promotes it into an
// ordinary thread and swaps the companion for a normal thread pane in place. Both
// bindings carry the thread id, so the call routes to the computer that owns
// the thread and the pane addresses the same one.

import { ForkSideChat, PromoteScratchThread } from './bindings';
import { closeCompanion, companionForSource, openCompanion } from './companionPanes.svelte';
import { hasStashedSideChat, releaseKeptSideChat } from './companionStash';
import { getPaneLayoutItems } from './paneLayout.svelte';
import {
  createPane,
  destroyPane,
  getFocusedPaneId,
  getPane,
  mountThreadInPane,
  openThreadInNewPane,
  syncThreadReply,
} from './panes.svelte';
import { threadRowFrameMark } from './threadRowFrames';
import { deleteSideChatThread } from './sideChatThread';
import { addErrorToast } from './toast.svelte';
import type { ThreadPane } from './thread.svelte';
import type { Thread } from '../types/models';
import { userFacingError } from '../utils/userFacingError';

export const SIDE_CHAT_COMPANION_KIND = 'side-chat' as const;

export interface SideChatResult {
  /** User-facing failure text. Empty on success. */
  error: string;
}

/**
 * Fork `pane`'s thread into a side chat and open it beside the pane.
 *
 * Available mid-turn: the fork takes the tail with the running turn
 * included, and the source keeps streaming untouched.
 */
export async function openSideChat(pane: ThreadPane): Promise<SideChatResult> {
  const threadId = pane.threadId;
  if (!threadId) return { error: 'Open a thread before starting a side chat.' };
  if (companionForSource(pane.paneId, SIDE_CHAT_COMPANION_KIND)) {
    return { error: 'This pane already has a side chat open.' };
  }

  if (hasStashedSideChat(threadId)) {
    return { error: 'This thread already has a side chat. Switch away and back to retry opening it.' };
  }

  const companion = openCompanion(pane.paneId, SIDE_CHAT_COMPANION_KIND);
  if (!companion) return { error: 'The pane moved on before the side chat opened.' };
  const preparingPane = createPane(companion.paneId);
  const stillOwnsPane = () => getPane(companion.paneId) === preparingPane;
  let fork: Thread;
  try {
    fork = (await ForkSideChat(threadId)) as Thread;
  } catch (err) {
    if (stillOwnsPane()) closeCompanion(companion.paneId);
    console.error('Failed to start a side chat:', err);
    return { error: userFacingError(err, 'Failed to start a side chat.') };
  }
  // Closing and reopening can reuse the pane ID. Only this particular pane
  // instance may receive the completed fork or be removed on failure.
  if (!stillOwnsPane() || pane.threadId !== threadId) {
    if (stillOwnsPane()) closeCompanion(companion.paneId);
    await deleteSideChatThread(fork.id);
    return { error: 'The pane moved on before the side chat opened.' };
  }
  try {
    await mountThreadInPane(fork, preparingPane);
  } catch (err) {
    console.error('Failed to open the side chat pane:', err);
    if (stillOwnsPane()) closeCompanion(companion.paneId);
    return { error: userFacingError(err, 'Failed to open the side chat.') };
  }
  return { error: '' };
}

/**
 * Keep: promote the side chat's scratch thread into an ordinary thread and
 * replace the companion with a normal thread pane in the same slot.
 */
export async function keepSideChat(paneId: string): Promise<void> {
  const pane = getPane(paneId);
  const focused = getFocusedPaneId();
  const threadId = pane?.threadId;
  if (!threadId) return;
  let promoted: Thread;
  const mark = threadRowFrameMark();
  try {
    promoted = (await PromoteScratchThread(threadId)) as Thread;
  } catch (err) {
    console.error('Failed to keep the side chat:', err);
    addErrorToast(userFacingError(err, 'Failed to keep this side chat.'), err);
    return;
  }
  if (getPane(paneId) !== pane || pane.threadId !== threadId || getFocusedPaneId() !== focused) {
    // The backend announces the listed thread. Leave navigation alone.
    releaseKeptSideChat(threadId);
    return;
  }
  const insertIndex = getPaneLayoutItems().findIndex((item) => item.paneId === paneId);
  // Destroyed rather than closed: the thread is kept, so nothing deletes it.
  // The pane goes first, or the reopen below would find the thread still
  // mounted and reveal the pane that is on its way out. destroyPane cascades
  // into the companion registry through the destroyed-pane observer, which
  // drops the registration. Its close edge stashes the side chat's own
  // companions under the thread, so the new pane reopens them.
  destroyPane(paneId);
  promoted = syncThreadReply(promoted, mark);
  await openThreadInNewPane(promoted, insertIndex < 0 ? undefined : insertIndex);
}
