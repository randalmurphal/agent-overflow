// A stored window keeps each stub's `unshippedPosts`: a restored pane reads
// a posts run's mode from its held members and this, as a page's pane does.
import { describe, expect, it } from 'vitest';
import { normalizeBody, readEnvelope, wrapEnvelope, type ReplicaBody } from './envelope';
import { activityRunStub } from '../../test/helpers/activityRuns';

function body(runs: ReplicaBody['runs']): ReplicaBody {
  return {
    epoch: 1,
    rev: 1,
    savedAt: 1,
    items: [],
    oldestCursor: null,
    newestCursor: null,
    hasMoreOlder: false,
    hasMoreNewer: false,
    latestSettledTurn: null,
    runs,
  };
}

describe('replica envelope and posts runs', () => {
  it('keeps a stub’s unshipped posts', () => {
    const read = readEnvelope(wrapEnvelope(normalizeBody(body([
      activityRunStub({ unshippedPosts: true }),
      activityRunStub({ firstItemId: 'x' }),
    ]))));
    expect(read?.runs.map((run) => run.unshippedPosts === true)).toEqual([true, false]);
  });
});
