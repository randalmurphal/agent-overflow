// Settings > Issues > Starting work: one block per place the computer
// lists (a tracker project the project's boards name, or one the setup
// holds defaults for), offering the statuses the computer lists for it; each
// row shows the defaults Start work reads (no move, assigned, the branch
// named {key}-{title}, the thread in the project) until set, and each
// change saves at once through the rule Start work's "Save as defaults"
// writes by: the move turned on at the first status counted in progress,
// the repository of the project itself stored as none.

import { beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import type { ProjectStatuses, Setup, SetupView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
import TrackerStartWorkSettings from './TrackerStartWorkSettings.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { makeSettings } from '../../../test/helpers/settings';
import { readSidebarCatalogs } from '../../../test/helpers/sidebarCatalogs';
import { trackerConnection } from '../../../test/helpers/trackerConnections';
import { noteProject } from '../../transport/entityIndex';
import { addProjectLocal } from '../../stores/projects.svelte';

const SITE = 'https://example.atlassian.net';

let stored: SetupView;
let saves: Setup[];
let statuses: ProjectStatuses;

beforeEach(async () => {
  applySettingsSnapshot(makeSettings({ issueTrackersEnabled: true }));
  setBindingMock('ListProjects', async () => []);
  await readSidebarCatalogs();
  for (const [id, name] of [['p1', 'web'], ['p2', 'api']] as const) {
    noteProject(id, '');
    addProjectLocal({ id, name, path: `/repos/${name}`, createdAt: 1, updatedAt: 1, sortPosition: 0, archived: false });
  }
  setBindingMock('TrackerConnections', async () => [trackerConnection()]);
  // The board lists WEB and OPS tickets and was picked through WEB; OPS
  // has saved defaults. A Jira project offers every status of the site's boards.
  const all = ['10000', '10001', '10003'];
  statuses = {
    sites: [{
      tracker: 'jira', site: SITE,
      statuses: [{ id: '10000', name: 'To Do', group: 'todo' }, { id: '10001', name: 'In Progress', group: 'in_progress' }, { id: '10003', name: 'In Review', group: 'in_progress' }],
    }],
    places: [{ tracker: 'jira', site: SITE, project: 'WEB', statuses: all }, { tracker: 'jira', site: SITE, project: 'OPS', statuses: all }],
  };
  setBindingMock('ProjectTrackerStatuses', async () => statuses);
  stored = { revision: 'r0', setup: { status_groups: [], ticket_pins: [], start_work: [{ tracker: 'jira', site: SITE, project: 'OPS', branch: 'ops/{key}' }] } } as SetupView;
  saves = [];
  setBindingMock('ProjectTrackerSetup', async () => stored);
  setBindingMock('SetProjectTrackerSetup', async (_project: string, _revision: string, setup: Setup) => {
    saves.push(setup);
    stored = { revision: `r${saves.length}`, setup } as SetupView;
    return { saved: true, stored };
  });
});

/** Shows the page for project p1, beside p2 the repository picker offers. */
async function shown(): Promise<void> {
  render(TrackerStartWorkSettings);
  const select = await screen.findByTestId('settings-tracker-start-work-project');
  await fireEvent.change(select, { target: { value: 'p1' } });
  await screen.findAllByTestId('tracker-start-work-place');
}

function place(project: string): HTMLElement {
  return screen.getAllByTestId('tracker-start-work-place').find((el) => el.dataset.project === project)!;
}

function web(setup: Setup) {
  return setup.start_work?.find((d) => d.project === 'WEB');
}

describe('<TrackerStartWorkSettings>', () => {
  it('lists the boards\' tracker project and those with saved defaults, with Start work\'s defaults until set', async () => {
    await shown();
    expect(screen.getAllByTestId('tracker-start-work-place').map((el) => el.dataset.project)).toEqual(['WEB', 'OPS']);
    const w = within(place('WEB'));
    expect(w.getByRole('switch', { name: 'Move the ticket' }).getAttribute('aria-checked')).toBe('false');
    expect(w.queryByTestId('tracker-start-work-status')).toBeNull();
    expect(w.getByRole('switch', { name: 'Assign it to me' }).getAttribute('aria-checked')).toBe('true');
    expect(w.getByRole('switch', { name: 'Name the branch after the ticket' }).getAttribute('aria-checked')).toBe('true');
    expect(w.getByTestId('tracker-start-work-branch-example').textContent?.trim()).toBe('WEB-123-short-title');
    expect(within(place('OPS')).getByTestId('tracker-start-work-branch-example').textContent?.trim()).toBe('ops/OPS-123');
    expect((w.getByTestId('tracker-start-work-repository') as HTMLSelectElement).value).toBe('p1');
    // A board can show tickets of a project not listed: the page says how one gets listed.
    expect(screen.getByTestId('tracker-start-work-unlisted-project').textContent?.trim())
      .toBe('A ticket of a project not listed here starts with no saved choices. Check "Save as defaults" in its Start work form to list its project here.');
  });

  it('turns the move on at the first status counted in progress, and moves it to the one picked', async () => {
    stored = { ...stored, setup: { ...stored.setup, status_groups: [{ tracker: 'jira', site: SITE, statuses: { 10001: 'todo' } }] } };
    await shown();
    await fireEvent.click(within(place('WEB')).getByRole('switch', { name: 'Move the ticket' }));
    await waitFor(() => expect(saves).toHaveLength(1));
    // The project counts In Progress as to do, so In Review is the first in progress.
    expect(web(saves[0])).toEqual({ tracker: 'jira', site: SITE, project: 'WEB', status: '10003' });
    const picker = await within(place('WEB')).findByTestId('tracker-start-work-status') as HTMLSelectElement;
    expect(picker.value).toBe('10003');
    await fireEvent.change(picker, { target: { value: '10000' } });
    await waitFor(() => expect(saves).toHaveLength(2));
    expect(web(saves[1])?.status).toBe('10000');
    await fireEvent.click(within(place('WEB')).getByRole('switch', { name: 'Move the ticket' }));
    await waitFor(() => expect(saves).toHaveLength(3));
    expect(web(saves[2])?.status).toBeUndefined();
    expect(saves[2].start_work?.find((d) => d.project === 'OPS'), 'the other entry is kept').toEqual({ tracker: 'jira', site: SITE, project: 'OPS', branch: 'ops/{key}' });
  });

  it('turns the move on at the place\'s own first status in progress, which the computer lists first, not the site\'s first', async () => {
    // OPS's board, listed first, has its own workflow: the site's first
    // in-progress status is OPS's, and WEB lists its own boards' first.
    statuses = {
      sites: [{
        tracker: 'jira', site: SITE,
        statuses: [{ id: '20001', name: 'Working', group: 'in_progress' }, { id: '10000', name: 'To Do', group: 'todo' }, { id: '10001', name: 'In Progress', group: 'in_progress' }],
      }],
      places: [{ tracker: 'jira', site: SITE, project: 'WEB', statuses: ['10000', '10001', '20001'] }, { tracker: 'jira', site: SITE, project: 'OPS', statuses: ['20001', '10000', '10001'] }],
    };
    await shown();
    await fireEvent.click(within(place('WEB')).getByRole('switch', { name: 'Move the ticket' }));
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(web(saves[0])?.status).toBe('10001');
    const picker = await within(place('WEB')).findByTestId('tracker-start-work-status') as HTMLSelectElement;
    expect([...picker.options].map((o) => o.value)).toEqual(['10000', '10001', '20001']);
  });

  it('saves assigning off, naming the branch off and on, and the repository, the project itself stored as none', async () => {
    await shown();
    const w = () => within(place('WEB'));
    await fireEvent.click(w().getByRole('switch', { name: 'Assign it to me' }));
    await waitFor(() => expect(web(stored.setup)?.assign).toBe(false));
    await fireEvent.click(w().getByRole('switch', { name: 'Name the branch after the ticket' }));
    await waitFor(() => expect(web(stored.setup)?.name_branch).toBe(false));
    expect(w().getByTestId('tracker-start-work-branch-example').textContent?.trim()).toBe('Start work opens with the branch box empty, for you to name it.');
    await fireEvent.click(w().getByRole('switch', { name: 'Name the branch after the ticket' }));
    await waitFor(() => expect(saves).toHaveLength(3));
    expect(JSON.parse(JSON.stringify(web(saves[2])))).toEqual({ tracker: 'jira', site: SITE, project: 'WEB', assign: false, name_branch: true });
    await fireEvent.change(w().getByTestId('tracker-start-work-repository'), { target: { value: 'p2' } });
    await waitFor(() => expect(web(stored.setup)?.repository).toBe('p2'));
    await fireEvent.change(w().getByTestId('tracker-start-work-repository'), { target: { value: 'p1' } });
    await waitFor(() => expect(saves).toHaveLength(5));
    expect(web(saves[4])?.repository).toBeUndefined();
  });

  it('moves a Linear team\'s tickets only to a state of that team', async () => {
    setBindingMock('TrackerConnections', async () => [trackerConnection({ id: 'lin-1', kind: 'linear', site: 'example' })]);
    // As the computer lists them: by site, Alpha's states first.
    statuses = {
      sites: [{
        tracker: 'linear', site: 'example',
        statuses: [{ id: 'a-todo', name: 'Todo', group: 'todo' }, { id: 'a-doing', name: 'In Progress', group: 'in_progress' },
          { id: 'b-todo', name: 'Todo', group: 'todo' }, { id: 'b-doing', name: 'In Progress', group: 'in_progress' }],
      }],
      places: [{ tracker: 'linear', site: 'example', project: 'ALP', statuses: ['a-todo', 'a-doing'] }, { tracker: 'linear', site: 'example', project: 'BET', statuses: ['b-todo', 'b-doing'] }],
    };
    await shown();
    await fireEvent.click(within(place('BET')).getByRole('switch', { name: 'Move the ticket' }));
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(saves[0].start_work?.find((d) => d.project === 'BET')?.status).toBe('b-doing');
  });

  it('offers no move where no board of the tracker project is read, and says why on the page', async () => {
    const unread = [{ board: '1', name: 'WEB board' }];
    statuses = {
      sites: [{ tracker: 'jira', site: SITE, statuses: [], unread }],
      places: [{ tracker: 'jira', site: SITE, project: 'WEB', statuses: [], unread }, { tracker: 'jira', site: 'https://other.atlassian.net', project: 'OPS', statuses: [] }],
    };
    await shown();
    const w = within(place('WEB'));
    expect(w.getByRole('switch', { name: 'Move the ticket' })).toBeDisabled();
    expect(w.getByTestId('tracker-status-unread').textContent).toContain('WEB board has not been read on this computer yet');
    expect(w.queryByTestId('tracker-start-work-unlisted')).toBeNull();
    const ops = within(place('OPS'));
    expect(ops.getByRole('switch', { name: 'Move the ticket' })).toBeDisabled();
    expect(ops.getByTestId('tracker-start-work-unlisted').textContent).toContain('No board of this project lists OPS tickets');
    expect(ops.queryByTestId('tracker-status-unread')).toBeNull();

    // Check again reads the statuses again, and the board read since offers its statuses.
    statuses = {
      sites: [{ tracker: 'jira', site: SITE, statuses: [{ id: '10001', name: 'In Progress', group: 'in_progress' }] }],
      places: [{ tracker: 'jira', site: SITE, project: 'WEB', statuses: ['10001'] }, { tracker: 'jira', site: 'https://other.atlassian.net', project: 'OPS', statuses: [] }],
    };
    await fireEvent.click(w.getByTestId('tracker-status-unread-retry'));
    await waitFor(() => expect(w.getByRole('switch', { name: 'Move the ticket' })).not.toBeDisabled());
    expect(w.queryByTestId('tracker-status-unread')).toBeNull();
  });

  it('offers a tracker project of a shared Jira board the statuses the computer lists for it', async () => {
    await shown();
    const move = within(place('OPS')).getByRole('switch', { name: 'Move the ticket' });
    expect(move).not.toBeDisabled();
    expect(within(place('OPS')).queryByTestId('tracker-start-work-unlisted')).toBeNull();
    await fireEvent.click(move);
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(saves[0].start_work?.find((d) => d.project === 'OPS')?.status).toBe('10001');
  });

  it('says a project with no boards and no defaults has nothing to set', async () => {
    statuses = { sites: [], places: [] };
    stored = { revision: '', setup: { status_groups: [], ticket_pins: [], start_work: [] } } as SetupView;
    render(TrackerStartWorkSettings);
    await screen.findByTestId('settings-tracker-start-work-empty');
    expect(screen.queryByTestId('tracker-start-work-unlisted-project')).toBeNull();
  });
});
