// Node-derivation pipeline for MessageTimeline: raw pane items → grouped
// structural nodes → the reveal-gated list → activity runs, which is what
// the virtualizer actually renders. Also owns the small per-row read
// helpers (current leaf item, response-pill duration) that the template
// calls per rendered node.
//
// Everything here is invalidated by STRUCTURE ONLY (`timelineRevision`,
// the run registry, the two run settings). Item content that changes
// within a turn is resolved by the row components against the store, so a
// streaming delta never re-enters this file.

import { untrack } from 'svelte';
import type {
  PaneSession,
  RevealRead,
  RowUiRegistry,
  TimelineSource,
  TimelineWindow,
} from '../../stores/threadPaneRoles';
import type { Item } from '../../types/models';
import { formatElapsedSeconds } from '../../utils/format';
import {
  enforceUniqueTimelineNodeKeys,
  timelineNodeItemId,
  groupItemsBySubagent,
  sliceRevealedNodes,
  type TimelineNode,
} from '../../utils/subagentGrouping';
import { groupConsecutiveReads } from '../../utils/readGrouping';
import { groupActivityRuns } from '../../utils/activityRunGrouping';
import {
  activityRunDefaultCollapsed,
  activityRunWindowRows,
} from '../../stores/activityRunPrefs.svelte';
import { timelineRowDecorations, type TimelineRowDecorationSets } from './timelineRows';
import {
  EMPTY_SUBAGENT_LABELS,
  sameStringMap,
  subagentDisplayLabels,
} from '../../utils/subagentLaunch';
import { filterRedundantNotifications } from '../../utils/notificationFilter';
import { isPendingFlushRow } from '../../utils/userMessageMeta';
import { itemsWithinLoadedWindow } from '../../stores/threadItems';
import { getFlushedForThread } from '../../stores/sendQueue.svelte';

/** Shared, so the common "gate is holding nothing" case allocates nothing. */
const NO_WITHHELD_NODES: readonly TimelineNode[] = [];

export interface TimelineRowProjectionOptions {
  getPane(): PaneSession & TimelineSource & RowUiRegistry & RevealRead
    & Pick<TimelineWindow, 'hasMoreNewer' | 'oldestLoadedCursor' | 'newestLoadedCursor'>;
}

export interface TimelineRowProjection {
  /** Reactive — the structural snapshot, before the reveal gate. */
  readonly groupedNodes: TimelineNode[];
  /** Reactive — the reveal-gated set the virtualizer renders. */
  readonly revealedNodes: TimelineNode[];
  readonly codexReceiverLabels: ReadonlyMap<string, string>;
  readonly rowDecorations: TimelineRowDecorationSets;
  currentTimelineLeafItem(node: TimelineNode): Item | null;
  responsePillDuration(node: TimelineNode): string;
}

