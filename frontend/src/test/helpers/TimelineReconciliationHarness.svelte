<script lang="ts">
  import type { UseStickToBottomController } from '../../lib/utils/scroll/types';
  import type { MeasuredTimeline } from '../../lib/utils/virtual/measurementBarrier';
  import { installTimelineReconciliation } from '../../lib/components/chat/timelineReconciliation.svelte';

  // Rows a history install renders, with a list and controller that record
  // what the reconciliation sees.
  let {
    list,
    stick,
  }: {
    list: Pick<MeasuredTimeline, 'holdForRowMeasurements'>;
    stick: Pick<UseStickToBottomController, 'beginContentReconciliation'>;
  } = $props();

  let revision = $state(0);
  let shown = $state.raw<readonly string[]>(['a']);

  export function install(next: readonly string[]): void {
    shown = next;
    revision += 1;
  }

  // svelte-ignore state_referenced_locally
  installTimelineReconciliation({ revision: () => revision, getList: () => list, stick });
</script>

{#each shown as row (row)}<div data-row>{row}</div>{/each}
