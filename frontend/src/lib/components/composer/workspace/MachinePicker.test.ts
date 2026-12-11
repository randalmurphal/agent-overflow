import { PROTOCOL_VERSION } from '../../../generated/transportConstants';
import { readSidebarCatalogs } from '../../../../test/helpers/sidebarCatalogs';
import { takePinnedBackend } from '../../../transport/backends';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, waitFor, within } from '@testing-library/svelte';

import MachinePicker from './MachinePicker.svelte';
import { createThreadPane } from '../../../stores/thread.svelte';
import type { Project, Thread } from '../../../types/models';
import { setBindingMock } from '../../../../test/mocks/bindings-app';
import { buildPane as buildRegisteredPane, makeThread as makeBaseThread } from '../../../../test/helpers/chat';
import { idleWorkspaceActivity } from '../../../../test/helpers/workspaceLock';
import { selectedBackend } from '../../../stores/selectedBackend.svelte';
import { noteProject, noteThread } from '../../../transport/entityIndex';
import { setBackendIdentityFromBootstrap } from '../../../transport/backendIdentity';
import { HOME_BACKEND } from '../../../transport/backendKey';
import { grantBackendScopes, pairWithScopes, resetToLocalPage, revokeBackendScopes } from '../../../../test/helpers/scopes';
import { SCOPES } from '../../../transport/scopes';
import { setCompactLayoutForTest } from '../../../stores/layoutMode.svelte';
import { getSettingsComputer, getSettingsSection, isSettingsOpen, requestedComputerConnectionDetails } from '../../../stores/settingsOverlay.svelte';
import {
  REMOTE_BACKEND_UUID,
  stageBackend,
} from '../../../../test/helpers/backends';

const HOME_UUID = '11111111-2222-4333-8444-555555555555';

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({ workspacePath: '/repo', projectPath: '/repo', projectId: 'project-1', ...overrides });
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

function buildPlaceholderPane(project = makeProject()) {
  const pane = createThreadPane();
  pane.startDraftPlaceholder(project, 'chat', {
    provider: 'claude',
    model: 'm',
    workspacePath: project.path,
    branch: 'main',
  });
  return pane;
}

async function seedProjects(projects: Project[]): Promise<void> {
  setBindingMock('ListProjects', async () => {
    const backend = takePinnedBackend();
    return projects.filter((_project, index) => backend === 'laptop' ? index > 0 : index === 0)
      .map((project) => ({ project, threadCount: 0 }));
  });
  await readSidebarCatalogs();
}

