// A posts turn's folded prose as a run member: a narration row that
// settles as folded prose stays in its run, so there is no promotion out
// of the run to present, and the run's header counts it as a note.
import { describe, expect, it } from 'vitest';
import type { Item } from '../../types/models';
import { makeItem } from '../../../test/helpers/chat';
import { wholeRunNodeFields } from '../../../test/helpers/activityRuns';
import {
  itemTurnIndexKey,
  type ActivityRunNode,
  type ActivityRunChild,
} from '../../utils/subagentGrouping';
import { timelineRowDecorations } from './timelineRows';
import { planRowPromotion } from './rowPromotionPlan';
import { activityRunSummary } from './activityRunSummary';

function item(id: string, itemIndex: number, fields: Partial<Item>): Item {
  return makeItem({ id, turnIndex: 1, itemIndex, summary: id, ...fields });
}

function leaf(id: string, itemIndex: number, fields: Partial<Item>): ActivityRunChild {
  return { kind: 'leaf', item: item(id, itemIndex, fields) };
}

function run(children: ActivityRunChild[], fields: Partial<ActivityRunNode> = {}): ActivityRunNode {
  const ids = children.map((child) => (child.kind === 'leaf' ? child.item.id : ''));
  return {
    kind: 'activity_run',
    runId: `run-${ids[0]}`,
    threadId: 'thread-1',
    children,
    collapsed: true,
    live: false,
    atTail: false,
    mountedFrom: 0,
    mountedRows: children.length,
    membershipEpoch: 0,
    memberItemIds: ids,
    summaryItemIds: ids,
    ...wholeRunNodeFields(ids),
    ...fields,
  };
}

const tool = (id: string, index: number) => leaf(id, index, { kind: 'tool_call', toolName: 'Bash', posts: 1 });

describe('a narration row that settles as folded prose', () => {
  it('is not presented as leaving its run', () => {
    const thinking = leaf('think', 2, { kind: 'thinking', status: 'streaming', posts: 1 });
    const revealed = [run([tool('t1', 1), thinking], { collapsed: false, live: true, atTail: true })];
    const row = item('think', 2, { kind: 'assistant_text', posts: 1, meta: JSON.stringify({ narration: true }) });
    const plan = (settled: Item) => planRowPromotion({
      itemId: 'think',
      row: settled,
      revealed,
      structure: [tool('t1', 1), thinking],
      decorations: timelineRowDecorations(revealed, 1),
      activeTurnKey: 1,
      turnKeyOf: itemTurnIndexKey,
      discarded: new Set(),
    });
    expect(plan(row)).toBeNull();
    // The same row in an ordinary turn leaves the run, which is presented.
    expect(plan({ ...row, posts: 0 })).not.toBeNull();
  });
});

describe('the run header of a posts turn', () => {
  it('counts folded prose and images as notes, after notifications and before thinking', () => {
    const members = [
      item('t1', 1, { kind: 'tool_call', toolName: 'Bash' }),
      item('a1', 2, { kind: 'assistant_text', posts: 1 }),
      item('n1', 3, { kind: 'notification', toolName: 'hook', meta: '{}' }),
      item('h1', 4, { kind: 'thinking' }),
    ];
    const one = activityRunSummary(members, 'claude');
    expect(one.counts.entries.map((entry) => `${entry.count} ${entry.label}`))
      .toEqual(['1 Bash', '1 notification', '1 note', '1 thinking']);
    const two = activityRunSummary([...members, item('g1', 5, { kind: 'assistant_text', posts: 1 })], 'claude');
    expect(two.counts.entries.find((entry) => entry.key === 'note')?.label).toBe('notes');
  });
});
