import productionSnapshot from './__fixtures__/subagentGroupingProductionSnapshot.json?raw';
import { describe, expect, it } from 'vitest';
import {
  decoratedSubagentAggregates,
  enforceUniqueTimelineNodeKeys,
  findTimelineNodeIndex,
  groupItemsBySubagent,
  isToolTextBoundary,
  nodeContainsItem,
  sliceRevealedNodes,
  timelineNodeItemId,
  timelineNodeRepresentativeItem,
  timelineNodeKey,
  visibleTimelineItemIdForItem,
  type SubagentGroupNode,
  type TimelineLeaf,
  type WaitGroupNode,
  type TimelineNode,
} from './subagentGrouping';
import { groupConsecutiveReads } from './readGrouping';
import type { Item } from '../types/models';
import { installDiagnosticsCapture } from '../../test/helpers/diagnostics';

function mkItem(overrides: Partial<Item> & { id: string }): Item {
  const createdAt = overrides.createdAt ?? 0;
  return {
    rev: 0,
    threadId: 'thread-1',
    turnIndex: 0,
    itemIndex: 0,
    kind: 'assistant_text',
    role: 'assistant',
    status: 'completed',
    summary: '',
    createdAt,
    updatedAt: overrides.updatedAt ?? createdAt,
    ...overrides,
  };
}

function toolMeta(values: Record<string, unknown>): string {
  return JSON.stringify(values);
}

function codexWaitAgentMeta(): string {
  return toolMeta({ toolName: 'wait_agent', input: { tool: 'wait_agent' } });
}

function agentLaunch(id: string, itemIndex: number, toolName: 'Agent' | 'Task' = 'Agent'): Item {
  return mkItem({
    id,
    itemIndex,
    kind: 'tool_call',
    toolName,
    summary: `${toolName}: investigate`,
    meta: toolMeta({
      toolName,
      input: { description: 'investigate' },
    }),
  });
}

function expectGroup(node: TimelineNode): SubagentGroupNode {
  if (node.kind !== 'group') {
    throw new Error(`expected group node, got ${node.kind}`);
  }
  return node;
}

function expectLeaf(node: TimelineNode): TimelineLeaf {
  if (node.kind !== 'leaf') {
    throw new Error(`expected leaf node, got ${node.kind}`);
  }
  return node;
}

function expectWaitGroup(node: TimelineNode): WaitGroupNode {
  if (node.kind !== 'wait_group') {
    throw new Error(`expected wait_group node, got ${node.kind}`);
  }
  return node;
}

