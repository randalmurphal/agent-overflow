// Live per-subagent progress counters, from `provider:subagent_progress`.
//
// Live session state, never history: Claude emits a `task_progress` tick
// after every tool round of a running agent; for Codex, triage sends a
// frame per child token-usage update and per tool call the child makes.
// Three surfaces read the latest tick while the agent runs: the agent
// card (tool count, tokens, activity line), the background task
// tray row (tool count, tokens, activity line) and the agent pane's
// composer strip (tokens only). Once the execution settles, the final
// numbers live on its completion meta (`meta.subagentProgress`, persisted
// by triage at the terminal) and all three show those instead
// (`utils/subagentProgress.ts`). The settled launch's last tick stays here
// until the next snapshot omits it or the thread is cleared. The card
// stops reading it at settlement. When the settled launch persisted no
// final numbers, the tray row still shows the tick's tool count and
// tokens, and the composer strip its tokens; no surface shows its
// activity line after settlement.
//
// One reactive box per (thread, launch) via keyedSignalRegistry: every
// agent card on screen reads its own key, and a shared map would wake all
// of them on any agent's tick. Entries die with the session (thread
// teardown drops them). The backend sends a thread's ticks only while this
// client watches it, so a pane that opens hydrates the thread's live
// entries from GetThreadLiveState (hydrateSubagentProgress); nothing is
// persisted on either side until the terminal.

import type { Item } from '../types/models';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import type { SubagentProgress, SubagentProgressEvent } from '../types/events';

const EMPTY: SubagentProgress | undefined = undefined;

const progressByKey = createKeyedSignalRegistry<SubagentProgress | undefined>(EMPTY);
const codexAgents = createKeyedSignalRegistry<Item | undefined>(undefined);
const keysByThread = new Map<string, Set<string>>();

interface ActiveSnapshotRead {
  readonly threadId: string;
  cleared: boolean;
  codexTouched: boolean;
  readonly touchedLaunches: Set<string>;
}

// Outstanding snapshot reads per thread. Invalidation (clears and live ticks)
// stamps only active reads and releases on settlement or cancellation, so the
// store keeps zero tombstones or revision histories at rest and cannot lose
// clear evidence under sibling traffic.
const activeReadsByThread = new Map<string, Set<ActiveSnapshotRead>>();

export interface SubagentSnapshotRead {
  hydrateCodexAgents(items: Item[]): void;
  hydrateProgress(entries: readonly SubagentProgressEvent[]): void;
  release(): void;
}

function progressKey(threadId: string, itemId: string): string {
  return `${threadId}:${itemId}`;
}

