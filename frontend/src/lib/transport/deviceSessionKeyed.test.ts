// The paired-session flow as a device that CAN sign performs it. Its
// sibling deviceSession.test.ts covers the same flow for a device that
// cannot (spec §15 constraint 6), and the two must both keep passing:
// this phase added a stronger presentation without removing the weaker
// one, because the weaker one is the only one a plain-HTTP LAN browser
// can make.
//
// Split into its own file because the difference between the two is
// environmental (whether IndexedDB exists), and the install below is
// what supplies it. happy-dom provides none, so a single file could not
// stage both.
import { installFakeIndexedDB } from '../../test/helpers/fakeIndexedDB';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { __resetDeviceKeyCacheForTest, clearDeviceKey, DeviceKeyUnavailableError, enrollDeviceKey } from './deviceKey';
import { BootstrapRejectedError, defaultBootstrap } from './bootstrap';
import {
  clearPairedSession,
  hasPairedSession,
  mintDialTicket,
  pairedSessionHeaders,
  redeemPairing,
  renewPairedSession,
  type PairingPayload,
} from './deviceSession';

const PAYLOAD: PairingPayload = {
  v: 1,
  backendId: 'backend-1',
  backendName: 'Home',
  endpoint: 'http://192.168.1.20:8123',
  token: 'link-token-abc',
};

const DEVICE_KEY_HEADER = 'X-AO-Device-Key';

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

function decodeSegment(segment: string): string {
  const padded = segment.replaceAll('-', '+').replaceAll('_', '/');
  return atob(padded.padEnd(padded.length + ((4 - (padded.length % 4)) % 4), '='));
}

interface ProofPayload {
  htm: string;
  htp: string;
  jti: string;
  iatMs: number;
}

function proofPayload(proof: string): ProofPayload {
  return JSON.parse(decodeSegment(proof.split('.')[1])) as ProofPayload;
}

/** A proof, as opposed to the bare identifier a keyless device sends. */
function isSignedProof(value: string | undefined): boolean {
  return typeof value === 'string' && value.split('.').length === 3;
}

function headersOf(call: unknown): Record<string, string> {
  return (call as [string, RequestInit])[1].headers as Record<string, string>;
}

async function pairFirst(): Promise<void> {
  const fetcher = vi.fn(async () => grantResponse());
  await redeemPairing(PAYLOAD, 'My phone', fetcher as unknown as typeof fetch);
}

// Per test: a test that stubs a global unstubs them all, IndexedDB's too.
beforeEach(async () => {
  installFakeIndexedDB();
  localStorage.clear();
  await clearDeviceKey();
});

describe('redeemPairing on a device that can sign', () => {
  it('proves the key in the redemption itself and claims no bare identifier', async () => {
    const fetcher = vi.fn(async () => grantResponse({ verificationNumber: '123456' }));
    await redeemPairing(PAYLOAD, 'My phone', fetcher as unknown as typeof fetch);

    const [path, init] = fetcher.mock.calls[0] as unknown as [string, RequestInit];
    expect(path).toBe('/auth/pair');
    const headers = init.headers as Record<string, string>;
    const proof = headers[DEVICE_KEY_HEADER];
    expect(isSignedProof(proof)).toBe(true);
    // Bound to the redemption request, so the same proof presented on
    // any other route proves nothing there.
    expect(proofPayload(proof)).toMatchObject({ htm: 'POST', htp: '/auth/pair' });

    // The body's identifier is the KEYLESS device's claim. A signed
    // redemption names its key inside the proof, and sending a second,
    // weaker claim about the same fact would invite the two to disagree.
    const body = JSON.parse(init.body as string) as Record<string, string>;
    expect(body.keyThumbprint).toBe('');
    expect(hasPairedSession()).toBe(true);
  });

  it('enrols one key, so re-pairing the same browser is the same device', async () => {
    await pairFirst();
    const firstPair = await enrollDeviceKey();
    const firstJwk = await crypto.subtle.exportKey('jwk', firstPair!.publicKey);

    clearPairedSession();
    await pairFirst();
    const secondPair = await enrollDeviceKey();
    const secondJwk = await crypto.subtle.exportKey('jwk', secondPair!.publicKey);
    expect(secondJwk.x).toBe(firstJwk.x);
  });
});

