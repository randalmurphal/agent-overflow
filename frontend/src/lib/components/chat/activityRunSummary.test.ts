import { describe, expect, it } from 'vitest';
import { NOTIFICATION_COUNT_KEY, activityRunSummary } from './activityRunSummary';
import type { Item } from '../../types/models';
import type { ActivityRunStubFacts, ShedRow } from '../../stores/activityRunStubs';
import { makeItem } from '../../../test/helpers/chat';

let seq = 0;
function tool(id: string, toolName: string, overrides: Partial<Item> = {}): Item {
  seq += 1;
  return makeItem({ id, itemIndex: seq, kind: 'tool_call', toolName, ...overrides });
}

function thinking(id: string): Item {
  seq += 1;
  return makeItem({ id, itemIndex: seq, kind: 'thinking' });
}

describe('counts', () => {
  it('aggregates by tool display name, count-descending', () => {
    const { counts } = activityRunSummary([
      tool('a', 'Bash'),
      tool('b', 'Read'),
      tool('c', 'Bash'),
      tool('d', 'Bash'),
      tool('e', 'Read'),
    ], 'claude');

    expect(counts.entries.map(({ label, count, icon }) => ({ label, count, icon }))).toEqual([
      { label: 'Bash', count: 3, icon: 'terminal' },
      { label: 'Read', count: 2, icon: 'eye' },
    ]);
    expect(counts.total).toBe(5);
  });

  it('breaks a count tie alphabetically so the line is stable', () => {
    const { counts } = activityRunSummary(
      [tool('a', 'Write'), tool('b', 'Edit')],
      'claude',
    );

    expect(counts.entries.map((e) => e.label)).toEqual(['Edit', 'Write']);
  });

  it('counts absorbed notification bells, ambient-ranked between tools and thinking', () => {
    seq += 1;
    const bell = makeItem({ id: 'bell', itemIndex: seq, kind: 'notification' });
    seq += 1;
    const bell2 = makeItem({ id: 'bell2', itemIndex: seq, kind: 'notification' });
    const { counts } = activityRunSummary([
      bell,
      tool('a', 'Bash'),
      thinking('th'),
      bell2,
    ], 'claude');

    expect(counts.entries.map(({ label, count }) => ({ label, count }))).toEqual([
      { label: 'Bash', count: 1 },
      // Pluralized: "2 notification" reads as a typo where "2 thinking" does not.
      { label: 'notifications', count: 2 },
      { label: 'thinking', count: 1 },
    ]);
  });

  it('counts agent messages after tools and before notifications and thinking', () => {
    const agent = (id: string) => {
      seq += 1;
      return makeItem({
        id,
        itemIndex: seq,
        kind: 'user_text',
        role: 'user',
        meta: JSON.stringify({ origin: 'agent-thread', originThread: { threadId: 't-x', title: 'Review', kind: 'wake' } }),
      });
    };
    seq += 1;
    const bell = makeItem({ id: 'bell', itemIndex: seq, kind: 'notification' });
    const one = activityRunSummary([tool('a', 'Bash'), agent('r1'), thinking('th')], 'claude');
    expect(one.counts.entries.map(({ label, count }) => ({ label, count }))).toEqual([
      { label: 'Bash', count: 1 },
      { label: 'agent message', count: 1 },
      { label: 'thinking', count: 1 },
    ]);
    expect(one.counts.total).toBe(3);

    const many = activityRunSummary([
      thinking('th2'), bell, tool('b', 'Bash'), tool('c', 'Bash'), agent('r2'), agent('r3'), agent('r4'),
    ], 'claude');
    expect(many.counts.entries.map(({ label, count }) => ({ label, count }))).toEqual([
      { label: 'Bash', count: 2 },
      { label: 'agent messages', count: 3 },
      { label: 'notification', count: 1 },
      { label: 'thinking', count: 1 },
    ]);
    expect(many.hasFailure).toBe(false);
    expect(many.runningLabel).toBeNull();
  });

  it('counts agent messages a history page did not ship under the same term', () => {
    seq += 1;
    const loaded = makeItem({
      id: 'r1', itemIndex: seq, kind: 'user_text', role: 'user',
      meta: JSON.stringify({ origin: 'agent-wake', originWake: { kind: 'loop', label: 'nightly' } }),
    });
    const { counts } = activityRunSummary([tool('a', 'Bash'), loaded], 'claude', {
      memberCount: 4,
      unshippedBefore: 2,
      unshippedAfter: 0,
      unshippedGroups: [
        { kind: 'tool_call', toolName: 'Bash', mcp: '', rows: 1 },
        { kind: 'user_text', toolName: '', mcp: '', rows: 1 },
      ],
      unshippedPairedLaunchIds: [],
      shippedSupersededLaunchIds: [],
      unshippedFailed: false,
      runningBefore: null,
      runningAfter: null,
      shed: [],
      loadedFirstItemId: 'a',
      loadedLastItemId: 'r1',
    });

    expect(counts.entries.map(({ label, count }) => ({ label, count }))).toEqual([
      { label: 'Bash', count: 2 },
      { label: 'agent messages', count: 2 },
    ]);
  });

  it('keeps the singular label for one bell', () => {
    seq += 1;
    const bell = makeItem({ id: 'bell', itemIndex: seq, kind: 'notification' });
    const { counts } = activityRunSummary([tool('a', 'Bash'), bell], 'claude');

    expect(counts.entries.map(({ label }) => label)).toEqual(['Bash', 'notification']);
  });

  it('sorts thinking last regardless of count', () => {
    const { counts } = activityRunSummary([
      thinking('th1'),
      thinking('th2'),
      thinking('th3'),
      tool('a', 'Bash'),
    ], 'claude');

    expect(counts.entries.map((e) => e.label)).toEqual(['Bash', 'thinking']);
  });

  it('pairs a completion with its call instead of double-counting', () => {
    const { counts } = activityRunSummary([
      tool('t1', 'Bash'),
      makeItem({ id: 'c1', kind: 'tool_completion', toolName: 'Bash', completionOf: 't1' }),
    ], 'claude');

    expect(counts.entries.map(({ label, count }) => ({ label, count }))).toEqual([
      { label: 'Bash', count: 1 },
    ]);
    expect(counts.total).toBe(1);
  });

  it('counts an orphan completion, so a head-trimmed run still reports honestly', () => {
    // The call was trimmed out of the window; the completion is all that is
    // left of that tool, and dropping it would under-report the run.
    const { counts } = activityRunSummary([
      makeItem({ id: 'c1', kind: 'tool_completion', toolName: 'Bash', completionOf: 'gone' }),
    ], 'claude');

    expect(counts.entries.map(({ label, count }) => ({ label, count }))).toEqual([
      { label: 'Bash', count: 1 },
    ]);
  });

  it('capitalizes the generic label for an unnamed tool', () => {
    const { counts } = activityRunSummary([tool('t1', '   ')], 'claude');

    expect(counts.entries.map(({ label, count }) => ({ label, count }))).toEqual([
      { label: 'Tool', count: 1 },
    ]);
  });

  it('preserves and capitalizes Claude native tool names', () => {
    const { counts } = activityRunSummary([
      tool('a', 'ScheduleWakeup'),
      tool('b', 'advisor'),
    ], 'claude');

    expect(counts.entries.map((entry) => entry.label)).toEqual(['Advisor', 'ScheduleWakeup']);
  });

  it('aliases and capitalizes the Codex run from the regression report', () => {
    const items: Item[] = [
      makeItem({
        id: 'agent-result',
        itemIndex: 0,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        completionOf: 'launch-outside-run',
      }),
      tool('edit-1', 'file_change'),
      tool('command-1', 'command_execution'),
      tool('command-2', 'command_execution'),
      tool('edit-2', 'file_change'),
      tool('command-3', 'command_execution'),
      tool('command-4', 'command_execution'),
      tool('command-5', 'command_execution'),
      makeItem({
        id: 'terminal-wait',
        itemIndex: 8,
        kind: 'terminal_interaction',
        toolName: '',
      }),
    ];

    const { counts } = activityRunSummary(items, 'codex');

    expect(counts.entries.map(({ label, count, icon }) => ({ label, count, icon }))).toEqual([
      { label: 'Bash', count: 5, icon: 'terminal' },
      { label: 'Edit', count: 2, icon: 'file' },
      { label: 'Agent', count: 1, icon: 'robot' },
      { label: 'Wait', count: 1, icon: 'clock' },
    ]);
  });

  it('merges Codex wire aliases by their presented identity', () => {
    const { counts } = activityRunSummary([
      tool('command-camel', 'commandExecution'),
      tool('command-snake', 'command_execution'),
      tool('file-camel', 'fileChange'),
      tool('file-snake', 'file_change'),
    ], 'codex');

    expect(counts.entries.map(({ label, count }) => ({ label, count }))).toEqual([
      { label: 'Bash', count: 2 },
      { label: 'Edit', count: 2 },
    ]);
  });

  it('counts projected file rows rather than Codex fileChange envelopes', () => {
    const { counts } = activityRunSummary([
      tool('multi-rich', 'file_change', {
        payloadKind: 'tool_result',
        payloadMeta: JSON.stringify({
          inlineDiff: {
            totalFiles: 4,
            files: [
              { path: '/repo/a' },
              { path: '/repo/b' },
              { path: '/repo/c' },
              { path: '/repo/d' },
            ],
          },
        }),
      }),
      tool('single', 'file_change'),
      tool('multi-fallback', 'file_change', {
        meta: JSON.stringify({ input: { files: ['/repo/e', '/repo/f'] } }),
      }),
      tool('command', 'command_execution'),
    ], 'codex');

    expect(counts.entries.map(({ label, count }) => ({ label, count }))).toEqual([
      { label: 'Edit', count: 7 },
      { label: 'Bash', count: 1 },
    ]);
    expect(counts.total).toBe(8);
  });

  it.each(['claude', 'codex', 'agy'] as const)('names an AO tool by family and verb in a %s header', (provider) => {
    const remote = JSON.stringify({ mcp: { server: 'ao-remote-tools', tool: 'remote_run' }, input: { argv: ['make'] } });
    const browser = JSON.stringify({ mcp: { server: 'ao-browser-tools', tool: 'browser_click' }, input: { selector: '#go' } });
    const { counts, runningLabel } = activityRunSummary([
      tool('run-1', 'MCP/remote_run', { meta: remote }),
      tool('run-2', 'MCP/remote_run', { meta: remote, status: 'running' }),
      tool('click', 'MCP/browser_click', { meta: browser }),
      // The same tool name from a user-configured server is not an AO tool.
      tool('other', 'MCP/browser_click', { meta: JSON.stringify({ mcp: { server: 'playwright', tool: 'browser_click' } }) }),
    ], provider);

    expect(counts.entries.map((e) => ({ label: e.label, icon: e.icon, count: e.count }))).toEqual([
      { label: 'Remote run', icon: 'monitor', count: 2 },
      { label: 'Browser click', icon: 'globe', count: 1 },
      { label: provider === 'codex' ? 'MCP' : 'MCP/browser_click', icon: 'puzzle', count: 1 },
    ]);
    expect(runningLabel).toBe('Remote run');
  });

  it('preserves normalized tool labels for Antigravity runs', () => {
    const { counts } = activityRunSummary([
      tool('r1', 'Read'),
      tool('e1', 'Edit'),
      tool('b1', 'Bash'),
      tool('m1', 'MCP/search'),
    ], 'agy');

    expect(counts.entries.map(({ label, count }) => ({ label, count }))).toEqual([
      { label: 'Bash', count: 1 },
      { label: 'Edit', count: 1 },
      { label: 'MCP/search', count: 1 },
      { label: 'Read', count: 1 },
    ]);
  });

  it('keeps agent waiting distinct from a terminal wait', () => {
    const summary = activityRunSummary([
      makeItem({
        id: 'terminal-wait',
        itemIndex: 0,
        kind: 'terminal_interaction',
      }),
      tool('agent-wait', 'wait_agent', { status: 'running' }),
    ], 'codex');

    expect(summary.counts.entries.map(({ label, icon }) => ({ label, icon }))).toEqual([
      { label: 'Wait', icon: 'clock' },
      { label: 'Waiting', icon: 'robot' },
    ]);
    expect(summary.runningLabel).toBe('Waiting');
  });
});

