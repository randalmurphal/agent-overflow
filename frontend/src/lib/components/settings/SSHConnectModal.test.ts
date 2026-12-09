import { beforeEach, afterEach, expect, it, vi } from 'vitest';
import { render, fireEvent, waitFor, cleanup, screen } from '@testing-library/svelte';
import SSHConnectModal from './SSHConnectModal.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { resetToLocalPage } from '../../../test/helpers/scopes';
import { computerSSH, SSH_SETUP_POLL_MS } from '../../stores/computerSSH.svelte';
import { methodNotFound } from '../../../test/helpers/olderComputer';

beforeEach(() => {
  resetToLocalPage();
  setBindingMock('CancelSSHConnection', async () => {});
});
afterEach(cleanup);

const ready = {
  target: 'gpu', os: 'linux', arch: 'x86_64', wsl: false, path: '/home/u/.local/bin/agent-overflow',
  executable: 'ready', service: 'running', backend: true, route: 'lan', url: 'http://192.0.2.4:8123/',
  https: false, tailnet: false, linger: 'disabled', install: {},
};
const running = { id: 'setup', target: 'gpu', state: 'connecting', step: 'pairing' };

async function review(probe: Record<string, unknown> = ready) {
  const probeMock = setBindingMock('ProbeSSHHost', async () => probe);
  const view = render(SSHConnectModal, { onClose: vi.fn() });
  await fireEvent.input(view.getByLabelText('SSH host'), { target: { value: 'gpu' } });
  await fireEvent.click(view.getByText('Continue'));
  await view.findByTestId('ssh-review');
  expect(probeMock).toHaveBeenCalledWith({ target: 'gpu', binary: 'agent-overflow' });
  return view;
}

it('checks the host before changing anything and starts only on consent', async () => {
  const start = setBindingMock('StartSSHConnection', async () => running);
  setBindingMock('GetSSHConnection', async () => ({ ...running, state: 'connected', computerId: 'gpu-id', binary: 'agent-overflow' }));
  const view = await review();
  expect(view.getByText('Its local network (unencrypted HTTP)')).toBeTruthy();
  expect(start).not.toHaveBeenCalled();
  // The network choices are on the review itself, not behind a disclosure.
  const tailnet = view.getByLabelText(/Join Tailscale/) as HTMLInputElement;
  expect(tailnet.checked).toBe(false);
  expect(tailnet.closest('details')).toBeNull();
  await fireEvent.click(tailnet);
  // Lingering is known off, so keeping it running is on until unticked.
  const linger = view.getByLabelText(/Keep it running after I log out/) as HTMLInputElement;
  expect(linger.checked).toBe(true);
  // A double click starts one setup.
  const consent = view.getByText('Set up and connect');
  await fireEvent.click(consent);
  await fireEvent.click(consent);
  await waitFor(() => expect(start).toHaveBeenCalledWith({
    target: 'gpu', binary: 'agent-overflow', installBinary: false, installService: false, enableLinger: true, lan: false, tailnet: true,
  }));
  await view.findByText(/Connected to gpu/);
  expect(start).toHaveBeenCalledOnce();
  expect(computerSSH('gpu-id')).toEqual({ target: 'gpu', binary: 'agent-overflow' });
  // An authenticated setup never shows a number to compare.
  expect(view.queryByLabelText('SSH verification number')).toBeNull();
});

it('offers the verified install on a Linux host with nothing installed', async () => {
  const start = setBindingMock('StartSSHConnection', async () => running);
  setBindingMock('GetSSHConnection', async () => running);
  const view = await review({ ...ready, executable: 'missing', path: '', backend: false, service: 'unknown', route: '', install: { version: 'v1.2.3' } });
  // Mandatory steps are a plan, not checkboxes; a host not yet running is
  // not refused for having no route.
  const plan = view.getByTestId('ssh-plan');
  expect(plan.textContent).toContain('Install Agent Overflow v1.2.3 (headless)');
  expect(plan.textContent).toContain('Install its background service');
  expect(plan.querySelector('input')).toBeNull();
  expect(view.queryByRole('alert')).toBeNull();
  expect(view.getByTestId('ssh-route-hint')).toBeTruthy();
  await fireEvent.click(view.getByText('Set up and connect'));
  await waitFor(() => expect(start).toHaveBeenCalledWith(expect.objectContaining({ installBinary: true, installService: true, lan: false })));
});

