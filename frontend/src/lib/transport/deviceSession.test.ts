// This file runs under happy-dom, which provides no IndexedDB, so every
// case here takes the KEYLESS path — which is not an accident of the
// environment but the exact shape of spec §15 constraint 6: a plain-HTTP
// LAN browser has no secure context, cannot hold a signing key, and
// enrolls with a bare identifier instead. Keeping these assertions
// unchanged through phase 5 is the regression test that the class still
// works. The signing device is deviceSessionKeyed.test.ts, which brings
// its own IndexedDB.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  PairingRefusedError,
  acceptPairingEndpoint,
  clearPairedSession,
  deviceKeyThumbprint,
  hasPairedSession,
  mintDialTicket,
  mintDialTicketResult,
  onPairedSessionChanged,
  pairedSessionId,
  pairedSessionHeaders,
  parsePairingFragment,
  probeActivation,
  redeemPairing,
  renewPairedSession,
  renewPairedSessionIfDue,
  renewPairedSessionResult,
  signInWithPasskey,
  unpairHome,
  type PairingPayload,
} from './deviceSession';
import {
  homeEndpoint,
  setHomeEndpoint,
  storeBackendEndpoint,
  storedBackendEndpoint,
} from './homeEndpoint';
import { __resetDetachStepsForTest, onBeforeBackendDetach } from './detachSteps';
import { renewalLeaseKey, withRenewalLease } from './renewalLease';
import { presentAuthReason } from './authReason';

const PAYLOAD: PairingPayload = {
  v: 1,
  backendId: 'backend-1',
  backendName: 'Home',
  endpoint: 'http://192.168.1.20:8123',
  token: 'link-token-abc',
};

function encodePayload(payload: unknown): string {
  return btoa(JSON.stringify(payload)).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');
}

function grantResponse(overrides: Record<string, unknown> = {}): Response {
  return new Response(
    JSON.stringify({
      sessionId: 'sess-1',
      credential: 'cred-1',
      expiresAtMs: Date.now() + 15 * 60_000,
      refreshSecret: 'refresh-1',
      refreshExpiresAtMs: Date.now() + 12 * 3600_000,
      ...overrides,
    }),
    { status: 200, headers: { 'Content-Type': 'application/json' } },
  );
}

function refusal(reason: string): Response {
  return new Response(JSON.stringify({ reason }), { status: 401 });
}

beforeEach(() => {
  localStorage.clear();
});

describe('response cleanup', () => {
  it.each([405, 503])('releases the renewal capability response (HTTP %s) before proceeding', async (status) => {
    await redeemPairing(PAYLOAD, 'Phone', async () => grantResponse());
    // Older saved sessions negotiate recovery support once, using only headers.
    const saved = JSON.parse(localStorage.getItem('agent-overflow:deviceSession')!);
    delete saved.refreshRecovery;
    localStorage.setItem('agent-overflow:deviceSession', JSON.stringify(saved));
    const response = new Response('unused', { status });
    const cancel = vi.spyOn(response.body!, 'cancel');
    const fetcher = vi.fn<typeof fetch>(async (_input, init) => {
      if (!init?.method) return response;
      expect(cancel).toHaveBeenCalledOnce();
      return grantResponse({ credential: 'renewed', refreshSecret: 'next' });
    });
    await expect(renewPairedSession(fetcher)).resolves.toBe(status === 405);
    expect(cancel).toHaveBeenCalledOnce();
    expect(fetcher).toHaveBeenCalledTimes(status === 405 ? 2 : 1);
    expect(hasPairedSession()).toBe(true);
  });

  it('releases both refused dial tickets around a successful renewal', async () => {
    await redeemPairing(PAYLOAD, 'Phone', async () => grantResponse());
    const first = new Response('refused', { status: 404 });
    const retry = new Response('still refused', { status: 404 });
    const firstCancel = vi.spyOn(first.body!, 'cancel');
    const retryCancel = vi.spyOn(retry.body!, 'cancel');
    const fetcher = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(first)
      .mockImplementationOnce(async () => {
        expect(firstCancel).toHaveBeenCalledOnce();
        return grantResponse({ credential: 'renewed', refreshSecret: 'next' });
      })
      .mockResolvedValueOnce(retry);
    await expect(mintDialTicket(fetcher)).resolves.toBeNull();
    expect(retryCancel).toHaveBeenCalledOnce();
    expect(hasPairedSession()).toBe(true);
  });

  it.each(['activation', 'dial'] as const)('treats failed response cleanup as a failed %s without retiring the pairing', async (operation) => {
    await redeemPairing(PAYLOAD, 'Phone', async () => grantResponse());
    const response = new Response(new ReadableStream({ cancel() { throw new Error('cleanup failed'); } }), { status: 404 });
    const fetcher = vi.fn<typeof fetch>(async () => response);
    if (operation === 'activation') await expect(probeActivation(fetcher)).resolves.toBe(false);
    else await expect(mintDialTicket(fetcher)).resolves.toBeNull();
    expect(fetcher).toHaveBeenCalledOnce();
    expect(hasPairedSession()).toBe(true);
  });
});

