// Companions belong to their thread, per client.
//
// When a pane leaves a thread (switches away, closes, starts a draft), the
// companions open on it are recorded here under the thread's id and taken
// down. The next time any pane mounts that thread they reopen as they were,
// at their widths and in their order; an agent pane keeps its scope and
// breadcrumb, a side chat its conversation, and an agent thread companion
// the thread it shows. Closing a companion yourself forgets it. Deleting or
// archiving the thread forgets all of them and deletes any side chat still
// hidden with it; an agent thread companion showing an assistant's thread
// that a handoff replaced follows to the assistant's current thread.
//
// Plan, review and agent entries persist in this client's appStorage: the
// kinds the pane layout persists. take-control, side-chat and agent-thread
// entries live for the session, as their panes do, and a side chat's thread
// is swept at boot. Browser is never recorded: its visibility is the backend's, and
// browserCompanion.svelte.ts reopens it when the thread mounts.

import type { Thread } from '../types/models';
import type { AgentPaneScopeSnapshot } from '../types/settings';
import { TransportError } from '../transport/wsClient';
import { normalizePaneWidthPx } from '../utils/paneWidths';
import { createStore } from '../utils/store.svelte';
import { isScratchThreadMode } from '../utils/threadModes';
import { userFacingError } from '../utils/userFacingError';
import { agentScopeForPane, seedAgentStateForPane } from './agentPane.svelte';
import { appStorageDelete, appStorageGet, appStorageSet } from './appStorage';
import { GetThread } from './bindings';
import {
  closeCompanion,
  closeCompanionsForSource,
  companionForSource,
  companionsForSource,
  getCompanionPane,
  hideCompanion,
  openCompanion,
  type CompanionKind,
  type CompanionPaneState,
} from './companionPanes.svelte';
import { isDraftPlaceholderId } from '../utils/draftPlaceholderId';
import { getPaneLayoutItems, type PaneLayoutItem } from './paneLayout.svelte';
import { parsePersistedAgentScope } from '../utils/persistedAgentScope';
import {
  addPaneThreadMountedObserver,
  createPane,
  getAllPanes,
  getPane,
  mountThreadInPane,
} from './panes.svelte';
import { deleteSideChatThread } from './sideChatThread';
import { assistantCurrentThread, onThreadDrop, getThreadById } from './threads.svelte';
import { addErrorToast } from './toast.svelte';

type StashedKind = Exclude<CompanionKind, 'browser'>;
type PersistedStashedKind = 'plan' | 'review' | 'agent';

interface StashedCompanion {
  kind: StashedKind;
  widthPx: number;
  /** agent: the scope and breadcrumb it was showing. */
  agentScope?: AgentPaneScopeSnapshot;
  /** side-chat and agent-thread: the thread it hosts. */
  thread?: Thread;
  /** Place among siblings while a failed hosted reopen waits for a retry. */
  retryIndex?: number;
}

type HostedKind = 'side-chat' | 'agent-thread';

const store = createStore();
const stashByThread = store.collection(new Map<string, StashedCompanion[]>());

export function hasStashedSideChat(threadId: string): boolean {
  return stashByThread.get(threadId)?.some((entry) => entry.kind === 'side-chat') ?? false;
}

function storageKey(threadId: string): string {
  return `companionStash:${threadId}`;
}

function isPersistedStashedKind(kind: unknown): kind is PersistedStashedKind {
  return kind === 'plan' || kind === 'review' || kind === 'agent';
}

/**
 * Hide every companion paired to `sourcePaneId` and remember them for
 * `thread`, the thread the pane is leaving. A draft placeholder is never
 * mounted again under its id, so its companions close instead.
 */
export function stashCompanions(sourcePaneId: string, thread: Thread | null): void {
  const companions = companionsForSource(sourcePaneId);
  if (companions.length === 0) return;
  if (!thread || isDraftPlaceholderId(thread.id)) {
    closeCompanionsForSource(sourcePaneId);
    return;
  }
  const itemsById = new Map(getPaneLayoutItems().map((item) => [item.paneId, item]));
  const stashed: StashedCompanion[] = [];
  for (const companion of companions) {
    const entry = stashEntry(companion, thread.id, itemsById.get(companion.paneId));
    if (!entry) {
      closeCompanion(companion.paneId);
      continue;
    }
    stashed.push(entry);
    hideCompanion(companion.paneId);
  }
  // A failed reopen, or a mount that never settled, can leave entries
  // waiting while a sibling is visible. A newer choice of the same kind wins.
  const waiting = stashByThread.get(thread.id);
  waiting?.forEach((pending, index) => {
    if (companions.some((open) => open.kind === pending.kind)) return;
    stashed.splice(pending.retryIndex ?? index, 0, pending);
  });
  writeStash(thread, stashed);
}