it('shows instructions instead of installing where setup cannot', async () => {
  const start = setBindingMock('StartSSHConnection', async () => running);
  const view = await review({ ...ready, os: 'darwin', arch: 'arm64', executable: 'missing', backend: false, route: '', install: { manual: 'Install Agent Overflow on this Mac from its release page.' } });
  expect(view.getByRole('alert').textContent).toContain('release page');
  expect((view.getByText('Set up and connect') as HTMLButtonElement).closest('button')?.disabled).toBe(true);
  expect(start).not.toHaveBeenCalled();
  cleanup();
  const loader = await review({ ...ready, executable: 'loader_error', detail: 'libgtk-3.so.0: cannot open', backend: false,
    install: { manual: 'Install the headless build on gpu by running this there, then check again: curl -fsSL … | sh -s -- --headless' } });
  expect(loader.getByRole('alert').textContent).toContain('sh -s -- --headless');
});

it('asks the person to compare only when the endpoint is unencrypted', async () => {
  setBindingMock('StartSSHConnection', async () => running);
  let state = { ...running, state: 'verification', verificationNumber: '123456', notices: ['gpu offered an unencrypted address'] };
  setBindingMock('GetSSHConnection', async () => state);
  const confirm = setBindingMock('ConfirmSSHConnection', async () => {
    state = { ...running, state: 'confirming', step: 'activating', verificationNumber: '', notices: [] };
  });
  const view = await review();
  await fireEvent.click(view.getByText('Set up and connect'));
  // A headless host has no screen to compare: the dialog says what the
  // missing encryption means instead of asking for a comparison.
  const unverified = await view.findByTestId('ssh-unverified');
  expect(unverified.textContent).toContain('not encrypted');
  expect(unverified.textContent).toContain('cancel and turn on its tailnet');
  expect(view.getByLabelText('SSH verification number').textContent).toBe('123456');
  await fireEvent.click(view.getByText('Connect anyway'));
  // The number is the backend's own: the dialog sends only the setup id.
  await waitFor(() => expect(confirm).toHaveBeenCalledWith('setup'));
  await view.findByText(/finishing the connection/);
  expect(view.getByText('Close')).toBeTruthy();
});

it('cancels a setup that has not sent its confirmation when the dialog closes', async () => {
  setBindingMock('StartSSHConnection', async () => running);
  setBindingMock('GetSSHConnection', async () => running);
  const cancel = setBindingMock('CancelSSHConnection', async () => {});
  const view = await review();
  await fireEvent.click(view.getByText('Set up and connect'));
  await view.findByText(/Setting up gpu: pairing/);
  await fireEvent.click(view.getByText('Cancel'));
  await waitFor(() => expect(cancel).toHaveBeenCalledWith('setup'));
});

it('leaves a sent confirmation to the backend when the dialog closes', async () => {
  setBindingMock('StartSSHConnection', async () => running);
  setBindingMock('GetSSHConnection', async () => ({ ...running, state: 'confirming', step: 'activating' }));
  const cancel = setBindingMock('CancelSSHConnection', async () => {});
  const view = await review();
  await fireEvent.click(view.getByText('Set up and connect'));
  await view.findByText(/finishing the connection/);
  await fireEvent.click(view.getByText('Close'));
  view.unmount();
  await Promise.resolve();
  expect(cancel).not.toHaveBeenCalled();
});

it('cancels a setup whose start reply arrives after the dialog closes', async () => {
  let reply!: (value: typeof running) => void;
  setBindingMock('StartSSHConnection', () => new Promise<typeof running>((resolve) => { reply = resolve; }));
  const cancel = setBindingMock('CancelSSHConnection', async () => {});
  const view = await review();
  await fireEvent.click(view.getByText('Set up and connect'));
  view.unmount();
  reply(running);
  await waitFor(() => expect(cancel).toHaveBeenCalledWith('setup'));
});

it('shows the tailnet sign-in link and a failed setup with a retry', async () => {
  setBindingMock('StartSSHConnection', async () => running);
  let state: Record<string, unknown> = { ...running, step: 'tailnet-sign-in', signInUrl: 'https://login.example.test/a/1' };
  setBindingMock('GetSSHConnection', async () => state);
  const view = await review();
  await fireEvent.click(view.getByText('Set up and connect'));
  const signIn = await view.findByTestId('ssh-tailnet-sign-in');
  expect(signIn.querySelector('a')?.getAttribute('href')).toBe('https://login.example.test/a/1');
  expect(signIn.textContent).toContain('Copy');
  expect(view.getByRole('status').textContent).toBe('Setting up gpu: waiting for your tailnet approval…');
  state = { ...running, state: 'error', error: 'gpu did not join your tailnet before setup timed out' };
  expect((await view.findByRole('alert')).textContent).toContain('did not join');
  expect(view.getByText('Check again')).toBeTruthy();
});

