<script lang="ts">
  // The tickets behind one number of a dashboard (docs/specs/issues.md,
  // "Dashboards"): the number and its rows from one evaluation of their
  // own, so the two always agree, a page of 100 at a time. A page asked
  // for after the rows changed starts again at the first, and says so. A
  // row opens its ticket, which closes the drill; Escape, Back and Close
  // close it, and so does a thread made on its selected rows
  // (TicketListActions), before the thread opens; the selection keeps only
  // the page's tickets. A metric with series or headings lists its rows in
  // groups (`DrillAnswer.groups`), each under its name with the number of
  // its rows alone, counted over every page.
  import ChevronLeft from '@lucide/svelte/icons/chevron-left';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import { untrack } from 'svelte';
  import type { DrillGroup, TicketRow } from '../../../../bindings/agent-overflow/internal/trackerdash/models';
  import Button from '../primitives/Button.svelte';
  import Icon from '../primitives/Icon.svelte';
  import Modal from '../primitives/Modal.svelte';
  import ErrorNotice from '../shared/ErrorNotice.svelte';
  import TicketListActions, { type TicketListSource } from './TicketListActions.svelte';
  import { createErrorCapture, type CapturedError } from '../../stores/errorReports.svelte';
  import type { DrillState } from '../../stores/trackerDashboard.svelte';
  import { drillCountWords, FIRST_READ_TEXT, numWords, type Num } from '../../stores/trackerDashboardModel';
  import { formatAmount, unitWord, type DashboardUnit } from '../../utils/dashboardAmount';

  interface Props {
    drill: DrillState;
    onPage: (page: number) => void;
    onTicket: (row: TicketRow) => void;
    /** Where the selection of its rows is written. */
    tickets: TicketListSource;
    onClose: () => void;
  }

  let { drill, onPage, onTicket, tickets, onClose }: Props = $props();

  const answer = $derived(drill.answer);
  const unit = $derived((answer?.unit ?? 'tickets') as DashboardUnit);
  const valueWords = $derived(answer ? numWords(answer.value as Num, unit, answer.estimates) : null);
  // The rows and tickets listed, left out where the value already says it.
  const countWords = $derived(answer ? drillCountWords(answer.count, answer.tickets) : '');
  const atFirst = $derived(drill.loading || !answer || answer.page === 0);
  const atLast = $derived(drill.loading || !answer || answer.page >= answer.pages - 1);
  // Captured once per failure, so Details and copy describe the one shown.
  const error = $derived(drill.error);
  const captureFailure = createErrorCapture({ context: "Could not list this number's tickets" });
  // Captured when the failure arrives, so the backend log is read then even while it is hidden.
  $effect(() => {
    if (error) captureFailure(error);
  });
  const failure: CapturedError | null = $derived(error ? untrack(() => captureFailure(error)) : null);

  // The groups by the series and heading their rows carry; headings show
  // once the rows are in more than one group.
  const groupKey = (series: string | undefined, heading: string | undefined) => `${series ?? ''}\u0000${heading ?? ''}`;
  const groups = $derived(
    new Map((answer?.groups ?? []).map((g: DrillGroup) => [groupKey(g.series, g.heading), { rows: g.rows, words: numWords(g.value as Num, unit, answer?.estimates ?? '') }])),
  );
  const grouped = $derived(groups.size > 1);
  const groupOf = (row: TicketRow) => groupKey(row.series, row.heading);
  const groupName = (row: TicketRow) => (row.series && row.heading ? `${row.series} · ${row.heading}` : row.series || row.heading || 'Other');

  function rowValue(row: TicketRow): string {
    if (row.value === undefined || row.value === null || !answer) return '';
    const word = unitWord(row.value, unit, answer.estimates);
    return `${formatAmount(row.value, unit, answer.estimates)}${word ? ` ${word}` : ''}`;
  }
</script>

<!-- The dialog's own header wraps the title: it ends with the series or
     person the list is of, which an ellipsis would cut on a phone. -->
