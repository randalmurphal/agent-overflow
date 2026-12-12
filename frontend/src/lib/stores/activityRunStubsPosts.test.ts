// A posts run's mode across the parts of the run the pane does not hold:
// the stub's `unshippedPosts`, and the shed rows a window cut leaves.
import { describe, expect, it } from 'vitest';
import {
  foldPageStub,
  foldedStub,
  shedOlderMembers,
  shedRowOf,
  unheldPosts,
  type ActivityRunRecords,
} from './activityRunStubs';
import { groupActivityRunSpans } from '../utils/activityRunSpans';
import { activityRunRow, activityRunStub } from '../../test/helpers/activityRuns';
import { windowDigest } from './threadWindowDigest';
import type { Item } from '../types/models';

/** A record over `b..d` whose page also shipped `a`, which a cut then sheds. */
function shedFirst(first: Item) {
  const held = [activityRunRow('b', 1), activityRunRow('c', 2), activityRunRow('d', 3)];
  const records: ActivityRunRecords = new Map();
  const record = foldPageStub(
    records,
    activityRunStub({
      loadedFirstItemId: 'a',
      unshippedBefore: 0,
      unshippedDigest: windowDigest([{ id: 'e', rev: 5 }]),
    }),
    groupActivityRunSpans([first, ...held])[0],
  );
  shedOlderMembers(record, [first], 'b', 'd');
  return { record, held };
}

describe('posts across unheld members', () => {
  it('keeps a shed row’s posts turn and only there', () => {
    expect(shedRowOf(activityRunRow('a', 0, { posts: 1 })).posts).toBe(true);
    expect('posts' in shedRowOf(activityRunRow('a', 0))).toBe(false);
  });

  it('reads the stub and the shed rows', () => {
    const records: ActivityRunRecords = new Map();
    const held = [activityRunRow('b', 1), activityRunRow('c', 2), activityRunRow('d', 3)];
    const plain = foldPageStub(records, activityRunStub(), groupActivityRunSpans(held)[0]);
    expect(unheldPosts(plain)).toBe(false);
    const flagged = foldPageStub(new Map(), activityRunStub({ unshippedPosts: true }), groupActivityRunSpans(held)[0]);
    expect(unheldPosts(flagged)).toBe(true);
    expect(unheldPosts(shedFirst(activityRunRow('a', 0, { posts: 1 })).record)).toBe(true);
    expect(unheldPosts(shedFirst(activityRunRow('a', 0)).record)).toBe(false);
  });

  it('folds a shed posts-turn row into the persisted stub, as the server folds a shipped one', () => {
    const marked = shedFirst(activityRunRow('a', 0, { posts: 1 }));
    expect(foldedStub(marked.record, marked.held)?.unshippedPosts).toBe(true);
    // Absent unless true, as the server writes it.
    const plain = shedFirst(activityRunRow('a', 0));
    expect(foldedStub(plain.record, plain.held)).not.toHaveProperty('unshippedPosts');
  });
});
