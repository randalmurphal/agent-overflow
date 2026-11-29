<script lang="ts">
  // A column's limit from the tracker, as its header and its compact tab
  // say it: marked once the column is over or under it (columnLimitNote).
  // A column with no limit draws nothing.
  import { columnLimitNote, type ScreenColumn } from '../../stores/trackerBoardModel';

  let { column }: { column: ScreenColumn } = $props();

  const limit = $derived(columnLimitNote(column));
</script>

{#if limit}
  <span
    class="shrink-0 rounded-sm px-1 text-[0.6875rem] tabular-nums {limit.state === 'over' || limit.state === 'under' ? 'bg-warning/15 text-warning' : 'text-fg-muted'}"
    title={limit.title}
    data-testid="issues-column-limit"
    data-state={limit.state}
  >{limit.text}</span>
{/if}
