// Settings → Devices → Access & network → Security: passkeys, and the
// phone's biometric confirmation beside them.
//
// The cases worth pinning are the ones where the block has to say
// something true that a simpler list would get wrong: a credential that
// outlived its domain, a counter anomaly, and a removal that ends no
// session. The registration ceremony itself is passkey.test.ts's subject.
import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render } from '@testing-library/svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { mockAttestationCredential, stubWebAuthn } from '../../../test/helpers/auth';
import { __resetPasskeyOfferForTest, setPasskeysAvailableFromBootstrap } from '../../transport/passkey';
import {
  __resetBiometricStepUpStateForTest,
  biometricStepUpSnapshot,
} from '../../transport/biometricStepUpState';
import type { BiometricKeyPlugin } from '../../native/plugins';
import { HOME_BACKEND } from '../../transport/backendKey';

const biometricBridge = vi.hoisted(() => ({
  current: null as BiometricKeyPlugin | null,
}));

vi.mock('../../native/plugins', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../native/plugins')>();
  return {
    ...actual,
    biometricKeyPlugin: async () => biometricBridge.current,
  };
});
import { __resetScopesForTest, setPageGrantsFromBootstrap } from '../../transport/scopes';
import { __setTransportHelloForTest } from '../../stores/transportStatus.svelte';
import { getToasts } from '../../stores/toast.svelte';
import PasskeysBlock from './PasskeysBlock.svelte';
import BiometricConfirmationRow from './BiometricConfirmationRow.svelte';
import PasskeysBlockOnComputer from './__tests__/PasskeysBlockOnComputer.svelte';
import { flushMicrotasks } from '../../../test/helpers/threadPane';

function passkey(overrides: Record<string, unknown> = {}) {
  return {
    id: 'pk-1',
    label: 'iPhone',
    createdAtMs: Date.now() - 86_400_000,
    lastUsedAtMs: Date.now() - 3_600_000,
    relyingPartyId: 'ao.example.com',
    usable: true,
    usableHere: true,
    cloneWarning: false,
    backedUp: true,
    transports: ['internal', 'hybrid'],
    ...overrides,
  };
}

function host(overrides: Record<string, unknown> = {}) {
  return {
    rpId: 'ao.example.com',
    url: 'https://ao.example.com/',
    source: 'canonical',
    current: true,
    ...overrides,
  };
}

/** A page that can run a ceremony, so `passkeysSupported()` is true. */
function installAuthenticator(): void {
  Object.defineProperty(window, 'PublicKeyCredential', {
    configurable: true,
    value: function PublicKeyCredential() {},
  });
  Object.defineProperty(navigator, 'credentials', {
    configurable: true,
    value: { create: () => Promise.resolve(null), get: () => Promise.resolve(null) },
  });
  setPasskeysAvailableFromBootstrap(true);
}

beforeEach(() => {
  installAuthenticator();
  setPageGrantsFromBootstrap(false);
  setBindingMock('ListPasskeyHosts', async () => [host()]);
});

afterEach(() => {
  cleanup();
  setPasskeysAvailableFromBootstrap(false);
  __resetScopesForTest();
  __setTransportHelloForTest(null);
  Reflect.deleteProperty(window, 'PublicKeyCredential');
  Reflect.deleteProperty(navigator, 'credentials');
  vi.restoreAllMocks();
});

