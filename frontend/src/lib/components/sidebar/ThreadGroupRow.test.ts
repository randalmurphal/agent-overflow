// The group row is a sibling of ThreadRow, so what is pinned here is what
// makes it a GROUP row: the count/time swap on the collapse state, the
// rename flow over the "New Group" placeholder a fresh group is born with,
// the chevron writing the sidebar's collapsed set, and the drop target that
// only accepts threads from the group's own project.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import { tick } from 'svelte';
import ThreadGroupRow from './ThreadGroupRow.svelte';
import { createThreadPane } from '../../../test/helpers/paneFactory';
import { addProjectLocal } from '../../stores/projects.svelte';
import { openEmptyPane } from '../../stores/panes.svelte';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { isGroupExpanded, toggleGroup } from '../../stores/sidebar.svelte';
import {
  requestGroupRename,
  upsertThreadGroup,
} from '../../stores/threadGroups.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import {
  beginThreadRowDrag,
  encodeThreadDragPayload,
  endThreadRowDrag,
  THREAD_ROW_DRAG_MIME,
  threadDragPayloadForEvent,
} from '../../utils/threadDragPayload';
import type { ThreadDragPayload } from '../../utils/threadDragPayload';
import { replaceAllThreads } from '../../stores/threads.svelte';
import type { Thread, ThreadGroup } from '../../types/models';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { pairViewOnly, resetToLocalPage } from '../../../test/helpers/scopes';
import {
  cycleGroupJumpMode,
  setGroupJumpSnapshotReader,
  subscribeJumpHints,
} from '../../stores/keyboardModifiers.svelte';
import { setKeybindingsForTest } from '../../stores/keybindings.svelte';

function mkThread(id: string, overrides: Partial<Thread> = {}): Thread {
  return {
    id,
    title: id,
    provider: 'claude',
    workspacePath: '/tmp/ws',
    projectPath: '/tmp/ws',
    projectId: 'project-1',
    mode: 'chat',
    model: 'claude-sonnet-4-6',
    createdAt: 0,
    updatedAt: 0,
    archived: false,
    ...overrides,
  };
}

function mkGroup(overrides: Partial<ThreadGroup> = {}): ThreadGroup {
  return {
    id: 'group-1',
    projectId: 'project-1',
    name: 'Refactors',
    createdAt: 0,
    updatedAt: 0,
    ...overrides,
  };
}

function renderRow(props: Record<string, unknown> = {}) {
  return render(ThreadGroupRow, {
    props: {
      group: mkGroup(),
      pane: createThreadPane(),
      expanded: true,
      memberCount: 2,
      ...props,
    },
  });
}

/** A thread row's drag as the row starts it: its record, and its id on the
 * DataTransfer. */
function dragEventInit(payload: ThreadDragPayload) {
  beginThreadRowDrag(payload);
  const raw = encodeThreadDragPayload(payload);
  return {
    dataTransfer: {
      types: [THREAD_ROW_DRAG_MIME],
      dropEffect: 'none',
      effectAllowed: 'copyMove',
      getData: (type: string) => (type === THREAD_ROW_DRAG_MIME ? raw : ''),
      setData: () => {},
    } as unknown as DataTransfer,
  };
}

async function flush(): Promise<void> {
  for (let i = 0; i < 5; i += 1) await Promise.resolve();
  await tick();
}