describe('presenting a key-bound session', () => {
  it('signs the manifest fetch for the route it is presented on', async () => {
    await pairFirst();
    const headers = await pairedSessionHeaders('GET', '/bootstrap.json');
    expect(headers['X-AO-Session']).toBe('cred-1');
    expect(isSignedProof(headers[DEVICE_KEY_HEADER])).toBe(true);
    expect(proofPayload(headers[DEVICE_KEY_HEADER])).toMatchObject({
      htm: 'GET',
      htp: '/bootstrap.json',
    });
  });

  it('signs the ticket mint, and never twice with the same proof', async () => {
    await pairFirst();
    const fetcher = vi.fn(
      async () => new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 }),
    );
    expect(await mintDialTicket(fetcher as unknown as typeof fetch)).toBe('tik-1');
    expect(await mintDialTicket(fetcher as unknown as typeof fetch)).toBe('tik-1');

    const first = headersOf(fetcher.mock.calls[0])[DEVICE_KEY_HEADER];
    const second = headersOf(fetcher.mock.calls[1])[DEVICE_KEY_HEADER];
    expect(isSignedProof(first)).toBe(true);
    expect(proofPayload(first)).toMatchObject({ htm: 'POST', htp: '/auth/ticket' });
    // A proof is spent on first use. Caching one would be refused as a
    // replay, so the two mints must not have sent the same bytes.
    expect(second).not.toBe(first);
    expect(proofPayload(second).jti).not.toBe(proofPayload(first).jti);
  });

  it('mints a FRESH proof for the retry after a renewal', async () => {
    await pairFirst();
    let minted = 0;
    const fetcher = vi.fn(async (path: string) => {
      if (path === '/auth/token') return grantResponse({ credential: 'cred-2' });
      minted += 1;
      return minted === 1
        ? new Response('not found', { status: 404 })
        : new Response(JSON.stringify({ ticket: 'tik-2' }), { status: 200 });
    });
    expect(await mintDialTicket(fetcher as unknown as typeof fetch)).toBe('tik-2');

    const ticketProofs = fetcher.mock.calls
      .filter((call) => call[0] === '/auth/ticket')
      .map((call) => headersOf(call)[DEVICE_KEY_HEADER]);
    expect(ticketProofs).toHaveLength(2);
    expect(ticketProofs[1]).not.toBe(ticketProofs[0]);

    // The renewal itself is signed too, and bound to its own route.
    const renewal = fetcher.mock.calls.find((call) => call[0] === '/auth/token');
    expect(proofPayload(headersOf(renewal)[DEVICE_KEY_HEADER])).toMatchObject({
      htm: 'POST',
      htp: '/auth/token',
    });
  });
});

// The recovery story for the one failure this design introduces: a
// device enrolled `key` whose IndexedDB was cleared while its
// localStorage session survived. It cannot sign, and the backend refuses
// the bare identifier from a key-bound device — so presenting one would
// spend a round trip to be told what the page already knows.
describe('a key-bound session whose key is gone', () => {
  it('clears the session rather than presenting a weaker claim', async () => {
    await pairFirst();
    await clearDeviceKey();

    const headers = await pairedSessionHeaders('GET', '/bootstrap.json');
    expect(headers).toEqual({});
    expect(hasPairedSession()).toBe(false);
  });

  it('never reaches the network to find that out', async () => {
    await pairFirst();
    await clearDeviceKey();

    const fetcher = vi.fn();
    expect(await mintDialTicket(fetcher as unknown as typeof fetch)).toBeNull();
    expect(fetcher).not.toHaveBeenCalled();
  });
});