export function createTimelineRowProjection(
  options: TimelineRowProjectionOptions,
): TimelineRowProjection {
  function currentTimelineLeafItem(node: TimelineNode): Item | null {
    if (node.kind !== 'leaf') return null;
    return options.getPane().getItemById(node.item.id) ?? node.item;
  }

  // ONE structural derivation: the expensive grouping pipeline runs only
  // when the item window changes shape (a `timelineRevision` bump), and
  // what it produces is a SNAPSHOT. Every row component resolves its own
  // current items against the store — `TimelineLeaf` and `ReadGroupRow`
  // by id, `SubagentGroup` for its parent / descendant count / latest-action
  // preview, `WaitGroup` through the leaves it renders — so ordinary
  // streaming never rebuilds the virtualizer data array.
  //
  // There used to be a second phase here that patched fresh item refs
  // into the child-bearing roots. It was the last consumer-facing reason
  // for a group card to read stale node fields, and it was TRACKED: any
  // write to any group descendant (a smoother reveal tick, up to 48Hz)
  // invalidated it and therefore the reveal gate, the run wrapping over
  // every node, and the virtualizer's whole data array. Moving the three
  // reads it existed for into the card removed the need, not just the
  // cost — the card is also where the walk is bounded by what is
  // actually mounted.
  // An agent's message is not held for its echo: it is in no composer
  // preview to stand in for it, so the timeline shows it once dispatched.
  // A registry write that leaves the same IDs pending keeps the same set, so
  // a lifecycle change alone does not re-derive the timeline.
  let lastPendingIds: ReadonlySet<string> = new Set();
  const pendingFlushIds = $derived.by(() => {
    const next = new Set(getFlushedForThread(options.getPane().threadId)
      .filter((entry) => !entry.agentMessage)
      .map((entry) => entry.userItemId));
    const same = next.size === lastPendingIds.size && [...next].every((id) => lastPendingIds.has(id));
    if (!same) lastPendingIds = next;
    return lastPendingIds;
  });
  let groupedNodes = $derived.by(() => {
    void options.getPane().timelineRevision;
    // The live snapshot owns pending delivery. A quiet SQLite reservation
    // must not become history merely because navigation loaded its row.
    // After session loss the registry is empty; retained history continues
    // to follow the provider's normal recovery path.
    const pendingIds = pendingFlushIds;
    // The transcript is the loaded window and nothing else: rows a held
    // agent scope keeps outside its edges (see `itemsWithinLoadedWindow`)
    // render only on that scope's surface. The edges move with the
    // window, so a cursor change alone re-derives here.
    void options.getPane().activityRuns.windowRevision;
    const oldest = options.getPane().oldestLoadedCursor;
    const newest = options.getPane().newestLoadedCursor;
    return untrack(() => {
      const pane = options.getPane();
      const items = itemsWithinLoadedWindow(options.getPane().items, oldest, newest);
      const visibleItems = pendingIds.size === 0 ? items : items.filter(
        (item) => !pendingIds.has(item.id) || !isPendingFlushRow(item),
      );
      const loadedIds = new Set(pane.activityRuns.loadedItems(visibleItems).map(item => item.id));
      // Relationship lookup sees retained agent context and children; only
      // positional roots are constrained by the history window.
      // A hidden bell is a physical run member that never reaches a run
      // row, so the registry is told it will not open one.
      const graph = groupItemsBySubagent(filterRedundantNotifications(
        pane.items,
        item => !!item.parentId || loadedIds.has(item.id),
        bell => pane.activityRuns.noteMemberHidden(bell.id),
      ));
      return groupConsecutiveReads(graph.filter(node => loadedIds.has(timelineNodeItemId(node))));
    });
  });
  // Reveal gate: while a turn streams, the pane's sequencer holds the next
  // top-level row back until the current item's smoother drains
  // (`pane.revealBoundary`). `sliceRevealedNodes` returns the SAME array
  // reference when nothing is withheld (boundary null, or the frontier is the
  // tail node), so this is zero-cost outside the brief withhold windows.
  // Everything index-based downstream (virtualizer data, decorations,
  // scroll-to-index) must read `revealedNodes`, not `groupedNodes`, so the
  // indices line up with what the virtualizer actually renders.
  let gatedNodes = $derived(sliceRevealedNodes(groupedNodes, options.getPane().revealBoundary));
  // Run wrapping is the LAST pass, so `revealedNodes` is what it produces.
  // It stays untracked for the same reason `groupedNodes` does: it walks
  // every node in the window, so running it per streaming delta would
  // rebuild the virtualizer's whole data array on every chunk. The reads in
  // the tracked prelude are the complete set of things that can change its
  // output — structure (`gatedNodes` identity, which carries run membership
  // because rail participation is part of `itemTimelineStructureKey`), the
  // registry's own state (a collapse toggle, an older chunk mounted), and the
  // two settings the registry consults for runs with no explicit override. The
  // settings have to be read HERE: the registry reads them inside `resolve`,
  // which runs untracked, so on a settled thread nothing else would notice the
  // change and the new default would not apply until an unrelated structural
  // pass.
  // What the gate is holding, for the one consumer that needs it: run liveness
  // is a claim about the items, and the gated list cannot answer it (see
  // `GroupActivityRunsOptions.withheld`). Allocates only inside a withhold
  // window — outside one the two arrays are the same reference.
  let withheldNodes = $derived(
    gatedNodes === groupedNodes ? NO_WITHHELD_NODES : groupedNodes.slice(gatedNodes.length),
  );
  let revealedNodes = $derived.by(() => {
    const nodes = gatedNodes;
    const withheld = withheldNodes;
    const pane = options.getPane();
    void pane.activityRuns.revision;
    activityRunDefaultCollapsed();
    activityRunWindowRows();
    // Both tail facts are pane state the registry reads inside the untracked
    // walk (`windowVerified`) or this pass stamps from (`windowReachesTail`),
    // so the flips must be tracked here: a sync answering `fresh` installs
    // nothing, and without this read the pass that records the verified
    // tail's open hold would wait for an unrelated structural change.
    const windowReachesTail = !pane.hasMoreNewer;
    void pane.loading;
    // The thread's membership rule follows its backend's hello, which a
    // reconnect to an upgraded backend changes with no structural change.
    const rule = pane.activityRuns.activityRunRule();
    return untrack(() => {
      const runs = groupActivityRuns(nodes, {
        identity: pane.activityRuns,
        getItem: (id) => pane.getItemById(id),
        withheld,
        windowReachesTail,
        rule,
      });
      // Last thing before Svelte sees the projection. Every keyed block
      // downstream (the virtualizer's root list, a run's `{#each}`, a
      // card's body clip, a wait group's children) THROWS on a duplicate
      // key, and a throw inside an update batch aborts the batch: the pane
      // stops rendering and reads as frozen (incident 2026-08-29). The
      // tripwire re-keys the collision and reports it instead.
      enforceUniqueTimelineNodeKeys(runs);
      return runs;
    });
  });
  let prevReceiverLabels: ReadonlyMap<string, string> = EMPTY_SUBAGENT_LABELS;
  let codexReceiverLabels = $derived.by(() => {
    const provider = options.getPane().thread?.provider;
    // Subagent labels come from launch-row metadata. Summary-only streaming
    // deltas do not change that metadata and do not bump timelineRevision.
    void options.getPane().timelineRevision;

    const next = untrack(() => subagentDisplayLabels(options.getPane().items, provider));
    if (!sameStringMap(prevReceiverLabels, next)) {
      prevReceiverLabels = next;
    }
    return prevReceiverLabels;
  });

  let rowDecorations = $derived.by(() => {
    // Turn identity comes from the PANE, not from the thread's turn store:
    // the agent pane's facade keys its scoped window as one run.
    const turns = options.getPane().timelineTurns;
    const activeTurnKey = turns.activeKey;
    // Every set this returns is a set of INDEXES into `revealedNodes`, so it
    // must be invalidated by exactly what reshapes that array — and it is
    // tracked directly rather than by re-listing its dependencies, because a
    // list that fell one behind is how `mt-4` and the response pill land on
    // the wrong rows. (`revealedNodes` gates itself: it holds its own
    // reference when nothing shaped it, and its prelude already excludes the
    // growing summary text inside an existing row.) `timelineRowDecorations`
    // is pure over the nodes it is handed, so this adds no per-item reads.
    // The final response of a turn is decided on `groupedNodes`, the whole
    // held structure: a withheld tail must not hand the pill to the last
    // assistant text that happens to be revealed. `revealedNodes` already
    // derives from it, so this adds no invalidation source.
    return timelineRowDecorations(revealedNodes, activeTurnKey, turns.keyOf, groupedNodes);
  });

  function responsePillDuration(node: TimelineNode): string {
    if (node.kind !== 'leaf') return '';
    const turns = options.getPane().timelineTurns;
    const settledTurn = turns.settled;
    if (settledTurn?.key !== turns.keyOf(node.item)) return '';
    const elapsedMs = settledTurn.completedAt - settledTurn.startedAt;
    if (!Number.isFinite(elapsedMs) || elapsedMs < 0) return '';
    return formatElapsedSeconds(Math.floor(elapsedMs / 1_000));
  }

  return {
    get groupedNodes() {
      return groupedNodes;
    },
    get revealedNodes() {
      return revealedNodes;
    },
    get codexReceiverLabels() {
      return codexReceiverLabels;
    },
    get rowDecorations() {
      return rowDecorations;
    },
    currentTimelineLeafItem,
    responsePillDuration,
  };
}