describe('attention state', () => {
  it.each([
    ['flags a failed member so a chip cannot hide it', { status: 'errored', others: ['Read'], hasFailure: true }],
    ['treats a killed member as a failure', { status: 'killed', others: [], hasFailure: true }],
    ['does not treat a declined member as a failure — that was a user decision', { status: 'declined', others: [], hasFailure: false }],
  ] as const)('%s', (_, { status, others, hasFailure }) => {
    const summary = activityRunSummary([
      tool('t1', 'Bash', { status }),
      ...others.map((toolName, i) => tool(`t${i + 2}`, toolName)),
    ], 'claude');

    expect(summary.hasFailure).toBe(hasFailure);
  });

  it('names the newest running member', () => {
    const summary = activityRunSummary([
      tool('t1', 'Read', { status: 'running' }),
      tool('t2', 'Bash', { status: 'running' }),
    ], 'claude');

    expect(summary.runningLabel).toBe('Bash');
  });

  it.each([
    ['lets a completion settle an immutable detached-agent launch', { status: 'completed', hasFailure: false }],
    ['takes failure state from the completion instead of its immutable launch', { status: 'errored', hasFailure: true }],
  ] as const)('%s', (_, { status, hasFailure }) => {
    const summary = activityRunSummary([
      tool('agent-launch', 'Agent', { status: 'running' }),
      makeItem({
        id: 'complete:agent-launch',
        kind: 'tool_completion',
        toolName: 'Agent',
        completionOf: 'agent-launch',
        status,
      }),
    ], 'claude');

    expect(summary.runningLabel).toBeNull();
    expect(summary.counts.total).toBe(1);
    expect(summary.hasFailure).toBe(hasFailure);
  });

  it('keeps a parked agent’s launch running: its parked stops pair with it but only the ending stop settles it', () => {
    const launch = tool('agent-launch', 'Agent', { status: 'running', isBackground: true });
    const stop = (id: string, status: Item['status']): Item => makeItem({
      id,
      kind: 'tool_completion',
      toolName: 'Agent',
      completionOf: 'agent-launch',
      status,
    });
    const parked = [launch, stop('complete:agent-launch:parked:u1', 'parked')];
    expect(activityRunSummary(parked, 'claude').runningLabel).toBe('Agent');
    expect(activityRunSummary(parked, 'claude').counts.total).toBe(1);

    // Woken and parked again: still the agent's run.
    const again = [...parked, stop('complete:agent-launch:parked:u2', 'parked')];
    expect(activityRunSummary(again, 'claude').runningLabel).toBe('Agent');
    expect(activityRunSummary(again, 'claude').counts.total).toBe(1);

    const ended = activityRunSummary([...again, stop('complete:agent-launch', 'completed')], 'claude');
    expect(ended.runningLabel).toBeNull();
    expect(ended.counts.total).toBe(1);
  });

  it('keeps a shed parked agent’s launch running', () => {
    const shedRow = (id: string, over: Partial<ShedRow>): ShedRow => ({
      id, rev: 0, kind: 'tool_call', toolName: 'Agent', status: 'completed', completionOf: '', mcp: '', fileRows: 1, ...over,
    });
    const summary = activityRunSummary([tool('t1', 'Bash')], 'claude', {
      memberCount: 3,
      unshippedBefore: 2,
      unshippedAfter: 0,
      unshippedGroups: [],
      unshippedPairedLaunchIds: [],
      shippedSupersededLaunchIds: [],
      unshippedFailed: false,
      runningBefore: null,
      runningAfter: null,
      shed: [
        shedRow('agent-launch', { status: 'running' }),
        shedRow('complete:agent-launch:parked:u1', { kind: 'tool_completion', status: 'parked', completionOf: 'agent-launch' }),
      ],
      loadedFirstItemId: 't1',
      loadedLastItemId: 't1',
    });
    expect(summary.runningLabel).toBe('Agent');
    expect(summary.counts.total).toBe(2);
  });

  it('counts a running member that is also a paired completion target', () => {
    // The pairing skip must not skip the status scan too: a completion
    // arriving for a still-streaming call is exactly when the chip most
    // needs to say something is going on.
    const summary = activityRunSummary([
      tool('t1', 'Bash'),
      makeItem({
        id: 'c1',
        kind: 'tool_completion',
        toolName: 'Bash',
        completionOf: 't1',
        status: 'running',
      }),
    ], 'claude');

    expect(summary.runningLabel).toBe('Bash');
    expect(summary.counts.total).toBe(1);
  });

  it('reports no running label once everything settles', () => {
    expect(activityRunSummary([tool('t1', 'Bash')], 'claude').runningLabel).toBeNull();
  });

  it('ignores a settled background launch whose completion landed in a later activity run', () => {
    const settledLaunch = tool('bg-1', 'Bash', {
      status: 'running',
      isBackground: true,
      meta: JSON.stringify({ live_background_active: false }),
    });
    expect(activityRunSummary([settledLaunch], 'agy').runningLabel).toBeNull();

    const activeLaunch = tool('bg-2', 'Bash', {
      status: 'running',
      isBackground: true,
      meta: JSON.stringify({ live_background_active: true }),
    });
    expect(activityRunSummary([activeLaunch], 'agy').runningLabel).toBe('Bash');
  });

  it('aliases a running Codex tool name', () => {
    const summary = activityRunSummary([
      tool('t1', 'command_execution', { status: 'running' }),
    ], 'codex');

    expect(summary.runningLabel).toBe('Bash');
  });

  it('says nothing about an empty run', () => {
    expect(activityRunSummary([], 'claude')).toEqual({
      counts: { entries: [], total: 0 },
      hasFailure: false,
      hasWarning: false,
      runningLabel: null,
      loneMemberId: null,
    });
  });
});