it('keeps a failed check on the host form', async () => {
  setBindingMock('ProbeSSHHost', async () => { throw new Error('check gpu: Host key verification failed.'); });
  const view = render(SSHConnectModal, { onClose: vi.fn() });
  await fireEvent.input(view.getByLabelText('SSH host'), { target: { value: 'gpu' } });
  await fireEvent.click(view.getByText('Continue'));
  expect((await view.findByRole('alert')).textContent).toContain('Host key verification failed');
  expect(view.getByText('Try again')).toBeTruthy();
});

it('requires a route only when a running host answers itself alone', async () => {
  setBindingMock('StartSSHConnection', async () => running);
  setBindingMock('GetSSHConnection', async () => running);
  const local = await review({ ...ready, route: 'local' });
  expect(local.getByRole('alert').textContent).toContain('only from itself');
  await fireEvent.click(local.getByLabelText(/Pair over its local network/));
  expect(local.queryByRole('alert')).toBeNull();
  cleanup();
  // A host already on a tailnet still offers its local network, for a
  // computer that is not on that tailnet.
  const onTailnet = await review({ ...ready, route: 'tailnet', tailnet: true });
  expect(onTailnet.queryByLabelText(/Join Tailscale/)).toBeNull();
  expect(onTailnet.getByLabelText(/Pair over its local network/)).toBeTruthy();
  cleanup();
  // Already reachable on its local network: that choice would change nothing.
  const onLAN = await review();
  expect(onLAN.queryByLabelText(/Pair over its local network/)).toBeNull();
});

// A host answering only itself, with its tailnet ready, opens on that route
// rather than on the blocker; the person can still change it.
it('chooses a ready tailnet for a host that answers itself alone, and sends it', async () => {
  const start = setBindingMock('StartSSHConnection', async () => running);
  setBindingMock('GetSSHConnection', async () => running);
  const view = await review({ ...ready, route: 'local', tailnet: true });
  expect(view.queryByRole('alert')).toBeNull();
  expect((view.getByLabelText(/Join Tailscale/) as HTMLInputElement).checked).toBe(true);
  expect((view.getByLabelText(/Pair over its local network/) as HTMLInputElement).checked).toBe(false);
  await fireEvent.click(view.getByText('Set up and connect'));
  await waitFor(() => expect(start).toHaveBeenCalledWith(expect.objectContaining({ tailnet: true, lan: false })));
  cleanup();
  // Without a tailnet there is no ready route to choose: the person picks.
  const bare = await review({ ...ready, route: 'local', tailnet: false });
  expect(bare.getByRole('alert').textContent).toContain('only from itself');
  expect((bare.getByLabelText(/Join Tailscale/) as HTMLInputElement).checked).toBe(false);
});

it('hides lingering it cannot read and names a service that does not answer', async () => {
  const unknown = await review({ ...ready, linger: 'unknown' });
  expect(unknown.queryByLabelText(/Keep it running after I log out/)).toBeNull();
  cleanup();
  const stuck = await review({ ...ready, backend: false, service: 'running', route: '' });
  expect(stuck.getByRole('alert').textContent).toContain('agent-overflow service stop');
  cleanup();
  const mac = await review({ ...ready, os: 'darwin', arch: 'arm64', linger: 'unknown' });
  expect(mac.getByTestId('ssh-lifetime').textContent).toContain('logged in on gpu');
  cleanup();
  const app = await review({ ...ready, service: 'not_installed' });
  expect(app.getByTestId('ssh-lifetime').textContent).toBe('Runs only while the app is open on gpu.');
});

it('surfaces a progress read that keeps failing, and retries it', async () => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  try {
    setBindingMock('StartSSHConnection', async () => running);
    const read = setBindingMock('GetSSHConnection', async () => { throw new Error('the connection closed'); });
    const view = await review();
    await fireEvent.click(view.getByText('Set up and connect'));
    for (let i = 1; i <= 6; i++) await vi.advanceTimersByTimeAsync(SSH_SETUP_POLL_MS * i);
    expect((await view.findByText(/Could not read the setup’s progress/)).textContent).toContain('the connection closed');
    read.mockResolvedValue({ ...running, state: 'connected', computerId: 'gpu-id', binary: 'agent-overflow' });
    await fireEvent.click(view.getByText('Retry'));
    await view.findByText(/Connected to gpu/);
  } finally {
    vi.useRealTimers();
  }
});

