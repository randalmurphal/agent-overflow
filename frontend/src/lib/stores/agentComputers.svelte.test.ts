import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { tick } from 'svelte';
import { afterEach, beforeEach, expect, it } from 'vitest';
import { cleanup, render } from '@testing-library/svelte';
import AgentComputersSection from '../components/settings/AgentComputersSection.svelte';
import { resetBindingMocks, setBindingMock } from '../../test/mocks/bindings-app';
import { resetStagedBackends } from '../../test/helpers/backends';
import { resetToLocalPage } from '../../test/helpers/scopes';
import { __setBackendStatusForTest, __setTransportHelloForTest } from './transportStatus.svelte';
import type { TransportHello } from '../transport/wsClient';

const homeHello: TransportHello = {
  backendId: '11111111-1111-4111-8111-111111111111',
  backendName: 'home',
  capabilities: ['commands.remote.v1'],
  protocolVersion: PROTOCOL_VERSION,
  serverTimeMs: 0,
  clockSkewMs: 0,
  bundleId: '',
  bundleVersion: '',
  minShellBuild: 0,
  shellBuild: 0,
};

beforeEach(() => {
  resetBindingMocks();
  resetStagedBackends();
  resetToLocalPage();
  __setTransportHelloForTest(homeHello);
  __setBackendStatusForTest('', { status: 'connected', nextAttemptAt: null });
});

afterEach(() => {
  cleanup();
  __setTransportHelloForTest(null);
  resetToLocalPage();
});

it('does not re-fetch ListAgentComputers on checkingConnection toggles while connected, and reloads after reconnect', async () => {
  const calls = setBindingMock('ListAgentComputers', async () => []);
  render(AgentComputersSection, { backend: '' });
  await tick();
  expect(calls).toHaveBeenCalledTimes(1);

  // Watchdog resume probe flips checkingConnection while status stays connected.
  __setBackendStatusForTest('', { status: 'connected', nextAttemptAt: null, checkingConnection: true });
  await tick();
  __setBackendStatusForTest('', { status: 'connected', nextAttemptAt: null, checkingConnection: false });
  await tick();
  expect(calls).toHaveBeenCalledTimes(1);

  // A real disconnect -> reconnect edge still reloads the list.
  __setBackendStatusForTest('', { status: 'reconnecting', nextAttemptAt: Date.now() + 1000 });
  await tick();
  __setBackendStatusForTest('', { status: 'connected', nextAttemptAt: null });
  await tick();
  expect(calls).toHaveBeenCalledTimes(2);
});
