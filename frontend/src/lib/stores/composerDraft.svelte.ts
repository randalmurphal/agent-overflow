import { debounce } from '../utils/debounce';
import { prependDraftSnapshot } from '../utils/mergeDraftSnapshots';
import { isPassiveConnectionFailure } from '../transport/passiveReadFailure';
import { threadHasScope } from '../transport/entityScopes';
import type { Attachment } from '../types/attachment';
import type { ComposerDraftSnapshot, Draft, TerminalChip } from '../types/draft';
import type { SourceProposedPlan } from '../types/models';
import {
  GetDraft,
  ListAttachments,
  SaveDraft,
} from './bindings';
import {
  cloneDraftSnapshot,
  draftSnapshotMatchesPersistedState,
  forgetDraftSnapshot,
  forgetDraftSnapshotIfMatches,
  getRememberedDraftSnapshotForStore,
  hasRememberedDraftSnapshot,
  hasWaitingDraftWrites,
  abandonDraftThreadWrites,
  DraftThreadDeletedError,
  markDraftThreadDeleted,
  rememberDraftSnapshot,
  queueDraftSave,
  queueDraftThreadCleanup,
  unsavedDraftSnapshot,
  waitForActiveDraftSaves,
} from './composerDraftSnapshots';
import { TransportError } from '../transport/wsClient';
import { addErrorToast } from './toast.svelte';
import { errString } from '../utils/errors';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { ensureImagePlaceholders } from '../utils/imagePlaceholders';
import { DRAFT_SAVE_DEBOUNCE_MS } from '../pageTiming';


export interface DraftStoreOptions {
  debounceMs?: number;
  /**
   * Where mutations go. Fixed for the store's lifetime — a store never
   * changes modes, so no call sequence can leave persisted state behind
   * from a mode it has since left, and `persists` below is the one guard
   * every persistence-touching function opens with.
   *
   * - `'backend'` (default) — the thread's draft row plus the shared
   *   snapshot registry. This is the composer.
   * - `'none'` — purely local state. No RPC or registry;
   *   `hasPendingSave` stays false and nothing hydrates. Seed it with
   *   `seedLocalSnapshot`. For surfaces that edit a COPY of a message and
   *   must not touch the draft the thread's real composer is holding —
   *   one SaveDraft or one registry write from such a store would
   *   overwrite work the user can see.
   */
  persistence?: 'backend' | 'none';
}

/**
 * What the empty-draft cleanup did, and where text typed meanwhile went.
 * `unsaved` is text this client typed into the thread and left there by
 * moving on, which the caller keeps in a new thread; text the store still
 * holds is carried in its buffer instead.
 */
export type EmptyThreadCleanup =
  | { outcome: 'deleted'; unsaved: ComposerDraftSnapshot | null }
  /** The thread stays: nothing this client wrote waits on it, or its stored draft was read and is empty. */
  | { outcome: 'kept' }
  /**
   * The thread stays and may hold another screen's draft, and nothing this
   * client wrote meanwhile had content: its waiting writes were dropped and
   * the store stays on the thread. A failed read has been reported.
   */
  | { outcome: 'yielded' }
  /** Another screen's draft kept the thread; this client's text left it. */
  | { outcome: 'contested'; unsaved: ComposerDraftSnapshot | null }
  /**
   * The delete failed or the kept draft could not be read, so whether the
   * thread exists or holds another screen's draft is not known. Treated as
   * contested; the failure has been reported.
   */
  | { outcome: 'unknown'; unsaved: ComposerDraftSnapshot | null };

/**
 * Per-thread composer draft state. One instance manages its own timers and
 * requests; the caller is expected to call `setThread` whenever the active
 * thread changes so we can hydrate / flush correctly.
 */
