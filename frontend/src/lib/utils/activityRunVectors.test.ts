// The TypeScript half of the shared activity-run contract
// (docs/architecture/timeline-window-pages.md §1 and §4). The vectors are
// the same file the Go test reads
// (internal/store/testdata/activity_run_vectors.json, kept byte-identical
// by `TestActivityRunVectorsAreSharedByteForByte`), so a change to either
// implementation that does not change the other fails here.
//
// Two claims per case:
//
//  1. The client's physical run classification (`groupActivityRunSpans`)
//     finds the same runs the server does, under every rule the case
//     names (`rules`).
//  2. For every shipped span the fixture states, the header the client
//     builds from (loaded rows + stub) reports the same TOTALS as the
//     header it would build with every row loaded. A collapsed run must
//     not report one number while the rows behind it say another.
//
// The two status facts, failed and running, agree the same way: the
// stub's two launch lists cover every pair the shipped span splits.
//
// And the run's mode: a run is a posts run when any member is in a posts
// turn, and a stub's `unshippedPosts` says so of the members it does not
// ship, so the shipped members and the stub together give the whole run's
// answer. Both fields read false when absent. The mode is read where the pane decides
// it: the projection (`groupActivityRuns`) over the pane's run registry,
// whose collapse rule opens a posts run, and only a posts run, while a
// prompt names a member (`projectedModes`).
import { afterEach, describe, expect, it } from 'vitest';
import vectors from '../../test/fixtures/activityRunVectors.json';
import { groupActivityRunSpans } from './activityRunSpans';
import { groupActivityRuns } from './activityRunGrouping';
import type { ActivityRunNode } from './subagentGrouping';
import { windowDigest } from '../stores/threadWindowDigest';
import type { ActivityRunStub } from '../../../bindings/agent-overflow/internal/store/models';
import { registry, type ActivityRunRegistry } from '../../test/helpers/activityRuns';
import {
  activityRunSummary,
  type ActivityRunSummary,
} from '../components/chat/activityRunSummary';
import { isOutOfBandLaunchItem, type ActivityRunStubFacts } from '../stores/activityRunStubs';
import type { Item } from '../types/models';
import { makeItem } from '../../test/helpers/chat';
import { STANDING_WARNING_KINDS } from './notificationKind';
import { completedCommandTaskIds, filterRedundantNotifications } from './notificationFilter';
import { completionEndsLaunch } from './parkedStop';

interface VectorItem {
  id: string;
  kind: string;
  toolName: string;
  status: string;
  completionOf: string;
  payloadKind: string;
  isBackground: boolean;
  meta: string;
  posts?: number;
  payloadMeta: string;
}

interface VectorStub {
  shippedIds: string[];
  memberCount: number;
  loadedFirstItemId: string;
  loadedLastItemId: string;
  unshippedBefore: number;
  unshippedAfter: number;
  unshippedGroups: { kind: string; toolName: string; mcp: string; rows: number }[];
  unshippedPairedLaunchIds: string[];
  shippedSupersededLaunchIds: string[];
  unshippedFailed: boolean;
  runningBefore: { kind: string; toolName: string; mcp: string } | null;
  runningAfter: { kind: string; toolName: string; mcp: string } | null;
  unshippedPosts?: boolean;
  unshippedCoveredTasks?: Record<string, string>;
  unshippedHideableBellTaskIds?: string[];
  unshippedDetachedLaunchIds?: string[];
  unshippedFailedCompletionOf?: string[];
}

interface VectorRun {
  firstItemId: string;
  lastItemId: string;
  memberIds: string[];
  posts?: boolean;
  stubs: VectorStub[];
}

interface VectorCase {
  name: string;
  why: string;
  items: VectorItem[];
  runs: VectorRun[];
}

const cases = vectors.cases as unknown as VectorCase[];

/** One fixture row as the pane holds it: a visible top-level item. */
function itemOf(row: VectorItem, index: number): Item {
  return makeItem({
    id: row.id,
    threadId: 't',
    turnIndex: 0,
    itemIndex: index,
    kind: row.kind,
    role: row.kind === 'user_text' ? 'user' : 'assistant',
    status: row.status as Item['status'],
    summary: row.id,
    toolName: row.toolName,
    completionOf: row.completionOf,
    isBackground: row.isBackground,
    meta: row.meta,
    posts: row.posts,
    payloadKind: row.payloadKind,
    payloadMeta: row.payloadMeta,
    createdAt: index + 1,
  });
}

