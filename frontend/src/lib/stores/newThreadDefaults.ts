import type { ThreadPane } from './thread.svelte';
import { forEachDraftPlaceholderPane, iterPanes } from './panes.svelte';
import {
  GetProjectNewThreadDefaults,
  UpdateNewThreadDefaults,
  type NewThreadDefaultsUpdateInput,
  type ThreadDefaults,
} from './bindings';
import type { DraftPlaceholderDefaults } from './threadPaneShared';
import type { NewThreadDefaultsChangedEvent } from '../generated/eventContracts';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { onBackendDetached, withBackendTarget } from '../transport/backends';
import { hasScope } from '../transport/scopes';
import { getTransportHelloFor, isMethodUnavailableError } from './transportStatus.svelte';
import { threadMachine } from './attachedBackends.svelte';
import { createStore } from '../utils/store.svelte';

export type { NewThreadDefaultsChangedEvent };

interface PaneDefaultsCursor {
  draftId: string;
  epoch: string;
  rev: number;
}

interface PendingLiveDefaults {
  epoch: string;
  rev: number;
  defaults: ThreadDefaults;
}

interface DraftDefaultsSeedOutcome {
  backend: BackendKey;
  launchIdAtStart: string;
  defaults: DraftPlaceholderDefaults | undefined;
  carriedSelected?: DraftPlaceholderDefaults;
}

interface DraftDefaultsSeedState {
  token: object;
  pane: ThreadPane;
  draftId: string;
  backend: BackendKey | undefined;
  baselineEpochAtStart: string;
  baselineFloorAtStart: number;
  resyncPending: boolean;
  // Number of active updatePlaceholderDefaults RPCs for this draft's project.
  // While > 0, a completed GetThreadDefaults seed is parked in deferredSeed so
  // a rejected picker write never discards the seed or buffered live events.
  inFlightLocalWrites: number;
  // Set true only once an updatePlaceholderDefaults RPC succeeds for this
  // draft's project, preventing a pending seed from overwriting the user's
  // committed choice while letting rejected writes fall back cleanly.
  localWriteCommitted: boolean;
  // Set when a legacy (rev=0) live event applied during seeding.
  legacyLiveApplied: boolean;
  seedFinished: boolean;
  deferredSeed: DraftDefaultsSeedOutcome | null;
  // Newest revisioned live `chatbar:new-thread-defaults` event buffered while
  // this seed is in flight. Drained once the seed establishes its baseline
  // revision (or awaited at materialization before freezing CreateThread args).
  pendingLiveEvent: PendingLiveDefaults | null;
  settled: Promise<void>;
  resolveSettled: () => void;
}

