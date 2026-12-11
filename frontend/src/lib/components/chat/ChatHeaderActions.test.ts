import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import { describe, expect, it, beforeEach, afterEach, vi } from 'vitest';
import { closeMessageSearch, getMessageSearchTargetPaneId, isMessageSearchOpen } from '../../stores/messageSearch.svelte';
import { render, fireEvent, within } from '@testing-library/svelte';
import { tick } from 'svelte';
import ChatHeaderActions from './ChatHeaderActions.svelte';
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { makeSettings } from '../../../test/helpers/settings';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { __resetEntityIndexForTest, noteThread } from '../../transport/entityIndex';
import { getPaneLayoutItems, setPaneLayoutItemsForTest } from '../../stores/paneLayout.svelte';
import { takePaneOpenRequest } from '../../stores/issuesPane.svelte';
import { closeThreadTicketFinder, threadTicketFinding } from '../../stores/threadTicketLinks.svelte';
import type { ThreadTicketLink } from '../../../../bindings/agent-overflow/internal/store/models';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { applyBrowserCompanionState } from '../../stores/browserCompanion.svelte';
import { closeCompanion, companionForSource, installCompanionPanes } from '../../stores/companionPanes.svelte';
import type { GitStatus } from '../../types/git';
import type { Project, Thread } from '../../types/models';
import { createThreadPane } from '../../stores/thread.svelte';
import { setBindingMock, getBindingMock, setReviewDiffMock } from '../../../test/mocks/bindings-app';
import { commitList } from '../../../test/helpers/commitList';
import { __setTransportHelloForTest, __setTransportStatusForTest } from '../../stores/transportStatus.svelte';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';
import {
  buildPane as buildRegisteredPane,
  makeThread as makeBaseThread,
} from '../../../test/helpers/chat';
import { OBSERVE_SCOPES, pairWithScopes, resetToLocalPage } from '../../../test/helpers/scopes';

vi.mock('../../stores/threadCreation.svelte', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../stores/threadCreation.svelte')>()),
  openTerminalThread: vi.fn(),
}));

// Transport is pinned connected globally (src/test/setup.ts) so the git-status
// store sources instead of staying suspended. It is not mocked here: the store
// is a `.svelte.ts` importer of transportStatus, and vi.mock does not reliably
// reach those (frontend/CLAUDE.md § Testing).

// Svelte transitions (Popover/Menu inside GitActionsControl) poke
// Element.animate on mount; jsdom lacks it.
if (typeof Element !== 'undefined' && !('animate' in Element.prototype)) {
  (Element.prototype as unknown as { animate: unknown }).animate = function () {
    return {
      cancel() {}, finish() {}, play() {}, pause() {}, reverse() {},
      addEventListener() {}, removeEventListener() {},
      onfinish: null, oncancel: null, finished: Promise.resolve(),
      effect: null, startTime: 0, currentTime: 0, playState: 'finished', playbackRate: 1,
    };
  };
}

const WORKSPACE = '/workspace';
// The wire spelling of that checkout — what the git-status source takes.
const WS = { projectId: 'project-1', workspacePath: WORKSPACE };

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    title: 'Example',
    workspacePath: WORKSPACE,
    projectPath: WORKSPACE,
    branch: 'main',
    ...overrides,
  });
}

function makeProject(): Project {
  return {
    id: 'project-1',
    path: WORKSPACE,
    name: 'Example',
    sortPosition: 0,
    createdAt: 0,
    updatedAt: 0,
    archived: false,
  };
}

function status(overrides: Partial<GitStatus> = {}): GitStatus {
  return {
    isRepo: true,
    branch: 'main',
    isDefaultBranch: true,
    hasChanges: false,
    insertions: 0,
    deletions: 0,
    fileCount: 0,
    hasUpstream: true,
    aheadCount: 0,
    behindCount: 0,
    hasOriginRemote: true,
    forge: 'github',
    ...overrides,
  };
}

async function buildPane(thread = makeFixtureThread()) {
  return buildRegisteredPane(thread);
}

async function flush(n = 8): Promise<void> {
  for (let i = 0; i < n; i += 1) await tick();
}

// The backend addresses status pushes by canonical cwd, so the subscribe
// result carries it. Defaulting it to the fixture workspace is what lets a
// `git:status` push in these tests route back to the thread's entry.
function installSubscribeMock(initial: GitStatus, id = 'sub-1', cwd = WORKSPACE) {
  const subscribeFn = setBindingMock('GitStatusSubscribe', async () => ({
    id,
    cwd,
    status: initial,
  }));
  setBindingMock('GitStatusUnsubscribe', async () => {});
  return { id, cwd, subscribeFn };
}