describe('groupItemsBySubagent', () => {
  it('keeps ordinary rows as leaves', () => {
    const nodes = groupItemsBySubagent([
      mkItem({ id: 'a', itemIndex: 0, summary: 'one' }),
      mkItem({ id: 'b', itemIndex: 1, summary: 'two' }),
    ]);

    expect(nodes.map((node) => expectLeaf(node).item.id)).toEqual(['a', 'b']);
  });

  it.each(['Agent', 'Task'] as const)('renders a Claude foreground %s as a group before children arrive', (toolName) => {
    const nodes = groupItemsBySubagent([agentLaunch('launch-1', 0, toolName)]);

    expect(nodes).toHaveLength(1);
    const group = expectGroup(nodes[0]);
    expect(group.parent.id).toBe('launch-1');
    expect(group.descendantCount).toBe(0);
  });

  it('does not group a tool_completion with Agent toolName', () => {
    const nodes = groupItemsBySubagent([
      mkItem({ id: 'comp', itemIndex: 0, kind: 'tool_completion', toolName: 'Agent', completionOf: 'agent-1' }),
    ]);

    expect(expectLeaf(nodes[0]).item.id).toBe('comp');
  });

  it('renders sibling foreground Agents as independent group cards', () => {
    const nodes = groupItemsBySubagent([
      agentLaunch('agent-1', 0),
      agentLaunch('agent-2', 1),
    ]);

    expect(nodes).toHaveLength(2);
    expect(expectGroup(nodes[0]).parent.id).toBe('agent-1');
    expect(expectGroup(nodes[1]).parent.id).toBe('agent-2');
    expect(nodeContainsItem(nodes[1], 'agent-2')).toBe(true);
  });

  it('keeps a backgrounded Claude launch and a Codex spawn as leaves; only the Claude card exists, at its completion', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'background-agent',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'Agent',
        isBackground: true,
        meta: toolMeta({ toolName: 'Agent' }),
      }),
      mkItem({
        id: 'codex-agent',
        itemIndex: 1,
        kind: 'tool_call',
        toolName: 'collab_agent',
        isBackground: true,
        meta: toolMeta({ toolName: 'collab_agent', input: { tool: 'spawn_agent' } }),
      }),
      mkItem({
        id: 'complete:background-agent',
        itemIndex: 2,
        kind: 'tool_completion',
        toolName: 'Agent',
        isBackground: true,
        completionOf: 'background-agent',
        summary: 'Agent: background-agent -> done',
      }),
    ]);

    // A settled Claude background launch: its pre-card launch row at the
    // launch, the card at the completion. A Codex spawn is never a card:
    // its completion may be claimed by a wait group, and the user ruled
    // its `launched` row stays exactly as it was — see `detachedLaunchIDs`
    // in the grouping.
    expect(nodes.map((node) => timelineNodeItemId(node))).toEqual([
      'background-agent',
      'codex-agent',
      'complete:background-agent',
    ]);
    expectLeaf(nodes[0]);
    expect(expectLeaf(nodes[1]).item.id).toBe('codex-agent');
    const backgroundGroup = expectGroup(nodes[2]);
    expect(backgroundGroup.parent.id).toBe('background-agent');
    expect(backgroundGroup.anchor.id).toBe('complete:background-agent');
  });

  it('keeps a running background launch at its position, even in an agent transcript', () => {
    const launch = { ...agentLaunch('bg', 2), parentId: 'scope', isBackground: true };
    const first = agentLaunch('fg', 1);
    first.parentId = launch.parentId;
    const nodes = groupItemsBySubagent([launch, first]);
    expect(expectGroup(nodes[0]).anchor).toBe(first);
    expect(expectLeaf(nodes[1]).item).toBe(launch);
  });

  it('builds the card at a failed background completion', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'bg-agent',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'Agent',
        isBackground: true,
        summary: 'Agent: investigate',
        meta: toolMeta({ toolName: 'Agent' }),
      }),
      mkItem({
        id: 'complete:bg-agent',
        itemIndex: 3,
        kind: 'tool_completion',
        toolName: 'Agent',
        status: 'errored',
        isBackground: true,
        completionOf: 'bg-agent',
        summary: 'Agent: investigate',
      }),
    ]);

    expect(nodes.map((node) => timelineNodeItemId(node))).toEqual([
      'bg-agent',
      'complete:bg-agent',
    ]);
    expectLeaf(nodes[0]);
    const group = expectGroup(nodes[1]);
    expect(group.parent.id).toBe('bg-agent');
    const completion = group.completion;
    expect(completion?.id).toBe('complete:bg-agent');
    expect(completion?.status).toBe('errored');
    expect(completion?.completionOf).toBe('bg-agent');
  });

  it('nests Codex subagent completions under the wait carrier when they share the wait payload', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'wait-1',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'wait_agent',
        meta: codexWaitAgentMeta(),
      }),
      mkItem({
        id: 'earlier',
        itemIndex: 1,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        completionOf: 'spawn-0',
        payloadId: 'payload-final',
      }),
      mkItem({
        id: 'complete-wait-1',
        itemIndex: 2,
        kind: 'tool_completion',
        toolName: 'wait_agent',
        completionOf: 'wait-1',
        payloadId: 'payload-final',
        payloadKind: 'tool_call_result',
      }),
      mkItem({
        id: 'complete-spawn-1',
        itemIndex: 3,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        completionOf: 'spawn-1',
        payloadId: 'payload-final',
        payloadKind: 'tool_call_result',
      }),
    ]);

    // Only subsequent results can belong to this wait via its payload.
    expect(nodes.map(timelineNodeItemId)).toEqual(['wait-1', 'earlier']);
    const group = expectWaitGroup(nodes[0]);
    expect(group.parent.id).toBe('wait-1');
    expect(group.children.map((node) => expectLeaf(node).item.id)).toEqual([
      'complete-spawn-1',
    ]);
    // The standalone wait_agent completion folds in as the header, and counts
    // as contained so a search hit on its id resolves to this wait_group row
    // (findTimelineNodeIndex → its index) instead of a silent scroll no-op.
    expect(group.completion?.id).toBe('complete-wait-1');
    expect(nodeContainsItem(group, 'complete-wait-1')).toBe(true);
    expect(findTimelineNodeIndex(nodes, 'complete-wait-1')).toBe(0);
    expect(nodeContainsItem(group, 'complete-spawn-1')).toBe(true);
  });

  it(
    'folds the wait_agent completion into the carrier so there is no standalone "Finished waiting" leaf or top-level key churn',
    () => {
      // Regression guard for the "Finished waiting" flash → snap the user reported.
      //
      // On a Codex wait completion, Go emits THREE separate provider:item_event
      // upserts, in order (internal/triage codex_background.go resolveSubagentsForWait,
      // tool_lifecycle.go persistSplitToolCompletion):
      //   (a) the wait_agent tool_call CARRIER, now status=completed
      //   (b) a standalone wait_agent tool_completion (id complete:<waitId>,
      //       completionOf=<waitId>) — NO wait_carrier_id
      //   (c) one collab_agent tool_completion per spawned agent, linked to the
      //       carrier (a) by shared wait payload or wait_carrier_id
      // (b) is written/emitted BEFORE (c). Today there is a real frame where the
      // store holds only [a, b]: (b) has no linked children, so the drop rule
      // (groupItemsBySubagent: drop a wait_agent completion only once its carrier
      // HAS children) does not fire, and (b) renders as a TOP-LEVEL leaf —
      // the briefly-visible "Finished waiting" row. When (c) lands, (b) is
      // dropped and (c) nests, so the top-level node set loses (b)'s key. Virtua
      // keys top-level rows by timelineNodeKey (MessageTimeline getKey), so that
      // identity delta drops a row — the visible snap.
      //
      // Note (b) can also be the ONLY completion evidence: a re-wait on
      // already-resolved agents, a partial wait, or an untracked launch yields
      // (b) with terminal agentsStates but ZERO (c). So the fix is to FOLD (b)
      // into the wait_group as its completion (and render its status), not to
      // drop it — gated on the carrier (a) being present so a page boundary that
      // loads (b) without (a) still renders something.
      //
      // Invariant: in the [a, b] frame (b) is folded into the wait_group as its
      // `completion` (NOT a top-level leaf), and the top-level key SET is
      // identical to the settled [a, b, c] frame — no row appears-then-vanishes,
      // so the virtualizer never drops/remounts a top-level row and there is no flash.
      const carrier = mkItem({
        id: 'wait-1', itemIndex: 0, kind: 'tool_call',
        toolName: 'wait_agent', status: 'completed', meta: codexWaitAgentMeta(),
      });
      const waitCompletion = mkItem({
        id: 'complete-wait-1', itemIndex: 1, kind: 'tool_completion',
        toolName: 'wait_agent', completionOf: 'wait-1', summary: 'wait_agent -> done',
        payloadId: 'payload-final', payloadKind: 'tool_call_result',
      });
      const childCompletion = mkItem({
        id: 'complete-spawn-1', itemIndex: 2, kind: 'tool_completion',
        toolName: 'collab_agent', completionOf: 'spawn-1',
        payloadId: 'payload-final', payloadKind: 'tool_call_result',
      });

      // Transient frame: only carrier (a) + standalone completion (b) loaded.
      const transient = groupItemsBySubagent([carrier, waitCompletion]);
      // Exactly one top-level node: the wait carrier, which OWNS (b).
      expect(transient).toHaveLength(1);
      const transientGroup = expectWaitGroup(transient[0]);
      expect(transientGroup.parent.id).toBe('wait-1');
      // (b) is folded in, never a free-standing top-level leaf…
      expect(transient.some((n) => n.kind === 'leaf' && n.item.id === 'complete-wait-1'))
        .toBe(false);
      // …it is the group's completion (the rendered "Finished waiting" header).
      expect(transientGroup.completion?.id).toBe('complete-wait-1');

      // Settled frame: child completion (c) arrives and links to the carrier.
      const settled = groupItemsBySubagent([carrier, waitCompletion, childCompletion]);
      expect(settled).toHaveLength(1);
      const settledGroup = expectWaitGroup(settled[0]);
      expect(settledGroup.children.map((n) => expectLeaf(n).item.id))
        .toEqual(['complete-spawn-1']);
      // (b) stays folded as the header even after (c) nests as a child.
      expect(settledGroup.completion?.id).toBe('complete-wait-1');

      // The anti-flash invariant: the top-level key SET is unchanged between the
      // [a, b] and [a, b, c] frames — no key is inserted then removed, so the
      // virtualizer never drops/remounts a top-level row.
      const transientKeys = new Set(transient.map(timelineNodeKey));
      const settledKeys = new Set(settled.map(timelineNodeKey));
      expect(settledKeys).toEqual(transientKeys);
    },
  );

  it.each([
    ['keeps terminal command completions as siblings after the terminal wait carrier', 'process_id'],
    ['keeps legacy camelCase terminal command completions flat by process', 'processId'],
  ])('%s', (_name, processKey) => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'waited-pid-1',
        itemIndex: 0,
        kind: 'terminal_interaction',
        meta: JSON.stringify({ [processKey]: 'pid-1' }),
      }),
      mkItem({
        id: 'complete-cmd-1',
        itemIndex: 1,
        kind: 'tool_completion',
        toolName: 'command_execution',
        completionOf: 'cmd-1',
        meta: JSON.stringify({ [processKey]: 'pid-1', wait_carrier_id: 'waited-pid-1' }),
      }),
    ]);

    expect(nodes).toHaveLength(2);
    const group = expectWaitGroup(nodes[0]);
    expect(group.parent.id).toBe('waited-pid-1');
    expect(group.children).toEqual([]);
    expect(expectLeaf(nodes[1]).item.id).toBe('complete-cmd-1');
  });

  it.each([
    ['nests target completions under an explicit wait_carrier_id', 'wait_carrier_id'],
    ['nests target completions under a legacy camelCase wait carrier id', 'waitCarrierID'],
  ])('%s', (_name, carrierKey) => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'wait-child',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'wait_agent',
        meta: codexWaitAgentMeta(),
      }),
      mkItem({
        id: 'complete-spawn-1',
        itemIndex: 1,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        completionOf: 'spawn-1',
        meta: JSON.stringify({ [carrierKey]: 'wait-child' }),
      }),
    ]);

    expect(nodes).toHaveLength(1);
    const group = expectWaitGroup(nodes[0]);
    expect(group.parent.id).toBe('wait-child');
    expect(group.children.map((node) => expectLeaf(node).item.id)).toEqual(['complete-spawn-1']);
  });

  it('projects a persisted Codex spawn/wait sequence: spawn leaf, and the spawn card under the wait group', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'spawn-review',
        itemIndex: 25,
        kind: 'tool_call',
        toolName: 'collab_agent',
        isBackground: true,
        summary: 'collab_agent: review',
        meta: toolMeta({
          toolName: 'collab_agent',
          input: {
            tool: 'spawn_agent',
            receiverThreadIds: ['child-review'],
            newAgentNickname: 'Chandrasekhar',
          },
        }),
      }),
      mkItem({
        id: 'wait-review',
        itemIndex: 33,
        kind: 'tool_call',
        toolName: 'wait_agent',
        summary: 'wait_agent',
        meta: toolMeta({
          input: {
            tool: 'wait_agent',
            receiverThreadIds: ['child-review'],
            agentsStates: {
              'child-review': {
                status: 'completed',
                message: 'Recommended | frontend/src/lib/components/chat/MessageTimeline.svelte:223 | retry layout',
              },
            },
          },
        }),
      }),
      mkItem({
        id: 'complete-wait-review',
        itemIndex: 68,
        kind: 'tool_completion',
        toolName: 'wait_agent',
        completionOf: 'wait-review',
        payloadId: 'payload-wait-review',
        payloadKind: 'tool_call_result',
        summary: 'wait_agent',
        meta: toolMeta({
          input: {
            tool: 'wait_agent',
            receiverThreadIds: ['child-review'],
            agentsStates: {
              'child-review': {
                status: 'completed',
                message: 'Recommended | frontend/src/lib/components/chat/MessageTimeline.svelte:223 | retry layout',
              },
            },
          },
        }),
      }),
      mkItem({
        id: 'complete-spawn-review',
        itemIndex: 69,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        completionOf: 'spawn-review',
        payloadId: 'payload-wait-review',
        payloadKind: 'tool_call_result',
        summary: 'collab_agent: review -> done',
        meta: toolMeta({ wait_carrier_id: 'wait-review', item_status: 'completed' }),
      }),
      mkItem({
        id: 'assistant-after-review',
        itemIndex: 70,
        kind: 'assistant_text',
        summary: 'The review caught one edge I agree with.',
      }),
    ]);

    expect(nodes).toHaveLength(3);
    expect(expectLeaf(nodes[0]).item.id).toBe('spawn-review');
    // The spawn's own completion carries `wait_carrier_id`, so the WAIT group
    // claims it — a wait link always wins, or a finished wait would render
    // with nothing under it. That completion is where the spawn's CARD
    // renders at the waited completion.
    const waitGroup = expectWaitGroup(nodes[1]);
    expect(waitGroup.parent.id).toBe('wait-review');
    expect(waitGroup.children).toHaveLength(1);
    const spawnCard = expectGroup(waitGroup.children[0]);
    expect(spawnCard.parent.id).toBe('spawn-review');
    expect(spawnCard.anchor.id).toBe('complete-spawn-review');
    expect(spawnCard.completion?.id).toBe('complete-spawn-review');
    // Folded completion resolves to this wait_group row (index 1) for
    // search-scroll, not -1.
    expect(nodeContainsItem(waitGroup, 'complete-wait-review')).toBe(true);
    expect(findTimelineNodeIndex(nodes, 'complete-wait-review')).toBe(1);
    expect(expectLeaf(nodes[2]).item.id).toBe('assistant-after-review');
    expect(findTimelineNodeIndex(nodes, 'complete-spawn-review')).toBe(1);
  });

  it('keeps mailbox-delivered agent completions flat after the waited row', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'wait-child',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'wait_agent',
        status: 'completed',
        meta: codexWaitAgentMeta(),
      }),
      mkItem({
        id: 'complete-wait-child',
        itemIndex: 1,
        kind: 'tool_completion',
        toolName: 'wait_agent',
        completionOf: 'wait-child',
      }),
      mkItem({
        id: 'complete-spawn-1',
        itemIndex: 2,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        completionOf: 'spawn-1',
      }),
    ]);

    expect(nodes).toHaveLength(2);
    const waited = expectWaitGroup(nodes[0]);
    expect(waited.parent.id).toBe('wait-child');
    expect(waited.completion?.id).toBe('complete-wait-child');
    expect(waited.children).toHaveLength(0);
    expect(expectLeaf(nodes[1]).item.id).toBe('complete-spawn-1');
  });

  it('folds a childless timeout wait completion into the wait group as the header', () => {
    // The no-children case (timeout / re-wait / partial / untracked launch):
    // carrier (a) + completion (b), no collab_agent children. (b) is the ONLY
    // status record, so it must surface — but as the group's folded header (the
    // rendered "Finished waiting"), NOT as a separate top-level leaf trailing a
    // still-"Waiting" carrier (the two-row stale display this change removes).
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'wait-child',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'wait_agent',
        status: 'completed',
        meta: codexWaitAgentMeta(),
      }),
      mkItem({
        id: 'complete-wait-child',
        itemIndex: 1,
        kind: 'tool_completion',
        toolName: 'wait_agent',
        completionOf: 'wait-child',
      }),
    ]);

    expect(nodes).toHaveLength(1);
    const group = expectWaitGroup(nodes[0]);
    expect(group.parent.id).toBe('wait-child');
    expect(group.children).toEqual([]);
    // (b) is folded as the header completion, carrying the "stays visible" intent.
    expect(group.completion?.id).toBe('complete-wait-child');
    // It is not a child (descendantCount stays 0). The anchor id stays the
    // carrier, but the folded completion still counts as contained so a search
    // hit on its id resolves to this row instead of a silent scroll no-op —
    // important here because (b) is the wait's only status record.
    expect(nodeContainsItem(group, 'complete-wait-child')).toBe(true);
    expect(findTimelineNodeIndex(nodes, 'complete-wait-child')).toBe(0);
  });

  it('folds each wait completion into its own wait group when several waits coexist', () => {
    // Two independent Codex waits in one window. The per-carrier maps must keep
    // them isolated: each wait_group folds only its own (b) and nests only its
    // own (c), linked by the shared wait payload — no cross-linking by carrier.
    const nodes = groupItemsBySubagent([
      mkItem({ id: 'wait-a', itemIndex: 0, kind: 'tool_call', toolName: 'wait_agent', meta: codexWaitAgentMeta() }),
      mkItem({
        id: 'complete-wait-a',
        itemIndex: 1,
        kind: 'tool_completion',
        toolName: 'wait_agent',
        completionOf: 'wait-a',
        payloadId: 'payload-a',
        payloadKind: 'tool_call_result',
      }),
      mkItem({
        id: 'complete-spawn-a',
        itemIndex: 2,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        completionOf: 'spawn-a',
        payloadId: 'payload-a',
        payloadKind: 'tool_call_result',
      }),
      mkItem({ id: 'wait-b', itemIndex: 3, kind: 'tool_call', toolName: 'wait_agent', meta: codexWaitAgentMeta() }),
      mkItem({
        id: 'complete-wait-b',
        itemIndex: 4,
        kind: 'tool_completion',
        toolName: 'wait_agent',
        completionOf: 'wait-b',
        payloadId: 'payload-b',
        payloadKind: 'tool_call_result',
      }),
      mkItem({
        id: 'complete-spawn-b',
        itemIndex: 5,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        completionOf: 'spawn-b',
        payloadId: 'payload-b',
        payloadKind: 'tool_call_result',
      }),
    ]);

    expect(nodes).toHaveLength(2);
    const groupA = expectWaitGroup(nodes[0]);
    const groupB = expectWaitGroup(nodes[1]);
    expect(groupA.parent.id).toBe('wait-a');
    expect(groupA.completion?.id).toBe('complete-wait-a');
    expect(groupA.children.map((node) => expectLeaf(node).item.id)).toEqual(['complete-spawn-a']);
    expect(groupB.parent.id).toBe('wait-b');
    expect(groupB.completion?.id).toBe('complete-wait-b');
    expect(groupB.children.map((node) => expectLeaf(node).item.id)).toEqual(['complete-spawn-b']);
    // No cross-linking: each completion resolves only to its own group.
    expect(findTimelineNodeIndex(nodes, 'complete-wait-a')).toBe(0);
    expect(findTimelineNodeIndex(nodes, 'complete-wait-b')).toBe(1);
    expect(nodeContainsItem(groupA, 'complete-wait-b')).toBe(false);
    expect(nodeContainsItem(groupB, 'complete-wait-a')).toBe(false);
  });

  it('keeps a non-Codex wait_agent-named tool flat', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'foreign-wait',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'wait_agent',
        meta: toolMeta({ toolName: 'wait_agent', input: { query: 'not Codex wait_agent' } }),
      }),
      mkItem({
        id: 'foreign-completion',
        itemIndex: 1,
        kind: 'tool_completion',
        toolName: 'wait_agent',
        completionOf: 'foreign-wait',
      }),
    ]);

    expect(nodes).toHaveLength(2);
    expect(nodes.map((node) => expectLeaf(node).item.id)).toEqual(['foreign-wait', 'foreign-completion']);
  });

  it('keeps a wait_agent completion as a top-level leaf when its carrier is not loaded', () => {
    // Page-boundary safety branch: the drop/fold is gated on the carrier being
    // loaded. If only the completion is in the window (the carrier paged out
    // above), it must stay a top-level leaf so the finished wait still renders
    // something rather than vanishing — the fold has nowhere to land.
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'complete-wait-orphan',
        itemIndex: 5,
        kind: 'tool_completion',
        toolName: 'wait_agent',
        completionOf: 'wait-paged-out',
      }),
    ]);

    expect(nodes).toHaveLength(1);
    expect(expectLeaf(nodes[0]).item.id).toBe('complete-wait-orphan');
  });

  it('does not treat non-empty terminal interactions as wait carriers', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'interacted-pid-1',
        itemIndex: 0,
        kind: 'terminal_interaction',
        status: 'completed',
        meta: JSON.stringify({ process_id: 'pid-1', has_stdin: true }),
      }),
      mkItem({
        id: 'complete-cmd-1',
        itemIndex: 1,
        kind: 'tool_completion',
        toolName: 'command_execution',
        completionOf: 'cmd-1',
        meta: JSON.stringify({ process_id: 'pid-1' }),
      }),
    ]);

    expect(nodes).toHaveLength(2);
    expect(nodes.map((node) => expectLeaf(node).item.id)).toEqual(['interacted-pid-1', 'complete-cmd-1']);
  });

  it('renders foreground Agent-named rows as groups even without inline marker meta', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'agent-like',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'Agent',
        meta: toolMeta({ toolName: 'Agent' }),
      }),
    ]);

    expect(expectGroup(nodes[0]).parent.id).toBe('agent-like');
  });

  it('keeps non-Agent/Task tool rows flat regardless of meta', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'marked-read',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'Read',
        meta: toolMeta({ toolName: 'Read' }),
      }),
    ]);

    expect(expectLeaf(nodes[0]).item.id).toBe('marked-read');
  });

  it('preserves order of Agents with intervening non-agent rows', () => {
    const nodes = groupItemsBySubagent([
      agentLaunch('agent-1', 0),
      mkItem({ id: 'bash', itemIndex: 1, kind: 'tool_call', toolName: 'Bash' }),
      agentLaunch('agent-2', 2),
    ]);

    expect(nodes).toHaveLength(3);
    expect(expectGroup(nodes[0]).parent.id).toBe('agent-1');
    expect(expectLeaf(nodes[1]).item.id).toBe('bash');
    expect(expectGroup(nodes[2]).parent.id).toBe('agent-2');
  });

  it('keeps group keys stable when older unrelated rows load', () => {
    const partial = groupItemsBySubagent([
      agentLaunch('agent-2', 2),
    ]);
    const partialGroup = expectGroup(partial[0]);

    const complete = groupItemsBySubagent([
      mkItem({ id: 'bash', itemIndex: 1, kind: 'tool_call', toolName: 'Bash' }),
      agentLaunch('agent-2', 2),
    ]);
    const completeGroup = expectGroup(complete[1]);

    expect(partialGroup.groupKey).toBe('agent-2');
    expect(completeGroup.groupKey).toBe(partialGroup.groupKey);
  });

  it('detects tool/text spacing boundaries after grouping', () => {
    const nodes = groupItemsBySubagent([
      mkItem({ id: 'user', itemIndex: 0, kind: 'user_text', role: 'user' }),
      agentLaunch('agent-1', 1),
      mkItem({ id: 'response', itemIndex: 2, kind: 'assistant_text', role: 'assistant' }),
    ]);

    expect(isToolTextBoundary(nodes, 0)).toBe(false);
    expect(isToolTextBoundary(nodes, 1)).toBe(true);
    expect(isToolTextBoundary(nodes, 2)).toBe(true);
  });
});

