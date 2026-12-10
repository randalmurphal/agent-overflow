// Tracks the user's platform modifier-key state with a visibility delay so
// the sidebar can fade in keyboard-jump hint pills only after a deliberate
// hold (a quick modifier tap shouldn't flash hint
// pills on every project row).
//
// Single window listener pair, attached lazily on first subscription
// and cleaned up when the last subscriber disconnects. We deliberately
// don't track other modifiers (shift / alt) — the sidebar only needs the
// platform modifier signal for the thread-jump commands.

import { isMacPlatform } from '../utils/platform';
import type { Lifetime } from '../utils/lifetime';
import { createStore } from '../utils/store.svelte';
import { getSidebarJumpThreadIds } from './sidebarThreadOrder';
import { getSettings } from './settings.svelte';

const HINT_SHOW_DELAY_MS = 100;
const ROW_OBSERVE_OPTIONS: MutationObserverInit = {
  subtree: true,
  childList: true,
  attributes: true,
  // data-focused moves the active thread, and with it a group-aware jump's group.
  attributeFilter: ['data-sidebar-thread-id', 'data-sidebar-jump-target', 'data-focused'],
};

const store = createStore();
const jumpHintsVisible = store.state(() => false);
const jumpLabelsByThreadId = store.raw<ReadonlyMap<string, string>>(() => new Map());
const subscribers = store.value(() => 0);
// The window listeners, while anyone subscribes.
const listeners = store.value<Lifetime | null>(() => null);
// From the modifier's press until the hold ends: owns the show delay and,
// once hints show, the row observers.
const hold = store.value<Lifetime | null>(() => null);
// Each mounted sidebar root, with the observer watching it during a hold.
const rows = store.collection(new Map<HTMLElement, MutationObserver | null>());
const platformIsMacForTest = store.value<boolean | null>(() => null);

function isJumpModifier(event: KeyboardEvent): boolean {
  const isMac = platformIsMacForTest.current ?? isMacPlatform();
  return isMac ? event.key === 'Meta' : event.key === 'Control';
}

function rebuildJumpLabels(): void {
  const next = new Map<string, string>();
  const groupAware = getSettings().groupAwareThreadJump;
  for (const [index, id] of getSidebarJumpThreadIds(undefined, groupAware).entries()) {
    next.set(id, String(index + 1));
  }
  const current = jumpLabelsByThreadId.current;
  if (next.size === current.size && [...next].every(([id, label]) => current.get(id) === label)) return;
  jumpLabelsByThreadId.current = next;
}

function containsThreadRow(node: Node): boolean {
  if (node.nodeType !== Node.ELEMENT_NODE) return false;
  const element = node as Element;
  return element.matches('[data-sidebar-thread-id]')
    || element.querySelector('[data-sidebar-thread-id]') !== null;
}

function onRowMutations(records: MutationRecord[]): void {
  if (!jumpHintsVisible.current) return;
  if (records.some((record) => record.type === 'attributes'
    || [...record.addedNodes, ...record.removedNodes].some(containsThreadRow))) {
    rebuildJumpLabels();
  }
}

/** Observes `root` until the hold ends. */
function observeRows(life: Lifetime, root: HTMLElement): void {
  rows.set(root, life.observe(new MutationObserver(onRowMutations), root, ROW_OBSERVE_OPTIONS));
}

/** Svelte action: observe only mounted sidebar trees, and only during a hold. */
export function trackSidebarJumpRows(root: HTMLElement): { destroy: () => void } {
  rows.set(root, null);
  const life = hold.current;
  if (life && jumpHintsVisible.current) {
    observeRows(life, root);
    rebuildJumpLabels();
  }
  return {
    destroy: () => {
      rows.get(root)?.disconnect();
      rows.delete(root);
      // An action can be destroyed before its DOM subtree is removed.
      // Clear hints now; surviving roots are rescanned after removal.
      if (jumpHintsVisible.current) {
        jumpLabelsByThreadId.current = new Map();
        queueMicrotask(() => { if (jumpHintsVisible.current) rebuildJumpLabels(); });
      }
    },
  };
}

function hideJumpHints(): void {
  hold.current?.dispose();
  hold.current = null;
  for (const root of rows.keys()) rows.set(root, null);
  jumpHintsVisible.current = false;
  jumpLabelsByThreadId.current = new Map();
}

function handleKeyDown(event: KeyboardEvent): void {
  if (!isJumpModifier(event)) return;
  if (jumpHintsVisible.current || hold.current) return;
  const life = store.lifetime.child();
  hold.current = life;
  life.timeout(() => {
    rebuildJumpLabels();
    jumpHintsVisible.current = true;
    for (const root of rows.keys()) observeRows(life, root);
  }, HINT_SHOW_DELAY_MS);
}

function handleKeyUp(event: KeyboardEvent): void {
  if (!isJumpModifier(event)) return;
  hideJumpHints();
}

function handleBlur(): void {
  // Window loses focus mid-hold (cmd-tab to another app): clear so the
  // hints don't persist when the user comes back without the modifier
  // still down.
  hideJumpHints();
}

function ensureInstalled(): void {
  if (listeners.current || typeof window === 'undefined') return;
  const life = store.lifetime.child();
  life.listen(window, 'keydown', handleKeyDown);
  life.listen(window, 'keyup', handleKeyUp);
  life.listen(window, 'blur', handleBlur);
  listeners.current = life;
}

function teardown(): void {
  hideJumpHints();
  listeners.current?.dispose();
  listeners.current = null;
}

/**
 * Subscribe to jump-hint visibility. Increments a refcount so multiple
 * components can mount and unmount independently; the listener tears
 * down when the last subscriber leaves. Returns a function the caller
 * runs in `onDestroy`.
 */
export function subscribeJumpHints(): () => void {
  ensureInstalled();
  subscribers.current += 1;
  let released = false;
  return () => {
    if (released) return;
    released = true;
    subscribers.current -= 1;
    if (subscribers.current <= 0) {
      subscribers.current = 0;
      teardown();
    }
  };
}

export function getJumpHintsVisible(): boolean {
  return jumpHintsVisible.current;
}

/**
 * Look up a row's jump-hint label ("1".."9") or undefined if it isn't
 * one of the first 9 rendered front-burner pin targets.
 */
export function jumpLabelForThread(threadId: string): string | undefined {
  return jumpLabelsByThreadId.current.get(threadId);
}

export function setKeyboardModifierPlatformForTest(isMac: boolean | null): void {
  platformIsMacForTest.current = isMac;
}