<Modal open={true} ariaLabel={answer?.title ?? 'Tickets'} {onClose} width="lg" padding="none">
  {#snippet header()}
    <header class="border-b border-border-subtle px-5 pt-4 pb-3">
      <h2 class="text-base font-semibold text-fg wrap-anywhere" data-testid="dashboard-drill-heading">{answer?.title ?? 'Tickets'}</h2>
    </header>
  {/snippet}
  <div class="flex min-h-0 flex-col" data-testid="dashboard-drill" aria-busy={drill.loading}>
    {#if failure}
      <ErrorNotice message="Could not list this number's tickets: {failure.report.reason}" captured={failure} testId="dashboard-drill-error" />
    {/if}
    {#if answer}
      <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1 border-b border-border-subtle px-5 py-3">
        <span class="text-xl font-semibold tabular-nums text-fg" data-testid="dashboard-drill-value">{valueWords?.value}</span>
        {#if valueWords?.notCounted}
          <span class="text-[0.75rem] text-fg-muted" data-testid="dashboard-drill-value-not-counted">{valueWords.notCounted}</span>
        {/if}
        {#if valueWords?.notRead}
          <span class="text-[0.75rem] text-fg-muted" data-testid="dashboard-drill-value-not-read">{valueWords.notRead}</span>
        {/if}
        {#if countWords !== valueWords?.value}
          <span class="text-[0.75rem] text-fg-muted" data-testid="dashboard-drill-count">{countWords}</span>
        {/if}
      </div>
      {#if answer.reading}
        <p class="border-b border-border-subtle bg-surface-1 px-5 py-1.5 text-[0.75rem] text-fg-muted" role="status" data-testid="dashboard-drill-reading">{FIRST_READ_TEXT}</p>
      {/if}
      {#if answer.restarted}
        <p class="border-b border-border-subtle bg-surface-1 px-5 py-1.5 text-[0.75rem] text-fg-muted" role="status" data-testid="dashboard-drill-restarted">The tickets changed while you paged, so this is the first page again, counted now.</p>
      {/if}
      <TicketListActions rows={answer.rows} source={tickets} variant="drill" listTestId="dashboard-drill-rows" rowTestId="dashboard-drill-row" {onTicket} onThread={onClose} groupOf={grouped ? groupOf : undefined}>
        {#snippet group(r)}
          {@const g = groups.get(groupOf(r))}
          {@const words = g?.words}
          <div class="flex flex-wrap items-baseline gap-x-2 text-[0.6875rem] text-fg-muted" data-testid="dashboard-drill-group">
            <span class="font-medium text-fg" data-testid="dashboard-drill-group-name">{groupName(r)}</span>
            {#if g}<span data-testid="dashboard-drill-group-rows">{g.rows === 1 ? '1 row' : `${g.rows} rows`}</span>{/if}
            <span class="flex-1"></span>
            {#if words}
              <span class="tabular-nums text-fg" data-testid="dashboard-drill-group-value">{words.value}</span>
              {#if words.notCounted}<span>{words.notCounted}</span>{/if}
              {#if words.notRead}<span>{words.notRead}</span>{/if}
            {/if}
          </div>
        {/snippet}
        {#snippet row(r)}
          <span class="shrink-0 font-mono text-[0.6875rem] text-fg-muted">{r.key}</span>
          <!-- Under compact the note goes under the title, which keeps its width. -->
          <span class="flex min-w-0 flex-1 items-baseline gap-2 compact:flex-col compact:items-start compact:gap-0">
            <span class="w-full min-w-0 flex-1 truncate {r.counted ? 'text-fg' : 'text-fg-muted'}" data-testid="dashboard-drill-title">{r.title}</span>
            {#if !r.counted}
              <span class="max-w-[16rem] shrink-0 truncate text-[0.6875rem] text-fg-muted compact:max-w-full" data-testid="dashboard-drill-not-counted">Not counted{r.note ? `: ${r.note}` : ''}</span>
            {:else if r.note}
              <span class="max-w-[12rem] shrink-0 truncate text-[0.6875rem] text-fg-muted compact:max-w-full" data-testid="dashboard-drill-note">{r.note}</span>
            {/if}
          </span>
          {#if r.period}<span class="max-w-[8rem] shrink-0 truncate text-[0.6875rem] text-fg-muted" data-testid="dashboard-drill-period">{r.period}</span>{/if}
          {#if r.counted && rowValue(r)}<span class="shrink-0 tabular-nums text-[0.6875rem] text-fg" data-testid="dashboard-drill-row-value">{rowValue(r)}</span>{/if}
          <span class="max-w-[8rem] shrink-0 truncate text-[0.6875rem] text-fg-muted">{r.status}</span>
        {/snippet}
        {#snippet empty()}
          <li class="px-5 py-4 text-[0.75rem] text-fg-muted">No tickets.</li>
        {/snippet}
      </TicketListActions>
      {#if answer.pages > 1}
        <div class="flex items-center gap-2 border-t border-border-subtle px-5 py-2 text-[0.75rem] text-fg-muted">
          <Button variant="ghost" size="sm" disabled={atFirst} onclick={() => answer && onPage(answer.page - 1)} testId="dashboard-drill-prev">
            <Icon icon={ChevronLeft} size={13} strokeWidth={2} /> Previous
          </Button>
          <span class="flex-1 text-center" data-testid="dashboard-drill-page">Page {answer.page + 1} of {answer.pages}</span>
          <Button variant="ghost" size="sm" disabled={atLast} onclick={() => answer && onPage(answer.page + 1)} testId="dashboard-drill-next">
            Next <Icon icon={ChevronRight} size={13} strokeWidth={2} />
          </Button>
        </div>
      {/if}
    {:else if drill.loading}
      <p class="px-5 py-4 text-[0.75rem] text-fg-muted" data-testid="dashboard-drill-loading">Listing the tickets…</p>
    {/if}
  </div>
</Modal>
