import { PROTOCOL_VERSION } from '../../../generated/transportConstants';
import { tick } from 'svelte';
import { describe, expect, it, vi } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import { flushMicrotasks } from '../../../../test/helpers/threadPane';

import EnvPicker from './EnvPicker.svelte';
import { createThreadPane } from '../../../stores/thread.svelte';
import type { Project, Thread } from '../../../types/models';
import {
  getBindingMock,
  setBindingMock,
} from '../../../../test/mocks/bindings-app';
import { buildPane as buildRegisteredPane, makeThread as makeBaseThread } from '../../../../test/helpers/chat';
import { idleWorkspaceActivity, makeWorkspaceLock } from '../../../../test/helpers/workspaceLock';
import { emitWailsEvent } from '../../../../test/mocks/wailsio-runtime';
import { stageBackend, resetStagedBackends, REMOTE_BACKEND_UUID } from '../../../../test/helpers/backends';
import { setBackendIdentityFromBootstrap } from '../../../transport/backendIdentity';
import { backendById } from '../../../transport/backends';
import { noteThread } from '../../../transport/entityIndex';
import { HOME_BACKEND } from '../../../transport/backendKey';
import { registerPaneForTest } from '../../../stores/panes.svelte';
import { withEmptyDraftCleanup } from '../../../stores/emptyDraftCleanup';

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    workspacePath: '/repo',
    projectPath: '/repo',
    model: 'm',
    ...overrides,
  });
}

// Real-thread panes in this suite sit in the project root; the placeholder
// helper parks its composer in the worktree being removed.
const WS = { projectId: 'project-1', workspacePath: '/repo' };
const PROJECT_ROOT = { projectId: 'project-1', workspacePath: '' };
const WT_WS = { projectId: 'project-1', workspacePath: '/tmp/wt-feature' };

// What RemoveOtherWorktree answers: the caller's workspace after the removal
// and the thread rows it moved to the project root.
function removal(reattached: Thread[] = []) {
  return { workspace: { workspacePath: '/repo', worktreePath: '', branch: 'main' }, reattached };
}

function cleanStatus(overrides: Record<string, unknown> = {}) {
  return {
    path: '/tmp/wt-feature',
    branch: 'feat',
    dirty: false,
    uncommittedCount: 0,
    unpushedCommits: 0,
    orphanCommits: 0,
    hasUpstream: true,
    attachedThreads: 0,
    terminals: 0,
    ...overrides,
  };
}

function makeProject(overrides: Partial<Project> = {}): Project {
  return {
    id: 'project-1',
    path: '/repo',
    name: 'Repo',
    sortPosition: 0,
    createdAt: 0,
    updatedAt: 0,
    archived: false,
    ...overrides,
  };
}

async function buildPane(thread: Thread) {
  setBindingMock('ListLiveBackgroundTasks', async () => []);
  setBindingMock('ListThreadWakes', async () => ({ rows: [], moreReminders: 0 }));
  setBindingMock('ListThreadAgentRows', async () => ({ rows: [], hidden: false }));
  setBindingMock('ListThreadPastAgentRows', async () => ({ rows: [], total: 0 }));
  setBindingMock('GetWorkspaceActivity', async () => idleWorkspaceActivity());
  return buildRegisteredPane(thread);
}

function buildPlaceholderPane(paneId?: string, workspacePath = '/tmp/wt-feature', branch = 'feat') {
  const pane = createThreadPane(paneId ? { paneId } : undefined);
  pane.startDraftPlaceholder(makeProject(), 'chat', {
    provider: 'claude',
    model: 'm',
    workspacePath,
    branch,
  });
  if (paneId) registerPaneForTest(paneId, pane);
  return pane;
}

