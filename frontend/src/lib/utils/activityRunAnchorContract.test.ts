import { describe, expect, it } from 'vitest';
import { groupActivityRuns } from './activityRunGrouping';
import { timelineNodeItemId, type ActivityRunNode, type ActivityRunChild } from './subagentGrouping';
import {
  createThreadActivityRuns,
  type ThreadActivityRuns,
} from '../stores/threadActivityRuns.svelte';
import type { Item } from '../types/models';
import { makeItem } from '../../test/helpers/chat';

// The activity run's window anchor rests on an unwritten cross-file contract:
//
//   for every child index i of a run,
//     rowMemberIds[i]  (activityRunGrouping.ts#buildRun)
//   must contain
//     timelineNodeItemId(children[i])  (subagentGrouping.ts)
//
// `ActivityRun.svelte`'s escape effect and `activityRunWindow.ts` both write
// the RIGHT side; `threadActivityRuns.svelte.ts#resolve` looks the anchor up
// against the LEFT side. Break the contract for any ActivityRunChild kind and the
// failure is not a wrong window — it is an infinite rebuild: resolve() nulls
// the anchor, the effect rewrites it, `revision` bumps, the whole run-node
// projection rebuilds, every lap, forever, inside one macrotask.
//
// This suite lives beside the two utils that jointly OWN the contract, and
// pins the property itself, per node kind — enumerated off the type union, so
// a NEW kind fails to compile here until it is handled. The registry's
// structural defence against the loop (coerce an unresolvable anchor to
// tail-follow, report once) is behaviour of the store and is pinned in
// `stores/threadActivityRuns.svelte.test.ts`.

let seq = 0;
function leafNode(overrides: Partial<Item> = {}): ActivityRunChild {
  seq += 1;
  return {
    kind: 'leaf',
    item: makeItem({ id: `leaf-${seq}`, itemIndex: seq, kind: 'tool_call', toolName: 'Bash', ...overrides }),
  };
}

function groupNode(parentId: string): ActivityRunChild {
  const parent = makeItem({ id: parentId, kind: 'tool_call', toolName: 'Task' });
  return {
    kind: 'group',
    parent,
    anchor: parent,
    groupKey: parentId,
    descendantCount: 1,
    latestChildSummary: '',
  };
}

function waitGroupNode(parentId: string): ActivityRunChild {
  return {
    kind: 'wait_group',
    parent: makeItem({ id: parentId, kind: 'tool_call', toolName: 'wait_agent' }),
    groupKey: parentId,
    completion: makeItem({
      id: `complete:${parentId}`,
      kind: 'tool_completion',
      toolName: 'wait_agent',
      completionOf: parentId,
    }),
    children: [],
  };
}

function readGroupNode(ids: string[]): ActivityRunChild {
  return {
    kind: 'read_group',
    groupKey: `reads:${ids[0]}`,
    threadId: 'thread-1',
    members: ids.map((id) => makeItem({ id, kind: 'tool_call', toolName: 'Read' })),
  };
}

const NODE_SAMPLES: Record<ActivityRunChild['kind'], () => ActivityRunChild> = {
  leaf: () => leafNode(),
  group: () => groupNode('task-1'),
  wait_group: () => waitGroupNode('wait-1'),
  read_group: () => readGroupNode(['read-1', 'read-2', 'read-3']),
};

const NESTABLE = Object.entries(NODE_SAMPLES);

/**
 * The real registry, wrapped so the suite can see the `rowMemberIds` the pass
 * hands it — the left-hand side of the contract, which is otherwise private to
 * `buildRun`.
 *
 * The wrapper forwards through GETTERS rather than a spread. A spread copies
 * `revision`'s value once, at wrap time, so the wrapper would report a frozen
 * revision to anything that reads it — silently passing a "did not rebuild"
 * assertion no matter what the registry did.
 */