export function createComposerDraftStore(options: DraftStoreOptions = {}) {
  const debounceMs = options.debounceMs ?? DRAFT_SAVE_DEBOUNCE_MS;
  const persists = options.persistence !== 'none';

  let threadId: string | null = $state(null);
  let content: string = $state('');
  // History recall can temporarily paint other text without editing the draft.
  let unconfirmedContent = $state<string | null>(null);
  let attachments: Attachment[] = $state.raw([]);
  let terminalChips: TerminalChip[] = $state.raw([]);
  // sourceProposedPlan links the draft back to a proposed-plan item when the
  // draft was seeded by "Implement plan in new thread". The send path reads
  // it so the original plan is marked Accepted on first send; cleared
  // afterwards so subsequent turns in this thread don't re-mark.
  let sourceProposedPlan: SourceProposedPlan | null = $state.raw(null);
  let hydrating: boolean = $state(false);
  let movingContext = $state<symbol | null>(null);
  let waitForUploads: (() => Promise<void>) | null = null;

  let pendingSaveGeneration = 0;
  let switchGeneration = 0;
  // A new editing destination invalidates pending gestures. Adoption of a
  // materialized placeholder preserves this context, unlike hydration epochs.
  let contextKey = $state(Symbol());
  let hasPendingSave: boolean = $state(false);
  // Cleanup follows this screen's edit or materialization. A newly listed
  // remote row may still be waiting for its creator's first debounced save;
  // an empty hydrate is not permission to delete that row.
  let ownsEmptyThreadCleanup = $state(false);
  // Edge-trigger for the fire-and-forget save paths (debounce, flush,
  // switch-flush): the first failure after a working period toasts, the
  // retries a failing backend provokes every debounce tick do not. Reset
  // by any successful save. The awaited paths (restoreDraftFor) rethrow
  // instead — their callers own the message.
  let saveFailureSurfaced = false;
  // The thread whose unsaved text this store handed on (releaseDeletedThread,
  // yieldContestedThread): carried in the buffer or returned to the caller.
  // Its own writes that were waiting for that thread went with the text, so
  // their refusal is not a failure to report.
  let releasedThreadId: string | null = null;
  let threadGone: ((id: string) => void) | null = null;

  // ---- persistence ----
  //
  // Every RPC and every write to the shared snapshot registry passes
  // through one of the functions below, and each opens with the same
  // `persists` guard. That is the ONE mechanism that makes a local store
  // inert: there is no second place to consult, and a new call site is
  // inert by construction rather than by remembering to add a check.
  //
  // `draftRowsReachable()` is the second, narrower guard, and it answers
  // a different question: not "is this store allowed to persist" but
  // "can this SESSION reach a draft row at all". GetDraft and SaveDraft
  // both carry `threads:operate`, so a view-only device that
  // opens a thread and types would spend one refused hydrate per open
  // and one refused save per debounce tick — and the save path toasts.
  // It gates the RPC-issuing functions; the shared snapshot
  // registry stays live, so a draft typed on such a device still follows
  // it between panes for as long as the tab is open. Read per call, not
  // captured: a pane can be constructed before the bootstrap manifest
  // resolves, and a captured `false` would leave the owner's own
  // composer silently not saving.
  function draftRowsReachable(id = threadId): boolean {
    return persists && threadHasScope('threads:operate', id);
  }

  function rememberSnapshot(id: string, snapshot: ComposerDraftSnapshot): void {
    if (!persists) return;
    rememberDraftSnapshot(id, snapshot);
  }

  function forgetSnapshot(id: string): void {
    if (!persists) return;
    forgetDraftSnapshot(id);
  }

  function peekSnapshot(id: string): ComposerDraftSnapshot | undefined {
    if (!persists) return undefined;
    return getRememberedDraftSnapshotForStore(id);
  }

  function clearLocalSnapshotIfCurrent(id: string, savedSnapshot: ComposerDraftSnapshot): void {
    if (!persists) return;
    forgetDraftSnapshotIfMatches(id, savedSnapshot);
    if (threadId === id && draftSnapshotMatchesPersistedState(buildSnapshot(), savedSnapshot)) {
      hasPendingSave = false;
    }
  }

  /**
   * Read the persisted draft row and its attachment records as a snapshot.
   * The image-placeholder normalization is part of the read: a row whose
   * content lost a `[Image #n]` marker must come back with it, or the
   * attachment renders as an invisible extra on the next send. A file
   * attachment is untouched by it — the records carry their own kind, and a
   * file never had a marker to restore.
   *
   * Rejects with the underlying error — the callers decide what a failed
   * read means for them.
   */
  async function fetchPersistedSnapshot(id: string): Promise<ComposerDraftSnapshot & { unconfirmedSend?: boolean }> {
    const draft = (await GetDraft(id)) as Draft;
    const attachmentIds = draft.attachmentIds ?? [];
    if (attachmentIds.length === 0) {
      return {
        ...(draft.unconfirmedSend && { unconfirmedSend: true }),
        content: draft.content ?? '',
        attachments: [],
        terminalChips: draft.terminalChips ?? [],
        sourceProposedPlan: draft.sourceProposedPlan ?? null,
      };
    }
    const records = ((await ListAttachments(id)) as Attachment[] | null) ?? [];
    const byId = new Map(records.map((record) => [record.id, record]));
    const attachments = attachmentIds.map((attachmentId) => {
      const record = byId.get(attachmentId);
      if (!record) throw new Error('A saved draft attachment is unavailable.');
      return record;
    });
    return {
      ...(draft.unconfirmedSend && { unconfirmedSend: true }),
      content: ensureImagePlaceholders(draft.content ?? '', attachments),
      attachments,
      terminalChips: draft.terminalChips ?? [],
      sourceProposedPlan: draft.sourceProposedPlan ?? null,
    };
  }

  async function saveSnapshot(id: string, snapshot: ComposerDraftSnapshot, kind: 'autosave' | 'send' = 'autosave'): Promise<void> {
    if (!draftRowsReachable(id)) return;
    // Record at admission, not on rejection: a late failure must not revive
    // a consumed draft or overwrite edits made while this write was pending.
    rememberSnapshot(id, snapshot);
    if (threadId === id && draftSnapshotMatchesPersistedState(buildSnapshot(), snapshot)) hasPendingSave = true;
    try {
      const written = await queueDraftSave(id, () => SaveDraft(
        id,
        snapshot.content,
        snapshot.attachments.map((attachment) => attachment.id),
        snapshot.terminalChips,
        snapshot.sourceProposedPlan,
      ), kind);
      if (!written) return;
      clearLocalSnapshotIfCurrent(id, snapshot);
      saveFailureSurfaced = false;
    } catch (err) {
      if (err instanceof DraftThreadDeletedError && releasedThreadId === id) return;
      if (threadId === id && draftSnapshotMatchesPersistedState(buildSnapshot(), snapshot)) {
        hasPendingSave = true;
      }
      // The thread was deleted under this composer (another screen erased
      // it). The handler treats that like the deletion broadcast, which
      // moves unsaved text to a fresh thread.
      if (err instanceof TransportError && err.code === 'not_found') {
        threadGone?.(id);
        if (releasedThreadId === id) return;
      }
      throw err;
    }
  }

  /** Let go of `id` while keeping the buffer, for the next adopted thread. */
  function detachKeepingBuffer(id: string): void {
    debouncedSave.cancel();
    pendingSaveGeneration++;
    switchGeneration++;
    threadId = null;
    hasPendingSave = false;
    hydrating = false;
    releasedThreadId = id;
  }

  /**
   * The thread `id` was deleted: no write for it is sent again. A store
   * still on it lets go of the id and keeps its buffer, so what was typed
   * meanwhile goes to the thread the caller adopts next. A store that has
   * moved on returns the unsaved text it left there, for the caller to keep
   * in a new thread. Idempotent: a second call returns null.
   */
  function releaseDeletedThread(id: string): ComposerDraftSnapshot | null {
    if (!persists) return null;
    const unsaved = markDraftThreadDeleted(id) ?? null;
    if (threadId === id) {
      detachKeepingBuffer(id);
      return null;
    }
    if (unsaved) releasedThreadId = id;
    return unsaved;
  }

  /**
   * The cleanup kept `id` because another screen saved a draft into it, or
   * could not learn whether it did. Text this client typed meanwhile must
   * not overwrite that draft, so its waiting writes are dropped and the text
   * goes to a new thread: carried in the buffer when the store is still on
   * `id`, returned otherwise.
   */
  function yieldContestedThread(id: string): ComposerDraftSnapshot | null {
    const unsaved = abandonDraftThreadWrites(id) ?? null;
    if (threadId === id) {
      detachKeepingBuffer(id);
      return null;
    }
    return unsaved;
  }

  /**
   * As yieldContestedThread, when what this client wrote meanwhile has no
   * content: there is nothing to move, so the store stays on `id` and only
   * its waiting writes (an erasing save) are dropped.
   */
  function dropEmptyWrites(id: string): void {
    abandonDraftThreadWrites(id);
    if (threadId !== id) return;
    debouncedSave.cancel();
    pendingSaveGeneration++;
    hasPendingSave = false;
  }

  /** Did another screen leave content in `id`'s stored draft? */
  async function storedDraftHasContent(id: string): Promise<boolean> {
    const stored = (await GetDraft(id)) as Draft;
    return (stored.content ?? '').trim() !== ''
      || (stored.attachmentIds ?? []).length > 0
      || (stored.terminalChips ?? []).length > 0
      || Boolean(stored.sourceProposedPlan);
  }

  // The one surfacing point for the paths that swallow saveSnapshot's
  // rejection. The text itself is safe either way (remembered snapshot +
  // `hasPendingSave` retry machinery) — this is about the user KNOWING
  // their draft is not durably saved, instead of finding out on the next
  // restart.
  function surfaceSwallowedSaveFailure(failureLabel: string, err: unknown): void {
    if (saveFailureSurfaced) return;
    saveFailureSurfaced = true;
    addErrorToast(`${failureLabel}: ${errString(err)}`, err);
  }

  async function hydrate(id: string, expectedGeneration: number): Promise<void> {
    if (!draftRowsReachable(id)) return;
    hydrating = true;
    const cached = peekSnapshot(id);
    if (cached) {
      ownsEmptyThreadCleanup = true;
      applySnapshot(cached);
      hasPendingSave = true;
    }
    try {
      const loaded = await fetchPersistedSnapshot(id);
      if (threadId !== id || switchGeneration !== expectedGeneration) return; // thread switched while loading
      const currentCached = peekSnapshot(id);
      applySnapshot(currentCached ?? loaded);
      if (loaded.unconfirmedSend && (!currentCached || draftSnapshotMatchesPersistedState(currentCached, loaded))) {
        unconfirmedContent = loaded.content;
      }
    } catch (err) {
      if (isPassiveConnectionFailure(err)) return;
      if (threadId === id && switchGeneration === expectedGeneration) {
        // The composer renders empty over a row that still exists — say
        // so, or a draft the user KNOWS they left here reads as lost.
        addErrorToast(`Failed to load draft: ${errString(err)}`, err);
      }
    } finally {
      if (threadId === id && switchGeneration === expectedGeneration) {
        hydrating = false;
      }
    }
  }

  const debouncedSave = debounce(async (id: string, generation: number) => {
    if (threadId !== id || generation !== pendingSaveGeneration) return;
    try {
      await saveSnapshot(id, buildSnapshot());
    } catch (err) {
      // The unsaved snapshot is retained; surfacing is edge-triggered
      // so a failing backend doesn't toast on every debounce tick.
      surfaceSwallowedSaveFailure('Failed to save draft', err);
    }
  }, debounceMs);

  function queueSave(): void {
    if (!threadId || !draftRowsReachable()) return;
    const id = threadId;
    const generation = ++pendingSaveGeneration;
    hasPendingSave = true;
    debouncedSave(id, generation);
  }

  async function flush(): Promise<void> {
    if (!threadId || !draftRowsReachable()) return;
    debouncedSave.cancel();
    const id = threadId;
    const snapshot = buildSnapshot();
    try {
      await saveSnapshot(id, snapshot);
    } catch (err) {
      surfaceSwallowedSaveFailure('Failed to save draft', err);
    }
  }

  async function flushPending(): Promise<void> {
    if (!hasPendingSave) return;
    await flush();
  }

  function buildSnapshot(): ComposerDraftSnapshot {
    return {
      content,
      attachments,
      terminalChips,
      sourceProposedPlan,
    };
  }

  function applySnapshot(snapshot: ComposerDraftSnapshot): void {
    const cloned = cloneDraftSnapshot(snapshot);
    content = cloned.content;
    unconfirmedContent = null;
    attachments = cloned.attachments;
    terminalChips = cloned.terminalChips;
    sourceProposedPlan = cloned.sourceProposedPlan;
  }

  // Called on every mutation, so it checks `persists` itself rather than
  // building a snapshot per keystroke for `rememberSnapshot` to discard.
  function rememberCurrentDraft(): void {
    unconfirmedContent = null;
    ownsEmptyThreadCleanup = true;
    if (!persists || !threadId) return;
    rememberSnapshot(threadId, buildSnapshot());
  }

  async function setThread(id: string | null): Promise<void> {
    if (threadId === id) return;
    contextKey = Symbol();
    const previousId = threadId;
    const previousSnapshot = previousId && hasPendingSave ? buildSnapshot() : null;
    debouncedSave.cancel();
    pendingSaveGeneration++;
    const generation = ++switchGeneration;
    if (previousId && previousSnapshot) {
      rememberSnapshot(previousId, previousSnapshot);
      void saveSnapshot(previousId, previousSnapshot)
        .catch((err: unknown) => {
          surfaceSwallowedSaveFailure('Failed to save draft', err);
        });
    }
    threadId = id;
    ownsEmptyThreadCleanup = false;
    content = '';
    unconfirmedContent = null;
    attachments = [];
    terminalChips = [];
    sourceProposedPlan = null;
    hasPendingSave = false;
    hydrating = false;
    if (id && persists) {
      await hydrate(id, generation);
      if (generation !== switchGeneration || threadId !== id) return;
    }
  }

  function adoptThread(id: string): void {
    if (threadId === id) return;
    debouncedSave.cancel();
    pendingSaveGeneration++;
    switchGeneration++;
    threadId = id;
    ownsEmptyThreadCleanup = true;
    hydrating = false;
    rememberSnapshot(id, buildSnapshot());
    if (
      persists
      && (content.trim() || attachments.length > 0 || terminalChips.length > 0 || sourceProposedPlan)
    ) {
      hasPendingSave = true;
      queueSave();
    }
  }

  async function reloadFromBackend(id: string | null = threadId): Promise<void> {
    if (!id || threadId !== id) return;
    // A local store has no backend row behind it: local state IS the draft,
    // and re-reading would blank it.
    if (!persists) return;
    debouncedSave.cancel();
    pendingSaveGeneration++;
    forgetSnapshot(id);
    hasPendingSave = false;
    const generation = ++switchGeneration;
    await hydrate(id, generation);
  }

  async function prepareForExternalDraftReplace(id: string | null = threadId): Promise<void> {
    if (!id) return;
    // Nothing external can replace a local draft — there is no row to
    // replace and no in-flight write to wait for.
    if (!persists) return;
    if (threadId === id) {
      debouncedSave.cancel();
      pendingSaveGeneration++;
      hasPendingSave = false;
    }
    forgetSnapshot(id);
    await waitForActiveDraftSaves(id);
  }

  async function restoreDraftFor(
    id: string,
    snapshot: {
      content: string;
      attachments: Attachment[];
      terminalChips: TerminalChip[];
      sourceProposedPlan?: SourceProposedPlan | null;
    },
  ): Promise<void> {
    const restoredSnapshot: ComposerDraftSnapshot = {
      content: snapshot.content,
      attachments: snapshot.attachments,
      terminalChips: snapshot.terminalChips,
      sourceProposedPlan: snapshot.sourceProposedPlan ?? null,
    };
    if (threadId === id) {
      debouncedSave.cancel();
      pendingSaveGeneration++;
      applySnapshot(restoredSnapshot);
    }
    // On failure saveSnapshot has already remembered the snapshot and, on
    // this thread, raised `hasPendingSave`, so the painted text survives
    // and retries.
    await saveSnapshot(id, restoredSnapshot);
  }

  async function restoreUnsentDraftFor(id: string, snapshot: Parameters<typeof restoreDraftFor>[1]): Promise<void> {
    const failed: ComposerDraftSnapshot = { ...snapshot, sourceProposedPlan: snapshot.sourceProposedPlan ?? null };
    let current = threadId === id ? buildSnapshot() : peekSnapshot(id);
    if (!current) {
      try {
        const saved = await fetchPersistedSnapshot(id);
        // Reads may finish after a thread switch or fresh edits.
        current = threadId === id ? buildSnapshot() : peekSnapshot(id) ?? saved;
      } catch (err) {
        // Keep the submitted text recoverable locally; do not overwrite a
        // remote draft whose current contents could not be read.
        current = threadId === id ? buildSnapshot() : peekSnapshot(id);
        if (!current) { rememberSnapshot(id, failed); throw err; }
      }
    }
    await restoreDraftFor(id, draftSnapshotMatchesPersistedState(failed, current)
      ? current : prependDraftSnapshot(failed, current));
  }

  return {
    // ---- reads ----
    get threadId() { return threadId; },
    get contextKey() { return contextKey; },
    get content() { return content; },
    get showRecoveryWarning() { return unconfirmedContent === content; },
    get attachments() { return attachments; },
    get terminalChips() { return terminalChips; },
    get sourceProposedPlan() { return sourceProposedPlan; },
    get hydrating() { return hydrating; },
    get moving() { return movingContext === contextKey; },
    registerUploadWaiter(waiter: () => Promise<void>): () => void {
      waitForUploads = waiter;
      return () => { if (waitForUploads === waiter) waitForUploads = null; };
    },
    beginMove(): () => void {
      if (movingContext === contextKey) throw new Error('This draft is already changing projects.');
      const claim = contextKey;
      movingContext = claim;
      return () => { if (movingContext === claim) movingContext = null; };
    },
    async settleUploads(): Promise<void> { await waitForUploads?.(); },
    snapshot(): ComposerDraftSnapshot { return cloneDraftSnapshot(buildSnapshot()); },
    get hasPendingSave() { return hasPendingSave; },
    get ownsEmptyThreadCleanup() { return ownsEmptyThreadCleanup; },
    get hasDraft() {
      return content.trim().length > 0 || attachments.length > 0 || terminalChips.length > 0;
    },
    /** False for a `persistence: 'none'` store. */
    get persists() { return persists; },

    // ---- thread lifecycle ----
    setThread,
    adoptThread,
    reloadFromBackend,
    prepareForExternalDraftReplace,
    flush,
    flushPending,

    /**
     * Delete the empty thread `id` through `remove` (DeleteEmptyDraftThread),
     * after every write admitted before it. Saves admitted meanwhile wait for
     * the answer: sent to the kept thread; never sent when it was deleted,
     * when another screen's draft is what kept it, or when either could not
     * be learned. Rejects with `remove`'s error only when nothing typed here
     * has content, after dropping any write still waiting.
     */
    deleteEmptyThread(id: string, remove: () => Promise<boolean>): Promise<EmptyThreadCleanup> {
      return queueDraftThreadCleanup(id, async (): Promise<EmptyThreadCleanup> => {
        // Anything this client wrote since the decision can overwrite, an
        // erasing save included: a queued write, or unsaved state a
        // debounce has yet to admit.
        const writesWait = () => persists && (hasRememberedDraftSnapshot(id) || hasWaitingDraftWrites(id));
        const holdsTyping = () => persists && unsavedDraftSnapshot(id) !== undefined;
        // Neither answer is known: keep this client's writes off the thread
        // rather than let them run there.
        const yieldUnknown = (label: string, err: unknown): EmptyThreadCleanup => {
          reportFrontendDiagnostic(`Empty-draft cleanup: ${label}`, errString(err));
          if (!holdsTyping()) {
            addErrorToast(`${label}: ${errString(err)}`, err);
            dropEmptyWrites(id);
            return { outcome: 'yielded' };
          }
          addErrorToast(`${label}; the text typed meanwhile moved to a new thread: ${errString(err)}`, err);
          return { outcome: 'unknown', unsaved: yieldContestedThread(id) };
        };
        let removed: boolean;
        try {
          removed = await remove();
        } catch (err) {
          if (holdsTyping()) return yieldUnknown('Could not remove an emptied new thread', err);
          if (writesWait()) dropEmptyWrites(id);
          throw err;
        }
        if (removed) return { outcome: 'deleted', unsaved: releaseDeletedThread(id) };
        if (!writesWait()) return { outcome: 'kept' };
        let stored: boolean;
        try {
          stored = await storedDraftHasContent(id);
        } catch (err) {
          return yieldUnknown('Could not read the draft another screen may have saved', err);
        }
        if (!stored) return { outcome: 'kept' };
        if (holdsTyping()) return { outcome: 'contested', unsaved: yieldContestedThread(id) };
        // Nothing typed here to keep: show the other screen's draft.
        dropEmptyWrites(id);
        void reloadFromBackend(id);
        return { outcome: 'yielded' };
      });
    },
    releaseDeletedThread,
    /** Called when a save learns the thread was deleted under this store. */
    registerThreadGoneHandler(handler: (id: string) => void): () => void {
      threadGone = handler;
      return () => { if (threadGone === handler) threadGone = null; };
    },

    /**
     * Admit the captured dirty draft before clearing locally. Older saves
     * finish first; later typing queues behind this write without extending
     * the send's wait. A clean hydrated draft needs no write.
     */
    prepareForSend(): Promise<void> {
      const id = threadId;
      if (!id || !persists) return Promise.resolve();
      debouncedSave.cancel();
      return hasPendingSave ? saveSnapshot(id, buildSnapshot(), 'send') : waitForActiveDraftSaves(id);
    },

    /**
     * Read a thread's persisted draft as a snapshot, normalized exactly
     * as hydration normalizes it (they share one loader, so a caller that
     * merges against the row can never disagree with what a hydrate would
     * have shown). Pure read: it touches no store state, which is why it
     * takes the thread explicitly and works regardless of where this store
     * is pointed.
     *
     * Rejects on failure. A caller merging edited text into the row has to
     * know it never read the row — an empty snapshot would look like an
     * empty draft and silently take the "nothing to merge" branch.
     */
    loadPersistedSnapshot(id: string): Promise<ComposerDraftSnapshot> {
      return fetchPersistedSnapshot(id);
    },

    /**
     * Point a local store at a thread and fill it, without hydrating.
     * The seeded content is the caller's — a message being edited, say —
     * not the thread's persisted draft, so there is nothing to load and
     * nothing to save.
     *
     * Refuses on a persisting store: seeding one would show state the
     * backend row does not have and the next mutation would overwrite the
     * user's real draft with it.
     */
    seedLocalSnapshot(id: string | null, snapshot: ComposerDraftSnapshot): void {
      if (persists) {
        throw new Error('seedLocalSnapshot requires a store created with persistence: "none"');
      }
      debouncedSave.cancel();
      pendingSaveGeneration++;
      switchGeneration++;
      contextKey = Symbol();
      threadId = id;
      applySnapshot(snapshot);
      hasPendingSave = false;
      hydrating = false;
      },

    /**
     * Paint a history-recall preview into the composer WITHOUT touching
     * persistence: no debounce queue, no snapshot registry, no SQLite.
     * Browsing past messages must never overwrite the durable draft row —
     * a restart restores what the user TYPED, not what they were looking
     * at. Self-guarding: while a save is pending (`hasPendingSave`), the
     * paint is refused outright — the pending snapshot holds real typed
     * state, and painting over it would let the switch-flush persist the
     * preview. The recall controller flushes before its first paint, so
     * the refusal only fires on a failed-save race; it leaves content
     * unchanged, which the controller's attestation reads as session
     * over. Previews never queue a save, so after the guard passes there
     * is no timer to cancel and nothing here touches the debounce. The
     * next real edit goes through `setContent` as usual, which is what
     * makes an edited recall take over as the draft.
     */
    applyHistoryPreview(text: string): void {
      if (hasPendingSave) return;
      content = text;
    },

    // ---- content mutations ----
    dismissRecoveryWarning() { unconfirmedContent = null; },
    setContent(next: string): void {
      content = next;
      rememberCurrentDraft();
      queueSave();
    },

    setContentAndAttachments(nextContent: string, nextAttachments: Attachment[]): void {
      content = nextContent;
      attachments = [...nextAttachments];
      rememberCurrentDraft();
      queueSave();
    },

    removeAttachment(id: string): void {
      const next = attachments.filter((a) => a.id !== id);
      if (next.length === attachments.length) return;
      attachments = next;
      rememberCurrentDraft();
      queueSave();
    },

    addAttachment(attachment: Attachment): void {
      if (attachments.some((a) => a.id === attachment.id)) return;
      attachments = [...attachments, attachment];
      rememberCurrentDraft();
      queueSave();
    },

    addTerminalChip(chip: TerminalChip): void {
      if (terminalChips.some((c) => c.id === chip.id)) return;
      terminalChips = [...terminalChips, chip];
      rememberCurrentDraft();
      queueSave();
    },

    removeTerminalChip(id: string): void {
      const next = terminalChips.filter((c) => c.id !== id);
      if (next.length === terminalChips.length) return;
      terminalChips = next;
      rememberCurrentDraft();
      queueSave();
    },

    /**
     * Clear the visible composer for a captured send. The send/queue RPC owns
     * durable draft consumption after acceptance; a separate delete can lose
     * unsent text on disconnect or erase a later restored draft.
     */
    clearLocalForSend(): void {
      const id = threadId;
      debouncedSave.cancel();
      pendingSaveGeneration++;
      content = '';
      unconfirmedContent = null;
      attachments = [];
      terminalChips = [];
      sourceProposedPlan = null;
      hasPendingSave = false;
      if (id) {
        forgetSnapshot(id);
      }
    },

    /**
     * Restore a draft snapshot to a specific thread. Used when a send
     * rejects AFTER the user has switched panes: we don't want to silently
     * dump thread A's failed message into thread B's composer. If the draft
     * store is still on the given thread the snapshot is painted into the
     * local UI state FIRST, then persisted — the paint is what puts the
     * user's text back where they can act on it, and it must not be
     * hostage to the write succeeding (the write failing is precisely
     * when the text has nowhere else to live). Otherwise only the backend
     * row is repopulated so the draft is there next time they return.
     *
     * REJECTS when the write fails. The caller asked for the user's text
     * to be put somewhere it SURVIVES; painted-but-unsaved is not that,
     * so it has to be able to say so. The store is left in the ordinary
     * unsaved-draft state (`hasPendingSave` + the remembered snapshot),
     * which the debounce and switch-flush machinery retries like any
     * other unsaved keystrokes.
     */
    restoreDraftFor,
    restoreUnsentDraftFor,

    /**
     * Build the outgoing text payload for Send. Terminal chip contents are
     * inlined as fenced blocks. ATTACHMENTS of both kinds travel separately,
     * as structured attachment ids: an image is bound to its `[Image #N]`
     * marker here so the provider receives a real image input, and a file
     * contributes no text at all — the backend appends its path line to the
     * provider payload, never to what is persisted or rendered.
     */
    composeOutgoingMessage(): string {
      const messageContent = ensureImagePlaceholders(content, attachments);
      const chipsBlock = terminalChips
        .map((chip) => `\n\n\`\`\`terminal ${chip.label}\n${chip.content}\n\`\`\``)
        .join('');
      return messageContent + chipsBlock;
    },
  };
}

export type ComposerDraftStore = ReturnType<typeof createComposerDraftStore>;