// Per-pane revision cursor scoped by (draftId, backend launch epoch) so:
//  - a fresh draft opened on project A remembers the machine-wide defaults
//    revision it was seeded at, preventing an older historical project-A write
//    from overwriting it during an unrelated gap;
//  - a backend restart (new launchId) or project move starts a fresh epoch so
//    revisions 1..N from the new process are never ignored;
//  - closing or replacing a draft placeholder automatically invalidates the
//    old cursor without leaking dead entries.
const store = createStore();
// Weak, so a closed pane's entries go with it; a reset replaces the map.
const paneCursor = store.value(() => new WeakMap<ThreadPane, PaneDefaultsCursor>());
// Highest defaults revision observed per backend launch epoch, retained as a
// fallback floor if a subsequent destination seed RPC fails.
const maxObservedRevByBackend = store.collection(new Map<BackendKey, { epoch: string; rev: number }>());
// Panes whose initial `GetThreadDefaults` seed is still in flight, keyed by
// request token and draftId so an older superseded request cannot clear a
// replacement draft's seed guard or drop its queued gap recovery.
const seedingDraftByPane = store.value(() => new WeakMap<ThreadPane, DraftDefaultsSeedState>());
const seedingDraftById = store.collection(new Map<string, DraftDefaultsSeedState>());
// Active `GetProjectNewThreadDefaults` gap-recovery RPCs per (backend, projectId),
// awaited at materialization when a draft starts creating a thread mid-recovery.
// Each promise resolves to `null` on success/empty/unsupported or to the error
// on failure so waiting creates surface recovery errors instead of creating
// with stale settings.
const inFlightGapResyncByProject = store.collection(new Map<string, Set<Promise<void>>>());
// Active `UpdateNewThreadDefaults` local picker writes per (backend, projectId),
// awaited at materialization even after initial seeding so typing in pane B
// while pane A's picker write is in flight waits for the committed update.
const inFlightLocalWritePromisesByProject = store.collection(new Map<string, Set<Promise<void>>>());
// Draft placeholders whose latest gap-recovery read failed; keyed with the
// failing gap generation and error so an older read can never clear a newer
// gap's failure, an older failure can never re-arm after a newer recovery, and
// materialization surfaces the stored error whenever a failure remains armed.
const failedGapResyncByDraftId = store.collection(new Map<string, { backend: BackendKey; gapGen: number; error: unknown }>());
const gapGenSeq = store.value(() => 0);
const latestGapGenByProject = store.collection(new Map<string, number>());
// Cancel hooks for in-flight materialization waits keyed by draftId so
// replacing a draft immediately interrupts its prior project-read waits.
const materializeCancelByDraftId = store.collection(new Map<string, Set<() => void>>());
// Refcounted per-project in-flight fence maps; cleared automatically as soon
// as the last in-flight write or gap read for a key settles so nothing leaks.
const inFlightByProject = store.collection(new Map<string, number>());
const localWriteSeqByProject = store.collection(new Map<string, number>());
const committedWriteSeqByProject = store.collection(new Map<string, number>());
const committedUnversionedWriteSeqByProject = store.collection(new Map<string, number>());
const liveEventSeqByProject = store.collection(new Map<string, number>());

function enterProjectOp(key: string): void {
  inFlightByProject.set(key, (inFlightByProject.get(key) ?? 0) + 1);
}

function leaveProjectOp(key: string): void {
  const remaining = (inFlightByProject.get(key) ?? 1) - 1;
  if (remaining <= 0) {
    inFlightByProject.delete(key);
    localWriteSeqByProject.delete(key);
    committedWriteSeqByProject.delete(key);
    committedUnversionedWriteSeqByProject.delete(key);
    liveEventSeqByProject.delete(key);
    latestGapGenByProject.delete(key);
  } else {
    inFlightByProject.set(key, remaining);
  }
}

function backendLaunchEpoch(backend: BackendKey): string {
  const launchId = getTransportHelloFor(backend)?.launchId ?? '';
  return `${backend}:${launchId}`;
}

function projectKey(backend: BackendKey, projectId: string): string {
  return `${backend}:${projectId}`;
}

function currentPaneRev(pane: ThreadPane, epoch: string): number {
  const draftId = pane.thread?.id ?? '';
  const cur = paneCursor.current.get(pane);
  if (!cur || cur.draftId !== draftId || cur.epoch !== epoch) return 0;
  return cur.rev;
}

function setPaneRev(pane: ThreadPane, epoch: string, rev: number): void {
  const draftId = pane.thread?.id ?? '';
  if (!draftId) return;
  paneCursor.current.set(pane, { draftId, epoch, rev });
}

function observeBackendRev(backend: BackendKey, epoch: string, rev: number): void {
  if (rev <= 0) return;
  const cur = maxObservedRevByBackend.get(backend);
  if (!cur || cur.epoch !== epoch || rev > cur.rev) {
    maxObservedRevByBackend.set(backend, { epoch, rev });
  }
}

export function getNewThreadDefaultsTrackedProjectOpsForTest(): number {
  return latestGapGenByProject.size;
}

// A reset releases every materialization wait still pending. A seed's
// `settled` is awaited only by such a wait, which the cancel releases.
store.onReset(() => {
  for (const waiters of materializeCancelByDraftId.values()) {
    for (const cancel of waiters) cancel();
  }
});

function activeDraftSeed(pane: ThreadPane): DraftDefaultsSeedState | undefined {
  const seed = seedingDraftByPane.current.get(pane);
  if (!seed) return undefined;
  if (!pane.hasDraftPlaceholder || (pane.thread?.id ?? '') !== seed.draftId) {
    return undefined;
  }
  return seed;
}

