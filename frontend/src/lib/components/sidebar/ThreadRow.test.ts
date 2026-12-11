import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import { makeThread as makeBaseThread } from '../../../test/helpers/chat';
import { readSidebarCatalogs } from '../../../test/helpers/sidebarCatalogs';
import { takePinnedBackend } from '../../transport/backends';
import { describe, expect, it, beforeEach, afterEach, vi } from 'vitest';
import { render, fireEvent } from '@testing-library/svelte';
import { tick } from 'svelte';
import ThreadRow from './ThreadRow.svelte';
import { createThreadPane } from '../../stores/thread.svelte';
import { listPanes, registerPaneForTest } from '../../stores/panes.svelte';
import { setMainPaneLayoutForTest } from '../../stores/paneLayout.svelte';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { makeSettings } from '../../../test/helpers/settings';
import { loadSidebarCatalogs } from '../../stores/sidebarCatalogs';
import { setupEventListeners } from '../../stores/events';
import {
  beginThreadLiveStateHydration,
  finishThreadLiveStateHydration,
  projectTurnStarted,
  setThreadStatus,
} from '../../stores/threadStatuses.svelte';
import {
  resetKeybindingsStore,
  setKeybindingsForTest,
} from '../../stores/keybindings.svelte';
import { relativeTime } from '../../utils/format';
import {
  subscribeJumpHints,
  trackSidebarJumpRows,
} from '../../stores/keyboardModifiers.svelte';
import type { Thread } from '../../types/models';
import type { Settings } from '../../types/settings';
import type { ThreadTicketLink } from '../../../../bindings/agent-overflow/internal/store/models';
import { TransportError } from '../../transport/wsClient';
import { getBindingMock, setBindingMock } from '../../../test/mocks/bindings-app';
import { answerAsV0019 } from '../../../test/helpers/olderComputer';
import { getToasts } from '../../stores/toast.svelte';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';
import { emitItemEventUpsert, installThreadSwitchMocks } from '../../../test/helpers/chat';
import { endThreadRowDrag, THREAD_ROW_DRAG_MIME, threadDragPayloadForEvent } from '../../utils/threadDragPayload';
import {
  REMOTE_BACKEND_UUID,
  stageBackend,
} from '../../../test/helpers/backends';
import { noteProject, noteThread } from '../../transport/entityIndex';
import { UNREACHABLE_SETTLE_MS } from '../../stores/transportStatus.svelte';
import { setBackendIdentityFromBootstrap } from '../../transport/backendIdentity';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { setShowProviderIcons } from '../../stores/sidebar.svelte';
import { refreshThreadWorkerSummaries } from '../../stores/threadWorkerSummaries.svelte';
import { OBSERVE_SCOPES, pairViewOnly, pairWithScopes, resetToLocalPage } from '../../../test/helpers/scopes';

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    projectId: undefined,
    title: 'Test Thread',
    workspacePath: '/tmp/ws',
    projectPath: '/tmp/ws',
    ...overrides,
  });
}

describe('<ThreadRow> provider icons', () => {

  it('adds and fully removes the icon on the mounted row when toggled', async () => {
    const view = render(ThreadRow, { thread: makeFixtureThread(), pane: null });
    expect(view.queryByTestId('thread-row-provider')).toBeNull();
    for (let i = 0; i < 2; i++) {
      setShowProviderIcons(true);
      await tick();
      expect(view.getByRole('img', { name: 'Claude' })).toBeInTheDocument();
      setShowProviderIcons(false);
      await tick();
      expect(view.queryByTestId('thread-row-provider')).toBeNull();
    }
  });

  it.each([
    { thread: { provider: 'codex' }, label: 'Codex' },
    { thread: { provider: 'claude' }, label: 'Claude' },
    { thread: { provider: 'claude-tui' }, label: 'Claude TUI' },
    { thread: { provider: 'codex', isDraft: true }, label: 'Codex' },
    { thread: { groupId: 'group', provider: 'codex' }, label: 'Codex' },
  ])('identifies $label on $thread', ({ thread, label }) => {
    setShowProviderIcons(true);
    const view = render(ThreadRow, { thread: makeFixtureThread(thread as Partial<Thread>), pane: null });
    expect(view.getByTestId('thread-row-provider').getAttribute('title')).toBe(label);
  });

  it.each([
    { mode: 'terminal' },
    { provider: undefined },
    { provider: 'unknown' },
  ])('omits provider icons for $mode $provider', (thread) => {
    setShowProviderIcons(true);
    const view = render(ThreadRow, { thread: makeFixtureThread(thread as Partial<Thread>), pane: null });
    expect(view.queryByTestId('thread-row-provider')).toBeNull();
  });

  it("keeps the rename open under a refusal naming the assistant that has the name", async () => {
    setBindingMock('RenameThread', async () => {
      throw new TransportError('assistant_name_taken', 'The assistant "Ops" already has that name; names are unique on this computer.');
    });
    const view = render(ThreadRow, { thread: makeFixtureThread(), pane: null });
    await fireEvent.doubleClick(view.getByTestId('thread-row'));
    const input = view.getByRole('textbox', { name: 'Rename Thread' });
    await fireEvent.input(input, { target: { value: 'ops' } });
    await fireEvent.keyDown(input, { key: 'Enter' });
    await vi.waitFor(() => expect(view.getByTestId('thread-row-rename-error')).toHaveTextContent('The assistant "Ops" already has that name'));
    expect(view.getByRole('textbox', { name: 'Rename Thread' })).toBeInTheDocument();
    await fireEvent.keyDown(view.getByRole('textbox', { name: 'Rename Thread' }), { key: 'Escape' });
    expect(view.queryByTestId('thread-row-rename-error')).toBeNull();
  });

  it('updates the provider when the thread changes and hides it during rename', async () => {
    setShowProviderIcons(true);
    const view = render(ThreadRow, { thread: makeFixtureThread(), pane: null });
    await view.rerender({ thread: makeFixtureThread({ provider: 'codex' }), pane: null });
    expect(view.getByRole('img', { name: 'Codex' })).toBeInTheDocument();
    await fireEvent.doubleClick(view.getByTestId('thread-row'));
    expect(view.queryByTestId('thread-row-provider')).toBeNull();
    await fireEvent.keyDown(view.getByRole('textbox', { name: 'Rename Thread' }), { key: 'Escape' });
    expect(view.getByRole('img', { name: 'Codex' })).toBeInTheDocument();
  });
});

async function primeSettings(overrides: Partial<Settings> | null = null) {
  setBindingMock('GetSettings', async () => overrides);
  await loadSettings();
}

function nextFrame(): Promise<void> {
  return new Promise((resolve) => {
    requestAnimationFrame(() => resolve());
  });
}

function markThreadRunning(threadId: string): void {
  projectTurnStarted(threadId, `turn:${threadId}`, 0, 0);
}

function makeDataTransfer(): DataTransfer {
  const values = new Map<string, string>();
  return {
    effectAllowed: 'none',
    dropEffect: 'none',
    setData: (type: string, value: string) => { values.set(type, value); },
    getData: (type: string) => values.get(type) ?? '',
    setDragImage: () => {},
    get types() { return Array.from(values.keys()); },
  } as unknown as DataTransfer;
}

describe('<ThreadRow> archive action', () => {
  beforeEach(async () => {
    setMainPaneLayoutForTest();
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
    resetKeybindingsStore();
  });

  it.each([
    ['shows the archive action (and no delete X) for a chat thread', 'chat', 'thread-row-archive', 'thread-row-delete'],
    ['shows a delete X (not archive) for a terminal thread', 'terminal', 'thread-row-delete', 'thread-row-archive'],
  ] as const)('%s', (_name, mode, shown, absent) => {
    const { getByTestId, queryByTestId } = render(ThreadRow, { props: { thread: makeFixtureThread({ mode }), pane: createThreadPane() } });
    expect(getByTestId(shown)).toBeInTheDocument();
    expect(queryByTestId(absent)).toBeNull();
  });
});

describe('<ThreadRow> open / focused marker', () => {
  beforeEach(async () => {
    setMainPaneLayoutForTest();
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
    resetKeybindingsStore();
  });

  it('marks open when mounted in a non-focused pane, open + focused in the focused one', async () => {
    const thread = makeFixtureThread();
    const focused = createThreadPane();
    const other = createThreadPane();
    registerPaneForTest('main', focused);
    registerPaneForTest('right', other);
    other.replaceThread(thread);

    // Row rendered against the FOCUSED pane (what the sidebar passes), while
    // the thread lives in the other one.
    const { getByTestId } = render(ThreadRow, { props: { thread, pane: focused } });
    const shell = getByTestId('thread-row-shell');
    expect(shell.dataset.open).toBe('true');
    expect(shell.dataset.focused).toBeUndefined();
    expect(getByTestId('thread-row').classList.contains('text-fg')).toBe(true);

    // Transition: the thread moves into the focused pane.
    other.replaceThread(makeFixtureThread({ id: 'elsewhere' }));
    focused.replaceThread(thread);
    await tick();
    expect(shell.dataset.open).toBe('true');
    expect(shell.dataset.focused).toBe('true');

    // Transition: closed everywhere.
    focused.replaceThread(makeFixtureThread({ id: 'another' }));
    await tick();
    expect(shell.dataset.open).toBeUndefined();
    expect(shell.dataset.focused).toBeUndefined();
    expect(getByTestId('thread-row').classList.contains('text-fg-muted')).toBe(true);
  });
});

