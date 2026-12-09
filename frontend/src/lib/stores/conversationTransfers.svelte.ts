// Conversation handoffs belong to the hosts. This module holds only the
// bounded status projection and the currently edited frontend dialog.
import {
  BeginThreadTransfer, BindThreadTransferDestination, CreateThreadTransferOffer,
  GetThreadTransfers, GetThreadTransferIntent, RetryThreadTransfer,
  CancelThreadTransfer, DiscardUnpreparedThreadTransfer,
  GetThreadTransferDestinationProject, GetThread, GetStandingAgent, ListThreadRecurringJobs,
} from './bindings';
import type { Thread } from '../types/models';
import { providerHasFeature } from '../providers/catalog';
import { type BackendKey } from '../transport/backendKey';
import { getBackendIdentity } from '../transport/backendIdentity';
import { backendById, withBackendTarget, attachedBackends } from '../transport/backends';

import { DisconnectedError, TransportError } from '../transport/wsClient';
import { backendReachable, threadMachine, getAttachedBackends } from './attachedBackends.svelte';
import { getTransportHelloFor, onBackendHelloChange } from './transportStatus.svelte';
import { hasScope } from '../transport/scopes';
import { remoteAccessAvailable } from '../transport/buildVariant';
import { projectBackend } from '../transport/entityIndex';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import { wailsEventOn } from './wailsEvents';
import { userFacingError } from '../utils/userFacingError';
import { refreshSidebarProjections } from './eventsThreadRows';
import { randomId } from '../utils/randomId';
import { createSnapshotStream } from './snapshotStream';
import { createStore } from '../utils/store.svelte';

export type ConversationTransfer = Awaited<ReturnType<typeof GetThreadTransfers>>[number];
type TransferIntent = Awaited<ReturnType<typeof BeginThreadTransfer>>;
export type RecurringJob = Awaited<ReturnType<typeof ListThreadRecurringJobs>>[number];
export type TransferKind = 'move' | 'copy';
export interface TransferRequest {
  operationID: string;
  thread: Thread;
  source: BackendKey;
  open: boolean;
  submitted: boolean;
  submitting: boolean;
  error: string;
  destination?: BackendKey;
  projectID?: string;
  kind?: TransferKind;
  includeWorkspace?: boolean;
  intent?: TransferIntent;
  /** Recurring jobs the source session holds; the transfer ends them. */
  recurringJobs?: RecurringJob[];
  recurringJobsError?: string;
  /** Whether the source thread is a standing agent, once the source answered. */
  standingAgent?: boolean;
  standingAgentError?: string;
}

interface ComputerTransfers { rows: readonly ConversationTransfer[]; error: string }
const EMPTY: ComputerTransfers = Object.freeze({ rows: [], error: '' });
const store = createStore();
const computers = createKeyedSignalRegistry<ComputerTransfers>(EMPTY);
const revisions = store.collection(new Map<BackendKey, number>());
const pending = store.raw<TransferRequest | null>(() => null);

// A computer's transfer rows arrive as `thread:transfer` frames and as the
// answers of Bind and the status read, and the transport writes frames
// queued for this connection ahead of a reply. A call holds its computer's
// frames and they fold over its answer, newest `updatedAt` winning and a
// frame winning a tie, since it can only be the same write or a later one.
const transferFrames = createSnapshotStream<ConversationTransfer>({
  name: 'conversationTransfers',
  applyFrame: (backend, row) => receiveTransfer(backend, row),
});
store.onReset(() => { computers.reset(); transferFrames.reset(); });

export function supportsConversationTransfer(backend: BackendKey): boolean {
  return getTransportHelloFor(backend)?.capabilities.includes('conversation.transfer.v1') ?? false;
}
export function computerTransfers(backend: BackendKey): ComputerTransfers { return computers.get(backend); }
export function pendingConversationTransfer(): TransferRequest | null { return pending.current; }
export function openConversationTransfer(thread: Thread, destination?: BackendKey): void {
  // A transfer needs another computer, which a build without remote access cannot reach.
  if (!remoteAccessAvailable()) return;
  const current = pending.current;
  if (current?.thread.id === thread.id && current.submitted) {
    const previous = computers.get(current.source).rows.find((row) => row.id === current.operationID);
    if (!previous || !terminal(previous)) { pending.current = { ...current, open: true }; return; }
  }
  const request: TransferRequest = { operationID: randomId(), thread, source: threadMachine(thread.id, thread.projectId), destination, open: true, submitted: false, submitting: false, error: '' };
  pending.current = request;
  void loadRecurringJobs(request);
  void loadStandingAgent(request);
}
// A transfer stops the source session, so the recurring jobs it holds end
// rather than holding the transfer. The dialog names them before the user
// commits.
async function loadRecurringJobs(request: TransferRequest): Promise<void> {
  try {
    const recurringJobs = await withBackendTarget(request.source, () => ListThreadRecurringJobs(request.thread.id));
    patchRequest(request.operationID, { recurringJobs });
  } catch (error) {
    patchRequest(request.operationID, { recurringJobsError: userFacingError(error) });
  }
}
// A standing agent's home and schedules belong to its computer, so the
// dialog says what a transfer leaves behind before the user commits.
async function loadStandingAgent(request: TransferRequest): Promise<void> {
  try {
    const agent = await withBackendTarget(request.source, () => GetStandingAgent(request.thread.id));
    patchRequest(request.operationID, { standingAgent: agent !== null });
  } catch (error) {
    patchRequest(request.operationID, { standingAgentError: userFacingError(error) });
  }
}
export function canOfferConversationTransfer(thread: Thread): boolean {
  if (!remoteAccessAvailable()) return false;
  const source = threadMachine(thread.id, thread.projectId);
  return providerHasFeature(thread.provider, 'transfer') && !thread.mode?.startsWith('workflow') &&
    supportsConversationTransfer(source) && getAttachedBackends().some((entry) => entry.id !== source && supportsConversationTransfer(entry.id));
}
export function closeConversationTransfer(): void {
  if (pending.current) pending.current = { ...pending.current, open: false };
}
function patchRequest(id: string, patch: Partial<TransferRequest>): void {
  if (pending.current?.operationID === id) pending.current = { ...pending.current, ...patch };
}

