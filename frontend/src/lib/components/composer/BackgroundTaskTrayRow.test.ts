import { describe, expect, it, vi } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import BackgroundTaskTrayRow from './BackgroundTaskTrayRow.svelte';
import { makeItem } from '../../../test/helpers/chat';
import type { TrayTask } from '../../utils/backgroundTray';
import type { Item } from '../../types/models';
import type { ThreadPane } from '../../stores/thread.svelte';
import type { ProviderID } from '../../providers/catalog';
import { tick } from 'svelte';
import { applySubagentProgress, resetForTest } from '../../stores/subagentProgress.svelte';
import { __resetBackgroundTaskOutputForTest } from '../../stores/backgroundTaskOutput.svelte';
import { resetBindingMocks, setBindingMock } from '../../../test/mocks/bindings-app';
import { replaceSubagentRunStates } from '../../stores/subagentRunState.svelte';

function taskFor(anchor: Item, overrides: Partial<TrayTask> = {}): TrayTask {
  return {
    rowId: anchor.id,
    anchor,
    launch: anchor,
    completion: null,
    status: 'running',
    elapsedMs: 3_000,
    depth: 0,
    ...overrides,
  };
}

function renderTrayRow(task: TrayTask, provider: ProviderID | null = 'codex') {
  return render(BackgroundTaskTrayRow, {
    props: {
      task,
      stopTarget: null,
      isStopping: false,
      provider,
      onStop: vi.fn(),
    },
  });
}

