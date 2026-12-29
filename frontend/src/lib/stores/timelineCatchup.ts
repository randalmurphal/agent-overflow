// Unified per-backend presentation catch-up epoch for mounted timelines, and
// the single shared foreground-edge tracker (document visibility + native
// client lease) used by both catch-up and transport banner gating.
//
// Coalesces reconnect recovery (`transportRecovery.ts`) and foreground return
// into ONE finite boundary per backend:
//
//   1. Open ('start'): timelines pause per-delivery follow (keeping reader
//      ownership intact) and events flushed for that backend snap received
//      text rather than replaying background backlog through the smoother.
//   2. Collect until the transport fence closes:
//      - Reconnecting socket: `transportRecovery` complete (replay + queued
//        item mutations + held gap/hydration snapshots).
//      - Surviving open socket: issue the server's ordered delivery-boundary
//        ping (`probeDeliveryBoundary`), await the echo, drain the finite
//        queued item-event watermark (`pendingItemEventsSettled`), and wait
//        for any pre-echo live gap refreshes registered through
//        `holdBackendRecovery`.
//      - Offline socket on wake: keep open until reconnect starts, bounded by
//        `BANNER_STALL_MS` so offline scrolling is never held indefinitely.
//   3. Settle ('settle'): each mounted timeline snaps once, measures, and
//      makes one glide-vs-snap landing decision from measured distance.

import { attachedBackends, backendById, onBackendsChanged } from '../transport/backends';
import type { BackendKey } from '../transport/backendKey';
import { BANNER_STALL_MS } from '../pageTiming';
import { createStore } from '../utils/store.svelte';
import { ensureAppForegroundDomWatch, onAppForegroundChange } from './appForeground';
import {
  flushItemEventQueue,
  hasQueuedItemEvents,
  registerCatchupSnapGate,
  snapAllTimelinesToReceived,
} from './eventsItemStream';
import { pendingItemEventsSettled } from './itemEventSettlement';
import { isBackendRecovering, onBackendRecovery, onHeldRecoveryWork } from './transportRecovery';

export type CatchupPhase = 'start' | 'settle' | 'cancel';
type CatchupListener = (backend: BackendKey, phase: CatchupPhase) => void;

interface CatchupEpoch {
  generation: number;
  cancelOfflineRelease: (() => void) | null;
  pendingWork: Set<Promise<unknown>>;
}

const store = createStore();
const epochs = store.collection(new Map<BackendKey, CatchupEpoch>());
const listeners = store.registry(new Set<CatchupListener>());
const nextGeneration = store.value(() => 0);

function publish(backend: BackendKey, phase: CatchupPhase): void {
  for (const listener of Array.from(listeners)) {
    try {
      listener(backend, phase);
    } catch (err) {
      console.warn('timelineCatchup: listener threw', err);
    }
  }
}

function clearOfflineRelease(epoch: CatchupEpoch): void {
  epoch.cancelOfflineRelease?.();
  epoch.cancelOfflineRelease = null;
}

function openEpoch(backend: BackendKey): CatchupEpoch {
  const existing = epochs.get(backend);
  if (existing) return existing;
  const epoch: CatchupEpoch = {
    generation: ++nextGeneration.current,
    cancelOfflineRelease: null,
    pendingWork: new Set(),
  };
  epochs.set(backend, epoch);
  publish(backend, 'start');
  return epoch;
}

function settleEpoch(backend: BackendKey, generation?: number): void {
  const current = epochs.get(backend);
  if (!current) return;
  if (generation !== undefined && current.generation !== generation) return;
  clearOfflineRelease(current);
  epochs.delete(backend);
  publish(backend, 'settle');
}

function cancelEpoch(backend: BackendKey): void {
  const current = epochs.get(backend);
  if (!current) return;
  clearOfflineRelease(current);
  epochs.delete(backend);
  publish(backend, 'cancel');
}

function armOfflineRelease(backend: BackendKey, epoch: CatchupEpoch): void {
  if (epoch.cancelOfflineRelease !== null) return;
  const gen = epoch.generation;
  epoch.cancelOfflineRelease = store.lifetime.timeout(() => {
    const active = epochs.get(backend);
    if (!active || active.generation !== gen) return;
    active.cancelOfflineRelease = null;
    if (isBackendRecovering(backend)) return;
    settleEpoch(backend, gen);
  }, BANNER_STALL_MS);
}

