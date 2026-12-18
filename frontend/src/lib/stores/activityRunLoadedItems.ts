import { compareTimelinePositions } from '../utils/timelinePosition';
import type { Item } from '../types/models';
import type { ActivityRunLookup } from './activityRunLookup';
import { itemsWithinLoadedWindow, type TimelineCursorLike } from './threadItems';

export interface RunWindowBounds {
  oldest: TimelineCursorLike | null;
  newest: TimelineCursorLike | null;
}

/** Scope/tray rows can be retained inside a run's unloaded interval as well
 * as outside the page. Neither kind of context belongs to its loaded span. */
export function activityRunLoadedItems(
  items: readonly Item[],
  bounds: RunWindowBounds,
  runs: ActivityRunLookup,
  previousMembers: ReadonlyMap<string, string>,
  includes: (item: Item) => boolean = item => !item.parentId,
): readonly Item[] {
  const window = itemsWithinLoadedWindow(items, bounds.oldest, bounds.newest);
  if (runs.size === 0) return window;
  let byId: Map<string, Item> | undefined;
  let filtered: Item[] | undefined;
  for (let index = 0; index < window.length; index += 1) {
    const item = window[index];
    const stub = includes(item) ? runs.find(item) : undefined;
    let keep = true;
    if (stub && previousMembers.get(item.id) !== stub.firstItemId) {
      // Only a row new to a recorded run needs the span's coordinates.
      if (!byId) {
        byId = new Map();
        for (const row of window) byId.set(row.id, row);
      }
      const first = byId.get(stub.loadedFirstItemId);
      const last = byId.get(stub.loadedLastItemId);
      keep = (!!first || !!last)
        && (!first || compareTimelinePositions(item, first) >= 0)
        && (!last || compareTimelinePositions(item, last) <= 0);
    }
    if (!keep) filtered ??= window.slice(0, index);
    else filtered?.push(item);
  }
  return filtered ?? window;
}
