// Tracks the user's platform modifier-key state with a visibility delay so
// the sidebar can fade in keyboard-jump hint pills only after a deliberate
// hold (a quick modifier tap shouldn't flash hint
// pills on every project row).
//
// Tapping G while holding Mod flips the active hold into Group Jump mode:
//   - from a grouped thread -> that group's threads (1..9) -> visible groups
//     (1..9, when another visible group exists) -> top-level pins
//   - from an ungrouped thread -> visible groups (1..9) -> top-level pins
// Releasing Mod, pressing Esc, or losing window focus immediately resets back
// to top-level front-burner pins so the mode can never get stuck.
//
// Single window listener pair, attached lazily on first subscription
// and cleaned up when the last subscriber disconnects. Tracks the platform
// jump modifier (Mod for thread/group jumps) and Alt/Option (for collapsed
// rail tile 0..9 jumps).

import { isMacPlatform } from '../utils/platform';
import type { Lifetime } from '../utils/lifetime';
import { createStore } from '../utils/store.svelte';
import { getSidebarJumpThreadIds } from './sidebarThreadOrder';

export type JumpMode =
  | { kind: 'pins' }
  | { kind: 'group-threads'; groupId: string }
  | { kind: 'groups' };

export interface JumpGroupTarget {
  id: string;
  threads: readonly { id: string }[];
}

export interface JumpGroupSnapshot<G extends JumpGroupTarget = JumpGroupTarget> {
  visibleGroups: readonly G[];
  focusedGroup: G | null;
}

const HINT_SHOW_DELAY_MS = 100;
const ALT_HINT_SHOW_DELAY_MS = 220;
const PINS_MODE: JumpMode = { kind: 'pins' };
const ROW_OBSERVE_OPTIONS: MutationObserverInit = {
  subtree: true,
  childList: true,
  attributes: true,
  attributeFilter: ['data-sidebar-thread-id', 'data-sidebar-jump-target', 'data-sidebar-group-id'],
};

const store = createStore();
const jumpHintsVisible = store.state(() => false);
const railJumpHintsVisible = store.state(() => false);
const jumpMode = store.raw<JumpMode>(() => PINS_MODE);
const jumpLabelsByThreadId = store.raw<ReadonlyMap<string, string>>(() => new Map());
const jumpLabelsByGroupId = store.raw<ReadonlyMap<string, string>>(() => new Map());
const allGroupTargetsRendered = store.state(() => false);
const subscribers = store.value(() => 0);
// The window listeners, while anyone subscribes.
const listeners = store.value<Lifetime | null>(() => null);
// From the modifier's press until the hold ends: owns the show delay, the
// active-hold capture listener (Esc dismissal, repeat guard, missed-keyup
// safety net), and once hints show, the row observers.
const hold = store.value<Lifetime | null>(() => null);
// Separate child lifetime for the initial 100ms delay so an early Mod+G can
// cancel the timer cleanly without tearing down the hold itself.
const showDelay = store.value<Lifetime | null>(() => null);
// Parallel hold/delay lifetimes for Option/Alt rail tile hints (0..9).
const altHold = store.value<Lifetime | null>(() => null);
const altShowDelay = store.value<Lifetime | null>(() => null);
// Each mounted sidebar root, with the observer watching it during a hold.
const rows = store.collection(new Map<HTMLElement, MutationObserver | null>());
const groupSnapshotReader = store.registryCell<(() => JumpGroupSnapshot) | null>(() => null);
const lastKeyDownRepeat = store.value(() => false);
const platformIsMacForTest = store.value<boolean | null>(() => null);

function isJumpModifier(event: KeyboardEvent): boolean {
  const isMac = platformIsMacForTest.current ?? isMacPlatform();
  return isMac ? event.key === 'Meta' : event.key === 'Control';
}

function sameLabelMap(
  a: ReadonlyMap<string, string>,
  b: ReadonlyMap<string, string>,
): boolean {
  if (a.size !== b.size) return false;
  for (const [id, label] of a) {
    if (b.get(id) !== label) return false;
  }
  return true;
}

function setThreadLabels(next: ReadonlyMap<string, string>): void {
  if (!sameLabelMap(next, jumpLabelsByThreadId.current)) {
    jumpLabelsByThreadId.current = next;
  }
}