describe('<PasskeysBlock>', () => {
  it('enables direct registration on a matching active passkey host', async () => {
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => [host({ current: true })]);
    const { findByText, getByRole } = render(PasskeysBlock);
    // The sentence is load-bearing: the control sits beside device revokes
    // that DO sign a device out, and a person reading the two together
    // would otherwise assume this one does too.
    await findByText(/Removing one does not sign any device out/);
    expect((getByRole('button', { name: 'Add a passkey' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('lists a credential with its relying party ID and metadata', async () => {
    setBindingMock('ListPasskeys', async () => [passkey({ relyingPartyId: 'mac.tail1234.ts.net' })]);
    setBindingMock('ListPasskeyHosts', async () => [
      host({ rpId: 'mac.tail1234.ts.net', url: 'https://mac.tail1234.ts.net/', source: 'tailnet', current: true }),
    ]);
    const { findByText, queryByTestId } = render(PasskeysBlock);
    await findByText('iPhone');
    await findByText(/mac\.tail1234\.ts\.net/);
    expect(queryByTestId('passkey-clone-warning')).toBeNull();
  });

  it('keeps an inactive credential and explains when it becomes available', async () => {
    setBindingMock('ListPasskeys', async () => [
      passkey({ usable: false, usableHere: false, relyingPartyId: 'old.example.com' }),
    ]);
    const { findByText } = render(PasskeysBlock);
    // Listed rather than hidden: the authenticator still offers it, so
    // hiding it would leave somebody unable to remove what they can see.
    await findByText(/Registered for old\.example\.com\. Available when that address is active\./);
  });

  it('notes when an active passkey belongs to a different active host', async () => {
    setBindingMock('ListPasskeys', async () => [
      passkey({ usable: true, usableHere: false, relyingPartyId: 'mac.tail1234.ts.net' }),
    ]);
    setBindingMock('ListPasskeyHosts', async () => [
      host({ rpId: 'mac.tail1234.ts.net', url: 'https://mac.tail1234.ts.net/', source: 'tailnet', current: false }),
      host({ rpId: 'ao.example.com', url: 'https://ao.example.com/', source: 'canonical', current: true }),
    ]);
    const { findByText } = render(PasskeysBlock);
    await findByText(/Works on mac\.tail1234\.ts\.net, not on this address\./);
  });

  it('shows a stalled counter as an anomaly, never as a refusal', async () => {
    setBindingMock('ListPasskeys', async () => [passkey({ cloneWarning: true })]);
    const { findByTestId, findByText } = render(PasskeysBlock);
    const warning = await findByTestId('passkey-clone-warning');
    expect(warning.textContent).toMatch(/It still works/);
    // And the credential is still a normal row with a normal control.
    await findByText('iPhone');
  });

  it('removes on the second click and never on the first', async () => {
    setBindingMock('ListPasskeys', async () => [passkey()]);
    const removed = setBindingMock('DeletePasskey', async () => true);
    const { findByRole } = render(PasskeysBlock);

    await fireEvent.click(await findByRole('button', { name: 'Remove' }));
    expect(removed).not.toHaveBeenCalled();

    await fireEvent.click(await findByRole('button', { name: 'Confirm remove' }));
    expect(removed).toHaveBeenCalledWith('pk-1');
  });

  it('asks for the registration and nothing else, and reports nothing when the prompt is dismissed', async () => {
    setBindingMock('ListPasskeys', async () => []);
    const begin = setBindingMock('BeginPasskeyRegistration', async () => ({
      ceremonyId: 'cer-1',
      options: { challenge: 'AQID' },
    }));
    const ceremony = setBindingMock('BeginPasskeyStepUp', async () => {
      throw new Error('must not be reached');
    });
    const before = getToasts().length;
    const { findByRole } = render(PasskeysBlock);

    const add = await findByRole('button', { name: 'Add a passkey' });
    await vi.waitFor(() => expect((add as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(add);
    await vi.waitFor(() => expect(begin).toHaveBeenCalledTimes(1));
    await vi.waitFor(() => expect((add as HTMLButtonElement).disabled).toBe(false));
    expect(ceremony).not.toHaveBeenCalled();
    expect(getToasts().slice(before)).toEqual([]);
  });

  it('finishes direct registration, shows confirmation toast, and reloads the new passkey row', async () => {
    const restoreWebAuthn = stubWebAuthn({
      create: vi.fn(async () => mockAttestationCredential('pk-new')),
    });
    try {
      let registered = false;
      setBindingMock('ListPasskeys', async () =>
        registered ? [passkey({ id: 'pk-new', label: 'MacBook Touch ID' })] : [],
      );
      setBindingMock('BeginPasskeyRegistration', async () => ({
        ceremonyId: 'cer-finish',
        options: {
          challenge: 'AQID',
          rp: { id: 'ao.example.com', name: 'Agent Overflow' },
          user: { id: 'BAUG', name: 'owner', displayName: 'Owner' },
          pubKeyCredParams: [{ type: 'public-key', alg: -7 }],
        },
      }));
      const finish = setBindingMock('FinishPasskeyRegistration', async () => {
        registered = true;
        return passkey({ id: 'pk-new', label: 'MacBook Touch ID' });
      });

      const { findByRole, findByText } = render(PasskeysBlock);
      const add = (await findByRole('button', { name: 'Add a passkey' })) as HTMLButtonElement;
      await vi.waitFor(() => expect(add.disabled).toBe(false));
      await fireEvent.click(add);

      await vi.waitFor(() => expect(finish).toHaveBeenCalledTimes(1));
      expect(finish.mock.calls[0]?.[0]).toBe('cer-finish');
      expect(finish.mock.calls[0]?.[1]).toMatchObject({ id: 'pk-new', type: 'public-key' });
      await findByText('MacBook Touch ID');
      expect(getToasts().at(-1)?.message).toContain('Added a passkey');
    } finally {
      restoreWebAuthn();
    }
  });

  it('reports a refusal the transport could not satisfy', async () => {
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('BeginPasskeyRegistration', async () => {
      throw new Error('needs a fresh proof');
    });
    const { findByRole } = render(PasskeysBlock);

    const add = await findByRole('button', { name: 'Add a passkey' });
    await vi.waitFor(() => expect((add as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(add);
    await vi.waitFor(() =>
      expect(getToasts().at(-1)?.message).toMatch(/^Failed to add a passkey:/),
    );
  });

  it('goes inert rather than absent when this backend has no active passkey host', async () => {
    setPasskeysAvailableFromBootstrap(false);
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => []);
    const begin = setBindingMock('BeginPasskeyRegistration', async () => {
      throw new Error('must not be reached');
    });
    const { findByRole, findByText } = render(PasskeysBlock);

    const add = await findByRole('button', { name: 'Add a passkey' });
    await findByText(/Passkeys need Tailscale with HTTPS, or a custom domain/);
    expect((add as HTMLButtonElement).disabled).toBe(true);
    await fireEvent.click(add);
    expect(begin).not.toHaveBeenCalled();
  });

  it('opens the passkey setup modal from the desktop host app when not on the HTTPS host', async () => {
    setPasskeysAvailableFromBootstrap(false);
    setPageGrantsFromBootstrap(false);
    __setTransportHelloForTest({
      backendId: 'mac', backendName: 'Mac', capabilities: [], protocolVersion: PROTOCOL_VERSION,
      serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
    });
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => [
      host({ rpId: 'mac.tail1234.ts.net', url: 'https://mac.tail1234.ts.net/', source: 'tailnet', current: false }),
    ]);
    const mint = setBindingMock('MintPasskeySetupPairing', async () => ({
      linkId: 'link-pk',
      url: 'https://mac.tail1234.ts.net/#pair=abc',
      expiresAtMs: Date.now() + 300_000,
    }));
    setBindingMock('DevicePairingStatus', async () => ({
      linkId: 'link-pk',
      state: 'pending',
      expiresAtMs: Date.now() + 300_000,
    }));

    const { findByRole, findByLabelText } = render(PasskeysBlock);
    const add = await findByRole('button', { name: 'Add a passkey' });
    await vi.waitFor(() => expect((add as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(add);

    await vi.waitFor(() => expect(mint).toHaveBeenCalledWith('mac.tail1234.ts.net'));
    expect(((await findByLabelText('Pairing link')) as HTMLInputElement).value).toBe('https://mac.tail1234.ts.net/#pair=abc');
    await findByRole('button', { name: 'Open in browser' });
  });

  it('directs a remote browser without a passkey on the HTTPS host to add the first one from the computer', async () => {
    setPageGrantsFromBootstrap(true);
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => [
      host({ rpId: 'mac.tail1234.ts.net', url: 'https://mac.tail1234.ts.net/', source: 'tailnet', current: true }),
    ]);
    const { findByText, getByRole } = render(PasskeysBlock);
    await findByText(/Add the first passkey for mac\.tail1234\.ts\.net from the computer running Agent Overflow\./);
    expect((getByRole('button', { name: 'Add a passkey' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('allows a remote browser that already has a usable passkey here to add another directly', async () => {
    setPageGrantsFromBootstrap(true);
    setBindingMock('ListPasskeys', async () => [
      passkey({ relyingPartyId: 'mac.tail1234.ts.net', usable: true, usableHere: true }),
    ]);
    setBindingMock('ListPasskeyHosts', async () => [
      host({ rpId: 'mac.tail1234.ts.net', url: 'https://mac.tail1234.ts.net/', source: 'tailnet', current: true }),
    ]);
    const begin = setBindingMock('BeginPasskeyRegistration', async () => ({
      ceremonyId: 'cer-2',
      options: { challenge: 'AQID' },
    }));
    const { findByRole } = render(PasskeysBlock);
    const add = await findByRole('button', { name: 'Add a passkey' });
    await vi.waitFor(() => expect((add as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(add);
    await vi.waitFor(() => expect(begin).toHaveBeenCalledTimes(1));
  });

  it('directs a remote browser on plain-HTTP LAN to the active HTTPS address', async () => {
    setPasskeysAvailableFromBootstrap(false);
    setPageGrantsFromBootstrap(true);
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => [
      host({ rpId: 'mac.tail1234.ts.net', url: 'https://mac.tail1234.ts.net/', source: 'tailnet', current: false }),
    ]);
    const { findByText, getByRole } = render(PasskeysBlock);
    await findByText(/Passkeys work over HTTPS\. Open https:\/\/mac\.tail1234\.ts\.net\/ to use or add passkeys\./);
    expect((getByRole('button', { name: 'Add a passkey' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('refreshes passkey hosts when refreshKey increments after Tailscale comes up', async () => {
    setPasskeysAvailableFromBootstrap(false);
    setPageGrantsFromBootstrap(false);
    let activeHosts: Array<ReturnType<typeof host>> = [];
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => activeHosts);

    const view = render(PasskeysBlock, { props: { refreshKey: 0 } });
    await view.findByText(/Passkeys need Tailscale with HTTPS, or a custom domain/);
    expect((view.getByRole('button', { name: 'Add a passkey' }) as HTMLButtonElement).disabled).toBe(true);

    // Tailscale HTTPS comes online and the parent disclosure re-opens.
    activeHosts = [host({ rpId: 'mac.tail1234.ts.net', url: 'https://mac.tail1234.ts.net/', source: 'tailnet', current: false })];
    await view.rerender({ refreshKey: 1 });
    await vi.waitFor(() =>
      expect((view.getByRole('button', { name: 'Add a passkey' }) as HTMLButtonElement).disabled).toBe(false),
    );
  });

  it('keeps refreshing on focus while setup modal is open and unarms after closing', async () => {
    setPasskeysAvailableFromBootstrap(false);
    setPageGrantsFromBootstrap(false);
    __setTransportHelloForTest({
      backendId: 'mac', backendName: 'Mac', capabilities: [], protocolVersion: PROTOCOL_VERSION,
      serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
    });
    const listPasskeys = setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => [
      host({ rpId: 'mac.tail1234.ts.net', url: 'https://mac.tail1234.ts.net/', source: 'tailnet', current: false }),
    ]);
    setBindingMock('MintPasskeySetupPairing', async () => ({
      linkId: 'link-1',
      url: 'https://mac.tail1234.ts.net/#pair=abc',
      expiresAtMs: Date.now() + 60_000,
    }));
    setBindingMock('CancelDevicePairing', async () => {});

    const { findByRole, queryByRole } = render(PasskeysBlock);
    const add = (await findByRole('button', { name: 'Add a passkey' })) as HTMLButtonElement;
    await vi.waitFor(() => {
      expect(listPasskeys).toHaveBeenCalledTimes(1);
      expect(add.disabled).toBe(false);
    });

    // Clicking Add opens the setup modal and arms focus refresh.
    await fireEvent.click(add);
    await vi.waitFor(() => expect(listPasskeys.mock.calls.length).toBeGreaterThanOrEqual(2));
    const callsBeforeFocus = listPasskeys.mock.calls.length;

    // First return to desktop (confirming the number) refreshes and stays armed
    // because the setup modal is still open.
    window.dispatchEvent(new Event('focus'));
    await vi.waitFor(() => expect(listPasskeys).toHaveBeenCalledTimes(callsBeforeFocus + 1));

    // Second return to desktop (after saving the passkey in the browser) also refreshes.
    window.dispatchEvent(new Event('focus'));
    await vi.waitFor(() => expect(listPasskeys).toHaveBeenCalledTimes(callsBeforeFocus + 2));

    // Closing the modal reloads, then a final focus return refreshes once and unarms.
    const cancelBtn = await findByRole('button', { name: 'Cancel link' });
    await fireEvent.click(cancelBtn);
    await vi.waitFor(() => expect(queryByRole('button', { name: 'Cancel link' })).toBeNull());
    const callsAfterClose = listPasskeys.mock.calls.length;
    expect(callsAfterClose).toBeGreaterThan(callsBeforeFocus + 2);

    window.dispatchEvent(new Event('focus'));
    await vi.waitFor(() => expect(listPasskeys).toHaveBeenCalledTimes(callsAfterClose + 1));

    // Subsequent window focus events after unarming must not keep firing RPCs.
    window.dispatchEvent(new Event('focus'));
    window.dispatchEvent(new Event('focus'));
    await flushMicrotasks();
    expect(listPasskeys).toHaveBeenCalledTimes(callsAfterClose + 1);
  });

  it('uses the settings computer passkey offer rather than HOME for legacy fallback', async () => {
    __resetPasskeyOfferForTest();
    setPasskeysAvailableFromBootstrap(true, HOME_BACKEND);
    setPasskeysAvailableFromBootstrap(false, 'remote-b');
    setPageGrantsFromBootstrap(false);
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => {
      throw new Error('unsupported on older backend');
    });

    const view = render(PasskeysBlockOnComputer, { props: { backend: 'remote-b' } });
    const add = (await view.findByRole('button', { name: 'Add a passkey' })) as HTMLButtonElement;
    await vi.waitFor(() => expect(add.disabled).toBe(true));

    // Flip: HOME false, remote-b true -> Add becomes enabled for remote-b.
    setPasskeysAvailableFromBootstrap(false, HOME_BACKEND);
    setPasskeysAvailableFromBootstrap(true, 'remote-b');
    await vi.waitFor(() => expect(add.disabled).toBe(false));
    __resetPasskeyOfferForTest();
  });

  it('disables Add and points to the remote HTTPS URL when viewing an attached computer whose proxied WS reports current: true', async () => {
    setBindingMock('ListPasskeyHosts', async () => [
      host({ rpId: 'remote-b.ts.net', url: 'https://remote-b.ts.net/', current: true }),
    ]);
    setBindingMock('ListPasskeys', async () => [
      passkey({ relyingPartyId: 'remote-b.ts.net', usable: true, usableHere: true }),
    ]);

    const view = render(PasskeysBlockOnComputer, { props: { backend: 'remote-b' } });
    await view.findByText(/Open https:\/\/remote-b\.ts\.net\/ to use or add passkeys\./);
    const add = view.getByRole('button', { name: 'Add a passkey' }) as HTMLButtonElement;
    expect(add.disabled).toBe(true);
  });

  it('renders native hardware biometric confirmation controls with enable and two-step remove', async () => {
    Object.defineProperty(window, 'Capacitor', {
      configurable: true,
      value: { isNativePlatform: () => true, getPlatform: () => 'android' },
    });
    let enrolled = false;
    const deleteKey = vi.fn(async () => ({ deleted: true }));
    biometricBridge.current = {
      isAvailable: vi.fn(async () => ({
        available: true,
        strongBoxSupported: true,
        reason: 'ok',
      })),
      hasKey: vi.fn(async () => ({ exists: enrolled, publicKeyThumbprint: enrolled ? 'thumb-s1' : undefined })),
      enrollKey: vi.fn(async () => ({
        candidateId: '0123456789abcdef0123456789abcdef',
        publicKeyJwk: '{"crv":"P-256","kty":"EC","x":"x","y":"y"}',
        publicKeyThumbprint: 'thumb-s1',
        signature: 'sig-1',
        keyLevel: 'strongbox' as const,
      })),
      commitEnrollment: vi.fn(async () => ({ committed: true })),
      discardEnrollment: vi.fn(async () => ({ discarded: true })),
      signChallenge: vi.fn(async () => ({ signature: 'sig-2' })),
      deleteKey,
    };
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('DeviceStepUpStatus', async () => ({
      enrolled,
      keyLevel: enrolled ? 'strongbox' : undefined,
      enrolledAtMs: enrolled ? Date.now() - 1_000 : undefined,
      publicKeyThumbprint: enrolled ? 'thumb-s1' : undefined,
      canEnroll: !enrolled,
    }));
    setBindingMock('BeginDeviceStepUpEnrollment', async () => ({
      ceremonyId: 'bio-settings-1',
      challenge: 'AQID',
      expiresAtMs: Date.now() + 60_000,
    }));
    setBindingMock('FinishDeviceStepUpEnrollment', async () => {
      enrolled = true;
      return {
        enrolled: true,
        keyLevel: 'strongbox',
        enrolledAtMs: Date.now(),
        publicKeyThumbprint: 'thumb-s1',
        canEnroll: false,
      };
    });
    const removeRpc = setBindingMock('RemoveDeviceStepUpKey', async () => {
      enrolled = false;
      return true;
    });

    try {
      const { findByTestId, findByRole, findByText } = render(BiometricConfirmationRow);
      await findByTestId('biometric-step-up-block');
      const enable = await findByRole('button', { name: 'Enable' });
      await fireEvent.click(enable);

      await findByText(/Active on this device · StrongBox hardware key/);
      const remove = (await findByRole('button', { name: 'Remove' })) as HTMLButtonElement;
      await vi.waitFor(() => expect(remove.disabled).toBe(false));
      await fireEvent.click(remove);
      const confirmRemove = await findByRole('button', { name: 'Confirm remove' });
      await fireEvent.click(confirmRemove);

      await vi.waitFor(() => expect(removeRpc).toHaveBeenCalledTimes(1));
      expect(deleteKey).toHaveBeenCalledTimes(1);
    } finally {
      biometricBridge.current = null;
      Reflect.deleteProperty(window, 'Capacitor');
      __resetBiometricStepUpStateForTest();
    }
  });

  it('disables Add and hides biometric re-pair prompt on native shell against a v0.0.20 backend', async () => {
    Object.defineProperty(window, 'Capacitor', {
      configurable: true,
      value: { isNativePlatform: () => true, getPlatform: () => 'android' },
    });
    biometricBridge.current = {
      isAvailable: vi.fn(async () => ({
        available: true,
        strongBoxSupported: true,
        reason: 'ok',
      })),
      hasKey: vi.fn(async () => ({ exists: false })),
      enrollKey: vi.fn(),
      commitEnrollment: vi.fn(),
      discardEnrollment: vi.fn(),
      signChallenge: vi.fn(),
      deleteKey: vi.fn(),
    } as unknown as BiometricKeyPlugin;
    // v0.0.20 backend with a canonical domain returns passkeysAvailable: true
    // in /bootstrap.json, while lacking ListPasskeyHosts and DeviceStepUpStatus.
    setPasskeysAvailableFromBootstrap(true);
    setBindingMock('ListPasskeys', async () => []);
    const listPasskeyHosts = setBindingMock('ListPasskeyHosts', async () => {
      throw new Error('method_not_found');
    });
    const deviceStepUpStatus = setBindingMock('DeviceStepUpStatus', async () => {
      throw new Error('method_not_found');
    });

    try {
      const { findByRole } = render(PasskeysBlock);
      const { queryByTestId } = render(BiometricConfirmationRow);
      const add = (await findByRole('button', { name: 'Add a passkey' })) as HTMLButtonElement;
      await vi.waitFor(() => {
        expect(listPasskeyHosts).toHaveBeenCalledTimes(1);
        expect(deviceStepUpStatus).toHaveBeenCalledTimes(1);
        expect(biometricStepUpSnapshot(HOME_BACKEND).hardwareAvailable).toBe(true);
        expect(biometricStepUpSnapshot(HOME_BACKEND).synced).toBe(false);
      });
      expect(add.disabled).toBe(true);
      expect(queryByTestId('biometric-step-up-block')).toBeNull();
    } finally {
      biometricBridge.current = null;
      Reflect.deleteProperty(window, 'Capacitor');
      __resetBiometricStepUpStateForTest();
    }
  });

  it('reports a failed remove, then clears the busy state and reloads the list', async () => {
    const list = setBindingMock('ListPasskeys', async () => [passkey()]);
    setBindingMock('DeletePasskey', async () => {
      throw new Error('credential store locked');
    });
    const { findByRole } = render(PasskeysBlock);
    await fireEvent.click(await findByRole('button', { name: 'Remove' }));
    const confirm = (await findByRole('button', { name: 'Confirm remove' })) as HTMLButtonElement;
    const loads = list.mock.calls.length;
    await fireEvent.click(confirm);

    await vi.waitFor(() =>
      expect(getToasts().at(-1)?.message).toBe('Failed to remove the passkey: credential store locked'),
    );
    await vi.waitFor(() => expect(list.mock.calls.length).toBeGreaterThan(loads));
    const remove = (await findByRole('button', { name: 'Remove' })) as HTMLButtonElement;
    await vi.waitFor(() => expect(remove.disabled).toBe(false));
  });

  describe('biometric confirmation failures', () => {
    function nativeBiometric(enrolled: boolean, plugin: Partial<BiometricKeyPlugin> = {}): void {
      Object.defineProperty(window, 'Capacitor', {
        configurable: true,
        value: { isNativePlatform: () => true, getPlatform: () => 'android' },
      });
      biometricBridge.current = {
        isAvailable: vi.fn(async () => ({ available: true, strongBoxSupported: true, reason: 'ok' })),
        hasKey: vi.fn(async () => ({ exists: enrolled, publicKeyThumbprint: enrolled ? 'thumb-s1' : undefined })),
        enrollKey: vi.fn(),
        commitEnrollment: vi.fn(),
        discardEnrollment: vi.fn(async () => ({ discarded: true })),
        signChallenge: vi.fn(),
        deleteKey: vi.fn(async () => ({ deleted: true })),
        ...plugin,
      } as unknown as BiometricKeyPlugin;
      setBindingMock('ListPasskeys', async () => []);
      setBindingMock('DeviceStepUpStatus', async () => ({
        enrolled,
        keyLevel: enrolled ? 'strongbox' : undefined,
        enrolledAtMs: enrolled ? Date.now() - 1_000 : undefined,
        publicKeyThumbprint: enrolled ? 'thumb-s1' : undefined,
        canEnroll: !enrolled,
      }));
      setBindingMock('BeginDeviceStepUpEnrollment', async () => ({
        ceremonyId: 'bio-settings-1',
        challenge: 'AQID',
        expiresAtMs: Date.now() + 60_000,
      }));
    }

    afterEach(() => {
      biometricBridge.current = null;
      Reflect.deleteProperty(window, 'Capacitor');
      __resetBiometricStepUpStateForTest();
    });

    it('reports nothing when the biometric prompt is dismissed', async () => {
      const enrollKey = vi.fn(async () => {
        throw Object.assign(new Error('user cancelled'), { code: 'cancelled' });
      });
      nativeBiometric(false, { enrollKey });
      const before = getToasts().length;
      const { findByRole } = render(BiometricConfirmationRow);
      const enable = (await findByRole('button', { name: 'Enable' })) as HTMLButtonElement;
      await fireEvent.click(enable);

      await vi.waitFor(() => expect(enrollKey).toHaveBeenCalledTimes(1));
      await vi.waitFor(() => expect(enable.disabled).toBe(false));
      expect(getToasts().slice(before)).toEqual([]);
    });

    it('reports a failed enable and clears the busy state', async () => {
      nativeBiometric(false, {
        enrollKey: vi.fn(async () => {
          throw new Error('sensor unavailable');
        }),
      });
      const { findByRole } = render(BiometricConfirmationRow);
      const enable = (await findByRole('button', { name: 'Enable' })) as HTMLButtonElement;
      await fireEvent.click(enable);

      await vi.waitFor(() =>
        expect(getToasts().at(-1)?.message).toBe('Failed to enable biometric confirmation: sensor unavailable'),
      );
      await vi.waitFor(() => expect(enable.disabled).toBe(false));
    });

    it('reports a failed remove, then clears the busy state and reloads the status', async () => {
      nativeBiometric(true);
      setBindingMock('RemoveDeviceStepUpKey', async () => {
        throw new Error('computer refused');
      });
      const status = setBindingMock('DeviceStepUpStatus', async () => ({
        enrolled: true,
        keyLevel: 'strongbox',
        enrolledAtMs: Date.now() - 1_000,
        publicKeyThumbprint: 'thumb-s1',
        canEnroll: false,
      }));
      const { findByRole, findByTestId } = render(BiometricConfirmationRow);
      await findByTestId('biometric-step-up-block');
      const remove = (await findByRole('button', { name: 'Remove' })) as HTMLButtonElement;
      await vi.waitFor(() => expect(remove.disabled).toBe(false));
      await fireEvent.click(remove);
      const confirm = await findByRole('button', { name: 'Confirm remove' });
      const loads = status.mock.calls.length;
      await fireEvent.click(confirm);

      await vi.waitFor(() =>
        expect(getToasts().at(-1)?.message).toBe('Failed to remove biometric confirmation: computer refused'),
      );
      await vi.waitFor(() => expect(status.mock.calls.length).toBeGreaterThan(loads));
      await vi.waitFor(() => expect(remove.disabled).toBe(false));
    });
  });
});
