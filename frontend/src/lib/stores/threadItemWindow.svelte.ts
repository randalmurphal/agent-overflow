// stores/threadItemWindow.svelte.ts
//
// OWNS the pane's loaded item window and every write to it: the `items`
// array, the id→index map, the per-row signal boxes, the two structural
// revisions derived from row fields, and the four commit chokepoints
// (`replaceTimelineItems`, `installTimelineItems`, `dropTimelineItems`,
// `commitUpsertResult`) plus the two single-row writers (`writeItemAt`,
// `appendDirectAssistantLiteral`). Nothing outside this module assigns
// `items`, which is what lets the reconciliation, disposal and gate
// finalization live at the writes instead of at every caller.
//
// MUST NOT decide row TEXT, own history paging, or know about threads.
// The text of a wholesale replacement is decided by
// `threadStreamingReveal.svelte.ts`'s chokepoint, which this module calls;
// cursors and the load methods belong to `threadTimelineWindow.svelte.ts`;
// removals that are ABOUT a thread (cache eviction on revert) stay on the
// pane. The collaborators arrive as lazy getters because they are
// constructed after this module and several of them take its commit
// entry points in their own option bags.

import { matchesProvenAppend, type ProvenAppend } from '../markdown';
import type { Item } from '../types/models';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import { rowUiRetentionChanged } from '../utils/rowUiRetention';
import { activityRunSummaryFieldsChanged } from '../utils/activityRunGrouping';
import type { ApplyItemUpsertsToWindowResult } from './threadItemUpserts';
import type { ThreadStreamingReveal } from './threadStreamingReveal.svelte';
import type { ThreadRowUiState } from './threadRowUiState.svelte';
import type { ThreadActivityRuns } from './threadActivityRuns.svelte';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { isWindowedTimelineRow } from '../utils/activityRunSpans';
import type { TimelineSelection } from '../../../bindings/agent-overflow/internal/store/models';
import { abandonedItemIds } from '../utils/discardedItems';

/** Shared "nothing was dropped" list, so the common replacement allocates none. */
const NO_ITEMS: readonly Item[] = Object.freeze([]);
/** Shared empty error list for the successful commit path. */
const NO_ERRORS: readonly unknown[] = Object.freeze([]);
const EMPTY_DISCARDED_IDS: ReadonlySet<string> = Object.freeze(new Set<string>());

export interface ItemWindowMutations {
  /** Record a row write against every in-flight backend snapshot. */
  noteItemMutation(itemId: string): void;
  /** Batch form for an upsert commit that already has its changed rows. */
  noteItemMutations(items: readonly Item[]): void;
  /** Record a wholesale window replacement against in-flight snapshots. */
  noteItemWindowReplacement(previous: readonly Item[], next: readonly Item[]): void;
}

export interface TimelineCommitOptions {
  disposeDropped?: boolean;
  afterCommit?: () => void;
}

/**
 * The collaborators a commit has to notify. Each arrives as a getter
 * because every one of them is constructed AFTER the window (three of them
 * take its commit entry points), and none is read during construction.
 */
export interface ThreadItemWindowOptions {
  /**
   * The transcript this window holds: omitted for a thread's main window;
   * an agent scope names its launch in `scopeRootId`. Rows parented
   * elsewhere are subagent children and never enter the window, and
   * `windowedRowCount` counts the rows the selection pages.
   */
  selection?(): TimelineSelection;
  streamingReveal(): ThreadStreamingReveal;
  rowUiState(): ThreadRowUiState;
  activityRuns(): ThreadActivityRuns;
  switchLoad(): ItemWindowMutations;
  /**
   * The rows a commit just put in the window: every row of a wholesale
   * replacement, the written rows of a merge. Both carry rows from history
   * reads as well as from the wire.
   */
  rowsCommitted?(rows: readonly Item[]): void;
}

