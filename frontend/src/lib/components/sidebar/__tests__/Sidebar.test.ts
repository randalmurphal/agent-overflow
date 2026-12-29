import { beforeEach, describe, expect, it, vi } from 'vitest';
import { isSidebarRail, setSidebarRail } from '../../../../test/helpers/sidebarLayout';
import { tick } from 'svelte';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import Sidebar from '../Sidebar.svelte';
import { setSidebarWidth } from '../../../stores/sidebarLayout.svelte';
import { getThreadFilterQuery, setThreadFilterQuery } from '../../../stores/threadFilter.svelte';
import { setCompactLayoutForTest } from '../../../stores/layoutMode.svelte';
import {
  formatChord,
  resetKeybindingsStore,
  setKeybindingsForTest,
} from '../../../stores/keybindings.svelte';
import { createThreadPane } from '../../../../test/helpers/paneFactory';
import {
  projectTurnStarted,
} from '../../../stores/threadStatuses.svelte';
import { listCatalogTreesForTest, loadSidebarCatalogs } from '../../../stores/sidebarCatalogs';

import type { Project, ProjectWithCounts, Thread } from '../../../types/models';
import {
  setBindingMock,
} from '../../../../test/mocks/bindings-app';
import { entryRecordForTest, setEntryExpanded } from '../../../stores/sidebarEntryContinuity.svelte';

function project(id: string, overrides: Partial<Project> = {}): ProjectWithCounts {
  return {
    project: {
      id,
      path: `/tmp/${id}`,
      name: overrides.name ?? id,
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
      ...overrides,
    },
    threadCount: 1,
    lastActive: 0,
  };
}

function markThreadRunning(threadId: string): void {
  projectTurnStarted(threadId, `turn:${threadId}`, 0, 0);
}

function thread(id: string, overrides: Partial<Thread> = {}): Thread {
  return {
    id,
    title: `Thread ${id}`,
    provider: 'claude',
    workspacePath: '/tmp/ws',
    projectPath: '/tmp/ws',
    projectId: 'p1',
    mode: 'chat',
    model: 'claude-sonnet-4-6',
    createdAt: 0,
    updatedAt: 0,
    archived: false,
    ...overrides,
  };
}

describe('<Sidebar>', () => {
  beforeEach(() => {
    setBindingMock('ListRecentTurns', async () => []);
  });

  it('does not auto-expand the collapsed project containing the active running thread', async () => {
    // Projects default to expanded — we explicitly collapse so the test
    // exercises the collapsed-render path (status dot + active pin
    // surfacing the running work without requiring the user to expand).
    setEntryExpanded('p1', false);
    const runningThread = thread('t-running', { title: 'Active work' });
    const projectRow = project('p1', { name: 'Project One' });
    setBindingMock('ListThreads', async () => [runningThread]);
    setBindingMock('ListProjects', async () => [projectRow]);
    setBindingMock('SwitchThread', async () => runningThread);

    await loadSidebarCatalogs();
    listCatalogTreesForTest();
    const pane = createThreadPane();
    await pane.switchThread(runningThread);
    markThreadRunning(runningThread.id);

    const { getByTestId, queryByTestId, getByText } = render(Sidebar, {
      props: { pane },
    });

    await waitFor(() => {
      expect(getByText('Project One')).toBeInTheDocument();
      expect(getByTestId('project-item-status-dot').getAttribute('data-status')).toBe('running');
    });

    expect(entryRecordForTest('p1').expanded).toBe(false);
    expect(getByTestId('project-item-chevron').getAttribute('aria-expanded')).toBe('false');
    expect(getByTestId('project-item-active-pin')).toBeInTheDocument();
    expect(getByText('Active work')).toBeInTheDocument();
    expect(queryByTestId('project-thread-list')).toBeNull();
  });

  // The sidebar reads no catalog of its own: the tree is one round
  // (stores/sidebarCatalogs.ts), from boot and from every hello and gap. A
  // read here would supersede that round's and leave its tree held.
  it('reads no catalog when it mounts', async () => {
    const reads = (['ListProjects', 'ListThreads', 'ListThreadGroups'] as const)
      .map((name) => setBindingMock(name, async () => []));
    const { getByTestId } = render(Sidebar, { props: { pane: null } });
    await waitFor(() => expect(getByTestId('sidebar')).toBeInTheDocument());
    await tick();
    expect(reads.map((mock) => mock.mock.calls.length)).toEqual([0, 0, 0]);
  });
});

