import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import { tick } from 'svelte';
import { beforeEach, afterEach, expect, it } from 'vitest';
import { cleanup, render, fireEvent, waitFor } from '@testing-library/svelte';
import AgentComputersSection from './AgentComputersSection.svelte';
import { resetBindingMocks, setBindingMock } from '../../../test/mocks/bindings-app';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { resetToLocalPage, grantBackendScopes } from '../../../test/helpers/scopes';
import { __setTransportHelloForTest, __setBackendStatusForTest } from '../../stores/transportStatus.svelte';
import { takePinnedBackend } from '../../transport/backends';
import { TransportError, type TransportHello } from '../../transport/wsClient';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';

const mac = '11111111-1111-4111-8111-111111111111';
const gpu = '22222222-2222-4222-8222-222222222222';
const hello = (id: string): TransportHello => ({
  backendId: id, backendName: id, capabilities: ['commands.remote.v1'], protocolVersion: PROTOCOL_VERSION,
  serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
});

beforeEach(() => { resetBindingMocks(); resetStagedBackends(); resetToLocalPage(); __setTransportHelloForTest(hello(mac)); __setBackendStatusForTest('', { status: 'connected', nextAttemptAt: null }); });
afterEach(() => { cleanup(); __setTransportHelloForTest(null); resetToLocalPage(); });

it('says agent remote access is unavailable without terminal:operate permission and issues no RPCs', async () => {
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu) });
  await grantBackendScopes(gpu, ['threads:read']);
  const read = setBindingMock('ListAgentComputers', async () => []);
  const view = render(AgentComputersSection, { backend: gpu });
  expect(view.getByTestId('agent-computers-unavailable').textContent).toContain('Unavailable on this connection');
  expect(view.queryByRole('switch')).toBeNull();
  expect(read).not.toHaveBeenCalled();
});

it.each([{ source: '', destination: gpu, targetID: gpu }, { source: gpu, destination: '', targetID: mac }])('pairs $source with $destination and verifies both identities before enabling', async ({ source, destination, targetID }) => {
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu) });
  await grantBackendScopes(gpu, ['terminal:operate', 'access:admin']);
  setBindingMock('ListAgentComputers', async () => []);
  setBindingMock('MintDevicePairing', async () => { expect(takePinnedBackend()).toBe(destination); return { linkId: 'invite', url: 'private-invitation', expiresAtMs: Date.now() + 60_000 }; });
  setBindingMock('PairAgentComputer', async (url) => { expect(takePinnedBackend()).toBe(source); expect(url).toBe('private-invitation'); return { id: targetID, verificationNumber: '123456', name: 'GPU', endpoint: 'https://gpu' }; });
  setBindingMock('DevicePairingStatus', async () => { expect(takePinnedBackend()).toBe(destination); return { linkId: 'invite', state: 'redeemed', verificationNumber: '123456' }; });
  const confirm = setBindingMock('ConfirmDevicePairing', async () => { expect(takePinnedBackend()).toBe(destination); });
  const enable = setBindingMock('SetAgentComputerEnabled', async (id, enabled) => { expect(takePinnedBackend()).toBe(source); expect([id, enabled]).toEqual([targetID, true]); });
  const view = render(AgentComputersSection, { backend: source });
  await tick();
  const toggle = await view.findByRole('switch', { name: /^Agent remote access on / }) as HTMLButtonElement;
  expect(toggle.disabled).toBe(false);
  await fireEvent.click(toggle);
  await waitFor(() => expect(enable).toHaveBeenCalledOnce());
  expect(confirm).toHaveBeenCalledOnce();
});

it('refuses a mismatched pairing and cancels its invitation', async () => {
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu) });
  await grantBackendScopes(gpu, ['terminal:operate', 'access:admin']);
  setBindingMock('ListAgentComputers', async () => []);
  setBindingMock('MintDevicePairing', async () => ({ linkId: 'invite', url: 'private', expiresAtMs: Date.now() + 60_000 }));
  setBindingMock('PairAgentComputer', async () => ({ id: gpu, verificationNumber: '123456' }));
  setBindingMock('DevicePairingStatus', async () => ({ verificationNumber: '654321' }));
  const confirm = setBindingMock('ConfirmDevicePairing', async () => {});
  const enable = setBindingMock('SetAgentComputerEnabled', async () => {});
  const cancel = setBindingMock('CancelDevicePairing', async () => { expect(takePinnedBackend()).toBe(gpu); });
  const view = render(AgentComputersSection, { backend: '' });
  await tick();
  const toggle = await view.findByRole('switch', { name: 'Agent remote access on GPU' }) as HTMLButtonElement;
  expect(toggle.disabled).toBe(false);
  await fireEvent.click(toggle);
  await waitFor(() => expect(cancel).toHaveBeenCalledOnce());
  expect(confirm).not.toHaveBeenCalled(); expect(enable).not.toHaveBeenCalled();
  expect(view.getByRole('alert').textContent).toContain('could not be verified');
});

