// Per-pane registry for activity runs: stable identity, collapse
// overrides, inner scroll snapshots, the mounted row window, and pending
// jump-into-run focus requests.
//
// Runs are not stored entities. They are recomputed from scratch on every
// projection pass out of whatever items happen to be loaded, so the
// registry is the only thing that carries a run across passes.
//
// Identity is the load-bearing part. No member id is stable: lazy
// older-paging extends a run backward (new first member) and live-window
// pruning trims its head — and the prune fires mid-stream on exactly the
// long runs this feature exists to bound. Keying on any member would
// remount the row and recreate its scroll controller mid-turn. So the
// registry mints an id once and migrates it by membership: an entry
// sharing any member with the run being built lends that run its id.
//
// A run can also vanish entirely and come back — the live-window prune can
// take every item a head run had, and a thread switch drops the lot — so
// entries carrying explicit state are ARCHIVED on their way out and revived
// by either edge member (see `archiveEntry` for what that cannot recognize).
// Without that, collapsing a noisy run and then
// paging (or switching threads and returning) hands back a default run, which
// is the run-level form of the position loss `utils/threadScrollSnapshots.ts`
// exists to prevent.
//
// Session-only: the archive is per pane and dies with it. Historical runs
// default to collapsed; `activityRunLiveDefault` controls whether live runs
// open automatically. A posts run is collapsed wherever it sits and opens
// while a pending prompt names one of its members.

import { compareTimelinePositions, type TimelinePosition } from '../utils/timelinePosition';
import { createActivityRunLookup } from './activityRunLookup';
import { activityRunLoadedItems, type RunWindowBounds } from './activityRunLoadedItems';
export type { RunWindowBounds } from './activityRunLoadedItems';
import { compositeKey } from '../utils/compositeKey';
import { createStore } from '../utils/store.svelte';
import type { TimelineSelection } from '../../../bindings/agent-overflow/internal/store/models';
import type { Item } from '../types/models';
import type { PageShape } from '../../../bindings/agent-overflow/internal/app/models';
import type { ActivityRunStub } from '../../../bindings/agent-overflow/internal/store/models';
import type {
  ActivityRunCollapseFacts,
  ActivityRunIdentity,
  ActivityRunResolution,
} from '../utils/activityRunGrouping';
import {
  groupActivityRunSpans,
  isActivityRunMemberRow,
  type ActivityRunSpan,
} from '../utils/activityRunSpans';
import { isWindowedTimelineRow } from '../utils/timelineSelection';
import type { HeldRunFold } from './threadWindowDigest';
import {
  coveredTaskIdsOfRecords,
  coveredTasksOfRecords,
  failedCompletionLaunchesOfRecords,
  foldedStub,
  foldPageStub,
  heldRunsFold,
  extendOverTailAppend,
  noteRefusedRow,
  noteSpanMoved,
  invalidateActivityRun,
  shedOlderMembers,
  stubFacts,
  unheldPosts,
  type ActivityRunStubFacts,
  type ActivityRunRecord,
  type ActivityRunRecords,
  type RunRefusal,
} from './activityRunStubs';
import { completedCommandTaskIds } from '../utils/notificationFilter';
import { completionEndsLaunch } from '../utils/parkedStop';
import {
  createActivityRunMemberFetch,
  type ActivityRunMemberFetch,
  type FetchMembersRequest,
} from './activityRunMemberFetch';
import type {
  ActivityRunFocusRequest,
  ActivityRunMountWindow,
} from '../utils/activityRunWindow';
import { SvelteMap } from 'svelte/reactivity';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { withViewportBottomHeld } from './threadPaneShared';
import type { PaneScrollController } from './threadPaneShared';

/** The first index of `rows`, in timeline order, whose row sorts after `cursor`. */
function firstIndexAfter(rows: readonly Item[], cursor: TimelinePosition): number {
  let lo = 0;
  let hi = rows.length;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (compareTimelinePositions(rows[mid], cursor) <= 0) lo = mid + 1;
    else hi = mid;
  }
  return lo;
}

/** Where a record's run starts: its stub's first member. */
function runStart(record: ActivityRunRecord): TimelinePosition {
  return { turnIndex: record.stub.firstTurnIndex, itemIndex: record.stub.firstItemIndex };
}

/** Where one run's loaded members sit in the pane's window. */
interface RunBounds {
  first: TimelinePosition;
  last: TimelinePosition;
}

/**
 * Whether `cursor` is a member of a run that the pane does not hold, as
 * `stub` read the run, given where its loaded span sits and how many
 * members were shed from the span's older side. A run is contiguous over
 * top-level rows, so membership is exactly "between the run's edges",
 * which the stub states as coordinates; the side counts only say whether
 * that side has anything left to fetch. A row older than the run's first
 * member is older history, whatever the window holds above the run, and
 * is not this run's to fetch.
 */
function coversUnshipped(
  stub: ActivityRunStub,
  shedCount: number,
  bounds: RunBounds,
  cursor: TimelinePosition,
): boolean {
  if (compareTimelinePositions(cursor, bounds.first) < 0) {
    if (stub.unshippedBefore + shedCount === 0) return false;
    return compareTimelinePositions(cursor, {
      turnIndex: stub.firstTurnIndex,
      itemIndex: stub.firstItemIndex,
    }) >= 0;
  }
  if (compareTimelinePositions(cursor, bounds.last) > 0) {
    if (stub.unshippedAfter === 0) return false;
    return compareTimelinePositions(cursor, {
      turnIndex: stub.lastTurnIndex,
      itemIndex: stub.lastItemIndex,
    }) <= 0;
  }
  return false;
}

/**
 * Whether a row past the newer edge `stub` read is a member the run
 * gained since, while the stub counts members after the pane's span. The
 * pane holds none of the members between that span and the row, so
 * admitting it would place it next to members it does not follow. A run
 * grows through its members (`isActivityRunMemberRow`), and any other row
 * ends it, so the row is a member unless a row that ends the run lies
 * between the edge and it: in `held`, the window in timeline order, or
 * anywhere in `batch`, rows the window has not admitted yet.
 */
function continuesUnshippedEnd(
  stub: ActivityRunStub,
  item: Item,
  held: readonly Item[],
  batch: readonly Item[],
  selection: TimelineSelection | undefined,
): boolean {
  if (stub.unshippedAfter === 0 || !isActivityRunMemberRow(item)) return false;
  const edge = { turnIndex: stub.lastTurnIndex, itemIndex: stub.lastItemIndex };
  if (compareTimelinePositions(item, edge) <= 0) return false;
  const endsRunBefore = (row: Item) => row.threadId === item.threadId
    && compareTimelinePositions(row, edge) > 0
    && compareTimelinePositions(row, item) < 0
    && isWindowedTimelineRow(row, selection)
    && !isActivityRunMemberRow(row);
  if (batch.some(endsRunBefore)) return false;
  for (let index = firstIndexAfter(held, edge); index < held.length; index += 1) {
    if (compareTimelinePositions(held[index], item) >= 0) break;
    if (endsRunBefore(held[index])) return false;
  }
  return true;
}

export interface ActivityRunScrollSnapshot {
  scrollTop: number;
  /** The user scrolled up inside, so the run must not re-pin under them. */
  escaped: boolean;
}

export interface ThreadActivityRunsOptions {
  /** Whether live/tail runs open automatically (`activityRunLiveDefault === 'expanded'`). Read per resolve. */
  openLive(): boolean;
  /** `activityRunWindowRows` — how many tail rows a run mounts by default. */
  windowRows(): number;
  /**
   * Whether the pane's item window has been verified against the backend
   * since it was installed (false while a thread switch or history retry
   * is still syncing). Read per resolve. The open-because-live hold is a
   * claim that the reader watched the tail run stream, and a warm re-entry
   * paints a cached window before the sync says whether that window is
   * still the thread's tail: the tail run renders open either way, but the
   * hold is recorded only once the window is verified, so a run the sync
   * then displaces takes the defaults instead of staying open on a guess.
   */
  windowVerified(): boolean;
  /**
   * The pane's scroll controller, read per mutation (it registers after this
   * factory runs and churns on thread switches — same "declared later" closure
   * as the pane's other getters). The collapse mutators below run their writes
   * inside `withViewportBottomHeld` on whatever this answers, so holding the
   * viewport is the registry's job, not a convention its callers remember —
   * the reason the hold moved in here from three call sites (chat/AGENTS.md
   * "Every collapse/expand", incident 2026-08-17).
   */
  scrollController(): PaneScrollController | null;
  /**
   * The pane's loaded item window, in (turnIndex, itemIndex) order. Read
   * per call. A run record describes the members the pane does NOT hold,
   * so every statement it makes is relative to the ones it does.
   */
  items(): readonly Item[];
  windowBounds(): RunWindowBounds;
  /** The pane's thread, or null while it holds none. */
  threadId(): string | null;
  selection?(): TimelineSelection;
  /** The pane's page shape (`timelinePageShape()`), for member fetches. */
  pageShape(): PageShape;
  /**
   * Install fetched run members in the pane's window: merge `rows`, drop
   * `dropIds`, through the pane's items-replacement chokepoint. They are
   * top-level rows INSIDE the window's range, so the floor/ceiling filters
   * the streaming path applies do not get a say — this is the one door
   * that admits them.
   *
   * `dropIds` is non-empty only for an `around` answer, whose span
   * replaces the loaded one: the previous members become unshipped and are
   * described by the answer's stub, so they must leave the window in the
   * same commit the new ones enter it or the run would be counted twice.
   */
  mountRunMembers(rows: readonly Item[], dropIds: ReadonlySet<string>): void;
  /**
   * Reload the window around the reader's anchor. Called when the server
   * refuses a members call because the run moved under it: the pane's
   * picture of that run is wrong and no retry can repair it.
   */
  reloadWindow(): Promise<void>;
  /**
   * Report a failed members fetch. `silent` marks a background stub
   * refresh, which leaves the record dirty for the next trigger rather
   * than interrupting the reader; a boundary or jump fetch is a gesture
   * and its failure is shown.
   */
  reportFetchFailure(message: string, err: unknown, silent: boolean): void;
}

export interface ThreadActivityRuns extends ActivityRunIdentity {
  readonly windowRevision: number;
  /** Reactive page and run bounds. Returns the input when every row is loaded. */
  loadedItems(items: readonly Item[]): readonly Item[];
  /** Completed non-agent command task IDs held by unshipped/shed run records (plus optional items). */
  coveredTaskIds(extraItems?: readonly Item[]): ReadonlySet<string>;
  /** Item ID of the unshipped/shed lifecycle row covering `taskId`, or null. */
  coveredTaskItemId(taskId: string): string | null;
  /** Launch IDs named by failed ending completions in unshipped/shed stubs (plus optional items). */
  failedOutOfRunLaunchIds(extraItems?: readonly Item[]): ReadonlySet<string>;
  /** Mark any held run whose stub still claims a running member dirty (e.g., on missing-row status patch). */
  markUnshippedRunningDirty(): void;