describe('<BackgroundTaskTrayRow>', () => {
  it('renders command tray rows with the backgrounded indicator', () => {
    const launch = makeItem({
      id: 'bg-command',
      kind: 'tool_call',
      toolName: 'exec_command',
      summary: 'sleep 30',
      status: 'running',
      isBackground: true,
      payloadKind: 'command_output',
      payloadMeta: JSON.stringify({ command: 'sleep 30', lineCount: 0, preview: '' }),
    });

    const { getByTestId } = renderTrayRow(taskFor(launch));

    expect(getByTestId('background-task-tray-row')).toHaveClass('bg-transparent');
    expect(getByTestId('background-task-tray-row')).not.toHaveClass('bg-surface-0');
    expect(getByTestId('command-output-label').textContent).toBe('bash');
    expect(getByTestId('command-output-status')).toHaveAttribute('data-state', 'backgrounded');
  });

  it.each([
    {
      name: 'strips shell wrappers from live Codex tray command summaries',
      summary: "Bash: /usr/bin/zsh -lc 'git status --short'",
      meta: { source: 'unifiedExecStartup' },
      command: 'git status --short',
    },
    {
      name: 'strips shell wrappers from truncated live Codex tray command summaries',
      summary: "Bash: /usr/bin/zsh -lc 'uv run pytest tests/unit/db/test_migration_steps.py tests/uni…",
      meta: {
        source: 'unifiedExecStartup',
        command: "/usr/bin/zsh -lc 'uv run pytest tests/unit/db/test_migration_steps.py tests/unit/db/test_policy_steps.py'",
      },
      command: 'uv run pytest tests/unit/db/test_migration_steps.py tests/unit/db/test_policy_steps.py',
    },
  ])('$name', ({ summary, meta, command }) => {
    const launch = makeItem({
      id: 'bg-codex-live-command',
      kind: 'tool_call',
      toolName: 'command_execution',
      summary,
      status: 'running',
      isBackground: true,
      meta: JSON.stringify(meta),
    });

    const { getByTestId, getByRole, queryByText } = renderTrayRow(taskFor(launch));

    expect(getByTestId('command-output-command').textContent).toBe(command);
    expect(getByTestId('command-output-command')).toHaveAttribute('title', command);
    expect(getByRole('button', { name: `Toggle Command Output: ${command}` })).toBeInTheDocument();
    expect(queryByText(summary.slice('Bash: '.length))).toBeNull();
  });

  it('strips shell wrappers from completed Codex tray command payload metadata', () => {
    const launch = makeItem({
      id: 'bg-codex-launch',
      kind: 'tool_call',
      toolName: 'command_execution',
      summary: "Bash: /usr/bin/zsh -lc 'pnpm test'",
      status: 'running',
      isBackground: true,
      meta: JSON.stringify({ source: 'unifiedExecStartup' }),
    });
    const completion = makeItem({
      id: 'bg-codex-completion',
      kind: 'tool_completion',
      completionOf: launch.id,
      toolName: 'command_execution',
      status: 'completed',
      payloadKind: 'command_output',
      payloadId: 'payload-command',
      payloadMeta: JSON.stringify({
        command: "/usr/bin/zsh -lc 'pnpm test'",
        exitCode: 0,
        lineCount: 4,
        preview: 'pass',
      }),
    });

    const { getByTestId, queryByText } = renderTrayRow(taskFor(launch, {
      completion,
      status: 'completed',
      elapsedMs: 8_000,
    }));

    expect(getByTestId('command-output-command').textContent).toBe('pnpm test');
    expect(queryByText("/usr/bin/zsh -lc 'pnpm test'")).toBeNull();
  });

  it('routes Claude Agent tray rows through AgentRow', () => {
    const launch = makeItem({
      id: 'bg-agent',
      kind: 'tool_call',
      toolName: 'Agent',
      summary: 'Agent: inspect tests',
      status: 'running',
      isBackground: true,
      payloadMeta: JSON.stringify({
        input: { subagent_type: 'Explorer', description: 'Inspect tests' },
      }),
    });

    const { getByTestId } = renderTrayRow(taskFor(launch), 'claude');

    expect(getByTestId('agent-row-label').textContent).toBe('agent');
    expect(getByTestId('agent-row-preview').textContent).toContain('Explorer');
  });

  it('routes Codex collab tray rows through CollabToolRow with agent status enabled', () => {
    const launch = makeItem({
      id: 'bg-collab',
      kind: 'tool_call',
      toolName: 'collab_agent',
      summary: 'spawn agent',
      status: 'running',
      meta: JSON.stringify({
        input: {
          tool: 'spawn_agent',
          receiverThreadIds: ['agent-1'],
          prompt: 'Inspect renderer coverage',
        },
      }),
    });

    const { getByTestId } = renderTrayRow(taskFor(launch));

    expect(getByTestId('collab-tool-row-label').textContent).toBe('agent');
    expect(getByTestId('collab-tool-row-status-slot').querySelector('[data-state="running"]')).not.toBeNull();
  });

  it('shows the latest projected Codex child tool beneath the live tray row', () => {
    const launch = makeItem({
      id: 'bg-collab-tool',
      threadId: 'thread-1',
      kind: 'tool_call',
      toolName: 'collab_agent',
      summary: 'spawn agent',
      status: 'running',
      meta: JSON.stringify({
        input: {
          tool: 'spawn_agent',
          receiverThreadIds: ['agent-1'],
        },
        subagentLatestToolSummary: 'Bash: pnpm test',
      }),
    });

    const { getByTestId } = renderTrayRow(taskFor(launch));

    expect(getByTestId('background-task-tray-row-activity').textContent).toContain('Bash: pnpm test');
  });

  it('shows a Claude agent row\u2019s latest-tool decoration when no live activity is ticking', () => {
    const launch = makeItem({
      id: 'bg-claude-agent',
      kind: 'tool_call',
      toolName: 'Agent',
      status: 'running',
      isBackground: true,
      payloadMeta: JSON.stringify({ input: { subagent_type: 'Explorer', description: 'dig' } }),
      meta: JSON.stringify({ subagentLatestToolSummary: 'Read: parser.go' }),
    });

    const { getByTestId } = renderTrayRow(taskFor(launch), 'claude');

    expect(getByTestId('background-task-tray-row-activity').textContent).toContain('Read: parser.go');
  });

  it('routes generic tray rows through GenericToolCallRow', () => {
    const launch = makeItem({
      id: 'bg-generic',
      kind: 'tool_call',
      toolName: 'Read',
      summary: 'README.md',
      status: 'running',
    });

    const { getByTestId } = renderTrayRow(taskFor(launch), 'claude');

    expect(getByTestId('tool-call-card-label').textContent).toBe('read');
  });
});

