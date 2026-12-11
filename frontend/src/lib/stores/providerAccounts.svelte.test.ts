// providerAccounts is the ONE account path shared by the provider settings
// pages and the account-switcher picker, so these tests cover the contract both surfaces
// depend on: what a listing projects into accountInfo / rateLimitsInfo, what a
// switch resolves to (the picker closes only on true), and the optimistic
// removal projection that keeps the active badge from blanking.

import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { flushSync } from 'svelte';
import {
  getProviderAccountActions,
  getProviderAccountGroups,
  getProviderAccountsFor,
  isProviderAccountsLoading,
  isProviderCredentialOpInFlight,
  loadProviderAccounts,
  applyProviderAccountsChanged,
  applyProviderLogin,
  cancelProviderLogin,
  getProviderLogin,
  hydrateProviderLogins,
  isProviderLoginActive,
  startProviderLogin,
  submitProviderLoginCode,
  providerAccountActionLabel,
  providerAccountName,
  refreshProviderAccountUsage,
  removeProviderAccount,
  reorderProviderAccounts,
  applyProviderAccountSignIn,
  applyProviderAccountAutoSwitch,
  setProviderAccountAutoSwitch,
  spendProviderAccountReset,
  finishProviderAccountReset,
  switchProviderAccount,
} from './providerAccounts.svelte';
import {
  getProviderAccount,
} from './accountInfo.svelte';
import {
  getProviderRateLimits,
} from './rateLimitsInfo.svelte';
import { getToasts, removeToast } from './toast.svelte';
import { getBindingMock, setBindingMock } from '../../test/mocks/bindings-app';
import { __resetScopesForTest, setCarriedSessionScopes, setPageGrantsFromBootstrap } from '../transport/scopes';
import { getPinnedBackend } from '../transport/backends';
import { REMOTE_BACKEND_UUID, resetStagedBackends, stageBackend } from '../../test/helpers/backends';
import type { ProviderAccountAutoSwitchEvent } from '../types/events';
import { account, deferred } from '../../test/helpers/providerAccounts';
import type { ManagedProviderAccount } from './bindings';
import { ProviderLoginMethod, ProviderLoginPhase, ProviderLoginState } from './bindings';
import { __setTransportHelloForTest } from './transportStatus.svelte';
import { DisconnectedError, TransportError, type TransportHello } from '../transport/wsClient';
import { probeReactivity } from '../../test/helpers/reactivity.svelte';

function hello(launchId: string): TransportHello {
  return {
    protocolVersion: PROTOCOL_VERSION, capabilities: [], backendId: '', backendName: '', serverTimeMs: 0, clockSkewMs: 0,
    bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0, launchId,
  } as TransportHello;
}

function toastMessages(): string[] {
  return getToasts().map((toast) => toast.message);
}

beforeEach(() => {
  for (const toast of getToasts()) removeToast(toast.id);
});

afterEach(() => {
  __setTransportHelloForTest(null);
});

// The startup hydrate and the transport-gap recovery both call into this
// store OUTSIDE a reactive context, before the WS client has fetched the
// bootstrap manifest that answers this page's locality. A `hasScope` read
// then answers a placeholder that nothing revisits, and an admin page settles
// forever into "not admin" — no accounts, no rejoined sign-in. `scopes.ts`
// throws on such a read in test mode, so "does not throw" IS the assertion,
// paired with "issues nothing until the manifest lands, then does".
// Regression: harness-passkey-lifecycle + harness-remote-device-lifecycle
// caught this on real pages on 2026-09-03.
describe('reads its admin scope only after the bootstrap manifest resolves', () => {
  afterEach(() => {
    setPageGrantsFromBootstrap(false);
  });

  it('loadProviderAccounts waits for the manifest, then lists once granted', async () => {
    __resetScopesForTest();
    const list = setBindingMock('ListProviderAccounts', async () => []);
    let pending: Promise<void>;
    expect(() => {
      pending = loadProviderAccounts();
    }, 'the placeholder read must not throw — it must wait').not.toThrow();
    await Promise.resolve();
    expect(list, 'nothing may be listed before the manifest answers').not.toHaveBeenCalled();

    setPageGrantsFromBootstrap(false); // the manifest lands: on host, so admin
    await pending!;
    expect(list, 'the grant is real, so the listing runs once it is known').toHaveBeenCalledTimes(1);
  });

  it('hydrateProviderLogins waits for the manifest, then reads state once granted', async () => {
    __resetScopesForTest();
    const state = setBindingMock('GetProviderLoginState', async () => null);
    let pending: Promise<void>;
    expect(() => {
      pending = hydrateProviderLogins();
    }, 'the placeholder read must not throw — it must wait').not.toThrow();
    await Promise.resolve();
    expect(state, 'no login state may be read before the manifest answers').not.toHaveBeenCalled();

    setPageGrantsFromBootstrap(false); // the manifest lands: on host, so admin
    await pending!;
    expect(state, 'an admin page rejoins its live sign-in once the grant is known').toHaveBeenCalled();
  });
});

