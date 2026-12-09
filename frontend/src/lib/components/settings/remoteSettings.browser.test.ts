import { afterEach, beforeEach, expect, it } from 'vitest';
import { cleanup, render, fireEvent, waitFor } from '@testing-library/svelte';
import '../../../app.css';
import SettingsView from './SettingsView.svelte';
import SystemsSection from './SystemsSection.svelte';
import RemoteAccessSettings from './RemoteAccessSettings.svelte';
import { seedSettingsPages } from '../../../test/helpers/settingsPages';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { showSettingsRail } from '../../stores/settingsOverlay.svelte';

let host: HTMLDivElement;
beforeEach(async () => {
  setCompactLayoutForTest(true);
  await seedSettingsPages();
  host = document.createElement('div');
  host.style.cssText = 'width:360px;height:800px;background:var(--color-surface-0);color:var(--color-fg)';
  document.body.append(host);
});
afterEach(() => { cleanup(); host.remove(); setCompactLayoutForTest(false); });

it.each([360, 1280])('separates outgoing connections from incoming access at %ipx', async (width) => {
  host.style.width = `${width}px`;
  setCompactLayoutForTest(width < 600);
  showSettingsRail();
  const view = render(SettingsView, { target: host, props: { onClose() {} } });
  for (const name of ['Computers', 'Access & network']) {
    expect(view.getByRole('tab', { name }).getBoundingClientRect().width).toBeGreaterThan(100);
  }
  await fireEvent.click(view.getByRole('tab', { name: 'Computers' }));
  await waitFor(() => expect(view.getByText('Connect another computer')).toBeTruthy());
  expect(view.getByText('Agent remote access')).toBeTruthy();
  expect(view.queryByRole('button', { name: 'Allow a device to connect' })).toBeNull();
  if (width < 600) await fireEvent.click(view.getByRole('button', { name: 'All settings' }));
  await fireEvent.click(view.getByRole('tab', { name: 'Access & network' }));
  await waitFor(() => expect(view.getByRole('button', { name: 'Allow a device to connect' })).toBeTruthy());
  await waitFor(() => expect(view.getByText('Advanced network').closest('details')?.open).toBe(false));
  expect(host.scrollWidth).toBeLessThanOrEqual(width + 1);
});

it.each([320, 360, 412])('keeps connection setup and pairing inside %ipx', async (width) => {
  host.style.width = `${width}px`;
  host.style.padding = '16px';
  const connections = render(SystemsSection, { target: host });
  await waitFor(() => expect(connections.getByText('Connect another computer')).toBeTruthy());
  expect(host.scrollWidth).toBeLessThanOrEqual(width + 1);
  connections.unmount();
  const pairing = render(RemoteAccessSettings, { target: host });
  await waitFor(() => expect(pairing.getByText('Local network (LAN)')).toBeTruthy());
  await waitFor(() => expect((pairing.getByTestId('passkeys-disclosure') as HTMLDetailsElement).open).toBe(false));
  await waitFor(() => expect(pairing.getByTestId('network-advanced')).toBeTruthy());
  // Open every fold: what they hold must fit the phone too.
  for (const details of host.querySelectorAll('details')) details.open = true;
  await waitFor(() => expect(pairing.getByTestId('network-tailnet-control-url')).toBeVisible());
  expect(host.scrollWidth).toBeLessThanOrEqual(width + 1);
});
