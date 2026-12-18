import type { TimelineVirtualizerHandle } from './types';

/** Activity disclosures and history installs hold a scroll policy through
 * fresh measurement, including unchanged heights. The wait ends at commit,
 * abort or list destruction. Its end only authorizes releasing the hold. */
export interface MeasuredTimeline extends TimelineVirtualizerHandle {
  holdForRowMeasurements(signal: AbortSignal, select?: (index: number) => boolean): Promise<void>;
}

/** A wait lasts until its final row has reported or left and the window
 * commits. Cancellation ends the wait without requesting a commit. */
export function createMeasurementBarrier<T>() {
  const requests = new Set<{ pending: Set<T>; finish(): void }>();

  function measured(row: T): boolean {
    let ready = false;
    for (const request of requests) {
      if (request.pending.delete(row) && request.pending.size === 0) ready = true;
    }
    return ready;
  }

  return {
    get ready(): boolean {
      if (requests.size === 0) return false;
      for (const request of requests) if (request.pending.size === 0) return true;
      return false;
    },
    /** Takes ownership of the selected rows. New mounts join every open wait. */
    request(pending: Set<T>, signal: AbortSignal): Promise<void> {
      if (signal.aborted) return Promise.resolve();
      return new Promise(resolve => {
        const request = {
          pending,
          finish() {
            signal.removeEventListener('abort', request.finish);
            requests.delete(request);
            resolve();
          },
        };
        requests.add(request);
        signal.addEventListener('abort', request.finish, { once: true });
      });
    },
    added(row: T): void {
      for (const request of requests) request.pending.add(row);
    },
    measured,
    removed: measured,
    commit(): void {
      for (const request of requests) {
        if (request.pending.size === 0) request.finish();
      }
    },
    cancel(): void {
      for (const request of requests) request.finish();
    },
  };
}