  /**
   * Bumps whenever a value this registry resolves onto a run node could differ. The projection
   * pass runs untracked (it walks every node and would otherwise re-run on
   * every streaming delta), so it reads this to know when a rebuild is
   * owed. Scroll snapshots deliberately do NOT bump it: they change on
   * every inner scroll frame and nothing on the node depends on them.
   */
  readonly revision: number;
  /**
   * Set whether the run renders without its clip.
   *
   * Takes the target state rather than toggling, because the caller is the only
   * one who knows the state being toggled FROM: a run with no override renders
   * expanded while it is the newest revealed run regardless of the defaults
   * (see `collapsedFor`), so a registry-side toggle would read the settled
   * answer and hand back the state the reader is already looking at.
   *
   * The write runs inside `withViewportBottomHeld` (the reader ASKED for this
   * height change, so the delta opens upward, instantly, over rows they are
   * already reading). Callers therefore must NOT wrap this in a hold of their
   * own — nesting issues a second hold token for nothing. The one expand
   * that owns its viewport instead is the jump's, `expandForReveal`.
   */
  setCollapsed(runId: string, collapsed: boolean): void;
  /**
   * Expand for a jump into the run — same write as
   * `setCollapsed(runId, false)` but with NO viewport hold: the jump
   * (`scrollToItem`, `timelineRestore.svelte.ts`) owns the viewport, and a
   * hold's bottom restore would write a position the jump replaces one
   * flush later. Only `revealActivityRunItem`
   * (utils/activityRunWindow.ts) should call this — it is the one door for
   * jumps, and this verb can only expand, so the hold-free path cannot be
   * borrowed for a collapse.
   */
  expandForReveal(runId: string): void;
  scrollSnapshot(runId: string): ActivityRunScrollSnapshot | null;
  saveScrollSnapshot(runId: string, snapshot: ActivityRunScrollSnapshot): void;
  /**
   * Runs still rendering open because they opened while live and nobody has
   * answered for them since — the candidates the timeline's auto-collapse
   * gate walks (`components/chat/timelineActivityRunAutoCollapse.ts`).
   * Includes the run that still holds the revealed tail: the registry
   * cannot know tail-ness (see `collapsedFor`), so the gate filters on
   * `node.atTail`.
   */
  openedLiveRunIds(): string[];
  /**
   * Drop the open-because-live hold `collapsedFor` recorded so a settled run
   * returns to its collapsed historical default. Called by the auto-collapse
   * gate once the reader is provably elsewhere — never from a click, which
   * goes through `setCollapsed` and beats this hold outright.
   *
   * The run's next projection renders it as a header-only chip, and its inner
   * position is forgotten the same way a clicked collapse forgets it.
   *
   * Apply the batch as one automatic change so a concurrent append keeps
   * its glide. An empty batch leaves any reader transaction alone.
   */
  releaseOpenedLive(runIds: readonly string[]): void;
  /**
   * RESIZE the run's mounted window, recording the size as an explicit
   * override that no longer tracks the `activityRunWindowRows` setting. Set by
   * the "N earlier" / "N later" boundaries, which is what the user asking for
   * more rows means.
   *
   * A caller that only wants to MOVE the window uses `setWindowAnchor`.
   * Passing the size the run already has would pin it here — a short run that
   * mounts all five of its rows would stay at five as it grows.
   */
  setMountWindow(runId: string, window: ActivityRunMountWindow): void;
  /**
   * Pin the window's head to `anchorItemId`, or pass null to release it back
   * to following the run's tail. Size is untouched: this answers WHERE the
   * window sits, not how big it is.
   *
   * Owned by the run's row, which is the only place that knows whether the
   * reader is still scrolled up inside it (`ActivityRun.svelte`). A window
   * that keeps following the tail under an escaped reader drops one head row
   * per appended row, sliding what they are reading up the clip.
   */
  setWindowAnchor(runId: string, anchorItemId: string | null): void;
  /**
   * The item the window is pinned to, or null when it follows the run's tail.
   *
   * Deliberately outside the `revision` graph, like `scrollSnapshot`: its one
   * reader is the row's controller effect, which would otherwise tear down and
   * rebuild the spring every time the pin it sets moves.
   */
  windowAnchor(runId: string): string | null;
  /** Whether a retained span is pinned to a reader position inside its run. */
  readerPinnedSpan(firstItemId: string, lastItemId: string): boolean;
  /** Whether a retained span was explicitly expanded by the reader or opened live. */
  isExplicitlyExpanded(firstItemId: string, lastItemId: string): boolean;
  /** Whether a retained span currently reaches its run's physical newest member. */
  reachesRunEnd(firstItemId: string, lastItemId: string): boolean;
  /**
   * Whether the run holds `itemId` RIGHT NOW.
   *
   * For callers holding a projected `ActivityRunNode` that may predate a
   * prune or a sweep — a jump is the one such path — so they can tell a stale
   * node from a broken one before writing an anchor derived from it. Writing
   * a stale id is coerced to tail-follow and REPORTED as a contract break by
   * `resolvableAnchor`, which is the right answer for every writer that reads
   * from a live node and the wrong one for a writer that cannot.
   */
  containsMember(runId: string, itemId: string): boolean;
  /**
   * Fetch members of a run and mount them, returning the ids the pane
   * holds for it afterwards (empty when the fetch failed, which it has
   * already reported).
   *
   * The boundaries call this when the reader mounts past
   * `ActivityRunNode.loadedFirst/LastItemId`; the jump calls it with
   * `around` when its target is an unshipped member. `around` REPLACES the
   * loaded span — the previous members become unshipped and the answer's
   * stub describes them.
   */
  fetchMembers(runId: string, request: FetchMembersRequest): Promise<string[]>;
  /**
   * Bring a member the pane does not hold into the window, for a jump
   * whose target resolved to a row between a held run's edges, on a side
   * the pane does not hold. The run's loaded span is REPLACED by one
   * centered on the row (`around`, a window's worth). Resolves whether the
   * pane holds the row afterwards; false when no held run covers it, and
   * when the fetch failed (already reported).
   */
  loadUnshippedMember(item: Item, live?: () => boolean): Promise<boolean>;
  /**
   * What the header needs of the run's members the pane does NOT hold:
   * the stub's aggregate and the shed rows (`stubFacts`), or null for a
   * run held whole. Re-read on `revision`, which every stub change bumps.
   */
  summaryFacts(runId: string): ActivityRunStubFacts | null;
  /**
   * Re-derive every held run's loaded span from the pane's window, and
   * fold a page's stubs into the records.
   *
   * Called after every wholesale change to the window (a page, a replica
   * paint, a cut, a members mount) and after a live append. `stubs` is the
   * page's `runs`, or omitted when the change carried no server
   * description: a record whose span moved without one goes dirty and
   * refreshes. The revisions move only when a record, its bounds or the
   * member index changed.
   */
  syncRunSpans(
    items: readonly Item[],
    stubs?: readonly ActivityRunStub[] | null,
    bounds?: RunWindowBounds,
    opts?: { authoritative?: boolean },
  ): void;
  /**
   * Account for a conversation revert/cut at `cut`: drop runs wholly at or
   * after the cut, invalidate split runs, and cancel outstanding member reads.
   */
  applyConversationCut(
    remainingItems: readonly Item[],
    cut?: { turnIndex: number; keptAnchorTurnItemIds: ReadonlySet<string> },
  ): boolean;
  /**
   * Account for a window cut: shed the members it dropped from a run that
   * straddles it, and drop the record of a run that left entirely.
   *
   * Called with the window as it was and as it will be, BEFORE the
   * replacement is committed — a shed row keeps narrow copies of fields
   * that only exist while the `Item` does.
   */
  applyWindowCut(
    previousItems: readonly Item[],
    nextItems: readonly Item[],
    bounds?: RunWindowBounds,
  ): void;
  /**
   * What the runs the pane holds contribute to its held-window description
   * (§5): the physical rows it describes without holding, and their folded
   * digest. Null when any record is dirty or carries an unusable digest.
   */
  heldRunFold(): HeldRunFold | null;
  /**
   * The run a pushed row belongs to without the pane holding it, or null.
   * `threadItemUpserts.ts` routes pushed rows on it: such a row is not
   * inserted (it would leave a hole in the run's span), and the caller
   * notes the refusal (`noteRefusals`).
   *
   * A row between the run's edges, on a side the pane does not hold, is
   * covered. `batch` is the rows a pushed row arrives with: a run also
   * grows past the newer edge its stub read, and whether a pushed row past
   * that edge is one of the new members depends on the rows between, some
   * of which may arrive in the same batch.
   */
  runCoveringUnshipped(item: Item, batch: readonly Item[]): string | null;
  /**
   * Apply the rule of `runCoveringUnshipped` to the rows a page install
   * carries over from the window it replaces. `rows` is the window to
   * install, in timeline order; its rows not in `page` are carried (rows
   * the wire touched during the read). A carried row in a part of one of
   * the page's runs (`stubs`) the page does not ship is left out. Returns
   * the rows to install and the refusals, which the caller notes once the
   * page's stubs are folded.
   */
  admitCarriedRows(
    rows: Item[],
    page: readonly Item[],
    stubs: readonly ActivityRunStub[] | null | undefined,
  ): { items: Item[]; refusals: readonly RunRefusal[] };
  /**
   * Account for refused rows: each run goes dirty and keeps the newest
   * refused position, which its stub refresh checks (`settleRefusedRows`).
   * A refusal for a run the pane holds no record of is dropped.
   */
  noteRefusals(refusals: readonly RunRefusal[]): void;
  /** Mark a record dirty by its key and schedule its stub refresh. */
  markRunDirty(runKey: string): void;
  /**
   * The stubs describing the runs the pane holds part of, for the caches
   * that persist a window (the in-memory snapshot and the replica), with
   * every shed row folded in (`foldedStub`) — a restored window holds
   * neither the shed rows nor the `Item`s they came from.
   *
   * Null when any record cannot state its contribution, which is the
   * signal not to persist: a window stored without a describable run
   * would paint headers that under-count and claim a held window the
   * server refuses.
   */
  snapshotStubs(): ActivityRunStub[] | null;
  /**
   * Ask the run's row to bring `itemId` into view once it is mounted. Held
   * on the entry rather than passed down a prop because the row may not
   * exist yet — the jump that requests it is usually what scrolls the run
   * into the virtualizer's buffer in the first place.
   *
   * Returns false when no run holds that id — a pass swept it, or `clear()`
   * did. Reported rather than silent because the caller's whole gesture is
   * void in that case: `revealActivityRunItem` relays it so a jump cannot
   * announce success for a run that will never scroll.
   */
  requestFocus(runId: string, request: ActivityRunFocusRequest): boolean;
  /** Read and clear the pending focus request. */
  takeFocus(runId: string): ActivityRunFocusRequest | null;
  /**
   * How many times a summary dependency of `runId` has had a relevant field
   * change (see `activityRunSummaryFieldsChanged`). The header keys its
   * summary on this, so a reveal tick — which replaces the dependency's item
   * object ~50 times a second without touching those fields — costs one
   * number comparison instead of a walk over every member.
   *
   * Per run on purpose. A pane-global revision would move on any row's
   * every write and drag every run's summary along with it, which is the
   * cost this replaces, not a smaller version of it.
   */
  memberContentRevision(runId: string): number;
  /**
   * Record that `itemId`'s summary fields changed. A no-op for an id no
   * run summarizes, so the pane's write chokepoints can call it unconditionally
   * rather than each deciding whether a row is in a run.
   */
  noteMemberContentChanged(itemId: string): void;
  /**
   * Bumped whenever the pane replaces its item array WHOLESALE (a paged
   * load, a cache paint reconciled by `SyncThreadWindow`, a window prune).
   * Folded into the header's summary key alongside the per-run signals.
   *
   * A wholesale replace can change every summary-relevant field on rows
   * whose run membership is identical — the cache paint that shows a tool
   * as running, reconciled a moment later by the attested answer that says
   * it completed. `indexMembers` sees the same ordered ids and
   * `noteMemberContentChanged` never runs (nothing went through the
   * per-item write path), so without this the header would keep rendering
   * the stale summary until the run's membership happened to move.
   *
   * Deliberately pane-global and O(1): unlike a streaming delta, a
   * wholesale replace happens at settle/prune cadence, so re-summarizing
   * every mounted header then is the correct trade — the walk it costs is
   * bounded by what is on screen and it happens a handful of times per
   * thread visit.
   */
  readonly wholesaleGeneration: number;
  /** Record a wholesale item-array replacement. See `wholesaleGeneration`. */
  noteWholesaleReplace(): void;
  /** Record newly admitted live activity before a batched render can miss it. */
  noteLiveAppend(items: readonly Item[], previousTail: Item | undefined): void;
  /**
   * Forget a live arrival the projection renders no row for (a bell the
   * notification filter hides). It never reaches `resolve`, so its record
   * would otherwise open whatever run the row joined if it rendered later.
   */
  noteMemberHidden(itemId: string): void;
  /** Drop everything — thread switch. */
  clear(): void;
}