describe('transient device-key storage errors keep the paired session', () => {
  it('throws retryably from pairedSessionHeaders without clearing localStorage', async () => {
    await pairFirst();
    __resetDeviceKeyCacheForTest();
    const openSpy = vi.spyOn(indexedDB, 'open').mockImplementation(() => {
      throw new DOMException('IDB unavailable after resume', 'InvalidStateError');
    });
    try {
      await expect(pairedSessionHeaders('GET', '/bootstrap.json')).rejects.toBeInstanceOf(
        DeviceKeyUnavailableError,
      );
      expect(hasPairedSession()).toBe(true);
    } finally {
      openSpy.mockRestore();
    }
  });

  it('keeps the paired session when IndexedDB fails during mintDialTicket or renewPairedSession', async () => {
    await pairFirst();
    __resetDeviceKeyCacheForTest();
    const openSpy = vi.spyOn(indexedDB, 'open').mockImplementation(() => {
      throw new DOMException('IDB unavailable after resume', 'InvalidStateError');
    });
    try {
      const fetcher = vi.fn(async () => new Response('', { status: 405 }));
      expect(await mintDialTicket(fetcher as unknown as typeof fetch)).toBeNull();
      expect(hasPairedSession()).toBe(true);
      expect(await renewPairedSession(fetcher as unknown as typeof fetch)).toBe(false);
      expect(hasPairedSession()).toBe(true);
    } finally {
      openSpy.mockRestore();
    }
  });
});