describe('<ThreadGroupRow>', () => {
  beforeEach(async () => {
    endThreadRowDrag();
    replaceAllThreads([mkThread('t1'), mkThread('t2')]);
    setBindingMock('GetSettings', async () => null);
    await loadSettings();
  });

  it.each([false, true])('opens a grouped draft with the plus button (compact=%s)', async (compact) => {
    setCompactLayoutForTest(compact);
    const group = mkGroup();
    addProjectLocal({ id: group.projectId, path: '/tmp/ws', name: 'Project', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false });
    upsertThreadGroup(group);
    toggleGroup(group.id);
    const pane = openEmptyPane();
    const create = setBindingMock('CreateThread', vi.fn());
    setBindingMock('GetThreadDefaults', async () => ({}));
    const { getByRole, queryByRole } = renderRow({ group, pane, expanded: false });
    const button = getByRole('button', { name: 'New Thread in Group' });
    await fireEvent.keyDown(button, { key: 'Enter' });
    expect(isGroupExpanded(group.id)).toBe(false);
    await fireEvent.click(button);
    await flush();
    expect(pane.thread?.groupId).toBe(group.id);
    expect(pane.thread?.isDraft).toBe(true);
    expect(isGroupExpanded(group.id)).toBe(false);
    expect(create).not.toHaveBeenCalled();
    await fireEvent.doubleClick(button);
    expect(queryByRole('textbox', { name: 'Rename Group' })).toBeNull();
    setCompactLayoutForTest(false);
  });

  /** What a dragover target sees: DataTransfer says nothing, so the record answers. */
  function inFlightPayload(): ThreadDragPayload | null {
    return threadDragPayloadForEvent({
      dataTransfer: {
        types: [THREAD_ROW_DRAG_MIME],
        getData: () => '',
      } as unknown as DataTransfer,
    } as DragEvent);
  }

  it('shows the member count when collapsed', () => {
    const { getByTestId, queryByTestId } = renderRow({ expanded: false });
    expect(getByTestId('thread-group-row-count')).toHaveTextContent('2');
    expect(queryByTestId('thread-group-row-time')).toBeNull();
  });

  it.each([
    ['shows no activity time when expanded', 2],
    ['shows nothing on the right for an empty expanded group', 0],
  ])('%s', (_name, memberCount) => {
    const { queryByTestId } = renderRow({ expanded: true, memberCount });
    expect(queryByTestId('thread-group-row-count')).toBeNull();
    expect(queryByTestId('thread-group-row-time')).toBeNull();
  });

  it('renders the chevron even when the group is empty', () => {
    const { getByTestId } = renderRow({ memberCount: 0 });
    expect(getByTestId('thread-group-row-expand')).toBeInTheDocument();
  });

  it('saves an inline rename on Enter', async () => {
    const rename = setBindingMock('RenameThreadGroup', vi.fn(async () => mkGroup({ name: 'Spikes' })));
    const { getByTestId, getByLabelText } = renderRow();

    await fireEvent.dblClick(getByTestId('thread-group-row'));
    const input = getByLabelText('Rename Group') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'Spikes' } });
    await fireEvent.keyDown(input, { key: 'Enter' });
    await flush();

    expect(rename).toHaveBeenCalledWith('group-1', 'Spikes');
  });

  it.each([
    ['cancels on Escape without writing', 'Spikes', 'Escape'],
    ['treats a blank name as a cancel rather than a round-trip', '   ', 'Enter'],
  ])('%s', async (_name, value, key) => {
    const rename = setBindingMock('RenameThreadGroup', vi.fn(async () => mkGroup()));
    const { getByTestId, getByLabelText, queryByLabelText } = renderRow();

    await fireEvent.dblClick(getByTestId('thread-group-row'));
    const input = getByLabelText('Rename Group') as HTMLInputElement;
    await fireEvent.input(input, { target: { value } });
    await fireEvent.keyDown(input, { key });
    await flush();

    expect(rename).not.toHaveBeenCalled();
    expect(queryByLabelText('Rename Group')).toBeNull();
  });

  it('opens the rename editor on mount for a freshly created group', async () => {
    requestGroupRename('group-1');
    const { getByLabelText } = renderRow();
    await tick();
    expect(getByLabelText('Rename Group')).toBeInTheDocument();
  });

  it('opens the rename editor when the request lands after the row mounted', async () => {
    // Create-and-move asks once the move has settled the row's position, by
    // which time the row has been on screen since the create.
    const { queryByLabelText, getByLabelText } = renderRow();
    await tick();
    expect(queryByLabelText('Rename Group')).toBeNull();

    requestGroupRename('group-1');
    await tick();
    expect(getByLabelText('Rename Group')).toBeInTheDocument();
  });

  it('leaves a group alone when the pending rename names another one', async () => {
    requestGroupRename('group-other');
    const { queryByLabelText } = renderRow();
    await tick();
    expect(queryByLabelText('Rename Group')).toBeNull();
  });

  it('toggles the sidebar store from the chevron', async () => {
    const { getByTestId } = renderRow();
    expect(isGroupExpanded('group-1')).toBe(true);

    await fireEvent.click(getByTestId('thread-group-row-expand'));
    expect(isGroupExpanded('group-1')).toBe(false);

    await fireEvent.click(getByTestId('thread-group-row-expand'));
    expect(isGroupExpanded('group-1')).toBe(true);
  });

  it('toggles from the row body and from Enter, like a project header', async () => {
    const { getByTestId } = renderRow();
    await fireEvent.click(getByTestId('thread-group-row'));
    expect(isGroupExpanded('group-1')).toBe(false);

    toggleGroup('group-1');
    await fireEvent.keyDown(getByTestId('thread-group-row'), { key: 'Enter' });
    expect(isGroupExpanded('group-1')).toBe(false);
  });

  it('moves a dropped thread of the same project into this group', async () => {
    const setGroup = setBindingMock('SetThreadGroup', vi.fn(async () => []));
    const { getByTestId } = renderRow();

    await fireEvent.drop(
      getByTestId('thread-group-row-shell'),
      dragEventInit({ threadId: 'dragged', projectId: 'project-1' }),
    );
    await flush();

    expect(setGroup).toHaveBeenCalledWith(['dragged'], 'group-1');
  });

  it.each([
    ['refuses a thread dragged from another project', { threadId: 'dragged', projectId: 'other-project' }],
    ['refuses a thread that is already in this group', { threadId: 'member', projectId: 'project-1', groupId: 'group-1' }],
  ])('%s', async (_name, payload) => {
    const setGroup = setBindingMock('SetThreadGroup', vi.fn(async () => []));
    const { getByTestId } = renderRow();

    await fireEvent.drop(getByTestId('thread-group-row-shell'), dragEventInit(payload));
    await flush();

    expect(setGroup).not.toHaveBeenCalled();
  });

  it('reports the hover state to its owner while a droppable thread is over it', async () => {
    const seen: Array<[boolean, boolean]> = [];
    const { getByTestId } = renderRow({
      onDropTargetChange: (active: boolean, accepts: boolean) => seen.push([active, accepts]),
    });
    const shell = getByTestId('thread-group-row-shell');
    const init = dragEventInit({ threadId: 'dragged', projectId: 'project-1' });

    await fireEvent.dragEnter(shell, init);
    await fireEvent.dragOver(shell, init);
    expect(seen.at(-1)).toEqual([true, true]);

    await fireEvent.dragLeave(shell, init);
    expect(seen.at(-1)).toEqual([false, false]);
  });

  it('reports a REFUSED payload as hovering too, so the ungroup outline goes down', async () => {
    // A member dragged back over its own group is refused here and swallowed,
    // so the container behind never revises its own state — it has to be told
    // the pointer is over a group, or its dashed ungroup outline stays lit
    // over a drop that ungroups nothing.
    const seen: Array<[boolean, boolean]> = [];
    const { getByTestId } = renderRow({
      onDropTargetChange: (active: boolean, accepts: boolean) => seen.push([active, accepts]),
    });
    const shell = getByTestId('thread-group-row-shell');
    const init = dragEventInit({
      threadId: 'member',
      projectId: 'project-1',
      groupId: 'group-1',
    });

    await fireEvent.dragEnter(shell, init);
    await fireEvent.dragOver(shell, init);

    expect(seen.at(-1)).toEqual([true, false]);
    // Reported, but not lit: the row highlight is the owner's call on `accepts`.
    expect(shell.getAttribute('data-drop-active')).toBeNull();
  });

  it('clears the in-flight drag record on drop, with no dragend to rely on', async () => {
    // The source row fires dragend only if it is still mounted; collapsing its
    // project or typing a search mid-drag takes it away, and the record would
    // outlive the drag.
    setBindingMock('SetThreadGroup', vi.fn(async () => []));
    const payload = { threadId: 'dragged', projectId: 'project-1' };
    beginThreadRowDrag(payload);
    const { getByTestId } = renderRow();

    await fireEvent.drop(getByTestId('thread-group-row-shell'), dragEventInit(payload));
    await flush();

    expect(inFlightPayload()).toBeNull();
  });

  it('renders no pin affordance: groups are not pinnable', () => {
    const { container } = renderRow();
    expect(container.querySelector('[data-testid="thread-row-pin"]')).toBeNull();
  });

  it('a left click on the row itself closes its open context menu', async () => {
    const { getByTestId, queryByRole } = renderRow();

    await fireEvent.contextMenu(getByTestId('thread-group-row'));
    await tick();
    expect(queryByRole('menu', { name: 'Group Actions' })).not.toBeNull();

    // The row is the menu's anchor, not a toggle: the chevron click must
    // collapse the group with the menu out of the way.
    await fireEvent.mouseDown(getByTestId('thread-group-row-expand'));
    await tick();
    expect(queryByRole('menu', { name: 'Group Actions' })).toBeNull();
  });
});