describe('loadProviderAccounts', () => {
  it('projects the active account and every account’s limits, per provider', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', displayName: 'Work', active: true }),
      account({
        id: 'claude-b',
        displayName: 'Personal',
        rateLimits: {
          provider: 'claude',
          accountId: 'claude-b',
          updatedAt: 0,
          limits: [
            { limitId: 'five_hour', limitName: '', usedPercent: 42, windowMins: 300, resetsAt: 0 },
          ],
        },
      }),
      account({ id: 'codex-a', provider: 'codex', displayName: 'Codex', active: true }),
    ]);

    await loadProviderAccounts();

    expect(isProviderAccountsLoading()).toBe(false);
    expect(getProviderAccountsFor('claude').map((a) => a.id)).toEqual(['claude-a', 'claude-b']);
    expect(getProviderAccountsFor('codex').map((a) => a.id)).toEqual(['codex-a']);
    expect(getProviderAccount('claude')?.accountId).toBe('claude-a');
    expect(getProviderAccount('codex')?.accountId).toBe('codex-a');
    // Limits are stored under the account they belong to, not the active one.
    expect(getProviderRateLimits('claude', 'claude-b')).toHaveLength(1);
    expect(getProviderRateLimits('claude', 'claude-a')).toHaveLength(0);
  });

  it('clears the selected account for a provider whose listing has none active', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
    ]);
    await loadProviderAccounts();
    expect(getProviderAccount('claude')).not.toBeNull();

    setBindingMock('ListProviderAccounts', async () => [account({ id: 'claude-a' })]);
    await loadProviderAccounts();

    expect(getProviderAccount('claude')).toBeNull();
  });

  it('keeps the previous listing and toasts when the RPC fails', async () => {
    setBindingMock('ListProviderAccounts', async () => [account({ id: 'claude-a' })]);
    await loadProviderAccounts();

    setBindingMock('ListProviderAccounts', async () => {
      throw new Error('transport closed');
    });
    await loadProviderAccounts();

    expect(getProviderAccountsFor('claude')).toHaveLength(1);
    expect(toastMessages()).toContain('Failed to load provider accounts.');
  });

  // What a restart, a route change and a stalled socket hand this load on a
  // real desktop and its carried computers
  // (e2e/tests/provider-accounts-restart.spec.ts): the connection's own
  // failure, which the transport banner reports. The listing stays, and the
  // reconnect's load replaces it.
  it.each([
    ['a dropped socket', () => new DisconnectedError('socket closed (code 1006)', { closeCode: 1006 })],
    ['a computer still starting', () => new DisconnectedError('backend is starting: the computer is still starting')],
    ['a stalled socket closed for no traffic', () => new DisconnectedError('socket closed (code 1006, no traffic on an open socket)', { closeCode: 1006 })],
  ])('keeps the listing without a toast for %s, and the next load replaces it', async (_name, failure) => {
    setBindingMock('ListProviderAccounts', async () => [account({ id: 'claude-a' })]);
    await loadProviderAccounts();

    setBindingMock('ListProviderAccounts', async () => { throw failure(); });
    await loadProviderAccounts();
    expect(getProviderAccountsFor('claude').map((a) => a.id)).toEqual(['claude-a']);
    expect(toastMessages()).not.toContain('Failed to load provider accounts.');

    setBindingMock('ListProviderAccounts', async () => [account({ id: 'claude-a' }), account({ id: 'claude-b' })]);
    await loadProviderAccounts();
    expect(getProviderAccountsFor('claude').map((a) => a.id)).toEqual(['claude-a', 'claude-b']);
  });

  // A refusal the computer answered is not the connection's: it stays
  // visible even on a load nobody asked for.
  it.each(['method_error', 'temporarily_unavailable', 'timeout'])('still toasts a %s answer', async (code) => {
    setBindingMock('ListProviderAccounts', async () => [account({ id: 'claude-a' })]);
    await loadProviderAccounts();
    setBindingMock('ListProviderAccounts', async () => { throw new TransportError(code, 'refused'); });
    await loadProviderAccounts();
    expect(getProviderAccountsFor('claude')).toHaveLength(1);
    expect(toastMessages()).toContain('Failed to load provider accounts.');
  });

  it('shares one RPC between concurrent callers', async () => {
    // Settings mounts an accounts block per provider and the picker is a third
    // caller; each listing costs a per-account credential check backend-side.
    const listMock = setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
    ]);

    const first = loadProviderAccounts();
    const second = loadProviderAccounts();
    await Promise.all([first, second]);

    expect(listMock).toHaveBeenCalledOnce();
    expect(getProviderAccountsFor('claude')).toHaveLength(1);

    // The latch releases: a load issued after the first settles is a new RPC.
    await loadProviderAccounts();
    expect(listMock).toHaveBeenCalledTimes(2);
  });

  it('drops a stale listing that lands after a newer one', async () => {
    // The two loads overlap because a post-switch reload never joins a
    // request issued BEFORE the switch landed — a listing fetched then cannot
    // describe the state the switch produced.
    const stale = deferred<ManagedProviderAccount[]>();
    const fresh = deferred<ManagedProviderAccount[]>();
    let call = 0;
    setBindingMock('ListProviderAccounts', () => (call++ === 0 ? stale.promise : fresh.promise));
    setBindingMock('SwitchProviderAccount', async () => undefined);

    const staleLoad = loadProviderAccounts();
    const switched = switchProviderAccount('claude', account({ id: 'claude-b' }));

    fresh.resolve([account({ id: 'claude-b', active: true })]);
    await switched;
    expect(getProviderAccountsFor('claude').map((a) => a.id)).toEqual(['claude-b']);
    expect(isProviderAccountsLoading()).toBe(false);

    stale.resolve([account({ id: 'claude-a', active: true })]);
    await staleLoad;

    expect(getProviderAccountsFor('claude').map((a) => a.id)).toEqual(['claude-b']);
    expect(getProviderAccount('claude')?.accountId).toBe('claude-b');
    expect(isProviderAccountsLoading()).toBe(false);
  });

  it('asks for nothing in a view-only session, and stops reporting as loading', async () => {
    // The RPC needs `access:admin`, so it can only be refused — and this load runs
    // unprompted at startup, where the refusal would be an unexplained toast.
    const listMock = setBindingMock('ListProviderAccounts', async () => [account()]);
    setPageGrantsFromBootstrap(true);
    try {
      await loadProviderAccounts();
    } finally {
      setPageGrantsFromBootstrap(false);
    }

    expect(listMock).not.toHaveBeenCalled();
    expect(isProviderAccountsLoading()).toBe(false);
    expect(getProviderAccountsFor('claude')).toHaveLength(0);
    expect(toastMessages()).toHaveLength(0);
  });

  it('groups only account-capable providers, in settings order', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'codex-a', provider: 'codex' }),
      account({ id: 'claude-a' }),
    ]);
    await loadProviderAccounts();

    expect(getProviderAccountGroups().map((group) => group.provider)).toEqual([
      'claude',
      'codex',
      'agy',
    ]);
  });
});

