<script lang="ts">
  // A Backlog section's header (docs/specs/issues.md, "Backlog and sprint
  // planning"): the fold, the name, the sprint's dates, and its numbers
  // (`trackerBacklogModel.ts#sectionNumbers`). An active sprint says how
  // much of it is done; a future sprint says what it holds against the
  // board's pace, each person's load and how far it is over, with a bar; the
  // backlog says its tickets, points and tickets with no estimate. While a
  // row is carried over it or out of it, or waits there, the numbers say
  // what they become after an arrow. `controls` draws the sprint's actions.
  // Under compact it is two rows: the name with the numbers, then the dates
  // with the actions.
  import type { Snippet } from 'svelte';
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import Icon from '../primitives/Icon.svelte';
  import ReviewAvatar from '../review/ReviewAvatar.svelte';
  import type { BacklogSection, SectionNumbers } from '../../stores/trackerBacklogModel';
  import { measureOf, sectionName } from '../../stores/trackerBacklogModel';
  import { paceCreditWords, sectionLine, type PlanWord } from './boardFormat';
  import { formatEstimateSum } from '../../utils/estimateFormat';

  interface Props {
    sec: BacklogSection;
    numbers: SectionNumbers;
    /** The unit the project counts the board in (`BoardShape.counts`). */
    unit: string;
    /** The board's own estimate unit (`BoardShape.unit`). */
    estimates: string;
    /** What the board's tracker calls a sprint. */
    plan: PlanWord;
    open: boolean;
    /** Now, to the minute. */
    now: number;
    /** A carried row is over this section, from another. */
    target: boolean;
    onFold: (open: boolean) => void;
    controls?: Snippet;
  }

  let { sec, numbers, unit, estimates, plan, open, now, target, onFold, controls }: Props = $props();

  const DAY_MS = 86_400_000;
  const estimated = $derived(unit === 'points' || unit === 'time');
  const name = $derived(sectionName(sec));

  function day(ms: number): string {
    return new Date(ms).toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
  }

  const note = $derived.by(() => {
    const sp = sec.sprint;
    if (!sp) return '';
    if (sec.kind === 'active') {
      if (!sp.end) return 'Active';
      const left = Math.ceil((sp.end - now) / DAY_MS);
      return left > 0 ? `Active · ${left} ${left === 1 ? 'day' : 'days'} left` : 'Active · past its end';
    }
    return sp.start && sp.end ? `${day(sp.start)} to ${day(sp.end)}` : 'Not started';
  });

  /** A measure as the board words it: points or time, else tickets. */
  function amount(n: number): string {
    if (!estimated) return `${n} ${n === 1 ? 'ticket' : 'tickets'}`;
    const v = formatEstimateSum(n, unit) ?? '0';
    return unit === 'points' ? `${v} ${n === 1 ? 'point' : 'points'}` : v;
  }
  function bare(n: number): string {
    return estimated ? (formatEstimateSum(n, unit) ?? '0') : String(n);
  }

  const line = $derived(sectionLine(sec.kind, numbers, unit, estimates, plan));
  const pace = $derived(numbers.pace ? measureOf(numbers.pace, unit) : null);
  const fill = $derived(pace ? Math.min(100, (measureOf(numbers.total, unit) / pace) * 100) : 0);
</script>

<header class="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 px-3 pb-1.5 pt-3 text-sm {target ? 'text-accent' : ''}" data-testid="issues-backlog-section" data-list={sec.list} data-kind={sec.kind} data-open={open ? '' : undefined}>
  <button
    type="button"
    class="inline-flex min-w-0 shrink-0 items-center gap-1.5 rounded-[var(--radius-control)] px-1 font-medium text-fg hover:bg-surface-1 focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 compact:order-1 compact:min-h-9 compact:flex-1 compact:basis-0 compact:select-none"
    aria-expanded={open}
    data-testid="issues-backlog-fold"
    onclick={() => onFold(!open)}
  >
    <Icon icon={ChevronDown} size={14} strokeWidth={2} class={open ? '' : '-rotate-90'} />
    <span class="truncate">{name}</span>
  </button>
  {#if note}<span class="min-w-0 truncate text-[0.75rem] text-fg-muted compact:order-4 compact:flex-1 compact:basis-0" data-testid="issues-backlog-note">{note}</span>{/if}
  <span class="flex-1 compact:hidden"></span>
  <span class="hidden h-0 w-full compact:order-3 compact:block"></span>
  {#if numbers.load && numbers.load.length > 0}
    <span class="flex flex-wrap gap-1 compact:order-5" data-testid="issues-backlog-load">
      {#each numbers.load as load (load.person?.id ?? '')}
        {@const who = load.person ? load.person.name || 'Unknown user' : 'Unassigned'}
        <span class="inline-flex h-6 items-center gap-1 rounded-full border border-border-subtle bg-surface-1 pl-0.5 pr-2 text-[0.75rem] tabular-nums text-fg-muted" title="{who}: {amount(measureOf(load, unit))} in this {plan}" data-testid="issues-backlog-load-person">
          {#if load.person}
            <ReviewAvatar login={load.person.id} name={load.person.name} title={who} size={18} />
          {:else}
            <span class="h-[18px] w-[18px] rounded-full border border-dashed border-border"></span>
          {/if}
          {bare(measureOf(load, unit))}
        </span>
      {/each}
    </span>
  {/if}
  <span class="shrink-0 text-[0.75rem] tabular-nums text-fg-muted compact:order-2" title={paceCreditWords(numbers.pace, unit, plan) || undefined} data-testid="issues-backlog-numbers">
    {#if sec.unread}
      Not read yet
    {:else}
      {#each line as part, i (i)}{#if part.tone === 'to'}<span class="text-accent" data-testid="issues-backlog-to">{part.text}</span>{:else if part.tone === 'warn'}<span class="text-warning" data-testid="issues-backlog-warn">{part.text}</span>{:else}{part.text}{/if}{/each}
    {/if}
  </span>
  {#if controls}<span class="ml-auto flex shrink-0 compact:order-6">{@render controls()}</span>{/if}
  {#if sec.kind === 'future' && pace}
    <div class="h-[3px] w-full overflow-hidden rounded-full bg-surface-2 compact:order-7" data-testid="issues-backlog-cap" data-over={numbers.over > 0 ? '' : undefined}>
      <div class="h-full rounded-full {numbers.over > 0 ? 'bg-warning' : 'bg-accent'}" style:width="{fill}%"></div>
    </div>
  {/if}
</header>