function stashEntry(
  companion: CompanionPaneState,
  threadId: string,
  item: PaneLayoutItem | undefined,
): StashedCompanion | null {
  const widthPx = item?.widthPx ?? 0;
  switch (companion.kind) {
    case 'browser':
      return null;
    case 'agent': {
      // Live scope first; the layout item carries a restored scope until the
      // pane body first mounts. A pane with neither has nothing to reopen.
      const agentScope = agentScopeForPane(companion.sourcePaneId, threadId) ?? item?.agentScope;
      return agentScope ? { kind: 'agent', widthPx, agentScope } : null;
    }
    case 'side-chat':
    case 'agent-thread': {
      // A side chat still being forked has no thread to keep; closing it lets
      // openSideChat delete the fork when it lands. An agent thread companion
      // still mounting its first thread has nothing to reopen either.
      const thread = getPane(companion.paneId)?.thread ?? companion.reopeningThread;
      return thread ? { kind: companion.kind, widthPx, thread } : null;
    }
    default:
      return { kind: companion.kind, widthPx };
  }
}

function writeStash(thread: Thread, entries: StashedCompanion[]): void {
  if (entries.length === 0) {
    dropStash(thread.id);
    return;
  }
  stashByThread.set(thread.id, entries);
  const persisted = thread.mode === 'scratch'
    ? []
    : entries.filter((entry) => isPersistedStashedKind(entry.kind));
  if (persisted.length === 0) {
    deleteStoredStash(thread.id);
    return;
  }
  appStorageSet(storageKey(thread.id), JSON.stringify(persisted.map((entry) => ({
    kind: entry.kind,
    widthPx: entry.widthPx,
    ...(entry.agentScope ? { agentScope: entry.agentScope } : {}),
  }))));
}

function deleteStoredStash(threadId: string): void {
  if (appStorageGet(storageKey(threadId)) !== null) appStorageDelete(storageKey(threadId));
}

function dropStash(threadId: string): void {
  stashByThread.delete(threadId);
  deleteStoredStash(threadId);
}

// The session's entry when there is one, since it also holds the session-only
// kinds; otherwise what an earlier session persisted.
function readStash(threadId: string): StashedCompanion[] | null {
  const live = stashByThread.get(threadId);
  if (live) return live;
  const raw = appStorageGet(storageKey(threadId));
  if (raw === null) return null;
  return parseStoredStash(raw);
}

function parseStoredStash(raw: string): StashedCompanion[] {
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return [];
  }
  if (!Array.isArray(parsed)) return [];
  const entries: StashedCompanion[] = [];
  for (const value of parsed) {
    if (!value || typeof value !== 'object') continue;
    const record = value as Record<string, unknown>;
    if (!isPersistedStashedKind(record.kind)) continue;
    const widthPx = typeof record.widthPx === 'number' ? normalizePaneWidthPx(record.widthPx) : 0;
    if (record.kind === 'agent') {
      const agentScope = parsePersistedAgentScope(record.agentScope);
      if (agentScope) entries.push({ kind: 'agent', widthPx, agentScope });
      continue;
    }
    entries.push({ kind: record.kind, widthPx });
  }
  return entries;
}

/** Reopen what `threadId` had open when a pane last left it. */
function reopenStashedCompanions(paneId: string, threadId: string): void {
  // The mount can settle after the pane has already moved on or gone; the
  // stash then waits for the next mount.
  if (getPane(paneId)?.threadId !== threadId) return;
  const entries = readStash(threadId);
  if (!entries) return;
  dropStash(threadId);
  for (const [index, entry] of entries.entries()) {
    // An explicit open during the source mount already owns this slot.
    if (companionForSource(paneId, entry.kind)) continue;
    const placement = { widthPx: entry.widthPx || undefined, reveal: false };
    switch (entry.kind) {
      case 'agent':
        if (!entry.agentScope) break;
        seedAgentStateForPane(paneId, threadId, entry.agentScope);
        openCompanion(paneId, 'agent', placement);
        break;
      case 'side-chat':
      case 'agent-thread':
        if (entry.thread) void reopenHosted(entry.kind, paneId, threadId, entry.thread, placement.widthPx, index);
        break;
      default:
        openCompanion(paneId, entry.kind, placement);
    }
  }
}

