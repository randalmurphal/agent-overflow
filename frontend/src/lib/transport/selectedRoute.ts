// Which backend the `selected` route answers, installed by the store that
// owns the person's selection (../stores/selectedBackend.svelte.ts) when it
// loads. The transport sits below the stores, so it reads the answer through
// this slot instead of importing the store.
//
// An uninstalled slot throws: a `selected` call must never fall back to
// HOME, which a frontend without a local computer does not have.

import type { BackendKey } from './backendKey';

let resolver: (() => BackendKey) | null = null;

/** Install the `selected` route's resolver. */
export function setSelectedRouteResolver(resolve: () => BackendKey): void {
  resolver = resolve;
}

/** The backend a `selected` call goes to. */
export function selectedRouteBackend(): BackendKey {
  if (resolver === null) throw new Error('selected route resolver not installed');
  return resolver();
}
