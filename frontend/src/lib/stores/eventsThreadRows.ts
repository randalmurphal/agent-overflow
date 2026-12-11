import { isPassiveConnectionFailure } from '../transport/passiveReadFailure';
// Thread-row projection domain: syncing cached Thread rows (sidebar list +
// per-pane copies) against wire updates — read markers, latest-turn
// completion timestamps, activity bumps, durable proposed-plan /
// incomplete-turn status, and the thread:updated / mode-change channels.
// This is the shared leaf other events* modules import from; it never
// imports another events* module. Fan-in target of events.ts's
// setupEventListeners.
import type { TurnCompletedEvent } from '../types/events';
import type {
  ThreadErrorNoticeEvent,
  ThreadModeChangedEvent as ModeChangedPayload,
  ThreadRuntimeModeChangedEvent as RuntimeModeChangedPayload,
  ThreadUpdateEvent,
} from '../generated/eventContracts';
import type { Thread } from '../types/models';

export type {
  ModeChangedPayload,
  RuntimeModeChangedPayload,
  ThreadErrorNoticeEvent,
  ThreadUpdateEvent,
};
import { closePanesShowingThread, findPaneShowingThread, followDeletedThread, ingestPanes, moveAssistantPanes, syncThread } from './panes.svelte';
import { touchProjectActivity } from './projects.svelte';
import { loadSidebarCatalogs } from './sidebarCatalogs';
import { refreshAgentWakes } from './threadWakes.svelte';
import { refreshThreadWorkerSummaries } from './threadWorkerSummaries.svelte';
import { followAssistantHandOffInStash, followAssistantHandOffsInStash } from './companionStash';
import { addErrorToast, addToast } from './toast.svelte';
import { getThreadById, getThreadLiveActivityAt, getThreads, listThread, removeDeletedThread, removeThread, replaceAllThreads, replaceThread, touchThreadActivity, unlistThread } from './threads.svelte';
import { projectReaderMessageSent, projectThreadError } from './threadStatuses.svelte';
import type { ThreadPaneIngest } from './threadPaneRoles';
import { pendingLocalReadMarker } from './threadReadWrites';
import { forgetThreadRowFrames, noteThreadPatchFrame, noteThreadRowFrame } from './threadRowFrames';
import { deferEmptyDraftDeletion } from './emptyDraftCleanup';
import { GetThread } from './bindings';
import { withBackendTarget } from '../transport/backends';
import type { BackendKey } from '../transport/backendKey';
import { forgetThread, threadBackend } from '../transport/entityIndex';
import { threadHasScope } from '../transport/entityScopes';
import { TransportError } from '../transport/wsClient';
import { createStore } from '../utils/store.svelte';

// Narrowed to the ingest surface, as `ingestPanes` is.
function ingestPaneShowingThread(threadId: string): ThreadPaneIngest | null {
  return findPaneShowingThread(threadId);
}

function isThreadMode(value: string): value is NonNullable<Thread['mode']> {
  return (
    value === 'chat'
    || value === 'plan'
    || value === 'terminal'
    || value === 'scratch'
    || value === 'workflow'
    || value === 'workflow-studio'
    || value === 'workflow-triage'
  );
}

function isRuntimeMode(value: string): value is NonNullable<Thread['runtimeMode']> {
  return (
    value === 'read-only'
    || value === 'approval-required'
    || value === 'auto-accept-edits'
    || value === 'auto'
    || value === 'full-access'
  );
}

/**
 * Merge a backend/wire thread row with newer local state. Read markers,
 * latest-turn completion, and activity timestamps only move forward
 * locally (ChatView's read-mark effect patches lastReadAt ahead of the
 * debounced MarkThreadRead persist), so a row snapshotted before that
 * persist landed must not drag them backward. Explicit unread (0) still
 * wins — see mergeReadMarkersPreservingUnread.
 */