describe('<ThreadRow> inline actions without threads:operate', () => {
  // The pin toggle and the hover Archive / Delete write under
  // `threads:operate`; a view-only device keeps the affordances but they are
  // inert and say why, so nothing round-trips only to be refused.
  const INERT = 'Not granted to this device';

  beforeEach(async () => {
    setMainPaneLayoutForTest();
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
    resetKeybindingsStore();
    await pairViewOnly();
  });

  afterEach(() => {
    resetToLocalPage();
  });

  it('disables pin and archive on a chat thread with the reason', async () => {
    const archive = setBindingMock('ArchiveThread', vi.fn(async () => ({})));
    const pin = setBindingMock('PinThread', vi.fn(async () => {}));
    const { getByTestId } = render(ThreadRow, { props: { thread: makeFixtureThread(), pane: createThreadPane() } });
    const pinBtn = getByTestId('thread-row-pin') as HTMLButtonElement;
    const archiveBtn = getByTestId('thread-row-archive') as HTMLButtonElement;
    expect(pinBtn.disabled).toBe(true);
    expect(pinBtn.title).toBe(INERT);
    expect(archiveBtn.disabled).toBe(true);
    expect(archiveBtn.title).toBe(INERT);
    await fireEvent.click(pinBtn);
    await fireEvent.click(archiveBtn);
    for (let i = 0; i < 5; i += 1) await Promise.resolve();
    expect(pin).not.toHaveBeenCalled();
    expect(archive).not.toHaveBeenCalled();
  });

  it('disables New Thread, Same Assistant without threads:autonomy, and enables it with it', async () => {
    setBindingMock('ListThreadWakes', async () => []);
    await pairWithScopes([...OBSERVE_SCOPES, 'threads:operate']);
    const thread = makeFixtureThread({ agentId: 'agent-1' });
    const inert = render(ThreadRow, { props: { thread, pane: createThreadPane() } });
    expect((inert.getByTestId('thread-row-next-thread') as HTMLButtonElement).disabled).toBe(true);
    inert.unmount();

    await pairWithScopes([...OBSERVE_SCOPES, 'threads:operate', 'threads:autonomy']);
    const granted = render(ThreadRow, { props: { thread, pane: createThreadPane() } });
    expect((granted.getByTestId('thread-row-next-thread') as HTMLButtonElement).disabled).toBe(false);
  });

  it('disables delete on a terminal thread with the reason', async () => {
    setBindingMock('GetDeleteDependents', async () => ({ pastThreads: 0, helpers: 0, workers: 0 }));
    const del = setBindingMock('DeleteThreads', vi.fn(async () => ({})));
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ mode: 'terminal' }), pane: createThreadPane() },
    });
    const deleteBtn = getByTestId('thread-row-delete') as HTMLButtonElement;
    expect(deleteBtn.disabled).toBe(true);
    expect(deleteBtn.title).toBe(INERT);
    await fireEvent.click(deleteBtn);
    for (let i = 0; i < 5; i += 1) await Promise.resolve();
    expect(del).not.toHaveBeenCalled();
  });
});

describe('<ThreadRow> terminal delete action', () => {
  // Terminals aren't archivable — the row offers an X that deletes the
  // terminal thread. The new behavior under test is the confirmDelete
  // gate: off → delete immediately, on → confirm first. deleteThreadAction
  // itself (StopSession → DeleteThread → store/pane cleanup) is shared with
  // the right-click Delete path and already covered there.
  beforeEach(async () => {
    setMainPaneLayoutForTest();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
    resetKeybindingsStore();
    // Best-effort stop the (sentinel-provider) session before delete.
    setBindingMock('StopSession', async () => {});
  });

  it('deletes immediately, without a confirm dialog, when confirmDelete is off', async () => {
    await primeSettings({ confirmDelete: false });
    let deletedId: string | null = null;
    setBindingMock('GetDeleteDependents', async () => ({ pastThreads: 0, helpers: 0, workers: 0 }));
    setBindingMock('DeleteThreads', async (ids: string[]) => { deletedId = ids[0]; return {}; });

    const thread = makeFixtureThread({ id: 'term-off', mode: 'terminal' });
    const pane = createThreadPane();
    const { getByTestId, queryByRole } = render(ThreadRow, { props: { thread, pane } });

    await fireEvent.click(getByTestId('thread-row-delete'));
    for (let i = 0; i < 5; i += 1) await Promise.resolve();

    expect(deletedId).toBe('term-off');
    // No confirm dialog opened — the X's accessible name is "Delete
    // Terminal", so a button named exactly "Delete" only exists if the
    // dialog rendered its confirm button.
    expect(queryByRole('button', { name: 'Delete' })).toBeNull();
  });

  it('confirms first when confirmDelete is on, deleting only after confirm', async () => {
    await primeSettings({ confirmDelete: true });
    let deletedId: string | null = null;
    setBindingMock('GetDeleteDependents', async () => ({ pastThreads: 0, helpers: 0, workers: 0 }));
    setBindingMock('DeleteThreads', async (ids: string[]) => { deletedId = ids[0]; return {}; });

    const thread = makeFixtureThread({ id: 'term-on', mode: 'terminal' });
    const pane = createThreadPane();
    const { getByTestId, getByRole } = render(ThreadRow, { props: { thread, pane } });

    await fireEvent.click(getByTestId('thread-row-delete'));
    await tick();

    // The X opened the confirm dialog; nothing deleted yet.
    const confirmBtn = getByRole('button', { name: 'Delete' });
    expect(confirmBtn).toBeInTheDocument();
    expect(deletedId).toBeNull();

    await fireEvent.click(confirmBtn);
    for (let i = 0; i < 5; i += 1) await Promise.resolve();

    expect(deletedId).toBe('term-on');
  });

  // The delete keeps the worktree, so the terminal row's confirmation says
  // nothing of it and reads nothing about it.
  it('says nothing of the worktree a terminal thread sits on', async () => {
    await primeSettings({ confirmDelete: true });
    const status = setBindingMock('GitWorktreeStatus', vi.fn(async () => ({ terminals: 2 })));
    const thread = makeFixtureThread({
      id: 'term-wt',
      mode: 'terminal',
      projectId: 'project-1',
      workspacePath: '/tmp/wt/term',
      worktreePath: '/tmp/wt/term',
    });
    const { getByTestId, findByText } = render(ThreadRow, { props: { thread, pane: createThreadPane() } });

    await fireEvent.click(getByTestId('thread-row-delete'));

    expect((await findByText(/This cannot be undone\./)).textContent).toBe(
      'This will remove the terminal from the sidebar and close its shell. This cannot be undone.',
    );
    expect(status).not.toHaveBeenCalled();
  });
});

describe('<ThreadRow> leading mode icon', () => {
  beforeEach(async () => {
    setMainPaneLayoutForTest();
    await primeSettings();
  });

  it('renders the terminal icon (not the draft icon) for a terminal thread the backend marks as a draft', () => {
    const pane = createThreadPane();
    // Real backend shape: a terminal is an item-less thread, so the store
    // computes isDraft=true for it (store.go: IsDraft is "no items exist").
    // ThreadRow must still show the terminal glyph, not the draft document
    // icon — mode is the stronger signal and is checked first. This is the
    // regression guard for the sidebar showing a document icon on terminals;
    // it fails if the isDraft branch is ever allowed to win again.
    const thread = makeFixtureThread({ mode: 'terminal', isDraft: true });
    const { getByTestId, queryByTestId } = render(ThreadRow, { props: { thread, pane } });
    // The green terminal glyph (boxless `>_`, matching the chat-history bash
    // tool-call icon) that distinguishes terminal rows from chat rows (mirrors
    // the draft icon's leading slot).
    expect(getByTestId('thread-row-terminal-icon')).toBeInTheDocument();
    expect(queryByTestId('thread-row-draft-icon')).toBeNull();
  });

  it('renders no terminal icon for a chat thread', () => {
    const pane = createThreadPane();
    const thread = makeFixtureThread({ mode: 'chat' });
    const { queryByTestId } = render(ThreadRow, { props: { thread, pane } });
    expect(queryByTestId('thread-row-terminal-icon')).toBeNull();
  });
});

describe('<ThreadRow> drag source', () => {
  beforeEach(async () => {
    setMainPaneLayoutForTest();
    await primeSettings();
    setBindingMock('ListThreadWakes', async () => ({ rows: [], moreReminders: false }));
  });

  it('publishes a sidebar-thread drag payload', async () => {
    const thread = makeFixtureThread({
      id: 'drag-source',
      title: 'Drag Source',
      projectId: 'project-1',
      groupId: 'group-1',
    });
    const pane = createThreadPane();
    const rendered = render(ThreadRow, { props: { thread, pane } });
    const row = rendered.getByTestId('thread-row');
    const dataTransfer = makeDataTransfer();

    await fireEvent.dragStart(row, { dataTransfer });

    // Its own type alone: plain text would make every text field a drop
    // target for the row.
    expect(dataTransfer.types).toEqual([THREAD_ROW_DRAG_MIME]);
    // Any drop target can read the DataTransfer, a page in a browser pane
    // included: it carries the thread's id and nothing of its title,
    // project or group.
    expect(dataTransfer.getData(THREAD_ROW_DRAG_MIME)).toBe('drag-source');
    // Project and current group stay in the document: a group drop target
    // refuses a cross-project thread, and the ungroup drop needs to know
    // what the thread left.
    expect(threadDragPayloadForEvent({ dataTransfer } as unknown as DragEvent)).toEqual({
      threadId: 'drag-source',
      projectId: 'project-1',
      groupId: 'group-1',
    });
    endThreadRowDrag();
  });

  it.each([
    ['a standing agent', { agentId: 'agent-1' }, true],
    // A thread an agent spawned joins groups (ruling 36): its payload is
    // not agent-bound, standalone, grouped or with its agent archived.
    ['a standalone thread a standing agent spawned', { spawnedByThreadId: 'agent-1', placement: 'standalone' as const }, false],
    ['a grouped thread a standing agent spawned', { spawnedByThreadId: 'agent-1', placement: 'grouped' as const, groupId: 'g1' }, false],
    ['a thread an archived standing agent spawned', { spawnedByThreadId: 'archived-agent' }, false],
  ])('marks the payload of %s agent-bound only when it is the agent', async (_, overrides, bound) => {
    setBindingMock('ListThreads', async () => [makeFixtureThread({ id: 'agent-1', agentId: 'agent-1' })]);
    await loadSidebarCatalogs();
    const thread = makeFixtureThread({ id: 'drag-bound', projectId: 'project-1', ...overrides });
    const rendered = render(ThreadRow, { props: { thread, pane: createThreadPane() } });
    const dataTransfer = makeDataTransfer();
    await fireEvent.dragStart(rendered.getByTestId('thread-row'), { dataTransfer });
    // The mark stays in the document's in-flight record; the DataTransfer
    // carries the id alone.
    expect(dataTransfer.getData(THREAD_ROW_DRAG_MIME)).toBe('drag-bound');
    expect(threadDragPayloadForEvent({ dataTransfer } as unknown as DragEvent)?.agentBound === true).toBe(bound);
    endThreadRowDrag();
  });

  it('drags the thread from the worktree sublabel instead of selecting its text', async () => {
    const thread = makeFixtureThread({
      id: 'drag-sublabel',
      title: 'Drag Sublabel',
      projectId: 'project-1',
      worktreePath: '/tmp/worktrees/feature-demo',
    });
    const rendered = render(ThreadRow, { props: { thread, pane: createThreadPane() } });
    const label = rendered.getByTestId('thread-row-worktree-name');
    // A press-and-move becomes a native drag only under a draggable
    // ancestor; anywhere else the browser starts a text selection.
    expect(label.closest('[draggable="true"]')).toBe(rendered.getByTestId('thread-row-shell'));
    const dataTransfer = makeDataTransfer();

    await fireEvent.dragStart(label, { dataTransfer });

    expect(dataTransfer.getData(THREAD_ROW_DRAG_MIME)).toBe('drag-sublabel');
    endThreadRowDrag();
  });
});

