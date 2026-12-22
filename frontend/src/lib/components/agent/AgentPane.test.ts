import { applyTimelineMutation } from '../../stores/timelineSurfaces';
import { applySubagentProgress } from '../../stores/subagentProgress.svelte';
// The agent companion pane (docs/specs/agent-visibility.md Q4/Q5): the
// REAL MessageTimeline over the scoped facade (agentScopeView.svelte.ts).
// These tests drive it with a real ThreadPane so the scoped projection,
// the breadcrumb, the self-close rule, and the composer shell's Stop gate
// run against the same state the chat surface uses.
import { cleanup, fireEvent, render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import AgentPane from './AgentPane.svelte';
import { installTimelineScopeCapability, installPaneMocks, makeItem, makeThread } from '../../../test/helpers/chat';
import { makeSettings } from '../../../test/helpers/settings';
import { idleWorkspaceActivity } from '../../../test/helpers/workspaceLock';
import { createThreadPane, type ThreadPane } from '../../stores/thread.svelte';
import { focusPane, registerPaneForTest } from '../../stores/panes.svelte';
import { setMainPaneLayoutForTest, setPaneLayoutItemsForTest } from '../../stores/paneLayout.svelte';
import {
  agentStateForPane,
  openAgentCompanion,
} from '../../stores/agentPane.svelte';
import {
  clearThreadScrollSnapshotsForTest,
  getThreadScrollSnapshot,
} from '../../utils/threadScrollSnapshots';
import {
  clearUiRenderTrace,
  getUiRenderTraceRecords,
  setUiRenderTraceEnabled,
} from '../../utils/uiRenderTrace';
import { makePanelContext, type PanelContext } from '../../stores/panelContext.svelte';
import { getBindingMock, setBindingMock } from '../../../test/mocks/bindings-app';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { updateSetting } from '../../stores/settings.svelte';
import type { Item } from '../../types/models';
import { getToasts, removeToast } from '../../stores/toast.svelte';

const THREAD_ID = 'thread-agent';

function launchItem(overrides: Partial<Item> = {}): Item {
  return makeItem({
    id: 'launch-1',
    itemIndex: 0,
    kind: 'tool_call',
    toolName: 'Agent',
    role: 'assistant',
    status: 'running',
    threadId: THREAD_ID,
    summary: 'Agent: exploring',
    payloadMeta: JSON.stringify({
      toolName: 'Agent',
      input: { description: 'Explore the parser', subagent_type: 'Explore' },
    }),
    ...overrides,
  });
}

async function setup(items: Item[]): Promise<{ pane: ThreadPane; ctx: PanelContext }> {
  const thread = makeThread({ id: THREAD_ID });
  installPaneMocks(items);
  const pane = createThreadPane({ paneId: 'main' });
  registerPaneForTest('main', pane);
  await pane.switchThread(thread);
  setPaneLayoutItemsForTest([{ id: 'main', paneId: 'main', kind: 'thread', widthPx: 400 }]);
  const ctx = makePanelContext(pane, () => {});
  return { pane, ctx };
}

async function renderAgent(options: { props: { ctx: PanelContext } }) {
  const result = render(AgentPane, options);
  await waitFor(() => expect(result.getByTestId('agent-pane-timeline')).toHaveAttribute('aria-busy', 'false'));
  return result;
}

describe('<AgentPane>', () => {
  beforeEach(async () => {
    installTimelineScopeCapability();
    for (const toast of getToasts()) removeToast(toast.id);
    setMainPaneLayoutForTest();
    setBindingMock('GetSettings', async () => null);
    setBindingMock('GetTimelineUserMessageTicks', async () => []);
    setBindingMock('GetWorkspaceActivity', async () => idleWorkspaceActivity());
    await loadSettings();
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('shows a failed history load without claiming the agent has no output, and retries', async () => {
    const items = [launchItem(), makeItem({ id: 'child', threadId: THREAD_ID, parentId: 'launch-1', summary: 'Recovered output' })];
    const { ctx } = await setup(items);
    const report = vi.spyOn(console, 'error').mockImplementation(() => {});
    const page = await getBindingMock('ListThreadSliceAround')!(THREAD_ID, '', 200, { selection: { scopeRootId: 'launch-1' } });
    setBindingMock('SyncThreadWindow', async () => { throw new Error('History unavailable'); });
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    const view = await renderAgent({ props: { ctx } });
    await waitFor(() => expect(view.getByRole('alert')).toHaveTextContent('History unavailable'));
    expect(report).toHaveBeenCalledWith(expect.stringContaining('timeline window:'), expect.objectContaining({ message: 'History unavailable' }));
    expect(view.queryByTestId('agent-pane-empty')).toBeNull();
    setBindingMock('SyncThreadWindow', async () => ({ status: 'stale', page, generation: 'test-generation' }));
    await fireEvent.click(view.getByText('Retry'));
    await waitFor(() => expect(view.getByTestId('agent-pane-timeline')).toHaveTextContent('Recovered output'));
    expect(view.queryByRole('alert')).toBeNull();
  });

  it('renders only the scoped subtree, thinking and intermediate text included', async () => {
    const { ctx } = await setup([
      launchItem(),
      makeItem({ id: 'top-text', itemIndex: 1, threadId: THREAD_ID, summary: 'main thread prose' }),
      makeItem({ id: 'child-think', itemIndex: 2, threadId: THREAD_ID, parentId: 'launch-1', kind: 'thinking', summary: 'pondering' }),
      makeItem({ id: 'child-tool', itemIndex: 3, threadId: THREAD_ID, parentId: 'launch-1', kind: 'tool_call', toolName: 'Bash', status: 'completed', summary: 'ls' }),
      makeItem({ id: 'child-text', itemIndex: 4, threadId: THREAD_ID, parentId: 'launch-1', summary: 'intermediate note' }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');

    const { getByTestId, queryByText } = await renderAgent({ props: { ctx } });

    const timeline = getByTestId('agent-pane-timeline');
    expect(timeline.textContent).toContain('intermediate note');
    await fireEvent.click(getByTestId('activity-run-header'));
    expect(timeline.textContent).toContain('ls');
    // The main thread's own rows never leak into the scope.
    expect(queryByText('main thread prose')).toBeNull();
    expect(getByTestId('agent-pane-breadcrumb-current').textContent?.trim()).toBe('Explore');
    expect(getByTestId('agent-pane-composer-shell')).toBeTruthy();
    // Model chip: this launch names no override, so it inherits the caller.
    expect(getByTestId('agent-pane-model').textContent?.trim()).toBe('Sonnet 4.6');
    // The header carries the launch's own one-line task.
    expect(getByTestId('agent-pane-description').textContent?.trim()).toBe('Explore the parser');
  });

  it('reactively toggles live runs in the scoped timeline when activityRunLiveDefault changes', async () => {
    setBindingMock('UpdateSettings', async (patch: unknown) => makeSettings(patch as Parameters<typeof makeSettings>[0]));
    const { ctx } = await setup([
      launchItem(),
      makeItem({ id: 'child-tool', itemIndex: 2, threadId: THREAD_ID, parentId: 'launch-1', kind: 'tool_call', toolName: 'Bash', status: 'running', summary: 'ls' }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');

    const { getByTestId, queryByTestId } = await renderAgent({ props: { ctx } });

    expect(getByTestId('activity-run').dataset.collapsed).toBe('false');
    expect(getByTestId('activity-run-clip')).toBeInTheDocument();

    await updateSetting('activityRunLiveDefault', 'collapsed');
    await tick();

    expect(getByTestId('activity-run').dataset.collapsed).toBe('true');
    expect(queryByTestId('activity-run-clip')).toBeNull();

    await updateSetting('activityRunLiveDefault', 'expanded');
    await tick();

    expect(getByTestId('activity-run').dataset.collapsed).toBe('false');
    expect(getByTestId('activity-run-clip')).toBeInTheDocument();
  });

  it('hides the root breadcrumb entry at depth one (closing the pane is "back to main")', async () => {
    const { ctx } = await setup([
      launchItem(),
      makeItem({ id: 'child-1', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', summary: 'work' }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    const { getByTestId, queryAllByTestId } = await renderAgent({ props: { ctx } });

    expect(getByTestId('agent-pane-breadcrumb-current').textContent?.trim()).toBe('Explore');
    expect(queryAllByTestId('agent-pane-breadcrumb-entry')).toHaveLength(0);
  });

  it('breadcrumb pop returns to the outer scope; popping to the root closes the pane', async () => {
    const closeAgentPane = vi.fn();
    const { ctx } = await setup([
      launchItem(),
      makeItem({ id: 'outer-note', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', summary: 'outer note' }),
      makeItem({ id: 'nested-launch', itemIndex: 2, threadId: THREAD_ID, parentId: 'launch-1', kind: 'tool_call', toolName: 'Agent', status: 'running', summary: 'Agent: nested', payloadMeta: JSON.stringify({ toolName: 'Agent', input: { description: 'nested', subagent_type: 'Explore' } }) }),
      makeItem({ id: 'nested-child', itemIndex: 3, threadId: THREAD_ID, parentId: 'nested-launch', summary: 'deep work' }),
    ]);
    const state = openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    state?.pushScope('nested-launch', 'nested');
    const patched = { ...ctx, closeAgentPane } as PanelContext;

    const { getByTestId, getAllByTestId, getAllByText, queryAllByTestId } = await renderAgent({
      props: { ctx: patched },
    });
    expect(getByTestId('agent-pane-breadcrumb-current').textContent?.trim()).toBe('nested');

    // Pop one hop: back to the launch scope — and the outer scope's OWN
    // leaf rows come back with it (e2e regression: after a pop the pane
    // rendered only the nested card).
    const entries = getAllByTestId('agent-pane-breadcrumb-entry');
    await fireEvent.click(entries[entries.length - 1]);
    expect(getByTestId('agent-pane-breadcrumb-current').textContent?.trim()).toBe('Explore');
    await waitFor(() => expect(getAllByText('outer note').length).toBeGreaterThanOrEqual(1));
    // Back at depth one the root entry is hidden — the pane's close
    // button is the way back to main (user ruling 2026-08-22).
    expect(queryAllByTestId('agent-pane-breadcrumb-entry')).toHaveLength(0);

    // Popping to the root (programmatic — layout restore, scope resets)
    // still empties the scope and the body closes the companion.
    state?.popTo(0);
    await tick();
    expect(closeAgentPane).toHaveBeenCalled();
  });

  it('loads a restored scope whose launch sits above the tail', async () => {
    // Restore-shaped (bug 2026-08-22): layout restore re-seeds the scope,
    // but the restored window is the thread's TAIL — the launch row sits
    // above it, so the pane came back as a husk (bare label, dead body).
    // The pane must load its scope row itself, without moving the window.
    const { pane, ctx } = await setup([
      makeItem({ id: 'tail-row', itemIndex: 9, threadId: THREAD_ID, summary: 'tail prose' }),
    ]);
    installPaneMocks([launchItem(), makeItem({ id: 'tail-row', itemIndex: 9, threadId: THREAD_ID, summary: 'tail prose' })]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'General Purpose');

    const { getByTestId } = await renderAgent({ props: { ctx } });
    // Once the row pages in, the header fills out and the not-loaded body goes away.
    await waitFor(() =>
      expect(getByTestId('agent-pane-description').textContent?.trim()).toBe('Explore the parser'),
    );
    // One attempt per scope: the effect re-runs (launch now present) without re-loading.
    expect(pane.items.map(item => item.id)).toEqual(['tail-row']);
  });

  it('survives host eviction and self-closes on authoritative deletion', async () => {
    const closeAgentPane = vi.fn();
    const { pane, ctx } = await setup([launchItem(), makeItem({ id: 'other', itemIndex: 1, threadId: THREAD_ID })]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    const patched = { ...ctx, closeAgentPane } as PanelContext;
    await renderAgent({ props: { ctx: patched } });
    expect(closeAgentPane).not.toHaveBeenCalled();

    // The revert cut the launch row out of a still-loaded timeline.
    pane.removeItemById('launch-1', THREAD_ID);
    await tick();
    expect(closeAgentPane).not.toHaveBeenCalled();
    applyTimelineMutation(THREAD_ID, { kind: 'remove', itemId: 'launch-1' });
    await waitFor(() => expect(closeAgentPane).toHaveBeenCalled());
  });

  it('shows Stop only for a running Claude launch that carries a task_id', async () => {
    const stop = vi.fn(async () => true);
    setBindingMock('StopClaudeTask', stop);
    const { ctx } = await setup([
      launchItem({
        isBackground: true,
        meta: JSON.stringify({ task_id: 'task-9' }),
      }),
      makeItem({ id: 'child-1', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', summary: 'work' }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    const { getByTestId } = await renderAgent({ props: { ctx } });

    // The stop control is the real SendButton in its stop variant.
    await fireEvent.click(getByTestId('composer-interrupt'));
    await waitFor(() => expect(stop).toHaveBeenCalledWith(THREAD_ID, 'task-9'));
    expect(getToasts()).toEqual([]);
  });

  it('says so when Stop finds the task already ended', async () => {
    setBindingMock('StopClaudeTask', vi.fn(async () => false));
    const { ctx } = await setup([
      launchItem({ isBackground: true, meta: JSON.stringify({ task_id: 'task-9' }) }),
      makeItem({ id: 'child-1', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', summary: 'work' }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    const { getByTestId, queryByTestId } = await renderAgent({ props: { ctx } });

    await fireEvent.click(getByTestId('composer-interrupt'));
    await waitFor(() => expect(getToasts().map((toast) => [toast.type, toast.message]))
      .toEqual([['info', 'That task had already ended.']]));
    expect(queryByTestId('agent-pane-stop-error')).toBeNull();
  });

  it('stops a running forked skill by its task id', async () => {
    const stop = vi.fn(async () => true);
    setBindingMock('StopClaudeTask', stop);
    const { ctx } = await setup([
      launchItem({
        toolName: 'Skill',
        summary: 'Skill',
        payloadMeta: JSON.stringify({ toolName: 'Skill', input: { skill: 'code-review' } }),
        meta: JSON.stringify({ task_id: 'fork-task-1', task_type: 'local_agent' }),
      }),
      makeItem({ id: 'child-1', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', summary: 'fork work' }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'code-review');
    const { getByTestId } = await renderAgent({ props: { ctx } });

    expect(getByTestId('agent-pane-stop')).toBeTruthy();
    await fireEvent.click(getByTestId('composer-interrupt'));
    await waitFor(() => expect(stop).toHaveBeenCalledWith(THREAD_ID, 'fork-task-1'));
  });

  it('offers no Stop for a forked skill from a CLI that gave it no task', async () => {
    const { ctx } = await setup([
      launchItem({
        toolName: 'Skill',
        summary: 'Skill: code-review',
        payloadMeta: JSON.stringify({ toolName: 'Skill', input: { command: 'code-review' } }),
        meta: JSON.stringify({ skillFork: { agentId: 'a1', commandName: 'code-review' } }),
      }),
      makeItem({ id: 'child-1', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', summary: 'fork work' }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'code-review');
    const { queryByTestId, getByTestId } = await renderAgent({ props: { ctx } });

    expect(getByTestId('agent-pane-composer-shell')).toBeTruthy();
    expect(queryByTestId('agent-pane-stop')).toBeNull();
  });

  it('renders a nested launch as a navigation row without embedding its transcript', async () => {
    // Regression (found by the F6 harness): a direct child whose parentId
    // is absent from the grouping input ranks as an orphan, a nested
    // launch never becomes a card, and grandchild rows are dropped. The
    // facade lifts direct children to the scope's top level instead.
    const { ctx } = await setup([
      launchItem(),
      makeItem({ id: 'nested-launch', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', kind: 'tool_call', toolName: 'Agent', status: 'running', summary: 'Agent: nested', meta: JSON.stringify({ subagentDescendantCount: 8 }), payloadMeta: JSON.stringify({ toolName: 'Agent', input: { description: 'nested', subagent_type: 'Explore' } }) }),
      makeItem({ id: 'grandchild', itemIndex: 2, threadId: THREAD_ID, parentId: 'nested-launch', summary: 'grandchild work' }),
    ]);
    const state = openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    const { getByTestId, queryByText, queryByTestId, getAllByTestId } = await renderAgent({ props: { ctx } });

    expect(queryByText(/Orphan subagent entry/)).toBeNull();
    const card = getByTestId('subagent-group');
    expect(card).toBeTruthy();
    // Expanding a child row does not recursively embed the child's pane.
    expect(getByTestId('subagent-group-toggle')).toHaveAttribute('aria-disabled', 'true');
    await fireEvent.click(getByTestId('subagent-group-toggle'));
    expect(queryByText('grandchild work')).toBeNull();
    expect(queryByTestId('subagent-group-loading')).toBeNull();

    // Descending from inside the pane goes through the facade's
    // openAgentPane override — a breadcrumb hop, not a companion re-seed.
    await fireEvent.click(getAllByTestId('subagent-group-open-pane')[0]);
    expect(state?.scopeItemId).toBe('nested-launch');
    expect(state?.breadcrumb.map((entry) => entry.itemId)).toEqual(['', 'launch-1', 'nested-launch']);
  });

  it('renders a NESTED scope’s children after descending (scope row with a parentId)', async () => {
    // Regression (found by the F6 harness, second round): a descended-into
    // scope row carries a parentId pointing OUTSIDE the pane's grouping
    // input, which orphan-leafed the scope itself — no group node to
    // unwrap, so the pane went empty ("No output yet.") at exactly the
    // scope the breadcrumb said it was showing. The scope row's parentId
    // is cleared before grouping: within this pane the scope is the root.
    const { ctx } = await setup([
      launchItem(),
      makeItem({ id: 'nested-launch', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', kind: 'tool_call', toolName: 'Agent', status: 'running', summary: 'Agent: nested', payloadMeta: JSON.stringify({ toolName: 'Agent', input: { description: 'nested', subagent_type: 'Explore' } }) }),
      makeItem({ id: 'grandchild', itemIndex: 2, threadId: THREAD_ID, parentId: 'nested-launch', summary: 'grandchild work' }),
    ]);
    const state = openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    state?.pushScope('nested-launch', 'nested');

    const { getByText, queryByTestId } = await renderAgent({ props: { ctx } });
    expect(queryByTestId('agent-pane-empty')).toBeNull();
    expect(getByText('grandchild work')).toBeTruthy();
  });

  // ---- §E6 resume: the scope root is the transcript, the carrier is the
  // lifecycle ---------------------------------------------------------
  // Claude parents every resumed round to the ORIGINAL launch and rebinds
  // only the task lifecycle onto the `SendMessage` carrier. The pane is
  // scoped to the root, so identity comes from the root and run state,
  // elapsed and Stop come from the carrier.
  function resumeCarrier(overrides: Partial<Item> = {}): Item {
    return makeItem({
      id: 'carrier-1',
      itemIndex: 5,
      threadId: THREAD_ID,
      kind: 'tool_call',
      toolName: 'SendMessage',
      role: 'assistant',
      isBackground: true,
      status: 'running',
      summary: 'Agent: exploring',
      meta: JSON.stringify({
        task_id: 'task-round-2',
        transcript_root_id: 'launch-1',
        subagent_type: 'Explore',
        subagent_model: 'claude-opus-5',
        description: 'Explore the parser',
      }),
      ...overrides,
    });
  }

  it('shows the AGENT’s model, never the thread’s, for a resumed agent', async () => {
    const { ctx } = await setup([
      launchItem({
        status: 'running',
        isBackground: true,
        payloadMeta: JSON.stringify({
          toolName: 'Agent',
          input: { description: 'Explore the parser', subagent_type: 'Explore' },
        }),
        meta: JSON.stringify({ task_id: 'task-round-1', subagent_model: 'claude-opus-5' }),
      }),
      makeItem({ id: 'child-1', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', summary: 'round one' }),
      makeItem({ id: 'complete:launch-1', itemIndex: 2, threadId: THREAD_ID, kind: 'tool_completion', status: 'completed', completionOf: 'launch-1', summary: 'done' }),
      resumeCarrier(),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');

    const { getByTestId } = await renderAgent({ props: { ctx } });

    // The ROOT names the model; the thread's Sonnet must not win.
    expect(getByTestId('agent-pane-model').textContent?.trim()).toBe('Opus 5');
    // The carrier is running, so the pane reads active even though the
    // root's own completion sibling settled at the end of round one.
    expect(getByTestId('agent-pane-working')).toBeTruthy();
  });

  it('reads the model off the carrier when the root has not paged in', async () => {
    // Restore onto a resumed agent whose original launch sits above the
    // window: the carrier carries the original's `subagent_model`, so the
    // chip must not fall back to the thread model.
    const { pane, ctx } = await setup([resumeCarrier()]);
    installPaneMocks([launchItem(), resumeCarrier()]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');

    const { getByTestId } = await renderAgent({ props: { ctx } });

    expect(pane.getItemById('launch-1')).toBeUndefined();
    expect(getByTestId('agent-pane-model').textContent?.trim()).toBe('Opus 5');
  });

  it('times the working chip from the resume, and stops the CURRENT round', async () => {
    const stop = vi.fn(async () => true);
    setBindingMock('StopClaudeTask', stop);
    const now = Date.now();
    const { ctx } = await setup([
      launchItem({
        status: 'running',
        isBackground: true,
        createdAt: now - 3_600_000,
        meta: JSON.stringify({ task_id: 'task-round-1' }),
      }),
      makeItem({ id: 'child-1', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', summary: 'round one' }),
      makeItem({ id: 'complete:launch-1', itemIndex: 2, threadId: THREAD_ID, kind: 'tool_completion', status: 'completed', completionOf: 'launch-1', summary: 'done' }),
      resumeCarrier({ createdAt: now - 60_500, updatedAt: now - 60_500 }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');

    const { getByTestId } = await renderAgent({ props: { ctx } });

    // One minute since the RESUME, not an hour since the launch.
    expect(getByTestId('agent-pane-working-elapsed').textContent?.trim()).toBe('1m 0s');

    // Stop targets the round that is actually running.
    await fireEvent.click(getByTestId('composer-interrupt'));
    await waitFor(() => expect(stop).toHaveBeenCalledWith(THREAD_ID, 'task-round-2'));
  });

  it('renders the resumed round’s rows, which are parented to the root', async () => {
    const { ctx } = await setup([
      launchItem({ status: 'running', isBackground: true }),
      makeItem({ id: 'child-1', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', summary: 'round one work' }),
      makeItem({ id: 'complete:launch-1', itemIndex: 2, threadId: THREAD_ID, kind: 'tool_completion', status: 'completed', completionOf: 'launch-1', summary: 'done' }),
      resumeCarrier(),
      makeItem({
        id: 'user:subagent-prompt:carrier-1',
        itemIndex: 6,
        threadId: THREAD_ID,
        kind: 'user_text',
        role: 'user',
        parentId: 'launch-1',
        summary: 'now check the lexer',
      }),
      makeItem({ id: 'round2-text', itemIndex: 7, threadId: THREAD_ID, parentId: 'launch-1', summary: 'round two work' }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');

    const { getByTestId } = await renderAgent({ props: { ctx } });

    const timeline = getByTestId('agent-pane-timeline');
    expect(timeline.textContent).toContain('round one work');
    expect(timeline.textContent).toContain('now check the lexer');
    expect(timeline.textContent).toContain('round two work');
    // The carrier and its completion are lifecycle rows, not transcript
    // rows: the scoped window never shows them.
    expect(timeline.textContent).not.toContain('Agent: exploring');
  });

  // A Codex child's final answer is a NORMAL message in the transcript —
  // its assistant text streams to the parent thread parented to the
  // launch, exactly like Claude's. The completion sibling's `preview` is
  // a 240-char truncation of that same text; rendering it as a second
  // body block showed the answer twice, unformatted and cut mid-word
  // (user ruling 2026-08-23).
  it("shows a finished Codex child's answer once, as its own transcript message", async () => {
    const { ctx } = await setup([
      launchItem({
        toolName: 'collab_agent',
        status: 'completed',
        summary: 'Spawn reviewer',
        payloadMeta: JSON.stringify({ toolName: 'collab_agent', input: { tool: 'spawn_agent', newAgentNickname: 'reviewer' } }),
      }),
      makeItem({
        id: 'child-text',
        itemIndex: 1,
        threadId: THREAD_ID,
        kind: 'assistant_text',
        role: 'assistant',
        status: 'completed',
        parentId: 'launch-1',
        summary: 'Final verdict: LGTM, with one caveat about the parser drift.',
      }),
      makeItem({
        id: 'complete-1',
        itemIndex: 2,
        threadId: THREAD_ID,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        status: 'completed',
        completionOf: 'launch-1',
        payloadMeta: JSON.stringify({ preview: 'Final verdict: LGTM, with one caveat' }),
      }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'reviewer');
    const { getByText, queryByTestId } = await renderAgent({ props: { ctx } });

    expect(queryByTestId('agent-pane-empty')).toBeNull();
    expect(getByText(/Final verdict: LGTM, with one caveat about the parser drift/)).toBeTruthy();
    expect(queryByTestId('agent-pane-final-answer')).toBeNull();
  });

  // MultiAgentV2 encrypts the spawn message, so the model-chosen task
  // name is the only plaintext statement of what the agent was asked to
  // do. Before this the header showed nothing at all for a V2 spawn.
  // Real V2 wire shape (codex 0.149.0): `{task_name, fork_turns,
  // message}` with the message encrypted and NO nickname anywhere. The
  // crumb already carries the model-chosen task name, so the header must
  // not append it a second time as a description.
  it('runs and stops a Codex follow-up independently of an older answer', async () => {
    const stop=vi.fn(async()=>true);
    setBindingMock('StopCodexSubagent',stop);
    const {ctx}=await setup([
      launchItem({toolName:'collab_agent',status:'completed',meta:JSON.stringify({input:{tool:'spawn_agent',receiverThreadIds:['child'],agentPath:'/root/worker'},live_background_active:true,codex_runtime:{turnId:'B',status:'running',startedAt:1000,updatedAt:2000,activeFlags:['waitingOnApproval']}}),payloadMeta:undefined}),
      makeItem({id:'old-answer',threadId:THREAD_ID,kind:'tool_completion',status:'completed',toolName:'collab_agent',completionOf:'launch-1'}),
    ]);
    const current = ctx.getItemById('launch-1')!;
    applySubagentProgress({threadId:THREAD_ID,itemId:'launch-1',progress:{},updatedAt:2000,codexAgent:current});
    openAgentCompanion('main',THREAD_ID,'launch-1','worker');
    const view=render(AgentPane,{props:{ctx}});
    expect(view.getByText('Waiting for approval')).toBeTruthy();
    expect(view.getByTestId('agent-pane-model').textContent).toContain('Model unavailable');
    await fireEvent.click(view.getByRole('button',{name:'Stop agent'}));
    await waitFor(()=>expect(stop).toHaveBeenCalledWith(THREAD_ID,'launch-1'));
  });

  it('says a V2 Codex task name once, in the crumb, not twice', async () => {
    const { ctx } = await setup([
      launchItem({
        toolName: 'collab_agent',
        status: 'completed',
        summary: 'Spawn audit_internal_tail',
        payloadMeta: JSON.stringify({
          toolName: 'collab_agent',
          input: {
            tool: 'spawn_agent',
            activityKind: 'started',
            taskName: '/root/audit_internal_tail',
          },
        }),
      }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'audit_internal_tail');
    const { getByTestId, queryByTestId } = await renderAgent({ props: { ctx } });

    expect(getByTestId('agent-pane-breadcrumb-current').textContent).toContain('audit_internal_tail');
    expect(queryByTestId('agent-pane-description')).toBeNull();
  });

  it('relabels the crumb and model chip when the Codex child identity lands on the spawn row', async () => {
    const launch = launchItem({
      toolName: 'collab_agent',
      status: 'completed',
      summary: 'Spawn audit_internal_tail',
      payloadMeta: JSON.stringify({
        toolName: 'collab_agent',
        input: { tool: 'spawn_agent', activityKind: 'started', taskName: '/root/audit_internal_tail', receiverThreadIds: ['child-1'] },
      }),
    });
    const { ctx } = await setup([launch]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'audit_internal_tail');
    const { getByTestId, queryByTestId } = await renderAgent({ props: { ctx } });
    expect(getByTestId('agent-pane-breadcrumb-current').textContent?.trim()).toBe('audit_internal_tail');
    expect(getByTestId('agent-pane-model').textContent).toContain('Model unavailable');

    applyTimelineMutation(THREAD_ID, { kind: 'upsert', items: [{
      ...launch,
      payloadMeta: JSON.stringify({
        toolName: 'collab_agent',
        input: {
          tool: 'spawn_agent', activityKind: 'started', taskName: '/root/audit_internal_tail', receiverThreadIds: ['child-1'],
          newAgentNickname: 'Curie', newAgentRole: 'default', model: 'gpt-5.6-sol', reasoningEffort: 'high',
        },
      }),
    }] });
    await tick();
    expect(getByTestId('agent-pane-breadcrumb-current').textContent?.trim()).toBe('Curie [audit_internal_tail]');
    expect(getByTestId('agent-pane-model').textContent).toContain('GPT 5.6 Sol');
    expect(queryByTestId('agent-pane-description')).toBeNull();
  });

  // V1 (`collabAgentToolCall`) DOES carry a plaintext prompt, and it is
  // read off the Codex input rather than through the Claude reader,
  // whose `description` branch returns unclamped text.
  it('describes a V1 Codex scope with its plaintext prompt, clamped', async () => {
    const prompt = 'Audit '.repeat(30);
    const { ctx } = await setup([
      launchItem({
        toolName: 'collab_agent',
        status: 'completed',
        summary: 'Spawn reviewer',
        payloadMeta: JSON.stringify({
          toolName: 'collab_agent',
          input: { tool: 'spawn_agent', newAgentNickname: 'reviewer', prompt },
        }),
      }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'reviewer');
    const { getByTestId } = await renderAgent({ props: { ctx } });

    const shown = getByTestId('agent-pane-description').textContent ?? '';
    expect(shown).toContain('Audit Audit');
    expect(shown.length).toBeLessThanOrEqual(81);
  });

  it('shares the chat header chrome: a stacking context above the timeline fade and the h-5 close button', async () => {
    const { ctx } = await setup([launchItem()]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    const { getByTestId } = await renderAgent({ props: { ctx } });
    await tick();

    // MessageTimeline's top fade overdraws its clip by one pixel; without
    // the header's own stacking context that pixel hides the separator
    // across the transcript's width.
    const header = getByTestId('agent-pane-header');
    expect(header.className).toContain('relative');
    expect(header.className).toContain('z-10');
    expect(header.className).toContain('border-b');
    // The close affordance is the shared pane-header icon button, so the
    // header measures the same as a chat pane's instead of taller.
    expect(getByTestId('agent-pane-close').className).toContain('h-5');
  });

  it('marks the header separator when the companion pane itself holds focus', async () => {
    const { ctx } = await setup([launchItem()]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    const { getByTestId, queryByTestId } = await renderAgent({ props: { ctx } });
    await tick();
    // Opening leaves focus on the source thread: no mark on the companion.
    expect(queryByTestId('pane-header-line')).toBeNull();

    focusPane('agent-main');
    await tick();
    expect(getByTestId('agent-pane-header')).toContainElement(getByTestId('pane-header-line'));

    focusPane('main');
    await tick();
    expect(queryByTestId('pane-header-line')).toBeNull();
  });
  it('preserves the mounted scope when the main thread row refreshes', async () => {
    const { pane, ctx } = await setup([
      launchItem(),
      makeItem({ id: 'child-tool', itemIndex: 1, threadId: THREAD_ID, parentId: 'launch-1', kind: 'tool_call', toolName: 'Bash', status: 'completed', summary: 'ls' }),
    ]);
    openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
    const rendered = await renderAgent({ props: { ctx } });
    const run = rendered.getByTestId('activity-run');
    run.setAttribute('data-preserved', 'yes');
    pane.replaceThread({ ...pane.thread!, title: 'Refreshed metadata' });
    await tick();
    expect(rendered.getByTestId('activity-run')).toBe(run);
    expect(run.getAttribute('data-preserved')).toBe('yes');
  });

  describe('item jumps', () => {
    function twoAgents(): Item[] {
      return [
        launchItem(),
        ...[1, 2, 3].map((i) =>
          makeItem({ id: `a-${i}`, turnIndex: 1, itemIndex: i, threadId: THREAD_ID, parentId: 'launch-1', summary: `alpha ${i}` }),
        ),
        launchItem({ id: 'launch-2', turnIndex: 2, itemIndex: 0, summary: 'Agent: second' }),
        ...[1, 2, 3].map((i) =>
          makeItem({ id: `b-${i}`, turnIndex: 2, itemIndex: i, threadId: THREAD_ID, parentId: 'launch-2', summary: `beta ${i}` }),
        ),
      ];
    }

    function jumps() {
      return getUiRenderTraceRecords()
        .filter((record) => record.label === 'timeline.jump')
        .map((record) => record.data);
    }

    beforeEach(() => {
      setUiRenderTraceEnabled(true);
      clearUiRenderTrace();
    });

    afterEach(() => {
      setUiRenderTraceEnabled(false);
      clearUiRenderTrace();
    });

    it('lands a jump that opens the pane on its hit', async () => {
      const { ctx } = await setup(twoAgents());
      openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
      agentStateForPane('main', THREAD_ID).openAtItem([{ itemId: 'launch-1', label: 'Explore' }], 'a-2');
      await renderAgent({ props: { ctx } });
      await waitFor(() => expect(jumps()).toEqual([
        expect.objectContaining({ itemId: 'a-2', outcome: 'issued', landedItemId: 'a-2' }),
      ]));
      expect(agentStateForPane('main', THREAD_ID).itemRequest).toBeNull();
      expect(getToasts()).toEqual([]);
    });

    it('runs a jump into another agent on that agent’s view', async () => {
      const { ctx } = await setup(twoAgents());
      openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
      const rendered = await renderAgent({ props: { ctx } });
      await waitFor(() => expect(rendered.getByTestId('agent-pane-timeline')).toHaveTextContent('alpha 3'));
      agentStateForPane('main', THREAD_ID).openAtItem([{ itemId: 'launch-2', label: 'Second' }], 'b-2');
      await waitFor(() => expect(jumps()).toEqual([
        expect.objectContaining({ itemId: 'b-2', outcome: 'issued', landedItemId: 'b-2' }),
      ]));
      expect(rendered.getByTestId('agent-pane-timeline')).toHaveTextContent('beta 2');
      expect(getToasts()).toEqual([]);
    });

    it('ends a jump into an agent with no rows with a notice', async () => {
      const { ctx } = await setup([launchItem()]);
      openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
      agentStateForPane('main', THREAD_ID).openAtItem([{ itemId: 'launch-1', label: 'Explore' }], 'gone');
      const rendered = await renderAgent({ props: { ctx } });
      await waitFor(() => expect(getToasts().map((toast) => [toast.type, toast.message])).toEqual([
        ['warning', 'Message is no longer in this thread'],
      ]));
      expect(rendered.getByTestId('agent-pane-empty')).toBeTruthy();
      expect(agentStateForPane('main', THREAD_ID).itemRequest).toBeNull();
    });

    it('mounts a fresh timeline on the new agent’s view when the scope moves', async () => {
      const { ctx } = await setup(twoAgents());
      openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
      const rendered = await renderAgent({ props: { ctx } });
      const timeline = rendered.getByTestId('agent-pane-timeline');
      await waitFor(() => expect(timeline).toHaveTextContent('alpha 3'));
      clearUiRenderTrace();
      agentStateForPane('main', THREAD_ID).setScope('launch-2', 'Second');
      await waitFor(() => expect(timeline).toHaveTextContent('beta 3'));
      // One timeline per view: the outgoing view's timeline unmounts with
      // it, and no timeline mounts on a view the scope has left or carries
      // its state from one agent to the next.
      const edges = getUiRenderTraceRecords()
        .filter((record) => record.label === 'timeline.restore.effectPre')
        .map((record) => {
          const data = record.data as { edgeTransition: string; newThreadId: string | null };
          return [data.edgeTransition, data.newThreadId];
        });
      expect(edges).toEqual([['unseen->thread', `main:${THREAD_ID}~agent:launch-2`]]);
    });

    it('saves an agent’s position from its own rows when the scope moves away', async () => {
      const { ctx } = await setup(twoAgents());
      openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
      const rendered = await renderAgent({ props: { ctx } });
      const timeline = rendered.getByTestId('agent-pane-timeline');
      await waitFor(() => expect(timeline).toHaveTextContent('alpha 3'));
      const scroller = rendered.getByTestId('message-timeline-scroll');
      let scrollTop = 350;
      Object.defineProperty(scroller, 'scrollHeight', { configurable: true, get: () => 1000 });
      Object.defineProperty(scroller, 'clientHeight', { configurable: true, get: () => 600 });
      Object.defineProperty(scroller, 'scrollTop', {
        configurable: true,
        get: () => scrollTop,
        set: (next: number) => { scrollTop = next; },
      });
      await fireEvent.wheel(scroller, { deltaY: -10 });
      await fireEvent.scroll(scroller);
      // The save under test is the one the outgoing timeline makes as it
      // unmounts, not the scroll handler's.
      clearThreadScrollSnapshotsForTest();
      agentStateForPane('main', THREAD_ID).setScope('launch-2', 'Second');
      await waitFor(() => expect(timeline).toHaveTextContent('beta 3'));
      const saved = getThreadScrollSnapshot(`main:${THREAD_ID}~agent:launch-1`);
      expect(saved?.kind).toBe('anchor');
      expect(saved?.kind === 'anchor' && saved.itemId).toMatch(/^(launch-1|a-\d)$/);
      agentStateForPane('main', THREAD_ID).setScope('launch-1', 'Explore');
      await waitFor(() => expect(timeline).toHaveTextContent('alpha 3'));
      expect(timeline).not.toHaveTextContent('beta');
    });

    it('mounts timeline, auto-fills earlier members on expand, and handles interior jumps for a collapsed agent scope run', async () => {
      await updateSetting('activityRunLiveDefault', 'collapsed');
      const launch = launchItem({ status: 'completed', isBackground: true });
      const child0 = makeItem({
        id: 'c-tool-0',
        threadId: THREAD_ID,
        parentId: 'launch-1',
        turnIndex: 0,
        itemIndex: 1,
        kind: 'tool_call',
        toolName: 'Read',
        status: 'completed',
        summary: 'Read alpha.ts',
      });
      const child1 = makeItem({
        id: 'c-tool-1',
        threadId: THREAD_ID,
        parentId: 'launch-1',
        turnIndex: 0,
        itemIndex: 2,
        kind: 'tool_call',
        toolName: 'Bash',
        status: 'completed',
        summary: 'Bash check',
      });
      const collapsedStub = {
        firstItemId: 'c-tool-0',
        lastItemId: 'c-tool-1',
        firstTurnIndex: 0,
        firstItemIndex: 1,
        lastTurnIndex: 0,
        lastItemIndex: 2,
        memberCount: 2,
        loadedFirstItemId: 'c-tool-1',
        loadedLastItemId: 'c-tool-1',
        unshippedBefore: 1,
        unshippedAfter: 0,
        unshippedDigest: '0000000000000000',
        unshippedGroups: [
          { kind: 'tool_call', toolName: 'Read', mcp: '', rows: 1 },
        ],
        unshippedPairedLaunchIds: [],
        shippedSupersededLaunchIds: [],
        unshippedFailed: false,
        runningBefore: null,
        runningAfter: null,
      };
      const { ctx } = await setup([launch]);
      setBindingMock('SyncThreadWindow', async (_tid: string, req: { selection?: { scopeRootId?: string } }) => {
        if (req?.selection?.scopeRootId === 'launch-1') {
          return {
            status: 'stale',
            epoch: 1,
            rev: 1,
            generation: 'g1',
            scope: { root: launch, lifecycle: launch },
            page: {
              items: [child1],
              oldestCursor: { turnIndex: 0, itemIndex: 1, itemId: 'c-tool-0' },
              newestCursor: { turnIndex: 0, itemIndex: 2, itemId: 'c-tool-1' },
              oldestTurnIndex: 0,
              newestTurnIndex: 0,
              hasMore: false,
              hasMoreOlder: false,
              hasMoreNewer: false,
              runs: [collapsedStub],
              scope: { root: launch, lifecycle: launch },
            },
          };
        }
        return { status: 'fresh', epoch: 1, rev: 1, generation: 'g1' };
      });
      setBindingMock('GetThreadItem', async (_tid: string, id: string) => (id === 'c-tool-1' ? child1 : child0));
      setBindingMock('ListActivityRunMembers', async () => ({
        items: [child0],
        stub: {
          ...collapsedStub,
          loadedFirstItemId: 'c-tool-0',
          loadedLastItemId: 'c-tool-1',
          unshippedBefore: 0,
          unshippedGroups: [],
        },
      }));

      openAgentCompanion('main', THREAD_ID, 'launch-1', 'Explore');
      const rendered = await renderAgent({ props: { ctx } });

      // Must mount MessageTimeline with the collapsed run header, NOT "No output yet."
      expect(rendered.queryByTestId('agent-pane-empty')).toBeNull();
      const header = await rendered.findByTestId('activity-run-header');
      expect(header).toBeTruthy();

      // Expand the run and verify earlier member auto-fills cleanly.
      await fireEvent.click(header);
      await waitFor(() => expect(rendered.getByTestId('agent-pane-timeline')).toHaveTextContent('Read alpha.ts'));

      // Jump to an interior child in that run without triggering "Message is no longer in this thread".
      setUiRenderTraceEnabled(true);
      clearUiRenderTrace();
      agentStateForPane('main', THREAD_ID).openAtItem([{ itemId: 'launch-1', label: 'Explore' }], 'c-tool-0');
      await waitFor(() => expect(jumps()).toEqual([
        expect.objectContaining({ itemId: 'c-tool-0', outcome: 'issued', landedItemId: 'c-tool-0' }),
      ]));
      expect(getToasts()).toEqual([]);
    });
  });
});
