import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { describe, expect, it, vi } from 'vitest';
import { resetRegistry } from '../../test/resetRegistry';
import { HOME_BACKEND } from '../transport/backendKey';
import type { TransportHello } from '../transport/wsClient';
import {
  __setBackendStatusForTest,
  __setTransportHelloForTest,
  __setTransportStatusForTest,
  backendUnreachableSettled,
  getTransportHello,
  getTransportHelloFor,
  getTransportStatus,
  getTransportStatusFor,
  UNREACHABLE_SETTLE_MS,
} from './transportStatus.svelte';

const HELLO: TransportHello = {
  protocolVersion: PROTOCOL_VERSION, capabilities: [], backendId: 'ghost-id', backendName: 'Ghost', serverTimeMs: 0, clockSkewMs: 0,
  bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
};

describe('transport status across a reset', () => {
  it('forgets every hello and settled outage and every computer but home, whose status both reads keep', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      __setTransportStatusForTest({ status: 'connected', nextAttemptAt: null });
      __setTransportHelloForTest(HELLO);
      __setBackendStatusForTest('ghost', { status: 'reconnecting', nextAttemptAt: null });
      __setTransportHelloForTest(HELLO, 'ghost');
      vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS);
      expect(backendUnreachableSettled('ghost')).toBe(true);

      expect(await resetRegistry.reset()).toEqual([]); // as between two tests
      expect(getTransportStatus().status).toBe('connected');
      expect(getTransportStatusFor(HOME_BACKEND)).toEqual(getTransportStatus());
      expect(getTransportHello()).toBeNull();
      expect(getTransportHelloFor(HOME_BACKEND)).toBeNull();
      expect(getTransportStatusFor('ghost').status).toBe('disconnected');
      expect(getTransportHelloFor('ghost')).toBeNull();
      expect(backendUnreachableSettled('ghost')).toBe(false);
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });
});