describe('groupItemsBySubagent — launch kinds', () => {
  function forkedSkill(
    id: string,
    itemIndex: number,
    overrides: Partial<Item> = {},
    name = 'code-review',
  ): Item {
    return mkItem({
      id,
      itemIndex,
      kind: 'tool_call',
      toolName: 'Skill',
      summary: `Skill: ${name}`,
      meta: toolMeta({
        toolName: 'Skill',
        input: { skill: name },
        skillFork: { agentId: `agent-${id}`, commandName: name },
      }),
      ...overrides,
    });
  }

  it('recognizes a forked Skill from its stored launch', () => {
    const skill = forkedSkill('skill-1', 0);
    expect(expectGroup(groupItemsBySubagent([skill])[0]).anchor).toBe(skill);
  });

  it('keeps an INLINE skill a plain leaf', () => {
    // No attributed row, no fork stamp, no descendant decoration: the skill
    // ran in the main context and is an ordinary tool row.
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'skill-1',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'Skill',
        status: 'completed',
        summary: 'Skill: init',
        meta: toolMeta({ toolName: 'Skill', input: { skill: 'init' } }),
      }),
      mkItem({ id: 'after', itemIndex: 1, kind: 'assistant_text', summary: 'done' }),
    ]);

    expect(nodes.map((node) => expectLeaf(node).item.id)).toEqual(['skill-1', 'after']);
  });

  it('groups a Skill row as a card once its re-upsert carries a decorated count', () => {
    // The main window holds no child rows, so a live fork shows through the
    // decoration triage re-pushes on the launch row once children exist.
    const input = { toolName: 'Skill', input: { skill: 'brainstorm' } };
    const skill = mkItem({
      id: 'skill-1',
      itemIndex: 0,
      kind: 'tool_call',
      toolName: 'Skill',
      status: 'running',
      summary: 'Skill: brainstorm',
      meta: toolMeta(input),
    });
    expect(expectLeaf(groupItemsBySubagent([skill])[0]).item.id).toBe('skill-1');

    const decorated = {
      ...skill,
      rev: 2,
      meta: toolMeta({ ...input, subagentDescendantCount: 2, subagentLatestChildSummary: 'option A' }),
    };
    const group = expectGroup(groupItemsBySubagent([decorated])[0]);
    expect(group.parent.id).toBe('skill-1');
    expect(group.descendantCount).toBe(2);
    expect(group.latestChildSummary).toBe('option A');
  });

  it('renders a SendMessage resume carrier as a group and folds its round-2 completion', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'toolu_resume',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'SendMessage',
        isBackground: true,
        status: 'running',
        summary: 'Agent: Frontend transitive suppression fix',
        meta: toolMeta({ task_id: 'a464e54e96a45cd0c', description: 'Frontend fix' }),
      }),
      mkItem({
        id: 'complete:toolu_resume',
        itemIndex: 2,
        kind: 'tool_completion',
        toolName: 'SendMessage',
        isBackground: true,
        completionOf: 'toolu_resume',
        summary: 'Agent: Frontend transitive suppression fix -> done',
      }),
    ]);

    expect(nodes.map((node) => timelineNodeItemId(node))).toEqual([
      'toolu_resume',
      'complete:toolu_resume',
    ]);
    expectLeaf(nodes[0]);
    const group = expectGroup(nodes[1]);
    expect(group.parent.id).toBe('toolu_resume');
    expect(group.completion?.id).toBe('complete:toolu_resume');
  });

  it('keeps an ordinary SendMessage a leaf', () => {
    const nodes = groupItemsBySubagent([
      mkItem({
        id: 'send-1',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'SendMessage',
        status: 'completed',
        summary: 'SendMessage: ping',
        meta: toolMeta({ toolName: 'SendMessage' }),
      }),
      mkItem({ id: 'after', itemIndex: 1, kind: 'assistant_text', summary: 'ok' }),
    ]);

    expect(nodes.map((node) => expectLeaf(node).item.id)).toEqual(['send-1', 'after']);
  });

  it('keeps a completion sibling as a top-level leaf when its launch is outside the window', () => {
    // Page boundary: the launch scrolled out of the loaded window, so nothing
    // can fold the sibling. It must still render rather than disappear —
    // the same trade `wait_group` makes with an unloaded wait carrier.
    const nodes = groupItemsBySubagent([
      mkItem({ id: 'main-text', itemIndex: 0, kind: 'assistant_text', summary: 'hi' }),
      mkItem({
        id: 'complete:bg-agent',
        itemIndex: 1,
        kind: 'tool_completion',
        toolName: 'Agent',
        isBackground: true,
        completionOf: 'bg-agent',
        summary: 'Agent: investigate -> done',
      }),
    ]);

    expect(nodes.map((node) => expectLeaf(node).item.id)).toEqual([
      'main-text',
      'complete:bg-agent',
    ]);
    expect(findTimelineNodeIndex(nodes, 'complete:bg-agent')).toBe(1);
  });

  it('resolves the completion to the card at the completion point, and the launch to its spawn leaf', () => {
    const nodes = groupItemsBySubagent([
      mkItem({ id: 'lead-text', itemIndex: 0, kind: 'assistant_text', summary: 'starting' }),
      mkItem({
        id: 'bg-agent',
        itemIndex: 1,
        kind: 'tool_call',
        toolName: 'Agent',
        isBackground: true,
        status: 'running',
        meta: toolMeta({ toolName: 'Agent' }),
      }),
      mkItem({
        id: 'complete:bg-agent',
        itemIndex: 2,
        kind: 'tool_completion',
        toolName: 'Agent',
        isBackground: true,
        completionOf: 'bg-agent',
        summary: 'Agent: investigate -> done',
      }),
    ]);

    expect(nodes.map((node) => timelineNodeItemId(node))).toEqual([
      'lead-text',
      'bg-agent',
      'complete:bg-agent',
    ]);
    expectLeaf(nodes[1]);
    const group = expectGroup(nodes[2]);
    expect(group.completion?.id).toBe('complete:bg-agent');
    // The card IS the completion point: a search hit on the completion's
    // own id (Go indexes its summary) lands on the card. The launch id is
    // the spawn leaf's — a scroll anchor taken on the spawn row must come
    // back to the spawn row, not to a card turns later.
    expect(nodeContainsItem(group, 'complete:bg-agent')).toBe(true);
    expect(nodeContainsItem(group, 'bg-agent')).toBe(false);
    expect(findTimelineNodeIndex(nodes, 'complete:bg-agent')).toBe(2);
    expect(findTimelineNodeIndex(nodes, 'bg-agent')).toBe(1);
    expect(timelineNodeItemId(group)).toBe('complete:bg-agent');
  });
});

