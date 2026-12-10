// The SPA's half of the native shell's reload chord. The desktop window binds
// Ctrl/Cmd+R to reloading the app before the page sees the key. While the
// browser pane is the focused pane and the effective keybindings run a
// command for that chord there, the SPA asks the shell to hand the chord
// over instead, and replays it as the keydown the window withheld: it goes
// through the one keybinding dispatcher, as a chord pressed in the native
// page does (browserPageChords.ts replayBrowserAccelerator). The
// chord is asked for while the browser pane reserves it
// (browserPaneReservesChord), attached or not, and one nothing runs there
// does nothing; one handed over after the pane stopped reserving it goes
// back to the shell, which reloads the app. The shell
// advertises itself with its number for this document, and every message
// names it; reports are numbered too, since the shell may apply them out of
// order and keeps only the newest. The Go half is
// internal/uikeys/pagechords.go; the names are generated from it.

import type { CommandContext } from '../stores/commandRegistry.svelte';
import { browserPaneReservesChord } from '../stores/browserCommands.svelte';
import { isMacPlatform } from '../utils/platform';
import { createLifetime } from '../utils/lifetime';
import { postToHostBridge } from './hostBridge';
import {
  SHELL_CHORD_CAPABILITY_GLOBAL as CAPABILITY_GLOBAL,
  SHELL_CHORD_HANDLER_GLOBAL as HANDLER_GLOBAL,
  SHELL_CHORD_READY_EVENT as READY_EVENT,
  SHELL_CHORD_RELOAD_APP_MESSAGE,
  SHELL_CHORD_ROUTE_MESSAGE,
} from '../generated/shellChordConstants';

export function reloadAppMessage(document: number): string {
  return `${SHELL_CHORD_RELOAD_APP_MESSAGE}${document}`;
}

/** The SPA's seq-th report, in the shell's document `document`. */
function routeMessage(document: number, seq: number, route: boolean): string {
  return `${SHELL_CHORD_ROUTE_MESSAGE}${document}:${seq}:${route ? 1 : 0}`;
}

// The number of the last report, across installs in this document.
let reportSeq = 0;

interface ShellWindow {
  [CAPABILITY_GLOBAL]?: unknown;
  [HANDLER_GLOBAL]?: (name: string) => void;
}

function shellWindow(): Window & ShellWindow {
  return window as Window & ShellWindow;
}

/** The shell's reload chord (Wails `CmdOrCtrl+r`) as the keydown it withheld. */
function reloadChord(): KeyboardEvent {
  const mac = isMacPlatform();
  return new KeyboardEvent('keydown', { key: 'r', metaKey: mac, ctrlKey: !mac, bubbles: true, cancelable: true });
}

/** The shell's number for this document, or null when it does not route chords. */
function shellDocument(): number | null {
  const document = shellWindow()[CAPABILITY_GLOBAL];
  return typeof document === 'number' && Number.isSafeInteger(document) && document > 0 ? document : null;
}

/** Posts to the shell when it routes chords; false when it does not. */
function post(message: (document: number) => string): boolean {
  const document = shellDocument();
  if (document === null) return false;
  return postToHostBridge(message(document));
}

/**
 * Tells the shell when to hand over its reload chord and replays the chord
 * it hands over. `context` is the per-keypress command context, the one the
 * replayed keydown is dispatched with. The result removes both.
 */
export function installShellChords(context: () => CommandContext): () => void {
  const w = shellWindow();
  w[HANDLER_GLOBAL] = (name: string) => {
    if (name !== 'reload') return;
    const event = reloadChord();
    (document.activeElement ?? document.body).dispatchEvent(event);
    // Nothing ran it and the pane does not reserve it (focus or bindings
    // changed since the last report): the shell reloads the app, as the
    // chord means there. A pane that reserves it but has not attached runs
    // nothing, and the app stays.
    if (!event.defaultPrevented && !wanted()) post(reloadAppMessage);
  };

  let posted: boolean | null = null;
  const report = (route: boolean, force: boolean) => {
    if (!force && posted === route) return;
    if (post((document) => routeMessage(document, ++reportSeq, route))) posted = route;
  };
  const wanted = () => browserPaneReservesChord(reloadChord(), context());
  const life = createLifetime();
  life.add($effect.root(() => {
    $effect(() => {
      report(wanted(), false);
    });
  }));
  // The shell advertises itself per document, possibly after the effect ran.
  life.listen(window, READY_EVENT, () => report(wanted(), true));

  return () => {
    life.dispose();
    if (w[HANDLER_GLOBAL]) delete w[HANDLER_GLOBAL];
    report(false, false);
  };
}
