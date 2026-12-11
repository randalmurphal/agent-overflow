import { describe, expect, it, beforeEach, afterEach } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import PerformanceSettings from './PerformanceSettings.svelte';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { setBindingMock, getBindingMock } from '../../../test/mocks/bindings-app';
import type { Settings } from '../../types/settings';
import { makeSettings } from '../../../test/helpers/settings';
import { setPageGrantsFromBootstrap } from '../../transport/scopes';
import { HOST_TIER_REASON } from './settingsComputer';
import PerformanceSettingsOnComputer from './__tests__/PerformanceSettingsOnComputer.svelte';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { applySettingsSnapshot, getSettings } from '../../stores/settings.svelte';
import { resetWSLSectionCache } from './WSLSection.svelte';

async function seed(overrides: Partial<Settings> = {}): Promise<Settings> {
  const merged = makeSettings(overrides);
  setBindingMock('GetSettings', async () => merged);
  setBindingMock('SyncDeviceSettings', async () => ({ skipped: [] }));
  setBindingMock('UpdateSettings', async (patch: unknown) => {
    const p = (patch as Record<string, unknown>) ?? {};
    return { ...merged, ...p };
  });
  await loadSettings();
  return merged;
}

describe('<PerformanceSettings>', () => {
  beforeEach(async () => {
    await seed();
    // The vsync field asks whether this computer is WSL: it is not.
    setBindingMock('IsWSL', async () => false);
  });

  it.each([
    ['Low Power Mode', 'lowPowerMode', false, 'SetClientPreferences'],
    ['Streaming', 'streamingEnabled', true, 'SetClientPreferences'],
    ['Keep-Awake Screen', 'keepAwakeScreen', true, 'UpdateSettings'],
  ] as const)('dispatches the patch for %s from its default state', async (label, key, on, method) => {
    const { getByRole } = render(PerformanceSettings);
    const toggle = getByRole('switch', { name: `Toggle ${label}` });
    expect(toggle.getAttribute('aria-checked')).toBe(String(on));

    await fireEvent.click(toggle);

    if (method === 'SetClientPreferences') {
      expect(getSettings()[key]).toBe(!on);
      const mock = getBindingMock('SetClientPreferences');
      expect(mock).toBeDefined();
      await waitFor(() => expect(mock!.mock.calls.length).toBeGreaterThan(0));
      const payload = JSON.parse(String(mock!.mock.calls.at(-1)![0]));
      expect(payload[key]).toBe(!on);
      expect(getBindingMock('SyncDeviceSettings')!.mock.calls).toHaveLength(0);
    } else {
      const mock = getBindingMock(method);
      expect(mock).toBeDefined();
      expect(mock!.mock.calls[0][0]).toEqual({ [key]: !on });
    }
  });

  it('renders keep-awake inert, saying why, off the host while the device keys stay live', async () => {
    // keepAwake* are host tier; lowPowerMode and streamingEnabled are not.
    setPageGrantsFromBootstrap(true);
    try {
      const { getByRole } = render(PerformanceSettings);
      const keepAwake = getByRole('switch', { name: 'Toggle Keep-Awake Screen' }) as HTMLButtonElement;
      expect(keepAwake.disabled).toBe(true);
      expect(keepAwake.title).toBe(HOST_TIER_REASON);
      const lowPower = getByRole('switch', { name: 'Toggle Low Power Mode' }) as HTMLButtonElement;
      expect(lowPower.disabled).toBe(false);
    } finally {
      setPageGrantsFromBootstrap(false);
    }
  });

  it('keeps keep-awake live for an attached computer off the host: presence is the server\'s call there', async () => {
    // The page knows whether it sits at its OWN backend; whether an attached
    // computer sees this connection as present (a loopback peer is the
    // host) is judged there per connection and carried in no snapshot, so
    // the control stays live and a refusal runs the passkey ceremony.
    const gpu = 'gpu-backend';
    stageBackend({ id: gpu, backendId: gpu, name: 'GPU' });
    applySettingsSnapshot(makeSettings(), gpu);
    setPageGrantsFromBootstrap(true);
    try {
      const { getByRole } = render(PerformanceSettingsOnComputer, { props: { backend: gpu } });
      const keepAwake = getByRole('switch', { name: 'Toggle Keep-Awake Screen' }) as HTMLButtonElement;
      expect(keepAwake.disabled).toBe(false);
      expect(keepAwake.title).toBe('');
    } finally {
      setPageGrantsFromBootstrap(false);
      resetStagedBackends();
    }
  });

  describe('WSL distro', () => {
    beforeEach(() => {
      resetWSLSectionCache();
      setBindingMock('IsWSL', async () => true);
      setBindingMock('ListWSLDistros', async () => [{ name: 'Ubuntu', default: true, version: 2, state: 'Running' }]);
      setBindingMock('GetWSLDistroPreference', async () => 'Ubuntu');
      // The vsync field beside it reads its own preference on WSL.
      setBindingMock('GetWebviewGPUVsyncDisabled', async () => false);
    });
    afterEach(() => resetWSLSectionCache());

    // The launcher's distro lives with the runtime settings, so a build
    // without remote access (which has no Access & network page) keeps it.
    it('offers the launcher distro on this computer', async () => {
      const view = render(PerformanceSettings);
      expect(await view.findByTestId('wsl-section-radiogroup')).toBeTruthy();
    });

    // Its RPCs are this computer's: another computer's page must not show
    // this machine's distros as if they were that computer's.
    it('leaves it off another computer\'s page', async () => {
      const gpu = 'gpu-backend';
      stageBackend({ id: gpu, backendId: gpu, name: 'GPU' });
      applySettingsSnapshot(makeSettings(), gpu);
      try {
        const view = render(PerformanceSettingsOnComputer, { props: { backend: gpu } });
        await waitFor(() => expect(view.getByRole('switch', { name: 'Toggle Streaming' })).toBeTruthy());
        expect(view.queryByTestId('wsl-section-loading')).toBeNull();
        expect(view.queryByTestId('wsl-section')).toBeNull();
        expect(getBindingMock('ListWSLDistros')).not.toHaveBeenCalled();
      } finally {
        resetStagedBackends();
      }
    });
  });
});