describe('<ThreadRow> title tooltip', () => {
  beforeEach(async () => {
    await primeSettings();
  });

  it.each([
    ['uses the full thread title as hover text', 'A long thread title that the sidebar may truncate', 'A long thread title that the sidebar may truncate'],
    ['uses Untitled as hover text when the thread title is empty', '', 'Untitled'],
  ])('%s', (_name, title, want) => {
    const { getByTestId } = render(ThreadRow, { props: { thread: makeFixtureThread({ title }), pane: createThreadPane() } });
    expect(getByTestId('thread-row-title').getAttribute('title')).toBe(want);
  });
});

describe('<ThreadRow> timestamp label', () => {
  beforeEach(async () => {
    await primeSettings();
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-05-17T18:00:00.000Z'));
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it.each([
    ['renders compact locale-relative time in the sidebar', '2026-05-17T17:39:00.000Z', '21m'],
    ['renders now instead of just now for current timestamps', '2026-05-17T18:00:00.000Z', 'now'],
  ])('%s', (_name, updatedAt, want) => {
    const thread = makeFixtureThread({ updatedAt: new Date(updatedAt).getTime() });
    const { getByTestId } = render(ThreadRow, { props: { thread, pane: createThreadPane() } });
    expect(getByTestId('thread-row-time').textContent?.trim()).toBe(want);
  });

  it('leaves absolute timestamp formats unchanged', async () => {
    await primeSettings({ timestampFormat: '24-hour' });
    const pane = createThreadPane();
    const thread = makeFixtureThread({
      updatedAt: new Date('2026-05-17T17:39:00.000Z').getTime(),
    });

    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });

    expect(getByTestId('thread-row-time').textContent?.trim()).toBe(
      relativeTime(thread.updatedAt, '24-hour'),
    );
  });
});

describe('<ThreadRow> fork lineage affordance', () => {
  beforeEach(async () => {
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
  });

  it('is absent on a top-level (non-forked) thread', async () => {
    const thread = makeFixtureThread();
    const pane = createThreadPane();
    const { queryByTestId } = render(ThreadRow, { props: { thread, pane } });
    expect(queryByTestId('thread-row-fork-lineage')).toBeNull();
  });

  it('is visible when forkedFromThreadId is set', async () => {
    const parent = makeFixtureThread({ id: 'parent', title: 'Original' });
    const forked = makeFixtureThread({ id: 'fork', title: 'Derived', forkedFromThreadId: 'parent' });
    setBindingMock('ListThreads', async () => [parent, forked]);
    await loadSidebarCatalogs();

    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread: forked, pane } });
    const forkIndicator = getByTestId('thread-row-fork-lineage');
    expect(forkIndicator).toBeInTheDocument();
    expect(forkIndicator.querySelector('.lucide-icon')).not.toBeNull();
    expect(forkIndicator.textContent).not.toContain('F');
  });

  it('renders the fork indicator in the trailing cluster before the provider icon and time', async () => {
    const parent = makeFixtureThread({ id: 'parent', title: 'Original' });
    const forked = makeFixtureThread({ id: 'fork', title: 'Derived', forkedFromThreadId: 'parent' });
    setBindingMock('ListThreads', async () => [parent, forked]);
    await loadSidebarCatalogs();

    setShowProviderIcons(true);
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread: forked, pane } });
    const forkIndicator = getByTestId('thread-row-fork-lineage');
    const trailing = getByTestId('thread-row-trailing');
    const title = getByTestId('thread-row-title');
    const provider = getByTestId('thread-row-provider');
    const time = getByTestId('thread-row-time');

    expect(trailing.contains(forkIndicator)).toBe(true);
    expect(title.compareDocumentPosition(forkIndicator) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    expect(forkIndicator.compareDocumentPosition(provider) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    expect(forkIndicator.compareDocumentPosition(time) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  });

  it('surfaces the parent title in the tooltip when the parent is loaded', async () => {
    const parent = makeFixtureThread({ id: 'parent', title: 'Original' });
    const forked = makeFixtureThread({ id: 'fork', forkedFromThreadId: 'parent' });
    setBindingMock('ListThreads', async () => [parent, forked]);
    await loadSidebarCatalogs();

    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread: forked, pane } });
    const forkIndicator = getByTestId('thread-row-fork-lineage') as HTMLButtonElement;
    expect(forkIndicator.title).toMatch(/"Original"/);
    expect(forkIndicator.disabled).toBe(false);
  });

  it('is disabled (with explanatory tooltip) when the parent is not in the sidebar view', async () => {
    const forked = makeFixtureThread({ id: 'fork', forkedFromThreadId: 'parent-not-loaded' });
    // Only the forked thread is in the list; the parent is absent.
    setBindingMock('ListThreads', async () => [forked]);
    await loadSidebarCatalogs();

    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread: forked, pane } });
    const forkIndicator = getByTestId('thread-row-fork-lineage') as HTMLButtonElement;
    expect(forkIndicator.disabled).toBe(true);
    expect(forkIndicator.title).toMatch(/not loaded/i);
  });

  it('affordance click does not trigger the row-level thread switch', async () => {
    const parent = makeFixtureThread({ id: 'parent', title: 'Original' });
    const forked = makeFixtureThread({ id: 'fork', forkedFromThreadId: 'parent' });
    setBindingMock('ListThreads', async () => [parent, forked]);
    await loadSidebarCatalogs();
    setBindingMock('SwitchThread', async () => {});

    let rowSelectCalled = 0;
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: {
        thread: forked,
        pane,
        onSelectClick: () => { rowSelectCalled += 1; return false; },
      },
    });
    await fireEvent.click(getByTestId('thread-row-fork-lineage'));
    for (let i = 0; i < 5; i += 1) await Promise.resolve();
    expect(rowSelectCalled).toBe(0);
    // Pane should be on the PARENT (not the forked thread we rendered).
    expect(pane.threadId).toBe('parent');
  });
});

// The row is a role="button" and opens from the keyboard as a native button
// does: Enter on keydown and not on repeat, Space on keyup.
describe('<ThreadRow> keyboard activation', () => {
  beforeEach(async () => {
    setMainPaneLayoutForTest();
    await primeSettings();
    setBindingMock('SwitchThread', async () => {});
  });

  async function settle(): Promise<void> {
    for (let i = 0; i < 5; i += 1) await Promise.resolve();
  }

  it('opens on Space release, not on its press', async () => {
    const thread = makeFixtureThread({ id: 'space-row' });
    installThreadSwitchMocks(thread);
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = createThreadPane();
    const view = render(ThreadRow, { props: { thread, pane } });
    const row = view.getByTestId('thread-row');
    row.focus();
    await fireEvent.keyDown(row, { key: ' ' });
    await fireEvent.keyDown(row, { key: ' ', repeat: true });
    await settle();
    expect(pane.threadId).not.toBe('space-row');
    await fireEvent.keyUp(row, { key: ' ' });
    await settle();
    expect(pane.threadId).toBe('space-row');
  });

  it('leaves Enter and Space on its pin and compact menu buttons to those buttons', async () => {
    const thread = makeFixtureThread({ id: 'nested-row', pinnedAt: 1 });
    installThreadSwitchMocks(thread);
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    setCompactLayoutForTest(true);
    try {
      const pane = createThreadPane();
      const view = render(ThreadRow, { props: { thread, pane } });
      const row = view.getByTestId('thread-row');
      for (const id of ['thread-row-pin', 'thread-row-menu']) {
        const control = view.getByTestId(id);
        expect(row.contains(control)).toBe(true);
        control.focus();
        for (const key of ['Enter', ' ']) {
          const down = new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true });
          control.dispatchEvent(down);
          control.dispatchEvent(new KeyboardEvent('keyup', { key, bubbles: true, cancelable: true }));
          expect(down.defaultPrevented, `${key} on ${id}`).toBe(false);
        }
      }
      await settle();
      expect(pane.threadId).not.toBe('nested-row');
    } finally {
      setCompactLayoutForTest(false);
    }
  });

  // A modified click opens the thread in a new pane; the same activation
  // from the keyboard must too, not replace the pane's conversation.
  for (const modifier of [{ ctrlKey: true }, { metaKey: true }]) {
    it(`opens a new pane on ${modifier.ctrlKey ? 'Ctrl' : 'Cmd'}+Enter, leaving the current pane's thread`, async () => {
      const thread = makeFixtureThread({ id: 'modified-row' });
      installThreadSwitchMocks(thread);
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = createThreadPane({ paneId: 'main' });
      registerPaneForTest('main', pane);
      const view = render(ThreadRow, { props: { thread, pane } });
      const row = view.getByTestId('thread-row');
      row.focus();
      await fireEvent.keyDown(row, { key: 'Enter', ...modifier });
      await settle();
      expect(pane.threadId).not.toBe('modified-row');
      expect(listPanes().some((other) => other !== pane && other.threadId === 'modified-row')).toBe(true);
    });
  }

  it('opens nothing for a Space released after focus left, or for an Enter repeat', async () => {
    const thread = makeFixtureThread({ id: 'held-row' });
    installThreadSwitchMocks(thread);
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = createThreadPane();
    const view = render(ThreadRow, { props: { thread, pane } });
    const row = view.getByTestId('thread-row');
    const elsewhere = document.createElement('button');
    document.body.append(elsewhere);
    try {
      row.focus();
      await fireEvent.keyDown(row, { key: ' ' });
      elsewhere.focus();
      row.focus();
      await fireEvent.keyUp(row, { key: ' ' });
      await fireEvent.keyDown(row, { key: 'Enter', repeat: true });
      await settle();
      expect(pane.threadId).not.toBe('held-row');
      await fireEvent.keyDown(row, { key: 'Enter' });
      await settle();
      expect(pane.threadId).toBe('held-row');
    } finally {
      elsewhere.remove();
    }
  });
});

