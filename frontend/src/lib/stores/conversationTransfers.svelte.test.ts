import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { emitWailsEvent } from '../../test/mocks/wailsio-runtime';
import { grantBackendScopes, resetToLocalPage, revokeBackendScopes } from '../../test/helpers/scopes';
import { resetStagedBackends, stageBackend, REMOTE_BACKEND_UUID } from '../../test/helpers/backends';
import { makeThread } from '../../test/helpers/chat';
import { noteProject, noteThread } from '../transport/entityIndex';
import { setBackendIdentityFromBootstrap } from '../transport/backendIdentity';
import { takePinnedBackend } from '../transport/backends';
import type { TransportHello } from '../transport/wsClient';
import { DisconnectedError, TransportError } from '../transport/wsClient';
import { stageNoRemoteBuild } from '../../test/helpers/buildVariant';
import { refreshSidebarProjections } from './eventsThreadRows';
import {
  cancelConversationTransfer,
  canOfferConversationTransfer, computerTransfers, initConversationTransfers, openConversationTransfer, pendingConversationTransfer,
  recoverConversationTransfer, refreshComputerTransfers,
  submitConversationTransfer, type ConversationTransfer,
} from './conversationTransfers.svelte';
import { methodNotFound } from '../../test/helpers/olderComputer';

vi.mock('./eventsThreadRows', () => ({ refreshSidebarProjections: vi.fn() }));
const SOURCE = '11111111-2222-4333-8444-555555555555';
const hello = (id: string) => ({ protocolVersion: PROTOCOL_VERSION, backendId: id, capabilities: ['conversation.transfer.v1'], backendName: '', serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0 }) as TransportHello;
const thread = makeThread({ id: 'conversation', projectId: 'project-source' });
const row = (patch: Partial<ConversationTransfer> = {}): ConversationTransfer => ({ id: 'op-1', threadId: thread.id, targetThreadId: 'copy-id', peerBackendId: REMOTE_BACKEND_UUID, kind: 'copy', direction: 'outgoing', phase: 'preparing', needsDestination: true, ownershipEpoch: 0, createdAt: 1, updatedAt: 1, ...patch });
const tick = () => new Promise<void>((resolve) => setTimeout(resolve, 0));
let stop = () => {};

beforeEach(async () => {
  resetToLocalPage();
  stageBackend({ id: 'tower', backendId: SOURCE, hello: hello(SOURCE) });
  stageBackend({ hello: hello(REMOTE_BACKEND_UUID) });
  setBackendIdentityFromBootstrap(SOURCE, 'generation-a', 'Tower', 'tower');
  setBackendIdentityFromBootstrap(REMOTE_BACKEND_UUID, 'generation-b', 'Laptop', 'laptop');
  for (const backend of ['tower', 'laptop']) await grantBackendScopes(backend, ['threads:read', 'threads:operate', 'git:operate']);
  noteThread(thread.id, 'tower', 0); noteProject('project-source', 'tower'); noteProject('project-target', 'laptop');
  setBindingMock('GetThreadTransfers', async () => { takePinnedBackend(); return []; });
  // Opening the dialog asks the source for the conversation's recurring jobs
  // and standing agent: none (app_thread_transfer_status.go,
  // app_standing_agents.go).
  setBindingMock('ListThreadRecurringJobs', async () => { takePinnedBackend(); return []; });
  setBindingMock('GetStandingAgent', async () => { takePinnedBackend(); return null; });
});
afterEach(() => {
  stop(); stop = () => {}; resetStagedBackends();
  for (const backend of ['tower', 'laptop']) revokeBackendScopes(backend);
  resetToLocalPage();
});

function setupBindings() {
  const calls: string[] = [];
  const begin = setBindingMock('BeginThreadTransfer', async (threadId: string, operationId: string, destinationBackendId: string, kind: string, includeWorkspace: boolean) => {
    calls.push(`begin:${takePinnedBackend()}`);
    return { operationId, sourceBackendId: SOURCE, destinationBackendId, kind, includeWorkspace, sourceThreadId: threadId, targetThreadId: 'copy-id', provider: 'claude', runtimeMode: 'full', ownershipEpoch: 0, activationHash: 'hash' };
  });
  setBindingMock('BindThreadTransferDestination', async () => {
    calls.push(`bind:${takePinnedBackend()}`);
    return row({ id: pendingConversationTransfer()!.operationID, needsDestination: false });
  });
  return { calls, begin };
}

