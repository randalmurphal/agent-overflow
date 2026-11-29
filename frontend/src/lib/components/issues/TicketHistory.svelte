<script lang="ts">
  // A ticket's history, newest first: the newest 20 changes mounted and
  // the older ones behind a control that mounts 20 more a press. A change
  // says whether it set, cleared or changed the field, and one of long
  // text shows its before and after only when asked. A change
  // the tracker made itself names no one; one an agent of a thread here
  // made is marked with the thread.
  import type { DetailView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
  import { HISTORY_FIRST, HISTORY_STEP, historyWindow, newestHistory } from '../../stores/trackerTicketModel';
  import { relativeTime } from '../../utils/format';

  interface Props {
    detail: DetailView;
    backend: string;
  }

  let { detail, backend }: Props = $props();

  let shown = $state(HISTORY_FIRST);
  const newest = $derived(newestHistory(detail.history ?? []));
  const view = $derived(historyWindow(newest, shown));

  // A change of long text (a description) shows as one line until asked
  // for: its old and new text can each fill the screen.
  const LONG = 160;
  type Event = (typeof view.events)[number];
  const keyOf = (e: Event, i: number): string => `${e.at}\n${e.field}\n${i}`;
  const long = (e: Event): boolean => (e.from?.length ?? 0) + (e.to?.length ?? 0) > LONG || /\n/.test(`${e.from ?? ''}${e.to ?? ''}`);
  /** What happened to the field, by which of its values the change names. */
  const verb = (e: Event): string => (!e.from && e.to ? 'set' : e.from && !e.to ? 'cleared' : 'changed');
  // The day the tracker keeps the history from, when changes before it
  // could be missing: a tracker that keeps it from the ticket's first
  // minutes has it whole, and the day the ticket was made says nothing.
  const day = (ms: number): string => new Date(ms).toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' });
  const keptFrom = $derived(detail.history_from && day(detail.history_from) !== day(detail.card.created) ? day(detail.history_from) : '');
  let opened = $state.raw<ReadonlySet<string>>(new Set());
  function toggle(key: string): void {
    const next = new Set(opened);
    if (!next.delete(key)) next.add(key);
    opened = next;
  }
</script>

<section class="flex flex-col gap-1.5" data-testid="ticket-history">
  {#if keptFrom}
    <p class="text-xs text-fg-muted">The tracker keeps this ticket's history from <span data-testid="ticket-history-from">{keptFrom}</span>.</p>
  {/if}
  <ol class="flex flex-col gap-1">
    {#each view.events as e, i (keyOf(e, i))}
      {@const key = keyOf(e, i)}
      {@const folded = long(e)}
      <li class="flex min-w-0 flex-col gap-1 text-sm" data-testid="ticket-history-event">
        <div class="flex min-w-0 flex-wrap items-baseline gap-x-1.5">
          <span class="font-medium text-fg">{e.author ? e.author.name || 'Unknown user' : 'The tracker'}</span>
          {#if e.agent}
            <!-- The change was an agent's write from a thread on this computer. -->
            <span class="rounded-sm bg-accent/10 px-1 text-xs text-accent" data-testid="ticket-history-agent">Agent · {e.agent.title || 'a deleted thread'}</span>
          {/if}
          <span class="text-fg-muted">{verb(e)} {e.field}</span>
          {#if folded}
            <button type="button" class="text-xs text-accent hover:underline compact:min-h-9 compact:select-none" aria-expanded={opened.has(key)} data-testid="ticket-history-show" onclick={() => toggle(key)}>{opened.has(key) ? 'Hide the change' : 'Show the change'}</button>
          {:else}
            {#if e.from}<span class="text-fg-muted line-through [overflow-wrap:anywhere]">{e.from}</span>{/if}
            {#if e.to}<span class="text-fg [overflow-wrap:anywhere]">{e.to}</span>{/if}
          {/if}
          <span class="text-xs text-fg-muted" title={new Date(e.at).toLocaleString()}>{relativeTime(e.at, 'locale', backend)}</span>
        </div>
        {#if folded && opened.has(key)}
          <div class="flex flex-col gap-1.5 rounded-[var(--radius-field)] border border-border-subtle p-2 text-xs" data-testid="ticket-history-change">
            {#if e.from}
              <span class="text-fg-muted">Before</span>
              <p class="max-h-48 overflow-y-auto whitespace-pre-wrap text-fg-muted [overflow-wrap:anywhere]">{e.from}</p>
            {/if}
            {#if e.to}
              <span class="text-fg-muted">After</span>
              <p class="max-h-48 overflow-y-auto whitespace-pre-wrap text-fg [overflow-wrap:anywhere]">{e.to}</p>
            {/if}
          </div>
        {/if}
      </li>
    {:else}
      <li class="text-sm text-fg-muted">No changes recorded.</li>
    {/each}
  </ol>
  {#if view.hidden > 0}
    <button type="button" class="self-start text-xs text-accent hover:underline compact:min-h-9" data-testid="ticket-history-earlier" onclick={() => { shown += HISTORY_STEP; }}>Show {Math.min(HISTORY_STEP, view.hidden)} earlier {view.hidden === 1 ? 'change' : 'changes'}</button>
  {/if}
</section>