describe('pairing admission', () => {
  it.each(['removed', 'replaced', 'sponsor disconnected'] as const)('does not install a late credential after %s', async (reason) => {
    let finish!: (response: Response) => void;
    let current = true;
    const fetcher = vi.fn(() => new Promise<Response>((resolve) => { finish = resolve; }));
    const attempt = redeemPairing(PAYLOAD, 'Phone', fetcher, 'introduced', {
      endpoint: PAYLOAD.endpoint, current: () => current,
    });
    const rejected = expect(attempt).rejects.toMatchObject({ name: 'AbortError' });
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledOnce());
    expect(storedBackendEndpoint('introduced')).toBe('');
    if (reason === 'removed') clearPairedSession('introduced');
    else if (reason === 'sponsor disconnected') current = false;
    else await redeemPairing(PAYLOAD, 'Phone', async () => grantResponse({ sessionId: 'replacement' }), 'introduced');
    finish(grantResponse());
    await rejected;
    expect(pairedSessionId('introduced')).toBe(reason === 'replaced' ? 'replacement' : null);
    expect(storedBackendEndpoint('introduced')).toBe('');
  });

  it('remembers an introduced address only when its credential is admitted', async () => {
    const admission = { endpoint: PAYLOAD.endpoint, current: () => true };
    await expect(redeemPairing(PAYLOAD, 'Phone', async () => refusal('revoked_device'), 'introduced', admission)).rejects.toThrow();
    expect(storedBackendEndpoint('introduced')).toBe('');
    await redeemPairing(PAYLOAD, 'Phone', async () => grantResponse(), 'introduced', admission);
    expect(storedBackendEndpoint('introduced')).toBe(PAYLOAD.endpoint);
    expect(pairedSessionId('introduced')).toBe('sess-1');
  });
});

describe('parsePairingFragment', () => {
  it('returns null for a hash that is not a pairing fragment', () => {
    expect(parsePairingFragment('')).toBeNull();
    expect(parsePairingFragment('#other')).toBeNull();
  });

  it('decodes what the backend encodes', () => {
    const parsed = parsePairingFragment(`#pair=${encodePayload(PAYLOAD)}`);
    expect(parsed).toEqual(PAYLOAD);
  });

  // A later payload version changes field meanings; partially reading it
  // is exactly what the version field exists to prevent.
  it('refuses an unknown version rather than guessing', () => {
    expect(() => parsePairingFragment(`#pair=${encodePayload({ ...PAYLOAD, v: 2 })}`)).toThrow(
      /newer version/,
    );
  });

  it('refuses damage rather than redeeming garbage', () => {
    expect(() => parsePairingFragment('#pair=%%%%')).toThrow(/damaged/);
    expect(() => parsePairingFragment('#pair=')).toThrow(/damaged/);
    expect(() => parsePairingFragment(`#pair=${encodePayload({ v: 1 })}`)).toThrow(/damaged/);
    expect(() => parsePairingFragment(`#pair=${encodePayload({ ...PAYLOAD, purpose: 'bogus' })}`)).toThrow(/damaged/);
  });
});

describe('acceptPairingEndpoint on a browser', () => {
  it('compares the payload endpoint with the origin the page loaded from', () => {
    // A browser was NAVIGATED to the link: the page it is on is the backend.
    expect(acceptPairingEndpoint(PAYLOAD, 'http://192.168.1.20:8123')).toBe(true);
    expect(acceptPairingEndpoint(PAYLOAD, 'http://192.168.1.21:8123')).toBe(false);
    expect(acceptPairingEndpoint({ ...PAYLOAD, endpoint: 'not a url' }, 'http://x')).toBe(false);
  });
});

describe('deviceKeyThumbprint', () => {
  it('mints once and answers the same value forever after', () => {
    const first = deviceKeyThumbprint();
    expect(first).toMatch(/^[A-Za-z0-9_-]{43}$/);
    expect(deviceKeyThumbprint()).toBe(first);
  });
});