/**
 * Mark a newly opened draft pane as awaiting its initial GetThreadDefaults seed,
 * keyed to the owning request token and draft id.
 */
export function beginDraftDefaultsSeed(
  pane: ThreadPane,
  token: object,
  backend: BackendKey | undefined,
): void {
  const prior = seedingDraftByPane.current.get(pane);
  if (prior) {
    if (prior.draftId && seedingDraftById.get(prior.draftId) === prior) {
      seedingDraftById.delete(prior.draftId);
    }
    prior.resolveSettled();
  }
  const draftId = pane.thread?.id ?? '';
  const baselineEpochAtStart = backend !== undefined ? backendLaunchEpoch(backend) : '';
  const obs = backend !== undefined ? maxObservedRevByBackend.get(backend) : undefined;
  const baselineFloorAtStart = obs && obs.epoch === baselineEpochAtStart ? obs.rev : 0;
  let resolveSettled!: () => void;
  const settled = new Promise<void>((resolve) => {
    resolveSettled = resolve;
  });
  const seed: DraftDefaultsSeedState = {
    token,
    pane,
    draftId,
    backend,
    baselineEpochAtStart,
    baselineFloorAtStart,
    resyncPending: false,
    inFlightLocalWrites: 0,
    localWriteCommitted: false,
    legacyLiveApplied: false,
    seedFinished: false,
    deferredSeed: null,
    pendingLiveEvent: null,
    settled,
    resolveSettled,
  };
  seedingDraftByPane.current.set(pane, seed);
  if (draftId) seedingDraftById.set(draftId, seed);
}

function seedRevisionFloor(seed: DraftDefaultsSeedState, epochNow: string): number {
  const startFloor = seed.baselineEpochAtStart === epochNow ? seed.baselineFloorAtStart : 0;
  return Math.max(currentPaneRev(seed.pane, epochNow), startFloor);
}

function finalizeDraftSeed(seed: DraftDefaultsSeedState): void {
  if (seedingDraftByPane.current.get(seed.pane) !== seed) {
    seed.resolveSettled();
    return;
  }
  seedingDraftByPane.current.delete(seed.pane);
  if (seed.draftId && seedingDraftById.get(seed.draftId) === seed) {
    seedingDraftById.delete(seed.draftId);
  }
  const outcome = seed.deferredSeed;
  seed.deferredSeed = null;
  const pane = seed.pane;
  try {
    if (
      !outcome
      || !pane.hasDraftPlaceholder
      || (pane.thread?.id ?? '') !== seed.draftId
    ) {
      return;
    }
    const { backend, launchIdAtStart, defaults, carriedSelected } = outcome;
    const launchIdNow = getTransportHelloFor(backend)?.launchId ?? '';
    const sameLaunch = !launchIdAtStart || launchIdNow === launchIdAtStart;
    if (!seed.localWriteCommitted && !seed.legacyLiveApplied && sameLaunch && defaults) {
      if (carriedSelected) {
        pane.applyDraftPlaceholderDefaults({ ...defaults, ...carriedSelected });
        recordDraftDefaultsBaseline(pane, backend, defaults.defaultsRevision);
      } else {
        applyInitialDraftDefaults(pane, backend, defaults, launchIdAtStart);
      }
    }
    const epochNow = backendLaunchEpoch(backend);
    // If GetThreadDefaults failed (or carried no revision), retain the
    // same-launch floor observed before opening so later or queued gaps cannot
    // regress the pane to an older historical project snapshot.
    if (
      seed.baselineEpochAtStart === epochNow
      && seed.baselineFloorAtStart > currentPaneRev(pane, epochNow)
    ) {
      setPaneRev(pane, epochNow, seed.baselineFloorAtStart);
    }
    if (seed.pendingLiveEvent) {
      if (
        seed.pendingLiveEvent.epoch === epochNow
        && seed.pendingLiveEvent.rev > seedRevisionFloor(seed, epochNow)
      ) {
        pane.applyDraftPlaceholderDefaults(seed.pendingLiveEvent.defaults);
        setPaneRev(pane, epochNow, seed.pendingLiveEvent.rev);
      }
    }
    if (seed.resyncPending) {
      resyncNewThreadDefaultsAfterGap(backend);
    }
  } finally {
    seed.resolveSettled();
  }
}

