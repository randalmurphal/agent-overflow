import { describe, expect, it, beforeEach, afterEach, vi } from 'vitest';
import { cleanup, render, fireEvent, waitFor } from '@testing-library/svelte';
import NetworkSection from './NetworkSection.svelte';
import { setBindingMock, resetBindingMocks } from '../../../test/mocks/bindings-app';
import { setRunMode, resetRunMode } from '../../../test/runMode';
import { pairViewOnly, pairWithScopes, resetToLocalPage } from '../../../test/helpers/scopes';
import { SCOPES } from '../../transport/scopes';
import { getToasts } from '../../stores/toast.svelte';

/** A device paired with full access holds every grantable scope — not `host`. */
function pairFullAccess(): Promise<void> {
  return pairWithScopes(SCOPES);
}

interface MockTLSStatus {
  serving: string;
  notAfter: number;
  renewing: boolean;
  lastError: string;
  selfSignedFingerprint: string;
}

interface MockTailnetStatus {
  running: boolean;
  state: string;
  authUrl: string;
  dnsName: string;
  ips: string[];
  url: string;
  https: boolean;
  hasState: boolean;
  lastError: string;
}

interface MockNetworkSettings {
  bindAll: boolean;
  canonicalDomain: string;
  acmeDnsHook: string[];
  externalCertFile: string;
  externalKeyFile: string;
  tailnetEnabled: boolean;
  tailnetControlUrl: string;
  tls: MockTLSStatus;
  tailnet: MockTailnetStatus;
  url: string;
  token: string;
  insecure?: boolean;
  lan?: { addresses: string[]; error: string };
}

function tailnetStatus(overrides: Partial<MockTailnetStatus> = {}): MockTailnetStatus {
  return {
    running: false,
    state: '',
    authUrl: '',
    dnsName: '',
    ips: [],
    url: '',
    https: false,
    hasState: false,
    lastError: '',
    ...overrides,
  };
}

function tlsStatus(overrides: Partial<MockTLSStatus> = {}): MockTLSStatus {
  return {
    serving: 'self-signed',
    notAfter: 0,
    renewing: false,
    lastError: '',
    selfSignedFingerprint: '',
    ...overrides,
  };
}

function networkSettings(overrides: Partial<MockNetworkSettings> = {}): MockNetworkSettings {
  return {
    bindAll: false,
    canonicalDomain: '',
    acmeDnsHook: [],
    externalCertFile: '',
    externalKeyFile: '',
    tailnetEnabled: false,
    tailnetControlUrl: '',
    tls: tlsStatus(),
    tailnet: tailnetStatus(),
    url: 'http://127.0.0.1:54321/?t=test-token',
    token: 'test-token',
    insecure: false,
    ...overrides,
  };
}