describe('<BackgroundTaskTrayRow> doors (agent-visibility)', () => {
  const agentAnchor = () =>
    makeItem({
      id: 'L1',
      kind: 'tool_call',
      toolName: 'Agent',
      status: 'running',
      payloadMeta: JSON.stringify({ input: { subagent_type: 'Explorer', description: 'dig' } }),
    });
  // The digest needs a real pane; a stub with a pane id is enough for the
  // header's disclosure state and the collapsed row never mounts it.
  const paneStub = { paneId: 'main' } as unknown as ThreadPane;

  it('opens the pane from the open button, toggles the digest from the header, neither from Stop', async () => {
    const onOpenPane = vi.fn();
    const onToggleExpanded = vi.fn();
    const onStop = vi.fn();
    const { getByTestId } = render(BackgroundTaskTrayRow, {
      props: {
        task: taskFor(agentAnchor(), { depth: 2 }),
        stopTarget: 'task-1',
        isStopping: false,
        provider: 'claude' as ProviderID,
        onStop,
        onOpenPane,
        pane: paneStub,
        expanded: false,
        onToggleExpanded,
      },
    });
    const row = getByTestId('background-task-tray-row');
    expect(row.getAttribute('data-depth')).toBe('2');
    expect(row.getAttribute('style')).toContain('margin-left');
    expect(row.className).not.toContain('cursor-pointer');

    const header = getByTestId('agent-row-toggle');
    expect(header).toHaveAttribute('aria-expanded', 'false');
    await fireEvent.click(header);
    expect(onToggleExpanded).toHaveBeenCalledTimes(1);
    expect(onOpenPane).not.toHaveBeenCalled();
    await fireEvent.click(getByTestId('background-task-tray-row-open'));
    expect(onOpenPane).toHaveBeenCalledTimes(1);
    expect(onToggleExpanded).toHaveBeenCalledTimes(1);
    await fireEvent.click(getByTestId('background-task-tray-row-stop'));
    expect(onStop).toHaveBeenCalledTimes(1);
    expect(onToggleExpanded).toHaveBeenCalledTimes(1);
    expect(onOpenPane).toHaveBeenCalledTimes(1);
  });

  it('keeps the open button at every width', () => {
    const { getByTestId } = render(BackgroundTaskTrayRow, {
      props: {
        task: taskFor(agentAnchor()),
        stopTarget: null,
        isStopping: false,
        provider: 'claude' as ProviderID,
        onStop: vi.fn(),
        onOpenPane: vi.fn(),
      },
    });
    expect(getByTestId('background-task-tray-row-open').className).not.toContain('hidden');
  });

  it('falls back to opening the pane from the header when no pane can host a digest', async () => {
    const onOpenPane = vi.fn();
    const { getByTestId } = render(BackgroundTaskTrayRow, {
      props: {
        task: taskFor(agentAnchor()),
        stopTarget: null,
        isStopping: false,
        provider: 'claude' as ProviderID,
        onStop: vi.fn(),
        onOpenPane,
      },
    });
    const header = getByTestId('agent-row-toggle');
    expect(header).not.toHaveAttribute('aria-expanded', 'true');
    await fireEvent.click(header);
    expect(onOpenPane).toHaveBeenCalledTimes(1);
  });

  it('gives a plain command row no open button and a live chevron only once output exists', async () => {
    const onOpenPane = vi.fn();
    const onToggleExpanded = vi.fn();
    const anchor = makeItem({
      id: 'L1', kind: 'tool_call', toolName: 'Bash', status: 'running', summary: 'sleep 30',
      meta: JSON.stringify({ input: { command: 'sleep 30', description: 'Wait thirty seconds' } }),
    });
    const view = render(BackgroundTaskTrayRow, {
      props: {
        task: taskFor(anchor),
        stopTarget: 'task-1',
        isStopping: false,
        provider: 'claude' as ProviderID,
        onStop: vi.fn(),
        // Supplied, so the button's absence below is the Bash gate and not
        // just a missing handler.
        onOpenPane,
        pane: paneStub,
        onToggleExpanded,
      },
    });
    expect(view.queryByTestId('background-task-tray-row-open')).toBeNull();
    expect(view.getByTestId('command-output-command')).toHaveTextContent('Wait thirty seconds');
    expect(view.getByTestId('command-output-command')).toHaveAttribute('title', 'sleep 30');
    const header = view.getByTestId('command-output-toggle');
    expect(header).toHaveAttribute('aria-disabled', 'true');
    await fireEvent.click(header);
    expect(onOpenPane).not.toHaveBeenCalled();
    expect(onToggleExpanded).not.toHaveBeenCalled();
    expect(view.queryByTestId('command-output-full-command')).toBeNull();

    const completion = makeItem({
      id: 'C1',
      kind: 'tool_completion',
      toolName: 'Bash',
      status: 'completed',
      completionOf: 'L1',
      payloadId: 'payload-1',
      payloadKind: 'command_output',
      payloadMeta: JSON.stringify({ command: 'sleep 30', lineCount: 1, preview: 'done' }),
    });
    await view.rerender({ task: taskFor(anchor, { completion, status: 'completed' }), stopTarget: null });
    expect(view.getByTestId('command-output-command')).toHaveTextContent('Wait thirty seconds');
    expect(view.getByTestId('command-output-toggle')).not.toHaveAttribute('aria-disabled', 'true');
    expect(view.queryByTestId('background-task-tray-row-digest')).toBeNull();
  });

  it('keeps one tail watch while the tray rebuilds a running Claude command\u2019s task', async () => {
    const watch = setBindingMock('WatchBackgroundTaskOutput', async () => ({
      watchId: 'w-1', seq: 0, data: 'compiling…\n', truncated: false, size: 11, ended: false,
    }));
    const unwatch = setBindingMock('UnwatchBackgroundTaskOutput', async () => {});
    const launchFields: Partial<Item> = {
      id: 'L1', kind: 'tool_call', toolName: 'Bash', status: 'running', isBackground: true, summary: 'make build',
      meta: JSON.stringify({ input: { command: 'make build' }, task_id: 'b1', output_file: '/tmp/tasks/b1.output' }),
    };
    const onToggleExpanded = vi.fn();
    const view = render(BackgroundTaskTrayRow, {
      props: {
        task: taskFor(makeItem(launchFields)),
        stopTarget: 'b1',
        isStopping: false,
        provider: 'claude' as ProviderID,
        onStop: vi.fn(),
        pane: paneStub,
        expanded: false,
        onToggleExpanded,
      },
    });
    try {
      const header = view.getByTestId('command-output-toggle');
      expect(header).not.toHaveAttribute('aria-disabled', 'true');
      await fireEvent.click(header);
      for (let i = 0; i < 6; i += 1) await tick();
      expect(onToggleExpanded).toHaveBeenCalledTimes(1);
      expect(watch).toHaveBeenCalledTimes(1);
      expect(view.getByTestId('background-task-live-tail-scroll')).toHaveTextContent('compiling…');

      // Every tray delta and elapsed tick hands the row a rebuilt task with
      // fresh item objects; the watch is keyed by the launch, not the object.
      await view.rerender({ task: taskFor(makeItem(launchFields), { elapsedMs: 4_000 }), expanded: true });
      for (let i = 0; i < 6; i += 1) await tick();
      expect(watch).toHaveBeenCalledTimes(1);
      expect(unwatch).not.toHaveBeenCalled();
      expect(view.getByTestId('background-task-live-tail-scroll')).toHaveTextContent('compiling…');

      // The completion's stay in the tray keeps the tail the reader follows.
      await view.rerender({ task: taskFor(makeItem({ ...launchFields, status: 'completed' }), { status: 'completed' }), expanded: true });
      for (let i = 0; i < 6; i += 1) await tick();
      expect(watch).toHaveBeenCalledTimes(1);
      expect(view.getByTestId('background-task-live-tail-scroll')).toHaveTextContent('compiling…');
    } finally {
      view.unmount();
      for (let i = 0; i < 6; i += 1) await tick();
      expect(unwatch).toHaveBeenCalledWith('thread-1', 'w-1');
      __resetBackgroundTaskOutputForTest();
      resetBindingMocks();
    }
  });

  it('tails a running Monitor once its tray row says the backend can resolve its file', async () => {
    const watch = setBindingMock('WatchBackgroundTaskOutput', async () => ({
      watchId: 'w-m', seq: 0, data: 'matched: gate open\n', truncated: false, size: 19, ended: false,
    }));
    setBindingMock('UnwatchBackgroundTaskOutput', async () => {});
    const command = 'until [ -f /tmp/gate.done ]; do sleep 5; done';
    const monitor = (extra: Record<string, unknown>) => makeItem({
      id: 'W1', kind: 'tool_call', toolName: 'Monitor', status: 'running', isBackground: true, summary: `Monitor: ${command}`,
      meta: JSON.stringify({ input: { command, description: 'gate done' }, task_id: 'task-watch', watch_task: true, ...extra }),
    });
    const view = render(BackgroundTaskTrayRow, {
      props: {
        task: taskFor(monitor({})),
        stopTarget: 'task-watch',
        isStopping: false,
        provider: 'claude' as ProviderID,
        onStop: vi.fn(),
        pane: paneStub,
        expanded: false,
        onToggleExpanded: vi.fn(),
      },
    });
    try {
      // The Monitor is a command row on the tray; with no file known yet
      // its chevron is not live.
      expect(view.getByTestId('command-output-command')).toHaveTextContent('gate done');
      expect(view.getByTestId('command-output-toggle')).toHaveAttribute('aria-disabled', 'true');

      // The served mark arrives with the tray delta the notification sent.
      await view.rerender({ task: taskFor(monitor({ tail_available: true })) });
      const header = view.getByTestId('command-output-toggle');
      expect(header).not.toHaveAttribute('aria-disabled', 'true');
      await fireEvent.click(header);
      for (let i = 0; i < 6; i += 1) await tick();
      expect(watch).toHaveBeenCalledWith('thread-1', 'W1');
      expect(view.getByTestId('background-task-live-tail-scroll')).toHaveTextContent('matched: gate open');
    } finally {
      view.unmount();
      for (let i = 0; i < 6; i += 1) await tick();
      __resetBackgroundTaskOutputForTest();
      resetBindingMocks();
    }
  });

  it('shows a running agent\u2019s live tool count, tokens and activity line', () => {
    // The tray is a running background agent's live surface (user ruling
    // 2026-08-23): the launch row never changes and the card does not
    // exist until the completion lands, so the counters show here.
    const launch = makeItem({
      id: 'tu-agent',
      threadId: 'thread-1',
      kind: 'tool_call',
      toolName: 'Agent',
      status: 'running',
      isBackground: true,
      payloadMeta: JSON.stringify({
        toolName: 'Agent',
        input: { description: 'scan the parser', subagent_type: 'scanner' },
      }),
    });
    applySubagentProgress({
      threadId: 'thread-1',
      itemId: 'tu-agent',
      progress: { toolUses: 3, totalTokens: 18_227, activity: 'Scanning the parser for drift' },
      updatedAt: 1,
    });
    try {
      const { getByTestId } = renderTrayRow(taskFor(launch), 'claude');
      expect(getByTestId('background-task-tray-row-tools').textContent?.trim()).toBe('3 tools');
      expect(getByTestId('background-task-tray-row-tokens').textContent?.trim()).toBe('18.2k tokens');
      expect(getByTestId('background-task-tray-row-activity').textContent).toContain(
        'Scanning the parser for drift',
      );
    } finally {
      resetForTest();
    }
  });

  it('shows a Codex agent’s tool count live and off its completion once settled', () => {
    // Codex reports no tool count: triage counts the execution's tool_call
    // rows, live on the progress tick and final on the completion.
    const launch = makeItem({
      id: 'codex-spawn',
      threadId: 'thread-1',
      kind: 'tool_call',
      toolName: 'collab_agent',
      summary: 'spawn agent',
      status: 'running',
      isBackground: true,
      meta: JSON.stringify({ input: { tool: 'spawn_agent', receiverThreadIds: ['child-1'] } }),
    });
    applySubagentProgress({
      threadId: 'thread-1',
      itemId: 'codex-spawn',
      progress: { taskId: 'child-1', toolUses: 2, totalTokens: 3_400 },
      updatedAt: 1,
    });
    try {
      const running = renderTrayRow(taskFor(launch));
      expect(running.getByTestId('background-task-tray-row-tools').textContent?.trim()).toBe('2 tools');
      expect(running.getByTestId('background-task-tray-row-tokens').textContent?.trim()).toBe('3.4k tokens');
      running.unmount();

      const completion = makeItem({
        id: 'complete:codex-spawn:turn:A',
        threadId: 'thread-1',
        kind: 'tool_completion',
        toolName: 'collab_agent',
        completionOf: 'codex-spawn',
        status: 'completed',
        isBackground: true,
        meta: JSON.stringify({ subagentProgress: { taskId: 'child-1', toolUses: 3, totalTokens: 3_900 } }),
      });
      const settled = renderTrayRow(taskFor(launch, { completion, status: 'completed' }));
      expect(settled.getByTestId('background-task-tray-row-tools').textContent?.trim()).toBe('3 tools');
      expect(settled.getByTestId('background-task-tray-row-tokens').textContent?.trim()).toBe('3.9k tokens');
    } finally {
      resetForTest();
    }
  });
});