// --- collapse / expand affordance (t3 7.2) ---
//
// Collapsed renders a RAIL, not nothing: the expand control has to
// exist in every app state, including the ones where no chat header is
// mounted. The branch lives in Sidebar's template so the component's
// palette registrations survive the transition.

describe('<Sidebar> collapse toggle', () => {
  beforeEach(() => {
    resetKeybindingsStore();
    setBindingMock('ListThreads', async () => []);
    setBindingMock('ListProjects', async () => []);
  });

  it('renders a collapse button in the expanded sidebar chrome', () => {
    const { getByTestId } = render(Sidebar, { props: { pane: null } });
    expect(getByTestId('sidebar')).toBeInTheDocument();
    const toggle = getByTestId('sidebar-collapse-toggle');
    expect(toggle.getAttribute('aria-label')).toContain('Collapse Sidebar');
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
  });

  it('clicking it collapses to a rail that still offers the expand control', async () => {
    const { getByTestId, queryByTestId } = render(Sidebar, { props: { pane: null } });

    await fireEvent.click(getByTestId('sidebar-collapse-toggle'));

    expect(isSidebarRail()).toBe(true);
    expect(queryByTestId('sidebar')).toBeNull();
    expect(queryByTestId('sidebar-thread-search')).toBeNull();
    expect(queryByTestId('sidebar-resizer')).toBeNull();
    const rail = getByTestId('sidebar-rail');
    expect(rail).toBeInTheDocument();
    const toggle = getByTestId('sidebar-collapse-toggle');
    expect(toggle.getAttribute('aria-label')).toContain('Expand Sidebar');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
  });

  it('expanding from the rail restores the stored width and the resizer', async () => {
    setSidebarWidth(330);
    const { getByTestId } = render(Sidebar, { props: { pane: null } });

    await fireEvent.click(getByTestId('sidebar-collapse-toggle'));
    await fireEvent.click(getByTestId('sidebar-collapse-toggle'));

    expect(isSidebarRail()).toBe(false);
    expect(getByTestId('sidebar').getAttribute('style')).toContain('width: 330px');
    expect(getByTestId('sidebar-resizer')).toBeInTheDocument();
  });

  it('shows the live chord for sidebar.toggle in the control label', () => {
    setKeybindingsForTest([{ key: 'mod+alt+s', command: 'sidebar.toggle' }]);
    const { getByTestId } = render(Sidebar, { props: { pane: null } });
    expect(getByTestId('sidebar-collapse-toggle').getAttribute('aria-label'))
      .toBe(`Collapse Sidebar (${formatChord('mod+alt+s')})`);
  });

  it('its rail offers the projects, the tools, Search and Settings', () => {
    setSidebarRail(true);
    const { getByTestId } = render(Sidebar, { props: { pane: null, onOpenSettings: () => {} } });
    const rail = getByTestId('sidebar-rail');
    for (const part of ['sidebar-collapse-toggle', 'sidebar-rail-projects', 'sidebar-tools-row', 'sidebar-rail-search', 'sidebar-rail-settings']) {
      expect(rail.contains(getByTestId(part)), part).toBe(true);
    }
  });
});

