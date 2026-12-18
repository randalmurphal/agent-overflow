import { compareTimelinePositions, type TimelinePosition } from '../../utils/timelinePosition';
import { timelineNodeRepresentativeItem, type TimelineNode } from '../../utils/subagentGrouping';

// A turn cut includes its first item, even a recovered prompt with a
// negative item index. An item cut spares the anchor and all earlier rows.
export type PendingCut = { turnIndex: number } | TimelinePosition;

/** A run spanning the cut dims as a unit only if its first member goes.
 * Otherwise ActivityRun checks its individual members through context. */
export function pendingCutIncludes(cut: PendingCut | null, node: TimelineNode): boolean {
  if (cut === null) return false;
  const item = timelineNodeRepresentativeItem(node);
  return 'itemIndex' in cut
    ? compareTimelinePositions(item, cut) > 0
    : item.turnIndex >= cut.turnIndex;
}

/** What a run reads to dim the members a cut destroys inside it. */
export interface PendingCutRows {
  isCut(node: TimelineNode): boolean;
}

export const PENDING_CUT_ROWS_CONTEXT = Symbol('pending-cut-rows');

/** The dim a doomed member wears inside a run: the row wrapper's `chat-row-pending-cut` opacity. */
export const PENDING_CUT_DIM_CLASS = 'opacity-[0.42]';
