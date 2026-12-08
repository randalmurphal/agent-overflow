// Message-search dialog open/close state: the cross-thread title and message
// search (mod+shift+f). Mirrors palette / cheatSheet. Finding inside one pane
// is the pane's find bar (paneFind.svelte.ts), not this dialog.

import { createStore } from '../utils/store.svelte';

const store = createStore();
const open = store.state(() => false);
const targetPaneId = store.state<string | null>(() => null);

export function isMessageSearchOpen(): boolean {
  return open.current;
}

export function getMessageSearchTargetPaneId(): string | null {
  return targetPaneId.current;
}

export function openMessageSearch(paneId: string | null = null): void {
  targetPaneId.current = paneId;
  open.current = true;
}

export function closeMessageSearch(): void {
  open.current = false;
  targetPaneId.current = null;
}