// A pairing whose access was lost by the time of the comparison says why and
// how to pair again, never that it could not be verified.
it.each([
  ['accessEnded', 'This computer was paired, and its access has since ended or expired. Choose Connect again to pair it again.'],
  ['deviceRemoved', 'This computer was paired, and its access was removed in Devices. Choose Restore or Forget on it in Devices, then choose Connect again.'],
])('says the pairing is %s and offers to connect again', async (state, text) => {
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu) });
  await grantBackendScopes(gpu, ['terminal:operate', 'access:admin']);
  setBindingMock('ListAgentComputers', async () => []);
  setBindingMock('MintDevicePairing', async () => ({ linkId: 'invite', url: 'private', expiresAtMs: Date.now() + 60_000 }));
  setBindingMock('PairAgentComputer', async () => ({ id: gpu, verificationNumber: '123456' }));
  setBindingMock('DevicePairingStatus', async () => ({ linkId: 'invite', state }));
  const confirm = setBindingMock('ConfirmDevicePairing', async () => {});
  const enable = setBindingMock('SetAgentComputerEnabled', async () => {});
  const cancel = setBindingMock('CancelDevicePairing', async () => {});
  const view = render(AgentComputersSection, { backend: '' });
  await tick();
  await fireEvent.click(await view.findByRole('switch', { name: 'Agent remote access on GPU' }));
  await waitFor(() => expect(cancel).toHaveBeenCalledOnce());
  expect(confirm).not.toHaveBeenCalled(); expect(enable).not.toHaveBeenCalled();
  expect(view.getByRole('alert').textContent).toContain(text);
  expect(view.getByRole('button', { name: 'Connect again' })).toBeTruthy();
});

it('keeps configuration writes on the settings computer', async () => {
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu) });
  await grantBackendScopes(gpu, ['terminal:operate', 'access:admin']);
  let enabled = false;
  setBindingMock('ListAgentComputers', async () => { expect(takePinnedBackend()).toBe(gpu); return [{ id: mac, name: 'Mac', enabled, projects: [] }]; });
  const write = setBindingMock('SetAgentComputerEnabled', async (id, next) => { expect(takePinnedBackend()).toBe(gpu); expect(id).toBe(mac); enabled = next; });
  const view = render(AgentComputersSection, { backend: gpu });
  const toggle = () => view.getByRole('switch', { name: 'Agent remote access on Mac' });
  await waitFor(() => expect(toggle()).toBeTruthy());
  await fireEvent.click(toggle());
  await waitFor(() => expect(write).toHaveBeenCalledOnce());
  await waitFor(() => expect(toggle().getAttribute('aria-checked')).toBe('true'));
});

it('offers explicit repair for an incomplete pairing without duplicating the computer in the add selector', async () => {
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu) });
  await grantBackendScopes(gpu, ['terminal:operate', 'access:admin']);
  setBindingMock('ListAgentComputers', async () => [{ id: gpu, name: 'GPU', enabled: false, projects: [] }]);
  setBindingMock('SetAgentComputerEnabled', async () => { throw new Error('Pairing needs confirmation'); });
  const mint = setBindingMock('MintDevicePairing', async () => { throw new Error('destination is offline'); });
  const view = render(AgentComputersSection, { backend: '' });
  await waitFor(() => expect(view.getByRole('switch', { name: 'Agent remote access on GPU' })).toBeTruthy());
  // The paired computer is one row: its switch, never a second offer to pair it.
  expect(view.getAllByRole('switch', { name: 'Agent remote access on GPU' })).toHaveLength(1);
  await fireEvent.click(view.getByRole('switch', { name: 'Agent remote access on GPU' }));
  await waitFor(() => expect(view.getByRole('button', { name: 'Connect again' })).toBeTruthy());
  await fireEvent.click(view.getByRole('button', { name: 'Connect again' }));
  await waitFor(() => expect(mint).toHaveBeenCalledOnce());
  await waitFor(() => expect(view.getByRole('alert').textContent).toContain('destination is offline'));
  expect(view.getByRole('button', { name: 'Connect again' })).toBeTruthy();
});

