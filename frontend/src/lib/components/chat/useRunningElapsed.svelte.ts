import { formatElapsedSeconds } from '../../utils/format';
import { createLifetime, type Lifetime } from '../../utils/lifetime';

/**
 * Shared running-elapsed ticker for tool-row headers (AdvisorRow,
 * AgentRow, GenericToolCallRow). Three rows previously held
 * structurally-identical `now = $state`, `setInterval` $effect, and
 * threshold-gated label derivations. Centralising the contract here
 * means a future change to the 2s warm-up threshold, the 1s tick
 * interval, or the SSR/test exception lands in one place.
 *
 * Usage (must be called from a `.svelte` component, since it uses
 * runes):
 *
 *   const ticker = createRunningElapsed(
 *     () => item.status === 'running' || item.status === 'streaming',
 *     () => item.createdAt,
 *   );
 *   const label = $derived(ticker.label);
 *
 * The threshold guard hides the label entirely during the first 2s
 * so a fast tool call doesn't show "0s" → "1s" jitter before
 * resolving. Callers can still gate downstream logic on
 * `ticker.label === ''` if they want to hide the duration cell.
 */
export const RUNNING_ELAPSED_THRESHOLD_MS = 2_000;

interface RunningElapsed {
  readonly label: string;
}

let sharedNow = $state(Date.now());
// Disposed once the last subscriber releases.
let sharedTicker: Lifetime | null = null;
let activeTickerSubscriberCount = 0;
let reactiveTickerSubscriberCount = $state(0);
let stopQueued = false;
let acquireCountForTest = 0;

function stopSharedTickerIfIdle(): void {
  stopQueued = false;
  if (activeTickerSubscriberCount > 0 || sharedTicker === null) return;
  sharedTicker.dispose();
  sharedTicker = null;
}

function queueSharedTickerStop(): void {
  if (stopQueued) return;
  stopQueued = true;
  queueMicrotask(stopSharedTickerIfIdle);
}

function acquireRunningElapsedTicker(): () => void {
  acquireCountForTest += 1;
  activeTickerSubscriberCount += 1;
  reactiveTickerSubscriberCount = activeTickerSubscriberCount;
  sharedNow = Date.now();
  if (sharedTicker === null) {
    sharedTicker = createLifetime();
    sharedTicker.interval(() => {
      sharedNow = Date.now();
    }, 1_000);
  }

  let released = false;
  return () => {
    if (released) return;
    released = true;
    activeTickerSubscriberCount -= 1;
    reactiveTickerSubscriberCount = activeTickerSubscriberCount;
    if (activeTickerSubscriberCount === 0) queueSharedTickerStop();
  };
}

export function createRunningElapsed(
  isTicking: () => boolean,
  createdAt: () => number,
  thresholdMs: number = RUNNING_ELAPSED_THRESHOLD_MS,
): RunningElapsed {
  // The predicate as a $derived cutoff: callers pass closures like
  // `() => item.status === 'running'`, and `item` is re-derived as a fresh
  // object on every streaming delta. An effect invoking the closure
  // directly subscribes to that object and re-ran per delta — releasing
  // and re-acquiring the shared ticker, whose acquire writes the global
  // `sharedNow` $state and wakes every elapsed label in the app. The
  // derived only propagates when the boolean actually flips.
  const ticking = $derived.by(isTicking);

  $effect(() => {
    if (!ticking) return;
    return acquireRunningElapsedTicker();
  });

  const label = $derived.by<string>(() => {
    if (!ticking) return '';
    const created = createdAt();
    if (!Number.isFinite(created) || created <= 0) return '';
    const elapsedMs = sharedNow - created;
    if (elapsedMs < thresholdMs) return '';
    return formatElapsedSeconds(Math.floor(elapsedMs / 1_000));
  });

  return {
    get label() {
      return label;
    },
  };
}

/**
 * Direct read access to the shared 1Hz clock, for rows whose label math
 * doesn't fit the threshold-gated running-elapsed contract (a completed
 * branch anchored on `updatedAt`, retention pruning). `isTicking` gates
 * interval ownership exactly like `createRunningElapsed`; while it is
 * false the shared interval can wind down (if no other subscriber holds
 * it) and `now` goes stale exactly like a private frozen clock — reads
 * that matter must therefore be gated on the same predicate.
 *
 * Must be called from component/effect-root context (uses runes).
 */
export interface SharedNowClock {
  readonly now: number;
}

export function createSharedNowClock(isTicking: () => boolean): SharedNowClock {
  // Refresh the clock at creation only when the shared interval is idle: if
  // the 1Hz ticker is already running, sharedNow is already current and
  // writing it on mount would wake every other subscriber across all panes.
  if (sharedTicker === null) {
    sharedNow = Date.now();
  }
  // Same $derived cutoff as createRunningElapsed, same reason.
  const ticking = $derived.by(isTicking);
  $effect(() => {
    if (!ticking) return;
    return acquireRunningElapsedTicker();
  });
  return {
    get now() {
      return sharedNow;
    },
  };
}

export function __runningElapsedTickerSubscribersForTest(): number {
  return reactiveTickerSubscriberCount;
}

export function __runningElapsedTickerActiveForTest(): boolean {
  return sharedTicker !== null;
}

/**
 * Total acquires since the last reset — the seam that proves the `ticking`
 * $derived cutoff holds: replacing the object a caller's `isTicking` closure
 * reads (a fresh `item` per streaming delta) must not release and re-acquire
 * the ticker.
 */
export function __runningElapsedAcquireCountForTest(): number {
  return acquireCountForTest;
}

export function __resetRunningElapsedTickerForTest(): void {
  sharedTicker?.dispose();
  sharedTicker = null;
  activeTickerSubscriberCount = 0;
  reactiveTickerSubscriberCount = 0;
  stopQueued = false;
  acquireCountForTest = 0;
  sharedNow = Date.now();
}
