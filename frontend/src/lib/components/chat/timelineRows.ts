import type { Item } from '../../types/models';
import {
  isToolTextBoundary,
  itemTurnIndexKey,
  type TimelineNode,
} from '../../utils/subagentGrouping';
import { isCommandAgentResult } from '../../utils/commandAgentResult';
import { isOutputRow, isPostRow } from '../../utils/postsRows';

export interface TimelineRowDecorationSets {
  toolTextBoundaryIndexes: ReadonlySet<number>;
  responseDividerIndexes: ReadonlySet<number>;
  responsePillIndexes: ReadonlySet<number>;
}

const NONE_DISCARDED: ReadonlySet<string> = new Set();

/**
 * A row that answers the person: the assistant's output (`isOutputRow`,
 * which leaves out a posts turn's folded prose, question cards and discarded
 * posts) or a command agent's result.
 */
function isResponseRow(item: Item, discarded: ReadonlySet<string>): boolean {
  return isOutputRow(item, discarded) || isCommandAgentResult(item);
}

/**
 * A response divider goes on a response directly below an activity run,
 * whatever turn the run belongs to: a turn the provider starts (a
 * background-task wake) has no user row, and the completion that woke it
 * stays in the previous turn. Only the pill reads turns.
 *
 * A posts turn's last post carries the divider and its pill wherever it
 * sits: posts can follow one another, and the turn's answer is its last
 * post, not the first one after the run.
 *
 * Turn identity is an INPUT, not `item.turnIndex` read in place: the
 * surface decides what a "turn" is (`ThreadPane.timelineTurns`). The chat
 * timeline keys on the provider turn; the agent pane keys its whole
 * scoped window as one run, so the main thread settling never stamps a
 * "Response" pill on a subagent that is still working.
 *
 * `nodes` are the rows on screen; every returned set indexes into them.
 * `structure` is every row the pane holds, revealed or not, and decides
 * which row is a turn's final response. The two differ while the reveal
 * gate withholds a turn's tail: the turn is wire-complete, its final text
 * sits behind the frontier, and the last assistant text ON SCREEN is an
 * intermediate one. Deciding on the screen rows put the pill there and
 * moved it when the tail revealed. Decided on the structure, the pill
 * waits for its row.
 *
 * `discarded` holds the ids of the window's discarded rows
 * (`ThreadPane.discardedItemIds`).
 */
export function timelineRowDecorations(
  nodes: readonly TimelineNode[],
  activeTurnKey: number | null,
  turnKeyOf: (item: Item) => number = itemTurnIndexKey,
  structure: readonly TimelineNode[] = nodes,
  discarded: ReadonlySet<string> = NONE_DISCARDED,
): TimelineRowDecorationSets {
  const finalResponseIds = finalResponseIdsByTurn(structure, activeTurnKey, turnKeyOf, discarded);
  const toolTextBoundaryIndexes = new Set<number>();
  const responseDividerIndexes = new Set<number>();
  const responsePillIndexes = new Set<number>();

  for (let index = 0; index < nodes.length; index += 1) {
    const node = nodes[index];

    if (isToolTextBoundary(nodes, index)) {
      toolTextBoundaryIndexes.add(index);
    }

    if (node.kind !== 'leaf' || !isResponseRow(node.item, discarded)) continue;
    const final = finalResponseIds.has(node.item.id);
    const responseDivider = nodes[index - 1]?.kind === 'activity_run'
      || (final && isPostRow(node.item));
    if (responseDivider) {
      responseDividerIndexes.add(index);
      if (final) {
        responsePillIndexes.add(index);
      }
    }
  }

  return {
    toolTextBoundaryIndexes,
    responseDividerIndexes,
    responsePillIndexes,
  };
}

function finalResponseIdsByTurn(
  nodes: readonly TimelineNode[],
  activeTurnKey: number | null,
  turnKeyOf: (item: Item) => number,
  discarded: ReadonlySet<string>,
): Set<string> {
  const lastByTurn = new Map<number, string>();
  for (const node of nodes) {
    if (node.kind !== 'leaf' || !isResponseRow(node.item, discarded)) continue;
    lastByTurn.set(turnKeyOf(node.item), node.item.id);
  }
  if (activeTurnKey !== null) lastByTurn.delete(activeTurnKey);
  return new Set(lastByTurn.values());
}

export function responsePillLabel(node: TimelineNode): 'Result' | 'Response' {
  return node.kind === 'leaf' && isCommandAgentResult(node.item) ? 'Result' : 'Response';
}
