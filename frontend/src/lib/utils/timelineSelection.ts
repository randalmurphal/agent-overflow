import type { TimelineSelection } from '../../../bindings/agent-overflow/internal/store/models';
import type { Item } from '../types/models';

/** A main transcript holds top-level rows. An agent holds its own direct children. */
export function inTimelineScope(row: { parentId?: string }, scopeRootId?: string): boolean {
  return (row.parentId ?? '') === (scopeRootId ?? '');
}

/** The store pages only a subset of the live rows in scope. */
export function isWindowedTimelineRow(item: Item, selection?: TimelineSelection): boolean {
  if (!inTimelineScope(item, selection?.scopeRootId)) return false;
  if (selection?.tools && !['tool_call', 'tool_completion', 'terminal_interaction'].includes(item.kind)) return false;
  return !(item.kind === 'notification' && item.toolName === 'plan_update');
}

/** Filter before reveal on both snapshot and stream paths. Keep the
 * original array when the whole batch belongs. */
export function rowsInScope(items: Item[], selection?: TimelineSelection): Item[] {
  let admitted: Item[] | undefined;
  for (let i = 0; i < items.length; i++) {
    const item = items[i];
    if (inTimelineScope(item, selection?.scopeRootId)) admitted?.push(item);
    else admitted ??= items.slice(0, i);
  }
  return admitted ?? items;
}
