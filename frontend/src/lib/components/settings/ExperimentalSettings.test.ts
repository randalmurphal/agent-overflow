import { describe, expect, it } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import ExperimentalSettings from './ExperimentalSettings.svelte';
import ComputerSettingsPage from './ComputerSettingsPage.svelte';
import { applySettingsSnapshot, getSettings, loadSettings, resetSettingsForTest } from '../../stores/settings.svelte';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { __resetRunModeForTest } from '../../transport/runMode';
import { HOME_BACKEND } from '../../transport/backendKey';
import { getBindingMock, setBindingMock } from '../../../test/mocks/bindings-app';
import { makeSettings } from '../../../test/helpers/settings';
import type { Settings } from '../../types/settings';
import { setPageGrantsFromBootstrap } from '../../transport/scopes';
import { assistantsOn } from '../../stores/assistants.svelte';
import { trackersOn } from '../../stores/trackers.svelte';
import { settingsAsV0019 } from '../../../test/helpers/olderComputer';

async function seed(overrides: Partial<Settings> = {}): Promise<void> {
  const saved = makeSettings(overrides);
  setBindingMock('GetSettings', async () => saved);
  setBindingMock('UpdateSettings', async (patch: unknown) => ({ ...saved, ...(patch as Partial<Settings>) }));
  await loadSettings();
}

describe('<ExperimentalSettings>', () => {
  it('defaults both experimental switches off', async () => {
    await seed();
    const view = render(ExperimentalSettings);
    const assistants = (await view.findByRole('switch', { name: 'Toggle assistants' })) as HTMLButtonElement;
    const trackers = (await view.findByRole('switch', { name: 'Toggle issue trackers' })) as HTMLButtonElement;
    expect(assistants.getAttribute('aria-checked')).toBe('false');
    expect(trackers.getAttribute('aria-checked')).toBe('false');
  });

  it('toggles assistantsEnabled and issueTrackersEnabled on and back off', async () => {
    await seed();
    const view = render(ExperimentalSettings);
    await fireEvent.click(await view.findByRole('switch', { name: 'Toggle assistants' }));
    expect(getBindingMock('UpdateSettings')!.mock.calls.at(-1)![0]).toEqual({ assistantsEnabled: true });

    await fireEvent.click(await view.findByRole('switch', { name: 'Toggle issue trackers' }));
    expect(getBindingMock('UpdateSettings')!.mock.calls.at(-1)![0]).toEqual({ issueTrackersEnabled: true });

    await seed({ assistantsEnabled: true, issueTrackersEnabled: true });
    const assistants = (await view.findByRole('switch', { name: 'Toggle assistants' })) as HTMLButtonElement;
    const trackers = (await view.findByRole('switch', { name: 'Toggle issue trackers' })) as HTMLButtonElement;
    expect(assistants.getAttribute('aria-checked')).toBe('true');
    expect(trackers.getAttribute('aria-checked')).toBe('true');

    await fireEvent.click(assistants);
    expect(getBindingMock('UpdateSettings')!.mock.calls.at(-1)![0]).toEqual({ assistantsEnabled: false });

    await fireEvent.click(trackers);
    expect(getBindingMock('UpdateSettings')!.mock.calls.at(-1)![0]).toEqual({ issueTrackersEnabled: false });
  });

  it("shows and changes the picked computer's switches independently", async () => {
    await seed();
    stageBackend();
    try {
      applySettingsSnapshot(makeSettings({ assistantsEnabled: true, issueTrackersEnabled: false }), 'laptop');
      const view = render(ComputerSettingsPage, { props: { backend: 'laptop', Page: ExperimentalSettings, needsComputer: false } });
      const assistants = (await view.findByRole('switch', { name: 'Toggle assistants' })) as HTMLButtonElement;
      const trackers = (await view.findByRole('switch', { name: 'Toggle issue trackers' })) as HTMLButtonElement;
      expect(assistants.getAttribute('aria-checked')).toBe('true');
      expect(trackers.getAttribute('aria-checked')).toBe('false');

      await fireEvent.click(trackers);
      expect(getSettings('laptop').issueTrackersEnabled).toBe(true);
      expect(getSettings(HOME_BACKEND).issueTrackersEnabled).toBe(false);
    } finally {
      resetStagedBackends();
      resetSettingsForTest();
    }
  });

  it('offers no experimental switches on a computer whose release has none', async () => {
    await seed({ assistantsEnabled: true, issueTrackersEnabled: true });
    stageBackend();
    try {
      applySettingsSnapshot(settingsAsV0019(), 'laptop');
      expect(assistantsOn('laptop')).toBe(false);
      expect(trackersOn('laptop')).toBe(false);
      expect(assistantsOn(HOME_BACKEND)).toBe(true);
      expect(trackersOn(HOME_BACKEND)).toBe(true);
      const view = render(ComputerSettingsPage, { props: { backend: 'laptop', Page: ExperimentalSettings, needsComputer: false } });
      expect((await view.findByTestId('settings-older-computer')).textContent).toBe('Laptop runs an older version: it has no experimental features.');
      expect(view.queryByRole('switch')).toBeNull();
      expect(getBindingMock('UpdateSettings')!.mock.calls).toHaveLength(0);
    } finally {
      resetStagedBackends();
      resetSettingsForTest();
    }
  });

  it('handles a computer that has one experimental key and lacks another', async () => {
    await seed();
    stageBackend();
    try {
      const partial: Partial<Settings> = makeSettings({ assistantsEnabled: true });
      delete partial.issueTrackersEnabled;
      applySettingsSnapshot(partial, 'laptop');
      expect(assistantsOn('laptop')).toBe(true);
      expect(trackersOn('laptop')).toBe(false);
      const view = render(ComputerSettingsPage, { props: { backend: 'laptop', Page: ExperimentalSettings, needsComputer: false } });
      expect((await view.findByRole('switch', { name: 'Toggle assistants' })).getAttribute('aria-checked')).toBe('true');
      expect(view.queryByRole('switch', { name: 'Toggle issue trackers' })).toBeNull();
      expect((await view.findByTestId('settings-older-computer')).textContent).toBe('Laptop runs an older version: it has no issue trackers.');
    } finally {
      resetStagedBackends();
      resetSettingsForTest();
    }
  });

  it("writes nothing to a standalone frontend's own home", async () => {
    await seed();
    window.history.replaceState(null, '', `${window.location.pathname}?mode=frontend`);
    __resetRunModeForTest();
    try {
      const view = render(ComputerSettingsPage, { props: { backend: HOME_BACKEND, Page: ExperimentalSettings, needsComputer: false } });
      const switches = (await view.findAllByRole('switch')) as HTMLButtonElement[];
      expect(switches).toHaveLength(2);
      for (const toggle of switches) {
        expect(toggle.disabled).toBe(true);
        await fireEvent.click(toggle);
      }
      expect(getBindingMock('UpdateSettings')!.mock.calls).toHaveLength(0);
    } finally {
      window.history.replaceState(null, '', window.location.pathname);
      __resetRunModeForTest();
    }
  });

  it('stays writable off the host without a passkey', async () => {
    await seed();
    setPageGrantsFromBootstrap(true);
    try {
      const view = render(ExperimentalSettings);
      const switches = (await view.findAllByRole('switch')) as HTMLButtonElement[];
      expect(switches).toHaveLength(2);
      for (const toggle of switches) {
        expect(toggle.disabled).toBe(false);
      }
    } finally {
      setPageGrantsFromBootstrap(false);
    }
  });
});
