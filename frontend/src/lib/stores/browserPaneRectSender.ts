// Ordered delivery of a browser pane's host rect to the backend.
//
// Each mount has at most one report in flight and keeps only the newest
// report behind it, so reports land in order by construction (the backend
// runs each call on its own goroutine, last writer wins) and a drag cannot
// fill the transport's in-flight cap. A report equal to the last one the
// backend accepted is not sent; the key is recorded only once a send
// succeeds and cleared by any failure, since a failed send may have applied
// anyway, so the backend's rect is unknown until the next success. A
// failure is retried, bounded, with the newest report, and the newest
// report behind a send that gave up still goes out: a lost final report
// would leave the native view where the pane no longer is. A refusal that
// says the mount is gone ends the mount's reports (the pane is tearing down,
// and a new attach reports afresh).

import { createLifetime } from '../utils/lifetime';

export interface BrowserPaneRectReport {
  x: number;
  y: number;
  width: number;
  height: number;
  clipX: number;
  clipY: number;
  clipWidth: number;
  clipHeight: number;
  viewportWidth: number;
  viewportHeight: number;
  devicePixelRatio: number;
  visible: boolean;
  background: string;
}

/**
 * A report numbered per mount: `seq` advances once per distinct report and
 * rides on the backend report and on the launcher's local post alike, so
 * the launcher places from whichever of the two is newer
 * (internal/webview2host/presenter.go). The sender's dedupe includes it: a
 * rect the pane returns to is a newer report than the same rect before.
 */
export interface SequencedPaneRect extends BrowserPaneRectReport {
  seq: number;
}

export interface BrowserPaneRectSenderOptions {
  send: (mount: string, rect: SequencedPaneRect) => Promise<unknown>;
  /** A report that still failed after every retry. */
  onFailure: (mount: string, error: unknown) => void;
  /** Whether a refusal means the backend no longer has the mount. */
  isMountGone: (error: unknown) => boolean;
}

/** Retries after a failed send before the sender gives up on a report. */
const RETRY_LIMIT = 3;
/** The first retry's delay; each later retry waits twice as long. */
const RETRY_DELAY_MS = 100;

export interface BrowserPaneRectSender {
  report(mount: string, rect: SequencedPaneRect): void;
  /** Drops the mount's state; an answer still in flight is ignored. */
  forget(mount: string): void;
}

interface Pending {
  key: string;
  rect: SequencedPaneRect;
}

interface MountState {
  /** The report being sent, or waiting to be retried. */
  current: Pending | null;
  /** The newest report that arrived while `current` was out. */
  next: Pending | null;
  /** The backend's rect, known since the last send succeeded; '' when a
   *  send failed after it. */
  acceptedKey: string;
  failures: number;
  /** Cancels the retry waiting to run. */
  cancelRetry: (() => void) | null;
}

export function browserPaneRectKey(r: BrowserPaneRectReport): string {
  return (
    `${r.x},${r.y},${r.width},${r.height},${r.clipX},${r.clipY},${r.clipWidth},${r.clipHeight},` +
    `${r.viewportWidth},${r.viewportHeight},${r.devicePixelRatio},${r.visible},${r.background}`
  );
}

export function createBrowserPaneRectSender(options: BrowserPaneRectSenderOptions): BrowserPaneRectSender {
  const mounts = new Map<string, MountState>();
  const life = createLifetime();

  function start(mount: string, state: MountState, item: Pending): void {
    state.current = item;
    let sent: Promise<unknown>;
    try {
      sent = options.send(mount, item.rect);
    } catch (error) {
      sent = Promise.reject(error);
    }
    sent.then(
      () => settled(mount, state, item, null),
      (error: unknown) => settled(mount, state, item, error ?? new Error('browser pane rect report failed')),
    );
  }

  function settled(mount: string, state: MountState, item: Pending, error: unknown): void {
    if (mounts.get(mount) !== state) return;
    if (error === null) {
      state.acceptedKey = item.key;
      state.failures = 0;
      state.current = null;
      sendNext(mount, state);
      return;
    }
    if (options.isMountGone(error)) {
      mounts.delete(mount);
      return;
    }
    // A failed send may still have applied (the transport rejects on a lost
    // reply without undoing the call), so the backend's rect is unknown and
    // no later report may be skipped as already delivered.
    state.acceptedKey = '';
    state.failures += 1;
    if (state.failures > RETRY_LIMIT) {
      state.failures = 0;
      state.current = null;
      options.onFailure(mount, error);
      sendNext(mount, state);
      return;
    }
    // Retry with the newest report: an older one is only worth sending if
    // nothing replaced it.
    state.cancelRetry = life.timeout(
      () => {
        state.cancelRetry = null;
        if (mounts.get(mount) !== state) return;
        const retry = state.next ?? item;
        state.next = null;
        start(mount, state, retry);
      },
      RETRY_DELAY_MS * 2 ** (state.failures - 1),
    );
  }

  function sendNext(mount: string, state: MountState): void {
    const next = state.next;
    state.next = null;
    if (next && next.key !== state.acceptedKey) start(mount, state, next);
  }

  return {
    report(mount, rect) {
      const item = { key: `${rect.seq}:${browserPaneRectKey(rect)}`, rect: { ...rect } };
      let state = mounts.get(mount);
      if (!state) {
        state = { current: null, next: null, acceptedKey: '', failures: 0, cancelRetry: null };
        mounts.set(mount, state);
      }
      if (state.current) {
        // The one out is already this report: nothing newer to queue.
        state.next = state.current.key === item.key ? null : item;
        return;
      }
      if (item.key === state.acceptedKey) return;
      start(mount, state, item);
    },
    forget(mount) {
      const state = mounts.get(mount);
      state?.cancelRetry?.();
      mounts.delete(mount);
    },
  };
}
