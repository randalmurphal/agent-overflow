import { attachedBackendCount, attachedBackends, type BackendKey } from '../transport/backends';
import { threadBackend } from '../transport/entityIndex';

/**
 * The backend a thread's find reads, or null when its owner is unknown.
 * Reactive on ownership.
 */
export function threadFindBackend(threadId: string): BackendKey | null {
  const backends = attachedBackends();
  const owner = threadBackend(threadId) ?? (attachedBackendCount() === 1 ? backends[0]?.id : undefined);
  return owner ?? null;
}