async function reopenHosted(
  kind: HostedKind,
  sourcePaneId: string,
  sourceThreadId: string,
  stashedThread: Thread,
  widthPx: number | undefined,
  retryIndex: number,
): Promise<void> {
  const label = kind === 'side-chat' ? 'side chat' : 'agent thread';
  // The slot opens now so the companion keeps its place among its siblings;
  // it shows as preparing until its thread is confirmed and mounted.
  const companion = openCompanion(sourcePaneId, kind, { widthPx, reveal: false });
  if (!companion) {
    if (kind === 'side-chat') void deleteSideChatThread(stashedThread.id);
    return;
  }
  const pane = createPane(companion.paneId);
  // An agent choice can retarget the same pane before the mount settles.
  let thread = stashedThread;
  const stillOwnsPane = () => getPane(companion.paneId) === pane
    && (pane.threadId === null || pane.threadId === thread.id);
  companion.reopeningThread = stashedThread;
  try {
    try {
      thread = kind === 'side-chat'
        ? (await GetThread(stashedThread.id)) as Thread
        : hostedAgentThread(stashedThread);
    } catch (err) {
      if (!stillOwnsPane()) return;
      // Its computer restarted and swept it: there is nothing left to reopen.
      if (err instanceof TransportError && err.code === 'not_found') {
        hideCompanion(companion.paneId);
        dropStash(stashedThread.id);
        return;
      }
      throw err;
    }
    if (!stillOwnsPane()) return;
    // The Keep reply may have been lost. Only a person's scratch fork can
    // come back in a slot whose close discards the conversation.
    if (kind === 'side-chat' && (!isScratchThreadMode(thread.mode) || thread.askCopy)) {
      hideCompanion(companion.paneId);
      return;
    }
    const mounted = await mountThreadInPane(thread, pane, 'committed', { background: true });
    // The thread was already open elsewhere. Only the empty slot goes.
    if (mounted !== pane && stillOwnsPane()) hideCompanion(companion.paneId);
  } catch (err) {
    if (!stillOwnsPane()) return;
    console.error(`Failed to reopen the ${label}:`, err);
    hideCompanion(companion.paneId);
    const entries = stashByThread.get(sourceThreadId) ?? [];
    entries.push({ kind, widthPx: widthPx ?? 0, thread: stashedThread, retryIndex });
    entries.sort((a, b) => (a.retryIndex ?? 0) - (b.retryIndex ?? 0));
    stashByThread.set(sourceThreadId, entries);
    addErrorToast(
      `The ${label} could not be reopened (${userFacingError(err)}). It will try again when you return to this thread.`,
      err,
    );
  } finally {
    companion.reopeningThread = undefined;
  }
}

// The thread an agent thread companion reopens on: the latest row this
// client holds, and an assistant's current thread when the one it showed was
// superseded while hidden (docs/specs/standing-agents.md, "Next thread").
function hostedAgentThread(stashed: Thread): Thread {
  const latest = getThreadById(stashed.id) ?? stashed;
  const agentId = latest.pastAgentId;
  return (agentId ? assistantCurrentThread(agentId) : null) ?? latest;
}

// A deleted or archived thread takes its companions with it: those open on a
// pane still showing it close for good, and what was hidden for it is
// forgotten, side chats deleted. A deleted side chat or agent thread also
// leaves the stash of the thread it was hidden with.
function onThreadRemoved(threadId: string): void {
  for (const pane of getAllPanes().values()) {
    if (pane.threadId === threadId) closeCompanionsForSource(pane.paneId);
  }
  const entries = stashByThread.get(threadId) ?? [];
  dropStash(threadId);
  for (const entry of entries) {
    if (entry.kind === 'side-chat' && entry.thread) void deleteSideChatThread(entry.thread.id);
  }
  forgetHostedThread(threadId);
}

function forgetHostedThread(threadId: string): void {
  for (const [ownerId, ownerEntries] of stashByThread) {
    const kept = ownerEntries.filter((entry) => entry.thread?.id !== threadId);
    if (kept.length === ownerEntries.length) continue;
    if (kept.length > 0) stashByThread.set(ownerId, kept);
    else stashByThread.delete(ownerId);
  }
}

/** Keep can land after the source left, even during a return to it.
 *  Release that fork only. A replacement in the same slot is independent. */
export function releaseKeptSideChat(threadId: string): void {
  forgetHostedThread(threadId);
  for (const [id, pane] of getAllPanes()) {
    const slot = getCompanionPane(id);
    if (slot?.kind === 'side-chat' && (pane.threadId ?? slot.reopeningThread?.id) === threadId) {
      hideCompanion(id);
    }
  }
}

/**
 * New Thread, Same Assistant replaced `oldThreadId` with `successor`: an
 * agent thread companion hidden showing the old thread will reopen on the
 * successor. Runs before the old row is removed, which would forget it.
 */
export function followAssistantHandOffInStash(oldThreadId: string, successor: Thread): void {
  for (const [ownerId, entries] of stashByThread) {
    if (!entries.some((entry) => entry.kind === 'agent-thread' && entry.thread?.id === oldThreadId)) continue;
    stashByThread.set(ownerId, entries.map((entry) =>
      entry.kind === 'agent-thread' && entry.thread?.id === oldThreadId ? { ...entry, thread: successor } : entry));
  }
}

/**
 * `successorOf` names the thread that replaced one by a handoff whose frame
 * this client missed (reconcileThreadRows): an agent thread companion
 * hidden showing it reopens on the successor.
 */
export function followAssistantHandOffsInStash(successorOf: (thread: Thread) => Thread | undefined): void {
  const moved = (entry: StashedCompanion): Thread | undefined =>
    (entry.kind === 'agent-thread' && entry.thread ? successorOf(entry.thread) : undefined);
  for (const [ownerId, entries] of stashByThread) {
    if (!entries.some((entry) => moved(entry))) continue;
    stashByThread.set(ownerId, entries.map((entry) => {
      const current = moved(entry);
      return current ? { ...entry, thread: current } : entry;
    }));
  }
}

const wiring = store.wiring((life) => {
  life.add(addPaneThreadMountedObserver(reopenStashedCompanions));
  life.add(onThreadDrop('removed', onThreadRemoved));
});

/** Restore companions on mount and release the stash when its thread goes. */
export function wireCompanionStash(): () => void {
  return wiring();
}
