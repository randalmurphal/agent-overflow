/** The store orders a transcript by these two indexes. A cursor's
 * item id names its anchor. Equal positions keep their arrival order. */
export interface TimelinePosition {
  turnIndex: number;
  itemIndex: number;
}

export function compareTimelinePositions(a: TimelinePosition, b: TimelinePosition): number {
  return a.turnIndex - b.turnIndex || a.itemIndex - b.itemIndex;
}