/**
 * Complete the initial GetThreadDefaults seed phase for `token` on `pane`.
 * Superseded requests are ignored. If a local picker write is still in flight
 * for this draft's project, the seed outcome is parked until that write settles
 * so a rejected write never discards the seed or buffered live events.
 */
export function finishDraftDefaultsSeed(
  pane: ThreadPane,
  token: object,
  outcome: DraftDefaultsSeedOutcome | undefined,
): void {
  const seed = seedingDraftByPane.current.get(pane);
  if (!seed || seed.token !== token) return;
  if (
    !outcome
    || !pane.hasDraftPlaceholder
    || (pane.thread?.id ?? '') !== seed.draftId
  ) {
    seedingDraftByPane.current.delete(pane);
    if (seed.draftId && seedingDraftById.get(seed.draftId) === seed) {
      seedingDraftById.delete(seed.draftId);
    }
    seed.resolveSettled();
    return;
  }
  seed.backend = outcome.backend;
  seed.seedFinished = true;
  seed.deferredSeed = outcome;
  if (seed.inFlightLocalWrites > 0) return;
  finalizeDraftSeed(seed);
}

/**
 * Release any pending seed and materialization waits for `draftId` when its
 * placeholder is cleared, replaced, or adopted.
 */
export function cancelDraftDefaultsSeed(draftId: string): void {
  if (!draftId) return;
  failedGapResyncByDraftId.delete(draftId);
  const waiters = materializeCancelByDraftId.get(draftId);
  if (waiters) {
    materializeCancelByDraftId.delete(draftId);
    for (const cancel of waiters) cancel();
  }
  const seed = seedingDraftById.get(draftId);
  if (!seed) return;
  seedingDraftById.delete(draftId);
  if (seedingDraftByPane.current.get(seed.pane) === seed) {
    seedingDraftByPane.current.delete(seed.pane);
  }
  seed.resolveSettled();
}

/**
 * Returns a promise that settles once any outstanding defaults freshness work
 * (buffered live event, queued standalone gap, in-flight local picker write, or
 * active/failed gap-recovery read) finishes for `draftId`, or `null`
 * synchronously when no freshness work is pending so ordinary materialization
 * starts `CreateThread` without yielding a microtask.
 */
export function pendingDraftDefaultsForMaterialize(
  draftId: string,
  projectId: string,
): Promise<void> | null {
  type WaitStep = {
    kind: 'seed' | 'write' | 'gap';
    promise: Promise<unknown>;
    retried?: boolean;
  };
  const nextStep = (allowRetry: boolean): WaitStep | null => {
    const seed = seedingDraftById.get(draftId);
    if (
      seed
      && seed.pane.hasDraftPlaceholder
      && (seed.pane.thread?.id ?? '') === draftId
      && (seed.pendingLiveEvent !== null || seed.resyncPending || seed.inFlightLocalWrites > 0)
    ) {
      return { kind: 'seed', promise: seed.settled };
    }
    const backend = seed?.backend ?? failedGapResyncByDraftId.get(draftId)?.backend ?? threadMachine('', projectId);
    const key = projectKey(backend, projectId);
    const activeWrites = inFlightLocalWritePromisesByProject.get(key);
    if (activeWrites && activeWrites.size > 0) {
      return { kind: 'write', promise: Promise.all(activeWrites) };
    }
    const activeGaps = inFlightGapResyncByProject.get(key);
    if (activeGaps && activeGaps.size > 0) {
      return { kind: 'gap', promise: Promise.all(activeGaps) };
    }
    if (allowRetry && failedGapResyncByDraftId.has(draftId)) {
      return {
        kind: 'gap',
        promise: resyncProjectDefaults(backend, projectId),
        retried: true,
      };
    }
    return null;
  };
  const first = nextStep(true);
  if (!first) return null;
  return (async () => {
    let cancelled = false;
    let resolveCancel!: () => void;
    const cancelPromise = new Promise<void>((resolve) => {
      resolveCancel = resolve;
    });
    const onCancel = () => {
      cancelled = true;
      resolveCancel();
    };
    let waiters = materializeCancelByDraftId.get(draftId);
    if (!waiters) {
      waiters = new Set<() => void>();
      materializeCancelByDraftId.set(draftId, waiters);
    }
    waiters.add(onCancel);
    try {
      let step: WaitStep | null = first;
      let retryRemaining = !first.retried && first.kind !== 'gap';
      while (step && !cancelled) {
        await Promise.race([step.promise, cancelPromise]);
        if (cancelled) return;
        step = nextStep(retryRemaining);
        if (step?.kind === 'gap') retryRemaining = false;
      }
      if (!cancelled) {
        const outstanding = failedGapResyncByDraftId.get(draftId);
        if (outstanding) throw outstanding.error;
      }
    } finally {
      waiters.delete(onCancel);
      if (waiters.size === 0 && materializeCancelByDraftId.get(draftId) === waiters) {
        materializeCancelByDraftId.delete(draftId);
      }
    }
  })();
}