function mergeThreadRowWithLocal(
  updated: Thread,
  // Batch callers (resyncThreadRows) pass a prebuilt id → Thread index
  // so an n-row resync is O(n) instead of n linear getThreadById scans.
  cachedThread: Thread | undefined = getThreadById(updated.id),
): Thread {
  // The wire value is kept apart from the local ones: `lastReadAt` is the
  // one field where the two are not interchangeable, because explicit
  // unread is the SMALLEST value it takes. See mergeReadMarker.
  const localReadMarkers: number[] = [];
  const latestCompletions = [updated.latestTurnCompletedAt];
  // getThreadLiveActivityAt folds in the live streaming box, so a row
  // snapshotted before recent stream beats catches the durable
  // updatedAt up to the newest live bump here.
  const activityMarkers = [updated.updatedAt, getThreadLiveActivityAt(updated)];
  if (cachedThread?.lastReadAt !== undefined) {
    localReadMarkers.push(cachedThread.lastReadAt);
  }
  if (cachedThread?.latestTurnCompletedAt !== undefined) {
    latestCompletions.push(cachedThread.latestTurnCompletedAt);
  }
  if (cachedThread && Number.isFinite(cachedThread.updatedAt)) {
    activityMarkers.push(cachedThread.updatedAt);
  }

  for (const pane of ingestPanes()) {
    if (pane.threadId !== updated.id || !pane.thread) continue;
    if (pane.thread.lastReadAt !== undefined) {
      localReadMarkers.push(pane.thread.lastReadAt);
    }
    if (pane.thread.latestTurnCompletedAt !== undefined) {
      latestCompletions.push(pane.thread.latestTurnCompletedAt);
    }
    if (Number.isFinite(pane.thread.updatedAt)) {
      activityMarkers.push(pane.thread.updatedAt);
    }
  }

  const lastReadAt = mergeReadMarker(updated.id, updated.lastReadAt, localReadMarkers);
  const latestTurnCompletedAt = mergeLatestTurnCompletedAt(latestCompletions);
  const updatedAt = mergeLatestActivityAt(activityMarkers);
  return { ...updated, updatedAt, lastReadAt, latestTurnCompletedAt };
}

export function syncThreadRow(updated: Thread): Thread {
  const merged = mergeThreadRowWithLocal(updated);
  syncThread(merged);
  return merged;
}

export function syncThreadActivity(threadId: string, updatedAt: number): void {
  if (!threadId || !Number.isFinite(updatedAt)) return;
  // Live bumps land in per-entity boxes (threads/projects stores), not
  // in the row arrays or pane.thread — this runs on every streaming
  // flush, and replacing those objects here re-rendered the sidebar and
  // every pane.thread reader per beat. Row objects catch up via
  // mergeThreadRowWithLocal on the next full row sync.
  const thread = touchThreadActivity(threadId, updatedAt);
  let projectId = thread?.projectId;
  let latestUpdatedAt = Math.max(thread ? getThreadLiveActivityAt(thread) : 0, updatedAt);

  if (projectId === undefined) {
    for (const pane of ingestPanes()) {
      if (pane.threadId !== threadId || !pane.thread) continue;
      projectId = pane.thread.projectId;
      latestUpdatedAt = Math.max(latestUpdatedAt, pane.thread.updatedAt ?? 0);
      break;
    }
  }

  touchProjectActivity(projectId, latestUpdatedAt);
}

/**
 * Mid-session sidebar resync (transport-gap recovery). The projects, the
 * threads under them and their groups are read as one round
 * (./sidebarCatalogs.ts); a resync then closes the panes of threads deleted
 * while their frame was lost.
 */
async function resyncSidebarRows(only?: BackendKey): Promise<void> {
  let rows: readonly Thread[];
  try {
    rows = await loadSidebarCatalogs(only);
  } catch (err) {
    if (isPassiveConnectionFailure(err)) return;
    console.error('Failed to resync the sidebar after transport gap:', err);
    addErrorToast('Failed to load threads', err);
    return;
  }
  closePanesOfDeletedThreads(rows, only);
}

