// Tells every attached backend whether THIS screen is being looked at, and
// which threads it is showing (transport/frames.ts ClientPresenceFrame).
//
// TWO DECISIONS, AND NOTHING ELSE. The first is whether to RAISE an OS
// notification that was about to be raised, "no toast about a turn you
// watched finish". The BACKEND asks it of the machine's own screen
// (internal/app/app_notifications.go screenIsAlreadyLooking), which is what
// the frame reports; a remote browser asks the same question of ITSELF,
// because the host cannot answer for a screen in another room
// (./browserNotificationPresenter.svelte.ts, through currentScreenPresence
// below). The second is whether the focused pane's thread is READ
// (isFocusedPaneAttended, which components/chat/ChatView.svelte gates on):
// news is seen only while somebody is looking. Neither changes what this
// client is sent, what any surface renders, or what work the backend does.
// Off-view work shedding is a rejected design in this codebase; the
// alternative to a toast is no toast, not a stale pane. Nothing else in the
// app may read this module, and nothing here may be wired into rendering,
// subscription, or fetching.
//
// THE OPPOSITE RULE TO ./watchedThreads.ts, deliberately, and they must not
// be confused. That one is EXISTENCE and never visibility, because a pane
// that stopped receiving renders wrongly the moment it is looked at. This one
// IS visibility, because the question it answers is literally "is somebody
// looking". Neither may borrow the other's inputs.
//
// THE APPROXIMATION, stated rather than hidden: a desktop pane scrolled off
// the horizontal strip still counts as on screen. Resolving that needs an
// IntersectionObserver per pane, which is per-frame work on every scroll for
// a notification the person will see the moment they scroll back — a bad
// trade in both directions. Compact is exact, because the strip is one pane
// wide there: it answers for the pane the strip shows, which focus can run
// ahead of (a selected pane is focused before the strip reaches it).
//
// A leaf, like ./watchedThreads.ts: it reads the pane and layout accessors
// and hands the answer to transport/backends.ts, which owns "every attached
// backend, and every one attached afterwards". Its one rune is the attended
// cell below, which the read mark tracks.
import { setPresenceEverywhere } from '../transport/backends';
import { isNativeShell } from '../native/platform';
import { isCompactLayout } from './layoutMode.svelte';
import {
  browserNotificationPermission,
  pagePresentsNotificationsLocally,
} from './browserNotificationPresenter.svelte';
import { getFocusedThreadPaneId, getThreadPaneOf, openThreadIds, paneCommandTarget } from './panes.svelte';
import { createLifetime } from '../utils/lifetime';
import { createStore } from '../utils/store.svelte';
import { browserLock } from './browserLock.svelte';

const store = createStore();

// The page is visible and its window is in front. A hidden document is
// another tab or a minimized window; `hasFocus` answers false for a visible
// window behind another app.
function documentAttended(): boolean {
  return typeof document !== 'undefined' && !document.hidden && document.hasFocus();
}
// The last sample, written on every focus, blur and visibility edge. Readers
// answer from a fresh sample; this cell is what wakes them on an edge.
const attended = store.raw(documentAttended);
// Whether the native shell's biometric lock cover is currently up. Updated
// synchronously by main.ts's lock surface owner before App mounts so threads
// cannot mark read or report presence while covered.
const nativeLocked = store.raw(() => false);
function resampleAttended(): void {
  attended.current = documentAttended();
}

/** Update whether the native biometric lock cover is covering the screen. */
export function setNativeAppLocked(locked: boolean): void {
  if (nativeLocked.current === locked) return;
  nativeLocked.current = locked;
  refreshScreenPresence();
}

const IN_PAGE_ACTIVE_MS = 2 * 60_000;
const inPageActive = store.raw(() => false);
let inPageIdleTimer: ReturnType<typeof setTimeout> | null = null;

export interface ScreenPresence {
  focused: boolean;
  active: boolean;
  threads: string[];
}

// The thread pane the compact strip shows: none on the list screen, and a
// panel companion (review, plan, browser) resolved to its source thread
// pane, as focus on one resolves.
function compactShownThreadPane() {
  return getThreadPaneOf(paneCommandTarget());
}

function threadsOnScreen(): string[] {
  if (isCompactLayout()) {
    // The phone shows the list or one pane, never both, so this branch is
    // exact where the desktop's is an approximation.
    const threadId = compactShownThreadPane()?.threadId;
    return threadId ? [threadId] : [];
  }
  return [...openThreadIds()];
}

