import { afterEach, beforeEach, expect, it } from 'vitest';
import { page } from 'vitest/browser';
import { cleanup, fireEvent, render, waitFor } from '@testing-library/svelte';
import '../../../app.css';
import ComputerSetupModal from './ComputerSetupModal.svelte';
import { resetBindingMocks, setBindingMock } from '../../../test/mocks/bindings-app';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { grantBackendScopes, resetToLocalPage } from '../../../test/helpers/scopes';
import { makeSettings } from '../../../test/helpers/settings';
import { getPinnedBackend } from '../../transport/backends';
import { HOME_BACKEND } from '../../transport/backendKey';
import { noteProject } from '../../transport/entityIndex';
import { addProjectLocal } from '../../stores/projects.svelte';
import { setSelectedBackend } from '../../stores/selectedBackend.svelte';
import type { TransportHello } from '../../transport/wsClient';

const gpu = '22222222-2222-4222-8222-222222222222';
const laptop = '33333333-3333-4333-8333-333333333333';
const hello = (id: string) => ({ backendId: id, backendName: id }) as TransportHello;
const routed: Array<[string, string]> = [];

function routeOf(method: string): void {
  routed.push([method, getPinnedBackend() ?? HOME_BACKEND]);
}

beforeEach(async () => {
  routed.length = 0;
  resetBindingMocks();
  resetStagedBackends();
  resetToLocalPage();
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu) });
  stageBackend({ id: laptop, backendId: laptop, name: 'Laptop', hello: hello(laptop) });
  for (const id of [gpu, laptop]) await grantBackendScopes(id, ['settings:read', 'settings:write', 'git:operate', 'access:admin']);
  addProjectLocal({ id: 'api', path: '/gpu/api', name: 'api', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false, repositoryID: 'github:github.com:1' });
  noteProject('api', gpu);
  setBindingMock('ExportPortableSettings', async () => {
    routeOf('ExportPortableSettings');
    setSelectedBackend(HOME_BACKEND);
    return { values: { accountAutoSwitchThreshold: 70 }, withheld: [] };
  });
  setBindingMock('GetSettings', async () => { routeOf('GetSettings'); return makeSettings({ accountAutoSwitchThreshold: 95 }); });
  setBindingMock('ApplyPortableSettings', async (values) => {
    routeOf('ApplyPortableSettings');
    return { applied: Object.keys(values as object), skipped: [] };
  });
  setBindingMock('BrowseDirectory', async (path) => {
    routeOf('BrowseDirectory');
    const listed = path === '~' ? '/home/me' : String(path);
    return { path: listed, parent: '/home', separator: '/', entries: [], truncated: false, exists: listed !== '/home/me/repos' };
  });
  setBindingMock('CloneProjects', async (request) => {
    routeOf('CloneProjects');
    const { repositories } = request as { repositories: { repositoryID: string; name: string }[] };
    return repositories.map((repo) => ({ ...repo, status: 'cloned', path: `/home/me/repos/${repo.name}` }));
  });
});

afterEach(() => { cleanup(); resetToLocalPage(); });

it.each([360, 1280])('copies and clones on the destination it opened for at %ipx', async (width) => {
  await page.viewport(width, 800);
  const view = render(ComputerSetupModal, { destination: laptop });
  const select = view.getByRole('combobox', { name: 'Copy from' }) as HTMLSelectElement;
  for (const option of select.options) option.selected = option.value === gpu;
  await fireEvent.change(select);

  await fireEvent.click(view.getByRole('button', { name: 'Compare' }));
  const change = await view.findByTestId('setup-preference-change');
  expect(change.textContent).toContain('95');
  expect(change.textContent).toContain('70');
  await fireEvent.click(view.getByRole('button', { name: 'Copy 1 preference' }));
  await view.findByText('Copied 1 preference to Laptop.');

  // The folder is known before anything is chosen: repos in the
  // destination's home, created there by the clone.
  await waitFor(() => expect(view.getByTestId('setup-clone-parent').textContent?.trim()).toBe('/home/me/repos'));
  expect(view.getByTestId('setup-clone-parent-new')).toBeTruthy();
  const clone = view.getByRole('button', { name: 'Clone 0 projects' }) as HTMLButtonElement;
  expect(clone.disabled, 'nothing is chosen until the person picks it').toBe(true);
  await fireEvent.click(view.getByRole('checkbox', { name: 'api' }));
  await fireEvent.click(view.getByRole('button', { name: 'Clone 1 project' }));
  const result = await view.findByTestId('setup-clone-result');
  expect(result.dataset.status).toBe('cloned');
  await view.findByTestId('setup-clone-summary');

  // The source answers only its export; every other call reached the
  // destination, though the selection moved to this computer meanwhile.
  expect(routed.filter(([method]) => method === 'ExportPortableSettings')).toEqual([['ExportPortableSettings', gpu]]);
  expect(routed.filter(([method]) => method !== 'ExportPortableSettings').every(([, backend]) => backend === laptop)).toBe(true);
  expect(routed.map(([method]) => method)).toEqual(expect.arrayContaining(['GetSettings', 'ApplyPortableSettings', 'BrowseDirectory', 'CloneProjects']));
  const dialog = view.getByTestId('computer-setup');
  expect(dialog.scrollWidth).toBeLessThanOrEqual(dialog.clientWidth);
  for (const button of view.getAllByRole('button')) {
    const rect = button.getBoundingClientRect();
    if (rect.width === 0) continue;
    expect(rect.right).toBeLessThanOrEqual(width);
  }
});

it('drops a preview when the source changes, and copies only ticked rows', async () => {
  const mac = '44444444-4444-4444-8444-444444444444';
  stageBackend({ id: mac, backendId: mac, name: 'Mac', hello: hello(mac) });
  await grantBackendScopes(mac, ['settings:read']);
  setBindingMock('ExportPortableSettings', async () => {
    routeOf('ExportPortableSettings');
    return { values: { accountAutoSwitchThreshold: 70, agentGuideEnabled: false }, withheld: [] };
  });
  const apply = setBindingMock('ApplyPortableSettings', async (values) => ({ applied: Object.keys(values as object), skipped: [] }));
  const view = render(ComputerSetupModal, { destination: laptop });
  const select = view.getByRole('combobox', { name: 'Copy from' }) as HTMLSelectElement;
  const pick = async (id: string) => {
    for (const option of select.options) option.selected = option.value === id;
    await fireEvent.change(select);
  };
  await pick(gpu);
  await fireEvent.click(view.getByRole('button', { name: 'Compare' }));
  await view.findByTestId('setup-preferences-direction');
  expect(view.getByTestId('setup-preferences-direction').textContent).toContain('From GPU to Laptop');
  await pick(mac);
  await waitFor(() => expect(view.queryByTestId('setup-preferences-direction')).toBeNull());

  await fireEvent.click(view.getByRole('button', { name: 'Compare' }));
  await view.findByTestId('setup-preferences-direction');
  expect(view.getByTestId('setup-preferences-direction').textContent).toContain('From Mac to Laptop');
  await fireEvent.click(view.getByRole('checkbox', { name: 'Agent Overflow guide in prompts' }));
  await fireEvent.click(view.getByRole('button', { name: 'Copy 1 preference' }));
  await waitFor(() => expect(apply).toHaveBeenCalledOnce());
  expect(apply.mock.calls[0][0]).toEqual({ accountAutoSwitchThreshold: 70 });
  expect(routed.filter(([method]) => method === 'ExportPortableSettings').map(([, backend]) => backend)).toEqual([gpu, mac]);
});
