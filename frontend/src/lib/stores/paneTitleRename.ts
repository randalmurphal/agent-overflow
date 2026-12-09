// The pane title's rename affordance, reachable from outside the header.
//
// Two halves, one owner. `PaneTitleHandle` publishes an imperative handle so a
// command elsewhere (the composer's `/rename` with no argument) can open the
// same inline editor the user gets by right-clicking the title — rather than a
// second rename UI that would have to be kept in step with it. And
// `renameThreadTitle` is the write itself, shared so `/rename <text>` and the
// inline editor's Enter commit are literally the same call.
//
// Registry shape mirrors composerPickerRegistry: a plain Map keyed by paneId,
// no `$state`, because callers invoke it imperatively and never subscribe.

import { isAssistantNameTaken } from './assistants.svelte';
import { isEmptyDraftCleanupPending, settleEmptyDraftCleanup } from './emptyDraftCleanup';
import { GetThread, RenameThread } from './bindings';
import { syncThreadReply } from './panes.svelte';
import { threadRowFrameMark } from './threadRowFrames';
import type { Thread } from '../types/models';
import { errString } from '../utils/errors';
import { createStore } from '../utils/store.svelte';

export interface PaneTitleRenameHandle {
  /** Opens the inline editor seeded with the current title. */
  start: () => void;
}

const store = createStore();
const handles = store.collection(new Map<string, PaneTitleRenameHandle>());

export function registerPaneTitleRename(
  paneId: string,
  handle: PaneTitleRenameHandle,
): () => void {
  handles.set(paneId, handle);
  return () => {
    if (handles.get(paneId) === handle) handles.delete(paneId);
  };
}

/** Open the pane's inline rename editor. False when the pane has no title. */
export function startPaneTitleRename(paneId: string | null | undefined): boolean {
  if (!paneId) return false;
  const handle = handles.get(paneId);
  if (!handle) return false;
  handle.start();
  return true;
}

export interface RenameResult {
  ok: boolean;
  /** User-facing failure text, already formatted. */
  error?: string;
  /** The error behind `error`, for its details and copy actions. */
  cause?: unknown;
  /** The name is another assistant's: `error` names it, shown where it was typed. */
  nameTaken?: boolean;
}

/**
 * Persist a new title and refresh the row.
 *
 * `RenameThread` returns void, so the row is re-read rather than
 * hand-assembled — the sidebar and every pane showing the thread pick the new
 * title up from one `syncThread`. An empty or unchanged title is a quiet
 * no-op: the user is already looking at that title, so there is nothing to
 * report.
 */
export async function renameThreadTitle(
  threadId: string,
  title: string,
  currentTitle?: string,
): Promise<RenameResult> {
  const next = title.trim();
  if (next === '' || next === currentTitle) return { ok: true };
  try {
    // An emptied draft whose delete was in flight has no title left to set.
    if (isEmptyDraftCleanupPending(threadId) && await settleEmptyDraftCleanup(threadId)) return { ok: true };
    const mark = threadRowFrameMark();
    await RenameThread(threadId, next);
    const updated = (await GetThread(threadId)) as Thread;
    syncThreadReply(updated, mark);
    return { ok: true };
  } catch (err) {
    if (isAssistantNameTaken(err)) return { ok: false, error: err.message, cause: err, nameTaken: true };
    console.error('Rename thread failed:', err);
    return { ok: false, error: `Failed to rename thread: ${errString(err)}`, cause: err };
  }
}