it('retries a lost offer with the same operation, copy mode and captured hosts', async () => {
  let lost = true;
  const { calls, begin } = setupBindings();
  setBindingMock('CreateThreadTransferOffer', async () => {
    calls.push(`offer:${takePinnedBackend()}`);
    if (lost) { lost = false; throw new Error('Connection lost'); }
    return { grant: 'private-grant' };
  });
  openConversationTransfer(thread);
  const operation = pendingConversationTransfer()!.operationID;
  await submitConversationTransfer('laptop', 'project-target', 'copy', true);
  expect(pendingConversationTransfer()?.error).toContain('Connection lost');
  await submitConversationTransfer('laptop', 'project-target', 'copy', true);
  expect(begin).toHaveBeenCalledTimes(1);
  expect(calls).toEqual(['begin:tower', 'offer:laptop', 'offer:laptop', 'bind:tower']);
  expect(computerTransfers('tower').rows[0].id).toBe(operation);
  expect(JSON.stringify(pendingConversationTransfer())).not.toContain('private-grant');
});

it('recovers the accepted project after the frontend lost setup state', async () => {
  setBindingMock('GetThreadTransferIntent', async () => ({ destinationBackendId: REMOTE_BACKEND_UUID, kind: 'copy', includeWorkspace: false }));
  setBindingMock('GetThreadTransferDestinationProject', async () => 'project-target');
  await recoverConversationTransfer('tower', row(), thread);
  expect(pendingConversationTransfer()).toMatchObject({ operationID: 'op-1', kind: 'copy', includeWorkspace: false, destination: 'laptop', projectID: 'project-target', submitted: true });
});

it.each([
  ['merges events arriving during a status read without losing other recovered operations',
    row({ phase: 'complete', needsDestination: false, updatedAt: 3 }), [row(), row({ id: 'other-operation' })], 'complete'],
  ['keeps the status read over an older event that arrived during it',
    row({ phase: 'preparing', updatedAt: 2 }), [row({ phase: 'sending', updatedAt: 4 })], 'sending'],
])('%s', async (_name, frame, answer, phase) => {
  stop = initConversationTransfers(); await tick();
  let resolve!: (rows: ConversationTransfer[]) => void;
  setBindingMock('GetThreadTransfers', () => new Promise<ConversationTransfer[]>((done) => { resolve = done; }));
  const read = refreshComputerTransfers('tower');
  emitWailsEvent('thread:transfer', frame, SOURCE);
  resolve(answer); await read;
  expect(computerTransfers('tower').rows).toHaveLength(answer.length);
  expect(computerTransfers('tower').rows.find((value) => value.id === 'op-1')?.phase).toBe(phase);
});

// The transport writes events queued for this connection ahead of a reply,
// so the transfer's next phase, written in the same millisecond, can land
// before the Bind answer that predates it.
it('keeps a phase that arrived before the Bind reply in the same millisecond', async () => {
  stop = initConversationTransfers(); await tick(); setupBindings();
  setBindingMock('CreateThreadTransferOffer', async () => ({}));
  setBindingMock('BindThreadTransferDestination', async () => {
    takePinnedBackend();
    const id = pendingConversationTransfer()!.operationID;
    emitWailsEvent('thread:transfer', row({ id, needsDestination: false, phase: 'sending', updatedAt: 5 }), SOURCE);
    return row({ id, needsDestination: false, phase: 'preparing', updatedAt: 5 });
  });
  openConversationTransfer(thread);
  await submitConversationTransfer('laptop', 'project-target', 'copy', true);
  expect(computerTransfers('tower').rows[0]?.phase).toBe('sending');
});

it('applies a phase that follows the Bind reply', async () => {
  stop = initConversationTransfers(); await tick(); setupBindings();
  setBindingMock('CreateThreadTransferOffer', async () => ({}));
  openConversationTransfer(thread);
  const id = pendingConversationTransfer()!.operationID;
  await submitConversationTransfer('laptop', 'project-target', 'copy', true);
  expect(computerTransfers('tower').rows[0]?.phase).toBe('preparing');
  emitWailsEvent('thread:transfer', row({ id, needsDestination: false, phase: 'sending', updatedAt: 1 }), SOURCE);
  expect(computerTransfers('tower').rows[0]?.phase).toBe('sending');
});

const busy = (count: number) => Array.from({ length: count }, (_, index) => row({ id: `busy-${index}`, updatedAt: 100 + index }));

it('does not resurrect an evicted transfer from an older frame', async () => {
  stop = initConversationTransfers(); await tick();
  const reads = setBindingMock('GetThreadTransfers', async () => { takePinnedBackend(); return busy(100); });
  for (const value of busy(100)) emitWailsEvent('thread:transfer', value, SOURCE);
  vi.mocked(refreshSidebarProjections).mockClear();
  emitWailsEvent('thread:transfer', row({ phase: 'complete', updatedAt: 300 }), SOURCE); await tick();
  expect(refreshSidebarProjections).toHaveBeenCalledTimes(1);
  emitWailsEvent('thread:transfer', row({ phase: 'committed', updatedAt: 299 }), SOURCE); await tick();
  expect(reads).toHaveBeenCalledTimes(2);
  expect(computerTransfers('tower').rows).toHaveLength(100);
  expect(computerTransfers('tower').rows.find((value) => value.id === 'op-1')).toBeUndefined();
});