describe('switchProviderAccount', () => {
  it('switches, reloads, and resolves true', async () => {
    let active = 'claude-a';
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', email: 'a@example.com', active: active === 'claude-a' }),
      account({ id: 'claude-b', email: 'b@example.com', active: active === 'claude-b' }),
    ]);
    const switchMock = setBindingMock('SwitchProviderAccount', async (_p, id: unknown) => {
      active = String(id);
    });
    await loadProviderAccounts();

    const target = getProviderAccountsFor('claude')[1];
    await expect(switchProviderAccount('claude', target)).resolves.toBe(true);

    expect(switchMock).toHaveBeenCalledWith('claude', 'claude-b');
    expect(getProviderAccount('claude')?.accountId).toBe('claude-b');
    expect(toastMessages()).toContain('Switched to Claude account b@example.com.');
    expect(getProviderAccountActions('claude').switchingID).toBe('');
  });

  it('notifies readers of the in-flight action and the sign-in as each is replaced', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
      account({ id: 'claude-b' }),
    ]);
    const gate = deferred<void>();
    setBindingMock('SwitchProviderAccount', () => gate.promise);
    await loadProviderAccounts();
    const switching = probeReactivity(() => getProviderAccountActions('claude').switchingID);
    const phase = probeReactivity(() => getProviderLogin('claude').phase);
    try {
      const done = switchProviderAccount('claude', getProviderAccountsFor('claude')[1]);
      flushSync();
      expect(switching.latest).toBe('claude-b');
      gate.resolve();
      await done;
      flushSync();
      expect(switching.latest).toBe('');

      applyProviderLogin(new ProviderLoginState({ provider: 'claude', phase: ProviderLoginPhase.LoginPhaseStarting, seq: 1 }));
      flushSync();
      expect(phase.latest).toBe(ProviderLoginPhase.LoginPhaseStarting);
      expect(getProviderAccountActions('claude').loggingIn).toBe(true);
    } finally {
      switching.dispose();
      phase.dispose();
    }
  });

  it('resolves false and surfaces the error when the switch fails', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
      account({ id: 'claude-b' }),
    ]);
    setBindingMock('SwitchProviderAccount', async () => {
      throw new Error('credential slot locked');
    });
    await loadProviderAccounts();

    const target = getProviderAccountsFor('claude')[1];
    await expect(switchProviderAccount('claude', target)).resolves.toBe(false);

    expect(getProviderAccount('claude')?.accountId).toBe('claude-a');
    expect(toastMessages()).toContain(
      'Claude account did not switch. Credential slot locked.',
    );
    expect(getProviderAccountActions('claude').switchingID).toBe('');
  });

  it('re-reads the listing when a switch is refused, so a dead slot stops looking switchable', async () => {
    // The backend refuses a switch into a slot the provider signed out. That
    // refusal is a verdict about the account, so the card has to stop offering
    // the switch instead of waiting for the next unrelated reload.
    let listed: ManagedProviderAccount[] = [
      account({ id: 'claude-a', active: true }),
      account({ id: 'claude-b' }),
    ];
    setBindingMock('ListProviderAccounts', async () => listed);
    setBindingMock('SwitchProviderAccount', async () => {
      listed = [
        account({ id: 'claude-a', active: true }),
        account({ id: 'claude-b', needsLogin: true }),
      ];
      throw new Error('sign in to this account again to reconnect it');
    });
    await loadProviderAccounts();

    const target = getProviderAccountsFor('claude')[1];
    await expect(switchProviderAccount('claude', target)).resolves.toBe(false);

    expect(getProviderAccountsFor('claude')[1].needsLogin).toBe(true);
  });

  it('refuses a second switch while one is in flight', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
      account({ id: 'claude-b' }),
      account({ id: 'claude-c' }),
    ]);
    const gate = deferred<void>();
    const switchMock = setBindingMock('SwitchProviderAccount', () => gate.promise);
    await loadProviderAccounts();
    const [, second, third] = getProviderAccountsFor('claude');

    const first = switchProviderAccount('claude', second);
    await expect(switchProviderAccount('claude', third)).resolves.toBe(false);
    expect(switchMock).toHaveBeenCalledOnce();

    gate.resolve();
    await first;
    expect(isProviderCredentialOpInFlight('claude')).toBe(false);
  });

  it('refuses a removal issued while a switch is in flight', async () => {
    // The guard is the API's, not the settings component's `disabled` prop:
    // the picker has no remove affordance at all and must still be safe.
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
      account({ id: 'claude-b' }),
    ]);
    const gate = deferred<void>();
    setBindingMock('SwitchProviderAccount', () => gate.promise);
    const removeMock = setBindingMock('RemoveProviderAccount', async () => undefined);
    await loadProviderAccounts();
    const [first, second] = getProviderAccountsFor('claude');

    const switching = switchProviderAccount('claude', second);
    await expect(removeProviderAccount('claude', first)).resolves.toBe(false);
    expect(removeMock).not.toHaveBeenCalled();

    gate.resolve();
    await switching;
    // Off → on → off: the guard released, so the removal now runs.
    await expect(removeProviderAccount('claude', first)).resolves.toBe(true);
    expect(removeMock).toHaveBeenCalledOnce();
  });

  it('refuses to switch to the already-active account', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
    ]);
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    await loadProviderAccounts();

    await expect(
      switchProviderAccount('claude', getProviderAccountsFor('claude')[0]),
    ).resolves.toBe(false);
    expect(switchMock).not.toHaveBeenCalled();
  });

  // A Claude login whose refresh token has expired cannot be probed back to
  // life: the CLI would answer invalid_grant and blank the credential. The
  // backend therefore declines the switch and says so in the reply instead of
  // failing, and the only move left is the sign-in the user would reach for
  // anyway. One click, not two.
  it('starts a sign-in when the backend declines the switch as expired', async () => {
    let listed: ManagedProviderAccount[] = [
      account({ id: 'claude-a', active: true }),
      account({ id: 'claude-b', displayName: 'Work', refreshTokenExpiresAt: 10 }),
    ];
    setBindingMock('ListProviderAccounts', async () => listed);
    setBindingMock('SwitchProviderAccount', async () => {
      listed = [
        account({ id: 'claude-a', active: true }),
        account({
          id: 'claude-b',
          displayName: 'Work',
          needsLogin: true,
          refreshTokenExpiresAt: 10,
        }),
      ];
      return account({ id: 'claude-b', needsLogin: true, signInRequired: true });
    });
    const startMock = setBindingMock('StartProviderLogin', async () =>
      new ProviderLoginState({
        provider: 'claude',
        phase: ProviderLoginPhase.LoginPhaseAwaitingCode,
        method: ProviderLoginMethod.LoginMethodRemote,
        authorizeUrl: 'https://claude.ai/oauth/authorize?state=expired',
      }),
    );
    await loadProviderAccounts();

    const target = getProviderAccountsFor('claude')[1];
    await expect(switchProviderAccount('claude', target)).resolves.toBe(false);

    // A declined switch is not a switch: no success toast, no active move.
    expect(toastMessages().some((message) => message.startsWith('Switched'))).toBe(false);
    expect(toastMessages()).toContain(
      'The Claude login for Work expired. Sign in again to reconnect it.',
    );
    expect(getProviderAccount('claude')?.accountId).toBe('claude-a');
    // The reload ran, so the card now offers the sign-in itself.
    expect(getProviderAccountsFor('claude')[1].needsLogin).toBe(true);
    // A sign-in opens a browser and is the user's explicit choice on the
    // card; a declined switch must never start one on its own.
    expect(startMock).not.toHaveBeenCalled();
    expect(isProviderLoginActive('claude')).toBe(false);
  });

  it('starts no sign-in when the switch is accepted', async () => {
    let active = 'claude-a';
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', email: 'a@example.com', active: active === 'claude-a' }),
      account({ id: 'claude-b', email: 'b@example.com', active: active === 'claude-b' }),
    ]);
    setBindingMock('SwitchProviderAccount', async (_p, id: unknown) => {
      active = String(id);
      return account({ id: 'claude-b', active: true });
    });
    const startMock = setBindingMock('StartProviderLogin', async () => new ProviderLoginState());
    await loadProviderAccounts();

    await expect(
      switchProviderAccount('claude', getProviderAccountsFor('claude')[1]),
    ).resolves.toBe(true);

    expect(startMock).not.toHaveBeenCalled();
    expect(toastMessages()).toContain('Switched to Claude account b@example.com.');
  });
});

