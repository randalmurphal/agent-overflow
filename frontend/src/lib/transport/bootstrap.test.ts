// Locality of the document origin decides whether a refused bootstrap
// credential is terminal (see wsClient's credentialDead latch): a page
// served over the network can only be re-credentialled by re-opening a
// share link, while a loopback page is handed a fresh page URL by the
// shell that launched it. Getting this predicate wrong in either
// direction is a user-visible bug — a false "remote" tells a desktop
// user to reopen a share link that does not exist, and a false
// "loopback" leaves a phone retrying a dead session forever.

import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  BACKEND_MANIFEST_TIMEOUT_MS,
  BootstrapRejectedError,
  defaultBootstrap,
  isLoopbackHostname,
  pageServedOverLoopback,
  validateWsUrl,
} from './bootstrap';
import { clearPairedSession, onPairedSessionChanged, redeemPairing } from './deviceSession';
import { isHostWindow } from './pageHost';
import { setHomeEndpoint } from './homeEndpoint';
import { fetchBackendManifest } from './manifestBackends';
import { __resetHarnessModeForTest, harnessInterval, harnessPageMarker, isHarnessSession } from './harnessMode';
import { getBackendIdentity } from './backendIdentity';
import { manifestBackendDescriptors } from './manifestBackends';
import { BackendStartingError, STARTUP_REPORT_LIMIT_BYTES } from './startupProgress';
import { __resetPasskeyOfferForTest, passkeyOfferAnswered, passkeysUsable } from './passkey';
import { HOME_BACKEND } from './backendKey';
import { __resetScopesForTest, grantedScopes, hasScope, pageGrantsKnown } from './scopes';

describe('isLoopbackHostname', () => {
  it('accepts every host that names this machine', () => {
    // The embedded webview loads 127.0.0.1 (cmd/agent-overflow-windows
    // builds exactly that URL); dev servers and the --connect stub use
    // localhost; ::1 arrives without brackets from location.hostname.
    for (const host of [
      '127.0.0.1',
      '127.0.0.53',
      '127.1.2.3',
      'localhost',
      'LOCALHOST',
      'app.localhost',
      '::1',
      '[::1]',
      '  localhost  ',
    ]) {
      expect(isLoopbackHostname(host), host).toBe(true);
    }
  });

  it('rejects hosts that came off the network', () => {
    for (const host of [
      '192.168.1.24', // the LAN share URL (internal/network)
      '10.0.0.5',
      '172.17.0.2',
      'desktop.tailnet.ts.net',
      'example.com',
      // Near-misses that must not read as loopback: a name that merely
      // contains the string, and an address outside 127.0.0.0/8.
      'notlocalhost',
      'localhost.untrusted.invalid',
      '128.0.0.1',
      '1.127.0.0',
      '',
    ]) {
      expect(isLoopbackHostname(host), host).toBe(false);
    }
  });
});

describe('pageServedOverLoopback', () => {
  // happy-dom serves tests from http://localhost/.
  it('reads the current document origin for both loopback and networked hosts', () => {
    expect(pageServedOverLoopback()).toBe(true);

    const prevLocation = Object.getOwnPropertyDescriptor(window, 'location');
    try {
      for (const remoteUrl of ['https://ao.example.test/', 'http://192.168.1.24:8080/']) {
        Object.defineProperty(window, 'location', {
          configurable: true,
          value: new URL(remoteUrl),
        });
        expect(pageServedOverLoopback(), remoteUrl).toBe(false);
      }
    } finally {
      if (prevLocation) Object.defineProperty(window, 'location', prevLocation);
    }
  });
});

// The transport builds its manifest's wsUrl from the inbound request's
// Host header (internal/transport/server.go deriveWSURL), so on every
// same-origin boot path — embedded webview, WSL launcher window, LAN
// browser, dev (the Go server proxies Vite, so the page origin is still
// the Go server's) — the answer names the exact authority the page was
// loaded from. Anything else in that manifest is a manifest that was
// tampered with in flight.
describe('validateWsUrl against the page origin', () => {
  const httpPage = { protocol: 'http:', host: '127.0.0.1:34567' };
  const httpsPage = { protocol: 'https:', host: 'desktop.tailnet.ts.net' };
  const accepts = (url: string, page: { protocol: string; host: string }) =>
    expect(() => validateWsUrl(url, page)).not.toThrow();
  const rejects = (url: string, page: { protocol: string; host: string }) =>
    expect(() => validateWsUrl(url, page)).toThrow(/not same-origin/);

  it('accepts the URL the transport derives from the page Host header', () => {
    accepts('ws://127.0.0.1:34567/ws', httpPage);
    accepts('wss://desktop.tailnet.ts.net/ws', httpsPage);
  });

  it('rejects a different host', () => {
    rejects('ws://untrusted.example.com/ws', httpPage);
    rejects('ws://127.0.0.2:34567/ws', httpPage);
  });

  // Host alone is not the origin: a second server on the same machine is
  // a different security principal, and on a LAN bind it may not even be
  // ours.
  it('rejects a different port on the same host', () => {
    rejects('ws://127.0.0.1:34568/ws', httpPage);
    rejects('ws://127.0.0.1/ws', httpPage);
  });

  // A TLS-fronted page must not be downgraded to a cleartext socket, and
  // a plain-http page has no wss listener to reach.
  it('pairs the ws scheme with the page scheme', () => {
    rejects('wss://127.0.0.1:34567/ws', httpPage);
    rejects('ws://desktop.tailnet.ts.net/ws', httpsPage);
  });

  // ws:/http: and wss:/https: share default ports, so the URL parser
  // normalises an explicit default away on both sides and the two
  // spellings must still match.
  it('treats an explicit default port as the default port', () => {
    accepts('ws://localhost:80/ws', { protocol: 'http:', host: 'localhost' });
    accepts('wss://example.com:443/ws', { protocol: 'https:', host: 'example.com' });
  });

  it('rejects an unparseable url', () => {
    expect(() => validateWsUrl('not a url', httpPage)).toThrow(/invalid/);
    expect(() => validateWsUrl('/ws', httpPage)).toThrow(/invalid/);
    expect(() => validateWsUrl('nonsense', httpPage)).toThrow(/invalid/);
  });

  it('rejects a non-ws scheme', () => {
    expect(() => validateWsUrl('http://127.0.0.1:34567/ws', httpPage)).toThrow(/scheme not ws\/wss/);
    expect(() => validateWsUrl('javascript:alert(1)', httpPage)).toThrow();
  });

  it('refuses URL credentials and fragments before opening a socket', () => {
    for (const value of ['ws://user:secret@127.0.0.1:34567/ws', 'ws://127.0.0.1:34567/ws#fragment']) {
      expect(() => validateWsUrl(value, httpPage)).toThrow('cannot contain credentials or a fragment');
    }
  });
});