export function beginSubagentSnapshotRead(threadId: string): SubagentSnapshotRead {
  const state: ActiveSnapshotRead = {
    threadId,
    cleared: false,
    codexTouched: false,
    touchedLaunches: new Set(),
  };
  let released = false;
  if (threadId) {
    let reads = activeReadsByThread.get(threadId);
    if (!reads) {
      reads = new Set();
      activeReadsByThread.set(threadId, reads);
    }
    reads.add(state);
  }

  const release = (): void => {
    if (released) return;
    released = true;
    if (!threadId) return;
    const reads = activeReadsByThread.get(threadId);
    if (!reads) return;
    reads.delete(state);
    if (reads.size === 0) activeReadsByThread.delete(threadId);
  };

  return {
    hydrateCodexAgents(items: Item[]): void {
      if (released || !threadId || state.cleared || state.codexTouched) return;
      for (const key of keysByThread.get(threadId) ?? []) codexAgents.drop(key);
      let keys = keysByThread.get(threadId);
      if (keys) {
        for (const key of Array.from(keys)) {
          if (!progressByKey.get(key)) keys.delete(key);
        }
        if (keys.size === 0) {
          keysByThread.delete(threadId);
          keys = undefined;
        }
      }
      for (const item of items) {
        if (item.threadId !== threadId) continue;
        const key = progressKey(threadId, item.id);
        codexAgents.set(key, item);
        if (!keys) keysByThread.set(threadId, keys = new Set());
        keys.add(key);
      }
      const active = activeReadsByThread.get(threadId);
      if (active) {
        for (const other of active) other.codexTouched = true;
      }
    },

    /**
     * Install a thread's live ticks from a GetThreadLiveState snapshot read.
     * The snapshot answers for every launch that has not changed since the
     * read: it sets the ones it lists and drops the ones it omits, which have
     * settled. A launch that ticked after the read keeps this client's state,
     * and a snapshot read before the thread was cleared is refused.
     */
    hydrateProgress(entries: readonly SubagentProgressEvent[]): void {
      if (released || !threadId || state.cleared) return;
      const named = new Set<string>();
      let keys = keysByThread.get(threadId);
      for (const entry of entries) {
        if (entry.threadId !== threadId || !entry.itemId || !entry.progress) continue;
        const key = progressKey(threadId, entry.itemId);
        named.add(key);
        if (state.touchedLaunches.has(entry.itemId)) continue;
        progressByKey.set(key, { ...entry.progress, updatedAt: entry.updatedAt ?? 0 });
        if (!keys) keysByThread.set(threadId, keys = new Set());
        keys.add(key);
      }
      for (const key of Array.from(keys ?? [])) {
        const itemId = key.slice(threadId.length + 1);
        if (named.has(key) || state.touchedLaunches.has(itemId) || !progressByKey.get(key)) continue;
        progressByKey.drop(key);
        if (!codexAgents.get(key)) keys!.delete(key);
      }
      if (keys && keys.size === 0) {
        keysByThread.delete(threadId);
      }
    },

    release,
  };
}

export function liveCodexAgent(threadId: string, itemId: string): Item | undefined {
  return codexAgents.get(progressKey(threadId, itemId));
}

/** Tracked read: the latest live tick for a launch, or undefined. */
export function liveSubagentProgress(
  threadId: string | null | undefined,
  itemId: string | null | undefined,
): SubagentProgress | undefined {
  if (!threadId || !itemId) return undefined;
  return progressByKey.get(progressKey(threadId, itemId));
}

/** Apply a `provider:subagent_progress` frame. Triage already merged the
 * tick over the previous one, so the frame is the whole answer. */
export function applySubagentProgress(evt: SubagentProgressEvent | undefined): void {
  if (!evt || !evt.threadId || !evt.itemId || !evt.progress) return;
  const key = progressKey(evt.threadId, evt.itemId);
  let keys = keysByThread.get(evt.threadId);
  if (!keys) {
    keys = new Set();
    keysByThread.set(evt.threadId, keys);
  }
  keys.add(key);
  const codexAgent = evt.codexAgent && evt.codexAgent.threadId === evt.threadId && evt.codexAgent.id === evt.itemId
    ? evt.codexAgent
    : undefined;
  if (codexAgent) {
    codexAgents.set(key, codexAgent);
  }
  progressByKey.set(key, { ...evt.progress, updatedAt: evt.updatedAt ?? 0 });

  const active = activeReadsByThread.get(evt.threadId);
  if (active) {
    for (const read of active) {
      read.touchedLaunches.add(evt.itemId);
      if (codexAgent) read.codexTouched = true;
    }
  }
}

/** Drop a thread's ticks — session teardown, thread delete/archive. */
export function clearSubagentProgressForThread(threadId: string): void {
  if (!threadId) return;
  const keys = keysByThread.get(threadId);
  if (keys) {
    for (const key of keys) { progressByKey.drop(key); codexAgents.drop(key); }
    keysByThread.delete(threadId);
  }
  const active = activeReadsByThread.get(threadId);
  if (active) {
    for (const read of active) read.cleared = true;
  }
}

/** Diagnostic count of active snapshot read handles (tests only). */
export function activeSubagentReadCountForTest(): number {
  let count = 0;
  for (const reads of activeReadsByThread.values()) count += reads.size;
  return count;
}

/** Test-only fixture isolation, matching the sibling stores. */
export function resetForTest(): void {
  progressByKey.reset();
  codexAgents.reset();
  keysByThread.clear();
  activeReadsByThread.clear();
}