function setGroupLabels(next: ReadonlyMap<string, string>): void {
  if (!sameLabelMap(next, jumpLabelsByGroupId.current)) {
    jumpLabelsByGroupId.current = next;
  }
}

/** Look up `groupId` in a jump snapshot's visible or focused groups. */
export function findJumpGroup<G extends JumpGroupTarget>(
  snapshot: JumpGroupSnapshot<G> | null,
  groupId: string,
): G | null {
  if (!snapshot) return null;
  return snapshot.visibleGroups.find((group) => group.id === groupId)
    ?? (snapshot.focusedGroup?.id === groupId ? snapshot.focusedGroup : null);
}

/** Whether cycling from `groupId` should visit the visible-groups step before pins. */
export function hasOtherVisibleGroup(
  snapshot: JumpGroupSnapshot,
  groupId: string,
): boolean {
  return snapshot.visibleGroups.some((group) => group.id !== groupId);
}

/**
 * Whether every active jump target currently has a rendered row in a tracked
 * sidebar tree. When false (collapsed sidebar, collapsed group with hidden
 * members, truncated "Show N More" group, or collapsed project), the transient
 * overlay renders the full target list so pills and jump targets match 1:1.
 */
function hasAllTargetsInTrackedSidebar(
  kind: 'thread' | 'group',
  ids: readonly string[],
): boolean {
  if (rows.size === 0 || ids.length === 0) return false;
  const rendered = new Set<string>();
  const selector = kind === 'thread' ? '[data-sidebar-thread-id]' : '[data-sidebar-group-id]';
  for (const root of rows.keys()) {
    for (const el of root.querySelectorAll<HTMLElement>(selector)) {
      const id = kind === 'thread' ? el.dataset.sidebarThreadId : el.dataset.sidebarGroupId;
      if (id) rendered.add(id);
    }
  }
  return ids.every((id) => rendered.has(id));
}

function rebuildPinLabels(): void {
  const next = new Map<string, string>();
  for (const [index, id] of getSidebarJumpThreadIds().entries()) {
    next.set(id, String(index + 1));
  }
  setThreadLabels(next);
  setGroupLabels(new Map());
  allGroupTargetsRendered.current = false;
}

function rebuildJumpLabels(prefetchedSnapshot?: JumpGroupSnapshot): void {
  const mode = jumpMode.current;
  if (mode.kind === 'pins') {
    rebuildPinLabels();
    return;
  }

  const snapshot = prefetchedSnapshot ?? groupSnapshotReader.current?.() ?? null;
  if (mode.kind === 'group-threads') {
    const group = findJumpGroup(snapshot, mode.groupId);
    if (!group || group.threads.length === 0) {
      jumpMode.current = PINS_MODE;
      rebuildPinLabels();
      return;
    }
    const targetIds: string[] = [];
    const next = new Map<string, string>();
    for (const [index, thread] of group.threads.entries()) {
      targetIds.push(thread.id);
      next.set(thread.id, String(index + 1));
    }
    setThreadLabels(next);
    setGroupLabels(new Map());
    allGroupTargetsRendered.current = hasAllTargetsInTrackedSidebar('thread', targetIds);
    return;
  }

  const groups = snapshot?.visibleGroups ?? [];
  if (groups.length === 0) {
    jumpMode.current = PINS_MODE;
    rebuildPinLabels();
    return;
  }
  const targetIds: string[] = [];
  const next = new Map<string, string>();
  for (const [index, group] of groups.entries()) {
    targetIds.push(group.id);
    next.set(group.id, String(index + 1));
  }
  setThreadLabels(new Map());
  setGroupLabels(next);
  allGroupTargetsRendered.current = hasAllTargetsInTrackedSidebar('group', targetIds);
}

function containsSidebarRow(node: Node): boolean {
  if (node.nodeType !== Node.ELEMENT_NODE) return false;
  const element = node as Element;
  return element.matches('[data-sidebar-thread-id], [data-sidebar-group-id]')
    || element.querySelector('[data-sidebar-thread-id], [data-sidebar-group-id]') !== null;
}

function onRowMutations(records: MutationRecord[]): void {
  if (!jumpHintsVisible.current) return;
  if (records.some((record) => record.type === 'attributes'
    || [...record.addedNodes, ...record.removedNodes].some(containsSidebarRow))) {
    rebuildJumpLabels();
  }
}

