// ChatView structural sanity tests. The old responsive-header behavior
// (inline ModelPicker / BranchToolbar / RuntimeModePicker at wide widths,
// CompactHeaderMenu at narrow widths) is gone — those pickers moved to
// the composer toolbar + below-composer bar in Waves 3a/3b. What's left
// is "does ChatView wire the right children?". This file asserts the
// visible contract that's still meaningful after the rewrite.

import { describe, expect, it, beforeAll, beforeEach, vi } from 'vitest';
import { fireEvent, render, waitFor, within } from '@testing-library/svelte';
import { tick } from 'svelte';
import { pendingAttention } from '../../utils/threadStatusPill';
import { applyWorktreeSetupEvent } from '../../stores/worktreeSetup.svelte';
import ChatView from './ChatView.svelte';
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { makeSettings } from '../../../test/helpers/settings';
// ChatView imports its terminal surface lazily. Loaded with the file, the
// terminal-mode test waits for the mount rather than for a first import
// transforming the surface's component graph, which is load-dependent.
import '../terminal/TerminalView.svelte';
import { createThreadPane } from '../../stores/thread.svelte';
import { focusPane, registerPaneForTest } from '../../stores/panes.svelte';
import { getThreads, markThreadUnread } from '../../stores/threads.svelte';
import { pendingLocalReadMarker } from '../../stores/threadReadWrites';
import { applyThreadErrorNotice, syncThreadRow } from '../../stores/eventsThreadRows';
import { noteThread } from '../../transport/entityIndex';
import { threadOwner } from '../../transport/threadOwner';
import { HOME_BACKEND } from '../../transport/backendKey';
import { loadSidebarCatalogs } from '../../stores/sidebarCatalogs';
import {
  getThreadStatus,
  projectTurnStarted,
  projectTurnCompleted,
  projectThreadError,
} from '../../stores/threadStatuses.svelte';
import {
  applyUserMessageReverted,
} from '../../stores/eventsMessageRevert';
import type { Item, Thread } from '../../types/models';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { modelCatalog } from '../../../test/helpers/modelCatalog';
import { installPaneMocks, installThreadSwitchMocks, makeItem } from '../../../test/helpers/chat';
import { noteCompactPaneShown, setCompactLayoutForTest, showCompactThread } from '../../stores/layoutMode.svelte';
import { installScreenPresence } from '../../stores/screenPresence';
import { browserLock, installBrowserLock } from '../../stores/browserLock.svelte';
import { BROWSER_LOCK_KEY } from '../../utils/browserLock';
import {
  setMainPaneLayoutForTest,
  setPaneLayoutItemsForTest,
} from '../../stores/paneLayout.svelte';
import { resetEditResendExecutionForTest } from './editResendFlow.svelte';
import appCss from '../../../app.css?raw';
import { idleWorkspaceActivity } from '../../../test/helpers/workspaceLock';
import { OBSERVE_SCOPES, pairViewOnly, pairWithScopes, resetToLocalPage } from '../../../test/helpers/scopes';
import { __resetScopesForTest, pageGrantsKnown, setPageGrantsFromBootstrap } from '../../transport/scopes';


beforeAll(() => {
  // Svelte transitions used by children call element.animate; happy-dom
  // doesn't implement it. Keep a minimal shim — the chat directory's
  // tests have relied on this for several waves.
  if (typeof (Element.prototype as unknown as { animate?: unknown }).animate !== 'function') {
    (Element.prototype as unknown as { animate: (...args: unknown[]) => unknown }).animate =
      function fakeAnimate() {
        let onfinish: (() => void) | null = null;
        return {
          finished: Promise.resolve(),
          currentTime: 0,
          playState: 'finished' as const,
          cancel() {},
          finish() { onfinish?.(); },
          play() {},
          pause() {},
          reverse() {},
          addEventListener(type: string, cb: EventListener) {
            if (type === 'finish') onfinish = cb as unknown as () => void;
          },
          removeEventListener() {},
          get onfinish() { return onfinish; },
          set onfinish(cb: (() => void) | null) {
            onfinish = cb;
            if (cb) queueMicrotask(cb);
          },
        };
      };
  }
});

beforeEach(() => {
  applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
  vi.stubGlobal('innerWidth', 1400);
  // The composer loads its provider's model list.
  setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
  setMainPaneLayoutForTest();
  // The per-thread execute lane is module-level and released on settle;
  // tests that park the destructive RPC forever never settle, so the
  // reset is what stops one leaking into the next test's submit.
  resetEditResendExecutionForTest();
});

function seedThread(): Thread {
  return {
    id: 'thread-1',
    title: 'Test thread',
    provider: 'claude',
    // Both halves of the checkout: the header's git affordances address a
    // WorkspaceRef, which needs the project as well as the directory.
    projectId: 'project-1',
    workspacePath: '/tmp',
    projectPath: '/tmp',
    mode: 'chat',
    model: 'claude-sonnet-4-6',
    createdAt: 0,
    updatedAt: 0,
    archived: false,
  };
}

function mockDrafts(contents: Map<string, string> = new Map()): Map<string, string> {
  setBindingMock('GetDraft', async (threadId: string) => ({
    threadId,
    content: contents.get(threadId) ?? '',
    attachmentIds: [],
    terminalChips: [],
    sourceProposedPlan: null,
    updatedAt: 0,
  }));
  return contents;
}

async function buildPane(
  thread: Thread = seedThread(),
  items: Item[] = [],
  paneId = 'pane',
): Promise<ReturnType<typeof createThreadPane>> {
  installPaneMocks(items);
  // Shared installPaneMocks defaults SwitchThread to echo the passed-in
  // id with a synthetic thread; ChatView's tests need the exact `thread`
  // object (including caller overrides) back on switch.
  setBindingMock('SwitchThread', async () => thread);
  // Thread-wide aggregate bindings — PlanSidebar / ActivityRail fetch
  // these on mount. Default to empty; tests that need a populated rail
  // override these before rendering.
  setBindingMock('ListLiveBackgroundTasks', async () => []);
  setBindingMock('ListThreadWakes', async () => ({ rows: [], moreReminders: 0 }));
  setBindingMock('ListThreadAgentRows', async () => ({ rows: [], hidden: false }));
  setBindingMock('ListThreadPastAgentRows', async () => ({ rows: [], total: 0 }));
  setBindingMock('GetWorkspaceActivity', async () => idleWorkspaceActivity());
  setBindingMock('CountRunningBackgroundTasks', async () => 0);
  // GitActionsControl calls GetGitStatus on mount; return "not a repo"
  // so the control renders nothing — we don't need a branch chip.
  setBindingMock('GetGitStatus', async () => ({
    isRepo: false,
    branch: '',
    hasChanges: false,
    hasUpstream: false,
    isDefaultBranch: false,
    aheadCount: 0,
    behindCount: 0,
    openPrUrl: '',
    dirty: false,
    files: [],
  }));
  // BranchPicker calls GitListBranches on mount.
  setBindingMock('GitListBranches', async () => []);
  mockDrafts(new Map([[thread.id, '']]));
  setBindingMock('SaveDraft', async () => {});
  setBindingMock('ListAttachments', async () => []);

  const pane = createThreadPane({ paneId });
  // ChatView's read-mark + attention-clear effects are now gated on
  // getFocusedPaneId() === pane.paneId. Register + focus the test pane
  // so tests that exercise "user is viewing this thread" behavior have
  // the focus precondition satisfied. Tests that need to assert the
  // background-pane behavior (the user is NOT focused on this pane)
  // can override focus after this returns.
  registerPaneForTest(paneId, pane);
  focusPane(paneId);
  await pane.switchThread(thread);
  return pane;
}