describe('visibleTimelineItemIdForItem', () => {
  it.each(['Agent', 'Task', 'collab_agent', 'Bash'])('resolves a folded %s result only for a launch', toolName => {
    const launch = mkItem({ id: 'launch', parentId: 'scope', kind: 'tool_call', toolName });
    const result = mkItem({ id: 'result', parentId: 'scope', kind: 'tool_completion', completionOf: launch.id });
    const items = [launch, result];
    expect(visibleTimelineItemIdForItem(items, result.id)).toBe(toolName === 'Bash' ? result.id : launch.id);
    expect(visibleTimelineItemIdForItem([result], result.id)).toBe(result.id);
    expect(visibleTimelineItemIdForItem(items, 'unknown')).toBe('unknown');
  });
});

describe('sliceRevealedNodes', () => {
  function buildTimeline() {
    const launch = agentLaunch('agent-1', 1);
    return groupItemsBySubagent([
      mkItem({ id: 'think-0', itemIndex: 0, kind: 'thinking', summary: 'reasoning' }),
      launch,
      mkItem({ id: 'text-3', itemIndex: 3, kind: 'assistant_text', summary: 'final answer' }),
    ]);
  }

  it('returns the same array reference when the boundary is null (no gate)', () => {
    const nodes = buildTimeline();
    expect(sliceRevealedNodes(nodes, null)).toBe(nodes);
  });

  it('withholds the trailing run after a mid-sequence boundary', () => {
    const nodes = buildTimeline();
    // Boundary at the Agent launch (the group parent, position 0:1) reveals
    // the thinking row and the whole subagent group, withholds text-3.
    const revealed = sliceRevealedNodes(nodes, { turnIndex: 0, itemIndex: 1 });
    expect(revealed.map(timelineNodeItemId)).toEqual(['think-0', 'agent-1']);
    expect(revealed[1]).toBe(nodes[1]);
  });

  it('a streaming thinking row withholds the subsequent subagent group', () => {
    const nodes = buildTimeline();
    const revealed = sliceRevealedNodes(nodes, { turnIndex: 0, itemIndex: 0 });
    expect(revealed.map(timelineNodeItemId)).toEqual(['think-0']);
  });

  it('returns the same reference when the boundary is at or past the last node', () => {
    const nodes = buildTimeline();
    expect(sliceRevealedNodes(nodes, { turnIndex: 0, itemIndex: 3 })).toBe(nodes);
    expect(sliceRevealedNodes(nodes, { turnIndex: 9, itemIndex: 0 })).toBe(nodes);
  });

  it('compares turnIndex before itemIndex across turns', () => {
    const nodes = groupItemsBySubagent([
      mkItem({ id: 'a', turnIndex: 0, itemIndex: 5, summary: 'older turn tail' }),
      mkItem({ id: 'b', turnIndex: 1, itemIndex: 0, kind: 'thinking', summary: 'new turn' }),
      mkItem({ id: 'c', turnIndex: 1, itemIndex: 1, kind: 'tool_call', summary: 'tool' }),
    ]);
    // Boundary in turn 1 keeps the whole earlier turn even though its
    // itemIndex (5) is numerically larger than the boundary's (0).
    const revealed = sliceRevealedNodes(nodes, { turnIndex: 1, itemIndex: 0 });
    expect(revealed.map(timelineNodeItemId)).toEqual(['a', 'b']);
  });

  it('orders groups by the position of their anchor', () => {
    const nodes = buildTimeline();
    expect(timelineNodeRepresentativeItem(nodes[0]).itemIndex).toBe(0); // think leaf
    expect(timelineNodeRepresentativeItem(nodes[1]).itemIndex).toBe(1); // Agent group → parent
  });
});

