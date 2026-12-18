import { describe, expect, it, beforeEach, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import SubagentGroup from './SubagentGroup.svelte';
import { getAllPanes } from '../../stores/panes.svelte';
import { getBindingMock, setBindingMock } from '../../../test/mocks/bindings-app';
import { buildPane, installTimelineScopeCapability, makeItem as mkItem } from '../../../test/helpers/chat';
import type { Item } from '../../types/models';
import type { SubagentGroupNode } from '../../utils/subagentGrouping';

beforeEach(() => {
  installTimelineScopeCapability();
  setBindingMock('GetSettings', async () => null);
});

function tool(id: string) {
  return mkItem({ id, kind: 'tool_call', toolName: 'Bash', summary: 'Bash: ' + id });
}

function answer(id: string) {
  return mkItem({ id, kind: 'assistant_text', summary: 'Response' });
}

async function renderCard(group: SubagentGroupNode, activity: Item[] = []) {
  const pane = await buildPane(undefined, [
    group.parent,
    ...activity.map((item, index) => ({ ...item, itemIndex: index + 1, parentId: group.parent.id })),
    ...(group.completion ? [group.completion] : []),
  ], `card-${getAllPanes().size}`);
  return render(SubagentGroup, { props: { group, pane } });
}

function digestRows(body: HTMLElement) {
  return Array.from(body.querySelectorAll('[data-item-id]'), row => row.getAttribute('data-item-id'));
}

interface AgentParentInput {
  description?: string;
  prompt?: string;
  subagent_type?: string;
  model?: string;
  reasoningEffort?: string;
  tool?: string;
  receiverThreadIds?: string[];
  newAgentNickname?: string;
  newAgentRole?: string;
  run_in_background?: boolean;
}

interface AgentParentOverrides {
  toolName?: string;
  status?: Item['status'];
  isBackground?: boolean;
  /** Becomes parent.meta JSON. */
  metaFields?: Record<string, unknown>;
  /** Becomes payloadMeta.input. */
  input?: AgentParentInput;
}

function mkAgentParent(id: string, overrides: AgentParentOverrides = {}): Item {
  const meta = overrides.metaFields ? JSON.stringify(overrides.metaFields) : '';
  const payloadMeta = overrides.input
    ? JSON.stringify({ toolName: overrides.toolName ?? 'Agent', input: overrides.input })
    : '';
  return mkItem({
    id,
    kind: 'tool_call',
    toolName: overrides.toolName ?? 'Agent',
    status: overrides.status ?? 'running',
    isBackground: overrides.isBackground,
    summary: 'Agent: launching',
    meta,
    payloadMeta,
  });
}

function mkGroup(
  overrides: Partial<SubagentGroupNode> & { parentId: string; parentItem?: Item },
): SubagentGroupNode {
  const { parentId, parentItem, ...rest } = overrides;
  const parent = parentItem ?? mkAgentParent(parentId);
  return {
    kind: 'group',
    parent,
    anchor: parent,
    groupKey: parentId,
    descendantCount: 0,
    latestChildSummary: '',
    ...rest,
  };
}

describe('<SubagentGroup>', () => {
  it('renders collapsed by default with the agent label and robot icon, and no row count', async () => {
    const group = mkGroup({
      parentId: 'p1',
      parentItem: mkAgentParent('p1', {
        input: { description: 'Find the bell icon', subagent_type: 'Explore' },
      }),
      descendantCount: 2,
    });
    const { getByRole, getByTestId, queryByTestId } = await renderCard(group);

    const toggle = getByRole('button', { name: /Find the bell icon/ });
    expect(toggle.getAttribute('aria-expanded')).toBe('false');

    expect(getByTestId('subagent-group').getAttribute('data-tool-kind')).toBe('robot');
    expect(getByTestId('subagent-group-label').textContent).toContain('Explore');
    // Tools and tokens only: the descendant count drives loading, never a label.
    expect(queryByTestId('subagent-group-count')).toBeNull();
    expect(getByTestId('subagent-group').textContent).not.toMatch(/\bentr(y|ies)\b/);
    expect(queryByTestId('subagent-group-body')).toBeNull();
  });

  it('renders the title as `<agent_type> (<Model>)`, description, and initializing latest-action row', async () => {
    // run_in_background:false is launch-time foreground proof — without
    // it a childless running card withholds the placeholder (see the
    // foreground-proof test below).
    const group = mkGroup({
      parentId: 'p1',
      parentItem: mkAgentParent('p1', {
        metaFields: { subagent_model: 'claude-opus-4-7' },
        input: { description: 'Find foo', subagent_type: 'Explore', run_in_background: false },
      }),
      descendantCount: 0,
    });
    const { getByTestId } = await renderCard(group);

    const label = getByTestId('subagent-group-label').textContent ?? '';
    expect(label).toContain('Explore');
    expect(label).toContain('Opus 4.7');

    expect(getByTestId('subagent-group-description').textContent).toContain('Find foo');
    expect(getByTestId('subagent-group-preview').textContent?.trim()).toBe('Initializing...');
  });

  it('renders a Codex review as an awaited Code review agent with its review model', async () => {
    const group = mkGroup({
      parentId: 'review-1',
      parentItem: mkAgentParent('review-1', {
        toolName: 'codex_review',
        input: {
          tool: 'review',
          prompt: 'Review uncommitted changes',
          model: 'gpt-5.6-codex',
          newAgentNickname: 'Code review',
          newAgentRole: 'review',
        },
      }),
    });
    const { getByTestId } = await renderCard(group);

    expect(getByTestId('subagent-group-label').textContent).toContain('Code review');
		expect(getByTestId('subagent-group-label').textContent).toContain('GPT 5.6 Codex');
    expect(getByTestId('subagent-group-description').textContent).toContain('Review uncommitted changes');
    expect(getByTestId('subagent-group').getAttribute('data-background')).toBeNull();
  });

  it('falls back to "Agent" when subagent_type is missing', async () => {
    const group = mkGroup({
      parentId: 'p1',
      parentItem: mkAgentParent('p1', {
        input: { description: 'Investigate something' },
      }),
    });
    const { getByTestId } = await renderCard(group);
    expect(getByTestId('subagent-group-label').textContent).toContain('Agent');
  });

  it('shows the running indicator while parent.status is streaming', async () => {
    const group = mkGroup({
      parentId: 'p-stream',
      parentItem: mkAgentParent('p-stream', {
        status: 'streaming',
        input: { description: 'Streaming subagent', subagent_type: 'Explore' },
      }),
    });
    const { getByTestId } = await renderCard(group);
    expect(getByTestId('subagent-group-status').querySelector('[data-testid="indicator"]')?.getAttribute('data-state')).toBe('running');
  });

  it('falls back to the launch input.model when no subagent_model is stamped yet', async () => {
    // Covers the brief window between launch and the subagent's
    // first assistant envelope: the parser hasn't stamped meta yet,
    // but the user-supplied `input.model` alias is already in the
    // payloadMeta and should drive the affix.
    const group = mkGroup({
      parentId: 'p-pre-stamp',
      parentItem: mkAgentParent('p-pre-stamp', {
        // No metaFields → no subagent_model on parent.meta.
        input: { description: 'Just launched', subagent_type: 'Explore', model: 'opus' },
      }),
    });
    const { getByTestId } = await renderCard(group);
    expect(getByTestId('subagent-group-label').textContent).toContain('Opus');
  });

  it('shows a running indicator while parent.status is running, and no success indicator once it flips', async () => {
    const running = mkGroup({
      parentId: 'p-run',
      parentItem: mkAgentParent('p-run', {
        status: 'running',
        input: { description: 'Long-running explore', subagent_type: 'Explore' },
      }),
    });
    const { getByTestId, unmount } = await renderCard(running);
    expect(getByTestId('subagent-group-status').querySelector('[data-testid="indicator"]')?.getAttribute('data-state')).toBe('running');
    unmount();

    const completed = mkGroup({
      parentId: 'p-done',
      parentItem: mkAgentParent('p-done', {
        status: 'completed',
        input: { description: 'Finished', subagent_type: 'Explore' },
      }),
    });
    const { container } = await renderCard(completed);
    expect(container.querySelector('[data-testid="subagent-group-status"]')).toBeNull();
  });

  it('shows RowError for terminal failed parent statuses', async () => {
    const cases = [
      { status: 'errored' as const, expected: 'Agent failed' },
      { status: 'killed' as const, expected: 'Agent stopped' },
      { status: 'declined' as const, expected: 'Tool call declined' },
    ];

    for (const testCase of cases) {
      const group = mkGroup({
        parentId: `p-${testCase.status}`,
        parentItem: mkAgentParent(`p-${testCase.status}`, {
          status: testCase.status,
          input: { description: 'Failed', subagent_type: 'Explore' },
        }),
      });
      const { getByTestId, unmount } = await renderCard(group);
      expect(getByTestId('subagent-group-status').querySelector('[data-testid="indicator"]')?.getAttribute('data-state')).toBe(
        testCase.status === 'declined' ? 'declined' : 'error',
      );
      expect(getByTestId('subagent-group-error').textContent).toContain(testCase.expected);
      unmount();
    }
  });

  // A killed completion written by session death says the session ended, not
  // "stopped"; an errored one whose wake Claude dropped says Claude could not
  // resume the parked agent, not "failed".
  it.each([
    {
      status: 'killed' as const,
      source: 'session_died',
      says: 'Session ended before the agent finished',
      otherSource: 'host_exit',
      otherSays: 'Agent stopped',
    },
    {
      status: 'errored' as const,
      source: 'wake_dropped',
      says: 'Claude could not resume the agent',
      otherSource: 'task_updated',
      otherSays: 'Agent failed',
    },
  ])('says why a $source completion ended, not "$otherSays"', async ({ status, source, says, otherSource, otherSays }) => {
    const launch = mkAgentParent('bg', {
      status: 'running',
      isBackground: true,
      input: { description: 'Bg subagent', subagent_type: 'Explore' },
    });
    const completionFor = (statusSource: string) => mkItem({
      id: 'complete:bg',
      kind: 'tool_completion',
      toolName: 'Agent',
      status,
      completionOf: 'bg',
      completionLaunch: launch,
      meta: JSON.stringify({ task_id: 'task-bg', status_source: statusSource }),
    });
    const named = await renderCard(mkGroup({ parentId: 'bg', parentItem: launch, completion: completionFor(source) }));
    expect(named.getByTestId('subagent-group-status').querySelector('[data-testid="indicator"]')?.getAttribute('data-state')).toBe('error');
    expect(named.getByTestId('subagent-group-error').textContent).toContain(says);
    named.unmount();

    const other = await renderCard(mkGroup({ parentId: 'bg', parentItem: launch, completion: completionFor(otherSource) }));
    expect(other.getByTestId('subagent-group-error').textContent).toContain(otherSays);
  });

  it('keeps the status slot wrapper present in both running and completed states', async () => {
    // Stability guard: running and terminal states share the same slot
    // wrapper so the transition does not shift adjacent chrome
    // (entry-count, elapsed). The wrapper carries
    // `subagent-group-status-slot` and a min-width class; the inner
    // content swaps under it.
    const running = mkGroup({
      parentId: 'p-run-slot',
      parentItem: mkAgentParent('p-run-slot', {
        status: 'running',
        input: { description: 'Stable slot', subagent_type: 'Explore' },
      }),
    });
    const { getByTestId: runningGet, unmount } = await renderCard(running);
    const runningSlot = runningGet('subagent-group-status-slot');
    expect(runningSlot).not.toBeNull();
    expect(runningSlot.className).toContain('min-w-');
    unmount();

    const completed = mkGroup({
      parentId: 'p-done-slot',
      parentItem: mkAgentParent('p-done-slot', {
        status: 'completed',
        input: { description: 'Stable slot done', subagent_type: 'Explore' },
      }),
    });
    const { getByTestId: doneGet } = await renderCard(completed);
    const doneSlot = doneGet('subagent-group-status-slot');
    expect(doneSlot).not.toBeNull();
    expect(doneSlot.className).toContain('min-w-');
  });

  it('always renders the elapsed slot so it never appears mid-run as a layout shift', async () => {
    // The elapsed-time chip is rendered with a reserved slot even
    // before the first second tick produces a non-empty label, so
    // its first-paint mount does not push adjacent chrome rightward.
    const fresh = mkGroup({
      parentId: 'p-fresh',
      parentItem: {
        ...mkAgentParent('p-fresh', {
          status: 'running',
          input: { description: 'Just started', subagent_type: 'Explore' },
        }),
        createdAt: 0,
        updatedAt: 0,
      },
    });
    const { getByTestId } = await renderCard(fresh);
    const slot = getByTestId('subagent-group-duration');
    expect(slot).not.toBeNull();
    expect(slot.className).toContain('min-w-');
  });

  it('shows final elapsed time for terminal subagents when timestamps are valid', async () => {
    const parent = {
      ...mkAgentParent('p-duration', {
        status: 'completed',
        input: { description: 'Timed run', subagent_type: 'Explore' },
      }),
      createdAt: 1_000,
      updatedAt: 91_000,
    };
    const group = mkGroup({
      parentId: 'p-duration',
      parentItem: parent,
    });
    const { getByTestId } = await renderCard(group);

    expect(getByTestId('subagent-group-duration').textContent?.trim()).toBe('1m 30s');
  });

  it('shows the backgrounded indicator when the parent is a backgrounded launch', async () => {
    const group = mkGroup({
      parentId: 'bg',
      parentItem: mkAgentParent('bg', {
        status: 'running',
        isBackground: true,
        input: { description: 'Bg subagent', subagent_type: 'Explore' },
      }),
    });
    const { getByTestId } = await renderCard(group);
    const status = getByTestId('subagent-group-status');
    const indicator = status.querySelector('[data-testid="indicator"]');
    expect(indicator?.getAttribute('data-state')).toBe('backgrounded');
    expect(indicator?.getAttribute('aria-label')).toBe('Backgrounded');
  });

  it('opens the scoped digest from its disclosure button and closes it again', async () => {
    const view = await renderCard(mkGroup({ parentId: 'p1' }), [tool('c1'), tool('c2')]);
    const toggle = view.getByRole('button', { name: /^Toggle / });
    expect(toggle.tagName).toBe('BUTTON');
    await fireEvent.click(toggle);
    expect(toggle).toHaveAttribute('aria-expanded', 'true');
    const body = view.getByTestId('subagent-group-body');
    expect(toggle).toHaveAttribute('aria-controls', body.id);
    await waitFor(() => expect(digestRows(body)).toEqual(['c1', 'c2']));
    const scroll = view.getByTestId('subagent-group-scroll');
    expect(scroll.style.maxHeight).toBe('min(50vh, 20rem)');
    expect(scroll.className).toContain('overflow-y-auto');
    await fireEvent.click(toggle);
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(view.queryByTestId('subagent-group-body')).toBeNull();
  });

  it('shows the prompt, tools, failures and final answer from a scoped page', async () => {
    const notification = (id: string, kind: string) => mkItem({
      id, kind: 'notification', role: 'system', summary: id, meta: JSON.stringify({ kind }),
    });
    const view = await renderCard(mkGroup({ parentId: 'p1' }), [
      mkItem({ id: 'prompt', kind: 'user_text', summary: 'Inspect the parser' }),
      mkItem({ id: 'thought', kind: 'thinking' }),
      tool('start'), answer('intermediate'),
      notification('denied', 'permission_denied'), notification('warning', 'transcript_mirror_degraded'),
      notification('bell', 'background_task'), mkItem({ id: 'retry', kind: 'api_retry' }),
      mkItem({ id: 'compaction', kind: 'compaction' }),
      mkItem({ id: 'again', kind: 'user_text', summary: 'Repeated prompt' }),
      tool('end'), answer('report'),
    ]);
    await fireEvent.click(view.getByRole('button', { name: /^Toggle / }));
    await waitFor(() => expect(digestRows(view.getByTestId('subagent-group-body'))).toEqual([
      'prompt', 'start', 'denied', 'warning', 'end', 'report',
    ]));
  });

  it.each([true, false])('shows a Skill answer once with directCommandResult=%s', async (directCommandResult) => {
    const parentItem = mkAgentParent('skill', {
      toolName: 'Skill', status: 'completed',
      metaFields: {
        toolName: 'Skill', input: { skill: 'code-review' }, directCommandFork: true, directCommandResult,
        skillFork: { agentId: 'agent-1', commandName: 'code-review' },
      },
    });
    const view = await renderCard(mkGroup({ parentId: 'skill', parentItem }), [tool('read'), answer('text')]);
    await fireEvent.click(view.getByRole('button', { name: /^Toggle / }));
    await waitFor(() => expect(digestRows(view.getByTestId('subagent-group-body'))).toEqual(
      directCommandResult ? ['read'] : ['read', 'text'],
    ));
  });

  it('omits unfinished prose after an agent was killed', async () => {
    const parentItem = mkAgentParent('p1', { status: 'killed' });
    const view = await renderCard(mkGroup({ parentId: parentItem.id, parentItem }), [tool('read'), answer('text')]);
    await fireEvent.click(view.getByRole('button', { name: /^Toggle / }));
    await waitFor(() => expect(digestRows(view.getByTestId('subagent-group-body'))).toEqual(['read']));
  });

  it('uses latestChildSummary for the stable latest-action row', async () => {
    const withLatest = mkGroup({
      parentId: 'p',
      parentItem: mkAgentParent('p', {
        input: { description: 'Original ask', subagent_type: 'Explore' },
      }),
      descendantCount: 1,
      latestChildSummary: 'Bash: pwd',
    });
    const { getByTestId } = await renderCard(withLatest);
    expect(getByTestId('subagent-group-preview').textContent?.trim()).toBe('Bash: pwd');
  });

  it('withholds the latest-action row until the launch is proven foreground', async () => {
    // A flag-less Agent launch can still be flipped to a backgrounded
    // leaf by the CLI's async ack (is_background arrives only on the
    // tool_result, claude-wire.md §E5), and that flip must stay
    // height-neutral — so the "Initializing..." placeholder renders
    // only once foreground is proven, never in the unclassified window.
    const unknown = mkGroup({
      parentId: 'p-unknown',
      parentItem: mkAgentParent('p-unknown', {
        input: { description: 'Just launched', subagent_type: 'Explore' },
      }),
      descendantCount: 0,
      latestChildSummary: '',
    });
    const first = await renderCard(unknown);
    expect(first.getByTestId('subagent-group-description').textContent?.trim()).toBe('Just launched');
    expect(first.queryByTestId('subagent-group-preview')).toBeNull();
    first.unmount();

    // Descendants prove foreground even before any child produces text
    // (e.g. a history anchor carrying only the decorated count).
    const withDescendants = mkGroup({
      parentId: 'p-desc',
      parentItem: mkAgentParent('p-desc', {
        input: { description: 'Working', subagent_type: 'Explore' },
      }),
      descendantCount: 2,
      latestChildSummary: '',
    });
    const second = await renderCard(withDescendants);
    expect(second.getByTestId('subagent-group-preview').textContent?.trim()).toBe('Initializing...');
    second.unmount();

    // An explicit run_in_background:false in the tool input is launch-time
    // proof; the title test above shows the placeholder for it.

    // A settled card with no child text has nothing to say — the
    // placeholder must not stick to finished agents forever.
    const settled = mkGroup({
      parentId: 'p-settled',
      parentItem: mkAgentParent('p-settled', {
        status: 'completed',
        input: { description: 'Done quietly', subagent_type: 'Explore' },
      }),
      descendantCount: 2,
      latestChildSummary: '',
    });
    const fourth = await renderCard(settled);
    expect(fourth.queryByTestId('subagent-group-preview')).toBeNull();
  });

  it('leaves nested agent cards in the agent pane', async () => {
    const view = await renderCard(mkGroup({ parentId: 'outer' }), [mkAgentParent('inner'), tool('command')]);
    await fireEvent.click(view.getByRole('button', { name: /^Toggle / }));
    const body = view.getByTestId('subagent-group-body');
    await waitFor(() => expect(digestRows(body)).toEqual(['command']));
    expect(view.getAllByTestId('subagent-group')).toHaveLength(1);
  });

  it('keeps a wait and its ordinary results without embedding a second agent card', async () => {
    const parent = mkAgentParent('spawn', {
      toolName: 'collab_agent', metaFields: { input: { tool: 'spawn_agent' } },
    });
    const wait = mkItem({
      id: 'wait', kind: 'tool_call', toolName: 'wait_agent', meta: JSON.stringify({ input: { tool: 'wait_agent' } }),
    });
    const meta = JSON.stringify({ wait_carrier_id: wait.id });
    const view = await renderCard(mkGroup({ parentId: 'outer' }), [
      parent, wait,
      mkItem({ id: 'nested', kind: 'tool_completion', toolName: 'collab_agent', completionOf: parent.id, meta }),
      mkItem({ id: 'result', kind: 'tool_completion', toolName: 'collab_agent', completionOf: 'other', meta }),
    ]);
    await fireEvent.click(view.getByRole('button', { name: /^Toggle / }));
    const group = await view.findByTestId('wait-group');
    expect(digestRows(group)).toEqual(['wait', 'result']);
    expect(view.getAllByTestId('subagent-group')).toHaveLength(1);
  });

  it('shows loading until the scoped read returns an empty page', async () => {
    const view = await renderCard(mkGroup({ parentId: 'p1' }));
    const read = getBindingMock('ListThreadSliceAround')!;
    let release!: () => void;
    const ready = new Promise<void>(resolve => { release = resolve; });
    setBindingMock('ListThreadSliceAround', async (...args: unknown[]) => {
      await ready;
      return read(...args);
    });
    try {
      await fireEvent.click(view.getByRole('button', { name: /^Toggle / }));
      expect(view.getByText('Loading activity…')).toBeInTheDocument();
    } finally {
      release();
    }
    expect(await view.findByText('No activity yet.')).toBeInTheDocument();
  });
});

describe('<SubagentGroup> at a parked stop', () => {
  const report = mkItem({
    id: 'text:agent:report-1',
    kind: 'assistant_text',
    parentId: 'bg',
    summary: 'Found the race in **fork_moves.go**.\n\nThe log is keyed by transaction.',
  });

  function parkedCard(meta: Record<string, unknown> = {}): SubagentGroupNode {
    const launch = {
      ...mkAgentParent('bg', { status: 'running', isBackground: true, input: { description: 'gate watcher', subagent_type: 'Explore' } }),
      createdAt: 1_000,
      updatedAt: 1_000,
    };
    const stop = mkItem({
      id: 'complete:bg:parked:u1',
      kind: 'tool_completion',
      toolName: 'Agent',
      status: 'parked',
      isBackground: true,
      completionOf: 'bg',
      completionLaunch: launch,
      createdAt: 61_000,
      updatedAt: 99_000,
      payloadMeta: JSON.stringify({ preview: 'Found the race in **fork_moves.go**.' }),
      meta: JSON.stringify({
        task_id: 'task-bg',
        notification_output_loaded: true,
        parked_commands: 1,
        parked_report_item_id: report.id,
        run_started_at: 31_000,
        ...meta,
      }),
    });
    return mkGroup({ parentId: 'bg', parentItem: launch, anchor: stop, groupKey: stop.id, completion: stop });
  }

  it('says the agent reported, what it waits on, the report head and the time since launch', async () => {
    const { getByTestId, queryByTestId } = await renderCard(parkedCard());
    const card = getByTestId('subagent-group');
    expect(card).toHaveAttribute('data-anchor-id', 'complete:bg:parked:u1');
    expect(card).toHaveAttribute('data-status', 'parked');
    const status = getByTestId('subagent-group-status');
    expect(status).toHaveAttribute('data-state', 'parked');
    expect(status.querySelector('[data-testid="indicator"]')?.getAttribute('aria-label')).toBe('Parked');
    expect(getByTestId('subagent-group-parked-status').textContent?.trim()).toBe('Reported, waiting on 1 background command');
    expect(getByTestId('subagent-group-preview').textContent?.trim()).toBe('Found the race in **fork_moves.go**.');
    // From the launch to the stop's own row: not from the run's start
    // (run_started_at) and not to a later update of the stop.
    expect(getByTestId('subagent-group-duration').textContent?.trim()).toBe('1m 0s');
    expect(queryByTestId('subagent-group-error')).toBeNull();
  });

  it('says "Reported again" for a woken run and pluralizes the commands', async () => {
    const { getByTestId } = await renderCard(parkedCard({ run_woke: true, parked_commands: 2 }));
    expect(getByTestId('subagent-group-parked-status').textContent?.trim()).toBe('Reported again, waiting on 2 background commands');
  });

  it('expands to the full report above the run’s digest, which drops the report text', async () => {
    const { getByRole, getByTestId, queryByTestId } = await renderCard(parkedCard(), [tool('tool-1'), answer('text-1')]);
    const read = setBindingMock('GetThreadItem', vi.fn(async () => report));
    expect(read).not.toHaveBeenCalled();

    await fireEvent.click(getByRole('button', { name: /^Toggle / }));
    await waitFor(() => expect(getByTestId('subagent-group-parked-report').textContent).toContain('The log is keyed by transaction.'));
    expect(read).toHaveBeenCalledWith('thread-1', report.id);
    const region = getByTestId('subagent-group-parked-report-region');
    expect(region.compareDocumentPosition(getByTestId('subagent-group-body')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    await waitFor(() => expect(digestRows(getByTestId('subagent-group-body'))).toEqual(['tool-1']));

    await fireEvent.click(getByRole('button', { name: /^Toggle / }));
    expect(queryByTestId('subagent-group-parked-report')).toBeNull();
  });

  it('shows a failed report load with a retry, and a report row that no longer exists', async () => {
    const { getByRole, getByTestId, queryByTestId } = await renderCard(parkedCard());
    const read = setBindingMock('GetThreadItem', vi.fn()
      .mockRejectedValueOnce(new Error('backend unreachable'))
      .mockResolvedValueOnce(null)
      .mockResolvedValueOnce(report));

    await fireEvent.click(getByRole('button', { name: /^Toggle / }));
    await waitFor(() => expect(getByTestId('subagent-group-parked-report-error').textContent).toContain('backend unreachable'));
    expect(queryByTestId('subagent-group-parked-report')).toBeNull();

    await fireEvent.click(getByTestId('subagent-group-parked-report-retry'));
    await waitFor(() => expect(getByTestId('subagent-group-parked-report-error').textContent).toContain('no longer in this thread'));

    await fireEvent.click(getByTestId('subagent-group-parked-report-retry'));
    await waitFor(() => expect(getByTestId('subagent-group-parked-report')).toBeInTheDocument());
    expect(queryByTestId('subagent-group-parked-report-error')).toBeNull();
    expect(read).toHaveBeenCalledTimes(3);
  });

  it('shows no report region for a run that wrote no report, and keeps the digest’s text', async () => {
    const { getByRole, getByTestId, queryByTestId } = await renderCard(parkedCard({ parked_report_item_id: undefined }), [tool('tool-1'), answer('text-1')]);
    const read = setBindingMock('GetThreadItem', vi.fn(async () => report));
    await fireEvent.click(getByRole('button', { name: /^Toggle / }));
    expect(queryByTestId('subagent-group-parked-report-region')).toBeNull();
    await waitFor(() => expect(digestRows(getByTestId('subagent-group-body'))).toEqual(['tool-1', 'text-1']));
    expect(read).not.toHaveBeenCalled();
  });

  it('leaves an ending card as it was: no parked sentence, no indicator', async () => {
    const group = parkedCard();
    const ended = { ...group.completion!, id: 'complete:bg', status: 'completed' as const, meta: JSON.stringify({ task_id: 'task-bg', notification_output_loaded: true }) };
    const { getByTestId, queryByTestId } = await renderCard({ ...group, anchor: ended, completion: ended, groupKey: ended.id });
    expect(queryByTestId('subagent-group-parked-status')).toBeNull();
    expect(queryByTestId('subagent-group-status')).toBeNull();
    expect(getByTestId('subagent-group')).toHaveAttribute('data-status', 'completed');
    expect(getByTestId('subagent-group-duration').textContent?.trim()).toBe('1m 38s');
  });
});
