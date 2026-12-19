// Group-row menu gating. Items + order are pinned (New Thread, Rename, the pin controls,
// Archive Threads (N), Ungroup All, Delete Group), the two count-gated items
// disable rather than vanish on an empty group, and Delete Group ungroups —
// which is what its dialog has to say.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { pairViewOnly, resetToLocalPage } from '../../../test/helpers/scopes';
import { fireEvent, render } from '@testing-library/svelte';
import { tick } from 'svelte';
import { get, set, state } from 'svelte/internal/client';
import ThreadGroupContextMenu from './ThreadGroupContextMenu.svelte';
import { createThreadPane } from '../../../test/helpers/paneFactory';
import { addProjectLocal } from '../../stores/projects.svelte';
import { getFocusedPaneOrNull } from '../../stores/panes.svelte';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { getThreadById, replaceAllThreads } from '../../stores/threads.svelte';
import { upsertThreadGroup } from '../../stores/threadGroups.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import type { Settings } from '../../types/settings';
import type { Thread, ThreadGroup } from '../../types/models';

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

function mkThread(id: string, overrides: Partial<Thread> = {}): Thread {
  return {
    id,
    title: id,
    provider: 'claude',
    projectId: 'project-1',
    groupId: 'group-1',
    workspacePath: '/tmp/ws',
    projectPath: '/tmp/ws',
    model: 'claude-sonnet-4-6',
    createdAt: 0,
    updatedAt: 0,
    archived: false,
    ...overrides,
  };
}

function renderMenu(group: ThreadGroup = mkGroup()) {
  const anchor = document.createElement('div');
  document.body.appendChild(anchor);
  return render(ThreadGroupContextMenu, {
    props: {
      group,
      pane: createThreadPane(),
      anchor,
      open: true,
      onClose: () => {},
      onRename: () => {},
    },
  });
}

function visibleLabels(container: HTMLElement): string[] {
  return Array.from(container.querySelectorAll('[role="menuitem"]'))
    .map((el) => el.textContent?.trim() ?? '')
    .filter((text) => text.length > 0);
}

async function primeSettings(overrides: Partial<Settings> | null = null) {
  setBindingMock('GetSettings', async () => overrides);
  await loadSettings();
}

async function flush(): Promise<void> {
  for (let i = 0; i < 5; i += 1) await Promise.resolve();
  await tick();
}

describe('<ThreadGroupContextMenu> without threads:operate', () => {
  // Every row writes under `threads:operate` on the group's project. A
  // view-only device sees the same rows, inert, with the reason.
  const INERT = 'Not granted to this device';

  beforeEach(async () => {
    replaceAllThreads([mkThread('t1'), mkThread('t2')]);
    await primeSettings();
    await pairViewOnly();
  });

  afterEach(() => {
    resetToLocalPage();
  });

  it('renders every row inert with the reason and runs nothing', async () => {
    const rename = setBindingMock('RenameThreadGroup', vi.fn());
    const del = setBindingMock('DeleteThreadGroup', vi.fn());
    const { baseElement, getByRole } = renderMenu();
    for (const label of [
      'New Thread',
      'Rename Group',
      'Mark All Read',
      'Archive Threads (2)',
      'Ungroup All',
      'Delete Group',
    ]) {
      const row = getByRole('menuitem', { name: label });
      expect(row.getAttribute('aria-disabled'), label).toBe('true');
      expect(row.getAttribute('title'), label).toBe(INERT);
    }
    expect(visibleLabels(baseElement)).toHaveLength(6);
    await fireEvent.click(getByRole('menuitem', { name: 'Delete Group' }));
    await flush();
    expect(rename).not.toHaveBeenCalled();
    expect(del).not.toHaveBeenCalled();
  });
});

