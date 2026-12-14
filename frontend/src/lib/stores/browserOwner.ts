import { HOME_BACKEND } from '../transport/backendKey';
import { backendById, requireEntityBackend } from '../transport/backends';
import { resolveThreadBackend } from '../transport/entityIndex';
import type { BrowserCompanionEvent } from './bindings';

// Companion RPCs always go to the local host. A foreign thread uses a
// separate, non-persistent viewer there, even after a move with the same id.
export function browserOwnerId(threadId: string): string {
  const key = requireEntityBackend(resolveThreadBackend(threadId));
  if (key === HOME_BACKEND) return threadId;
  const computer = backendById(key)?.backendId;
  if (!computer) throw new Error('Reconnect to the computer that owns this conversation.');
  return `viewer:${computer}:${threadId}`;
}

export function browserEventForWindow(event: BrowserCompanionEvent): BrowserCompanionEvent | null {
  const id = event.threadId;
  const threadId = id.startsWith('viewer:') ? id.slice(id.lastIndexOf(':') + 1) : id;
  try {
    if (browserOwnerId(threadId) !== id) return null;
  } catch {
    // An event from a previous owner cannot steer a moved or contested thread.
    return null;
  }
  return threadId === id ? event : { ...event, threadId };
}