describe('redeemPairing', () => {
  it('presents the link token with the device identifier and stores the grant', async () => {
    const fetcher = vi.fn(async () => grantResponse({ verificationNumber: '123456' }));
    const outcome = await redeemPairing(PAYLOAD, 'My phone', fetcher as unknown as typeof fetch);

    expect(outcome.verificationNumber).toBe('123456');
    expect(outcome.sessionId).toBe('sess-1');
    expect(hasPairedSession()).toBe(true);

    const [path, init] = fetcher.mock.calls[0] as unknown as [string, RequestInit];
    expect(path).toBe('/auth/pair');
    const body = JSON.parse(init.body as string) as Record<string, string>;
    expect(body.token).toBe(PAYLOAD.token);
    expect(body.keyThumbprint).toBe(deviceKeyThumbprint());
    expect(body.label).toBe('My phone');
  });

  it('throws the reason on a refusal and stores nothing', async () => {
    const fetcher = vi.fn(async () => refusal('unknown_credential'));
    await expect(
      redeemPairing(PAYLOAD, 'My phone', fetcher as unknown as typeof fetch),
    ).rejects.toThrow(PairingRefusedError);
    expect(hasPairedSession()).toBe(false);
  });

  it('reads a refusal as the sentence a person is shown, not as wire text', async () => {
    const shown = presentAuthReason('unknown_credential');
    await expect(redeemPairing(PAYLOAD, 'My phone', (async () => refusal('unknown_credential')) as unknown as typeof fetch))
      .rejects.toThrow(`${shown.title} ${shown.hint}`);
    const bare = async () => new Response('{}', { status: 502, headers: { 'Content-Type': 'application/json' } });
    await expect(redeemPairing(PAYLOAD, 'My phone', bare as unknown as typeof fetch))
      .rejects.toThrow('The computer refused the request (HTTP 502). Try again, and pair this device again if it keeps happening.');
  });

  // The auth rate limit answers before any credential is judged, in plain
  // text: the person waits, and pairing again would spend the same budget.
  it('reads the rate limit as a wait, with the time it names, and never as a new pairing', async () => {
    const limited = (retryAfter?: string) => async () => new Response('too many requests\n', {
      status: 429, headers: { 'Content-Type': 'text/plain', ...(retryAfter ? { 'Retry-After': retryAfter } : {}) },
    });
    await expect(redeemPairing(PAYLOAD, 'My phone', limited('30') as unknown as typeof fetch))
      .rejects.toThrow(/^This computer is limiting pairing attempts\. Wait 30 seconds, then try again\.$/);
    await expect(redeemPairing(PAYLOAD, 'My phone', limited('120') as unknown as typeof fetch))
      .rejects.toThrow(/^This computer is limiting pairing attempts\. Wait 2 minutes, then try again\.$/);
    await expect(redeemPairing(PAYLOAD, 'My phone', limited() as unknown as typeof fetch))
      .rejects.toThrow(/^This computer is limiting pairing attempts\. Wait a moment, then try again\.$/);
  });

  // The computer answers temporarily_unavailable only while the link is
  // still unspent, so the same link is the remedy.
  it('reads a pairing the computer could not process as that, not as a sign-in renewal', async () => {
    const unprocessed = async () => new Response(JSON.stringify({ reason: 'temporarily_unavailable' }), { status: 503 });
    await expect(redeemPairing(PAYLOAD, 'My phone', unprocessed as unknown as typeof fetch))
      .rejects.toThrow(/^This computer could not process this pairing link\. Try the same link again in a moment\.$/);
  });
});

async function pairFirst(): Promise<void> {
  const fetcher = vi.fn(async () => grantResponse());
  await redeemPairing(PAYLOAD, 'My phone', fetcher as unknown as typeof fetch);
}