describe('a run of one notification', () => {
  const bell = (id: string, itemIndex: number) => makeItem({
    id,
    itemIndex,
    kind: 'notification',
    role: 'system',
    toolName: 'background_wake',
    summary: 'Monitor event: "shards"',
  });

  it('names the notification when it is the only member and loaded', () => {
    expect(activityRunSummary([bell('n1', 1)], 'claude').loneMemberId).toBe('n1');
  });

  it('names none beside another member, for two notifications, or when the page did not ship it', () => {
    const bash = makeItem({ id: 'b', itemIndex: 2, kind: 'tool_call', toolName: 'Bash' });
    expect(activityRunSummary([bell('n1', 1), bash], 'claude').loneMemberId).toBeNull();
    expect(activityRunSummary([bell('n1', 1), bell('n2', 2)], 'claude').loneMemberId).toBeNull();
    expect(activityRunSummary([], 'claude', {
      memberCount: 1,
      unshippedBefore: 1,
      unshippedAfter: 0,
      unshippedGroups: [{ kind: 'notification', toolName: 'background_wake', mcp: '', rows: 1 }],
      unshippedPairedLaunchIds: [],
      shippedSupersededLaunchIds: [],
      unshippedFailed: false,
      runningBefore: null,
      runningAfter: null,
      shed: [],
      loadedFirstItemId: '',
      loadedLastItemId: '',
    }).loneMemberId).toBeNull();
  });
});

