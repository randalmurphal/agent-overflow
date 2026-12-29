// Wire replay ends before queued item mutations and gap snapshots necessarily
// settle. Include both before publishing completion to mounted timelines.
// Recovery remains per backend; no event payloads are retained here.
import { attachedBackends, onBackendsChanged } from '../transport/backends';
import type { BackendKey } from '../transport/backendKey';
import { pendingItemEventsSettled } from './itemEventSettlement';
import { DisconnectedError } from '../transport/wsClient';
import { ignoreRejection } from '../utils/ignoreFailure';
import { createStore } from '../utils/store.svelte';

export type RecoveryPhase = 'start' | 'complete' | 'cancel';
type Listener = (backend: BackendKey, phase: RecoveryPhase) => void;
type HeldWorkObserver = (backend: BackendKey, work: Promise<unknown>) => void;
interface Recovery {
  pending: Set<Promise<unknown>>;
  replay: Promise<void>;
  resolveReplay(): void;
  rejectReplay(error: Error): void;
  replayPending: boolean;
  /** The connection replaced an earlier one of the backend's client. */
  resumed: boolean;
}
const store = createStore();
const active = store.collection(new Map<BackendKey, Recovery>());
// Filled by surfaces and event routes while they listen.
const listeners = store.registry(new Set<Listener>());
const heldWorkObservers = store.registry(new Set<HeldWorkObserver>());
// Mirrors the attached backends through the onBackendsChanged wiring below,
// which outlives a reset: clearing it would orphan a live client's
// subscription that nothing makes again.
const subscriptions = new Map<BackendKey, () => void>();

function cancel(backend: BackendKey): void {
  const recovery = active.get(backend);
  active.delete(backend);
  recovery?.rejectReplay(new DisconnectedError('connection changed during conversation recovery'));
}

// A reset ends every recovery as a connection change does, so a read waiting
// on its fence goes on; `complete` checks a recovery is still the backend's
// before it publishes.
store.onReset(() => {
  for (const backend of active.keys()) cancel(backend);
});

function publish(backend: BackendKey, phase: RecoveryPhase): void {
  for (const listener of listeners) {
    try { listener(backend, phase); }
    catch (err) { console.warn('transportRecovery: listener threw', err); }
  }
}

async function complete(backend: BackendKey, recovery: Recovery): Promise<void> {
  const mutations = pendingItemEventsSettled();
  if (mutations) await mutations;
  if (active.get(backend) !== recovery) return;
  recovery.replayPending = false;
  recovery.resolveReplay();
  while (active.get(backend) === recovery && recovery.pending.size) {
    await Promise.allSettled(recovery.pending);
  }
  if (active.get(backend) !== recovery) return;
  active.delete(backend);
  publish(backend, 'complete');
}

function sync(): void {
  const live = new Set<BackendKey>();
  for (const { id, client } of attachedBackends()) {
    live.add(id);
    if (subscriptions.has(id)) continue;
    const offReplay = client.onReplay((phase, resumed) => {
      if (phase === 'start') {
        cancel(id);
        let resolveReplay!: () => void;
        let rejectReplay!: (error: Error) => void;
        const replay = new Promise<void>((resolve, reject) => { resolveReplay = resolve; rejectReplay = reject; });
        // A connection can close before any snapshot has joined the fence.
        void ignoreRejection(replay, 'observed-elsewhere');
        active.set(id, { pending: new Set(), replay, resolveReplay, rejectReplay, replayPending: true, resumed });
        publish(id, phase);
      } else if (phase === 'complete') {
        const pending = active.get(id);
        if (pending) void complete(id, pending);
      } else {
        cancel(id);
        publish(id, phase);
      }
    });
    // A disconnect can also land while snapshot reads outlive the replay.
    const offStatus = client.onStatusChange((state) => {
      if (state.status !== 'connected') {
        cancel(id);
        publish(id, 'cancel');
      }
    });
    subscriptions.set(id, () => { offReplay(); offStatus(); });
  }
  for (const [id, off] of subscriptions) {
    if (live.has(id)) continue;
    off();
    subscriptions.delete(id);
    cancel(id);
    publish(id, 'cancel');
  }
}

// The transport's registry, not another store: followed from module load.
onBackendsChanged(sync);
sync();

export function onBackendRecovery(listener: Listener): () => void {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

export function isBackendRecovering(backend: BackendKey): boolean {
  return active.has(backend);
}

/**
 * Whether `backend` is recovering a connection that replaced an earlier one.
 * A first connection's recovery fences reads the same way, but nothing it
 * delivers was on screen before, so there is nothing to call a resync.
 */
export function isBackendResyncing(backend: BackendKey): boolean {
  return active.get(backend)?.resumed === true;
}

export function onHeldRecoveryWork(observer: HeldWorkObserver): () => void {
  heldWorkObservers.add(observer);
  return () => { heldWorkObservers.delete(observer); };
}

export function holdBackendRecovery(backend: BackendKey, work: Promise<unknown>): void {
  for (const observer of heldWorkObservers) {
    try { observer(backend, work); }
    catch (err) { console.warn('transportRecovery: held work observer threw', err); }
  }
  const pending = active.get(backend)?.pending;
  if (!pending) return;
  pending.add(work);
  void work.then(() => pending.delete(work), () => pending.delete(work));
}

/** Snapshot guards must be captured after old replay mutations have applied.
 * This fence excludes snapshot work itself, so a held recovery read can join it. */
export function pendingBackendReplay(backend: BackendKey): Promise<void> | undefined {
  const recovery = active.get(backend);
  return recovery?.replayPending ? recovery.replay : undefined;
}

/**
 * The fence to await before a read leaves for `backend`, or undefined when
 * no replay is pending so an idle backend costs the caller no extra tick.
 * A fence cancelled by a connection change is not a failure of the read
 * behind it: a newer connection's replay is waited for in its place, and a
 * dead connection fails that read itself, through the caller's own
 * transport posture.
 */
export function awaitBackendReplay(backend: BackendKey): Promise<void> | undefined {
  const replay = pendingBackendReplay(backend);
  return replay ? followBackendReplay(backend, replay) : undefined;
}

async function followBackendReplay(backend: BackendKey, replay: Promise<void>): Promise<void> {
  for (let pending: Promise<void> | undefined = replay; pending; pending = pendingBackendReplay(backend)) {
    try { await pending; }
    catch (error) {
      if (!(error instanceof DisconnectedError)) throw error;
    }
  }
}
