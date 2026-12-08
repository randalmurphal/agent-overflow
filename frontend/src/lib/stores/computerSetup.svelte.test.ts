// Computer setup: every step reaches the computers it captured when it
// started, whatever the window selects meanwhile, and a destination's older
// release is a named skip or a refusal, never a reset.
import { beforeEach, describe, expect, it } from 'vitest';
import {
  applyPreferenceCopy,
  canSetUpComputer,
  closeComputerSetup,
  computerSetupOffer,
  computerSetupTarget,
  dismissComputerSetupOffer,
  offerComputerSetup,
  openComputerSetup,
  previewPreferenceCopy,
  refreshSetupTools,
  setupCloneRun,
  setupProjects,
  showSetupCloneRun,
  startSetupClone,
  stopSetupClone,
} from './computerSetup.svelte';
import { getToasts } from './toast.svelte';
import { backendHasBrowser } from '../utils/browserTools';
import { vi } from 'vitest';
import { addProjectLocal } from './projects.svelte';
import { getProviderStatus } from './providerStatus.svelte';
import { getPinnedBackend } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { noteProject } from '../transport/entityIndex';
import { setCarriedSessionScopes } from '../transport/scopes';
import { setSelectedBackend } from './selectedBackend.svelte';
import type { TransportHello } from '../transport/wsClient';
import type { Project } from '../types/models';
import type { Settings } from '../types/settings';
import { stageBackend } from '../../test/helpers/backends';
import { makeSettings } from '../../test/helpers/settings';
import { methodNotFound, settingsAsV0019 } from '../../test/helpers/olderComputer';
import { setBindingMock } from '../../test/mocks/bindings-app';

type Call = { method: string; backend: BackendKey; args: unknown[] };
let calls: Call[];

function record(method: string, args: unknown[]): void {
  calls.push({ method, backend: getPinnedBackend() ?? HOME_BACKEND, args });
}

function callsOf(method: string): Call[] {
  return calls.filter((call) => call.method === method);
}

function project(id: string, backend: BackendKey, overrides: Partial<Project>): void {
  addProjectLocal({ id, path: `/${backend}/${id}`, name: id, sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false, ...overrides });
  noteProject(id, backend);
}

beforeEach(() => {
  calls = [];
  for (const id of ['gpu', 'laptop']) {
    stageBackend({ id, hello: { backendId: id } as TransportHello });
    setCarriedSessionScopes(id, ['settings:read', 'settings:write', 'git:operate', 'access:admin']);
  }
});

describe('the setup offer', () => {
  it('is offered once and answered by opening or dismissing it', () => {
    offerComputerSetup('laptop');
    expect(computerSetupOffer()).toBe('laptop');
    openComputerSetup('laptop');
    expect(computerSetupOffer()).toBeNull();
    expect(computerSetupTarget()).toBe('laptop');
    closeComputerSetup();
    expect(computerSetupTarget()).toBeNull();
    offerComputerSetup('gpu');
    dismissComputerSetupOffer();
    expect(computerSetupOffer()).toBeNull();
  });
});