it('shows a new transfer that reaches a full list', async () => {
  stop = initConversationTransfers(); await tick();
  setBindingMock('GetThreadTransfers', async () => { takePinnedBackend(); return [row({ phase: 'sending', updatedAt: 300 }), ...busy(99)]; });
  for (const value of busy(100)) emitWailsEvent('thread:transfer', value, SOURCE);
  emitWailsEvent('thread:transfer', row({ phase: 'preparing', updatedAt: 299 }), SOURCE); await tick();
  expect(computerTransfers('tower').rows[0]).toMatchObject({ id: 'op-1', phase: 'sending' });
});

it('allows another copy once the previous operation completed', async () => {
  stop = initConversationTransfers(); await tick(); setupBindings();
  setBindingMock('CreateThreadTransferOffer', async () => ({}));
  openConversationTransfer(thread);
  const first = pendingConversationTransfer()!.operationID;
  await submitConversationTransfer('laptop', 'project-target', 'copy', true);
  emitWailsEvent('thread:transfer', row({ id: first, phase: 'complete', updatedAt: 3 }), SOURCE);
  openConversationTransfer(thread);
  expect(pendingConversationTransfer()?.operationID).not.toBe(first);
});

it('ignores transfer events from an unknown or forgotten computer', async () => {
  stop = initConversationTransfers(); await tick();
  emitWailsEvent('thread:transfer', row(), '99999999-2222-4333-8444-555555555555');
  expect(computerTransfers('').rows).toEqual([]);
  expect(computerTransfers('tower').rows).toEqual([]);
});

it('unlocks choices after a definitive first Begin refusal but preserves an uncertain request', async () => {
  setBindingMock('BeginThreadTransfer', async () => { takePinnedBackend(); throw new TransportError('method_error', 'Let the current turn finish'); });
  openConversationTransfer(thread);
  await submitConversationTransfer('laptop', 'project-target', 'copy', true);
  expect(pendingConversationTransfer()).toMatchObject({ submitted: false, error: 'Let the current turn finish.' });
  setBindingMock('BeginThreadTransfer', async () => { takePinnedBackend(); throw new Error('Connection lost'); });
  await submitConversationTransfer('laptop', 'project-target', 'move', false);
  expect(pendingConversationTransfer()).toMatchObject({ submitted: true, kind: 'move', includeWorkspace: false });
});

it('finishes a recovered draft reservation without starting an ordinary conversation copy', async () => {
  const { begin } = setupBindings();
  const intent = { operationId: 'op-1', sourceBackendId: SOURCE, destinationBackendId: REMOTE_BACKEND_UUID, kind: 'copy', includeWorkspace: false, sourceThreadId: thread.id, targetThreadId: 'copy-id', provider: 'claude', runtimeMode: 'full', ownershipEpoch: 0, activationHash: 'hash' };
  setBindingMock('GetThreadTransferIntent', async () => intent);
  setBindingMock('GetThreadTransferDestinationProject', async () => '');
  const offer = setBindingMock('CreateThreadTransferOffer', async () => { takePinnedBackend(); return {}; });
  await recoverConversationTransfer('tower', row(), thread);
  await submitConversationTransfer('laptop', 'project-target', 'move', true);
  expect(offer).not.toHaveBeenCalled();
  await submitConversationTransfer('laptop', 'project-target', 'copy', false);
  expect(begin).not.toHaveBeenCalled();
  expect(offer).toHaveBeenCalledWith(intent, 'project-target', '', '');
  expect(pendingConversationTransfer()?.error).toBe('');
});

it('surfaces server-refused destination discard to the caller while source cancel completes', async () => {
  stop = initConversationTransfers(); await tick();
  const discardError = new TransportError('method_error', 'offer not found');
  setBindingMock('DiscardUnpreparedThreadTransfer', async () => {
    takePinnedBackend();
    throw discardError;
  });
  const cancel = setBindingMock('CancelThreadTransfer', async () => { takePinnedBackend(); });
  await expect(cancelConversationTransfer('tower', row({ direction: 'outgoing' }))).rejects.toBe(discardError);
  expect(cancel).toHaveBeenCalledTimes(1);
});

