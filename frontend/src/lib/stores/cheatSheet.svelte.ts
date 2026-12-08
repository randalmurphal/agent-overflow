// Keyboard-shortcut cheat-sheet open/close state. Mirrors the palette
// store — any component can flip the sheet from anywhere.

import { createStore } from '../utils/store.svelte';

const store = createStore();
const open = store.state(() => false);

export function isCheatSheetOpen(): boolean {
  return open.current;
}

export function openCheatSheet(): void {
  open.current = true;
}

export function closeCheatSheet(): void {
  open.current = false;
}