describe('subagent anchor decoration', () => {
  // No window holds a launch with its children; the store stamps
  // `subagentDescendantCount` / `subagentLatestChildSummary` on the
  // anchor's meta (internal/store/subagent_items.go) and that decoration
  // is the card's only preview source.
  function decoratedLaunch(
    id: string,
    itemIndex: number,
    decoration: Record<string, unknown>,
  ): Item {
    return mkItem({
      id,
      itemIndex,
      kind: 'tool_call',
      toolName: 'Agent',
      summary: 'Agent: investigate',
      meta: toolMeta({
        toolName: 'Agent',
        input: { description: 'investigate' },
        ...decoration,
      }),
    });
  }

  it('truncates an oversized decorated preview', () => {
    const nodes = groupItemsBySubagent([
      decoratedLaunch('agent-1', 0, {
        subagentDescendantCount: 1,
        subagentLatestChildSummary: 'x'.repeat(400),
      }),
    ]);

    const group = expectGroup(nodes[0]);
    expect(group.latestChildSummary.endsWith('...')).toBe(true);
    expect(group.latestChildSummary.length).toBeLessThanOrEqual(163);
  });
});

describe('groupItemsBySubagent — leaf reuse across passes', () => {
  it('reuses leaf nodes for reference-identical Items (fast path)', () => {
    const a = mkItem({ id: 'a1', kind: 'assistant_text' });
    const b = mkItem({ id: 'b1', kind: 'tool_call', toolName: 'Bash' });
    const first = groupItemsBySubagent([a, b]);
    const second = groupItemsBySubagent([a, b]);
    expect(second[0]).toBe(first[0]);
    expect(second[1]).toBe(first[1]);
  });

  it('mints a fresh leaf for a replaced Item and keeps neighbors', () => {
    const a = mkItem({ id: 'a1', kind: 'assistant_text' });
    const b = mkItem({ id: 'b1', kind: 'tool_call', toolName: 'Bash' });
    const first = groupItemsBySubagent([a, b]);
    const bReplaced = mkItem({ id: 'b1', kind: 'tool_call', toolName: 'Bash', summary: 'grew' });
    const second = groupItemsBySubagent([a, bReplaced]);
    expect(second[0]).toBe(first[0]);
    expect(second[1]).not.toBe(first[1]);
    expect((second[1] as { item: Item }).item).toBe(bReplaced);
  });

  it('takes the leaf fast path for ordinary completions — completionOf alone is no grouping signal', () => {
    // Every plain tool call's completion carries `completionOf`; with no
    // launch or wait carrier loaded it cannot affect grouping, so the
    // window must hit the leaf fast path (reference-stable leaves prove
    // it allocated nothing structural).
    const call = mkItem({ id: 'b1', kind: 'tool_call', toolName: 'Bash' });
    const done = mkItem({
      id: 'complete:b1',
      itemIndex: 1,
      kind: 'tool_completion',
      toolName: 'Bash',
      completionOf: 'b1',
    });
    const first = groupItemsBySubagent([call, done]);
    expect(first.map((node) => expectLeaf(node).item.id)).toEqual(['b1', 'complete:b1']);
    const second = groupItemsBySubagent([call, done]);
    expect(second[0]).toBe(first[0]);
    expect(second[1]).toBe(first[1]);
  });
});

