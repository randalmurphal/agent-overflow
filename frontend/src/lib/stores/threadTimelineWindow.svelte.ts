import { compareTimelinePositions } from '../utils/timelinePosition';
import { threadBackend } from '../transport/entityIndex';
import { isWindowedTimelineRow } from '../utils/timelineSelection';
import { tick } from 'svelte';
import type { Item, Thread } from '../types/models';
import type { TimelineSelection, PagedItems } from '../../../bindings/agent-overflow/internal/store/models';
import type { TimelineCommitOptions } from './threadItemWindow.svelte';
import type { ThreadItemSnapshot } from './threadItemCache';
import {
  GetThreadItem,
  ListItemsAfterCursor,
  ListItemsBeforeCursor,
  ListThreadSliceAround,
} from './bindings';
import { addErrorToast, addToast } from './toast.svelte';
import {
  cursorFromItem,
  cursorsAfterItemUpserts,
  cursorIsValid,
  itemsForThread,
  itemWithinLoadedWindow,
  mergeItemsById,
  mergeMissingItemsById,
  reconcileItemWindow,
  type TimelineCursorLike,
} from './threadItems';
import { getActiveTurn } from './threadStatuses.svelte';
import { groupActivityRunSpans } from '../utils/activityRunSpans';
import type { ThreadActivityRuns } from './threadActivityRuns.svelte';
import {
  ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS,
  ACTIVE_TIMELINE_WINDOW_MAX_ITEMS,
  ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS,
  LOAD_OLDER_ITEM_BUDGET,
  loadOlderResult,
  SLICE_AROUND_ITEM_BUDGET,
  timelinePageShape,
  type LoadOlderResult,
  type LoadUntilItemResult,
  type PaneScrollController,
} from './threadPaneShared';

export interface ThreadTimelineWindowOptions {
  /** Current item window, sorted by (turnIndex, itemIndex). Re-read per call. */
  getItems(): Item[];
  replaceTimelineItems(next: Item[], options?: TimelineCommitOptions): void;
  installTimelineItems(next: Item[], options?: TimelineCommitOptions): void;
  getThread(): Thread | null;
  selection?(): TimelineSelection;
  /**
   * Rows of the loaded window the selection pages, maintained by the
   * pane's commit chokepoints (`threadItemWindow.windowedRowCount`).
   */
  windowedRowCount(): number;
  /** Pane switch generation — captured at load start, compared after awaits. */
  getSwitchGeneration(): number;
  /** Registered pane scroll controller (or null). applyPrunedWindow queries its retention guard. */
  getScrollController(): PaneScrollController | null;
  /**
   * The pane's activity-run registry. Read per call: it is constructed
   * after this factory, so the option is an arrow, not a reference.
   *
   * The window owns where a cut's edges land; the registry owns what a
   * run still counts once they have. Neither can decide alone — an edge
   * inside a run is legal only if the run can record the members past it
   * (see `snapCutEdgesOffRuns`).
   */
  activityRuns(): ThreadActivityRuns;
  /** Schedule an authoritative refresh when live tail arrivals raced an in-flight tail load. */
  onMissedLiveTail?(): void;
}

/**
 * Windowed-history / paging machinery for a thread pane's timeline: the
 * loaded window's cursors and flags, the prune paths, and the four load
 * methods (`loadOlder`, `loadNewer`, `loadRecentTail`, `loadUntilItem`).
 * The pane data layer stays the sole mutator of `items` — this factory
 * reads/replaces the window through `options.getItems()` /
 * `options.replaceTimelineItems()`, so item-array assignment still
 * happens inside the pane's own reactive scope.
 */
export interface ThreadTimelineWindow {
  /**
   * Inclusive floor of the loaded history window. Consumers use this
   * to render "Load older messages" and, in scroll-to-item flows, to
   * decide whether a target coordinate is already in view.
   */
  readonly oldestLoadedCursor: TimelineCursorLike | null;
  readonly newestLoadedCursor: TimelineCursorLike | null;
  readonly oldestLoadedTurnIndex: number | null;
  readonly newestLoadedTurnIndex: number | null;
  readonly hasMoreHistory: boolean;
  readonly hasMoreNewer: boolean;
  readonly hasDeferredRecentWindowPrune: boolean;
  readonly loadingOlder: boolean;
  readonly loadingNewer: boolean;
  /** The last page at the edge failed or left it where it was, and the edge has not moved since. */
  readonly olderStalled: boolean;
  readonly newerStalled: boolean;
  /** Apply `switchThread`'s single initial paged load (cache-miss path). */
  applyInitialSlice(paged: PagedItems, threadID: string): void;
  /** Refresh cursors + hasMore flags from a paged response against the current window. Also used directly by `refreshFromBackend`. */
  applyWindowMetadataFromPaged(paged: PagedItems): void;
  /** Cache-hit branch of `installCacheOrFreshState`: cursor/flag bookkeeping only — `replaceTimelineItems` + fold restore stay pane-side. */
  installFromSnapshot(cached: ThreadItemSnapshot): void;
  /** Fresh-thread branch of `installCacheOrFreshState`, and `clear()`. Never resets the edge generations (monotonic for the pane's lifetime). */
  resetForFreshThread(): void;
  /** `runParallelLoad`'s load-items error branch: window nulls only, no loading-flag or prune-pending touch. */
  resetAfterLoadError(): void;
  invalidatePendingReads(): void;
  /**
   * Pin the window a snapshot read describes. The returned check is false
   * while a page load is in flight and once the window stops being that
   * one: a page load started or landed (jump, restore, load older/newer),
   * a snapshot page was installed, a cut or a run-member mount reshaped
   * it, or pending reads were invalidated. Live row mutations leave it
   * true; a snapshot reconciles those itself. A read whose check fails
   * must not apply its page: it reads again against the current window.
   */
  observeWindow(): () => boolean;
  /** Streaming upsert dropped newer items above the window: re-arm the "load newer" affordance. */
  noteDroppedNewerItems(): void;
  noteDroppedOlderItems(): void;
  applyConversationCut(
    boundaryWasLoaded: boolean,
    cut?: { turnIndex: number; keptAnchorTurnItemIds: ReadonlySet<string> },
  ): void;
  /** Mount an authoritative member page, extending the held run at either edge. */
  mountActivityRunMembers(rows: readonly Item[], dropIds: ReadonlySet<string>): void;
  /** Follow repositioned anchors and rows past a held edge, retaining the capped floor. */
  refreshCursorsAfterUpserts(changedItems: readonly Item[], previousItems: readonly Item[]): void;
  /**
   * Streaming-path window cut. Over `ACTIVE_TIMELINE_WINDOW_MAX_ITEMS`
   * top-level rows it keeps `ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS` around
   * the visible rows (the newest rows when holding the bottom) and marks
   * whichever edge it dropped as loadable again. Never drops a visible
   * row: such a cut is deferred, at any count.
   */
  pruneToRecentWindowIfNeeded(): void;
  retryDeferredRecentWindowPrune(): void;
  /**
   * `settleTurn`'s prune entry: records the prune as pending for the
   * quiet scheduler when a mounted timeline can avoid the structural
   * reconciliation during activity, and applies it immediately otherwise.
   */
  settleRecentWindowPrune(): void;
  loadOlder(): Promise<LoadOlderResult>;
  /**
   * `live` is the asking navigation's lifetime: once it answers false the
   * load commits nothing (no slice, no run members) and is `superseded`.
   */
  loadUntilItem(itemID: string, live?: () => boolean): Promise<LoadUntilItemResult>;
  /**
   * Drop the paging claims of a `loadUntilItem` whose navigation ended
   * (`live` false) or was superseded, without waiting for its request to
   * settle. A newer navigation's or pager's claim is left alone. The
   * timeline calls it whenever a navigation ends.
   */
  releaseEndedNavigation(): void;
  loadNewer(): Promise<LoadOlderResult>;
  loadRecentTail(): Promise<boolean>;
}