/**
 * A deletion whose frame this client never received leaves panes open on a
 * row that no longer exists: the frame was lost, or the thread's computer
 * deleted it while this client was away (a restart ends every terminal
 * thread). A thread the rows do not name may still exist, archived or not
 * listed, so its computer is asked, and only its not_found answer closes the
 * panes the way the `deleted` frame would have.
 */
function closePanesOfDeletedThreads(rows: readonly Thread[], only?: BackendKey): void {
  const listed = new Set(rows.map((row) => row.id));
  const asked = new Set<string>();
  for (const pane of ingestPanes()) {
    const id = pane.threadId;
    if (!id || listed.has(id) || asked.has(id)) continue;
    const backend = threadBackend(id);
    if (backend === undefined || !threadHasScope('threads:read', id)) continue;
    if (only !== undefined && backend !== only) continue;
    asked.add(id);
    withBackendTarget(backend, () => GetThread(id)).catch((err: unknown) => {
      if (!(err instanceof TransportError) || err.code !== 'not_found') return;
      applyThreadUpdated({ action: 'deleted', id });
    });
  }
}

/**
 * Commit a thread catalog answer. A snapshot races live local state in two
 * directions:
 *
 *   - its lastReadAt can predate the debounced MarkThreadRead persist for a
 *     read-mark the UI already applied, reverting a row the focused pane
 *     just cleared;
 *   - it can carry a completion (latestTurnCompletedAt) whose turn_completed
 *     event fell into a gap, which no pane ever saw.
 *
 * Rows therefore go through the same local-state merge as pushed
 * thread:updated rows, and panes showing a thread converge on the merged
 * copy. The pane fan-out is load-bearing: ChatView's read-mark effect keys
 * off pane.thread, so without it a gap-lost completion leaves the sidebar
 * "Completed" pill stuck on a thread the user is viewing.
 */
export function reconcileThreadRows(rows: Thread[]): void {
  const cachedById = new Map(getThreads().map((thread) => [thread.id, thread]));
  const merged = rows.map((row) => mergeThreadRowWithLocal(row, cachedById.get(row.id)));
  replaceAllThreads(merged);
  const mergedById = new Map(merged.map((thread) => [thread.id, thread]));
  // A pane or hidden companion that recorded a thread as an assistant's
  // current thread, while the list as stored (one current thread per
  // assistant) names another, missed the handoff frame that would have
  // moved it (lost, or sent while this client was away) and moves as that
  // frame would have. Its own record decides, not the list's row, which the
  // successor's listed frame already marks past. One opened on a past
  // thread recorded it as past and stays.
  const currentByAgent = new Map(getThreads().flatMap((thread) => (thread.agentId ? [[thread.agentId, thread] as const] : [])));
  const successorOf = (shown: Thread): Thread | undefined => {
    const current = shown.agentId ? currentByAgent.get(shown.agentId) : undefined;
    return current && current.id !== shown.id ? current : undefined;
  };
  const handedOff = new Map<string, Thread>();
  for (const pane of ingestPanes()) {
    if (!pane.threadId || !pane.thread) continue;
    const successor = successorOf(pane.thread);
    if (successor) handedOff.set(pane.threadId, successor);
    const row = mergedById.get(pane.threadId);
    if (row) pane.replaceThread(row);
  }
  followAssistantHandOffsInStash(successorOf);
  for (const [oldThreadId, successor] of handedOff) moveAssistantPanes(oldThreadId, successor);
}

const store = createStore();
const sidebarRefreshQueued = store.value(() => false);
const sidebarRefreshAll = store.value(() => false);
const sidebarRefreshBackends = store.collection(new Set<BackendKey>());

