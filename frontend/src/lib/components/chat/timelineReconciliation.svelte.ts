import { untrack } from 'svelte';
import type { UseStickToBottomController } from '../../utils/scroll/types';
import type { MeasuredTimeline } from '../../utils/virtual/measurementBarrier';
import { reportFrontendDiagnostic } from '../../utils/frontendErrorCapture';
import { createLifetime } from '../../utils/lifetime';

/** History installs retain their correction ownership through row measurement. */
export function installTimelineReconciliation(options: {
  revision(): number;
  getList(): Pick<MeasuredTimeline, 'holdForRowMeasurements'> | undefined;
  stick: Pick<UseStickToBottomController, 'beginContentReconciliation'>;
}): void {
  let observedRevision = untrack(options.revision);

  $effect.pre(() => {
    const revision = options.revision();
    if (revision === observedRevision) return;
    observedRevision = revision;

    // Take the hold before the install renders. Measure its rows after
    // the flush unless another install or teardown already withdrew it.
    const install = createLifetime();
    install.add(options.stick.beginContentReconciliation());
    $effect(() => {
      void untrack(async () => {
        await options.getList()?.holdForRowMeasurements(install.signal);
      }).finally(install.dispose).catch(error => {
        reportFrontendDiagnostic('timeline: history measurement failed', String(error));
      });
    });
    return install.dispose;
  });
}
