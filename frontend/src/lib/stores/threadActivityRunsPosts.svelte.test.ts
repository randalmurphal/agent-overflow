// A posts run's collapse rule in the registry: collapsed wherever it sits
// and under either `activityRunLiveDefault`, open while a pending prompt
// names a member, and the reader's own answer beats both. The run's mode
// comes from its loaded members (`marked`) or from the members the pane
// does not hold (the stub's `unshippedPosts`).
import { afterEach, describe, expect, it } from 'vitest';
import {
  activityRunRow,
  activityRunStub,
  registry,
  type ActivityRunRegistry,
} from '../../test/helpers/activityRuns';
import type { ActivityRunCollapseFacts } from '../utils/activityRunGrouping';
import type { Item } from '../types/models';

const ORDINARY: ActivityRunCollapseFacts = { marked: false, prompted: false };
const POSTS: ActivityRunCollapseFacts = { marked: true, prompted: false };
const PROMPTED: ActivityRunCollapseFacts = { marked: true, prompted: true };

const created: ActivityRunRegistry[] = [];
afterEach(() => {
  for (const runs of created.splice(0)) runs.clear();
});

function make(options: Parameters<typeof registry>[0] = {}): ActivityRunRegistry {
  const runs = registry(options);
  created.push(runs);
  return runs;
}

/** One pass over one run `a..c`, collapse resolved with `facts`. */
function resolveRun(runs: ActivityRunRegistry, atTail: boolean, facts: ActivityRunCollapseFacts) {
  runs.beginPass();
  const { runId } = runs.resolve([['b'], ['c'], ['d']], 't');
  const collapsed = runs.collapsedFor(runId, atTail, facts);
  runs.endPass();
  return { runId, collapsed };
}

describe('a posts run', () => {
  it('starts collapsed at the tail, where an ordinary run opens', () => {
    expect(resolveRun(make(), true, ORDINARY).collapsed).toBe(false);
    const runs = make();
    expect(resolveRun(runs, true, POSTS).collapsed).toBe(true);
    // And records no open-because-live hold for the auto-collapse gate.
    expect(runs.openedLiveRunIds()).toEqual([]);
  });

  it('is collapsed under either live default and off the tail', () => {
    for (const openLive of [true, false]) {
      for (const atTail of [true, false]) {
        expect(resolveRun(make({ openLive }), atTail, POSTS).collapsed).toBe(true);
      }
    }
  });

  it('opens while a prompt names a member, and collapses again once it is answered', () => {
    const runs = make();
    expect(resolveRun(runs, false, PROMPTED).collapsed).toBe(false);
    expect(resolveRun(runs, false, POSTS).collapsed).toBe(true);
  });

  it('does not open an ordinary run for a prompt', () => {
    expect(resolveRun(make(), false, { marked: false, prompted: true }).collapsed).toBe(true);
  });

  it('lets the reader’s own answer beat the default and the prompt', () => {
    const runs = make();
    const { runId } = resolveRun(runs, true, POSTS);
    runs.setCollapsed(runId, false);
    expect(resolveRun(runs, false, POSTS).collapsed).toBe(false);
    runs.setCollapsed(runId, true);
    expect(resolveRun(runs, true, PROMPTED).collapsed).toBe(true);
  });

  it('drops an open-because-live hold when the run gains a posts member', () => {
    const runs = make();
    const items = ['b', 'c', 'd'].map((id, index) => activityRunRow(id, index + 1));
    runs.noteLiveAppend(items, undefined);
    expect(resolveRun(runs, true, ORDINARY).collapsed).toBe(false);
    expect(runs.openedLiveRunIds()).toHaveLength(1);
    expect(resolveRun(runs, false, POSTS).collapsed).toBe(true);
    expect(runs.openedLiveRunIds()).toEqual([]);
  });

  it('reads its mode from a member the pane does not hold', () => {
    const held: Item[] = [activityRunRow('b', 1), activityRunRow('c', 2), activityRunRow('d', 3)];
    const posts = make({ items: () => held });
    posts.syncRunSpans(held, [activityRunStub({ unshippedPosts: true })]);
    expect(resolveRun(posts, true, ORDINARY).collapsed).toBe(true);

    const ordinary = make({ items: () => held });
    ordinary.syncRunSpans(held, [activityRunStub()]);
    expect(resolveRun(ordinary, true, ORDINARY).collapsed).toBe(false);
  });
});