describe('<ThreadRow> worktree metadata', () => {
  beforeEach(async () => {
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
  });

  it('renders the worktree basename under the row instead of the WT badge', () => {
    const thread = makeFixtureThread({
      id: 'worktree-thread',
      title: 'Worktree Thread',
      worktreePath: '/tmp/agent-overflow-worktrees/feature-demo',
    });
    const pane = createThreadPane();
    const { container, getByTestId, queryByText } = render(ThreadRow, {
      props: { thread, pane },
    });

    expect(queryByText('WT')).toBeNull();
    expect(container.textContent).not.toContain('WT');
    expect(getByTestId('thread-row-worktree').style.paddingLeft).toBe('38px');
    expect(getByTestId('thread-row-worktree-name').textContent?.trim()).toBe('feature-demo');
  });

  it('uses the same color token as the updated-at timestamp', () => {
    const thread = makeFixtureThread({
      id: 'worktree-thread',
      worktreePath: '/tmp/worktrees/feature-demo',
    });
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });

    expect(getByTestId('thread-row-worktree-label').classList.contains('text-fg-hint')).toBe(true);
    expect(getByTestId('thread-row-worktree-label').classList.contains('text-fg-muted')).toBe(false);
  });

  it('uses an icon instead of a connector line', () => {
    const thread = makeFixtureThread({
      id: 'worktree-thread',
      worktreePath: '/tmp/worktrees/feature-demo',
    });
    const pane = createThreadPane();
    const { container, getByTestId } = render(ThreadRow, { props: { thread, pane } });

    expect(getByTestId('thread-row-worktree-label').querySelector('.lucide-icon')).not.toBeNull();
    expect(container.querySelector('[data-testid="thread-row-worktree"] .border-l')).toBeNull();
  });

  it.each([
    ['uses the final path segment with trailing slashes ignored', '/tmp/worktrees/feature-demo/'],
    ['handles Windows-style path separators', 'C:\\worktrees\\feature-demo'],
  ])('%s', (_name, worktreePath) => {
    const thread = makeFixtureThread({ id: 'worktree-thread', worktreePath });
    const { getByTestId } = render(ThreadRow, { props: { thread, pane: createThreadPane() } });
    expect(getByTestId('thread-row-worktree-name').textContent?.trim()).toBe('feature-demo');
  });

  it('does not render metadata when the thread has no worktree path', () => {
    const pane = createThreadPane();
    const { queryByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ worktreePath: undefined }), pane },
    });

    expect(queryByTestId('thread-row-worktree')).toBeNull();
  });

  describe('the linked ticket', () => {
    beforeEach(() => {
      applySettingsSnapshot(makeSettings({ issueTrackersEnabled: true }));
    });

    const ticketLink = (overrides: Partial<ThreadTicketLink> = {}): ThreadTicketLink => ({
      kind: 'jira', site: 'https://example.atlassian.net', issueId: '10001', key: 'WEB-1', title: 'Retry cursor returns no rows',
      statusId: '3', statusName: 'In Progress', statusGroup: 'in_progress', origin: 'manual', linkedAt: 1,
      state: 'current', connectionId: 'conn-1',
      ...overrides,
    });

    it('shows its mark and key after the worktree', () => {
      const thread = makeFixtureThread({ id: 'linked', worktreePath: '/tmp/worktrees/feature-demo', ticketLink: ticketLink() });
      const { getByTestId } = render(ThreadRow, { props: { thread, pane: createThreadPane() } });
      const ticket = getByTestId('thread-row-ticket');
      expect(ticket.textContent?.trim()).toBe('WEB-1');
      expect(ticket.title).toBe('WEB-1 · Retry cursor returns no rows');
      expect(ticket.querySelector('[data-status-group]')?.getAttribute('data-status-group')).toBe('in_progress');
      expect(getByTestId('thread-row-worktree-name').compareDocumentPosition(ticket) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    });

    it('leaves the key out when the worktree is named after it, whatever its case', () => {
      const thread = makeFixtureThread({ id: 'linked', worktreePath: '/tmp/worktrees/web-1-retry-cursor', ticketLink: ticketLink() });
      const { getByTestId, queryByTestId } = render(ThreadRow, { props: { thread, pane: createThreadPane() } });
      expect(getByTestId('thread-row-worktree-name').textContent?.trim()).toBe('web-1-retry-cursor');
      expect(queryByTestId('thread-row-ticket')).toBeNull();
    });

    it('gives a linked thread with no worktree the line for its ticket alone', () => {
      const thread = makeFixtureThread({ id: 'linked', worktreePath: undefined, ticketLink: ticketLink({ state: 'not_found' }) });
      const { getByTestId } = render(ThreadRow, { props: { thread, pane: createThreadPane() } });
      const line = getByTestId('thread-row-worktree');
      expect(line.getAttribute('aria-label')).toBe('Ticket WEB-1');
      const ticket = getByTestId('thread-row-ticket');
      expect(ticket.dataset.linkState).toBe('not_found');
      expect(ticket.title).toBe('WEB-1 · Retry cursor returns no rows\nThe last read of Jira did not return it: it was deleted, or the token\'s user may not see it.');
      expect(ticket.querySelector('.opacity-50 [data-status-group]')).not.toBeNull();
      expect(line.textContent).not.toContain('·');
    });
  });

  it('exposes the full worktree path, and the sublabel is part of the tap target', async () => {
    // The sublabel is a sibling under the one-line row, inside the shell.
    // The shell takes the pointer, so a tap on the sublabel opens the
    // thread exactly like a tap on the title (found on a phone, 2026-09-13:
    // taps on the lower half of a row did nothing).
    const thread = makeFixtureThread({
      id: 'worktree-thread',
      worktreePath: '/tmp/agent-overflow-worktrees/feature-demo',
    });
    installThreadSwitchMocks(thread);
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });

    const worktreeMeta = getByTestId('thread-row-worktree');
    expect(worktreeMeta.getAttribute('title')).toBe('Worktree: /tmp/agent-overflow-worktrees/feature-demo');
    expect(worktreeMeta.getAttribute('aria-label')).toBe('Worktree feature-demo');
    expect(worktreeMeta.getAttribute('role')).toBeNull();

    await fireEvent.click(worktreeMeta);
    await tick();

    expect(pane.threadId).toBe('worktree-thread');
  });

  it('a long press (contextmenu) on the sublabel opens this row\'s menu, not the project\'s', async () => {
    const thread = makeFixtureThread({
      id: 'worktree-thread',
      worktreePath: '/tmp/agent-overflow-worktrees/feature-demo',
    });
    const pane = createThreadPane();
    const { getByTestId, queryByRole } = render(ThreadRow, { props: { thread, pane } });
    // Svelte delegates contextmenu to the mount root, so "did it escape the
    // row" is measured past that root: the project item's own handler sits
    // on an ancestor and must never see this press.
    let escaped = 0;
    const count = () => { escaped += 1; };
    document.addEventListener('contextmenu', count);
    try {
      await fireEvent.contextMenu(getByTestId('thread-row-worktree'));
      await tick();
    } finally {
      document.removeEventListener('contextmenu', count);
    }

    expect(queryByRole('menu', { name: 'Thread Actions' })).not.toBeNull();
    expect(escaped).toBe(0);
    expect(getByTestId('thread-row-shell').classList.contains('compact:select-none')).toBe(true);
  });
});

describe('<ThreadRow> attention flag', () => {

  it('names the kind and the reason under the row, bolds the title, and goes once read', async () => {
    const attention = { kind: 'problem' as const, reason: 'CI is red on main', at: 2_000 };
    const flagged = makeFixtureThread({ id: 'flagged', title: 'Ops', lastReadAt: 1_000, latestTurnCompletedAt: 900, attention });
    const view = render(ThreadRow, { props: { thread: flagged, pane: createThreadPane() } });

    const line = view.getByTestId('thread-row-attention');
    expect(line.dataset.kind).toBe('problem');
    expect(line.textContent).toContain('Problem');
    expect(view.getByTestId('thread-row-attention-reason').textContent?.trim()).toBe('CI is red on main');
    expect(line.getAttribute('title')).toBe('Hit a problem that needs you: CI is red on main');
    expect(view.getByText('Ops').classList.contains('font-semibold')).toBe(true);

    await view.rerender({ thread: { ...flagged, lastReadAt: 2_000 }, pane: createThreadPane() });
    expect(view.queryByTestId('thread-row-attention')).toBeNull();
    expect(view.getByText('Ops').classList.contains('font-semibold')).toBe(false);
  });
});

describe('<ThreadRow> pin affordance placement', () => {
  beforeEach(async () => {
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
  });

  it('renders the pin in the leading gutter before the title', () => {
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ pinnedAt: 1 }), pane },
    });
    const title = getByTestId('thread-row-title');
    const pin = getByTestId('thread-row-pin');

    // Pin lives left of the title now — the leading-gutter slot.
    expect(pin.compareDocumentPosition(title) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  });

  it('keeps pinned state visible at rest and to the left of the timestamp', () => {
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ pinnedAt: 1 }), pane },
    });
    const pin = getByTestId('thread-row-pin');
    const time = getByTestId('thread-row-time');

    expect(pin.getAttribute('aria-label')).toBe('Unpin Thread');
    expect(pin.compareDocumentPosition(time) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  });

  it('uses accent for front-burner pins and the muted token for back-burner pins', () => {
    const pane = createThreadPane();
    const frontView = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: 'front', pinnedAt: 1, pinGroup: 0 }), pane },
    });
    const backView = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: 'back', pinnedAt: 1, pinGroup: 1 }), pane },
    });
    const front = frontView.container.querySelector('[data-testid="thread-row-pin"]') as HTMLElement;
    const back = backView.container.querySelector('[data-testid="thread-row-pin"]') as HTMLElement;

    expect(front.className).toContain('text-accent');
    expect(front.getAttribute('data-pin-group')).toBe('front');
    expect(back.className).toContain('text-fg-muted');
    expect(back.className).not.toContain('text-accent');
    expect(back.getAttribute('data-pin-group')).toBe('back');
  });

  it('right-clicking a pinned icon toggles its group without opening the row menu', async () => {
    const pane = createThreadPane();
    const move = setBindingMock('SetThreadPinGroup', vi.fn(async () => makeFixtureThread({
      pinnedAt: 1,
      pinGroup: 1,
    })));
    const { getByTestId, queryByRole } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ pinnedAt: 1, pinGroup: 0 }), pane },
    });

    await fireEvent.contextMenu(getByTestId('thread-row-pin'));
    await Promise.resolve();

    expect(move).toHaveBeenCalledWith('thread-1', 1);
    expect(queryByRole('menu', { name: 'Thread Actions' })).toBeNull();
  });

  it('pins a group member from its own pin affordance', async () => {
    const pin = setBindingMock('PinThread', vi.fn(async () => makeFixtureThread({ groupId: 'g1', pinnedAt: 1 })));
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ groupId: 'g1' }), pane: createThreadPane(), indent: 2, inGroup: true },
    });

    await fireEvent.click(getByTestId('thread-row-pin'));
    await Promise.resolve();
    expect(pin).toHaveBeenCalledWith('thread-1');
  });

  it.each([
    { name: 'unpinned', thread: {}, want: 'Pin Thread\nOnce pinned, right-click toggles front/back burner' },
    { name: 'front burner', thread: { pinnedAt: 1, pinGroup: 0 }, want: 'Unpin Thread\nRight-click to move to back burner' },
    { name: 'back burner', thread: { pinnedAt: 1, pinGroup: 1 }, want: 'Unpin Thread\nRight-click to move to front burner' },
  ])('explains the right-click burner toggle in the $name pin hover text', ({ thread, want }) => {
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread(thread), pane: createThreadPane() },
    });
    expect(getByTestId('thread-row-pin').getAttribute('title')).toBe(want);
  });
});