describe('copying preferences', () => {
  beforeEach(() => {
    setBindingMock('ExportPortableSettings', async () => {
      record('ExportPortableSettings', []);
      // The person switches computers while the step runs.
      setSelectedBackend(HOME_BACKEND);
      return {
        values: { accountAutoSwitchThreshold: 70, agentGuideEnabled: true, claudeOwnMemoryOff: 'never' },
        withheld: ['commitMessageStyle'],
      };
    });
    setBindingMock('GetSettings', async () => {
      record('GetSettings', []);
      return makeSettings({ accountAutoSwitchThreshold: 95, agentGuideEnabled: true });
    });
    setBindingMock('ApplyPortableSettings', async (values: unknown) => {
      record('ApplyPortableSettings', [values]);
      return { applied: Object.keys(values as object).sort(), skipped: [] };
    });
  });

  it('reads the source, compares on the destination and writes only what changes there', async () => {
    const preview = await previewPreferenceCopy('gpu', 'laptop');
    expect(callsOf('ExportPortableSettings').map((c) => c.backend)).toEqual(['gpu']);
    expect(callsOf('GetSettings').map((c) => c.backend)).toEqual(['laptop']);
    const byKey = Object.fromEntries(preview.rows.map((row) => [row.key, row]));
    expect(byKey.accountAutoSwitchThreshold).toMatchObject({ status: 'change', current: 95, incoming: 70 });
    expect(byKey.agentGuideEnabled.status).toBe('same');
    expect(byKey.commitMessageStyle.status).toBe('withheld');

    setSelectedBackend('gpu');
    await applyPreferenceCopy(preview, new Set(['accountAutoSwitchThreshold', 'claudeOwnMemoryOff']));
    const applied = callsOf('ApplyPortableSettings');
    expect(applied.map((c) => c.backend)).toEqual(['laptop']);
    expect(applied[0].args[0]).toEqual({ accountAutoSwitchThreshold: 70, claudeOwnMemoryOff: 'never' });
  });

  it('names a key the destination\'s release lacks and never writes it there', async () => {
    setBindingMock('GetSettings', async () => {
      record('GetSettings', []);
      return settingsAsV0019({ accountAutoSwitchThreshold: 95 } as Partial<Settings>);
    });
    const preview = await previewPreferenceCopy('gpu', 'laptop');
    expect(preview.rows.find((row) => row.key === 'claudeOwnMemoryOff')?.status).toBe('older');
    await applyPreferenceCopy(preview, new Set(preview.rows.map((row) => row.key)));
    expect(callsOf('ApplyPortableSettings')[0].args[0]).not.toHaveProperty('claudeOwnMemoryOff');
  });

  it('writes through the ordinary settings write on a destination without the copy method', async () => {
    setBindingMock('ApplyPortableSettings', async () => { throw methodNotFound(); });
    setBindingMock('UpdateSettings', async (patch: unknown) => {
      record('UpdateSettings', [patch]);
      return makeSettings(patch as Partial<Settings>);
    });
    const preview = await previewPreferenceCopy('gpu', 'laptop');
    const result = await applyPreferenceCopy(preview, new Set(preview.rows.map((row) => row.key)));
    expect(callsOf('UpdateSettings').map((c) => [c.backend, c.args[0]])).toEqual([
      ['laptop', { accountAutoSwitchThreshold: 70, claudeOwnMemoryOff: 'never' }],
    ]);
    expect(result.applied).toEqual(['accountAutoSwitchThreshold', 'claudeOwnMemoryOff']);
  });

  it('copies only the preferences left ticked', async () => {
    const preview = await previewPreferenceCopy('gpu', 'laptop');
    await applyPreferenceCopy(preview, new Set(['claudeOwnMemoryOff']));
    expect(callsOf('ApplyPortableSettings')[0].args[0]).toEqual({ claudeOwnMemoryOff: 'never' });
  });

  // An older destination has no allowlist of its own; this window's is the
  // only one between a source and that computer's settings.
  it('refuses a key outside the allowlist on a destination without the copy method', async () => {
    setBindingMock('ExportPortableSettings', async () => {
      record('ExportPortableSettings', []);
      return { values: { accountAutoSwitchThreshold: 70, accountAutoContinue: true }, withheld: [] };
    });
    setBindingMock('ApplyPortableSettings', async () => { throw methodNotFound(); });
    const update = setBindingMock('UpdateSettings', async (patch: unknown) => makeSettings(patch as Partial<Settings>));
    const preview = await previewPreferenceCopy('gpu', 'laptop');
    expect(preview.rows.find((row) => row.key === 'accountAutoContinue')?.status).toBe('unknown');
    // Even a preview that kept it ticked never sends it.
    const smuggled = { ...preview, rows: preview.rows.map((row) => ({ ...row, status: 'change' as const })) };
    await applyPreferenceCopy(smuggled, new Set(['accountAutoSwitchThreshold', 'accountAutoContinue']));
    expect(update.mock.calls.map((call) => call[0])).toEqual([{ accountAutoSwitchThreshold: 70 }]);
  });

  it('refuses the whole copy in the older-destination fallback when a key is outside the allowlist', async () => {
    const { ApplyPortableSettings } = await import('./bindings');
    setBindingMock('ApplyPortableSettings', async () => { throw methodNotFound(); });
    const update = setBindingMock('UpdateSettings', async () => makeSettings());
    await expect(ApplyPortableSettings({ accountAutoSwitchThreshold: 70, accountAutoContinue: true }))
      .rejects.toThrow(/cannot be copied: accountAutoContinue/);
    expect(update).not.toHaveBeenCalled();
  });

  it('refuses on a source without the export rather than reading its whole settings', async () => {
    setBindingMock('ExportPortableSettings', async () => { throw methodNotFound(); });
    await expect(previewPreferenceCopy('gpu', 'laptop')).rejects.toThrow(/copy its preferences/);
    expect(callsOf('GetSettings')).toEqual([]);
  });
});

