// `thread:agent_rows_changed`: one spawn, send or ask a thread made of
// another thread changed, or the thread it went to did (turn, prompt, title,
// latest activity). The frame names the request's caller and its token, or
// the caller alone when it is about every request of it, and is sent again
// with the same token naming each thread up to three spawns above the
// caller, whose listing nests the request. It carries no row: a reader
// reads what it shows again. A lost frame on one computer may
// have been about any of its threads, so a gap asks every reader on that
// computer to read again. setupEventListeners and the gap router route the
// channel here.

import { createStore } from '../utils/store.svelte';

/** One frame, as the backend's `ThreadAgentRowChange` sends it. */
export interface ThreadAgentRowChange {
  /** The thread that made the request, or a thread above it. */
  threadId: string;
  /** The request's token; absent for a frame about every request. */
  id?: string;
  /** True when only the thread's background tray count changed (no Agents row change). */
  summaryOnly?: boolean;
}

/**
 * `change` null: a frame for any thread of `backend` may have been lost, and
 * the reader reads every thread of that computer again.
 */
type ThreadAgentRowsHandler = (change: ThreadAgentRowChange | null, backend: string) => void;

// threadWorkerSummaries.svelte.ts subscribes through its wiring, a surface while it is shown.
const store = createStore();
const subscribers = store.collection(new Set<ThreadAgentRowsHandler>());

export function onThreadAgentRowsChanged(handler: ThreadAgentRowsHandler): () => void {
  subscribers.add(handler);
  return () => {
    subscribers.delete(handler);
  };
}

export function applyThreadAgentRowsChanged(evt: Partial<ThreadAgentRowChange> | undefined, backend: string): void {
  if (!evt || typeof evt.threadId !== 'string' || !evt.threadId) return;
  const change: ThreadAgentRowChange = { threadId: evt.threadId };
  if (typeof evt.id === 'string' && evt.id) change.id = evt.id;
  if (evt.summaryOnly === true) change.summaryOnly = true;
  for (const handler of subscribers) handler(change, backend);
}

export function applyThreadAgentRowsGap(backend: string): void {
  for (const handler of subscribers) handler(null, backend);
}