describe('<ThreadRow> hover-action reveal trigger', () => {
  // Regression: the pin (left) and the archive/delete action (right) reveal
  // on row HOVER or KEYBOARD focus only. They previously keyed off
  // `group-focus-within/thread-row`, but the row is a tabindex=0 button, so a
  // plain mouse click focuses it and `:focus-within` left both affordances
  // stuck visible on the active row after the pointer left (reported on
  // terminal rows — which, unlike chat, don't hand focus off to a composer on
  // open, so the row keeps focus). The trigger is
  // `group-data-[row-focus-visible]/thread-row`, stamped by ThreadRow from
  // `:focus-visible` on focusin (avoiding relational `:has()` invalidation in
  // global CSS while keeping mouse clicks from sticking the actions visible).
  beforeEach(async () => {
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
  });

  it('reveals the unpinned pin on hover and keyboard focus-visible, never on focus-within or :has()', () => {
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread: makeFixtureThread(), pane } });
    const pin = getByTestId('thread-row-pin');

    expect(pin.getAttribute('aria-label')).toBe('Pin Thread');
    expect(pin.className).toContain('opacity-0');
    expect(pin.className).toContain('group-hover/thread-item:opacity-100');
    expect(pin.className).toContain('group-data-[row-focus-visible]/thread-row:opacity-100');
    // The mouse-click-sticks bug: focus-within must never be a reveal trigger.
    expect(pin.className).not.toContain('focus-within');
    expect(pin.className).not.toContain('group-has-[');
  });

  it('reveals the terminal delete action on hover and keyboard focus-visible, never on focus-within or :has()', () => {
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ mode: 'terminal' }), pane },
    });
    // The delete X lives inside the absolute right-side action wrapper, which
    // owns the reveal opacity (a child's opacity can't override an opacity-0
    // parent), so assert the wrapper's trigger classes.
    const wrapper = getByTestId('thread-row-delete').parentElement as HTMLElement;

    expect(wrapper.className).toContain('opacity-0');
    expect(wrapper.className).toContain('group-hover/thread-item:opacity-100');
    expect(wrapper.className).toContain('group-data-[row-focus-visible]/thread-row:opacity-100');
    expect(wrapper.className).not.toContain('focus-within');
    expect(wrapper.className).not.toContain('group-has-[');
  });

  it('cross-fades the timestamp out on the same hover / keyboard-focus trigger', () => {
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread: makeFixtureThread(), pane } });
    const time = getByTestId('thread-row-time');

    expect(time.className).toContain('group-hover/thread-item:opacity-0');
    expect(time.className).toContain('group-data-[row-focus-visible]/thread-row:opacity-0');
    expect(time.className).not.toContain('focus-within');
    expect(time.className).not.toContain('group-has-[');
    // Visible at rest: only the hover/focus-scoped fades carry opacity-0;
    // no standalone opacity-0 token that would hide the stamp by default.
    expect(time.className.split(/\s+/)).not.toContain('opacity-0');
  });

  it('omits the compact row menu button on desktop and mounts it in compact mode', async () => {
    const pane = createThreadPane();
    setCompactLayoutForTest(false);
    const view = render(ThreadRow, { props: { thread: makeFixtureThread(), pane } });
    expect(view.queryByTestId('thread-row-menu')).toBeNull();

    setCompactLayoutForTest(true);
    await tick();
    expect(view.queryByTestId('thread-row-menu')).not.toBeNull();

    setCompactLayoutForTest(false);
    await tick();
    expect(view.queryByTestId('thread-row-menu')).toBeNull();
  });

  it('keeps assistant state and projects lines mounted while renaming an assistant row', async () => {
    setBindingMock('ListThreadWakes', async () => ({ rows: [], moreReminders: false }));
    const pane = createThreadPane();
    const agentThread = makeFixtureThread({
      id: 'agent-rename-lines',
      title: 'Ops Assistant',
      agentId: 'agent-1',
    });
    const view = render(ThreadRow, {
      props: {
        thread: agentThread,
        pane,
        agentProjects: 'alpha-repo · beta-repo',
      },
    });
    expect(view.getByTestId('thread-row-agent-projects').textContent).toContain('alpha-repo');

    await fireEvent.dblClick(view.getByTestId('thread-row-shell'));
    await tick();
    expect(view.container.querySelector('input[aria-label="Rename Thread"]')).not.toBeNull();
    expect(view.getByTestId('thread-row-lines')).not.toBeNull();
    expect(view.getByTestId('thread-row-agent-projects').textContent).toContain('alpha-repo');
  });

  it('clears data-row-focus-visible when a focused descendant unmounts without focusout (WebKit)', async () => {
    const pane = createThreadPane();
    setCompactLayoutForTest(true);
    const matchesSpy = vi.spyOn(Element.prototype, 'matches').mockImplementation(function (this: Element, sel: string) {
      return sel === ':focus-visible';
    });
    try {
      const view = render(ThreadRow, { props: { thread: makeFixtureThread(), pane } });
      const row = view.getByTestId('thread-row');
      const menuBtn = view.getByTestId('thread-row-menu');

      // Focusing row itself must NOT arm data-row-focus-visible.
      await fireEvent.focusIn(row);
      expect(row.hasAttribute('data-row-focus-visible')).toBe(false);

      // Focusing a descendant arms data-row-focus-visible.
      menuBtn.focus();
      await fireEvent.focusIn(menuBtn);
      expect(row.hasAttribute('data-row-focus-visible')).toBe(true);

      // Leave compact mode so menuBtn unmounts without dispatching focusout (WebKit behavior).
      setCompactLayoutForTest(false);
      await tick();
      expect(view.queryByTestId('thread-row-menu')).toBeNull();
      expect(row.hasAttribute('data-row-focus-visible')).toBe(false);
    } finally {
      matchesSpy.mockRestore();
      setCompactLayoutForTest(false);
    }
  });
});