function aliasChips(): string[] {
  const group = screen.queryByRole('group', { name: 'From your SSH config' });
  return group ? [...group.querySelectorAll('button')].map((chip) => chip.textContent?.trim() ?? '') : [];
}

it('fills the host from an SSH config alias without checking it', async () => {
  const list = setBindingMock('ListSSHConfigHosts', async () => ['gpu', 'gpu-old', 'db', 'user@box']);
  const probe = setBindingMock('ProbeSSHHost', async () => ready);
  const view = render(SSHConnectModal, { onClose: vi.fn() });
  await waitFor(() => expect(aliasChips()).toEqual(['gpu', 'gpu-old', 'db', 'user@box']));
  expect(list).toHaveBeenCalledOnce();
  const field = view.getByLabelText('SSH host') as HTMLInputElement;
  // Typing narrows the aliases; one that matches nothing hides the list.
  await fireEvent.input(field, { target: { value: 'GP' } });
  expect(aliasChips()).toEqual(['gpu', 'gpu-old']);
  await fireEvent.input(field, { target: { value: 'nothing-like-it' } });
  expect(view.queryByTestId('ssh-config-hosts')).toBeNull();
  await fireEvent.input(field, { target: { value: '' } });
  // A click fills the field and leaves it focused; checking stays the person's.
  const chip = view.getByRole('button', { name: 'db' });
  expect(chip.getAttribute('type')).toBe('button');
  await fireEvent.click(chip);
  expect(field.value).toBe('db');
  expect(document.activeElement).toBe(field);
  expect(view.getByRole('button', { name: 'db' }).getAttribute('aria-pressed')).toBe('true');
  // A picked alias leaves every alias offered, so another is one click away.
  expect(aliasChips()).toEqual(['gpu', 'gpu-old', 'db', 'user@box']);
  await fireEvent.click(view.getByRole('button', { name: 'gpu' }));
  expect(field.value).toBe('gpu');
  expect(view.getByRole('button', { name: 'gpu' }).getAttribute('aria-pressed')).toBe('true');
  expect(view.getByRole('button', { name: 'db' }).getAttribute('aria-pressed')).toBe('false');
  // Typed in full, in any case, an alias is a pick too.
  await fireEvent.input(field, { target: { value: 'DB' } });
  expect(aliasChips()).toEqual(['gpu', 'gpu-old', 'db', 'user@box']);
  await fireEvent.click(view.getByRole('button', { name: 'db' }));
  await Promise.resolve();
  expect(probe).not.toHaveBeenCalled();
  expect(view.queryByTestId('ssh-review')).toBeNull();
  await fireEvent.click(view.getByText('Continue'));
  await view.findByTestId('ssh-review');
  expect(probe).toHaveBeenCalledWith({ target: 'db', binary: 'agent-overflow' });
  // Back on the form, the aliases are still there without another read.
  await fireEvent.click(view.getByText('Back'));
  expect(aliasChips()).toEqual(['gpu', 'gpu-old', 'db', 'user@box']);
  expect(list).toHaveBeenCalledOnce();
});

it('offers no aliases on a computer without them, and typing still works', async () => {
  setBindingMock('ListSSHConfigHosts', async () => { throw methodNotFound(); });
  const probe = setBindingMock('ProbeSSHHost', async () => ready);
  const view = render(SSHConnectModal, { onClose: vi.fn() });
  await fireEvent.input(view.getByLabelText('SSH host'), { target: { value: 'gpu' } });
  await fireEvent.click(view.getByText('Continue'));
  await view.findByTestId('ssh-review');
  expect(probe).toHaveBeenCalledWith({ target: 'gpu', binary: 'agent-overflow' });
  await fireEvent.click(view.getByText('Back'));
  expect(view.queryByTestId('ssh-config-hosts')).toBeNull();
  expect(view.queryByTestId('ssh-config-hosts-error')).toBeNull();
  expect(view.queryByRole('alert')).toBeNull();
});

it('says quietly when the SSH config cannot be read', async () => {
  setBindingMock('ListSSHConfigHosts', async () => { throw new Error('read the SSH configuration /home/u/.ssh/config: permission denied'); });
  const view = render(SSHConnectModal, { onClose: vi.fn() });
  expect((await view.findByTestId('ssh-config-hosts-error')).textContent).toContain('permission denied');
  // A note beside the field, not an alert, and the form still checks a host.
  expect(view.queryByRole('alert')).toBeNull();
  await fireEvent.input(view.getByLabelText('SSH host'), { target: { value: 'gpu' } });
  expect((view.getByText('Continue').closest('button') as HTMLButtonElement).disabled).toBe(false);
});