describe('cloning projects', () => {
  beforeEach(() => {
    project('api', 'gpu', { repositoryID: 'github:github.com:1' });
    project('web', 'gpu', { repositoryID: 'github:github.com:2' });
    project('notes', 'gpu', {});
    project('broken', 'gpu', { identityError: 'Could not verify repository identity with gh on github.com.' });
    project('web-here', 'laptop', { repositoryID: 'github:github.com:2' });
  });

  it('lists the source\'s projects by verified identity and marks the ones the destination has', () => {
    const rows = setupProjects('gpu', 'laptop');
    expect(rows.map((row) => [row.name, row.state])).toEqual([
      ['api', 'ready'], ['broken', 'unverified'], ['notes', 'no-identity'], ['web', 'registered'],
    ]);
  });

  it('clones one repository per call on the destination, whatever is selected', async () => {
    project('lib', 'gpu', { repositoryID: 'github:github.com:3' });
    setBindingMock('CloneProjects', async (request: unknown) => {
      record('CloneProjects', [request]);
      const [repo] = (request as { repositories: { repositoryID: string; name: string }[] }).repositories;
      return [{
        ...repo, status: 'cloned', path: `/home/me/repos/${repo.name}`,
        project: { id: `${repo.name}-laptop`, path: `/home/me/repos/${repo.name}`, name: repo.name, sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false, repositoryID: repo.repositoryID },
      }];
    });
    setSelectedBackend('gpu');
    startSetupClone('laptop', '/home/me/repos', true, setupProjects('gpu', 'laptop'));
    await vi.waitFor(() => expect(setupCloneRun('laptop')?.running).toBe(false));
    const clone = callsOf('CloneProjects');
    expect(clone.map((c) => c.backend)).toEqual(['laptop', 'laptop']);
    expect(clone.map((c) => c.args[0])).toEqual([
      { parent: '/home/me/repos', createParent: true, repositories: [{ repositoryID: 'github:github.com:1', name: 'api' }] },
      { parent: '/home/me/repos', createParent: true, repositories: [{ repositoryID: 'github:github.com:3', name: 'lib' }] },
    ]);
    expect(setupCloneRun('laptop')?.results.map((row) => row.status)).toEqual(['cloned', 'cloned']);
    expect(setupProjects('gpu', 'laptop').find((row) => row.name === 'api')?.state).toBe('registered');
    // Nobody watched it: the run says how it went.
    expect(getToasts().map((toast) => toast.message)).toContain('Cloning on Laptop: 2 cloned.');
  });

  it('stops between repositories and says nothing more while the dialog shows the run', async () => {
    project('lib', 'gpu', { repositoryID: 'github:github.com:3' });
    let release: () => void = () => {};
    setBindingMock('CloneProjects', async (request: unknown) => {
      record('CloneProjects', [request]);
      await new Promise<void>((resolve) => { release = resolve; });
      const [repo] = (request as { repositories: { repositoryID: string; name: string }[] }).repositories;
      return [{ ...repo, status: 'cloned' }];
    });
    showSetupCloneRun('laptop', true);
    startSetupClone('laptop', '/home/me/repos', false, setupProjects('gpu', 'laptop'));
    await vi.waitFor(() => expect(callsOf('CloneProjects')).toHaveLength(1));
    stopSetupClone('laptop');
    release();
    await vi.waitFor(() => expect(setupCloneRun('laptop')?.running).toBe(false));
    expect(callsOf('CloneProjects')).toHaveLength(1);
    expect(setupCloneRun('laptop')?.results.map((row) => [row.name, row.status, row.reason])).toEqual([
      ['api', 'cloned', undefined], ['lib', 'skipped', 'stopped'],
    ]);
    expect(getToasts()).toEqual([]);
  });

  it('ends the run when the destination refuses a call as a whole, as an older one does', async () => {
    setBindingMock('CloneProjects', async () => { throw methodNotFound(); });
    startSetupClone('laptop', '/home/me/repos', false, setupProjects('gpu', 'laptop'));
    await vi.waitFor(() => expect(setupCloneRun('laptop')?.running).toBe(false));
    const [row] = setupCloneRun('laptop')?.results ?? [];
    expect(row.status).toBe('failed');
    expect(row.message).toMatch(/clone projects/);
  });
});

describe('refreshing installed tools', () => {
  it('asks the destination and records the providers it now finds', async () => {
    setBindingMock('RefreshInstalledTools', async () => {
      record('RefreshInstalledTools', []);
      return {
        pathRefreshed: true, addedPathEntries: 1, browserAvailable: false, browserRetried: false,
        providers: [{ provider: 'codex', status: 'ready', version: '1.0.0' }],
      };
    });
    setSelectedBackend('gpu');
    await refreshSetupTools('laptop');
    expect(callsOf('RefreshInstalledTools').map((c) => c.backend)).toEqual(['laptop']);
    expect(getProviderStatus('codex', 'laptop')?.status).toBe('ready');
  });

  // Another window's refresh found the browser; this window learns it from
  // its own refresh, which no longer retried anything.
  it('learns of a browser the computer has now, whichever refresh found it', async () => {
    stageBackend({ id: 'headless', hello: { backendId: 'headless', launchId: 'boot-1', capabilities: [] } as unknown as TransportHello });
    setBindingMock('RefreshInstalledTools', async () => ({
      pathRefreshed: true, pathChanged: false, addedPathEntries: 0, browserAvailable: true, browserRetried: false, providers: [],
    }));
    expect(backendHasBrowser('headless')).toBe(false);
    await refreshSetupTools('headless');
    expect(backendHasBrowser('headless')).toBe(true);
  });
});

describe('where setup is offered', () => {
  it('needs only a reachable destination, so a first computer can sign in there', () => {
    expect(canSetUpComputer('laptop')).toBe(true);
    stageBackend({ id: 'offline', status: 'disconnected' });
    expect(canSetUpComputer('offline')).toBe(false);
  });
});
