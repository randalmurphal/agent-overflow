// What reads "the assistant's answer" in a posts turn: the response pill
// goes on the turn's last post when it sits directly below a run, as on
// ordinary prose; folded prose and an async question card are never the
// answer; the nav rail preview shows the last post.
import { describe, expect, it } from 'vitest';
import type { Item } from '../../types/models';
import { makeItem } from '../../../test/helpers/chat';
import { wholeRunNodeFields } from '../../../test/helpers/activityRuns';
import {
  itemTurnIndexKey,
  type ActivityRunNode,
  type ActivityRunChild,
  type TimelineNode,
} from '../../utils/subagentGrouping';
import { timelineRowDecorations } from './timelineRows';
import { turnPreview } from './messageNavRail';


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
const folded = (id: string, index: number) => leaf(id, index, { kind: 'assistant_text', posts: 1 });
const posted = (id: string, index: number) => leaf(id, index, { kind: 'assistant_text', posts: 2 });

describe('the response pill in a posts turn', () => {
  it('goes on the post directly below the run', () => {
    const decorations = timelineRowDecorations([run([tool('t1', 1), folded('a1', 2)]), posted('p1', 3)], null);
    expect(decorations.responsePillIndexes).toEqual(new Set([1]));
    expect(decorations.responseDividerIndexes).toEqual(new Set([1]));
  });

  it('leaves a post after a post without a divider or a pill', () => {
    const nodes = [run([tool('t1', 1), folded('a1', 2)]), posted('p1', 3), posted('p2', 4)];
    const decorations = timelineRowDecorations(nodes, null);
    expect(decorations.responsePillIndexes).toEqual(new Set());
    expect(decorations.responseDividerIndexes).toEqual(new Set([1]));
  });

  it('never goes on folded prose or a question card, even when the turn has no post', () => {
    const card = leaf('q1', 3, { kind: 'assistant_text', posts: 1, meta: JSON.stringify({ questions: [] }) });
    const decorations = timelineRowDecorations([run([tool('t1', 1), folded('a1', 2)]), card], null);
    expect(decorations.responsePillIndexes).toEqual(new Set());
    expect(decorations.responseDividerIndexes).toEqual(new Set());
  });

  it('decides the post on the whole structure, as an ordinary turn decides its answer', () => {
    const revealed = [run([tool('t1', 1)]), posted('p1', 3)];
    const structure = [tool('t1', 1), posted('p1', 3), posted('p2', 4)];
    expect(timelineRowDecorations(revealed, null, itemTurnIndexKey, structure).responsePillIndexes).toEqual(new Set());
  });

  it('stays on the post Claude kept when it discarded a later one', () => {
    const lead = run([tool('t1', 1), folded('a1', 2)]);
    const live = timelineRowDecorations([lead, posted('p1', 3), posted('p2', 4)], null, itemTurnIndexKey, undefined, new Set(['p2']));
    const served = timelineRowDecorations([lead, posted('p1', 3), leaf('p2', 4, { kind: 'assistant_text', posts: 2, discardedBy: 'record' })], null);
    for (const decorations of [live, served]) {
      expect(decorations.responsePillIndexes).toEqual(new Set([1]));
      expect(decorations.responseDividerIndexes).toEqual(new Set([1]));
    }
  });

  it('leaves an ordinary turn’s prose after prose without a pill, as today', () => {
    const plain = (id: string, index: number) => leaf(id, index, { kind: 'assistant_text' });
    const decorations = timelineRowDecorations([run([leaf('t1', 1, { kind: 'tool_call' })]), plain('a1', 2), plain('a2', 3)], null);
    expect(decorations.responsePillIndexes).toEqual(new Set());
    expect(decorations.responseDividerIndexes).toEqual(new Set([1]));
  });
});

// A divider that mounts or unmounts when the turn settles moves the
// response under the reader while its text is still revealing.
describe('turn settlement', () => {
  const user = leaf('u1', 0, { kind: 'user_text', role: 'user' });
  const plain = (id: string, index: number) => leaf(id, index, { kind: 'assistant_text' });
  const postsRun = run([tool('t1', 1), folded('f1', 2)]);
  const plainRun = run([leaf('t1', 1, { kind: 'tool_call', toolName: 'Bash' })]);
  const markedPost = leaf('p2', 4, { kind: 'assistant_text', posts: 2, discardedBy: 'record' });

  it.each<{ shape: string; nodes: TimelineNode[]; dividers: number[]; pills: number[]; discarded?: string }>([
    { shape: 'user, post', nodes: [user, posted('p1', 3)], dividers: [], pills: [] },
    { shape: 'run, post', nodes: [postsRun, posted('p1', 3)], dividers: [1], pills: [1] },
    { shape: 'run, post, post', nodes: [postsRun, posted('p1', 3), posted('p2', 4)], dividers: [1], pills: [] },
    { shape: 'user, post, post', nodes: [user, posted('p1', 3), posted('p2', 4)], dividers: [], pills: [] },
    { shape: 'run, post, post discarded in the window', nodes: [postsRun, posted('p1', 3), posted('p2', 4)], dividers: [1], pills: [1], discarded: 'p2' },
    { shape: 'run, post, post served discarded', nodes: [postsRun, posted('p1', 3), markedPost], dividers: [1], pills: [1] },
    { shape: 'user, prose', nodes: [user, plain('a1', 3)], dividers: [], pills: [] },
    { shape: 'run, prose', nodes: [plainRun, plain('a1', 3)], dividers: [1], pills: [1] },
    { shape: 'run, prose, prose', nodes: [plainRun, plain('a1', 3), plain('a2', 4)], dividers: [1], pills: [] },
  ])('changes only the pill, never the dividers: $shape', ({ nodes, dividers, pills, discarded }) => {
    const ids = new Set(discarded ? [discarded] : []);
    const open = timelineRowDecorations(nodes, 1, itemTurnIndexKey, nodes, ids);
    const settled = timelineRowDecorations(nodes, null, itemTurnIndexKey, nodes, ids);
    expect(settled.responseDividerIndexes).toEqual(open.responseDividerIndexes);
    expect(settled.responseDividerIndexes).toEqual(new Set(dividers));
    expect(open.responsePillIndexes).toEqual(new Set());
    expect(settled.responsePillIndexes).toEqual(new Set(pills));
  });
});

describe('the nav rail preview of a posts turn', () => {
  it('shows the last post, not the prose folded after it', () => {
    const items = [
      item('u0', 0, { kind: 'user_text', role: 'user', summary: 'draw it' }),
      item('p1', 1, { kind: 'assistant_text', posts: 2, summary: 'Here it is.' }),
      item('a1', 2, { kind: 'assistant_text', posts: 1, summary: 'Cleaning up.' }),
    ];
    expect(turnPreview(items, 'u0', () => undefined).assistantText).toBe('Here it is.');
  });

  it('shows the post Claude kept, not a later one it discarded', () => {
    const kept = [
      item('u0', 0, { kind: 'user_text', role: 'user', summary: 'draw it' }),
      item('p1', 1, { kind: 'assistant_text', posts: 2, summary: 'Here it is.' }),
    ];
    const record = item('n1', 3, { kind: 'notification', role: 'system', meta: JSON.stringify({ kind: 'abandoned_blocks', item_ids: ['p2'] }) });
    const later = item('p2', 2, { kind: 'assistant_text', posts: 2, summary: 'Half an ans' });
    for (const items of [[...kept, later, record], [...kept, { ...later, discardedBy: 'n1' }]]) {
      expect(turnPreview(items, 'u0', () => undefined).assistantText).toBe('Here it is.');
    }
  });
});