// A sign-in is a session: Start returns as soon as there is a link to show,
// and how it ended arrives later as state. These cover the three things the
// two surfaces read off it — the live link, the code round trip, and the
// terminal transition that reloads the listing.
describe('startProviderLogin', () => {
  it('holds the link the backend answered with and keeps the flow active', async () => {
    setBindingMock('ListProviderAccounts', async () => []);
    const startMock = setBindingMock('StartProviderLogin', async () =>
      new ProviderLoginState({
        provider: 'claude',
        phase: ProviderLoginPhase.LoginPhaseAwaitingCode,
        method: ProviderLoginMethod.LoginMethodRemote,
        authorizeUrl: 'https://claude.ai/oauth/authorize?state=abc',
      }),
    );
    await loadProviderAccounts();

    await startProviderLogin('claude');

    expect(startMock).toHaveBeenCalledWith('claude', expect.any(String));
    expect(getProviderLogin('claude').authorizeUrl).toBe(
      'https://claude.ai/oauth/authorize?state=abc',
    );
    expect(isProviderLoginActive('claude')).toBe(true);
    // A live sign-in owns the provider's credential slot, so a switch or a
    // removal must not start beside it.
    expect(isProviderCredentialOpInFlight('claude')).toBe(true);
  });

  it('keeps the newer frames that arrived before the start reply', async () => {
    setBindingMock('ListProviderAccounts', async () => []);
    setBindingMock('StartProviderLogin', async () => {
      applyProviderLogin(new ProviderLoginState({ provider: 'claude', phase: ProviderLoginPhase.LoginPhaseStarting, seq: 1 }));
      applyProviderLogin(new ProviderLoginState({ provider: 'claude', phase: ProviderLoginPhase.LoginPhaseAwaitingCode, seq: 2, authorizeUrl: 'https://claude.ai/a' }));
      applyProviderLogin(new ProviderLoginState({ provider: 'claude', phase: ProviderLoginPhase.LoginPhaseFailed, seq: 3, error: 'ended' }));
      return new ProviderLoginState({ provider: 'claude', phase: ProviderLoginPhase.LoginPhaseAwaitingCode, seq: 2, authorizeUrl: 'https://claude.ai/a' });
    });
    await loadProviderAccounts();

    await startProviderLogin('claude');

    expect(getProviderLogin('claude')).toMatchObject({ phase: ProviderLoginPhase.LoginPhaseFailed, error: 'ended' });
    expect(isProviderCredentialOpInFlight('claude')).toBe(false);
  });

  it('reports a start that never produced a link, and leaves the button usable', async () => {
    setBindingMock('ListProviderAccounts', async () => []);
    setBindingMock('StartProviderLogin', async () => {
      throw new Error('claude binary not found');
    });
    await loadProviderAccounts();

    await startProviderLogin('claude');

    expect(getProviderLogin('claude').phase).toBe(ProviderLoginPhase.LoginPhaseFailed);
    expect(getProviderLogin('claude').error).toBe('Claude binary not found.');
    expect(isProviderCredentialOpInFlight('claude')).toBe(false);
  });
});

describe('applyProviderLogin', () => {
  it('reloads the listing once the sign-in lands, leaving the toast to the sign-in outcome', async () => {
    let saved: ManagedProviderAccount[] = [];
    setBindingMock('ListProviderAccounts', async () => saved);
    await loadProviderAccounts();
    saved = [account({ id: 'claude-a', displayName: 'Work', active: true })];

    applyProviderLogin(
      new ProviderLoginState({
        provider: 'claude',
        phase: ProviderLoginPhase.LoginPhaseSucceeded,
      }),
    );
    await Promise.resolve();
    await Promise.resolve();

    expect(getProviderAccountsFor('claude').map((a) => a.id)).toEqual(['claude-a']);
    expect(getProviderAccount('claude')?.accountId).toBe('claude-a');
    // Where the login landed (added, renewed) is provider:account_signin's
    // to say; the flow's own success names no account.
    expect(toastMessages()).toEqual([]);
    // Succeeding closes the panel: there is nothing left for it to show.
    expect(getProviderLogin('claude').phase).toBe(ProviderLoginPhase.LoginPhaseIdle);
    expect(isProviderCredentialOpInFlight('claude')).toBe(false);
  });

  it('keeps a failed sign-in on screen with its reason', async () => {
    setBindingMock('ListProviderAccounts', async () => []);
    await loadProviderAccounts();

    applyProviderLogin(
      new ProviderLoginState({
        provider: 'claude',
        phase: ProviderLoginPhase.LoginPhaseFailed,
        error: 'Request failed with status code 400',
      }),
    );

    expect(getProviderLogin('claude').error).toBe('Request failed with status code 400');
    expect(isProviderLoginActive('claude')).toBe(false);
    expect(isProviderCredentialOpInFlight('claude')).toBe(false);
  });

  it('ignores a frame for a provider it does not track', async () => {
    setBindingMock('ListProviderAccounts', async () => []);
    await loadProviderAccounts();

    applyProviderLogin({ provider: 'nope', phase: 'starting' } as never);

    expect(getProviderLogin('claude').phase).toBe(ProviderLoginPhase.LoginPhaseIdle);
  });
});

describe('submitProviderLoginCode', () => {
  it('adopts the state the submission answered with', async () => {
    const submitMock = setBindingMock('SubmitProviderLoginCode', async () =>
      new ProviderLoginState({
        provider: 'claude',
        phase: ProviderLoginPhase.LoginPhaseVerifying,
      }),
    );

    await submitProviderLoginCode('claude', 'code#state');

    expect(submitMock).toHaveBeenCalledWith('claude', 'code#state');
    expect(getProviderLogin('claude').phase).toBe(ProviderLoginPhase.LoginPhaseVerifying);
  });

  // The transport can write a frame the backend published after the call
  // returned ahead of the reply, so the reply is ordered by its Seq.
  it('keeps a newer frame that arrived before the reply', async () => {
    setBindingMock('SubmitProviderLoginCode', async () => {
      applyProviderLogin(new ProviderLoginState({
        provider: 'claude', phase: ProviderLoginPhase.LoginPhaseVerifying, seq: 4,
        authorizeUrl: 'https://claude.ai/first',
      }));
      applyProviderLogin(new ProviderLoginState({
        provider: 'claude', phase: ProviderLoginPhase.LoginPhaseAwaitingCode, seq: 5,
        authorizeUrl: 'https://claude.ai/second', error: 'That link stopped working, so here is a new one.',
      }));
      return new ProviderLoginState({
        provider: 'claude', phase: ProviderLoginPhase.LoginPhaseVerifying, seq: 4,
        authorizeUrl: 'https://claude.ai/first',
      });
    });

    await submitProviderLoginCode('claude', 'wrong#state');

    expect(getProviderLogin('claude')).toMatchObject({
      phase: ProviderLoginPhase.LoginPhaseAwaitingCode,
      authorizeUrl: 'https://claude.ai/second',
    });
  });

  it('applies the reply and then a newer frame that follows it', async () => {
    setBindingMock('SubmitProviderLoginCode', async () => new ProviderLoginState({
      provider: 'claude', phase: ProviderLoginPhase.LoginPhaseVerifying, seq: 4,
    }));
    await submitProviderLoginCode('claude', 'wrong#state');
    expect(getProviderLogin('claude').phase).toBe(ProviderLoginPhase.LoginPhaseVerifying);
    // An older frame that is late changes nothing.
    applyProviderLogin(new ProviderLoginState({ provider: 'claude', phase: ProviderLoginPhase.LoginPhaseAwaitingCode, seq: 3 }));
    expect(getProviderLogin('claude').phase).toBe(ProviderLoginPhase.LoginPhaseVerifying);
    applyProviderLogin(new ProviderLoginState({
      provider: 'claude', phase: ProviderLoginPhase.LoginPhaseAwaitingCode, seq: 5, authorizeUrl: 'https://claude.ai/second',
    }));
    expect(getProviderLogin('claude').authorizeUrl).toBe('https://claude.ai/second');
  });

  it('orders a restarted backend from scratch', async () => {
    __setTransportHelloForTest(hello('launch-1'));
    applyProviderLogin(new ProviderLoginState({ provider: 'claude', phase: ProviderLoginPhase.LoginPhaseAwaitingCode, seq: 40 }));
    __setTransportHelloForTest(hello('launch-2'));
    applyProviderLogin(new ProviderLoginState({ provider: 'claude', phase: ProviderLoginPhase.LoginPhaseFailed, seq: 2, error: 'gone' }));
    expect(getProviderLogin('claude').phase).toBe(ProviderLoginPhase.LoginPhaseFailed);
  });

  it('puts a refused code in the flow rather than in a toast over it', async () => {
    applyProviderLogin(
      new ProviderLoginState({
        provider: 'claude',
        phase: ProviderLoginPhase.LoginPhaseAwaitingCode,
        authorizeUrl: 'https://claude.ai/oauth/authorize',
      }),
    );
    setBindingMock('SubmitProviderLoginCode', async () => {
      throw new Error('that is not the whole code');
    });

    await submitProviderLoginCode('claude', 'half');

    expect(getProviderLogin('claude').error).toBe('That is not the whole code.');
    // The link the user is holding survives a refusal about the code.
    expect(getProviderLogin('claude').authorizeUrl).toBe('https://claude.ai/oauth/authorize');
    expect(toastMessages()).toEqual([]);
  });
});

