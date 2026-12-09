<script lang="ts">
  import ExternalLink from '@lucide/svelte/icons/external-link';
  import { SvelteMap } from 'svelte/reactivity';
  import RefreshCw from '@lucide/svelte/icons/refresh-cw';
  import Icon from '../primitives/Icon.svelte';
  import Popover from '../primitives/Popover.svelte';
  import ReviewCIJobActions from './ReviewCIJobActions.svelte';
  import ReviewCIPipelineMenu from './ReviewCIPipelineMenu.svelte';
  import type { CIActionsView } from '../../stores/ciSubjectActions.svelte';
  import type { CIJob, CIPipeline } from '../../types/models';
  import { ciStatusDotClass, ciStatusTextClass, formatCIDuration } from '../../utils/ciStatus';
  import { handleExternalURL } from '../../stores/externalLinks';
  import { uniqueEachKeys } from '../../utils/uniqueEachKeys';
  import { rateLimitMessage, type ForgeFailure } from '../../utils/forgeFailure';

  // Git-style pipeline chips: one per stage (GitLab) / workflow
  // (GitHub), rendered on the PR header's CI line. Hover shows the
  // per-status job tally; click opens the stage's job list; clicking a
  // job with a fetchable log opens the log view (external checks link
  // out instead). The refresh control is the line's last item so it
  // wraps WITH the chips on a narrow pane instead of sitting on a row
  // of its own. With `actions`, the pipeline's actions sit in one menu
  // before the refresh, and a job row's actions are revealed on hover
  // (always shown on compact, and while one of them is pending).

  interface Props {
    pipeline: CIPipeline | null;
    loading: boolean;
    error: string | null;
    /** The kind of error; a rate limit reads as paused, not failed. */
    failure?: ForgeFailure | null;
    /** The PR's forge, which names the rate limit. */
    forge?: string;
    onOpenJob: (stageName: string, job: CIJob) => void;
    /** Has the pump re-poll CI now, no diff or thread refresh. */
    onRefresh?: () => void;
    /** A manual refresh is in flight; the chips stay. */
    refreshing?: boolean;
    /** The pipeline's and its jobs' actions; absent offers none. */
    actions?: CIActionsView;
  }

  let {
    pipeline,
    loading,
    error,
    failure = null,
    forge = '',
    onOpenJob,
    onRefresh,
    refreshing = false,
    actions,
  }: Props = $props();

  let openStageIndex: number | null = $state(null);
  const chipEls = new SvelteMap<number, HTMLElement>();

  const stages = $derived(pipeline?.stages ?? []);
  const openStage = $derived(openStageIndex !== null ? (stages[openStageIndex] ?? null) : null);

  // Neither key below is forge-guaranteed unique, and a repeated key in a
  // keyed `{#each}` throws `each_key_duplicate` mid-flush (an aborted
  // update batch — utils/uniqueEachKeys.ts). Stage names are map-deduped
  // per forge, but a GitHub workflow literally named "External" collides
  // with the synthetic external-checks stage; job ids are EMPTY for
  // external checks (internal/git/ci.go — CheckRuns and StatusContexts
  // both), so two same-named external checks fall back to one name key.
  const stageKeys = $derived(uniqueEachKeys(stages, (stage) => stage.name));
  const openStageJobKeys = $derived(
    uniqueEachKeys(openStage?.jobs ?? [], (job) => job.id ?? job.name),
  );

  function stageTooltip(stage: { status: string; jobs: CIJob[] }): string {
    const tally = new Map<string, number>();
    for (const job of stage.jobs) {
      tally.set(job.status, (tally.get(job.status) ?? 0) + 1);
    }
    const parts = [...tally.entries()].map(([status, count]) => `${count} ${status}`);
    return `${stage.jobs.length} job${stage.jobs.length === 1 ? '' : 's'}: ${parts.join(', ')}`;
  }

  function toggleStage(index: number): void {
    openStageIndex = openStageIndex === index ? null : index;
  }

  type JobAction = { kind: 'log' } | { kind: 'link'; url: string } | { kind: 'none' };

  // What a job row does, the one decision the row's markup and its click
  // both read: open its fetchable log, open its forge URL (an external
  // check, a bridge's downstream pipeline), or nothing (a status with no
  // target URL, a bridge with no downstream pipeline yet).
  function jobAction(job: CIJob): JobAction {
    if (job.logsAvailable && job.id) return { kind: 'log' };
    if (job.url) return { kind: 'link', url: job.url };
    return { kind: 'none' };
  }

  function pickJob(stageName: string, job: CIJob, action: JobAction): void {
    if (action.kind === 'none') return;
    openStageIndex = null;
    if (action.kind === 'log') {
      onOpenJob(stageName, job);
    } else {
      void handleExternalURL(action.url);
    }
  }
</script>

