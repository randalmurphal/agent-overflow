import { tick } from 'svelte';
import { isBackendCatchingUp, onBackendCatchup } from '../../stores/timelineCatchup';
import { threadMachine } from '../../stores/attachedBackends.svelte';
import type { BackendKey } from '../../transport/backendKey';
import { createLifetime } from '../../utils/lifetime';
import type { UseStickToBottomController, ReconnectScrollRecovery } from '../../utils/scroll/types';
import type { MeasuredTimeline } from '../../utils/virtual/measurementBarrier';
import type { TimelineVirtualizerHandle } from '../../utils/virtual/types';

// Safety cap on post-snap/pre-landing row measurement waits so an offscreen
// or zero-height surface can never hold a catch-up reconciliation or snap
// mask open forever.
const CATCHUP_MEASUREMENT_CAP_MS = 150;

type CatchupList = Pick<TimelineVirtualizerHandle, 'revalidate'>
  & Partial<Pick<MeasuredTimeline, 'holdForRowMeasurements'>>;

type CatchupPane = {
  readonly threadId: string | null;
  readonly thread?: { readonly projectId?: string | null } | null;
  readonly timelineRevision?: number;
  snapSmoothersToReceived?(): void;
};

async function waitForMeasurementsBounded(
  list: CatchupList | undefined,
  parentSignal: AbortSignal,
): Promise<void> {
  if (!list?.holdForRowMeasurements || parentSignal.aborted) return;
  const local = new AbortController();
  const life = createLifetime();
  life.listen(parentSignal, 'abort', () => local.abort());
  life.timeout(() => local.abort(), CATCHUP_MEASUREMENT_CAP_MS);
  try {
    await list.holdForRowMeasurements(local.signal);
  } finally {
    life.dispose();
  }
}

/**
 * One mounted timeline's catch-up coordinator for the thread it shows:
 * owns both reconnect recovery and foreground-return catch-up through
 * `stores/timelineCatchup.ts`. No state survives a thread switch: the
 * caller installs again for the next thread.
 */
export function installTimelineReconnect(options: {
  pane: CatchupPane;
  threadId: string | null;
  stick: Pick<UseStickToBottomController, 'beginReconnectRecovery' | 'beginContentReconciliation'>;
  getList?(): CatchupList | undefined;
  onActiveChange?(active: boolean): void;
  onSnapMaskChange?(masked: boolean): void;
  onSettled?(): void;
}): () => void {
  const { pane, threadId, stick } = options;
  let pending: ReconnectScrollRecovery | undefined;
  let activeBackend: BackendKey | undefined;
  let beforeRevision: number | undefined;
  let lastSettledRevision: number | undefined = pane.timelineRevision;
  let frame = 0;
  let settleAbort: AbortController | undefined;
  let releaseReconcile: (() => void) | undefined;
  let active = false;
  let snapMasked = false;

  function setActive(next: boolean): void {
    if (active === next) return;
    active = next;
    options.onActiveChange?.(next);
  }

  function setSnapMask(next: boolean): void {
    if (snapMasked === next) return;
    snapMasked = next;
    options.onSnapMaskChange?.(next);
  }

  function clearReconcile(): void {
    releaseReconcile?.();
    releaseReconcile = undefined;
  }

  function cancel(): void {
    settleAbort?.abort();
    settleAbort = undefined;
    if (frame) cancelAnimationFrame(frame);
    frame = 0;
    clearReconcile();
    setSnapMask(false);
    pending?.cancel();
    pending = undefined;
    activeBackend = undefined;
    beforeRevision = undefined;
    setActive(false);
  }

  function begin(backend: BackendKey): void {
    cancel();
    activeBackend = backend;
    beforeRevision = pane.timelineRevision;
    pending = stick.beginReconnectRecovery();
    setActive(true);
  }

  function currentBackend(): BackendKey | undefined {
    if (!threadId || pane.threadId !== threadId) return undefined;
    return threadMachine(threadId, pane.thread?.projectId);
  }

  function settle(recovery: ReconnectScrollRecovery, startRevision: number | undefined): void {
    const abort = new AbortController();
    settleAbort = abort;
    const failed = (error: unknown): void => {
      if (pending === recovery || settleAbort === abort) cancel();
      console.warn('timelineReconnect: recovery presentation failed', error);
    };
    // Received history is already current. Drain its presentation once,
    // then measure the accumulated layout instead of each network batch.
    try {
      pane.snapSmoothersToReceived?.();
    } catch (error) {
      failed(error);
      return;
    }
    void tick().then(() => {
      if (pending !== recovery || abort.signal.aborted) return;
      frame = requestAnimationFrame(() => {
        frame = 0;
        if (pending !== recovery || abort.signal.aborted) return;
        try {
          options.getList?.()?.revalidate();
        } catch (error) {
          failed(error);
          return;
        }
        void (async () => {
          await tick();
          if (pending !== recovery || abort.signal.aborted) return;
          const currentRevision = pane.timelineRevision;
          const hadChange = (startRevision !== undefined && currentRevision !== startRevision)
            || (lastSettledRevision !== undefined && currentRevision !== lastSettledRevision);
          const list = options.getList?.();
          if (hadChange) {
            await waitForMeasurementsBounded(list, abort.signal);
            if (pending !== recovery || abort.signal.aborted) return;
          }
          // Hold content reconciliation across the landing write so a far
          // snap that mounts unmeasured tail rows sync-pins their real
          // heights instead of starting a secondary glide or jump.
          releaseReconcile = stick.beginContentReconciliation();
          const decision = recovery.finish({ hadChange });
          lastSettledRevision = pane.timelineRevision;
          pending = undefined;
          activeBackend = undefined;
          beforeRevision = undefined;
          if (decision === 'snap') {
            // Mask the 1-frame post-snap ResizeObserver pass when mounting
            // unmeasured tail rows so estimated->measured coordinate
            // corrections land as one atomic painted frame (capped at 150ms).
            setSnapMask(true);
            await waitForMeasurementsBounded(options.getList?.(), abort.signal);
          }
          if (abort.signal.aborted || settleAbort !== abort) return;
          settleAbort = undefined;
          setSnapMask(false);
          clearReconcile();
          setActive(false);
          options.onSettled?.();
        })().catch(failed);
      });
    }).catch(failed);
  }

  const off = onBackendCatchup((backend, phase) => {
    const owner = currentBackend();
    const matches = (owner !== undefined && backend === owner)
      || (activeBackend !== undefined && backend === activeBackend);
    if (!matches) return;
    if (phase === 'start') {
      if (owner === undefined) return;
      begin(owner);
    } else if (phase === 'cancel') {
      cancel();
    } else if (pending) {
      settle(pending, beforeRevision);
    }
  });

  // Join an already-open epoch when this timeline mounts mid-recovery.
  const initialOwner = currentBackend();
  if (initialOwner !== undefined && isBackendCatchingUp(initialOwner)) {
    begin(initialOwner);
  }

  return () => {
    off();
    cancel();
  };
}