describe('hydrateProviderLogins', () => {
  it('rejoins a sign-in that is still running', async () => {
    setPageGrantsFromBootstrap(false);
    setBindingMock('GetProviderLoginState', async (provider: never) =>
      new ProviderLoginState({
        provider: provider as unknown as string,
        phase:
          provider === ('codex' as never)
            ? ProviderLoginPhase.LoginPhaseAwaitingCode
            : ProviderLoginPhase.LoginPhaseIdle,
        userCode: 'ABCD-EFGH',
      }),
    );

    await hydrateProviderLogins();

    expect(getProviderLogin('codex').userCode).toBe('ABCD-EFGH');
    expect(isProviderLoginActive('claude')).toBe(false);
  });

  // The backend retains a terminal state so the last transition is never
  // lost. A client arriving long afterwards must not open a panel about a
  // sign-in nobody is watching.
  it('does not adopt a sign-in that already ended', async () => {
    setPageGrantsFromBootstrap(false);
    setBindingMock('GetProviderLoginState', async (provider: never) =>
      new ProviderLoginState({
        provider: provider as unknown as string,
        phase: ProviderLoginPhase.LoginPhaseFailed,
        error: 'an hour ago',
      }),
    );

    await hydrateProviderLogins();

    expect(getProviderLogin('claude').phase).toBe(ProviderLoginPhase.LoginPhaseIdle);
  });
});

describe('cancelProviderLogin', () => {
  it('clears the panel before the backend answers, then tells the backend', async () => {
    const cancelMock = setBindingMock('CancelProviderLogin', async () => undefined);
    applyProviderLogin(
      new ProviderLoginState({
        provider: 'codex',
        phase: ProviderLoginPhase.LoginPhaseAwaitingCode,
        userCode: 'ABCD-EFGH',
      }),
    );

    await cancelProviderLogin('codex');

    expect(cancelMock).toHaveBeenCalledWith('codex');
    expect(getProviderLogin('codex').phase).toBe(ProviderLoginPhase.LoginPhaseIdle);
    expect(isProviderCredentialOpInFlight('codex')).toBe(false);
  });
});

describe('refreshProviderAccountUsage', () => {
  // The button refreshes what the row SHOWS, and identity is half of that.
  // The probe behind it is cached per process, so without this re-probe a
  // login changed outside AO keeps being described by the stale answer.
  it('re-probes the account identity between the usage refresh and the reload', async () => {
    const calls: string[] = [];
    setBindingMock('ListProviderAccounts', async () => {
      calls.push('list');
      return [account({ id: 'claude-a' })];
    });
    setBindingMock('RefreshProviderAccountUsage', async () => {
      calls.push('usage');
    });
    setBindingMock('RecheckClaudeAccount', async () => {
      calls.push('recheck');
      return {};
    });
    await loadProviderAccounts();
    calls.length = 0;

    await refreshProviderAccountUsage('claude', getProviderAccountsFor('claude')[0]);

    expect(calls).toEqual(['usage', 'recheck', 'list']);
  });

  it('rechecks the account of the provider it was asked about', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'codex-a', provider: 'codex' }),
    ]);
    setBindingMock('RefreshProviderAccountUsage', async () => {});
    const recheckClaude = setBindingMock('RecheckClaudeAccount', async () => ({}));
    const recheckCodex = setBindingMock('RecheckCodexAccount', async () => ({}));
    await loadProviderAccounts();

    await refreshProviderAccountUsage('codex', getProviderAccountsFor('codex')[0]);

    expect(recheckCodex).toHaveBeenCalledOnce();
    expect(recheckClaude).not.toHaveBeenCalled();
  });

  // A failed identity probe is not a failed refresh: the quotas already
  // landed, so the listing still has to be re-read and no error toast is
  // owed for the half that succeeded.
  it('completes the refresh when the recheck fails', async () => {
    setBindingMock('ListProviderAccounts', async () => [account({ id: 'claude-a' })]);
    const refresh = setBindingMock('RefreshProviderAccountUsage', async () => {});
    setBindingMock('RecheckClaudeAccount', async () => {
      throw new Error('probe exploded');
    });
    await loadProviderAccounts();

    await refreshProviderAccountUsage('claude', getProviderAccountsFor('claude')[0]);

    expect(refresh).toHaveBeenCalledOnce();
    expect(toastMessages()).toEqual([]);
    expect(getProviderAccountActions('claude').refreshingID).toBe('');
  });

  it('reports a refresh failure rather than swallowing it', async () => {
    setBindingMock('ListProviderAccounts', async () => [account({ id: 'claude-a' })]);
    setBindingMock('RefreshProviderAccountUsage', async () => {
      throw new Error('usage endpoint 503');
    });
    await loadProviderAccounts();

    await refreshProviderAccountUsage('claude', getProviderAccountsFor('claude')[0]);

    expect(toastMessages()).toContain('Usage endpoint 503.');
    expect(getProviderAccountActions('claude').refreshingID).toBe('');
  });
});

