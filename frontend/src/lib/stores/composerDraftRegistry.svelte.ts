import type { ComposerDraftStore } from './composerDraft.svelte';
import { hasWaitingDraftWrites } from './composerDraftSnapshots';
import { createStore } from '../utils/store.svelte';

const store = createStore();
const draftsByPane = store.collection(new Map<string, ComposerDraftStore>());

/**
 * Register a pane's composer-draft store. First registration wins —
 * subsequent calls for the same pane are recorded as passengers and
 * return a no-op dispose. This handles the case where ChatView (the
 * normal parent) AND Composer (a defensive registrant for standalone
 * test mounts and a future design-only composer path) both try to
 * register the same store reference. A reference-equal dispose check
 * cannot distinguish the two registrants, so without first-wins we
 * would tear down the entry as soon as either component unmounted —
 * leaving subsequent `getComposerDraftForPane` reads stale even
 * though the owning pane was still alive.
 */
export function registerComposerDraft(
  paneId: string,
  draft: ComposerDraftStore,
): () => void {
  if (draftsByPane.has(paneId)) {
    return () => {};
  }
  draftsByPane.set(paneId, draft);
  return () => {
    if (draftsByPane.get(paneId) === draft) {
      draftsByPane.delete(paneId);
    }
  };
}

/**
 * Look up a pane's composer draft store. Returns undefined if the pane
 * doesn't currently have one registered (pane closed, never mounted,
 * or a surface without a composer). Lets stores reach a pane's draft
 * without the composer piping it to them.
 */
export function getComposerDraftForPane(paneId: string): ComposerDraftStore | undefined {
  return draftsByPane.get(paneId);
}

/**
 * Whether any mounted composer holds unsaved text, attachments, or terminal
 * chips that reloading the page would lose (a pending or in-flight save, or
 * content on an unbacked/local-only draft).
 */
export function hasUnsavedComposerDrafts(): boolean {
  for (const draft of draftsByPane.values()) {
    if (draft.hasPendingSave) return true;
    if (draft.threadId !== null && hasWaitingDraftWrites(draft.threadId)) return true;
    if (draft.hasDraft && (!draft.persists || draft.threadId === null)) return true;
  }
  return false;
}