// The pane read comes FIRST and unconditionally, and that ordering is
// load-bearing rather than stylistic: App.svelte drives this from a `$effect`,
// which re-runs only on the reactive state a run actually read. Short-circuiting
// on `document.hidden` before reading the panes would leave a run that
// collected no dependencies, and the effect would then never fire again for a
// pane opened after the tab came back.
function composePresence(): ScreenPresence {
  if (typeof document === 'undefined') return { focused: false, active: false, threads: [] };
  const threads = threadsOnScreen();
  // Read reactive lock & activity cells before the `document.hidden`
  // short-circuit so an effect running while hidden still subscribes to edges.
  const locked = browserLock.locked || nativeLocked.current;
  const activeInput = inPageActive.current;
  // A hidden document or active lock cover is a screen showing nothing at
  // all — another tab, a minimised window, or a locked screen. All halves go
  // with it so a locked or backgrounded screen never suppresses alerts or
  // holds phone pushes.
  if (document.hidden || locked) {
    return { focused: false, active: false, threads: [] };
  }
  // Focus is the app being in front, which is what "quiet while I am already
  // looking" means. A visible window sitting behind another app keeps its
  // panes but is not focused, which is exactly the case the second rule is for.
  // A remote browser that cannot display web notifications (permission not
  // granted) must not claim active desktop presence to hold phone pushes.
  const canPresent = !pagePresentsNotificationsLocally() || browserNotificationPermission() === 'granted';
  return {
    focused: documentAttended(),
    active: !isNativeShell() && activeInput && canPresent,
    threads,
  };
}

/**
 * Whether the person can see this screen's focused pane right now: the page
 * is visible, its window is in front, neither the browser lock nor the native
 * biometric lock cover is up, and under the compact layout the strip shows
 * the focused pane or a panel companion of it, not the list or another pane.
 * The read mark (components/chat/ChatView.svelte) gates on it, so a thread's
 * completion, flag, failure or interruption stays unread while nobody is
 * looking (or behind the lock cover), and is read once they unlock and look.
 */
export function isFocusedPaneAttended(): boolean {
  const now = documentAttended();
  if (attended.current !== now) queueMicrotask(resampleAttended);
  if (!now || browserLock.locked || nativeLocked.current) return false;
  if (!isCompactLayout()) return true;
  const shown = compactShownThreadPane();
  return shown !== null && shown.paneId === getFocusedThreadPaneId();
}

/**
 * This screen's presence right now, for a consumer that decides LOCALLY
 * rather than having the backend decide for it.
 *
 * The browser notification presenter is that consumer
 * (./browserNotificationPresenter.svelte.ts): a remote page runs the same
 * attended-screen gate the host runs, so it needs the same two facts. It
 * reads them HERE rather than composing its own from the pane and layout
 * stores, because two derivations of "is somebody looking" would eventually
 * disagree, and the disagreement would be a notification the desk and the
 * couch answer differently from identical settings.
 *
 * The rule the module header states is unchanged by this second reader: the
 * answer decides whether a banner is RAISED and nothing else. It must never
 * reach subscriptions, delivery, fetching or rendering.
 */
export function currentScreenPresence(): ScreenPresence {
  return composePresence();
}

/**
 * Recompute this screen's presence and state it.
 *
 * The transport dedups, so calling this after any composition change costs a
 * small array build and nothing on the wire. App.svelte drives it from the
 * pane and layout state it already tracks; this module drives it from the
 * document's own focus and visibility events.
 */
export function refreshScreenPresence(): void {
  const { focused, active, threads } = composePresence();
  setPresenceEverywhere(focused, threads, active);
}

function clearInPageIdleTimer(): void {
  if (inPageIdleTimer !== null) {
    clearTimeout(inPageIdleTimer);
    inPageIdleTimer = null;
  }
}

export function installScreenPresence(): () => void {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return () => {};
  }
  const life = createLifetime();
  const onChange = (): void => {
    resampleAttended();
    refreshScreenPresence();
  };
  const onInput = (): void => {
    if (isNativeShell()) return;
    const wasActive = inPageActive.current;
    inPageActive.current = true;
    clearInPageIdleTimer();
    inPageIdleTimer = setTimeout(() => {
      inPageIdleTimer = null;
      if (inPageActive.current) {
        inPageActive.current = false;
        refreshScreenPresence();
      }
    }, IN_PAGE_ACTIVE_MS);
    if (!wasActive) {
      refreshScreenPresence();
    }
  };
  life.listen(window, 'focus', onChange);
  life.listen(window, 'blur', onChange);
  life.listen(document, 'visibilitychange', onChange);
  if (!isNativeShell()) {
    life.listen(window, 'pointerdown', onInput, { passive: true });
    life.listen(window, 'keydown', onInput, { passive: true });
    life.listen(window, 'wheel', onInput, { passive: true });
  }
  onChange();
  return () => {
    clearInPageIdleTimer();
    const wasActive = inPageActive.current;
    inPageActive.current = false;
    life.dispose();
    if (wasActive) {
      refreshScreenPresence();
    }
  };
}