export function refreshSidebarProjections(only?: BackendKey): void {
  if (only === undefined) {
    sidebarRefreshAll.current = true;
    sidebarRefreshBackends.clear();
  } else if (!sidebarRefreshAll.current) {
    sidebarRefreshBackends.add(only);
  }
  if (sidebarRefreshQueued.current) return;
  sidebarRefreshQueued.current = true;
  // Replay recovery can invalidate many channels in one frame. They share
  // these projections; fetch once per computer (or once for all) after that
  // burst, while later invalidations still start a fresh read even if this
  // one's RPCs remain outstanding.
  queueMicrotask(() => {
    const targets = sidebarRefreshAll.current ? undefined : [...sidebarRefreshBackends];
    sidebarRefreshQueued.current = false;
    sidebarRefreshAll.current = false;
    sidebarRefreshBackends.clear();
    // The projects, their threads and the groups that gather them, as one
    // round: a computer's three answers commit together, so the tree it
    // shows changes arrangement once.
    if (!targets) {
      void resyncSidebarRows();
      void refreshAgentWakes();
      void refreshThreadWorkerSummaries();
      return;
    }
    for (const backend of targets) {
      void resyncSidebarRows(backend);
      void refreshAgentWakes(backend);
      void refreshThreadWorkerSummaries(backend);
    }
  });
}

/**
 * Reconcile a thread row's read marker: the value the backend just sent
 * against the copies this page load is holding.
 *
 * Three rules, in order, and each one is a different question.
 *
 * 1. A read marker THIS page load is currently writing wins outright,
 *    value and all (`threadReadWrites.ts`). It is the newest thing that
 *    happened to the field and the backend has not answered for it yet,
 *    so no wire row can be later. This is the only rule that can return
 *    an explicit unread, and holding the claim is what earns it.
 * 2. Otherwise a wire 0 wins, because it IS the backend's answer and
 *    every local write has been settled by rule 1. Without this the
 *    field is forward-only and no client but the one that pressed the
 *    button ever sees a thread go unread.
 * 3. Otherwise the newest of everything defined. Local copies can lead
 *    the wire by a debounce interval, and a row snapshotted before the
 *    persist landed must not drag a read thread back to unread.
 *
 * Rule 3 used to be the whole function with "any 0 wins" bolted in front
 * of it, which made a cached 0 permanent: it was folded back into every
 * later merge and absorbed the timestamp another device's read
 * broadcast, for the life of the page.
 */
function mergeReadMarker(
  threadId: string,
  wireReadMarker: number | undefined,
  localReadMarkers: number[],
): number | undefined {
  const pending = pendingLocalReadMarker(threadId);
  if (pending.held) {
    return pending.lastReadAt;
  }
  if (wireReadMarker === 0) {
    return 0;
  }
  if (wireReadMarker === undefined && localReadMarkers.length === 0) {
    return undefined;
  }
  return Math.max(wireReadMarker ?? Number.NEGATIVE_INFINITY, ...localReadMarkers);
}

function mergeLatestTurnCompletedAt(completions: Array<number | undefined>): number | undefined {
  const definedCompletions = completions.filter((value): value is number => value !== undefined);
  if (definedCompletions.length === 0) {
    return undefined;
  }
  return Math.max(...definedCompletions);
}

function mergeLatestActivityAt(activityMarkers: Array<number | undefined>): number {
  const definedActivity = activityMarkers.filter((value): value is number =>
    value !== undefined && Number.isFinite(value));
  if (definedActivity.length === 0) return 0;
  return Math.max(...definedActivity);
}

// Shared patch-everywhere: updates the cached thread-list row (sidebar)
// and every pane currently showing the thread with the same partial
// patch. `applyModeChanged`, `applyRuntimeModeChanged`, and
// `updateThreadUsageCache` all repeat this shape; `getThreadById` is the
// same lookup as `getThreads().find((t) => t.id === threadId)`.
// `patchThreadDurableStatus` is deliberately NOT rewritten onto this
// helper — its no-op dedupe semantics (skip the replace when the patch
// doesn't actually change the thread) are documented as different.
function patchThreadEverywhere(threadId: string, patch: Partial<Thread>): void {
  const existing = getThreadById(threadId);
  if (existing) {
    replaceThread({ ...existing, ...patch });
  }
  for (const pane of ingestPanes()) {
    if (pane.threadId !== threadId || !pane.thread) continue;
    pane.replaceThread({ ...pane.thread, ...patch });
  }
}

