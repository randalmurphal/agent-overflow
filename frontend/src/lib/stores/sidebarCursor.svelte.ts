// Sidebar visual cursor — a $state thread-id that floats over the
// rendered sidebar without touching DOM focus. mod+j / mod+k step it
// up and down; mod+enter / mod+shift+enter activate the row.
//
// The cursor is a thread id (not an index) because the visible-row
// list re-derives constantly (filters, expand/collapse, status
// streaming) — an index would drift. The store reads the rendered
// DOM order via `getVisibleSidebarThreadIds()` to step; consumers
// (ThreadRow) read `getSidebarCursorThreadId()` reactively to draw
// the decoration while `isSidebarCursorShown()`.
//
// When the cursor steps inside a scoped rail peek (one project or
// Assistants), `cursorScope` pins that peek target so `isSidebarCursorShown()`
// stays true for that card and false for a card opened by hover/click or
// kept alive for an open dialog (preventing invisible cursor activation).

import {
  getSidebarPeek,
  isSamePeek,
  isSidebarPeekKept,
  sidebarPresentation,
  type SidebarPeekTarget,
} from './sidebarLayout.svelte';
import { getVisibleSidebarThreadIds, isSidebarThreadRendered } from './sidebarThreadOrder';
import { createStore } from '../utils/store.svelte';

const store = createStore();
const cursorThreadId = store.state<string | null>(() => null);
const cursorScope = store.raw<SidebarPeekTarget | null>(() => null);

export function getSidebarCursorThreadId(): string | null {
  return cursorThreadId.current;
}

/**
 * Whether the list the cursor moves in shows. The rail lists no threads; a
 * scoped peek shows the cursor only when the cursor explicitly stepped into
 * that same peek and the peek is not being held alive for an open dialog.
 */
export function isSidebarCursorShown(): boolean {
  if (sidebarPresentation() === 'docked') return true;
  const activePeek = getSidebarPeek();
  if (activePeek === null) return false;
  if (activePeek.kind === 'all') return true;
  if (isSidebarPeekKept()) return false;
  return cursorScope.current !== null && isSamePeek(activePeek, cursorScope.current);
}

/**
 * Whether the cursor can be activated right now: the presentation permits
 * showing it AND its target row is actually rendered and non-inert in the
 * active sidebar DOM (preventing activation of a thread hidden by a project
 * fold, collapsed group, or search filter).
 */
export function isSidebarCursorActivatable(root?: ParentNode | null): boolean {
  const id = cursorThreadId.current;
  if (!id || !isSidebarCursorShown()) return false;
  return isSidebarThreadRendered(id, root);
}

/** Drop scoped-peek ownership while keeping any docked cursor id intact. */
export function clearSidebarCursorScope(): void {
  cursorScope.current = null;
}

export function clearSidebarCursor(): void {
  cursorThreadId.current = null;
  cursorScope.current = null;
}

/**
 * Move the cursor by `delta` positions through the rendered sidebar
 * order. Wraps at both ends. When the cursor has no current anchor
 * (cold start) or its anchor has fallen out of the visible set, the
 * fallback parameter chooses the initial landing — typically the
 * focused pane's thread id so the user sees a no-op first press
 * followed by motion.
 */
export function stepSidebarCursor(
  delta: -1 | 1,
  fallbackThreadId: string | null,
  root?: ParentNode | null,
): void {
  cursorScope.current = null;
  const ids = getVisibleSidebarThreadIds(root);
  if (ids.length === 0) {
    cursorThreadId.current = null;
    return;
  }
  const currentIndex = cursorThreadId.current ? ids.indexOf(cursorThreadId.current) : -1;
  const cursorMissing = currentIndex === -1;
  let baseIndex = currentIndex;
  if (cursorMissing && fallbackThreadId) {
    baseIndex = ids.indexOf(fallbackThreadId);
  }
  let nextIndex: number;
  if (baseIndex === -1) {
    // No anchor at all — first press lands on row 0 going down, last
    // row going up.
    nextIndex = delta > 0 ? 0 : ids.length - 1;
  } else if (cursorMissing) {
    // Fallback supplied an anchor (cold start). Land on it without
    // stepping — user sees the cursor appear on their current thread,
    // next press moves.
    nextIndex = baseIndex;
  } else {
    nextIndex = (baseIndex + delta + ids.length) % ids.length;
  }
  cursorThreadId.current = ids[nextIndex];
}

/**
 * Step within a scoped peek's rendered rows. Returns `'edge'` when stepping
 * past the first or last row so the caller can cross to an adjacent rail tile,
 * and `'empty'` when the peek renders no threads.
 */
export function stepSidebarCursorInScope(
  delta: -1 | 1,
  fallbackThreadId: string | null,
  root: ParentNode,
  scope: SidebarPeekTarget,
): 'moved' | 'edge' | 'empty' {
  const ids = getVisibleSidebarThreadIds(root);
  if (ids.length === 0) return 'empty';
  const inSameScope = cursorScope.current !== null && isSamePeek(cursorScope.current, scope);
  const currentIndex = inSameScope && cursorThreadId.current ? ids.indexOf(cursorThreadId.current) : -1;
  if (currentIndex === -1) {
    const fallbackIndex = fallbackThreadId ? ids.indexOf(fallbackThreadId) : -1;
    cursorThreadId.current = fallbackIndex !== -1 ? ids[fallbackIndex] : ids[delta > 0 ? 0 : ids.length - 1];
    cursorScope.current = scope;
    return 'moved';
  }
  const nextIndex = currentIndex + delta;
  if (nextIndex < 0 || nextIndex >= ids.length) return 'edge';
  cursorThreadId.current = ids[nextIndex];
  cursorScope.current = scope;
  return 'moved';
}

/** Land the cursor directly on a visible row inside a scoped peek. */
export function landSidebarCursorInScope(threadId: string, scope: SidebarPeekTarget): void {
  cursorThreadId.current = threadId;
  cursorScope.current = scope;
}

/** Test seed — bypasses the DOM walk. */
export function setSidebarCursorForTest(threadId: string | null, scope: SidebarPeekTarget | null = null): void {
  cursorThreadId.current = threadId;
  cursorScope.current = scope;
}

export function resetSidebarCursorStore(): void {
  cursorThreadId.current = null;
  cursorScope.current = null;
}