interface PrunedWindow {
  items: Item[];
  oldestCursor: TimelineCursorLike | null;
  newestCursor: TimelineCursorLike | null;
  droppedHead: boolean;
  droppedTail: boolean;
}

type PrunedWindowApplyResult = 'applied' | 'deferred';

/**
 * The window edges a page load changes, each at the generation the load
 * claimed it at; `null` for an edge the load leaves alone.
 */
interface EdgeClaim {
  older: number | null;
  newer: number | null;
}

/**
 * Which side of the visible rows a cut spends its buffer on. `oldest`
 * (load-older) keeps the head so a page the reader just asked for is
 * never dropped by the cut that follows it; `newest` (load-newer, and the
 * bottom-held streaming tail) keeps the tail for the same reason;
 * `centered` (streaming cut under a reader who is up in history) buffers
 * both sides and drops the live tail, which `hasMoreNewer` then offers
 * back through load-newer and jump-to-latest.
 */
type WindowCutPolicy = 'oldest' | 'newest' | 'centered';

function cloneCursor(
  cursor: TimelineCursorLike | null | undefined,
): TimelineCursorLike | null {
  return cursorIsValid(cursor)
    ? {
        turnIndex: cursor.turnIndex,
        itemIndex: cursor.itemIndex,
        itemId: cursor.itemId ?? '',
      }
    : null;
}

// Same position on the full cursor: item-level movement within one turn
// counts as movement.
function sameCursor(a: TimelineCursorLike | null, b: TimelineCursorLike | null): boolean {
  return a === null || b === null ? a === b : compareTimelinePositions(a, b) === 0;
}

function cursorForBinding(cursor: TimelineCursorLike): {
  turnIndex: number;
  itemIndex: number;
  itemId: string;
} {
  return {
    turnIndex: cursor.turnIndex,
    itemIndex: cursor.itemIndex,
    itemId: cursor.itemId ?? '',
  };
}

function oldestCursorFromItems(
  nextItems: readonly Item[],
): TimelineCursorLike | null {
  return nextItems.length === 0 ? null : cursorFromItem(nextItems[0]);
}

function newestCursorFromItems(
  nextItems: readonly Item[],
): TimelineCursorLike | null {
  return nextItems.length === 0
    ? null
    : cursorFromItem(nextItems[nextItems.length - 1]);
}

function firstCursorAtTurn(
  nextItems: readonly Item[],
  turnIndex: number,
): TimelineCursorLike | null {
  const item = nextItems.find(
    (candidate) => candidate.turnIndex === turnIndex,
  );
  return item ? cursorFromItem(item) : null;
}

function lastCursorAtTurn(
  nextItems: readonly Item[],
  turnIndex: number,
): TimelineCursorLike | null {
  for (let index = nextItems.length - 1; index >= 0; index -= 1) {
    const item = nextItems[index];
    if (item.turnIndex === turnIndex) return cursorFromItem(item);
  }
  return null;
}

function pagedOldestCursor(
  paged: PagedItems,
  fallbackItems: readonly Item[],
): TimelineCursorLike | null {
  const explicit = (
    paged as PagedItems & { oldestCursor?: TimelineCursorLike }
  ).oldestCursor;
  const cloned = cloneCursor(explicit);
  if (cloned) return cloned;
  const turnIndex = (paged as PagedItems & { oldestTurnIndex?: number })
    .oldestTurnIndex;
  if (turnIndex !== undefined && turnIndex >= 0) {
    return (
      firstCursorAtTurn(fallbackItems, turnIndex) ?? {
        turnIndex,
        itemIndex: 0,
        itemId: '',
      }
    );
  }
  return oldestCursorFromItems(fallbackItems);
}

function pagedNewestCursor(
  paged: PagedItems,
  fallbackItems: readonly Item[],
): TimelineCursorLike | null {
  const explicit = (
    paged as PagedItems & { newestCursor?: TimelineCursorLike }
  ).newestCursor;
  const cloned = cloneCursor(explicit);
  if (cloned) return cloned;
  const turnIndex = (paged as PagedItems & { newestTurnIndex?: number })
    .newestTurnIndex;
  if (turnIndex !== undefined && turnIndex >= 0) {
    return (
      lastCursorAtTurn(fallbackItems, turnIndex) ?? {
        turnIndex,
        itemIndex: Number.MAX_SAFE_INTEGER,
        itemId: '',
      }
    );
  }
  return newestCursorFromItems(fallbackItems);
}

function pagedHasMoreOlder(paged: PagedItems): boolean {
  return (
    (paged as PagedItems & { hasMoreOlder?: boolean }).hasMoreOlder ??
    paged.hasMore ??
    false
  );
}

function pagedHasMoreNewer(paged: PagedItems): boolean {
  return (
    (paged as PagedItems & { hasMoreNewer?: boolean }).hasMoreNewer ?? false
  );
}

