import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, waitFor } from '@testing-library/svelte';
import { within } from '@testing-library/svelte';
import SystemsSection, { REMOVE_ARM_MS } from './SystemsSection.svelte';
import { __setTransportHelloForTest } from '../../stores/transportStatus.svelte';
import { backendNickname } from '../../stores/attachedBackends.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { resetRunMode, setRunMode } from '../../../test/runMode';
import { pairWithScopes, resetToLocalPage } from '../../../test/helpers/scopes';
import { SCOPES } from '../../transport/scopes';
import { stageBackend } from '../../../test/helpers/backends';
import { hasPairedSession } from '../../transport/deviceSession';
import {
  storeBackendEndpoint,
  storedBackendEndpoint,
} from '../../transport/homeEndpoint';
import { getToasts } from '../../stores/toast.svelte';
import { HOME_BACKEND } from '../../transport/backendKey';
import { detachBackend } from '../../transport/backends';
import { getSettingsSection } from '../../stores/settingsOverlay.svelte';
import { requestAddDeviceFlow, takeAddDeviceFlow } from '../../stores/addDevice.svelte';

const LAPTOP = {
  id: 'laptop',
  backendId: '99999999-8888-4777-8666-555555555555',
  name: 'Laptop',
  nickname: '',
  endpoint: 'https://laptop.example:8123',
  lastReachedMs: 0,
};

/** Expands a computer's row and opens its More options, where Remove, the ID and the nickname live. */
async function openRow(row: HTMLElement): Promise<ReturnType<typeof within>> {
  const scope = within(row);
  const toggle = scope.getByTestId('computer-row-toggle');
  if (toggle.getAttribute('aria-expanded') !== 'true') await fireEvent.click(toggle);
  const details = scope.getByTestId('computer-row-details') as HTMLDetailsElement;
  if (!details.open) await fireEvent.click(within(details).getByText('More options'));
  await waitFor(() => expect(details.open).toBe(true));
  return scope;
}

