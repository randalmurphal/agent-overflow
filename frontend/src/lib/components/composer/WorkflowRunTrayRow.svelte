<script lang="ts">
  // One workflow run the open thread started bound to itself, in the
  // activity rail's Background tray. A parked run shows the amber dot and
  // its reason word (R1, utils/workflowRunSignal.ts); a running run shows
  // what it is doing now. The whole row opens the run in the Workflows pane
  // beside the thread, outside the sweep, so resolving it stays on it.
  import type { WorkItem } from '../../types/workflow';
  import { workflowAge, workflowMetaLine } from '../../stores/workflowData';
  import { getWorkflowLivePhase } from '../../stores/workflowRuns.svelte';
  import { openWorkflowRunBeside } from '../../stores/workflowsOverlay.svelte';
  import { workflowRunSignal } from '../../utils/workflowRunSignal';
  import Icon from '../primitives/Icon.svelte';
  import Workflow from '@lucide/svelte/icons/workflow';

  interface Props {
    run: WorkItem;
    /** The rail's clock, Unix milliseconds. */
    now: number;
  }
  let { run, now }: Props = $props();

  let signal = $derived(workflowRunSignal(run.state, run.reason));
  let title = $derived(run.goal || run.workflowId);
  let accessibleName = $derived(`${signal.label ? `${signal.label}: ` : ''}Open ${title} in workflows`);
  let live = $derived(run.state === 'running' ? getWorkflowLivePhase(run.id) : undefined);

  let meta = $derived.by(() => {
    if (run.state === 'needs-human') {
      const rested = run.endedAt || run.startedAt || run.createdAt;
      return workflowMetaLine([run.currentPhaseId, `parked ${workflowAge(rested, now)}`]);
    }
    if (live?.phaseId) return workflowMetaLine([live.unitId || live.phaseId, live.status]);
    const progress = run.phaseCount ? `phase ${run.currentPhaseOrdinal}/${run.phaseCount}` : run.currentPhaseId;
    return workflowMetaLine([progress, workflowAge(run.startedAt || run.createdAt, now)]);
  });
</script>

<button
  type="button"
  class="ao-tool-row flex w-full min-w-0 items-center gap-2 rounded-[var(--radius-control)] border border-border-subtle bg-transparent px-2 py-1 text-left transition-colors hover:bg-surface-2/20 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 compact:min-h-9 compact:select-none"
  onclick={() => openWorkflowRunBeside(run.id)}
  aria-label={accessibleName}
  data-testid="workflow-run-tray-row"
  data-item-id={run.id}
  data-run-state={run.state}
>
  <span class="flex shrink-0 text-fg-hint" aria-hidden="true">
    <Icon icon={Workflow} size={13} strokeWidth={2} />
  </span>
  {#if signal.signal === 'attention'}
    <span
      class="h-1.5 w-1.5 shrink-0 rounded-full {signal.dotClass} animate-pulse"
      aria-hidden="true"
      data-testid="workflow-run-tray-row-signal"
    ></span>
  {/if}
  <span class="shrink-0 text-[0.6875rem] font-medium {signal.tone}" data-testid="workflow-run-tray-row-state">{signal.label}</span>
  <span class="min-w-8 flex-1 truncate text-[0.75rem] text-fg-muted" title={title} data-testid="workflow-run-tray-row-title">{title}</span>
  {#if meta}
    <span class="max-w-[45%] shrink truncate font-mono text-[0.6875rem] text-fg-hint" title={meta} data-testid="workflow-run-tray-row-meta">{meta}</span>
  {/if}
</button>