describe('<BackgroundTaskTrayRow> agent run state', () => {
  const agentLaunch = () => makeItem({
    id: 'bg-agent',
    threadId: 'thread-1',
    kind: 'tool_call',
    toolName: 'Agent',
    summary: 'Agent: inspect tests',
    status: 'running',
    isBackground: true,
    payloadMeta: JSON.stringify({
      toolName: 'Agent',
      input: { subagent_type: 'Explorer', description: 'Inspect tests' },
    }),
  });

  it('shows a parked agent as parked: hollow indicator, the waiting line over the live activity, and the report head', () => {
    applySubagentProgress({
      threadId: 'thread-1',
      itemId: 'bg-agent',
      progress: { toolUses: 3, totalTokens: 1_200, activity: 'Reading fork_moves.go' },
      updatedAt: 1,
    });
    replaceSubagentRunStates('thread-1', new Map([[
      'bg-agent',
      { state: 'parked', waitingOn: 2, report: { id: 'report-1', preview: 'Found the race in fork_moves.go.' } },
    ]]));
    const { getByTestId } = renderTrayRow(taskFor(agentLaunch()), 'claude');
    expect(getByTestId('background-task-tray-row-status')).toHaveAttribute('data-run-state', 'parked');
    const indicator = getByTestId('agent-row-status').querySelector('[data-testid="indicator"]');
    expect(indicator?.getAttribute('data-state')).toBe('parked');
    expect(indicator?.getAttribute('aria-label')).toBe('Parked');
    expect(getByTestId('background-task-tray-row-activity').textContent).toContain('Waiting on 2 background commands');
    expect(getByTestId('background-task-tray-row-activity').textContent).not.toContain('Reading fork_moves.go');
    expect(getByTestId('background-task-tray-row-report').textContent).toContain('Found the race in fork_moves.go.');
    expect(getByTestId('background-task-tray-row-tools').textContent?.trim()).toBe('3 tools');
  });

  it('words a single parked command in the singular and omits the report line when the agent wrote none', () => {
    replaceSubagentRunStates('thread-1', new Map([[
      'bg-agent',
      { state: 'parked', waitingOn: 1, report: null },
    ]]));
    const { getByTestId, queryByTestId } = renderTrayRow(taskFor(agentLaunch()), 'claude');
    expect(getByTestId('background-task-tray-row-activity').textContent).toContain('Waiting on 1 background command');
    expect(getByTestId('background-task-tray-row-activity').textContent).not.toContain('commands');
    expect(queryByTestId('background-task-tray-row-report')).toBeNull();
  });

  it('keeps a running agent on the backgrounded indicator and its live activity', () => {
    applySubagentProgress({
      threadId: 'thread-1',
      itemId: 'bg-agent',
      progress: { toolUses: 1, totalTokens: 100, activity: 'Reading fork_moves.go' },
      updatedAt: 1,
    });
    replaceSubagentRunStates('thread-1', new Map([['bg-agent', { state: 'running', waitingOn: 0, report: null }]]));
    const { getByTestId, queryByTestId } = renderTrayRow(taskFor(agentLaunch()), 'claude');
    expect(getByTestId('background-task-tray-row-status')).toHaveAttribute('data-run-state', 'running');
    expect(getByTestId('agent-row-status').querySelector('[data-testid="indicator"]')?.getAttribute('data-state')).toBe('backgrounded');
    expect(getByTestId('background-task-tray-row-activity').textContent).toContain('Reading fork_moves.go');
    expect(queryByTestId('background-task-tray-row-report')).toBeNull();
  });

  it('drops the parked presentation once the served state flips back to running', async () => {
    replaceSubagentRunStates('thread-1', new Map([[
      'bg-agent',
      { state: 'parked', waitingOn: 1, report: { id: 'report-1', preview: 'Found it.' } },
    ]]));
    const view = renderTrayRow(taskFor(agentLaunch()), 'claude');
    expect(view.getByTestId('background-task-tray-row-status')).toHaveAttribute('data-run-state', 'parked');
    replaceSubagentRunStates('thread-1', new Map([['bg-agent', { state: 'running', waitingOn: 0, report: null }]]));
    await tick();
    expect(view.getByTestId('background-task-tray-row-status')).toHaveAttribute('data-run-state', 'running');
    expect(view.getByTestId('agent-row-status').querySelector('[data-testid="indicator"]')?.getAttribute('data-state')).toBe('backgrounded');
    expect(view.queryByTestId('background-task-tray-row-report')).toBeNull();
    // No live activity and no parked line: the activity slot is gone.
    expect(view.queryByTestId('background-task-tray-row-activity')).toBeNull();
  });

  // Session death and a dropped wake each get their own words, not the
  // generic "stopped" or "failed" of their status.
  it.each([
    { status: 'killed', source: 'session_died', error: 'Session ended before the agent finished' },
    { status: 'killed', source: 'host_exit', error: 'Agent stopped' },
    { status: 'errored', source: 'wake_dropped', error: 'Claude could not resume the agent' },
    { status: 'errored', source: 'task_updated', error: 'Agent failed' },
  ] as const)('says "$error" when a $status completion sibling was written by $source', ({ status, source, error }) => {
    const launch = agentLaunch();
    const completion = makeItem({
      id: 'complete:bg-agent',
      threadId: 'thread-1',
      kind: 'tool_completion',
      toolName: 'Agent',
      status,
      completionOf: launch.id,
      meta: JSON.stringify({ task_id: 'task-agent', status_source: source }),
    });
    const { getByTestId } = renderTrayRow(taskFor(launch, { completion, status: 'completed' }), 'claude');
    expect(getByTestId('agent-row-error').textContent).toContain(error);
    expect(getByTestId('background-task-tray-row-status')).not.toHaveAttribute('data-run-state');
  });

  it('does not expose agent-row-open-pane for agy agent rows when onOpenPane and stopTarget are absent', () => {
    const launch = makeItem({
      ...agentLaunch(),
      meta: JSON.stringify({
        toolName: 'Agent',
        provider: 'agy',
        subagent_launch: true,
        input: { subagent_type: 'research', description: 'Audit code', run_in_background: true },
      }),
    });
    const fakePane = {
      thread: { id: 'thread-1', provider: 'agy', projectId: 'proj-1' },
      getItemById: () => undefined,
      openAgentPane: vi.fn(),
    } as unknown as ThreadPane;
    const { queryByTestId } = render(BackgroundTaskTrayRow, {
      props: {
        task: taskFor(launch),
        stopTarget: null,
        isStopping: false,
        provider: 'agy',
        onStop: vi.fn(),
        pane: fakePane,
      },
    });
    expect(queryByTestId('agent-row-open-pane')).toBeNull();
    expect(queryByTestId('background-task-tray-row-open')).toBeNull();
  });
});