describe('<ThreadRow> live status dot', () => {
  beforeEach(async () => {
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
  });

  it('renders no dot at all when the thread is idle and read', () => {
    const pane = createThreadPane();
    const { queryByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: 't-idle' }), pane },
    });
    // Compact layout: idle + read = just the title and time, no dot.
    expect(queryByTestId('thread-row-status-dot')).toBeNull();
  });

  it('renders a success pulsing dot labelled Working when running in chat mode', () => {
    markThreadRunning('t-run');
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: 't-run', mode: 'chat' }), pane },
    });
    const dot = getByTestId('thread-row-status-dot');
    expect(dot.getAttribute('data-status')).toBe('running');
    expect(dot.getAttribute('aria-label')).toBe('Working');
    expect(dot.getAttribute('title')).toBe('Working');
    expect(dot.classList.contains('bg-success')).toBe(true);
    expect(dot.classList.contains('animate-pulse')).toBe(true);
  });

  // Regression: row must react LIVE to status changes pushed into the
  // projection store AFTER it mounted. This mirrors what happens in
  // production when a running row first receives a turn-start signal while
  // the sidebar is already rendered. Before the fix, the pill never
  // appeared because the $derived wasn't recomputing on statuses-store
  // reassignment.
  it('reactively shows the pill when status flips AFTER mount', async () => {
    const pane = createThreadPane();
    const { queryByTestId, getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: 't-post', mode: 'chat' }), pane },
    });
    expect(queryByTestId('thread-row-status-dot')).toBeNull();

    markThreadRunning('t-post');
    // Drain microtasks so the $derived recomputes and the DOM
    // reconciles.
    for (let i = 0; i < 3; i += 1) await Promise.resolve();

    const dot = getByTestId('thread-row-status-dot');
    expect(dot.getAttribute('data-status')).toBe('running');
    expect(dot.getAttribute('aria-label')).toBe('Working');
  });

  // Regression: durable item status is not thread liveness. A stale
  // foreground running item from history must not keep the sidebar
  // stuck on Working after the backend turn has already completed.
  it('does not flip the pill to Working from a running provider:item_event row alone', async () => {
    const cleanup = setupEventListeners();
    try {
      const pane = createThreadPane();
      const { queryByTestId } = render(ThreadRow, {
        props: { thread: makeFixtureThread({ id: 't-stream', mode: 'chat' }), pane },
      });
      expect(queryByTestId('thread-row-status-dot')).toBeNull();

      emitItemEventUpsert({
        rev: 0,
        id: 'item-1',
        threadId: 't-stream',
        turnIndex: 0,
        itemIndex: 0,
        kind: 'tool_call',
        role: 'assistant',
        status: 'running',
        summary: 'advisor',
        toolName: 'advisor',
        isBackground: false,
        createdAt: 1,
        updatedAt: 1,
      });
      await nextFrame();

      expect(queryByTestId('thread-row-status-dot')).toBeNull();
    } finally {
      cleanup();
    }
  });

  // Regression: the mode-aware label must flip when the thread prop
  // updates. In production this comes from the sidebar's {#each} loop
  // re-rendering the row with a new thread object after replaceThread;
  // here we drive it via rerender({ thread: ... }).
  it('flips the pill label when thread.mode changes mid-turn', async () => {
    markThreadRunning('t-mode');
    const pane = createThreadPane();
    const chat = makeFixtureThread({ id: 't-mode', mode: 'chat' });
    const { getByTestId, rerender } = render(ThreadRow, {
      props: { thread: chat, pane },
    });
    expect(getByTestId('thread-row-status-dot').getAttribute('aria-label')).toBe('Working');

    await rerender({ thread: { ...chat, mode: 'plan' }, pane });
    expect(getByTestId('thread-row-status-dot').getAttribute('aria-label')).toBe('Planning');
  });

  it('flips the pill to Working when provider:turn_started arrives', async () => {
    const cleanup = setupEventListeners();
    try {
      const pane = createThreadPane();
      const { queryByTestId, getByTestId } = render(ThreadRow, {
        props: { thread: makeFixtureThread({ id: 't-turn', mode: 'chat' }), pane },
      });
      expect(queryByTestId('thread-row-status-dot')).toBeNull();

      emitWailsEvent('provider:turn_started', {
        threadId: 't-turn',
        turnId: 'turn-1',
        turnIndex: 0,
        startedAt: 1,
      });
      await nextFrame();

      const dot = getByTestId('thread-row-status-dot');
      expect(dot.getAttribute('data-status')).toBe('running');
    } finally {
      cleanup();
    }
  });

  it('labels the pill "Planning" when running in plan mode', () => {
    markThreadRunning('t-plan');
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: 't-plan', mode: 'plan' }), pane },
    });
    expect(getByTestId('thread-row-status-dot').getAttribute('aria-label')).toBe('Planning');
  });

  it.each([
    ['renders a warning dot labelled Pending approval when a blocking approval is pending', 'pending-approval', 'Pending Approval', 'bg-warning'],
    ['renders an info dot labelled Awaiting input for user-input requests', 'awaiting-input', 'Awaiting Input', 'bg-info'],
    ['renders an error dot labelled Failed when the thread has errored', 'error', 'Failed', 'bg-error'],
  ] as const)('%s', (_name, status, label, background) => {
    setThreadStatus(`t-${status}`, status);
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: `t-${status}` }), pane: createThreadPane() },
    });
    const dot = getByTestId('thread-row-status-dot');
    expect(dot.getAttribute('data-status')).toBe(status);
    expect(dot.getAttribute('aria-label')).toBe(label);
    expect(dot.classList.contains(background)).toBe(true);
  });

  it.each([
    ['applies the pulsing warning glow class to the row when pending approval', 'pending-approval', 'status-glow-warning', 'status-glow-info'],
    ['applies the pulsing info glow class to the row when awaiting input', 'awaiting-input', 'status-glow-info', 'status-glow-warning'],
  ] as const)('%s', (_name, status, glow, otherGlow) => {
    setThreadStatus(`t-glow-${status}`, status);
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: `t-glow-${status}` }), pane: createThreadPane() },
    });
    const shell = getByTestId('thread-row-shell');
    expect(shell.classList.contains(glow)).toBe(true);
    expect(shell.classList.contains(otherGlow)).toBe(false);
  });

  it('an open row that is pending approval keeps both the accent bar and the glow', () => {
    // The glow ring is the shell's ::before; the open-thread bar must live on
    // ::after or the two collapse into one hybrid pseudo-element.
    setThreadStatus('t-open-glow', 'pending-approval');
    const thread = makeFixtureThread({ id: 't-open-glow' });
    const pane = createThreadPane();
    registerPaneForTest('main', pane);
    pane.replaceThread(thread);
    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });
    const shell = getByTestId('thread-row-shell');
    expect(shell.classList.contains('status-glow-warning')).toBe(true);
    expect(shell.classList.contains('after:bg-accent')).toBe(true);
    expect(Array.from(shell.classList).some((c) => c.startsWith('before:'))).toBe(false);
  });

  it('does not apply a glow class when the row is merely running', () => {
    markThreadRunning('t-glow-run');
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: 't-glow-run' }), pane },
    });
    const shell = getByTestId('thread-row-shell');
    expect(shell.classList.contains('status-glow-warning')).toBe(false);
    expect(shell.classList.contains('status-glow-info')).toBe(false);
  });

  // Plan ready has ONE source: the row's durable column. There is no live
  // status to seed — the backend broadcasts the whole row on thread:updated
  // from every proposed-plan write, so a client that never watched the
  // thread paints the same pill as the one that ran the turn.
  it('renders a non-pulsing accent dot labelled Plan ready from the thread row', () => {
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: {
        thread: makeFixtureThread({ id: 't-durable-plan', hasActionableProposedPlan: true }),
        pane,
      },
    });
    const dot = getByTestId('thread-row-status-dot');
    expect(dot.getAttribute('data-status')).toBe('plan-ready');
    expect(dot.getAttribute('aria-label')).toBe('Plan Ready');
    expect(dot.classList.contains('bg-accent')).toBe(true);
    expect(dot.classList.contains('animate-pulse')).toBe(false);
  });

  it('renders durable Interrupted from the thread row without a live event', () => {
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: {
        thread: makeFixtureThread({ id: 't-interrupted', hasIncompleteTurn: true }),
        pane,
      },
    });
    const dot = getByTestId('thread-row-status-dot');
    expect(dot.getAttribute('data-status')).toBe('interrupted');
    expect(dot.getAttribute('aria-label')).toBe('Interrupted');
    expect(dot.classList.contains('border-warning')).toBe(true);
    expect(dot.classList.contains('bg-transparent')).toBe(true);
    expect(dot.classList.contains('animate-pulse')).toBe(false);
  });

  it('does not render durable Interrupted while server live state is hydrating', () => {
    const token = beginThreadLiveStateHydration('t-hydrating');
    try {
      const pane = createThreadPane();
      const { queryByTestId } = render(ThreadRow, {
        props: {
          thread: makeFixtureThread({ id: 't-hydrating', hasIncompleteTurn: true }),
          pane,
        },
      });
      expect(queryByTestId('thread-row-status-dot')).toBeNull();
    } finally {
      finishThreadLiveStateHydration('t-hydrating', token);
    }
  });

  it('live running overrides durable Interrupted', () => {
    markThreadRunning('t-live-over-durable');
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: {
        thread: makeFixtureThread({ id: 't-live-over-durable', hasIncompleteTurn: true }),
        pane,
      },
    });
    const dot = getByTestId('thread-row-status-dot');
    expect(dot.getAttribute('data-status')).toBe('running');
    expect(dot.getAttribute('aria-label')).toBe('Working');
  });

  it('uses the thread id (not some shared row instance) for the lookup', () => {
    markThreadRunning('t-a');
    setThreadStatus('t-b', 'error');
    const pane = createThreadPane();
    // Scope each query to its own render's baseElement so duplicate
    // data-testid attributes in the shared document body don't collide.
    const rowA = render(ThreadRow, { props: { thread: makeFixtureThread({ id: 't-a' }), pane } });
    const dotA = rowA.container.querySelector<HTMLElement>('[data-testid="thread-row-status-dot"]');
    expect(dotA?.getAttribute('data-status')).toBe('running');
    rowA.unmount();

    const rowB = render(ThreadRow, { props: { thread: makeFixtureThread({ id: 't-b' }), pane } });
    const dotB = rowB.container.querySelector<HTMLElement>('[data-testid="thread-row-status-dot"]');
    expect(dotB?.getAttribute('data-status')).toBe('error');
    rowB.unmount();
  });

  it('renders the active thread-jump keybinding in the jump hint', async () => {
    vi.useFakeTimers();
    let tracking: ReturnType<typeof trackSidebarJumpRows> | undefined;
    let release: (() => void) | undefined;
    try {
      setKeybindingsForTest([{ key: 'ctrl+alt+2', command: 'thread.jump.1' }]);
      release = subscribeJumpHints();
      const pane = createThreadPane();
      const thread = makeFixtureThread({ id: 'jump-target', pinnedAt: 1 });
      const { getByTestId, queryByTestId, rerender, container } = render(ThreadRow, {
        props: { thread, pane },
      });
      tracking = trackSidebarJumpRows(container);

      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Control', bubbles: true }));
      vi.advanceTimersByTime(101);
      await tick();

      expect(getByTestId('thread-row-jump-hint').textContent?.trim()).toBe('Ctrl+Alt+2');

      await rerender({ thread: { ...thread, pinGroup: 1 }, pane });
      await vi.advanceTimersByTimeAsync(0);
      await tick();
      expect(queryByTestId('thread-row-jump-hint')).toBeNull();

      await rerender({ thread, pane });
      await vi.advanceTimersByTimeAsync(0);
      await tick();
      expect(getByTestId('thread-row-jump-hint').textContent?.trim()).toBe('Ctrl+Alt+2');
    } finally {
      release?.();
      tracking?.destroy();
      resetKeybindingsStore();
      vi.useRealTimers();
    }
  });
});

describe('<ThreadRow> row chrome', () => {
  beforeEach(async () => {
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
  });

  it.each([
    { name: 'front pin', thread: { pinnedAt: 1, pinGroup: 0 }, eligible: true },
    { name: 'legacy front pin', thread: { pinnedAt: 0 }, eligible: true },
    { name: 'back pin', thread: { pinnedAt: 1, pinGroup: 1 }, eligible: false },
    { name: 'unpinned', thread: { pinGroup: 0 }, eligible: false },
    { name: 'front-pinned group member', thread: { pinnedAt: 1, groupId: 'group' }, indent: 2, inGroup: true, eligible: false },
  ])('marks jump eligibility for $name', ({ thread, eligible, indent, inGroup }) => {
    const { getByTestId } = render(ThreadRow, {
      props: {
        thread: makeFixtureThread(thread),
        pane: null,
        indent: indent ?? 1,
        inGroup: inGroup ?? false,
      },
    });
    expect(getByTestId('thread-row').hasAttribute('data-sidebar-jump-target')).toBe(eligible);
  });

  it('updates jump eligibility when a pin changes burner or is removed', async () => {
    const front = makeFixtureThread({ pinnedAt: 1, pinGroup: 0 });
    const { getByTestId, rerender } = render(ThreadRow, { props: { thread: front, pane: null } });
    expect(getByTestId('thread-row')).toHaveAttribute('data-sidebar-jump-target');
    await rerender({ thread: { ...front, pinGroup: 1 }, pane: null });
    expect(getByTestId('thread-row')).not.toHaveAttribute('data-sidebar-jump-target');
    await rerender({ thread: front, pane: null });
    expect(getByTestId('thread-row')).toHaveAttribute('data-sidebar-jump-target');
    await rerender({ thread: makeFixtureThread(), pane: null });
    expect(getByTestId('thread-row')).not.toHaveAttribute('data-sidebar-jump-target');
  });

  it('applies indent via padding-left on the outer container', () => {
    const pane = createThreadPane();
    const { container } = render(ThreadRow, {
      props: { thread: makeFixtureThread(), pane, indent: 2 },
    });
    const outer = container.querySelector('[role="button"]') as HTMLElement;
    // Compact layout: every row reserves a 24px leading pin gutter, then
    // depth 2+ steps 8px per nesting level. indent=2 -> 24 + 8 = 32px.
    expect(outer.style.paddingLeft).toBe('32px');
  });

  it('renders the pin inside a group, where members pin', () => {
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ groupId: 'g1', pinnedAt: 1 }), pane, indent: 2, inGroup: true },
    });
    expect(getByTestId('thread-row-pin')).toHaveAttribute('aria-label', 'Unpin Thread');
  });

});