describe('<ChatView>', () => {
  it('renders the chat header with title + always-visible controls and the in-card workspace strip', async () => {
    const pane = await buildPane();
    const { getByTestId, queryByTestId } = render(ChatView, { props: { pane } });
    await tick();

    expect(getByTestId('chat-header')).toBeInTheDocument();
    expect(getByTestId('chat-header-title')).toBeInTheDocument();
    expect(getByTestId('review-toggle')).toBeInTheDocument();
    expect(queryByTestId('plan-sidebar-toggle')).toBeNull();
    expect(getByTestId('composer-workspace-strip')).toBeInTheDocument();
    // These IDs belonged to the old header chrome; they must be gone
    // from ChatView entirely (the mode cycle button is the composer
    // toolbar's concern now, and the branch picker lives below the
    // composer).
    expect(queryByTestId('interaction-mode-badge')).toBeNull();
    expect(queryByTestId('runtime-mode-trigger')).toBeNull();
    expect(queryByTestId('chat-header-compact')).toBeNull();
    expect(queryByTestId('compact-header-menu-trigger')).toBeNull();
  });

  it('loads the worktree setup panel when a run starts and keeps the same card as it streams', async () => {
    const pane = await buildPane();
    const { findByTestId, getByTestId, queryByTestId } = render(ChatView, { props: { pane } });
    await tick();
    expect(queryByTestId('worktree-setup-panel')).toBeNull();

    applyWorktreeSetupEvent({
      phase: 'started',
      threadId: 'thread-1',
      runId: 'run-1',
      worktreePath: '/wt',
      startedAt: 1_000,
      steps: [{ index: 0, kind: 'command', label: 'pnpm install', argv: ['pnpm', 'install'] }],
    });
    const card = await findByTestId('worktree-setup-panel');

    applyWorktreeSetupEvent({ phase: 'step-started', threadId: 'thread-1', runId: 'run-1', stepIndex: 0 });
    applyWorktreeSetupEvent({ phase: 'output', threadId: 'thread-1', runId: 'run-1', stepIndex: 0, seq: 1, chunk: 'ok\n' });
    await tick();
    await tick();
    expect(getByTestId('worktree-setup-panel')).toBe(card);
  });

  it('hides the fork message action for a claude-tui thread', async () => {
    // Same user-message setup as the fork test below, but on a claude-tui
    // thread. Only the provider capability gate keeps the button off — so
    // dropping the gate brings it back and fails this test.
    const thread: Thread = { ...seedThread(), provider: 'claude-tui' };
    const userItem = makeItem({
      id: 'user:1',
      threadId: thread.id,
      turnIndex: 1,
      itemIndex: 0,
      kind: 'user_text',
      role: 'user',
      summary: 'Update one of the lines',
    });
    const pane = await buildPane(thread, [userItem]);
    mockDrafts(new Map([[thread.id, '']]));

    const { queryByLabelText } = render(ChatView, { props: { pane } });

    expect(queryByLabelText('Fork from this message')).toBeNull();
  });

  it('marks the surface as able to run shell blocks only for a session granted both scopes', async () => {
    // app.css shows Run on a shell code block inside a surface that carries
    // this mark. The run needs terminal:operate, sending its output needs
    // threads:operate.
    const surface = (container: HTMLElement) => container.querySelector('[data-ui-surface="chat"]');
    const local = render(ChatView, { props: { pane: await buildPane() } });
    await tick();
    expect(surface(local.container)?.hasAttribute('data-shell-runnable')).toBe(true);
    local.unmount();

    for (const scopes of [OBSERVE_SCOPES, [...OBSERVE_SCOPES, 'terminal:operate'], [...OBSERVE_SCOPES, 'threads:operate']]) {
      await pairWithScopes(scopes);
      try {
        const view = render(ChatView, { props: { pane: await buildPane() } });
        await tick();
        expect(surface(view.container)).not.toBeNull();
        expect(surface(view.container)?.hasAttribute('data-shell-runnable')).toBe(false);
        view.unmount();
      } finally {
        resetToLocalPage();
      }
    }
  });

  it('offers neither fork nor edit on a user message without threads:operate', async () => {
    // Both actions write on the thread's computer (ForkThreadFromMessage,
    // RevertConversationAndResendMessage). A view-only device gets no
    // anchor affordance at all rather than one that is refused on click.
    await pairViewOnly();
    try {
      const thread = seedThread();
      const userItem = makeItem({
        id: 'user:1',
        threadId: thread.id,
        turnIndex: 1,
        itemIndex: 0,
        kind: 'user_text',
        role: 'user',
        summary: 'Update one of the lines',
      });
      const pane = await buildPane(thread, [userItem]);
      mockDrafts(new Map([[thread.id, '']]));

      const { queryByLabelText } = render(ChatView, { props: { pane } });

      expect(queryByLabelText('Fork from this message')).toBeNull();
      expect(queryByLabelText('Edit message and resend from here')).toBeNull();
    } finally {
      resetToLocalPage();
    }
  });

  for (const provider of ['claude', 'codex'] as const) {
    it(`offers an ask copy (${provider}) only what it can do: no message edit or fork, no pickers, no attach`, async () => {
      // The copy takes no message from a person (Thread.askCopy): it is
      // watched and stopped, never written to or configured.
      const userItem = (thread: Thread) => makeItem({
        id: 'user:1', threadId: thread.id, turnIndex: 1, itemIndex: 0,
        kind: 'user_text', role: 'user', summary: 'Is the changelog current?',
      });
      const controls = ['composer-model-menu-trigger', 'composer-effort-trigger', 'composer-access-toggle', 'composer-mcp-trigger', 'composer-attach'];
      const plain: Thread = { ...seedThread(), provider };
      const shown = render(ChatView, { props: { pane: await buildPane(plain, [userItem(plain)]) } });
      await tick();
      expect(shown.queryByLabelText('Fork from this message')).not.toBeNull();
      expect(shown.queryByLabelText('Edit message and resend from here')).not.toBeNull();
      for (const id of controls) expect(shown.queryByTestId(id), id).not.toBeNull();
      shown.unmount();

      const copy: Thread = { ...seedThread(), provider, askCopy: true };
      const view = render(ChatView, { props: { pane: await buildPane(copy, [userItem(copy)]) } });
      await tick();
      expect(view.queryByLabelText('Fork from this message')).toBeNull();
      expect(view.queryByLabelText('Edit message and resend from here')).toBeNull();
      for (const id of controls) expect(view.queryByTestId(id), id).toBeNull();
      expect(view.container.querySelector('[data-ui-surface="chat"]')?.hasAttribute('data-shell-runnable')).toBe(false);
      expect(view.getByTestId('composer-root').querySelector('textarea')?.disabled).toBe(true);
    });
  }

  // A pane already showing an assistant's thread when assistants are turned
  // off stays readable and takes nothing: the composer gives way to a line
  // saying why, kept mounted underneath for its draft, and the messages
  // offer no fork, edit or run. Desktop and compact; on again, it is as it was.
  for (const compact of [false, true]) {
    it(`shows an assistant's thread read-only while assistants are off${compact ? ' under compact' : ''}`, async () => {
      setCompactLayoutForTest(compact);
      try {
        const thread: Thread = { ...seedThread(), projectId: '', agentId: 'ops', title: 'Ops' };
        const userItem = makeItem({
          id: 'user:1', threadId: thread.id, turnIndex: 1, itemIndex: 0,
          kind: 'user_text', role: 'user', summary: 'Watch the deploy',
        });
        const view = render(ChatView, { props: { pane: await buildPane(thread, [userItem]) } });
        await tick();
        const composerHidden = () => view.getByTestId('composer-root').closest('.hidden') !== null;
        expect(view.queryByTestId('assistants-off-note')).toBeNull();
        expect(composerHidden()).toBe(false);

        applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
        await tick();
        expect(view.getByTestId('assistants-off-note').textContent?.trim()).toBe('Assistants are turned off in Settings. Turn them on to continue this thread.');
        expect(composerHidden()).toBe(true);
        expect(view.queryByLabelText('Fork from this message')).toBeNull();
        expect(view.queryByLabelText('Edit message and resend from here')).toBeNull();
        expect(view.container.querySelector('[data-ui-surface="chat"]')?.hasAttribute('data-shell-runnable')).toBe(false);
        expect(view.getByTestId('chat-header-title')).toBeInTheDocument();

        applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
        await tick();
        expect(view.queryByTestId('assistants-off-note')).toBeNull();
        expect(composerHidden()).toBe(false);
      } finally {
        setCompactLayoutForTest(false);
      }
    });
  }

  it('leaves an ordinary thread as it is while assistants are off', async () => {
    applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
    const view = render(ChatView, { props: { pane: await buildPane() } });
    await tick();
    expect(view.queryByTestId('assistants-off-note')).toBeNull();
    expect(view.getByTestId('composer-root').closest('.hidden')).toBeNull();
  });

  it('forks from a user-message action through the chat-level handler', async () => {
    const thread = seedThread();
    const userItem = makeItem({
      id: 'user:1',
      threadId: thread.id,
      turnIndex: 1,
      itemIndex: 0,
      kind: 'user_text',
      role: 'user',
      summary: 'Update one of the lines',
    });
    const pane = await buildPane(thread, [userItem]);
    const forked = {
      ...thread,
      id: 'fork-1',
      projectId: 'project-1',
      title: 'Forked thread',
    };
    mockDrafts(new Map([
      [thread.id, ''],
      [forked.id, userItem.summary],
    ]));
    const fork = setBindingMock('ForkThreadFromMessage', async () => forked);
    const pin = setBindingMock('PinThread', async () => ({
      ...forked,
      pinnedAt: 10,
      pinGroup: 0,
    }));
    setBindingMock('SwitchThread', async () => forked);

    const { getByLabelText } = render(ChatView, { props: { pane } });
    await fireEvent.click(getByLabelText('Fork from this message'));

    await waitFor(() => {
      expect(fork).toHaveBeenCalledWith(thread.id, userItem.id);
      expect(pin).toHaveBeenCalledWith('fork-1');
      expect(pane.thread?.id).toBe('fork-1');
      expect(getByLabelText('Message Input')).toHaveValue(userItem.summary);
    });
  });

  function userItem(id: string, turnIndex: number, summary: string, threadId = 'thread-1'): Item {
    return makeItem({
      id,
      threadId,
      turnIndex,
      itemIndex: 0,
      kind: 'user_text',
      role: 'user',
      summary,
    });
  }

  // Structural, not `ReturnType<typeof render>`: the testing-library
  // render result's index signature does not survive being named.
  interface EditorQueries {
    getAllByLabelText(text: string): HTMLElement[];
    getByTestId(id: string): HTMLElement;
  }

  async function openMessageEditor(
    view: EditorQueries,
    index = 0,
  ): Promise<HTMLElement> {
    await fireEvent.click(view.getAllByLabelText('Edit message and resend from here')[index]);
    await waitFor(() => expect(view.getByTestId('user-message-editor')).toBeInTheDocument());
    return view.getByTestId('user-message-editor');
  }

  async function typeInEditor(editor: HTMLElement, value: string): Promise<void> {
    const textarea = within(editor).getByLabelText('Message Input') as HTMLTextAreaElement;
    await fireEvent.input(textarea, { target: { value } });
    textarea.setSelectionRange(value.length, value.length);
    await fireEvent.select(textarea);
    await tick();
  }

  it('opens the in-place editor and closes it silently when nothing was changed', async () => {
    const thread = seedThread();
    const item = userItem('user:1', 1, 'Update one of the lines');
    const pane = await buildPane(thread, [item]);
    mockDrafts(new Map([[thread.id, '']]));
    const resend = setBindingMock('RevertConversationAndResendMessage', async () => undefined);

    const view = render(ChatView, { props: { pane } });
    await openMessageEditor(view);

    await fireEvent.click(view.getByTestId('user-message-edit-cancel'));
    await waitFor(() => expect(view.queryByTestId('user-message-editor')).toBeNull());
    expect(view.queryByText('Discard changes?')).toBeNull();
    expect(resend).not.toHaveBeenCalled();
  });

  it('edits in the composer slot under compact, with the composer hidden underneath and the row outlined', async () => {
    setCompactLayoutForTest(true);
    try {
      const thread = seedThread();
      const item = userItem('user:1', 1, 'Update one of the lines');
      const pane = await buildPane(thread, [item]);
      mockDrafts(new Map([[thread.id, '']]));

      const view = render(ChatView, { props: { pane } });
      const editor = await openMessageEditor(view);
      expect(editor).toHaveAttribute('data-placement', 'sheet');
      expect(within(view.getByTestId('composer-edit-sheet')).getByTestId('user-message-editor')).toBe(editor);
      expect(within(view.getByTestId('user-message-bubble')).queryByTestId('user-message-editor')).toBeNull();
      expect(view.getByTestId('user-message-bubble')).toHaveAttribute('data-editing', 'true');
      expect(view.getByTestId('composer-root').closest('.hidden')).not.toBeNull();

      await fireEvent.click(view.getByTestId('user-message-edit-cancel'));
      await waitFor(() => expect(view.queryByTestId('user-message-editor')).toBeNull());
      expect(view.queryByTestId('composer-edit-sheet')).toBeNull();
      expect(view.getByTestId('composer-root').closest('.hidden')).toBeNull();
      expect(view.getByTestId('user-message-bubble')).not.toHaveAttribute('data-editing');
    } finally {
      setCompactLayoutForTest(false);
    }
  });

  it('confirms before discarding an edited message', async () => {
    const thread = seedThread();
    const item = userItem('user:1', 1, 'Update one of the lines');
    const pane = await buildPane(thread, [item]);
    mockDrafts(new Map([[thread.id, '']]));

    const view = render(ChatView, { props: { pane } });
    const editor = await openMessageEditor(view);
    await typeInEditor(editor, 'Update TWO of the lines');

    await fireEvent.click(view.getByTestId('user-message-edit-cancel'));
    await view.findByText('Discard changes?');
    expect(view.queryByTestId('user-message-editor')).toBeInTheDocument();

    await fireEvent.click(view.getByText('Discard'));
    await waitFor(() => expect(view.queryByTestId('user-message-editor')).toBeNull());
  });

  it('reverts and resends directly when no background work would be killed', async () => {
    const thread = seedThread();
    const item = userItem('user:1', 1, 'Update one of the lines');
    const pane = await buildPane(thread, [item]);
    mockDrafts(new Map([[thread.id, 'untouched composer work']]));
    setBindingMock('CountRunningBackgroundTasks', async () => 0);
    const resend = setBindingMock('RevertConversationAndResendMessage', async () => undefined);

    const view = render(ChatView, { props: { pane } });
    const editor = await openMessageEditor(view);
    await typeInEditor(editor, 'Update TWO of the lines');
    await fireEvent.click(view.getByTestId('user-message-edit-send'));

    await waitFor(() => {
      expect(resend).toHaveBeenCalledWith(
        thread.id,
        item.id,
        {
          content: 'Update TWO of the lines',
          attachmentIds: [],
          sendId: expect.stringMatching(/^[0-9a-f-]{36}$/),
          killRunningBackgroundTasks: false,
        },
      );
    });
    // Success ends the flow; the truncate + the resent message are the
    // confirmation, so there is no dialog and no toast.
    await waitFor(() => expect(view.queryByTestId('user-message-editor')).toBeNull());
    expect(view.queryByText('Revert to this message?')).toBeNull();
    // The composer's own draft was never in this flow's way.
    expect(view.getAllByLabelText('Message Input')[0]).toHaveValue('untouched composer work');
  });

  it('gates the resend behind a kill confirmation when background tasks are running', async () => {
    const thread = seedThread();
    const item = userItem('user:1', 1, 'Update one of the lines');
    const pane = await buildPane(thread, [item]);
    mockDrafts(new Map([[thread.id, '']]));
    setBindingMock('CountRunningBackgroundTasks', async () => 2);
    const resend = setBindingMock('RevertConversationAndResendMessage', async () => undefined);

    const view = render(ChatView, { props: { pane } });
    await openMessageEditor(view);
    await fireEvent.click(view.getByTestId('user-message-edit-send'));

    await view.findByText('Revert to this message?');
    expect(view.getByText(/kills 2 running background tasks/)).toBeInTheDocument();
    expect(resend).not.toHaveBeenCalled();

    await fireEvent.click(within(view.getByRole('dialog')).getByText('Revert & send'));
    await waitFor(() => {
      expect(resend).toHaveBeenCalledWith(
        thread.id,
        item.id,
        {
          content: 'Update one of the lines',
          attachmentIds: [],
          sendId: expect.stringMatching(/^[0-9a-f-]{36}$/),
          killRunningBackgroundTasks: true,
        },
      );
    });
  });

  // An edit open on an assistant's message when its computer turns
  // assistants off closes, and so does its kill confirmation: nothing is
  // reverted or sent, and the edited text waits in the composer's draft for
  // when they are back. Desktop and compact.
  for (const compact of [false, true]) {
    for (const confirming of [false, true]) {
      it(`closes an open edit${confirming ? ' and its confirmation' : ''} keeping the text when assistants go off${compact ? ' under compact' : ''}`, async () => {
        setCompactLayoutForTest(compact);
        try {
          const thread: Thread = { ...seedThread(), projectId: '', agentId: 'ops', title: 'Ops' };
          const item = userItem('user:1', 1, 'Update one of the lines', thread.id);
          const pane = await buildPane(thread, [item]);
          mockDrafts(new Map([[thread.id, '']]));
          const saved: string[] = [];
          setBindingMock('SaveDraft', async (_threadId: string, content: string) => { saved.push(content); });
          setBindingMock('CountRunningBackgroundTasks', async () => (confirming ? 1 : 0));
          const resend = setBindingMock('RevertConversationAndResendMessage', async () => undefined);

          const view = render(ChatView, { props: { pane } });
          const editor = await openMessageEditor(view);
          await typeInEditor(editor, 'Update TWO of the lines');
          if (confirming) {
            await fireEvent.click(view.getByTestId('user-message-edit-send'));
            await view.findByText('Revert to this message?');
          }

          applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
          await waitFor(() => expect(view.queryByTestId('user-message-editor')).toBeNull());
          await waitFor(() => expect(view.queryByText('Revert to this message?')).toBeNull());
          await waitFor(() => expect(view.getAllByLabelText('Message Input')[0]).toHaveValue('Update TWO of the lines'));
          await waitFor(() => expect(saved.at(-1)).toBe('Update TWO of the lines'));
          expect(view.getByTestId('assistants-off-note')).toBeInTheDocument();
          expect(resend).not.toHaveBeenCalled();
        } finally {
          setCompactLayoutForTest(false);
        }
      });
    }
  }

  it('declining the kill confirmation returns to the editor with the edit intact', async () => {
    const thread = seedThread();
    const item = userItem('user:1', 1, 'Update one of the lines');
    const pane = await buildPane(thread, [item]);
    mockDrafts(new Map([[thread.id, '']]));
    setBindingMock('CountRunningBackgroundTasks', async () => 1);
    const resend = setBindingMock('RevertConversationAndResendMessage', async () => undefined);

    const view = render(ChatView, { props: { pane } });
    const editor = await openMessageEditor(view);
    await typeInEditor(editor, 'Update TWO of the lines');
    await fireEvent.click(view.getByTestId('user-message-edit-send'));
    await view.findByText('Revert to this message?');

    await fireEvent.click(within(view.getByRole('dialog')).getByText('Cancel'));
    await waitFor(() => expect(view.queryByText('Revert to this message?')).toBeNull());
    expect(resend).not.toHaveBeenCalled();
    expect(within(view.getByTestId('user-message-editor')).getByLabelText('Message Input'))
      .toHaveValue('Update TWO of the lines');
  });

  it('returns to the editor when a guard refuses before anything was committed', async () => {
    const thread = seedThread();
    const item = userItem('user:1', 1, 'Update one of the lines');
    const pane = await buildPane(thread, [item]);
    mockDrafts(new Map([[thread.id, '']]));
    setBindingMock('CountRunningBackgroundTasks', async () => 0);
    setBindingMock('RevertConversationAndResendMessage', async () => {
      throw new Error('revert and resend: thread is busy');
    });

    const view = render(ChatView, { props: { pane } });
    const editor = await openMessageEditor(view);
    await typeInEditor(editor, 'Update TWO of the lines');
    await fireEvent.click(view.getByTestId('user-message-edit-send'));

    // The anchor row survived, so nothing happened: the editor comes back
    // with the user's text rather than dumping it. Both assertions live
    // inside the waitFor: the input holds the same value while the flow
    // is still executing, so the value alone cannot prove the editor was
    // handed back — the re-enabled Send button is the discriminator.
    await waitFor(() => {
      expect(within(view.getByTestId('user-message-editor')).getByLabelText('Message Input'))
        .toHaveValue('Update TWO of the lines');
      expect(view.getByTestId('user-message-edit-send')).not.toBeDisabled();
    });
  });

  it('hands the message to the composer when the revert committed but the resend failed', async () => {
    const thread = seedThread();
    const item = userItem('user:1', 1, 'Update one of the lines');
    const pane = await buildPane(thread, [item]);
    mockDrafts(new Map([[thread.id, '']]));
    setBindingMock('CountRunningBackgroundTasks', async () => 0);
    setBindingMock('RevertConversationAndResendMessage', async () => {
      // The backend truncated, then the send failed. Mirror the committed
      // revert the way the WIRE delivers it — through the event handler,
      // which truncates the panes AND records the draftPendingResend
      // marker the failure handler consults — and leave the merged
      // crash-copy draft behind for the composer to pick up.
      applyUserMessageReverted({
        threadId: item.threadId,
        userItemId: item.id,
        turnIndex: item.turnIndex,
        keptAnchorTurnItemIds: [],
        draftPendingResend: true,
      });
      mockDrafts(new Map([[thread.id, 'Update TWO of the lines']]));
      throw new Error('revert and resend: resend failed: provider died');
    });

    const view = render(ChatView, { props: { pane } });
    const editor = await openMessageEditor(view);
    await typeInEditor(editor, 'Update TWO of the lines');
    await fireEvent.click(view.getByTestId('user-message-edit-send'));

    await waitFor(() => expect(view.queryByTestId('user-message-editor')).toBeNull());
    await waitFor(() => {
      expect(view.getByLabelText('Message Input')).toHaveValue('Update TWO of the lines');
    });
  });

  it('locks every edit button for the whole flow, starting at preflight', async () => {
    const thread = seedThread();
    const userA = userItem('user:1', 1, 'first prompt');
    const userB = userItem('user:2', 2, 'second prompt');
    const pane = await buildPane(thread, [userA, userB]);
    mockDrafts(new Map([[thread.id, '']]));
    // Deferred count keeps the flow parked in 'preflight' so the test can
    // observe the lock across the window where a busy-id-set-at-execute
    // shape would have swallowed the click.
    let resolveCount: (n: number) => void = () => {};
    setBindingMock(
      'CountRunningBackgroundTasks',
      () => new Promise<number>((resolve) => { resolveCount = resolve; }),
    );
    const resend = setBindingMock('RevertConversationAndResendMessage', async () => undefined);

    const view = render(ChatView, { props: { pane } });
    const buttons = view.getAllByLabelText('Edit message and resend from here');
    expect(buttons).toHaveLength(2);

    // Opening the editor on one row already locks the other.
    await openMessageEditor(view, 0);
    expect(buttons[1]).toBeDisabled();

    await fireEvent.click(view.getByTestId('user-message-edit-send'));
    expect(buttons[1]).toBeDisabled();
    await fireEvent.click(buttons[1]);

    resolveCount(0);
    await waitFor(() => {
      expect(resend).toHaveBeenCalledWith(thread.id, userA.id, {
        content: 'first prompt',
        attachmentIds: [],
        sendId: expect.stringMatching(/^[0-9a-f-]{36}$/),
        killRunningBackgroundTasks: false,
      });
    });
    expect(resend).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(buttons[1]).not.toBeDisabled());
  });

  it('voids the edit flow when the anchor row disappears through another path', async () => {
    const thread = seedThread();
    const item = userItem('user:1', 1, 'Update one of the lines');
    const pane = await buildPane(thread, [item]);
    mockDrafts(new Map([[thread.id, '']]));
    const resend = setBindingMock('RevertConversationAndResendMessage', async () => undefined);

    const view = render(ChatView, { props: { pane } });
    await openMessageEditor(view);

    // A concurrent revert reflected from a second pane.
    pane.removeRevertedItems(item.turnIndex, []);
    await waitFor(() => expect(view.queryByTestId('user-message-editor')).toBeNull());
    expect(resend).not.toHaveBeenCalled();
  });

  it('keeps the flow alive while executing, and suspends the composer send', async () => {
    const thread = seedThread();
    const item = userItem('user:1', 1, 'Update one of the lines');
    const pane = await buildPane(thread, [item]);
    // A composer that WOULD be sendable, so the suspension is what
    // disables it rather than an empty draft.
    mockDrafts(new Map([[thread.id, 'composer work']]));
    setBindingMock('CountRunningBackgroundTasks', async () => 0);
    let resolveResend: () => void = () => {};
    setBindingMock(
      'RevertConversationAndResendMessage',
      () => new Promise<void>((resolve) => { resolveResend = resolve; }),
    );

    const view = render(ChatView, { props: { pane } });
    await waitFor(() => expect(view.getByTestId('composer-send')).not.toBeDisabled());
    await openMessageEditor(view);
    await fireEvent.click(view.getByTestId('user-message-edit-send'));
    await waitFor(() => expect(view.getByTestId('composer-send')).toBeDisabled());
    // Disabled, NOT flipped to Stop: there is no turn to interrupt and an
    // interrupt would race the backend's own locked revert.
    expect(view.queryByTestId('composer-interrupt')).toBeNull();

    // The truncation lands mid-RPC — that is our own event, not an
    // invalidation, so the flow must survive it and end on the resolve.
    applyUserMessageReverted({
      threadId: item.threadId,
      userItemId: item.id,
      turnIndex: item.turnIndex,
      keptAnchorTurnItemIds: [],
      draftPendingResend: true,
    });
    await tick();
    expect(view.getByTestId('composer-send')).toBeDisabled();

    resolveResend();
    await waitFor(() => expect(view.getByTestId('composer-send')).not.toBeDisabled());
  });

  it('voids the edit flow on a thread switch', async () => {
    const thread = seedThread();
    const other: Thread = { ...seedThread(), id: 'thread-2', title: 'Other thread' };
    const item = userItem('user:1', 1, 'Update one of the lines');
    const pane = await buildPane(thread, [item]);
    mockDrafts(new Map([[thread.id, ''], [other.id, '']]));
    const deleteAttachment = setBindingMock('DeleteAttachment', async () => {});
    const resend = setBindingMock('RevertConversationAndResendMessage', async () => undefined);

    const view = render(ChatView, { props: { pane } });
    await openMessageEditor(view);

    installThreadSwitchMocks(other, []);
    await pane.switchThread(other);
    await waitFor(() => expect(view.queryByTestId('user-message-editor')).toBeNull());
    expect(resend).not.toHaveBeenCalled();
    // Nothing was uploaded inside this edit, so nothing is deleted.
    expect(deleteAttachment).not.toHaveBeenCalled();
  });

  it('dims exactly the rows the committed revert will destroy', async () => {
    const thread = seedThread();
    const before = userItem('user:0', 0, 'earlier prompt');
    const anchor = userItem('user:1', 1, 'anchor prompt');
    const sameTurnAfter = makeItem({
      id: 'assistant:1',
      threadId: thread.id,
      turnIndex: 1,
      itemIndex: 1,
      kind: 'assistant_text',
      role: 'assistant',
      summary: 'an answer',
    });
    const laterTurn = userItem('user:2', 2, 'later prompt');
    const pane = await buildPane(thread, [before, anchor, sameTurnAfter, laterTurn]);
    mockDrafts(new Map([[thread.id, '']]));
    setBindingMock('CountRunningBackgroundTasks', async () => 0);
    setBindingMock('RevertConversationAndResendMessage', () => new Promise<void>(() => {}));

    const view = render(ChatView, { props: { pane } });
    const rows = () => Array.from(
      view.container.querySelectorAll<HTMLElement>('[data-row-index]'),
    ).map((row) => row.classList.contains('chat-row-pending-cut'));

    // Nothing is dimmed while the editor is merely open: nothing is being
    // destroyed yet.
    await openMessageEditor(view, 1);
    expect(rows()).toEqual([false, false, false, false]);

    await fireEvent.click(view.getByTestId('user-message-edit-send'));
    // Strictly after the anchor in DISPLAY order — the same-turn row that
    // PRECEDES it (here, the anchor itself) is not doomed, which is why
    // the comparison is positional rather than per-turn.
    await waitFor(() => expect(rows()).toEqual([false, false, true, true]));
  });

  it('renders TerminalView instead of the chat surface for terminal-mode threads', async () => {
    // Terminal threads swap the WHOLE surface. No chat header, composer, or
    // timeline mounts; no provider session is started.
    setBindingMock('ListTerminals', async () => []);
    setBindingMock('OpenTerminal', async (threadID: string) => ({
      terminalID: 't1',
      threadID,
      summary: {
        terminalID: 't1', threadID, shell: '/bin/bash', cwd: '/tmp',
        rows: 24, cols: 80, pid: 1, startedAt: 0, running: true,
        exitCode: 0, exitReason: '',
      },
    }));
    setBindingMock('GetTerminalReplay', async () => '');
    const pane = await buildPane({ ...seedThread(), mode: 'terminal' });
    const { getByTestId, queryByTestId, container } = render(ChatView, { props: { pane } });
    // TerminalView mounts behind an {#await} of its (preloaded) module.
    await waitFor(() => {
      expect(container.querySelector('[data-ui-surface="terminal"]')).not.toBeNull();
    });
    expect(getByTestId('terminal-pane-close')).toBeInTheDocument();
    // The chat machinery must be absent — proves the branch replaces, not overlays.
    expect(queryByTestId('chat-header')).toBeNull();
    expect(queryByTestId('composer-overlay')).toBeNull();
  });

  it('does not blur or dim the timeline for pending composer prompts', async () => {
    const pane = await buildPane(seedThread());
    pane.addApproval({
      requestId: 'approval-1',
      threadId: pane.threadId ?? 'thread-1',
      kind: 'command',
      toolName: 'Bash',
      title: 'Approve command',
      description: 'Allow bash?',
      input: { command: 'pwd' },
    });

    const { getByTestId, queryByTestId } = render(ChatView, { props: { pane } });
    await tick();

    expect(getByTestId('composer-pending-approval')).toBeInTheDocument();
    expect(queryByTestId('pending-prompt-scrim')).toBeNull();
  });

  it('renders a minimal placeholder when no thread is selected', async () => {
    const pane = createThreadPane();
    const { queryByTestId, getByText } = render(ChatView, { props: { pane } });
    await tick();
    expect(queryByTestId('chat-header')).toBeNull();
    expect(queryByTestId('chat-empty')).not.toBeNull();
    expect(getByText('Select a thread or create a new one to get started.')).toBeInTheDocument();
  });

  it('lets the app shell own the ground behind transparent chat states', async () => {
    const activePane = await buildPane();
    const active = render(ChatView, { props: { pane: activePane } });
    await tick();

    expect(active.getByTestId('chat-timeline-surface')).toHaveClass('bg-transparent');
    active.unmount();

    const emptyPane = createThreadPane();
    const empty = render(ChatView, { props: { pane: emptyPane } });
    await tick();

    expect(empty.getByTestId('chat-empty')).toHaveClass('bg-transparent');
    expect(appCss).toMatch(/\.app-shell\s*\{[^}]*background:\s*var\(--surface-0\)/);
  });

  it('does not reintroduce a global blended app overlay', () => {
    expect(appCss).not.toMatch(/body::before/);
    expect(appCss).not.toMatch(/body::after/);
    expect(appCss).not.toMatch(/mix-blend-mode/);
    expect(appCss).not.toMatch(/repeating-linear-gradient/);
  });

  // A flag raised on a thread, as its row update lands in the sidebar.
  function updateThreadAttentionForTest(id: string, at: number): void {
    const row = getThreads().find((thread) => thread.id === id)!;
    syncThreadRow({ ...row, updatedAt: at, attention: { kind: 'decision', reason: 'r', at } });
  }

  // A MarkThreadReadShown mock whose calls stay in flight until the test
  // settles them, so a test can act while a write is outstanding.
  function heldMarkRead() {
    const settles: Array<() => void> = [];
    const markRead = setBindingMock('MarkThreadReadShown', () => new Promise<void>((settle) => { settles.push(settle); }));
    return {
      markRead,
      async settleAll() {
        while (settles.length > 0) {
          settles.shift()!();
          await tick();
          await Promise.resolve();
        }
      },
    };
  }
  const calledIds = (markRead: { mock: { calls: unknown[][] } }) => markRead.mock.calls.map((call) => call[0]);

  it('marks the active thread read locally and sends at most two writes for a burst of settles', async () => {
    vi.useFakeTimers();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const held = heldMarkRead();

      vi.setSystemTime(1_000);
      render(ChatView, { props: { pane } });
      await tick();
      expect(held.markRead).toHaveBeenCalledTimes(1);
      expect(held.markRead).toHaveBeenLastCalledWith('thread-1', 1_000);
      expect(getThreads()[0]?.lastReadAt).toBe(1_000);
      // The pane attention-dot overlay reads lastReadAt from pane.thread;
      // the sidebar reads it from the global threads registry. Both move.
      expect(pane.thread?.lastReadAt).toBe(1_000);

      // Five turns settle while the first write is in flight.
      for (let n = 1; n <= 5; n += 1) {
        vi.setSystemTime(1_000 + n * 10);
        pane.replaceThread({ ...pane.thread!, updatedAt: 1_000 + n * 10, latestTurnCompletedAt: 1_000 + n * 10 });
        await tick();
      }
      expect(getThreads()[0]?.lastReadAt).toBe(1_050);
      expect(held.markRead).toHaveBeenCalledTimes(1);

      await held.settleAll();
      expect(calledIds(held.markRead)).toEqual(['thread-1', 'thread-1']);
      expect(held.markRead).toHaveBeenLastCalledWith('thread-1', 1_050);
    } finally {
      vi.useRealTimers();
    }
  });

  it('persists every thread a pane reads, even when it moves on while a write is in flight', async () => {
    const threads = ['a', 'b', 'c'].map((tag) => ({ ...seedThread(), id: `thread-${tag}`, latestTurnCompletedAt: 1_000, lastReadAt: 500 }));
    setBindingMock('ListThreads', async () => threads);
    await loadSidebarCatalogs();
    const pane = await buildPane(threads[0]);
    setBindingMock('SwitchThread', async (id: unknown) => threads.find((thread) => thread.id === id));
    const held = heldMarkRead();
    render(ChatView, { props: { pane } });
    await tick();
    expect(calledIds(held.markRead)).toEqual(['thread-a']);

    await pane.switchThread(threads[1]);
    await tick();
    await pane.switchThread(threads[2]);
    await tick();
    await held.settleAll();

    // A switch's reply carries the row's older marker, which the pane reads
    // again; what matters is that no thread's read is lost.
    expect(new Set(calledIds(held.markRead))).toEqual(new Set(['thread-a', 'thread-b', 'thread-c']));
  });

  // The second read is earned while the first write is in flight; the pane
  // closes before that write settles, and the read still reaches the
  // thread's computer.
  it('persists a read the pane earned before it closed, while a write was in flight', async () => {
    vi.useFakeTimers();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const held = heldMarkRead();
      vi.setSystemTime(1_000);
      const view = render(ChatView, { props: { pane } });
      await tick();
      expect(held.markRead).toHaveBeenCalledTimes(1);

      vi.setSystemTime(2_000);
      pane.replaceThread({ ...pane.thread!, updatedAt: 2_000, latestTurnCompletedAt: 2_000 });
      await tick();
      view.unmount();
      await held.settleAll();

      expect(calledIds(held.markRead)).toEqual(['thread-1', 'thread-1']);
    } finally {
      vi.useRealTimers();
    }
  });

  // The same read, but this screen marks the thread unread from the sidebar
  // before the first write's reply returns: the read the closed pane owed
  // is dropped, so the unread stands.
  it('drops the read a closed pane owed when the thread is marked unread before the write settles', async () => {
    vi.useFakeTimers();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const held = heldMarkRead();
      vi.setSystemTime(1_000);
      const view = render(ChatView, { props: { pane } });
      await tick();
      expect(held.markRead).toHaveBeenCalledTimes(1);

      vi.setSystemTime(2_000);
      pane.replaceThread({ ...pane.thread!, updatedAt: 2_000, latestTurnCompletedAt: 2_000 });
      await tick();
      view.unmount();
      setBindingMock('MarkThreadUnread', async () => undefined);
      await markThreadUnread('thread-1');
      await held.settleAll();

      expect(calledIds(held.markRead)).toEqual(['thread-1']);
      expect(getThreads().find((t) => t.id === 'thread-1')?.lastReadAt).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it('holds a read until its computer answers the grant, then persists it once', async () => {
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      // The manifest has not answered: every grant is pending.
      __resetScopesForTest();
      expect(pageGrantsKnown()).toBe(false);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      render(ChatView, { props: { pane } });
      await tick();
      await Promise.resolve();
      expect(markRead).not.toHaveBeenCalled();
      expect(pane.thread?.lastReadAt).toBeGreaterThanOrEqual(1_000);

      setPageGrantsFromBootstrap(false);
      await waitFor(() => expect(markRead).toHaveBeenCalledTimes(1));
      await tick();
      await Promise.resolve();
      expect(markRead).toHaveBeenCalledTimes(1);
    } finally {
      resetToLocalPage();
    }
  });

  it('keeps a read local on a device whose grant refuses it', async () => {
    await pairViewOnly();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      render(ChatView, { props: { pane } });
      await tick();
      expect(pane.thread?.lastReadAt).toBeGreaterThanOrEqual(1_000);
      await Promise.resolve();
      expect(markRead).not.toHaveBeenCalled();
    } finally {
      resetToLocalPage();
    }
  });

  // A thread with no completed turn to read up to (an interruption, or an
  // orphan error) must stamp the read at now.
  it.each([
    ['interrupted', 'hasIncompleteTurn'],
    ['failed', 'hasFailedTurn'],
  ] as const)('clears %s read state locally when the thread is opened', async (_state, flag) => {
    vi.useFakeTimers();
    try {
      const thread = { ...seedThread(), [flag]: true };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});

      vi.setSystemTime(1_000);
      render(ChatView, { props: { pane } });
      await tick();

      expect(markRead).toHaveBeenCalledTimes(1);
      expect(markRead).toHaveBeenLastCalledWith('thread-1', 1_000);
      expect(getThreads()[0]?.lastReadAt).toBe(1_000);
      expect(getThreads()[0]?.[flag]).toBe(false);
      expect(pane.thread?.[flag]).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  // A never-tracked thread (no marker, which reads as read) with nothing
  // to read asks its computer for a baseline, so the first news after the
  // person looked is unread. Nothing local changes and nothing is claimed.
  it('asks for a baseline for a never-tracked thread with nothing to read', async () => {
    const thread = { ...seedThread(), lastReadAt: undefined, latestTurnCompletedAt: undefined };
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = await buildPane(thread);
    let claimed: boolean | undefined;
    const markRead = setBindingMock('MarkThreadReadShown', async () => { claimed = pendingLocalReadMarker('thread-1').held; });
    render(ChatView, { props: { pane } });
    await tick();

    expect(markRead).toHaveBeenCalledTimes(1);
    expect(markRead).toHaveBeenLastCalledWith('thread-1', 0);
    expect(claimed).toBe(false);
    expect(pane.thread?.lastReadAt).toBeUndefined();
  });

  // A row from a computer that predates the error time can say Failed with
  // nothing newer than the marker to read up to. The read clears the pill
  // and keeps the marker where it was.
  it('keeps the local read marker when a forced read has no newer target', async () => {
    const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_500, hasFailedTurn: true };
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = await buildPane(thread);
    const markRead = setBindingMock('MarkThreadReadShown', async () => {});
    render(ChatView, { props: { pane } });
    await tick();

    expect(markRead).toHaveBeenLastCalledWith('thread-1', 1_000);
    expect(pane.thread?.lastReadAt).toBe(1_500);
    expect(pane.thread?.hasFailedTurn).toBe(false);
  });

  // The claim holds the marker the pane kept, not the target it sent: a
  // full row arriving mid-call with an older marker must not merge the
  // marker down to the target and bring back a flag the person saw.
  it('holds the kept marker, not the forced read\'s older target, against a row arriving mid-call', async () => {
    const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_500, hasFailedTurn: true };
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = await buildPane(thread);
    let settle!: () => void;
    const markRead = setBindingMock('MarkThreadReadShown', () => new Promise<void>((resolve) => { settle = resolve; }));
    render(ChatView, { props: { pane } });
    await tick();

    expect(markRead).toHaveBeenLastCalledWith('thread-1', 1_000);
    expect(pendingLocalReadMarker('thread-1')).toEqual({ held: true, lastReadAt: 1_500 });
    const row = getThreads().find((t) => t.id === 'thread-1')!;
    syncThreadRow({ ...row, lastReadAt: 1_000, updatedAt: 1_300, attention: { kind: 'decision', reason: 'r', at: 1_300 } });
    const merged = getThreads().find((t) => t.id === 'thread-1')!;
    expect(merged.lastReadAt).toBe(1_500);
    expect(pendingAttention(merged)).toBeNull();
    settle();
  });

  // A Failed pill that arrives live, from an error with no turn of its own,
  // comes with the error's stored time, and the read that clears it
  // carries that time: an older completion would leave the computer's
  // Failed in place, and the browser's clock is not the computer's.
  it('reads a live error notice through the error time it carries, past an older completion', async () => {
    const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_000 };
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = await buildPane(thread);
    const markRead = setBindingMock('MarkThreadReadShown', async () => {});
    render(ChatView, { props: { pane } });
    await tick();
    expect(markRead).not.toHaveBeenCalled();

    applyThreadErrorNotice({ threadId: 'thread-1', itemId: 'error-1', errorAt: 1_500 });
    await tick();

    expect(markRead).toHaveBeenLastCalledWith('thread-1', 1_500);
    expect(pane.thread?.hasFailedTurn).toBe(false);
  });

  it('reads a second error that lands while Failed is already lit through its own time', async () => {
    const thread = { ...seedThread(), id: 'thread-failed', latestTurnCompletedAt: 1_000, lastReadAt: 1_000, hasFailedTurn: true, newestTurnErrorAt: 1_500 };
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    registerPaneForTest('main', createThreadPane({ paneId: 'main' }));
    const pane = await buildPane(thread, [], 'background');
    focusPane('main');
    const markRead = setBindingMock('MarkThreadReadShown', async () => {});
    render(ChatView, { props: { pane } });
    await tick();

    applyThreadErrorNotice({ threadId: 'thread-failed', itemId: 'error-2', errorAt: 1_800 });
    await tick();
    expect(markRead).not.toHaveBeenCalled();
    focusPane('background');
    await tick();

    expect(markRead).toHaveBeenCalledTimes(1);
    expect(markRead).toHaveBeenLastCalledWith('thread-failed', 1_800);
  });

  it('sends the error notice\'s time, not a browser clock ahead of the computer', async () => {
    vi.useFakeTimers();
    try {
      const thread = { ...seedThread(), lastReadAt: 500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      vi.setSystemTime(10_000_000);
      render(ChatView, { props: { pane } });
      await tick();
      expect(markRead).not.toHaveBeenCalled();

      applyThreadErrorNotice({ threadId: 'thread-1', itemId: 'error-1', errorAt: 1_500 });
      await tick();

      expect(markRead).toHaveBeenCalledTimes(1);
      expect(markRead).toHaveBeenLastCalledWith('thread-1', 1_500);
    } finally {
      vi.useRealTimers();
    }
  });

  // Two computers claiming the thread make the owner lookup throw. The
  // read fails as a rejection, so the pane's next read, once the claim is
  // settled, still persists.
  it('persists a later read after an owner lookup that threw', async () => {
    vi.useFakeTimers();
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      // A settled claim re-reads the thread from its owner, which by then
      // holds a newer completion.
      setBindingMock('GetThread', async () => ({ ...thread, latestTurnCompletedAt: 2_000 }));
      noteThread('thread-1', HOME_BACKEND, 5);
      noteThread('thread-1', 'laptop', 5);
      expect(() => threadOwner('thread-1')).toThrow('Two computers claim');

      render(ChatView, { props: { pane } });
      await vi.advanceTimersByTimeAsync(0);
      expect(markRead).not.toHaveBeenCalled();
      expect(consoleError).toHaveBeenCalledWith('Failed to mark thread read:', expect.any(Error));

      noteThread('thread-1', HOME_BACKEND, 6);
      await vi.advanceTimersByTimeAsync(200);

      expect(markRead).toHaveBeenLastCalledWith('thread-1', 2_000);
    } finally {
      consoleError.mockRestore();
      vi.useRealTimers();
    }
  });

  it('reads an attention flag raised after the last read when the thread is opened', async () => {
    vi.useFakeTimers();
    try {
      const thread = { ...seedThread(), lastReadAt: 500, latestTurnCompletedAt: 400, attention: { kind: 'decision' as const, reason: 'r', at: 2_000 } };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});

      vi.setSystemTime(1_000);
      render(ChatView, { props: { pane } });
      await tick();

      expect(markRead).toHaveBeenCalledTimes(1);
      expect(getThreads()[0]?.lastReadAt).toBe(2_000);
      expect(pendingAttention(getThreads()[0]!)).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('clamps the local read marker to the latest completed turn', async () => {
    vi.useFakeTimers();
    try {
      const latestTurnCompletedAt = 2_000;
      const thread = { ...seedThread(), latestTurnCompletedAt };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      setBindingMock('MarkThreadReadShown', async () => {});

      vi.setSystemTime(1_000);
      render(ChatView, { props: { pane } });
      await tick();

      expect(getThreads()[0]?.lastReadAt).toBe(latestTurnCompletedAt);
    } finally {
      vi.useRealTimers();
    }
  });

  it('leaves an unfocused pane unread when a turn completes on its thread', async () => {
    vi.useFakeTimers();
    try {
      // Two panes: 'main' is focused (the panes store's default),
      // 'background' is mounted but not focused. A turn completes on
      // the background pane's thread; the attention dot must stay
      // because the user hasn't actually seen it yet.
      const focusedThread = { ...seedThread(), id: 'thread-focused', latestTurnCompletedAt: 500 };
      const backgroundThread = { ...seedThread(), id: 'thread-background', latestTurnCompletedAt: 1_000 };
      setBindingMock('ListThreads', async () => [focusedThread, backgroundThread]);
      await loadSidebarCatalogs();

      // Register a 'main' pane so we can actually focus it; focusPane
      // is a no-op if the target isn't in the registry.
      const mainPane = createThreadPane({ paneId: 'main' });
      registerPaneForTest('main', mainPane);
      const backgroundPane = await buildPane(backgroundThread, [], 'background');
      // buildPane focuses the pane it just built; flip focus back to
      // 'main' so the background pane is genuinely unfocused. Set the
      // markRead spy AFTER buildPane because buildPane installs its own
      // no-op MarkThreadRead mock.
      focusPane('main');
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});

      vi.setSystemTime(1_000);
      render(ChatView, { props: { pane: backgroundPane } });
      await tick();

      // No auto read-mark fires because the pane isn't focused.
      expect(markRead).not.toHaveBeenCalled();
      expect(backgroundPane.thread?.lastReadAt).toBeUndefined();
      expect(getThreads().find((t) => t.id === 'thread-background')?.lastReadAt).toBeUndefined();

      // A new turn completes on the background pane's thread.
      vi.setSystemTime(2_000);
      backgroundPane.replaceThread({
        ...backgroundPane.thread!,
        latestTurnCompletedAt: 2_000,
        updatedAt: 2_000,
      });
      await tick();

      // Still no read-mark — the user hasn't focused the pane yet.
      expect(markRead).not.toHaveBeenCalled();
      expect(backgroundPane.thread?.lastReadAt).toBeUndefined();

      // User focuses the background pane. The read-mark fires now.
      focusPane('background');
      await tick();

      expect(markRead).toHaveBeenCalledTimes(1);
      expect(markRead).toHaveBeenLastCalledWith('thread-background', 2_000);
      expect(backgroundPane.thread?.lastReadAt).toBe(2_000);
    } finally {
      vi.useRealTimers();
    }
  });

  it('does not rewrite read state when the active thread is already read', async () => {
    const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_500 };
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = await buildPane(thread);
    const markRead = setBindingMock('MarkThreadReadShown', async () => {});

    render(ChatView, { props: { pane } });
    await tick();

    expect(getThreads()[0]?.lastReadAt).toBe(1_500);
    expect(markRead).not.toHaveBeenCalled();
  });

  it('re-marks read when a stale thread replace reverts the read marker', async () => {
    vi.useFakeTimers();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});

      vi.setSystemTime(2_000);
      render(ChatView, { props: { pane } });
      await tick();
      expect(markRead).not.toHaveBeenCalled();

      // A wholesale replace from a stale backend snapshot drags
      // lastReadAt behind the completion again. The completion state is
      // unchanged, so a dedup marker keyed only on completions would
      // skip this revert forever and the "Completed" pill would stick
      // on the focused pane.
      pane.replaceThread({ ...pane.thread!, lastReadAt: 500 });
      await tick();

      expect(markRead).toHaveBeenCalledTimes(1);
      expect(markRead).toHaveBeenLastCalledWith('thread-1', 1_000);
      expect(pane.thread?.lastReadAt).toBe(1_000);
      expect(getThreads()[0]?.lastReadAt).toBe(1_000);
    } finally {
      vi.useRealTimers();
    }
  });

  it('marks read from the settled turn when the thread row completion is stale', async () => {
    vi.useFakeTimers();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});

      vi.setSystemTime(2_500);
      render(ChatView, { props: { pane } });
      await tick();
      expect(markRead).not.toHaveBeenCalled();

      // Transport-gap recovery: the final turn_completed fell into the
      // gap, so pane.thread.latestTurnCompletedAt is stale while
      // refreshFromBackend rehydrated the settled turn with the real
      // completion. The read target must follow the newest completion
      // knowledge, not prefer the defined-but-stale thread row value.
      pane.settleTurn({
        turnId: 'turn-missed',
        turnIndex: 3,
        startedAt: 1_900,
        completedAt: 2_000,
        stopReason: 'end_turn',
        assistantMessageId: null,
        tokenUsage: null,
        aborted: false,
        errorMessage: '',
      });
      await tick();

      expect(markRead).toHaveBeenCalledTimes(1);
      expect(markRead).toHaveBeenLastCalledWith('thread-1', 2_000);
      expect(pane.thread?.lastReadAt).toBe(2_000);
      expect(getThreads()[0]?.lastReadAt).toBe(2_000);
    } finally {
      vi.useRealTimers();
    }
  });

  it('clears a stale sidebar error status once the thread is open', async () => {
    const thread = seedThread();
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = await buildPane(thread);
    projectThreadError('thread-1');

    render(ChatView, { props: { pane } });
    await tick();

    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  it('clears a stale sidebar interrupted status once the thread is open', async () => {
    const thread = seedThread();
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = await buildPane(thread);
    projectTurnStarted('thread-1', 'turn-1', 0, 0);
    projectTurnCompleted('thread-1', 'turn-1', { aborted: true });

    render(ChatView, { props: { pane } });
    await tick();

    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  // The read mark needs the person to see the focused pane: the page
  // visible and its window in front. App.svelte installs the listeners
  // that track both (installScreenPresence); this drives them as the
  // browser does, through document.hidden, hasFocus and their events. Each
  // change raises only its own event: a focus change `focus` or `blur` on
  // the window, a visibility change `visibilitychange` on the document, so
  // a test fails when any one listener is missing. `missEdge` changes the
  // document without its event, as a platform that drops one would.
  function controlScreen(initial = { hidden: false, focused: true }): {
    set(next: { hidden: boolean; focused: boolean }, options?: { missEdge?: boolean }): void;
    dispose(): void;
  } {
    const screen = { ...initial };
    const hidden = vi.spyOn(document, 'hidden', 'get').mockImplementation(() => screen.hidden);
    const hasFocus = vi.spyOn(document, 'hasFocus').mockImplementation(() => screen.focused);
    const uninstall = installScreenPresence();
    return {
      set(next, options) {
        const previous = { ...screen };
        Object.assign(screen, next);
        if (options?.missEdge) return;
        if (next.focused !== previous.focused) window.dispatchEvent(new Event(next.focused ? 'focus' : 'blur'));
        if (next.hidden !== previous.hidden) document.dispatchEvent(new Event('visibilitychange'));
      },
      dispose() {
        uninstall();
        hidden.mockRestore();
        hasFocus.mockRestore();
      },
    };
  }

  const away = [
    ['the window is behind another app', { hidden: false, focused: false }],
    ['the page is hidden', { hidden: true, focused: true }],
  ] as const;
  const news = [
    ['an attention flag', { attention: { kind: 'decision' as const, reason: 'r', at: 2_000 } }],
    ['a completed turn', { latestTurnCompletedAt: 2_000 }],
    ['a failed turn', { hasFailedTurn: true, newestTurnErrorAt: 2_000 }],
  ] as const;

  it.each(away.flatMap(([where, state]) => news.map(([what, patch]) => [where, what, state, patch] as const)))(
    'while %s, leaves %s on the focused pane unread until the person comes back',
    async (_where, _what, state, patch) => {
      vi.useFakeTimers();
      const screen = controlScreen();
      try {
        const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_500 };
        setBindingMock('ListThreads', async () => [thread]);
        await loadSidebarCatalogs();
        const pane = await buildPane(thread);
        const markRead = setBindingMock('MarkThreadReadShown', async () => {});
        vi.setSystemTime(1_600);
        render(ChatView, { props: { pane } });
        await tick();
        expect(markRead).not.toHaveBeenCalled();

        screen.set(state);
        vi.setSystemTime(2_000);
        pane.replaceThread({ ...pane.thread!, ...patch, updatedAt: 2_000 });
        await tick();
        await vi.advanceTimersByTimeAsync(1_000);

        expect(markRead).not.toHaveBeenCalled();
        expect(pane.thread?.lastReadAt).toBe(1_500);
        expect(getThreads()[0]?.lastReadAt).toBe(1_500);

        screen.set({ hidden: false, focused: true });
        await tick();

        expect(markRead).toHaveBeenCalledTimes(1);
        expect(markRead).toHaveBeenLastCalledWith('thread-1', 2_000);
        expect(pane.thread?.lastReadAt).toBe(2_000);
        expect(getThreads()[0]?.lastReadAt).toBe(2_000);
        expect(pane.thread?.hasFailedTurn).toBeFalsy();
        expect(pendingAttention(getThreads()[0]!)).toBeNull();
      } finally {
        screen.dispose();
        vi.useRealTimers();
      }
    },
  );

  it.each(away)('while %s, keeps a live error status until the person comes back', async (_where, state) => {
    const screen = controlScreen();
    try {
      const thread = seedThread();
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      render(ChatView, { props: { pane } });
      await tick();

      screen.set(state);
      projectThreadError('thread-1');
      await tick();
      expect(getThreadStatus('thread-1')).toBe('error');

      screen.set({ hidden: false, focused: true });
      await tick();
      expect(getThreadStatus('thread-1')).toBe('idle');
    } finally {
      screen.dispose();
    }
  });

  it('does not mark a thread mounted in the focused pane read while nobody is looking, and reads it on return', async () => {
    vi.useFakeTimers();
    const screen = controlScreen({ hidden: true, focused: false });
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 500, attention: { kind: 'review' as const, reason: 'r', at: 1_200 } };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      vi.setSystemTime(2_000);
      render(ChatView, { props: { pane } });
      await tick();
      expect(markRead).not.toHaveBeenCalled();
      expect(pendingAttention(getThreads()[0]!)).not.toBeNull();

      vi.setSystemTime(3_000);
      screen.set({ hidden: false, focused: true });
      await tick();
      expect(markRead).toHaveBeenCalledTimes(1);
      expect(pane.thread?.lastReadAt).toBe(1_200);
      expect(pendingAttention(getThreads()[0]!)).toBeNull();
    } finally {
      screen.dispose();
      vi.useRealTimers();
    }
  });

  // A read queued behind a write in flight is sent when that write
  // settles, possibly after the person looked away. It carries the newest
  // time the pane held when the read was earned, so a flag raised after
  // that time is not covered by it.
  it('sends a read queued behind a write in flight with the time the pane held when it was earned', async () => {
    vi.useFakeTimers();
    const screen = controlScreen();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const settles: Array<() => void> = [];
      const markRead = setBindingMock('MarkThreadReadShown', () => new Promise<void>((settle) => { settles.push(settle); }));
      vi.setSystemTime(1_000);
      render(ChatView, { props: { pane } });
      await tick();
      expect(markRead).toHaveBeenLastCalledWith('thread-1', 1_000);

      vi.setSystemTime(1_100);
      pane.replaceThread({ ...pane.thread!, updatedAt: 1_100, latestTurnCompletedAt: 1_100 });
      await tick();
      screen.set({ hidden: true, focused: true });
      vi.setSystemTime(2_000);
      pane.replaceThread({ ...pane.thread!, updatedAt: 2_000, attention: { kind: 'decision' as const, reason: 'r', at: 2_000 } });
      await tick();

      settles.shift()!();
      await vi.advanceTimersByTimeAsync(200);
      expect(markRead).toHaveBeenCalledTimes(2);
      expect(markRead).toHaveBeenLastCalledWith('thread-1', 1_100);
      expect(pendingAttention(pane.thread!)).not.toBeNull();
    } finally {
      screen.dispose();
      vi.useRealTimers();
    }
  });

  // A thread's follow-up write is sent when its first write settles, by
  // then perhaps for a thread the pane no longer shows. It carries the
  // newest time the pane held when the read was earned, so a flag raised
  // on that thread afterwards is not read by it (the thread's computer
  // never stamps past the carried time).
  it('sends a thread\'s follow-up with the time the pane held after the pane moved to another thread', async () => {
    vi.useFakeTimers();
    try {
      const threads = ['a', 'b'].map((tag) => ({ ...seedThread(), id: `thread-${tag}`, latestTurnCompletedAt: 1_000, lastReadAt: 500 }));
      setBindingMock('ListThreads', async () => threads);
      await loadSidebarCatalogs();
      const pane = await buildPane(threads[0]);
      setBindingMock('SwitchThread', async (id: unknown) => threads.find((thread) => thread.id === id));
      const held = heldMarkRead();
      vi.setSystemTime(1_000);
      render(ChatView, { props: { pane } });
      await tick();
      expect(held.markRead).toHaveBeenLastCalledWith('thread-a', 1_000);

      vi.setSystemTime(1_100);
      pane.replaceThread({ ...pane.thread!, updatedAt: 1_100, latestTurnCompletedAt: 1_100 });
      await tick();
      await pane.switchThread(threads[1]);
      await tick();
      // A fresh flag on thread A, which the pane no longer shows.
      updateThreadAttentionForTest('thread-a', 2_000);
      await held.settleAll();

      const aCalls = held.markRead.mock.calls.filter((call) => call[0] === 'thread-a');
      expect(aCalls).toEqual([['thread-a', 1_000], ['thread-a', 1_100]]);
    } finally {
      vi.useRealTimers();
    }
  });

  // A read waiting on a grant is sent when the grant answers, by then
  // perhaps for a thread the pane no longer shows. It carries the newest
  // time the pane held, so a flag raised on that thread meanwhile is not
  // read by it.
  it('sends a read held for its grant with the time the pane held after the pane moved to another thread', async () => {
    try {
      const threads = ['a', 'b'].map((tag) => ({ ...seedThread(), id: `thread-${tag}`, latestTurnCompletedAt: 1_000, lastReadAt: 500 }));
      setBindingMock('ListThreads', async () => threads);
      await loadSidebarCatalogs();
      const pane = await buildPane(threads[0]);
      setBindingMock('SwitchThread', async (id: unknown) => threads.find((thread) => thread.id === id));
      __resetScopesForTest();
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      render(ChatView, { props: { pane } });
      await tick();
      expect(markRead).not.toHaveBeenCalled();

      await pane.switchThread(threads[1]);
      await tick();
      updateThreadAttentionForTest('thread-a', 2_000);
      setPageGrantsFromBootstrap(false);
      await waitFor(() => expect(calledIds(markRead)).toContain('thread-a'));

      expect(markRead.mock.calls.filter((call) => call[0] === 'thread-a')).toEqual([['thread-a', 1_000]]);
    } finally {
      resetToLocalPage();
    }
  });

  it('reads two threads opened in one pane within 100 ms of each other', async () => {
    vi.useFakeTimers();
    try {
      const threads = ['a', 'b'].map((tag) => ({ ...seedThread(), id: `thread-${tag}`, latestTurnCompletedAt: 1_000, lastReadAt: 500 }));
      setBindingMock('ListThreads', async () => threads);
      await loadSidebarCatalogs();
      const pane = await buildPane(threads[0]);
      setBindingMock('SwitchThread', async (id: unknown) => threads.find((thread) => thread.id === id));
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      vi.setSystemTime(1_000);
      render(ChatView, { props: { pane } });
      await tick();
      vi.setSystemTime(1_050);
      await pane.switchThread(threads[1]);
      await tick();

      // The switch's reply carries the row's older marker, which the pane
      // may read again; both threads are read without waiting on a timer.
      expect(new Set(calledIds(markRead))).toEqual(new Set(['thread-a', 'thread-b']));
    } finally {
      vi.useRealTimers();
    }
  });

  it('does not read news while away when the platform missed the blur', async () => {
    vi.useFakeTimers();
    const screen = controlScreen();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      render(ChatView, { props: { pane } });
      await tick();

      screen.set({ hidden: false, focused: false }, { missEdge: true });
      vi.setSystemTime(2_000);
      pane.replaceThread({ ...pane.thread!, latestTurnCompletedAt: 2_000, updatedAt: 2_000 });
      await tick();
      await vi.advanceTimersByTimeAsync(1_000);
      expect(markRead).not.toHaveBeenCalled();
      expect(pane.thread?.lastReadAt).toBe(1_500);
    } finally {
      screen.dispose();
      vi.useRealTimers();
    }
  });

  it('reads on return even when the platform missed the focus', async () => {
    vi.useFakeTimers();
    const screen = controlScreen();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      render(ChatView, { props: { pane } });
      await tick();

      screen.set({ hidden: false, focused: false });
      vi.setSystemTime(2_000);
      pane.replaceThread({ ...pane.thread!, latestTurnCompletedAt: 2_000, updatedAt: 2_000 });
      await tick();
      expect(markRead).not.toHaveBeenCalled();

      // Back in front with no focus event: the next row change reads it.
      screen.set({ hidden: false, focused: true }, { missEdge: true });
      vi.setSystemTime(3_000);
      pane.replaceThread({ ...pane.thread!, updatedAt: 3_000 });
      await tick();
      expect(markRead).toHaveBeenCalledTimes(1);
      expect(pane.thread?.lastReadAt).toBe(2_000);
    } finally {
      screen.dispose();
      vi.useRealTimers();
    }
  });

  it('reads on a lone focus event after a missed blur, because a reader repaired the stale edge', async () => {
    vi.useFakeTimers();
    const screen = controlScreen();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      render(ChatView, { props: { pane } });
      await tick();

      // The blur never arrives; the unread row's read samples the document,
      // finds it unfocused, and corrects the stale record of it.
      screen.set({ hidden: false, focused: false }, { missEdge: true });
      vi.setSystemTime(2_000);
      pane.replaceThread({ ...pane.thread!, latestTurnCompletedAt: 2_000, updatedAt: 2_000 });
      await tick();
      await vi.advanceTimersByTimeAsync(0);
      expect(markRead).not.toHaveBeenCalled();

      // Only the window's focus event follows, and no row changes.
      vi.setSystemTime(3_000);
      screen.set({ hidden: false, focused: true });
      await tick();
      expect(markRead).toHaveBeenCalledTimes(1);
      expect(pane.thread?.lastReadAt).toBe(2_000);
    } finally {
      screen.dispose();
      vi.useRealTimers();
    }
  });

  it('leaves news unread while the browser lock covers the page, and reads it when the cover comes down', async () => {
    vi.useFakeTimers();
    localStorage.setItem(BROWSER_LOCK_KEY, 'enabled');
    const removeLock = installBrowserLock(() => {});
    try {
      expect(browserLock.locked).toBe(true);
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      vi.setSystemTime(2_000);
      render(ChatView, { props: { pane } });
      await tick();
      expect(markRead).not.toHaveBeenCalled();

      vi.setSystemTime(3_000);
      removeLock();
      await tick();
      expect(markRead).toHaveBeenCalledTimes(1);
      expect(pane.thread?.lastReadAt).toBe(1_000);
    } finally {
      removeLock();
      localStorage.removeItem(BROWSER_LOCK_KEY);
      vi.useRealTimers();
    }
  });

  it('leaves a completed turn unread while the compact layout shows its list', async () => {
    vi.useFakeTimers();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 1_000, lastReadAt: 1_500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      setCompactLayoutForTest(true);
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      vi.setSystemTime(2_000);
      render(ChatView, { props: { pane } });
      pane.replaceThread({ ...pane.thread!, latestTurnCompletedAt: 2_000, updatedAt: 2_000 });
      await tick();
      expect(markRead).not.toHaveBeenCalled();

      vi.setSystemTime(3_000);
      showCompactThread();
      noteCompactPaneShown('pane');
      await tick();
      expect(markRead).toHaveBeenCalledTimes(1);
      expect(pane.thread?.lastReadAt).toBe(2_000);
    } finally {
      setCompactLayoutForTest(false);
      vi.useRealTimers();
    }
  });

  // Compact: selecting a pane that is already mounted moves focus at once,
  // and the strip glides to it afterwards. The thread is read once the
  // strip shows its pane, not when focus moves.
  it('leaves the newly focused compact pane unread until the strip shows it', async () => {
    vi.useFakeTimers();
    try {
      const shown = { ...seedThread(), id: 'thread-shown', latestTurnCompletedAt: 1_000, lastReadAt: 1_500 };
      const unread = { ...seedThread(), id: 'thread-unread', latestTurnCompletedAt: 2_000, lastReadAt: 500 };
      setBindingMock('ListThreads', async () => [shown, unread]);
      await loadSidebarCatalogs();
      await buildPane(shown, [], 'pane-shown');
      const pane = await buildPane(unread, [], 'pane-unread');
      setCompactLayoutForTest(true);
      showCompactThread();
      noteCompactPaneShown('pane-shown');
      focusPane('pane-shown');
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      render(ChatView, { props: { pane } });
      await tick();

      vi.setSystemTime(3_000);
      focusPane('pane-unread');
      await tick();
      expect(markRead).not.toHaveBeenCalled();
      expect(pane.thread?.lastReadAt).toBe(500);

      vi.setSystemTime(4_000);
      noteCompactPaneShown('pane-unread');
      await tick();
      expect(markRead).toHaveBeenCalledTimes(1);
      expect(markRead).toHaveBeenLastCalledWith('thread-unread', 2_000);
      expect(pane.thread?.lastReadAt).toBe(2_000);
    } finally {
      setCompactLayoutForTest(false);
      vi.useRealTimers();
    }
  });

  // A companion that is not a thread of its own counts as viewing its
  // source thread, on compact too: the strip showing the source's review
  // pane reads the source, wherever focus sits between the two.
  it.each(['pane', 'review'])('reads the source thread while the compact strip shows its review companion, focus on %s', async (focused) => {
    vi.useFakeTimers();
    try {
      const thread = { ...seedThread(), latestTurnCompletedAt: 2_000, lastReadAt: 500 };
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      setPaneLayoutItemsForTest([
        { id: 'pane', paneId: 'pane', kind: 'thread', widthPx: 600 },
        { id: 'review', paneId: 'review', kind: 'review', sourcePaneId: 'pane', widthPx: 400 },
      ]);
      focusPane(focused);
      setCompactLayoutForTest(true);
      showCompactThread();
      const markRead = setBindingMock('MarkThreadReadShown', async () => {});
      vi.setSystemTime(3_000);
      render(ChatView, { props: { pane } });
      await tick();
      expect(markRead).not.toHaveBeenCalled();

      noteCompactPaneShown('review');
      await tick();
      expect(markRead).toHaveBeenCalledTimes(1);
      expect(pane.thread?.lastReadAt).toBe(2_000);
    } finally {
      setCompactLayoutForTest(false);
      vi.useRealTimers();
    }
  });

  it('flushes a pending composer draft when the chat view unmounts', async () => {
    const pane = await buildPane();
    const saveDraft = setBindingMock('SaveDraft', async () => {});
    const { getByLabelText, unmount } = render(ChatView, { props: { pane } });
    await tick();

    const textarea = getByLabelText('Message Input') as HTMLTextAreaElement;
    await fireEvent.input(textarea, { target: { value: 'pending draft' } });

    unmount();

    await waitFor(() => {
      expect(saveDraft).toHaveBeenCalledWith('thread-1', 'pending draft', [], [], null);
    });
  });

  it('clicking a background tray row does NOT scroll the timeline (rows are informational)', async () => {
    // Phase 5 of the background-tasks plan removed click-to-scroll on
    // tray rows: they are now purely informational, with per-row Stop
    // buttons and a header-level Stop-all button as the only
    // affordances. A plain click on the row body must NOT publish a
    // scroll request on the pane or invoke scrollIntoView on the
    // timeline item.
    const scrollSpy = vi.fn();
    // An own property shadows Element.prototype's for the test only.
    HTMLElement.prototype.scrollIntoView = scrollSpy as typeof HTMLElement.prototype.scrollIntoView;
    try {
      const launch: Item = {
        rev: 0,
        id: 'launch-a',
        threadId: 'thread-1',
        turnIndex: 0,
        itemIndex: 0,
        kind: 'tool_call',
        role: 'assistant',
        status: 'running',
        summary: 'Bash: sleep 30',
        isBackground: true,
        toolName: 'Bash',
        createdAt: Date.now() - 1_000,
        updatedAt: Date.now() - 1_000,
      };
      const pane = await buildPane();
      setBindingMock('ListLiveBackgroundTasks', async () => [launch]);
      pane.upsertItem(launch);

      const { getByTestId } = render(ChatView, { props: { pane } });
      await tick();
      await tick();

      // Background section defaults to collapsed in production — expand
      // it via the rail toggle before reaching for the row.
      await fireEvent.click(getByTestId('activity-rail-background-toggle'));
      await tick();

      const row = getByTestId('background-task-tray-row');
      expect(row.getAttribute('data-row-id')).toBe('launch-a');
      expect(row.tagName).not.toBe('BUTTON');

      await fireEvent.click(row);
      await tick();
      await tick();

      expect(scrollSpy).not.toHaveBeenCalled();
    } finally {
      delete (HTMLElement.prototype as Partial<HTMLElement>).scrollIntoView;
    }
  });
});