describe('groupItemsBySubagent — card reuse across passes', () => {
  it('reuses an unchanged awaited card', () => {
    const items = [agentLaunch('agent-1', 0)];
    const first = expectGroup(groupItemsBySubagent(items)[0]);
    const second = expectGroup(groupItemsBySubagent(items)[0]);
    expect(second).toBe(first);
  });

  it('reuses a detached card and rebuilds when its completion sibling is replaced', () => {
    const launch = mkItem({
      id: 'bg',
      itemIndex: 0,
      kind: 'tool_call',
      toolName: 'Agent',
      isBackground: true,
      meta: toolMeta({ toolName: 'Agent' }),
    });
    const completion = mkItem({
      id: 'complete:bg',
      itemIndex: 2,
      kind: 'tool_completion',
      toolName: 'Agent',
      completionOf: 'bg',
      status: 'running',
    });
    const first = groupItemsBySubagent([launch, completion]);
    const firstCard = expectGroup(first[1]);
    expect(firstCard.anchor.id).toBe('complete:bg');
    const second = groupItemsBySubagent([launch, completion]);
    expect(expectLeaf(second[0])).toBe(expectLeaf(first[0]));
    expect(expectGroup(second[1])).toBe(firstCard);

    // The completion row settles (Item replaced) → the card is anchored on
    // a different Item and must rebuild.
    const settled = mkItem({
      id: 'complete:bg',
      itemIndex: 2,
      kind: 'tool_completion',
      toolName: 'Agent',
      completionOf: 'bg',
      status: 'completed',
    });
    const third = groupItemsBySubagent([launch, settled]);
    const thirdCard = expectGroup(third[1]);
    expect(thirdCard).not.toBe(firstCard);
    expect(thirdCard.anchor).toBe(settled);
  });

  it("rebuilds an awaited card when its launch's completion sibling arrives", () => {
    const items = [agentLaunch('agent-1', 0)];
    const first = expectGroup(groupItemsBySubagent(items)[0]);
    const withSibling = [
      ...items,
      mkItem({
        id: 'complete:agent-1',
        itemIndex: 3,
        kind: 'tool_completion',
        toolName: 'Agent',
        completionOf: 'agent-1',
      }),
    ];
    const second = expectGroup(groupItemsBySubagent(withSibling)[0]);
    expect(second).not.toBe(first);
    expect(second.completion?.id).toBe('complete:agent-1');
  });

  it('keeps the waited result when its launch enters and leaves this page', () => {
    const launch = mkItem({
      id: 'spawn', kind: 'tool_call', toolName: 'collab_agent', meta: toolMeta({ input: { tool: 'spawn_agent' } }),
    });
    const wait = mkItem({
      id: 'wait', itemIndex: 1, kind: 'tool_call', toolName: 'wait_agent', meta: codexWaitAgentMeta(),
    });
    const result = mkItem({
      id: 'done', itemIndex: 2, kind: 'tool_completion', toolName: 'collab_agent', completionOf: launch.id,
      completionLaunch: launch, meta: toolMeta({ wait_carrier_id: wait.id }),
    });
    const waiting = () => expectWaitGroup(groupItemsBySubagent([wait, result])[0]);
    const initial = waiting();
    const fromContext = expectGroup(initial.children[0]);
    expect(fromContext.parent).toBe(launch);
    expect(waiting()).toBe(initial);

    const stored = { ...launch, summary: 'Updated description' };
    const withLaunch = groupItemsBySubagent([stored, wait, result]);
    expect(withLaunch.map(timelineNodeItemId)).toEqual([launch.id, wait.id]);
    const loadedWait = expectWaitGroup(withLaunch[1]);
    expect(expectGroup(loadedWait.children[0]).parent).toBe(stored);
    expect(findTimelineNodeIndex(withLaunch, result.id)).toBe(1);
    expect(expectGroup(waiting().children[0]).parent).toBe(launch);

    const noContext = { ...result, completionLaunch: undefined };
    const withoutLaunch = expectWaitGroup(groupItemsBySubagent([wait, noContext])[0]);
    expect(expectLeaf(withoutLaunch.children[0]).item).toBe(noContext);
  });

  it('reuses a wait group and rebuilds when its standalone completion folds in', () => {
    const carrier = mkItem({
      id: 'wait-1',
      itemIndex: 0,
      kind: 'tool_call',
      toolName: 'wait_agent',
      meta: codexWaitAgentMeta(),
    });
    const first = expectWaitGroup(groupItemsBySubagent([carrier])[0]);
    const second = expectWaitGroup(groupItemsBySubagent([carrier])[0]);
    expect(second).toBe(first);

    const finished = mkItem({
      id: 'complete:wait-1',
      itemIndex: 1,
      kind: 'tool_completion',
      toolName: 'wait_agent',
      completionOf: 'wait-1',
    });
    const third = expectWaitGroup(groupItemsBySubagent([carrier, finished])[0]);
    expect(third).not.toBe(first);
    expect(third.completion?.id).toBe('complete:wait-1');
  });
});

