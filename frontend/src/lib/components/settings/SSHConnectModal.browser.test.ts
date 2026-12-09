import { afterEach, expect, it } from 'vitest';
import { page, userEvent } from 'vitest/browser';
import { cleanup, fireEvent, render, waitFor } from '@testing-library/svelte';
import '../../../app.css';
import SSHConnectModal from './SSHConnectModal.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';

afterEach(cleanup);

// The review carries the most text the dialog shows: a long resolved path,
// every setup choice and the consent button. It stays inside a phone's width.
it.each([360, 1280])('keeps the SSH review and its consent reachable at %ipx', async (width) => {
  await page.viewport(width, 800);
  setBindingMock('ProbeSSHHost', async () => ({
    target: 'gpu-workstation.example.internal', os: 'linux', arch: 'x86_64', wsl: false,
    path: '/home/a-rather-long-user-name/.local/share/agent-overflow/versions/0.0.22/bin/agent-overflow',
    executable: 'ready', service: 'not_installed', backend: false, route: '', https: false, tailnet: false,
    linger: 'disabled', install: {},
  }));
  const view = render(SSHConnectModal, { onClose: () => {} });
  await fireEvent.input(view.getByLabelText('SSH host'), { target: { value: 'gpu-workstation.example.internal' } });
  await fireEvent.click(view.getByText('Continue'));
  const review = await view.findByTestId('ssh-review');
  await fireEvent.click(view.getByLabelText(/Join my tailnet/));
  const consent = view.getByRole('button', { name: 'Set up and connect' });
  await waitFor(() => {
    expect(review.scrollWidth).toBeLessThanOrEqual(review.clientWidth);
    for (const element of [consent, view.getByLabelText(/Keep it running after I log out/), view.getByLabelText(/Pair over its local network/), view.getByTestId('ssh-plan')]) {
      const rect = element.getBoundingClientRect();
      expect(rect.width).toBeGreaterThan(0);
      expect(rect.left).toBeGreaterThanOrEqual(0);
      expect(rect.right).toBeLessThanOrEqual(width);
    }
    expect((consent as HTMLButtonElement).disabled).toBe(false);
  });
});

// Many aliases, one at the longest a target can be: the list stays inside
// a phone's width, scrolls instead of pushing the form down, and a pick
// leaves the field focused for Continue.
it.each([360, 1280])('keeps a long SSH config alias list bounded at %ipx', async (width) => {
  await page.viewport(width, 800);
  const longest = 'a'.repeat(255);
  const aliases = [longest, ...Array.from({ length: 80 }, (_, i) => `host-${i}.example.internal`)];
  setBindingMock('ListSSHConfigHosts', async () => aliases);
  const probe = setBindingMock('ProbeSSHHost', async () => { throw new Error('not checked'); });
  const view = render(SSHConnectModal, { onClose: () => {} });
  const list = await view.findByRole('group', { name: 'From your SSH config' });
  const field = view.getByLabelText('SSH host') as HTMLInputElement;
  await waitFor(() => {
    expect(list.scrollWidth).toBeLessThanOrEqual(list.clientWidth);
    expect(list.scrollHeight).toBeGreaterThan(list.clientHeight);
    expect(list.clientHeight).toBeLessThanOrEqual(100);
    const rect = list.getBoundingClientRect();
    expect(rect.left).toBeGreaterThanOrEqual(0);
    expect(rect.right).toBeLessThanOrEqual(width);
    const continueButton = view.getByRole('button', { name: 'Continue' }).getBoundingClientRect();
    expect(continueButton.bottom).toBeLessThanOrEqual(800);
  });
  await userEvent.click(view.getByRole('button', { name: longest }));
  expect(field.value).toBe(longest);
  expect(document.activeElement).toBe(field);
  expect(probe).not.toHaveBeenCalled();
});

// A tap on a phone fills the field without focusing it, so the on-screen
// keyboard does not open over the list.
it('leaves the keyboard down when an alias is tapped in the compact layout', async () => {
  await page.viewport(360, 800);
  setCompactLayoutForTest(true);
  try {
    setBindingMock('ListSSHConfigHosts', async () => ['gpu', 'db']);
    const view = render(SSHConnectModal, { onClose: () => {} });
    const field = view.getByLabelText('SSH host') as HTMLInputElement;
    await userEvent.click(await view.findByRole('button', { name: 'db' }));
    expect(field.value).toBe('db');
    expect(document.activeElement).not.toBe(field);
  } finally {
    setCompactLayoutForTest(false);
  }
});

// A keyboard-focused chip at the list's edge shows its whole focus ring.
it('keeps a focused alias chip’s ring inside the scrolling list', async () => {
  await page.viewport(1280, 800);
  setBindingMock('ListSSHConfigHosts', async () => ['gpu', 'db']);
  const view = render(SSHConnectModal, { onClose: () => {} });
  const list = await view.findByRole('group', { name: 'From your SSH config' });
  const chip = view.getByRole('button', { name: 'gpu' });
  const listBox = list.getBoundingClientRect();
  const chipBox = chip.getBoundingClientRect();
  // The ring is 2px outside the chip; the list's padding holds it.
  const style = getComputedStyle(list);
  expect(chipBox.left - listBox.left).toBeGreaterThanOrEqual(2);
  expect(chipBox.top - listBox.top).toBeGreaterThanOrEqual(2);
  expect(style.overflowY).toBe('auto');
});
