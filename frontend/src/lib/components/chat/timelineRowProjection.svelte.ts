// Group the loaded rows, apply the live reveal boundary and form activity
// runs. Row components read content by id, so a streaming update does not
// rebuild the virtualizer's input.

import { untrack } from 'svelte';
import type {
  PaneSession,
  RevealRead,
  RowUiRegistry,
  TimelineSource,
  TimelineWindow,
} from '../../stores/threadPaneRoles';
import { formatElapsedSeconds } from '../../utils/format';
import {
  enforceUniqueTimelineNodeKeys,
  timelineNodeRepresentativeItem,
  groupItemsBySubagent,
  sliceRevealedNodes,
  type TimelineNode,
  type ActivityRunChild,
} from '../../utils/subagentGrouping';
import { groupConsecutiveReads } from '../../utils/readGrouping';
import { groupActivityRuns } from '../../utils/activityRunGrouping';
import {
  activityRunOpenLive,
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
import { getFlushedForThread } from '../../stores/sendQueue.svelte';

/** Shared, so the common "gate is holding nothing" case allocates nothing. */
const NO_WITHHELD_NODES: readonly ActivityRunChild[] = [];

export interface TimelineRowProjectionOptions {
  getPane(): PaneSession & TimelineSource & RowUiRegistry & RevealRead
    & Pick<TimelineWindow, 'hasMoreNewer'>;
}

export interface TimelineRowProjection {
  /** Reactive — the structural snapshot, before the reveal gate. */
  readonly groupedNodes: ActivityRunChild[];
  /** Reactive — the reveal-gated set the virtualizer renders. */
  readonly revealedNodes: TimelineNode[];
  readonly codexReceiverLabels: ReadonlyMap<string, string>;
  readonly rowDecorations: TimelineRowDecorationSets;
  responsePillDuration(node: TimelineNode): string;
}

export function createTimelineRowProjection(
  options: TimelineRowProjectionOptions,
): TimelineRowProjection {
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
    const pane = options.getPane();
    const items = pane.structuralItems;
    // A queued prompt stays in the preview until its provider echo.
    const pending = pendingFlushIds;
    const loaded = pane.activityRuns.loadedItems(pending.size === 0 ? items : items.filter(
      item => !pending.has(item.id) || !isPendingFlushRow(item),
    ));
    // A retained launch or wait can supply context outside the loaded
    // span. Only loaded rows can hide a bell or occupy a position, plus
    // completed command task IDs recorded in unshipped/shed run stubs.
    const positions = loaded === items ? undefined : new Set(loaded);
    const extraCoveredTaskIds = pane.activityRuns.coveredTaskIds();
    const graph = groupItemsBySubagent(filterRedundantNotifications(
      items,
      positions && (item => positions.has(item)),
      bell => pane.activityRuns.noteMemberHidden(bell.id),
      extraCoveredTaskIds.size > 0 ? extraCoveredTaskIds : undefined,
    ));
    return groupConsecutiveReads(positions
      ? graph.filter(node => positions.has(timelineNodeRepresentativeItem(node)))
      : graph);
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
  // Grouping walks the whole window. Track the structural inputs,
  // including defaults for runs without overrides, then resolve content
  // untracked so a text delta does not rebuild the virtualizer's input.
  // Withheld items can keep a run live without being rendered.
  let withheldNodes = $derived(
    gatedNodes === groupedNodes ? NO_WITHHELD_NODES : groupedNodes.slice(gatedNodes.length),
  );
  let revealedNodes = $derived.by(() => {
    const nodes = gatedNodes;
    const withheld = withheldNodes;
    const pane = options.getPane();
    void pane.activityRuns.revision;
    activityRunOpenLive();
    activityRunWindowRows();
    // Both tail facts are pane state the registry reads inside the untracked
    // walk (`windowVerified`) or this pass stamps from (`windowReachesTail`),
    // so the flips must be tracked here: a sync answering `fresh` installs
    // nothing, and without this read the pass that records the verified
    // tail's open hold would wait for an unrelated structural change.
    const windowReachesTail = !pane.hasMoreNewer;
    void pane.loading;
    // A pending prompt opens the posts run whose member it names, and a
    // prompt arriving or being answered changes nothing else this pass reads.
    const promptedItemIds = pane.promptedItemIds;
    return untrack(() => {
      const runs = groupActivityRuns(nodes, {
        identity: pane.activityRuns,
        getItem: (id) => pane.getItemById(id),
        withheld,
        windowReachesTail,
        promptedItemIds,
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
    const pane = options.getPane();
    const next = subagentDisplayLabels(pane.structuralItems, pane.thread?.provider);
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
    return timelineRowDecorations(
      revealedNodes, activeTurnKey, turns.keyOf, groupedNodes, options.getPane().discardedItemIds,
    );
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
    responsePillDuration,
  };
}