describe('renewPairedSessionIfDue', () => {
  it('reports unchanged with nothing stored or a credential outside the margin, without touching the network', async () => {
    const fetcher = vi.fn();
    expect(await renewPairedSessionIfDue(fetcher as unknown as typeof fetch)).toBe('unchanged');
    await pairFirst();
    expect(await renewPairedSessionIfDue(fetcher as unknown as typeof fetch)).toBe('unchanged');
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('rotates a credential inside the margin and stores the fresh pair', async () => {
    const fetcher = vi.fn(async () => grantResponse({ expiresAtMs: Date.now() + 1000 }));
    await redeemPairing(PAYLOAD, 'My phone', fetcher as unknown as typeof fetch);

    const renewFetcher = vi.fn(async () => grantResponse({ credential: 'cred-2', refreshSecret: 'refresh-2' }));
    expect(await renewPairedSessionIfDue(renewFetcher as unknown as typeof fetch)).toBe('renewed');
    const [path] = renewFetcher.mock.calls[0] as unknown as [string];
    expect(path).toBe('/auth/token');
    expect((await pairedSessionHeaders())['X-AO-Session']).toBe('cred-2');
    // The fresh credential is outside the margin: nothing rotates again.
    expect(await renewPairedSessionIfDue(renewFetcher as unknown as typeof fetch)).toBe('unchanged');
    expect(renewFetcher).toHaveBeenCalledOnce();
  });
});

describe('mintDialTicket', () => {
  it('answers null with nothing stored, without touching the network', async () => {
    const fetcher = vi.fn();
    expect(await mintDialTicket(fetcher as unknown as typeof fetch)).toBeNull();
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('mints a ticket with the stored credential', async () => {
    await pairFirst();
    const fetcher = vi.fn(async () => new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 }));
    expect(await mintDialTicket(fetcher as unknown as typeof fetch)).toBe('tik-1');

    const [path, init] = fetcher.mock.calls[0] as unknown as [string, RequestInit];
    expect(path).toBe('/auth/ticket');
    const headers = init.headers as Record<string, string>;
    expect(headers['X-AO-Session']).toBe('cred-1');
    expect(headers['X-AO-Device-Key']).toBe(deviceKeyThumbprint());
  });

  it('renews first when the access credential is near expiry', async () => {
    const fetcher = vi.fn(async () => grantResponse({ expiresAtMs: Date.now() + 1000 }));
    await redeemPairing(PAYLOAD, 'My phone', fetcher as unknown as typeof fetch);

    const calls: string[] = [];
    const dialFetcher = vi.fn(async (path: string) => {
      calls.push(path);
      if (path === '/auth/token') return grantResponse({ credential: 'cred-2', refreshSecret: 'refresh-2' });
      return new Response(JSON.stringify({ ticket: 'tik-2' }), { status: 200 });
    });
    expect(await mintDialTicket(dialFetcher as unknown as typeof fetch)).toBe('tik-2');
    expect(calls).toEqual(['/auth/token', '/auth/ticket']);
  });

  // The 404 on the ticket route covers "not admitted yet" and "not
  // admitted any more"; the renewal's typed refusal is what separates
  // them. A revoked session's renewal refuses terminally → cleared.
  it('clears the store when the backend refuses the renewal terminally', async () => {
    await pairFirst();
    const fetcher = vi.fn(async (path: string) => {
      if (path === '/auth/ticket') return new Response('not found', { status: 404 });
      return refusal('revoked_session');
    });
    expect(await mintDialTicket(fetcher as unknown as typeof fetch)).toBeNull();
    expect(hasPairedSession()).toBe(false);
  });

  // A pairing awaiting the owner's confirmation is real and inert; it
  // must survive a dial attempt so it is still there when they confirm.
  it('keeps the store while the pairing awaits confirmation', async () => {
    await pairFirst();
    const fetcher = vi.fn(async (path: string) => {
      if (path === '/auth/ticket') return new Response('not found', { status: 404 });
      return refusal('pending_confirmation');
    });
    expect(await mintDialTicket(fetcher as unknown as typeof fetch)).toBeNull();
    expect(hasPairedSession()).toBe(true);
  });

  // Transient backend unavailability (503) and rate-limiting (429) must NOT
  // rotate or clear a healthy paired session.
  for (const status of [503, 429]) {
    it(`preserves the session without renewing on HTTP ${status} from /auth/ticket`, async () => {
      await pairFirst();
      const calls: string[] = [];
      const fetcher = vi.fn(async (path: string) => {
        calls.push(path);
        return new Response('try again later', { status });
      });
      expect(await mintDialTicketResult(fetcher as unknown as typeof fetch)).toEqual({ kind: 'transient' });
      expect(calls).toEqual(['/auth/ticket']);
      expect(hasPairedSession()).toBe(true);
      expect((await pairedSessionHeaders())['X-AO-Session']).toBe('cred-1');
    });
  }

  it('returns discriminated DialTicketResult and RenewalResult kinds and publishes session changes', async () => {
    const changed: Array<string | null> = [];
    const unsub = onPairedSessionChanged((backend) => changed.push(backend));
    try {
      expect(await mintDialTicketResult(vi.fn() as unknown as typeof fetch)).toEqual({ kind: 'unpaired' });
      await pairFirst();
      expect(changed).toEqual(['']);

      const mintedFetcher = vi.fn(async () => new Response(JSON.stringify({ ticket: 'tik-typed' }), { status: 200 }));
      expect(await mintDialTicketResult(mintedFetcher as unknown as typeof fetch)).toEqual({
        kind: 'minted',
        ticket: 'tik-typed',
      });

      const revokedFetcher = vi.fn(async (path: string) => {
        if (path === '/auth/ticket') return new Response('not found', { status: 404 });
        return refusal('revoked_session');
      });
      expect(await mintDialTicketResult(revokedFetcher as unknown as typeof fetch)).toEqual({ kind: 'ended' });
      expect(hasPairedSession()).toBe(false);
      expect(changed).toEqual(['', '']);

      await pairFirst();
      const transientRenew = vi.fn(async () => new Response('down', { status: 503 }));
      expect(await renewPairedSessionResult(transientRenew as unknown as typeof fetch)).toEqual({ kind: 'transient' });
      const okRenew = vi.fn(async () => grantResponse({ credential: 'cred-9', refreshSecret: 'ref-9' }));
      expect(await renewPairedSessionResult(okRenew as unknown as typeof fetch)).toEqual({ kind: 'renewed' });
    } finally {
      unsub();
    }
  });

  it('single-flights concurrent mints', async () => {
    await pairFirst();
    let resolveTicket: (r: Response) => void = () => {};
    const fetcher = vi.fn(
      () => new Promise<Response>((resolve) => { resolveTicket = resolve; }),
    );
    const a = mintDialTicket(fetcher as unknown as typeof fetch);
    const b = mintDialTicket(fetcher as unknown as typeof fetch);
    // Waited for rather than assumed: assembling the headers is async (a
    // signing device mints a proof there), so the fetcher is called a
    // microtask after the mint starts and resolving before that would
    // resolve nothing. vi.waitFor FAILS at its deadline rather than
    // returning, so a mint that never reaches the network is a failure
    // naming this line instead of a timeout naming the whole case.
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(1));
    resolveTicket(new Response(JSON.stringify({ ticket: 'tik-3' }), { status: 200 }));
    expect(await a).toBe('tik-3');
    expect(await b).toBe('tik-3');
    expect(fetcher).toHaveBeenCalledTimes(1);
  });
});

describe('probeActivation', () => {
  it('answers false while pending and true once admitted', async () => {
    await pairFirst();
    let admitted = false;
    const fetcher = vi.fn(async () =>
      admitted
        ? new Response(JSON.stringify({ ticket: 'tik-4' }), { status: 200 })
        : new Response('not found', { status: 404 }),
    );
    expect(await probeActivation(fetcher as unknown as typeof fetch)).toBe(false);
    expect(hasPairedSession()).toBe(true);
    admitted = true;
    expect(await probeActivation(fetcher as unknown as typeof fetch)).toBe(true);
  });
});

describe('clearPairedSession', () => {
  it('drops the session and keeps the device identity', async () => {
    await pairFirst();
    const key = deviceKeyThumbprint();
    clearPairedSession();
    expect(hasPairedSession()).toBe(false);
    expect(deviceKeyThumbprint()).toBe(key);
  });
});

describe('signInWithPasskey', () => {
  // The keyless path, like everything else in this file: happy-dom has no
  // IndexedDB, so the device enrolls with a bare identifier. What the
  // sign-in is asserted to do is store the SAME thing pairing stores —
  // one writer, one shape, or a passkey-signed browser and a paired one
  // would present differently on the next dial.
  const credential = {
    id: 'cred-id',
    rawId: new Uint8Array([1, 2]).buffer,
    type: 'public-key',
    authenticatorAttachment: 'platform',
    getClientExtensionResults: () => ({}),
    response: {
      clientDataJSON: new Uint8Array([3]).buffer,
      authenticatorData: new Uint8Array([4]).buffer,
      signature: new Uint8Array([5]).buffer,
      userHandle: new Uint8Array([6]).buffer,
    },
  };

  function installAuthenticator(answer: unknown = credential): void {
    Object.defineProperty(window, 'PublicKeyCredential', {
      configurable: true,
      value: function PublicKeyCredential() {},
    });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: {
        create: () => Promise.resolve(answer),
        get: () =>
          answer instanceof Error ? Promise.reject(answer) : Promise.resolve(answer),
      },
    });
  }

  afterEach(() => {
    Reflect.deleteProperty(window, 'PublicKeyCredential');
    Reflect.deleteProperty(navigator, 'credentials');
  });

  it('stores the session the finish granted, with no confirmation step', async () => {
    installAuthenticator();
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ ceremonyId: 'cer-1', options: { challenge: 'AQID' } }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }),
      )
      .mockResolvedValueOnce(grantResponse({ scopes: ['threads:read'] }));

    await signInWithPasskey('Phone', fetcher as unknown as typeof fetch);

    expect(fetcher.mock.calls[0]![0]).toBe('/auth/passkey/begin');
    const finish = fetcher.mock.calls[1]!;
    expect(finish[0]).toBe('/auth/passkey/finish');
    const body = JSON.parse((finish[1] as RequestInit).body as string) as Record<string, unknown>;
    expect(body.ceremonyId).toBe('cer-1');
    expect(body.label).toBe('Phone');
    // A device row is what a revocation reaches, so the sign-in still
    // enrolls one. Keyless here, so it presents the bare identifier.
    expect(body.keyThumbprint).toBe(deviceKeyThumbprint());
    // Pairing waits for the owner to confirm a number; a passkey
    // assertion IS the confirmation, so the session is live on arrival.
    expect(hasPairedSession()).toBe(true);
  });

  it('spends the ceremony before it enrolls anything', async () => {
    installAuthenticator(new DOMException('dismissed', 'NotAllowedError'));
    const fetcher = vi.fn().mockResolvedValueOnce(
      new Response(JSON.stringify({ ceremonyId: 'cer-1', options: { challenge: 'AQID' } }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    );

    await expect(signInWithPasskey('Phone', fetcher as unknown as typeof fetch)).rejects.toThrow();
    // No finish, and nothing stored: a dismissed prompt leaves this
    // browser exactly as it was.
    expect(fetcher).toHaveBeenCalledTimes(1);
    expect(hasPairedSession()).toBe(false);
  });

  // A sign-in refusal is worded for signing in: a save that failed on the
  // computer, the rate limit, and an answer with no reason never send the
  // person to pair again.
  it('words a sign-in the computer could not save, a rate limit and a bare refusal for signing in', async () => {
    installAuthenticator();
    const begun = () => new Response(JSON.stringify({ ceremonyId: 'cer-1', options: { challenge: 'AQID' } }), {
      status: 200, headers: { 'Content-Type': 'application/json' },
    });
    const unsaved = vi.fn().mockResolvedValueOnce(begun())
      .mockResolvedValueOnce(new Response(JSON.stringify({ reason: 'temporarily_unavailable' }), { status: 503 }));
    await expect(signInWithPasskey('Phone', unsaved as unknown as typeof fetch))
      .rejects.toThrow(/^This computer could not save your sign-in\. Try signing in again in a moment\.$/);
    const limited = vi.fn().mockResolvedValueOnce(new Response('too many requests\n', { status: 429, headers: { 'Retry-After': '5' } }));
    await expect(signInWithPasskey('Phone', limited as unknown as typeof fetch))
      .rejects.toThrow(/^This computer is limiting sign-in attempts\. Wait 5 seconds, then try again\.$/);
    const bare = vi.fn().mockResolvedValueOnce(begun()).mockResolvedValueOnce(new Response('{}', { status: 502 }));
    await expect(signInWithPasskey('Phone', bare as unknown as typeof fetch))
      .rejects.toThrow(/^The computer refused the sign-in \(HTTP 502\)\. Try signing in again\.$/);
    expect(hasPairedSession()).toBe(false);
  });

  // The passkey belongs to the person: once the device is restored or
  // forgotten it signs in again, with no link to pair.
  it('tells a removed device to restore or forget it and sign in again, not to pair', async () => {
    installAuthenticator();
    const begun = new Response(JSON.stringify({ ceremonyId: 'cer-1', options: { challenge: 'AQID' } }), {
      status: 200, headers: { 'Content-Type': 'application/json' },
    });
    const removed = vi.fn().mockResolvedValueOnce(begun).mockResolvedValueOnce(refusal('revoked_device'));
    await expect(signInWithPasskey('Phone', removed as unknown as typeof fetch)).rejects.toThrow(
      /^This device's access was removed\. Under Settings → Devices → Access & network on the computer, either restore this device or forget it, then sign in with your passkey again\.$/);
  });

  it('carries a refused begin through as the typed refusal it is', async () => {
    installAuthenticator();
    const fetcher = vi.fn().mockResolvedValueOnce(refusal('passkey_unavailable'));

    await expect(
      signInWithPasskey('Phone', fetcher as unknown as typeof fetch),
    ).rejects.toMatchObject({ reason: 'passkey_unavailable' });
    expect(hasPairedSession()).toBe(false);
  });
});

// Every exchange in this module was same-origin because the pairing link
// landed the browser on the backend it was pairing with. A shell page is
// served from its own fixed origin, which can never be a backend's, so
// each exchange is carried onto the endpoint and presents no cookie —
// while the (method, PATH) the device proof binds is byte-identical, which
// is what makes this one exchange rather than two.
describe('the auth exchanges under a shell origin', () => {
  const ENDPOINT = 'https://desk.tail-scale.ts.net:7777';

  beforeEach(() => {
    localStorage.clear();
    setHomeEndpoint(ENDPOINT);
  });

  afterEach(() => {
    localStorage.clear();
  });

  it('redeems against the endpoint, with no cookie', async () => {
    const fetcher = vi.fn().mockResolvedValue(grantResponse({ verificationNumber: '123456' }));

    await redeemPairing(PAYLOAD, 'Phone', fetcher as unknown as typeof fetch);

    const [url, init] = fetcher.mock.calls[0] as [string, RequestInit];
    expect(url).toBe(`${ENDPOINT}/auth/pair`);
    expect(init.credentials).toBe('omit');
  });

  it('mints the dial ticket against the endpoint too', async () => {
    const fetcher = vi.fn()
      .mockResolvedValueOnce(grantResponse())
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ ticket: 'tkt-1' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }),
      );
    await redeemPairing(PAYLOAD, 'Phone', fetcher as unknown as typeof fetch);

    await expect(mintDialTicket(fetcher as unknown as typeof fetch)).resolves.toBe('tkt-1');

    const [url, init] = fetcher.mock.calls[1] as [string, RequestInit];
    expect(url).toBe(`${ENDPOINT}/auth/ticket`);
    expect(init.credentials).toBe('omit');
  });

  it('adopts the endpoint a scanned payload names instead of comparing origins', () => {
    // A browser compares, because the page it is on IS the backend. A
    // shell adopts, because scanning the code is how it learns where the
    // backend is at all — and it remembers, beside the session slot.
    expect(acceptPairingEndpoint(PAYLOAD, 'https://shell.agent-overflow.invalid')).toBe(true);
    expect(homeEndpoint()).toBe('http://192.168.1.20:8123');
    expect(storedBackendEndpoint('')).toBe('http://192.168.1.20:8123');
  });

  it('refuses a payload whose endpoint names nowhere to present a credential', () => {
    expect(acceptPairingEndpoint({ ...PAYLOAD, endpoint: 'not-a-url' }, 'https://shell.test'))
      .toBe(false);
  });

  it('unpairing home forgets the session and the endpoint, and nothing else', async () => {
    // The shell's only way back to "scan a code": a fixed origin cannot
    // be navigated to a new link, so it stops knowing where home is.
    const fetcher = vi.fn().mockResolvedValue(grantResponse());
    await redeemPairing(PAYLOAD, 'Phone', fetcher as unknown as typeof fetch);
    expect(acceptPairingEndpoint(PAYLOAD, 'https://shell.agent-overflow.invalid')).toBe(true);
    storeBackendEndpoint('b-1', 'https://laptop.test:7777');
    expect(hasPairedSession()).toBe(true);

    unpairHome();

    expect(hasPairedSession()).toBe(false);
    expect(storedBackendEndpoint('')).toBe('');
    expect(storedBackendEndpoint('b-1')).toBe('https://laptop.test:7777');
  });

  it('unpairing home runs the detach steps while the credential is still held', async () => {
    // The other removal door, and the same rule: a phone withdrawing its
    // push registration is a call that needs the session it is about to
    // drop (./detachSteps.ts).
    __resetDetachStepsForTest();
    const fetcher = vi.fn().mockResolvedValue(grantResponse());
    await redeemPairing(PAYLOAD, 'Phone', fetcher as unknown as typeof fetch);
    const seen: { backend: string; held: boolean }[] = [];
    onBeforeBackendDetach((backend) => seen.push({ backend, held: hasPairedSession() }));

    unpairHome();

    expect(seen).toEqual([{ backend: '', held: true }]);
    __resetDetachStepsForTest();
  });
});

