import { untrack } from 'svelte';
import type { UseStickToBottomController } from '../../utils/scroll/types';
import type { TimelineVirtualizerHandle } from '../../utils/virtual/types';
import { reportFrontendDiagnostic } from '../../utils/frontendErrorCapture';

interface Reconciliation {
  revision: number;
  release: () => void;
  signal: AbortSignal;
}

async function measureMounted(list: TimelineVirtualizerHandle | undefined, signal: AbortSignal): Promise<void> {
  if (!signal.aborted) await list?.measureMountedRows(signal);
}

/** History installs retain their correction ownership through row measurement. */
export function installTimelineReconciliation(options: {
  revision(): number;
  getList(): TimelineVirtualizerHandle | undefined;
  stick: UseStickToBottomController;
}): void {
  let observedRevision = untrack(options.revision);
  let pending: Reconciliation | null = null;

  // Before the install renders: the controller holds correction ownership
  // from the first delivery the new rows cause. A newer install or teardown
  // aborts the measurement and releases the hold.
  $effect.pre(() => {
    const revision = options.revision();
    if (revision === observedRevision) return;
    observedRevision = revision;
    const release = options.stick.beginContentReconciliation();
    const abort = new AbortController();
    pending = { revision, release, signal: abort.signal };
    return () => {
      abort.abort();
      release();
    };
  });

  // After the install renders: measure the mounted rows, then release.
  // Rows that mount or unmount while the measurement is out join or leave it.
  $effect(() => {
    const revision = options.revision();
    const job = pending;
    if (job?.revision !== revision) return;
    pending = null;
    void measureMounted(untrack(options.getList), job.signal)
      .finally(job.release)
      .catch(error => {
        reportFrontendDiagnostic('timeline: history measurement failed', String(error));
      });
  });
}