/**
 * Record the backend's defaults revision baseline when a draft placeholder
 * finishes seeding from `GetThreadDefaults` (or carries settings across a
 * project switch), so an older historical per-project snapshot cannot
 * overwrite this draft during a later gap.
 */
function recordDraftDefaultsBaseline(
  pane: ThreadPane,
  backend: BackendKey,
  defaultsRevision: number | undefined,
): void {
  const rev = defaultsRevision ?? 0;
  if (rev <= 0) return;
  const epoch = backendLaunchEpoch(backend);
  observeBackendRev(backend, epoch, rev);
  if (rev > currentPaneRev(pane, epoch)) {
    setPaneRev(pane, epoch, rev);
  }
}

/**
 * Apply the initial `GetThreadDefaults` seed to a newly opened draft
 * placeholder while respecting any newer live `chatbar:new-thread-defaults`
 * event that already converged the placeholder while the seed was in flight.
 */
export function applyInitialDraftDefaults(
  pane: ThreadPane,
  backend: BackendKey,
  defaults: DraftPlaceholderDefaults,
  launchIdAtStart?: string,
): void {
  const launchIdNow = getTransportHelloFor(backend)?.launchId ?? '';
  if (launchIdAtStart && launchIdNow !== launchIdAtStart) return;
  const epoch = backendLaunchEpoch(backend);
  const rev = defaults.defaultsRevision ?? 0;
  observeBackendRev(backend, epoch, rev);
  const existing = currentPaneRev(pane, epoch);
  if (existing > 0 && rev <= existing) return;
  pane.applyDraftPlaceholderDefaults(defaults);
  if (rev > 0) setPaneRev(pane, epoch, rev);
}

/**
 * Write the new-thread defaults and reflect them in every open
 * draft-placeholder composer on the acting pane's project.
 *
 * The defaults are not the acting pane's: the next thread created in ANY pane
 * on that project picks them up. Applying the result only to the pane that was
 * clicked left every other "New Thread" composer on the project showing — and
 * about to create a thread with — the superseded model / effort / mode.
 *
 * The persisted row is keyed by provider and model, app-wide, but the SET a
 * write converges is deliberately the project's: choosing a model in one
 * project's composer is not a statement about another's open placeholder. That
 * choice is why the backend's `chatbar:new-thread-defaults` frame carries the
 * project id, and why `applyNewThreadDefaults` below is this same fan-out.
 */
