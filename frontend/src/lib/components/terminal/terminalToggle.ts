import type { ThreadPane } from '../../stores/thread.svelte';
import { focusPaneComposer } from '../panes/paneComposerFocus';
import { getTerminalFocused } from '../../stores/terminalStore.svelte';

/**
 * VS Code-style terminal toggle shared by the ⌘`/⌘J chord (`terminal.toggle`)
 * and the chat header menu's Terminal row, so both open AND focus the terminal
 * identically instead of the row being visibility-only.
 *
 * Open: latch the focus intent on the pane, then show the drawer.
 * ThreadTerminalDrawer reads-and-clears that intent in its onMount — whenever
 * the lazily-loaded drawer chunk resolves and mounts — and focuses the xterm
 * once TerminalBody binds (a later frame on a cold first open while
 * OpenTerminal resolves). Latching on the pane rather than firing a one-shot
 * window event removes the cold-open race where the event was dispatched
 * before the lazy drawer had mounted and registered its listener.
 *
 * Close: if the terminal currently holds focus, hand it back to the composer
 * so the drawer unmount doesn't strand the caret on <body>.
 *
 * Placeholder panes bind terminals to their synthetic placeholder id. ThreadPane
 * tears those sessions down when the draft context changes and migrates them to
 * the real thread id when content materializes the placeholder.
 */
export function runTerminalToggle(pane: ThreadPane): void {
  const paneId = pane.paneId;
  if (!pane.showTerminal) {
    pane.requestTerminalFocus();
    pane.setShowTerminal(true);
    return;
  }
  // Scope the focus query to THIS pane so the rescue only fires when the pane
  // being toggled is the one holding terminal focus — never yanking focus from
  // a different pane's terminal. (Previously a module-global query that relied
  // on the close path only ever running for the focused pane; now that
  // terminals can live in their own panes, the pane-scoped read is the correct
  // primitive rather than a happens-to-be-safe global.)
  const terminalHadFocus = getTerminalFocused(paneId);
  pane.setShowTerminal(false);
  if (terminalHadFocus) focusPaneComposer(paneId);
}