describe('<MachinePicker>', () => {
  beforeEach(async () => {
    setBackendIdentityFromBootstrap(HOME_UUID, 1, 'Desk');
    await grantBackendScopes('laptop', ['threads:read', 'threads:operate', 'settings:read']);
  });

  afterEach(() => {
    revokeBackendScopes('laptop');
  });

  it('names the machine the pane’s project lives on, and locks once the thread has messages', async () => {
    stageBackend();
    noteProject('project-1', 'laptop');
    noteThread('thread-1', 'laptop');
    const pane = await buildPane(makeFixtureThread());
    const { getByTestId } = render(MachinePicker, { props: { pane } });
    const trigger = getByTestId('machine-picker-trigger');
    expect(trigger.textContent ?? '').toMatch(/Laptop/);
    expect(trigger).toHaveAttribute('data-locked', 'true');
    expect(trigger).toBeDisabled();
  });

  it("locks an assistant's next thread, which stays in the assistant's home, and leaves another draft open", async () => {
    stageBackend();
    await seedProjects([makeProject()]);
    noteThread('draft-1', HOME_BACKEND);
    noteThread('next-1', HOME_BACKEND);
    const draft = await buildPane(makeFixtureThread({ id: 'draft-1', isDraft: true }));
    const open = render(MachinePicker, { props: { pane: draft } });
    expect(open.getByTestId('machine-picker-trigger')).not.toHaveAttribute('data-locked');
    open.unmount();

    const next = await buildPane(makeFixtureThread({ id: 'next-1', isDraft: true, nextOfAgentId: 'agent-1', projectId: '', projectPath: '', workspacePath: '/home/agents/agent-1' }));
    const { getByTestId } = render(MachinePicker, { props: { pane: next } });
    const trigger = getByTestId('machine-picker-trigger');
    expect(trigger).toHaveAttribute('data-locked', 'true');
    expect(trigger).toBeDisabled();
  });

  it('lists every attached machine on a draft, home by its own name, and dims an offline one with its Details', async () => {
    stageBackend({ status: 'reconnecting' });
    await seedProjects([makeProject()]);
    const pane = buildPlaceholderPane();
    const { getByTestId, findByRole, queryByRole } = render(MachinePicker, { props: { pane } });
    const queryRole = (role: string, name: string) => queryByRole(role, { name });
    const trigger = getByTestId('machine-picker-trigger');
    expect(trigger.textContent ?? '').toMatch(/Desk/);
    expect(trigger).not.toHaveAttribute('data-locked');

    await fireEvent.click(trigger);
    const home = await findByRole('menuitem', { name: /Desk/ });
    const laptop = await findByRole('menuitem', { name: /Laptop/ });
    expect(home.textContent ?? '').toMatch(/\u2713/);
    expect(laptop.textContent ?? '').not.toMatch(/\u2713/);
    expect(laptop).toHaveAttribute('aria-disabled', 'true');
    expect(laptop.textContent ?? '').toMatch(/Offline/);
    expect(laptop.getAttribute('title')).toBe('This computer is offline right now.');
    expect(laptop.textContent ?? '').not.toMatch(/No browser/);
    // Desktop has the Settings rail; Manage computers is the phone's way in.
    expect(queryRole('menuitem', 'Manage computers')).toBeNull();

    // The row itself does nothing: the picker stays open on the draft.
    await fireEvent.click(laptop);
    expect(isSettingsOpen()).toBe(false);
    // Its Details open its row on Computers with the connection details.
    await fireEvent.click(within(laptop).getByRole('button', { name: 'Laptop details' }));
    expect(isSettingsOpen()).toBe(true);
    expect(getSettingsSection()).toBe('systems');
    expect(getSettingsComputer()).toBe('laptop');
    expect(requestedComputerConnectionDetails()).toBe('laptop');
    expect(selectedBackend()).toBe(HOME_BACKEND);
  });

  // A window that does not hold the pairing (a paired browser) has no
  // connection details to show, so the offline computer stays dimmed.
  it('offers no Details for an offline computer whose pairing this window does not hold', async () => {
    await pairWithScopes(SCOPES);
    try {
      stageBackend({ status: 'reconnecting' });
      await seedProjects([makeProject()]);
      const { getByTestId, findByRole } = render(MachinePicker, { props: { pane: buildPlaceholderPane() } });
      await fireEvent.click(getByTestId('machine-picker-trigger'));
      const laptop = await findByRole('menuitem', { name: /Laptop/ });
      expect(laptop).toHaveAttribute('aria-disabled', 'true');
      expect(within(laptop).queryByRole('button')).toBeNull();
    } finally {
      resetToLocalPage();
    }
  });

  it('ends the compact menu with Manage computers, which opens Computers', async () => {
    setCompactLayoutForTest(true);
    try {
      stageBackend();
      await seedProjects([makeProject()]);
      const { getByTestId, findByRole } = render(MachinePicker, { props: { pane: buildPlaceholderPane() } });
      await fireEvent.click(getByTestId('machine-picker-trigger'));
      await fireEvent.click(await findByRole('menuitem', { name: 'Manage computers' }));
      expect(isSettingsOpen()).toBe(true);
      expect(getSettingsSection()).toBe('systems');
      expect(getSettingsComputer()).toBeNull();
    } finally {
      setCompactLayoutForTest(false);
    }
  });

  it('asks for the checkout rather than choosing an unrelated project', async () => {
    stageBackend();
    const remoteProject = makeProject({ id: 'project-2', path: '/home/me/other', name: 'Other' });
    await seedProjects([makeProject(), remoteProject]);
    noteProject('project-2', 'laptop');
    const pane = buildPlaceholderPane();
    const defaults = setBindingMock('GetThreadDefaults', async () => ({}));
    // The folder picker lists the chosen computer's home folder.
    setBindingMock('BrowseDirectory', async () => ({
      path: '/home/me', parent: '/home', separator: '/', entries: [], truncated: false, exists: true,
    }));
    const { getByTestId, findByRole } = render(MachinePicker, { props: { pane } });
    await fireEvent.click(getByTestId('machine-picker-trigger'));
    await fireEvent.click(await findByRole('menuitem', { name: /Laptop/ }));
    expect(await findByRole('dialog', { name: 'Choose Repo on Laptop' })).toBeInTheDocument();
    expect(defaults).not.toHaveBeenCalled();
    expect(selectedBackend()).toBe(HOME_BACKEND);
  });

  it('flips to the SAME repository on the chosen machine when the entry spans it', async () => {
    stageBackend();
    const homeRepo = makeProject({ id: 'p-home', path: '/home/me/app', name: 'app', repositoryID: 'github:github.com:1' });
    const laptopRepo = makeProject({ id: 'p-laptop', path: '/Users/me/app', name: 'app', repositoryID: 'github:github.com:1' });
    const laptopOther = makeProject({ id: 'p-other', path: '/Users/me/other', name: 'other', repositoryID: 'github:github.com:2' });
    // The other project sorts first on the laptop; the sibling must still win.
    await seedProjects([homeRepo, laptopOther, laptopRepo]);
    noteProject('p-laptop', 'laptop');
    noteProject('p-other', 'laptop');
    const pane = buildPlaceholderPane(homeRepo);
    const defaults = setBindingMock('GetThreadDefaults', async () => ({ provider: 'claude', model: 'm' }));

    const { getByTestId, findByRole } = render(MachinePicker, { props: { pane } });
    await fireEvent.click(getByTestId('machine-picker-trigger'));
    await fireEvent.click(await findByRole('menuitem', { name: /Laptop/ }));

    await waitFor(() => {
      expect(defaults).toHaveBeenCalledTimes(1);
      expect(pane.thread?.projectId).toBe('p-laptop');
    });
  });

  it('opens the folder picker when the chosen machine has no project yet', async () => {
    stageBackend();
    await seedProjects([makeProject()]);
    const pane = buildPlaceholderPane();
    const defaults = setBindingMock('GetThreadDefaults', async () => ({ provider: 'claude', model: 'm' }));

    // The folder picker lists the chosen computer's home folder.
    setBindingMock('BrowseDirectory', async () => ({
      path: '/home/me', parent: '/home', separator: '/', entries: [], truncated: false, exists: true,
    }));
    const { getByTestId, findByRole } = render(MachinePicker, { props: { pane } });
    await fireEvent.click(getByTestId('machine-picker-trigger'));
    await fireEvent.click(await findByRole('menuitem', { name: /Laptop/ }));

    expect(await findByRole('dialog', { name: 'Choose Repo on Laptop' })).toBeInTheDocument();
    expect(defaults).not.toHaveBeenCalled();
    expect(pane.hasDraftPlaceholder).toBe(true);
    expect(selectedBackend()).toBe(HOME_BACKEND);
  });

  describe('choosing the checkout on a computer with none', () => {
    const appRepositoryID = 'github:github.com:1';

    async function openFolderPicker(source: Project) {
      stageBackend();
      await grantBackendScopes('laptop', ['threads:read', 'threads:operate', 'git:operate', 'files:read', 'settings:read']);
      await seedProjects([source]);
      setBindingMock('RefreshProjectIdentity', async () => { takePinnedBackend(); return source; });
      setBindingMock('BrowseDirectory', async () => ({
        path: '/home/me/app', parent: '/home/me', separator: '/', entries: [], truncated: false, exists: true,
      }));
      const pane = buildPlaceholderPane(source);
      const view = render(MachinePicker, { props: { pane } });
      await fireEvent.click(view.getByTestId('machine-picker-trigger'));
      await fireEvent.click(await view.findByRole('menuitem', { name: /Laptop/ }));
      const dialog = await view.findByRole('dialog', { name: `Choose ${source.name} on Laptop` });
      await waitFor(() => expect(view.getByTestId('add-project-submit')).not.toBeDisabled());
      return { pane, dialog, ...view };
    }

    it('refuses a folder that is a checkout of another repository and keeps the computer fixed', async () => {
      const create = setBindingMock('CreateProjectCheckout', async () => { throw new Error('must not create'); });
      setBindingMock('InspectProjectFolder', async (path: string) => {
        expect(takePinnedBackend()).toBe('laptop');
        expect(path).toBe('/home/me/app');
        return { repository: true, repositoryID: 'github:github.com:2' };
      });
      const { pane, dialog, getByTestId, findByTestId } = await openFolderPicker(
        makeProject({ name: 'app', repositoryID: appRepositoryID }));
      expect(dialog).toHaveTextContent('Laptop has no checkout of app yet.');
      expect(dialog.querySelector('select')).toBeDisabled();

      await fireEvent.click(getByTestId('add-project-submit'));
      expect((await findByTestId('add-project-error')).textContent)
        .toBe("That folder isn't a verified checkout of app.");
      expect(create).not.toHaveBeenCalled();
      expect(pane.thread?.projectId).toBe('project-1');
    });

    it('adopts a checkout of the same repository and moves the draft onto it', async () => {
      setBindingMock('InspectProjectFolder', async () => ({ repository: true, repositoryID: 'github:github.com:1' }));
      const created = makeProject({ id: 'p-laptop', path: '/home/me/app', name: 'app', repositoryID: 'github:github.com:1', createdAt: 5 });
      const create = setBindingMock('CreateProjectCheckout', async (path: string) => {
        expect(takePinnedBackend()).toBe('laptop');
        expect(path).toBe('/home/me/app');
        return created;
      });
      setBindingMock('GetThreadDefaults', async () => ({ provider: 'claude', model: 'm' }));
      const { pane, getByTestId } = await openFolderPicker(makeProject({ name: 'app', repositoryID: appRepositoryID }));

      await fireEvent.click(getByTestId('add-project-submit'));
      await waitFor(() => {
        expect(pane.thread?.projectId).toBe('p-laptop');
        expect(selectedBackend()).toBe('laptop');
      });
      expect(create).toHaveBeenCalledTimes(1);
    });

    it('lets a plain-directory project pick any folder, as its own project there', async () => {
      const inspect = setBindingMock('InspectProjectFolder', async () => ({ repository: false }));
      setBindingMock('CreateProjectCheckout', async () => makeProject({ id: 'p-laptop', path: '/home/me/app', name: 'app' }));
      setBindingMock('GetThreadDefaults', async () => ({ provider: 'claude', model: 'm' }));
      const { pane, dialog, getByTestId } = await openFolderPicker(makeProject({ name: 'notes' }));
      expect(dialog).toHaveTextContent('It becomes its own project there.');

      await fireEvent.click(getByTestId('add-project-submit'));
      await waitFor(() => expect(pane.thread?.projectId).toBe('p-laptop'));
      expect(inspect).not.toHaveBeenCalled();
    });

    it('explains an unreadable source and refuses registration when verification still fails', async () => {
      const inspect = setBindingMock('InspectProjectFolder', async () => ({ repository: false }));
      const create = setBindingMock('CreateProjectCheckout', async () => { throw new Error('must not create'); });
      const { pane, dialog, getByTestId, findByTestId } = await openFolderPicker(
        makeProject({ name: 'app', identityError: 'detected dubious ownership' }));
      expect(dialog).toHaveTextContent('The repository for app could not be read.');
      expect(dialog).not.toHaveTextContent('It becomes its own project there.');
      await fireEvent.click(getByTestId('add-project-submit'));
      expect(await findByTestId('add-project-error')).toHaveTextContent('Could not verify the source project: detected dubious ownership');
      expect(inspect).not.toHaveBeenCalled();
      expect(create).not.toHaveBeenCalled();
      expect(pane.thread?.projectId).toBe('project-1');
    });
  });

  describe('execution access', () => {
    it('keeps a reachable execution host selectable without unrelated browser details', async () => {
      stageBackend();
      await seedProjects([makeProject()]);
      const pane = buildPlaceholderPane();
      const { getByTestId, findByRole } = render(MachinePicker, { props: { pane } });

      await fireEvent.click(getByTestId('machine-picker-trigger'));
      const laptop = await findByRole('menuitem', { name: /Laptop/ });
      expect(laptop.textContent ?? '').not.toMatch(/No browser/);
      expect(laptop).not.toHaveAttribute('aria-disabled', 'true');
      expect(laptop.getAttribute('title')).toBeNull();
    });

    it('explains read-only access and prevents creating a thread on that host', async () => {
      stageBackend();
      await grantBackendScopes('laptop', ['threads:read', 'settings:read']);
      await seedProjects([makeProject()]);
      const pane = buildPlaceholderPane();
      const defaults = setBindingMock('GetThreadDefaults', async () => ({}));
      const { getByTestId, findByRole, queryByRole } = render(MachinePicker, { props: { pane } });
      await fireEvent.click(getByTestId('machine-picker-trigger'));
      const laptop = await findByRole('menuitem', { name: /Laptop/ });
      expect(laptop).toHaveAttribute('aria-disabled', 'true');
      expect(laptop.textContent).toContain('View only');
      await fireEvent.click(laptop);
      expect(defaults).not.toHaveBeenCalled();
      expect(queryByRole('dialog', { name: /Choose Repo/ })).toBeNull();
      expect(pane.thread?.projectId).toBe('project-1');
      // A grant arriving while the picker is open enables the same row.
      await grantBackendScopes('laptop', ['threads:read', 'threads:operate']);
      await waitFor(() => expect(laptop).not.toHaveAttribute('aria-disabled', 'true'));
      expect(laptop.textContent).not.toContain('View only');
    });

    // A connected computer whose grant has not reached this window is not a
    // refusal: the row waits, and says what it waits for.
    it('holds a connected computer whose grant has not arrived, without calling it view only', async () => {
      stageBackend();
      revokeBackendScopes('laptop');
      await seedProjects([makeProject()]);
      const pane = buildPlaceholderPane();
      const { getByTestId, findByRole } = render(MachinePicker, { props: { pane } });
      await fireEvent.click(getByTestId('machine-picker-trigger'));
      const laptop = await findByRole('menuitem', { name: /Laptop/ });
      expect(laptop).toHaveAttribute('aria-disabled', 'true');
      expect(laptop.textContent).not.toContain('View only');
      expect(laptop.getAttribute('title')).toBe('Unavailable until this computer connects');
    });

    it('says nothing about a machine that has them', async () => {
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
      await seedProjects([makeProject()]);
      const pane = buildPlaceholderPane();
      const { getByTestId, findByRole } = render(MachinePicker, { props: { pane } });

      await fireEvent.click(getByTestId('machine-picker-trigger'));
      const item = await findByRole('menuitem', { name: /Laptop/ });
      expect(item.textContent ?? '').not.toMatch(/No browser/);
      expect(item.getAttribute('title')).toBeNull();
    });
  });
});
