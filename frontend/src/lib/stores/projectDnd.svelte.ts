// Drag-and-drop state for manual project reordering.
//
// Uses HTML5 DnD over a custom pointer-based handler because:
//   - The browser already runs the drag cursor, modifier-key handling,
//     escape-cancel, and drop-target detection — duplicating those is
//     a non-trivial pile of edge cases.
//   - Auto-animate (Phase F) handles the post-drop reflow, so we don't
//     need a moving-during-drag preview; a thin drop indicator above /
//     below the hovered row is enough.
//   - Total surface is ~80 LOC, fits the codebase's "minimal code" bar.
//
// State lives at module scope so ProjectsSection (which owns the list)
// and ProjectItem (which owns each row's handle + drag events) share
// one source of truth without prop-drilling.
//
// Lifecycle: beginDrag → over (one or more) → drop or cancel. Cancel
// fires on Escape (HTML5 native) which the browser surfaces as a
// dragend without a preceding drop — so dropTargetId is cleared on
// dragend regardless of outcome.

import { createStore } from '../utils/store.svelte';

export const PROJECT_DRAG_MIME = 'application/x-agent-overflow-project';

const store = createStore();
const dragging = store.state<string | null>(() => null);
const dropTarget = store.state<string | null>(() => null);
const position = store.state<'before' | 'after' | null>(() => null);

export function getDraggingProjectId(): string | null {
  return dragging.current;
}

export function getDropTargetProjectId(): string | null {
  return dropTarget.current;
}

export function getDropPosition(): 'before' | 'after' | null {
  return position.current;
}

export function beginProjectDrag(id: string, event: DragEvent): void {
  if (!event.dataTransfer) return;
  dragging.current = id;
  event.dataTransfer.effectAllowed = 'move';
  // Some browsers start no drag without data. Its own type, never plain
  // text, which every text field would take as a drop; the payload is not
  // read (the dragged id is module state).
  event.dataTransfer.setData(PROJECT_DRAG_MIME, id);
}

/**
 * Update the drop target while a drag is in progress over a project
 * row. Computes "before" or "after" based on whether the cursor is in
 * the top or bottom half of the row's bounding rect.
 */
export function updateDropTarget(targetId: string, event: DragEvent, rowEl: HTMLElement): void {
  if (dragging.current === null || dragging.current === targetId) {
    dropTarget.current = null;
    position.current = null;
    return;
  }
  event.preventDefault();
  if (event.dataTransfer) event.dataTransfer.dropEffect = 'move';
  const rect = rowEl.getBoundingClientRect();
  const mid = rect.top + rect.height / 2;
  dropTarget.current = targetId;
  position.current = event.clientY < mid ? 'before' : 'after';
}

/**
 * Compute the new ordered id list given the drag state. Returns null
 * when there's nothing to commit (no target, dropping on self, etc.).
 */
export function computeReorderedIds(currentOrder: readonly string[]): string[] | null {
  const draggingId = dragging.current;
  const dropTargetId = dropTarget.current;
  const dropPosition = position.current;
  if (draggingId === null || dropTargetId === null || dropPosition === null) return null;
  if (draggingId === dropTargetId) return null;
  const without = currentOrder.filter((id) => id !== draggingId);
  const targetIndex = without.indexOf(dropTargetId);
  if (targetIndex === -1) return null;
  const insertAt = dropPosition === 'before' ? targetIndex : targetIndex + 1;
  // No-op detection: if the dragged item is already at the resulting
  // slot in `currentOrder`, skip the round-trip.
  const next = [...without.slice(0, insertAt), draggingId, ...without.slice(insertAt)];
  for (let i = 0; i < currentOrder.length; i++) {
    if (currentOrder[i] !== next[i]) return next;
  }
  return null;
}

export function endProjectDrag(): void {
  dragging.current = null;
  dropTarget.current = null;
  position.current = null;
}