describe('<EnvPicker>', () => {

  it.each([
    { name: 'labels the trigger Base at the project root', workspacePath: '/repo', label: /Base/, icon: 'folder' },
    { name: 'labels the trigger with the worktree basename when off-root', workspacePath: '/tmp/wt-feature', label: /wt-feature/, icon: 'folder-git-2' },
  ])('$name', async ({ workspacePath, label, icon }) => {
    const pane = await buildPane(makeFixtureThread({ workspacePath, projectPath: '/repo' }));
    const { getByTestId } = render(EnvPicker, { props: { pane, workspaceLock: makeWorkspaceLock() } });
    const trigger = getByTestId('env-picker-trigger');
    expect(trigger.textContent ?? '').toMatch(label);
    expect(trigger).toHaveAttribute('data-trigger-icon', icon);
  });

  it('lists worktrees on open and switches via UpdateThreadWorkspace', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
    ]);
    setBindingMock('UpdateThreadWorkspace', async () =>
      makeFixtureThread({ workspacePath: '/tmp/wt-feature' }),
    );
    const { getByTestId, findByRole } = render(EnvPicker, { props: { pane, workspaceLock: makeWorkspaceLock() } });
    await fireEvent.click(getByTestId('env-picker-trigger'));

    const wtRow = await findByRole('menuitem', { name: /wt-feature/ });
    await fireEvent.click(wtRow);
    await Promise.resolve();
    await Promise.resolve();

    await waitFor(() => {
      const call = getBindingMock('UpdateThreadWorkspace')?.mock.calls[0];
      expect(call).toEqual(['thread-1', '/tmp/wt-feature']);
    });
  });

  it.each(['an existing worktree', 'New Worktree'])(
    'waits for an empty-draft delete before choosing %s, then applies it to the placeholder',
    async (choice) => {
      const pane = await buildPane(makeFixtureThread({ id: 'emptied', isDraft: true, workspacePath: '/repo', projectPath: '/repo' }));
      setBindingMock('GitListWorktrees', async () => [
        { path: '/repo', branch: 'main', head: 'abc' },
        { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
      ]);
      const update = setBindingMock('UpdateThreadWorkspace', async () => makeFixtureThread({ workspacePath: '/tmp/wt-feature' }));
      const create = setBindingMock('CreateThread', async (options: Record<string, unknown>) =>
        makeFixtureThread({ id: 'replacement', isDraft: true, workspacePath: String(options.workspaceOverride ?? '/repo') }));
      let answer!: () => void;
      const answered = new Promise<void>((resolve) => { answer = resolve; });
      const cleanup = withEmptyDraftCleanup('emptied', async () => { await answered; return true; }, async () => {
        pane.dematerializeEmptyDraftThread();
      });
      const { getByTestId, findByRole } = render(EnvPicker, { props: { pane, workspaceLock: makeWorkspaceLock() } });
      await fireEvent.click(getByTestId('env-picker-trigger'));
      await fireEvent.click(await findByRole('menuitem', { name: choice === 'New Worktree' ? /New Worktree/ : /wt-feature/ }));
      await flushMicrotasks();
      expect(update).not.toHaveBeenCalled();
      expect(create).not.toHaveBeenCalled();
      answer();
      await cleanup;

      // A placeholder materializes for a workspace choice; nothing names the deleted row.
      await waitFor(() => expect(pane.threadId).toBe('replacement'));
      expect(update).not.toHaveBeenCalled();
      if (choice !== 'New Worktree') expect(create).toHaveBeenCalledWith(expect.objectContaining({ workspaceOverride: '/tmp/wt-feature' }));
    },
  );

  it('shows the branch beside a worktree only when it differs from the directory name', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/feat', branch: 'feat', head: 'def' },
      { path: '/tmp/renamed', branch: 'other', head: 'ghi' },
    ]);
    const { getByTestId, findByRole } = render(EnvPicker, { props: { pane, workspaceLock: makeWorkspaceLock() } });
    await fireEvent.click(getByTestId('env-picker-trigger'));

    const sameRow = await findByRole('menuitem', { name: /^feat/ });
    expect(sameRow.textContent).not.toContain('·');
    expect(sameRow.querySelector('.lucide-git-branch')).toBeNull();
    const renamedRow = await findByRole('menuitem', { name: /renamed/ });
    expect(renamedRow.textContent?.replace(/\s+/g, ' ')).toContain('other · renamed');
    expect(renamedRow.querySelector('.lucide-git-branch')).not.toBeNull();
  });

  it('tells worktrees in same-named directories apart by their parent directory', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/data/wt/develop', branch: '', head: 'def' },
      { path: '/tmp/scratchpad/develop', branch: '', head: 'ghi' },
      { path: '/tmp/unique', branch: 'unique', head: 'jkl' },
    ]);
    setBindingMock('GitWorktreeStatus', async () => cleanStatus({ path: '/data/wt/develop', branch: '' }));
    const { getByTestId, findByRole, findByLabelText, findByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));

    // Detached rows lead with their commit; the directory label follows.
    await findByRole('menuitem', { name: /^detached at def · wt\/develop/ });
    await findByRole('menuitem', { name: /^detached at ghi · scratchpad\/develop/ });
    await findByRole('menuitem', { name: /^unique/ });

    await fireEvent.click(await findByLabelText('Remove worktree wt/develop'));
    const confirmRow = await findByTestId('env-picker-confirm-row');
    expect(confirmRow.textContent ?? '').toMatch(/Remove\s*detached at def\s*·\s*wt\/develop\?/);
  });

  it('marks a worktree whose directory is gone, refuses to enter it and still removes it', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/gone', branch: '', head: 'def', missing: true },
    ]);
    setBindingMock('GitWorktreeStatus', async () =>
      cleanStatus({ path: '/tmp/gone', branch: '', hasUpstream: false, missing: true }));
    setBindingMock('UpdateThreadWorkspace', async () => makeFixtureThread({ workspacePath: '/tmp/gone' }));
    setBindingMock('RemoveOtherWorktree', async () => removal());
    const { getByTestId, findByRole, findByLabelText, findByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));

    const row = await findByRole('menuitem', { name: /gone/ });
    expect(row.textContent ?? '').toContain('missing');
    expect(row).toHaveAttribute('aria-disabled', 'true');
    expect(row).toHaveAttribute('title', expect.stringMatching(/folder no longer exists/));
    await fireEvent.click(row);
    expect(getBindingMock('UpdateThreadWorkspace')?.mock.calls ?? []).toHaveLength(0);

    const trash = await findByLabelText('Remove worktree gone');
    expect(trash).not.toBeDisabled();
    await fireEvent.click(trash);
    expect((await findByTestId('env-picker-confirm-missing')).textContent ?? '').toMatch(/folder is already gone/);
    await fireEvent.click(await findByTestId('env-picker-confirm-remove'));
    await waitFor(() => {
      expect(getBindingMock('RemoveOtherWorktree')?.mock.calls[0]).toEqual([WS, '/tmp/gone', false]);
    });
  });

  it('stages a new worktree without switching immediately', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [{ path: '/repo', branch: 'main', head: 'abc' }]);

    const { getByTestId, findByRole } = render(EnvPicker, { props: { pane, workspaceLock: makeWorkspaceLock() } });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    const row = await findByRole('menuitem', { name: /New Worktree/ });
    await fireEvent.click(row);

    expect(getByTestId('env-picker-trigger').textContent ?? '').toMatch(/New Worktree/);
    expect(getByTestId('env-picker-trigger')).toHaveAttribute('data-trigger-icon', 'folder-git-2');
    expect(getBindingMock('UpdateThreadWorkspace')).toBeUndefined();
  });

  it('materializes a placeholder when New Worktree is selected', async () => {
    const pane = buildPlaceholderPane(undefined, '/repo', 'main');
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
    ]);
    const create = setBindingMock('CreateThread', async () =>
      makeFixtureThread({ id: 'draft-row', isDraft: true, workspacePath: '/repo', branch: 'main' }),
    );

    const { getByTestId, findByRole } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    await fireEvent.click(await findByRole('menuitem', { name: /New Worktree/ }));

    await waitFor(() => {
      expect(create).toHaveBeenCalledTimes(1);
      expect(pane.threadId).toBe('draft-row');
      expect(getByTestId('env-picker-trigger').textContent ?? '').toMatch(/New Worktree/);
    });
  });

  it('materializes a placeholder directly in the selected existing worktree', async () => {
    const pane = buildPlaceholderPane(undefined, '/repo', 'main');
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
    ]);
    const create = setBindingMock('CreateThread', async (options: Record<string, unknown>) =>
      makeFixtureThread({
        id: 'draft-row',
        isDraft: true,
        workspacePath: String(options.workspaceOverride),
        worktreePath: String(options.worktreePath),
        branch: String(options.branch),
      }),
    );

    const { getByTestId, findByRole } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    await fireEvent.click(await findByRole('menuitem', { name: /wt-feature/ }));

    await waitFor(() => {
      expect(create).toHaveBeenCalledTimes(1);
      expect(pane.threadId).toBe('draft-row');
      expect(pane.thread?.workspacePath).toBe('/tmp/wt-feature');
      expect(pane.thread?.worktreePath).toBe('/tmp/wt-feature');
      expect(pane.thread?.branch).toBe('feat');
    });
    expect(getBindingMock('UpdateThreadWorkspace')).toBeUndefined();
  });

  it('disables workspace changes while the agent is responding', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    const workspaceLock = makeWorkspaceLock({
      locked: true,
      reason: 'Workspace changes are unavailable while the agent is responding.',
      threadLocked: true,
      threadReason: 'Workspace changes are unavailable while the agent is responding.',
    });
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
    ]);
    setBindingMock('UpdateThreadWorkspace', async () =>
      makeFixtureThread({ workspacePath: '/tmp/wt-feature' }),
    );

    const { getByTestId, findByRole } = render(EnvPicker, { props: { pane, workspaceLock } });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    const newWorktreeRow = await findByRole('menuitem', { name: /New Worktree/ });
    expect(newWorktreeRow).toHaveAttribute('aria-disabled', 'true');
    const wtRow = await findByRole('menuitem', { name: /wt-feature/ });
    expect(wtRow).toHaveAttribute('aria-disabled', 'true');
    expect(wtRow).toHaveAttribute('title', expect.stringMatching(/agent is responding/));

    await fireEvent.click(wtRow);
    await fireEvent.click(newWorktreeRow);

    expect(getBindingMock('UpdateThreadWorkspace')).not.toHaveBeenCalled();
    expect(getByTestId('env-picker-trigger').textContent ?? '').toMatch(/Base/);
  });

  // The rows move THIS thread; they must not be pinned by a sibling thread
  // responding in the same directory (the directory view is what Remove
  // Worktree reads).
  it('keeps the rows live when only the DIRECTORY is busy with a sibling thread', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    const workspaceLock = makeWorkspaceLock({
      locked: true,
      reason: 'Workspace changes are unavailable while the agent is responding.',
    });
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
    ]);
    const update = setBindingMock('UpdateThreadWorkspace', async () =>
      makeFixtureThread({ workspacePath: '/tmp/wt-feature', worktreePath: '/tmp/wt-feature', branch: 'feat' }),
    );

    const { getByTestId, findByRole } = render(EnvPicker, { props: { pane, workspaceLock } });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    const newWorktreeRow = await findByRole('menuitem', { name: /New Worktree/ });
    expect(newWorktreeRow).not.toHaveAttribute('aria-disabled', 'true');
    const wtRow = await findByRole('menuitem', { name: /wt-feature/ });
    expect(wtRow).not.toHaveAttribute('aria-disabled', 'true');
    expect(wtRow).not.toHaveAttribute('title');

    await fireEvent.click(wtRow);
    await waitFor(() => {
      expect(update).toHaveBeenCalledWith('thread-1', '/tmp/wt-feature');
    });
  });

  it('opens an inline confirm strip and removes a clean worktree', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
    ]);
    setBindingMock('GitWorktreeStatus', async () => ({
      path: '/tmp/wt-feature',
      branch: 'feat',
      dirty: false,
      uncommittedCount: 0,
      unpushedCommits: 0,
      hasUpstream: true,
      attachedThreads: 0,
    }));
    setBindingMock('RemoveOtherWorktree', async () => removal());

    const { getByTestId, findByLabelText, findByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));

    const trash = await findByLabelText(/Remove worktree wt-feature/);
    await fireEvent.click(trash);

    const confirmRow = await findByTestId('env-picker-confirm-row');
    expect(confirmRow.textContent ?? '').toMatch(/Remove\s*feat\s*·\s*wt-feature/);

    const removeBtn = await findByTestId('env-picker-confirm-remove');
    await fireEvent.click(removeBtn);

    await waitFor(() => {
      const call = getBindingMock('RemoveOtherWorktree')?.mock.calls[0];
      expect(call).toEqual([WS, '/tmp/wt-feature', false]);
    });
  });

  it('disables removal when an attached thread is running', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      {
        path: '/tmp/wt-feature',
        branch: 'feat',
        head: 'def',
        deleteBlocked: true,
      },
    ]);

    const { getByTestId, findByLabelText, findByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));

    const trash = await findByLabelText(/Remove worktree wt-feature/);
    expect(trash).toBeDisabled();
    expect(trash).toHaveAttribute('title', expect.stringMatching(/attached thread is running/));
    // The affordance flips from a trash icon to the running-dot so a
    // blocked row can't be misread as deletable at a glance.
    await findByTestId('env-picker-busy-wt-feature');
    await fireEvent.click(trash);

    expect(getBindingMock('GitWorktreeStatus')).toBeUndefined();
    expect(getBindingMock('RemoveOtherWorktree')).toBeUndefined();
  });

  it('re-fetches deleteBlocked when a turn starts while the popover is open', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    let blocked = false;
    setBindingMock('GitListWorktrees', async () => [
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def', deleteBlocked: blocked },
    ]);

    const { getByTestId, findByLabelText, findByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    const trash = await findByLabelText(/Remove worktree wt-feature/);
    expect(trash).not.toBeDisabled();

    // A sibling thread starts a turn in that worktree while the popover
    // is still open — the list must refresh in place, not go stale.
    blocked = true;
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    try {
      emitWailsEvent('provider:turn_started', {
        threadId: 'thread-sibling',
        turnId: 'turn-1',
        turnIndex: 0,
      });
      await vi.advanceTimersByTimeAsync(300);
    } finally {
      vi.useRealTimers();
    }
    expect(getBindingMock('GitListWorktrees')!.mock.calls.length).toBeGreaterThan(1);
    await findByTestId('env-picker-busy-wt-feature');
    expect(await findByLabelText(/Remove worktree wt-feature/)).toBeDisabled();
  });

  it('still allows removing an idle worktree while this pane is busy', async () => {
    // The workspace lock only blocks moving THIS thread (switch / new
    // worktree); removal is gated per-worktree via deleteBlocked. A pane
    // mid-turn can clean up worktrees no running thread occupies.
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    const workspaceLock = makeWorkspaceLock({
      locked: true,
      reason: 'Workspace changes are unavailable while the agent is responding.',
    });
    setBindingMock('GitListWorktrees', async () => [
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def', deleteBlocked: false },
    ]);
    setBindingMock('GitWorktreeStatus', async () => ({
      path: '/tmp/wt-feature',
      branch: 'feat',
      dirty: false,
      uncommittedCount: 0,
      unpushedCommits: 0,
      hasUpstream: true,
      attachedThreads: 0,
    }));
    setBindingMock('RemoveOtherWorktree', async () => removal());

    const { getByTestId, findByLabelText, findByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));

    const trash = await findByLabelText(/Remove worktree wt-feature/);
    expect(trash).not.toBeDisabled();
    await fireEvent.click(trash);

    const removeButton = await findByTestId('env-picker-confirm-remove');
    await waitFor(() => expect(removeButton).not.toBeDisabled());
    await fireEvent.click(removeButton);

    await waitFor(() => {
      expect(getBindingMock('RemoveOtherWorktree')).toHaveBeenCalledWith(
        WS,
        '/tmp/wt-feature',
        false,
      );
    });
  });

  it('keeps the confirm strip open with the trimmed error when the backend refuses', async () => {
    // deleteBlocked is fetched at picker-open; an occupant's turn can start
    // after that, so the authoritative backend refusal must surface in the
    // strip (final `: `-segment only, per userFacingError) instead of
    // silently closing it.
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def', deleteBlocked: false },
    ]);
    setBindingMock('GitWorktreeStatus', async () => ({
      path: '/tmp/wt-feature',
      branch: 'feat',
      dirty: false,
      uncommittedCount: 0,
      unpushedCommits: 0,
      hasUpstream: true,
      attachedThreads: 1,
    }));
    setBindingMock('RemoveOtherWorktree', async () => {
      throw new Error(
        'worktree /tmp/wt-feature in use by thread thread-2: cannot remove worktree while turn 0 is active',
      );
    });

    const { getByTestId, findByLabelText, findByTestId, findByText } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    await fireEvent.click(await findByLabelText(/Remove worktree wt-feature/));
    const removeButton = await findByTestId('env-picker-confirm-remove');
    await waitFor(() => expect(removeButton).not.toBeDisabled());
    await fireEvent.click(removeButton);

    await findByText(/Cannot remove worktree while turn 0 is active/);
    // Strip stays open and re-armable after the refusal.
    const retryButton = await findByTestId('env-picker-confirm-remove');
    expect(retryButton).not.toBeDisabled();
  });

  it('removes worktrees for placeholders and updates placeholder workspace state', async () => {
    const pane = buildPlaceholderPane();
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
    ]);
    setBindingMock('GitWorktreeStatus', async () => ({
      path: '/tmp/wt-feature',
      branch: 'feat',
      dirty: false,
      uncommittedCount: 0,
      unpushedCommits: 0,
      hasUpstream: true,
      attachedThreads: 0,
    }));
    const remove = setBindingMock('RemoveOtherWorktree', async () => removal());
    setBindingMock('CreateThread', async () => {
      throw new Error('CreateThread must not run for placeholder worktree removal');
    });

    const { getByTestId, findByLabelText, findByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));

    const trash = await findByLabelText(/Remove worktree wt-feature/);
    await fireEvent.click(trash);
    const removeBtn = await findByTestId('env-picker-confirm-remove');
    await fireEvent.click(removeBtn);

    await waitFor(() => {
      expect(remove.mock.calls[0]).toEqual([WT_WS, '/tmp/wt-feature', false]);
      expect(pane.threadId).toBeNull();
      expect(pane.thread?.workspacePath).toBe('/repo');
      expect(pane.thread?.worktreePath).toBe('');
      expect(pane.thread?.branch).toBe('main');
    });
    expect(getBindingMock('CreateThread')).not.toHaveBeenCalled();
  });

  it('applies the moved rows from the reply to every pane showing them', async () => {
    const acting = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    const onWorktree = makeFixtureThread({
      id: 'thread-on-worktree',
      workspacePath: '/tmp/wt-feature',
      worktreePath: '/tmp/wt-feature',
      projectPath: '/repo',
      branch: 'feat',
    });
    const sibling = await buildRegisteredPane(onWorktree, [], 'pane-1');
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
    ]);
    setBindingMock('GitWorktreeStatus', async () => cleanStatus({ attachedThreads: 1 }));
    setBindingMock('RemoveOtherWorktree', async () =>
      removal([{ ...onWorktree, workspacePath: '/repo', worktreePath: '', branch: 'main' }]),
    );

    const { getByTestId, findByLabelText, findByTestId } = render(EnvPicker, {
      props: { pane: acting, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    await fireEvent.click(await findByLabelText(/Remove worktree wt-feature/));
    await fireEvent.click(await findByTestId('env-picker-confirm-remove'));

    // No thread:updated frame is delivered here: the reply alone moves it.
    await waitFor(() => {
      expect(sibling.thread?.workspacePath).toBe('/repo');
      expect(sibling.thread?.worktreePath).toBe('');
      expect(sibling.thread?.branch).toBe('main');
    });
  });

  it('says how many terminals the removal closes', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
      { path: '/tmp/wt-quiet', branch: 'quiet', head: 'ghi' },
    ]);
    setBindingMock('GitWorktreeStatus', async (_ws: unknown, path: string) =>
      cleanStatus({ path, terminals: path === '/tmp/wt-feature' ? 2 : 0 }),
    );

    const { getByTestId, findByLabelText, findByTestId, queryByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    await fireEvent.click(await findByLabelText(/Remove worktree wt-feature/));
    const note = await findByTestId('env-picker-confirm-terminals');
    expect(note.textContent?.trim()).toBe('2 terminals will close.');

    await fireEvent.click(getByTestId('env-picker-confirm-row').querySelector('button')!);
    await fireEvent.click(await findByLabelText(/Remove worktree wt-quiet/));
    await findByTestId('env-picker-confirm-remove');
    await waitFor(() => expect(queryByTestId('env-picker-confirm-terminals')).toBeNull());
  });

  it('shows why the worktree list is empty until a read succeeds', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    let failing = true;
    setBindingMock('GitListWorktrees', async () => {
      if (failing) throw new Error('list worktrees: git exited 128: fatal: not a git repository');
      return [{ path: '/tmp/wt-feature', branch: 'feat', head: 'def' }];
    });

    const { getByTestId, findByTestId, findByLabelText, queryByTestId, queryByLabelText } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    const error = await findByTestId('env-picker-list-error');
    expect(error.textContent ?? '').toMatch(/Could not list worktrees/);
    expect(error.textContent ?? '').toMatch(/not a git repository/i);
    expect(queryByLabelText(/Remove worktree wt-feature/)).toBeNull();

    failing = false;
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    try {
      emitWailsEvent('provider:turn_completed', { threadId: 'thread-sibling', turnId: 'turn-1', turnIndex: 0 });
      await vi.advanceTimersByTimeAsync(300);
    } finally {
      vi.useRealTimers();
    }
    await findByLabelText(/Remove worktree wt-feature/);
    expect(queryByTestId('env-picker-list-error')).toBeNull();
  });

  // The pane's own worktree is gone from git before the removal answers, and
  // its row moves only with the answer. A turn event in that window must not
  // list from the deleted path and replace the rows with an error.
  it('holds list refreshes while a removal of its own worktree is in flight', async () => {
    const onWorktree = makeFixtureThread({
      workspacePath: '/tmp/wt-feature',
      worktreePath: '/tmp/wt-feature',
      projectPath: '/repo',
      branch: 'feat',
    });
    const pane = await buildPane(onWorktree);
    let gitRemoved = false;
    setBindingMock('GitListWorktrees', async (ws: { workspacePath: string }) => {
      if (gitRemoved && ws.workspacePath === '/tmp/wt-feature') {
        throw new Error('resolve workspace: "/tmp/wt-feature" is not a workspace of project /repo');
      }
      return gitRemoved
        ? [{ path: '/repo', branch: 'main', head: 'abc' }, { path: '/tmp/wt-other', branch: 'other', head: 'ghi' }]
        : [{ path: '/repo', branch: 'main', head: 'abc' }, { path: '/tmp/wt-feature', branch: 'feat', head: 'def' }];
    });
    setBindingMock('GitWorktreeStatus', async () => cleanStatus({ attachedThreads: 1 }));
    let answer!: () => void;
    setBindingMock('RemoveOtherWorktree', () => {
      gitRemoved = true;
      return new Promise((resolve) => {
        answer = () => resolve(removal([{ ...onWorktree, workspacePath: '/repo', worktreePath: '', branch: 'main' }]));
      });
    });

    const { getByTestId, findByLabelText, findByTestId, queryByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    await fireEvent.click(await findByLabelText(/Remove worktree wt-feature/));
    await fireEvent.click(await findByTestId('env-picker-confirm-remove'));
    await waitFor(() => expect(getBindingMock('RemoveOtherWorktree')).toHaveBeenCalled());
    const listCalls = getBindingMock('GitListWorktrees')!.mock.calls.length;

    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    try {
      emitWailsEvent('provider:turn_completed', { threadId: 'thread-sibling', turnId: 'turn-1', turnIndex: 0 });
      await vi.advanceTimersByTimeAsync(600);
    } finally {
      vi.useRealTimers();
    }
    expect(queryByTestId('env-picker-list-error')).toBeNull();
    expect(getBindingMock('GitListWorktrees')!.mock.calls.length).toBe(listCalls);
    expect(getByTestId('env-picker-confirm-row').textContent ?? '').toMatch(/Removing/);

    answer();
    await findByLabelText(/Remove worktree wt-other/);
    expect(queryByTestId('env-picker-list-error')).toBeNull();
    const calls = getBindingMock('GitListWorktrees')!.mock.calls;
    expect(calls[calls.length - 1][0]).toEqual(PROJECT_ROOT);
  });

  // The removal answered, but this pane's row has not caught up: it still
  // names the deleted worktree. The refresh after the removal must not read
  // the list through that path.
  it('lists from the project root after removing its own worktree before its row moves', async () => {
    const onWorktree = makeFixtureThread({
      workspacePath: '/tmp/wt-feature',
      worktreePath: '/tmp/wt-feature',
      projectPath: '/repo',
      branch: 'feat',
    });
    const pane = await buildPane(onWorktree);
    let gitRemoved = false;
    setBindingMock('GitListWorktrees', async (ws: { workspacePath: string }) => {
      if (gitRemoved && ws.workspacePath === '/tmp/wt-feature') {
        throw new Error('resolve workspace: "/tmp/wt-feature" is not a workspace of project /repo');
      }
      return gitRemoved
        ? [{ path: '/repo', branch: 'main', head: 'abc' }, { path: '/tmp/wt-other', branch: 'other', head: 'ghi' }]
        : [{ path: '/repo', branch: 'main', head: 'abc' }, { path: '/tmp/wt-feature', branch: 'feat', head: 'def' }];
    });
    setBindingMock('GitWorktreeStatus', async () => cleanStatus({ attachedThreads: 1 }));
    setBindingMock('RemoveOtherWorktree', async () => {
      gitRemoved = true;
      return removal();
    });

    const { getByTestId, findByLabelText, findByTestId, queryByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    await fireEvent.click(await findByLabelText(/Remove worktree wt-feature/));
    await fireEvent.click(await findByTestId('env-picker-confirm-remove'));

    await findByLabelText(/Remove worktree wt-other/);
    expect(pane.thread?.workspacePath).toBe('/tmp/wt-feature');
    expect(queryByTestId('env-picker-list-error')).toBeNull();
  });

  // A list read already running when the removal starts describes the tree
  // before it; its answer is dropped, whether it lands before or after the
  // removal's, and the post-removal read replaces it.
  for (const readAnswers of ['before', 'after'] as const) {
    it(`drops a list read in flight across a removal that answers ${readAnswers} it`, async () => {
      const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
      let gitRemoved = false;
      let releaseSlowRead: (() => void) | null = null;
      setBindingMock('GitListWorktrees', async () => {
        if (gitRemoved) return [{ path: '/tmp/wt-other', branch: 'other', head: 'ghi' }];
        if (getBindingMock('GitListWorktrees')!.mock.calls.length > 1) {
          await new Promise<void>((resolve) => { releaseSlowRead = resolve; });
          throw new Error('list worktrees: git exited 128: fatal: index.lock exists');
        }
        return [{ path: '/tmp/wt-feature', branch: 'feat', head: 'def' }];
      });
      setBindingMock('GitWorktreeStatus', async () => cleanStatus());
      let answer!: () => void;
      setBindingMock('RemoveOtherWorktree', () => new Promise((resolve) => {
        answer = () => { gitRemoved = true; resolve(removal()); };
      }));

      const { getByTestId, findByLabelText, findByTestId, queryByTestId } = render(EnvPicker, {
        props: { pane, workspaceLock: makeWorkspaceLock() },
      });
      await fireEvent.click(getByTestId('env-picker-trigger'));
      await fireEvent.click(await findByLabelText(/Remove worktree wt-feature/));
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
      try {
        emitWailsEvent('provider:turn_started', { threadId: 'thread-sibling', turnId: 'turn-1', turnIndex: 0 });
        await vi.advanceTimersByTimeAsync(300);
      } finally {
        vi.useRealTimers();
      }
      expect(releaseSlowRead).not.toBeNull();
      await fireEvent.click(await findByTestId('env-picker-confirm-remove'));
      await waitFor(() => expect(getBindingMock('RemoveOtherWorktree')).toHaveBeenCalled());

      if (readAnswers === 'before') {
        releaseSlowRead!();
        await flushMicrotasks();
        await tick();
        expect(queryByTestId('env-picker-list-error')).toBeNull();
        expect(getByTestId('env-picker-confirm-row').textContent ?? '').toMatch(/Removing/);
        answer();
      } else {
        answer();
        await findByLabelText(/Remove worktree wt-other/);
        releaseSlowRead!();
        await flushMicrotasks();
        await tick();
      }
      await findByLabelText(/Remove worktree wt-other/);
      expect(queryByTestId('env-picker-list-error')).toBeNull();
    });
  }

  // A refused removal keeps its error in the strip and still runs the list
  // read it held back.
  it('runs a held list refresh after a refused removal', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    let busy = false;
    setBindingMock('GitListWorktrees', async () => [
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
      { path: '/tmp/wt-other', branch: 'other', head: 'ghi', deleteBlocked: busy },
    ]);
    setBindingMock('GitWorktreeStatus', async () => cleanStatus());
    let refuse!: () => void;
    setBindingMock('RemoveOtherWorktree', () => new Promise((_resolve, reject) => {
      refuse = () => reject(new Error('worktree /tmp/wt-feature occupancy changed during removal; retry'));
    }));

    const { getByTestId, findByLabelText, findByTestId, findByText } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    expect(await findByLabelText(/Remove worktree wt-other/)).not.toBeDisabled();
    await fireEvent.click(await findByLabelText(/Remove worktree wt-feature/));
    await fireEvent.click(await findByTestId('env-picker-confirm-remove'));
    await waitFor(() => expect(getBindingMock('RemoveOtherWorktree')).toHaveBeenCalled());
    const listCalls = getBindingMock('GitListWorktrees')!.mock.calls.length;

    busy = true;
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    try {
      emitWailsEvent('provider:turn_started', { threadId: 'thread-sibling', turnId: 'turn-1', turnIndex: 0 });
      await vi.advanceTimersByTimeAsync(600);
      expect(getBindingMock('GitListWorktrees')!.mock.calls.length).toBe(listCalls);

      refuse();
      await vi.advanceTimersByTimeAsync(300);
    } finally {
      vi.useRealTimers();
    }
    await findByText(/occupancy changed during removal; retry/);
    await waitFor(() => expect(getByTestId('env-picker-busy-wt-other')).toBeTruthy());
    expect(getByTestId('env-picker-confirm-row').textContent ?? '').toMatch(/occupancy changed/);
  });

  it('ignores a stale placeholder worktree removal response after the placeholder is replaced', async () => {
    const pane = buildPlaceholderPane();
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
    ]);
    setBindingMock('GitWorktreeStatus', async () => ({
      path: '/tmp/wt-feature',
      branch: 'feat',
      dirty: false,
      uncommittedCount: 0,
      unpushedCommits: 0,
      hasUpstream: true,
      attachedThreads: 0,
    }));
    let resolveRemove: ((value: ReturnType<typeof removal>) => void) | undefined;
    setBindingMock('RemoveOtherWorktree', async () => new Promise((resolve) => {
      resolveRemove = resolve;
    }));

    const { getByTestId, findByLabelText, findByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    const trash = await findByLabelText(/Remove worktree wt-feature/);
    await fireEvent.click(trash);
    const removeBtn = await findByTestId('env-picker-confirm-remove');
    await fireEvent.click(removeBtn);
    await waitFor(() => expect(resolveRemove).toBeDefined());

    pane.startDraftPlaceholder(makeProject({ id: 'project-2', path: '/other', name: 'Other' }), 'chat', {
      provider: 'claude',
      model: 'm',
      workspacePath: '/other',
      branch: 'main',
    });
    resolveRemove!(removal());

    await waitFor(() => {
      expect(pane.thread?.projectId).toBe('project-2');
      expect(pane.thread?.workspacePath).toBe('/other');
      expect(pane.thread?.branch).toBe('main');
    });
  });

  it('confirms with the Discard variant when the worktree is risky', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      { path: '/tmp/wt-feature', branch: 'feat', head: 'def' },
    ]);
    setBindingMock('GitWorktreeStatus', async () => ({
      path: '/tmp/wt-feature',
      branch: 'feat',
      dirty: true,
      uncommittedCount: 3,
      unpushedCommits: 0,
      hasUpstream: true,
      attachedThreads: 0,
    }));
    setBindingMock('RemoveOtherWorktree', async () => removal());

    const { getByTestId, findByLabelText, findByTestId, queryByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));

    const trash = await findByLabelText(/Remove worktree wt-feature/);
    await fireEvent.click(trash);

    const force = await findByTestId('env-picker-confirm-force');
    expect(force.textContent ?? '').toMatch(/Discard and remove/);
    expect(queryByTestId('env-picker-confirm-remove')).toBeNull();

    await fireEvent.click(force);

    await waitFor(() => {
      const call = getBindingMock('RemoveOtherWorktree')?.mock.calls[0];
      expect(call).toEqual([WS, '/tmp/wt-feature', true]);
    });
  });

  it('names a worktree with no branch by its tag or detached commit, with their icons', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/release', branch: '', tag: 'v2.4.0', head: 'aaa1111' },
      { path: '/tmp/v1.0', branch: '', tag: 'v1.0', head: 'bbb2222' },
      { path: '/tmp/poke', branch: '', head: '0123456789abcdef' },
    ]);
    const { getByTestId, findByRole } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));

    const tagRow = await findByRole('menuitem', { name: /^v2\.4\.0 · release/ });
    expect(tagRow.querySelector('[data-checkout-kind="tag"]')).not.toBeNull();
    // A tag named like its directory is not repeated; its icon still marks it.
    const sameNameRow = await findByRole('menuitem', { name: /^v1\.0$/ });
    expect(sameNameRow.querySelector('[data-checkout-kind="tag"]')).not.toBeNull();
    const commitRow = await findByRole('menuitem', { name: /^detached at 0123456 · poke/ });
    expect(commitRow.querySelector('[data-checkout-kind="commit"]')).not.toBeNull();
  });

  it('treats commits on no branch as unsaved work in the remove confirmation', async () => {
    const pane = await buildPane(makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' }));
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
      { path: '/tmp/release', branch: '', tag: 'v2.4.0', head: 'aaa1111' },
    ]);
    setBindingMock('GitWorktreeStatus', async () =>
      cleanStatus({ path: '/tmp/release', branch: '', hasUpstream: false, orphanCommits: 2 }));
    setBindingMock('RemoveOtherWorktree', async () => removal());
    const { getByTestId, findByLabelText, findByTestId, queryByTestId } = render(EnvPicker, {
      props: { pane, workspaceLock: makeWorkspaceLock() },
    });
    await fireEvent.click(getByTestId('env-picker-trigger'));
    await fireEvent.click(await findByLabelText('Remove worktree release'));

    const confirmRow = await findByTestId('env-picker-confirm-row');
    await waitFor(() => expect(confirmRow.textContent ?? '').toContain('2 commits on no branch'));
    expect(confirmRow.textContent ?? '').toMatch(/Remove\s*v2\.4\.0\s*·\s*release/);
    expect(queryByTestId('env-picker-confirm-remove')).toBeNull();
    await fireEvent.click(getByTestId('env-picker-confirm-force'));
    await waitFor(() => {
      expect(getBindingMock('RemoveOtherWorktree')?.mock.calls[0]).toEqual([WS, '/tmp/release', true]);
    });
  });

  it('scopes transport:gap worktree list refreshes to the pane\'s own backend', async () => {
    stageBackend({
      hello: {
        protocolVersion: PROTOCOL_VERSION,
        capabilities: [],
        backendId: REMOTE_BACKEND_UUID,
        backendName: 'Laptop',
        serverTimeMs: 0,
        clockSkewMs: 0,
        bundleId: '',
        bundleVersion: '',
        minShellBuild: 0, shellBuild: 0,
        launchId: 'laptop-envpicker-1',
      },
    });
    setBackendIdentityFromBootstrap(REMOTE_BACKEND_UUID, 'gen-laptop', 'Laptop', 'laptop');
    const thread = makeFixtureThread({ workspacePath: '/repo', projectPath: '/repo' });
    noteThread(thread.id, HOME_BACKEND);
    const pane = await buildPane(thread);
    setBindingMock('GitListWorktrees', async () => [
      { path: '/repo', branch: 'main', head: 'abc' },
    ]);

    try {
      const { getByTestId } = render(EnvPicker, {
        props: { pane, workspaceLock: makeWorkspaceLock() },
      });
      await fireEvent.click(getByTestId('env-picker-trigger'));
      await waitFor(() => expect(getBindingMock('GitListWorktrees')).toHaveBeenCalledTimes(1));

      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
      // A gap on a different computer must not refresh this pane's worktree list.
      emitWailsEvent(
        'transport:gap',
        { channel: 'provider:turn_started', seq: 5 },
        backendById('laptop')!.backendId,
      );
      await vi.advanceTimersByTimeAsync(400);
      expect(getBindingMock('GitListWorktrees')).toHaveBeenCalledTimes(1);

      // A gap on this pane's own backend refreshes the list after the debounce window.
      emitWailsEvent('transport:gap', { channel: 'provider:turn_started', seq: 6 });
      await vi.advanceTimersByTimeAsync(300);
      expect(getBindingMock('GitListWorktrees')).toHaveBeenCalledTimes(2);
    } finally {
      vi.useRealTimers();
      resetStagedBackends();
    }
  });
});
