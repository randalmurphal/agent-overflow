import { describe, expect, it, beforeEach, afterEach } from 'vitest';
import {
  applyProviderStatusesSnapshot,
  getProviderStatus,
  loadProviderStatuses,
  providerBinaryInstalled,
  recordProviderStatus,
  type ProviderStatusEvent,
} from './providerStatus.svelte';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { resetStagedBackends, stageBackend } from '../../test/helpers/backends';
import { pairWithScopes, resetToLocalPage } from '../../test/helpers/scopes';
import { detachBackend } from '../transport/backends';
import { setCarriedSessionScopes } from '../transport/scopes';
import { setupEventListeners } from './events';
import { emitWailsEvent, wailsListenerCount } from '../../test/mocks/wailsio-runtime';

function statusEvent(overrides: Partial<ProviderStatusEvent> = {}): ProviderStatusEvent {
  return {
    provider: 'claude',
    status: 'not_found',
    message: 'Claude CLI not found at /usr/local/bin/claude.',
    version: '',
    actionable: true,
    actionUrl: 'https://docs.example/install',
    ...overrides,
  };
}

describe('providerStatus store', () => {
  let cleanup: () => void;

  beforeEach(() => {
    // The store now feeds through the consolidated `provider:status`
    // listener in setupEventListeners; wiring that single listener gives
    // the store the same coverage as the retired dedicated subscriber.
    cleanup = setupEventListeners();
  });

  afterEach(() => {
    cleanup();
  });

  describe('listener lifecycle', () => {
    it('subscribes to provider:status exactly once through setupEventListeners', () => {
      expect(wailsListenerCount('provider:status')).toBe(1);
    });

    it('cleanup unregisters the listener', () => {
      cleanup();
      expect(wailsListenerCount('provider:status')).toBe(0);
      // Re-install so afterEach cleanup stays balanced.
      cleanup = setupEventListeners();
    });
  });

  describe('getProviderStatus', () => {
    it('returns null when no event has been received', () => {
      expect(getProviderStatus('claude')).toBeNull();
      expect(getProviderStatus('codex')).toBeNull();
    });

    it('stores the latest event per provider', () => {
      emitWailsEvent('provider:status', statusEvent({ provider: 'claude', status: 'not_found' }));
      emitWailsEvent('provider:status', statusEvent({
        provider: 'codex',
        status: 'version_too_old',
        message: 'Codex CLI v0.36.0 is too old.',
        actionUrl: '',
      }));

      const claude = getProviderStatus('claude');
      expect(claude?.status).toBe('not_found');
      expect(claude?.provider).toBe('claude');

      const codex = getProviderStatus('codex');
      expect(codex?.status).toBe('version_too_old');
      expect(codex?.message).toContain('too old');
    });

    it('overwrites previous entry on re-emit (idempotent)', () => {
      emitWailsEvent('provider:status', statusEvent({ provider: 'claude', status: 'not_found' }));
      expect(getProviderStatus('claude')?.status).toBe('not_found');

      emitWailsEvent('provider:status', statusEvent({
        provider: 'claude',
        status: 'unauthenticated',
        message: 'Claude is not authenticated.',
      }));
      expect(getProviderStatus('claude')?.status).toBe('unauthenticated');
    });

    it('keeps ready events so consumers can observe the clear-banner signal', () => {
      emitWailsEvent('provider:status', {
        provider: 'claude',
        status: 'ready',
        actionable: false,
      } as ProviderStatusEvent);
      const evt = getProviderStatus('claude');
      expect(evt?.status).toBe('ready');
    });

    it('records kind-only events from the chat-rewrite router', () => {
      // Chat-rewrite EventSessionStatus emissions carry `kind` with no
      // `status`; the consolidated listener in events.ts maps `kind` to a
      // legacy status and the store has to see the normalized event so
      // consumers reading getProviderStatus(...) get the same snapshot
      // the banner draws.
      emitWailsEvent('provider:status', {
        provider: 'claude',
        kind: 'unauthenticated',
        actionable: true,
        message: 'Re-authenticate',
      } as unknown as ProviderStatusEvent);

      const stored = getProviderStatus('claude');
      expect(stored).not.toBeNull();
      expect(stored?.kind).toBe('unauthenticated');
      // Normalization derived an effective status that the banner draws.
      expect(stored?.status).toBe('unauthenticated');
    });

    it('drops kind events whose value is outside the closed enum', () => {
      emitWailsEvent('provider:status', {
        provider: 'claude',
        kind: 'totally-made-up',
        actionable: false,
      } as unknown as ProviderStatusEvent);
      // Unknown kinds are console-warned and dropped before they reach
      // the store; nothing should land for that provider.
      expect(getProviderStatus('claude')).toBeNull();
    });
  });

  describe('payload validation', () => {
    it('ignores malformed events without throwing', () => {
      // No provider field — must not update the map.
      emitWailsEvent('provider:status', { status: 'not_found' } as unknown as ProviderStatusEvent);
      expect(getProviderStatus('claude')).toBeNull();

      // No status AND no kind — neither shape populated.
      emitWailsEvent('provider:status', { provider: 'claude' } as unknown as ProviderStatusEvent);
      expect(getProviderStatus('claude')).toBeNull();

      // Completely missing payload.
      emitWailsEvent('provider:status', null);
      expect(getProviderStatus('claude')).toBeNull();
    });
  });

  describe('snapshot hydration and installation predicate', () => {
    it('tracks not_found and ready binaries via applyProviderStatusesSnapshot without clobbering unauthenticated', () => {
      expect(providerBinaryInstalled('claude')).toBe(true);
      expect(providerBinaryInstalled('claude-tui')).toBe(true);
      expect(providerBinaryInstalled('agy')).toBe(true);

      applyProviderStatusesSnapshot([
        { provider: 'claude', status: 'not_found', message: 'Claude not installed' },
        { provider: 'agy', status: 'not_found', message: 'Antigravity not installed' },
      ]);
      expect(providerBinaryInstalled('claude')).toBe(false);
      // Dependent provider inherits parent binary installation state.
      expect(providerBinaryInstalled('claude-tui')).toBe(false);
      expect(providerBinaryInstalled('agy')).toBe(false);
      expect(providerBinaryInstalled('codex')).toBe(true);

      // Re-checking after install transitions not_found back to ready.
      applyProviderStatusesSnapshot([
        { provider: 'claude', status: 'ready', version: '2.1.0' },
      ]);
      expect(providerBinaryInstalled('claude')).toBe(true);
      expect(providerBinaryInstalled('claude-tui')).toBe(true);

      // Binary ready does not overwrite an active unauthenticated banner.
      recordProviderStatus({ provider: 'claude', status: 'unauthenticated', actionable: true, message: 'Sign in' });
      applyProviderStatusesSnapshot([
        { provider: 'claude', status: 'ready', version: '2.1.0' },
      ]);
      expect(getProviderStatus('claude')?.status).toBe('unauthenticated');
    });

    it('loadProviderStatuses hydrates only when access:admin is granted', async () => {
      const mock = setBindingMock('GetProviderStatuses', async () => [
        { provider: 'agy', status: 'not_found', message: 'missing' },
      ]);
      await pairWithScopes(['threads:read']);
      try {
        await loadProviderStatuses();
        expect(mock).not.toHaveBeenCalled();
        expect(providerBinaryInstalled('agy')).toBe(true);
      } finally {
        resetToLocalPage();
      }

      await loadProviderStatuses();
      expect(mock).toHaveBeenCalledTimes(1);
      expect(providerBinaryInstalled('agy')).toBe(false);
    });

    it('preserves actionUrl from snapshots or matching prior status', () => {
      applyProviderStatusesSnapshot([
        {
          provider: 'claude',
          status: 'not_found',
          message: 'Claude not installed',
          actionUrl: 'https://docs.anthropic.com/en/docs/claude-code/setup',
        },
      ]);
      expect(getProviderStatus('claude')?.actionUrl).toBe('https://docs.anthropic.com/en/docs/claude-code/setup');

      // Snapshot without actionUrl preserves existing actionUrl for the same status.
      applyProviderStatusesSnapshot([
        { provider: 'claude', status: 'not_found', message: 'Still missing' },
      ]);
      expect(getProviderStatus('claude')?.actionUrl).toBe('https://docs.anthropic.com/en/docs/claude-code/setup');

      // Transitioning to ready clears the old actionUrl.
      applyProviderStatusesSnapshot([
        { provider: 'claude', status: 'ready', version: '2.1.0' },
      ]);
      expect(getProviderStatus('claude')?.actionUrl).toBeUndefined();
    });

    it('drops stale loadProviderStatuses replies after newer events or backend detach', async () => {
      // 1. Live provider:status arriving while loadProviderStatuses is in flight wins.
      let resolveHome!: (list: Array<{ provider: string; status: string; message?: string }>) => void;
      setBindingMock('GetProviderStatuses', () => new Promise((resolve) => {
        resolveHome = resolve;
      }));
      const homeLoad = loadProviderStatuses();
      recordProviderStatus({ provider: 'codex', status: 'ready', actionable: false });
      resolveHome([{ provider: 'codex', status: 'not_found', message: 'stale' }]);
      await homeLoad;
      expect(getProviderStatus('codex')?.status).toBe('ready');

      // 2. Detaching a paired backend while loadProviderStatuses is in flight discards the reply.
      stageBackend();
      try {
        setCarriedSessionScopes('laptop', ['access:admin']);
        let resolveLaptop!: (list: Array<{ provider: string; status: string; message?: string }>) => void;
        setBindingMock('GetProviderStatuses', () => new Promise((resolve) => {
          resolveLaptop = resolve;
        }));
        const laptopLoad = loadProviderStatuses('laptop');
        detachBackend('laptop');
        resolveLaptop([{ provider: 'agy', status: 'not_found', message: 'missing' }]);
        await laptopLoad;
        expect(getProviderStatus('agy', 'laptop')).toBeNull();
      } finally {
        resetStagedBackends();
      }
    });
  });
});