describe('<NetworkSection>', () => {
  beforeEach(() => {
    resetRunMode();
    resetToLocalPage();
    vi.useRealTimers();
  });

  afterEach(() => {
    // Unmount FIRST. A paired session outlives the global setup's locality
    // pin and WINS over it, so a case that staged one owes every later case
    // the owner's own screen back — but flipping the grant set under a
    // still-mounted section would re-run its load against binding mocks
    // that are already gone.
    cleanup();
    resetRunMode();
    resetToLocalPage();
    vi.useRealTimers();
    delete (navigator as { clipboard?: unknown }).clipboard;
  });

  it('refreshes the tailnet certificate status after returning from its admin panel', async () => {
    let https = false;
    setBindingMock('GetNetworkSettings', async () => networkSettings({
      tailnetEnabled: true,
      tailnet: tailnetStatus({ running: true, state: 'Running', dnsName: 'ao.test.ts.net', https }),
    }));
    const { findByTestId } = render(NetworkSection);
    const status = await findByTestId('network-tailnet-status');
    await waitFor(() => expect(status.textContent).toContain('turn HTTPS on'));
    https = true;
    window.dispatchEvent(new Event('focus'));
    await waitFor(() => expect(status.textContent).toContain('over HTTPS'));
  });

  it('refreshes a Windows LAN forwarding error until it clears, without polling after the page closes', async () => {
    vi.useFakeTimers();
    let error = 'Windows LAN forwarding is not ready.';
    const get = setBindingMock('GetNetworkSettings', async () => networkSettings({ bindAll: true, lan: { addresses: [], error } }));
    const view = render(NetworkSection);
    await vi.waitFor(() => expect(view.getByRole('alert')).toHaveTextContent(error));
    error = '';
    await vi.advanceTimersByTimeAsync(3_000);
    expect(view.queryByRole('alert')).toBeNull();
    expect(get).toHaveBeenCalledTimes(2);
    view.unmount();
    await vi.advanceTimersByTimeAsync(6_000);
    expect(get).toHaveBeenCalledTimes(2);
  });

  it('retries an initial read and keeps repeated offline poll failures in one inline state without toasts', async () => {
    vi.useFakeTimers();
    const previousToasts = new Set(getToasts().map(toast => toast.id));
    const ready = networkSettings({ bindAll: true, lan: { addresses: ['192.168.1.20'], error: '' } });
    const get = setBindingMock('GetNetworkSettings', async () => { throw new Error('offline'); });
    const view = render(NetworkSection);
    await vi.waitFor(() => expect(view.getByRole('alert')).toHaveTextContent('offline'));
    get.mockResolvedValue(ready);
    await fireEvent.click(view.getByRole('button', { name: 'Retry' }));
    await vi.waitFor(() => expect(view.queryByRole('alert')).toBeNull());
    get.mockRejectedValue(new Error('disconnected'));
    for (let poll = 0; poll < 2; poll++) {
      await vi.advanceTimersByTimeAsync(3_000);
      expect(view.getAllByRole('alert')).toHaveLength(1);
      expect(view.getByRole('alert')).toHaveTextContent('disconnected');
      expect(getToasts().filter(toast => !previousToasts.has(toast.id))).toEqual([]);
    }
    get.mockResolvedValue(ready);
    await vi.advanceTimersByTimeAsync(3_000);
    expect(get).toHaveBeenCalledTimes(5);
    expect(view.queryByRole('alert')).toBeNull();
    expect(getToasts().filter(toast => !previousToasts.has(toast.id))).toEqual([]);
  });

  it('does not let a pending LAN status poll overwrite a newer network edit', async () => {
    vi.useFakeTimers();
    const before = networkSettings({ bindAll: true, lan: { addresses: [], error: 'Waiting for Windows' } });
    const get = setBindingMock('GetNetworkSettings', async () => before);
    setBindingMock('SetNetworkSettings', async () => networkSettings({ bindAll: false }));
    const view = render(NetworkSection);
    await vi.waitFor(() => expect(view.getByRole('alert')).toBeTruthy());
    let resolve!: (value: MockNetworkSettings) => void;
    get.mockImplementationOnce(() => new Promise<MockNetworkSettings>(done => { resolve = done; }));
    await vi.advanceTimersByTimeAsync(3_000);
    const toggle = view.getByRole('switch', { name: 'Toggle remote access' });
    await fireEvent.click(toggle);
    await vi.waitFor(() => expect(toggle).toHaveAttribute('aria-checked', 'false'));
    resolve(before);
    await vi.advanceTimersByTimeAsync(6_000);
    expect(toggle).toHaveAttribute('aria-checked', 'false');
    expect(view.queryByRole('alert')).toBeNull();
    expect(get).toHaveBeenCalledTimes(2);
  });

  it('names the local network command when this connection cannot confirm a network change', async () => {
    setBindingMock('GetNetworkSettings', async () => networkSettings({ token: '' }));
    const host = render(NetworkSection);
    await host.findByRole('switch', { name: 'Toggle remote access' });
    expect(host.queryByTestId('network-console-command')).toBeNull();
    cleanup();

    await pairFullAccess();
    const remote = render(NetworkSection);
    const hint = await remote.findByTestId('network-console-command');
    expect(hint.textContent).toContain('agent-overflow network tailnet enable');
    // The settings still load and edit through the grant the device holds.
    await remote.findByRole('switch', { name: 'Toggle remote access' });
  });

  it('reflects the bind-all preference loaded from the backend', async () => {
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({ bindAll: true, url: 'http://192.168.1.10:54321/' }),
    );
    const { findByRole, findByLabelText } = render(NetworkSection);
    const url = await findByLabelText('Application URL');
    expect((url as HTMLInputElement).value).toBe('http://192.168.1.10:54321/');

    const toggle = await findByRole('switch', { name: 'Toggle remote access' });
    await waitFor(() => {
      expect(toggle.getAttribute('aria-checked')).toBe('true');
    });
  });

  it('says what the share URL actually carries when shared, and shows an empty state when not shared', async () => {
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({ bindAll: true, url: 'http://192.168.1.10:54321/' }),
    );
    const shared = render(NetworkSection);
    await shared.findByText(/New devices still need pairing approval/i);
    shared.unmount();

    resetBindingMocks();
    setBindingMock('GetNetworkSettings', async () => networkSettings({ bindAll: false, url: '' }));
    const localOnly = render(NetworkSection);
    await localOnly.findByTestId('share-url-empty');
    expect(localOnly.queryByLabelText('Application URL')).toBeNull();
    localOnly.unmount();
  });

  it('reverts the toggle and surfaces an error when SetNetworkSettings fails', async () => {
    setBindingMock('GetNetworkSettings', async () => networkSettings({ bindAll: false, url: '' }));
    const setMock = setBindingMock('SetNetworkSettings', async () => {
      throw new Error('rebind failed');
    });

    const { findByRole, findByTestId } = render(NetworkSection);
    await findByTestId('share-url-empty');
    const toggle = await findByRole('switch', { name: 'Toggle remote access' });

    // Pre-flight: toggle starts at false. Click drives the optimistic
    // flip to true; the failed SetNetworkSettings must put it back.
    expect(toggle.getAttribute('aria-checked')).toBe('false');
    await fireEvent.click(toggle);

    // SetNetworkSettings was called with the requested next state.
    await waitFor(() => {
      expect(setMock).toHaveBeenCalledTimes(1);
    });

    // After the rejection settles, the toggle must report the old state
    // again — otherwise the UI lies about the persisted preference.
    await waitFor(() => {
      expect(toggle.getAttribute('aria-checked')).toBe('false');
    });

    // The disabled gate ({!settings || saving}) must reopen so the
    // user can retry. ToggleSwitch sets disabled directly on the
    // underlying button.
    await waitFor(() => {
      expect((toggle as HTMLButtonElement).disabled).toBe(false);
    });
  });

  it('edits the attached backend in --connect (client) mode, and says whose it is', async () => {
    setRunMode('client');
    // Client mode is not a load gate. A `--connect` window is attached to
    // a backend, and managing that backend's exposure is the point of the
    // mode — what the mode changes is only the sentence naming whose
    // settings these are.
    const getMock = setBindingMock('GetNetworkSettings', async () =>
      networkSettings({ bindAll: true, url: 'http://192.168.1.10:54321/' }),
    );

    const { findByRole, findByText, findByLabelText } = render(NetworkSection);
    await findByLabelText('Application URL');
    await findByText(/Paired devices on the same Wi-Fi or wired network/i);
    expect(await findByRole('switch', { name: 'Toggle remote access' })).toBeTruthy();
    expect(getMock).toHaveBeenCalled();
  });

  it('shows the ticketless share URL to a paired off-host admin device while token stays empty', async () => {
    await pairFullAccess();
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({
        bindAll: true,
        canonicalDomain: 'ao.example.com',
        url: 'https://ao.example.com/',
        token: '',
        insecure: false,
        tailnet: tailnetStatus({ state: 'NeedsLogin', authUrl: 'https://login.example/a/abc' }),
      }),
    );

    const { findByLabelText, queryByTestId, queryByRole } = render(NetworkSection);
    const urlInput = (await findByLabelText('Application URL')) as HTMLInputElement;
    expect(urlInput.value).toBe('https://ao.example.com/');
    expect(queryByTestId('share-url-empty')).toBeNull();
    expect(queryByRole('switch', { name: 'Toggle remote access' })).not.toBeNull();
  });

  it('renders no plaintext warning when no share URL is published', async () => {
    await pairFullAccess();
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({ bindAll: false, url: '', token: '', insecure: true }),
    );

    const { findByTestId, queryByTestId } = render(NetworkSection);
    await findByTestId('share-url-empty');
    expect(queryByTestId('insecure-url-warning')).toBeNull();
  });

  // The page says once why (RemoteAccessSettings); the section neither
  // repeats it nor asks for what it was not granted.
  it('renders and asks for nothing without the grant', async () => {
    await pairViewOnly();
    const getMock = setBindingMock('GetNetworkSettings', async () => networkSettings());

    const { container, queryByRole } = render(NetworkSection);
    await Promise.resolve();
    expect(queryByRole('switch', { name: 'Toggle remote access' })).toBeNull();
    expect(container.textContent?.trim()).toBe('');
    expect(getMock).not.toHaveBeenCalled();
  });

  // Tailscale saves on the switch like the local network does: one write
  // of the whole record, a spinner on its row while it is in flight, and
  // the stored value back on failure.
  it('saves Tailscale from its switch at once, with a spinner while the write is in flight', async () => {
    setBindingMock('GetNetworkSettings', async () => networkSettings({ bindAll: true, canonicalDomain: 'ao.example.com', tailnetControlUrl: 'https://hs.example' }));
    let finish!: (value: MockNetworkSettings) => void;
    const setMock = setBindingMock('SetNetworkSettings', (req: MockNetworkSettings) => new Promise<MockNetworkSettings>((resolve) => {
      finish = resolve;
      void req;
    }));
    const view = render(NetworkSection);
    const toggle = await view.findByRole('switch', { name: 'Toggle tailnet access' });
    await fireEvent.click(toggle);
    await waitFor(() => expect(setMock).toHaveBeenCalledTimes(1));
    const sent = setMock.mock.calls[0][0] as MockNetworkSettings;
    expect(sent.tailnetEnabled).toBe(true);
    // The rest of the record goes with it, so the write erases nothing.
    expect(sent.bindAll).toBe(true);
    expect(sent.canonicalDomain).toBe('ao.example.com');
    expect(sent.tailnetControlUrl).toBe('https://hs.example');
    expect(view.getByRole('switch', { name: 'Toggle tailnet access' }).getAttribute('aria-checked')).toBe('true');
    expect(view.getByTestId('network-tailnet-saving')).toBeTruthy();
    expect(view.queryByTestId('network-lan-saving')).toBeNull();
    finish(networkSettings({ bindAll: true, canonicalDomain: 'ao.example.com', tailnetControlUrl: 'https://hs.example', tailnetEnabled: true }));
    await waitFor(() => expect(view.queryByTestId('network-tailnet-saving')).toBeNull());
    expect(view.getByRole('switch', { name: 'Toggle tailnet access' }).getAttribute('aria-checked')).toBe('true');
  });

  it('puts the Tailscale switch back and says why when its write fails', async () => {
    setBindingMock('GetNetworkSettings', async () => networkSettings());
    setBindingMock('SetNetworkSettings', async () => { throw new Error('confirmation declined'); });
    const view = render(NetworkSection);
    await fireEvent.click(await view.findByRole('switch', { name: 'Toggle tailnet access' }));
    await waitFor(() => expect(getToasts().at(-1)?.message).toBe('Failed to update tailnet settings: confirmation declined'));
    expect(view.getByRole('switch', { name: 'Toggle tailnet access' }).getAttribute('aria-checked')).toBe('false');
    expect((view.getByRole('switch', { name: 'Toggle tailnet access' }) as HTMLButtonElement).disabled).toBe(false);
  });

  // Everyday Tailscale use never meets the coordination server field: it
  // lives folded under Advanced network, which opens by itself only while
  // it holds something set or failing.
  it('folds Advanced network unless it holds a custom setting or an error', async () => {
    setBindingMock('GetNetworkSettings', async () => networkSettings());
    const plain = render(NetworkSection);
    const folded = await plain.findByTestId('network-advanced') as HTMLDetailsElement;
    expect(folded.open).toBe(false);
    expect(plain.getByTestId('network-networks').querySelector('[data-testid="network-tailnet-control-url"]')).toBeNull();
    cleanup();

    for (const value of [
      { tailnetControlUrl: 'https://hs.example' },
      { canonicalDomain: 'ao.example.com' },
      { tls: tlsStatus({ lastError: 'DNS hook failed' }) },
      // The plaintext share URL's warning lives inside the fold.
      { bindAll: true, url: 'http://10.0.0.5:54321/', insecure: true },
    ]) {
      setBindingMock('GetNetworkSettings', async () => networkSettings(value));
      const view = render(NetworkSection);
      expect((await view.findByTestId('network-advanced') as HTMLDetailsElement).open, JSON.stringify(value)).toBe(true);
      cleanup();
    }
  });

  // Clearing the setting that opened the fold must not shut it mid-edit.
  it('keeps Advanced network open after the setting that opened it is cleared', async () => {
    setBindingMock('GetNetworkSettings', async () => networkSettings({ tailnetControlUrl: 'https://hs.example' }));
    setBindingMock('SetNetworkSettings', async (req: MockNetworkSettings) => networkSettings({ tailnetControlUrl: req.tailnetControlUrl }));
    const view = render(NetworkSection);
    const fold = await view.findByTestId('network-advanced') as HTMLDetailsElement;
    expect(fold.open).toBe(true);
    await fireEvent.input(view.getByTestId('network-tailnet-control-url'), { target: { value: '' } });
    await fireEvent.click(view.getByTestId('network-tailnet-save'));
    await waitFor(() => expect(view.queryByTestId('network-tailnet-save')).toBeNull());
    expect((view.getByTestId('network-tailnet-control-url') as HTMLInputElement).value).toBe('');
    expect(fold.open).toBe(true);
  });

  it('saves the coordination server from Advanced network without touching the switch', async () => {
    setBindingMock('GetNetworkSettings', async () => networkSettings({ tailnetEnabled: true }));
    const setMock = setBindingMock('SetNetworkSettings', async (req: MockNetworkSettings) => ({ ...networkSettings({ tailnetEnabled: true }), tailnetControlUrl: req.tailnetControlUrl }));
    const view = render(NetworkSection);
    await fireEvent.input(await view.findByTestId('network-tailnet-control-url'), { target: { value: ' https://hs.example ' } });
    await fireEvent.click(view.getByTestId('network-tailnet-save'));
    await waitFor(() => expect(setMock).toHaveBeenCalledTimes(1));
    const sent = setMock.mock.calls[0][0] as MockNetworkSettings;
    expect(sent.tailnetControlUrl).toBe('https://hs.example');
    expect(sent.tailnetEnabled).toBe(true);
  });

  it('renders the plaintext-LAN warning when settings.insecure is true', async () => {
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({
        bindAll: true,
        url: 'http://10.0.0.5:54321/',
        insecure: true,
      }),
    );

    const { findByTestId } = render(NetworkSection);
    const warning = await findByTestId('insecure-url-warning');
    // The warning prose names the actionable mitigation so the user
    // knows what to do — assert the key tokens that pin the message.
    expect(warning.textContent).toMatch(/plaintext over LAN/i);
    expect(warning.textContent).toMatch(/Tailscale|SSH tunnel|reverse proxy/i);
  });

  it('omits the plaintext-LAN warning when settings.insecure is false', async () => {
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({ bindAll: false, insecure: false }),
    );

    const { findByLabelText, queryByTestId } = render(NetworkSection);
    await findByLabelText('Application URL');
    expect(queryByTestId('insecure-url-warning')).toBeNull();
  });

  it('carries the domain half through a bind toggle', async () => {
    // SetNetworkSettings writes the whole persisted record. A toggle that
    // sent only `bindAll` erased the domain, the hook and the certificate
    // paths, which un-served the certificate on the next boot.
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({
        canonicalDomain: 'ao.example.com',
        acmeDnsHook: ['dnstool', '--zone', 'example.com'],
        externalCertFile: '/etc/ssl/ao/fullchain.pem',
        externalKeyFile: '/etc/ssl/ao/privkey.pem',
      }),
    );
    const setMock = setBindingMock('SetNetworkSettings', async (next: unknown) => next);

    const { findByRole, findByLabelText } = render(NetworkSection);
    await findByLabelText('Application URL');
    const toggle = await findByRole('switch', { name: 'Toggle remote access' });
    await fireEvent.click(toggle);

    await waitFor(() => {
      expect(setMock).toHaveBeenCalledTimes(1);
    });
    const args = setMock.mock.calls[0][0] as MockNetworkSettings;
    expect(args.bindAll).toBe(true);
    expect(args.canonicalDomain).toBe('ao.example.com');
    expect(args.acmeDnsHook).toEqual(['dnstool', '--zone', 'example.com']);
    expect(args.externalCertFile).toBe('/etc/ssl/ao/fullchain.pem');
    expect(args.externalKeyFile).toBe('/etc/ssl/ao/privkey.pem');
  });

  it('saves the domain with the DNS hook split into an argv', async () => {
    setBindingMock('GetNetworkSettings', async () => networkSettings());
    const setMock = setBindingMock('SetNetworkSettings', async (next: unknown) => next);

    const { findByTestId } = render(NetworkSection);
    const domain = await findByTestId('network-canonical-domain');
    await fireEvent.input(domain, { target: { value: '  ao.example.com  ' } });
    const hook = await findByTestId('network-dns-hook');
    await fireEvent.input(hook, { target: { value: 'dnstool --zone "example com"' } });
    await fireEvent.click(await findByTestId('network-domain-save'));

    await waitFor(() => {
      expect(setMock).toHaveBeenCalledTimes(1);
    });
    const args = setMock.mock.calls[0][0] as MockNetworkSettings;
    expect(args.canonicalDomain).toBe('ao.example.com');
    expect(args.acmeDnsHook).toEqual(['dnstool', '--zone', 'example com']);
  });

  it('refuses to save a DNS hook that cannot be read as a command', async () => {
    setBindingMock('GetNetworkSettings', async () => networkSettings());
    const setMock = setBindingMock('SetNetworkSettings', async (next: unknown) => next);

    const { findByTestId, queryByTestId } = render(NetworkSection);
    const hook = await findByTestId('network-dns-hook');
    await fireEvent.input(hook, { target: { value: 'dnstool --zone "unclosed' } });

    await findByTestId('network-dns-hook-error');
    expect(((await findByTestId('network-domain-save')) as HTMLButtonElement).disabled).toBe(true);
    expect(setMock).not.toHaveBeenCalled();
    expect(queryByTestId('network-tls-error')).toBeNull();
  });

  it('checks the certificate without writing settings', async () => {
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({ canonicalDomain: 'ao.example.com' }),
    );
    const setMock = setBindingMock('SetNetworkSettings', async (next: unknown) => next);
    const renewMock = setBindingMock('RenewCanonicalDomainCert', async () =>
      networkSettings({
        canonicalDomain: 'ao.example.com',
        tls: tlsStatus({ serving: 'none', renewing: true }),
      }),
    );

    const { findByTestId } = render(NetworkSection);
    await fireEvent.click(await findByTestId('network-domain-renew'));

    await waitFor(() => {
      expect(renewMock).toHaveBeenCalledTimes(1);
    });
    expect(setMock).not.toHaveBeenCalled();
  });

  it('names the certificate that is serving and when it expires', async () => {
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({
        canonicalDomain: 'ao.example.com',
        url: 'https://ao.example.com/?t=test-token',
        tls: tlsStatus({ serving: 'acme', notAfter: Date.UTC(2027, 5, 10, 12) }),
      }),
    );

    const { findByTestId } = render(NetworkSection);
    const status = await findByTestId('network-tls-status');
    expect(status.textContent).toMatch(/ao\.example\.com/);
    expect(status.textContent).toMatch(/2027/);
  });

  it('surfaces the last certificate failure verbatim', async () => {
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({
        canonicalDomain: 'ao.example.com',
        tls: tlsStatus({ serving: 'self-signed', lastError: 'dns hook: exit status 2' }),
      }),
    );

    const { findByTestId } = render(NetworkSection);
    const failure = await findByTestId('network-tls-error');
    expect(failure.textContent).toMatch(/dns hook: exit status 2/);
  });

  it('describes an https share URL as the domain rather than the LAN IP', async () => {
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({
        bindAll: true,
        canonicalDomain: 'ao.example.com',
        url: 'https://ao.example.com/',
        insecure: false,
        tls: tlsStatus({ serving: 'acme', notAfter: Date.UTC(2027, 5, 10, 12) }),
      }),
    );

    const { findByText, queryByTestId, findByLabelText } = render(NetworkSection);
    const url = await findByLabelText('Application URL') as HTMLInputElement;
    expect(url.value).toBe('https://ao.example.com/');
    await findByText(/New devices still need pairing approval/i);
    expect(queryByTestId('insecure-url-warning')).toBeNull();
  });

  it('re-reads while a certificate is being obtained, without wiping a half-typed field', async () => {
    vi.useFakeTimers();
    try {
      const getMock = setBindingMock('GetNetworkSettings', async () =>
        networkSettings({ tls: tlsStatus({ serving: 'self-signed', renewing: true }) }),
      );

      const { findByTestId, unmount } = render(NetworkSection);
      const domain = (await findByTestId('network-canonical-domain')) as HTMLInputElement;
      await fireEvent.input(domain, { target: { value: 'ao.example.com' } });
      expect(getMock).toHaveBeenCalledTimes(1);

      await vi.advanceTimersByTimeAsync(3100);
      expect(getMock.mock.calls.length).toBeGreaterThan(1);
      // The poll answers with the stored (still empty) domain. Adopting it
      // would delete what the user is in the middle of typing.
      expect(domain.value).toBe('ao.example.com');

      // Teardown stops the poll: an unmounted screen must not keep asking.
      unmount();
      const after = getMock.mock.calls.length;
      await vi.advanceTimersByTimeAsync(9000);
      expect(getMock.mock.calls.length).toBe(after);
    } finally {
      vi.useRealTimers();
    }
  });

  it('writes the URL to the clipboard when Copy is clicked', async () => {
    setBindingMock('GetNetworkSettings', async () =>
      networkSettings({ url: 'http://10.0.0.5:54321/' }),
    );

    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    });

    const { findByRole, findByLabelText } = render(NetworkSection);
    await findByLabelText('Application URL');
    const copyButton = await findByRole('button', { name: 'Copy' });
    await fireEvent.click(copyButton);

    await waitFor(() => {
      expect(writeText).toHaveBeenCalledWith('http://10.0.0.5:54321/');
    });
  });
});