// SAME_ORIGIN_WS is what the transport's own manifest would carry for
// this document — derived rather than spelled out, since the environment
// picks the port the suite runs on.
const SAME_ORIGIN_WS = `ws://${window.location.host}/ws`;

describe('defaultBootstrap', () => {
  // The page ticket lives in the URL, so each case stamps the URL it is
  // describing and the reset puts the document back on a bare path.
  function setPageSearch(search: string): void {
    window.history.replaceState(null, '', window.location.pathname + search);
  }

  afterEach(() => {
    setPageSearch('');
    vi.unstubAllGlobals();
  });

  function manifestResponse(body: unknown): Response {
    return new Response(JSON.stringify(body), {
      status: 200,
      headers: { 'content-type': 'application/json' },
    });
  }

  it('spends the URL ticket on the manifest fetch and scrubs it', async () => {
    setPageSearch('?t=ticket-1&cid=desktop-1');
    const fetchMock = vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS }));
    vi.stubGlobal('fetch', fetchMock);

    await expect(defaultBootstrap()).resolves.toMatchObject({ wsUrl: SAME_ORIGIN_WS });

    expect(fetchMock).toHaveBeenCalledWith(
      '/bootstrap.json?t=ticket-1',
      expect.objectContaining({ credentials: 'same-origin' }),
    );
    // Only the ticket is removed; the parameters the shell stamped for
    // the SPA to read (client identity, run mode) survive.
    expect(window.location.search).toBe('?cid=desktop-1');
  });

  // The refetch after a run of connect failures carries nothing: the
  // ticket is spent, and the session cookie the browser attaches is the
  // whole credential. A fetch that still demanded a ticket would make
  // every reconnect refetch a refusal.
  it('fetches without a ticket once the URL has none', async () => {
    const fetchMock = vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS }));
    vi.stubGlobal('fetch', fetchMock);

    await expect(defaultBootstrap()).resolves.toMatchObject({ wsUrl: SAME_ORIGIN_WS });

    expect(fetchMock).toHaveBeenCalledWith(
      '/bootstrap.json',
      expect.objectContaining({ credentials: 'same-origin' }),
    );
  });

  // The hazard the origin check exists for: the manifest's wsUrl must
  // name the origin that served the page. A manifest naming somewhere
  // else was tampered with in flight, and honouring it would point the
  // page's socket at another authority.
  it('refuses a cross-origin wsUrl from the fetched manifest', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: 'ws://untrusted.example.com/ws' })));

    await expect(defaultBootstrap()).rejects.toThrow(/not same-origin/);
  });

  // Whether the page is the host's own window is the backend's answer, from
  // the window ticket, and every manifest restates it.
  it('publishes whether the page is the host window', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, hostWindow: true })));
    await defaultBootstrap();
    expect(isHostWindow()).toBe(true);
    vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS })));
    await defaultBootstrap();
    expect(isHostWindow()).toBe(false);
  });

  it('applies carried sessionScopes on HOME for paired --connect manifests, denies host, and clears on refetch', async () => {
    __resetScopesForTest();
    // 1. Paired --connect manifest: remote=true + sessionScopes (including
    //    malformed 'host' which must be stripped).
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        manifestResponse({
          wsUrl: SAME_ORIGIN_WS,
          remote: true,
          sessionScopes: ['threads:read', 'files:read', 'host'],
        }),
      ),
    );
    await defaultBootstrap();
    expect(grantedScopes().source).toBe('paired-session');
    expect(grantedScopes().onHost).toBe(false);
    expect(hasScope('threads:read', HOME_BACKEND)).toBe(true);
    expect(hasScope('files:read', HOME_BACKEND)).toBe(true);
    expect(hasScope('threads:operate', HOME_BACKEND)).toBe(false);
    expect(hasScope('host')).toBe(false);

    // 2. Explicitly empty sessionScopes resolves as paired-session with zero grants.
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        manifestResponse({
          wsUrl: SAME_ORIGIN_WS,
          remote: true,
          sessionScopes: [],
        }),
      ),
    );
    await defaultBootstrap();
    expect(grantedScopes().source).toBe('paired-session');
    expect(hasScope('threads:read', HOME_BACKEND)).toBe(false);

    // 3. Refetch without sessionScopes clears the carried grants on HOME.
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, remote: true })),
    );
    await defaultBootstrap();
    expect(grantedScopes().source).toBe('unpaired');
    expect(hasScope('threads:read', HOME_BACKEND)).toBe(false);
    __resetScopesForTest();
  });

  // Only a manifest that says harness can shorten a frontend timer; an
  // ordinary or soak boot's manifest that carried timing anyway is ignored.
  it('reads harness timing only from a harness manifest', async () => {
    const timing = { 'unreachable-settle': 2000 };
    vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, harnessTiming: timing })));
    await defaultBootstrap();
    expect(harnessInterval('unreachable-settle', 30_000)).toBe(30_000);
    vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, harness: true, harnessTiming: timing })));
    await defaultBootstrap();
    expect(harnessInterval('unreachable-settle', 30_000)).toBe(2000);
    expect(harnessInterval('agent-row-linger', 8_000)).toBe(8_000);
  });

  // Every accepted manifest replaces the page's timing: a later value wins,
  // a manifest without overrides restores the product timers, and a later
  // manifest naming a timer this build cannot read is refused.
  it('replaces harness timing on every manifest', async () => {
    const serve = (fields: Record<string, unknown>) =>
      vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, ...fields })));
    serve({ harness: true, harnessTiming: { 'agent-row-linger': 1000 } });
    await defaultBootstrap();
    expect(harnessInterval('agent-row-linger', 60_000)).toBe(1000);
    serve({ harness: true, harnessTiming: { 'agent-row-linger': 3000 } });
    await defaultBootstrap();
    expect(harnessInterval('agent-row-linger', 60_000)).toBe(3000);
    serve({ harness: true });
    await defaultBootstrap();
    expect(harnessInterval('agent-row-linger', 60_000)).toBe(60_000);
    serve({ harness: true, harnessTiming: { 'unreachable-settle': 2000 } });
    await defaultBootstrap();
    serve({ wsUrl: SAME_ORIGIN_WS });
    await defaultBootstrap();
    expect(harnessInterval('unreachable-settle', 30_000)).toBe(30_000);
    serve({ harness: true, harnessTiming: { 'unreachable-settle': 2000 } });
    await defaultBootstrap();
    serve({ harness: true, harnessTiming: { 'some-timer': 10 } });
    await expect(defaultBootstrap()).rejects.toThrow(/unknown timer/);
  });

  it.each([
    [{ 'some-timer': 10 }],
    [{ 'agent-row-linger': 0 }],
    [{ 'agent-row-linger': '3s' }],
    [[1]],
    // setTimeout holds a whole number of milliseconds up to 2^31-1.
    [{ 'agent-row-linger': 1.5 }],
    [{ 'agent-row-linger': 0.5 }],
    [{ 'agent-row-linger': 2 ** 31 }],
  ])(
    'refuses harness timing this build cannot read: %j',
    async (harnessTiming) => {
      vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, harness: true, harnessTiming })));
      await expect(defaultBootstrap()).rejects.toThrow(/harnessTiming/);
      expect(harnessInterval('agent-row-linger', 60_000)).toBe(60_000);
    },
  );

  // A manifest refused for its timing publishes none of its other fields.
  it('publishes nothing from a manifest it refuses', async () => {
    __resetHarnessModeForTest();
    vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, backendId: 'kept', replicaGeneration: 'g1' })));
    await defaultBootstrap();
    const before = { identity: getBackendIdentity(), backends: manifestBackendDescriptors() };
    vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({
      wsUrl: SAME_ORIGIN_WS,
      backendId: 'refused',
      replicaGeneration: 'g2',
      hostWindow: true,
      harness: true,
      pageMarker: 'refused-page',
      backends: [{ id: 'other', wsUrl: SAME_ORIGIN_WS, bootstrapUrl: '/bootstrap.json' }],
      harnessTiming: { 'agent-row-linger': 0.5 },
    })));
    await expect(defaultBootstrap()).rejects.toThrow(/harnessTiming/);
    expect(isHostWindow(), 'host window').toBe(false);
    expect(isHarnessSession(), 'harness session').toBe(false);
    expect(harnessPageMarker(), 'page marker').toBe('');
    expect(getBackendIdentity(), 'backend identity').toEqual(before.identity);
    expect(manifestBackendDescriptors(), 'manifest backends').toEqual(before.backends);
  });

  it.each([1, 2 ** 31 - 1])('takes a page timer of %d ms, the ends of what setTimeout holds', async (ms) => {
    vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, harness: true, harnessTiming: { 'agent-row-linger': ms } })));
    await defaultBootstrap();
    expect(harnessInterval('agent-row-linger', 60_000)).toBe(ms);
  });

  // A page whose window this application owns is handed its ticket by
  // injection, so nothing credential-shaped is on its URL and there is
  // nothing to scrub. The exchange is otherwise identical.
  it('spends the injected ticket when the host owns the window', async () => {
    setPageSearch('?host=webview&cid=desktop-1');
    (window as unknown as Record<string, unknown>).__aoPageTicket = 'ticket-injected';
    const fetchMock = vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS }));
    vi.stubGlobal('fetch', fetchMock);

    await expect(defaultBootstrap()).resolves.toMatchObject({ wsUrl: SAME_ORIGIN_WS });

    expect(fetchMock).toHaveBeenCalledWith(
      '/bootstrap.json?t=ticket-injected',
      expect.objectContaining({ credentials: 'same-origin' }),
    );
    // The marker survives, exactly as the mode and client id do: it is a
    // fact about the shell, not a credential.
    expect(window.location.search).toBe('?host=webview&cid=desktop-1');
    delete (window as unknown as Record<string, unknown>).__aoPageTicket;
  });

  // A refused exchange is the one case where re-presenting the delivered
  // ticket is pointless, so the page drops it and the retry ladder's next
  // lap waits for a fresh injection instead.
  it('forgets an injected ticket the backend refused', async () => {
    setPageSearch('?host=webview');
    (window as unknown as Record<string, unknown>).__aoPageTicket = 'ticket-dead';
    vi.stubGlobal('fetch', vi.fn(async () => new Response('not found', { status: 404 })));

    await expect(defaultBootstrap()).rejects.toBeInstanceOf(BootstrapRejectedError);
    expect((window as unknown as Record<string, unknown>).__aoPageTicket).toBeUndefined();
  });

  it('surfaces a refusal as BootstrapRejectedError', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('not found', { status: 404 })));

    await expect(defaultBootstrap()).rejects.toBeInstanceOf(BootstrapRejectedError);
  });

  // A paired page presents its stored session credential on the
  // manifest fetch: its one-time ticket is long spent and its cookie
  // dies with the backend launch that planted it, so after a restart
  // the session credential is the only thing that still names it.
  it('presents the paired session credential on the manifest fetch', async () => {
    localStorage.clear();
    try {
      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-1',
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: window.location.origin, token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      const fetchMock = vi.fn(async (_url: string, init?: RequestInit) => {
        void _url;
        void init;
        return manifestResponse({ wsUrl: SAME_ORIGIN_WS });
      });
      vi.stubGlobal('fetch', fetchMock);

      await expect(defaultBootstrap()).resolves.toMatchObject({ wsUrl: SAME_ORIGIN_WS });

      const headers = fetchMock.mock.calls[0]![1]!.headers as Record<string, string>;
      expect(headers['X-AO-Session']).toBe('cred-1');
      expect(headers['X-AO-Device-Key']).toBeTruthy();
    } finally {
      clearPairedSession();
    }
  });

  // A refusal with a session still stored gets ONE renewal and one
  // retry: the access credential may simply have aged out between
  // visits, and the refresh exchange is what decides whether the
  // session is dead.
  it.each([200, 503])('releases the refused manifest before renewal and handles retry HTTP %s', async (retryStatus) => {
    localStorage.clear();
    try {
      const refused = new Response('not found', { status: 404 });
      const refusedCancel = vi.spyOn(refused.body!, 'cancel');
      const retried = retryStatus === 200
        ? manifestResponse({ wsUrl: SAME_ORIGIN_WS }) : new Response('not ready', { status: retryStatus });
      const retriedCancel = vi.spyOn(retried.body!, 'cancel');
      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-stale',
            expiresAtMs: Date.now() + 900_000,
            refreshSecret: 'refresh-1',
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: window.location.origin, token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
        void init;
        if (url === '/auth/token') {
          expect(refusedCancel).toHaveBeenCalledOnce();
          return new Response(
            JSON.stringify({
              sessionId: 'sess-1',
              credential: 'cred-fresh',
              expiresAtMs: Date.now() + 900_000,
              refreshSecret: 'refresh-2',
            }),
            { status: 200 },
          );
        }
        // First manifest fetch refused; the post-renewal retry served.
        if (fetchMock.mock.calls.filter(([u]) => u !== '/auth/token').length <= 1) {
          return refused;
        }
        return retried;
      });
      vi.stubGlobal('fetch', fetchMock);

      if (retryStatus === 200) {
        await expect(defaultBootstrap()).resolves.toMatchObject({ wsUrl: SAME_ORIGIN_WS });
        expect(retriedCancel).not.toHaveBeenCalled();
      } else {
        await expect(defaultBootstrap()).rejects.toThrow('HTTP 503');
        expect(retriedCancel).toHaveBeenCalledOnce();
      }

      const manifestCalls = fetchMock.mock.calls.filter(([u]) => u !== '/auth/token');
      expect(manifestCalls).toHaveLength(2);
      const retryHeaders = manifestCalls[1]![1]!.headers as Record<string, string>;
      expect(retryHeaders['X-AO-Session']).toBe('cred-fresh');
    } finally {
      clearPairedSession();
    }
  });

  // 503 is the readiness gate, not a verdict on the credential: the
  // server has already issued the cookie by the time it answers one.
  it('keeps a 503 transient', async () => {
    const response = new Response('not ready', { status: 503 });
    const cancel = vi.spyOn(response.body!, 'cancel');
    vi.stubGlobal('fetch', vi.fn(async () => response));

    const err = await defaultBootstrap().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(Error);
    expect(err).not.toBeInstanceOf(BootstrapRejectedError);
    expect(cancel).toHaveBeenCalledOnce();
  });

  // A starting backend's 503 carries its progress (internal/startupprogress).
  // That answer is read, not released, and rejects as BackendStartingError
  // so the transport can show the phase instead of an outage.
  const startingReport = {
    reason: 'starting',
    phase: 'store.migrate',
    detail: 'Applying migration 3 of 7 add_index',
    step: 3,
    steps: 7,
    startedAt: 1_000,
    updatedAt: 13_000,
    aliveAt: 14_000,
    updatingTo: '1.2.3',
  };
  function jsonResponse(status: number, body: string): Response {
    return new Response(body, { status, headers: { 'content-type': 'application/json' } });
  }

  it('reads a starting report from the readiness gate', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(503, JSON.stringify(startingReport))));

    const err = await defaultBootstrap().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(BackendStartingError);
    const { reason: _reason, ...progress } = startingReport;
    expect((err as BackendStartingError).progress).toEqual(progress);
  });

  it('reads a starting report on an attached backend\'s manifest route', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(503, JSON.stringify(startingReport))));
    const err = await fetchBackendManifest({
      id: 'desk', backendId: 'b-desk', name: 'Desk', wsUrl: SAME_ORIGIN_WS, bootstrapUrl: '/bootstrap/desk.json',
    }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(BackendStartingError);
    expect((err as BackendStartingError).progress.phase).toBe('store.migrate');
  });

  it('tracks passkeysAvailable per backend so an attached manifest does not clobber home', async () => {
    __resetPasskeyOfferForTest();
    const prevPKC = Object.getOwnPropertyDescriptor(window, 'PublicKeyCredential');
    const prevCreds = Object.getOwnPropertyDescriptor(navigator, 'credentials');
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function FakePKC() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { get: vi.fn(), create: vi.fn() },
    });
    try {
      vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, passkeysAvailable: true })));
      await defaultBootstrap();
      expect(passkeysUsable(HOME_BACKEND)).toBe(true);

      // Attached desktop manifest omits passkeysAvailable: must record false for
      // 'desk' without overwriting HOME_BACKEND.
      vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, backendId: 'b-desk' })));
      await fetchBackendManifest({
        id: 'desk', backendId: 'b-desk', name: 'Desk', wsUrl: SAME_ORIGIN_WS, bootstrapUrl: '/bootstrap/desk.json',
      });
      expect(passkeysUsable(HOME_BACKEND)).toBe(true);
      expect(passkeysUsable('desk')).toBe(false);
      expect(passkeyOfferAnswered('desk')).toBe(true);
      // Omitting sessionScopes on an attached manifest must NOT store a
      // synthetic empty carried grant; the backend remains unknown unless a
      // paired session supplies scopes.
      expect(grantedScopes('desk').source).toBe('unknown');
    } finally {
      if (prevPKC) Object.defineProperty(window, 'PublicKeyCredential', prevPKC);
      else Reflect.deleteProperty(window, 'PublicKeyCredential');
      if (prevCreds) Object.defineProperty(navigator, 'credentials', prevCreds);
      else Reflect.deleteProperty(navigator, 'credentials');
      __resetPasskeyOfferForTest();
    }
  });

  it('fails an attached backend\'s manifest fetch that never answers', async () => {
    vi.useFakeTimers();
    // AbortSignal.timeout runs on a timer fake timers do not reach; the
    // same signal on setTimeout runs on the fake clock.
    const timeout = vi.spyOn(AbortSignal, 'timeout').mockImplementation((ms: number) => {
      const controller = new AbortController();
      setTimeout(() => controller.abort(new DOMException('The operation timed out.', 'TimeoutError')), ms);
      return controller.signal;
    });
    try {
      vi.stubGlobal('fetch', vi.fn((_input: unknown, init?: RequestInit) => new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener('abort', () => reject(init.signal!.reason));
      })));
      let settled = false;
      const result = fetchBackendManifest({
        id: 'desk', backendId: 'b-desk', name: 'Desk', wsUrl: SAME_ORIGIN_WS, bootstrapUrl: '/bootstrap/desk.json',
      }).catch((e: unknown) => e).finally(() => { settled = true; });
      await vi.advanceTimersByTimeAsync(BACKEND_MANIFEST_TIMEOUT_MS - 1);
      expect(settled).toBe(false);
      await vi.advanceTimersByTimeAsync(1);
      expect(settled).toBe(true);
      expect(await result).toMatchObject({ name: 'TimeoutError' });
      expect(timeout).toHaveBeenCalledWith(BACKEND_MANIFEST_TIMEOUT_MS);
    } finally {
      timeout.mockRestore();
      vi.useRealTimers();
    }
  });

  it('appends ?probe=1 for same-origin desktop proxy manifests only when probe is requested', async () => {
    const fetchMock = vi.fn(async () => manifestResponse({ wsUrl: SAME_ORIGIN_WS, backendId: 'b-desk' }));
    vi.stubGlobal('fetch', fetchMock);

    await fetchBackendManifest(
      { id: 'desk', backendId: 'b-desk', name: 'Desk', wsUrl: SAME_ORIGIN_WS, bootstrapUrl: '/bootstrap/desk.json' },
      undefined,
      { probe: true },
    );
    expect(fetchMock).toHaveBeenLastCalledWith('/bootstrap/desk.json?probe=1', expect.anything());

    await fetchBackendManifest(
      { id: 'desk', backendId: 'b-desk', name: 'Desk', wsUrl: SAME_ORIGIN_WS, bootstrapUrl: '/bootstrap/desk.json' },
    );
    expect(fetchMock).toHaveBeenLastCalledWith('/bootstrap/desk.json', expect.anything());
  });

  it.each([
    ['a JSON 503 that is not a report', JSON.stringify({ reason: 'draining' })],
    ['a truncated report', '{"reason":"starting","phase":'],
    ['a report over the size bound', JSON.stringify({ ...startingReport, detail: 'x'.repeat(STARTUP_REPORT_LIMIT_BYTES) })],
  ])('keeps %s transient', async (_name, body) => {
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(503, body)));
    const err = await defaultBootstrap().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(Error);
    expect(err).not.toBeInstanceOf(BackendStartingError);
    expect((err as Error).message).toBe('bootstrap fetch failed: HTTP 503');
  });

  it('does not read a report from any status but 503', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(500, JSON.stringify(startingReport))));
    const err = await defaultBootstrap().catch((e: unknown) => e);
    expect(err).not.toBeInstanceOf(BackendStartingError);
    expect((err as Error).message).toBe('bootstrap fetch failed: HTTP 500');
  });

  it('surfaces response cleanup failure', async () => {
    const response = new Response(new ReadableStream({ cancel() { throw new Error('cleanup failed'); } }), { status: 503 });
    vi.stubGlobal('fetch', vi.fn(async () => response));
    await expect(defaultBootstrap()).rejects.toThrow('cleanup failed');
  });

  it('rejects a manifest without a wsUrl', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => manifestResponse({ launchId: 'launch-1' })));

    await expect(defaultBootstrap()).rejects.toThrow(/missing wsUrl/);
  });

  it('probes /healthz for passkeys on a non-loopback 404, and skips probing on loopback', async () => {
    __resetPasskeyOfferForTest();
    const prevPKC = Object.getOwnPropertyDescriptor(window, 'PublicKeyCredential');
    const prevCreds = Object.getOwnPropertyDescriptor(navigator, 'credentials');
    const prevLocation = Object.getOwnPropertyDescriptor(window, 'location');
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function FakePKC() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { get: vi.fn(), create: vi.fn() },
    });
    try {
      // Loopback: refusal must not probe /healthz.
      const loopbackFetch = vi.fn(async () => new Response('not found', { status: 404 }));
      vi.stubGlobal('fetch', loopbackFetch);
      await expect(defaultBootstrap()).rejects.toBeInstanceOf(BootstrapRejectedError);
      expect(loopbackFetch).toHaveBeenCalledTimes(1);
      expect(passkeysUsable()).toBe(false);

      // Non-loopback: refusal fires the /healthz probe and publishes passkeysAvailable
      // without setting passkeyOfferAnswered().
      Object.defineProperty(window, 'location', {
        configurable: true,
        value: new URL('https://mac.tail.ts.net/'),
      });
      const remoteFetch = vi.fn(async (input: RequestInfo | URL) => {
        if (String(input) === '/healthz') {
          return new Response(JSON.stringify({ version: '1.0', passkeysAvailable: true }), { status: 200 });
        }
        return new Response('not found', { status: 404 });
      });
      vi.stubGlobal('fetch', remoteFetch);
      await expect(defaultBootstrap()).rejects.toBeInstanceOf(BootstrapRejectedError);
      await vi.waitFor(() => expect(passkeysUsable()).toBe(true));
      expect(passkeyOfferAnswered()).toBe(false);
    } finally {
      if (prevLocation) Object.defineProperty(window, 'location', prevLocation);
      if (prevPKC) Object.defineProperty(window, 'PublicKeyCredential', prevPKC);
      else Reflect.deleteProperty(window, 'PublicKeyCredential');
      if (prevCreds) Object.defineProperty(navigator, 'credentials', prevCreds);
      else Reflect.deleteProperty(navigator, 'credentials');
      __resetPasskeyOfferForTest();
    }
  });

  it('rejects a HOME manifest if HOME is re-paired while its JSON body is pending', async () => {
    __resetPasskeyOfferForTest();
    __resetScopesForTest();
    clearPairedSession();
    const prevPKC = Object.getOwnPropertyDescriptor(window, 'PublicKeyCredential');
    const prevCreds = Object.getOwnPropertyDescriptor(navigator, 'credentials');
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function FakePKC() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { get: vi.fn(), create: vi.fn() },
    });
    const grant = (sessionId: string) =>
      async () =>
        new Response(
          JSON.stringify({
            sessionId,
            credential: `cred-${sessionId}`,
            refreshSecret: `ref-${sessionId}`,
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
    try {
      await redeemPairing(
        { v: 1, backendId: 'b-home', endpoint: window.location.origin, token: 't-1' },
        'Browser',
        grant('sess-1') as unknown as typeof fetch,
      );
      let resolveJson!: (body: unknown) => void;
      const pendingJson = new Promise<unknown>((resolve) => { resolveJson = resolve; });
      const pendingResp = new Response('', { status: 200, headers: { 'content-type': 'application/json' } });
      const jsonSpy = vi.spyOn(pendingResp, 'json').mockReturnValue(pendingJson);
      vi.stubGlobal('fetch', vi.fn(async () => pendingResp));

      const inflight = defaultBootstrap();
      // Wait until resp.json() has actually been entered (past fetchAuthenticatedManifest).
      await vi.waitFor(() => expect(jsonSpy).toHaveBeenCalledTimes(1));

      // Re-pair HOME while the old manifest's JSON body is still being read.
      await redeemPairing(
        { v: 1, backendId: 'b-home', endpoint: window.location.origin, token: 't-2' },
        'Browser',
        grant('sess-2') as unknown as typeof fetch,
      );
      resolveJson({
        wsUrl: SAME_ORIGIN_WS,
        remote: true,
        passkeysAvailable: true,
        sessionScopes: ['settings:write'],
      });
      await expect(inflight).rejects.toThrow(/paired session changed/);
      expect(passkeysUsable(HOME_BACKEND)).toBe(false);
      expect(passkeyOfferAnswered(HOME_BACKEND)).toBe(false);
      expect(pageGrantsKnown()).toBe(false);
      // Clearing sess-2 confirms no stale carriedScopes were written underneath it.
      clearPairedSession();
      expect(pageGrantsKnown()).toBe(false);
    } finally {
      clearPairedSession();
      if (prevPKC) Object.defineProperty(window, 'PublicKeyCredential', prevPKC);
      else Reflect.deleteProperty(window, 'PublicKeyCredential');
      if (prevCreds) Object.defineProperty(navigator, 'credentials', prevCreds);
      else Reflect.deleteProperty(navigator, 'credentials');
      __resetPasskeyOfferForTest();
      __resetScopesForTest();
    }
  });

  it('does not classify a stale manifest retry 401 as BootstrapRejectedError after in-place re-pair', async () => {
    clearPairedSession();
    const grant = (sessionId: string) =>
      async () =>
        new Response(
          JSON.stringify({
            sessionId,
            credential: `cred-${sessionId}`,
            refreshSecret: `ref-${sessionId}`,
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
    try {
      await redeemPairing(
        { v: 1, backendId: 'b-home', endpoint: window.location.origin, token: 't-1' },
        'Browser',
        grant('sess-1') as unknown as typeof fetch,
      );
      let bootstrapCalls = 0;
      let resolveRetry!: (resp: Response) => void;
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const url = String(input);
          if (url.endsWith('/auth/token') && (!init?.method || init.method === 'GET')) {
            return new Response('', { status: 405 });
          }
          if (url.endsWith('/auth/token')) {
            return new Response(
              JSON.stringify({
                sessionId: 'sess-1',
                credential: 'cred-sess-1-rotated',
                refreshSecret: 'ref-sess-1-rotated',
                expiresAtMs: Date.now() + 900_000,
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } },
            );
          }
          bootstrapCalls += 1;
          if (bootstrapCalls === 1) {
            return new Response('unauthorized', { status: 401 });
          }
          return new Promise<Response>((resolve) => { resolveRetry = resolve; });
        }),
      );

      const inflight = defaultBootstrap();
      await vi.waitFor(() => expect(resolveRetry).toBeTypeOf('function'));

      // Re-pair in-place while the post-renewal retry is in flight.
      await redeemPairing(
        { v: 1, backendId: 'b-home', endpoint: window.location.origin, token: 't-2' },
        'Browser',
        grant('sess-2') as unknown as typeof fetch,
      );
      resolveRetry(new Response('unauthorized', { status: 401 }));

      const err = await inflight.catch((e: unknown) => e);
      expect(err).toBeInstanceOf(Error);
      expect(err).not.toBeInstanceOf(BootstrapRejectedError);
      expect((err as Error).message).toMatch(/paired session changed/);
    } finally {
      clearPairedSession();
    }
  });

  it('cancels the response body when rejecting a stale HTTP 200 after an in-place re-pair', async () => {
    clearPairedSession();
    const grant = (sessionId: string) =>
      async () =>
        new Response(
          JSON.stringify({
            sessionId,
            credential: `cred-${sessionId}`,
            refreshSecret: `ref-${sessionId}`,
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
    try {
      await redeemPairing(
        { v: 1, backendId: 'b-home', endpoint: window.location.origin, token: 't-1' },
        'Browser',
        grant('sess-1') as unknown as typeof fetch,
      );
      let resolveFetch!: (resp: Response) => void;
      vi.stubGlobal('fetch', vi.fn(() => new Promise<Response>((resolve) => { resolveFetch = resolve; })));

      const inflight = defaultBootstrap();
      await vi.waitFor(() => expect(resolveFetch).toBeTypeOf('function'));

      await redeemPairing(
        { v: 1, backendId: 'b-home', endpoint: window.location.origin, token: 't-2' },
        'Browser',
        grant('sess-2') as unknown as typeof fetch,
      );
      const staleResp = manifestResponse({ wsUrl: SAME_ORIGIN_WS });
      const cancel = vi.spyOn(staleResp.body!, 'cancel');
      resolveFetch(staleResp);

      await expect(inflight).rejects.toThrow(/paired session changed/);
      expect(cancel).toHaveBeenCalledOnce();
    } finally {
      clearPairedSession();
    }
  });

  it('throws BootstrapRejectedError when renewal ends an empty slot, but rejects as changed if replaced', async () => {
    clearPairedSession();
    const grant = (sessionId: string) =>
      async () =>
        new Response(
          JSON.stringify({
            sessionId,
            credential: `cred-${sessionId}`,
            refreshSecret: `ref-${sessionId}`,
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
    try {
      // 1. Truly empty slot after renewal ends -> BootstrapRejectedError.
      await redeemPairing(
        { v: 1, backendId: 'b-home', endpoint: window.location.origin, token: 't-1' },
        'Browser',
        grant('sess-1') as unknown as typeof fetch,
      );
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const url = String(input);
          if (url.endsWith('/auth/token') && (!init?.method || init.method === 'GET')) {
            return new Response('', { status: 405 });
          }
          if (url.endsWith('/auth/token')) {
            return new Response(JSON.stringify({ reason: 'revoked_device' }), {
              status: 401,
              headers: { 'Content-Type': 'application/json' },
            });
          }
          return new Response('unauthorized', { status: 401 });
        }),
      );
      await expect(defaultBootstrap()).rejects.toBeInstanceOf(BootstrapRejectedError);

      // 2. Replacement session arrives right after renewal clears sess-2 and
      // returns { kind: 'ended' } -> NOT BootstrapRejectedError.
      await redeemPairing(
        { v: 1, backendId: 'b-home', endpoint: window.location.origin, token: 't-2' },
        'Browser',
        grant('sess-2') as unknown as typeof fetch,
      );
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const url = String(input);
          if (url.endsWith('/auth/token') && (!init?.method || init.method === 'GET')) {
            return new Response('', { status: 405 });
          }
          if (url.endsWith('/auth/token')) {
            return new Response(JSON.stringify({ reason: 'revoked_device' }), {
              status: 401,
              headers: { 'Content-Type': 'application/json' },
            });
          }
          return new Response('unauthorized', { status: 401 });
        }),
      );
      // Simulate another tab finishing pairing right as renewal clears sess-2
      // and returns { kind: 'ended' }.
      const unsub = onPairedSessionChanged((backend) => {
        if (backend !== HOME_BACKEND) return;
        unsub();
        localStorage.setItem(
          'agent-overflow:deviceSession',
          JSON.stringify({
            sessionId: 'sess-3',
            credential: 'cred-sess-3',
            refreshSecret: 'ref-sess-3',
            expiresAtMs: Date.now() + 900_000,
          }),
        );
      });
      try {
        const err = await defaultBootstrap().catch((e: unknown) => e);
        expect(err).toBeInstanceOf(Error);
        expect(err).not.toBeInstanceOf(BootstrapRejectedError);
        expect((err as Error).message).toMatch(/paired session changed/);
      } finally {
        unsub();
      }
    } finally {
      clearPairedSession();
    }
  });
});

