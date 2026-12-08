// Command palette open/close state. Kept as a tiny module so any component
// can trigger the palette without prop drilling.

import { createStore } from '../utils/store.svelte';

const store = createStore();
const open = store.state(() => false);
const targetPaneId = store.state<string | null>(() => null);

export function isPaletteOpen(): boolean {
  return open.current;
}

export function getPaletteTargetPaneId(): string | null {
  return targetPaneId.current;
}

export function openPalette(paneId: string | null = null): void {
  targetPaneId.current = paneId;
  open.current = true;
}

export function closePalette(): void {
  open.current = false;
  targetPaneId.current = null;
}
