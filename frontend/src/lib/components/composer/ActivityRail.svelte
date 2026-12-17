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
  //    The preview can be pinned above the draft. Pin state is `pane.activityRailTodosOpen` so it survives thread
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
  // The desktop spacer shares this single row's height. The activity
  // menu remains accessible even with every group hidden.

  import { onMount } from 'svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import type { UserInputRequest } from '../../types/events';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { watchDensity } from './densityLadder';
  import { measureActivityRailDensity, type ActivityRailDensity } from './activityRailDensity';
  import { getActiveTurn, isThreadWorking } from '../../stores/threadStatuses.svelte';
  import { isThreadCompacting } from '../../stores/compactingState.svelte';
  import { formatElapsedSeconds } from '../../utils/format';
  import type { SharedNowClock } from '../chat/useRunningElapsed.svelte';
  import { activityRailChipClasses, activityRailRowClasses } from './activityRailClasses';
  import type { BackgroundController } from './activityRailBackground.svelte';
  import type { ActivityRailTraySummary } from './activityRailHost.svelte';
  import type { WakeController } from './activityRailWakes.svelte';
  import type { WorkflowController } from './activityRailWorkflows.svelte';
  import type { AgentController } from './activityRailAgents.svelte';
  import ActivityRailAgentsBody from './ActivityRailAgentsBody.svelte';
  import { stableTurnKey } from '../../workingIndicator/pick';
  import WorkingChip from './WorkingChip.svelte';
  import ActivityRailDetails from './ActivityRailDetails.svelte';
  import ActivityRailTodosBody from './ActivityRailTodosBody.svelte';
  import ActivityRailBackgroundBody from './ActivityRailBackgroundBody.svelte';
  import ActivityRailSegmentToggle from './ActivityRailSegmentToggle.svelte';
  import SendToBack from '@lucide/svelte/icons/send-to-back';
  import UsersRound from '@lucide/svelte/icons/users-round';
  import Icon from '../primitives/Icon.svelte';
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import { getSettings } from '../../stores/settings.svelte';
  import { updateFrontendPreferences } from '../../stores/frontendPreferences.svelte';
  import Popover from '../primitives/Popover.svelte';
  import Pin from '@lucide/svelte/icons/pin';
  import Eye from '@lucide/svelte/icons/eye';
  import EyeOff from '@lucide/svelte/icons/eye-off';
  import ChevronUp from '@lucide/svelte/icons/chevron-up';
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
  const expandedTodo = $derived(todosOpen ? liveTodo : null);
  const showBackground = $derived(backgroundOpen && tray.count > 0);
  const showAgents = $derived(agentsOpen && agentsShown);

  // Opening a second section should reveal it even when a long list
  // precedes it. Move only the details scroller, never the transcript.
  function revealSection(section: HTMLDivElement) {
    const scroller = section.offsetParent;
    if (scroller) scroller.scrollTop = section.offsetTop;
  }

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
  let menuAnchor: HTMLButtonElement | undefined = $state();
  let todoAnchor: HTMLButtonElement | undefined = $state();
  let panel = $state<'activity' | 'todos' | null>(null);
  let settings = $derived(getSettings());
  let groups = $derived([
    { key: 'composerShowTodos', icon: ListTodo, name: 'Todos', count: todoProgressLabel,
      available: !!liveTodo, expanded: todosOpen, preview: inProgressPreview ?? liveTodo?.steps[0]?.step,
      toggle: () => pane.toggleActivityRailTodos() },
    { key: 'composerShowAgents', icon: UsersRound, name: 'Agents', count: agents.count,
      available: agentsShown, expanded: agentsOpen, preview: agents.rows[0]?.title || `${agents.runningCount} running`,
      toggle: () => pane.toggleActivityRailAgents() },
    { key: 'composerShowJobs', icon: SendToBack, name: 'Jobs', count: tray.count,
      available: tray.count > 0, expanded: backgroundOpen, preview: tray.attentionCount ? `${tray.attentionCount} need attention` : `${tray.runningCount} running`,
      toggle: () => pane.toggleActivityRailBackground() },
  ] as const);
  function inspect(key: (typeof groups)[number]['key'], expanded: boolean, toggle: () => void) {
    if (key === 'composerShowTodos' && !expanded) {
      panel = 'todos';
      return;
    }
    panel = null;
    toggle();
  }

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
  class="relative pb-px" data-activity-expanded={!!expandedTodo || showBackground || showAgents || undefined}
  role="region"
  aria-label="Activity"
  data-testid="activity-rail"
