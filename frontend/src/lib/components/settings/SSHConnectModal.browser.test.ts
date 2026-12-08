import { afterEach, expect, it } from 'vitest';
import { page } from 'vitest/browser';
import { cleanup, fireEvent, render, waitFor } from '@testing-library/svelte';
import '../../../app.css';
import SSHConnectModal from './SSHConnectModal.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';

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