export function createThreadTimelineWindow(
  options: ThreadTimelineWindowOptions,
): ThreadTimelineWindow {
  /**
   * Windowed-history state. The pane holds a contiguous tail of the
   * thread's items (~50 items on initial load); older history loads
   * on demand via `loadOlder()` or `loadUntilItem()`.
   *
   *  - `oldestLoadedCursor` / `newestLoadedCursor` are the inclusive
   *    item-coordinate bounds of the single contiguous logical window.
   *    The turn-index fields are compatibility projections for tests and
   *    existing consumers; they are not used as memory boundaries.
   *  - `hasMoreHistory` drives the "Load older" button's visibility.
   *  - `hasMoreNewer` drives the bottom "newer messages" gap.
   *  - loading flags disable the matching controls while a fetch is in flight.
   *
   * Upsert events whose item coordinates fall below the window floor
   * are silently dropped — the canonical copy lives in SQLite and will
   * be pulled in the next time the user loads older history. See
   * `upsertItem` below.
   */
  let oldestLoadedCursor: TimelineCursorLike | null = $state.raw(null);
  let newestLoadedCursor: TimelineCursorLike | null = $state.raw(null);
  let oldestLoadedTurnIndex: number | null = $state(null);
  let newestLoadedTurnIndex: number | null = $state(null);
  let hasMoreHistory: boolean = $state(false);
  let hasMoreNewer: boolean = $state(false);
  let recentWindowPrunePending: boolean = $state(false);
  /** The claim (`EdgeClaim.older` / `.newer`) of the load holding each edge. */
  let loadingOlder = $state<number | null>(null);
  let loadingNewer = $state<number | null>(null);
  /** Bumped on live refusals past the ceiling; prevents final `loadNewer` / `loadRecentTail` from dropping a newer reply. */
  let refusedNewerVersion = 0;
  /** Bumped on live upserts or ceiling refusals; triggers authoritative catch-up if live traffic raced `loadRecentTail`. */
  let tailLiveVersion = 0;

  function readStale(
    threadId: string,
    ownership: ReturnType<typeof threadBackend>,
    gen: number,
    claim: EdgeClaim,
  ): boolean {
    return gen !== options.getSwitchGeneration() || threadBackend(threadId) !== ownership || !claimHolds(claim);
  }

  /**
   * Per edge: the last page asked at it failed or left it where it was,
   * and the edge has not moved since. A page sets it when it lands or
   * fails with its edge still at the cursor it asked from, so a stalled
   * edge always has a cursor. Every cursor write that
   * changes the edge (`setLoadedCursors`, a reset's null cursors among
   * them), a replacement of the window and a conversation revert clear
   * it; a load starting does not, so a retry that fails again leaves it
   * set. Automatic paging (auto-load, the viewport fill) skips a stalled
   * edge; the explicit buttons still load it.
   */
  let olderStalled = $state(false);
  let newerStalled = $state(false);

  /**
   * One generation per edge of the loaded window. A page load claims the
   * edges it changes (`claimEdges`): `loadOlder` the older edge,
   * `loadNewer` the newer edge, a navigation and the recent tail both,
   * since they replace the window. An edge moves when a load claims it
   * and when a cut or a replacement drops it (`moveEdges`); a page whose
   * claimed edge moved no longer attaches to the window and is refused.
   * A page at one edge never refuses a page at the other: each extends
   * the window it was asked from, so both can be in flight at once.
   * `switchGeneration` covers thread swaps. Both counters stay monotonic
   * for the pane's lifetime, so a claim also names its load to the
   * loading flags.
   */
  let olderEdgeGeneration = 0;
  let newerEdgeGeneration = 0;
  /**
   * Moves whenever the loaded window stops being the one a snapshot read
   * pinned through `observeWindow`: a page load starts or lands, a cut or
   * a member mount reshapes the window, or reads are invalidated. Live row
   * mutations never move it; a snapshot reconciles those against its page.
   */
  let windowVersion = 0;

  /**
   * The `loadUntilItem` holding both paging edges. Its claims go as soon as
   * its lifetime ends, so the window pages again while its request is still
   * out; the edge and `live` guards still refuse its answer.
   */
  let navigationClaim: { claim: EdgeClaim; live: () => boolean } | null = null;

  function releaseEndedNavigation(): void {
    const navigation = navigationClaim;
    if (!navigation || (claimHolds(navigation.claim) && navigation.live())) return;
    navigationClaim = null;
    if (loadingOlder === navigation.claim.older) loadingOlder = null;
    if (loadingNewer === navigation.claim.newer) loadingNewer = null;
  }

  /** A page load claims the edges it changes and the window it reads against. */
  function claimEdges(older: boolean, newer: boolean): EdgeClaim {
    windowVersion++;
    return {
      older: older ? ++olderEdgeGeneration : null,
      newer: newer ? ++newerEdgeGeneration : null,
    };
  }

  /** Whether every edge `claim` holds is still where its load claimed it. */
  function claimHolds(claim: EdgeClaim): boolean {
    return (claim.older === null || claim.older === olderEdgeGeneration)
      && (claim.newer === null || claim.newer === newerEdgeGeneration);
  }

  /** A cut or a replacement dropped these edges: a page claiming one no longer attaches. */
  function moveEdges(older: boolean, newer: boolean): void {
    if (older) olderEdgeGeneration++;
    if (newer) newerEdgeGeneration++;
  }

  function observeWindow(): () => boolean {
    const version = windowVersion;
    return () => windowVersion === version && loadingOlder === null && loadingNewer === null;
  }

  // The only writer of the edge cursors. An edge whose cursor changes is
  // no longer the one its last page went nowhere from.
  function setLoadedCursors(
    oldest: TimelineCursorLike | null,
    newest: TimelineCursorLike | null,
  ): void {
    const nextOldest = cloneCursor(oldest);
    const nextNewest = cloneCursor(newest);
    if (!sameCursor(oldestLoadedCursor, nextOldest)) olderStalled = false;
    if (!sameCursor(newestLoadedCursor, nextNewest)) newerStalled = false;
    oldestLoadedCursor = nextOldest;
    newestLoadedCursor = nextNewest;
    oldestLoadedTurnIndex = oldestLoadedCursor?.turnIndex ?? null;
    newestLoadedTurnIndex = newestLoadedCursor?.turnIndex ?? null;
  }

  // The window was replaced or the conversation rewritten: no edge is the
  // one a page went nowhere from, even where a cursor kept its value.
  function clearStalledEdges(): void {
    olderStalled = false;
    newerStalled = false;
  }

  // A page asked from `from` ended, landed or failed, and went nowhere if
  // its edge is still there. A live upsert can move an edge while its page
  // is out without refusing the page; an edge that is no longer at `from`
  // is not the one the page asked about.
  function stallOlderIfStillAt(from: TimelineCursorLike): void {
    if (sameCursor(from, oldestLoadedCursor)) olderStalled = true;
  }

  function stallNewerIfStillAt(from: TimelineCursorLike): void {
    if (sameCursor(from, newestLoadedCursor)) newerStalled = true;
  }

  /**
   * Refresh cursors + hasMore flags from a paged response against the
   * current window. `nextItems` is always read fresh via
   * `options.getItems()` — every call site invokes this immediately after
   * a `replaceTimelineItems`, so the pane's live window is the right
   * fallback source for turn-index-only paged responses.
   */
  function applyWindowMetadataFromPaged(paged: PagedItems): void {
    windowVersion++;
    clearStalledEdges();
    const nextItems = options.getItems();
    setLoadedCursors(
      pagedOldestCursor(paged, nextItems),
      pagedNewestCursor(paged, nextItems),
    );
    hasMoreHistory = pagedHasMoreOlder(paged);
    hasMoreNewer = pagedHasMoreNewer(paged);
    // The page's run stubs describe the members it did NOT ship, against
    // the span it did. Folded here, after the rows are installed, so the
    // records are compared with the window the pane actually holds.
    // Authoritative replacement: runs absent from this page's stubs leave
    // the registry and any pre-replacement member fetch is invalidated.
    options.activityRuns().syncRunSpans(nextItems, paged.runs, undefined, { authoritative: true });
  }

  /**
   * Whether a row counts toward the window caps. A window holds only rows
   * of its own scope (`threadItemWindow` refuses the rest), so this
   * excludes just the rows the timeline never renders as their own entry
   * (`isWindowedTimelineRow`).
   */
  const includes = (item: Item) => isWindowedTimelineRow(item, options.selection?.());

  function topLevelCount(items: readonly Item[]): number {
    let count = 0;
    for (const item of items) {
      if (includes(item)) count += 1;
    }
    return count;
  }

  /** Keep the rows inside `[oldest, newest]`. */
  function cutWindowToRange(
    sourceItems: readonly Item[],
    oldest: TimelineCursorLike,
    newest: TimelineCursorLike,
  ): Item[] {
    return sourceItems.filter((item) =>
      compareTimelinePositions(item, oldest) >= 0 && compareTimelinePositions(item, newest) <= 0);
  }

  /**
   * Top-level index range `[first, last]` of the rows the viewport shows.
   * Null when the reader holds the bottom or no visible row is in the
   * window.
   */
  function visibleTopLevelRange(
    sourceItems: readonly Item[],
    topLevel: readonly Item[],
  ): { first: number; last: number } | null {
    const visible = options.getScrollController()?.visibleTimelineItemIds?.() ?? null;
    if (!visible || visible.size === 0) return null;
    let oldest: TimelineCursorLike | null = null;
    let newest: TimelineCursorLike | null = null;
    for (const item of sourceItems) {
      if (!visible.has(item.id)) continue;
      if (!oldest || compareTimelinePositions(item, oldest) < 0) oldest = cursorFromItem(item);
      if (!newest || compareTimelinePositions(item, newest) > 0) newest = cursorFromItem(item);
    }
    if (!oldest || !newest) return null;
    let first = -1;
    let last = -1;
    for (let index = 0; index < topLevel.length; index += 1) {
      const item = topLevel[index];
      if (first < 0 && compareTimelinePositions(item, oldest) >= 0) first = index;
      if (compareTimelinePositions(item, newest) <= 0) last = index;
      else break;
    }
    if (first < 0 || last < first) return null;
    return { first, last };
  }

  /**
   * Move a chosen cut edge off the inside of an activity run, where that
   * is free.
   *
   * A run is one held object: the pane holds its loaded members as rows
   * and everything else as counts on its record
   * (docs/architecture/timeline-window-pages.md §6). Where the edges may
   * land follows from what a record can say:
   *
   *  - OLDER edge inside a run: allowed and unchanged. The members before
   *    it are shed — narrow copies on the record, which is exactly the
   *    shape §6 defines, contiguous with the surviving span's older side
   *    — so the run keeps counting them and the header stays right.
   *  - NEWER edge inside a run: a record cannot record members past its
   *    span, so this edge is moved off the run: inward to the run's first
   *    row when no visible row sits inside (`first >= minEnd && first > start`),
   *    or outward past the run's last row when pulling inward would evict a
   *    visible member (e.g. a visible completed command followed by its
   *    suppressed trailing bell).
   *
   * Runs fully outside the kept range need nothing here: they leave with
   * their rows and `activityRuns.applyWindowCut` drops their records in
   * the same commit.
   */
  function snapCutEdgesOffRuns(
    topLevel: readonly Item[],
    start: number,
    end: number,
    minEnd: number,
  ): { start: number; end: number } {
    const spans = groupActivityRunSpans(topLevel, includes);
    if (spans.length === 0) return { start, end };
    const indexById = new Map<string, number>();
    for (let index = 0; index < topLevel.length; index += 1) {
      indexById.set(topLevel[index].id, index);
    }
    let nextEnd = end;
    for (const span of spans) {
      const first = indexById.get(span.firstItemId);
      const last = indexById.get(span.lastItemId);
      if (first === undefined || last === undefined) continue;
      if (nextEnd > first && nextEnd <= last && first > start) {
        nextEnd = first >= minEnd ? first : last + 1;
      }
    }
    return { start, end: Math.min(topLevel.length, nextEnd) };
  }

  /**
   * The window cut. Keeps `targetCount` top-level rows: the visible range
   * whole, plus buffer placed by `policy`. A visible range wider than the
   * target is kept in full. Reports which edges were dropped so the
   * commit can mark them loadable again.
   *
   * The newer edge is then moved off the inside of an activity run
   * (`snapCutEdgesOffRuns`), pulling inward where that drops no visible row
   * or expanding outward to keep a visible run whole. Both the returned item
   * slice and cursors derive from the exact same final `[start, end)` range.
   */
  function keepWindowNearReader(
    sourceItems: readonly Item[],
    targetCount: number,
    policy: WindowCutPolicy,
  ): PrunedWindow {
    const topLevel = sourceItems.filter(
      includes,
    );
    const length = topLevel.length;
    const unchanged = (): PrunedWindow => ({
      items: sourceItems as Item[],
      oldestCursor: oldestCursorFromItems(sourceItems),
      newestCursor: newestCursorFromItems(sourceItems),
      droppedHead: false,
      droppedTail: false,
    });
    if (length <= targetCount) return unchanged();
    const visible = visibleTopLevelRange(sourceItems, topLevel);
    let start: number;
    let end: number;
    if (!visible) {
      start = policy === 'oldest' ? 0 : length - targetCount;
      end = start + targetCount;
    } else if (policy === 'oldest') {
      start = 0;
      end = Math.max(visible.last + 1, targetCount);
    } else if (policy === 'newest') {
      end = length;
      start = Math.min(visible.first, length - targetCount);
    } else {
      const extra = Math.max(0, targetCount - (visible.last - visible.first + 1));
      const above = Math.floor(extra / 2);
      start = visible.first - above;
      end = visible.last + 1 + (extra - above);
      if (start < 0) {
        end -= start;
        start = 0;
      }
      if (end > length) {
        start -= end - length;
        end = length;
      }
    }
    start = Math.max(0, start);
    end = Math.min(length, end);
    const minEnd = visible ? visible.last + 1 : 0;
    const snapped = snapCutEdgesOffRuns(topLevel, start, end, minEnd);
    start = Math.max(0, snapped.start);
    end = Math.min(length, snapped.end);
    if (start === 0 && end === length) return unchanged();
    const oldestKeep = cursorFromItem(topLevel[start]);
    const newestKeep = cursorFromItem(topLevel[end - 1]);
    return {
      items: cutWindowToRange(sourceItems, oldestKeep, newestKeep),
      oldestCursor: oldestKeep,
      newestCursor: newestKeep,
      droppedHead: start > 0,
      droppedTail: end < length,
    };
  }

  function pruneToRecentWindowIfNeeded(): void {
    const loadedTopLevel = options.windowedRowCount();
    if (loadedTopLevel <= ACTIVE_TIMELINE_WINDOW_MAX_ITEMS) return;
    const thread = options.getThread();
    const activeTurn = thread !== null ? getActiveTurn(thread.id) : null;
    const exceedsHardCeiling =
      loadedTopLevel > ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS;
    // A large keyed reconciliation is avoidable main-thread work while a
    // turn is active. Defer it until the count passes the ceiling. Paint
    // correctness does not depend on this timing: the cut keeps every
    // visible row, and the virtualizer's stable row plane preserves
    // surviving rows. The debt is recorded so the quiet scheduler's
    // retry keeps standing off a turn that started while the cut waited,
    // and later append-path calls short-circuit on the pending flag
    // instead of re-slicing the window.
    if (!exceedsHardCeiling && activeTurn) {
      recentWindowPrunePending = true;
      return;
    }
    if (recentWindowPrunePending && !exceedsHardCeiling) return;
    const next = keepWindowNearReader(
      options.getItems(),
      ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS,
      'centered',
    );
    recentWindowPrunePending = applyPrunedWindow(next) === 'deferred';
  }

  // Shared window swap used by every cut: replace items and cursors, and
  // mark a dropped edge loadable again. The pane's replacement chokepoint
  // synchronizes the reveal gate as part of the commit, so callers cannot
  // omit it. A cut moves the edges it drops, so a page in flight at a
  // dropped edge no longer attaches to the window and is refused; a page
  // at an edge the cut kept still lands.
  function commitWindow(
    next: PrunedWindow,
    afterCommit?: () => void,
  ): void {
    windowVersion++;
    moveEdges(next.droppedHead, next.droppedTail);
    // Before the swap: a shed row keeps narrow copies of fields that only
    // exist while the `Item` does (§6), so the records have to see both
    // windows while the outgoing rows are still in hand.
    options.activityRuns().applyWindowCut(
      options.getItems(),
      next.items,
      { oldest: oldestLoadedCursor, newest: newestLoadedCursor },
    );
    options.replaceTimelineItems(next.items, {
      disposeDropped: true,
      afterCommit: () => {
        setLoadedCursors(next.oldestCursor, next.newestCursor);
        if (next.droppedHead) hasMoreHistory = true;
        if (next.droppedTail) hasMoreNewer = true;
        options.activityRuns().syncRunSpans(options.getItems());
        afterCommit?.();
      },
    });
  }

  // Streaming / settle cut. The cut keeps the visible rows by
  // construction; the anchor guard is the check that it did, and a cut
  // that would still drop the row under the reader is deferred, never
  // forced.
  function applyPrunedWindow(next: PrunedWindow): PrunedWindowApplyResult {
    if (next.items.length === options.getItems().length) return 'applied';
    const keptItemIds = new Set(next.items.map((item) => item.id));
    const guard = options.getScrollController()?.canPreserveTimelineWindow;
    const safe = !guard || guard((itemId) => keptItemIds.has(itemId));
    if (!safe) return 'deferred';
    commitWindow(next);
    return 'applied';
  }

  /**
   * Apply a paged-load result to pane state. Used by `switchThread`'s
   * single initial load. Items merge additively — anything already
   * present (from cache or streamed events that landed mid-load)
   * keeps its current reference; missing rows are added and the
   * array is re-sorted by (turnIndex, itemIndex). Cursors
   * (`oldestLoadedTurnIndex` / `hasMoreHistory`) are taken straight
   * from the load — there is no second phase whose wider window
   * would need to be preserved.
   */
  function applyInitialSlice(paged: PagedItems, threadID: string): void {
    const incoming = itemsForThread((paged.items ?? []) as Item[], threadID);
    const nextItems = mergeMissingItemsById(incoming, options.getItems());
    options.installTimelineItems(nextItems, {
      disposeDropped: true,
      afterCommit: () => applyWindowMetadataFromPaged(paged),
    });
  }

  /**
   * Cache-hit branch of `installCacheOrFreshState`: cursor/flag
   * bookkeeping only. `replaceTimelineItems(cached.items)` stays
   * pane-side; this method owns only the window bookkeeping.
   */
  function installFromSnapshot(cached: ThreadItemSnapshot): void {
    windowVersion++;
    setLoadedCursors(
      cached.oldestLoadedCursor ?? oldestCursorFromItems(cached.items),
      cached.newestLoadedCursor ?? newestCursorFromItems(cached.items),
    );
    if (!oldestLoadedCursor && cached.oldestLoadedTurnIndex != null) {
      oldestLoadedTurnIndex = cached.oldestLoadedTurnIndex;
    }
    if (!newestLoadedCursor && cached.newestLoadedTurnIndex != null) {
      newestLoadedTurnIndex = cached.newestLoadedTurnIndex;
    }
    hasMoreHistory = cached.hasMoreHistory;
    hasMoreNewer = cached.hasMoreNewer;
    recentWindowPrunePending = false;
    loadingOlder = null;
    loadingNewer = null;
    navigationClaim = null;
    clearStalledEdges();
  }

  /**
   * Fresh-thread branch of `installCacheOrFreshState`, and `clear()`.
   * A null floor disables the upsert floor check until the backend
   * tells us otherwise — between thread clear and the initial-slice
   * response any streamed upserts are already ours to append normally.
   * The edge generations are NOT reset here — see their declaration
   * above, they stay monotonic for the pane's lifetime.
   */
  function resetForFreshThread(): void {
    windowVersion++;
    setLoadedCursors(null, null);
    hasMoreHistory = false;
    hasMoreNewer = false;
    recentWindowPrunePending = false;
    loadingOlder = null;
    loadingNewer = null;
    navigationClaim = null;
  }

  /**
   * `runParallelLoad`'s load-items error branch: window nulls only.
   * Loading flags and `recentWindowPrunePending` are untouched to match
   * current behavior exactly.
   */
  function resetAfterLoadError(): void {
    windowVersion++;
    setLoadedCursors(null, null);
    hasMoreHistory = false;
    hasMoreNewer = false;
  }

  function applyConversationCut(
    boundaryWasLoaded: boolean,
    cut?: { turnIndex: number; keptAnchorTurnItemIds: ReadonlySet<string> },
  ): void {
    // A rewrite of the conversation: no page in flight attaches to it,
    // and no edge is the one a page went nowhere from.
    moveEdges(true, true);
    clearStalledEdges();
    releaseEndedNavigation();
    windowVersion++;
    const items = options.getItems();
    const splitEmptied = options.activityRuns().applyConversationCut(items, cut);
    if (boundaryWasLoaded || !hasMoreNewer || splitEmptied) {
      // When a split cut removed every shipped member of a surviving run while
      // earlier rows (`items.length > 0`) remain, the surviving unshipped run
      // members sit AFTER `items` — expose `hasMoreNewer` so the visible
      // "Load newer" / "Jump to bottom" UI controls remain reachable if the
      // automatic tail recovery below fails. When no shipped row survived,
      // expose `hasMoreHistory` so the empty-window Retry / "Load older" UI
      // remains reachable even if history was previously complete.
      hasMoreNewer = splitEmptied && items.length > 0;
      const nextOldest = items.length === 0
        ? null
        : (oldestLoadedCursor ?? oldestCursorFromItems(items));
      const nextNewest = newestCursorFromItems(items);
      setLoadedCursors(nextOldest, nextNewest);
      recentWindowPrunePending = false;
      if (splitEmptied && items.length === 0) {
        hasMoreHistory = true;
      }
      // Reverting the entire loaded tail slice while older turns still survive,
      // or splitting a run so its only shipped anchor was deleted, recovers
      // through one generation-guarded, error-handled tail read.
      if ((items.length === 0 && hasMoreHistory) || splitEmptied) {
        void loadRecentTail();
      }
    }
  }

  function noteDroppedNewerItems(): void {
    hasMoreNewer = true;
    refusedNewerVersion += 1;
    tailLiveVersion += 1;
  }

  function mountActivityRunMembers(rows: readonly Item[], dropIds: ReadonlySet<string>): void {
    windowVersion++;
    const current = options.getItems();
    const byId = new Map(current.map(item => [item.id, item]));
    const kept = dropIds.size === 0 ? current : current.filter(item => !dropIds.has(item.id));
    const incoming = rows.map(item => {
      const live = byId.get(item.id);
      return live && live.rev >= 0 && item.rev >= 0 && live.rev > item.rev ? live : item;
    });
    options.replaceTimelineItems(mergeItemsById(incoming, kept), { disposeDropped: true });
    let oldest = oldestLoadedCursor;
    let newest = newestLoadedCursor;
    for (const item of incoming) {
      if (!includes(item)) continue;
      const cursor = cursorFromItem(item);
      if (!oldest || compareTimelinePositions(cursor, oldest) < 0) oldest = cursor;
      if (!newest || compareTimelinePositions(cursor, newest) > 0) newest = cursor;
    }
    setLoadedCursors(oldest, newest);
  }

  function refreshCursorsAfterUpserts(changedItems: readonly Item[], previousItems: readonly Item[]): void {
    const thread = options.getThread();
    if (!thread) return;
    if (changedItems.length > 0) tailLiveVersion += 1;
    let { oldest, newest } = cursorsAfterItemUpserts(
      oldestLoadedCursor, newestLoadedCursor, previousItems, changedItems, thread.id, options.selection?.(),
    );
    // An edge the window holds the end of (no more history, no more newer)
    // follows every row that lands past it: an append, or a held row the
    // backend moved there. A queued message confirmed after later output is
    // such a move: its row is rewritten in place at the new tail, and a
    // cursor left behind it would hide the row until an unrelated append.
    // The moved-outlier rule (`cursorsAfterItemUpserts`) still governs an
    // edge with unloaded history beyond it. When a cut left the window empty
    // (`oldest === null`), the first incoming row (such as an edit-and-resend
    // replacement) seeds the floor so older history stays loadable even if
    // tail recovery fails. Stubs cover unshipped members beyond the physical
    // rows; these bounds extend and never shrink to the shipped slice.
    for (const item of changedItems) {
      if (!includes(item)) continue;
      const cursor = cursorFromItem(item);
      if (!oldest || (!hasMoreHistory && compareTimelinePositions(cursor, oldest) < 0)) oldest = cursor;
      if (!hasMoreNewer && (!newest || compareTimelinePositions(cursor, newest) > 0)) newest = cursor;
    }
    if (oldest !== oldestLoadedCursor || newest !== newestLoadedCursor) {
      setLoadedCursors(oldest, newest);
    }
    options.activityRuns().syncRunSpans(options.getItems());
  }

  function retryDeferredRecentWindowPrune(): void {
    if (!recentWindowPrunePending) return;
    recentWindowPrunePending = false;
    pruneToRecentWindowIfNeeded();
  }

  /**
   * A turn can end while the timeline is still revealing its last rows.
   * Let the mounted timeline retry this cut during quiet work. Without
   * a timeline there is no glide to wait for or scheduler to retry it.
   */
  function settleRecentWindowPrune(): void {
    if (hasMoreNewer) return;
    if (options.windowedRowCount() <= ACTIVE_TIMELINE_WINDOW_MAX_ITEMS) {
      recentWindowPrunePending = false;
      return;
    }
    if (options.getScrollController()?.canPreserveTimelineWindow) {
      recentWindowPrunePending = true;
      return;
    }
    recentWindowPrunePending = false;
    pruneToRecentWindowIfNeeded();
  }

  /**
   * Fetch the next batch of older turns and prepend them to the window.
   * Respects both the switch generation (thread swapped mid-flight) and
   * its claim on the older edge (a cut or a replacement dropped it; a
   * newer page in flight never does). The return value is for scroll
   * anchoring: `insertedBeforeWindow` means at least one new row sorted
   * before the current in-memory first row. Components that know the
   * actual visible anchor still restore that anchor directly.
   */
  async function loadOlder(): Promise<LoadOlderResult> {
    const currentThread = options.getThread();
    if (!currentThread) return loadOlderResult('noop');
    if (!hasMoreHistory || loadingOlder !== null) return loadOlderResult('noop');
    const floor = cloneCursor(oldestLoadedCursor);
    if (!floor) {
      // A cut that emptied the partial window before tail recovery settled
      // leaves no floor; recover the surviving tail instead of stalling.
      const loaded = await loadRecentTail();
      return loadOlderResult(loaded ? 'loaded' : 'error', loaded, loaded);
    }

    const ownership = threadBackend(currentThread.id);
    const gen = options.getSwitchGeneration();
    const claim = claimEdges(true, false);
    loadingOlder = claim.older;
    try {
      const paged = await ListItemsBeforeCursor(
        currentThread.id,
        cursorForBinding(floor),
        LOAD_OLDER_ITEM_BUDGET,
        timelinePageShape(options.selection?.()),
        options.selection?.(),
      );
      if (readStale(currentThread.id, ownership, gen, claim)) return loadOlderResult('stale');
      const prepend = itemsForThread(
        (paged.items ?? []) as Item[],
        currentThread.id,
      );
      const currentIds = new Set(options.getItems().map((item) => item.id));
      const insertedRows = prepend.some((item) => !currentIds.has(item.id));
      const currentFirst = options.getItems()[0] ?? null;
      const insertedBeforeWindow =
        currentFirst === null
          ? insertedRows
          : prepend.some(
              (item) =>
                !currentIds.has(item.id) &&
                compareTimelinePositions(item, currentFirst) < 0,
            );
      const merged = mergeItemsById(prepend, options.getItems());
      const pageBounds = cursorsAfterItemUpserts(
        pagedOldestCursor(paged, prepend), pagedNewestCursor(paged, prepend),
        prepend, options.getItems(), currentThread.id, options.selection?.(),
      );
      let nextFloor = pageBounds.oldest ?? cloneCursor(oldestLoadedCursor) ?? floor;
      if (oldestLoadedCursor && compareTimelinePositions(nextFloor, oldestLoadedCursor) > 0) {
        nextFloor = { ...oldestLoadedCursor };
      }
      // Prepend and the opposite-edge cut land in one flush. The cut keeps
      // the head (the page the reader just asked for) and the visible rows,
      // and drops the tail, which `hasMoreNewer` offers back below. The
      // dropped end is opposite the reading viewport, so there is nothing to
      // veto and no anchor to restore.
      const cut = topLevelCount(merged) > ACTIVE_TIMELINE_WINDOW_MAX_ITEMS
        ? keepWindowNearReader(merged, ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS, 'oldest')
        : null;
      const next = cut?.items ?? merged;
      const nextNewest = cut?.droppedTail
        ? cut.newestCursor
        : cloneCursor(newestLoadedCursor) ?? newestCursorFromItems(next);
      // The backend's answer is the only source for "more older". An empty
      // page reports false itself (finalizePagedItems), and a page that
      // leaves the floor where it asked from stalls the edge (`olderStalled`).
      const nextHasMoreHistory = pagedHasMoreOlder(paged);
      // Fold the page's stubs against the merged window, then account for
      // the cut over the same array — both while the rows the cut drops
      // are still in hand (a shed row copies fields off the `Item`).
      const mergedBounds = { oldest: nextFloor, newest: cloneCursor(newestLoadedCursor) ?? pagedNewestCursor(paged, merged) };
      options.activityRuns().syncRunSpans(merged, paged.runs, mergedBounds);
      if (cut) options.activityRuns().applyWindowCut(merged, next, mergedBounds);
      options.replaceTimelineItems(next, {
        disposeDropped: true,
        afterCommit: () => {
          windowVersion++;
          // The cut dropped the newer edge a newer page in flight extends.
          if (cut?.droppedTail) moveEdges(false, true);
          setLoadedCursors(nextFloor, nextNewest);
          // Decided from this commit, not a later read: a later cut can
          // carry the floor back to `floor` after this page moved it.
          stallOlderIfStillAt(floor);
          hasMoreHistory = nextHasMoreHistory;
          if (cut?.droppedTail) hasMoreNewer = true;
          options.activityRuns().syncRunSpans(options.getItems());
        },
      });
      await tick();
      return loadOlderResult('loaded', insertedBeforeWindow, insertedRows);
    } catch (err) {
      if (readStale(currentThread.id, ownership, gen, claim)) return loadOlderResult('stale');
      stallOlderIfStillAt(floor);
      console.error('loadOlder failed:', err);
      addErrorToast('Failed to load older messages', err);
      return loadOlderResult('error');
    } finally {
      if (loadingOlder === claim.older) loadingOlder = null;
    }
  }

  /**
   * Ensure the item with `itemID` is present in the loaded window.
   * Used by scroll-to-item callers (search hits, plan sidebar, tray,
   * the nav rail) before they dispatch the scroll intent. When the item
   * is already in the window this is a cheap `Array.some` and no backend
   * call. Otherwise the window is replaced by a bounded slice around the
   * item. A row outside the window's scope (a subagent child in the main
   * window) is `missing` here.
   *
   * The result names why the item is not scrollable, because the callers
   * answer differently: `missing` is the only outcome that means the row
   * is gone from the thread; `superseded` means a switch, a newer
   * navigation, or a cut of the window owns it now; `failed` has already
   * been reported to the user here and is a defect or transport fault,
   * never the row's absence.
   *
   * A navigation owns the window from its first call: it supersedes every
   * page still in flight, an earlier navigation's slice included, so no
   * older page lands over the row this one found. While its lookup is in
   * flight it holds both paging edges, so automatic paging waits for it
   * instead of superseding it.
   */
  async function loadUntilItem(itemID: string, live: () => boolean = () => true): Promise<LoadUntilItemResult> {
    const currentThread = options.getThread();
    if (!currentThread || !itemID) return 'missing';
    if (windowHolds(itemID)) {
      // The navigation owns the window: no page in flight lands over it.
      moveEdges(true, true);
      releaseEndedNavigation();
      return 'loaded';
    }

    const ownership = threadBackend(currentThread.id);
    const gen = options.getSwitchGeneration();
    const claim = claimEdges(true, true);
    const superseded = (): boolean =>
      gen !== options.getSwitchGeneration() || threadBackend(currentThread.id) !== ownership || !claimHolds(claim)
      || !live();
    releaseEndedNavigation();
    loadingOlder = claim.older;
    loadingNewer = claim.newer;
    navigationClaim = { claim, live };
    try {
      return await loadUntilItemClaimed(currentThread, itemID, superseded);
    } finally {
      if (navigationClaim?.claim === claim) navigationClaim = null;
      if (loadingOlder === claim.older) loadingOlder = null;
      if (loadingNewer === claim.newer) loadingNewer = null;
    }
  }

  /**
   * Whether the timeline shows `itemID`: held in items and inside the
   * paging edges. A held row outside them is an outlier the timeline
   * leaves out (`itemsWithinLoadedWindow`).
   */
  function windowHolds(itemID: string): boolean {
    const item = options.getItems().find((it) => it.id === itemID);
    return !!item && itemWithinLoadedWindow(item, oldestLoadedCursor, newestLoadedCursor);
  }

  async function loadUntilItemClaimed(
    currentThread: Thread,
    itemID: string,
    superseded: () => boolean,
  ): Promise<LoadUntilItemResult> {
    let fetched: Item;
    try {
      fetched = (await GetThreadItem(currentThread.id, itemID)) as Item;
    } catch (err) {
      if (superseded()) return 'superseded';
      console.error('loadUntilItem GetThreadItem failed:', err);
      addErrorToast('Failed to load message', err);
      return 'failed';
    }
    if (superseded()) return 'superseded';
    if (!fetched || !fetched.id) return 'missing';
    // Defense-in-depth: the backend already filters by threadId, but a
    // mislayered binding or a future cache that returns stale rows
    // shouldn't cross-pollute between panes.
    if (fetched.threadId !== currentThread.id) return 'missing';

    // Race: a live upsert might have pulled the item into the window
    // between our check and the backend round-trip. Re-check before
    // paging in a whole turn window we don't need.
    if (windowHolds(itemID)) return 'loaded';

    // Only rows of this window's scope can load here. A subagent child
    // lives in its agent's scoped surface (`navigateToThreadItem` opens it
    // there), never in the main window.
    if (options.selection?.().scopeRootId ? !includes(fetched) : (fetched.parentId ?? '') !== '') return 'missing';

    // The anchor sits inside a run the window already holds, in the part
    // of it the page did not ship (timeline-window-pages §6): one members
    // call re-centers that run's loaded span on it, and the rest of the
    // window stays exactly where the reader left it. A covering run that
    // cannot produce the row (a failed fetch, already reported) falls
    // through to the whole-window slice below.
    if (await options.activityRuns().loadUnshippedMember(fetched, () => !superseded())) {
      if (superseded()) return 'superseded';
      if (windowHolds(itemID)) return 'loaded';
    }
    if (superseded()) return 'superseded';

    try {
      const paged = await ListThreadSliceAround(
        currentThread.id,
        itemID,
        SLICE_AROUND_ITEM_BUDGET,
        timelinePageShape(options.selection?.()),
        options.selection?.(),
      );
      if (superseded()) return 'superseded';
      const next = reconcileItemWindow(
        itemsForThread((paged.items ?? []) as Item[], currentThread.id),
        options.getItems(),
      );
      options.replaceTimelineItems(next, {
        disposeDropped: true,
        afterCommit: () => applyWindowMetadataFromPaged(paged),
      });
    } catch (err) {
      if (superseded()) return 'superseded';
      console.error('loadUntilItem ListThreadSliceAround failed:', err);
      addErrorToast('Failed to load message', err);
      return 'failed';
    }
    if (windowHolds(itemID)) return 'loaded';
    // The backend confirmed the row exists, then shipped a window that
    // does not hold it: a contract fault (an anchored slice that dropped
    // its anchor), not a deleted row.
    console.error(
      `loadUntilItem: window loaded around ${itemID} does not contain it`,
    );
    addToast('error', 'Failed to load message');
    return 'failed';
  }

  async function loadNewer(): Promise<LoadOlderResult> {
    const currentThread = options.getThread();
    if (!currentThread) return loadOlderResult('noop');
    if (!hasMoreNewer || loadingNewer !== null) return loadOlderResult('noop');
    const ceiling = cloneCursor(newestLoadedCursor);
    if (!ceiling) return loadOlderResult('noop');

    const ownership = threadBackend(currentThread.id);
    const gen = options.getSwitchGeneration();
    const claim = claimEdges(false, true);
    const refusedAtStart = refusedNewerVersion;
    loadingNewer = claim.newer;
    try {
      const paged = await ListItemsAfterCursor(
        currentThread.id,
        cursorForBinding(ceiling),
        LOAD_OLDER_ITEM_BUDGET,
        timelinePageShape(options.selection?.()),
        options.selection?.(),
      );
      if (readStale(currentThread.id, ownership, gen, claim)) return loadOlderResult('stale');
      const append = itemsForThread(
        (paged.items ?? []) as Item[],
        currentThread.id,
      );
      const currentIds = new Set(options.getItems().map((item) => item.id));
      const insertedRows = append.some((item) => !currentIds.has(item.id));
      const currentLast = options.getItems().at(-1) ?? null;
      const insertedAfterWindow =
        currentLast === null
          ? insertedRows
          : append.some(
              (item) =>
                !currentIds.has(item.id) &&
                compareTimelinePositions(item, currentLast) > 0,
            );
      const merged = mergeItemsById(append, options.getItems());
      const pageBounds = cursorsAfterItemUpserts(
        pagedOldestCursor(paged, append), pagedNewestCursor(paged, append),
        append, options.getItems(), currentThread.id, options.selection?.(),
      );
      let nextCeiling = pageBounds.newest ?? cloneCursor(newestLoadedCursor) ?? ceiling;
      if (newestLoadedCursor && compareTimelinePositions(nextCeiling, newestLoadedCursor) < 0) {
        nextCeiling = { ...newestLoadedCursor };
      }
      // Mirror of loadOlder's cut: append and head-drop in one flush, the
      // tail (the page just asked for) and the visible rows kept. The keyed
      // virtualizer derives the combined tail grow + head-drop and preserves
      // the reading coordinate through its head-splice compensation.
      const cut = topLevelCount(merged) > ACTIVE_TIMELINE_WINDOW_MAX_ITEMS
        ? keepWindowNearReader(merged, ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS, 'newest')
        : null;
      const next = cut?.items ?? merged;
      const nextOldest = cut?.droppedHead
        ? cut.oldestCursor
        : cloneCursor(oldestLoadedCursor) ?? oldestCursorFromItems(next);
      // Keep `hasMoreNewer` armed if a live row was refused past the ceiling
      // while this final newer page was in flight.
      const nextHasMoreNewer = pagedHasMoreNewer(paged) || refusedNewerVersion !== refusedAtStart;
      // Mirror of loadOlder: stubs first, then the cut, both over the
      // merged array while the dropped rows still exist.
      const mergedBounds = { oldest: cloneCursor(oldestLoadedCursor) ?? pagedOldestCursor(paged, merged), newest: nextCeiling };
      options.activityRuns().syncRunSpans(merged, paged.runs, mergedBounds);
      if (cut) options.activityRuns().applyWindowCut(merged, next, mergedBounds);
      options.replaceTimelineItems(next, {
        disposeDropped: true,
        afterCommit: () => {
          windowVersion++;
          // The cut dropped the older edge an older page in flight extends.
          if (cut?.droppedHead) moveEdges(true, false);
          setLoadedCursors(nextOldest, nextCeiling);
          // Mirror of loadOlder: decided from this commit.
          stallNewerIfStillAt(ceiling);
          hasMoreNewer = nextHasMoreNewer;
          if (cut?.droppedHead) hasMoreHistory = true;
          options.activityRuns().syncRunSpans(options.getItems());
        },
      });
      await tick();
      return loadOlderResult('loaded', insertedAfterWindow, insertedRows);
    } catch (err) {
      if (readStale(currentThread.id, ownership, gen, claim)) return loadOlderResult('stale');
      stallNewerIfStillAt(ceiling);
      console.error('loadNewer failed:', err);
      addErrorToast('Failed to load newer messages', err);
      return loadOlderResult('error');
    } finally {
      if (loadingNewer === claim.newer) loadingNewer = null;
    }
  }

  async function loadRecentTail(): Promise<boolean> {
    const currentThread = options.getThread();
    if (!currentThread) return false;
    const ownership = threadBackend(currentThread.id);
    const gen = options.getSwitchGeneration();
    // The tail replaces the window, so it holds both edges while it loads:
    // an older page started meanwhile would land on a window it replaces.
    const claim = claimEdges(true, true);
    releaseEndedNavigation();
    loadingOlder = claim.older;
    loadingNewer = claim.newer;
    const refusedAtStart = refusedNewerVersion;
    const liveAtStart = tailLiveVersion;
    let missedRefused = false;
    let missedLive = false;
    let loadedTail = false;
    try {
      const paged = await ListThreadSliceAround(
        currentThread.id,
        '',
        SLICE_AROUND_ITEM_BUDGET,
        timelinePageShape(options.selection?.()),
        options.selection?.(),
      );
      if (readStale(currentThread.id, ownership, gen, claim)) return false;
      const next = reconcileItemWindow(
        itemsForThread((paged.items ?? []) as Item[], currentThread.id),
        options.getItems(),
      );
      missedRefused = refusedNewerVersion !== refusedAtStart && !pagedHasMoreNewer(paged);
      missedLive = tailLiveVersion !== liveAtStart;
      options.replaceTimelineItems(next, {
        disposeDropped: true,
        afterCommit: () => {
          applyWindowMetadataFromPaged(paged);
          if (missedRefused) hasMoreNewer = true;
        },
      });
      loadedTail = true;
    } catch (err) {
      if (readStale(currentThread.id, ownership, gen, claim)) return false;
      console.error('loadRecentTail failed:', err);
      addErrorToast('Failed to load latest messages', err);
      return false;
    } finally {
      if (loadingOlder === claim.older) loadingOlder = null;
      if (loadingNewer === claim.newer) loadingNewer = null;
    }
    const stillSameThread = () =>
      gen === options.getSwitchGeneration()
      && options.getThread()?.id === currentThread.id
      && threadBackend(currentThread.id) === ownership;
    if (missedRefused) {
      if (!stillSameThread()) return false;
      const catchUp = await loadNewer();
      if (catchUp.status === 'stale' || !stillSameThread()) return false;
    } else if (missedLive && stillSameThread()) {
      options.onMissedLiveTail?.();
    }
    return loadedTail;
  }

  return {
    get oldestLoadedCursor() {
      return oldestLoadedCursor;
    },
    get newestLoadedCursor() {
      return newestLoadedCursor;
    },
    get oldestLoadedTurnIndex() {
      return oldestLoadedTurnIndex;
    },
    get newestLoadedTurnIndex() {
      return newestLoadedTurnIndex;
    },
    get hasMoreHistory() {
      return hasMoreHistory;
    },
    get hasMoreNewer() {
      return hasMoreNewer;
    },
    get hasDeferredRecentWindowPrune() {
      return recentWindowPrunePending;
    },
    get loadingOlder() {
      return loadingOlder !== null;
    },
    get loadingNewer() {
      return loadingNewer !== null;
    },
    get olderStalled() {
      return olderStalled;
    },
    get newerStalled() {
      return newerStalled;
    },
    applyInitialSlice,
    applyWindowMetadataFromPaged,
    installFromSnapshot,
    resetForFreshThread,
    resetAfterLoadError,
    invalidatePendingReads: () => { moveEdges(true, true); windowVersion++; releaseEndedNavigation(); },
    observeWindow,
    noteDroppedNewerItems,
    noteDroppedOlderItems: () => { hasMoreHistory = true; },
    applyConversationCut,
    mountActivityRunMembers,
    refreshCursorsAfterUpserts,
    pruneToRecentWindowIfNeeded,
    retryDeferredRecentWindowPrune,
    settleRecentWindowPrune,
    loadOlder,
    releaseEndedNavigation,
    loadUntilItem,
    loadNewer,
    loadRecentTail,
  };
}
