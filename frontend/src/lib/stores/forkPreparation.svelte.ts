import type { Thread } from '../types/models';
import { revealProject } from './sidebarEntryContinuity.svelte';
import { createStore } from '../utils/store.svelte';

const store = createStore();

// Presentation placeholders never enter the thread catalog. Requests for the
// same source share progress until the backend publishes their actual rows.
const pending = store.raw<readonly { source: Thread; count: number }[]>(() => []);

export function pendingForks(projectId: string): readonly Thread[] {
  return pending.current.filter(entry => entry.source.projectId === projectId).map(entry => entry.source);
}

export async function withForkProgress(
  source: Thread,
  create: () => Promise<Thread>,
): Promise<Thread> {
  const existing = pending.current.some(entry => entry.source.id === source.id);
  pending.current = existing
    ? pending.current.map(entry => entry.source.id === source.id ? { ...entry, count: entry.count + 1 } : entry)
    : [...pending.current, { source, count: 1 }];
  if (source.projectId) revealProject(source.projectId);
  try {
    return await create();
  } finally {
    pending.current = pending.current.flatMap(entry => entry.source.id !== source.id
      ? [entry]
      : entry.count > 1 ? [{ ...entry, count: entry.count - 1 }] : []);
  }
}