/** Observes `root` until the hold ends. */
function observeRows(life: Lifetime, root: HTMLElement): void {
  rows.set(root, life.observe(new MutationObserver(onRowMutations), root, ROW_OBSERVE_OPTIONS));
}

/** Ensures every mounted sidebar root is observed during the active hold. */
function observeMountedRows(life: Lifetime): void {
  for (const [root, observer] of rows) {
    if (!observer) observeRows(life, root);
  }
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
      // Clear pin hints now; surviving roots (or collapsed-sidebar group
      // state) are rescanned after removal.
      if (jumpHintsVisible.current) {
        if (jumpMode.current.kind === 'pins') {
          jumpLabelsByThreadId.current = new Map();
        } else {
          allGroupTargetsRendered.current = false;
        }
        queueMicrotask(() => { if (jumpHintsVisible.current) rebuildJumpLabels(); });
      }
    },
  };
}

function hideJumpHints(): void {
  showDelay.current?.dispose();
  showDelay.current = null;
  hold.current?.dispose();
  hold.current = null;
  for (const root of rows.keys()) rows.set(root, null);
  jumpHintsVisible.current = false;
  jumpMode.current = PINS_MODE;
  jumpLabelsByThreadId.current = new Map();
  jumpLabelsByGroupId.current = new Map();
  allGroupTargetsRendered.current = false;
  lastKeyDownRepeat.current = false;
}

/**
 * Capture-phase listener active only during an active Mod hold:
 *   - records `event.repeat` before App dispatches `Mod+G` so holding G down
 *     does not flicker modes;
 *   - intercepts `Escape` while group-jump mode is active, stopping both
 *     element-level Esc handlers and App's `thread.interrupt`;
 *   - resets group-jump mode if an unmodified keydown arrives (OS swallowed
 *     the modifier keyup).
 */
function handleHoldKeyDownCapture(event: KeyboardEvent): void {
  lastKeyDownRepeat.current = event.repeat;
  if (jumpMode.current.kind === 'pins') return;
  if (event.key === 'Escape') {
    hideJumpHints();
    event.preventDefault();
    event.stopPropagation();
    return;
  }
  if (!isJumpModifier(event) && !event.ctrlKey && !event.metaKey) {
    hideJumpHints();
  }
}

function hideAltJumpHints(): void {
  altShowDelay.current?.dispose();
  altShowDelay.current = null;
  altHold.current?.dispose();
  altHold.current = null;
  railJumpHintsVisible.current = false;
}

function handleAltHoldKeyDownCapture(event: KeyboardEvent): void {
  if (event.key === 'Alt') return;
  if (event.ctrlKey || event.metaKey || !event.altKey) {
    hideAltJumpHints();
    return;
  }
  // A quick Option/Alt chord (e.g. Option+Backspace or Option+Arrow while
  // editing) before the deliberate-hold delay elapses cancels the reveal so
  // badges never flash during normal typing.
  if (!railJumpHintsVisible.current && altShowDelay.current) {
    altShowDelay.current.dispose();
    altShowDelay.current = null;
  }
}

function handleKeyDown(event: KeyboardEvent): void {
  if (event.key === 'Alt' && !event.ctrlKey && !event.metaKey) {
    if (railJumpHintsVisible.current || altHold.current) return;
    const life = store.lifetime.child();
    altHold.current = life;
    life.listen(window, 'keydown', handleAltHoldKeyDownCapture, { capture: true });
    const delay = life.child();
    altShowDelay.current = delay;
    delay.timeout(() => {
      altShowDelay.current = null;
      railJumpHintsVisible.current = true;
    }, ALT_HINT_SHOW_DELAY_MS);
    return;
  }
  if (!isJumpModifier(event)) return;
  if (jumpHintsVisible.current || hold.current) return;
  const life = store.lifetime.child();
  hold.current = life;
  life.listen(window, 'keydown', handleHoldKeyDownCapture, { capture: true });
  const delay = life.child();
  showDelay.current = delay;
  delay.timeout(() => {
    showDelay.current = null;
    rebuildJumpLabels();
    jumpHintsVisible.current = true;
    observeMountedRows(life);
  }, HINT_SHOW_DELAY_MS);
}

function handleKeyUp(event: KeyboardEvent): void {
  if (event.key === 'Alt') {
    hideAltJumpHints();
    return;
  }
  if (!isJumpModifier(event)) return;
  hideJumpHints();
}

