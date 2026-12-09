import { describe, expect, it, vi } from 'vitest';
import { render, fireEvent } from '@testing-library/svelte';
import NetworkDomainEditor from './NetworkDomainEditor.svelte';
import type { NetworkSettings } from '../../stores/bindings';

// The domain draft re-seeds only when the stored values move: a
// certificate status poll answers the same values in a new object while
// somebody is typing.

function settings(overrides: Partial<NetworkSettings> = {}): NetworkSettings {
  return {
    bindAll: false,
    listenPort: 0,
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
    tailnet: {
      running: false,
      state: '',
      authUrl: '',
      dnsName: '',
      ips: [],
      url: '',
      https: false,
      hasState: false,
      lastError: '',
    },
    url: '',
    token: '',
    insecure: false,
    ...overrides,
  } as NetworkSettings;
}

function mount(initial: NetworkSettings) {
  const onsave = vi.fn(async () => {});
  const onrenew = vi.fn(async () => {});
  const view = render(NetworkDomainEditor, { props: { settings: initial, busy: false, onsave, onrenew } });
  const field = (id: string) => view.getByTestId(id) as HTMLInputElement;
  const rerender = (next: NetworkSettings) => view.rerender({ settings: next, busy: false, onsave, onrenew });
  return { ...view, field, rerender, onsave };
}

describe('<NetworkDomainEditor>', () => {
  it('keeps a half-typed draft through a poll that answers the same stored values', async () => {
    const stored = { canonicalDomain: 'ao.example.com', acmeDnsHook: ['dns-tool', '--zone', 'example.com'] };
    const view = mount(settings(stored));

    await fireEvent.input(view.field('network-canonical-domain'), { target: { value: 'ao.exam' } });
    await fireEvent.input(view.field('network-external-cert'), { target: { value: '/etc/ssl/full' } });
    await view.rerender(settings({ ...stored, tls: { ...settings().tls, renewing: true } }));

    expect(view.field('network-canonical-domain').value).toBe('ao.exam');
    expect(view.field('network-external-cert').value).toBe('/etc/ssl/full');
    expect(view.field('network-dns-hook').value).toBe('dns-tool --zone example.com');
    expect((view.getByTestId('network-domain-revert') as HTMLButtonElement).disabled).toBe(false);
  });

  it('re-seeds every field when a stored value moves, and saves the edited draft', async () => {
    const view = mount(settings({ canonicalDomain: 'ao.example.com' }));

    await fireEvent.input(view.field('network-canonical-domain'), { target: { value: 'typed.example.com' } });
    await view.rerender(settings({ canonicalDomain: 'saved.example.com', externalKeyFile: '/etc/ssl/key.pem' }));

    expect(view.field('network-canonical-domain').value).toBe('saved.example.com');
    expect(view.field('network-external-key').value).toBe('/etc/ssl/key.pem');
    expect((view.getByTestId('network-domain-save') as HTMLButtonElement).disabled).toBe(true);

    await fireEvent.input(view.field('network-dns-hook'), { target: { value: 'dns-tool --zone x' } });
    await fireEvent.click(view.getByTestId('network-domain-save'));
    expect(view.onsave).toHaveBeenCalledWith({
      canonicalDomain: 'saved.example.com',
      dnsHook: 'dns-tool --zone x',
      externalCertFile: '',
      externalKeyFile: '/etc/ssl/key.pem',
    });
  });

  it('reverts an edit to what the backend stored', async () => {
    const view = mount(settings({ canonicalDomain: 'ao.example.com' }));

    await fireEvent.input(view.field('network-canonical-domain'), { target: { value: 'other.example.com' } });
    await fireEvent.click(view.getByTestId('network-domain-revert'));

    expect(view.field('network-canonical-domain').value).toBe('ao.example.com');
    expect((view.getByTestId('network-domain-revert') as HTMLButtonElement).disabled).toBe(true);
  });
});