describe('spendProviderAccountReset', () => {
  const choice = { accountId: 'codex-a', optionId: 'RateLimitResetCredit_1', revision: 7 };
  const option = { id: 'RateLimitResetCredit_1', kind: 'full', label: 'Full reset', refills: 'Refills your current Codex usage limits.', expiresAt: 0, usable: true };
  const withResets = () => account({
    id: 'codex-a', provider: 'codex', usageResets: { revision: 8, options: [option] },
  } as Partial<ManagedProviderAccount>);

  it('spends what the person confirmed, toasts the outcome, and reloads', async () => {
    const calls: string[] = [];
    setBindingMock('ListProviderAccounts', async () => {
      calls.push('list');
      return [withResets()];
    });
    const spend = setBindingMock('SpendProviderAccountReset', async () => {
      calls.push('spend');
      return { message: 'Reset used. Your Codex usage limits are refilled.', spent: true, readingLanded: true };
    });
    await loadProviderAccounts();
    calls.length = 0;

    // The listing is at revision 8 by now; the confirm showed 7.
    await spendProviderAccountReset('codex', choice);

    expect(spend).toHaveBeenCalledWith('codex', 'codex-a', 'RateLimitResetCredit_1', 7);
    expect(calls).toEqual(['spend', 'list']);
    expect(getToasts().map((toast) => [toast.type, toast.message])).toEqual([
      ['success', 'Reset used. Your Codex usage limits are refilled.'],
    ]);
    expect(getProviderAccountActions('codex').spendingResetID).toBe('');
  });

  it('says so when the spend used nothing', async () => {
    setBindingMock('ListProviderAccounts', async () => [withResets()]);
    setBindingMock('SpendProviderAccountReset', async () => ({
      message: "This account isn't at a usage limit, so there was nothing to reset. The reset wasn't used.", spent: false, readingLanded: true,
    }));
    await loadProviderAccounts();

    await spendProviderAccountReset('codex', choice);

    expect(getToasts().map((toast) => toast.type)).toEqual(['info']);
  });

  // A refused or unconfirmed spend still re-reads: the card then shows the
  // current list, or Finish for the reset Codex did not confirm.
  it('reports a failed spend and reads the listing again', async () => {
    const list = setBindingMock('ListProviderAccounts', async () => [withResets()]);
    setBindingMock('SpendProviderAccountReset', async () => {
      throw new Error('Codex did not confirm the reset. Press Finish on the account to complete it; Finish never uses a second reset.');
    });
    await loadProviderAccounts();
    list.mockClear();

    await spendProviderAccountReset('codex', choice);

    expect(toastMessages()).toEqual(['Codex did not confirm the reset. Press Finish on the account to complete it; Finish never uses a second reset.']);
    expect(list).toHaveBeenCalledOnce();
    expect(getProviderAccountActions('codex').spendingResetID).toBe('');
  });

  it('sends one reset call at a time, a spend or a Finish', async () => {
    setBindingMock('ListProviderAccounts', async () => [withResets()]);
    const gate = deferred<unknown>();
    const spend = setBindingMock('SpendProviderAccountReset', () => gate.promise);
    const finish = setBindingMock('FinishProviderAccountReset', async () => ({ message: 'x', spent: true, readingLanded: true }));
    await loadProviderAccounts();

    const first = spendProviderAccountReset('codex', choice);
    expect(getProviderAccountActions('codex').spendingResetID).toBe('codex-a');
    await spendProviderAccountReset('codex', choice);
    await finishProviderAccountReset('codex', 'codex-a', 'spend-1');
    gate.resolve({ message: 'Reset used.', spent: true, readingLanded: true });
    await first;

    expect(spend).toHaveBeenCalledOnce();
    expect(finish).not.toHaveBeenCalled();
  });
});

describe('finishProviderAccountReset', () => {
  it('sends Finish for the spend, toasts the outcome, and reloads', async () => {
    const calls: string[] = [];
    setBindingMock('ListProviderAccounts', async () => {
      calls.push('list');
      return [account({ id: 'codex-a', provider: 'codex' })];
    });
    const finish = setBindingMock('FinishProviderAccountReset', async () => {
      calls.push('finish');
      return { message: 'This reset is no longer available: the first request used it, or it expired.', spent: false, readingLanded: true };
    });
    await loadProviderAccounts();
    calls.length = 0;

    await finishProviderAccountReset('codex', 'codex-a', 'spend-1');

    expect(finish).toHaveBeenCalledWith('codex', 'codex-a', 'spend-1');
    expect(calls).toEqual(['finish', 'list']);
    expect(getToasts().map((toast) => [toast.type, toast.message])).toEqual([
      ['info', 'This reset is no longer available: the first request used it, or it expired.'],
    ]);
  });

  // A refusal because nothing is unsettled (another client finished it)
  // reloads the card, which then offers the resets again.
  it('reports a refused Finish and reads the listing again', async () => {
    const list = setBindingMock('ListProviderAccounts', async () => [account({ id: 'codex-a', provider: 'codex' })]);
    setBindingMock('FinishProviderAccountReset', async () => {
      throw new Error('This reset is already settled, so nothing was sent.');
    });
    await loadProviderAccounts();
    list.mockClear();

    await finishProviderAccountReset('codex', 'codex-a', 'spend-1');

    expect(toastMessages()).toEqual(['This reset is already settled, so nothing was sent.']);
    expect(list).toHaveBeenCalledOnce();
  });
});

describe('removeProviderAccount', () => {
  it('promotes the account that takes the removed active one’s slot', async () => {
    // The reload is deliberately stale (it still lists the removed account) so
    // the assertion can only pass via the optimistic projection.
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
      account({ id: 'claude-b' }),
      account({ id: 'claude-c' }),
    ]);
    setBindingMock('RemoveProviderAccount', async () => undefined);
    await loadProviderAccounts();
    const removed = getProviderAccountsFor('claude')[0];

    // Freeze the listing so the post-remove reload can't answer for us.
    setBindingMock('ListProviderAccounts', async () => {
      throw new Error('offline');
    });
    await expect(removeProviderAccount('claude', removed)).resolves.toBe(true);

    expect(getProviderAccountsFor('claude').map((a) => a.id)).toEqual(['claude-b', 'claude-c']);
    expect(getProviderAccount('claude')?.accountId).toBe('claude-b');
  });

  it('clears the selection when the last account of a provider goes', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
      account({ id: 'codex-a', provider: 'codex', active: true }),
    ]);
    setBindingMock('RemoveProviderAccount', async () => undefined);
    await loadProviderAccounts();
    const removed = getProviderAccountsFor('claude')[0];

    setBindingMock('ListProviderAccounts', async () => {
      throw new Error('offline');
    });
    await removeProviderAccount('claude', removed);

    expect(getProviderAccountsFor('claude')).toHaveLength(0);
    expect(getProviderAccount('claude')).toBeNull();
    // The other provider's slice is untouched.
    expect(getProviderAccountsFor('codex').map((a) => a.id)).toEqual(['codex-a']);
    expect(getProviderAccount('codex')?.accountId).toBe('codex-a');
  });

  it('promotes nothing when the removed account is not in the listing', async () => {
    // Reachable through a pendingRemoval captured before another surface
    // reloaded the account away; `Math.max(0, -1)` used to promote whatever
    // sat at index 0 instead.
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
      account({ id: 'claude-b' }),
    ]);
    setBindingMock('RemoveProviderAccount', async () => undefined);
    await loadProviderAccounts();

    setBindingMock('ListProviderAccounts', async () => {
      throw new Error('offline');
    });
    await removeProviderAccount('claude', account({ id: 'claude-gone', active: true }));

    expect(getProviderAccountsFor('claude').map((a) => a.id)).toEqual(['claude-a', 'claude-b']);
    expect(getProviderAccount('claude')?.accountId).toBe('claude-a');
  });

  it('leaves the listing alone and toasts when removal fails', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', active: true }),
      account({ id: 'claude-b' }),
    ]);
    setBindingMock('RemoveProviderAccount', async () => {
      throw new Error('file busy');
    });
    await loadProviderAccounts();

    await expect(
      removeProviderAccount('claude', getProviderAccountsFor('claude')[1]),
    ).resolves.toBe(false);

    expect(getProviderAccountsFor('claude')).toHaveLength(2);
    expect(toastMessages()).toContain('Claude account was not removed. File busy.');
    expect(getProviderAccountActions('claude').removingID).toBe('');
  });
});

describe('providerAccountName', () => {
  it('falls back through display name, email, plan, then a generic label', () => {
    expect(providerAccountName(account({ displayName: 'Work', email: 'a@b.c' }))).toBe('Work');
    expect(providerAccountName(account({ email: 'a@b.c' }))).toBe('a@b.c');
    expect(providerAccountName(account({ subscriptionType: 'max' }))).toBe('max');
    expect(providerAccountName(account())).toBe('Saved account');
  });
});