describe('groupItemsBySubagent — immutable completion cards across repeated executions', () => {
  function codexSpawn(id: string, itemIndex: number): Item {
    return mkItem({
      id,
      itemIndex,
      kind: 'tool_call',
      toolName: 'collab_agent',
      isBackground: true,
      summary: 'spawn',
      meta: toolMeta({ toolName: 'collab_agent', input: { tool: 'spawn_agent' } }),
    });
  }

  /** The mailbox's row shape: `complete:<launch>:delivery:<content hash>`. */
  function delivery(
    launchId: string,
    hash: string,
    itemIndex: number,
    overrides: Partial<Item> = {},
  ): Item {
    return mkItem({
      id: `complete:${launchId}:delivery:${hash}`,
      itemIndex,
      kind: 'tool_completion',
      toolName: 'collab_agent',
      isBackground: true,
      completionOf: launchId,
      summary: `delivery ${hash}`,
      ...overrides,
    });
  }

  function keysWithin(nodes: readonly TimelineNode[]): string[] {
    const keys: string[] = [];
    for (const node of nodes) {
      keys.push(timelineNodeKey(node));
      if (node.kind === 'wait_group') {
        keys.push(...keysWithin(node.children));
      }
    }
    return keys;
  }

  function expectNoDuplicateKeys(nodes: readonly TimelineNode[]): void {
    const keys = keysWithin(nodes);
    expect(new Set(keys).size).toBe(keys.length);
  }

  it('uses the last result’s launch context until the launch itself loads', () => {
    const spawn = codexSpawn('spawn', 0);
    const latest = { ...spawn, summary: 'refreshed' };
    const a = delivery('spawn', 'aaa', 1, { completionLaunch: spawn });
    const b = delivery('spawn', 'bbb', 2, { completionLaunch: latest });

    const unloaded = groupItemsBySubagent([a, b]);
    expect(expectGroup(unloaded[0]).parent).toBe(latest);
    expect(expectGroup(unloaded[1]).parent).toBe(latest);

    const loaded = { ...spawn, summary: 'stored' };
    const withLaunch = groupItemsBySubagent([loaded, a, b]);
    expect(expectGroup(withLaunch[1]).parent).toBe(loaded);
    expect(expectGroup(withLaunch[2]).parent).toBe(loaded);
  });

  it('gives every completion its own card and expansion identity', () => {
    const nodes = groupItemsBySubagent([
      codexSpawn('spawn-1', 0),
      delivery('spawn-1', 'aaa', 1),
      delivery('spawn-1', 'bbb', 2),
      delivery('spawn-1', 'ccc', 3),
    ]);

    expect(nodes.map((node) => timelineNodeItemId(node))).toEqual([
      'spawn-1',
      'complete:spawn-1:delivery:aaa',
      'complete:spawn-1:delivery:bbb',
      'complete:spawn-1:delivery:ccc',
    ]);
    expect(expectLeaf(nodes[0]).item.id).toBe('spawn-1');
    const card = expectGroup(nodes[1]);
    expect(card.anchor.id).toBe('complete:spawn-1:delivery:aaa');
    expect(expectGroup(nodes[2]).anchor.id).toBe('complete:spawn-1:delivery:bbb');
    expect(expectGroup(nodes[3]).anchor.id).toBe('complete:spawn-1:delivery:ccc');
    expect(nodes.filter((node) => node.kind === 'group')).toHaveLength(3);
    expect(card.completion?.id).toBe('complete:spawn-1:delivery:aaa');
    expect(card.groupKey).toBe('complete:spawn-1:delivery:aaa');
    expect(timelineNodeKey(card)).toBe('g:thread-1:complete:spawn-1:delivery:aaa');
    expectNoDuplicateKeys(nodes);
  });

  it('keeps a completed card when a new execution arrives', () => {
    const spawn = codexSpawn('spawn-1', 0);
    const first = delivery(spawn.id, 'first', 2);
    const before = expectGroup(groupItemsBySubagent([spawn, first])[1]);
    const second = delivery(spawn.id, 'second', 4);
    const nodes = groupItemsBySubagent([spawn, first, second]);
    expect(nodes[1]).toBe(before);
    expect(expectGroup(nodes[2]).groupKey).not.toBe(before.groupKey);
    expectNoDuplicateKeys(nodes);
  });

  it('keeps the anchor and its key put when a fourth delivery appends', () => {
    const items = [
      codexSpawn('spawn-1', 0),
      delivery('spawn-1', 'aaa', 1),
      delivery('spawn-1', 'bbb', 2),
      delivery('spawn-1', 'ccc', 3),
    ];
    const before = expectGroup(groupItemsBySubagent(items)[1]);
    const beforeKey = timelineNodeKey(before);

    const nodes = groupItemsBySubagent([...items, delivery('spawn-1', 'ddd', 4)]);
    const after = expectGroup(nodes[1]);
    expect(after.anchor.id).toBe(before.anchor.id);
    expect(timelineNodeKey(after)).toBe(beforeKey);
    expect(expectGroup(nodes[4]).anchor.id).toBe('complete:spawn-1:delivery:ddd');
    expect(after).toEqual(before);
    expectNoDuplicateKeys(nodes);
  });

  it('places a later completion in its own wait group', () => {
    const nodes = groupItemsBySubagent([
      codexSpawn('spawn-1', 0),
      delivery('spawn-1', 'aaa', 1),
      mkItem({
        id: 'wait-1',
        itemIndex: 2,
        kind: 'tool_call',
        toolName: 'wait_agent',
        meta: codexWaitAgentMeta(),
      }),
      delivery('spawn-1', 'bbb', 3, {
        meta: toolMeta({ wait_carrier_id: 'wait-1' }),
      }),
    ]);

    expect(nodes.map((node) => timelineNodeItemId(node))).toEqual([
      'spawn-1',
      'complete:spawn-1:delivery:aaa',
      'wait-1',
    ]);
    const card = expectGroup(nodes[1]);
    expect(card.anchor.id).toBe('complete:spawn-1:delivery:aaa');
    const wait = expectWaitGroup(nodes[2]);
    expect(wait.children.map((child) => expectGroup(child).anchor.id)).toEqual([
      'complete:spawn-1:delivery:bbb',
    ]);
    expect(card.completion?.id).toBe('complete:spawn-1:delivery:aaa');
    expectNoDuplicateKeys(nodes);
  });

  it('preserves both waited and independent completion cards', () => {
    const nodes = groupItemsBySubagent([
      codexSpawn('spawn-1', 0),
      mkItem({
        id: 'wait-1',
        itemIndex: 1,
        kind: 'tool_call',
        toolName: 'wait_agent',
        meta: codexWaitAgentMeta(),
      }),
      delivery('spawn-1', 'aaa', 2, { meta: toolMeta({ wait_carrier_id: 'wait-1' }) }),
      delivery('spawn-1', 'bbb', 3),
    ]);

    const wait = expectWaitGroup(nodes[1]);
    const card = expectGroup(wait.children[0]);
    expect(card.parent.id).toBe('spawn-1');
    expect(card.anchor.id).toBe('complete:spawn-1:delivery:aaa');
    expect(timelineNodeKey(card)).toBe('g:thread-1:complete:spawn-1:delivery:aaa');
    expect(expectGroup(nodes[2]).anchor.id).toBe('complete:spawn-1:delivery:bbb');
    expect(card.completion?.id).toBe('complete:spawn-1:delivery:aaa');
    expectNoDuplicateKeys(nodes);
  });

  it('adds an earlier card without moving the already loaded card', () => {
    const spawn = codexSpawn('spawn-1', 0);
    const later = delivery('spawn-1', 'bbb', 3);
    const first = groupItemsBySubagent([spawn, later]);
    expect(expectGroup(first[1]).anchor.id).toBe('complete:spawn-1:delivery:bbb');

    const earlier = delivery('spawn-1', 'aaa', 2);
    const nodes = groupItemsBySubagent([spawn, earlier, later]);
    const card = expectGroup(nodes[1]);
    expect(card.anchor.id).toBe('complete:spawn-1:delivery:aaa');
    expect(timelineNodeKey(card)).toBe('g:thread-1:complete:spawn-1:delivery:aaa');
    expect(expectGroup(nodes[2]).anchor.id).toBe('complete:spawn-1:delivery:bbb');
    expect(nodes.filter((node) => node.kind === 'group')).toHaveLength(2);
    expectNoDuplicateKeys(nodes);
  });

  it('leaves an awaited launch anchored on itself, key unchanged', () => {
    const nodes = groupItemsBySubagent([
      agentLaunch('agent-1', 0),
    ]);
    const card = expectGroup(nodes[0]);
    expect(card.anchor).toBe(card.parent);
    expect(card.groupKey).toBe('agent-1');
    expect(timelineNodeKey(card)).toBe('g:thread-1:agent-1');
  });
});


// Structural regression fixture: the item shapes from the pane that froze on
// 2026-08-29, with every content field replaced by a placeholder at
// extraction time (ids, kinds, tool names, parent/completion links, turn and
// item indexes, and only the meta keys the launch predicate reads). It is
// here because the freeze was a SHAPE — 14 launches with 2-4 durable
// completion deliveries each — that no hand-written fixture had.
describe('groupItemsBySubagent — production snapshot shape', () => {
  // Parsed fresh from its text, so no test can change another's copy.
  const snapshot = JSON.parse(productionSnapshot) as Item[];

  /**
   * Duplicate keys WITHIN one rendered list, which is the only scope that
   * matters: `each_key_duplicate` is per keyed block, and leaf nodes are
   * legitimately reference-shared between lists.
   */
  function duplicateKeysPerList(nodes: readonly TimelineNode[], found: string[] = []): string[] {
    const seen = new Set<string>();
    for (const node of nodes) {
      const key = timelineNodeKey(node);
      if (seen.has(key)) found.push(key);
      seen.add(key);
      if (node.kind === 'wait_group') {
        duplicateKeysPerList(node.children, found);
      }
    }
    return found;
  }

  it('projects the whole snapshot with no duplicate key in any list and one card per completion', () => {
    // The fixture must still hold the shape that froze the pane: without
    // repeated deliveries the assertions below pass on any projection.
    const deliveriesByLaunch = new Map<string, number>();
    for (const item of snapshot) {
      if (item.kind !== 'tool_completion' || !item.completionOf) continue;
      deliveriesByLaunch.set(item.completionOf, (deliveriesByLaunch.get(item.completionOf) ?? 0) + 1);
    }
    const repeated = [...deliveriesByLaunch.values()].filter((count) => count > 1);
    expect(repeated.length).toBeGreaterThanOrEqual(10);
    expect(Math.max(...repeated)).toBeGreaterThanOrEqual(3);

    const nodes = groupConsecutiveReads(groupItemsBySubagent(snapshot));
    expect(duplicateKeysPerList(nodes)).toEqual([]);

    const cardsByAnchor = new Map<string, number>();
    const walk = (list: readonly TimelineNode[]): void => {
      for (const node of list) {
        if (node.kind === 'group') {
          cardsByAnchor.set(node.anchor.id, (cardsByAnchor.get(node.anchor.id) ?? 0) + 1);
        }
        if (node.kind === 'wait_group') walk(node.children);
      }
    };
    walk(nodes);
    expect(cardsByAnchor.size).toBeGreaterThan(0);
    expect([...cardsByAnchor.values()].filter((count) => count !== 1)).toEqual([]);
  });
});