describe('<ThreadGroupRow> without threads:operate', () => {
  // Inline rename, the gutter pin and New Thread in Group all write under
  // `threads:operate` on the group's project.
  const INERT = 'Not granted to this device';

  beforeEach(async () => {
    replaceAllThreads([mkThread('t1'), mkThread('t2')]);
    setBindingMock('GetSettings', async () => null);
    await loadSettings();
    await pairViewOnly();
  });

  afterEach(() => {
    resetToLocalPage();
  });

  it('does not open the inline rename on double-click', async () => {
    const { getByTestId, queryByLabelText } = renderRow();
    await fireEvent.dblClick(getByTestId('thread-group-row'));
    await tick();
    expect(queryByLabelText('Rename Group')).toBeNull();
  });

  it('renders the New Thread in Group control inert with the reason', async () => {
    const { getByRole } = renderRow();
    const create = getByRole('button', { name: 'New Thread in Group' }) as HTMLButtonElement;
    expect(create.disabled).toBe(true);
    expect(create.title).toBe(INERT);
  });
});

describe('<ThreadGroupRow> compact layout', () => {
  beforeEach(async () => {
    replaceAllThreads([mkThread('t1'), mkThread('t2')]);
    setBindingMock('GetSettings', async () => null);
    await loadSettings();
    setCompactLayoutForTest(true);
  });

  afterEach(() => {
    setCompactLayoutForTest(false);
  });

  it('opens the group menu from its menu button without toggling the group', async () => {
    const { getByTestId } = renderRow({ expanded: true });
    const wasExpanded = isGroupExpanded('group-1');
    await fireEvent.click(getByTestId('thread-group-row-menu'));
    await tick();
    const menu = document.querySelector('[data-popover]');
    expect(menu?.querySelector('[role="menu"]')).not.toBeNull();
    expect(isGroupExpanded('group-1')).toBe(wasExpanded);
  });
});

