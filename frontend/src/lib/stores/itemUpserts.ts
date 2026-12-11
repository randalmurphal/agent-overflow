// Subscribers share the stream's applied upserts without depending on
// the queue or the panes it updates.
import type { Item } from '../types/models';
import { errString } from '../utils/errors';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { createStore } from '../utils/store.svelte';

const store = createStore();
const itemUpsertSubscribers = store.registry(new Set<(item: Item) => void>());

export function onItemUpsert(handler: (item: Item) => void): () => void {
  itemUpsertSubscribers.add(handler);
  return () => {
    itemUpsertSubscribers.delete(handler);
  };
}

export function notifyItemUpserts(items: Item[]): void {
  if (items.length === 0 || itemUpsertSubscribers.size === 0) return;
  const subscribers = [...itemUpsertSubscribers];
  for (const item of items) {
    for (const handler of subscribers) {
      try {
        handler(item);
      } catch (error) {
        reportFrontendDiagnostic('Item upsert subscriber failed', errString(error));
      }
    }
  }
}