// The operator approved the same invitation in the destination's Devices
// view after this comparison matched: the connection is enabled, and the
// approved invitation is neither repaired nor canceled.
it('enables the connection when the destination already allowed the invitation it compared', async () => {
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu) });
  await grantBackendScopes(gpu, ['terminal:operate', 'access:admin']);
  setBindingMock('ListAgentComputers', async () => []);
  setBindingMock('MintDevicePairing', async () => ({ linkId: 'invite', url: 'private', expiresAtMs: Date.now() + 60_000 }));
  setBindingMock('PairAgentComputer', async () => ({ id: gpu, verificationNumber: '123456', name: 'GPU', endpoint: 'https://gpu' }));
  setBindingMock('DevicePairingStatus', async () => ({ linkId: 'invite', state: 'redeemed', verificationNumber: '123456' }));
  setBindingMock('ConfirmDevicePairing', async () => { throw new TransportError('pairing_already_allowed', 'this device is already allowed'); });
  const enable = setBindingMock('SetAgentComputerEnabled', async () => {});
  const cancel = setBindingMock('CancelDevicePairing', async () => {});
  const view = render(AgentComputersSection, { backend: '' });
  await tick();
  await fireEvent.click(await view.findByRole('switch', { name: 'Agent remote access on GPU' }));
  await waitFor(() => expect(enable).toHaveBeenCalledExactlyOnceWith(gpu, true));
  expect(cancel).not.toHaveBeenCalled();
  expect(view.queryByRole('alert')).toBeNull();
  expect(view.queryByRole('button', { name: 'Connect again' })).toBeNull();
});

it('reloads rather than offering a second pairing when enabling fails after the pairing was confirmed', async () => {
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu) });
  await grantBackendScopes(gpu, ['terminal:operate', 'access:admin']);
  let paired = false;
  const list = setBindingMock('ListAgentComputers', async () => (paired ? [{ id: gpu, name: 'GPU', enabled: false, projects: [] }] : []));
  const mint = setBindingMock('MintDevicePairing', async () => ({ linkId: 'invite', url: 'private', expiresAtMs: Date.now() + 60_000 }));
  setBindingMock('PairAgentComputer', async () => ({ id: gpu, verificationNumber: '123456', name: 'GPU', endpoint: 'https://gpu' }));
  setBindingMock('DevicePairingStatus', async () => ({ linkId: 'invite', state: 'redeemed', verificationNumber: '123456' }));
  setBindingMock('ConfirmDevicePairing', async () => { paired = true; });
  setBindingMock('SetAgentComputerEnabled', async () => { throw new Error('the computer is busy'); });
  const cancel = setBindingMock('CancelDevicePairing', async () => {});
  const view = render(AgentComputersSection, { backend: '' });
  await tick();
  await fireEvent.click(await view.findByRole('switch', { name: 'Agent remote access on GPU' }));
  await waitFor(() => expect(view.getByRole('alert').textContent).toContain('the computer is busy'));
  // The pairing stands on the backend: its row appears with the toggle as
  // the retry, and nothing offers to pair it again.
  await waitFor(() => expect(view.getByRole('switch', { name: 'Agent remote access on GPU' }).getAttribute('aria-checked')).toBe('false'));
  expect(view.getAllByRole('switch', { name: 'Agent remote access on GPU' })).toHaveLength(1);
  expect(view.queryByRole('button', { name: 'Connect again' })).toBeNull();
  expect(list).toHaveBeenCalledTimes(2);
  expect(mint).toHaveBeenCalledOnce();
  expect(cancel).not.toHaveBeenCalled();
  emitWailsEvent('agent-computers:changed', {});
  await waitFor(() => expect(list).toHaveBeenCalledTimes(3));
  await tick();
  expect(view.getByRole('alert').textContent).toContain('the computer is busy');
});