interface RunEntry {
  /**
   * The thread this run's items belong to. Taken from the items at resolve
   * time rather than read from the pane, because the archive is written
   * during `clear()` — by which point the pane may already point at the
   * incoming thread, and an entry filed under it would be revived by the
   * wrong one.
   */
  threadId: string;
  members: Set<string>;
  /**
   * `members` as an ordered array — the same deduped insertion-order
   * sequence the Set iterates, kept beside it so the per-pass
   * "definitely unchanged" probes compare with indexed loops instead of
   * iterators. The first cut of that probe used a generator over
   * `rowMemberIds`, and the IteratorResult churn it minted (~10MB/min of
   * `next` allocations, 2026-08-25) gave back most of what skipping the
   * rebuild saved.
   */
  membersList: string[];
  /**
   * Items whose current fields feed this run's header. Unlike `members`, one
   * item may feed multiple runs: a detached completion settles both the
   * launch row and the completion card without joining both identities.
   */
  summaryMembers: Set<string>;
  /** `summaryMembers` as an ordered array; see `membersList`. */
  summaryList: string[];
  /**
   * Bumped by `indexMembers` when ordered identity membership or summary
   * dependencies change. Plain, not `$state`: it
   * is written during the projection pass (which runs untracked and must
   * not touch reactive state) and read out of the same pass onto the node,
   * where consumers pick it up as a prop.
   */
  membershipEpoch: number;
  collapsed: boolean | null;
  /**
   * The run currently has a clip on screen to record a position from.
   *
   * Not the inverse of the entry's `collapsed` override, which is why it is
   * stored: a run whose collapse resolves from the defaults renders open
   * while it is live and while `openedLive` holds it, and only `collapsedFor`
   * sees the whole resolution — so `collapsedFor` records its own answer
   * here on every pass. `forgetInnerPosition` closes it eagerly on the same
   * flush as the collapse that makes the clip go away, so a save arriving
   * between the collapse and the next projection is refused too.
   *
   * Starts true, so an entry nobody has collapsed behaves exactly as it did
   * when this was `!collapsed`. Only a mounted clip can produce a position to
   * save, so an entry that starts permissive cannot let a wrong one through —
   * an entry that started closed could only ever drop a right one.
   *
   * Never archived. It describes a DOM state, and a run coming back from the
   * archive has no rows.
   */
  clipOpen: boolean;
  /**
   * The run rendered open because it was the timeline's newest revealed
   * activity — live, or with its closing prose still behind the reveal gate —
   * with nobody having answered for it. Recorded by `collapsedFor` at the
   * moment it resolves that way.
   *
   * This is what keeps a settled run from snapping shut the instant its
   * closing prose arrives: the flag outlives tail-ness, so the run keeps
   * rendering open until the timeline's auto-collapse gate releases it
   * (`releaseOpenedLive`) once the reader is provably elsewhere — or until
   * the reader answers directly (`setCollapsed`), which clears it, because an
   * explicit answer beats a hold that exists only to avoid moving things under
   * them.
   *
   * Never archived, deliberately: a run revived after a sweep or a thread
   * switch mounts fresh rows the reader is not looking at, so it follows the
   * defaults like any other settled run.
   */
  openedLive: boolean;
  scroll: ActivityRunScrollSnapshot | null;
  /** null → the `activityRunWindowRows` setting. */
  windowRows: number | null;
  /** null → the run's tail. */
  windowStartItemId: string | null;
  focus: ActivityRunFocusRequest | null;
  /**
   * The run record this entry's members belong to (`firstItemId` of the
   * physical run), or null when the pane holds the run whole and no server
   * stub describes it. Re-linked on every `resolve` from the member index
   * the record store maintains, because the two identities are minted by
   * different authorities: the runId survives the window edges moving, the
   * record key survives the pane dropping rows.
   *
   * Never archived. A revived run has no members, so it has nothing to
   * link, and the record it used to point at was dropped with the window.
   */
  runFirstItemId: string | null;
}

/**
 * A swept entry's state, plus the thread-qualified keys it can be found
 * again by. Item ids are unique only WITHIN a thread — the store's primary
 * key is `(thread_id, item_id)` and synthesized ids like `think:0:0` recur
 * in every thread — so a bare item id would let one thread's first run
 * revive another's state on a switch.
 */
// `membershipEpoch` is excluded with the DOM-shaped fields: a revived run
// has no members yet, so its epoch restarts at 0 and the first `resolve`
// pass stamps it — carrying the old number would claim a membership the
// entry cannot describe.
interface ArchivedRun extends Omit<
  RunEntry,
  | 'members' | 'membersList' | 'summaryMembers' | 'summaryList'
  | 'focus' | 'clipOpen' | 'openedLive' | 'membershipEpoch' | 'runFirstItemId'
> {
  keys: string[];
}

function archiveKey(threadId: string, itemId: string): string {
  return compositeKey(threadId, itemId);
}

/**
 * How many archive keys to keep — two per run, so ~64 runs. Small because
 * each record is four scalars and two ids; a pending focus request is
 * deliberately not among them, since a jump that never landed is stale by
 * the time its run comes back.
 */
const ARCHIVE_MAX_KEYS = 128;

function emptyEntry(threadId: string): RunEntry {
  return {
    threadId,
    members: new Set(),
    membersList: [],
    summaryMembers: new Set(),
    summaryList: [],
    membershipEpoch: 0,
    collapsed: null,
    clipOpen: true,
    openedLive: false,
    scroll: null,
    windowRows: null,
    windowStartItemId: null,
    focus: null,
    runFirstItemId: null,
  };
}

function rowIndexOfMember(
  rowMemberIds: readonly (readonly string[])[],
  itemId: string,
): number {
  for (let row = 0; row < rowMemberIds.length; row += 1) {
    if (rowMemberIds[row].includes(itemId)) return row;
  }
  return -1;
}

/**
 * The window anchor a run will actually hold, given what it currently
 * contains. `null` means "follow the tail".
 *
 * Every anchor writer names `timelineNodeItemId(run.children[from])`
 * (`ActivityRun.svelte`'s escape effect, `activityRunWindow.ts`'s window
 * helpers, `revealActivityRunItem`), and that id is only resolvable back to a
 * row because `activityRunGrouping.ts#buildRun` yields it into
 * `rowMemberIds[from]`. That is a CONTRACT across two files and every
 * `TimelineNode` kind, and nothing but this check enforces it.
 *
 * When it breaks the failure is not a wrong window, it is an infinite
 * rebuild: `resolve()` cannot find the anchor, nulls it, the effect sees the
 * moved window and rewrites the same id, `revision` bumps, the projection
 * rebuilds, forever — one full run-node rebuild per lap with no paint
 * between. Coercing the unresolvable anchor to the tail HERE closes that
 * loop structurally: the second write matches the stored `null` and returns
 * without bumping `revision`, so a broken node kind degrades to a
 * tail-following window instead of wedging the renderer.
 *
 * Nothing legitimate reaches the report. An anchor row lost to an older-side
 * prune or a payloadKind split is dropped by `resolve()` a pass later, when
 * the run genuinely no longer contains it; a write naming an id the run does
 * not contain RIGHT NOW can only be the contract breaking.
 */
/**
 * Runs already reported by `resolvableAnchor`, so a broken node kind reports
 * ONCE rather than on every re-assertion.
 *
 * The write that trips this is an `$effect` re-asserting the row's escape
 * anchor, which runs on every reveal tick — measured as a report per tick
 * before this existed, which buries the finding under its own repetition and
 * burns the ui-trace rotation budget. Entries only ever arrive for a run whose
 * contract is broken, so in a healthy app this set stays empty; the cap bounds
 * it anyway, because a systematically broken node kind would otherwise add one
 * entry per run for the life of the page. Past the cap the guard still coerces
 * the anchor — it just stops reporting, and the first entries carry all the
 * signal.
 */