// The desktop search is a button until it is used. Its filter is never in
// force with the field out of sight.
describe('<Sidebar> search', () => {
  beforeEach(() => {
    resetKeybindingsStore();
  });

  function mount() {
    let focuser: (() => void) | undefined;
    const view = render(Sidebar, {
      props: { pane: null, registerFocusSearch: (focus: () => void) => { focuser = focus; } },
    });
    return Object.assign(view, {
      focusSearch: async () => {
        focuser!();
        await tick();
        await tick();
      },
    });
  }

  it('shows the field from its button, focused, and puts it away once left empty', async () => {
    const { getByTestId, queryByTestId } = mount();
    expect(queryByTestId('sidebar-thread-search')).toBeNull();
    const button = getByTestId('sidebar-search-button');
    expect(button.getAttribute('aria-expanded')).toBe('false');
    await fireEvent.click(button);
    await tick();
    const input = getByTestId('sidebar-thread-search');
    expect(document.activeElement).toBe(input);
    expect(button.getAttribute('aria-expanded')).toBe('true');
    input.blur();
    await tick();
    expect(queryByTestId('sidebar-thread-search')).toBeNull();
  });

  it('keeps the field while it filters, however the filter was set', async () => {
    const { getByTestId, queryByTestId, focusSearch } = mount();
    await focusSearch();
    const input = getByTestId('sidebar-thread-search');
    await fireEvent.input(input, { target: { value: 'bug' } });
    input.blur();
    await tick();
    expect(getByTestId('sidebar-thread-search')).toHaveValue('bug');
    // Cleared from elsewhere (a new group clears it), it goes.
    setThreadFilterQuery('');
    await tick();
    expect(queryByTestId('sidebar-thread-search')).toBeNull();
    setThreadFilterQuery('task');
    await tick();
    // The clear button leaves the caret in the field, so the field stays.
    await fireEvent.click(getByTestId('sidebar-thread-search-clear'));
    await tick();
    expect(document.activeElement).toBe(getByTestId('sidebar-thread-search'));
  });

  it('Escape clears it, puts it away and gives focus back', async () => {
    const composer = document.createElement('textarea');
    document.body.append(composer);
    const { getByTestId, queryByTestId, focusSearch } = mount();
    composer.focus();
    await focusSearch();
    const input = getByTestId('sidebar-thread-search');
    await fireEvent.input(input, { target: { value: 'bug' } });
    const press = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    input.dispatchEvent(press);
    await tick();
    // Taken here, so the composer's Escape (Interrupt) never sees it.
    expect(press.defaultPrevented).toBe(true);
    expect(getThreadFilterQuery()).toBe('');
    expect(queryByTestId('sidebar-thread-search')).toBeNull();
    expect(document.activeElement).toBe(composer);
  });

  it('stays while another window has the focus', async () => {
    const { getByTestId, focusSearch } = mount();
    await focusSearch();
    const input = getByTestId('sidebar-thread-search');
    const hasFocus = vi.spyOn(document, 'hasFocus').mockReturnValue(false);
    input.dispatchEvent(new FocusEvent('blur'));
    await tick();
    expect(getByTestId('sidebar-thread-search')).toBe(input);
    hasFocus.mockRestore();
  });

  it('focuses the field after a collapse and an expand', async () => {
    const { getByTestId, queryByTestId, focusSearch } = mount();
    await focusSearch();
    setSidebarRail(true);
    await tick();
    setSidebarRail(false);
    await tick();
    expect(queryByTestId('sidebar-thread-search')).toBeNull();
    await focusSearch();
    expect(document.activeElement).toBe(getByTestId('sidebar-thread-search'));
  });

  it('is always shown under compact, with no button', async () => {
    setCompactLayoutForTest(true);
    try {
      const { getByTestId, queryByTestId } = mount();
      expect(getByTestId('sidebar-thread-search')).toBeInTheDocument();
      expect(queryByTestId('sidebar-search-button')).toBeNull();
    } finally {
      setCompactLayoutForTest(false);
    }
  });
});