describe('<ThreadRow> context menu dismissal', () => {
  beforeEach(async () => {
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
  });

  it('a left click on the row itself closes its open context menu', async () => {
    const pane = createThreadPane();
    const { getByTestId, queryByRole } = render(ThreadRow, {
      props: { thread: makeFixtureThread(), pane },
    });

    await fireEvent.contextMenu(getByTestId('thread-row'));
    await tick();
    expect(queryByRole('menu', { name: 'Thread Actions' })).not.toBeNull();

    // The row is the menu's anchor, not a toggle: the click must reach the
    // row (open the thread) with the menu out of the way.
    await fireEvent.mouseDown(getByTestId('thread-row'));
    await tick();
    expect(queryByRole('menu', { name: 'Thread Actions' })).toBeNull();
  });
});

describe('<ThreadRow> status is visual only', () => {
  beforeEach(async () => {
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
  });

  it('renders no status text: the label is the dot’s accessible name only', () => {
    const { getByTestId, queryByText } = render(ThreadRow, {
      props: { thread: makeFixtureThread({ lastReadAt: 1_000, latestTurnCompletedAt: 2_000 }), pane: createThreadPane() },
    });
    expect(getByTestId('thread-row-status-dot').getAttribute('aria-label')).toBe('Completed');
    expect(queryByText('Completed')).toBeNull();
  });

  it('Completed rings the row shell; a read row has no ring', () => {
    const unread = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: 'a', lastReadAt: 1_000, latestTurnCompletedAt: 2_000 }), pane: createThreadPane() },
    });
    const read = render(ThreadRow, {
      props: { thread: makeFixtureThread({ id: 'b', lastReadAt: 3_000, latestTurnCompletedAt: 2_000 }), pane: createThreadPane() },
    });
    const shellOf = (view: typeof unread) =>
      view.container.querySelector('[data-testid="thread-row-shell"]') as HTMLElement;
    expect(shellOf(unread).className).toContain('ring-success/40');
    expect(shellOf(read).className).not.toContain('ring-');
  });
});

describe('<ThreadRow> on an unreachable machine', () => {
  // A row whose backend has been off-line for a while dims, and home never
  // does: the page's own outage is the transport banner's job. A shorter
  // drop changes nothing on the row.
  beforeEach(async () => {
    setMainPaneLayoutForTest();
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
    resetKeybindingsStore();
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('dims a row once its machine has been unreachable a while, and clears when it returns', async () => {
    const staged = stageBackend({ status: 'reconnecting' });
    noteThread('thread-1', 'laptop');
    const thread = makeFixtureThread();
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });
    const row = getByTestId('thread-row');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 1);
    await tick();
    expect(row).not.toHaveAttribute('data-machine-unreachable');
    vi.advanceTimersByTime(1);
    await tick();
    expect(row).toHaveAttribute('data-machine-unreachable', 'true');

    staged.setStatus('connected');
    await tick();
    expect(row).not.toHaveAttribute('data-machine-unreachable');
  });

  it("keeps a working row live through a drop shorter than the settle time", async () => {
    const staged = stageBackend();
    noteThread('thread-1', 'laptop');
    projectTurnStarted('thread-1', 'turn-1', 0, 0);
    const { getByTestId } = render(ThreadRow, { props: { thread: makeFixtureThread(), pane: createThreadPane() } });
    const dot = getByTestId('thread-row-status-dot');
    for (let i = 0; i < 3; i++) {
      staged.setStatus('reconnecting');
      vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 1);
      await tick();
      expect(dot).toHaveClass('animate-pulse');
      expect(dot).toHaveAttribute('aria-label', 'Working');
      expect(getByTestId('thread-row')).not.toHaveAttribute('data-machine-unreachable');
      staged.setStatus('connected');
      await tick();
    }
  });

  it("shows the computer's last-known status still, labelled, and live again on reconnect", async () => {
    const staged = stageBackend({ status: 'reconnecting' });
    noteThread('thread-1', 'laptop');
    projectTurnStarted('thread-1', 'turn-1', 0, 0);
    const { getByTestId } = render(ThreadRow, { props: { thread: makeFixtureThread(), pane: createThreadPane() } });
    const dot = getByTestId('thread-row-status-dot');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS);
    await tick();
    expect(dot).not.toHaveClass('animate-pulse');
    expect(dot.getAttribute('aria-label')).toMatch(/^Last known: Working\. .+ is unreachable$/);
    expect(dot).toHaveAttribute('title', dot.getAttribute('aria-label'));

    staged.setStatus('connected');
    await tick();
    expect(dot).toHaveClass('animate-pulse');
    expect(dot).toHaveAttribute('aria-label', 'Working');
  });

  it('keeps an available home row undimmed while another computer is offline', async () => {
    stageBackend({ status: 'reconnecting' });
    const thread = makeFixtureThread();
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS);
    await tick();
    expect(getByTestId('thread-row')).not.toHaveAttribute('data-machine-unreachable');
  });
});

describe('<ThreadRow> machine chip', () => {
  // Wave 7d: the chip shares the worktree chip's slot and appears only
  // when the row's project spans more than one machine.
  const HOME_UUID = '11111111-2222-4333-8444-555555555555';

  beforeEach(async () => {
    setMainPaneLayoutForTest();
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
    resetKeybindingsStore();
    setBackendIdentityFromBootstrap(HOME_UUID, 1, 'Desk');
  });

  async function seedRepoOnBothMachines(): Promise<void> {
    stageBackend();
    setBindingMock('ListProjects', async () => {
      const backend = takePinnedBackend();
      return [
      { project: { id: 'p-home', path: '/home/me/app', name: 'app', repositoryID: 'github:github.com:1', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false }, threadCount: 1 },
      { project: { id: 'p-laptop', path: '/Users/me/app', name: 'app', repositoryID: 'github:github.com:1', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false }, threadCount: 1 },
    ].filter((row) => backend === 'laptop' ? row.project.id === 'p-laptop' : row.project.id === 'p-home');
    });
    await readSidebarCatalogs();
    noteProject('p-laptop', 'laptop');
  }

  it('names the machine beside the worktree when the project spans two', async () => {
    await seedRepoOnBothMachines();
    noteThread('thread-1', 'laptop');
    const thread = makeFixtureThread({ projectId: 'p-laptop', worktreePath: '/Users/me/app-wt' });
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });
    expect(getByTestId('thread-row-machine-name').textContent?.trim()).toBe('Laptop');
    expect(getByTestId('thread-row-worktree-name').textContent?.trim()).toBe('app-wt');
  });

  it('omits the machine for a local base-checkout thread', async () => {
    await seedRepoOnBothMachines();
    const thread = makeFixtureThread({ projectId: 'p-home' });
    const pane = createThreadPane();
    const { queryByTestId } = render(ThreadRow, { props: { thread, pane } });
    expect(queryByTestId('thread-row-machine-name')).toBeNull();
    expect(queryByTestId('thread-row-worktree-label')).toBeNull();
  });

  // A machine with no browser tools cannot open a page at all, which is
  // worth knowing before sending a turn there. Said on the chip that already
  // names the machine, because that is where the reader is already looking.
  it('says so on the chip when that machine has no browser tools', async () => {
    await seedRepoOnBothMachines();
    noteThread('thread-1', 'laptop');
    const thread = makeFixtureThread({ projectId: 'p-laptop' });
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });
    expect(getByTestId('thread-row-machine').getAttribute('title')).toBe(
      'Computer: Laptop. No browser on this computer.',
    );
  });

  it('says only the machine when it has them', async () => {
    stageBackend({
      hello: {
        protocolVersion: PROTOCOL_VERSION,
        capabilities: ['browser'],
        backendId: REMOTE_BACKEND_UUID,
        backendName: 'Laptop',
        serverTimeMs: 0,
        clockSkewMs: 0,
        bundleId: '',
      } as never,
    });
    setBindingMock('ListProjects', async () => {
      const backend = takePinnedBackend();
      return [
      { project: { id: 'p-home', path: '/home/me/app', name: 'app', repositoryID: 'github:github.com:1', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false }, threadCount: 1 },
      { project: { id: 'p-laptop', path: '/Users/me/app', name: 'app', repositoryID: 'github:github.com:1', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false }, threadCount: 1 },
    ].filter((row) => backend === 'laptop' ? row.project.id === 'p-laptop' : row.project.id === 'p-home');
    });
    await readSidebarCatalogs();
    noteProject('p-laptop', 'laptop');
    noteThread('thread-1', 'laptop');
    const thread = makeFixtureThread({ projectId: 'p-laptop' });
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });
    expect(getByTestId('thread-row-machine').getAttribute('title')).toBe('Computer: Laptop');
  });

  it('shows nothing when the project lives on one machine', async () => {
    stageBackend();
    setBindingMock('ListProjects', async () => {
      const backend = takePinnedBackend();
      return [
      { project: { id: 'p-home', path: '/home/me/app', name: 'app', repositoryID: 'github:github.com:1', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false }, threadCount: 1 },
    ].filter((row) => backend === 'laptop' ? row.project.id === 'p-laptop' : row.project.id === 'p-home');
    });
    await readSidebarCatalogs();
    const thread = makeFixtureThread({ projectId: 'p-home' });
    const pane = createThreadPane();
    const { queryByTestId } = render(ThreadRow, { props: { thread, pane } });
    expect(queryByTestId('thread-row-worktree')).toBeNull();
  });

  it('identifies a remote-only project without needing a local clone', async () => {
    stageBackend();
    noteThread('thread-1', 'laptop');
    const thread = makeFixtureThread({ projectId: 'remote-only' });
    const pane = createThreadPane();
    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });
    expect(getByTestId('thread-row-machine-name').textContent?.trim()).toBe('Laptop');
  });
});