it('surfaces scope-refused destination discard to the caller while source cancel completes', async () => {
  stop = initConversationTransfers(); await tick();
  const discardError = new TransportError('scope_required', 'threads:operate required');
  setBindingMock('DiscardUnpreparedThreadTransfer', async () => {
    takePinnedBackend();
    throw discardError;
  });
  const cancel = setBindingMock('CancelThreadTransfer', async () => { takePinnedBackend(); });
  await expect(cancelConversationTransfer('tower', row({ direction: 'outgoing' }))).rejects.toBe(discardError);
  expect(cancel).toHaveBeenCalledTimes(1);
});

it('silences disconnected destination discard and still cancels the source', async () => {
  stop = initConversationTransfers(); await tick();
  setBindingMock('DiscardUnpreparedThreadTransfer', async () => {
    takePinnedBackend();
    throw new DisconnectedError('gone');
  });
  const cancel = setBindingMock('CancelThreadTransfer', async () => { takePinnedBackend(); });
  await cancelConversationTransfer('tower', row({ direction: 'outgoing' }));
  expect(cancel).toHaveBeenCalledTimes(1);
});

it('silences not_found destination discard and still cancels the source', async () => {
  stop = initConversationTransfers(); await tick();
  setBindingMock('DiscardUnpreparedThreadTransfer', async () => {
    takePinnedBackend();
    throw new TransportError('not_found', 'no such transfer');
  });
  const cancel = setBindingMock('CancelThreadTransfer', async () => { takePinnedBackend(); });
  await cancelConversationTransfer('tower', row({ direction: 'outgoing' }));
  expect(cancel).toHaveBeenCalledTimes(1);
});

it('silences transfer_conflict destination discard and still cancels the source', async () => {
  stop = initConversationTransfers(); await tick();
  setBindingMock('DiscardUnpreparedThreadTransfer', async () => {
    takePinnedBackend();
    throw new TransportError('transfer_conflict', 'already prepared');
  });
  const cancel = setBindingMock('CancelThreadTransfer', async () => { takePinnedBackend(); });
  await cancelConversationTransfer('tower', row({ direction: 'outgoing' }));
  expect(cancel).toHaveBeenCalledTimes(1);
});

it('offers and opens no transfer in a build without remote access', () => {
  expect(canOfferConversationTransfer(thread)).toBe(true);
  stageNoRemoteBuild();
  expect(canOfferConversationTransfer(thread)).toBe(false);
  openConversationTransfer(thread);
  expect(pendingConversationTransfer()).toBeNull();
});

it('names the source session\'s recurring jobs when the dialog opens', async () => {
  const list = setBindingMock('ListThreadRecurringJobs', async (threadId: string) => {
    expect(takePinnedBackend()).toBe('tower');
    return threadId === thread.id ? [{ id: '6ae146b0', cron: '*/5 * * * *' }] : [];
  });
  openConversationTransfer(thread);
  await tick();
  expect(list).toHaveBeenCalledTimes(1);
  expect(pendingConversationTransfer()?.recurringJobs).toEqual([{ id: '6ae146b0', cron: '*/5 * * * *' }]);
});

it('asks the source whether the conversation is a standing agent when the dialog opens', async () => {
  const get = setBindingMock('GetStandingAgent', async (threadId: string) => {
    expect(takePinnedBackend()).toBe('tower');
    return threadId === thread.id ? { threadId, home: '/agents/conversation', promotedAt: 1 } : null;
  });
  openConversationTransfer(thread);
  await tick();
  expect(get).toHaveBeenCalledTimes(1);
  expect(pendingConversationTransfer()?.standingAgent).toBe(true);

  setBindingMock('GetStandingAgent', async () => { takePinnedBackend(); return null; });
  openConversationTransfer(makeThread({ id: 'ordinary', projectId: 'project-source' }));
  await tick();
  expect(pendingConversationTransfer()?.standingAgent).toBe(false);
});

it.each([
  ['reports a failed recurring-job check and stays quiet for a source without the method', 'ListThreadRecurringJobs', 'recurringJobs', []],
  ['reports a failed standing-agent check and stays quiet for a source without the method', 'GetStandingAgent', 'standingAgent', false],
] as const)('%s', async (_name, binding, field, quiet) => {
  setBindingMock(binding, async () => { throw new Error('Database is locked'); });
  openConversationTransfer(thread);
  await tick();
  expect(pendingConversationTransfer()?.[`${field}Error`]).toContain('Database is locked');

  setBindingMock(binding, async () => { throw methodNotFound(); });
  openConversationTransfer(thread);
  await tick();
  expect(pendingConversationTransfer()?.[field]).toEqual(quiet);
  expect(pendingConversationTransfer()?.[`${field}Error`]).toBeUndefined();
});