async function finishSurvivingSocketWake(
  backend: BackendKey,
  generation: number,
  probe: Promise<void>,
): Promise<void> {
  const entry = backendById(backend);
  if (!entry) {
    cancelEpoch(backend);
    return;
  }
  try {
    await probe;
    const afterProbe = epochs.get(backend);
    if (!afterProbe || afterProbe.generation !== generation) return;

    const remaining = pendingItemEventsSettled();
    if (remaining) await remaining;
    if (epochs.get(backend) !== afterProbe) return;
    if (isBackendRecovering(backend)) return;

    // Wait for any live gap refreshes launched before or while draining the
    // pre-echo prefix so their snapshots land inside this same catch-up epoch.
    while (epochs.get(backend) === afterProbe && afterProbe.pendingWork.size > 0) {
      await Promise.allSettled(afterProbe.pendingWork);
    }
    if (epochs.get(backend) !== afterProbe) return;
    if (isBackendRecovering(backend)) return;

    // If the socket died during the wake probe and is now reconnecting, let
    // the reconnect path (bounded by BANNER_STALL_MS) settle it instead of
    // landing prematurely mid-outage.
    if (entry.client.getStatus().status !== 'connected') {
      armOfflineRelease(backend, afterProbe);
      return;
    }
    settleEpoch(backend, generation);
  } catch (err) {
    console.warn('timelineCatchup: surviving-socket wake failed', err);
    settleEpoch(backend, generation);
  }
}

function handleForegroundWake(): void {
  // Open every backend's epoch first and issue surviving-socket probes
  // immediately so the wire round-trip overlaps any queued local flush.
  const openSurviving: Array<{ id: BackendKey; generation: number; probe: Promise<void> }> = [];
  for (const { id, client } of attachedBackends()) {
    const epoch = openEpoch(id);
    if (isBackendRecovering(id)) {
      clearOfflineRelease(epoch);
      continue;
    }
    if (client.getStatus().status === 'connected') {
      clearOfflineRelease(epoch);
      openSurviving.push({ id, generation: epoch.generation, probe: client.probeDeliveryBoundary() });
    } else {
      armOfflineRelease(id, epoch);
    }
  }

  // Synchronously flush one bounded batch if queued, and snap any smoothers
  // that already held buffered text before wake while follow is held paused.
  if (hasQueuedItemEvents()) flushItemEventQueue();
  snapAllTimelinesToReceived();

  for (const { id, generation, probe } of openSurviving) {
    void finishSurvivingSocketWake(id, generation, probe);
  }
}

function handleBackgroundEnter(): void {
  // Cancel surviving-socket wake epochs that have not settled yet so a page
  // hidden mid-wake does not settle invisibly. Keep active reconnect epochs
  // owned by transportRecovery.
  for (const [id, epoch] of Array.from(epochs)) {
    if (isBackendRecovering(id)) continue;
    clearOfflineRelease(epoch);
    epochs.delete(id);
    publish(id, 'cancel');
  }
}

function syncAttachedBackends(): void {
  const live = new Set(attachedBackends().map((entry) => entry.id));
  for (const id of Array.from(epochs.keys())) {
    if (!live.has(id)) cancelEpoch(id);
  }
}

store.onReset(() => {
  for (const epoch of epochs.values()) clearOfflineRelease(epoch);
  epochs.clear();
});

export function isBackendCatchingUp(backend: BackendKey): boolean {
  return epochs.has(backend);
}

export function onBackendCatchup(listener: CatchupListener): () => void {
  ensureAppForegroundDomWatch();
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

const wiring = store.wiring((life) => {
  life.add(registerCatchupSnapGate({
    hasOpen: () => epochs.size > 0,
    matches: (backend) => epochs.has(backend),
  }));
  life.add(onBackendsChanged(syncAttachedBackends));
  life.add(onHeldRecoveryWork((backend, work) => {
    const epoch = epochs.get(backend);
    if (!epoch) return;
    epoch.pendingWork.add(work);
    void work.then(() => epoch.pendingWork.delete(work), () => epoch.pendingWork.delete(work));
  }));
  life.add(onBackendRecovery((backend, phase) => {
    if (phase === 'start') {
      const epoch = openEpoch(backend);
      clearOfflineRelease(epoch);
    } else if (phase === 'complete') {
      settleEpoch(backend);
    } else {
      // Recovery cancelled (socket closed mid-replay or backend detached).
      // Detached backends cancel at once; a live disconnect stays held up to
      // BANNER_STALL_MS so a quick reconnect lands as one epoch without
      // leaking partial replay frames into per-delivery follow.
      const existing = epochs.get(backend);
      if (!existing) return;
      if (!backendById(backend)) {
        cancelEpoch(backend);
        return;
      }
      armOfflineRelease(backend, existing);
    }
  }));
  life.add(onAppForegroundChange((foreground) => {
    if (foreground) handleForegroundWake();
    else handleBackgroundEnter();
  }));
});

/**
 * Wire catch-up epoch tracking to transport recovery, foreground lifecycle
 * signals, backend attachment, and item-event snap gating. Installed once at
 * boot by `stores/wireAppStores.ts`.
 */
export function wireTimelineCatchup(): () => void {
  return wiring();
}