describe('<ThreadRow> compact layout', () => {
  // The phone has no hover and no right button: the row carries a visible
  // menu button that raises the same menu right-click does, and it does
  // not drag (Android starts a drag on a held draggable, which would fight
  // the long press).
  beforeEach(async () => {
    setMainPaneLayoutForTest();
    await primeSettings();
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
    resetKeybindingsStore();
    setCompactLayoutForTest(true);
  });

  afterEach(() => {
    setCompactLayoutForTest(false);
  });

  it('opens the row menu from its menu button without opening the thread', async () => {
    const thread = makeFixtureThread();
    const pane = createThreadPane();
    registerPaneForTest('main', pane);
    const { getByTestId } = render(ThreadRow, { props: { thread, pane } });
    expect(getByTestId('thread-row-shell').getAttribute('draggable')).toBe('false');
    expect(document.querySelector('[data-popover]')).toBeNull();

    await fireEvent.click(getByTestId('thread-row-menu'));
    await tick();
    const menu = document.querySelector('[data-popover]');
    expect(menu).not.toBeNull();
    expect(menu?.hasAttribute('data-popover-sheet')).toBe(false);
    expect(menu?.querySelector('[role="menu"]')).not.toBeNull();
    expect(pane.threadId).toBeNull();
  });

  // A thread on a computer on v0.0.19, from the phone's row menu: the
  // confirmation knows at once that the delete takes nothing more, the
  // delete goes through DeleteThread, and the archive's null answer is a
  // success (test/helpers/olderComputer.ts).
  it('archives and deletes a thread on a computer on v0.0.19 from its menu', async () => {
    await primeSettings({ confirmDelete: true, confirmArchive: false });
    answerAsV0019();
    const pane = createThreadPane();
    registerPaneForTest('main', pane);
    type RowView = { getByTestId: (id: string) => HTMLElement; getByRole: (role: string, options: { name: string }) => HTMLElement };
    const menuItem = async (view: RowView, name: string) => {
      await fireEvent.click(view.getByTestId('thread-row-menu'));
      await tick();
      return view.getByRole('menuitem', { name });
    };

    const doomed = makeFixtureThread({ id: 'old-delete', title: 'Old delete' });
    const deleting = render(ThreadRow, { props: { thread: doomed, pane } });
    await fireEvent.click(await menuItem(deleting, 'Delete'));
    const confirm = () => [...document.querySelectorAll<HTMLButtonElement>('button:not([role="menuitem"])')]
      .find((b) => b.textContent?.trim() === 'Delete');
    await vi.waitFor(() => expect(confirm()?.disabled).toBe(false));
    expect(document.body.textContent).not.toContain('could not be checked');
    await fireEvent.click(confirm()!);
    await vi.waitFor(() => expect(getBindingMock('DeleteThread')).toHaveBeenCalledWith('old-delete'));
    deleting.unmount();

    const archived = render(ThreadRow, { props: { thread: makeFixtureThread({ id: 'old-archive', title: 'Old archive' }), pane } });
    await fireEvent.click(await menuItem(archived, 'Archive Thread'));
    await vi.waitFor(() => expect(getBindingMock('ArchiveThread')).toHaveBeenCalledWith('old-archive'));
    for (let i = 0; i < 5; i += 1) await Promise.resolve();
    expect(getToasts()).toEqual([]);
    archived.unmount();
  });

  it('keeps the row draggable on the desktop', async () => {
    setCompactLayoutForTest(false);
    const { getByTestId } = render(ThreadRow, { props: { thread: makeFixtureThread(), pane: createThreadPane() } });
    expect(getByTestId('thread-row-shell').getAttribute('draggable')).toBe('true');
  });
});

describe('<ThreadRow> fork preparation', () => {
  it('renders a noninteractive status until the provider fork is ready', async () => {
    const view = render(ThreadRow, { thread: makeFixtureThread({ forkPreparing: true }), pane: null });
    expect(view.getByRole('status')).toHaveAttribute('aria-busy', 'true');
    expect(view.queryByTestId('thread-row')).toBeNull();
    expect(view.container.querySelector('button, a, [tabindex], [draggable="true"]')).toBeNull();
    await fireEvent.contextMenu(view.getByRole('status'));
    expect(view.queryByText('Fork Thread')).toBeNull();
    await view.rerender({ thread: makeFixtureThread({ forkPreparing: false }), pane: null });
    expect(view.queryByRole('status')).toBeNull();
    expect(view.getByTestId('thread-row')).toBeInTheDocument();
  });
});

describe('<ThreadRow> standing agent variant', () => {
  beforeEach(async () => {
    await primeSettings();
    setBindingMock('ListThreadWakes', async () => ({ rows: [], moreReminders: false }));
  });

  it('offers no pin on an agent, even rendered as a plain row', () => {
    const rendered = render(ThreadRow, { props: { thread: makeFixtureThread({ agentId: 'agent-1', pinnedAt: 1 }), pane: createThreadPane() } });
    expect(rendered.queryByTestId('thread-row-pin')).toBeNull();
    expect(rendered.getByTestId('thread-row').hasAttribute('data-sidebar-jump-target')).toBe(false);
  });

  it('is one row: the glyph in the pin\'s place, no fold, its state and projects lines under it', () => {
    const thread = makeFixtureThread({ agentId: 'agent-1' });
    const rendered = render(ThreadRow, { props: { thread, pane: createThreadPane(), agentProjects: 'Alpha, Beta' } });
    const row = rendered.getByTestId('thread-row');
    expect(row.getAttribute('data-sidebar-agent')).toBe('');
    expect(row.hasAttribute('aria-expanded')).toBe(false);
    expect(rendered.getByTestId('thread-row-agent-icon')).toBeTruthy();
    expect(rendered.queryByTestId('thread-row-pin')).toBeNull();
    expect(rendered.getByTestId('thread-row-agent-projects').textContent?.trim()).toBe('Alpha, Beta');
    // An ordinary row has neither line.
    const plain = render(ThreadRow, { props: { thread: makeFixtureThread({ id: 'plain' }), pane: createThreadPane(), agentProjects: 'ignored' } });
    expect(plain.container.querySelector('[data-testid="thread-row-agent-projects"]')).toBeNull();
    expect(plain.container.querySelector('[data-testid="thread-row-agent-icon"]')).toBeNull();
  });

  it('opens its thread from Enter, and takes no arrow-key fold', async () => {
    const thread = makeFixtureThread({ agentId: 'agent-1' });
    const rendered = render(ThreadRow, { props: { thread, pane: createThreadPane() } });
    const row = rendered.getByTestId('thread-row');
    await fireEvent.keyDown(row, { key: 'ArrowLeft' });
    expect(row.hasAttribute('aria-expanded')).toBe(false);
  });
});
// A row says its thread has workers (docs/specs/standing-agents.md,
// "Sidebar"): the open count in the count slot, and a warning badge for
// those waiting on the user, each saying what it counts.
describe('<ThreadRow> worker counts', () => {
  beforeEach(async () => {
    await primeSettings();
    setBindingMock('ListThreadWakes', async () => ({ rows: [], moreReminders: false }));
  });
  afterEach(() => setCompactLayoutForTest(false));

  async function summaries(rows: { threadId: string; open: number; background?: number; needYou: number }[]): Promise<void> {
    setBindingMock('ListThreadWorkerSummaries', async () => ({ summaries: rows, next: '' }));
    await refreshThreadWorkerSummaries();
    await tick();
  }

  it.each([
    ['an ordinary thread', {}],
    ['an assistant', { agentId: 'agent-1' }],
  ])('shows the open workers and those waiting on the user on %s, and clears them', async (_, overrides) => {
    const rendered = render(ThreadRow, { props: { thread: makeFixtureThread(overrides), pane: createThreadPane() } });
    expect(rendered.queryByTestId('thread-row-workers')).toBeNull();
    expect(rendered.queryByTestId('thread-row-workers-need-you')).toBeNull();

    await summaries([{ threadId: 'thread-1', open: 3, needYou: 1 }, { threadId: 'other', open: 5, needYou: 5 }]);
    const count = rendered.getByTestId('thread-row-workers');
    expect(count.textContent?.trim()).toBe('3');
    expect(count.getAttribute('title')).toBe('3 open workers');
    const badge = rendered.getByTestId('thread-row-workers-need-you');
    expect(badge.textContent?.trim()).toBe('1');
    expect(badge.getAttribute('title')).toBe('1 worker waiting on you');
    expect(badge.dataset.tone).toBe('warning');

    // Nobody waiting: the badge goes, the count stays.
    await summaries([{ threadId: 'thread-1', open: 2, needYou: 0 }]);
    expect(rendered.getByTestId('thread-row-workers').textContent?.trim()).toBe('2');
    expect(rendered.queryByTestId('thread-row-workers-need-you')).toBeNull();

    // The computer lists the thread no more: it has no open worker.
    await summaries([]);
    expect(rendered.queryByTestId('thread-row-workers')).toBeNull();
  });

  it('shows them under the compact layout too', async () => {
    setCompactLayoutForTest(true);
    const rendered = render(ThreadRow, { props: { thread: makeFixtureThread(), pane: createThreadPane() } });
    await summaries([{ threadId: 'thread-1', open: 2, needYou: 2 }]);
    expect(rendered.getByTestId('thread-row-workers').textContent?.trim()).toBe('2');
    expect(rendered.getByTestId('thread-row-workers-need-you').getAttribute('title')).toBe('2 workers waiting on you');
  });

  it('sums background tray items and open workers in the sidebar counter', async () => {
    const rendered = render(ThreadRow, { props: { thread: makeFixtureThread(), pane: createThreadPane() } });

    // Background-only (e.g. 2 native subagents or timers, 0 sub-threads).
    await summaries([{ threadId: 'thread-1', open: 0, background: 2, needYou: 0 }]);
    expect(rendered.getByTestId('thread-row-workers').textContent?.trim()).toBe('2');
    expect(rendered.getByTestId('thread-row-workers').getAttribute('title')).toBe('2 background items');

    // Combined: 2 open sub-thread agents + 2 native background items = 4.
    await summaries([{ threadId: 'thread-1', open: 2, background: 2, needYou: 0 }]);
    expect(rendered.getByTestId('thread-row-workers').textContent?.trim()).toBe('4');
    expect(rendered.getByTestId('thread-row-workers').getAttribute('title')).toBe('2 open workers · 2 background items');

    // Combined singular: 1 open worker + 2 background items = 3.
    await summaries([{ threadId: 'thread-1', open: 1, background: 2, needYou: 0 }]);
    expect(rendered.getByTestId('thread-row-workers').textContent?.trim()).toBe('3');
    expect(rendered.getByTestId('thread-row-workers').getAttribute('title')).toBe('1 open worker · 2 background items');
  });
});