describe('providerAccountActionLabel', () => {
  it('names the three row states the same way on both surfaces', () => {
    expect(providerAccountActionLabel(account({ displayName: 'Work' }))).toBe('Switch to Work');
    expect(providerAccountActionLabel(account({ displayName: 'Work', active: true }))).toBe(
      'Work is active',
    );
    // needsLogin wins over active: the credential is gone either way.
    expect(
      providerAccountActionLabel(account({ displayName: 'Work', active: true, needsLogin: true })),
    ).toBe('Sign in again to Work');
  });
});

// `provider:accounts_changed` is the SET moving on some client. Its own
// channel rather than a reaction to `provider:account` (one card's CONTENTS,
// fired on every usage probe): removing an account that was not the active one
// published nothing at all, so the card stayed on every other client's
// Settings screen until reload.
describe('applyProviderAccountsChanged', () => {
  it('re-lists, so a removal made elsewhere drops the card here', async () => {
    let rows = [
      account({ id: 'claude-a', displayName: 'Work', active: true }),
      account({ id: 'claude-b', displayName: 'Personal' }),
    ];
    setBindingMock('ListProviderAccounts', async () => rows);
    await loadProviderAccounts();
    expect(getProviderAccountsFor('claude')).toHaveLength(2);

    rows = [account({ id: 'claude-a', displayName: 'Work', active: true })];
    applyProviderAccountsChanged();
    await vi.waitFor(() => expect(getProviderAccountsFor('claude')).toHaveLength(1));
    expect(getProviderAccountsFor('claude')[0]?.id).toBe('claude-a');
  });

  it('takes a switch made on another device, active badge and all', async () => {
    let rows: ManagedProviderAccount[] = [
      account({ id: 'claude-a', active: true }),
      account({ id: 'claude-b' }),
    ];
    setBindingMock('ListProviderAccounts', async () => rows);
    await loadProviderAccounts();
    expect(getProviderAccount('claude')?.accountId).toBe('claude-a');

    rows = [account({ id: 'claude-a' }), account({ id: 'claude-b', active: true })];
    applyProviderAccountsChanged();
    await vi.waitFor(() => expect(getProviderAccount('claude')?.accountId).toBe('claude-b'));
  });

  // The RPC needs `access:admin`, so an ungranted session would turn each
  // frame into an unexplained error toast.
  it('asks for nothing in a view-only session', async () => {
    const list = setBindingMock('ListProviderAccounts', async () => [account()]);
    setPageGrantsFromBootstrap(true);
    try {
      applyProviderAccountsChanged();
      await Promise.resolve();
      await Promise.resolve();
    } finally {
      setPageGrantsFromBootstrap(false);
    }

    expect(list).not.toHaveBeenCalled();
    expect(toastMessages()).toHaveLength(0);
  });
});

describe('applyProviderAccountSignIn', () => {
  const signIn = (outcome: { added?: boolean; renewed?: boolean; switched?: boolean }) => ({
    provider: 'claude' as const,
    account: { id: 'claude-b', email: 'b@example.com' },
    added: false,
    renewed: false,
    switched: false,
    active: false,
    ...outcome,
  });

  it('names the account and what the login did to it', () => {
    applyProviderAccountSignIn(signIn({ added: true }));
    applyProviderAccountSignIn(signIn({ renewed: true }));
    applyProviderAccountSignIn(signIn({ switched: true, renewed: true }));
    applyProviderAccountSignIn(signIn({ added: true, switched: true }));

    expect(toastMessages()).toEqual([
      'Added Claude account b@example.com.',
      'Renewed the Claude sign-in for b@example.com.',
      'Switched to Claude account b@example.com.',
      'Added and switched to Claude account b@example.com.',
    ]);
  });

  it('says nothing for an outcome that changed nothing the user made', () => {
    applyProviderAccountSignIn(signIn({}));
    expect(toastMessages()).toEqual([]);
  });
});

describe('applyProviderAccountAutoSwitch', () => {
  const event = (overrides: Partial<ProviderAccountAutoSwitchEvent> = {}): ProviderAccountAutoSwitchEvent => ({
    provider: 'claude',
    fromAccountId: 'claude-a',
    toAccountId: 'claude-b',
    fromLabel: 'a@x.com',
    toLabel: 'b@y.com',
    ...overrides,
  });

  it('names both accounts and the limit that caused the switch', () => {
    applyProviderAccountAutoSwitch(event({ reason: 'threshold', limitName: 'Current session', usedPercent: 95.6 }));
    applyProviderAccountAutoSwitch(event({ reason: 'exhausted', limitName: 'Current session', usedPercent: 100 }));
    applyProviderAccountAutoSwitch(event({ reason: 'refused' }));

    expect(toastMessages()).toEqual([
      'Switched Claude account to b@y.com. a@x.com is at 96% of its Current session limit.',
      'Switched Claude account to b@y.com. a@x.com has used all of its Current session limit.',
      'Switched Claude account to b@y.com. a@x.com was refused for a usage limit.',
    ]);
    expect(getToasts().map((toast) => toast.type)).toEqual(['info', 'info', 'info']);
  });

  it('leaves out the reason when the event lacks what it needs', () => {
    applyProviderAccountAutoSwitch(event({ reason: 'threshold', limitName: 'Current session' }));
    applyProviderAccountAutoSwitch(event({ reason: 'exhausted', fromLabel: '', limitName: 'Weekly' }));
    applyProviderAccountAutoSwitch(event({ reason: 'exhausted' }));
    applyProviderAccountAutoSwitch(event({ reason: undefined }));

    expect(toastMessages()).toEqual(Array(4).fill('Switched Claude account to b@y.com.'));
  });

  it('warns when a switch failed', () => {
    applyProviderAccountAutoSwitch(event({ reason: 'threshold', limitName: 'Current session', usedPercent: 96, error: 'credential file is unavailable' }));

    expect(getToasts().map((toast) => [toast.type, toast.message])).toEqual([
      ['warning', 'Could not auto-switch the Claude account to b@y.com: credential file is unavailable'],
    ]);
  });

  // Like the sign-in toast: the event is about the computer it came from,
  // and only a session holding that computer's admin grant is told.
  it('answers to the grant of the computer the event came from', () => {
    stageBackend({ id: 'studio', backendId: REMOTE_BACKEND_UUID, name: 'Studio' });

    applyProviderAccountAutoSwitch(event({ reason: 'refused' }), 'studio');
    expect(toastMessages()).toEqual([]);

    setCarriedSessionScopes('studio', ['access:admin']);
    applyProviderAccountAutoSwitch(event({ reason: 'refused' }), 'studio');
    expect(toastMessages()).toEqual([
      'Switched Claude account to b@y.com. a@x.com was refused for a usage limit.',
    ]);
  });
});