/** No rows leave the window: an append-only members mount. */
const EMPTY_ID_SET: ReadonlySet<string> = Object.freeze(new Set<string>());
const NO_RUN_SPANS: ReadonlyMap<string, ActivityRunSpan> = Object.freeze(new Map<string, ActivityRunSpan>());
const NO_ITEMS: readonly Item[] = Object.freeze([]);
const NO_REFUSALS: readonly RunRefusal[] = Object.freeze([]);

const store = createStore();
const reportedAnchorRuns = store.collection(new Set<string>());
const MAX_REPORTED_ANCHOR_RUNS = 100;

function resolvableAnchor(
  entry: RunEntry,
  runId: string,
  anchorItemId: string | null,
): string | null {
  if (anchorItemId === null || entry.members.has(anchorItemId)) return anchorItemId;
  // Keyed by thread too: `runId`s are minted per registry, so `run-1` in one
  // pane is a different run from `run-1` in another.
  const key = compositeKey(entry.threadId, runId);
  if (!reportedAnchorRuns.has(key) && reportedAnchorRuns.size < MAX_REPORTED_ANCHOR_RUNS) {
    reportedAnchorRuns.add(key);
    // Constant message, variables in `detail`: an item id and a member count
    // in the message would mint a fresh signature per run, which is unbounded
    // map growth in the capture pipeline AND a walk around its per-signature
    // cap. Console too — a remote session cannot persist the record
    // (`ReportFrontendErrorBatch` is host-scoped), and the console line is then
    // the only surviving evidence.
    const detail = `anchor "${anchorItemId}" not in run ${runId} (${entry.members.size} members)`;
    console.warn(`[threadActivityRuns] unresolvable window anchor; tail-follow (${detail})`);
    reportFrontendDiagnostic(
      'threadActivityRuns: window anchor is not a member of its run — a TimelineNode kind\'s ' +
        'rowMemberIds does not contain its own timelineNodeItemId; falling back to tail-follow',
      detail,
    );
  }
  return null;
}