describe('<ChatHeaderActions> badge gating', () => {
  beforeEach(async () => {
    setBindingMock('GetSettings', async () => null);
    setBindingMock('GetProviderStatuses', async () => []);
    setBindingMock('UpdateThreadBranch', async () => makeFixtureThread());
    // The header's actions menu loads this catalog on mount.
    setBindingMock('ListAvailableEditors', async () => []);
    setBindingMock('GetEditorSettings', async () => ({ preference: '' }));
    await loadSettings();
  });

  it('shows the PR badge and workspace +/- on a chat thread with an open PR', async () => {
    const pane = await buildPane();
    installSubscribeMock(
      status({
        insertions: 4,
        deletions: 1,
        forge: 'github',
        openPrUrl: 'https://github.com/o/r/pull/7',
        openPrNumber: 7,
      }),
    );
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();

    expect(getByTestId('chat-header-pr-badge').textContent?.replace(/\s+/g, '')).toBe('PR#7');
    expect(getByTestId('review-toggle')).toBeTruthy();
    expect(getByTestId('workspace-diff-counts').textContent).toContain('+4');
    expect(getByTestId('workspace-diff-counts').textContent).toContain('-1');
  });

  it('hides the PR badge but keeps the workspace +/- when there is no open PR', async () => {
    const pane = await buildPane();
    installSubscribeMock(status({ openPrUrl: '' }));
    const { queryByTestId, getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();

    expect(queryByTestId('chat-header-pr-badge')).toBeNull();
    expect(getByTestId('review-toggle')).toBeTruthy();
  });

  it('clicking the workspace +/- opens review on the workspace scope', async () => {
    const pane = await buildPane();
    // Opening review reads the workspace diff: no changes.
    setReviewDiffMock('OpenWorkspaceDiff', () => '');
    setPaneLayoutItemsForTest([{ id: pane.paneId, paneId: pane.paneId, kind: 'thread', widthPx: 1 }]);
    installSubscribeMock(status({ insertions: 2, deletions: 0 }));
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();

    expect(pane.showReviewPane).toBe(false);
    await fireEvent.click(getByTestId('review-toggle'));
    expect(pane.showReviewPane).toBe(true);
    await vi.waitFor(() => expect(getBindingMock('OpenWorkspaceDiff')).toHaveBeenCalled());
  });

  // A person's click on the badge may ask for git credentials on the PR's
  // first read.
  it('clicking the PR badge opens the PR review as a person\'s read', async () => {
    const pane = await buildPane();
    setPaneLayoutItemsForTest([{ id: pane.paneId, paneId: pane.paneId, kind: 'thread', widthPx: 1 }]);
    installSubscribeMock(status({ forge: 'github', openPrUrl: 'https://github.com/o/r/pull/7', openPrNumber: 7 }));
    setBindingMock('SubscribePRUpdates', async () => ({
      id: 'pr-sub', prKey: 'github:o/r:7', threads: [], headSHA: 'sha-a', seq: 1,
      detail: { number: 7, headSHA: 'sha-a', baseRefName: 'main', baseRefSHA: 'base-main', headRefName: 'feature', state: 'open' },
    }));
    setBindingMock('UnsubscribePRUpdates', async () => undefined);
    setBindingMock('ListPRReviewThreads', async () => []);
    setBindingMock('SetPRCILogFollows', async () => ({ logs: {} }));
    setBindingMock('ListDiffReviewComments', async () => []);
    const commits = setBindingMock('ListPRCommits', async () => commitList([]));
    setBindingMock('OpenPRDiff', async () => ({ id: '', chunk: { data: '', offset: 0, nextOffset: 0, eof: true }, headSha: '' }));
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();

    await fireEvent.click(getByTestId('chat-header-pr-badge'));
    await vi.waitFor(() => expect(getBindingMock('OpenPRDiff')).toHaveBeenCalled());
    expect(commits.mock.calls.at(-1)?.at(-1)).toBe(true);
    expect(getBindingMock('OpenPRDiff')!.mock.calls.at(-1)?.at(-1)).toBe(true);
  });
});

describe('<ChatHeaderActions> subscription effect', () => {
  beforeEach(async () => {
    setBindingMock('GetSettings', async () => null);
    setBindingMock('GetProviderStatuses', async () => []);
    setBindingMock('UpdateThreadBranch', async () => makeFixtureThread());
    // The header's actions menu loads this catalog on mount.
    setBindingMock('ListAvailableEditors', async () => []);
    setBindingMock('GetEditorSettings', async () => ({ preference: '' }));
    await loadSettings();
  });

  it('does NOT re-subscribe when pane.replaceThread updates unrelated metadata', async () => {
    // Regression guard for the per-token flicker: the attach effect tracks the
    // $derived store key, whose value-equality short-circuits re-runs when only
    // token usage / mode changed.
    const thread = makeFixtureThread({ workspacePath: WORKSPACE });
    const pane = await buildPane(thread);
    const { subscribeFn } = installSubscribeMock(status({ hasChanges: true }));
    render(ChatHeaderActions, { props: { pane } });
    await flush();
    expect(subscribeFn).toHaveBeenCalledTimes(1);

    pane.replaceThread({ ...thread, lastTokenUsage: '{"used":1234}' });
    await flush();

    expect(subscribeFn).toHaveBeenCalledTimes(1);
    expect(getBindingMock('GitStatusUnsubscribe')).not.toHaveBeenCalled();
  });

  it('subscribes on the CHECKOUT, and a thread swap inside it does not resubscribe', async () => {
    // The entity is the WORKSPACE. Switching which thread a pane shows says
    // nothing about the checkout, so a release + re-attach here would bounce
    // the backend refcount through zero: the fs watcher torn down and
    // rebuilt, and every badge in the header blanked, for nothing. The ref
    // is derived off the two primitive strings, so its identity does not move
    // either — an identity churn here would re-source on every streamed token.
    const pane = await buildPane(makeFixtureThread({ id: 'thread-a', workspacePath: WORKSPACE }));
    const { subscribeFn } = installSubscribeMock(status({ insertions: 3 }));
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();
    expect(subscribeFn).toHaveBeenCalledTimes(1);
    expect(subscribeFn).toHaveBeenCalledWith(WS);

    pane.replaceThread(makeFixtureThread({ id: 'thread-b', workspacePath: WORKSPACE }));
    await flush();
    expect(subscribeFn).toHaveBeenCalledTimes(1);
    expect(getBindingMock('GitStatusUnsubscribe')).not.toHaveBeenCalled();
    // And the observation is still there — no blank frame on the switch.
    expect(getByTestId('workspace-diff-counts').textContent).toContain('+3');

    // A reconnect re-acquires every key; the store asks the ctx again, and
    // gets the ref the pane holds NOW.
    __setTransportStatusForTest({ status: 'reconnecting', nextAttemptAt: null });
    __setTransportStatusForTest({ status: 'connected', nextAttemptAt: null });
    await flush();

    expect(subscribeFn).toHaveBeenCalledTimes(2);
    expect(subscribeFn).toHaveBeenLastCalledWith(WS);
  });

  it('resubscribes when the workspace path changes', async () => {
    const thread = makeFixtureThread({ workspacePath: WORKSPACE });
    const pane = await buildPane(thread);
    const { subscribeFn } = installSubscribeMock(status());
    render(ChatHeaderActions, { props: { pane } });
    await flush();
    expect(subscribeFn).toHaveBeenCalledTimes(1);

    // A worktree move rewrites workspace_path — a different checkout, so a
    // different entity and a different watcher.
    pane.replaceThread({ ...thread, workspacePath: '/wt/branch-a', worktreePath: '/wt/branch-a' });
    await flush();

    expect(subscribeFn).toHaveBeenCalledTimes(2);
    expect(getBindingMock('GitStatusUnsubscribe')).toHaveBeenCalledTimes(1);
  });

  it('a draft placeholder subscribes on its own checkout and renders the git controls', async () => {
    // A placeholder names a project and a directory, which is everything a
    // git RPC needs: it subscribes, badges and the split-button render, and
    // nothing materializes a thread row to get there.
    const pane = createThreadPane();
    pane.startDraftPlaceholder(makeProject(), 'chat', {
      provider: 'claude',
      model: 'm',
      workspacePath: '/wt/branch-a',
      branch: 'branch-a',
    });
    setBindingMock('CreateThread', async () => {
      throw new Error('CreateThread must not run to show a placeholder git status');
    });
    const { subscribeFn } = installSubscribeMock(
      status({
        branch: 'branch-a',
        forge: 'gitlab',
        openPrUrl: 'https://gitlab.com/o/r/-/merge_requests/9',
        openPrNumber: 9,
      }),
      'sub-worktree',
      '/wt/branch-a',
    );

    const { getByTestId, getByLabelText } = render(ChatHeaderActions, { props: { pane } });
    await flush();

    expect(subscribeFn).toHaveBeenCalledWith({
      projectId: 'project-1',
      workspacePath: '/wt/branch-a',
    });
    expect(pane.threadId).toBeNull();
    expect(getByTestId('chat-header-pr-badge').textContent?.replace(/\s+/g, '')).toBe('MR!9');
    expect(getByTestId('review-toggle')).toBeTruthy();
    // The git split-button, identified by its menu half.
    expect(getByLabelText('More git actions')).toBeTruthy();
    expect(getBindingMock('CreateThread')).not.toHaveBeenCalled();
  });

  it('updates the workspace +/- when a live git:status push arrives', async () => {
    // End-to-end through the mounted component: ChatHeaderActions attaches the
    // workspace entity, the store routes the push by canonical cwd, and the
    // badge re-renders off the shared observation. The store unit test covers
    // the routing in isolation; this adds the mount + render path on top.
    const pane = await buildPane();
    const { cwd } = installSubscribeMock(status({ insertions: 1, deletions: 0 }));
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();
    // Initial value comes from the subscribe result, not the listener.
    expect(getByTestId('workspace-diff-counts').textContent).toContain('+1');

    emitWailsEvent('git:status', {
      cwd,
      status: status({ insertions: 99, deletions: 7 }),
    });
    await flush();

    expect(getByTestId('workspace-diff-counts').textContent).toContain('+99');
    expect(getByTestId('workspace-diff-counts').textContent).toContain('-7');
  });

  it('two panes on one workspace share a single subscription', async () => {
    // The defect the entity keying exists to make impossible: a second pane on
    // the same worktree used to open its own watcher and hold a private copy,
    // so the two headers could disagree about whether there was anything to
    // commit until both happened to refresh.
    const left = await buildPane(makeFixtureThread({ id: 'thread-left' }));
    const right = await buildPane(makeFixtureThread({ id: 'thread-right' }));
    const { cwd, subscribeFn } = installSubscribeMock(status({ insertions: 1 }));

    const a = render(ChatHeaderActions, { props: { pane: left } });
    const b = render(ChatHeaderActions, { props: { pane: right } });
    await flush();
    expect(subscribeFn).toHaveBeenCalledTimes(1);

    emitWailsEvent('git:status', { cwd, status: status({ insertions: 42 }) });
    await flush();
    // Scoped to each render's own container: both headers are in one document,
    // so the default body-wide queries would match twice.
    expect(within(a.container).getByTestId('workspace-diff-counts').textContent).toContain('+42');
    expect(within(b.container).getByTestId('workspace-diff-counts').textContent).toContain('+42');

    a.unmount();
    await flush();
    expect(getBindingMock('GitStatusUnsubscribe')).not.toHaveBeenCalled();
    b.unmount();
    await flush();
    expect(getBindingMock('GitStatusUnsubscribe')).toHaveBeenCalledTimes(1);
  });
});

describe('<ChatHeaderActions> compact header menu', () => {
  // The desktop cluster is a row of controls that does not fit a phone
  // header; compact keeps the diff badge and rolls the rest into the
  // Thread actions menu both layouts share. No command palette button: the
  // phone has no chords for it to stand in for.
  beforeEach(async () => {
    setBindingMock('GetSettings', async () => null);
    setBindingMock('GetProviderStatuses', async () => []);
    // The observed branch is persisted; the rows already agree, so none change.
    setBindingMock('UpdateThreadBranch', async () => []);
    setBindingMock('ListAvailableEditors', async () => []);
    setBindingMock('GetEditorSettings', async () => ({ preference: '' }));
    await loadSettings();
  });

  afterEach(() => {
    setCompactLayoutForTest(false);
  });

  const menuRows = (): string[] =>
    [...document.body.querySelectorAll('[data-menuitem]')].map((row) => row.querySelector('.truncate')?.textContent?.trim() ?? '');

  it('ends the cluster on both layouts, and under compact carries the controls the cluster drops', async () => {
    installSubscribeMock(status({ openPrUrl: 'https://github.com/o/r/pull/7', openPrNumber: 7 }));
    const pane = await buildPane(makeFixtureThread({ provider: 'claude-tui' }));
    const desktop = render(ChatHeaderActions, { props: { pane } });
    await flush();
    expect(desktop.getByTestId('chat-header-pr-badge')).toBeInTheDocument();
    expect(desktop.getByTestId('take-control-toggle')).toBeInTheDocument();
    await fireEvent.click(desktop.getByTestId('chat-header-more'));
    await flush();
    expect(menuRows()).toEqual(['Terminal', 'New terminal pane', 'Regenerate title']);
    desktop.unmount();

    setCompactLayoutForTest(true);
    const { getByTestId, queryByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();
    expect(queryByTestId('chat-header-pr-badge')).toBeNull();
    expect(queryByTestId('take-control-toggle')).toBeNull();
    expect(queryByTestId('palette-open')).toBeNull();
    await fireEvent.click(getByTestId('chat-header-more'));
    await flush();
    expect(menuRows()).toEqual([
      'Review changes',
      'PR #7',
      'Terminal',
      'New terminal pane',
      'Take control',
      'Search messages',
      'Regenerate title',
      'Git actions…',
    ]);
  });

  it('runs the picked action: Terminal opens the drawer', async () => {
    installSubscribeMock(status({}));
    const pane = await buildPane();
    setCompactLayoutForTest(true);
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();
    await fireEvent.click(getByTestId('chat-header-more'));
    await flush();
    const terminal = within(document.body).getByRole('menuitemcheckbox', { name: 'Terminal' });
    await fireEvent.click(terminal);
    await flush();
    expect(pane.showTerminal).toBe(true);
  });

  it('offers message search as a row: the phone has no chord for it', async () => {
    installSubscribeMock(status({}));
    const pane = await buildPane();
    setCompactLayoutForTest(true);
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();
    await fireEvent.click(getByTestId('chat-header-more'));
    await flush();
    await fireEvent.click(within(document.body).getByRole('menuitem', { name: 'Search messages' }));
    await flush();
    expect(isMessageSearchOpen()).toBe(true);
    expect(getMessageSearchTargetPaneId()).toBe(pane.paneId);
    closeMessageSearch();
  });

  it('carries no Browser row: the companion is a native view on the host', async () => {
    installSubscribeMock(status({}));
    const pane = await buildPane();
    setCompactLayoutForTest(true);
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();
    await fireEvent.click(getByTestId('chat-header-more'));
    await flush();
    expect(within(document.body).queryByRole('menuitem', { name: /Browser/ })).toBeNull();
  });
});

describe('<ChatHeaderActions> terminal controls without terminal:operate', () => {
  // Opening the drawer terminal and taking control of a claude-tui session
  // both write under `terminal:operate`; a device paired without it keeps
  // the controls, inert and saying why, instead of a refused round-trip.
  const INERT = 'Not granted to this device';

  beforeEach(async () => {
    setBindingMock('GetSettings', async () => null);
    setBindingMock('GetProviderStatuses', async () => []);
    // The observed branch is persisted; the rows already agree, so none change.
    setBindingMock('UpdateThreadBranch', async () => []);
    setBindingMock('ListAvailableEditors', async () => []);
    setBindingMock('GetEditorSettings', async () => ({ preference: '' }));
    await loadSettings();
    applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
    await pairWithScopes([...OBSERVE_SCOPES, 'threads:operate']);
  });

  afterEach(() => {
    setCompactLayoutForTest(false);
    resetToLocalPage();
  });

  it.each([
    {
      name: 'disables New Thread, Same Assistant without threads:autonomy, which the next thread rides',
      thread: { agentId: 'agent-1' },
      testId: 'chat-header-next-thread',
    },
    {
      name: 'disables the desktop take-control button with the reason',
      thread: { provider: 'claude-tui' as const },
      testId: 'take-control-toggle',
    },
  ])('$name', async ({ thread, testId }) => {
    installSubscribeMock(status({}));
    const pane = await buildPane(makeFixtureThread(thread));
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();
    const control = getByTestId(testId) as HTMLButtonElement;
    expect(control.disabled).toBe(true);
    expect(control.title).toBe(INERT);
  });

  it('renders the compact terminal and Take control rows inert with the reason', async () => {
    installSubscribeMock(status({}));
    const pane = await buildPane(makeFixtureThread({ provider: 'claude-tui' }));
    setCompactLayoutForTest(true);
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    await flush();
    await fireEvent.click(getByTestId('chat-header-more'));
    await flush();
    for (const [role, name] of [['menuitemcheckbox', 'Terminal'], ['menuitem', 'New terminal pane'], ['menuitemcheckbox', 'Take control']]) {
      const row = within(document.body).getByRole(role, { name });
      expect(row.getAttribute('aria-disabled'), name).toBe('true');
      expect(row.getAttribute('title'), name).toBe(INERT);
      // A toggle row says its state whether or not it can be pressed.
      if (role === 'menuitemcheckbox') expect(row.getAttribute('aria-checked'), name).toBe('false');
    }
    await fireEvent.click(within(document.body).getByRole('menuitemcheckbox', { name: 'Terminal' }));
    await flush();
    expect(pane.showTerminal).toBe(false);
  });
});

// New Thread, Same Assistant is an assistant's own control: gone on the
// desktop and under compact while assistants are turned off, and back once
// they are on.
describe('<ChatHeaderActions> New Thread, Same Assistant with assistants off', () => {
  beforeEach(async () => {
    setBindingMock('GetSettings', async () => null);
    setBindingMock('GetProviderStatuses', async () => []);
    // The observed branch is persisted; the rows already agree, so none change.
    setBindingMock('UpdateThreadBranch', async () => []);
    setBindingMock('ListAvailableEditors', async () => []);
    setBindingMock('GetEditorSettings', async () => ({ preference: '' }));
    await loadSettings();
    applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
  });

  afterEach(() => setCompactLayoutForTest(false));

  for (const compact of [false, true]) {
    it(`follows the Assistants setting${compact ? ' under compact' : ''}`, async () => {
      installSubscribeMock(status({}));
      setCompactLayoutForTest(compact);
      const pane = await buildPane(makeFixtureThread({ agentId: 'agent-1' }));
      const { queryByTestId } = render(ChatHeaderActions, { props: { pane } });
      await flush();
      expect(queryByTestId('chat-header-next-thread')).not.toBeNull();
      applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
      await flush();
      expect(queryByTestId('chat-header-next-thread')).toBeNull();
      applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
      await flush();
      expect(queryByTestId('chat-header-next-thread')).not.toBeNull();
    });
  }

  // By the computer the thread lives on, not this one.
  it("follows the thread's computer", async () => {
    installSubscribeMock(status({}));
    stageBackend();
    noteThread('thread-laptop', 'laptop', 1);
    try {
      applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
      applySettingsSnapshot(makeSettings({ assistantsEnabled: true }), 'laptop');
      const pane = await buildPane(makeFixtureThread({ id: 'thread-laptop', agentId: 'agent-1' }));
      const { queryByTestId } = render(ChatHeaderActions, { props: { pane } });
      await flush();
      expect(queryByTestId('chat-header-next-thread')).not.toBeNull();
      applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
      applySettingsSnapshot(makeSettings({ assistantsEnabled: false }), 'laptop');
      await flush();
      expect(queryByTestId('chat-header-next-thread')).toBeNull();
    } finally {
      resetStagedBackends();
      __resetEntityIndexForTest();
      applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
    }
  });
});

describe('<ChatHeaderActions> browser toggle', () => {
  const THREAD = 'thread-browser';
  const tab = { id: 'page-1', url: 'https://example.com/', title: 'Example', canGoBack: false, canGoForward: false };
  const shown = (seq: number) => ({ kind: 'state', threadId: THREAD, activePageId: 'page-1', visible: true, pages: [tab], seq });

  beforeEach(async () => {
    installCompanionPanes();
    setBindingMock('GetSettings', async () => null);
    setBindingMock('GetProviderStatuses', async () => []);
    // The observed branch is persisted; the rows already agree, so none change.
    setBindingMock('UpdateThreadBranch', async () => []);
    setBindingMock('ListAvailableEditors', async () => []);
    setBindingMock('GetEditorSettings', async () => ({ preference: '' }));
    setBindingMock('BrowserCompanionThreadState', async () => shown(1));
    await loadSettings();
    // The home backend has a browser engine and the browser is on, so the
    // button offers the show (canPresentNativeBrowser).
    __setTransportHelloForTest({ protocolVersion: PROTOCOL_VERSION, capabilities: ['browser'],
      backendId: '', backendName: '', serverTimeMs: 0, clockSkewMs: 0,
      bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0 });
    applySettingsSnapshot(makeSettings({ browserEnabled: true }));
  });

  afterEach(() => {
    __setTransportHelloForTest(null);
    setCompactLayoutForTest(false);
  });

  // Pressed is what the layout presents, not the session's visibility.
  it('reads unpressed when the session is visible but its pane is not in the layout', async () => {
    installSubscribeMock(status({}));
    const pane = await buildPane(makeFixtureThread({ id: THREAD }));
    setPaneLayoutItemsForTest([{ id: 'main', paneId: 'main', kind: 'thread', widthPx: 640 }]);
    const { getByTestId } = render(ChatHeaderActions, { props: { pane } });
    applyBrowserCompanionState(shown(2) as never);
    await flush();
    expect(companionForSource('main', 'browser')).not.toBeNull();
    expect(getByTestId('browser-companion-toggle')).toHaveAttribute('aria-pressed', 'true');
    closeCompanion('browser-main');
    await flush();
    expect(getByTestId('browser-companion-toggle')).toHaveAttribute('aria-pressed', 'false');
  });

  // Compact records a visible session without opening its pane; the push
  // that recorded it is not sent again when the layout returns to desktop.
  it('presents on the desktop a session made visible under compact', async () => {
    installSubscribeMock(status({}));
    const pane = await buildPane(makeFixtureThread({ id: THREAD }));
    setPaneLayoutItemsForTest([{ id: 'main', paneId: 'main', kind: 'thread', widthPx: 640 }]);
    setCompactLayoutForTest(true);
    render(ChatHeaderActions, { props: { pane } });
    applyBrowserCompanionState(shown(2) as never);
    await flush();
    expect(companionForSource('main', 'browser')).toBeNull();
    setCompactLayoutForTest(false);
    await flush();
    expect(companionForSource('main', 'browser')).not.toBeNull();
  });
});

describe('<ChatHeaderActions> the linked ticket', () => {
  // The desktop header shows the thread's ticket as a button before the
  // pull request; compact makes it the menu's row above the pull request
  // (docs/specs/issues.md, "Thread link").
  const ticketLink = (overrides: Partial<ThreadTicketLink> = {}): ThreadTicketLink => ({
    kind: 'jira', site: 'https://example.atlassian.net', issueId: '10001', key: 'WEB-1', title: 'Retry cursor returns no rows',
    statusId: '3', statusName: 'In Progress', statusGroup: 'in_progress', origin: 'manual', linkedAt: 1,
    state: 'current', connectionId: 'conn-1',
    ...overrides,
  });

  beforeEach(async () => {
    setBindingMock('GetSettings', async () => null);
    setBindingMock('GetProviderStatuses', async () => []);
    setBindingMock('UpdateThreadBranch', async () => []);
    setBindingMock('ListAvailableEditors', async () => []);
    setBindingMock('GetEditorSettings', async () => ({ preference: '' }));
    await loadSettings();
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: true }));
    installSubscribeMock(status({ openPrUrl: 'https://github.com/o/r/pull/7', openPrNumber: 7 }));
  });

  afterEach(() => {
    takePaneOpenRequest();
    setCompactLayoutForTest(false);
    resetToLocalPage();
  });

  async function linkedPane(link: ThreadTicketLink | null = ticketLink()) {
    const pane = await buildPane(makeFixtureThread({ ticketLink: link }));
    setPaneLayoutItemsForTest([{ id: pane.paneId, paneId: pane.paneId, kind: 'thread', widthPx: 1 }]);
    return pane;
  }

  const menuRowTexts = (): string[] =>
    [...document.body.querySelectorAll('[data-menuitem]')].map((row) => row.querySelector('.truncate')?.textContent?.trim() ?? '');

  it('shows the key before the pull request on the desktop, and nothing for a thread with no link', async () => {
    const view = render(ChatHeaderActions, { props: { pane: await linkedPane() } });
    await flush();
    const button = view.getByTestId('chat-header-ticket');
    expect(button.textContent?.trim()).toBe('WEB-1');
    expect(button.title).toBe('WEB-1 · Retry cursor returns no rows\nOpen it in Issues');
    expect(button.querySelector('[data-status-group]')?.getAttribute('data-status-group')).toBe('in_progress');
    expect(button.compareDocumentPosition(view.getByTestId('chat-header-pr-badge')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    view.unmount();

    const bare = render(ChatHeaderActions, { props: { pane: await linkedPane(null) } });
    await flush();
    expect(bare.queryByTestId('chat-header-ticket')).toBeNull();
  });

  it('opens the ticket in the Issues pane beside the thread on a click', async () => {
    const view = render(ChatHeaderActions, { props: { pane: await linkedPane() } });
    await flush();
    await fireEvent.click(view.getByTestId('chat-header-ticket'));
    await vi.waitFor(() => expect(getPaneLayoutItems().map((item) => item.kind)).toEqual(['thread', 'issues']));
    expect(takePaneOpenRequest()).toMatchObject({ ref: { connection: 'conn-1', issue: '10001' } });
  });

  it('says in its title that a link was not read here yet, and dims its mark', async () => {
    const view = render(ChatHeaderActions, { props: { pane: await linkedPane(ticketLink({ state: 'not_checked' })) } });
    await flush();
    const button = view.getByTestId('chat-header-ticket');
    expect(button.dataset.linkState).toBe('not_checked');
    expect(button.title).toBe('WEB-1 · Retry cursor returns no rows\nNot read on this computer yet.\nOpen it in Issues');
    expect(button.querySelector('.opacity-50 [data-status-group]')).not.toBeNull();
  });

  it('removes the link from its right-click menu, and the button goes with the row the computer answers', async () => {
    const pane = await linkedPane();
    const clear = setBindingMock('ClearThreadTicket', async () => ({ ...pane.thread!, ticketLink: null }));
    const view = render(ChatHeaderActions, { props: { pane } });
    await flush();
    await fireEvent.contextMenu(view.getByTestId('chat-header-ticket'));
    await flush();
    expect(menuRowTexts()).toEqual(['Open ticket', 'Copy key', 'Change ticket…', 'Remove link']);
    await fireEvent.click(within(document.body).getByTestId('chat-header-ticket-remove'));
    await vi.waitFor(() => expect(view.queryByTestId('chat-header-ticket')).toBeNull());
    expect(clear).toHaveBeenCalledWith(pane.threadId);
  });

  it('holds Remove inert on a page that may not operate threads, on the button and in the Thread actions menu', async () => {
    await pairWithScopes(OBSERVE_SCOPES);
    const view = render(ChatHeaderActions, { props: { pane: await linkedPane() } });
    await flush();
    await fireEvent.contextMenu(view.getByTestId('chat-header-ticket'));
    await flush();
    expect(within(document.body).getByTestId('chat-header-ticket-remove')).toHaveAttribute('aria-disabled', 'true');
    await fireEvent.keyDown(document.body, { key: 'Escape' });
    await flush();
    await fireEvent.click(view.getByTestId('chat-header-more'));
    await flush();
    expect(within(document.body).getByTestId('chat-header-menu-ticket-remove')).toHaveAttribute('aria-disabled', 'true');
  });

  it('opens the ticket finder from Change ticket… at the button, and from Link ticket… at the menu button', async () => {
    const view = render(ChatHeaderActions, { props: { pane: await linkedPane() } });
    await flush();
    await fireEvent.contextMenu(view.getByTestId('chat-header-ticket'));
    await flush();
    await fireEvent.click(within(document.body).getByTestId('chat-header-ticket-change'));
    expect(threadTicketFinding()?.anchor).toBe(view.getByTestId('chat-header-ticket'));
    closeThreadTicketFinder();
    view.unmount();

    const bare = render(ChatHeaderActions, { props: { pane: await linkedPane(null) } });
    await flush();
    await fireEvent.click(bare.getByTestId('chat-header-more'));
    await flush();
    const find = within(document.body).getByTestId('chat-header-menu-ticket-find');
    expect(find.textContent).toContain('Link ticket…');
    await fireEvent.click(find);
    expect(threadTicketFinding()?.anchor).toBe(bare.getByTestId('chat-header-more'));
    closeThreadTicketFinder();
  });

  it("is the compact menu's row above the pull request, and opens the ticket", async () => {
    setCompactLayoutForTest(true);
    const view = render(ChatHeaderActions, { props: { pane: await linkedPane() } });
    await flush();
    expect(view.queryByTestId('chat-header-ticket')).toBeNull();
    await fireEvent.click(view.getByTestId('chat-header-more'));
    await flush();
    const rows = menuRowTexts();
    expect(rows.slice(0, 3)).toEqual(['Review changes', 'WEB-1', 'PR #7']);
    expect(rows).toContain('Remove ticket link');
    expect(within(document.body).getByTestId('chat-header-menu-ticket').textContent).toContain('Retry cursor returns no rows');
    await fireEvent.click(within(document.body).getByTestId('chat-header-menu-ticket'));
    await vi.waitFor(() => expect(takePaneOpenRequest()).toMatchObject({ ref: { connection: 'conn-1', issue: '10001' } }));
  });
});