describe('a run of one agent message', () => {
  const agent = (id: string, itemIndex: number) => makeItem({
    id,
    itemIndex,
    kind: 'user_text',
    role: 'user',
    meta: JSON.stringify({ origin: 'agent-thread', originThread: { threadId: 't-x', title: 'Review', kind: 'wake' } }),
  });

  it('names the message when it is the only member and loaded', () => {
    expect(activityRunSummary([agent('r1', 1)], 'claude').loneMemberId).toBe('r1');
  });

  it('names none beside another member, for two messages, or when the page did not ship it', () => {
    const bash = makeItem({ id: 'b', itemIndex: 2, kind: 'tool_call', toolName: 'Bash' });
    expect(activityRunSummary([agent('r1', 1), bash], 'claude').loneMemberId).toBeNull();
    expect(activityRunSummary([agent('r1', 1), agent('r2', 2)], 'claude').loneMemberId).toBeNull();
    expect(activityRunSummary([], 'claude', {
      memberCount: 1,
      unshippedBefore: 1,
      unshippedAfter: 0,
      unshippedGroups: [{ kind: 'user_text', toolName: '', mcp: '', rows: 1 }],
      unshippedPairedLaunchIds: [],
      shippedSupersededLaunchIds: [],
      unshippedFailed: false,
      runningBefore: null,
      runningAfter: null,
      shed: [],
      loadedFirstItemId: '',
      loadedLastItemId: '',
    }).loneMemberId).toBeNull();
  });
});