export function createThreadActivityRuns(
  options: ThreadActivityRunsOptions,
): ThreadActivityRuns {
  const entries = new Map<string, RunEntry>();
  const pendingLiveMembers = new Set<string>();
  // Reverse index so migration is one lookup per member instead of a scan
  // over every entry. Rebuilt incrementally as entries take new members.
  const runIdByMember = new Map<string, string>();
  // Summary dependencies are many-to-many. A detached completion feeds the
  // earlier launch run and the later completion-card run, but only the latter
  // owns it for identity. Keeping a separate reverse index lets an in-place
  // status correction invalidate every affected header without corrupting
  // run migration.
  const runIdsBySummaryMember = new Map<string, Set<string>>();
  // Per-run content revision, keyed by runId. Reactive per KEY (SvelteMap),
  // so a member changing inside one run does not invalidate the headers of
  // the other runs on screen. Entries are dropped with their run in
  // `endPass`/`clear`; a missing key reads as 0, which is also what a run
  // that has never seen a member change should report.
  const memberContentRevisions = new SvelteMap<string, number>();
  // See `wholesaleGeneration` on the interface. Reactive and pane-global,
  // which the per-run revisions deliberately are not — this one only moves
  // at settle/prune cadence.
  let wholesaleGeneration = $state(0);
  // Swept entries, reachable by the first and last member each run had, keyed
  // per thread. Two keys because both edges move independently: the older
  // prune takes a run's first members and the recent prune takes its last, and
  // either one surviving is enough to recognize the run when it comes back.
  // Insertion order is the eviction order.
  const archive = new Map<string, ArchivedRun>();
  let claimed = new Set<string>();
  let nextRunId = 1;

  // The run records (docs/architecture/timeline-window-pages.md §6), keyed
  // by the run's first physical member. Publish changes through `spans`.
  const records: ActivityRunRecords = new Map();
  // Loaded member id -> record key, and record key -> the coordinates that
  // bound the run. Both are rebuilt by `syncRunSpans`, which is the one
  // writer: a half-updated index would route a pushed row into a run whose
  // span has already moved.
  const runKeyByMemberId = new Map<string, string>();
  const recordBounds = new Map<string, RunBounds>();
  // Publish the two indexes together when the loaded spans change.
  let spans = $state.raw({ records, members: runKeyByMemberId, revision: 0 });
  let cachedCovered: { rev: number; items: readonly Item[] | undefined; value: ReadonlySet<string> } | null = null;
  let cachedFailed: { rev: number; gen: number; items: readonly Item[] | undefined; value: ReadonlySet<string> } | null = null;

  function publishSpans() {
    cachedCovered = null;
    cachedFailed = null;
    spans = { records, members: runKeyByMemberId, revision: spans.revision + 1 };
    revision += 1;
  }

  const memberFetch: ActivityRunMemberFetch = createActivityRunMemberFetch({
    selection: options.selection,
    threadId: () => options.threadId(),
    shape: () => options.pageShape(),
    records: () => records,
    mountMembers: (record, rows, replaces) => {
      const dropIds = replaces ? loadedMemberIds(record) : EMPTY_ID_SET;
      options.mountRunMembers(rows, dropIds);
      for (const id of dropIds) runKeyByMemberId.delete(id);
    },
    reloadWindow: () => options.reloadWindow(),
    reportFailure: (message, err, silent) =>
      options.reportFetchFailure(message, err, silent),
    onStubApplied: (stub) => {
      const byId = syncRunSpans(options.items(), [stub]);
      const record = records.get(stub.firstItemId);
      const span = record ? spanOfRecord(byId, record) : null;
      return span ? span.items.map(item => item.id) : [];
    },
  });

  /** The ids of the members a record's run currently has loaded. */
  function loadedMemberIds(record: ActivityRunRecord): ReadonlySet<string> {
    const span = spanOfRecord(projectRunSpans(options.items()).spansById, record);
    return new Set(span ? span.items.map((item) => item.id) : []);
  }

  /** Filter and group once; membership and positional bounds use the same view. */
  function projectRunSpans(items: readonly Item[], bounds = options.windowBounds(), stubs: readonly ActivityRunStub[] = []) {
    const lookup = createActivityRunLookup(records, stubs);
    const selection = options.selection?.();
    const includes = (item: Item) => isWindowedTimelineRow(item, selection);
    const windowed = activityRunLoadedItems(items, bounds, lookup, runKeyByMemberId, includes).filter(includes);
    const spansById = new Map<string, ActivityRunSpan>();
    for (const span of groupActivityRunSpans(windowed, includes)) {
      for (const item of span.items) spansById.set(item.id, span);
    }
    return { windowed, spansById };
  }

  /**
   * The span holding a record's run, tried through every id that could
   * still name one of its members: the span the record last saw, then the
   * span its stub was built for, then the run's own edges. A run whose
   * members have all left the window resolves to null and the record goes
   * with them.
   */
  function spanOfRecord(
    spansById: ReadonlyMap<string, ActivityRunSpan>,
    record: ActivityRunRecord,
  ): ActivityRunSpan | null {
    const stub = record.stub;
    const candidates = [
      record.loadedLastItemId,
      record.loadedFirstItemId,
      stub.loadedLastItemId,
      stub.loadedFirstItemId,
      stub.firstItemId,
      stub.lastItemId,
    ];
    for (const id of candidates) {
      if (id === '') continue;
      const span = spansById.get(id);
      if (span) return span;
    }
    return null;
  }

  /**
   * Re-derive every record's loaded span from the pane's window and fold a
   * page's stubs into the records.
   *
   * Order matters: the stubs are folded against the spans the pane holds
   * AFTER the page merged, so a stub that describes a different span (a
   * cursor page that crossed into a held run, a live append the server has
   * not seen) leaves the pane's span standing and the record dirty. An
   * append after the run's newest member moves the stub's newer edge in
   * place instead (`extendOverTailAppend`): nothing the stub counts changed.
   * Records whose run left the window are dropped with their shed rows:
   * the run is no longer in the held window at all, and the has-more flag
   * on that edge covers it.
   *
   * Both revisions move only when this changed a record, its bounds or
   * the member index: every run header reads `revision`, and a live
   * append that extends no held run changes nothing they show.
   */
  function syncRunSpans(
    items: readonly Item[],
    stubs?: readonly ActivityRunStub[] | null,
    bounds = options.windowBounds(),
    opts?: { authoritative?: boolean },
  ): ReadonlyMap<string, ActivityRunSpan> {
    const authoritative = opts?.authoritative === true;
    if (!stubs?.length && records.size === 0) {
      // No record to re-point and no stub to fold; the indexes derived
      // from records only need emptying.
      if (runKeyByMemberId.size === 0 && recordBounds.size === 0) return NO_RUN_SPANS;
      runKeyByMemberId.clear();
      recordBounds.clear();
      publishSpans();
      return NO_RUN_SPANS;
    }
    let changed = false;
    const dropRecord = (key: string) => {
      const existing = records.get(key);
      if (existing) existing.cutVersion += 1;
      records.delete(key);
      recordBounds.delete(key);
      changed = true;
    };

    if (authoritative && records.size > 0) {
      const incomingByKey = new Map((stubs ?? []).map((stub) => [stub.firstItemId, stub]));
      for (const [key, record] of Array.from(records)) {
        const incoming = incomingByKey.get(key);
        if (!incoming) {
          dropRecord(key);
        } else if (
          incoming.firstTurnIndex !== record.stub.firstTurnIndex
          || incoming.firstItemIndex !== record.stub.firstItemIndex
        ) {
          // Fence pre-replacement member fetches when the run's coordinates
          // were rewritten; same-run refreshes preserve in-flight reader
          // boundary fetches whose requested edge still matches.
          record.cutVersion += 1;
        }
      }
      if (!stubs?.length) {
        if (runKeyByMemberId.size > 0) {
          runKeyByMemberId.clear();
          changed = true;
        }
        if (changed) publishSpans();
        return NO_RUN_SPANS;
      }
    }

    const { windowed, spansById } = projectRunSpans(items, bounds, stubs ?? undefined);
    const positionById = new Map<string, number>();
    for (let index = 0; index < windowed.length; index += 1) positionById.set(windowed[index].id, index);

    // Claimed so two records cannot describe one span: a run whose first
    // member changed identity, or two runs merged by a removed row between
    // them, would otherwise be counted twice in the held window. The record
    // whose run starts first wins, since its first member is the merged
    // run's, and the others are dropped. The winner's stub does not count
    // the losers' members, so it goes dirty before its span is moved: one
    // stub refresh rather than a wrong digest.
    const claimed = new Map<string, { key: string; record: ActivityRunRecord; span: ActivityRunSpan }>();
    const resolvedSpans = new Map<string, ActivityRunSpan | null>();

    for (const stub of stubs ?? []) {
      const span = spansById.get(stub.loadedLastItemId)
        ?? spansById.get(stub.loadedFirstItemId)
        ?? (records.has(stub.firstItemId)
          ? spanOfRecord(spansById, records.get(stub.firstItemId)!)
          : null);
      foldPageStub(records, stub, span);
      resolvedSpans.set(stub.firstItemId, span);
      changed = true;
    }

    for (const [key, record] of Array.from(records)) {
      const span = resolvedSpans.has(key)
        ? resolvedSpans.get(key)!
        : spanOfRecord(spansById, record);
      if (!span) {
        dropRecord(key);
        continue;
      }
      const claim = { key, record, span };
      const owner = claimed.get(span.firstItemId);
      if (!owner) {
        claimed.set(span.firstItemId, claim);
        continue;
      }
      const [winner, loser] = compareTimelinePositions(runStart(record), runStart(owner.record)) < 0
        ? [claim, owner]
        : [owner, claim];
      claimed.set(span.firstItemId, winner);
      invalidateActivityRun(winner.record);
      // The winner's run holds the loser's, so its refresh settles the
      // loser's refused rows too.
      if (loser.record.refusedThrough) noteRefusedRow(winner.record, loser.record.refusedThrough);
      dropRecord(loser.key);
    }

    for (const { key, record, span } of claimed.values()) {
      if (extendOverTailAppend(record, span) || noteSpanMoved(record, span)) changed = true;
      const first = positionById.get(span.firstItemId);
      const last = positionById.get(span.lastItemId);
      if (first === undefined || last === undefined) {
        // Only reachable if a span named a row the filter excluded, which
        // `groupActivityRunSpans` cannot produce. Drop rather than store
        // bounds nothing can be compared against.
        dropRecord(key);
        continue;
      }
      const next = {
        first: coordinateOf(windowed[first]),
        last: coordinateOf(windowed[last]),
      };
      const previous = recordBounds.get(key);
      if (!previous
        || compareTimelinePositions(previous.first, next.first) !== 0
        || compareTimelinePositions(previous.last, next.last) !== 0) {
        recordBounds.set(key, next);
        changed = true;
      }
    }

    const memberKeys = new Map<string, string>();
    for (const [key, record] of records) {
      const span = spanOfRecord(spansById, record);
      if (!span) continue;
      for (const item of span.items) memberKeys.set(item.id, key);
    }
    let membersChanged = memberKeys.size !== runKeyByMemberId.size;
    if (!membersChanged) {
      for (const [id, key] of memberKeys) {
        if (runKeyByMemberId.get(id) === key) continue;
        membersChanged = true;
        break;
      }
    }
    if (membersChanged) {
      runKeyByMemberId.clear();
      for (const [id, key] of memberKeys) runKeyByMemberId.set(id, key);
      changed = true;
    }
    for (const record of records.values()) {
      if (record.dirty) {
        memberFetch.scheduleRefresh();
        break;
      }
    }
    if (changed) publishSpans();
    return spansById;
  }

  function coordinateOf(item: Item): TimelinePosition {
    return { turnIndex: item.turnIndex, itemIndex: item.itemIndex };
  }

  /**
   * Account for a conversation revert/cut: drop runs wholly at or after the
   * cut, invalidate split runs that still hold rows, and return true when a
   * split cut removed every loaded member of a surviving run so the window
   * owner can issue one recoverable reload.
   */
  function applyConversationCut(
    remainingItems: readonly Item[],
    cut?: { turnIndex: number; keptAnchorTurnItemIds: ReadonlySet<string> },
  ): boolean {
    if (records.size === 0) return false;
    let changed = false;
    let needsRefresh = false;
    let splitEmptied = false;
    const remainingSpans = projectRunSpans(remainingItems, { oldest: null, newest: null }).spansById;
    for (const [key, record] of Array.from(records)) {
      const stub = record.stub;
      const drop = !cut
        ? remainingItems.length === 0
        : stub.firstTurnIndex > cut.turnIndex
          || (stub.firstTurnIndex === cut.turnIndex && !cut.keptAnchorTurnItemIds.has(stub.firstItemId));
      if (drop) {
        record.cutVersion += 1;
        records.delete(key);
        recordBounds.delete(key);
        for (const [memberId, ownerKey] of Array.from(runKeyByMemberId)) {
          if (ownerKey === key) runKeyByMemberId.delete(memberId);
        }
        changed = true;
        continue;
      }
      if (!cut || stub.lastTurnIndex < cut.turnIndex
        || (stub.lastTurnIndex === cut.turnIndex && cut.keptAnchorTurnItemIds.has(stub.lastItemId))) {
        continue;
      }
      record.cutVersion += 1;
      const surviving = spanOfRecord(remainingSpans, record);
      if (!surviving) {
        records.delete(key);
        recordBounds.delete(key);
        for (const [memberId, ownerKey] of Array.from(runKeyByMemberId)) {
          if (ownerKey === key) runKeyByMemberId.delete(memberId);
        }
        splitEmptied = true;
        changed = true;
        continue;
      }
      record.loadedFirstItemId = surviving.firstItemId;
      record.loadedLastItemId = surviving.lastItemId;
      invalidateActivityRun(record);
      needsRefresh = true;
      changed = true;
    }
    if (!changed) return false;
    if (!splitEmptied && needsRefresh) memberFetch.scheduleRefresh();
    publishSpans();
    return splitEmptied;
  }

  /**
   * Account for a window cut.
   *
   * The cut moves the window's edges only across rows the pane holds, so
   * every run is in one of three states afterwards, and each is handled
   * here rather than by the cut:
   *
   *  - gone entirely: the record is dropped with the rows. The run is out
   *    of the held window and the has-more flag on that edge covers it.
   *  - unchanged: nothing to do.
   *  - straddling the OLDER edge: the members before the cut are shed —
   *    narrow copies, taken here because the fields they keep only exist
   *    while the `Item` does — and the record survives to keep counting
   *    them. `shedOlderMembers` refuses any other shape, which is what
   *    stops a newer-edge cut (`keepWindowNearReader` drops such a run
   *    whole instead) from silently losing rows out of the digest.
   */
  function applyWindowCut(
    previousItems: readonly Item[],
    nextItems: readonly Item[],
    bounds = options.windowBounds(),
  ): void {
    if (records.size === 0) return;
    const previousSpans = projectRunSpans(previousItems, bounds).spansById;
    const nextBounds: RunWindowBounds = {
      oldest: nextItems.length > 0 ? coordinateOf(nextItems[0]) : null,
      newest: nextItems.length > 0 ? coordinateOf(nextItems[nextItems.length - 1]) : null,
    };
    const nextSpans = projectRunSpans(nextItems, nextBounds).spansById;
    let changed = false;
    for (const [key, record] of Array.from(records)) {
      const before = spanOfRecord(previousSpans, record);
      const after = spanOfRecord(nextSpans, record);
      if (!before) continue;
      if (!after) {
        record.cutVersion += 1;
        records.delete(key);
        recordBounds.delete(key);
        for (const item of before.items) {
          if (runKeyByMemberId.get(item.id) === key) runKeyByMemberId.delete(item.id);
        }
        changed = true;
        continue;
      }
      if (before.firstItemId === after.firstItemId
        && before.lastItemId === after.lastItemId) continue;
      record.cutVersion += 1;
      changed = true;
      if (before.lastItemId !== after.lastItemId) {
        // The cut took members off the run's NEWER end, which only
        // happens for a run bigger than the whole retention target
        // (`snapCutEdgesOffRuns`). Shed rows are contiguous with the
        // span's OLDER side, so there is nowhere to record these: the
        // record keeps the shorter span and goes dirty, and the
        // debounced stub refresh restates what now follows it. The
        // header under-counts on that side until it lands, and the pane
        // describes no held window meanwhile.
        record.loadedFirstItemId = after.firstItemId;
        record.loadedLastItemId = after.lastItemId;
        invalidateActivityRun(record);
        memberFetch.scheduleRefresh();
        continue;
      }
      const keptIds = new Set(after.items.map((item) => item.id));
      const dropped = before.items.filter((item) => !keptIds.has(item.id));
      shedOlderMembers(record, dropped, after.firstItemId, after.lastItemId);
    }
    if (!changed) return;
    publishSpans();
  }

  /**
   * The run `item` belongs to without the pane holding it, or null (see
   * the interface). Both rules require the stub to count members on the
   * row's side of the loaded span: a live row appended past the newest
   * member of a run whose span ends there is not covered, and appends and
   * extends the span (`extendOverTailAppend`).
   */
  function runCoveringUnshipped(item: Item, batch: readonly Item[]): string | null {
    const selection = options.selection?.();
    if (!isWindowedTimelineRow(item, selection)) return null;
    const held = options.items();
    for (const [key, record] of records) {
      const bounds = recordBounds.get(key);
      if (!bounds) continue;
      if (coversUnshipped(record.stub, record.shed.length, bounds, item)
        || continuesUnshippedEnd(record.stub, item, held, batch, selection)) return key;
    }
    return null;
  }

  /**
   * The run a jump target lies in without the pane holding it: between the
   * run's edges, on a side the pane does not hold. A target past the newer
   * edge could be anywhere after the window, and is the window slice's.
   */
  function runHoldingUnshipped(item: Item): string | null {
    if (!isWindowedTimelineRow(item, options.selection?.())) return null;
    for (const [key, record] of records) {
      const bounds = recordBounds.get(key);
      if (bounds && coversUnshipped(record.stub, record.shed.length, bounds, item)) return key;
    }
    return null;
  }

  function admitCarriedRows(
    rows: Item[],
    page: readonly Item[],
    stubs: readonly ActivityRunStub[] | null | undefined,
  ): { items: Item[]; refusals: readonly RunRefusal[] } {
    if (!stubs?.length) return { items: rows, refusals: NO_REFUSALS };
    const pageById = new Map(page.map(item => [item.id, item]));
    const selection = options.selection?.();
    const carried = rows.filter(item => !pageById.has(item.id) && isWindowedTimelineRow(item, selection));
    if (carried.length === 0) return { items: rows, refusals: NO_REFUSALS };
    // A page's stub describes the span the page shipped, which is where
    // the run's record sits once the page is folded.
    const runs: { key: string; stub: ActivityRunStub; bounds: RunBounds }[] = [];
    for (const stub of stubs) {
      const first = pageById.get(stub.loadedFirstItemId);
      const last = pageById.get(stub.loadedLastItemId);
      if (first && last) runs.push({ key: stub.firstItemId, stub, bounds: { first, last } });
    }
    const refusals: RunRefusal[] = [];
    for (const item of carried) {
      const run = runs.find(({ stub, bounds }) => coversUnshipped(stub, 0, bounds, item)
        || continuesUnshippedEnd(stub, item, rows, NO_ITEMS, selection));
      if (run) refusals.push({ runKey: run.key, item });
    }
    if (refusals.length === 0) return { items: rows, refusals: NO_REFUSALS };
    const refused = new Set(refusals.map(refusal => refusal.item.id));
    return { items: rows.filter(item => !refused.has(item.id)), refusals };
  }

  // Collapse state and the mount window both ride on the projected node, so
  // both have to be able to trigger a rebuild; a focus request bumps it too,
  // because a jump can target an item the current window already holds and
  // would otherwise change nothing the row could notice. So does a change
  // to what a run's record says about the members the pane does not hold
  // (a page's stubs folded, a members answer, a cut's shed rows, a live
  // append that re-points a held run): the node's counts and the header's
  // facts derive from it and no row moves for a `limit: 0` refresh. A live
  // member reaching the verified tail bumps it once (`noteLiveAppend`).
  // Every run header reads it, so a sync or cut that changes no record
  // leaves it alone. Scroll snapshots are excluded on purpose: they move
  // every inner scroll frame and nothing on the node reads them.
  let revision = $state(0);

  // Creation lives here and nowhere else. A run comes into existence by being
  // projected, so every id a caller can hold already has an entry; a mutator
  // that minted one instead would seed state for whichever run later happens
  // to mint that id, and would resurrect an entry `clear()` just archived.
  function ensureEntry(runId: string, threadId: string): RunEntry {
    let entry = entries.get(runId);
    if (!entry) {
      entry = emptyEntry(threadId);
      entries.set(runId, entry);
    }
    return entry;
  }

  /**
   * Allocation-free "definitely unchanged" probe: walks `rowMemberIds` in
   * row order against the stored ordered list. `true` means the sequences
   * match position for position, so the rebuild below would produce an
   * identical set — the caller can skip it, which is what keeps a
   * projection pass from re-allocating two Sets and re-writing two reverse
   * indexes for every SETTLED run in the window on every structural bump
   * (measured at 46MB/min of allocation during a tool-call burn,
   * 2026-08-25). Indexed loops on purpose: the first cut walked a generator
   * against the Set's iterator and the IteratorResult objects it minted
   * were their own ~10MB/min churn line.
   *
   * `false` only means "take the slow path". A repeated id in the input
   * dedupes to one stored member, so it reads here as a mismatch even when
   * the rebuilt set would come out identical — the slow path then does its
   * own dedupe-aware compare and reaches the right `changed` verdict. That
   * costs the fast path nothing in correctness: a false mismatch falls back
   * to exactly the code that always ran.
   */
  function membersDefinitelyUnchanged(
    stored: readonly string[],
    rowMemberIds: readonly (readonly string[])[],
  ): boolean {
    let i = 0;
    for (let row = 0; row < rowMemberIds.length; row += 1) {
      const ids = rowMemberIds[row];
      for (let j = 0; j < ids.length; j += 1) {
        if (stored[i] !== ids[j]) return false;
        i += 1;
      }
    }
    return i === stored.length;
  }

  /** Same probe for the summary sequence, which is already flat. */
  function summaryDefinitelyUnchanged(
    stored: readonly string[],
    summaryItemIds: readonly string[],
  ): boolean {
    if (stored.length !== summaryItemIds.length) return false;
    for (let i = 0; i < summaryItemIds.length; i += 1) {
      if (stored[i] !== summaryItemIds[i]) return false;
    }
    return true;
  }

  function indexMembers(
    entry: RunEntry,
    runId: string,
    rowMemberIds: readonly (readonly string[])[],
    summaryItemIds: readonly string[],
  ): void {
    // Fast path: both sequences match the stored lists positionally, so the
    // rebuild below is a no-op — same sets, same reverse indexes, no epoch
    // bump. Skipping it means a settled run costs zero allocation per pass.
    if (
      membersDefinitelyUnchanged(entry.membersList, rowMemberIds)
      && summaryDefinitelyUnchanged(entry.summaryList, summaryItemIds)
    ) {
      return;
    }

    // Built before the old set is torn down so membership can be compared:
    // the header stamps its summary with `membershipEpoch` rather than
    // walking the ids, and a swap that preserved the count would otherwise
    // be invisible to it.
    //
    // Compared POSITIONALLY, not as a set. `Set` iterates in insertion
    // order and insertion here follows row order, so the stored set IS the
    // ordered identity. Summary dependencies are compared separately below,
    // in the order the header reads them: the running label is the LAST active
    // item, so the same ids arriving in a different order is a different
    // summary. A set-equality test would leave the header naming a tool that
    // is no longer the one in flight.
    const next = new Set<string>();
    const nextList: string[] = [];
    const previous = entry.members.values();
    let changed = false;
    for (const row of rowMemberIds) {
      for (const id of row) {
        // Deduped first, so the walk compares the same sequence the set
        // stores; a repeated id must not advance the old iterator twice.
        if (next.has(id)) continue;
        next.add(id);
        nextList.push(id);
        if (!changed && previous.next().value !== id) changed = true;
      }
    }
    // A shrink whose survivors kept their order matches position for
    // position and would otherwise read as unchanged; anything left in the
    // old iterator is a member this pass dropped.
    if (!changed && previous.next().done !== true) changed = true;
    for (const id of entry.members) {
      if (runIdByMember.get(id) === runId) runIdByMember.delete(id);
    }
    entry.members = next;
    entry.membersList = nextList;
    for (const id of next) runIdByMember.set(id, runId);

    const nextSummary = new Set(summaryItemIds);
    const nextSummaryList: string[] = [];
    const previousSummary = entry.summaryMembers.values();
    let summaryChanged = false;
    for (const id of nextSummary) {
      nextSummaryList.push(id);
      if (!summaryChanged && previousSummary.next().value !== id) {
        summaryChanged = true;
      }
    }
    if (!summaryChanged && previousSummary.next().done !== true) {
      summaryChanged = true;
    }
    for (const id of entry.summaryMembers) {
      const runIds = runIdsBySummaryMember.get(id);
      if (!runIds) continue;
      runIds.delete(runId);
      if (runIds.size === 0) runIdsBySummaryMember.delete(id);
    }
    entry.summaryMembers = nextSummary;
    entry.summaryList = nextSummaryList;
    for (const id of nextSummary) {
      let runIds = runIdsBySummaryMember.get(id);
      if (!runIds) {
        runIds = new Set();
        runIdsBySummaryMember.set(id, runIds);
      }
      runIds.add(runId);
    }
    if (changed || summaryChanged) entry.membershipEpoch += 1;
  }

  function beginPass(): void {
    claimed = new Set();
  }

  function claimRunId(
    rowMemberIds: readonly (readonly string[])[],
    threadId: string,
  ): string {
    // Earliest matching member wins. That is what makes a split deterministic:
    // the entry follows the sub-run holding its previous first member, and the
    // other sub-run starts fresh as collapsed. On a merge the
    // earliest-positioned entry survives and the later one is swept.
    for (const row of rowMemberIds) {
      for (const id of row) {
        const candidate = runIdByMember.get(id);
        if (candidate && !claimed.has(candidate)) return candidate;
      }
    }
    // A live entry always beats an archived one — it is the same run still
    // going — so the archive is only consulted once the live scan comes up
    // empty, and over the whole membership rather than per member.
    const minted = `r${nextRunId}`;
    nextRunId += 1;
    for (const row of rowMemberIds) {
      for (const id of row) {
        const revived = archive.get(archiveKey(threadId, id));
        if (!revived) continue;
        for (const key of revived.keys) archive.delete(key);
        entries.set(minted, {
          threadId,
          members: new Set(),
          membersList: [],
          summaryMembers: new Set(),
          summaryList: [],
          membershipEpoch: 0,
          collapsed: revived.collapsed,
          clipOpen: true,
          openedLive: false,
          scroll: revived.scroll,
          windowRows: revived.windowRows,
          windowStartItemId: revived.windowStartItemId,
          focus: null,
          runFirstItemId: null,
        });
        return minted;
      }
    }
    return minted;
  }

  /**
   * Park an entry's state where a later pass can find it again. Entries with
   * nothing explicit on them are dropped: reviving one would hand back the
   * same defaults a fresh entry produces, at the cost of an archive slot a
   * real override could have used.
   *
   * Only the run's FIRST and LAST member can find it again. A reload that
   * lands on neither — a jump into the middle of a long run, whose window
   * loads only interior rows — gets a default run instead. Accepted: keying
   * every member would scale the archive with run length, and the loss is one
   * collapse override, recoverable with one click.
   */
  function archiveEntry(entry: RunEntry): void {
    if (
      entry.collapsed === null
      && entry.windowRows === null
      && entry.windowStartItemId === null
      && entry.scroll === null
    ) {
      return;
    }
    const ids = entry.membersList;
    if (ids.length === 0) return;
    const firstKey = archiveKey(entry.threadId, ids[0]);
    const lastKey = archiveKey(entry.threadId, ids[ids.length - 1]);
    const keys = firstKey === lastKey ? [firstKey] : [firstKey, lastKey];
    const record: ArchivedRun = {
      keys,
      threadId: entry.threadId,
      collapsed: entry.collapsed,
      scroll: entry.scroll,
      windowRows: entry.windowRows,
      windowStartItemId: entry.windowStartItemId,
    };
    for (const key of keys) {
      archive.delete(key);
      archive.set(key, record);
    }
    while (archive.size > ARCHIVE_MAX_KEYS) {
      const oldest = archive.keys().next().value;
      if (oldest === undefined) break;
      archive.delete(oldest);
    }
  }

  function resolve(
    rowMemberIds: readonly (readonly string[])[],
    threadId: string,
    summaryItemIds?: readonly string[],
  ): ActivityRunResolution {
    const runId = claimRunId(rowMemberIds, threadId);
    claimed.add(runId);
    const entry = ensureEntry(runId, threadId);
    for (const row of rowMemberIds) {
      for (const id of row) {
        if (pendingLiveMembers.delete(id) && entry.collapsed === null) entry.openedLive = true;
      }
    }
    indexMembers(
      entry,
      runId,
      rowMemberIds,
      summaryItemIds ?? rowMemberIds.flat(),
    );
    // A run never mounts more than it has. The stored size only exists once
    // the user has pulled in another chunk or a jump has relocated the
    // window; until then it tracks the current setting, so changing the
    // setting applies on the next pass.
    const rows = Math.min(
      rowMemberIds.length,
      Math.max(1, entry.windowRows ?? options.windowRows()),
    );
    const tailFrom = rowMemberIds.length - rows;
    let mountedFrom = tailFrom;
    if (entry.windowStartItemId !== null) {
      const anchored = rowIndexOfMember(rowMemberIds, entry.windowStartItemId);
      if (anchored < 0) {
        // The anchor row is gone — an older-side prune took it, or a
        // payloadKind flip split the run and it landed on the other side.
        // There is nothing left to hold, so the window follows the tail again.
        // Not a contract violation: an anchor that was never resolvable is
        // refused at the write (`resolvableAnchor`), so reaching here means
        // the run really did lose a row it used to have.
        entry.windowStartItemId = null;
      } else {
        // Clamped so a late anchor still mounts a full window. Deliberately
        // NOT released when the tail catches up: an anchor means "the reader
        // is up here", which is a fact about the reader, not about geometry.
        // `ActivityRun.svelte` releases it when they return to the clip's
        // bottom — that is what resumes tail-following for a jumped-into or
        // scrolled-up run.
        mountedFrom = Math.min(anchored, tailFrom);
      }
    }
    // Re-link the entry to its run record every pass. The two identities
    // are minted by different authorities (the runId survives the window's
    // edges moving; the record key is the run's first physical member), so
    // the link is derived from the member index rather than stored once.
    entry.runFirstItemId = null;
    for (const row of rowMemberIds) {
      for (const id of row) {
        const key = runKeyByMemberId.get(id);
        if (key !== undefined) {
          entry.runFirstItemId = key;
          break;
        }
      }
      if (entry.runFirstItemId !== null) break;
    }
    const record = entry.runFirstItemId === null
      ? undefined
      : records.get(entry.runFirstItemId);
    // No record means no stub: the pane holds this run whole, so every
    // count is the loaded membership and neither side has anything
    // unshipped.
    const facts = record ? stubFacts(record) : null;
    const loadedIds = entry.membersList;
    return {
      runId,
      mountedFrom,
      mountedRows: rows,
      membershipEpoch: entry.membershipEpoch,
      memberCount: facts?.memberCount ?? loadedIds.length,
      unshippedBefore: facts?.unshippedBefore ?? 0,
      unshippedAfter: facts?.unshippedAfter ?? 0,
      loadedFirstItemId: facts?.loadedFirstItemId ?? (loadedIds[0] ?? ''),
      loadedLastItemId:
        facts?.loadedLastItemId ?? (loadedIds[loadedIds.length - 1] ?? ''),
    };
  }

  function endPass(): void {
    // Deleting during iteration is safe on a JS Map (the iterator skips
    // removed entries); no defensive copy needed at pass cadence.
    for (const [runId, entry] of entries) {
      if (claimed.has(runId)) continue;
      archiveEntry(entry);
      for (const id of entry.members) {
        if (runIdByMember.get(id) === runId) runIdByMember.delete(id);
      }
      for (const id of entry.summaryMembers) {
        const runIds = runIdsBySummaryMember.get(id);
        if (!runIds) continue;
        runIds.delete(runId);
        if (runIds.size === 0) runIdsBySummaryMember.delete(id);
      }
      entries.delete(runId);
      // Not archived: the revision only means "something changed since the
      // last render", and a run coming back from the archive re-renders
      // from scratch anyway. Keeping it would grow with every swept run.
      memberContentRevisions.delete(runId);
    }
  }

  function memberContentRevision(runId: string): number {
    return memberContentRevisions.get(runId) ?? 0;
  }

  function noteMemberContentChanged(itemId: string): void {
    const runIds = runIdsBySummaryMember.get(itemId);
    if (!runIds) return;
    for (const runId of runIds) {
      memberContentRevisions.set(runId, (memberContentRevisions.get(runId) ?? 0) + 1);
    }
  }

  function noteWholesaleReplace(): void {
    wholesaleGeneration += 1;
    if (pendingLiveMembers.size > 0) {
      const retained = new Set(options.items().map(item => item.id));
      for (const id of pendingLiveMembers) {
        if (!retained.has(id)) pendingLiveMembers.delete(id);
      }
    }
  }

  function noteLiveAppend(items: readonly Item[], previousTail: Item | undefined): void {
    if (!options.windowVerified()) return;
    let changed = false;
    for (const item of items) {
      if (item.threadId !== options.threadId()
        || (previousTail && compareTimelinePositions(item, previousTail) <= 0)
        || !isActivityRunMemberRow(item)) continue;
      pendingLiveMembers.add(item.id);
      changed = true;
    }
    if (changed) revision += 1;
  }

  function noteMemberHidden(itemId: string): void {
    pendingLiveMembers.delete(itemId);
  }

  function collapsedFor(runId: string, atTail: boolean, run: ActivityRunCollapseFacts): boolean {
    const entry = entries.get(runId);
    const collapsed = resolveCollapsed(entry, atTail, run);
    // The resolved answer IS clip presence — the row renders its clip from
    // exactly this — and only this resolution sees all inputs, so it
    // records its own answer rather than having the row report back what it
    // was just told (see the field's declaration).
    if (entry) entry.clipOpen = !collapsed;
    return collapsed;
  }

  /** A member of the run, held or not, is marked as a posts turn's. */
  function isPostsRun(entry: RunEntry | undefined, run: ActivityRunCollapseFacts): boolean {
    if (run.marked) return true;
    const record = entry?.runFirstItemId ? records.get(entry.runFirstItemId) : undefined;
    return record !== undefined && unheldPosts(record);
  }

  /** Whether a pending prompt names a loaded, shed, or edge-stub member of this run. */
  function isPromptedRun(entry: RunEntry | undefined, run: ActivityRunCollapseFacts): boolean {
    if (run.prompted) return true;
    const ids = run.promptedItemIds;
    if (!ids || ids.size === 0 || !entry?.runFirstItemId) return false;
    const record = records.get(entry.runFirstItemId);
    if (!record) return false;
    if (ids.has(record.stub.firstItemId) || ids.has(record.stub.lastItemId)) return true;
    return record.shed.some((row) => ids.has(row.id));
  }

  function resolveCollapsed(
    entry: RunEntry | undefined,
    atTail: boolean,
    run: ActivityRunCollapseFacts,
  ): boolean {
    // An answer about THIS run beats everything, including tail-ness, the
    // setting and a pending prompt. A reader who collapses the run they are
    // watching means now, and one who expands a run in always-collapsed
    // mode sees it open at once.
    const override = entry?.collapsed;
    if (override !== null && override !== undefined) return override;
    // A posts run holds what the turn did not post, so it takes neither
    // default: collapsed wherever it sits, open only while a pending prompt
    // names one of its members, because the prompt asks about that member.
    // Always-collapsed mode (`activityRunLiveDefault === 'collapsed'`):
    // live/tail runs stay closed. Neither records an `openedLive` hold, and
    // both clear one recorded before (switching into this mode, or the run
    // gaining a posts member) so it cannot linger in `openedLiveRunIds()` or
    // pop the run back open later.
    const posts = isPostsRun(entry, run);
    if (posts || !options.openLive()) {
      if (entry?.openedLive) {
        entry.openedLive = false;
        forgetInnerPosition(entry);
      }
      return !(posts && isPromptedRun(entry, run));
    }
    // Nobody has answered for it, and this is the timeline's newest revealed
    // run — it shows its work, recorded, because rendering open is a
    // commitment that outlives the moment: snapping shut on the exact frame
    // the run settles (or on its very FIRST render, when the wire raced the
    // reveal and the closing prose arrived before the run's first projection
    // pass — the sampled-liveness race, 2026-08-18) would hide a viewport of
    // content the reader was watching stream. This is the whole reason the
    // parameter exists: the registry cannot know where the run sits, which is
    // a claim about nodes it never reads, and it is deliberately an input to
    // the FALLBACK only. The caller states tail-ness rather than liveness on
    // purpose — see `ActivityRunIdentity.collapsedFor`.
    //
    // Recorded only from a verified window (`windowVerified`): a cached
    // paint's tail run renders open on the same guess the paint is, but a
    // hold written from that guess would keep a displaced run open after
    // the sync replaced the window. The pass that follows verification
    // re-resolves the tail and records it then.
    if (atTail) {
      if (entry && options.windowVerified()) entry.openedLive = true;
      return false;
    }
    // Settled, but it opened as a live run and nobody has reconciled that yet.
    // It keeps rendering open until the timeline's auto-collapse gate releases
    // it off-screen (`releaseOpenedLive`) or the reader answers directly.
    if (entry?.openedLive) return false;
    // Historical runs always default to collapsed.
    return true;
  }

  function writeCollapsed(runId: string, collapsed: boolean): void {
    const entry = entries.get(runId);
    if (!entry) return;
    // An explicit answer retires the open-because-live hold even when the
    // rendered state does not change: the hold exists to avoid moving things
    // under a reader, and the reader just spoke. A run still live re-records
    // it if this override is later dropped while it is still filling.
    entry.openedLive = false;
    if (entry.collapsed === collapsed) return;
    entry.collapsed = collapsed;
    if (collapsed) forgetInnerPosition(entry);
    else entry.clipOpen = true;
    revision += 1;
  }

  function setCollapsed(runId: string, collapsed: boolean): void {
    withViewportBottomHeld(options.scrollController(), () => {
      writeCollapsed(runId, collapsed);
    }, { source: 'reader', runId });
  }

  /**
   * Drop where the reader was INSIDE a run, because the run is becoming a
   * chip and there is no inside any more.
   *
   * Both halves say the same thing. The scroll offset is what the clip
   * restores on expand, and keeping it would reopen the run mid-list — at an
   * offset the reader last saw before deciding they were done with it, which
   * on a live run is behind everything that has arrived since. The window
   * anchor is the pin that says "the reader is up here"; leaving it would hold
   * the mounted window away from the tail while the clip sits at its bottom,
   * so the newest activity would not even be mounted to land on. An expanded
   * run therefore opens where a never-scrolled one does: its newest row, which
   * is the reason it is on screen.
   *
   * NOT the row-count override. That is how many rows the reader asked to
   * mount, which the chip does not contradict, and re-collapsing a run should
   * not quietly undo chunks they paged in.
   */
  function forgetInnerPosition(entry: RunEntry): void {
    entry.scroll = null;
    entry.windowStartItemId = null;
    // Said here rather than at each call site because every caller means the
    // same thing by it: the clip is going away. A run whose clip survives the
    // collapse (it still holds the tail) re-states that from its mounted row,
    // which is the only place that can know.
    entry.clipOpen = false;
  }

  function coveredTaskIds(extraItems?: readonly Item[]): ReadonlySet<string> {
    const rev = spans.revision;
    if (cachedCovered && cachedCovered.rev === rev && cachedCovered.items === extraItems) {
      return cachedCovered.value;
    }
    const out = coveredTaskIdsOfRecords(spans.records);
    if (extraItems?.length) {
      for (const id of completedCommandTaskIds(extraItems)) out.add(id);
    }
    cachedCovered = { rev, items: extraItems, value: out };
    return out;
  }

  function coveredTaskItemId(taskId: string): string | null {
    if (!taskId) return null;
    return coveredTasksOfRecords(spans.records).get(taskId) ?? null;
  }

  function failedOutOfRunLaunchIds(extraItems?: readonly Item[]): ReadonlySet<string> {
    const rev = spans.revision;
    const gen = wholesaleGeneration;
    if (cachedFailed && cachedFailed.rev === rev && cachedFailed.gen === gen && cachedFailed.items === extraItems) {
      return cachedFailed.value;
    }
    const out = failedCompletionLaunchesOfRecords(spans.records);
    if (extraItems?.length) {
      for (const item of extraItems) {
        if (
          item.kind === 'tool_completion'
          && item.completionOf
          && completionEndsLaunch(item)
          && (item.status === 'errored' || item.status === 'killed')
        ) {
          out.add(item.completionOf);
        }
      }
    }
    cachedFailed = { rev, gen, items: extraItems, value: out };
    return out;
  }

  function markUnshippedRunningDirty(): void {
    let dirtyAny = false;
    for (const record of records.values()) {
      if (record.stub.runningBefore || record.stub.runningAfter
        || record.shed.some((row) => (row.status === 'running' || row.status === 'streaming') && !row.settledBackground)) {
        invalidateActivityRun(record);
        dirtyAny = true;
      }
    }
    if (dirtyAny) memberFetch.scheduleRefresh();
  }

  return {
    get windowRevision() { return spans.revision; },
    loadedItems: (items) => {
      const { records, members } = spans;
      const selection = options.selection?.();
      return activityRunLoadedItems(items, options.windowBounds(), createActivityRunLookup(records, []),
        members, item => isWindowedTimelineRow(item, selection));
    },
    coveredTaskIds,
    coveredTaskItemId,
    failedOutOfRunLaunchIds,
    markUnshippedRunningDirty,
    get revision() {
      return revision;
    },
    beginPass,
    resolve,
    collapsedFor,
    endPass,
    memberContentRevision,
    noteMemberContentChanged,
    get wholesaleGeneration() {
      return wholesaleGeneration;
    },
    noteWholesaleReplace,
    noteLiveAppend,
    noteMemberHidden,
    setCollapsed,
    expandForReveal: (runId) => {
      writeCollapsed(runId, false);
    },
    scrollSnapshot: (runId) => entries.get(runId)?.scroll ?? null,
    saveScrollSnapshot: (runId, snapshot) => {
      // A row torn down AFTER its registry was cleared has nothing to save
      // into: `clear()` already archived the last per-frame snapshot, and
      // creating an entry here would leave a memberless ghost behind.
      const entry = entries.get(runId);
      if (!entry) return;
      // A run with no clip has no inner position to record, and the row that
      // just lost its clip tears it down THROUGH this method — so the refusal
      // has to live here rather than at the one call site. Without it the
      // teardown would write back the offset `forgetInnerPosition` just
      // dropped (0, since a detached element reports no scroll), and every
      // collapse-then-expand would reopen the run at its first row.
      //
      // `clipOpen`, not `collapsed`: those said the same thing until a
      // collapsed run began keeping its clip open while it holds the tail. A
      // live run refused here would be reset to its newest row the moment it
      // stopped being live, yanking a reader who had scrolled up inside it.
      if (!entry.clipOpen) return;
      entry.scroll = snapshot;
    },
    openedLiveRunIds: () => {
      const held: string[] = [];
      for (const [runId, entry] of entries) {
        if (entry.openedLive) held.push(runId);
      }
      return held;
    },
    releaseOpenedLive: (runIds) => {
      // The gate can hand over ids whose entries a projection pass swept
      // between capture and release; filtering here (rather than trusting
      // callers to) is what keeps "a batch with nothing to do never opens a
      // transaction" a property of the API. The transaction is not free even
      // when its change moves nothing: it pauses the spring for two frames
      // and ends any older hold's restore, so it must only run when pixels
      // actually move.
      const releasable = runIds.filter((runId) => entries.get(runId)?.openedLive);
      if (releasable.length === 0) return;
      withViewportBottomHeld(
        options.scrollController(),
        () => {
          for (const runId of releasable) {
            const entry = entries.get(runId)!;
            entry.openedLive = false;
            forgetInnerPosition(entry);
            revision += 1;
          }
        },
        { source: 'automatic', runIds: releasable },
      );
    },
    setMountWindow: (runId, window) => {
      const entry = entries.get(runId);
      if (!entry) return;
      const anchor = resolvableAnchor(entry, runId, window.startItemId);
      if (entry.windowRows === window.rows
        && entry.windowStartItemId === anchor) return;
      entry.windowRows = window.rows;
      entry.windowStartItemId = anchor;
      revision += 1;
    },
    setWindowAnchor: (runId, anchorItemId) => {
      const entry = entries.get(runId);
      if (!entry) return;
      const anchor = resolvableAnchor(entry, runId, anchorItemId);
      if (entry.windowStartItemId === anchor) return;
      entry.windowStartItemId = anchor;
      revision += 1;
    },
    windowAnchor: (runId) => entries.get(runId)?.windowStartItemId ?? null,
    readerPinnedSpan: (firstItemId, lastItemId) => {
      const runId = runIdByMember.get(firstItemId) ?? runIdByMember.get(lastItemId);
      const entry = runId ? entries.get(runId) : null;
      if (entry) return entry.windowStartItemId !== null || entry.scroll?.escaped === true;
      const threadId = options.threadId();
      if (!threadId) return false;
      const archived = archive.get(archiveKey(threadId, firstItemId))
        ?? archive.get(archiveKey(threadId, lastItemId));
      return Boolean(archived && (archived.windowStartItemId !== null || archived.scroll?.escaped));
    },
    isExplicitlyExpanded: (firstItemId, lastItemId) => {
      const runId = runIdByMember.get(firstItemId) ?? runIdByMember.get(lastItemId);
      const entry = runId ? entries.get(runId) : null;
      if (entry) return entry.collapsed === false || entry.openedLive;
      const threadId = options.threadId();
      if (!threadId) return false;
      const archived = archive.get(archiveKey(threadId, firstItemId))
        ?? archive.get(archiveKey(threadId, lastItemId));
      return Boolean(archived && archived.collapsed === false);
    },
    reachesRunEnd: (firstItemId, lastItemId) => {
      const key = runKeyByMemberId.get(lastItemId) ?? runKeyByMemberId.get(firstItemId);
      if (!key) return true;
      const record = records.get(key);
      return !record || (record.stub.unshippedAfter === 0 && record.loadedLastItemId === lastItemId);
    },
    containsMember: (runId, itemId) => entries.get(runId)?.members.has(itemId) ?? false,
    fetchMembers: (runId, request) => {
      const key = entries.get(runId)?.runFirstItemId;
      if (key === null || key === undefined) return Promise.resolve([]);
      return memberFetch.fetch(key, request);
    },
    loadUnshippedMember: async (item, live) => {
      const key = runHoldingUnshipped(item);
      if (key === null) return false;
      const held = await memberFetch.fetch(key, {
        direction: 'around',
        aroundItemId: item.id,
        limit: options.windowRows(),
        live,
      });
      return held.includes(item.id);
    },
    summaryFacts: (runId) => {
      const key = entries.get(runId)?.runFirstItemId;
      if (key === null || key === undefined) return null;
      const record = records.get(key);
      return record ? stubFacts(record) : null;
    },
    syncRunSpans,
    applyConversationCut,
    applyWindowCut,
    heldRunFold: () => heldRunsFold(records),
    runCoveringUnshipped,
    admitCarriedRows,
    noteRefusals: (refusals) => {
      let noted = false;
      for (const { runKey, item } of refusals) {
        const record = records.get(runKey);
        if (!record) continue;
        noteRefusedRow(record, item);
        noted = true;
      }
      if (noted) memberFetch.scheduleRefresh();
    },
    markRunDirty: (runKey) => {
      const record = records.get(runKey);
      if (!record) return;
      invalidateActivityRun(record);
      memberFetch.scheduleRefresh();
    },
    snapshotStubs: () => {
      const spansById = projectRunSpans(options.items()).spansById;
      const stubs: ActivityRunStub[] = [];
      for (const record of records.values()) {
        const span = spanOfRecord(spansById, record);
        const folded = foldedStub(record, span?.items ?? []);
        if (!folded) return null;
        stubs.push(folded);
      }
      return stubs;
    },
    requestFocus: (runId, request) => {
      const entry = entries.get(runId);
      if (!entry) return false;
      entry.focus = request;
      revision += 1;
      return true;
    },
    takeFocus: (runId) => {
      const entry = entries.get(runId);
      if (!entry?.focus) return null;
      const request = entry.focus;
      // Deliberately silent: the row consuming a request must not schedule
      // another rebuild, and nothing on the node carries the request.
      entry.focus = null;
      return request;
    },
    clear: () => {
      // The incoming thread must see no live entry from the outgoing one, but
      // their state is archived on the way out, under thread-qualified keys
      // (see `archiveKey`) so only the thread it came from can revive it.
      // Returning to a thread in this pane finds its runs as it left them.
      for (const entry of entries.values()) archiveEntry(entry);
      entries.clear();
      pendingLiveMembers.clear();
      runIdByMember.clear();
      runIdsBySummaryMember.clear();
      memberContentRevisions.clear();
      claimed = new Set();
      // Records describe the outgoing thread's rows and are never revived:
      // the incoming thread's first page carries its own stubs, and a
      // refresh in flight for a run of the old thread is dropped rather
      // than applied to a window that no longer holds it.
      records.clear();
      recordBounds.clear();
      runKeyByMemberId.clear();
      memberFetch.reset();
      publishSpans();
    },
  };
}