export async function updatePlaceholderDefaults(
  pane: ThreadPane,
  update: Omit<NewThreadDefaultsUpdateInput, 'projectId'>,
): Promise<ThreadDefaults | null> {
  const thread = pane.thread;
  const projectId = thread?.projectId;
  if (!thread || !projectId) return null;
  const backend = threadMachine('', projectId);
  const affectedSeeds = new Set<DraftDefaultsSeedState>();
  const trackSeed = (target: ThreadPane) => {
    const seed = activeDraftSeed(target);
    if (!seed || affectedSeeds.has(seed)) return;
    seed.inFlightLocalWrites += 1;
    affectedSeeds.add(seed);
  };
  trackSeed(pane);
  forEachDraftPlaceholderPane(projectId, (target) => {
    if (threadMachine('', projectId) !== backend) return;
    trackSeed(target);
  });
  const epochAtStart = backendLaunchEpoch(backend);
  const key = projectKey(backend, projectId);
  enterProjectOp(key);
  const writeSeq = (localWriteSeqByProject.get(key) ?? 0) + 1;
  localWriteSeqByProject.set(key, writeSeq);
  const liveSeqAtStart = liveEventSeqByProject.get(key) ?? 0;
  const gapGenAtStart = latestGapGenByProject.get(key) ?? 0;
  let resolveWriteSettled!: () => void;
  const writeSettled = new Promise<void>((resolve) => {
    resolveWriteSettled = resolve;
  });
  let activeWriteSet = inFlightLocalWritePromisesByProject.get(key);
  if (!activeWriteSet) {
    activeWriteSet = new Set<Promise<void>>();
    inFlightLocalWritePromisesByProject.set(key, activeWriteSet);
  }
  const writeSet = activeWriteSet;
  writeSet.add(writeSettled);

  let defaults: ThreadDefaults;
  try {
    defaults = await UpdateNewThreadDefaults({
      projectId,
      provider: update.provider ?? thread.provider,
      model: update.model ?? thread.model,
      ...update,
    });

    // A newer local write or backend restart superseded this reply.
    const epochNow = backendLaunchEpoch(backend);
    if (epochNow !== epochAtStart) return defaults;
    // Mark committed only after the write succeeded on the same backend launch
    // so a rejected or pre-restart write never suppresses a valid seed or
    // legacy gap read. Track unversioned writes separately so a revisioned
    // write (rev 3) never blocks a newer revisioned gap snapshot (rev 4).
    const rev = defaults.defaultsRevision ?? 0;
    committedWriteSeqByProject.set(key, (committedWriteSeqByProject.get(key) ?? 0) + 1);
    if (rev <= 0) {
      committedUnversionedWriteSeqByProject.set(
        key,
        (committedUnversionedWriteSeqByProject.get(key) ?? 0) + 1,
      );
    }
    for (const seed of affectedSeeds) seed.localWriteCommitted = true;
    if ((localWriteSeqByProject.get(key) ?? 0) !== writeSeq) return defaults;

    observeBackendRev(backend, epochNow, rev);
    const applyToPane = (target: ThreadPane) => {
      if (target.thread?.id && (latestGapGenByProject.get(key) ?? 0) === gapGenAtStart) {
        failedGapResyncByDraftId.delete(target.thread.id);
      }
      if (rev > 0) {
        if (rev <= currentPaneRev(target, epochNow)) return;
        target.applyDraftPlaceholderDefaults(defaults);
        setPaneRev(target, epochNow, rev);
      } else {
        // Older backend without defaultsRevision: fence against any live event
        // that arrived while this RPC was in flight.
        if ((liveEventSeqByProject.get(key) ?? 0) !== liveSeqAtStart) return;
        target.applyDraftPlaceholderDefaults(defaults);
      }
    };

    const reached = new Set<string>();
    forEachDraftPlaceholderPane(projectId, (target) => {
      if (threadMachine('', projectId) !== backend) return;
      reached.add(target.paneId);
      applyToPane(target);
    });
    // The acting pane is normally one of those; apply directly when it is not
    // in the registry (component tests build panes standalone). Re-checked
    // against the project because the pane may have switched under the await,
    // and applyDraftPlaceholderDefaults itself no-ops once the placeholder is
    // gone — together that is the old placeholder-identity guard.
    if (!reached.has(pane.paneId) && pane.thread?.projectId === projectId) {
      applyToPane(pane);
    }
    return defaults;
  } finally {
    leaveProjectOp(key);
    writeSet.delete(writeSettled);
    if (writeSet.size === 0 && inFlightLocalWritePromisesByProject.get(key) === writeSet) {
      inFlightLocalWritePromisesByProject.delete(key);
    }
    for (const seed of affectedSeeds) {
      seed.inFlightLocalWrites = Math.max(0, seed.inFlightLocalWrites - 1);
      if (seed.inFlightLocalWrites === 0 && seed.seedFinished) {
        finalizeDraftSeed(seed);
      }
    }
    resolveWriteSettled();
  }
}