describe('concurrent renewal during header minting', () => {
  it('presents the rotated credential instead of empty headers when storage rotates mid-sign', async () => {
    await pairFirst();
    __resetDeviceKeyCacheForTest();
    const realSign = crypto.subtle.sign.bind(crypto.subtle);
    const signSpy = vi.spyOn(crypto.subtle, 'sign').mockImplementation(async (alg, key, data) => {
      const stored = JSON.parse(localStorage.getItem('agent-overflow:deviceSession')!);
      localStorage.setItem(
        'agent-overflow:deviceSession',
        JSON.stringify({ ...stored, credential: 'cred-rotated', refreshSecret: 'refresh-2' }),
      );
      return realSign(alg, key, data);
    });
    try {
      const headers = await pairedSessionHeaders('GET', '/bootstrap.json');
      expect(headers['X-AO-Session']).toBe('cred-rotated');
      expect(isSignedProof(headers[DEVICE_KEY_HEADER])).toBe(true);
    } finally {
      signSpy.mockRestore();
    }
  });

  it('reloads IndexedDB instead of signing with a stale cached key when another tab replaces the pairing', async () => {
    await pairFirst();
    const firstHeaders = await pairedSessionHeaders('GET', '/bootstrap.json');
    const firstHeaderObj = JSON.parse(decodeSegment(firstHeaders[DEVICE_KEY_HEADER].split('.')[0])) as {
      jwk: { x: string; y: string };
    };

    // Simulate another tab clearing/replacing IndexedDB with a new key B while
    // this tab still holds key A in its module cache, then writing sess-2 into
    // shared localStorage.
    const generated = (await crypto.subtle.generateKey(
      { name: 'ECDSA', namedCurve: 'P-256' },
      false,
      ['sign', 'verify'],
    )) as CryptoKeyPair;
    const newJwk = await crypto.subtle.exportKey('jwk', generated.publicKey);
    await new Promise<void>((resolve, reject) => {
      const req = indexedDB.open('agent-overflow-device-key', 1);
      req.onsuccess = () => {
        const db = req.result;
        const tx = db.transaction('keys', 'readwrite');
        tx.objectStore('keys').put({ privateKey: generated.privateKey, publicKey: generated.publicKey }, 'device');
        tx.oncomplete = () => { db.close(); resolve(); };
        tx.onerror = () => { db.close(); reject(tx.error); };
      };
      req.onerror = () => reject(req.error);
    });
    localStorage.setItem(
      'agent-overflow:deviceSession',
      JSON.stringify({
        sessionId: 'sess-2',
        credential: 'cred-2',
        expiresAtMs: Date.now() + 15 * 60_000,
        refreshSecret: 'refresh-2',
        proofKind: 'key',
      }),
    );

    const nextHeaders = await pairedSessionHeaders('GET', '/bootstrap.json');
    const nextHeaderObj = JSON.parse(decodeSegment(nextHeaders[DEVICE_KEY_HEADER].split('.')[0])) as {
      jwk: { x: string; y: string };
    };
    expect(nextHeaders['X-AO-Session']).toBe('cred-2');
    expect(nextHeaderObj.jwk.x).toBe(newJwk.x);
    expect(nextHeaderObj.jwk.x).not.toBe(firstHeaderObj.jwk.x);
    expect(hasPairedSession()).toBe(true);
  });

  it('recovers defaultBootstrap across a backend restart after a transient IndexedDB outage', async () => {
    await pairFirst();
    __resetDeviceKeyCacheForTest();

    let idbDown = true;
    const realOpen = indexedDB.open.bind(indexedDB);
    const openSpy = vi.spyOn(indexedDB, 'open').mockImplementation((...args: Parameters<typeof indexedDB.open>) => {
      if (idbDown) throw new DOMException('IDB suspended after resume', 'InvalidStateError');
      return realOpen(...args);
    });
    const fetchSpy = vi.fn(async (_url: string, init?: RequestInit) => {
      const headers = init?.headers as Record<string, string>;
      expect(headers['X-AO-Session']).toBe('cred-1');
      expect(isSignedProof(headers[DEVICE_KEY_HEADER])).toBe(true);
      return new Response(
        JSON.stringify({
          wsUrl: `${window.location.protocol === 'https:' ? 'wss:' : 'ws:'}//${window.location.host}/ws`,
          launchId: 'launch-after-restart',
          remote: true,
        }),
        { status: 200, headers: { 'content-type': 'application/json' } },
      );
    });
    vi.stubGlobal('fetch', fetchSpy);
    try {
      const firstErr = await defaultBootstrap().catch((err: unknown) => err);
      expect(firstErr).toBeInstanceOf(DeviceKeyUnavailableError);
      expect(firstErr).not.toBeInstanceOf(BootstrapRejectedError);
      expect(hasPairedSession()).toBe(true);
      expect(fetchSpy).not.toHaveBeenCalled();

      idbDown = false;
      const manifest = await defaultBootstrap();
      expect(manifest.launchId).toBe('launch-after-restart');
      expect(hasPairedSession()).toBe(true);
      expect(fetchSpy).toHaveBeenCalledTimes(1);
    } finally {
      openSpy.mockRestore();
      vi.unstubAllGlobals();
    }
  });
});

// A session stored before phase 5 records no proofKind, and the v81
// migration defaulted its device row to `bearer`. The two agree without
// either being told, which is the whole of the migration: such a device
// keeps presenting the identifier it always did, on a browser that is
// now perfectly capable of signing.
describe('a session stored before the signed proof existed', () => {
  it('keeps presenting the bare identifier its device row still expects', async () => {
    localStorage.setItem(
      'agent-overflow:deviceSession',
      JSON.stringify({
        sessionId: 'sess-old',
        credential: 'cred-old',
        expiresAtMs: Date.now() + 15 * 60_000,
        refreshSecret: 'refresh-old',
      }),
    );

    const headers = await pairedSessionHeaders('GET', '/bootstrap.json');
    expect(headers['X-AO-Session']).toBe('cred-old');
    expect(isSignedProof(headers[DEVICE_KEY_HEADER])).toBe(false);
    expect(headers[DEVICE_KEY_HEADER]).toMatch(/^[A-Za-z0-9_-]{43}$/);
    expect(hasPairedSession()).toBe(true);
  });
});
