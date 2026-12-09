// Replay delivery enqueues mutations; its wire completion does not mean those
// mutations have reached the panes. A fence waits only for work already queued,
// so continued live streaming cannot hold reconnect presentation indefinitely.
import { createStore } from '../utils/store.svelte';

const store = createStore();
const queued = store.value(() => 0);
const settled = store.value(() => 0);
const waiters = store.collection(new Set<{ through: number; resolve: () => void }>());
// A discarded queue releases its fences rather than leaving them pending.
store.onReset(() => { for (const waiter of waiters) waiter.resolve(); });

export function itemEventQueued(): void { queued.current += 1; }

export function itemEventsSettled(count: number): void {
  settled.current += count;
  for (const waiter of waiters) {
    if (waiter.through > settled.current) continue;
    waiters.delete(waiter);
    waiter.resolve();
  }
}

export function pendingItemEventsSettled(): Promise<void> | undefined {
  if (settled.current === queued.current) return undefined;
  return new Promise((resolve) => { waiters.add({ through: queued.current, resolve }); });
}

export function resetItemEventSettlement(): void {
  store.reset();
}