function capturingIdentity(): {
  registry: ThreadActivityRuns;
  rows(): readonly (readonly string[])[];
} {
  const real = createThreadActivityRuns({
    openLive: () => true,
    windowRows: () => 30,
    windowVerified: () => true,
    scrollController: () => null,
    items: () => [],
    threadId: () => null,
    pageShape: () => ({ inlinePreviews: true, runWindowRows: 5, maxBytes: 1024 }),
    mountRunMembers: () => {},
    windowBounds: () => ({ oldest: null, newest: null }),
    reloadWindow: async () => {},
    reportFetchFailure: () => {},
  });
  let captured: readonly (readonly string[])[] = [];
  const registry: ThreadActivityRuns = {
    ...real,
    get revision() {
      return real.revision;
    },
    resolve: (rowMemberIds, threadId) => {
      captured = rowMemberIds;
      return real.resolve(rowMemberIds, threadId);
    },
  };
  return { registry, rows: () => captured };
}

function projectRun(nodes: ActivityRunChild[], registry: ThreadActivityRuns): ActivityRunNode {
  const grouped = groupActivityRuns(nodes, {
    identity: registry,
    getItem: () => undefined,
    withheld: [],
    windowReachesTail: true,
    promptedItemIds: new Set(),
  });
  const node = grouped.find((n): n is ActivityRunNode => n.kind === 'activity_run');
  if (!node) throw new Error('nothing grouped into a run');
  return node;
}

describe('activity run window-anchor contract', () => {
  it.each(NESTABLE)(
    'a %s child\'s timelineNodeItemId is in its own row of rowMemberIds',
    (_kind, build) => {
      const { registry, rows } = capturingIdentity();
      // Surrounded by leaves so the sample is not row 0 — an off-by-one in
      // either direction would still pass a single-child run.
      const children = [leafNode(), build(), leafNode()];
      const run = projectRun(children, registry);

      expect(run.children).toHaveLength(3);
      expect(rows()).toHaveLength(3);
      for (let i = 0; i < run.children.length; i += 1) {
        expect(rows()[i]).toContain(timelineNodeItemId(run.children[i]));
      }
    },
  );

  it('uses a detached group completion as the row anchor and identity member', () => {
    const { registry, rows } = capturingIdentity();
    const parent = makeItem({
      id: 'detached-agent',
      kind: 'tool_call',
      toolName: 'Agent',
      isBackground: true,
    });
    const completion = makeItem({
      id: 'complete:detached-agent',
      kind: 'tool_completion',
      toolName: 'Agent',
      completionOf: parent.id,
    });
    const detached: ActivityRunChild = {
      kind: 'group',
      parent,
      anchor: completion,
      completion,
      groupKey: parent.id,
      descendantCount: 0,
      latestChildSummary: '',
    };

    const run = projectRun([detached], registry);

    expect(timelineNodeItemId(run.children[0])).toBe(completion.id);
    expect(rows()[0]).toEqual([completion.id]);
  });

  it('holds for every kind at once, in one run', () => {
    const { registry, rows } = capturingIdentity();
    const children = NESTABLE.map(([, build]) => build());
    const run = projectRun(children, registry);

    expect(run.children).toHaveLength(NESTABLE.length);
    for (let i = 0; i < run.children.length; i += 1) {
      expect(rows()[i]).toContain(timelineNodeItemId(run.children[i]));
    }
  });

  it('the capturing wrapper forwards revision live, so a rebuild is observable', () => {
    // Guards the harness, not the app: a spread-based wrapper froze `revision`
    // at wrap time, which would have made every "did not rebuild" assertion
    // written against it pass unconditionally.
    const { registry } = capturingIdentity();
    const run = projectRun([leafNode({ id: 'a' }), leafNode({ id: 'b' })], registry);

    const before = registry.revision;
    registry.setCollapsed(run.runId, true);

    expect(registry.revision).toBeGreaterThan(before);
  });

});
