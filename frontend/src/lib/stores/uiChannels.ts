// Requests from a command or store to a component it holds no reference to.
// Each channel calls the listeners mounted when the request is made; a
// component registers in an effect and returns the unsubscribe as its
// cleanup.
//
// This module imports only utils on purpose: `events.ts` imports
// `panes.svelte.ts`, and panes (plus other stores that events depends on
// transitively) send through these channels.
import { createStore } from '../utils/store.svelte';

export type GitDialogKind = 'commit' | 'createPR';
type Unsubscribe = () => void;

const store = createStore();
const pickerToggleListeners = store.collection(new Set<() => void>());
const gitDialogListeners = store.collection(new Set<(paneId: string, dialog: GitDialogKind) => void>());
const paneRevealListeners = store.collection(new Set<(paneId: string) => void>());

function listen<L>(listeners: Set<L>, listener: L): Unsubscribe {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

/** Moves focus between an open picker's search input and its result list. */
export function requestPickerToggleInput(): void {
  for (const listener of pickerToggleListeners) listener();
}

export function onPickerToggleInput(listener: () => void): Unsubscribe {
  return listen(pickerToggleListeners, listener);
}

/** Opens one of the git dialogs GitActionsControl hosts for a pane. */
export function requestGitDialog(paneId: string, dialog: GitDialogKind): void {
  for (const listener of gitDialogListeners) listener(paneId, dialog);
}

export function onGitDialogRequest(listener: (paneId: string, dialog: GitDialogKind) => void): Unsubscribe {
  return listen(gitDialogListeners, listener);
}

/** Scrolls the pane strip to a pane; `panes.svelte#revealPane` sends it. */
export function requestPaneReveal(paneId: string): void {
  for (const listener of paneRevealListeners) listener(paneId);
}

export function onPaneReveal(listener: (paneId: string) => void): Unsubscribe {
  return listen(paneRevealListeners, listener);
}
