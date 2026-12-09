import { describe, expect, it, vi } from 'vitest';
import { cleanup, render, fireEvent, waitFor } from '@testing-library/svelte';
import NetworkTailnetEditor from './NetworkTailnetEditor.svelte';
import NetworkCoordinationServerEditor from './NetworkCoordinationServerEditor.svelte';
import type { NetworkSettings } from '../../stores/bindings';

// The tailnet block renders one thing: whatever the polled status says.
// Every case below is a state the node can really be in, and what the
// person looking at the screen is given to act on in it.

type TailnetStatus = NetworkSettings['tailnet'];

function tailnet(overrides: Partial<TailnetStatus> = {}): TailnetStatus {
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
  } as TailnetStatus;
}

function settings(overrides: Partial<NetworkSettings> = {}): NetworkSettings {
  return {
    bindAll: false,
    canonicalDomain: '',
    acmeDnsHook: [],
    externalCertFile: '',
    externalKeyFile: '',
    tailnetEnabled: false,
    tailnetControlUrl: '',
    tls: {
      serving: 'self-signed',
      notAfter: 0,
      renewing: false,
      lastError: '',
      selfSignedFingerprint: '',
    },
    tailnet: tailnet(),
    url: '',
    token: '',
    insecure: false,
    ...overrides,
  } as NetworkSettings;
}

function mount(overrides: Partial<NetworkSettings> = {}, busy = false, saving = false) {
  const ontoggle = vi.fn((_enabled: boolean) => {});
  const onforget = vi.fn(async () => {});
  const view = render(NetworkTailnetEditor, {
    props: { settings: settings(overrides), busy, saving, ontoggle, onforget },
  });
  return { ...view, ontoggle, onforget };
}

describe('<NetworkTailnetEditor>', () => {
  it('starts off, with nothing to forget', () => {
    const { getByTestId, queryByTestId } = mount();
    expect(getByTestId('network-tailnet-status').textContent).toContain('Off');
    expect(queryByTestId('network-tailnet-save')).toBeNull();
    expect(queryByTestId('network-tailnet-forget')).toBeNull();
    expect(queryByTestId('network-tailnet-auth')).toBeNull();
  });

  // The switch saves at once: there is no draft and no Save beside it.
  it('hands each flip of the switch to the section at once', async () => {
    const { getByRole, ontoggle, queryByTestId } = mount();
    await fireEvent.click(getByRole('switch', { name: 'Toggle tailnet access' }));
    expect(ontoggle).toHaveBeenCalledExactlyOnceWith(true);
    expect(queryByTestId('network-tailnet-save')).toBeNull();
    expect(queryByTestId('network-tailnet-control-url')).toBeNull();
  });

  it('shows a spinner on the row only while its own write is in flight', () => {
    expect(mount({}, true).queryByTestId('network-tailnet-saving')).toBeNull();
    cleanup();
    expect(mount({}, true, true).getByTestId('network-tailnet-saving')).toBeTruthy();
  });

  it('offers the sign-in link while the node waits for approval', () => {
    const { getByTestId, queryByTestId } = mount({
      tailnetEnabled: true,
      tailnet: tailnet({ state: 'NeedsLogin', authUrl: 'https://login.example/a/abc123' }),
    });

    expect(getByTestId('network-tailnet-status').textContent).toContain('approve this machine');
    const link = getByTestId('network-tailnet-auth-link') as HTMLAnchorElement;
    expect(link.getAttribute('href')).toBe('https://login.example/a/abc123');
    expect(getByTestId('network-tailnet-auth-copy')).toBeTruthy();
    // No share URL yet: there is nothing on the tailnet to share.
    expect(queryByTestId('network-tailnet-url')).toBeNull();
  });

  it('names the node and says the connection is not HTTPS when the tailnet has it off', () => {
    const { getByTestId, queryByTestId } = mount({
      tailnetEnabled: true,
      tailnet: tailnet({
        running: true,
        state: 'Running',
        dnsName: 'agent-overflow.example.ts.net',
        ips: ['100.101.102.103'],
        url: 'http://agent-overflow.example.ts.net:54321/',
      }),
    });

    const status = getByTestId('network-tailnet-status').textContent ?? '';
    expect(status).toContain('agent-overflow.example.ts.net');
    expect(status).toContain('admin panel');
    expect((getByTestId('network-tailnet-url') as HTMLElement).textContent).not.toContain('http');
    expect(
      (getByTestId('network-tailnet-url').querySelector('input') as HTMLInputElement).value,
    ).toBe('http://agent-overflow.example.ts.net:54321/');
    expect(queryByTestId('network-tailnet-auth')).toBeNull();
  });

  it('says so plainly once the node also answers HTTPS', () => {
    const { getByTestId } = mount({
      tailnetEnabled: true,
      tailnet: tailnet({
        running: true,
        state: 'Running',
        https: true,
        dnsName: 'agent-overflow.example.ts.net',
        url: 'https://agent-overflow.example.ts.net/',
      }),
    });
    const status = getByTestId('network-tailnet-status').textContent ?? '';
    expect(status).toContain('over HTTPS');
    expect(status).not.toContain('admin panel');
  });

  it('renders a node failure verbatim', () => {
    const { getByTestId } = mount({
      tailnetEnabled: true,
      tailnet: tailnet({ state: 'Stopped', lastError: 'dial control server: connection refused' }),
    });
    expect(getByTestId('network-tailnet-error').textContent).toContain(
      'dial control server: connection refused',
    );
  });

  it('offers forget only once the feature is off, and only on the second press', async () => {
    const enabled = mount({
      tailnetEnabled: true,
      tailnet: tailnet({ running: true, state: 'Running', hasState: true, dnsName: 'a.b.ts.net' }),
    });
    expect(enabled.queryByTestId('network-tailnet-forget')).toBeNull();
    enabled.unmount();

    const { getByTestId, onforget } = mount({
      tailnetEnabled: false,
      tailnet: tailnet({ hasState: true }),
    });
    const button = getByTestId('network-tailnet-forget');
    expect(button.textContent).toContain('Forget this node');

    await fireEvent.click(button);
    expect(onforget).not.toHaveBeenCalled();
    expect(getByTestId('network-tailnet-forget').textContent).toContain('Confirm forget');

    await fireEvent.click(getByTestId('network-tailnet-forget'));
    await waitFor(() => expect(onforget).toHaveBeenCalledTimes(1));
  });

  it('says the identity is kept while the feature is off', () => {
    const { getByTestId } = mount({ tailnet: tailnet({ hasState: true }) });
    expect(getByTestId('network-tailnet-status').textContent).toContain('identity is kept');
  });

  it('disables every control while a save is in flight', () => {
    const { getByTestId, getByRole } = mount({ tailnet: tailnet({ hasState: true }) }, true);
    expect((getByTestId('network-tailnet-forget') as HTMLButtonElement).disabled).toBe(true);
    expect((getByRole('switch', { name: 'Toggle tailnet access' }) as HTMLButtonElement).disabled).toBe(
      true,
    );
  });
});

