import { createEntityStore, nothingToRelease } from './entityStore.svelte';
import type { BackendKey } from '../transport/backendKey';
import type { PagedItems, TimelineScopeContext } from '../../../bindings/agent-overflow/internal/store/models';
import type { Item } from '../types/models';
import type { TimelineMutation } from './timelineSurfaces';
import { holdBackendRecovery } from './transportRecovery';
import { createStore } from '../utils/store.svelte';

export type WindowObservation = TimelineMutation
  | { kind: 'snapshot'; page?: PagedItems | null; scope?: TimelineScopeContext | null; gone: boolean; contextVersion: number; touched: ReadonlySet<string>; unheldItems: ReadonlyMap<string, Item> };
interface WindowResource {
  backend(): BackendKey | undefined;
  read(signal: AbortSignal): Promise<WindowObservation | null>;
  apply(value: WindowObservation): void;
  endRead(signal: AbortSignal, completed: boolean): void;
}
interface AttachedWindow {
  owner: WindowResource;
  pending?: Promise<void>;
}
const store = createStore();
const owners = store.collection(new Map<string, WindowResource>());
const resources = createEntityStore<WindowObservation, AttachedWindow>({
  name: 'timeline window',
  backendForKey: key => owners.get(key)?.backend(),
  onApply: (key, value) => owners.get(key)?.apply(value),
  source: async ({ getCtx, apply, signal }) => {
    const entry = getCtx();
    const { owner } = entry;
    // An old connection can still answer after the replacement has
    // settled. Stop waiting for it on both refresh and backend recovery.
    let cancel!: () => void;
    const cancelled = new Promise<void>(resolve => { cancel = resolve; });
    signal.addEventListener('abort', cancel, { once: true });
    let completed = true;
    // Race completion only. A race carrying the page can keep it alive
    // through the cancellation promise after the window prunes its rows.
    const read = owner.read(signal).then(value => {
      completed = value !== null;
      if (value) apply(value, { keepValue: true });
    });
    const work = Promise.race([read, cancelled]).finally(() => owner.endRead(signal, completed && !signal.aborted));
    entry.pending = work;
    const backend = owner.backend();
    if (backend !== undefined) holdBackendRecovery(backend, work);
    try { await work; }
    finally {
      signal.removeEventListener('abort', cancel);
      if (entry.pending === work) entry.pending = undefined;
    }
    return nothingToRelease;
  },
});
store.onReset(() => resources.resetForTest());

export function attachTimelineWindow(key: string, owner: WindowResource) {
  if (owners.has(key)) throw new Error(`Timeline surface already attached: ${key}`);
  owners.set(key, owner);
  const entry: AttachedWindow = { owner };
  const attachment = resources.attach(key, entry);
  let released = false;
  let requested = false;
  let refreshing: Promise<void> | null = null;
  return {
    get error() { return attachment.error; },
    // Live activity says nothing about the health of the last read.
    apply(value: TimelineMutation) { resources.apply(key, value, { preserveError: true, keepValue: true }); },
    refresh(): Promise<void> {
      if (released) return Promise.resolve();
      requested = true;
      if (refreshing) return refreshing;
      const run = async () => {
        // Let an already active snapshot land before revalidating changes
        // observed during it. Repeated live updates must not starve reads.
        while (!released && (entry.pending || requested)) {
          if (entry.pending) await entry.pending;
          else {
            requested = false;
            resources.invalidate(key);
          }
        }
      };
      refreshing = run().finally(() => { refreshing = null; });
      return refreshing;
    },
    release() {
      if (released) return;
      released = true;
      attachment.release(); owners.delete(key);
    },
  };
}
