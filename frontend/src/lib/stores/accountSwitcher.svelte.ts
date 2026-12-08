// Account-switcher picker open/close state. Mirrors palette / cheatSheet /
// threadPicker — any component can flip it from anywhere.
//
// No target pane: unlike the thread picker, switching a provider account is an
// app-wide action with nothing pane-scoped to resolve against.

import { createStore } from '../utils/store.svelte';

const store = createStore();
const open = store.state(() => false);

export function isAccountSwitcherOpen(): boolean {
  return open.current;
}

export function closeAccountSwitcher(): void {
  open.current = false;
}

export function toggleAccountSwitcher(): void {
  open.current = !open.current;
}