/** The stub's fields as the pane reads them. No shed rows: a page ships or counts. */
function factsOf(stub: VectorStub): ActivityRunStubFacts {
  return {
    memberCount: stub.memberCount,
    unshippedBefore: stub.unshippedBefore,
    unshippedAfter: stub.unshippedAfter,
    unshippedGroups: stub.unshippedGroups,
    unshippedPairedLaunchIds: stub.unshippedPairedLaunchIds,
    shippedSupersededLaunchIds: stub.shippedSupersededLaunchIds,
    unshippedFailed: stub.unshippedFailed,
    runningBefore: stub.runningBefore,
    runningAfter: stub.runningAfter,
    shed: [],
    loadedFirstItemId: stub.loadedFirstItemId,
    loadedLastItemId: stub.loadedLastItemId,
    unshippedCoveredTasks: stub.unshippedCoveredTasks,
    unshippedHideableBellTaskIds: stub.unshippedHideableBellTaskIds,
    unshippedDetachedLaunchIds: stub.unshippedDetachedLaunchIds,
    unshippedFailedCompletionOf: stub.unshippedFailedCompletionOf,
  };
}

/** The server's stub for `stub`, placed at the run's coordinates in `items`. */
function pageStubOf(run: VectorRun, stub: VectorStub, items: readonly Item[]): ActivityRunStub {
  const at = (id: string) => items.find((item) => item.id === id)!;
  const unshipped = run.memberIds
    .filter((id) => !stub.shippedIds.includes(id))
    .map((id) => ({ id, rev: at(id).rev }));
  return {
    firstItemId: run.firstItemId,
    lastItemId: run.lastItemId,
    firstTurnIndex: at(run.firstItemId).turnIndex,
    firstItemIndex: at(run.firstItemId).itemIndex,
    lastTurnIndex: at(run.lastItemId).turnIndex,
    lastItemIndex: at(run.lastItemId).itemIndex,
    memberCount: stub.memberCount,
    loadedFirstItemId: stub.loadedFirstItemId,
    loadedLastItemId: stub.loadedLastItemId,
    unshippedBefore: stub.unshippedBefore,
    unshippedAfter: stub.unshippedAfter,
    unshippedDigest: windowDigest(unshipped),
    unshippedGroups: stub.unshippedGroups,
    unshippedPairedLaunchIds: stub.unshippedPairedLaunchIds,
    shippedSupersededLaunchIds: stub.shippedSupersededLaunchIds,
    unshippedFailed: stub.unshippedFailed,
    runningBefore: stub.runningBefore,
    runningAfter: stub.runningAfter,
    ...(stub.unshippedPosts === undefined ? {} : { unshippedPosts: stub.unshippedPosts }),
    ...(stub.unshippedCoveredTasks ? { unshippedCoveredTasks: stub.unshippedCoveredTasks } : {}),
    ...(stub.unshippedHideableBellTaskIds ? { unshippedHideableBellTaskIds: stub.unshippedHideableBellTaskIds } : {}),
    ...(stub.unshippedDetachedLaunchIds ? { unshippedDetachedLaunchIds: stub.unshippedDetachedLaunchIds } : {}),
    ...(stub.unshippedFailedCompletionOf ? { unshippedFailedCompletionOf: stub.unshippedFailedCompletionOf } : {}),
  } as ActivityRunStub;
}

const registries: ActivityRunRegistry[] = [];
afterEach(() => {
  for (const runs of registries.splice(0)) runs.clear();
});

/**
 * Whether each run the pane projects from `held` (and the server's `stubs`
 * for runs it holds part of) is a posts run, in timeline order. Every held
 * row is named by a pending prompt and live runs default to collapsed, so
 * a run renders open exactly when its mode is posts.
 */
function projectedModes(held: readonly Item[], stubs: readonly ActivityRunStub[]): boolean[] {
  const runs = registry({ openLive: false, items: () => held });
  registries.push(runs);
  if (stubs.length > 0) runs.syncRunSpans(held, stubs);
  const byId = new Map(held.map((item) => [item.id, item]));
  const nodes = groupActivityRuns(held.map((item) => ({ kind: 'leaf' as const, item })), {
    identity: runs,
    getItem: (id) => byId.get(id),
    withheld: [],
    windowReachesTail: true,
    promptedItemIds: new Set(byId.keys()),
  });
  return nodes
    .filter((node): node is ActivityRunNode => node.kind === 'activity_run')
    .map((node) => !node.collapsed);
}