export function updateThreadUsageCache(threadId: string, raw: string): void {
  patchThreadEverywhere(threadId, { lastTokenUsage: raw });
}

export function patchThreadDurableStatus(
  threadId: string,
  patch: Pick<Partial<Thread>, 'hasActionableProposedPlan' | 'hasIncompleteTurn' | 'hasFailedTurn'>,
): void {
  // No-op dedupe: skip the replace when none of the patch fields actually
  // change the thread. Callers are the turn-lifecycle handlers, which fire
  // on every round; without the dedupe a restated value STILL replaces
  // `pane.thread` with a new reference, triggering a reactive cascade
  // through any component that reads `pane.thread` directly. The durable
  // plan flag's other writer is the backend, which sends the whole row on
  // `thread:updated` whenever a proposed-plan write moves it.
  const existing = getThreadById(threadId);
  if (existing && !patchMatchesThread(existing, patch)) {
    replaceThread({ ...existing, ...patch });
  }
  for (const pane of ingestPanes()) {
    if (pane.threadId !== threadId || !pane.thread) continue;
    if (patchMatchesThread(pane.thread, patch)) continue;
    pane.replaceThread({ ...pane.thread, ...patch });
  }
}

/**
 * Coalesce the three turn-completion row writes (durable status flags,
 * persisted context-window usage snapshot, and latestTurnCompletedAt) into a
 * single registry + pane replacement per completed turn.
 */
export function applyTurnCompletedThreadUpdate(
  evt: TurnCompletedEvent,
  durablePatch: Pick<Partial<Thread>, 'hasActionableProposedPlan' | 'hasIncompleteTurn' | 'hasFailedTurn'>,
  usageSnapshot: string | undefined,
): void {
  const threadId = evt.threadId;
  const known = getThreadById(threadId);
  const countsAsActivity = evt.countsAsActivity !== false && Number.isFinite(evt.completedAt);
  const needsCompletionBump = countsAsActivity
    && !(known && (known.latestTurnCompletedAt ?? Number.NEGATIVE_INFINITY) >= evt.completedAt);

  if (needsCompletionBump) {
    const cachedThread = known ?? ingestPaneShowingThread(threadId)?.thread;
    if (cachedThread) {
      const latestTurnCompletedAt = Math.max(
        cachedThread.latestTurnCompletedAt ?? Number.NEGATIVE_INFINITY,
        evt.completedAt,
      );
      syncThreadRow({
        ...cachedThread,
        ...durablePatch,
        ...(usageSnapshot !== undefined ? { lastTokenUsage: usageSnapshot } : {}),
        latestTurnCompletedAt,
      });
      return;
    }
  }

  const combinedPatch: Partial<Thread> = usageSnapshot !== undefined
    ? { ...durablePatch, lastTokenUsage: usageSnapshot }
    : durablePatch;
  if (known && (usageSnapshot !== undefined || !patchMatchesThread(known, durablePatch))) {
    replaceThread({ ...known, ...combinedPatch });
  }
  for (const pane of ingestPanes()) {
    if (pane.threadId !== threadId || !pane.thread) continue;
    if (usageSnapshot === undefined && patchMatchesThread(pane.thread, durablePatch)) continue;
    pane.replaceThread({ ...pane.thread, ...combinedPatch });
  }
}

function patchMatchesThread(
  thread: Thread,
  patch: Pick<Partial<Thread>, 'hasActionableProposedPlan' | 'hasIncompleteTurn' | 'hasFailedTurn'>,
): boolean {
  for (const key of ['hasActionableProposedPlan', 'hasIncompleteTurn', 'hasFailedTurn'] as const) {
    if (patch[key] !== undefined && thread[key] !== patch[key]) return false;
  }
  return true;
}