// The class tripwire: whatever the projection gets wrong, Svelte must never
// be handed two rows with one key inside a keyed block — the throw aborts the
// update batch and the pane stops rendering (2026-08-29). Diagnostics are
// asserted through the real capture pipeline, per test/helpers/diagnostics.
describe('enforceUniqueTimelineNodeKeys', () => {
  const diagnostics = installDiagnosticsCapture();

  it('re-keys the later of two colliding rows and keeps the order', async () => {
    // Two distinct Items carrying one id — what a transport-gap replay
    // produces — so the projection mints two leaves with the same key.
    const nodes = groupItemsBySubagent([
      mkItem({ id: 'dup', itemIndex: 0, summary: 'first' }),
      mkItem({ id: 'dup', itemIndex: 1, summary: 'second' }),
    ]);
    expect(nodes.map((node) => timelineNodeKey(node))).toEqual([
      'l:thread-1:dup',
      'l:thread-1:dup',
    ]);

    enforceUniqueTimelineNodeKeys(nodes);

    expect(nodes.map((node) => timelineNodeKey(node))).toEqual([
      'l:thread-1:dup',
      'l:thread-1:dup#2',
    ]);
    expect(nodes.map((node) => expectLeaf(node).item.summary)).toEqual(['first', 'second']);

    const records = await diagnostics.all();
    expect(records).toHaveLength(1);
    expect(records[0].message).toContain('duplicate timeline node key');
    // Constant message, variables in the detail — otherwise every colliding
    // key mints its own dedupe signature.
    expect(records[0].message).not.toContain('l:thread-1:dup');
    expect(records[0].detail).toContain('l:thread-1:dup#2');
    expect(diagnostics.warnings().join('\n')).toContain('duplicate timeline node keys');
  });

  it('holds the repaired key across later renders', () => {
    const nodes = groupItemsBySubagent([
      mkItem({ id: 'dup', itemIndex: 0 }),
      mkItem({ id: 'dup', itemIndex: 1 }),
    ]);
    enforceUniqueTimelineNodeKeys(nodes);
    const repaired = timelineNodeKey(nodes[1]);
    // A suffix recomputed per pass would remount the row on every
    // projection; the memo is what makes the repair stable.
    enforceUniqueTimelineNodeKeys(nodes);
    expect(timelineNodeKey(nodes[1])).toBe(repaired);
  });

  it('repairs a collision in a wait and keeps sibling lists independent', async () => {
    const first = expectLeaf(groupItemsBySubagent([mkItem({ id: 'dup' })])[0]);
    const second = expectLeaf(groupItemsBySubagent([mkItem({ id: 'dup' })])[0]);
    const wait: WaitGroupNode = {
      kind: 'wait_group',
      parent: mkItem({ id: 'wait' }),
      groupKey: 'wait:wait',
      children: [first],
    };
    enforceUniqueTimelineNodeKeys([first, wait]);
    expect(await diagnostics.messages()).toEqual([]);
    wait.children.push(second);
    enforceUniqueTimelineNodeKeys([first, wait]);
    expect(wait.children.map(timelineNodeKey)).toEqual(['l:thread-1:dup', 'l:thread-1:dup#2']);
    expect(await diagnostics.messages()).toHaveLength(1);
  });

  it('says nothing about a well-formed projection', async () => {
    const nodes = groupItemsBySubagent([
      agentLaunch('agent-1', 0),
      mkItem({ id: 'after', itemIndex: 2, summary: 'prose' }),
    ]);
    enforceUniqueTimelineNodeKeys(nodes);
    expect(await diagnostics.messages()).toEqual([]);
  });

  it('reports — and cannot repair — the SAME node object twice in one list', async () => {
    // The residual case: a per-object key memo cannot separate two
    // occurrences of one object, and rewriting the list is not this pass's
    // to make. The report is the whole remedy; `TimelineVirtualizer.keysFor`
    // stays the top-level backstop.
    const shared = expectLeaf(groupItemsBySubagent([mkItem({ id: 'twice' })])[0]);

    enforceUniqueTimelineNodeKeys([shared, shared]);

    expect(timelineNodeKey(shared)).toBe('l:thread-1:twice');
    const records = await diagnostics.all();
    expect(records).toHaveLength(1);
    expect(records[0].detail).toContain('1 shared-node');
  });
});

describe('decoratedSubagentAggregates', () => {
  // The store bounds a resumed agent's decoration per ROUND (each round is
  // its own card) and stamps the whole-transcript count on the root only,
  // which the agent pane — scoped to the root, showing every round — uses
  // as its hydration expectation.
  function anchor(decoration: Record<string, unknown>): Item {
    return mkItem({
      id: 'agent-1',
      itemIndex: 0,
      kind: 'tool_call',
      toolName: 'Agent',
      summary: 'Agent: investigate',
      meta: toolMeta({ toolName: 'Agent', input: { description: 'investigate' }, ...decoration }),
    });
  }

  it('reads the round count and the whole-transcript count separately', () => {
    const agg = decoratedSubagentAggregates(anchor({
      subagentDescendantCount: 3,
      subagentTranscriptDescendantCount: 11,
      subagentLatestChildSummary: ' go test ./... ',
    }));
    expect(agg.count).toBe(3);
    expect(agg.transcriptCount).toBe(11);
    expect(agg.summary).toBe('go test ./...');
  });

  // `present` separates "decorated with no preview" (the store always
  // writes the count key, possibly 0, and drops an empty summary) from a
  // write that carries no decoration, which a mounted card answers with
  // the node's build-time preview.
  it('reports whether the record carries the decoration at all', () => {
    expect(decoratedSubagentAggregates(anchor({})))
      .toEqual({ present: false, count: 0, transcriptCount: 0, summary: '' });
    expect(decoratedSubagentAggregates(anchor({ subagentDescendantCount: 0 })))
      .toEqual({ present: true, count: 0, transcriptCount: 0, summary: '' });
    expect(decoratedSubagentAggregates(anchor({ subagentDescendantCount: '3', subagentLatestChildSummary: 'x' })).present)
      .toBe(false);
  });

  it('falls back to the round count when the anchor has no rounds', () => {
    expect(decoratedSubagentAggregates(anchor({ subagentDescendantCount: 4 })).transcriptCount).toBe(4);
  });

  it('reads a detached launch off its completion record and ignores the launch row', () => {
    const completion = mkItem({
      id: 'complete:agent-1',
      itemIndex: 1,
      kind: 'tool_completion',
      toolName: 'Agent',
      completionOf: 'agent-1',
      meta: JSON.stringify({ subagentDescendantCount: 14, subagentLatestChildSummary: 'go test ./...' }),
    });
    const agg = decoratedSubagentAggregates(anchor({ subagentDescendantCount: 3, subagentLatestChildSummary: 'stale' }), completion);
    expect(agg.count).toBe(14);
    expect(agg.summary).toBe('go test ./...');
    const bare = decoratedSubagentAggregates(anchor({ subagentDescendantCount: 3 }), { ...completion, meta: '' });
    expect(bare.count).toBe(0);
    expect(bare.present).toBe(false);
  });

  it('never lets the transcript count drop below the round count', () => {
    expect(decoratedSubagentAggregates(anchor({
      subagentDescendantCount: 4,
      subagentTranscriptDescendantCount: 2,
    })).transcriptCount).toBe(4);
    expect(decoratedSubagentAggregates(anchor({
      subagentDescendantCount: 4,
      subagentTranscriptDescendantCount: 'many',
    })).transcriptCount).toBe(4);
  });
});

describe('a detached launch’s card reads its counts off the completion sibling', () => {
  it('counts the stamped total with nothing loaded', () => {
    const nodes = groupItemsBySubagent(
      [
        mkItem({
          id: 'bg-agent',
          itemIndex: 0,
          kind: 'tool_call',
          toolName: 'Agent',
          isBackground: true,
          meta: toolMeta({ toolName: 'Agent', input: { description: 'review' } }),
        }),
        mkItem({
          id: 'complete:bg-agent',
          itemIndex: 5,
          kind: 'tool_completion',
          toolName: 'Agent',
          isBackground: true,
          completionOf: 'bg-agent',
          summary: 'Agent: review -> done',
          meta: JSON.stringify({ subagentDescendantCount: 3, subagentLatestChildSummary: 'go test ./...' }),
        }),
      ],
    );

    const card = expectGroup(nodes[1]);
    expect(card.anchor.id).toBe('complete:bg-agent');
    expect(card.descendantCount).toBe(3);
    expect(card.latestChildSummary).toBe('go test ./...');
  });
});

it('renders a detached completion card from page context without inventing a launch row', () => {
  const launch = mkItem({ id: 'context-agent', threadId: 't', parentId: 'ended', kind: 'tool_call', toolName: 'Agent',
    status: 'running', isBackground: true, turnIndex: 0, itemIndex: 0 });
  const completion = mkItem({ id: 'context-completion', threadId: 't', kind: 'tool_completion',
    toolName: 'Agent', completionOf: launch.id, completionLaunch: launch, turnIndex: 5, itemIndex: 10 });
  const nodes = groupItemsBySubagent([completion]);
  expect(nodes).toHaveLength(1);
  expect(nodes[0]).toMatchObject({ kind: 'group', parent: { id: launch.id }, anchor: { id: completion.id } });
  expect(findTimelineNodeIndex(nodes, launch.id)).toBe(-1);
});