describe('setProviderAccountAutoSwitch', () => {
  let saved: Record<string, boolean>;
  const pool = () => Object.fromEntries(getProviderAccountsFor('claude').map((a) => [a.id, a.autoSwitch]));

  beforeEach(async () => {
    saved = { 'claude-a': true, 'claude-b': true };
    setBindingMock('ListProviderAccounts', async () =>
      Object.entries(saved).map(([id, autoSwitch]) => account({ id, autoSwitch, active: id === 'claude-a' })),
    );
    await loadProviderAccounts();
  });

  it('shows the new value at once and keeps it through a listing that lands mid-write', async () => {
    const write = deferred<void>();
    const rpc = setBindingMock('SetProviderAccountAutoSwitch', () => write.promise);

    const pending = setProviderAccountAutoSwitch('claude', 'claude-b', false);
    expect(pool()).toEqual({ 'claude-a': true, 'claude-b': false });
    await vi.waitFor(() => expect(rpc).toHaveBeenCalledWith('claude', 'claude-b', false));

    applyProviderAccountsChanged();
    await vi.waitFor(() => expect(getBindingMock('ListProviderAccounts')).toHaveBeenCalledTimes(2));
    await Promise.resolve();
    expect(pool()['claude-b'], 'a stale listing must not undo the toggle').toBe(false);

    saved['claude-b'] = false;
    write.resolve();
    await pending;
    expect(pool()['claude-b']).toBe(false);
  });

  it('writes in call order, so the last click wins', async () => {
    const order: boolean[] = [];
    const first = deferred<void>();
    setBindingMock('SetProviderAccountAutoSwitch', (_p: string, _id: string, enabled: boolean) => {
      order.push(enabled);
      return order.length === 1 ? first.promise : Promise.resolve();
    });

    const off = setProviderAccountAutoSwitch('claude', 'claude-b', false);
    const on = setProviderAccountAutoSwitch('claude', 'claude-b', true);
    expect(pool()['claude-b']).toBe(true);
    await Promise.resolve();
    expect(order, 'the second write waits for the first').toEqual([false]);
    first.resolve();
    await Promise.all([off, on]);
    expect(order).toEqual([false, true]);
  });

  it('reloads the saved value and says so when the write is refused', async () => {
    setBindingMock('SetProviderAccountAutoSwitch', async () => {
      throw new Error('disk full');
    });

    await setProviderAccountAutoSwitch('claude', 'claude-b', false);

    expect(pool()['claude-b']).toBe(true);
    expect(toastMessages().some((m) => m.startsWith('Claude account auto-switch was not turned off.'))).toBe(true);
  });

  it('targets the computer it was called for', async () => {
    stageBackend({ id: 'studio', backendId: REMOTE_BACKEND_UUID, name: 'Studio' });
    let target: string | null = null;
    setBindingMock('SetProviderAccountAutoSwitch', async () => {
      target = getPinnedBackend();
    });
    setBindingMock('ListProviderAccounts', async () => []);

    try {
      await setProviderAccountAutoSwitch('claude', 'claude-b', false, 'studio');
      expect(target).toBe('studio');
    } finally {
      resetStagedBackends();
    }
  });
});

describe('reorderProviderAccounts', () => {
  const ids = () => getProviderAccountsFor('claude').map((a) => a.id);
  let saved: string[];

  beforeEach(() => {
    saved = ['claude-a', 'claude-b', 'claude-c'];
    setBindingMock('ListProviderAccounts', async () => [
      ...saved.map((id) => account({ id, active: id === 'claude-a' })),
      account({ id: 'codex-a', provider: 'codex', active: true }),
    ]);
  });

  it('shows the new order at once and writes it', async () => {
    const reorder = setBindingMock('ReorderProviderAccounts', async (_p, order: unknown) => {
      saved = [...(order as string[])];
    });
    await loadProviderAccounts();

    const write = reorderProviderAccounts('claude', ['claude-c', 'claude-a', 'claude-b']);
    expect(ids()).toEqual(['claude-c', 'claude-a', 'claude-b']);
    await write;

    expect(reorder).toHaveBeenCalledWith('claude', ['claude-c', 'claude-a', 'claude-b']);
    expect(getProviderAccountsFor('codex').map((a) => a.id)).toEqual(['codex-a']);
    expect(toastMessages()).toEqual([]);
  });

  it('keeps the order it showed when a listing lands before the write', async () => {
    const pending = deferred<void>();
    setBindingMock('ReorderProviderAccounts', async (_p, order: unknown) => {
      await pending.promise;
      saved = [...(order as string[])];
    });
    await loadProviderAccounts();

    const write = reorderProviderAccounts('claude', ['claude-b', 'claude-a', 'claude-c']);
    applyProviderAccountsChanged();
    await vi.waitFor(() => expect(getProviderAccountsFor('claude')).toHaveLength(3));
    await Promise.resolve();
    expect(ids()).toEqual(['claude-b', 'claude-a', 'claude-c']);

    pending.resolve();
    await write;
    expect(ids()).toEqual(['claude-b', 'claude-a', 'claude-c']);
  });

  it('writes successive moves in the order they were made', async () => {
    const written: string[][] = [];
    const first = deferred<void>();
    let calls = 0;
    setBindingMock('ReorderProviderAccounts', async (_p, order: unknown) => {
      // Only the first write is slow, so a second write issued beside it
      // rather than after it would land first.
      if (calls++ === 0) await first.promise;
      written.push([...(order as string[])]);
    });
    await loadProviderAccounts();

    const one = reorderProviderAccounts('claude', ['claude-b', 'claude-a', 'claude-c']);
    const two = reorderProviderAccounts('claude', ['claude-b', 'claude-c', 'claude-a']);
    first.resolve();
    await Promise.all([one, two]);

    expect(written).toEqual([
      ['claude-b', 'claude-a', 'claude-c'],
      ['claude-b', 'claude-c', 'claude-a'],
    ]);
    expect(ids()).toEqual(['claude-b', 'claude-c', 'claude-a']);
  });

  it('reports a refused write and shows the saved order again', async () => {
    setBindingMock('ReorderProviderAccounts', async () => {
      throw new Error('the account list changed; reload and try again');
    });
    await loadProviderAccounts();

    await reorderProviderAccounts('claude', ['claude-c', 'claude-b', 'claude-a']);

    expect(ids()).toEqual(['claude-a', 'claude-b', 'claude-c']);
    expect(toastMessages().some((message) => message.startsWith('Claude accounts were not reordered.'))).toBe(true);
  });
});

describe('single-account provider guards', () => {
  it('refuses switch, remove, reorder, and auto-switch RPCs for Antigravity', async () => {
    const agyAccount = account({ id: 'agy-a', provider: 'agy', email: 'agy@example.com', active: true });
    setBindingMock('ListProviderAccounts', async () => [agyAccount]);
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    const removeMock = setBindingMock('RemoveProviderAccount', async () => undefined);
    const reorderMock = setBindingMock('ReorderProviderAccounts', async () => undefined);
    const autoSwitchMock = setBindingMock('SetProviderAccountAutoSwitch', async () => undefined);
    await loadProviderAccounts();

    await expect(switchProviderAccount('agy', agyAccount)).resolves.toBe(false);
    await expect(removeProviderAccount('agy', agyAccount)).resolves.toBe(false);
    await reorderProviderAccounts('agy', ['agy-a']);
    await setProviderAccountAutoSwitch('agy', 'agy-a', true);

    expect(switchMock).not.toHaveBeenCalled();
    expect(removeMock).not.toHaveBeenCalled();
    expect(reorderMock).not.toHaveBeenCalled();
    expect(autoSwitchMock).not.toHaveBeenCalled();
  });
});