describe('<NetworkCoordinationServerEditor>', () => {
  function mountServer(value: Partial<NetworkSettings> = {}, busy = false) {
    const onsave = vi.fn(async (_url: string) => {});
    const view = render(NetworkCoordinationServerEditor, { props: { settings: settings(value), busy, onsave } });
    return { ...view, onsave };
  }

  it('saves the trimmed server on its own Save', async () => {
    const { getByTestId, queryByTestId, onsave } = mountServer();
    expect(queryByTestId('network-tailnet-save')).toBeNull();
    await fireEvent.input(getByTestId('network-tailnet-control-url'), { target: { value: 'https://headscale.example ' } });
    await fireEvent.click(getByTestId('network-tailnet-save'));
    await waitFor(() => expect(onsave).toHaveBeenCalledExactlyOnceWith('https://headscale.example'));
  });

  it('reverts an edit back to what the backend stored', async () => {
    const { getByTestId, queryByTestId } = mountServer();
    const field = getByTestId('network-tailnet-control-url') as HTMLInputElement;
    await fireEvent.input(field, { target: { value: 'https://typo.example' } });
    await fireEvent.click(getByTestId('network-tailnet-revert'));
    expect(field.value).toBe('');
    expect(queryByTestId('network-tailnet-save')).toBeNull();
  });

  it('disables the field and its buttons while a save is in flight', async () => {
    const view = mountServer({}, true);
    expect((view.getByTestId('network-tailnet-control-url') as HTMLInputElement).disabled).toBe(true);
  });

  it('re-seeds the draft when the stored value moves, and not on an unchanged poll', async () => {
    const onsave = vi.fn(async (_url: string) => {});
    const view = render(NetworkCoordinationServerEditor, {
      props: { settings: settings(), busy: false, onsave },
    });
    const field = view.getByTestId('network-tailnet-control-url') as HTMLInputElement;

    await fireEvent.input(field, { target: { value: 'https://half-typed.exa' } });
    // A poll answering the same stored values must not wipe what is being
    // typed: the status changed, the preference did not.
    await view.rerender({ settings: settings({ tailnet: tailnet({ state: 'Starting' }) }), busy: false, onsave });
    expect((view.getByTestId('network-tailnet-control-url') as HTMLInputElement).value).toBe('https://half-typed.exa');

    // A write that landed does re-seed it.
    await view.rerender({ settings: settings({ tailnetControlUrl: 'https://headscale.example' }), busy: false, onsave });
    expect((view.getByTestId('network-tailnet-control-url') as HTMLInputElement).value).toBe('https://headscale.example');
  });
});
