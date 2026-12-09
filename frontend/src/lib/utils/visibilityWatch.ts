// A store's `visibilitychange` listener, added on the store's first live
// entry rather than at module load. It stays on the store's lifetime, so
// the page keeps it once added and a test reset removes it with the
// entries it served; the next entry adds it again.
import type { Store } from './store.svelte';

/** Returns an idempotent `watch()` that adds `onChange` to `document`
 * once per store lifetime. Call it where the store gains an entry the
 * listener acts on. */
export function lazyVisibilityWatch(store: Store, onChange: () => void): () => void {
  const watching = store.value(() => false);
  return () => {
    if (watching.current || typeof document === 'undefined') return;
    watching.current = true;
    store.lifetime.listen(document, 'visibilitychange', onChange);
  };
}
