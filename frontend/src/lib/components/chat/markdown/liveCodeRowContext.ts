// Which streaming row a markdown surface renders, handed to its code hosts
// through component context. The row's live code itself is the store's
// (stores/liveCodeSpans.svelte.ts).

import { getContext, setContext } from 'svelte';

/** The row a markdown surface renders, for its code hosts. */
export interface LiveCodeRowRef {
  threadId: string;
  itemId: string;
}

const CONTEXT_KEY = Symbol('liveCodeRow');

/** Names the streaming row whose code the surface's hosts render. */
export function setLiveCodeRowContext(get: () => LiveCodeRowRef | undefined): void {
  setContext(CONTEXT_KEY, get);
}

export function getLiveCodeRowContext(): (() => LiveCodeRowRef | undefined) | undefined {
  return getContext<(() => LiveCodeRowRef | undefined) | undefined>(CONTEXT_KEY);
}
