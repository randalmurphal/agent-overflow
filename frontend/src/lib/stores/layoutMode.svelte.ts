// Layout mode: `full` (the desktop pane strip) or `compact` (the phone
// shell). Compact is a LAYOUT MODE OF THE ONE APP, not a second app: the
// same components render, and only the shell around them changes
// (docs/specs/remote-access.md § The phone client). It is chosen from
// the viewport, never from the run mode or the device class, so a
// resized browser window and the Android shell reach the same layout by
// the same door, and Playwright's compact project is the same app under
// a phone viewport.
//
// The query needs BOTH terms: a narrow window on a desktop keeps the
// pane strip (a user dragging a window small is not asking for a phone),
// and a coarse pointer on a wide tablet keeps it too (tablets are a
// deliberate non-goal).
//
// The mode is stamped on <html> as `layout-compact` so stylesheets key
// on it through the `compact:` Tailwind variant (app.css), the way the
// theme mode class works. Compact carries one more piece of state, the
// SCREEN: the phone shows the thread list or the open thread, never
// both, and `revealPane` (the one door every "show me this pane" path
// already passes through) flips it to the thread. The screen is stamped
// beside the mode (`data-compact-screen`) because the two screens stay
// MOUNTED and swap visibility in CSS: unmounting the pane strip on every
// trip back to the list would reload the thread each time.

import { createStore } from '../utils/store.svelte';
import { viewportSize } from '../utils/viewportSize';
import { createLifetime } from '../utils/lifetime';

const COMPACT_QUERY = '(max-width: 640px) and (pointer: coarse)';

export type CompactScreen = 'list' | 'thread';

const store = createStore();
const compact = store.state(() => false);
// Below this height, the full header and a ten-line draft leave less
// than half the visible viewport for the conversation.
const SHORT_VIEWPORT_PX = 560;
const shortViewport = store.state(() => false);
const screen = store.state<CompactScreen>(() => 'list');
// The pane the compact strip shows, held reactively so readers need no
// geometry. A measurement, never an intention: only PaneHost writes it,
// from the strip's position each time that position is published or
// settles, and clears it when compact ends or the strip unmounts.
const shownPaneId = store.state<string | null>(() => null);
// The cells return to the wide layout; so does what <html> says of it.
store.onReset(() => {
  if (typeof document === 'undefined') return;
  document.documentElement.classList.remove('layout-compact');
  delete document.documentElement.dataset.compactScreen;
});

export function isCompactLayout(): boolean {
  return compact.current;
}

export function isShortCompactLayout(): boolean {
  return compact.current && shortViewport.current;
}

export function getCompactScreen(): CompactScreen {
  return screen.current;
}

export function showCompactList(): void {
  screen.current = 'list';
  stamp();
}

export function showCompactThread(): void {
  screen.current = 'thread';
  stamp();
}

/** PaneHost only: the compact strip's centre is over `paneId` (null: no
 * strip, or no pane under it). */
export function noteCompactPaneShown(paneId: string | null): void {
  shownPaneId.current = paneId;
}

/** The pane the compact strip shows (reactive; null off compact). */
export function compactShownPaneId(): string | null {
  return shownPaneId.current;
}

/**
 * The pane the compact thread screen is showing. Compact lays every pane
 * out at the strip's full width and glides between them, so "which pane"
 * is the one under the strip's centre, read from geometry rather than
 * focus: opening a companion deliberately leaves focus on the thread it
 * was opened from. Null off the thread screen or before the strip renders.
 */
export function onScreenCompactPaneId(): string | null {
  if (typeof document === 'undefined') return null;
  const strip = document.querySelector('.compact-screen-thread');
  if (!strip) return null;
  const stripRect = strip.getBoundingClientRect();
  const centre = stripRect.left + stripRect.width / 2;
  for (const section of strip.querySelectorAll<HTMLElement>('[data-pane-id]')) {
    const rect = section.getBoundingClientRect();
    if (rect.left > centre || rect.right <= centre) continue;
    return section.dataset.paneId ?? null;
  }
  return null;
}

function stamp(): void {
  if (typeof document === 'undefined') return;
  const root = document.documentElement;
  root.classList.toggle('layout-compact', compact.current);
  if (compact.current) root.dataset.compactScreen = screen.current;
  else delete root.dataset.compactScreen;
}

/**
 * Subscribe the mode to the viewport. Called once from App.svelte;
 * returns the disposer.
 */
export function installLayoutMode(): () => void {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return () => {};
  const mql = window.matchMedia(COMPACT_QUERY);
  // A phone keyboard can resize the layout viewport or only the visible one.
  const measureHeight = () => {
    shortViewport.current = compact.current && viewportSize().height <= SHORT_VIEWPORT_PX;
  };
  const apply = (): void => {
    compact.current = mql.matches;
    measureHeight();
    stamp();
  };
  apply();
  const life = createLifetime();
  life.add(() => {
    compact.current = false;
    stamp();
  });
  life.listen(mql, 'change', apply);
  life.listen(window.visualViewport ?? window, 'resize', measureHeight, { passive: true });
  return life.dispose;
}

/** Tests set the mode directly; the media query is not theirs to drive. */
export function setCompactLayoutForTest(next: boolean): void {
  compact.current = next;
  screen.current = 'list';
  shownPaneId.current = null;
  stamp();
}