// Rotation is single-use on the backend, and presenting a spent refresh
// secret is REUSE EVIDENCE that ends the whole session family
// (internal/identity). The in-realm single-flight Map cannot see a second
// TAB, which is a second realm over the same localStorage, so two tabs
// waking together on a near-expiry credential each renewed and logged the
// person out of both. The cross-context half is ./renewalLease.ts.
//
// Two realms are the fixture: `vi.resetModules()` plus a dynamic import
// gives a genuinely separate module instance, which is what a second tab
// is, over the localStorage happy-dom already shares between them.
describe('renewal across browsing contexts', () => {
  type Tab = typeof import('./deviceSession');

  async function openTab(): Promise<Tab> {
    vi.resetModules();
    return await import('./deviceSession');
  }

  /** A near-expiry stored session, so any dial renews before it tickets. */
  async function pairNearExpiry(tab: Tab): Promise<void> {
    const fetcher = vi.fn(async () => grantResponse({ expiresAtMs: Date.now() + 1_000 }));
    await tab.redeemPairing(PAYLOAD, 'My phone', fetcher as unknown as typeof fetch);
  }

  it('rotates once for two tabs dialing at the same moment', async () => {
    const tabA = await openTab();
    const tabB = await openTab();
    await pairNearExpiry(tabA);

    let rotations = 0;
    const fetcher = (async (path: string) => {
      if (path === '/auth/token') {
        rotations++;
        return grantResponse({
          credential: `cred-${rotations + 1}`,
          refreshSecret: `refresh-${rotations + 1}`,
          expiresAtMs: Date.now() + 15 * 60_000,
        });
      }
      return new Response(JSON.stringify({ ticket: 'tik' }), { status: 200 });
    }) as unknown as typeof fetch;

    const [a, b] = await Promise.all([tabA.mintDialTicket(fetcher), tabB.mintDialTicket(fetcher)]);

    // A second POST here is the defect: it presents the secret the first
    // one just spent, and the backend reads that as reuse.
    expect(rotations).toBe(1);
    // And both tabs are dialing, not just the winner. The loser's answer
    // is the winner's rotation, read back out of the shared store.
    expect([a, b]).toEqual(['tik', 'tik']);
    expect(hasPairedSession()).toBe(true);
  });

  it('renews through a lease left behind by a tab that was killed', async () => {
    const tab = await openTab();
    await pairNearExpiry(tab);
    // No context can release a lease it died holding, so time is the only
    // release there is. Without the expiry this renewal never happens.
    localStorage.setItem(
      renewalLeaseKey('agent-overflow:deviceSession'),
      JSON.stringify({ id: 'a-tab-that-is-gone', at: Date.now() - 60_000 }),
    );

    let rotations = 0;
    const fetcher = (async (path: string) => {
      if (path === '/auth/token') {
        rotations++;
        return grantResponse({ credential: 'cred-2', refreshSecret: 'refresh-2' });
      }
      return new Response(JSON.stringify({ ticket: 'tik-2' }), { status: 200 });
    }) as unknown as typeof fetch;

    expect(await tab.mintDialTicket(fetcher)).toBe('tik-2');
    expect(rotations).toBe(1);
  });

  it('tells the work it has lost the lease the moment another context claims it', async () => {
    // The tie two contexts can both win: each writes, each reads its own
    // value back. The verdict is therefore re-read at the step that
    // cannot be taken back, which is what this pins.
    const key = renewalLeaseKey('agent-overflow:deviceSession');
    const seen: boolean[] = [];
    await withRenewalLease(key, async (hold) => {
      seen.push(hold.held());
      localStorage.setItem(key, JSON.stringify({ id: 'another-tab', at: Date.now() }));
      seen.push(hold.held());
    });

    expect(seen).toEqual([true, false]);
    // And the release left the other context's lease alone: removing it
    // would put two contexts inside at once.
    expect(localStorage.getItem(key)).toContain('another-tab');
  });
});

it.each([401, 408, 429, 500, 503])('keeps the pairing when renewal gets an unstructured HTTP %s response', async (status) => {
  await pairFirst();
  const unavailable = vi.fn(async (path: string) => path === '/auth/ticket'
    ? new Response('not found', { status: 404 })
    : new Response('<html>Upstream unavailable</html>', { status }));
  expect(await mintDialTicket(unavailable as unknown as typeof fetch)).toBeNull();
  expect(hasPairedSession()).toBe(true);
  const recovered = vi.fn(async () => new Response(JSON.stringify({ ticket: 'reconnected' }), { status: 200 }));
  expect(await mintDialTicket(recovered as unknown as typeof fetch)).toBe('reconnected');
});