/** Counts as a comparable object, independent of entry ordering. */
function countsOf(summary: ActivityRunSummary): { total: number; byLabel: Record<string, number> } {
  const byLabel: Record<string, number> = {};
  for (const entry of summary.counts.entries) byLabel[entry.key] = entry.count;
  return { total: summary.counts.total, byLabel };
}

describe('activity-run shared vectors', () => {
  // The store's set is held to the same list (activity_runs_test.go), so
  // the two cannot name different kinds.
  it('the standing-warning kinds are the shared list', () => {
    expect(vectors.standingWarningKinds.length).toBeGreaterThan(0);
    expect([...STANDING_WARNING_KINDS].sort()).toEqual([...vectors.standingWarningKinds].sort());
  });

  for (const vector of cases) {
    describe(vector.name, () => {
      const items = vector.items.map(itemOf);
      const itemById = new Map(items.map((item) => [item.id, item]));

      it('classifies the same runs the server does', () => {
        const spans = groupActivityRunSpans(items);
        expect(
          spans.map((span) => ({
            firstItemId: span.firstItemId,
            lastItemId: span.lastItemId,
            memberIds: span.items.map((item) => item.id),
          })),
        ).toEqual(
          vector.runs.map((run) => ({
            firstItemId: run.firstItemId,
            lastItemId: run.lastItemId,
            memberIds: run.memberIds,
          })),
        );
      });

      it('reads each run as a posts run exactly when the server does', () => {
        expect(projectedModes(items, [])).toEqual(vector.runs.map((run) => run.posts === true));
      });

      const allCoveredTaskIds = completedCommandTaskIds(items);
      const outOfRunFailedLaunches = new Set<string>();
      for (const item of items) {
        if (
          item.kind === 'tool_completion'
          && item.completionOf
          && completionEndsLaunch(item)
          && (item.status === 'errored' || item.status === 'killed')
        ) {
          outOfRunFailedLaunches.add(item.completionOf);
        }
      }

      for (const run of vector.runs) {
        const runItems = run.memberIds.map((id) => itemById.get(id)!);
        const filteredRunItems = filterRedundantNotifications(runItems, undefined, undefined, allCoveredTaskIds);
        const hasOutOfBandLaunch = runItems.some(isOutOfBandLaunchItem);
        const whole = activityRunSummary(
          filteredRunItems,
          null,
          null,
          allCoveredTaskIds,
          hasOutOfBandLaunch ? outOfRunFailedLaunches : undefined,
        );
        const posts = run.posts === true;

        for (const stub of run.stubs) {
          const shipped = stub.shippedIds.join(',') || '(none)';
          const loaded = filterRedundantNotifications(
            stub.shippedIds.map((id) => itemById.get(id)!),
            undefined,
            undefined,
            allCoveredTaskIds,
          );
          const partial = activityRunSummary(
            loaded,
            null,
            factsOf(stub),
            allCoveredTaskIds,
            hasOutOfBandLaunch ? outOfRunFailedLaunches : undefined,
          );

          it(`run ${run.firstItemId} shipping [${shipped}] counts what the whole run counts`, () => {
            expect(countsOf(partial)).toEqual(countsOf(whole));
          });

          it(`run ${run.firstItemId} shipping [${shipped}] reads the same mode`, () => {
            // The stub's bit is the mode of the members it does not ship,
            // which are contiguous: held alone, they are one run (or none).
            const unshipped = runItems.filter((item) => !stub.shippedIds.includes(item.id));
            expect(projectedModes(unshipped, []).some(Boolean)).toBe(stub.unshippedPosts === true);
            // The pane holding the shipped members and the stub reads the
            // whole run's mode. A stub that ships nothing has no row to read.
            if (loaded.length === 0) return;
            const held = items.filter((item) => !unshipped.includes(item));
            const runNodeIndex = groupActivityRunSpans(held)
              .findIndex((span) => span.items.some((item) => item.id === loaded[0].id));
            expect(projectedModes(held, [pageStubOf(run, stub, items)])[runNodeIndex]).toBe(posts);
          });

          it(`run ${run.firstItemId} shipping [${shipped}] reports the same status facts`, () => {
            expect({ hasFailure: partial.hasFailure, runningLabel: partial.runningLabel })
              .toEqual({ hasFailure: whole.hasFailure, runningLabel: whole.runningLabel });
          });
        }
      }
    });
  }
});