/**
 * The same fan-out, driven by another client's write.
 *
 * Before this, `UpdateNewThreadDefaults` answered its caller and told nobody:
 * a second device's placeholder toolbar kept the superseded model, effort and
 * runtime mode, and would have created a thread with them. The frame carries
 * exactly the pair the writer applies above, so the writer's own echo repeats
 * an apply it already made and `applyDraftPlaceholderDefaults` no-ops on a
 * pane whose placeholder is gone.
 */
export function applyNewThreadDefaults(
  evt: NewThreadDefaultsChangedEvent,
  backend: BackendKey = HOME_BACKEND,
): void {
  const projectId = evt?.projectId;
  const defaults = evt?.defaults;
  if (!projectId || !defaults) return;
  const key = projectKey(backend, projectId);
  if (inFlightByProject.has(key)) {
    liveEventSeqByProject.set(key, (liveEventSeqByProject.get(key) ?? 0) + 1);
  }
  const epoch = backendLaunchEpoch(backend);
  const rev = evt.revision ?? defaults.defaultsRevision ?? 0;
  observeBackendRev(backend, epoch, rev);
  forEachDraftPlaceholderPane(projectId, (target) => {
    if (threadMachine('', projectId) !== backend) return;
    if (rev > 0) {
      const seed = activeDraftSeed(target);
      if (seed) {
        if (
          !seed.pendingLiveEvent
          || seed.pendingLiveEvent.epoch !== epoch
          || rev > seed.pendingLiveEvent.rev
        ) {
          seed.pendingLiveEvent = { epoch, rev, defaults };
        }
        return;
      }
      if (rev <= currentPaneRev(target, epoch)) return;
      target.applyDraftPlaceholderDefaults(defaults);
      setPaneRev(target, epoch, rev);
      return;
    }
    const seed = activeDraftSeed(target);
    if (seed) seed.legacyLiveApplied = true;
    target.applyDraftPlaceholderDefaults(defaults);
  });
}