<div class="flex min-w-0 flex-wrap items-center gap-1" data-testid="review-ci-chips">
  {#if stages.length > 0}
    {#each stages as stage, index (stageKeys[index] ?? index)}
      <button
        bind:this={() => chipEls.get(index), (el) => { if (el) chipEls.set(index, el); else chipEls.delete(index); }}
        type="button"
        class="flex h-6 items-center gap-1.5 rounded border border-border-subtle px-1.5 hover:bg-surface-2/60 compact:h-8 compact:select-none {openStageIndex === index ? 'bg-surface-2/60' : ''}"
        title={stageTooltip(stage)}
        aria-expanded={openStageIndex === index}
        data-testid="review-ci-chip"
        data-stage={stage.name}
        onclick={() => toggleStage(index)}
      >
        <span class="h-2 w-2 rounded-full {ciStatusDotClass(stage.status)}"></span>
        <span class="max-w-40 truncate">{stage.name}</span>
      </button>
    {/each}
    {#if pipeline?.url}
      <button
        type="button"
        class="inline-flex size-6 items-center justify-center rounded text-fg-subtle hover:bg-surface-2 hover:text-fg compact:size-8"
        title="Open pipeline in browser"
        aria-label="Open pipeline in browser"
        onclick={() => { if (pipeline?.url) void handleExternalURL(pipeline.url); }}
      >
        <Icon icon={ExternalLink} size={11} />
      </button>
    {/if}
  {:else if loading}
    <span class="text-fg-subtle">Loading checks…</span>
  {:else if error && failure?.kind === 'rate_limited'}
    <span class="text-warning" title={rateLimitMessage(forge, failure)} data-testid="review-ci-rate-limited">Checks paused</span>
  {:else if error}
    <span class="text-error" title={error}>Checks unavailable</span>
  {:else}
    <span class="text-fg-subtle">No checks</span>
  {/if}
  {#if actions && stages.length > 0}
    <ReviewCIPipelineMenu {actions} />
  {/if}
  {#if onRefresh}
    <button
      type="button"
      class="inline-flex size-6 items-center justify-center rounded text-fg-subtle hover:bg-surface-2 hover:text-fg disabled:opacity-50 compact:size-8"
      aria-label="Refresh CI status"
      title="Refresh CI status"
      data-testid="review-ci-refresh"
      disabled={refreshing}
      onclick={onRefresh}
    >
      <Icon icon={RefreshCw} size={12} class={refreshing ? 'animate-spin' : ''} />
    </button>
  {/if}
</div>

<Popover
  anchor={openStageIndex !== null ? chipEls.get(openStageIndex) : undefined}
  open={openStage !== null}
  onClose={() => { openStageIndex = null; }}
  placement="bottom-start"
  role="none"
>
  {#if openStage}
    {@const stageName = openStage.name}
    <div
      class="max-h-80 min-w-56 overflow-y-auto rounded-[var(--radius-control)] border border-border-subtle bg-surface-1 py-1 text-xs shadow-menu"
      data-testid="review-ci-jobs"
    >
      {#each openStage.jobs as job, jobIndex (openStageJobKeys[jobIndex] ?? jobIndex)}
        {@const action = jobAction(job)}
        {#snippet jobLine()}
          <span class="h-2 w-2 shrink-0 rounded-full {ciStatusDotClass(job.status)}"></span>
          <span class="min-w-0 flex-1 truncate">{job.name}</span>
          {#if job.allowFailure && job.status === 'failed'}
            <span class="shrink-0 text-[0.625rem] text-fg-subtle">allowed</span>
          {/if}
          {#if formatCIDuration(job.durationSeconds)}
            <span class="shrink-0 tabular-nums text-fg-subtle">{formatCIDuration(job.durationSeconds)}</span>
          {/if}
          <span class="shrink-0 {ciStatusTextClass(job.status)}">{job.status}</span>
          {#if action.kind === 'link'}
            <span class="inline-flex shrink-0" data-testid="review-ci-job-link" aria-hidden="true">
              <Icon icon={ExternalLink} size={11} class="shrink-0 text-fg-subtle" />
            </span>
          {/if}
        {/snippet}
        {@const jobPending = !!actions && actions.pending?.jobId === (job.id ?? null) && !!job.id}
        <div class="group flex w-full items-center hover:bg-surface-2/60">
          {#if action.kind === 'none'}
            <div class="flex min-w-0 flex-1 items-center gap-2 py-1.5 pl-3 pr-2 text-left" data-testid="review-ci-job" data-action="none">
              {@render jobLine()}
            </div>
          {:else}
            <button
              type="button"
              class="flex min-w-0 flex-1 items-center gap-2 py-1.5 pl-3 pr-2 text-left"
              data-testid="review-ci-job"
              data-action={action.kind}
              onclick={() => pickJob(stageName, job, action)}
            >
              {@render jobLine()}
            </button>
          {/if}
          {#if actions && job.id}
            <span
              class="flex shrink-0 items-center pr-1 group-hover:opacity-100 group-focus-within:opacity-100 compact:opacity-100 {jobPending ? 'opacity-100' : 'opacity-0'}"
              data-testid="review-ci-job-actions"
              data-job={job.name}
            >
              <ReviewCIJobActions {actions} {job} testPrefix="review-ci-job" />
            </span>
          {/if}
        </div>
      {/each}
    </div>
  {/if}
</Popover>