export async function submitConversationTransfer(destination: BackendKey, projectID: string, kind: TransferKind, includeWorkspace: boolean): Promise<void> {
  const request = pending.current;
  if (!request || request.submitting) return;
  if (request.intent && (request.destination !== destination || request.intent.kind !== kind || request.intent.includeWorkspace !== includeWorkspace)) {
    patchRequest(request.operationID, { error: 'Finish or cancel the reserved transfer before changing its destination or mode.' }); return;
  }
  if (!hasScope('threads:operate', request.source) || !hasScope('threads:operate', destination) || (includeWorkspace && !hasScope('git:operate', destination))) {
    patchRequest(request.operationID, { error: 'Transfer access is needed on both computers, and Git access on the destination when including workspace changes.' }); return;
  }
  if (request.submitted && (request.destination !== destination || request.projectID !== projectID || request.kind !== kind || request.includeWorkspace !== includeWorkspace)) return;
  if (!supportsConversationTransfer(request.source) || !supportsConversationTransfer(destination)) {
    patchRequest(request.operationID, { error: 'Update both computers to use conversation transfers.' }); return;
  }
  if (!backendReachable(request.source) || !backendReachable(destination)) {
    patchRequest(request.operationID, { error: 'Connect both computers to start this transfer.' }); return;
  }
  if (projectBackend(projectID) !== destination || destination === request.source) {
    patchRequest(request.operationID, { error: 'Choose a project on another computer.' }); return;
  }
  const destinationID = getBackendIdentity(destination).backendId;
  const sourceID = getBackendIdentity(request.source).backendId;
  if (!destinationID || !sourceID) { patchRequest(request.operationID, { error: 'Waiting for the computers to identify themselves.' }); return; }
  patchRequest(request.operationID, { submitted: true, submitting: true, destination, projectID, kind, includeWorkspace, error: '' });
  let began = false;
  try {
    const intent = request.intent ?? await withBackendTarget(request.source, () => BeginThreadTransfer(request.thread.id, request.operationID, destinationID, kind, includeWorkspace));
    began = true;
    if (intent.sourceBackendId !== sourceID || intent.destinationBackendId !== destinationID) throw new Error('A computer changed identity during transfer setup. Reconnect before retrying.');
    patchRequest(request.operationID, { intent });
    // The offer exists only in this call and in host-private recovery state.
    // Never place its grant in localStorage, diagnostic logs, or UI state.
    const offer = await withBackendTarget(destination, () => CreateThreadTransferOffer(intent, projectID, '', ''));
    await transferFrames.claim(
      request.source,
      () => withBackendTarget(request.source, () => BindThreadTransferDestination(request.thread.id, offer)),
      (row) => receiveTransfer(request.source, row),
    );
    void refreshComputerTransfers(destination);
  } catch (error) {
    // Begin returns an application refusal only before reserving this ID.
    // A first-attempt refusal may reopen the choices; a disconnect, internal
    // error or any retry remains uncertain and must keep the captured request.
    const declined = !request.submitted && !began && error instanceof TransportError &&
      ['method_error', 'bad_params', 'method_not_found', 'scope_required', 'auth_failed', 'thread_moved', 'thread_transfer_pending'].includes(error.code);
    patchRequest(request.operationID, { error: userFacingError(error), ...(declined ? { submitted: false } : {}) });
    void refreshComputerTransfers(request.source);
    void refreshComputerTransfers(destination);
  } finally { patchRequest(request.operationID, { submitting: false }); }
}