describe('<ThreadGroupContextMenu>', () => {
  beforeEach(async () => {
    replaceAllThreads([mkThread('t1'), mkThread('t2')]);
    await primeSettings();
  });

  it('offers New Thread for an empty group', async () => {
    const group = mkGroup();
    replaceAllThreads([]);
    addProjectLocal({ id: group.projectId, path: '/tmp/ws', name: 'Project', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false });
    upsertThreadGroup(group);
    setBindingMock('GetThreadDefaults', async () => ({}));
    const anchor = document.createElement('div');
    document.body.appendChild(anchor);
    const onClose = vi.fn();
    const { getByRole } = render(ThreadGroupContextMenu, { props: { group, pane: null, anchor, open: true, onClose, onRename: vi.fn() } });
    await fireEvent.click(getByRole('menuitem', { name: 'New Thread' }));
    await flush();
    expect(onClose).toHaveBeenCalled();
    expect(getFocusedPaneOrNull()?.thread?.groupId).toBe(group.id);
  });

  it('renders the item set in order, with no pin items', () => {
    const { baseElement } = renderMenu();
    expect(visibleLabels(baseElement)).toEqual([
      'New Thread',
      'Rename Group',
      'Mark All Read',
      'Archive Threads (2)',
      'Ungroup All',
      'Delete Group',
    ]);
  });

  it('disables the member actions on an empty group rather than hiding them', () => {
    replaceAllThreads([]);
    const { getByRole } = renderMenu();
    expect(getByRole('menuitem', { name: 'Archive Threads (0)' }))
      .toHaveAttribute('aria-disabled', 'true');
    expect(getByRole('menuitem', { name: 'Ungroup All' }))
      .toHaveAttribute('aria-disabled', 'true');
  });

  it('counts the whole membership, not the members a search left on screen', async () => {
    // The rows the group renders are search-filtered; "Archive Threads (n)"
    // acting on that subset would silently do a fraction of what it says.
    const setGroup = setBindingMock('SetThreadGroup', vi.fn(async () => []));
    replaceAllThreads([
      mkThread('t1'),
      mkThread('t2'),
      mkThread('t3'),
      // Not members: another group and no group.
      mkThread('other', { groupId: 'group-2' }),
      mkThread('loose', { groupId: undefined }),
      mkThread('gone', { archived: true }),
    ]);
    const { getByRole } = renderMenu();

    expect(getByRole('menuitem', { name: 'Archive Threads (3)' })).toBeInTheDocument();
    await fireEvent.click(getByRole('menuitem', { name: 'Ungroup All' }));
    await flush();

    expect(setGroup).toHaveBeenCalledWith(['t1', 't2', 't3'], '');
  });

  it('deletes immediately when confirmDelete is off', async () => {
    await primeSettings({ confirmDelete: false });
    const del = setBindingMock('DeleteThreadGroup', vi.fn(async () => {}));
    const { getByRole, queryByRole } = renderMenu();

    await fireEvent.click(getByRole('menuitem', { name: 'Delete Group' }));
    await flush();

    expect(del).toHaveBeenCalledWith('group-1');
    expect(queryByRole('button', { name: 'Delete' })).toBeNull();
  });

  it('confirms first when confirmDelete is on, and says the threads survive', async () => {
    await primeSettings({ confirmDelete: true });
    const del = setBindingMock('DeleteThreadGroup', vi.fn(async () => {}));
    const { getByRole, getByText } = renderMenu();

    await fireEvent.click(getByRole('menuitem', { name: 'Delete Group' }));
    await tick();

    expect(del).not.toHaveBeenCalled();
    expect(getByText('Remove this group. Its 2 threads stay in the project.'))
      .toBeInTheDocument();

    await fireEvent.click(getByRole('button', { name: 'Delete' }));
    await flush();
    expect(del).toHaveBeenCalledWith('group-1');
  });

  it('marks every member with something to read read in one call, and applies the rows it returns', async () => {
    replaceAllThreads([
      mkThread('t1', { latestTurnCompletedAt: 20, lastReadAt: 10 }),
      mkThread('t2', { latestTurnCompletedAt: 20, lastReadAt: 20 }),
      mkThread('t3', { hasFailedTurn: true, latestTurnCompletedAt: 20, lastReadAt: 20 }),
    ]);
    const calls: string[][] = [];
    setBindingMock('MarkThreadsRead', async (ids: string[]) => {
      calls.push(ids);
      return ids.map((id) => ({ ...mkThread(id), latestTurnCompletedAt: 20, lastReadAt: 30, hasFailedTurn: false }));
    });
    const { getByRole } = renderMenu();

    await fireEvent.click(getByRole('menuitem', { name: 'Mark All Read' }));
    await flush();
    await flush();

    expect(calls).toEqual([['t1', 't3']]);
    expect(getThreadById('t1')?.lastReadAt).toBe(30);
    expect(getThreadById('t3')?.hasFailedTurn).toBe(false);
  });

  it('archives every member sequentially when confirmArchive is off', async () => {
    await primeSettings({ confirmArchive: false });
    setBindingMock('StopSession', async () => {});
    const archived: string[] = [];
    setBindingMock('ArchiveThread', async (id: string) => { archived.push(id); return {}; });
    const { getByRole } = renderMenu();

    await fireEvent.click(getByRole('menuitem', { name: 'Archive Threads (2)' }));
    await flush();
    await flush();

    expect(archived).toEqual(['t1', 't2']);
  });

  it('confirms the whole batch once when confirmArchive is on', async () => {
    await primeSettings({ confirmArchive: true });
    setBindingMock('StopSession', async () => {});
    const archived: string[] = [];
    setBindingMock('ArchiveThread', async (id: string) => { archived.push(id); return {}; });
    const { getByRole } = renderMenu();

    await fireEvent.click(getByRole('menuitem', { name: 'Archive Threads (2)' }));
    await tick();
    expect(archived).toEqual([]);

    await fireEvent.click(getByRole('button', { name: 'Archive' }));
    await flush();
    await flush();
    expect(archived).toEqual(['t1', 't2']);
  });

  it('acts on all members even when onClose synchronously flips reactive open to false', async () => {
    const group = mkGroup();
    const renderReactive = () => {
      const openState = state(true);
      const anchor = document.createElement('div');
      document.body.appendChild(anchor);
      const props = {
        group,
        pane: createThreadPane(),
        anchor,
        get open() {
          return get(openState);
        },
        onClose: () => {
          set(openState, false);
        },
        onRename: () => {},
      };
      return { openState, ...render(ThreadGroupContextMenu, { props }) };
    };

    // 1. Mark All Read
    replaceAllThreads([
      mkThread('t1', { latestTurnCompletedAt: 20, lastReadAt: 10 }),
      mkThread('t2', { latestTurnCompletedAt: 20, lastReadAt: 10 }),
    ]);
    const marked: string[][] = [];
    setBindingMock('MarkThreadsRead', async (ids: string[]) => {
      marked.push(ids);
      return ids.map((id) => ({ ...mkThread(id), latestTurnCompletedAt: 20, lastReadAt: 30 }));
    });
    const m1 = renderReactive();
    await fireEvent.click(m1.getByRole('menuitem', { name: 'Mark All Read' }));
    await flush();
    await flush();
    expect(get(m1.openState)).toBe(false);
    expect(marked).toEqual([['t1', 't2']]);
    m1.unmount();

    // 2. Ungroup All
    const setGroup = setBindingMock('SetThreadGroup', vi.fn(async () => []));
    const m2 = renderReactive();
    await fireEvent.click(m2.getByRole('menuitem', { name: 'Ungroup All' }));
    await flush();
    expect(get(m2.openState)).toBe(false);
    expect(setGroup).toHaveBeenCalledWith(['t1', 't2'], '');
    m2.unmount();

    // 3. Archive Threads (unconfirmed)
    await primeSettings({ confirmArchive: false });
    setBindingMock('StopSession', async () => {});
    const archivedFast: string[] = [];
    setBindingMock('ArchiveThread', async (id: string) => { archivedFast.push(id); return {}; });
    const m3 = renderReactive();
    await fireEvent.click(m3.getByRole('menuitem', { name: 'Archive Threads (2)' }));
    await flush();
    await flush();
    expect(get(m3.openState)).toBe(false);
    expect(archivedFast).toEqual(['t1', 't2']);
    m3.unmount();

    // 4. Archive Threads (confirmed)
    replaceAllThreads([mkThread('t1'), mkThread('t2')]);
    await primeSettings({ confirmArchive: true });
    const archivedConfirmed: string[] = [];
    setBindingMock('ArchiveThread', async (id: string) => { archivedConfirmed.push(id); return {}; });
    const m4 = renderReactive();
    await fireEvent.click(m4.getByRole('menuitem', { name: 'Archive Threads (2)' }));
    await tick();
    expect(get(m4.openState)).toBe(false);
    await fireEvent.click(m4.getByRole('button', { name: 'Archive' }));
    await flush();
    await flush();
    expect(archivedConfirmed).toEqual(['t1', 't2']);
    m4.unmount();
  });
});
