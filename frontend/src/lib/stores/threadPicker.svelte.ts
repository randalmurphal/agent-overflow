// Thread-picker dialog open/close state. Mirrors palette / cheatSheet /
// messageSearch — any component can flip the picker from anywhere.

import { createStore } from '../utils/store.svelte';

const store = createStore();
const open = store.state(() => false);
const targetPaneId = store.state<string | null>(() => null);

export function isThreadPickerOpen(): boolean {
  return open.current;
}

export function getThreadPickerTargetPaneId(): string | null {
  return targetPaneId.current;
}

export function openThreadPicker(paneId: string | null = null): void {
  targetPaneId.current = paneId;
  open.current = true;
}

export function closeThreadPicker(): void {
  open.current = false;
  targetPaneId.current = null;
}
