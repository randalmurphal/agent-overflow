import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import { describe, expect, it, beforeEach, afterEach, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import { __setTransportHelloForTest } from '../../stores/transportStatus.svelte';
import PairDeviceModal from './PairDeviceModal.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { TransportError } from '../../transport/wsClient';
import { getToasts } from '../../stores/toast.svelte';

const INVITE = {
  linkId: 'link-1',
  url: 'http://192.168.1.20:54321/?t=tik#pair=abc',
  expiresAtMs: Date.now() + 300_000,
};
const LEGACY_HELLO = {
  backendId: 'mac', backendName: 'Mac', capabilities: [], protocolVersion: PROTOCOL_VERSION,
  serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
};

function renderModal(props: Partial<{ remoteReachable: boolean; canEnrollOwnDevice: boolean | null; onClose: () => void; onChanged: () => void; onTurnOnLocalNetwork: () => Promise<boolean>; kind: 'phone' | 'computer' }> = {}) {
  return render(PairDeviceModal, {
    props: {
      open: true,
      remoteReachable: true,
      canEnrollOwnDevice: true,
      onClose: () => {},
      onChanged: () => {},
      ...props,
    },
  });
}

describe('<PairDeviceModal>', () => {
  beforeEach(() => {
    __setTransportHelloForTest(LEGACY_HELLO);
  });

  afterEach(() => {
    __setTransportHelloForTest(null);
    vi.useRealTimers();
  });

  // The sheet already chose the kind of device: only that one is offered,
  // with the access and network choices still ahead of the mint.
  it.each([
    ['phone', /Phone or tablet/, /Another computer/],
    ['computer', /Another computer/, /Phone or tablet/],
  ] as const)('offers only the %s the sheet chose', async (kind, shown, hidden) => {
    const view = renderModal({ kind });
    expect(await view.findByRole('button', { name: shown })).toBeInTheDocument();
    expect(view.queryByRole('button', { name: hidden })).toBeNull();
    expect(view.getByRole('radio', { name: 'Full access' })).toBeInTheDocument();
  });

  it('defaults capable hosts to personal-device pairing while view-only remains restricted', async () => {
    __setTransportHelloForTest({ ...LEGACY_HELLO, capabilities: ['own-devices.v1', 'pairing.networks.v1'] });
    setBindingMock('GetNetworkSettings', async () => ({ bindAll: true }));
    setBindingMock('DevicePairingStatus', async () => ({ state: 'pending', expiresAtMs: INVITE.expiresAtMs }));
    const personal = setBindingMock('MintOwnDevicePairingOnNetwork', async () => INVITE);
    const restricted = setBindingMock('MintDevicePairingOnNetwork', async () => INVITE);
    const view = renderModal();
    expect(await view.findByRole('radio', { name: 'My device' })).toBeChecked();
    expect(view.getByText(/including devices already connected/)).toBeTruthy();
    await waitFor(() => expect(view.getByRole('button', { name: /Phone or tablet/ })).toBeEnabled());
    await fireEvent.click(view.getByRole('button', { name: /Phone or tablet/ }));
    expect(personal).toHaveBeenCalledExactlyOnceWith('phone', 'lan');
    expect(restricted).not.toHaveBeenCalled();
    view.unmount();
    const second = renderModal();
    await fireEvent.click(await second.findByRole('radio', { name: 'View only' }));
    await waitFor(() => expect(second.getByRole('button', { name: /Phone or tablet/ })).toBeEnabled());
    await fireEvent.click(second.getByRole('button', { name: /Phone or tablet/ }));
    expect(restricted).toHaveBeenCalledExactlyOnceWith('phone', 'view-only', 'lan');
    expect(personal).toHaveBeenCalledOnce();
  });

  it('offers ordinary pairing, and says where My device lives, when the backend refuses this caller a personal join', async () => {
    // A passkey-signed browser or an ordinary full-access device sees
    // `own-devices.v1` advertised and is still refused by `ownPairingAdmin`.
    // DevicesSection reads that verdict off `ListOwnDevices().canEnroll`
    // and hands it in; the modal must not offer the option that always
    // failed with a toast (found by harness-passkey-lifecycle case 4).
    __setTransportHelloForTest({ ...LEGACY_HELLO, capabilities: ['own-devices.v1', 'pairing.networks.v1'] });
    setBindingMock('GetNetworkSettings', async () => ({ bindAll: true }));
    setBindingMock('DevicePairingStatus', async () => ({ state: 'pending', expiresAtMs: INVITE.expiresAtMs }));
    const personal = setBindingMock('MintOwnDevicePairingOnNetwork', async () => INVITE);
    const ordinary = setBindingMock('MintDevicePairingOnNetwork', async () => INVITE);
    const view = renderModal({ canEnrollOwnDevice: false });
    expect(await view.findByRole('radio', { name: 'Full access' })).toBeChecked();
    expect(view.queryByRole('radio', { name: 'My device' })).toBeNull();
    expect(view.getByText(/“My device” pairing is available from your own devices/)).toBeTruthy();
    expect(view.queryByText(/including devices already connected/)).toBeNull();
    await waitFor(() => expect(view.getByRole('button', { name: /Phone or tablet/ })).toBeEnabled());
    await fireEvent.click(view.getByRole('button', { name: /Phone or tablet/ }));
    expect(ordinary).toHaveBeenCalledExactlyOnceWith('phone', 'full', 'lan');
    expect(personal).not.toHaveBeenCalled();
  });

  it('mints for the chosen device class and shows the link to share', async () => {
    const minted = setBindingMock('MintDevicePairing', async () => INVITE);
    setBindingMock('DevicePairingStatus', async () => ({
      linkId: 'link-1',
      state: 'pending',
      expiresAtMs: INVITE.expiresAtMs,
    }));
    const { findByRole, findByLabelText } = renderModal();

    await fireEvent.click(await findByRole('button', { name: /Phone or tablet/ }));
    expect(minted).toHaveBeenCalledWith('phone', 'full');

    const link = (await findByLabelText('Pairing link')) as HTMLInputElement;
    expect(link.value).toBe(INVITE.url);
    // The QR carries the same URL the copy row shows.
    expect(await findByLabelText('Pairing QR code')).toBeTruthy();
  });

  it('offers full access by default and mints view-only when it is picked', async () => {
    const minted = setBindingMock('MintDevicePairing', async () => INVITE);
    setBindingMock('DevicePairingStatus', async () => ({
      linkId: 'link-1',
      state: 'pending',
      expiresAtMs: INVITE.expiresAtMs,
    }));
    const { findByRole } = renderModal();

    const full = await findByRole('radio', { name: 'Full access' });
    const viewOnly = await findByRole('radio', { name: 'View only' });
    expect(full.getAttribute('aria-checked')).toBe('true');
    expect(viewOnly.getAttribute('aria-checked')).toBe('false');

    await fireEvent.click(viewOnly);
    await fireEvent.click(await findByRole('button', { name: /Another computer/ }));
    expect(minted).not.toHaveBeenCalled();
    await findByRole('button', { name: 'Use a pairing link instead' });
    await fireEvent.click(await findByRole('button', { name: 'Use a pairing link instead' }));
    expect(minted).toHaveBeenCalledWith('browser', 'view-only');
  });

  it('waits for a hello instead of treating unknown support as a legacy host', async () => {
    __setTransportHelloForTest(null);
    const minted = setBindingMock('MintDevicePairing', async () => INVITE);
    const view = renderModal();
    expect(view.getByRole('button', { name: /Another computer/ })).toBeDisabled();
    expect(view.getByText(/Connecting to this computer/)).toBeTruthy();
    expect(view.queryByText('Direct computer pairing is unavailable')).toBeNull();
    __setTransportHelloForTest(LEGACY_HELLO);
    await waitFor(() => expect(view.getByRole('button', { name: /Another computer/ })).toBeEnabled());
    await fireEvent.click(view.getByRole('button', { name: /Another computer/ }));
    expect(view.getByText('Direct computer pairing is unavailable')).toBeTruthy();
    expect(view.queryByLabelText('Pairing QR code')).toBeNull();
    expect(minted).not.toHaveBeenCalled();
  });

  it('shows the loopback note when the server only listens on this machine', async () => {
    const { findByText } = renderModal({ remoteReachable: false });
    await findByText(/currently reaches this computer only/);
  });

  it('moves to the number comparison once the device redeems, and allows it', async () => {
    vi.useFakeTimers();
    setBindingMock('MintDevicePairing', async () => INVITE);
    let state = 'pending';
    setBindingMock('DevicePairingStatus', async () => ({
      linkId: 'link-1',
      state,
      verificationNumber: state === 'redeemed' ? '135 791' : undefined,
      deviceLabel: state === 'redeemed' ? 'iPhone' : undefined,
      expiresAtMs: INVITE.expiresAtMs,
    }));
    const confirmed = setBindingMock('ConfirmDevicePairing', async () => undefined);
    const changed: string[] = [];
    const { findByRole, findByLabelText, findByText } = renderModal({
      onChanged: () => changed.push('changed'),
    });

    await fireEvent.click(await findByRole('button', { name: /Phone or tablet/ }));
    await findByLabelText('Pairing link');

    state = 'redeemed';
    await vi.advanceTimersByTimeAsync(2_100);
    await findByText('135 791');
    await findByText(/iPhone/);

    await fireEvent.click(await findByRole('button', { name: 'It matches — allow' }));
    await vi.waitFor(() => expect(confirmed).toHaveBeenCalledWith('link-1'));
    await findByText('Device paired');
    expect(changed.length).toBeGreaterThan(1);
  });

  it('discloses delegated phone step-up trust strictly from the server invitation policy', async () => {
    vi.useFakeTimers();
    setBindingMock('MintDevicePairing', async () => INVITE);
    let allowsStepUp = true;
    setBindingMock('DevicePairingStatus', async () => ({
      linkId: 'link-1',
      state: 'redeemed',
      verificationNumber: '135 791',
      deviceLabel: 'Pixel 9',
      expiresAtMs: INVITE.expiresAtMs,
      allowsDeviceStepUpEnrollment: allowsStepUp,
    }));

    const first = renderModal();
    await fireEvent.click(await first.findByRole('button', { name: /Phone or tablet/ }));
    await first.findByLabelText('Pairing link');
    await vi.advanceTimersByTimeAsync(2_100);
    await first.findByText('135 791');
    expect(
      first.getByText(/trusts the app on that phone to enforce biometric or screen-lock verification/),
    ).toBeTruthy();
    first.unmount();

    // When the server policy says false, no disclosure appears even if the user
    // clicked Phone or tablet with Full access.
    allowsStepUp = false;
    const second = renderModal();
    await fireEvent.click(await second.findByRole('button', { name: /Phone or tablet/ }));
    await second.findByLabelText('Pairing link');
    await vi.advanceTimersByTimeAsync(2_100);
    await second.findByText('135 791');
    expect(
      second.queryByText(/trusts the app on that phone to enforce biometric or screen-lock verification/),
    ).toBeNull();
  });

  it('lands on the ended stage when the link runs out unopened', async () => {
    vi.useFakeTimers();
    setBindingMock('MintDevicePairing', async () => INVITE);
    setBindingMock('DevicePairingStatus', async () => ({
      linkId: 'link-1',
      state: 'expired',
      expiresAtMs: INVITE.expiresAtMs,
    }));
    const { findByRole, findByText, findByLabelText } = renderModal();

    await fireEvent.click(await findByRole('button', { name: /Phone or tablet/ }));
    await findByLabelText('Pairing link');
    await vi.advanceTimersByTimeAsync(2_100);

    await findByText(/ran out before a device opened it/);
    // A fresh mint is one click away.
    await fireEvent.click(await findByRole('button', { name: 'New link' }));
    await findByRole('button', { name: /Phone or tablet/ });
  });

  it('cancels the link from the share stage and closes', async () => {
    setBindingMock('MintDevicePairing', async () => INVITE);
    setBindingMock('DevicePairingStatus', async () => ({
      linkId: 'link-1',
      state: 'pending',
      expiresAtMs: INVITE.expiresAtMs,
    }));
    const canceled = setBindingMock('CancelDevicePairing', async () => undefined);
    let closed = false;
    const { findByRole, findByLabelText } = renderModal({ onClose: () => (closed = true) });

    await fireEvent.click(await findByRole('button', { name: /Phone or tablet/ }));
    await findByLabelText('Pairing link');
    await fireEvent.click(await findByRole('button', { name: 'Cancel link' }));

    await waitFor(() => expect(canceled).toHaveBeenCalledWith('link-1'));
    await waitFor(() => expect(closed).toBe(true));
  });
});

afterEach(() => { __setTransportHelloForTest(null); });

function enableNetworkChoice(): void {
  __setTransportHelloForTest({
    backendId: 'mac', backendName: 'Mac', capabilities: ['pairing.networks.v1'], protocolVersion: PROTOCOL_VERSION,
    serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
  });
}

it.each(['lan', 'tailnet'] as const)('mints the explicitly selected %s route while both networks are enabled', async (network) => {
  enableNetworkChoice();
  setBindingMock('GetNetworkSettings', async () => ({ bindAll: true, tailnet: { running: true, dnsName: 'mac.ts.net' } }));
  const mint = setBindingMock('MintDevicePairingOnNetwork', async () => INVITE);
  const legacy = setBindingMock('MintDevicePairing', async () => INVITE);
  const view = renderModal();
  // Tailscale is chosen when it is up: encrypted, and it reaches away from home.
  const tailscale = await view.findByRole('radio', { name: 'Tailscale' });
  expect(tailscale.getAttribute('aria-checked')).toBe('true');
  if (network === 'lan') await fireEvent.click(await view.findByRole('radio', { name: 'Local network' }));
  await fireEvent.click(await view.findByRole('button', { name: /Phone or tablet/ }));
  await view.findByLabelText('Pairing link');
  expect(mint).toHaveBeenCalledWith('phone', 'full', network);
  expect(legacy).not.toHaveBeenCalled();
});

it('blocks minting until networks load and lets a failed read be retried', async () => {
  enableNetworkChoice();
  const read = setBindingMock('GetNetworkSettings', async () => { throw new Error('offline'); });
  const view = renderModal();
  const phone = await view.findByRole('button', { name: /Phone or tablet/ });
  expect((phone as HTMLButtonElement).disabled).toBe(true);
  await view.findByText(/Could not load networks: offline/);
  read.mockResolvedValue({ bindAll: false, tailnet: { running: true, dnsName: 'mac.ts.net' } });
  await fireEvent.click(await view.findByRole('button', { name: 'Try again' }));
  // One network is no choice: no picker, and the text names it.
  await view.findByText(/Connect the other device to Tailscale before pairing/);
  expect(view.queryByRole('radiogroup', { name: 'Network' })).toBeNull();
  expect(view.queryByRole('radio', { name: 'Local network' })).toBeNull();
  expect((phone as HTMLButtonElement).disabled).toBe(false);
});

it('offers to turn the local network on when no network reaches the computer, then pairs over it', async () => {
  enableNetworkChoice();
  let bindAll = false;
  setBindingMock('GetNetworkSettings', async () => ({ bindAll }));
  const mint = setBindingMock('MintDevicePairingOnNetwork', async () => INVITE);
  const turnOn = vi.fn(async () => { bindAll = true; return true; });
  const changed = vi.fn();
  const view = renderModal({ onTurnOnLocalNetwork: turnOn, onChanged: changed });
  await view.findByText(/Turn on Local network \(LAN\) or Tailscale under Networks before pairing/);
  expect((view.getByRole('button', { name: /Phone or tablet/ }) as HTMLButtonElement).disabled).toBe(true);
  await fireEvent.click(view.getByRole('button', { name: 'Turn on local network' }));
  await waitFor(() => expect(turnOn).toHaveBeenCalledOnce());
  await view.findByText(/Connect the other device to the same local network/);
  expect(changed).toHaveBeenCalled();
  expect(view.queryByRole('button', { name: 'Turn on local network' })).toBeNull();
  await fireEvent.click(view.getByRole('button', { name: /Phone or tablet/ }));
  await view.findByLabelText('Pairing link');
  expect(mint).toHaveBeenCalledWith('phone', 'full', 'lan');
});

it('names the remedy without a button where this page cannot turn the network on', async () => {
  enableNetworkChoice();
  setBindingMock('GetNetworkSettings', async () => ({ bindAll: false }));
  const view = renderModal({ remoteReachable: false });
  await view.findByText(/This link currently reaches this computer only/);
  expect(view.queryByRole('button', { name: 'Turn on local network' })).toBeNull();
});

it('keeps the modal where it was when turning the network on fails', async () => {
  enableNetworkChoice();
  setBindingMock('GetNetworkSettings', async () => ({ bindAll: false }));
  const turnOn = vi.fn(async () => false);
  const view = renderModal({ remoteReachable: false, onTurnOnLocalNetwork: turnOn });
  await fireEvent.click(await view.findByRole('button', { name: 'Turn on local network' }));
  await waitFor(() => expect(turnOn).toHaveBeenCalledOnce());
  await waitFor(() => expect((view.getByRole('button', { name: 'Turn on local network' }) as HTMLButtonElement).disabled).toBe(false));
  expect(view.getByText(/This link currently reaches this computer only/)).toBeTruthy();
});

it('opens discovery pairing for another computer while preserving QR pairing for phones', async () => {
  __setTransportHelloForTest({
    backendId: 'mac', backendName: 'Studio Mac', capabilities: ['pairing.networks.v1', 'pairing.nearby.v1'], protocolVersion: PROTOCOL_VERSION,
    serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
  });
  setBindingMock('GetNetworkSettings', async () => ({ bindAll: true }));
  const open = setBindingMock('OpenComputerPairing', async () => ({ id: 'window', address: 'https://192.168.1.20:443', expiresAtMs: Date.now() + 300_000 }));
  const close = setBindingMock('CloseComputerPairing', async () => {});
  setBindingMock('ComputerPairingStatus', async () => ({ state: 'waiting', verificationNumber: '', deviceLabel: '', linkId: '', expiresAtMs: Date.now() + 300_000 }));
  const mint = setBindingMock('MintDevicePairingOnNetwork', async () => INVITE);
  const view = renderModal();
  await view.findByText(/Connect the other device to the same local network/);
  await fireEvent.click(view.getByRole('button', { name: /Another computer/ }));
  await view.findByText(/Studio Mac/);
  expect(open).toHaveBeenCalledExactlyOnceWith('lan', 'full');
  expect(mint).not.toHaveBeenCalled();
  await view.rerender({ open: false, remoteReachable: true, onClose: () => {}, onChanged: () => {} });
  await waitFor(() => expect(close).toHaveBeenCalledExactlyOnceWith('window'));
  await view.rerender({ open: true, remoteReachable: true, onClose: () => {}, onChanged: () => {} });
  await view.findByText(/Connect the other device to the same local network/);
  await fireEvent.click(view.getByRole('button', { name: /Phone or tablet/ }));
  await view.findByLabelText('Pairing QR code');
  expect(mint).toHaveBeenCalledExactlyOnceWith('phone', 'full', 'lan');
});

// Each completion applies only to the opening and the link it started in.
// The tests close and reopen the modal between a call and its reply, then
// release the reply.
describe('<PairDeviceModal> across a reopen', () => {
  const PROPS = { remoteReachable: true, canEnrollOwnDevice: true, onChanged: () => {} };
  beforeEach(() => {
    __setTransportHelloForTest(LEGACY_HELLO);
  });
  afterEach(() => {
    __setTransportHelloForTest(null);
    vi.useRealTimers();
  });

  async function reopen(view: ReturnType<typeof renderModal>, onClose: () => void = () => {}): Promise<void> {
    await view.rerender({ ...PROPS, open: false, onClose });
    await view.rerender({ ...PROPS, open: true, onClose });
    await view.findByRole('button', { name: /Phone or tablet/ });
  }

  async function verifyStage(view: ReturnType<typeof renderModal>): Promise<void> {
    await fireEvent.click(await view.findByRole('button', { name: /Phone or tablet/ }));
    await view.findByLabelText('Pairing link');
    await vi.advanceTimersByTimeAsync(2_100);
    await view.findByText('135 791');
  }

  it('mints again from New link after a link ran out', async () => {
    vi.useFakeTimers();
    const minted = setBindingMock('MintDevicePairing', async () => INVITE);
    setBindingMock('DevicePairingStatus', async () => ({ state: 'expired', expiresAtMs: INVITE.expiresAtMs }));
    const view = renderModal();
    await fireEvent.click(await view.findByRole('button', { name: /Phone or tablet/ }));
    await view.findByLabelText('Pairing link');
    await vi.advanceTimersByTimeAsync(2_100);
    await view.findByText(/ran out before a device opened it/);
    await fireEvent.click(view.getByRole('button', { name: 'New link' }));
    const phone = await view.findByRole('button', { name: /Phone or tablet/ });
    expect(phone).toBeEnabled();
    await fireEvent.click(phone);
    expect(minted).toHaveBeenCalledTimes(2);
  });

  it('leaves a link minted for an earlier opening on the pending row', async () => {
    vi.useFakeTimers();
    let resolve!: (invite: typeof INVITE) => void;
    setBindingMock('MintDevicePairing', () => new Promise<typeof INVITE>((done) => { resolve = done; }));
    const poll = setBindingMock('DevicePairingStatus', async () => ({ state: 'pending', expiresAtMs: INVITE.expiresAtMs }));
    const changed = vi.fn();
    const view = renderModal({ onChanged: changed });
    await fireEvent.click(await view.findByRole('button', { name: /Phone or tablet/ }));
    await reopen(view);
    resolve(INVITE);
    await vi.advanceTimersByTimeAsync(10_000);
    expect(view.queryByLabelText('Pairing link')).toBeNull();
    expect(view.getByRole('button', { name: /Phone or tablet/ })).toBeEnabled();
    expect(poll).not.toHaveBeenCalled();
  });

  it('shows a device another owner view already approved as paired', async () => {
    vi.useFakeTimers();
    setBindingMock('MintDevicePairing', async () => INVITE);
    setBindingMock('DevicePairingStatus', async () => ({ state: 'redeemed', verificationNumber: '135 791', expiresAtMs: INVITE.expiresAtMs }));
    setBindingMock('ConfirmDevicePairing', async () => { throw new TransportError('pairing_already_allowed', 'this device is already allowed'); });
    const view = renderModal();
    await verifyStage(view);
    await fireEvent.click(view.getByRole('button', { name: 'It matches — allow' }));
    await view.findByText('Device paired');
  });

  it.each([
    ['accessEnded', 'This device was paired, and its access has since ended or expired. Choose New link to pair it again.'],
    ['deviceRemoved', 'This device was paired, and its access was removed in Devices. Choose Restore or Forget on it in Devices, then choose New link.'],
  ])('says the access was lost, not paired, when the poll finds an approval that is %s', async (state, text) => {
    vi.useFakeTimers();
    setBindingMock('MintDevicePairing', async () => INVITE);
    const poll = setBindingMock('DevicePairingStatus', async () => ({ state: 'redeemed', verificationNumber: '135 791', expiresAtMs: INVITE.expiresAtMs }));
    const view = renderModal();
    await verifyStage(view);
    poll.mockResolvedValue({ state, expiresAtMs: INVITE.expiresAtMs });
    await vi.advanceTimersByTimeAsync(2_100);
    await view.findByText(text);
    expect(view.queryByText('Device paired')).toBeNull();
    expect(view.queryByText(/Nothing was enrolled/)).toBeNull();
    expect(view.getByRole('button', { name: 'New link' })).toBeEnabled();
  });

  // Answers can arrive out of the host's order; what the modal shows never
  // moves backward. A confirmation that lost its access stays ended.
  // Another owner view approves while this Allow is in flight, a poll reads
  // it confirmed, and the device then loses its access: the Allow's refusal
  // names that, and the modal shows it, not "Device paired".
  it.each([
    ['pairing_access_ended', 'This device was paired, and its access has since ended or expired. Choose New link to pair it again.'],
    ['pairing_device_removed', 'This device was paired, and its access was removed in Devices. Choose Restore or Forget on it in Devices, then choose New link.'],
  ])('shows the lost access an approval names after a poll said confirmed: %s', async (code, text) => {
    vi.useFakeTimers();
    setBindingMock('MintDevicePairing', async () => INVITE);
    const poll = setBindingMock('DevicePairingStatus', async () => ({ state: 'redeemed', verificationNumber: '135 791', expiresAtMs: INVITE.expiresAtMs }));
    let refuse!: () => void;
    setBindingMock('ConfirmDevicePairing', () => new Promise<void>((_, reject) => {
      refuse = () => reject(new TransportError(code, 'this device was allowed, and has since lost its access'));
    }));
    const view = renderModal();
    await verifyStage(view);
    await fireEvent.click(view.getByRole('button', { name: 'It matches — allow' }));
    poll.mockResolvedValue({ state: 'confirmed', expiresAtMs: INVITE.expiresAtMs });
    await vi.advanceTimersByTimeAsync(2_100);
    await view.findByText('Device paired');
    refuse();
    await view.findByText(text);
    expect(view.queryByText('Device paired')).toBeNull();
  });

  // A refusal that names the link's state shows on the modal only while the
  // modal follows the link and holds that same state; otherwise it is a toast.
  describe('a refusal the modal does not show', () => {
    const REMOVED = 'this device was allowed, and its access was removed in Devices';
    function refusingApproval() {
      let refuse!: (code: string) => void;
      setBindingMock('ConfirmDevicePairing', () => new Promise<void>((_, reject) => {
        refuse = (code) => reject(new TransportError(code, REMOVED));
      }));
      return (code: string) => refuse(code);
    }
    const toasts = () => getToasts().map((toast) => toast.message);

    it.each(['pairing_access_ended', 'pairing_device_removed'])('is a toast after Escape dismissed the modal: %s', async (code) => {
      vi.useFakeTimers();
      setBindingMock('MintDevicePairing', async () => INVITE);
      setBindingMock('DevicePairingStatus', async () => ({ state: 'redeemed', verificationNumber: '135 791', expiresAtMs: INVITE.expiresAtMs }));
      const refuse = refusingApproval();
      const onClose = vi.fn();
      const view = renderModal({ onClose });
      await verifyStage(view);
      await fireEvent.click(view.getByRole('button', { name: 'It matches — allow' }));
      await fireEvent.keyDown(document, { key: 'Escape' });
      expect(onClose).toHaveBeenCalledOnce();
      await view.rerender({ ...PROPS, open: false, onClose });
      refuse(code);
      await vi.advanceTimersByTimeAsync(0);
      expect(toasts()).toEqual([`Failed to allow the device: ${REMOVED}`]);
    });

    it('is a toast after Done dismissed the modal that a poll showed as paired', async () => {
      vi.useFakeTimers();
      setBindingMock('MintDevicePairing', async () => INVITE);
      const poll = setBindingMock('DevicePairingStatus', async () => ({ state: 'redeemed', verificationNumber: '135 791', expiresAtMs: INVITE.expiresAtMs }));
      const refuse = refusingApproval();
      const onClose = vi.fn();
      const view = renderModal({ onClose });
      await verifyStage(view);
      await fireEvent.click(view.getByRole('button', { name: 'It matches — allow' }));
      poll.mockResolvedValue({ state: 'confirmed', expiresAtMs: INVITE.expiresAtMs });
      await vi.advanceTimersByTimeAsync(2_100);
      await fireEvent.click(await view.findByRole('button', { name: 'Done' }));
      expect(onClose).toHaveBeenCalledOnce();
      await view.rerender({ ...PROPS, open: false, onClose });
      refuse('pairing_device_removed');
      await vi.advanceTimersByTimeAsync(0);
      expect(toasts()).toEqual([`Failed to allow the device: ${REMOVED}`]);
    });

    it('is a toast after Close dismissed the modal that showed the same ending', async () => {
      vi.useFakeTimers();
      setBindingMock('MintDevicePairing', async () => INVITE);
      const poll = setBindingMock('DevicePairingStatus', async () => ({ state: 'redeemed', verificationNumber: '135 791', expiresAtMs: INVITE.expiresAtMs }));
      const refuse = refusingApproval();
      const onClose = vi.fn();
      const view = renderModal({ onClose });
      await verifyStage(view);
      await fireEvent.click(view.getByRole('button', { name: 'It matches — allow' }));
      poll.mockResolvedValue({ state: 'deviceRemoved', expiresAtMs: INVITE.expiresAtMs });
      await vi.advanceTimersByTimeAsync(2_100);
      await fireEvent.click(await view.findByRole('button', { name: 'Close' }));
      expect(onClose).toHaveBeenCalledOnce();
      await view.rerender({ ...PROPS, open: false, onClose });
      refuse('pairing_device_removed');
      await vi.advanceTimersByTimeAsync(0);
      expect(toasts()).toEqual([`Failed to allow the device: ${REMOVED}`]);
    });

    // The device's access ended, and it was then removed: the ended screen
    // says New link, which a removed device cannot use.
    it('is a toast when the modal holds another ending of the same tier', async () => {
      vi.useFakeTimers();
      setBindingMock('MintDevicePairing', async () => INVITE);
      const poll = setBindingMock('DevicePairingStatus', async () => ({ state: 'redeemed', verificationNumber: '135 791', expiresAtMs: INVITE.expiresAtMs }));
      const refuse = refusingApproval();
      const view = renderModal();
      await verifyStage(view);
      await fireEvent.click(view.getByRole('button', { name: 'It matches — allow' }));
      poll.mockResolvedValue({ state: 'accessEnded', expiresAtMs: INVITE.expiresAtMs });
      await vi.advanceTimersByTimeAsync(2_100);
      await view.findByText('This device was paired, and its access has since ended or expired. Choose New link to pair it again.');
      refuse('pairing_device_removed');
      await vi.advanceTimersByTimeAsync(0);
      expect(toasts()).toEqual([`Failed to allow the device: ${REMOVED}`]);
    });

    it('is not a toast when the modal shows the refusal\'s own ending', async () => {
      vi.useFakeTimers();
      setBindingMock('MintDevicePairing', async () => INVITE);
      setBindingMock('DevicePairingStatus', async () => ({ state: 'redeemed', verificationNumber: '135 791', expiresAtMs: INVITE.expiresAtMs }));
      const refuse = refusingApproval();
      const view = renderModal();
      await verifyStage(view);
      await fireEvent.click(view.getByRole('button', { name: 'It matches — allow' }));
      refuse('pairing_device_removed');
      await view.findByText('This device was paired, and its access was removed in Devices. Choose Restore or Forget on it in Devices, then choose New link.');
      expect(toasts()).toEqual([]);
    });
  });

  it('keeps the ended access when a late poll or a late approval reply says confirmed', async () => {
    vi.useFakeTimers();
    setBindingMock('MintDevicePairing', async () => INVITE);
    const REDEEMED = { state: 'redeemed', verificationNumber: '135 791', expiresAtMs: INVITE.expiresAtMs };
    const poll = setBindingMock('DevicePairingStatus', async () => REDEEMED);
    let approve!: () => void;
    setBindingMock('ConfirmDevicePairing', () => new Promise<void>((done) => { approve = done; }));
    const view = renderModal();
    await verifyStage(view);
    await fireEvent.click(view.getByRole('button', { name: 'It matches — allow' }));
    // A poll that read the link while it was confirmed is still in flight
    // when a later one finds its access removed.
    let late!: (value: unknown) => void;
    poll.mockImplementationOnce(() => new Promise((done) => { late = done; }));
    await vi.advanceTimersByTimeAsync(2_000);
    poll.mockResolvedValue({ state: 'accessEnded', expiresAtMs: INVITE.expiresAtMs });
    await vi.advanceTimersByTimeAsync(2_000);
    const ended = 'This device was paired, and its access has since ended or expired. Choose New link to pair it again.';
    await view.findByText(ended);
    late({ state: 'confirmed', expiresAtMs: INVITE.expiresAtMs });
    approve();
    await vi.advanceTimersByTimeAsync(10_000);
    expect(view.getByText(ended)).toBeTruthy();
    expect(view.queryByText('Device paired')).toBeNull();
  });

  // The share stage follows every answer, not only a redemption.
  it.each([
    ['confirmed', 'Device paired'],
    ['accessEnded', 'This device was paired, and its access has since ended or expired. Choose New link to pair it again.'],
    ['deviceRemoved', 'This device was paired, and its access was removed in Devices. Choose Restore or Forget on it in Devices, then choose New link.'],
  ])('leaves the shared link when the poll says %s', async (state, text) => {
    vi.useFakeTimers();
    setBindingMock('MintDevicePairing', async () => INVITE);
    const poll = setBindingMock('DevicePairingStatus', async () => ({ state: 'pending', expiresAtMs: INVITE.expiresAtMs }));
    const view = renderModal();
    await fireEvent.click(await view.findByRole('button', { name: /Phone or tablet/ }));
    await view.findByLabelText('Pairing link');
    poll.mockResolvedValue({ state, expiresAtMs: INVITE.expiresAtMs });
    await vi.advanceTimersByTimeAsync(2_100);
    await view.findByText(text);
    expect(view.queryByLabelText('Pairing link')).toBeNull();
    const calls = poll.mock.calls.length;
    await vi.advanceTimersByTimeAsync(10_000);
    expect(poll.mock.calls).toHaveLength(calls);
  });

  it('does not complete a reopened modal with an approval sent before it closed', async () => {
    vi.useFakeTimers();
    setBindingMock('MintDevicePairing', async () => INVITE);
    setBindingMock('DevicePairingStatus', async () => ({ state: 'redeemed', verificationNumber: '135 791', expiresAtMs: INVITE.expiresAtMs }));
    let resolve!: () => void;
    setBindingMock('ConfirmDevicePairing', () => new Promise<void>((done) => { resolve = done; }));
    const view = renderModal();
    await verifyStage(view);
    await fireEvent.click(view.getByRole('button', { name: 'It matches — allow' }));
    await reopen(view);
    resolve();
    await vi.advanceTimersByTimeAsync(0);
    expect(view.queryByText('Device paired')).toBeNull();
    expect(view.getByRole('button', { name: /Phone or tablet/ })).toBeEnabled();
  });

  it('does not close a reopened modal with a cancellation sent before it closed', async () => {
    setBindingMock('MintDevicePairing', async () => INVITE);
    setBindingMock('DevicePairingStatus', async () => ({ state: 'pending', expiresAtMs: INVITE.expiresAtMs }));
    let resolve!: () => void;
    setBindingMock('CancelDevicePairing', () => new Promise<void>((done) => { resolve = done; }));
    const onClose = vi.fn();
    const view = renderModal({ onClose });
    await fireEvent.click(await view.findByRole('button', { name: /Phone or tablet/ }));
    await view.findByLabelText('Pairing link');
    await fireEvent.click(view.getByRole('button', { name: 'Cancel link' }));
    await reopen(view, onClose);
    resolve();
    await new Promise((done) => setTimeout(done, 0));
    expect(onClose).not.toHaveBeenCalled();
  });

  it('does not move a newer link to the comparison with a poll of the previous one', async () => {
    vi.useFakeTimers();
    setBindingMock('MintDevicePairing', async () => INVITE);
    let resolve!: (status: { state: string; verificationNumber: string; expiresAtMs: number }) => void;
    const poll = setBindingMock('DevicePairingStatus', async () => ({ state: 'pending', expiresAtMs: INVITE.expiresAtMs }));
    poll.mockImplementationOnce(() => new Promise((done) => { resolve = done; }));
    const view = renderModal();
    await fireEvent.click(await view.findByRole('button', { name: /Phone or tablet/ }));
    await view.findByLabelText('Pairing link');
    await vi.advanceTimersByTimeAsync(2_100);
    await reopen(view);
    await fireEvent.click(view.getByRole('button', { name: /Phone or tablet/ }));
    await view.findByLabelText('Pairing link');
    resolve({ state: 'redeemed', verificationNumber: '999 999', expiresAtMs: INVITE.expiresAtMs });
    await vi.advanceTimersByTimeAsync(0);
    expect(view.queryByText('999 999')).toBeNull();
    expect(view.getByLabelText('Pairing link')).toBeTruthy();
  });
});

describe('<PairDeviceModal> across a hello refresh', () => {
  afterEach(() => {
    __setTransportHelloForTest(null);
  });

  it('keeps the shared link when a reconnect republishes the hello with new capabilities', async () => {
    __setTransportHelloForTest(LEGACY_HELLO);
    setBindingMock('MintDevicePairing', async () => INVITE);
    setBindingMock('DevicePairingStatus', async () => ({ linkId: 'link-1', state: 'pending', expiresAtMs: INVITE.expiresAtMs }));
    const networks = setBindingMock('GetNetworkSettings', async () => ({ bindAll: true }));
    const view = renderModal();
    await fireEvent.click(await view.findByRole('button', { name: /Phone or tablet/ }));
    await view.findByLabelText('Pairing link');
    // The backend came back able to name networks. The list loads; the
    // link somebody may already be scanning does not disappear.
    __setTransportHelloForTest({ ...LEGACY_HELLO, capabilities: ['pairing.networks.v1'], serverTimeMs: 1 });
    await waitFor(() => expect(networks).toHaveBeenCalledTimes(1));
    expect(view.getByLabelText('Pairing link')).toBeTruthy();
  });
});

describe('<PairDeviceModal> passkey setup mode', () => {
  beforeEach(() => {
    __setTransportHelloForTest(LEGACY_HELLO);
  });

  afterEach(() => {
    __setTransportHelloForTest(null);
    vi.useRealTimers();
  });

  it('auto-mints for a single passkey host, opens in browser, and confirms with passkey copy', async () => {
    vi.useFakeTimers();
    const passkeyInvite = {
      linkId: 'link-pk-1',
      url: 'https://mac.tail1234.ts.net/#pair=xyz',
      expiresAtMs: Date.now() + 300_000,
    };
    const mint = setBindingMock('MintPasskeySetupPairing', async () => passkeyInvite);
    const openExternal = setBindingMock('OpenExternalURL', async () => undefined);
    let redeemed = false;
    setBindingMock('DevicePairingStatus', async () =>
      redeemed
        ? { linkId: 'link-pk-1', state: 'redeemed', verificationNumber: '654 321', deviceLabel: 'Safari', expiresAtMs: passkeyInvite.expiresAtMs }
        : { linkId: 'link-pk-1', state: 'pending', expiresAtMs: passkeyInvite.expiresAtMs },
    );
    const confirm = setBindingMock('ConfirmDevicePairing', async () => undefined);
    const view = render(PairDeviceModal, {
      props: {
        open: true,
        remoteReachable: true,
        canEnrollOwnDevice: null,
        passkeyHosts: [{ rpId: 'mac.tail1234.ts.net', url: 'https://mac.tail1234.ts.net/', source: 'tailnet', current: false }],
        onClose: () => {},
        onChanged: () => {},
      },
    });

    await vi.waitFor(() => expect(mint).toHaveBeenCalledWith('mac.tail1234.ts.net'));
    expect(((await view.findByLabelText('Pairing link')) as HTMLInputElement).value).toBe(passkeyInvite.url);
    await fireEvent.click(await view.findByRole('button', { name: 'Open in browser' }));
    expect(openExternal).toHaveBeenCalledWith(passkeyInvite.url);

    redeemed = true;
    await vi.advanceTimersByTimeAsync(2_100);
    await vi.waitFor(() => view.getByText('654 321'));
    await fireEvent.click(view.getByRole('button', { name: 'It matches — allow' }));
    await vi.waitFor(() => expect(confirm).toHaveBeenCalledWith('link-pk-1'));
    await vi.waitFor(() => view.getByText(/Tap Save a passkey in that browser/));
  });

  it('lets the user choose between Tailscale and custom domain when both are active', async () => {
    const passkeyInvite = {
      linkId: 'link-pk-2',
      url: 'https://ao.example.test/#pair=xyz',
      expiresAtMs: Date.now() + 300_000,
    };
    const mint = setBindingMock('MintPasskeySetupPairing', async () => passkeyInvite);
    setBindingMock('DevicePairingStatus', async () => ({
      linkId: 'link-pk-2',
      state: 'pending',
      expiresAtMs: passkeyInvite.expiresAtMs,
    }));
    const view = render(PairDeviceModal, {
      props: {
        open: true,
        remoteReachable: true,
        canEnrollOwnDevice: null,
        passkeyHosts: [
          { rpId: 'mac.tail1234.ts.net', url: 'https://mac.tail1234.ts.net/', source: 'tailnet', current: false },
          { rpId: 'ao.example.test', url: 'https://ao.example.test/', source: 'canonical', current: false },
        ],
        onClose: () => {},
        onChanged: () => {},
      },
    });

    expect(mint).not.toHaveBeenCalled();
    await fireEvent.click(await view.findByRole('button', { name: /ao\.example\.test/ }));
    await vi.waitFor(() => expect(mint).toHaveBeenCalledWith('ao.example.test'));
    expect(((await view.findByLabelText('Pairing link')) as HTMLInputElement).value).toBe(passkeyInvite.url);
  });
});