describe('<ThreadGroupRow> rolled-up dot', () => {
  const status = { liveStatus: 'idle' as const, pill: { label: 'Completed', dotClass: 'bg-accent', pulse: false } };

  it('shows its members\' bubbled dot only while collapsed', () => {
    const collapsed = renderRow({ expanded: false, status });
    expect(collapsed.getByTestId('thread-group-row-status-dot').getAttribute('aria-label')).toBe('Completed');
    collapsed.unmount();
    const expanded = renderRow({ expanded: true, status });
    expect(expanded.queryByTestId('thread-group-row-status-dot')).toBeNull();
    expanded.unmount();
    const dark = renderRow({ expanded: false, status: null });
    expect(dark.queryByTestId('thread-group-row-status-dot')).toBeNull();
  });
});

describe('<ThreadGroupRow> group-jump pill', () => {
  it('shows the numbered shortcut pill in groups jump mode and restores controls on release', async () => {
    setKeybindingsForTest([{ key: 'mod+1', command: 'thread.jump.1' }]);
    const releaseHints = subscribeJumpHints();
    const releaseReader = setGroupJumpSnapshotReader(() => ({
      visibleGroups: [{
        id: 'group-1',
        threads: [{ id: 't1' }, { id: 't2' }],
      }],
      focusedGroup: null,
    }));
    const { queryByTestId } = renderRow({ expanded: false });
    expect(queryByTestId('thread-group-row-jump-hint')).toBeNull();
    expect(queryByTestId('thread-group-row-count')).not.toBeNull();

    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Control', bubbles: true }));
    expect(cycleGroupJumpMode()).toBe(true);
    await tick();

    expect(queryByTestId('thread-group-row-jump-hint')?.textContent?.trim()).toBe('Ctrl+1');
    expect(queryByTestId('thread-group-row-count')).toBeNull();

    window.dispatchEvent(new KeyboardEvent('keyup', { key: 'Control', bubbles: true }));
    await tick();

    expect(queryByTestId('thread-group-row-jump-hint')).toBeNull();
    expect(queryByTestId('thread-group-row-count')).not.toBeNull();
    releaseReader();
    releaseHints();
  });
});