describe('<SystemsSection>', () => {
  beforeEach(() => {
    __setTransportHelloForTest(null);
    resetRunMode();
    setBindingMock('DiscoverComputers', async () => []);
    setBindingMock('ListAgentComputers', async () => []);
    setBindingMock('GetDeviceName', async () => ({ name: 'Mac', editable: true }));
  });

  afterEach(() => {
    cleanup();
    __setTransportHelloForTest(null);
    resetRunMode();
  });

  it('lists attached systems with live reachability', async () => {
    const staged = stageBackend({ status: 'reconnecting' });
    setBindingMock('ListBackends', async () => [LAPTOP]);
    const { findByTestId, getByTestId } = render(SystemsSection);
    const row = await findByTestId('attached-system');
    expect(row.textContent).toMatch(/Laptop/);
    expect(row.textContent).toMatch(/Offline/);
    staged.setStatus('connected');
    await waitFor(() => expect(getByTestId('attached-system').textContent).toMatch(/Connected/));
  });

  it('shows the empty state once the list has answered', async () => {
    setBindingMock('ListBackends', async () => []);
    const { findByTestId, queryByRole } = render(SystemsSection);
    expect(await findByTestId('systems-empty')).toBeTruthy();
    expect(queryByRole('button', { name: 'Allow a device to connect' })).toBeNull();
  });

  // The service lifetime is stated per platform rather than promised.
  it('says when a headless service keeps running after logout', async () => {
    setBindingMock('ListBackends', async () => []);
    const { findByTestId } = render(SystemsSection);
    const lifetime = (await findByTestId('headless-lifetime')).textContent ?? '';
    expect(lifetime).toContain('loginctl enable-linger $USER');
    expect(lifetime).toContain('macOS');
    expect(lifetime).not.toContain('stays running after you disconnect');
  });

  it('starts a pairing from a link and shows the verification number until confirmed', async () => {
    setBindingMock('ListBackends', async () => []);
    const add = setBindingMock('AddBackend', async () => ({
      id: 'laptop', name: 'Laptop', endpoint: LAPTOP.endpoint, verificationNumber: '73',
    }));
    const { getByLabelText, getByText, findByTestId } = render(SystemsSection);
    await fireEvent.input(getByLabelText('Computer address or pairing link'), { target: { value: ' https://laptop.example/pair#t ' } });
    await fireEvent.click(getByText('Connect'));
    await waitFor(() => expect(add).toHaveBeenCalledWith('https://laptop.example/pair#t'));
    const pending = await findByTestId('pending-attachment');
    expect(pending.textContent).toMatch(/Waiting for Laptop/);
    expect(pending.textContent).toMatch(/73/);
  });

  it('cancels a pending pairing without arming, through the same removal path', async () => {
    setBindingMock('ListBackends', async () => []);
    setBindingMock('AddBackend', async () => ({
      id: 'laptop', name: 'Laptop', endpoint: LAPTOP.endpoint, verificationNumber: '73',
    }));
    const remove = setBindingMock('RemoveBackend', async () => {});
    const { getByLabelText, getByText, findByTestId, queryByTestId } = render(SystemsSection);
    await fireEvent.input(getByLabelText('Computer address or pairing link'), { target: { value: 'https://laptop.example/pair#t' } });
    await fireEvent.click(getByText('Connect'));
    const pending = await findByTestId('pending-attachment');
    await fireEvent.click(within(pending).getByText('Cancel'));
    await waitFor(() => expect(remove).toHaveBeenCalledWith('laptop', false));
    await waitFor(() => expect(queryByTestId('pending-attachment')).toBeNull());
  });

  it('keeps a failed address editable and clears its inline error after retry', async () => {
    __setTransportHelloForTest({ backendId: 'mac', backendName: 'Mac', capabilities: ['pairing.nearby.v1'], protocolVersion: PROTOCOL_VERSION, serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0 });
    setBindingMock('DiscoverComputers', async () => []);
    setBindingMock('ListBackends', async () => []);
    const add = setBindingMock('AddBackend', async () => { throw new Error('Open Allow a device to connect on this computer first.'); });
    const view = render(SystemsSection);
    const input = view.getByLabelText('Computer address or pairing link');
    await fireEvent.input(input, { target: { value: 'workstation.ts.net' } });
    await fireEvent.submit(input.closest('form')!);
    expect(await view.findByRole('alert')).toHaveTextContent('Open Allow a device to connect');
    expect(input).toBeEnabled();
    expect(input).toHaveValue('workstation.ts.net');
    add.mockResolvedValue({ id: 'laptop', name: 'Laptop', endpoint: LAPTOP.endpoint, verificationNumber: '73' });
    await fireEvent.submit(input.closest('form')!);
    await view.findByTestId('pending-attachment');
    expect(view.queryByRole('alert')).toBeNull();
    expect(input).toHaveValue('');
  });

  // A number waiting to be compared is the first thing on the page: the
  // other computer times out while this one scrolls.
  it('pins a pairing waiting on a number above everything else', async () => {
    stageBackend({ id: HOME_BACKEND, name: 'Mac' });
    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    setBindingMock('AddBackend', async () => ({
      id: 'desk', name: 'Desk', endpoint: 'https://desk.example', verificationNumber: '481516',
    }));
    const view = render(SystemsSection);
    await view.findByTestId('attached-system');
    expect(view.queryByTestId('systems-needs-you')).toBeNull();
    await fireEvent.input(view.getByLabelText('Computer address or pairing link'), { target: { value: 'https://desk.example/pair#t' } });
    await fireEvent.click(view.getByText('Connect'));
    const pinned = await view.findByTestId('systems-needs-you');
    expect(pinned).toHaveTextContent('Needs you');
    expect(within(pinned).getByTestId('pending-attachment')).toHaveTextContent('481516');
    const section = view.getByTestId('systems-section');
    expect(section.firstElementChild).toBe(pinned);
    for (const later of [view.getByTestId('home-computer'), view.getByTestId('attached-system')]) {
      expect(pinned.compareDocumentPosition(later) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    }
  });

  it('keeps this computer apart from the others on the desktop', async () => {
    stageBackend({ id: HOME_BACKEND, name: 'Mac' });
    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    const view = render(SystemsSection);
    const others = (await view.findByTestId('attached-system')).parentElement!;
    const home = view.getByTestId('home-computer');
    expect(others.contains(home)).toBe(false);
    expect(home).toHaveTextContent('This computer');
  });

  describe('Add computer', () => {
    async function openSheet(view: Pick<ReturnType<typeof within>, 'getByRole' | 'findByTestId'>): Promise<ReturnType<typeof within>> {
      await fireEvent.click(view.getByRole('button', { name: 'Add computer' }));
      return within(await view.findByTestId('add-device-sheet'));
    }

    it('offers every flow on a desktop that may pair here', async () => {
      stageBackend({ id: HOME_BACKEND, name: 'Mac' });
      setBindingMock('ListBackends', async () => []);
      const view = render(SystemsSection);
      const sheet = await openSheet(view);
      for (const name of [/^Phone or tablet/, /^Another computer/, /^Server over SSH/, /^Manual or headless/]) {
        expect(sheet.getByRole('button', { name })).toBeInTheDocument();
      }
    });

    // A frontend-only window has no computer of its own attached, so there
    // is no Access & network here to pair a phone on.
    it('offers no phone without this computer attached', async () => {
      setRunMode('frontend');
      setBindingMock('ListBackends', async () => []);
      const view = render(SystemsSection);
      // The list's answer syncs the registry; then this computer is gone.
      await view.findByTestId('systems-empty');
      detachBackend(HOME_BACKEND);
      const sheet = await openSheet(view);
      expect(sheet.queryByRole('button', { name: /^Phone or tablet/ })).toBeNull();
      expect(sheet.getByRole('button', { name: /^Another computer/ })).toBeInTheDocument();
      expect(view.queryByRole('button', { name: 'Let another computer find this one →' })).toBeNull();
    });

    it('opens SSH setup from the sheet', async () => {
      setBindingMock('ListBackends', async () => []);
      const view = render(SystemsSection);
      await fireEvent.click((await openSheet(view)).getByRole('button', { name: /^Server over SSH/ }));
      expect(await view.findByRole('dialog', { name: 'Connect over SSH' })).toBeInTheDocument();
    });

    it('opens the headless steps and focuses the address for Manual', async () => {
      setBindingMock('ListBackends', async () => []);
      const view = render(SystemsSection);
      const headless = view.getByTestId('headless-setup') as HTMLDetailsElement;
      expect(headless.open).toBe(false);
      await fireEvent.click((await openSheet(view)).getByRole('button', { name: /^Manual or headless/ }));
      await waitFor(() => expect(headless.open).toBe(true));
      await waitFor(() => expect(document.activeElement).toBe(view.getByLabelText('Computer address or pairing link')));
    });

    it('sends a phone to Access & network, where pairing and its network live', async () => {
      stageBackend({ id: HOME_BACKEND, name: 'Mac' });
      setBindingMock('ListBackends', async () => []);
      const view = render(SystemsSection);
      await fireEvent.click((await openSheet(view)).getByRole('button', { name: /^Phone or tablet/ }));
      expect(getSettingsSection()).toBe('remote');
      expect(takeAddDeviceFlow()).toBe('phone');
    });

    it('runs the flow Access & network sent here when the page opens', async () => {
      setBindingMock('ListBackends', async () => []);
      requestAddDeviceFlow('ssh');
      const ssh = render(SystemsSection);
      expect(await ssh.findByRole('dialog', { name: 'Connect over SSH' })).toBeInTheDocument();
      // Taken once: the next visit opens on the page alone.
      ssh.unmount();
      const again = render(SystemsSection);
      await again.findByTestId('agent-computers');
      expect(again.queryByRole('dialog', { name: 'Connect over SSH' })).toBeNull();
    });
  });

  it('detaches only on the second press', async () => {
    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    const remove = setBindingMock('RemoveBackend', async () => {});
    const { getByText, findByTestId, queryByTestId } = render(SystemsSection);
    await fireEvent.click((await openRow(await findByTestId('attached-system'))).getByText('Remove'));
    expect(remove).not.toHaveBeenCalled();
    await fireEvent.click(getByText('Confirm remove'));
    await waitFor(() => expect(remove).toHaveBeenCalledWith('laptop', false));
    await waitFor(() => expect(queryByTestId('attached-system')).toBeNull());
  });

  it.each([
    ['agent thread requests are open', 'thread_requests_open', 'spawn tok-1 is still open there. Confirm to forget it anyway', /still open there/],
    [
      'forgetting discards completions held for archived conversations',
      'remote_completions_held',
      '1 finished job held for an archived conversation will be discarded. Confirm to forget the computer anyway.',
      /1 finished job held for an archived conversation will be discarded/,
    ],
  ])('carries the abandon the host asked for when %s', async (_case, code, message, toast) => {
    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    const remove = setBindingMock('RemoveBackend', async (_id: string, abandon: boolean) => {
      if (!abandon) throw Object.assign(new Error(message), { code });
    });
    const { getByText, findByTestId, queryByTestId } = render(SystemsSection);
    await fireEvent.click((await openRow(await findByTestId('attached-system'))).getByText('Remove'));
    await fireEvent.click(getByText('Confirm remove'));
    await waitFor(() => expect(remove).toHaveBeenCalledWith('laptop', false));
    // The refusal is shown and the button asks for the confirmation the
    // host named instead of repeating the call that cannot succeed.
    await waitFor(() => expect(getToasts()[0]?.message).toMatch(toast));
    await fireEvent.click(getByText('Forget anyway'));
    await waitFor(() => expect(remove).toHaveBeenCalledWith('laptop', true));
    await waitFor(() => expect(queryByTestId('attached-system')).toBeNull());
  });

  it('disarms an armed Remove after a few seconds', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      stageBackend();
      setBindingMock('ListBackends', async () => [LAPTOP]);
      const remove = setBindingMock('RemoveBackend', async () => {});
      const { getByTestId, findByTestId } = render(SystemsSection);
      const row = await findByTestId('attached-system');
      await fireEvent.click((await openRow(row)).getByText('Remove'));
      expect(within(getByTestId('attached-system')).getByText('Confirm remove')).toBeTruthy();
      await vi.advanceTimersByTimeAsync(REMOVE_ARM_MS - 1);
      expect(within(getByTestId('attached-system')).queryByText('Confirm remove')).not.toBeNull();
      await vi.advanceTimersByTimeAsync(1);
      expect(within(getByTestId('attached-system')).queryByText('Confirm remove')).toBeNull();
      // The click after the window arms again rather than removing.
      await fireEvent.click(within(getByTestId('attached-system')).getByText('Remove'));
      expect(remove).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
    }
  });

  // Forget anyway follows a refusal that says what forgetting discards: it
  // waits for the person to read it rather than disarming on a timer.
  it('keeps Forget anyway armed past the Remove window', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      stageBackend();
      setBindingMock('ListBackends', async () => [LAPTOP]);
      const remove = setBindingMock('RemoveBackend', async (_id: string, abandon: boolean) => {
        if (!abandon) throw Object.assign(new Error('spawn tok-1 is still open there. Confirm to forget it anyway'), { code: 'thread_requests_open' });
      });
      const view = render(SystemsSection);
      const row = () => within(view.getByTestId('attached-system'));
      await openRow(view.getByTestId('attached-system'));
      await fireEvent.click(row().getByText('Remove'));
      await fireEvent.click(row().getByText('Confirm remove'));
      await vi.waitFor(() => expect(row().queryByText('Forget anyway')).not.toBeNull());
      await vi.advanceTimersByTimeAsync(REMOVE_ARM_MS * 3);
      await fireEvent.click(row().getByText('Forget anyway'));
      await vi.waitFor(() => expect(remove).toHaveBeenCalledWith('laptop', true));
    } finally {
      vi.useRealTimers();
    }
  });

  it('leaves no disarm timer behind when the page closes while armed', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      stageBackend();
      setBindingMock('ListBackends', async () => [LAPTOP]);
      const view = render(SystemsSection);
      await fireEvent.click((await openRow(await view.findByTestId('attached-system'))).getByText('Remove'));
      expect(vi.getTimerCount()).toBe(1);
      view.unmount();
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });

  // Agent remote access is configured per source computer; the picker for
  // it appears only when there is more than one computer to pick.
  it('asks whose agents get remote tools only when there is a choice', async () => {
    setBindingMock('ListBackends', async () => []);
    const single = render(SystemsSection);
    expect(await single.findByTestId('agent-computers')).toBeTruthy();
    expect(single.queryByRole('combobox', { name: 'Agents on' })).toBeNull();
    single.unmount();

    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    const several = render(SystemsSection);
    const picker = await several.findByRole('combobox', { name: 'Agents on' }) as HTMLSelectElement;
    expect(picker.value).toBe(HOME_BACKEND);
  });

  it('saves a frontend nickname without renaming the host profile', async () => {
    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    const rename = setBindingMock('RenameBackend', async () => {});
    const { findByTestId } = render(SystemsSection);
    const row = await openRow(await findByTestId('attached-system'));
    await fireEvent.click(row.getByText('Nickname'));
    await fireEvent.input(row.getByLabelText('Nickname'), { target: { value: 'Work laptop' } });
    await fireEvent.submit(row.getByLabelText('Nickname').closest('form')!);
    await waitFor(() => expect(backendNickname('laptop')).toBe('Work laptop'));
    expect(rename).not.toHaveBeenCalled();
    expect((await findByTestId('attached-system')).textContent).toMatch(/Work laptop/);
    await fireEvent.click(row.getByText('Nickname'));
    await fireEvent.input(row.getByLabelText('Nickname'), { target: { value: 'Discarded' } });
    await fireEvent.click(row.getByText('Cancel'));
    expect(backendNickname('laptop')).toBe('Work laptop');
    await fireEvent.click(row.getByText('Nickname'));
    await fireEvent.keyDown(row.getByLabelText('Nickname'), { key: 'Escape' });
    expect(row.queryByLabelText('Nickname')).toBeNull();
    await fireEvent.click(row.getByText('Nickname'));
    await fireEvent.input(row.getByLabelText('Nickname'), { target: { value: '' } });
    await fireEvent.submit(row.getByLabelText('Nickname').closest('form')!);
    await waitFor(() => expect(backendNickname('laptop')).toBe(''));

  });

  // Each paired computer's card carries its connection details beside its
  // other controls; this computer's own card has none (its addresses are
  // its listeners, not a pairing).
  it('mounts connection details in each paired computer card, not this computer\'s', async () => {
    stageBackend({ id: HOME_BACKEND, name: 'Mac' });
    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    const view = render(SystemsSection);
    const paired = await openRow(await view.findByTestId('attached-system'));
    expect(paired.getByTestId('computer-connection')).toHaveTextContent('Connection details');
    const home = await openRow(view.getByTestId('home-computer'));
    expect(home.queryByTestId('computer-connection')).toBeNull();
  });

  // A workflow's `computer:` names a computer by this ID, so each row offers
  // it to copy: this computer's and every paired one's.
  it('shows a copyable ID for this computer and each paired one', async () => {
    const HOME_UUID = '11111111-2222-4333-8444-555555555555';
    stageBackend({ id: HOME_BACKEND, name: 'Mac', backendId: HOME_UUID });
    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    const writeText = vi.fn(async (_text: string) => {});
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true, writable: true });
    try {
      const view = render(SystemsSection);
      const home = await openRow(view.getByTestId('home-computer'));
      expect(home.getByTestId('computer-id')).toHaveTextContent(HOME_UUID);
      const paired = await openRow(await view.findByTestId('attached-system'));
      expect(paired.getByTestId('computer-id')).toHaveTextContent(LAPTOP.backendId);

      await fireEvent.click(paired.getByRole('button', { name: 'Copy computer ID' }));
      await waitFor(() => expect(writeText).toHaveBeenCalledWith(LAPTOP.backendId));
      await fireEvent.click(home.getByRole('button', { name: 'Copy computer ID' }));
      await waitFor(() => expect(writeText).toHaveBeenLastCalledWith(HOME_UUID));

      // A refused write is said, not swallowed.
      writeText.mockRejectedValueOnce(new DOMException('denied', 'NotAllowedError'));
      vi.spyOn(console, 'error').mockImplementation(() => {});
      await fireEvent.click(within(paired.getByTestId('computer-id')).getByRole('button'));
      await waitFor(() => expect(getToasts().map((toast) => toast.message)).toContain('Failed to copy'));
    } finally {
      delete (navigator as { clipboard?: unknown }).clipboard;
    }
  });

  it('explains rather than loading in a --connect window', async () => {
    setRunMode('client');
    const list = setBindingMock('ListBackends', async () => []);
    const { getByTestId, queryByLabelText } = render(SystemsSection);
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(list).not.toHaveBeenCalled();
    expect(getByTestId('systems-section-unavailable')).toBeTruthy();
    expect(queryByLabelText('Pairing link')).toBeNull();
  });

  // The other realization. A phone holds the credential itself, so its
  // list is its own transport registry and its removal is the transport's
  // three stores rather than an RPC. It holds no `host` scope and must
  // ask this backend for nothing at all — the passive-load rule read from
  // the side where the answer is "there is nothing to ask".
  describe('on the phone shell', () => {
    beforeEach(async () => {
      localStorage.clear();
      vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
      // A phone is a paired device: full access, and never `host`.
      await pairWithScopes(SCOPES);
    });

    afterEach(() => {
      vi.unstubAllGlobals();
      resetToLocalPage();
      localStorage.clear();
    });

    it('lists the machines it attached, with live reachability, and asks the backend nothing', async () => {
      storeBackendEndpoint('laptop', LAPTOP.endpoint);
      const staged = stageBackend({ status: 'reconnecting' });
      const list = setBindingMock('ListBackends', async () => [LAPTOP]);
      const { findByTestId, getByTestId } = render(SystemsSection);

      const row = await findByTestId('attached-machine');
      expect(row.textContent).toMatch(/Laptop/);
      expect(row.textContent).not.toMatch(/laptop\.example:8123/);
      expect(row.textContent).toMatch(/Offline/);
      staged.setStatus('connected');
      await waitFor(() =>
        expect(getByTestId('attached-machine').textContent).toMatch(/Connected/),
      );
      // The host list is the desktop's profiles. A phone asking for it
      // would spend one refusal per open.
      expect(list).not.toHaveBeenCalled();
    });

    it('cancels a pending pairing by closing its slot, and says nothing about it', async () => {
      vi.useFakeTimers();
      try {
        const payload = { v: 1, backendId: 'laptop', backendName: 'Laptop', endpoint: LAPTOP.endpoint, token: 'invitation' };
        vi.stubGlobal('fetch', vi.fn(async (url: string) => String(url).endsWith('/auth/pair')
          ? new Response(JSON.stringify({ sessionId: 's-1', credential: 'c', verificationNumber: '123456' }))
          : new Response('not found', { status: 404 })));
        const { getByLabelText, getByText, queryByTestId, getByTestId } = render(SystemsSection);
        await fireEvent.input(getByLabelText('Pairing link'), {
          target: { value: `${LAPTOP.endpoint}/#pair=${btoa(JSON.stringify(payload)).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '')}` },
        });
        await fireEvent.click(getByText('Connect'));
        await vi.waitFor(() => expect(queryByTestId('pending-attachment')).not.toBeNull());
        expect(getByTestId('pending-attachment').textContent).toMatch(/123456/);
        expect(hasPairedSession('laptop')).toBe(true);
        await fireEvent.click(within(getByTestId('pending-attachment')).getByText('Cancel'));
        await vi.waitFor(() => expect(queryByTestId('pending-attachment')).toBeNull());
        expect(hasPairedSession('laptop')).toBe(false);
        expect(storedBackendEndpoint('laptop')).toBe('');
        // The activation wait wakes on its next tick and finds the pairing
        // withdrawn: a choice made here, not a confirmation that ran out.
        await vi.advanceTimersByTimeAsync(3_500);
        expect(getToasts().some((toast) => /not confirmed/.test(toast.message))).toBe(false);
      } finally {
        vi.useRealTimers();
      }
    });

    // A scan is the person choosing that computer: it connects without a
    // second tap, through the same submit the field uses.
    it('connects as soon as a pairing code is scanned', async () => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] });
      try {
        const payload = { v: 1, backendId: 'laptop', backendName: 'Laptop', endpoint: LAPTOP.endpoint, token: 'invitation' };
        const pairLink = `${LAPTOP.endpoint}/#pair=${btoa(JSON.stringify(payload)).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '')}`;
        const fetch = vi.fn(async (url: string) => String(url).endsWith('/auth/pair')
          ? new Response(JSON.stringify({ sessionId: 's-1', credential: 'c', verificationNumber: '123456' }))
          : new Response('not found', { status: 404 }));
        vi.stubGlobal('fetch', fetch);
        const { getByText, queryByTestId, getByTestId } = render(SystemsSection, { scanQr: async () => pairLink });
        await fireEvent.click(getByText('Scan'));
        await vi.waitFor(() => expect(queryByTestId('pending-attachment')).not.toBeNull());
        expect(getByTestId('pending-attachment').textContent).toMatch(/123456/);
        expect(fetch.mock.calls.some(([url]) => String(url).endsWith('/auth/pair'))).toBe(true);
        await fireEvent.click(within(getByTestId('pending-attachment')).getByText('Cancel'));
        await vi.waitFor(() => expect(queryByTestId('pending-attachment')).toBeNull());
        await vi.advanceTimersByTimeAsync(3_500);
      } finally {
        vi.useRealTimers();
      }
    });

    it('keeps an unreadable scan in the field with the reason, and a cancelled scan changes nothing', async () => {
      let answer: string | null = null;
      const { getByText, getByLabelText, findByRole } = render(SystemsSection, { scanQr: async () => answer });
      await fireEvent.click(getByText('Scan'));
      expect((getByLabelText('Pairing link') as HTMLInputElement).value).toBe('');
      answer = 'not a pairing link';
      await fireEvent.click(getByText('Scan'));
      expect((await findByRole('alert')).textContent).not.toBe('');
      expect((getByLabelText('Pairing link') as HTMLInputElement).value).toBe('not a pairing link');
    });

    // A phone has no computer of its own: its home pairing is one more row
    // in a flat list, removed like the others.
    it('lists its home pairing in the same flat list as the others', async () => {
      stageBackend({ id: HOME_BACKEND, name: 'Mac' });
      stageBackend();
      const view = render(SystemsSection);
      const home = view.getByTestId('home-computer');
      const laptop = view.getByTestId('attached-machine');
      expect(home.parentElement).toBe(laptop.parentElement);
      expect(home.compareDocumentPosition(laptop) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
      expect(home).not.toHaveTextContent('This computer');
      expect((await openRow(home)).getByRole('button', { name: 'Remove' })).toBeInTheDocument();
    });

    // Its only ways in are the form: Add computer goes there, and leaves
    // the keyboard down so Scan stays in view.
    it('takes Add computer straight to the form, without a sheet or the keyboard', async () => {
      const view = render(SystemsSection);
      const scroll = vi.spyOn(Element.prototype, 'scrollIntoView');
      try {
        await fireEvent.click(view.getByRole('button', { name: 'Add computer' }));
        await waitFor(() => expect(scroll).toHaveBeenCalled());
        expect(view.queryByTestId('add-device-sheet')).toBeNull();
        expect(document.activeElement).not.toBe(view.getByLabelText('Pairing link'));
        expect(view.getByRole('button', { name: 'Scan' })).toBeInTheDocument();
      } finally {
        scroll.mockRestore();
      }
    });

    it('detaches on the second press, taking the socket, the credential and the address', async () => {
      storeBackendEndpoint('laptop', LAPTOP.endpoint);
      localStorage.setItem(
        'agent-overflow:deviceSession:laptop',
        JSON.stringify({ sessionId: 's', credential: 'c', expiresAtMs: Date.now() + 60_000 }),
      );
      stageBackend();
      const { getByText, getByTestId, queryByTestId } = render(SystemsSection);

      await fireEvent.click((await openRow(getByTestId('attached-machine'))).getByText('Remove'));
      expect(queryByTestId('attached-machine')).not.toBeNull();
      await fireEvent.click(getByText('Confirm remove'));

      await waitFor(() => expect(queryByTestId('attached-machine')).toBeNull());
      expect(hasPairedSession('laptop')).toBe(false);
      expect(storedBackendEndpoint('laptop')).toBe('');
    });
  });
});