it('says where to connect a computer when there is none to turn on', async () => {
  setBindingMock('ListAgentComputers', async () => []);
  const view = render(AgentComputersSection, { backend: '' });
  expect((await view.findByTestId('agent-computers-empty')).textContent).toContain('Connect another computer');
  expect(view.queryByRole('switch')).toBeNull();
});

// An attached computer this window cannot pair right now is listed with
// the reason, its switch off and inert, rather than missing from the list.
it.each([
  ['offline', 'reconnecting' as const, ['terminal:operate', 'access:admin'], 'Offline'],
  ['without full access', 'connected' as const, ['terminal:operate'], 'does not have full access to GPU'],
])('lists a computer it cannot pair %s, switched off and saying why', async (_case, status, scopes, note) => {
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu), status });
  await grantBackendScopes(gpu, scopes as Parameters<typeof grantBackendScopes>[1]);
  setBindingMock('ListAgentComputers', async () => []);
  const mint = setBindingMock('MintDevicePairing', async () => { throw new Error('must not pair'); });
  const view = render(AgentComputersSection, { backend: '' });
  const toggle = await view.findByRole('switch', { name: 'Agent remote access on GPU' }) as HTMLButtonElement;
  expect(toggle.disabled).toBe(true);
  expect(toggle.closest('li')?.textContent).toContain(note);
  await fireEvent.click(toggle);
  expect(mint).not.toHaveBeenCalled();
});

it('only enables a paired computer explicitly and allows disabling it again', async () => {
  let enabled = false;
  setBindingMock('ListAgentComputers', async () => [{ id: gpu, name: 'GPU', enabled, projects: [] }]);
  const save = setBindingMock('SetAgentComputerEnabled', async (_id, next) => { enabled = next; });
  const view = render(AgentComputersSection, { backend: '' });
  const toggle = () => view.getByRole('switch', { name: 'Agent remote access on GPU' });
  await waitFor(() => expect(toggle().getAttribute('aria-checked')).toBe('false'));
  expect(save).not.toHaveBeenCalled();
  await fireEvent.click(toggle());
  await waitFor(() => expect(toggle().getAttribute('aria-checked')).toBe('true'));
  expect(save).toHaveBeenLastCalledWith(gpu, true);
  await fireEvent.click(toggle());
  await waitFor(() => expect(toggle().getAttribute('aria-checked')).toBe('false'));
  expect(save).toHaveBeenLastCalledWith(gpu, false);
});

// Before the list answers, a computer already paired would read as one to
// pair, and turning it on would mint a second pairing.
it('offers no computer to pair until the list has answered', async () => {
  stageBackend({ id: gpu, backendId: gpu, name: 'GPU', hello: hello(gpu) });
  await grantBackendScopes(gpu, ['terminal:operate', 'access:admin']);
  let answer!: (rows: unknown[]) => void;
  setBindingMock('ListAgentComputers', () => new Promise((resolve) => { answer = resolve; }));
  const view = render(AgentComputersSection, { backend: '' });
  await waitFor(() => expect(answer).toBeTypeOf('function'));
  expect(view.queryByRole('switch')).toBeNull();
  answer([{ id: gpu, name: 'GPU', enabled: true, projects: [] }]);
  await waitFor(() => expect(view.getByRole('switch', { name: 'Agent remote access on GPU' }).getAttribute('aria-checked')).toBe('true'));
  expect(view.getAllByRole('switch')).toHaveLength(1);
});

// A paired computer offline since this window started has sent no hello, and
// its registry key is not its identity. It is still the row it was paired
// as, said offline, never listed a second time as one to pair.
it('lists an offline paired computer once, as its paired row, saying it is offline', async () => {
  stageBackend({ id: 'gpu-key', backendId: gpu, name: 'GPU', hello: null, status: 'reconnecting' });
  await grantBackendScopes('gpu-key', ['terminal:operate', 'access:admin']);
  setBindingMock('ListAgentComputers', async () => [{ id: gpu, name: 'GPU', enabled: true, projects: [] }]);
  const view = render(AgentComputersSection, { backend: '' });
  await waitFor(() => expect(view.getAllByRole('switch')).toHaveLength(1));
  const toggle = view.getByRole('switch', { name: 'Agent remote access on GPU' });
  expect(toggle.getAttribute('aria-checked')).toBe('true');
  expect(toggle.closest('li')?.textContent).toContain('Offline. The setting applies when it reconnects.');
});