/**
 * Payload for thread:updated. Mirrors triage.ThreadUpdateEvent, which owns
 * the action vocabulary; `action` names what this client must DO with the
 * row, because sidebar membership is not derivable from the row alone.
 *
 * Every persisted thread-row mutation sends one, which is what makes a
 * second attached client converge without a refresh. The issuing client
 * also applies its RPC result, which was read before this frame left and
 * can be older than it; threadRowFrames.ts keeps that reply from undoing a
 * frame that arrived after the call started.
 */
export function applyThreadErrorNotice(evt: ThreadErrorNoticeEvent): void {
  if (!evt?.threadId) return;
  projectThreadError(evt.threadId);
  // Failed lights with the error's stored time, so the read that clears
  // it carries a time that covers the error; a notice from a release
  // that sends none lights Failed alone. The time only moves forward,
  // including for a second error while Failed is already lit.
  const failed = (thread: Thread): Thread | null => {
    const errorAt = evt.errorAt === undefined
      ? thread.newestTurnErrorAt
      : Math.max(thread.newestTurnErrorAt ?? evt.errorAt, evt.errorAt);
    if (thread.hasFailedTurn === true && thread.newestTurnErrorAt === errorAt) return null;
    return errorAt === undefined
      ? { ...thread, hasFailedTurn: true }
      : { ...thread, hasFailedTurn: true, newestTurnErrorAt: errorAt };
  };
  const existing = getThreadById(evt.threadId);
  const next = existing && failed(existing);
  if (next) replaceThread(next);
  for (const pane of ingestPanes()) {
    if (pane.threadId !== evt.threadId || !pane.thread) continue;
    const paneNext = failed(pane.thread);
    if (paneNext) pane.replaceThread(paneNext);
  }
}

/**
 * The thread row is gone from SQLite, learned from its broadcast or from a
 * draft save answering not_found. Drop the row, then let panes showing it
 * follow (panes.svelte.ts#followDeletedThread). An empty-draft cleanup this
 * screen started applies its own result first. Repeating it is a no-op.
 */
export function applyThreadDeleted(id: string): void {
  removeDeletedThread(id);
  if (!deferEmptyDraftDeletion(id, () => followDeletedThread(id))) followDeletedThread(id);
  // Last, so the removal reached the owner's catalog.
  forgetThread(id);
}