function handleBlur(): void {
  // Window loses focus mid-hold (cmd-tab to another app): clear so the
  // hints don't persist when the user comes back without the modifier
  // still down.
  hideJumpHints();
  hideAltJumpHints();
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
  hideAltJumpHints();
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

/**
 * Installs the sidebar listing reader for group-jump mode. Components own the
 * listing projection (`components/sidebar/sidebarListing.ts`), so App wires it
 * here on mount without creating a stores -> components import.
 */
export function setGroupJumpSnapshotReader(
  reader: (() => JumpGroupSnapshot) | null,
): () => void {
  groupSnapshotReader.current = reader;
  return () => {
    if (groupSnapshotReader.current === reader) {
      groupSnapshotReader.current = null;
    }
  };
}

/**
 * Advance the active Mod-hold through the group-jump cycle:
 *   - from a grouped thread: pins -> group-threads -> groups (if >1 group) -> pins
 *   - from an ungrouped thread: pins -> groups -> pins
 * Refuses invocation when Mod is not held (prevents sticky mode from palette
 * or non-Mod rebinds) and is a clean no-op when no jumpable groups exist.
 */
export function cycleGroupJumpMode(): boolean {
  const life = hold.current;
  if (!life || lastKeyDownRepeat.current) return false;
  const reader = groupSnapshotReader.current;
  if (!reader) return false;
  const snapshot = reader();
  const mode = jumpMode.current;

  let nextMode: JumpMode;
  if (mode.kind === 'pins') {
    if (snapshot.focusedGroup && snapshot.focusedGroup.threads.length > 0) {
      nextMode = { kind: 'group-threads', groupId: snapshot.focusedGroup.id };
    } else if (snapshot.visibleGroups.length > 0) {
      nextMode = { kind: 'groups' };
    } else {
      return false;
    }
  } else if (mode.kind === 'group-threads') {
    nextMode = hasOtherVisibleGroup(snapshot, mode.groupId) ? { kind: 'groups' } : PINS_MODE;
  } else {
    nextMode = PINS_MODE;
  }

  showDelay.current?.dispose();
  showDelay.current = null;
  observeMountedRows(life);
  jumpMode.current = nextMode;
  jumpHintsVisible.current = true;
  rebuildJumpLabels(snapshot);
  return true;
}

/**
 * After picking a group in `'groups'` mode while Mod stays held, switch active
 * pills immediately to that group's threads so another digit lands straight on
 * a specific member.
 */
export function enterGroupThreadsJump(
  groupId: string,
  prefetchedSnapshot?: JumpGroupSnapshot,
): void {
  jumpMode.current = { kind: 'group-threads', groupId };
  rebuildJumpLabels(prefetchedSnapshot);
}

/** Reconcile active group-jump mode and labels against a fresh snapshot (e.g.
 * dropping a group that was deleted or emptied mid-hold back to `'pins'`). */
export function syncGroupJumpHints(prefetchedSnapshot?: JumpGroupSnapshot): void {
  if (!jumpHintsVisible.current || jumpMode.current.kind === 'pins') return;
  rebuildJumpLabels(prefetchedSnapshot);
}

export function isJumpModifierHeld(): boolean {
  return hold.current !== null;
}

export function getJumpHintsVisible(): boolean {
  return jumpHintsVisible.current;
}

export function getRailJumpHintsVisible(): boolean {
  return railJumpHintsVisible.current;
}

export function getJumpMode(): JumpMode {
  return jumpMode.current;
}

/** True while every active group-jump target has a rendered row in the sidebar. */
export function areGroupJumpTargetsRendered(): boolean {
  return allGroupTargetsRendered.current;
}

/**
 * Look up a thread row's jump-hint label ("1".."9") or undefined if it isn't
 * one of the active numbered jump targets.
 */
export function jumpLabelForThread(threadId: string): string | undefined {
  return jumpLabelsByThreadId.current.get(threadId);
}

/**
 * Look up a group header row's jump-hint label ("1".."9") or undefined if
 * group-header jump mode is not active or this group isn't numbered.
 */
export function jumpLabelForGroup(groupId: string): string | undefined {
  return jumpLabelsByGroupId.current.get(groupId);
}

export function setKeyboardModifierPlatformForTest(isMac: boolean | null): void {
  platformIsMacForTest.current = isMac;
}
