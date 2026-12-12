import type { ReadingAnchor } from '../../utils/reviewAnchor';

// Reading positions are remembered per (threadId, scope, viewMode,
// wordWrap) for the session, as reading anchors rather than pixels: a
// long diff holds only some of its rows, so a pixel offset names a
// different line once the held rows move.

// null is a position at the top.
const savedPositions = new Map<string, ReadingAnchor | null>();
const SAVED_POSITION_CAP = 200;

/** Remembers the reading position under `key` (on scrollend and when the
 * key changes or the surface goes). */
export function saveReadingPosition(key: string, anchor: ReadingAnchor | null): void {
  savedPositions.delete(key);
  savedPositions.set(key, anchor);
  while (savedPositions.size > SAVED_POSITION_CAP) {
    const oldest = savedPositions.keys().next().value;
    if (oldest === undefined) break;
    savedPositions.delete(oldest);
  }
}

/** The position saved under `key`: null at the top, undefined when none
 * was saved. */
export function savedReadingPosition(key: string): ReadingAnchor | null | undefined {
  return savedPositions.get(key);
}

export function reviewScrollKey(
  threadId: string,
  scope: string,
  viewMode: string,
  wordWrap: boolean,
): string {
  return `${threadId}:${scope}:${viewMode}:${wordWrap ? 'wrap' : 'nowrap'}`;
}

export function resetReviewScrollPositionsForTest(): void {
  savedPositions.clear();
}
