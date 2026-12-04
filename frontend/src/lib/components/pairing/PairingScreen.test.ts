import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import PairingScreen from './PairingScreen.svelte';
import type { PairingPayload } from '../../transport/deviceSession';
import { storedBackendEndpoint } from '../../transport/homeEndpoint';
import { __resetPasskeyOfferForTest, setPasskeysAvailableFromBootstrap } from '../../transport/passkey';
import { __resetBiometricStepUpStateForTest } from '../../transport/biometricStepUpState';
import type { BiometricKeyPlugin } from '../../native/plugins';
import { setBindingMock } from '../../../test/mocks/bindings-app';

const biometricBridge = vi.hoisted(() => ({
  current: null as BiometricKeyPlugin | null,
}));

vi.mock('../../native/plugins', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../native/plugins')>();
  return {
    ...actual,
    appPlugin: async () => null,
    biometricKeyPlugin: async () => biometricBridge.current,
  };
});

vi.mock('../../native/networkPlugin', () => ({
  networkPlugin: async () => null,
}));
import { jsonResponse, makeTokenGrantResponse, mockAssertionCredential, stubWebAuthn } from '../../../test/helpers/auth';

// Driven through the REAL deviceSession module with a stubbed global
// fetch, not a module mock: the screen's contract is the flow those two
// walk together, and a mock that answered stages the component never
// reaches would pin the wrong thing.

const PAYLOAD: PairingPayload = {
  v: 1,
  backendId: 'backend-1',
  backendName: 'Home desk',
  // happy-dom's location.origin for component tests.
  endpoint: 'http://localhost:3000',
  token: 'link-token',
};

function grant(): Response {
  return new Response(
    JSON.stringify({
      sessionId: 'sess-1',
      credential: 'cred-1',
      expiresAtMs: Date.now() + 900_000,
      verificationNumber: '481523',
    }),
    { status: 200 },
  );
}

beforeEach(() => {
  localStorage.clear();
});

