// The moment a thread stops being a standing agent in the thread list
// (demoted, archived, deleted). A leaf module: the thread store announces
// it and the stores that read the thread store listen, so neither imports
// the other.

import { createStore } from '../utils/store.svelte';

// threadWakes.svelte.ts subscribes through its wiring.
const store = createStore();
const observers = store.registryCell<readonly ((threadId: string) => void)[]>(() => []);

/** Run `observer` with the thread id each time a standing agent ends. */
export function onStandingAgentEnded(observer: (threadId: string) => void): () => void {
  observers.current = [...observers.current, observer];
  return () => {
    observers.current = observers.current.filter((existing) => existing !== observer);
  };
}

export function notifyStandingAgentEnded(threadId: string): void {
  for (const observer of observers.current) observer(threadId);
}
