<script lang="ts">
  // Consolidated activity rail at the top of the composer card. Owns
  // the "what's the agent doing right now" sub-states:
  //
  //  - Input requested chip: visible when `inputRequest` is set (a pending
  //    request_user_input the composer is showing). Clicking it toggles the
  //    popup body via `onToggleInput`; the chip is the minimize affordance.
  //    While present it suppresses the working segment (the agent is blocked
  //    on the user, so a running timer would be misleading).
  //  - Working timer: visible when a wire round is active or a queued
  //    user message is bridging the gap between rounds, and no input is
  //    pending. Information-only (the composer's Send button doubles as Stop).
  //  - Todos segment: visible when `pane.liveTodo` carries a snapshot.
  //    Toggle expands an inline body listing the steps. State of the
  //    toggle is `pane.activityRailTodosOpen` so it survives thread
  //    switches in-session.
  //  - Background segment: visible when there are tray-eligible
  //    background items, workflow runs bound to the thread, or loops,
  //    watches or reminders. Toggle expands an inline body listing the
  //    rows with provider-aware stop affordances, then the workflow runs,
  //    then the schedule's rows. A run parked on a human tints the toggle.
  //  - Agents segment: visible when the thread is waiting on other threads
  //    it spawned, sent to or asked, or other agents queued messages for
  //    it. Toggle expands the Agents body (ActivityRailAgentsBody).
  //
  // Visibility is the HOST's call: Composer mounts the rail iff any
  // sub-state is active (`railVisible`) and renders its transparent
  // height-reservation spacer as the exact complement, so exactly one of
  // the two holds the row at all times and the composer's measured height
  // never changes across rail transitions. The background controller and
  // the shared clock are owned by Composer for the same reason (its
  // predicate reads the tray totals) and arrive here as props.
  //
  // The row is single-line by contract: Composer.svelte reserves exactly
  // one row of height (`composer-activity-reserve`) while the rail is
  // hidden, so segments must never wrap. Every segment is shrink-0 except
  // the todos toggle, which shrinks so its preview can ellipsize when the
  // pane is too narrow to fit everything (see activityRailClasses.ts).
  // Past that, the row steps down a measured density ladder
  // (activityRailDensity.ts): the preview and the working label go first,
  // then the segment names, so at phone widths the row is icons, counts,
  // the timer and tokens. Cost remains in the usage popover.
  //
  // Under compact the row also carries the thread's usage chip at its
  // right end (the workspace strip does not mount there); the host owns
  // the usage query and mounts the rail whenever the chip has usage to show.

  import { onMount } from 'svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import type { UserInputRequest } from '../../types/events';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { getSettings } from '../../stores/settings.svelte';
  import { watchDensity } from './densityLadder';
  import { measureActivityRailDensity, type ActivityRailDensity } from './activityRailDensity';
  import ContextWindowMeter from '../chat/ContextWindowMeter.svelte';
  import UsageChip from './UsageChip.svelte';
  import { getActiveTurn, isThreadWorking } from '../../stores/threadStatuses.svelte';
  import { isThreadCompacting } from '../../stores/compactingState.svelte';
  import { formatElapsedSeconds } from '../../utils/format';
  import type { SharedNowClock } from '../chat/useRunningElapsed.svelte';
  import type { UsageStats } from '../../stores/usageQuery.svelte';
  import { activityRailChipClasses, activityRailRowClasses } from './activityRailClasses';
  import type { BackgroundController } from './activityRailBackground.svelte';
  import type { ActivityRailTraySummary } from './activityRailHost.svelte';
  import type { WakeController } from './activityRailWakes.svelte';
  import type { WorkflowController } from './activityRailWorkflows.svelte';
  import type { AgentController } from './activityRailAgents.svelte';
  import ActivityRailAgentsBody from './ActivityRailAgentsBody.svelte';
  import { stableTurnKey } from '../../workingIndicator/pick';
  import WorkingChip from './WorkingChip.svelte';
  import ActivityRailTodosBody from './ActivityRailTodosBody.svelte';
  import ActivityRailBackgroundBody from './ActivityRailBackgroundBody.svelte';
  import ActivityRailSegmentToggle from './ActivityRailSegmentToggle.svelte';
  import SendToBack from '@lucide/svelte/icons/send-to-back';
  import UsersRound from '@lucide/svelte/icons/users-round';
  import Icon from '../primitives/Icon.svelte';
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import ListTodo from '@lucide/svelte/icons/list-todo';

  interface Props {
    pane: ThreadPane;
    /** Composer-owned background-tasks controller (mounted there). */
    bg: BackgroundController;
    /** Composer-owned loops, watches and reminders of the thread. */
    wakes: WakeController;
    /** Composer-owned workflow runs the thread started bound to itself. */
    workflows: WorkflowController;
    /** Composer-owned Background tray totals over `bg`, `wakes` and
     *  `workflows`. */
    tray: ActivityRailTraySummary;
    /** Composer-owned Agents rows of the thread. */
    agents: AgentController;
    /** Composer-owned shared 1Hz clock for elapsed labels + retention. */
    clock: SharedNowClock;
    /** Composer-owned lifetime usage for the compact usage chip. */
    usage: UsageStats;
    /** Active pending user-input request, or null when none is pending or an
     *  approval is blocking. Drives the accent "Input requested" chip and,
     *  while present, suppresses the working timer (the agent is blocked on
     *  the user, so a running timer would be misleading). */
    inputRequest?: UserInputRequest | null;
    inputCollapsed?: boolean;
    onToggleInput?: () => void;
  }

  let {
    pane,
    bg,
    wakes,
    workflows,
    tray,
    agents,
    clock,
    usage,
    inputRequest = null,
    inputCollapsed = false,
    onToggleInput = () => {},
  }: Props = $props();

  const PREVIEW_MAX_CHARS = 60;

  let activeTurn = $derived(getActiveTurn(pane.threadId));
  let isWorking = $derived(isThreadWorking(pane.threadId));

  // Per-turn working-indicator picks (lib/workingIndicator/) hash over this key
  // in WorkingChip, so a re-render or pane remount never rerolls mid-turn.
  // The key spans a working session: the queued-send bridge mints it and the
  // turn that follows adopts it, so the chip's label and sprite hold steady
  // through the send handoff (see stableTurnKey). A pane with no thread
  // renders no working segment, so the empty-string fallback only satisfies
  // the picker's non-null key contract.
  let workingThreadId = $derived(pane.threadId ?? '');
  let turnKey = $derived(stableTurnKey(workingThreadId, activeTurn?.turnId ?? null));

  let elapsedLabel = $derived.by(() => {
    if (!activeTurn) return '0s';
    const elapsedSeconds = Math.max(0, Math.floor((clock.now - activeTurn.startedAt) / 1_000));
    return formatElapsedSeconds(elapsedSeconds);
  });

  let liveTodo = $derived(pane.liveTodo);
  let todosOpen = $derived(pane.activityRailTodosOpen);
  let backgroundOpen = $derived(pane.activityRailBackgroundOpen);
  let agentsOpen = $derived(pane.activityRailAgentsOpen);
  let agentsShown = $derived(agents.shown > 0);

  // The whole badge as one string, not a count beside a `liveTodo.steps`
  // read: as two template expressions the merged text run carried both
  // `completedCount` and `liveTodo`, so it could be asked to re-render on
  // the count after the todo snapshot went null and before the branch tore
  // down. Folded, the run reads one nullable.
  let todoProgressLabel = $derived.by(() => {
    if (!liveTodo) return '';
    let n = 0;
    for (const step of liveTodo.steps) if (step.status === 'completed') n++;
    return `${n}/${liveTodo.steps.length}`;
  });

  // First in-progress step for the collapsed segment preview. The char cap
  // bounds what a wide pane shows; narrow panes truncate further via CSS
  // (`truncate` on the preview span), keeping the rail to its single row.
  let inProgressPreview = $derived.by<string | null>(() => {
    if (!liveTodo) return null;
    for (const step of liveTodo.steps) {
      if (step.status === 'inProgress') {
        const text = step.step;
        return text.length > PREVIEW_MAX_CHARS
          ? text.slice(0, PREVIEW_MAX_CHARS).trimEnd() + '…'
          : text;
      }
    }
    return null;
  });

  // While an input request is pending the agent is blocked on the user, so the
  // working hairline/LEDs/timer are suppressed and only the "Input requested"
  // chip shows. `showWorking` gates every working-segment render below.
  let showWorking = $derived(isWorking && inputRequest === null);
  let showCompactContextMeter = $derived(
    isCompactLayout() && getSettings().composerShowMeterContext && !!pane.contextWindow,
  );

  let rowEl: HTMLDivElement | undefined = $state(undefined);
  let density = $state<ActivityRailDensity>('full');
  onMount(() => {
    const el = rowEl;
    if (!el) return;
    return watchDensity(
      el,
      () => measureActivityRailDensity(el),
      (next) => {
        if (rowEl === el) density = next;
      },
    );
  });