function resyncProjectDefaults(backend: BackendKey, projectId: string): Promise<void> {
  if (!hasScope('threads:operate', backend)) return Promise.resolve();
  const epochAtStart = backendLaunchEpoch(backend);
  const key = projectKey(backend, projectId);
  gapGenSeq.current += 1;
  const myGapGen = gapGenSeq.current;
  latestGapGenByProject.set(key, myGapGen);
  enterProjectOp(key);
  const committedSeqAtStart = committedWriteSeqByProject.get(key) ?? 0;
  const committedUnversionedAtStart = committedUnversionedWriteSeqByProject.get(key) ?? 0;
  const liveSeqAtStart = liveEventSeqByProject.get(key) ?? 0;
  let activeSet = inFlightGapResyncByProject.get(key);
  if (!activeSet) {
    activeSet = new Set<Promise<void>>();
    inFlightGapResyncByProject.set(key, activeSet);
  }
  const gapSet = activeSet;
  const coversLatestGap = () => myGapGen >= (latestGapGenByProject.get(key) ?? 0);
  const clearDraftFailureIfCurrent = (target: ThreadPane) => {
    if (!coversLatestGap()) return;
    const id = target.thread?.id;
    if (id) failedGapResyncByDraftId.delete(id);
  };
  const req: Promise<void> = withBackendTarget(backend, () => GetProjectNewThreadDefaults(projectId)).then((evt) => {
    if (backendLaunchEpoch(backend) !== epochAtStart) return;
    if (!evt?.defaults) {
      // Successful empty snapshot: no project-scoped defaults exist to apply.
      forEachDraftPlaceholderPane(projectId, (target) => {
        if (threadMachine('', projectId) !== backend) return;
        clearDraftFailureIfCurrent(target);
      });
      return;
    }
    const rev = evt.revision ?? evt.defaults.defaultsRevision ?? 0;
    // When both the local write and the gap snapshot carry revisions, compare
    // revisions per pane so a local rev 3 does not suppress a rev-4 snapshot.
    // Unversioned writes or unversioned snapshots fall back to sequence fences.
    if (rev > 0) {
      if ((committedUnversionedWriteSeqByProject.get(key) ?? 0) !== committedUnversionedAtStart) {
        return;
      }
    } else if ((committedWriteSeqByProject.get(key) ?? 0) !== committedSeqAtStart) {
      return;
    }
    observeBackendRev(backend, epochAtStart, rev);
    forEachDraftPlaceholderPane(projectId, (target) => {
      const targetSeed = activeDraftSeed(target);
      if (targetSeed) {
        targetSeed.resyncPending = true;
        return;
      }
      if (threadMachine('', projectId) !== backend) return;
      clearDraftFailureIfCurrent(target);
      if (rev > 0) {
        if (rev <= currentPaneRev(target, epochAtStart)) return;
        target.applyDraftPlaceholderDefaults(evt.defaults);
        setPaneRev(target, epochAtStart, rev);
      } else {
        if ((liveEventSeqByProject.get(key) ?? 0) !== liveSeqAtStart) return;
        target.applyDraftPlaceholderDefaults(evt.defaults);
      }
    });
  }).catch((err: unknown) => {
    if (isMethodUnavailableError(err)) {
      forEachDraftPlaceholderPane(projectId, (target) => {
        if (threadMachine('', projectId) !== backend) return;
        clearDraftFailureIfCurrent(target);
      });
      return;
    }
    console.warn(`newThreadDefaults: refresh project defaults for ${projectId} after gap:`, err);
    if (backendLaunchEpoch(backend) === epochAtStart && coversLatestGap()) {
      forEachDraftPlaceholderPane(projectId, (target) => {
        if (threadMachine('', projectId) !== backend) return;
        if (activeDraftSeed(target)) return;
        const id = target.thread?.id;
        if (id) failedGapResyncByDraftId.set(id, { backend, gapGen: myGapGen, error: err });
      });
    }
  }).finally(() => {
    leaveProjectOp(key);
    gapSet.delete(req);
    if (gapSet.size === 0 && inFlightGapResyncByProject.get(key) === gapSet) {
      inFlightGapResyncByProject.delete(key);
    }
  });
  gapSet.add(req);
  return req;
}

/**
 * Recover missed per-project `chatbar:new-thread-defaults` updates for open
 * draft placeholders on `backend` after a transport gap. Only projects that
 * actually received a newer `UpdateNewThreadDefaults` on the backend after the
 * draft's baseline revision apply, so unrelated open drafts keep their own
 * model and runtimeMode, and deferred replies are fenced against newer local
 * edits, live events, and backend restarts.
 */
export function resyncNewThreadDefaultsAfterGap(backend: BackendKey): void {
  if (!hasScope('threads:operate', backend)) return;
  const seen = new Set<string>();
  for (const pane of iterPanes()) {
    if (!pane.hasDraftPlaceholder) continue;
    const projectId = pane.thread?.projectId;
    if (!projectId) continue;
    if (threadMachine('', projectId) !== backend) continue;
    const seed = activeDraftSeed(pane);
    if (seed) {
      seed.resyncPending = true;
      continue;
    }
    if (seen.has(projectId)) continue;
    seen.add(projectId);
    void resyncProjectDefaults(backend, projectId);
  }
}

onBackendDetached(({ backendId }) => {
  maxObservedRevByBackend.delete(backendId);
  const prefix = `${backendId}:`;
  for (const key of latestGapGenByProject.keys()) {
    if (key.startsWith(prefix)) latestGapGenByProject.delete(key);
  }
  for (const [draftId, entry] of failedGapResyncByDraftId) {
    if (entry.backend === backendId) failedGapResyncByDraftId.delete(draftId);
  }
  for (const [draftId, seed] of seedingDraftById) {
    if (seed.backend === backendId) {
      seedingDraftById.delete(draftId);
      if (seedingDraftByPane.current.get(seed.pane) === seed) {
        seedingDraftByPane.current.delete(seed.pane);
      }
      seed.resolveSettled();
    }
  }
});
