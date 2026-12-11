// Settings → Devices → Access & network, as a page: one `access:admin`
// notice instead of one per section, the four sections in order, the
// computer named in its copy, and pairing able to turn the local network
// on through the page's one network owner.
import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { cleanup, fireEvent, render, waitFor, within } from '@testing-library/svelte';
import RemoteAccessSettings from './RemoteAccessSettings.svelte';
import ComputerSettingsPage from './ComputerSettingsPage.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { seedSettingsPages } from '../../../test/helpers/settingsPages';
import { pairViewOnly, resetToLocalPage, grantBackendScopes } from '../../../test/helpers/scopes';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { __setTransportHelloForTest } from '../../stores/transportStatus.svelte';
import { SCOPES } from '../../transport/scopes';
import { GetNetworkSettings } from '../../stores/bindings';
import { requestAddDeviceFlow } from '../../stores/addDevice.svelte';

beforeEach(async () => {
  resetToLocalPage();
  await seedSettingsPages();
});
afterEach(() => {
  cleanup();
  resetToLocalPage();
  resetStagedBackends();
  __setTransportHelloForTest(null);
});

describe('<RemoteAccessSettings>', () => {
  it('says once that this connection cannot manage access, and loads nothing it was not granted', async () => {
    await pairViewOnly();
    const network = setBindingMock('GetNetworkSettings', async () => { throw new Error('must not load'); });
    const overview = setBindingMock('GetAccessOverview', async () => { throw new Error('must not load'); });
    const view = render(RemoteAccessSettings);
    expect(view.getAllByTestId('access-admin-gate')).toHaveLength(1);
    // The page's computer has no name here: the copy reads "this computer"
    // mid-sentence, never "This computer".
    expect(view.getByTestId('access-admin-gate').textContent?.trim()).toBe('This connection cannot manage this computer’s networks or devices. Connect with full access to change them.');
    expect(view.queryByTestId('network-networks')).toBeNull();
    expect(view.queryByTestId('devices-with-access')).toBeNull();
    expect(view.queryByTestId('network-advanced')).toBeNull();
    await Promise.resolve();
    expect(network).not.toHaveBeenCalled();
    expect(overview).not.toHaveBeenCalled();
  });

  // Computers' Add device sent a phone here, but this connection cannot
  // pair one: the request ends with this visit and opens nothing later.
  it('drops a phone Computers sent here when the page cannot pair, and opens nothing on the next visit', async () => {
    await pairViewOnly();
    requestAddDeviceFlow('phone');
    const refused = render(RemoteAccessSettings);
    expect(refused.getByTestId('access-admin-gate')).toBeTruthy();
    expect(refused.queryByRole('dialog')).toBeNull();
    refused.unmount();

    resetToLocalPage();
    const granted = render(RemoteAccessSettings);
    await waitFor(() => expect(granted.getByTestId('devices-with-access')).toBeTruthy());
    expect(granted.queryByRole('dialog')).toBeNull();
  });

  it('opens pairing for the device Computers sent here', async () => {
    requestAddDeviceFlow('computer');
    const view = render(RemoteAccessSettings);
    const dialog = within(await view.findByRole('dialog', { name: 'Allow a device to connect' }));
    expect(dialog.getByRole('button', { name: /Another computer/ })).toBeInTheDocument();
    expect(dialog.queryByRole('button', { name: /Phone or tablet/ })).toBeNull();
  });

  it('orders Networks, Devices with access, Security, then Advanced network', async () => {
    const view = render(RemoteAccessSettings);
    const order = ['network-networks', 'devices-with-access', 'security-section', 'network-advanced'];
    await waitFor(() => { for (const id of order) expect(view.getByTestId(id)).toBeTruthy(); });
    const nodes = order.map((id) => view.getByTestId(id));
    for (let i = 1; i < nodes.length; i += 1) {
      expect(nodes[i - 1]!.compareDocumentPosition(nodes[i]!) & Node.DOCUMENT_POSITION_FOLLOWING, order[i]).toBeTruthy();
    }
    expect(view.queryByTestId('access-admin-gate')).toBeNull();
    expect(view.getByTestId('network-networks').textContent).toContain('How your devices reach this computer');
  });

  // Viewing another computer's access, the copy names it rather than
  // "this computer", which would read as the machine in front of you.
  it('names the computer it configures when that is not this one', async () => {
    stageBackend({ id: 'laptop', backendId: 'laptop-id', name: 'Laptop' });
    await grantBackendScopes('laptop', SCOPES);
    const view = render(ComputerSettingsPage, { backend: 'laptop', Page: RemoteAccessSettings, needsComputer: false });
    await waitFor(() => expect(view.getByTestId('network-networks').textContent).toContain('How your devices reach Laptop'));
    expect(view.getByTestId('devices-with-access').textContent).toContain('Devices allowed to use Laptop');
  });

  it('turns the local network on from pairing, and the page shows it on', async () => {
    __setTransportHelloForTest({
      backendId: 'mac', backendName: 'Mac', capabilities: ['pairing.networks.v1'], protocolVersion: PROTOCOL_VERSION,
      serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
    });
    let bindAll = false;
    const base = await GetNetworkSettings();
    setBindingMock('ListOwnDevices', async () => ({ canEnroll: true, devices: [] }));
    setBindingMock('GetNetworkSettings', async () => ({ ...base, bindAll }));
    const write = setBindingMock('SetNetworkSettings', async (req: { bindAll: boolean }) => {
      bindAll = req.bindAll;
      return { ...base, bindAll };
    });
    const view = render(RemoteAccessSettings);
    const lan = await view.findByRole('switch', { name: 'Toggle remote access' });
    await waitFor(() => expect((lan as HTMLButtonElement).disabled).toBe(false));
    expect(lan.getAttribute('aria-checked')).toBe('false');
    await fireEvent.click(view.getByRole('button', { name: 'Allow a device to connect' }));
    await fireEvent.click(within(await view.findByTestId('add-device-sheet')).getByRole('button', { name: /^Phone or tablet/ }));
    const dialog = await view.findByRole('dialog', { name: 'Allow a device to connect' });
    await fireEvent.click(await within(dialog).findByRole('button', { name: 'Turn on local network' }));
    await waitFor(() => expect(write).toHaveBeenCalledOnce());
    expect((write.mock.calls[0]![0] as { bindAll: boolean }).bindAll).toBe(true);
    await waitFor(() => expect(view.getByRole('switch', { name: 'Toggle remote access' }).getAttribute('aria-checked')).toBe('true'));
    await within(dialog).findByText(/Connect the other device to the same local network/);
  });
});