</script>

<div
  class="relative border-b border-border-subtle"
  role="region"
  aria-label="Activity"
  data-testid="activity-rail"
>
  {#if showWorking}
    <span
      class="accent-hairline pointer-events-none absolute inset-x-0 top-0 z-10 block h-px"
      aria-hidden="true"
      data-testid="activity-rail-hairline"
    ></span>
  {/if}
  <div bind:this={rowEl} class={activityRailRowClasses} data-density={density} data-compact={isCompactLayout() || undefined} data-activity-rail-row>
    {#if inputRequest}
      <button
        type="button"
        class="{activityRailChipClasses} shrink-0 font-bold uppercase tracking-[0.08em] text-accent transition-colors hover:bg-accent/10 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/35"
        onclick={onToggleInput}
        aria-controls="composer-pending-user-input"
        aria-expanded={!inputCollapsed}
        data-testid="activity-rail-input-toggle"
      >
        <Icon
          icon={inputCollapsed ? ChevronRight : ChevronDown}
          size={11}
          strokeWidth={2.25}
          class="shrink-0"
        />
        <span>Input requested</span>
      </button>
    {/if}

    {#if showWorking}
      <!-- Label-only swap to "Compacting" while the provider summarizes
           the thread's context; the elapsed timer keeps running off the
           turn start as usual. `showElapsed` reserves the timer's width
           across the pending-send handoff, before the provider supplies
           its authoritative start. -->
      <WorkingChip
        threadId={workingThreadId}
        pickKey={turnKey}
        compacting={isThreadCompacting(pane.threadId)}
        {elapsedLabel}
        showElapsed={activeTurn !== null}
      />
    {/if}

    {#if liveTodo}
      {#if inputRequest || showWorking}
        <span class="shrink-0 select-none text-fg-hint/60" data-activity-rail-separator aria-hidden="true">·</span>
      {/if}
      <!-- Protect the icon and count so the density measurement sees
           insufficient width. Only the optional preview may truncate. -->
      <button
        type="button"
        class="{activityRailChipClasses} min-w-max text-fg-muted transition-colors hover:bg-surface-2/45 hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/35 {todosOpen ? 'bg-accent/10 text-accent' : ''}"
        onclick={() => pane.toggleActivityRailTodos()}
        aria-controls="activity-rail-todos-body"
        aria-expanded={todosOpen}
        aria-label={`Todos ${todoProgressLabel}`}
        title="Todos"
        data-testid="activity-rail-todos-toggle"
        data-activity-rail-shrinker
        data-activity-rail-has-preview={inProgressPreview ? '' : undefined}
      >
        <Icon
          icon={ListTodo}
          size={11}
          strokeWidth={2.25}
          class="shrink-0 text-fg-hint/70"
        />
        <span class="shrink-0" data-activity-rail-name>Todos</span>
        <span
          class="shrink-0 rounded-[var(--radius-field)] bg-accent/15 px-1 text-[0.625rem] font-medium text-accent"
          data-testid="activity-rail-todos-count"
        >{todoProgressLabel}</span>
        {#if inProgressPreview}
          <span
            class="min-w-0 truncate text-fg-hint/70"
            data-testid="activity-rail-todos-preview"
            data-activity-rail-preview
          >{inProgressPreview}</span>
        {/if}
      </button>
    {/if}

    {#if tray.count > 0}
      {#if inputRequest || showWorking || liveTodo}
        <span class="shrink-0 select-none text-fg-hint/60" data-activity-rail-separator aria-hidden="true">·</span>
      {/if}
      <ActivityRailSegmentToggle
        icon={SendToBack}
        name="Background"
        segment="background"
        count={tray.count}
        running={tray.runningCount > 0}
        attention={tray.attentionCount > 0}
        open={backgroundOpen}
        onToggle={() => pane.toggleActivityRailBackground()}
        controls="activity-rail-background-body"
      />
    {/if}

    {#if agentsShown}
      {#if inputRequest || showWorking || liveTodo || tray.count > 0}
        <span class="shrink-0 select-none text-fg-hint/60" data-activity-rail-separator aria-hidden="true">·</span>
      {/if}
      <ActivityRailSegmentToggle
        icon={UsersRound}
        name="Agents"
        segment="agents"
        count={agents.count}
        running={agents.runningCount > 0}
        open={agentsOpen}
        onToggle={() => pane.toggleActivityRailAgents()}
        controls="activity-rail-agents-body"
      />
    {/if}

    {#if isCompactLayout()}
      <span class="ml-auto flex shrink-0 items-center gap-1" data-activity-rail-usage data-testid="activity-rail-usage">
        {#if showCompactContextMeter}
          <span class="flex shrink-0 items-center" data-composer-meter data-testid="composer-context-meter">
            <ContextWindowMeter
              data={pane.contextWindow!}
              thread={pane.thread}
              threadId={pane.threadId}
              style="rings"
              showIcon={false}
            />
          </span>
        {/if}
        <UsageChip {pane} variant="rail" stats={usage} />
      </span>
    {/if}
  </div>

  {#if todosOpen && liveTodo}
    <ActivityRailTodosBody {liveTodo} {pane} />
  {/if}

  {#if backgroundOpen && tray.count > 0}
    <ActivityRailBackgroundBody
      tasks={bg.tasks}
      provider={bg.provider}
      threadId={bg.threadId}
      {pane}
      runningCount={tray.runningRowCount}
      attentionCount={tray.attentionCount}
      {wakes}
      {workflows}
      now={clock.now}
    />
  {/if}

  {#if agentsOpen && agentsShown}
    <ActivityRailAgentsBody {agents} {pane} now={clock.now} />
  {/if}
</div>

<style>
  /* Full desktop rows reserve readable preview space. Other rungs keep
     the toggle's intrinsic icon and count width visible to measurement. */
  :global([data-activity-rail-row][data-density='full']:not([data-compact]) [data-activity-rail-shrinker][data-activity-rail-has-preview]) {
    min-width: 11rem;
  }
  :global([data-activity-rail-row][data-compact] [data-activity-rail-preview]),
  :global([data-activity-rail-row][data-compact] [data-activity-rail-label]),
  :global([data-activity-rail-row][data-compact] [data-activity-rail-name]),
  :global([data-activity-rail-row]:not([data-density='full']) [data-activity-rail-preview]),
  :global([data-activity-rail-row]:not([data-density='full']) [data-activity-rail-label]),
  :global([data-activity-rail-row][data-density='minimal'] [data-activity-rail-name]) {
    display: none;
  }
  :global([data-activity-rail-row]:is([data-density='minimal'], [data-compact]) [data-activity-rail-separator]) {
    display: none;
  }
  :global([data-activity-rail-row]:is([data-density='minimal'], [data-compact])) {
    column-gap: 0.25rem;
  }
  /* The densest rung: the running pulse goes (the body says what runs),
     and the row's edges close up so every segment keeps its icon and count. */
  :global([data-activity-rail-row][data-density='tight'] [data-activity-rail-pulse]),
  :global([data-activity-rail-row][data-density='tight'] [data-activity-rail-separator]),
  :global([data-activity-rail-row][data-density='tight'] [data-activity-rail-name]),
  :global([data-activity-rail-row][data-density='tight'] [data-activity-rail-preview]),
  :global([data-activity-rail-row][data-density='tight'] [data-activity-rail-label]) {
    display: none;
  }
  :global([data-activity-rail-row][data-density='tight']) {
    column-gap: 0.125rem;
    padding-inline: 0.25rem;
  }
  :global([data-activity-rail-row][data-density='tight'] button) {
    padding-inline: 0.125rem;
  }
  :global([data-activity-rail-row][data-density='tight'] [data-activity-rail-usage]) {
    gap: 0.125rem;
  }
</style>