export function applyThreadUpdated(evt: ThreadUpdateEvent): void {
  if (!evt) return;
  noteThreadFrame(evt);
  switch (evt.action) {
    case 'patch': {
      if (!evt.id) return;
      // `updatedAt` is applied WITHOUT a cached row, unlike the field
      // merges below. It carries the reader's own message landing on a
      // thread, which is a sidebar-ordering and attention-badge fact about
      // threads this client may have no row for yet; both effects self-guard
      // on an unknown id (touchThreadActivity no-ops for a thread the list
      // doesn't hold, and the badge clears are Set deletes). Merging it into
      // the row instead would replace the row object on every message — the
      // reason live activity lives in a keyed box in the first place.
      if (evt.updatedAt != null) {
        syncThreadActivity(evt.id, evt.updatedAt);
        projectReaderMessageSent(evt.id);
        patchThreadDurableStatus(evt.id, { hasFailedTurn: false });
      }
      if (evt.title == null && evt.model == null && evt.sessionRef == null) {
        // Nothing to merge. Falling through would still run syncThreadRow,
        // which folds live activity back into the row's own updatedAt and
        // replaces the object — per-beat churn on the activity-only patch,
        // for a copy with no changed field in it.
        return;
      }
      const cached = getThreadById(evt.id)
        ?? ingestPaneShowingThread(evt.id)?.thread;
      if (!cached) return;
      const merged = { ...cached };
      if (evt.title != null) merged.title = evt.title;
      if (evt.model != null) merged.model = evt.model;
      if (evt.sessionRef != null) merged.sessionRef = evt.sessionRef;
      syncThreadRow(merged);
      return;
    }
    case 'deleted': {
      // A pane on a row that no longer exists cannot load, send, or
      // resume: it closes, unless it holds unsaved text to keep.
      if (!evt.id) return;
      applyThreadDeleted(evt.id);
      return;
    }
    case 'unlisted': {
      // Archived: still in SQLite, no longer in the active sidebar. The
      // row is carried so a pane showing it converges before the pane
      // closes, which is the order the archiving client's own sequence
      // produces.
      const id = evt.thread?.id ?? evt.id;
      if (!id) return;
      if (evt.thread) syncThreadRow(evt.thread);
      // Archiving a past thread is not a handoff and closes its panes.
      const successor = handOffSuccessor(evt);
      if (successor) followAssistantHandOffInStash(id, successor);
      removeThread(id);
      if (successor) moveAssistantPanes(id, successor);
      else closePanesShowingThread(id);
      return;
    }
    case 'emptied': {
      // A never-sent thread lost what listed it (its draft text, its
      // worktree, its ticket link): off the sidebar, but it still exists, so a pane showing
      // it stays and keeps its state.
      const id = evt.thread?.id ?? evt.id;
      if (!id) return;
      if (evt.thread) syncThreadRow(evt.thread);
      unlistThread(id);
      return;
    }
    case 'listed': {
      // Created, forked, unarchived, or made real by its first draft
      // content, item or worktree (store.sidebarListedClause): the row
      // belongs in the active sidebar now. Insert it if
      // this client does not have it — the initiating client's own prepend
      // is the same step, so an echo of its own creation is idempotent.
      if (!evt.thread?.id) return;
      const merged = mergeThreadRowWithLocal(evt.thread);
      listThread(merged);
      syncThread(merged);
      return;
    }
    default: {
      // 'full': the row's current state. Says nothing about membership,
      // so a row this client does not have is not invented here — the
      // authoritative ListThreads resync owns that.
      if (!evt.thread?.id) return;
      syncThreadRow(evt.thread);
      // A handoff whose old thread was unarchived before it was announced:
      // the row stays listed, and what showed it still moves.
      const successor = handOffSuccessor(evt);
      if (successor) {
        followAssistantHandOffInStash(evt.thread.id, successor);
        moveAssistantPanes(evt.thread.id, successor);
      }
    }
  }
}

// A handoff lists the assistant's new thread first and names it on the old
// thread's frame: the panes and hidden companions that showed the old one
// move to it.
function handOffSuccessor(evt: ThreadUpdateEvent): Thread | undefined {
  return evt.handOffTo ? getThreadById(evt.handOffTo) : undefined;
}

function noteThreadFrame(evt: ThreadUpdateEvent): void {
  const id = evt.thread?.id ?? evt.id;
  if (!id) return;
  if (evt.action === 'deleted') forgetThreadRowFrames(id);
  else if (evt.action === 'patch') noteThreadPatchFrame(id, evt);
  else if (evt.thread) noteThreadRowFrame(id);
}

export function applyModeChanged(payload: ModeChangedPayload): void {
  if (!payload || !payload.threadId || !isThreadMode(payload.mode)) return;
  patchThreadEverywhere(payload.threadId, { mode: payload.mode });
  if (payload.needsReconnect) {
    addToast(
      'warning',
      `Mode set to ${payload.mode}. Reconnect the session to apply.`,
    );
  }
}

export function applyRuntimeModeChanged(payload: RuntimeModeChangedPayload): void {
  if (!payload || !payload.threadId || !payload.runtimeMode || !isRuntimeMode(payload.runtimeMode)) return;
  patchThreadEverywhere(payload.threadId, { runtimeMode: payload.runtimeMode });
}
