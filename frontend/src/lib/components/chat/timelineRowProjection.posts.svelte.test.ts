// A posts turn through a real pane and the timeline projection: the turn's
// prose folds into its run, the run starts collapsed, and a pending prompt
// (an approval or a question, by its tool use or the asking agent's
// launch) opens it until it is answered. The prompt set is a tracked
// input of the projection, so no structural change is needed to apply it.

import { beforeEach, describe, expect, it } from 'vitest';
import { flushSync } from 'svelte';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { buildPane, makeItem, makeThread } from '../../../test/helpers/chat';
import { makeSettings } from '../../../test/helpers/settings';
import type { ThreadPane } from '../../stores/thread.svelte';
import type { Item } from '../../types/models';
import type { ApprovalRequest, UserInputRequest } from '../../types/events';
import type { ActivityRunNode, TimelineNode } from '../../utils/subagentGrouping';
import { timelineNodeItemId } from '../../utils/subagentGrouping';
import { createTimelineRowProjection } from './timelineRowProjection.svelte';

const THREAD = 't-posts';

function row(id: string, itemIndex: number, fields: Partial<Item> = {}): Item {
  return makeItem({ id, threadId: THREAD, turnIndex: 1, itemIndex, summary: id, posts: 1, ...fields });
}

/** A posts turn: a tool call, prose, an agent card's launch, then a post. */
function postsTurn(): Item[] {
  return [
    row('u0', 0, { kind: 'user_text', role: 'user', posts: 0 }),
    row('t1', 1, { kind: 'tool_call', toolName: 'Bash' }),
    row('a1', 2, { kind: 'assistant_text' }),
    row('t2', 3, { kind: 'tool_call', toolName: 'Read' }),
    row('p1', 4, { kind: 'assistant_text', posts: 2 }),
  ];
}

interface Mounted {
  readonly nodes: TimelineNode[];
  dispose(): void;
}

function mount(pane: ThreadPane): Mounted {
  let nodes: TimelineNode[] = [];
  const dispose = $effect.root(() => {
    const projection = createTimelineRowProjection({ getPane: () => pane });
    $effect(() => {
      nodes = projection.revealedNodes;
    });
  });
  flushSync();
  return {
    get nodes() {
      return nodes;
    },
    dispose,
  };
}

function onlyRun(nodes: readonly TimelineNode[]): ActivityRunNode {
  const runs = nodes.filter((node): node is ActivityRunNode => node.kind === 'activity_run');
  expect(runs).toHaveLength(1);
  return runs[0];
}

function approval(fields: Partial<ApprovalRequest>): ApprovalRequest {
  return { requestId: 'r1', threadId: THREAD, toolName: 'Bash', description: '', input: {}, title: 'Run?', ...fields };
}

function question(fields: Partial<UserInputRequest>): UserInputRequest {
  return { requestId: 'q1', threadId: THREAD, toolName: 'AskUserQuestion', title: 'Which?', questions: [], ...fields };
}

describe('a posts turn in the timeline', () => {
  beforeEach(async () => {
    setBindingMock('GetSettings', async () => makeSettings());
    await loadSettings();
  });

  it('folds the prose into a run that starts collapsed at the tail, with the post outside it', async () => {
    const pane = await buildPane(makeThread({ id: THREAD }), postsTurn());
    const view = mount(pane);
    try {
      const run = onlyRun(view.nodes);
      expect(run.children.map(timelineNodeItemId)).toEqual(['t1', 'a1', 't2']);
      expect(run.collapsed).toBe(true);
      expect(view.nodes.map(timelineNodeItemId).at(-1)).toBe('p1');
    } finally {
      view.dispose();
    }
  });

  it('opens while an approval names a member, and collapses when it is answered', async () => {
    const pane = await buildPane(makeThread({ id: THREAD }), postsTurn());
    const view = mount(pane);
    try {
      pane.addApproval(approval({ toolUseId: 't2' }));
      flushSync();
      expect(onlyRun(view.nodes).collapsed).toBe(false);
      pane.removeApproval('r1');
      flushSync();
      expect(onlyRun(view.nodes).collapsed).toBe(true);
    } finally {
      view.dispose();
    }
  });

  it('opens for a question, and for a prompt whose asking agent’s launch is a member', async () => {
    const pane = await buildPane(makeThread({ id: THREAD }), postsTurn());
    const view = mount(pane);
    try {
      pane.addUserInput(question({ toolUseId: 't1' }));
      flushSync();
      expect(onlyRun(view.nodes).collapsed).toBe(false);
      pane.removeUserInput('q1');
      flushSync();
      expect(onlyRun(view.nodes).collapsed).toBe(true);

      pane.addApproval(approval({ toolUseId: 'child-tool', parentToolUseId: 't1' }));
      flushSync();
      expect(onlyRun(view.nodes).collapsed).toBe(false);
    } finally {
      view.dispose();
    }
  });

  // The shapes both importers write (internal/triage/codex_generated_image.go):
  // a failure carries the reason and no attachments; a successful import of
  // the same row carries the attachment and no error.
  it('keeps a failed image import in view between its runs, and folds its successful retry', async () => {
    const image = (generatedImage: Record<string, unknown>, extra: Record<string, unknown> = {}) =>
      row('g1', 2, {
        kind: 'assistant_text',
        meta: JSON.stringify({ generatedImage: { sourceItemId: 't1', provider: 'codex', ...generatedImage }, ...extra }),
      });
    const turn = postsTurn();
    turn[2] = image({ error: 'the image file is missing' });
    const pane = await buildPane(makeThread({ id: THREAD }), turn);
    const view = mount(pane);
    try {
      const shape = () => view.nodes.map((node) => (node.kind === 'activity_run'
        ? { run: node.children.map(timelineNodeItemId), collapsed: node.collapsed }
        : timelineNodeItemId(node)));
      expect(shape()).toEqual([
        'u0',
        { run: ['t1'], collapsed: true },
        'g1',
        { run: ['t2'], collapsed: true },
        'p1',
      ]);

      pane.upsertItem(image({}, {
        attachments: [{ id: 'img-1', threadId: THREAD, filename: 'image.png', mimeType: 'image/png', size: 4, kind: 'image' }],
      }));
      flushSync();
      expect(shape()).toEqual(['u0', { run: ['t1', 'g1', 't2'], collapsed: true }, 'p1']);
    } finally {
      view.dispose();
    }
  });

  it('stays collapsed for a prompt that names no member', async () => {
    const pane = await buildPane(makeThread({ id: THREAD }), postsTurn());
    const view = mount(pane);
    try {
      pane.addApproval(approval({ toolUseId: 'elsewhere' }));
      flushSync();
      expect(onlyRun(view.nodes).collapsed).toBe(true);
    } finally {
      view.dispose();
    }
  });
});