export async function recoverConversationTransfer(source: BackendKey, row: ConversationTransfer, thread?: Thread): Promise<void> {
  thread ??= await withBackendTarget(source, () => GetThread(row.threadId)) as Thread;
  const intent = await withBackendTarget(source, () => GetThreadTransferIntent(row.threadId, row.id));
  const destination = attachedBackends().find((entry) => entry.backendId === intent.destinationBackendId)?.id;
  if (!destination || !backendReachable(destination)) throw new Error('Reconnect the destination computer to finish setup.');
  const projectID = await withBackendTarget(destination, () => GetThreadTransferDestinationProject(row.id));
  pending.current = { operationID: row.id, thread, source, destination, projectID: projectID || undefined, kind: intent.kind as TransferKind, includeWorkspace: intent.includeWorkspace, intent, open: true, submitted: Boolean(projectID), submitting: false, error: '' };
}

export async function retryConversationTransfer(backend: BackendKey, row: ConversationTransfer): Promise<void> {
  await withBackendTarget(backend, () => RetryThreadTransfer(row.id));
  await refreshComputerTransfers(backend);
}
export async function cancelConversationTransfer(backend: BackendKey, row: ConversationTransfer): Promise<void> {
  let destinationDiscardError: unknown;
  if (row.direction === 'incoming') {
    await withBackendTarget(backend, () => DiscardUnpreparedThreadTransfer(row.id));
  } else {
    // An offer can exist on the destination even if its reply never reached
    // the frontend. Clearing an unprepared offer prevents an orphan blocking
    // a later move. A prepared recipient instead needs source cancellation.
    const peer = attachedBackends().find((entry) => entry.backendId === row.peerBackendId);
    if (peer && backendReachable(peer.id)) {
      try {
        await withBackendTarget(peer.id, () => DiscardUnpreparedThreadTransfer(row.id));
      } catch (err) {
        if (!(err instanceof DisconnectedError) &&
          !(err instanceof TransportError && (err.code === 'not_found' || err.code === 'transfer_conflict'))) {
          destinationDiscardError = err;
        }
      }
    }
    await withBackendTarget(backend, () => CancelThreadTransfer(row.threadId, row.id));
  }
  await refreshComputerTransfers(backend);
  if (destinationDiscardError) throw destinationDiscardError;
}

// The computer's list is bounded the same way (ListRecentThreadTransfers).
const RECENT_TRANSFERS = 100;
function recent(rows: readonly ConversationTransfer[]): ConversationTransfer[] {
  return [...rows].sort((a, b) => Number(terminal(a)) - Number(terminal(b)) || b.updatedAt - a.updatedAt).slice(0, RECENT_TRANSFERS);
}

function receiveTransfer(backend: BackendKey, row: ConversationTransfer): void {
  const current = computers.get(backend);
  const previous = current.rows.find((value) => value.id === row.id);
  if (previous && previous.updatedAt > row.updatedAt) return;
  // A full list may have evicted this operation and with it the newer
  // status the frame would have to lose to, so the computer ranks it.
  if (!previous && current.rows.length >= RECENT_TRANSFERS) void refreshComputerTransfers(backend);
  else computers.set(backend, { rows: recent([row, ...current.rows.filter((value) => value.id !== row.id)]), error: '' });
  if (row.phase === 'complete' && previous?.phase !== 'complete') refreshSidebarProjections();
}
export function terminal(row: ConversationTransfer): boolean { return row.phase === 'complete' || row.phase === 'canceled'; }

/**
 * Refresh one computer without losing events delivered during the read: they
 * fold over the snapshot (`transferFrames`), including an operation absent
 * from it. The revision and backend identity checks prevent an older read or
 * a reattached computer from replacing the current projection.
 */
export async function refreshComputerTransfers(backend: BackendKey): Promise<void> {
  if (!hasScope('threads:read', backend) || !supportsConversationTransfer(backend) || !backendReachable(backend)) return;
  const identity = getBackendIdentity(backend).backendId;
  const revision = (revisions.get(backend) ?? 0) + 1;
  revisions.set(backend, revision);
  try {
    await transferFrames.claim(backend, () => withBackendTarget(backend, () => GetThreadTransfers()), (rows) => {
      if (revisions.get(backend) !== revision || getBackendIdentity(backend).backendId !== identity) return;
      const before = new Map(computers.get(backend).rows.map((row) => [row.id, row]));
      computers.set(backend, { rows: recent(rows), error: '' });
      if (rows.some((row) => row.phase === 'complete' && before.get(row.id)?.phase !== 'complete')) refreshSidebarProjections();
    });
  } catch (error) {
    if (revisions.get(backend) === revision && getBackendIdentity(backend).backendId === identity) computers.set(backend, { ...computers.get(backend), error: userFacingError(error) });
  }
}

export function initConversationTransfers(): () => void {
  const stopEvent = wailsEventOn('thread:transfer', (row, origin) => {
    if (!origin.backendId || !row?.id) return;
    const backend = backendById(origin.backendId);
    if (!backend || getBackendIdentity(backend.id).backendId !== origin.backendId) return;
    transferFrames.push(backend.id, row);
  });
  const stopHello = onBackendHelloChange((key, hello) => {
    if (hello) void refreshComputerTransfers(key);
    else if (!attachedBackends().some((entry) => entry.id === key)) { computers.drop(key); revisions.delete(key); }
  });
  return () => { stopEvent(); stopHello(); };
}