export function createThreadItemWindow(options: ThreadItemWindowOptions) {
  // `$state.raw`, not `$state`: the window is replaced wholesale by every
  // batch that admits rows, and a deep proxy re-minted a source per index and per
  // item field on every read after each replacement (9.9MB/min of proxy
  // `get` allocation in the 2026-08-23 profile) — and because the nested
  // Item proxies were new each time, every mounted row's `displayItem`
  // changed identity on every batch and re-derived whether or not its row
  // had been written. Row-level reactivity comes from `itemBoxes` instead:
  // one `$state.raw` box per LOADED item id, written at the same
  // chokepoints that write `items`, so a row re-derives only when its own
  // row is written. The array signal itself fires on replacement only (a
  // batch that admits, moves or confirms rows, and the wholesale
  // chokepoints); an in-place write (`writeItemAt`, or a batch that only
  // rewrites held rows) is silent at the array and loud at the row's box.
  let items: Item[] = $state.raw([]);
  // Structural revision for timeline projections that should skip
  // summary-only streaming deltas. Bump whenever the item window's array
  // changes shape or identity; `applyItemDelta` intentionally does not bump.
  let timelineRevision = $state(0);
  // Snapshot geometry is correction even when live events share its flush.
  let historyRevision = $state(0);
  // Revision of the window's searchable text: every write that changes a
  // loaded row's summary, a streaming delta included, and every structural
  // change. A find re-reads its count off it; nothing else should read it,
  // because it advances at reveal cadence.
  let searchRevision = $state(0);
  // Finds watching events for rows the window does not hold. Zero leaves
  // each such event at one comparison.
  let searchWatchers = 0;
  // Revision of the item-side inputs to offscreen row-UI-state retention
  // (`utils/rowUiRetention.ts`): bumped by an items write only when it
  // changed which rows the prune retains unconditionally, or what it
  // retains for one. The prune's no-op bail reads it as a scalar instead
  // of walking `items` per callback — that walk wedged the renderer for
  // 6-19s mid-turn while `items` was a deep `$state` array (replaced on
  // every upsert batch, each walk re-created a proxy source per index).
  // `items` is `$state.raw` now, but the walk is still O(window) per
  // callback and stays off the hot path.
  //
  // Deliberately NOT `$state`, same reason as the pane's
  // `lastLiveContentAt`: the only reader is the quiet scheduler's prune
  // pass, which runs off a microtask/timer and reads imperatively.
  // Scheduling is a separate concern and stays on `timelineRevision` +
  // the other structural triggers; this value only decides whether a
  // scheduled pass is a no-op.
  let rowUiRetentionRevision = 0;
  const itemIndexById: Map<string, number> = new Map();
  // Invariant: a box exists for exactly the ids in `items`. `writeItemAt`
  // and the two commit chokepoints are the only writers; `syncItemBoxes`
  // is the only place a box is dropped. A box-less id is "not loaded",
  // and a reactive reader of one tracks the registry's creation version
  // so it wakes when that row lands.
  const itemBoxes = createKeyedSignalRegistry<Item | undefined>(undefined);
  // Rows the window's selection pages (`isWindowedTimelineRow`), which is
  // what the retention cut measures the window by. Maintained at every
  // write below so an append does not recount the window. Plain, not
  // `$state`: its readers are the prune paths, which read imperatively.
  let windowedRows = 0;
  // Ids marked discarded by loaded `abandoned_blocks` notification rows.
  // Identity-stable `EMPTY_DISCARDED_IDS` unless an abandonment record is
  // actually present, so mounted TimelineLeaf rows do not wake on every item
  // append just to re-scan `pane.items`.
  let discardedIds: ReadonlySet<string> = $state.raw(EMPTY_DISCARDED_IDS);

  function setsEqual(a: ReadonlySet<string>, b: ReadonlySet<string>): boolean {
    if (a === b) return true;
    if (a.size !== b.size) return false;
    for (const id of a) {
      if (!b.has(id)) return false;
    }
    return true;
  }

  function recomputeDiscardedIds(list: readonly Item[]): void {
    let next: Set<string> | null = null;
    for (let i = 0; i < list.length; i += 1) {
      const item = list[i];
      if (item.kind !== 'notification') continue;
      for (const id of abandonedItemIds(item)) {
        (next ??= new Set<string>()).add(id);
      }
    }
    const resolved: ReadonlySet<string> = next ?? EMPTY_DISCARDED_IDS;
    if (!setsEqual(discardedIds, resolved)) discardedIds = resolved;
  }

  const isWindowed = (item: Item): number =>
    (isWindowedTimelineRow(item, options.selection?.()) ? 1 : 0);

  function getItems(): Item[] {
    return items;
  }

  function getItemById(itemId: string): Item | undefined {
    return itemBoxes.get(itemId);
  }

  /** Wholesale replacement: box every surviving row, drop every lost one. */
  function syncItemBoxes(previous: readonly Item[], nextItems: readonly Item[]): void {
    for (const item of nextItems) itemBoxes.set(item.id, item);
    for (const item of previous) {
      if (!itemIndexById.has(item.id)) itemBoxes.drop(item.id);
    }
  }

  /**
   * Reset masked parser checkpoints before a wholesale row replacement becomes
   * observable. Every affected row is attempted even when one sink reports a
   * reset failure, then the commit is refused so `items`, indexes, and boxes
   * cannot describe different windows.
   */
  function reconcileItemReplacements(
    previous: readonly Item[],
    nextItems: readonly Item[],
  ): void {
    const streamingReveal = options.streamingReveal();
    const errors: unknown[] = [];
    for (const item of nextItems) {
      const previousIndex = itemIndexById.get(item.id);
      if (previousIndex === undefined) continue;
      const prior = previous[previousIndex];
      if (!prior || prior.id !== item.id) {
        errors.push(new Error(`timeline item index is stale for ${item.id}`));
        continue;
      }
      try {
        streamingReveal.reconcileItemWrite(prior, item);
      } catch (error) {
        errors.push(error);
      }
    }
    if (errors.length > 0) {
      throw new AggregateError(errors, 'timeline item replacement reconciliation failed');
    }
  }

  /**
   * The one reactive in-place row write. Every path that replaces a
   * single loaded row (authoritative smoother reveal, delta, meta, field
   * patch) goes through here. Preflighted literal assistant suffixes use the
   * narrow quiet writer below. A new caller cannot miss revisions derived
   * from row fields because the bump belongs to the write, not to each writer.
   * Both revisions keep an O(window) walk off a ~50Hz path. They cover
   * the offscreen row-UI prune's no-op bail and the activity-run header's
   * summary signature. This function decides both from the comparison it
   * already holds.
   *
   * Wholesale replacements go through `commitTimelineItems` instead,
   * which bumps retention unconditionally; a run's membership change
   * there is re-stamped by the projection's own epoch.
   */
  function writeItemAt(index: number, next: Item): void {
    if (!Number.isInteger(index) || index < 0 || index >= items.length) {
      throw new RangeError(`timeline item write index ${index} is outside the loaded window`);
    }
    const previous = items[index];
    if (previous.id !== next.id) {
      throw new Error(
        `timeline item write cannot replace ${previous.id} with ${next.id} at index ${index}`,
      );
    }
    options.streamingReveal().reconcileItemWrite(previous, next);
    if (rowUiRetentionChanged(previous, next)) rowUiRetentionRevision += 1;
    if (previous.summary !== next.summary) searchRevision += 1;
    windowedRows += isWindowed(next) - isWindowed(previous);
    const errors: unknown[] = [];
    // Same chokepoint logic for the activity-run header: it summarises the
    // rows in a run from five fields, and this is the write that fires at
    // reveal cadence. Comparing them here is what lets the header key on a
    // number instead of rebuilding the tuple for every member per tick.
    if (activityRunSummaryFieldsChanged(previous, next)) {
      try {
        options.activityRuns().noteMemberContentChanged(next.id);
      } catch (error) {
        errors.push(error);
      }
    }
    items[index] = next;
    if (previous.kind === 'notification' || next.kind === 'notification') {
      recomputeDiscardedIds(items);
    }
    try {
      itemBoxes.set(next.id, next);
    } catch (error) {
      errors.push(error);
    }
    try {
      options.switchLoad().noteItemMutation(next.id);
    } catch (error) {
      errors.push(error);
    }
    if (errors.length > 0) {
      throw new AggregateError(
        errors,
        `timeline item write finalization failed for ${next.id}`,
      );
    }
  }

  /**
   * Direct literal reveal keeps the canonical raw row current while every
   * mounted representation paints the same suffix. The reveal router is the
   * only caller and passes the opaque append proof minted for that suffix.
   * Verifying the proof keeps misuse impossible without a startsWith scan:
   * V8 can flatten the growing cons string and copy the whole message on every
   * reveal when code inspects its prefix.
   */
  function appendDirectAssistantLiteral(
    index: number,
    itemId: string,
    append: ProvenAppend,
    updatedAt: number,
    streamEnd: number | undefined,
  ): void {
    if (!Number.isInteger(index) || index < 0 || index >= items.length) {
      throw new RangeError(`direct assistant reveal index ${index} is outside the loaded window`);
    }
    const current = items[index];
    if (!current || current.id !== itemId) {
      throw new Error(`direct assistant reveal lost item ${itemId} at index ${index}`);
    }
    if (
      current.kind !== 'assistant_text' ||
      !matchesProvenAppend(append, current.summary, append.next)
    ) {
      throw new Error(`invalid direct assistant reveal for ${itemId}`);
    }
    if (itemBoxes.get(itemId) !== current) {
      throw new Error(`direct assistant reveal lost the canonical row box for ${itemId}`);
    }
    // Stamp first. If conflict tracking ever fails, the canonical row must
    // remain at the source the router still knows how to render.
    options.switchLoad().noteItemMutation(itemId);
    current.summary = append.next;
    searchRevision += 1;
    current.streamEnd = streamEnd;
    current.updatedAt = Math.max(updatedAt, current.updatedAt);
  }

  function rebuildItemIndexes(nextItems: Item[]): void {
    itemIndexById.clear();
    let windowed = 0;
    for (let index = 0; index < nextItems.length; index += 1) {
      const item = nextItems[index];
      itemIndexById.set(item.id, index);
      windowed += isWindowed(item);
    }
    windowedRows = windowed;
  }

  function disposeDroppedItemState(
    droppedItems: readonly Item[],
  ): void {
    if (droppedItems.length === 0) return;
    const errors: unknown[] = [];
    try {
      options.streamingReveal().disposeSmoothersForItems(droppedItems);
    } catch (error) {
      errors.push(error);
    }
    try {
      options.rowUiState().disposeItems(droppedItems);
    } catch (error) {
      errors.push(error);
    }
    if (errors.length > 0) {
      throw new AggregateError(errors, 'dropped timeline item disposal failed');
    }
  }

  /**
   * Complete an item-window commit before control returns to its caller.
   * `afterCommit` owns domain work that must see the newly installed window;
   * the enclosing withReconciledItems operation derives the reveal gate after
   * this finalizer, including when preparation or post-commit work throws.
   */
  function finalizeItemsCommit<T>(
    context: string,
    afterCommit: ((committed: T) => void) | undefined,
    committed: T,
    priorErrors: readonly unknown[] = NO_ERRORS,
  ): void {
    let errors: unknown[] | null =
      priorErrors.length > 0 ? [...priorErrors] : null;
    if (afterCommit) {
      try {
        afterCommit(committed);
      } catch (error) {
        (errors ??= []).push(error);
      }
    }
    if (errors) {
      throw new AggregateError(errors, `${context} finalization failed`);
    }
  }

  /** Set difference, for the callers that hand over a finished array. */
  function droppedItemsBetween(
    previous: readonly Item[],
    nextItems: readonly Item[],
  ): readonly Item[] {
    if (previous.length === 0) return NO_ITEMS;
    const keptIds = new Set<string>();
    for (const item of nextItems) keptIds.add(item.id);
    const dropped: Item[] = [];
    for (const item of previous) {
      if (!keptIds.has(item.id)) dropped.push(item);
    }
    return dropped;
  }

  /**
   * The window-replacement chokepoint. `droppedItems` must be exactly the
   * rows `nextItems` lost, which is why this is private: the two public
   * entry points below each derive it, so no caller can supply a pair
   * that disagrees (a short list leaks row UI state; a long one releases
   * state a surviving row still reads).
   */
  interface TimelineItemsCommitOptions {
    recordLiveReplacement?: boolean;
    afterCommit?: () => void;
  }

  /**
   * Wholesale installs come from pages, snapshots and caches, all built
   * from rows of this window's scope. A row parented elsewhere is refused
   * here too, so no install path can put a subagent child in the window.
   */
  function rowsInScope(nextItems: Item[]): Item[] {
    const scope = options.selection?.().scopeRootId ?? '';
    let admitted: Item[] | null = null;
    for (let index = 0; index < nextItems.length; index += 1) {
      const item = nextItems[index];
      if ((item.parentId ?? '') === scope) {
        admitted?.push(item);
        continue;
      }
      admitted ??= nextItems.slice(0, index);
    }
    if (admitted === null) return nextItems;
    reportFrontendDiagnostic(
      'timeline window: refused rows outside the window scope',
      `${nextItems.length - admitted.length} of ${nextItems.length} rows`,
    );
    return admitted;
  }

  function commitTimelineItems(
    nextItems: Item[],
    droppedItems: readonly Item[],
    commitOptions: TimelineItemsCommitOptions = {},
  ): boolean {
    return options.streamingReveal().withReconciledItems(rowsInScope(nextItems), (nextItems) => {
      const previous = items;
      reconcileItemReplacements(previous, nextItems);
      items = nextItems;
      const errors: unknown[] = [];
      if (commitOptions.recordLiveReplacement) {
        try {
          options.switchLoad().noteItemWindowReplacement(previous, nextItems);
        } catch (error) {
          errors.push(error);
        }
      }
      // Indexes first: the box sync drops a previous row only when
      // `itemIndexById` no longer knows it.
      rebuildItemIndexes(items);
      recomputeDiscardedIds(items);
      syncItemBoxes(previous, items);
      try {
        disposeDroppedItemState(droppedItems);
      } catch (error) {
        errors.push(error);
      }
      timelineRevision++;
      searchRevision += 1;
      // Unconditional: a wholesale replacement can drop an active row, land
      // one, or re-link a payload, and proving otherwise would cost the very
      // walk the revision exists to remove. These paths are rare (prune,
      // reconcile, revert, cache install, eviction) — one extra prune pass
      // is cheaper than the proof.
      rowUiRetentionRevision += 1;
      // Same reasoning, the other consumer: the per-item revision the
      // activity-run headers key on is fed by `writeItemAt`, which a
      // wholesale replacement does not go through. A replace can change
      // every summary-relevant field on rows whose run membership is
      // untouched (the cache paint reconciled by `SyncThreadWindow`), and
      // that is invisible to both of the header's per-run signals.
      try {
        options.activityRuns().noteWholesaleReplace();
      } catch (error) {
        errors.push(error);
      }
      try {
        options.rowsCommitted?.(nextItems);
      } catch (error) {
        errors.push(error);
      }
      finalizeItemsCommit(
        'timeline window replacement',
        commitOptions.afterCommit,
        undefined,
        errors,
      );
      return true;
    });
  }

  function replaceTimelineItems(
    nextItems: Item[],
    commitOptions: TimelineCommitOptions = {},
  ): boolean {
    if (items === nextItems) {
      if (commitOptions.afterCommit) {
        options.streamingReveal().withReconciledItems([], () => finalizeItemsCommit(
          'timeline window replacement',
          commitOptions.afterCommit,
          undefined,
        ));
      }
      return false;
    }
    return commitTimelineItems(
      nextItems,
      commitOptions.disposeDropped
        ? droppedItemsBetween(items, nextItems)
        : NO_ITEMS,
      {
        recordLiveReplacement: true,
        afterCommit: commitOptions.afterCommit,
      },
    );
  }

  /**
   * Install a cache/backend snapshot without reporting the snapshot's own
   * changes as mutations that raced it. Only the switch/load pipeline gets
   * this handle. Every external replacement uses replaceTimelineItems above.
   */
  function installTimelineItems(
    nextItems: Item[],
    commitOptions: TimelineCommitOptions = {},
  ): boolean {
    historyRevision++;
    if (items === nextItems) {
      if (commitOptions.afterCommit) {
        options.streamingReveal().withReconciledItems([], () => finalizeItemsCommit(
          'timeline window installation',
          commitOptions.afterCommit,
          undefined,
        ));
      }
      return false;
    }
    return commitTimelineItems(
      nextItems,
      commitOptions.disposeDropped
        ? droppedItemsBetween(items, nextItems)
        : NO_ITEMS,
      {
        afterCommit: commitOptions.afterCommit,
      },
    );
  }

  /**
   * Replace the window by dropping the rows `shouldDrop` selects. ONE
   * pass yields both the surviving array and the dropped rows, where
   * `replaceTimelineItems` has to diff the two arrays afterwards. Returns
   * the dropped rows in their previous order; a no-op drop leaves the
   * window untouched, so it costs no revision bump.
   */
  function dropTimelineItems(
    shouldDrop: (item: Item) => boolean,
  ): Item[] {
    const kept: Item[] = [];
    const dropped: Item[] = [];
    for (const item of items) {
      if (shouldDrop(item)) dropped.push(item);
      else kept.push(item);
    }
    if (dropped.length === 0) return dropped;
    commitTimelineItems(kept, dropped, {
      recordLiveReplacement: true,
    });
    return dropped;
  }

  /** Commit the merge. */
  function commitUpsertResult(
    next: ApplyItemUpsertsToWindowResult,
    afterCommit: (committed: ApplyItemUpsertsToWindowResult) => void,
  ): void {
    const streamingReveal = options.streamingReveal();
    const errors: unknown[] = [];
    let textChanged = next.structureChanged;
    for (const changed of next.changedItems) {
      const previousIndex = itemIndexById.get(changed.id);
      if (previousIndex === undefined || items[previousIndex].summary !== changed.summary) textChanged = true;
      if (previousIndex !== undefined) {
        try {
          streamingReveal.reconcileItemWrite(items[previousIndex], changed);
        } catch (error) {
          errors.push(error);
        }
      }
    }
    if (errors.length > 0) {
      throw new AggregateError(errors, 'timeline item upsert reconciliation failed');
    }
    // Loops below walk `committed`, not `items`: every read of the
    // `$state.raw` binding is a signal read.
    const previousItems = items;
    const committed = next.items;
    if (committed === previousItems) {
      for (const write of next.rowWrites) committed[write.index] = write.item;
    } else {
      items = committed;
    }
    let notificationChanged = false;
    for (const write of next.rowWrites) {
      windowedRows += isWindowed(write.item) - isWindowed(write.previous);
      if (write.item.kind === 'notification' || write.previous.kind === 'notification') {
        notificationChanged = true;
      }
    }
    for (const item of next.appendedItems) {
      windowedRows += isWindowed(item);
      if (item.kind === 'notification') notificationChanged = true;
    }
    if (notificationChanged) recomputeDiscardedIds(committed);
    try {
      options.switchLoad().noteItemMutations(next.changedItems);
    } catch (error) {
      errors.push(error);
    }
    try {
      // Only entries from `reindexFrom` moved.
      for (let index = next.reindexFrom; index < committed.length; index += 1) {
        itemIndexById.set(committed[index].id, index);
      }
    } catch (error) {
      errors.push(error);
    }
    for (const item of next.changedItems) {
      try {
        itemBoxes.set(item.id, item);
      } catch (error) {
        errors.push(error);
      }
    }
    try {
      options.rowsCommitted?.(next.changedItems);
    } catch (error) {
      errors.push(error);
    }
    if (next.structureChanged) timelineRevision++;
    if (textChanged) searchRevision += 1;
    if (next.rowUiRetentionChanged) rowUiRetentionRevision += 1;
    for (const id of next.summaryFieldsChangedIds) {
      try {
        options.activityRuns().noteMemberContentChanged(id);
      } catch (error) {
        errors.push(error);
      }
    }
    finalizeItemsCommit('timeline item upsert', afterCommit, next, errors);
  }

  return {
    /**
     * The loaded window. Reading it inside a `$derived`/`$effect` tracks the
     * array signal, which fires on replacement only — a single-row write is
     * silent here and loud at that row's box.
     */
    getItems,
    getItemById,
    /**
     * The id→index map itself, not a lookup wrapper: the streaming apply
     * path reads it per row per batch and the reveal router per frame.
     */
    itemIndexById,
    get historyRevision() { return historyRevision; },
    /** Advances whenever loaded rows' searchable text may have changed. */
    get searchRevision() { return searchRevision; },
    /**
     * Count events that change the transcript's searchable text into
     * `searchRevision`, held rows or not, until the returned stop runs.
     */
    watchSearchableEvents(): () => void {
      searchWatchers += 1;
      let watching = true;
      return () => {
        if (!watching) return;
        watching = false;
        searchWatchers -= 1;
      };
    },
    /** A searchable event reached this window's thread or scope. */
    noteSearchableEvent(): void {
      if (searchWatchers > 0) searchRevision += 1;
    },
    get timelineRevision() {
      return timelineRevision;
    },
    get discardedItemIds() {
      return discardedIds;
    },
    get rowUiRetentionRevision() {
      return rowUiRetentionRevision;
    },
    /** Rows of the window its selection pages; see `windowedRows`. */
    windowedRowCount: () => windowedRows,
    writeItemAt,
    appendDirectAssistantLiteral,
    replaceTimelineItems,
    installTimelineItems,
    dropTimelineItems,
    commitUpsertResult,
  };
}
