import { beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import ActivityRailBackgroundBody from './ActivityRailBackgroundBody.svelte';
import { makeItem } from '../../../test/helpers/chat';
import { normalizedTextContent } from '../../../test/helpers/textContent';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { deriveTrayTasks, scopedTrayTasks } from '../../utils/backgroundTray';
import { getToasts, removeToast } from '../../stores/toast.svelte';
import type { Item } from '../../types/models';

function shell(id: string, overrides: Partial<Item> = {}): Item {
  return makeItem({ id, threadId: 'thread', kind: 'tool_call', toolName: 'Bash', isBackground: true,
    status: 'running', summary: `Bash: ${id}`, createdAt: Date.now(), meta: JSON.stringify({ task_id: `tsk-${id}` }), ...overrides });
}
function killed(launch: Item): Item {
  return makeItem({ id: `${launch.id}:done`, threadId: 'thread', kind: 'tool_completion', status: 'killed',
    completionOf: launch.id, createdAt: Date.now() });
}
function trayTasks(items: Item[]) {
  return deriveTrayTasks(items, Date.now(), 200);
}
function renderBody(items: Item[]) {
  return render(ActivityRailBackgroundBody, { tasks: trayTasks(items), provider: 'claude', threadId: 'thread', runningCount: items.length });
}
function stopError(view: ReturnType<typeof renderBody>, rowId: string): string | null {
  const row = view.container.querySelector(`[data-testid="background-task-tray-row"][data-row-id="${rowId}"]`);
  return row?.querySelector('[data-testid="background-task-tray-row-stop-error"]')?.textContent?.trim() ?? null;
}
function rowStop(view: ReturnType<typeof renderBody>, rowId: string): HTMLButtonElement {
  return view.container.querySelector(`[data-row-stop-id="${rowId}"]`) as HTMLButtonElement;
}
function toasts() {
  return getToasts().map((toast) => [toast.type, toast.message]);
}

describe('Stop All in the background tray', () => {
  beforeEach(() => {
    for (const toast of getToasts()) removeToast(toast.id);
  });

  it('renders each launch\'s result: a failed stop on its row, an ended task in a notice', async () => {
    const [a, b, c, d] = ['a', 'b', 'c', 'd'].map((id) => shell(id));
    const stopAll = setBindingMock('StopBackgroundTasks', async () => [
      { launchItemId: 'a', outcome: 'failed', error: 'refused' },
      { launchItemId: 'b', outcome: 'stopping' },
      { launchItemId: 'c', outcome: 'ended' },
    ]);
    setBindingMock('StopClaudeTask', async () => true);
    const view = renderBody([a, b, c, d]);

    await fireEvent.click(view.getByRole('button', { name: 'Stop All Running Background Tasks' }));
    await waitFor(() => expect(stopError(view, 'a')).toBe('Stop failed: refused'));
    expect(stopAll).toHaveBeenCalledTimes(1);
    expect(stopAll).toHaveBeenCalledWith('thread', ['a', 'b', 'c', 'd']);
    expect(stopError(view, 'b')).toBeNull();
    expect(stopError(view, 'c')).toBeNull();
    expect(stopError(view, 'd')).toBe('Stop failed: the stop returned no result for this task');
    expect(toasts()).toEqual([
      ['error', 'Failed to stop 2 tasks: refused'],
      ['info', 'A task had already ended.'],
    ]);
    for (const id of ['a', 'b', 'c', 'd']) expect(normalizedTextContent(rowStop(view, id))).toMatch(/^Stop$/);

    // Stopping the row again clears its error; settling clears the rest.
    await fireEvent.click(rowStop(view, 'd'));
    await waitFor(() => expect(stopError(view, 'd')).toBeNull());
    expect(stopError(view, 'a')).toBe('Stop failed: refused');
    await view.rerender({ tasks: trayTasks([a, killed(a), b, c, d]), provider: 'claude', threadId: 'thread', runningCount: 3 });
    expect(stopError(view, 'a')).toBeNull();
  });

  it('marks the named rows while the call runs and reports a failed call once', async () => {
    const [a, b] = ['a', 'b'].map((id) => shell(id));
    let fail!: (err: Error) => void;
    setBindingMock('StopBackgroundTasks', () => new Promise((_resolve, reject) => { fail = reject; }));
    const view = renderBody([a, b]);

    await fireEvent.click(view.getByRole('button', { name: 'Stop All Running Background Tasks' }));
    await waitFor(() => expect(rowStop(view, 'a')).toHaveTextContent('Stopping…'));
    expect(rowStop(view, 'b')).toBeDisabled();
    fail(new Error('computer offline'));
    await waitFor(() => expect(normalizedTextContent(rowStop(view, 'a'))).toMatch(/^Stop$/));
    expect(rowStop(view, 'b')).toBeEnabled();
    expect(stopError(view, 'a')).toBeNull();
    expect(toasts()).toEqual([['error', 'Failed to stop tasks: computer offline']]);
    expect(getToasts()[0].captured?.report.chain).toEqual(['computer offline']);
  });

  it('names no row without a stop of its own', async () => {
    const stopAll = setBindingMock('StopBackgroundTasks', async () => [{ launchItemId: 'a', outcome: 'stopping' }]);
    const view = renderBody([shell('a'), shell('no-id', { meta: '{}' }), shell('done', { status: 'completed' })]);

    await fireEvent.click(view.getByRole('button', { name: 'Stop All Running Background Tasks' }));
    await waitFor(() => expect(stopAll).toHaveBeenCalledTimes(1));
    expect(stopAll).toHaveBeenCalledWith('thread', ['a']);
    expect(toasts()).toEqual([]);
  });

  // An agent pane's tray is this body over the rows under its agent
  // (scopedTrayTasks, as AgentPaneComposerShell derives them). Its Stop All
  // names only those: the backend stops each named Codex terminal by itself,
  // so the root's terminal beside the agent keeps running.
  it('stops only an agent pane’s own Codex terminals', async () => {
    const rootTerminal = shell('root-term', { meta: JSON.stringify({ process_id: 'pid-7' }) });
    const agent = shell('spawn-1', { toolName: 'collab_agent', meta: JSON.stringify({ input: { tool: 'spawn_agent' } }) });
    const agentTerminal = shell('agent-term', { parentId: 'spawn-1', meta: '{}' });
    const stopAll = setBindingMock('StopBackgroundTasks', async (_thread: string, ids: string[]) =>
      ids.map((launchItemId) => ({ launchItemId, outcome: 'stopping' })));
    const terminate = setBindingMock('TerminateCodexBackgroundTerminal', async () => true);
    const view = render(ActivityRailBackgroundBody, {
      tasks: scopedTrayTasks(trayTasks([rootTerminal, agent, agentTerminal]), 'spawn-1'),
      provider: 'codex' as const, threadId: 'thread', runningCount: 1, idPrefix: 'agent-pane',
    });

    await fireEvent.click(view.getByTestId('agent-pane-background-stop-all'));
    await waitFor(() => expect(stopAll).toHaveBeenCalledTimes(1));
    expect(stopAll).toHaveBeenCalledWith('thread', ['agent-term']);
    expect(terminate).not.toHaveBeenCalled();
  });

  // A process id names a command only inside the Codex thread that runs
  // it. The root's row stops by process id; an agent's row stops by its
  // launch, which the backend resolves to the agent's thread.
  it('stops an agent’s Codex terminal by its launch and the root’s by its process id', async () => {
    const rootTerminal = shell('root-term', { meta: JSON.stringify({ process_id: '1000' }) });
    const agentTerminal = shell('agent-term', { parentId: 'spawn-1', meta: '{}' });
    const stopByLaunch = setBindingMock('StopBackgroundTasks', async (_thread: string, ids: string[]) =>
      ids.map((launchItemId) => ({ launchItemId, outcome: 'failed', error: 'the command has no process id to stop it by' })));
    const terminate = setBindingMock('TerminateCodexBackgroundTerminal', async () => true);
    const view = render(ActivityRailBackgroundBody, {
      tasks: trayTasks([rootTerminal, agentTerminal]), provider: 'codex' as const, threadId: 'thread', runningCount: 2,
    });

    await fireEvent.click(rowStop(view, 'agent-term'));
    // The backend's failure stays on the row it names.
    await waitFor(() => expect(stopError(view, 'agent-term')).toBe('Stop failed: the command has no process id to stop it by'));
    expect(stopByLaunch).toHaveBeenCalledWith('thread', ['agent-term']);
    expect(terminate).not.toHaveBeenCalled();

    await fireEvent.click(rowStop(view, 'root-term'));
    await waitFor(() => expect(terminate).toHaveBeenCalledWith('thread', '1000'));
    expect(stopByLaunch).toHaveBeenCalledTimes(1);
  });

  it('does not attach a late Stop All failure to a task that settled while the call was in flight', async () => {
    const a = shell('a');
    let finish!: (results: Array<{ launchItemId: string; outcome: string; error?: string }>) => void;
    setBindingMock('StopBackgroundTasks', () => new Promise((resolve) => { finish = resolve; }));
    const view = renderBody([a]);

    await fireEvent.click(view.getByRole('button', { name: 'Stop All Running Background Tasks' }));
    await waitFor(() => expect(rowStop(view, 'a')).toHaveTextContent('Stopping…'));

    await view.rerender({ tasks: trayTasks([a, killed(a)]), provider: 'claude', threadId: 'thread', runningCount: 0 });
    finish([{ launchItemId: 'a', outcome: 'failed', error: 'refused' }]);

    await waitFor(() => expect(toasts()).toEqual([['error', 'Failed to stop task: refused']]));
    expect(stopError(view, 'a')).toBeNull();
  });
});