>
  {#if showWorking}
    <span
      class="accent-hairline pointer-events-none absolute inset-x-[var(--radius-composer)] top-full z-10 block h-px"
      aria-hidden="true"
      data-testid="activity-rail-hairline"
    ></span>
  {/if}
  <div bind:this={rowEl} class="{activityRailRowClasses} px-1 composer-controls isolate" data-density={density} data-compact={isCompactLayout() || undefined} data-activity-rail-row>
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

    <span class="ml-auto" aria-hidden="true"></span>
    {#if liveTodo && settings.composerShowTodos}
      <!-- Protect the icon and count so the density measurement sees
           insufficient width. Only the optional preview may truncate. -->
      <button
        type="button"
        class="{activityRailChipClasses} min-w-max text-fg-muted transition-colors hover:bg-surface-2/45 hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/35 {todosOpen ? 'bg-accent/10 text-accent' : ''}"
        bind:this={todoAnchor}
        onclick={() => inspect('composerShowTodos', todosOpen, () => pane.toggleActivityRailTodos())}
        aria-controls="activity-rail-todos-body"
        aria-expanded={todosOpen || panel === 'todos'}
        aria-label={`Todos ${todoProgressLabel}`}
        title="Todos"
        data-testid="activity-rail-todos-toggle"
        data-activity-rail-shrinker
        data-activity-rail-has-preview={inProgressPreview ? '' : undefined}
      >
        <Icon
          icon={ListTodo}
          size={13}
          strokeWidth={2}
          class="shrink-0 text-fg-muted"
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

    {#if agentsShown && settings.composerShowAgents}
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

    {#if tray.count > 0 && settings.composerShowJobs}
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

    {#if liveTodo || agentsShown || tray.count > 0}
      <button type="button" bind:this={menuAnchor} aria-label="Activity" aria-haspopup="dialog"
        aria-expanded={panel === 'activity'} data-testid="activity-menu-trigger"
        class="{activityRailChipClasses} shrink-0 text-fg-muted hover:bg-surface-2 hover:text-fg"
        onclick={() => panel = panel === 'activity' ? null : 'activity'}>
        <Icon icon={ChevronUp} size={13} />
      </button>
    {/if}
  </div>

  {#if panel}
    <Popover open anchor={panel === 'todos' ? todoAnchor ?? menuAnchor : menuAnchor} placement="top-end" role="dialog" onClose={() => panel = null}>
      <div class="w-[min(21rem,calc(100vw-1rem))] overflow-hidden rounded-[var(--radius-control)] border border-border-subtle bg-surface-1 text-xs text-fg shadow-menu" data-testid="activity-menu">
        {#if panel === 'todos' && liveTodo}
          <div class="flex items-center gap-2 px-3 py-2">
            <Icon icon={ListTodo} size={14} /> Todos {todoProgressLabel}
            <button type="button" data-testid="pin-todos" class="ml-auto inline-flex items-center gap-1 rounded px-2 py-1 text-accent hover:bg-accent/10" onclick={() => {
              panel = null;
              if (!settings.composerShowTodos) updateFrontendPreferences({ composerShowTodos: true });
              pane.toggleActivityRailTodos();
            }}><Icon icon={Pin} size={13} /> Pin list</button>
          </div>
          <div class="max-h-[35dvh] overflow-y-auto overscroll-contain [overflow-wrap:anywhere]">
            <ActivityRailTodosBody {liveTodo} {pane} />
          </div>
        {:else}
          <div class="px-3 pt-2 font-medium">Activity</div>
          <div class="max-h-[50dvh] divide-y divide-border-subtle overflow-y-auto overscroll-contain p-1">
            {#each groups as group (group.key)}
              {#if group.available}
                {@const hidden = !settings[group.key]}
                <div class="flex items-center">
                  <button type="button" class="flex min-w-0 flex-1 items-center gap-2 rounded p-2 text-left hover:bg-surface-2" onclick={() => inspect(group.key, group.expanded, group.toggle)}>
                    <Icon icon={group.icon} size={16} />
                    <span class="min-w-0">{group.name} <span class="text-accent">{group.count}</span>
                      <span class="block truncate text-fg-muted">{group.preview}</span>
                    </span>
                  </button>
                  <button type="button" aria-label={`${hidden ? 'Show' : 'Hide'} ${group.name}`}
                    class="flex size-9 shrink-0 items-center justify-center rounded text-fg-muted hover:bg-surface-2"
                    onclick={() => {
                      if (!hidden && group.expanded) group.toggle();
                      updateFrontendPreferences({ [group.key]: hidden });
                    }}>
                    <Icon icon={hidden ? EyeOff : Eye} size={16} />
                  </button>
                </div>
              {/if}
            {/each}
          </div>
        {/if}
      </div>
    </Popover>
  {/if}

  <ActivityRailDetails threadId={pane.threadId} open={!!expandedTodo || showBackground || showAgents}>
    {#if expandedTodo}
      <div {@attach revealSection}>
        <ActivityRailTodosBody liveTodo={expandedTodo} {pane} />
      </div>
    {/if}

    {#if showBackground}
      <div {@attach revealSection}>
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
      </div>
    {/if}

    {#if showAgents}
      <div {@attach revealSection}>
        <ActivityRailAgentsBody {agents} {pane} now={clock.now} />
      </div>
    {/if}
  </ActivityRailDetails>
</div>

<style>
  /* Full desktop rows reserve readable preview space. Other rungs keep
     the toggle's intrinsic icon and count width visible to measurement. */
  :global([data-activity-rail-row][data-density='full']:not([data-compact]) [data-activity-rail-shrinker][data-activity-rail-has-preview]) {
    min-width: 11rem;
  }
  :global([data-activity-rail-row][data-compact] [data-activity-rail-preview]),
  :global([data-activity-rail-row] [data-activity-rail-name]),
  :global([data-activity-rail-row]:not([data-density='full']) [data-activity-rail-preview]),
  :global([data-activity-rail-row]:not([data-density='full']) [data-activity-rail-label]) {
    display: none;
  }
  :global([data-activity-rail-row]:is([data-density='minimal'], [data-compact])) {
    column-gap: 0.1875rem;
  }
  /* The densest rung: the running pulse goes (the body says what runs),
     and the row's edges close up so every segment keeps its icon and count. */
  :global([data-activity-rail-row][data-density='tight'] [data-activity-rail-pulse]) {
    display: none;
  }
  :global([data-activity-rail-row][data-density='tight']) {
    column-gap: 0.125rem;
    padding-inline: 0.25rem;
  }
  :global([data-activity-rail-row][data-density='tight'] button) {
    padding-inline: 0.125rem;
  }
</style>