afterEach(() => {
  localStorage.clear();
  __resetPasskeyOfferForTest();
  __resetBiometricStepUpStateForTest();
  biometricBridge.current = null;
  Reflect.deleteProperty(window, 'Capacitor');
  Reflect.deleteProperty(window, 'PublicKeyCredential');
  Reflect.deleteProperty(navigator, 'credentials');
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe('PairingScreen', () => {
  it('walks intro → verification number on a successful redemption', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path === '/auth/pair') return grant();
      return new Response('not found', { status: 404 });
    });
    vi.stubGlobal('fetch', fetchMock);

    const { getByText, getByRole, getByLabelText } = render(PairingScreen, {
      props: { payload: PAYLOAD, onDone: () => {} },
    });

    getByText('Pair this device');
    getByText('Home desk');
    await fireEvent.click(getByRole('button', { name: 'Pair' }));

    await waitFor(() => getByLabelText('Verification number'));
    getByText('481523');
    getByText('Waiting for confirmation');

    const [, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    const body = JSON.parse(init.body as string) as Record<string, string>;
    expect(body.token).toBe('link-token');
    expect(body.keyThumbprint).toMatch(/^[A-Za-z0-9_-]{43}$/);
  });

  it('finishes once the owner confirms', async () => {
    vi.useFakeTimers();
    let admitted = false;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/auth/pair') return grant();
        return admitted
          ? new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 })
          : new Response('not found', { status: 404 });
      }),
    );
    const onDone = vi.fn();
    const { getByRole, getByText } = render(PairingScreen, {
      props: { payload: PAYLOAD, onDone },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await vi.waitFor(() => getByText('Waiting for confirmation'));

    // One probe answers pending; the owner then confirms; the next
    // probe finishes the flow after the hand-off beat.
    await vi.advanceTimersByTimeAsync(3_100);
    getByText('Waiting for confirmation');
    admitted = true;
    await vi.advanceTimersByTimeAsync(3_100);
    getByText('Paired');
    expect(onDone).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(800);
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it('shows the refusal reason and offers no retry when the link no longer admits anything', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(JSON.stringify({ reason: 'unknown_credential' }), { status: 401 })),
    );
    const { getByRole, getByText, queryByLabelText, queryByRole } = render(PairingScreen, {
      props: { payload: PAYLOAD, onDone: () => {} },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    // The sentences come from authReason — the ONE refusal vocabulary —
    // so the pin is that they are what renders, with no number shown.
    await waitFor(() => getByText('This pairing could not be completed.'));
    getByText('Start a new pairing from the app on your computer.');
    expect(queryByLabelText('Verification number')).toBeNull();
    // The link cannot work again, so nothing offers to retry it.
    expect(queryByRole('button', { name: 'Try again' })).toBeNull();
    expect(queryByRole('button', { name: 'Start over' })).toBeNull();
  });

  it('offers Try again when the request never reached the computer, keeping the same link', async () => {
    let attempts = 0;
    const fetchMock = vi.fn(async (path: string) => {
      if (++attempts === 1) throw new TypeError('Failed to fetch');
      return path === '/auth/pair' ? grant() : new Response('not found', { status: 404 });
    });
    vi.stubGlobal('fetch', fetchMock);
    const { getByRole, getByText, findByText, getByLabelText, queryByRole } = render(PairingScreen, {
      props: { payload: PAYLOAD, onDone: () => {} },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await findByText('Pairing did not go through.');
    // A browser has no scan screen to start over from; the link is still
    // good, so the way forward is the same link again.
    expect(queryByRole('button', { name: 'Start over' })).toBeNull();
    await fireEvent.click(getByRole('button', { name: 'Try again' }));
    getByText('Pair this device');
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await waitFor(() => getByLabelText('Verification number'));
    expect(attempts).toBe(2);
    const [, init] = fetchMock.mock.calls[1] as unknown as [string, RequestInit];
    expect((JSON.parse(init.body as string) as Record<string, string>).token).toBe('link-token');
  });

  it('starts over on the shell by closing the slot the failed link opened and reloading to the scan screen', async () => {
    vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(JSON.stringify({ reason: 'unknown_credential' }), { status: 401 })),
    );
    const reload = vi.spyOn(location, 'reload').mockImplementation(() => {});
    location.hash = '#pair=abc';
    const { getByRole, findByText, queryByRole } = render(PairingScreen, {
      props: { payload: PAYLOAD, backend: 'backend-1', onDone: () => {} },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await findByText('This pairing could not be completed.');
    expect(queryByRole('button', { name: 'Try again' })).toBeNull();
    // The shell adopted the link's address into a slot of its own before
    // the refusal; a boot that finds it would attach a computer that
    // never confirmed instead of showing the scan screen.
    expect(storedBackendEndpoint('backend-1')).toBe('http://localhost:3000');
    await fireEvent.click(getByRole('button', { name: 'Start over' }));
    expect(storedBackendEndpoint('backend-1')).toBe('');
    expect(location.hash).toBe('');
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it('refuses a payload for a different address without spending anything', async () => {
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
    const { getByRole, getByText } = render(PairingScreen, {
      props: {
        payload: { ...PAYLOAD, endpoint: 'http://somewhere-else:9' },
        onDone: () => {},
      },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    getByText('This link belongs to a different address.');
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('renders the parse failure when the fragment could not be read', () => {
    const { getByText } = render(PairingScreen, {
      props: { payload: null, parseError: 'This pairing link is damaged. Ask for a new one.', onDone: () => {} },
    });
    getByText('This pairing link is damaged. Ask for a new one.');
    getByText('Ask for a new pairing link from the app on your computer.');
  });
  it('offers passkey sign-in once the manifest says this backend has passkeys', async () => {
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function PublicKeyCredential() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { create: () => Promise.resolve(null), get: () => Promise.resolve(null) },
    });
    try {
      // The screen mounts before the manifest the page is fetching lands.
      const { queryByRole, findByRole } = render(PairingScreen, { props: { payload: PAYLOAD, onDone: () => {} } });
      expect(queryByRole('button', { name: 'Sign in with a passkey' })).toBeNull();
      setPasskeysAvailableFromBootstrap(true);
      await findByRole('button', { name: 'Sign in with a passkey' });
    } finally {
      setPasskeysAvailableFromBootstrap(false);
      Reflect.deleteProperty(window, 'PublicKeyCredential');
      Reflect.deleteProperty(navigator, 'credentials');
    }
  });

  it('offers one-tap passkey enrollment after host-confirmed pairing and finishes once saved', async () => {
    vi.useFakeTimers();
    const fakeCred = {
      id: 'cred-1',
      rawId: new Uint8Array([1, 2, 3]).buffer,
      type: 'public-key',
      authenticatorAttachment: 'platform',
      getClientExtensionResults: () => ({}),
      response: {
        clientDataJSON: new Uint8Array([4, 5]).buffer,
        attestationObject: new Uint8Array([6, 7]).buffer,
        getTransports: () => ['internal'],
      },
    };
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function PublicKeyCredential() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { create: vi.fn(async () => fakeCred), get: vi.fn(async () => null) },
    });
    setPasskeysAvailableFromBootstrap(true);
    setBindingMock('PasskeyEnrollmentOffered', async () => true);
    const begin = setBindingMock('BeginPairedPasskeyRegistration', async () => ({
      ceremonyId: 'cer-pair-1',
      options: { challenge: 'AQID', user: { id: 'BAUG' } },
    }));
    const finish = setBindingMock('FinishPasskeyRegistration', async () => ({ id: 'pk-1', label: 'Browser' }));
    const connect = vi.fn(async () => {});
    const onDone = vi.fn();

    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/auth/pair') return grant();
        return new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 });
      }),
    );

    const { getByRole, getByText } = render(PairingScreen, {
      props: { payload: PAYLOAD, connect, onDone },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await vi.waitFor(() => getByText('Waiting for confirmation'));
    await vi.advanceTimersByTimeAsync(3_100);

    await vi.waitFor(() => getByText('Save a passkey?'));
    expect(connect).toHaveBeenCalledTimes(1);
    expect(onDone).not.toHaveBeenCalled();

    await fireEvent.click(getByRole('button', { name: 'Save a passkey' }));
    await vi.waitFor(() => getByText('Passkey saved'));
    expect(begin).toHaveBeenCalledTimes(1);
    expect(finish).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(800);
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it('lets the user skip or retry after dismissing the post-pairing passkey prompt', async () => {
    vi.useFakeTimers();
    const create = vi.fn(async () => null);
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function PublicKeyCredential() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { create, get: vi.fn(async () => null) },
    });
    setPasskeysAvailableFromBootstrap(true);
    setBindingMock('PasskeyEnrollmentOffered', async () => true);
    setBindingMock('BeginPairedPasskeyRegistration', async () => ({
      ceremonyId: 'cer-pair-2',
      options: { challenge: 'AQID' },
    }));
    const onDone = vi.fn();

    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/auth/pair') return grant();
        return new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 });
      }),
    );

    const { getByRole, getByText, queryByRole } = render(PairingScreen, {
      props: { payload: PAYLOAD, connect: async () => {}, onDone },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await vi.waitFor(() => getByText('Waiting for confirmation'));
    await vi.advanceTimersByTimeAsync(3_100);
    await vi.waitFor(() => getByText('Save a passkey?'));

    // Dismissing the biometric sheet stays on the offer with no error alert.
    await fireEvent.click(getByRole('button', { name: 'Save a passkey' }));
    await vi.waitFor(() => expect(create).toHaveBeenCalledTimes(1));
    expect(queryByRole('alert')).toBeNull();
    getByText('Save a passkey?');

    // Skipping enters the app cleanly.
    await fireEvent.click(getByRole('button', { name: 'Not now' }));
    getByText('Paired');
    await vi.advanceTimersByTimeAsync(800);
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it('proceeds cleanly when the authenticator already holds a passkey (InvalidStateError)', async () => {
    vi.useFakeTimers();
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function PublicKeyCredential() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: {
        create: vi.fn(async () => { throw new DOMException('already registered', 'InvalidStateError'); }),
        get: vi.fn(async () => null),
      },
    });
    setPasskeysAvailableFromBootstrap(true);
    setBindingMock('PasskeyEnrollmentOffered', async () => true);
    setBindingMock('BeginPairedPasskeyRegistration', async () => ({
      ceremonyId: 'cer-pair-3',
      options: { challenge: 'AQID' },
    }));
    const onDone = vi.fn();

    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/auth/pair') return grant();
        return new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 });
      }),
    );

    const { getByRole, getByText } = render(PairingScreen, {
      props: { payload: PAYLOAD, connect: async () => {}, onDone },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await vi.waitFor(() => getByText('Waiting for confirmation'));
    await vi.advanceTimersByTimeAsync(3_100);
    await vi.waitFor(() => getByText('Save a passkey?'));

    await fireEvent.click(getByRole('button', { name: 'Save a passkey' }));
    await vi.waitFor(() => getByText('Paired'));
    await vi.advanceTimersByTimeAsync(800);
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it('skips the passkey offer when PasskeyEnrollmentOffered returns false', async () => {
    vi.useFakeTimers();
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function PublicKeyCredential() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { create: vi.fn(async () => null), get: vi.fn(async () => null) },
    });
    setPasskeysAvailableFromBootstrap(true);
    setBindingMock('PasskeyEnrollmentOffered', async () => false);
    const onDone = vi.fn();

    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/auth/pair') return grant();
        return new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 });
      }),
    );

    const { getByRole, getByText, queryByText } = render(PairingScreen, {
      props: { payload: PAYLOAD, connect: async () => {}, onDone },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await vi.waitFor(() => getByText('Waiting for confirmation'));
    await vi.advanceTimersByTimeAsync(3_100);
    await vi.waitFor(() => getByText('Paired'));
    expect(queryByText('Save a passkey?')).toBeNull();
    await vi.advanceTimersByTimeAsync(800);
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it('does not strand the screen if connect rejects during optional passkey offer lookup', async () => {
    vi.useFakeTimers();
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function PublicKeyCredential() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { create: vi.fn(async () => null), get: vi.fn(async () => null) },
    });
    setPasskeysAvailableFromBootstrap(true);
    const onDone = vi.fn();
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/auth/pair') return grant();
        return new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 });
      }),
    );

    const { getByRole, getByText } = render(PairingScreen, {
      props: {
        payload: PAYLOAD,
        connect: async () => { throw new Error('redial failed'); },
        onDone,
      },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await vi.waitFor(() => getByText('Waiting for confirmation'));
    await vi.advanceTimersByTimeAsync(3_100);
    await vi.waitFor(() => getByText('Paired'));
    await vi.advanceTimersByTimeAsync(800);
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it('renders cleanly without throwing when payload.endpoint is not a valid URL', () => {
    const { getByText } = render(PairingScreen, {
      props: {
        payload: { ...PAYLOAD, backendName: '', endpoint: 'not-a-valid-url' },
        onDone: () => {},
      },
    });
    getByText('Pair this device');
  });

  it('does not schedule activation probes when unmounted mid-redemption', async () => {
    vi.useFakeTimers();
    let resolvePair!: (r: Response) => void;
    const fetchMock = vi.fn(
      (path: string) => {
        if (path === '/auth/pair') {
          return new Promise<Response>((resolve) => { resolvePair = resolve; });
        }
        return Promise.resolve(new Response('not found', { status: 404 }));
      },
    );
    vi.stubGlobal('fetch', fetchMock);
    const { getByRole, unmount } = render(PairingScreen, {
      props: { payload: PAYLOAD, onDone: () => {} },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    unmount();
    resolvePair(grant());
    await vi.advanceTimersByTimeAsync(10_000);
    // Only the initial /auth/pair call ran; no /auth/ticket probe was scheduled after unmount.
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it('signs in with a passkey on PairingScreen, handles dismissal quietly, and surfaces refusals', async () => {
    vi.useFakeTimers();
    let credResult: Credential | null = mockAssertionCredential('pk-signin');
    const restoreWebAuthn = stubWebAuthn({
      get: vi.fn(async () => credResult),
    });
    try {
      setPasskeysAvailableFromBootstrap(true);
      const onDone = vi.fn();
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL) => {
          const url = String(input);
          if (url === '/auth/passkey/begin') {
            return jsonResponse({
              ceremonyId: 'cer-signin',
              options: { challenge: 'AQID', rpId: 'localhost' },
            });
          }
          if (url === '/auth/passkey/finish') {
            return makeTokenGrantResponse({ sessionId: 'sess-pk', credential: 'cred-pk' });
          }
          return new Response('not found', { status: 404 });
        }),
      );

      // 1. Successful passkey sign-in transitions to Signed in and invokes onDone.
      const first = render(PairingScreen, { props: { payload: PAYLOAD, onDone } });
      await fireEvent.click(first.getByRole('button', { name: 'Sign in with a passkey' }));
      await vi.waitFor(() => first.getByText('Signed in'));
      await vi.advanceTimersByTimeAsync(800);
      expect(onDone).toHaveBeenCalledTimes(1);
      first.unmount();

      // 2. Dismissing the passkey prompt returns cleanly to intro without error text.
      credResult = null;
      const second = render(PairingScreen, { props: { payload: PAYLOAD, onDone } });
      await fireEvent.click(second.getByRole('button', { name: 'Sign in with a passkey' }));
      await vi.waitFor(() => second.getByRole('button', { name: 'Sign in with a passkey' }));
      expect(second.queryByText(/Signing in did not go through/)).toBeNull();
      second.unmount();

      // 3. Server refusal displays the authReason title and hint.
      credResult = mockAssertionCredential('pk-signin');
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL) => {
          const url = String(input);
          if (url === '/auth/passkey/begin') {
            return jsonResponse({
              ceremonyId: 'cer-signin-refused',
              options: { challenge: 'AQID', rpId: 'localhost' },
            });
          }
          return jsonResponse({ reason: 'revoked_device' }, 401);
        }),
      );
      const third = render(PairingScreen, { props: { payload: PAYLOAD, onDone } });
      await fireEvent.click(third.getByRole('button', { name: 'Sign in with a passkey' }));
      await vi.waitFor(() => third.getByText("This device's access was removed."));
      third.unmount();
    } finally {
      restoreWebAuthn();
    }
  });

  it('offers hardware biometric step-up enrollment after activation on the native shell', async () => {
    vi.useFakeTimers();
    Object.defineProperty(window, 'Capacitor', {
      configurable: true,
      value: { isNativePlatform: () => true, getPlatform: () => 'android' },
    });
    const enrollKey = vi.fn(async () => ({
      candidateId: '0123456789abcdef0123456789abcdef',
      publicKeyJwk: '{"crv":"P-256","kty":"EC","x":"x","y":"y"}',
      publicKeyThumbprint: 'thumb-bio-1',
      signature: 'sig-enroll',
      keyLevel: 'strongbox' as const,
    }));
    const commitEnrollment = vi.fn(async () => ({ committed: true }));
    biometricBridge.current = {
      isAvailable: vi.fn(async () => ({
        available: true,
        strongBoxSupported: true,
        reason: 'ok',
      })),
      hasKey: vi.fn(async () => ({ exists: false })),
      enrollKey,
      commitEnrollment,
      discardEnrollment: vi.fn(async () => ({ discarded: true })),
      signChallenge: vi.fn(async () => ({ signature: 'sig-proof' })),
      deleteKey: vi.fn(async () => ({ deleted: true })),
    };
    const statusMock = setBindingMock('DeviceStepUpStatus', async () => ({
      enrolled: false,
      canEnroll: true,
    }));
    setBindingMock('BeginDeviceStepUpEnrollment', async () => ({
      ceremonyId: 'bio-cer-1',
      challenge: 'AQID',
      expiresAtMs: Date.now() + 60_000,
    }));
    const finishEnroll = setBindingMock('FinishDeviceStepUpEnrollment', async () => ({
      enrolled: true,
      keyLevel: 'strongbox',
      enrolledAtMs: Date.now(),
      canEnroll: false,
    }));

    const fetchSpy = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith('/auth/pair')) return grant();
      if (url.endsWith('/auth/ticket')) {
        return jsonResponse({ ticket: 'tik-1' });
      }
      return new Response('not found', { status: 404 });
    });
    vi.stubGlobal('fetch', fetchSpy);

    const onDone = vi.fn();
    const connect = vi.fn(async () => true);
    const { getByRole, getByText } = render(PairingScreen, {
      props: {
        payload: { ...PAYLOAD, endpoint: 'https://desk.example' },
        connect,
        onDone,
      },
    });
    await fireEvent.click(getByRole('button', { name: 'Pair' }));
    await vi.waitFor(() => getByRole('heading', { name: 'Confirm on your computer' }));
    await vi.advanceTimersByTimeAsync(3_100);
    await vi.waitFor(() => getByText('Enable biometric confirmation?'));
    expect(connect).toHaveBeenCalledTimes(1);
    expect(statusMock).toHaveBeenCalledTimes(1);

    // Dismissing the biometric prompt stays quietly on the offer screen.
    enrollKey.mockRejectedValueOnce(Object.assign(new Error('cancelled'), { code: 'cancelled' }));
    await fireEvent.click(getByRole('button', { name: 'Enable biometric confirmation' }));
    await vi.waitFor(() =>
      expect(
        (getByRole('button', { name: 'Enable biometric confirmation' }) as HTMLButtonElement)
          .disabled,
      ).toBe(false),
    );
    expect(onDone).not.toHaveBeenCalled();

    // Accepting completes enrollment and invokes onDone.
    await fireEvent.click(getByRole('button', { name: 'Enable biometric confirmation' }));
    await vi.waitFor(() => getByText('Biometric confirmation enabled'));
    expect(finishEnroll).toHaveBeenCalledWith(
      'bio-cer-1',
      '{"crv":"P-256","kty":"EC","x":"x","y":"y"}',
      'sig-enroll',
      'strongbox',
    );
    await vi.advanceTimersByTimeAsync(800);
    expect(onDone).toHaveBeenCalledTimes(1);
  });
});