// A shell serves the bundle from its own origin, so the manifest fetch is
// the first thing that has to leave it. One case, because there is one
// seam: the URL becomes absolute on the endpoint, the cookie is dropped
// (a phone holds none for that origin and presents X-AO-Session instead),
// and the wsUrl the manifest names is judged against the ENDPOINT rather
// than against the page — which is the whole reason validateWsUrl took a
// parameter.
describe('defaultBootstrap under a shell origin', () => {
  const ENDPOINT = 'https://desk.tail-scale.ts.net:7777';

  afterEach(() => {
    // defaultBootstrap memoises whether a webview hosts the page; a later
    // case that sets ?host=webview must not read this case's answer.
    vi.unstubAllGlobals();
  });

  it('fetches the manifest from the endpoint, with no cookie and the endpoint origin enforced', async () => {
    setHomeEndpoint(ENDPOINT);
    const fetchMock = vi.fn(async () =>
      new Response(JSON.stringify({ wsUrl: `wss://desk.tail-scale.ts.net:7777/ws` }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      }),
    );
    vi.stubGlobal('fetch', fetchMock);

    await expect(defaultBootstrap()).resolves.toMatchObject({
      wsUrl: 'wss://desk.tail-scale.ts.net:7777/ws',
    });

    expect(fetchMock).toHaveBeenCalledWith(
      `${ENDPOINT}/bootstrap.json`,
      expect.objectContaining({ credentials: 'omit' }),
    );
  });

  it('still refuses a manifest naming a third authority', async () => {
    setHomeEndpoint(ENDPOINT);
    vi.stubGlobal('fetch', vi.fn(async () =>
      new Response(JSON.stringify({ wsUrl: 'wss://elsewhere.test/ws' }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      }),
    ));

    await expect(defaultBootstrap()).rejects.toThrow(/not same-origin/);
  });
});