// A collapsed run must not hide a warning: the header reads this fact from
// every source of members, held or not.
describe('a warning among the members', () => {
  const notice = (id: string, kind: string) => makeItem({
    id, kind: 'notification', role: 'system', toolName: kind, meta: JSON.stringify({ kind }),
  });
  const bash = makeItem({ id: 'b', kind: 'tool_call', toolName: 'Bash' });
  const unheld = (facts: Partial<ActivityRunStubFacts>): ActivityRunStubFacts => ({
    memberCount: 2,
    unshippedBefore: 1,
    unshippedAfter: 0,
    unshippedGroups: [],
    unshippedPairedLaunchIds: [],
    shippedSupersededLaunchIds: [],
    unshippedFailed: false,
    runningBefore: null,
    runningAfter: null,
    shed: [],
    loadedFirstItemId: 'b',
    loadedLastItemId: 'b',
    ...facts,
  });

  it('is reported for a loaded warning beside other members', () => {
    expect(activityRunSummary([notice('n', 'permission_denied'), bash], 'claude').hasWarning).toBe(true);
  });

  it('is not reported for chatter', () => {
    expect(activityRunSummary([notice('n', 'background_wake'), bash], 'claude').hasWarning).toBe(false);
  });

  it('is reported for a warning the page did not ship and for one the window shed', () => {
    expect(activityRunSummary([bash], 'claude', unheld({
      unshippedGroups: [{ kind: 'notification', toolName: 'deprecation_notice', mcp: '', rows: 1 }],
    })).hasWarning).toBe(true);
    expect(activityRunSummary([bash], 'claude', unheld({
      shed: [{ id: 'n', rev: 1, kind: 'notification', toolName: 'permission_denied', status: 'completed', completionOf: '', mcp: '', fileRows: 1 }],
    })).hasWarning).toBe(true);
    expect(activityRunSummary([bash], 'claude', unheld({
      unshippedGroups: [{ kind: 'notification', toolName: 'task_notification', mcp: '', rows: 1 }],
    })).hasWarning).toBe(false);
  });

  it('subtracts unshipped and shed redundant command bells covered across runs while keeping uncovered bells', () => {
    const facts = unheld({
      memberCount: 3,
      unshippedBefore: 2,
      unshippedGroups: [
        { kind: 'tool_call', toolName: 'Bash', mcp: '', rows: 1 },
        { kind: 'notification', toolName: '', mcp: '', rows: 2 },
      ],
      unshippedHideableBellTaskIds: ['task-covered', 'task-uncovered'],
      shed: [{
        id: 'shed-bell',
        rev: 1,
        kind: 'notification',
        toolName: '',
        status: 'completed',
        completionOf: '',
        mcp: '',
        fileRows: 1,
        hideableBellTaskId: 'task-covered',
      }],
    });
    const withoutCover = activityRunSummary([bash], 'claude', facts);
    expect(withoutCover.counts.entries.find((e) => e.key === NOTIFICATION_COUNT_KEY)?.count).toBe(3);

    const withCover = activityRunSummary([bash], 'claude', facts, new Set(['task-covered']));
    expect(withCover.counts.entries.find((e) => e.key === NOTIFICATION_COUNT_KEY)?.count).toBe(1);
    expect(withCover.counts.total).toBe(3); // 1 loaded Bash + 1 unshipped Bash + 1 uncovered bell
  });

  it('propagates failure from an out-of-run errored completion to an earlier detached launch run while ignoring parked stops', () => {
    const collapsedFacts = unheld({
      memberCount: 2,
      unshippedBefore: 2,
      loadedFirstItemId: '',
      loadedLastItemId: '',
      unshippedGroups: [{ kind: 'tool_call', toolName: 'Agent', mcp: '', rows: 2 }],
      unshippedDetachedLaunchIds: ['ag-err', 'ag-parked'],
    });
    // Both runs collapsed: ag-err fails, ag-parked (not in failedLaunchIds) does not.
    expect(activityRunSummary([], 'claude', collapsedFacts, undefined, new Set(['ag-err'])).hasFailure).toBe(true);
    expect(activityRunSummary([], 'claude', collapsedFacts, undefined, new Set()).hasFailure).toBe(false);

    // Earlier run expanded while later failed completion run is still collapsed.
    const launchErr = tool('ag-err', 'Agent', { status: 'running', isBackground: true });
    const launchParked = tool('ag-parked', 'Agent', { status: 'running', isBackground: true });
    expect(activityRunSummary([launchErr], 'claude', null, undefined, new Set(['ag-err'])).hasFailure).toBe(true);
    expect(activityRunSummary([launchParked], 'claude', null, undefined, new Set(['ag-err'])).hasFailure).toBe(false);
  });
});
